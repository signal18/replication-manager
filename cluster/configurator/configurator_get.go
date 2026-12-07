// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017 Signal 18 Cloud SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <stephane@signal18.io>
// This source code is licensed under the GNU General Public License, version 3.

package configurator

import (
	"hash/crc32"
	"strconv"
	"strings"

	"github.com/signal18/replication-manager/config"
	v3 "github.com/signal18/replication-manager/repmanv3"
)

func (configurator *Configurator) GetDBModuleTags() []*v3.Tag {
	tags := make([]*v3.Tag, 0, len(configurator.DBModule.Filtersets))
	for _, value := range configurator.DBModule.Filtersets {
		s := strings.Split(value.Name, ".")
		tags = append(tags, &v3.Tag{
			Id:       uint64(value.ID),
			Name:     s[len(s)-1],
			Category: s[len(s)-2],
		})
	}
	return tags
}

func (configurator *Configurator) GetDBModuleCategories() map[string]string {
	cats := make(map[string]string)
	for _, value := range configurator.DBModule.Filtersets {
		var t v3.Tag
		t.Id = uint64(value.ID)
		s := strings.Split(value.Name, ".")
		t.Name = s[len(s)-1]
		t.Category = s[len(s)-2]
		cats[t.Category] = t.Name
	}
	return cats
}

func (configurator *Configurator) GetDBTags() []string {
	return configurator.DBTags
}
func (configurator *Configurator) GetProxyTags() []string {
	return configurator.ProxyTags
}

func (configurator *Configurator) GetProxyModuleTags() []*v3.Tag {
	tags := make([]*v3.Tag, 0, len(configurator.ProxyModule.Filtersets))
	for _, value := range configurator.ProxyModule.Filtersets {
		s := strings.SplitAfter(value.Name, ".")
		tags = append(tags, &v3.Tag{
			Id:   uint64(value.ID),
			Name: s[len(s)-1],
		})
	}
	return tags
}

func (configurator *Configurator) GetConfigMaxConnections() string {
	return strconv.Itoa(configurator.ClusterConfig.ProvMaxConnections)
}

func (configurator *Configurator) GetConfigExpireLogDays() string {
	return strconv.Itoa(configurator.ClusterConfig.ProvExpireLogDays)
}

// MinBinlogTotalSize is the floor of max_binlog_total_size, and its value while a restore with the
// binary log on runs (#2124): two binlogs of the default 1G max_binlog_size.
const MinBinlogTotalSize int64 = 2 * 1024 * 1024 * 1024

// GetConfigMaxBinlogTotalSize is max_binlog_total_size in bytes: prov-db-binlog-total-size-pct of
// prov-db-disk-size, never under MinBinlogTotalSize. The binary logs are bounded by the plan, not
// only by expire_logs_days.
func (configurator *Configurator) GetConfigMaxBinlogTotalSize() string {
	diskGB, err := config.ParseUnitMeasurementToInt("G,bytes,required", configurator.ClusterConfig.ProvDisk, true)
	size := int64(diskGB) * 1024 * 1024 * 1024 * int64(configurator.ClusterConfig.ProvBinlogTotalSizePct) / 100
	if err != nil || size < MinBinlogTotalSize {
		size = MinBinlogTotalSize
	}
	return strconv.FormatInt(size, 10)
}

func (configurator *Configurator) GetConfigRelaySpaceLimit() string {
	return strconv.Itoa(10 * 1024 * 1024)
}

func (configurator *Configurator) GetConfigReplicationDomain(ClusterName string) string {
	// Multi source need differnt domain id
	if configurator.ClusterConfig.MasterConn != "" && configurator.ClusterConfig.ProvDomain == "0" {
		return ReplicationDomainOfName(ClusterName)
	}
	return configurator.ClusterConfig.ProvDomain
}

// ReplicationDomainOfName is the GTID domain id of a cluster from its name (a cluster name is
// unique): the one rule, for a cluster without an explicit prov-db-domain and for the clusters
// create-child and create-staging build, so that each cluster's writes keep their own domain
// whatever the clusters it is later linked to.
func ReplicationDomainOfName(clusterName string) string {
	crcTable := crc32.MakeTable(0xD5828281)
	return strconv.FormatUint(uint64(crc32.Checksum([]byte(clusterName), crcTable)), 10)
}

// getUsableMemoryMB returns the total prov-db-memory in MB. Every share in
// prov-db-memory-shared-pct is a percentage of this total (single reference,
// so the shares — caches + threads + pfs + fscache — sum below 100, the
// remainder being free margin). The "fscache" share is not an engine cache and
// is not read here: it is held out simply by the engine caches summing to less
// than 100, leaving that fraction for the reclaimable FS page cache (chiefly
// the redo log page cache, redo capped at BP/4, plus binlogs, data reads and
// the tmpfs). This replaced the old fixed 2048MB reserve, absurd at both ends
// (negative on a 768MB instance, 0.4% on 512GB). The FS cache is not lost
// memory: the kernel evicts clean pages before any OOM — the anti-spike
// cushion, since the containers run swap-disabled.
func (configurator *Configurator) getUsableMemoryMB() (int64, error) {
	memMB, err := config.ParseUnitMeasurementToInt("M,bytes,required", configurator.ClusterConfig.ProvMem, true)
	if err != nil {
		return 0, err
	}
	return int64(memMB), nil
}

// minEngineMemMB is the floor for any allocated storage-engine buffer, in MB.
// Below this an engine can drop under its own startup minimum — e.g. InnoDB with
// a 16K page size refuses to start with innodb_buffer_pool_size under 6 MiB — which
// is exactly how a small/misresolved prov-db-memory produced innodb_buffer_pool_size=0M
// and stopped the DB from booting. Every engine that is allocated memory gets at least this.
const minEngineMemMB int64 = 128

// largestPow2LE returns the largest power of two not exceeding n (0 for n < 1).
// All generated buffer sizes are rounded down to a power of two: clean,
// predictable values, and the round-down also trims memory (safer under a cap).
func largestPow2LE(n int64) int64 {
	if n < 1 {
		return 0
	}
	p := int64(1)
	for p*2 <= n {
		p *= 2
	}
	return p
}

// engineMemMB returns an engine buffer size in MB from the usable memory and the
// engine's shared-memory percentage, rounded down to a power of two. An enabled
// engine (pct > 0) never gets less than minEngineMemMB; a disabled engine
// (pct <= 0) stays at 0 (so we never silently turn on an engine, e.g. the query
// cache, that is meant to be off).
func engineMemMB(usableMB, pct int64) int64 {
	if pct <= 0 {
		return 0
	}
	if v := largestPow2LE(usableMB * pct / 100); v > minEngineMemMB {
		return v
	}
	return minEngineMemMB
}

// innodbChunkMB is InnoDB's default innodb_buffer_pool_chunk_size: the buffer pool is
// allocated and resized in these units. It assumes the defaults: with another chunk
// size or several buffer pool instances, InnoDB itself rounds the pool up to a multiple
// of chunk size x instances.
const innodbChunkMB int64 = 128

// innodbBufferPoolMB is the buffer pool share of the usable memory rounded down to a
// multiple of innodbChunkMB, not to a power of two like the other engine buffers
// (#1950): with innodb_flush_method=O_DIRECT InnoDB data never goes through the page
// cache, so what a power-of-two round-down drops (16 GB at 45%: 7372 MB -> 4096) is
// lost for InnoDB, while a chunk multiple keeps the plan's share (-> 7296). Floor and
// disabled engine as engineMemMB.
func innodbBufferPoolMB(usableMB, pct int64) int64 {
	return chunkMemMB(usableMB, pct)
}

// chunkMemMB is a share of the usable memory rounded down to a multiple of innodbChunkMB:
// InnoDB's buffer pool, and the analytic engines' memories (ColumnStore, DuckDB), which a
// power-of-two round-down would cut by up to half. Floor and disabled engine as engineMemMB.
func chunkMemMB(usableMB, pct int64) int64 {
	if pct <= 0 {
		return 0
	}
	v := usableMB * pct / 100
	if v -= v % innodbChunkMB; v > minEngineMemMB {
		return v
	}
	return minEngineMemMB
}

func (configurator *Configurator) GetConfigInnoDBBPSize() string {
	usable, err := configurator.getUsableMemoryMB()
	if err != nil {
		return strconv.FormatInt(minEngineMemMB, 10)
	}
	sharedmempcts, _ := configurator.memoryPctShared()
	return strconv.FormatInt(innodbBufferPoolMB(usable, int64(sharedmempcts["innodb"])), 10)
}

func (configurator *Configurator) GetConfigMyISAMKeyBufferSize() string {
	usable, err := configurator.getUsableMemoryMB()
	if err != nil {
		return strconv.FormatInt(minEngineMemMB, 10)
	}
	sharedmempcts, _ := configurator.memoryPctShared()
	return strconv.FormatInt(engineMemMB(usable, int64(sharedmempcts["myisam"])), 10)
}

func (configurator *Configurator) GetConfigTokuDBBufferSize() string {
	usable, err := configurator.getUsableMemoryMB()
	if err != nil {
		return strconv.FormatInt(minEngineMemMB, 10)
	}
	sharedmempcts, _ := configurator.memoryPctShared()
	return strconv.FormatInt(engineMemMB(usable, int64(sharedmempcts["tokudb"])), 10)
}

func (configurator *Configurator) GetConfigQueryCacheSize() string {
	usable, err := configurator.getUsableMemoryMB()
	if err != nil {
		return strconv.FormatInt(minEngineMemMB, 10)
	}
	sharedmempcts, _ := configurator.memoryPctShared()
	return strconv.FormatInt(engineMemMB(usable, int64(sharedmempcts["querycache"])), 10)
}

// GetConfigAriaCacheSize is aria_pagecache_buffer_size in MB: the "aria" share, never below the
// floor of the internal temporary tables (ariaPagecacheMB).
func (configurator *Configurator) GetConfigAriaCacheSize() string {
	usable, err := configurator.getUsableMemoryMB()
	if err != nil {
		return strconv.FormatInt(minEngineMemMB, 10)
	}
	return strconv.FormatInt(configurator.ariaPagecacheMB(usable), 10)
}

// GetConfigAriaCacheSegments is aria_pagecache_segments: one segment per core of the database
// (prov-db-cpu-cores), at most 64 and never under 128 MB of the Aria page cache per segment, 1 at the
// least. One segment (the default) is one mutex for every Aria writer: 16 writers filling their
// tables at once spun on it with the whole 4 GB cache dirty, 97k rows/s in all (a test host, 07/12).
func (configurator *Configurator) GetConfigAriaCacheSegments() string {
	cache, err := strconv.ParseInt(configurator.GetConfigAriaCacheSize(), 10, 64)
	if err != nil || cache <= 0 {
		return "1"
	}
	return strconv.FormatInt(ariaCacheSegments(cache, configurator.ClusterConfig.ProvCores), 10)
}

// ariaCacheSegments is GetConfigAriaCacheSegments for an Aria page cache of cacheMB and cores.
func ariaCacheSegments(cacheMB int64, cores string) int64 {
	n := int64(1)
	if c, err := strconv.ParseFloat(strings.TrimSpace(cores), 64); err == nil && c >= 1 {
		n = int64(c)
	}
	return max(1, min(n, 64, cacheMB/128))
}

func (configurator *Configurator) GetConfigS3CacheSize() string {
	usable, err := configurator.getUsableMemoryMB()
	if err != nil {
		return strconv.FormatInt(minEngineMemMB, 10)
	}
	sharedmempcts, _ := configurator.memoryPctShared()
	return strconv.FormatInt(engineMemMB(usable, int64(sharedmempcts["s3"])), 10)
}

func (configurator *Configurator) GetConfigRocksDBCacheSize() string {
	usable, err := configurator.getUsableMemoryMB()
	if err != nil {
		return strconv.FormatInt(minEngineMemMB, 10)
	}
	sharedmempcts, _ := configurator.memoryPctShared()
	return strconv.FormatInt(engineMemMB(usable, int64(sharedmempcts["rocksdb"])), 10)
}

// TidesDB (enginetidesdb ruleset, #2001). The block cache is the "tidesdb" share of
// prov-db-memory-shared-pct, like RocksDB's; the shared memtable write buffer a quarter
// of it, kept between 64 and 256 MB (the plugin defaults to 256 MB, too much on a small
// node); the LSM background threads from prov-db-cpu-cores: flush cores/4 (at least 1),
// compaction cores/2 (at least 2, compaction being the main background cost).
const (
	tidesDBWriteBufferMinMB = 64
	tidesDBWriteBufferMaxMB = 256
)

func (configurator *Configurator) GetConfigTidesDBCacheSize() string {
	usable, err := configurator.getUsableMemoryMB()
	if err != nil {
		return strconv.FormatInt(minEngineMemMB, 10)
	}
	sharedmempcts, _ := configurator.memoryPctShared()
	return strconv.FormatInt(engineMemMB(usable, int64(sharedmempcts["tidesdb"])), 10)
}

func (configurator *Configurator) GetConfigTidesDBWriteBufferSize() string {
	cacheMB, _ := strconv.ParseInt(configurator.GetConfigTidesDBCacheSize(), 10, 64)
	wb := cacheMB / 4
	if wb < tidesDBWriteBufferMinMB {
		wb = tidesDBWriteBufferMinMB
	}
	if wb > tidesDBWriteBufferMaxMB {
		wb = tidesDBWriteBufferMaxMB
	}
	return strconv.FormatInt(wb, 10)
}

func (configurator *Configurator) tidesDBCores() int {
	cores, err := strconv.ParseFloat(strings.TrimSpace(configurator.ClusterConfig.ProvCores), 64)
	if err != nil || cores < 1 {
		return 1
	}
	return int(cores)
}

func (configurator *Configurator) GetConfigTidesDBFlushThreads() string {
	n := configurator.tidesDBCores() / 4
	if n < 1 {
		n = 1
	}
	return strconv.Itoa(n)
}

func (configurator *Configurator) GetConfigTidesDBCompactionThreads() string {
	n := configurator.tidesDBCores() / 2
	if n < 2 {
		n = 2
	}
	return strconv.Itoa(n)
}

// sessionMemFloorMB is the minimum per-session memory ceiling. Below this even
// ordinary queries (their sort/join/tmp buffers) would fail; on a small VM the
// cap still protects the instance because a single runaway session is stopped
// before it OOM-kills the whole container.
const sessionMemFloorMB int64 = 64

// GetConfigMaxSessionMemUsedMB returns the per-session memory ceiling
// (MariaDB max_session_mem_used) in MB, driven by the "threads" share of
// prov-db-memory-shared-pct so it resizes with prov-db-memory / the DBU — the
// same percentage model as every engine buffer. It is the native MariaDB safety
// net for small VMs (#1749 item 3): a session that exceeds it is errored instead
// of OOM-killing the whole instance, without having to rescale every per-thread
// buffer. A "threads" share of 0 disables the cap (returns 0 -> the template
// emits MariaDB's unlimited default), so it has its own off-switch.
func (configurator *Configurator) GetConfigMaxSessionMemUsedMB() int64 {
	usable, err := configurator.getUsableMemoryMB()
	if err != nil {
		return 0
	}
	sharedmempcts, _ := configurator.memoryPctShared()
	pct := int64(sharedmempcts["threads"])
	if pct <= 0 {
		return 0 // disabled -> unlimited
	}
	if v := largestPow2LE(usable * pct / 100); v > sessionMemFloorMB {
		return v
	}
	return sessionMemFloorMB
}

// getThreadBudgetMB is the memory bucket for per-thread/session buffers: the
// "threads" share of prov-db-memory-shared-pct. The threaded buffers below split
// it via prov-db-memory-threaded-pct (tmp/join/sort).
func (configurator *Configurator) getThreadBudgetMB() int64 {
	usable, err := configurator.getUsableMemoryMB()
	if err != nil {
		return 0
	}
	sharedmempcts, _ := configurator.memoryPctShared()
	return usable * int64(sharedmempcts["threads"]) / 100
}

// threadedBufferMB sizes one per-thread buffer from the thread budget and its
// prov-db-memory-threaded-pct share, rounded down to a power of two, floored.
func (configurator *Configurator) threadedBufferMB(key string, floorMB int64) int64 {
	threadedpcts, _ := configurator.ClusterConfig.GetMemoryPctThreaded()
	if v := largestPow2LE(configurator.getThreadBudgetMB() * int64(threadedpcts[key]) / 100); v > floorMB {
		return v
	}
	return floorMB
}

// GetConfigTmpTableSize is the per-thread in-memory temp table size (also used for
// max_heap_table_size), sized from the "tmp" threaded share. MB.
func (configurator *Configurator) GetConfigTmpTableSize() string {
	return strconv.FormatInt(configurator.threadedBufferMB("tmp", 16), 10)
}

// GetConfigJoinBufferSize is the per-join per-thread buffer, from the "join" share. MB.
func (configurator *Configurator) GetConfigJoinBufferSize() string {
	return strconv.FormatInt(configurator.threadedBufferMB("join", 1), 10)
}

// GetConfigJoinBufferSpaceLimit caps the total join-buffer memory per query
// (MariaDB only). Sized at several single join buffers, hard-capped at 1G. MB.
func (configurator *Configurator) GetConfigJoinBufferSpaceLimit() string {
	v := configurator.threadedBufferMB("join", 1) * 8
	if v > 1024 {
		v = 1024
	}
	return strconv.FormatInt(v, 10)
}

// GetConfigMRRBufferSize is the Multi-Range Read buffer (MariaDB), used by
// Batched Key Access for modern INDEXED joins — the buffer that effectively
// replaces join_buffer_size (which now only serves index-less joins). Sized from
// the same "join" threaded share. MB.
func (configurator *Configurator) GetConfigMRRBufferSize() string {
	return strconv.FormatInt(configurator.threadedBufferMB("join", 1), 10)
}

// GetConfigPFSMemoryMB returns the memory share budgeted to the Performance
// Schema, from the "pfs" entry of prov-db-memory-shared-pct (default 5 when
// absent; pfs:0 disables the budget so MariaDB defaults stay untouched).
func (configurator *Configurator) GetConfigPFSMemoryMB() int64 {
	usable, err := configurator.getUsableMemoryMB()
	if err != nil {
		return 0
	}
	sharedmempcts, _ := configurator.memoryPctShared()
	pct, ok := sharedmempcts["pfs"]
	if !ok {
		pct = 5
	}
	if pct <= 0 {
		return 0
	}
	return usable * int64(pct) / 100
}

// GetConfigPFSDigestLength derives performance_schema_max_{digest,digest_text,
// sql_text}_length from the PFS memory budget. The fixed 16384 capture sizing
// was measured to make P_S preallocate ~727MB at init (history_long consumers
// with 1000 connections) and OOM small cgroups before InnoDB init (#1749); it
// is only emitted when the budget affords it, with the MariaDB default (1024)
// below and an intermediate tier in between.
func (configurator *Configurator) GetConfigPFSDigestLength() string {
	budget := configurator.GetConfigPFSMemoryMB()
	switch {
	case budget >= 768:
		return "16384"
	case budget >= 192:
		return "4096"
	default:
		return "1024"
	}
}

func (configurator *Configurator) GetConfigMyISAMKeyBufferSegements() string {
	value, err := strconv.ParseInt(configurator.GetConfigMyISAMKeyBufferSize(), 10, 64)
	if err != nil {
		return "1"
	}
	value = value/8000 + 1
	s10 := strconv.FormatInt(value, 10)
	return s10
}

func (configurator *Configurator) GetConfigInnoDBIOCapacity() string {
	value, err := strconv.ParseInt(configurator.ClusterConfig.ProvIops, 10, 64)
	if err != nil {
		return "100"
	}
	value = value / 3
	s10 := strconv.FormatInt(value, 10)
	return s10
}

func (configurator *Configurator) GetConfigInnoDBIOCapacityMax() string {
	value, err := strconv.ParseInt(configurator.ClusterConfig.ProvIops, 10, 64)
	if err != nil {
		return "200"
	}
	s10 := strconv.FormatInt(value, 10)
	return s10
}

func (configurator *Configurator) GetConfigInnoDBMaxDirtyPagePct() string {
	/*	mem, err := strconv.ParseInt(cluster.GetConfigInnoDBBPSize(), 10, 64)
		if err != nil {
			return "20"
		}
		//Compute the ration of memory compare to  a G
		//	value := mem/1000

	*/
	value := int64(40)
	s10 := strconv.FormatInt(value, 10)
	return s10
}

func (configurator *Configurator) GetConfigInnoDBMaxDirtyPagePctLwm() string {
	value := int64(20)
	s10 := strconv.FormatInt(value, 10)
	return s10
}

// redoFloorMB/redoCapMB bound the redo size in MB, both powers of two. The old
// 1024MB floor produced a redo larger than the whole memory cgroup on small
// prov-db-memory instances, making crash recovery unaffordable (#1749).
const redoFloorMB int64 = 128
const redoCapMB int64 = 16384

// redoPow2MB is largestPow2LE clamped to [redoFloorMB, redoCapMB].
func redoPow2MB(n int64) int64 {
	p := largestPow2LE(n)
	if p < redoFloorMB {
		p = redoFloorMB
	}
	if p > redoCapMB {
		p = redoCapMB
	}
	return p
}

// GetConfigInnoDBLogFileSize sizes the redo at a power of two around a quarter
// of the InnoDB buffer pool (BP/4): BP/2 over-allocated the redo (up to 8GB on
// a 32GB instance), and modern MariaDB/MySQL flushing no longer needs a redo
// half the buffer pool. Floor 128MB, cap 16GB; the smallredolog tag forces the
// floor.
func (configurator *Configurator) GetConfigInnoDBLogFileSize() string {
	//result in MB
	if configurator.HaveDBTag("smallredolog") {
		return strconv.FormatInt(redoFloorMB, 10)
	}
	bp, err := strconv.ParseInt(configurator.GetConfigInnoDBBPSize(), 10, 64)
	if err != nil {
		return strconv.FormatInt(redoFloorMB, 10)
	}
	return strconv.FormatInt(redoPow2MB(bp/4), 10)
}

func (configurator *Configurator) GetConfigInnoDBLogBufferSize() string {
	//result in MB
	value := int64(16)
	s10 := strconv.FormatInt(value, 10)
	return s10
}

// GetConfigInnoDBBPInstances configure BP/8G of the ConfigMemory in Megabyte
func (configurator *Configurator) GetConfigInnoDBBPInstances() string {
	value, err := strconv.ParseInt(configurator.GetConfigInnoDBBPSize(), 10, 64)
	if err != nil {
		return "1"
	}
	value = value/8000 + 1
	s10 := strconv.FormatInt(value, 10)
	return s10
}

func (configurator *Configurator) GetConfigInnoDBWriteIoThreads() string {
	iopsLatency, err := strconv.ParseFloat(configurator.ClusterConfig.ProvIopsLatency, 64)
	if err != nil {
		return "4"
	}
	iops, err := strconv.ParseFloat(configurator.ClusterConfig.ProvIops, 64)
	if err != nil {
		return "4"
	}
	nbthreads := int(iopsLatency * iops)
	return strconv.Itoa(clampInnoDBIoThreads(nbthreads))
}

// innoDBMaxIoThreads is MariaDB/MySQL's hard maximum for innodb_read_io_threads and
// innodb_write_io_threads (valid range 1..64). A value above it makes the live
// SET GLOBAL fail out of range -- which is exactly what a large plan would produce
// (e.g. > 32 DBU of IOPS via Little's-law sizing, or a > 64-core config).
const innoDBMaxIoThreads = 64

// innoDBMinIoThreads is the floor of innodb_read_io_threads and innodb_write_io_threads: they are
// asynchronous IO threads, not cores; on a small plan the formulas gave 1 or 2 and a restore or a
// flush burst ran far slower than with 4 (#2124).
const innoDBMinIoThreads = 4

// clampInnoDBIoThreads clamps an innodb io-thread count to [innoDBMinIoThreads, 64].
func clampInnoDBIoThreads(n int) int {
	if n < innoDBMinIoThreads {
		return innoDBMinIoThreads
	}
	if n > innoDBMaxIoThreads {
		return innoDBMaxIoThreads
	}
	return n
}

func (configurator *Configurator) GetConfigInnoDBReadIoThreads() string {
	cores, err := strconv.ParseFloat(strings.TrimSpace(configurator.ClusterConfig.ProvCores), 64)
	if err != nil {
		return "1"
	}
	return strconv.Itoa(clampInnoDBIoThreads(int(cores)))
}

func (configurator *Configurator) GetConfigInnoDBPurgeThreads() string {
	return "4"
}

// GetConfigThreadPoolSize sizes the thread pool to the DB's cpu-core allocation
// (prov-db-cpu-cores). With thread_handling=pool-of-threads, MariaDB otherwise
// defaults thread_pool_size to the HOST core count (sysconf _SC_NPROCESSORS_ONLN,
// which is NOT cgroup-aware), oversizing the pool in a cpu-limited container.
// thread_pool_size is a dynamic GLOBAL, so it is applied live on a CPU resize.
// IsSemiSync reports whether the cluster replicates semi-synchronously for the sizing
// rules: enforced by force-slave-semisync, declared by the configurator tag "semisync"
// (prov-db-tags, also set by ConfigDiscovery from RPL_SEMI_SYNC_MASTER_ENABLED), or
// observed live on the servers (observed = what the monitor tracks, Cluster.HasSemiSyncObserved).
// belair ran semi-sync from its compliance configuration with the flag off and got a pool
// sized for asynchronous replication (2026-10-07, #1902).
func (configurator *Configurator) IsSemiSync(observed bool) bool {
	return configurator.ClusterConfig.ForceSlaveSemisync || configurator.HaveDBTag("semisync") || observed
}

// GetConfigThreadPoolSize is thread_pool_size for pool-of-threads: one group per core,
// four per core under semi-synchronous replication (IsSemiSync: flag, tag or observed).
// A group whose thread waits for the replica's acknowledgment (2.8 ms per commit measured)
// blocks its lane until the stall limit, so one group per core serializes the commits:
// 16 clients on a 1-core cgroup gave 114 tps at 1 group, 329 at 2, 334 at 4 and 147 at 8
// (the groups then contend for the core and the acknowledgment itself slows down) --
// mahebourg, 2026-10-06.
func (configurator *Configurator) GetConfigThreadPoolSize(semiSyncObserved bool) string {
	cores, err := strconv.ParseFloat(strings.TrimSpace(configurator.ClusterConfig.ProvCores), 64)
	if err != nil || cores < 1 {
		cores = 1
	}
	size := int(cores)
	if configurator.IsSemiSync(semiSyncObserved) {
		size = int(cores * 4)
	}
	return strconv.Itoa(size)
}

func (configurator *Configurator) GetConfigInnoDBLruFlushSize() string {
	return "1024"
}

func (configurator *Configurator) GetConfigDBCores() string {
	return configurator.ClusterConfig.ProvCores
}

func (configurator *Configurator) GetConfigDBMemory() string {
	return configurator.ClusterConfig.ProvMem
}

func (configurator *Configurator) GetConfigDBDisk() string {
	return configurator.ClusterConfig.ProvDisk
}

func (configurator *Configurator) GetConfigDBDiskIOPS() string {
	return configurator.ClusterConfig.ProvIops
}

func (configurator *Configurator) GetConfigDBMaxConnections() int {
	return configurator.ClusterConfig.ProvMaxConnections
}

func (configurator *Configurator) GetConfigProxyTags() string {
	return strings.Join(configurator.ProxyTags, ",")
}

func (configurator *Configurator) GetConfigDBTags() string {
	return strings.Join(configurator.DBTags, ",")
}

// GetConfigDBReplicationParallelThreads is slave_parallel_threads for the templates
// (SVC_CONF_ENV_SLAVE_PARALLEL_THREADS): concurrency, never derived from the cores.
func (configurator *Configurator) GetConfigDBReplicationParallelThreads() int {
	if configurator.ClusterConfig.ProvReplicationParallelThreads <= 0 {
		return 32
	}
	return configurator.ClusterConfig.ProvReplicationParallelThreads
}

// GetConfigDBReplicationDomainParallelThreads is slave_domain_parallel_threads for the
// templates (SVC_CONF_ENV_SLAVE_DOMAIN_PARALLEL_THREADS); 0 = no per-domain cap.
func (configurator *Configurator) GetConfigDBReplicationDomainParallelThreads() int {
	if configurator.ClusterConfig.ProvReplicationDomainParallelThreads < 0 {
		return 0
	}
	return configurator.ClusterConfig.ProvReplicationDomainParallelThreads
}

func (configurator *Configurator) GetConfigDBExpireLogDays() int {

	return configurator.ClusterConfig.ProvExpireLogDays
}

func (configurator *Configurator) GetConfigProxyCores() string {
	return configurator.ClusterConfig.ProvProxCores
}

func (configurator *Configurator) GetProxyMemorySize() string {
	return configurator.ClusterConfig.ProvProxMem
}

func (configurator *Configurator) GetProxyDiskSize() string {
	return configurator.ClusterConfig.ProvProxDisk
}

func (configurator *Configurator) GetSshStartDBScript() string {
	dbtype := "mariadb"
	if configurator.ClusterConfig.OnPremiseSSHStartDbScript != "" {
		return configurator.ClusterConfig.OnPremiseSSHStartDbScript
	}
	if configurator.HaveDBTag("rpm") {
		return configurator.ClusterConfig.HttpRoot + "/static/configurator/onpremise/repository/redhat/" + dbtype + "/start"
	}
	if configurator.HaveDBTag("package") {
		return configurator.ClusterConfig.HttpRoot + "/static/configurator/onpremise/package/linux/" + dbtype + "/start"
	}
	return configurator.ClusterConfig.HttpRoot + "/static/configurator/onpremise/repository/debian/" + dbtype + "/start"
}

// GetActiveDBOsFamily returns the OS family (apt/yum) matching the cluster's active DB tags.
func (configurator *Configurator) GetActiveDBOsFamily() *DBOsFamily {
	if configurator.DBDistributions == nil {
		return nil
	}
	return configurator.DBDistributions.GetOsFamily(configurator.HaveDBTag)
}

// GetActiveDBDeployMethod returns the deploy method (docker/tarball/repository) matching the cluster's active DB tags.
// For container orchestrators (OpenSVC, K8S), defaults to docker even without an explicit docker tag.
func (configurator *Configurator) GetActiveDBDeployMethod() *DBDeployMethod {
	if configurator.DBDistributions == nil {
		return nil
	}
	dm := configurator.DBDistributions.GetDeployMethod(configurator.HaveDBTag)
	// If no explicit deploy tag matched and the orchestrator is container-based,
	// the default should be docker, not repository.
	if dm != nil && dm.Filter == "" && isContainerOrchestrator(configurator.ClusterConfig.ProvOrchestrator) {
		if dockerDM := configurator.DBDistributions.GetDeployMethodByType("docker"); dockerDM != nil {
			return dockerDM
		}
	}
	return dm
}

func (configurator *Configurator) GetSshUpgradeDBScript() string {
	dbtype := "mariadb"
	if configurator.ClusterConfig.OnPremiseSSHUpgradeDbScript != "" {
		return configurator.ClusterConfig.OnPremiseSSHUpgradeDbScript
	}
	if configurator.HaveDBTag("rpm") {
		return configurator.ClusterConfig.HttpRoot + "/static/configurator/onpremise/repository/redhat/" + dbtype + "/upgrade"
	}
	if configurator.HaveDBTag("package") {
		return configurator.ClusterConfig.HttpRoot + "/static/configurator/onpremise/package/linux/" + dbtype + "/upgrade"
	}
	return configurator.ClusterConfig.HttpRoot + "/static/configurator/onpremise/repository/debian/" + dbtype + "/upgrade"
}
