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
		if pcts[e.share] < 0 || !configurator.HaveDBTag(e.tag) {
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

// ColumnStore's share is its two memories, in ColumnStore's own ratio for a server that is
// both UM and PM (its documentation: block cache 50%, UM 25% of a dedicated host): two thirds
// the block cache of PrimProc (DBBC/NumBlocksPct, an absolute with a unit since MCOL-1847),
// one third the joins and aggregations of ExeMgr (HashJoin/TotalUmMemory), which is also each
// session's ceiling before a disk join (columnstore_um_mem_limit, in MB).

// GetConfigColumnstoreCacheSize is the ColumnStore block cache in MB (DBBC/NumBlocksPct),
// 0 when ColumnStore is not loaded (mcs tag) or has no share: ColumnStore's own then applies.
func (configurator *Configurator) GetConfigColumnstoreCacheSize() string {
	mb := configurator.sharedMemMB("columnstore")
	if mb == 0 {
		return "0"
	}
	return strconv.FormatInt(roundDownMB(mb*2/3), 10)
}

// GetConfigColumnstoreUMMemory is ColumnStore's join and aggregation memory in MB
// (HashJoin/TotalUmMemory, columnstore_um_mem_limit), 0 as GetConfigColumnstoreCacheSize.
func (configurator *Configurator) GetConfigColumnstoreUMMemory() string {
	mb := configurator.sharedMemMB("columnstore")
	if mb == 0 {
		return "0"
	}
	return strconv.FormatInt(roundDownMB(mb/3), 10)
}

// GetConfigDuckDBMemoryLimit is DuckDB's memory limit in MB (duckdb_memory_limit of the
// MariaDB DuckDB engine): its buffer manager and its query memory, beyond which DuckDB
// spills to its temp directory. 0 when DuckDB is not loaded (duckdb tag) or has no share.
func (configurator *Configurator) GetConfigDuckDBMemoryLimit() string {
	return strconv.FormatInt(configurator.sharedMemMB("duckdb"), 10)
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

// GetConfigColumnstoreMemory is the line switch of the ColumnStore memory lines.
func (configurator *Configurator) GetConfigColumnstoreMemory() string {
	return configLineSwitch(configurator.sharedMemMB("columnstore") > 0)
}

// GetConfigDuckDBMemory is the line switch of the DuckDB memory and thread lines.
func (configurator *Configurator) GetConfigDuckDBMemory() string {
	return configLineSwitch(configurator.sharedMemMB("duckdb") > 0)
}

// GetConfigDuckDBDisk is the line switch of the DuckDB temp directory cap: on whenever the server
// loads DuckDB (its db tag), share or not, since the disk is bounded whatever the memory sizing.
func (configurator *Configurator) GetConfigDuckDBDisk() string {
	return configLineSwitch(configurator.HaveDBTag("duckdb"))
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
