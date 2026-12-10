// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package configurator

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/share"
	"github.com/sirupsen/logrus"
)

// The analytic engines in one database server (CONFIGURATOR_ENGINE_MEMORY.md): ColumnStore
// and DuckDB each allocate memory of their own, outside every MariaDB buffer, and by default
// a large part of the container's (ColumnStore: a block cache of 20% and a join/aggregation
// memory of 65% of the cgroup; DuckDB: a fixed 1 GB in the current plugin, 80% of the RAM
// it detects in earlier ones, which OOM-killed a dev host). Next to an InnoDB sized at 45%,
// either is an OOM. Their share of prov-db-memory-shared-pct ("columnstore", "duckdb") counts
// only when the server loads the engine (its db tag: mcs, duckdb), and is taken from the
// InnoDB share, so the sum of the shares is the same with or without them: fscache and the
// free margin stay what the plan made them.

// memoryShareEngineTags: the shares that count only when the db tag loads their engine, the
// tag for each. Their share is taken from InnoDB's.
var memoryShareEngineTags = []struct{ share, tag string }{
	{"columnstore", "mcs"},
	{"duckdb", "duckdb"},
}

// innodbMinSharePct: the InnoDB share the analytic engines never take below. InnoDB holds
// the system tables, the replication state and the OLTP tables: it keeps a working pool.
const innodbMinSharePct = 10

// memoryPctShared is prov-db-memory-shared-pct as it applies to this cluster's servers: the
// share of an engine of memoryShareEngineTags is 0 without its tag, and the shares of the
// loaded ones are taken from InnoDB's, scaled down together when they would take InnoDB below
// innodbMinSharePct. Every getter of a shared buffer reads this, never the raw setting.
func (configurator *Configurator) memoryPctShared() (map[string]int, error) {
	pcts, err := configurator.ClusterConfig.GetMemoryPctShared()
	if pcts == nil {
		pcts = map[string]int{}
	}
	taken := 0
	for _, e := range memoryShareEngineTags {
		if pcts[e.share] < 0 || !configurator.HaveTag(TypeDB, e.tag) {
			pcts[e.share] = 0
		}
		taken += pcts[e.share]
	}
	if taken == 0 {
		return pcts, err
	}
	room := pcts["innodb"] - innodbMinSharePct
	if room < 0 {
		room = 0
	}
	if taken > room {
		// the configured shares do not fit in InnoDB's: each scaled down in proportion
		scaled := 0
		for _, e := range memoryShareEngineTags {
			pcts[e.share] = pcts[e.share] * room / taken
			scaled += pcts[e.share]
		}
		taken = scaled
	}
	pcts["innodb"] -= taken
	return pcts, err
}

// Aria holds every internal on-disk temporary table (aria_used_for_temp_tables): a GROUP BY or a
// DISTINCT that outgrows tmp_table_size goes on in an Aria table read through
// aria_pagecache_buffer_size. A small Aria share (1%: 128 MB at 16 GB) made a 21M-group cube crawl
// (4000 s instead of ~400, a test child 04/12). The page cache is never below ariaFloorMB, whatever
// the shares say (an Aria share of 0 included: the temporary tables are there with or without Aria
// tables).
const (
	ariaFloorMinMB  = 1024 // at least 1 GB
	ariaFloorMaxPct = 25   // never more than a quarter of the server's memory
)

// ariaFloorMB is the floor of aria_pagecache_buffer_size for a server of usableMB and a
// tmp_table_size of tmpMB: max(2 x tmp_table_size, 1 GB), capped at a quarter of the memory
// (rounded down to a power of two as the engine buffers), never below minEngineMemMB.
func ariaFloorMB(usableMB, tmpMB int64) int64 {
	floor := 2 * tmpMB
	if floor < ariaFloorMinMB {
		floor = ariaFloorMinMB
	}
	return floorWithinMB(usableMB, floor, ariaFloorMaxPct)
}

// floorWithinMB bounds an engine floor of floorMB on a server of usableMB: never more than maxPct
// of the memory (rounded down to a power of two as the engine buffers), never below minEngineMemMB.
func floorWithinMB(usableMB, floorMB, maxPct int64) int64 {
	if ceil := largestPow2LE(usableMB * maxPct / 100); floorMB > ceil {
		floorMB = ceil
	}
	if floorMB < minEngineMemMB {
		floorMB = minEngineMemMB
	}
	return floorMB
}

// An engine that can hold a CDC index on the server (ColumnStore, DuckDB, MyRocks: its db tag
// loads it) never gets less memory than its queries and its index apply need, whatever the shares
// (a profile written for another engine included): a ColumnStore with the 128 MB of a 1% share
// failed every query, the apply of its index included, with MCS-2001 (a test child 09/12), and 1 GB
// each is still too little for it. The floors are outside the shares, as the Aria floor: the free
// margin pays for them. Each is capped at indexEngineFloorMaxPct of the memory (ColumnStore: each of
// its two parts). An absolute size (prov-db-columnstore-*-mb) or a preserved variable is the
// operator's and is kept.
const (
	columnstoreFloorMB     = 2048 // block cache, and join and aggregation memory, each
	duckdbFloorMB          = 1024
	rocksdbFloorMB         = 512
	indexEngineFloorMaxPct = 25
)

// indexEngineFloor raises shareMB, an engine's memory from its share, to floorMB bounded by
// floorWithinMB at maxPct; the replacement is logged once per engine and value.
func (configurator *Configurator) indexEngineFloor(engine string, usableMB, shareMB, floorMB, maxPct int64) int64 {
	floor := floorWithinMB(usableMB, floorMB, maxPct)
	if shareMB >= floor {
		return shareMB
	}
	if configurator.Logger != nil {
		if last, ok := configurator.engineFloorLogged.Swap(engine, floor); !ok || last.(int64) != floor {
			configurator.Logger.Infof("%s memory %d MB instead of %d MB (its share of prov-db-memory-shared-pct): the floor of an engine that can hold an index, %d MB within %d%% of %d MB", engine, floor, shareMB, floorMB, maxPct, usableMB)
		}
	}
	return floor
}

// ariaPagecacheMB is aria_pagecache_buffer_size in MB: the "aria" share (engineMemMB), raised to
// ariaFloorMB when under it, which is logged once per value.
func (configurator *Configurator) ariaPagecacheMB(usableMB int64) int64 {
	pcts, _ := configurator.memoryPctShared()
	share := engineMemMB(usableMB, int64(pcts["aria"]))
	tmp, _ := strconv.ParseInt(configurator.GetConfigTmpTableSize(), 10, 64)
	floor := ariaFloorMB(usableMB, tmp)
	if share >= floor {
		return share
	}
	if configurator.Logger != nil && configurator.ariaFloorLogged.Swap(floor) != floor {
		configurator.Logger.Infof("aria_pagecache_buffer_size %d MB instead of %d MB (the aria share of prov-db-memory-shared-pct): the floor of the internal temporary tables, max(2 x tmp_table_size %d MB, %d MB) within %d%% of %d MB", floor, share, tmp, ariaFloorMinMB, ariaFloorMaxPct, usableMB)
	}
	return floor
}

// sharedMemMB is the MB of the usable memory one effective share gives, rounded as InnoDB's
// buffer pool (chunkMemMB): 0 when the share is 0 or the memory is unknown.
func (configurator *Configurator) sharedMemMB(share string) int64 {
	usable, err := configurator.getUsableMemoryMB()
	if err != nil {
		return 0
	}
	pcts, _ := configurator.memoryPctShared()
	return chunkMemMB(usable, int64(pcts[share]))
}

// ColumnStore's share is its two memories (unless set in MB, ColumnstoreMemoryMB): one third the block cache of PrimProc
// (DBBC/NumBlocksPct, an absolute with a unit since MCOL-1847), two thirds the joins and
// aggregations (HashJoin/TotalUmMemory), which is also each session's ceiling before a disk join
// (columnstore_um_mem_limit, in MB). ColumnStore's own ratio for a dedicated host (block cache
// 50%, UM 25%) left a 4.3 GB aggregation ceiling on a 16-DBU server: a GROUP BY of 21M customers
// on a 212M-row index failed (MCS-2003) while the block cache was not the limit (a test child
// 03/12): the aggregations get the larger part.

// ColumnstoreMemoryMB is ColumnStore's two memories in MB on a server that loads it (mcs tag):
// the block cache (DBBC/NumBlocksPct) and the join and aggregation memory (HashJoin/TotalUmMemory,
// columnstore_um_mem_limit). Each is its absolute setting when set (prov-db-columnstore-block-cache-mb,
// prov-db-columnstore-um-mem-mb), a third and two thirds of the columnstore share otherwise; 0 for
// a part with neither, ColumnStore's own then applies. explicit tells that one absolute setting
// applies: the sizes no longer follow the share, so the memory check counts them (WARN0322).
func (configurator *Configurator) ColumnstoreMemoryMB() (cacheMB, umMB int64, explicit bool) {
	if !configurator.HaveTag(TypeDB, "mcs") {
		return 0, 0, false
	}
	if mb := configurator.sharedMemMB("columnstore"); mb > 0 {
		cacheMB, umMB = roundDownMB(mb/3), roundDownMB(mb*2/3)
	}
	if usable, err := configurator.getUsableMemoryMB(); err == nil {
		cacheMB = configurator.indexEngineFloor("ColumnStore block cache", usable, cacheMB, columnstoreFloorMB, indexEngineFloorMaxPct)
		umMB = configurator.indexEngineFloor("ColumnStore join and aggregation", usable, umMB, columnstoreFloorMB, indexEngineFloorMaxPct)
	}
	if mb := configurator.ClusterConfig.ProvDbColumnstoreBlockCacheMb; mb > 0 {
		cacheMB, explicit = int64(mb), true
	}
	if mb := configurator.ClusterConfig.ProvDbColumnstoreUmMemMb; mb > 0 {
		umMB, explicit = int64(mb), true
	}
	return cacheMB, umMB, explicit
}

// GetConfigColumnstoreCacheSize is the ColumnStore block cache in MB (DBBC/NumBlocksPct, written
// as an absolute size, MCOL-1847), see ColumnstoreMemoryMB.
func (configurator *Configurator) GetConfigColumnstoreCacheSize() string {
	mb, _, _ := configurator.ColumnstoreMemoryMB()
	return strconv.FormatInt(mb, 10)
}

// GetConfigColumnstoreUMMemory is ColumnStore's join and aggregation memory in MB
// (HashJoin/TotalUmMemory, columnstore_um_mem_limit), see ColumnstoreMemoryMB.
func (configurator *Configurator) GetConfigColumnstoreUMMemory() string {
	_, mb, _ := configurator.ColumnstoreMemoryMB()
	return strconv.FormatInt(mb, 10)
}

// duckdbMemoryMB is DuckDB's memory limit in MB on a server that loads it (duckdb tag): its share,
// at least its index engine floor; 0 without the tag.
func (configurator *Configurator) duckdbMemoryMB() int64 {
	if !configurator.HaveTag(TypeDB, "duckdb") {
		return 0
	}
	usable, err := configurator.getUsableMemoryMB()
	if err != nil {
		return 0
	}
	return configurator.indexEngineFloor("DuckDB", usable, configurator.sharedMemMB("duckdb"), duckdbFloorMB, indexEngineFloorMaxPct)
}

// GetConfigDuckDBMemoryLimit is DuckDB's memory limit in MB (duckdb_memory_limit of the
// MariaDB DuckDB engine): its buffer manager and its query memory, beyond which DuckDB
// spills to its temp directory. 0 when DuckDB is not loaded (duckdb tag), see duckdbMemoryMB.
func (configurator *Configurator) GetConfigDuckDBMemoryLimit() string {
	return strconv.FormatInt(configurator.duckdbMemoryMB(), 10)
}

// GetConfigDuckDBMaxThreads is DuckDB's thread count (duckdb_max_threads): prov-db-cpu-cores,
// at least 1. DuckDB's default is every core it sees, the host's in a container.
func (configurator *Configurator) GetConfigDuckDBMaxThreads() string {
	cores, err := strconv.ParseFloat(strings.TrimSpace(configurator.ClusterConfig.ProvCores), 64)
	if err != nil || cores < 1 {
		return "1"
	}
	return strconv.Itoa(int(cores))
}

// DuckDB spills to its temp directory (the datadir by default) beyond duckdb_memory_limit, and
// its own cap on that directory (duckdb_max_temp_directory_size, 0) is 90% of the free disk: a
// large join would fill the database's volume (F3). The configurator bounds it to
// duckdbTempDiskPct of prov-db-disk-size, the binary logs having theirs
// (prov-db-binlog-total-size-pct), never under duckdbTempMinMB.
const (
	duckdbTempDiskPct = 10
	duckdbTempMinMB   = 1024
)

// GetConfigDuckDBMaxTempDirectorySize is duckdb_max_temp_directory_size in MB: duckdbTempDiskPct
// of prov-db-disk-size, at least duckdbTempMinMB (also the value when the disk size is unknown).
func (configurator *Configurator) GetConfigDuckDBMaxTempDirectorySize() string {
	diskGB, err := config.ParseUnitMeasurementToInt("G,bytes,required", configurator.ClusterConfig.ProvDisk, true)
	mb := int64(diskGB) * 1024 * duckdbTempDiskPct / 100
	if err != nil || mb < duckdbTempMinMB {
		mb = duckdbTempMinMB
	}
	return strconv.FormatInt(mb, 10)
}

// The sized lines of the templates are written "#%%ENV:SVC_CONF_ENV_<ENGINE>_MEMORY%%<line>", as
// the S3 engine's connection lines (cluster_s3_engine.go): the placeholder is a line break when the
// engine has a share on this server (the "#" becomes an empty comment line, the setting a line of
// its own) and empty otherwise, so without the engine's share, and with a replication-manager that
// does not know the placeholder (it renders it empty), the line stays commented and the engine
// keeps its own sizing.

// GetConfigColumnstoreMemory is the line switch of the ColumnStore memory lines: on whenever the
// server loads ColumnStore, its floor applying without a share.
func (configurator *Configurator) GetConfigColumnstoreMemory() string {
	cache, um, _ := configurator.ColumnstoreMemoryMB()
	return configLineSwitch(cache > 0 || um > 0)
}

// GetConfigDuckDBMemory is the line switch of the DuckDB memory and thread lines.
func (configurator *Configurator) GetConfigDuckDBMemory() string {
	return configLineSwitch(configurator.duckdbMemoryMB() > 0)
}

// GetConfigDuckDBDisk is the line switch of the DuckDB temp directory cap: on whenever the server
// loads DuckDB (its db tag), share or not, since the disk is bounded whatever the memory sizing.
func (configurator *Configurator) GetConfigDuckDBDisk() string {
	return configLineSwitch(configurator.HaveTag(TypeDB, "duckdb"))
}

func configLineSwitch(on bool) string {
	if on {
		return "\n"
	}
	return ""
}

// roundDownMB rounds a part of a share down to a multiple of innodbChunkMB, floored at
// minEngineMemMB (a loaded engine never gets less).
func roundDownMB(mb int64) int64 {
	if mb -= mb % innodbChunkMB; mb > minEngineMemMB {
		return mb
	}
	return minEngineMemMB
}

// columnstoreEntrypointName is the ColumnStore entrypoint's name in the service's init directory
// (prov_engines_bundle.go columnstoreEntrypoint).
const columnstoreEntrypointName = "columnstore_entrypoint"

// writeColumnstoreEntrypoint writes the embedded ColumnStore entrypoint into dir (the config
// tarball's init directory), executable. A failure is logged: the server then starts without
// ColumnStore's processes and replication-manager reports the engine not loaded (WARN0369).
func writeColumnstoreEntrypoint(dir string, logger *logrus.Logger) {
	script, err := share.EmbededDbModuleFS.ReadFile("scripts/columnstore_entrypoint.sh")
	if err == nil {
		if err = os.MkdirAll(dir, 0775); err == nil {
			err = os.WriteFile(filepath.Join(dir, columnstoreEntrypointName), script, 0755)
		}
	}
	if err != nil && logger != nil {
		logger.Errorf("Failed to write the ColumnStore entrypoint: %s", err)
	}
}

// columnstoreThreadsName is the file of replication-manager's own ColumnStore settings (its
// threads, its disk aggregation and join) beside its entrypoint in the service's init directory: "<Section> <Key> <Value>" lines the entrypoint sets into
// Columnstore.xml (mcsSetConfig) at each start, before Columnstore.settings (the moduleset's,
// which may override them).
const columnstoreThreadsName = "columnstore_threads.settings"

// ColumnstoreThreadSettings are ColumnStore's thread settings for the server's allotted cores
// (prov-db-cpu-cores, at least 1), none when prov-db-columnstore-threads is off. ColumnStore
// sizes its block cache threads, its aggregation threads and buckets from the cores it sees:
// the host's in a container (128 on a test child's 16-core slot), so a 16-core server ran a
// 128-core plan and its cube queries used about 2 cores (a test child 03/12).
func (configurator *Configurator) ColumnstoreThreadSettings() []string {
	if !configurator.ClusterConfig.ProvDbColumnstoreThreads {
		return nil
	}
	n := 1
	if cores, err := strconv.ParseFloat(strings.TrimSpace(configurator.ClusterConfig.ProvCores), 64); err == nil && cores >= 1 {
		n = int(cores)
	}
	return []string{
		"DBBC NumThreads " + strconv.Itoa(n),
		"RowAggregation RowAggrThreads " + strconv.Itoa(n),
		"RowAggregation RowAggrBuckets " + strconv.Itoa(4*n),
	}
}

// columnstoreTempDir is ColumnStore's temporary file directory with disk aggregation: on the
// ColumnStore volume. Its default (/tmp/columnstore_tmp_files) is in the container's /tmp, a
// tmpfs of prov-db-docker-tmpfs-size (256 MB) counted in the container's memory: an aggregation
// spilled there fills the memory it leaves.
const columnstoreTempDir = "/var/lib/columnstore/tmp"

// ColumnstoreDiskSettings let an aggregation (prov-db-columnstore-disk-aggregation) or a join
// (prov-db-columnstore-disk-join) larger than ColumnStore's join and aggregation memory
// (TotalUmMemory) go on in temporary files under columnstoreTempDir; none with both switches off.
// ColumnStore's own is off for both (AllowDiskBasedAggregation, AllowDiskBasedJoin N): a GROUP BY
// of 21M customers in a 4 GB join memory sat at 0% CPU for 30 min with PrimProc holding 14.3 GB
// of a 16 GB container, and after it was killed PrimProc kept 14.6 GB and every query failed with
// MCS-2001 until a restart (a test child 07/12). Disk aggregation is off by default: a spilled
// GROUP BY of 21M groups returned wrong totals with no error (bench 12/2026).
func (configurator *Configurator) ColumnstoreDiskSettings() []string {
	agg, join := configurator.ClusterConfig.ProvDbColumnstoreDiskAggregation, configurator.ClusterConfig.ProvDbColumnstoreDiskJoin
	if !agg && !join {
		return nil
	}
	var lines []string
	if agg {
		lines = append(lines, "RowAggregation AllowDiskBasedAggregation Y")
	}
	if join {
		lines = append(lines, "HashJoin AllowDiskBasedJoin Y")
	}
	return append(lines, "SystemConfig SystemTempFileDir "+columnstoreTempDir)
}

// ColumnstoreSettings are the lines of replication-manager's ColumnStore settings file: the
// threads (ColumnstoreThreadSettings) and the disk aggregation (ColumnstoreDiskSettings).
func (configurator *Configurator) ColumnstoreSettings() []string {
	return append(configurator.ColumnstoreThreadSettings(), configurator.ColumnstoreDiskSettings()...)
}

// writeColumnstoreThreads writes replication-manager's ColumnStore settings (ColumnstoreSettings)
// into dir beside the entrypoint, or removes the file when there are none (every switch off:
// ColumnStore's own at the next start).
func (configurator *Configurator) writeColumnstoreThreads(dir string) {
	path := filepath.Join(dir, columnstoreThreadsName)
	lines := configurator.ColumnstoreSettings()
	var err error
	if len(lines) == 0 {
		if err = os.Remove(path); os.IsNotExist(err) {
			err = nil
		}
	} else if err = os.MkdirAll(dir, 0775); err == nil {
		err = os.WriteFile(path, []byte("# ColumnStore settings of replication-manager (prov-db-columnstore-threads, prov-db-columnstore-disk-aggregation, prov-db-columnstore-disk-join)\n"+strings.Join(lines, "\n")+"\n"), 0644)
	}
	if err != nil && configurator.Logger != nil {
		configurator.Logger.Errorf("Failed to write the ColumnStore settings: %s", err)
	}
}
