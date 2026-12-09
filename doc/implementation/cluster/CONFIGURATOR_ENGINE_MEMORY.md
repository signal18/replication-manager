# InnoDB, ColumnStore, DuckDB and S3 in one database server: the memory split

One MariaDB database service can carry ColumnStore, S3 and DuckDB with InnoDB: the official image
with the db tags `mcs,s3,duckdb`, the three engines fetched by the engines bundle
([ENGINES_BUNDLE.md](ENGINES_BUNDLE.md), ColumnStore with CMAPI), or our image
`signal18/mariadb-columnstore:<release>`, which ships ColumnStore. The configurator sizes every engine from the same
`prov-db-memory`, so that they share the container without an OOM.

## The problem

ColumnStore and DuckDB allocate memory of their own, outside every MariaDB buffer:

| Engine | Memory | Its default |
|---|---|---|
| ColumnStore | block cache (PrimProc, `Columnstore.xml` `DBBC/NumBlocksPct`) | 20% of the cgroup |
| ColumnStore | joins and aggregations (ExeMgr, `HashJoin/TotalUmMemory`) | 65% of the cgroup |
| DuckDB | buffer manager and query memory (`duckdb_memory_limit`, bytes) | the current plugin: 1 GB when 0; earlier ones: 80% of the RAM DuckDB detects (it OOM-killed a dev host) |

Next to an InnoDB buffer pool of 45%, ColumnStore's 85% or DuckDB's 80% is an OOM.

## The rule

`prov-db-memory-shared-pct` has two more shares, `columnstore` and `duckdb` (T19: the engine's
name, as `rocksdb`, `tidesdb`, `s3`). Default:
`threads:10,innodb:45,myisam:4,aria:8,rocksdb:1,tokudb:0,s3:1,archive:1,querycache:0,tidesdb:1,pfs:4,fscache:20,columnstore:20,duckdb:10`.

- **A share counts only when the engine is loaded**: `columnstore` with the db tag `mcs`, `duckdb`
  with the db tag `duckdb`. Without the tag the share is 0.
- **It is taken from InnoDB's share**: InnoDB's effective share is `innodb` minus the loaded
  analytic shares. The sum of the shares is therefore the same with or without the analytic
  engines: `fscache` (20) and the free margin stay what the plan made them.
- **InnoDB keeps 10% at least** (`innodbMinSharePct`: it holds the system tables, the
  replication state and the OLTP tables). Analytic shares that would take it lower are scaled
  down together, in proportion.
- A setting written before the two shares (an explicit `prov-db-memory-shared-pct` without them)
  gives them 0: nothing changes for that cluster, and the engines keep their own sizing (the
  template lines stay commented, below).

`memoryPctShared` (`cluster/configurator/configurator_engine_mem.go`) applies it; every getter of
a shared buffer reads it, never the raw setting.

Each engine's memory is its share of the usable memory rounded down to a multiple of 128 MB
(`chunkMemMB`, InnoDB's buffer pool rule, #1950): a power-of-two round-down would cut up to half.

- **ColumnStore**: two thirds block cache, one third joins and aggregations (ColumnStore's own
  ratio for a node that is both UM and PM: block cache 50%, UM 25%). The join part is also each
  session's ceiling before a disk join (`columnstore_um_mem_limit`, MB).
- **DuckDB**: the whole share is `duckdb_memory_limit` (DuckDB spills to its temp directory beyond
  it); `duckdb_max_threads` is `prov-db-cpu-cores` (DuckDB's default is every core it sees, the
  host's in a container).

Default split at 16 GB (`prov-db-memory` 16384 MB), tags `innodb,mcs,duckdb,s3`:

| Share | % | MB rendered |
|---|---|---|
| InnoDB buffer pool | 15 (45 - 20 - 10) | 2432 |
| ColumnStore block cache | 20 x 2/3 | 2048 |
| ColumnStore joins/aggregations | 20 x 1/3 | 1024 |
| DuckDB | 10 | 1536 |
| threads (sessions) | 10 | 1638 budget |
| Aria, MyISAM, PFS, S3, archive, TidesDB, RocksDB | 8, 4, 4, 1, 1, 1, 1 | 1024, 512, 655, 128, ... |
| fscache (page cache, binlogs, tmpfs) | 20 | not allocated |
| free margin | 5 | |

Without `mcs` and `duckdb` the same server keeps InnoDB at 45% (7296 MB). With ColumnStore alone
InnoDB is 25% (4096 MB), with DuckDB alone 35% (5632 MB). An analytic server that holds little
OLTP data moves more to the engines by setting the shares (`innodb:45,columnstore:25,duckdb:10`
leaves InnoDB its minimum 10%).

## The Aria page cache floor (04/12)

Aria holds every internal on-disk temporary table (`aria_used_for_temp_tables`): a GROUP BY or a
DISTINCT that outgrows `tmp_table_size` goes on in an Aria table read through
`aria_pagecache_buffer_size`. The "aria" share can be small (1%: 128 MB at 16 GB) and a 21M-group
cube on a test child then took 4000 s instead of about 400. So `aria_pagecache_buffer_size` is
never below a floor, whatever the shares say (a share of 0 included: the temporary tables exist
without any Aria table): max(2 x `tmp_table_size`, 1 GB), capped at 25% of `prov-db-memory`
(rounded down to a power of two like the engine buffers), never under the 128 MB engine floor
(`ariaFloorMB`, `ariaPagecacheMB` in `configurator_engine_mem.go`). A share above the floor is
kept. When the floor applies, replication-manager logs it once per value (the share it replaced,
`tmp_table_size`, the memory). The floor is outside the shares: on a 16 GB server with an Aria
share of 1% it adds about 2 GB to the plan; the free margin (fscache) is what pays for it.

## The index engine floors (09/12)

An engine that can hold a CDC index on the server (ColumnStore with the `mcs` tag, DuckDB with
`duckdb`, MyRocks with `myrocks`) never gets less memory than its queries and its index apply need,
whatever the shares: a MyRocks profile (1% for every other engine) gave a 16 GB server's ColumnStore
128 MB for each of its memories and every ColumnStore query failed with MCS-2001, the apply of its
index included; 1 GB each was still too little. Floors: ColumnStore 2 GB block cache and 2 GB join
and aggregation memory, DuckDB 1 GB, MyRocks block cache 512 MB (`indexEngineFloor` in
`configurator_engine_mem.go`). Each is capped at 25% of `prov-db-memory` (each ColumnStore part
included), rounded down to a power of two.
A share above the floor is kept; a share of 0 on a loaded engine gets the floor (its sized lines are
then on). An absolute ColumnStore size (`prov-db-columnstore-*-mb`) and a preserved variable are the
operator's and are kept. The floors are outside the shares, as the Aria floor, and replication-manager
logs each one once per value when it applies.

## The placeholders (cluster/srv_cnf.go)

| Placeholder | Value |
|---|---|
| `%%ENV:SVC_CONF_ENV_COLUMNSTORE_MEMORY%%` | line switch: a line break when the server loads ColumnStore (`mcs` tag: a share, a size in MB or its floor), empty otherwise |
| `%%ENV:SVC_CONF_ENV_COLUMNSTORE_CACHE_SIZE%%` | block cache, MB (`GetConfigColumnstoreCacheSize`) |
| `%%ENV:SVC_CONF_ENV_COLUMNSTORE_UM_MEMORY%%` | joins and aggregations, MB (`GetConfigColumnstoreUMMemory`) |
| `%%ENV:SVC_CONF_ENV_DUCKDB_MEMORY%%` | line switch for DuckDB: a line break with the `duckdb` tag (a share or its floor) |
| `%%ENV:SVC_CONF_ENV_DUCKDB_MEMORY_LIMIT%%` | DuckDB memory, MB (`GetConfigDuckDBMemoryLimit`) |
| `%%ENV:SVC_CONF_ENV_DUCKDB_MAX_THREADS%%` | DuckDB threads (`GetConfigDuckDBMaxThreads`) |
| `%%ENV:SVC_CONF_ENV_DUCKDB_DISK%%` | line switch of the DuckDB temp cap: a line break with the `duckdb` tag (`GetConfigDuckDBDisk`) |
| `%%ENV:SVC_CONF_ENV_DUCKDB_MAX_TEMP_DIRECTORY_SIZE%%` | DuckDB temp directory cap, MB: 10% of `prov-db-disk-size`, 1024 at least (`GetConfigDuckDBMaxTempDirectorySize`) |

The sized lines are written `#%%ENV:SVC_CONF_ENV_<ENGINE>_MEMORY%%<line>`, the S3 engine's pattern
(`cluster_s3_engine.go`): with a share the switch is a line break (the `#` becomes an empty
comment line, the setting a line of its own); without one, and with a replication-manager that
does not know the placeholder (it renders it empty), the line stays commented and the engine keeps
its own sizing. An empty numeric value never reaches the server.

## ColumnStore's own configuration (Columnstore.xml)

ColumnStore reads its memory from `/etc/columnstore/Columnstore.xml`, not from a MariaDB option
file. That file is not renderable whole: CMAPI owns it (the nodes, the dbroots, the module
names), rewrites it on every node at each node add, and it lives on the ColumnStore volume. So the
configurator renders only the settings, one `<Section> <Key> <Value>` per line, in
`/etc/mysql/columnstore/Columnstore.settings`, and the ColumnStore entrypoint
(`share/scripts/columnstore_entrypoint.sh`, `apply_settings`, the bundle's and our image's) sets each into Columnstore.xml
with `mcsSetConfig` at every start, after the cgroup setting and before CMAPI starts the processes.
This is the only image change, and it is generic: the values come from the moduleset. Section,
key and value are checked against `[A-Za-z0-9_]` / `[A-Za-z0-9%._-]` (nothing of the file reaches
a shell); a value 0 keeps ColumnStore's own; no file, nothing changes.

**The split (03/12).** The columnstore share is one third the block cache and two thirds the
joins and aggregations (`HashJoin/TotalUmMemory`, also `columnstore_um_mem_limit`): ColumnStore's
own dedicated-host ratio left a 4.3 GB aggregation ceiling on a 16-DBU server, and a GROUP BY of
21M customers on a 212M-row index failed (MCS-2003) while the block cache was not the limit. The
comment line of the collector's `db_cnf_columnstore_settings` still says 2/3 and 1/3: only the
values come from replication-manager, the comment changes at the next ruleset edit (T21).

**Absolute sizes (`prov-db-columnstore-block-cache-mb`, `prov-db-columnstore-um-mem-mb`, 0 by default).**
The fixed split cannot give ColumnStore the profile of the other MariaDB engines in a comparison
(its own cache as large as theirs, its working memory equal to their Aria temporary-table budget):
on a 16 GB server a 10 GB block cache would need a 30 GB share. Each setting, when not 0, replaces
its part of the split, in MB; the other part keeps the share's (`ColumnstoreMemoryMB`, the one
reader of the three getters). `NumBlocksPct` stays written as an absolute size (`<MB>M`, accepted
since MCOL-1847, the same line as the share's), so no percentage of the container is computed and
nothing changes when the container memory moves. `TotalUmMemory` and `columnstore_um_mem_limit`
take the join size. The sizes apply only with the `mcs` tag, and the columnstore share is still
taken from InnoDB's (set it to 1 when both sizes are given). Both reach the server at its next
config push and restart, like the share. The API is the generic cluster setting
(`/api/clusters/{name}/settings/actions/set/<setting>/<MB>`), the GUI the orchestrator database
settings beside "ColumnStore Threads From Cores".

**Disk aggregation and join (`prov-db-columnstore-disk-aggregation` off by default since 2026-12-10,
`prov-db-columnstore-disk-join` on by default).** Disk aggregation is off because a large `GROUP BY`
that spills to disk returned wrong totals with no error (the analytic bench, 214M rows, 21M groups,
ColumnStore 25.10): a refused query is better than a false total. Joins on disk are unaffected. ColumnStore's own is off for both (`RowAggregation/AllowDiskBasedAggregation`,
`HashJoin/AllowDiskBasedJoin` N): an aggregation or a join beyond `TotalUmMemory` waits for memory
or fails (MCS-2001). Measured on a 16 GB test child (07/12), block cache 9 GB and join memory 4 GB:
the customer cube (21M groups) sat at 0% CPU for 30 min with PrimProc at 14.3 GB, and after the
query was killed PrimProc kept 14.6 GB and every ColumnStore query failed at once with MCS-2001
until a restart (a ColumnStore memory-release defect). With a switch on, replication-manager's
ColumnStore settings file (`columnstore_threads.settings` beside the entrypoint, the same file
and record as the threads, `ColumnstoreSettings`) carries `AllowDiskBasedAggregation Y` and/or
`AllowDiskBasedJoin Y` and `SystemConfig SystemTempFileDir /var/lib/columnstore/tmp`: ColumnStore's
default directory is in the container's `/tmp`, a tmpfs of `prov-db-docker-tmpfs-size` (256 MB)
counted in the container memory. No moduleset change: the file is written by replication-manager.
The entrypoint makes the directory after setting it (`make_temp_dir`), accepts a `/` in a value,
and at each start removes a key of the record that is no longer in the file (its switch off) when
it still holds replication-manager's value (a client's own value stays). ColumnStore has no cap of
its own on that directory: the ColumnStore volume bounds it.

**The memory check counts ColumnStore (WARN0322).** On a server with the `mcs` tag, the block cache
and the join memory are added to the global buffers of `preservedGlobalBuffersOverMemory`. A size
set in MB is an explicit value, as a preserved one: it alone can open WARN0322 when the sum reaches
`prov-db-memory` (a 10 GB block cache, 4 GB join memory, 4 GB Aria and 512 MB InnoDB on a 16 GB
server).

**Threads (`prov-db-columnstore-threads`, off by default).** ColumnStore sizes `DBBC/NumThreads`,
`RowAggregation/RowAggrThreads` and `RowAggrBuckets` from the cores it sees, the host's in a
container (128 on a 16-core slot of RapidSpace): its cube queries used about 2 of the server's 16
cores. replication-manager writes `columnstore_threads.settings` beside the entrypoint in the
service's init directory (`/docker-entrypoint-initdb.d/`): those three keys for
`prov-db-cpu-cores` (buckets 4 per core), set with `mcsSetConfig` at each start before
`Columnstore.settings` (which may override them), and recorded on the ColumnStore volume
(`/var/lib/columnstore/local/replication-manager.threads`). Off: the file is removed, and at the
next start the entrypoint removes from Columnstore.xml each recorded key that still holds
replication-manager's value (`mcsSetConfig -x`, logged as that command, F11); a key changed since
is the client's and stays (F1).
No moduleset change: the file is replication-manager's own, like the entrypoint.
Measured on the 16-core test child (212M rows, links paused): with the threads capped at 16,
ColumnStore still used 2.1 cores (3 busy PrimProc threads, no disk read in its cgroup) and its
cubes ran ~50% slower than with its own 128-core sizing (warehouse x district 62 s against 40 s,
rollup 250 s against 157 s). ColumnStore's scan is few-threaded whatever these settings; the merge
index (staging and merge interval) is the answer. So the switch is off by default.

Absolute values: `NumBlocksPct` takes a value with a unit since MCOL-1847 (`primproc.cpp`: a
trailing letter makes it an absolute, `Config::fromText`), `TotalUmMemory` an absolute unless it
holds `%` (`resourcemanager.cpp`). Both read in ColumnStore's sources (stable-23.10, the branch
the 25.10 packages come from).

## The DuckDB variables

Read in the MariaDB DuckDB engine's sources (github.com/MariaDB/duckdb-engine, `ha_duckdb.cc`,
`runtime/duckdb_manager.cc`, `runtime/duckdb_config.cc`), plugin `DUCKDB`:

- `duckdb_memory_limit` (ULONGLONG, bytes, dynamic: its update runs `SET GLOBAL memory_limit` in
  DuckDB; 0 = the plugin's fallback of 1 GB). In an option file it takes a unit (`1536M`).
- `duckdb_max_threads` (ULONGLONG, dynamic, `SET GLOBAL threads`; 0 = DuckDB's default).
- `duckdb_max_temp_directory_size` (ULONGLONG, bytes, block 1024, dynamic: `SET GLOBAL
  max_temp_directory_size`; 0 = 90% of the free disk). DuckDB spills there beyond its memory limit,
  in `duckdb_temp_directory` (default the datadir): left at 0, a large join fills the database's
  volume (F3). The configurator bounds it to 10% of `prov-db-disk-size`, 1 GB at least
  (`GetConfigDuckDBMaxTempDirectorySize`, MB; the binary logs have their own
  `prov-db-binlog-total-size-pct`). Its line has its own switch, on whenever the `duckdb` tag is
  set, memory share or not: the disk is bounded whatever the memory sizing.

## The rulesets for the collector (T21)

`share/opensvc` is an export: these are created on the collector, then exported.

**1. Ruleset `mariadb.svc.mrm.db.cnf.generic`, new variable `db_cnf_columnstore_settings`**,
class `file` (in the generic ruleset, as every file: written for every server, its lines commented
without ColumnStore's share, read only by the ColumnStore image; no symlink, it is not an option
file):

```json
{"path":"%%ENV:SVC_CONF_ENV_BASE_DIR%%/%%ENV:POD%%/etc/mysql/columnstore/Columnstore.settings","mode":"%%ENV:CNF_PERMS%%","uid":"%%ENV:MYSQL_UID%%","gid":"%%ENV:MYSQL_GID%%","fmt":"# Columnstore.xml settings set by the ColumnStore image at each start (mcsSetConfig <Section> <Key> <Value>)\n# the columnstore share of prov-db-memory-shared-pct: block cache 2/3, joins and aggregations 1/3\n#%%ENV:SVC_CONF_ENV_COLUMNSTORE_MEMORY%%DBBC NumBlocksPct %%ENV:SVC_CONF_ENV_COLUMNSTORE_CACHE_SIZE%%M\n#%%ENV:SVC_CONF_ENV_COLUMNSTORE_MEMORY%%HashJoin TotalUmMemory %%ENV:SVC_CONF_ENV_COLUMNSTORE_UM_MEMORY%%M\n"}
```

**2. Ruleset `mariadb.svc.mrm.db.cnf.generic`, variable `db_cnf_engine_mcs`** (existing): the
commented `#columnstore_um_mem_limit=0` line replaced, the rest unchanged:

```json
{"path":"%%ENV:SVC_CONF_ENV_BASE_DIR%%/%%ENV:POD%%/etc/mysql/replication-manager.d/engine_mcs.cnf","mode":"%%ENV:CNF_PERMS%%","uid":"%%ENV:MYSQL_UID%%","gid":"%%ENV:MYSQL_GID%%","fmt":"# 10.5.5\n[mariadb]\ncharacter_set_server = utf8\nplugin-load-add=ha_columnstore.so\nplugin-maturity=beta\n\n# Enable compression by default on create, set to NONE to turn off\n#columnstore_compression_type=SNAPPY\n\n# ColumnStore local query flag\n#columnstore_local_query=0\n\n#columnstore_diskjoin_smallsidelimit=0\n#columnstore_diskjoin_largesidelimit=0\n#columnstore_diskjoin_bucketsize=100\n# a session's join and aggregation memory before a disk join (MB): the columnstore share's join part\n#%%ENV:SVC_CONF_ENV_COLUMNSTORE_MEMORY%%loose_columnstore_um_mem_limit=%%ENV:SVC_CONF_ENV_COLUMNSTORE_UM_MEMORY%%\n"}
```

**3. The `duckdb` tag** (filterset `mariadb.engine.duckdb`, ruleset
`mariadb.svc.mrm.db.cnf.generic.engineduckdb` with the symlink `link_engine_duckdb`, file variable
`db_cnf_engine_duckdb` in the generic ruleset; not on the collector yet, see ENGINES_BUNDLE.md):

```json
{"path":"%%ENV:SVC_CONF_ENV_BASE_DIR%%/%%ENV:POD%%/etc/mysql/replication-manager.d/engine_duckdb.cnf","mode":"%%ENV:CNF_PERMS%%","uid":"%%ENV:MYSQL_UID%%","gid":"%%ENV:MYSQL_GID%%","fmt":"# mariadb_version: 11.4.13\n# mariadb_documentation: https://mariadb.com/kb/en/duckdb-storage-engine/\n# mariadb_command: INSTALL SONAME 'ha_duckdb';\n# The engine comes from MariaDB's DuckDB image, or from the engines bundle on the official image\n# (prov-db-docker-engines-bundle): the server's plugin directory is then the bundle's.\n# Memory: the duckdb share of prov-db-memory-shared-pct; threads: prov-db-cpu-cores.\n\n[mariadb]\nplugin_load_add=ha_duckdb.so\n#%%ENV:SVC_CONF_ENV_DUCKDB_MEMORY%%loose_duckdb_memory_limit=%%ENV:SVC_CONF_ENV_DUCKDB_MEMORY_LIMIT%%M\n#%%ENV:SVC_CONF_ENV_DUCKDB_MEMORY%%loose_duckdb_max_threads=%%ENV:SVC_CONF_ENV_DUCKDB_MAX_THREADS%%\n# Disk: DuckDB's temp directory (spills beyond the memory limit) bounded to 10% of prov-db-disk-size.\n#%%ENV:SVC_CONF_ENV_DUCKDB_DISK%%loose_duckdb_max_temp_directory_size=%%ENV:SVC_CONF_ENV_DUCKDB_MAX_TEMP_DIRECTORY_SIZE%%M\n"}
```

```json
{"symlink":"%%ENV:SVC_CONF_ENV_BASE_DIR%%/%%ENV:POD%%/etc/mysql/conf.d/01_engine_duckdb.cnf","target":"../replication-manager.d/engine_duckdb.cnf"}
```

In the back office's tag file `compliance/tags/engine.duckdb.json`, the `fmt` array gains, after
`plugin_load_add=ha_duckdb.so`, the comment line and the two lines above
(`"#%%ENV:SVC_CONF_ENV_DUCKDB_MEMORY%%loose_duckdb_memory_limit=%%ENV:SVC_CONF_ENV_DUCKDB_MEMORY_LIMIT%%M"`,
`"#%%ENV:SVC_CONF_ENV_DUCKDB_MEMORY%%loose_duckdb_max_threads=%%ENV:SVC_CONF_ENV_DUCKDB_MAX_THREADS%%"`),
then the disk comment and
`"#%%ENV:SVC_CONF_ENV_DUCKDB_DISK%%loose_duckdb_max_temp_directory_size=%%ENV:SVC_CONF_ENV_DUCKDB_MAX_TEMP_DIRECTORY_SIZE%%M"`.

## The dynamic resource of the columnstore topology (#2018)

The columnstore topology keeps `prov-db-dynamic-resource` and `prov-db-apply-dynamic-config` off
(`ErrColumnstoreNoDynamic`). The sizing above does not need them: the values are rendered in the
configuration at provisioning and at each configuration fetch, and ColumnStore reads its
settings at its start. Not changed.

## Files

- `cluster/configurator/configurator_engine_mem.go`: the effective shares, the getters.
- `cluster/configurator/configurator_get.go`: every shared buffer reads the effective shares;
  `chunkMemMB`.
- `cluster/srv_cnf.go`: the placeholders.
- `server/server.go`: the default of `prov-db-memory-shared-pct`.
- `share/scripts/columnstore_entrypoint.sh`: `apply_settings`.
- `cluster/prov_engines_bundle.go`: the ColumnStore image accepted by the engines bundle.
- Tests: `cluster/configurator/configurator_engine_mem_test.go`,
  `cluster/prov_engines_bundle_test.go`.
