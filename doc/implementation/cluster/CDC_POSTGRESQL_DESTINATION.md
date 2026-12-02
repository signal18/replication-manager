# CDC destination MariaDB → PostgreSQL (`repl-mariadb-postgresql-cdc`)

Status: **design, waiting for the maintainer's go**. Nothing below is coded yet.

The purpose: keep the index of a MariaDB cluster (CDC_CORE.md, "Denormalize": one denormalizing
query per index, applied set-based) in **RANGE-partitioned PostgreSQL tables**, so analytic queries
get PostgreSQL's parallel query (several workers per query, partition-wise aggregates and joins).
The opposite direction exists (`repl-postgresql-mariadb-cdc`, CDC_SOURCES.md); this one reuses its
PostgreSQL code and the CDC core unchanged in shape.

## 1. Two builds of one plugin (the rule of 26/11)

| Build | Where | What it does |
|---|---|---|
| **public**: `repl-mariadb-postgresql-cdc` | `cluster/replplugin/plugins/postgresql` (this repository) | **copy mode** (table mode): tables copied as they are into PostgreSQL, the type mapping, the PostgreSQL connection, the position, the RANGE partition option of a copied table |
| **enterprise**: the index apply provider | plugin-signer `source/` (`release/4.0.1`), same module as the private PostgreSQL source plugin | **index mode**: the set-based apply of an index by source keys into partitioned tables, its accumulation, the parallel init per partition, the index build after the init |

- The pattern is DuckDB's **apply provider** (CDC_CORE.md "Engine apply providers"): the link is
  always `repl-mariadb-postgresql-cdc`; an index of that link runs the provider's binary, which is
  built from the public plugin plus its own index apply. Its manifest declares
  `applyProvider: {"plugin": "repl-mariadb-postgresql-cdc", "modes": ["index"]}`.
  `ReplicationApplyProvider` today maps engines only: it gains `Modes` (a provider of a mode of a
  plugin), read by the same `indexEngineApplyProvider` lookup; `analyticIndexDest` routes an index
  of this link to it. Not installed or not granted: the index is refused at its put and greyed in
  the GUI with the reason naming the provider, never applied by the public build (the public
  destination's `RefuseIndex` says so, as `InnoDB.RefuseEngine` refuses DuckDB).
- **Public, generic, used by several destinations** (allowed in the public core): the MariaDB →
  PostgreSQL type mapping, the PostgreSQL branches of the `dbhelper` functions the core calls on a
  target (T23: partition DDL, position, column names, analyze, key-join delete), the target kind in
  the wire, the PostgreSQL connection of the core.
- **Private**: the index apply itself (`SourceKeyApplier` on PostgreSQL, the staging and merge,
  the init per partition, the post-init index build).
- **Reuse (T2)**: the private module `replplugin-postgresql` already holds the pgx connection
  (`dsn`, `connect`), the catalog reader (`describeTable`, `quoteIdent`, `literal`) and the type
  table PostgreSQL → MariaDB. The provider is a second `main` in that module (`cmd/`), sharing them;
  the reverse type table is checked against the forward one in a round-trip test (a MariaDB type
  mapped to PostgreSQL and back gives the same type, or is listed as one-way).

## 2. The PostgreSQL target is a regular server: a PostgreSQL child cluster

No new kind of object: the target is a **PostgreSQL cluster of this replication-manager, a child of
the MariaDB cluster**, its server monitored by `monitor_rdbms` (MONITOR_PLUGIN.md: one monitor plugin
for MariaDB, MySQL and PostgreSQL). Its CDC feed is one more `Replication` in its master's
`server.Replications` (`cdcFeedsOf` matches the feed's target host and port to the server, whatever
its engine), so it shows like every other CDC destination: **IO = the capture (copy)** from the
MariaDB parent's binlog, **SQL = the apply** into PostgreSQL, the GTID captured and applied, lag,
errors, the "))" of a child.

### Topology: active-passive, one PostgreSQL node on a failover volume

- The New Child Cluster gets one more kind, **PostgreSQL CDC**, beside Native, MariaDB CDC and
  ColumnStore native (`childTypes`): its `Topology` is `active-passive` (as the ColumnStore kind
  sets `columnstore`), its image the PostgreSQL image of the plugin's manifest (`postgres:17` by
  default; the `{version}` substitution is the parent's MariaDB release and does not apply), one
  database, `MasterSlavePgStream`/`postgresDeclared` so the server is PostgreSQL from its first
  tick, the configurator tag `analytic` (section 6), and the tables or indexes of the request.
- **Placement**: the existing active-passive path (OPENSVC_FAILOVER_PLACEMENT.md,
  `applyDBFailoverPlacement`): `prov-disk-type = volume`, `prov-db-volume-data-failover` the
  failover pool (DRBD), `prov-db-agents` the two nodes. OpenSVC runs one instance at a time
  (`orchestrate = ha`) and moves it with its data when its node is lost. The child's DBU are planned
  before it is created (the plan refuses a pot it cannot hold).
- **Seed**: a PostgreSQL child is not seeded from the parent's backup (another engine): the
  `prepareAnalyticChild` step skips the restore and the channel for this kind, and the CDC init
  loads it (index mode: the query by SELECT on a consistent snapshot; table mode: SELECT, or the
  parent's split logical dump read chunk by chunk, `init = "backup"`, which streams rows and so
  works for any destination).

### How the link follows a failover

- **Of the PostgreSQL node** (OpenSVC moves the service to the other node): the service keeps its
  name, so the server's address, the child master's host and the feed's TOML target do not change:
  nothing is rewritten, the supervisor restarts nothing. The apply's connections fail while the
  service moves (WARN0243 with the error, retried), the capture goes on into the local queue
  bounded by `max_pending_mb` (it pauses there, never drops). Once PostgreSQL is up on the other
  node, the apply reads its position from `replication_manager_schema.cdc_position` **in
  PostgreSQL**, committed in the same transaction as the rows it covers and replicated
  synchronously by the volume (DRBD protocol C): the checkpoints after it are applied, one applied
  twice gives the same table. A stall longer than the window is WARN0372.
- **Of the MariaDB parent**: unchanged, the source is `master` by default and its TOML is rewritten
  to the new master, the capture resuming from its GTID (CDC_CORE.md "The source").
- A CDC feed is never promoted nor repointed by a failover (`CanFailover` false).

## 3. The DDL

The destination table is made from the index's `-schema` element (its columns with their MariaDB
types, its key, the source tables' key columns, the partitioning), never from the source.

- **Names**: schema and table of the index (`slave-schema`, `slave-table`) as PostgreSQL schema and
  table in the child's database (`Endpoint.Database`), quoted as they are (case kept); a name of more
  than 63 bytes is refused with the reason.
- **Type mapping** (one MariaDB type → one PostgreSQL type, never a silent change):

| MariaDB | PostgreSQL |
|---|---|
| TINYINT, SMALLINT (signed or not), YEAR | smallint (TINYINT UNSIGNED fits) / integer for SMALLINT UNSIGNED |
| MEDIUMINT, INT | integer; INT UNSIGNED → bigint |
| BIGINT | bigint; BIGINT UNSIGNED → numeric(20,0) |
| DECIMAL(p,s) | numeric(p,s) |
| FLOAT, DOUBLE | real, double precision |
| DATE, DATETIME(n), TIMESTAMP(n) | date, timestamp(n), timestamptz(n) (apply sessions in UTC) |
| TIME(n) | interval (MariaDB's TIME spans ±838 hours) |
| CHAR(n), VARCHAR(n) | char(n), varchar(n) (characters both sides) |
| TINYTEXT … LONGTEXT, ENUM, SET | text |
| BINARY, VARBINARY, BLOBs | bytea |
| JSON | jsonb |
| UUID, INET4, INET6 | uuid, inet |
| BIT, spatial, generated columns | refused with the reason (the core already refuses BIT and generated) |

  A value PostgreSQL cannot hold stops the apply with the table, column and value kind (WARN0243):
  a zero date (`0000-00-00`), a NUL byte in a text, an invalid JSON. Never converted silently, the
  rule of the opposite direction.
- **Partitioning**: only `PARTITION BY RANGE (<partition column>)`, the index's `partition_column`
  and `partition_period` as the core validates them today (a time period on a date column, or a
  fixed-width integer range: the 1M…50M id steps or a width from 1 to 999999, e.g. 25). The period
  arithmetic and the names (`p<YYYYMMDD>`, `p<14 digits>`) are the core's (`partition.go`); only the
  DDL differs, in `dbhelper` (T23):
  - `CREATE TABLE t (...) PARTITION BY RANGE (c)`, then each partition
    `CREATE TABLE t_p… PARTITION OF t FOR VALUES FROM (a) TO (b)`; the first one
    `FROM (MINVALUE)`; no DEFAULT partition (adding a partition would then scan it);
  - `partitions_ahead` ranges after the current one (the highest value written, for an integer
    range) always exist, added before a checkpoint's transaction that needs them; the same caps as
    MariaDB (400 at once, 8000 in all);
  - the purge (`partition_purge_after_days`, a time period only): `DROP TABLE` of the partition,
    logged with its statement (F11), never the one written nor during an init;
  - the partition column must be NOT NULL (PostgreSQL range partitions take no NULL without a
    default partition), as the core already requires.
- **Primary key**: the concatenation of every source table's row key, then the partition column
  (PostgreSQL requires it in a unique key of a partitioned table, as MariaDB does). The secondary
  indexes on each source table's key columns (what the set-based delete joins on) are made too.
  For an init, the keys and indexes are built **after** the load (section 5).

## 4. The apply

### Set-based, per checkpoint (index mode, private)

In **one PostgreSQL transaction per checkpoint**:

1. per source table of the index, its changed keys go into a `TEMP` table (`ON COMMIT DROP`) by
   `COPY ... FROM STDIN` (pgx `CopyFrom`), then one
   `DELETE FROM dest d USING keys k WHERE d.c1 = k.c1 AND ...` (an index on those columns exists);
2. the rows the restricted query gave back go into a `TEMP` rows table by `COPY`, then
   `INSERT INTO dest SELECT ... FROM rows ON CONFLICT (<primary key>) DO UPDATE SET ...`: a
   checkpoint applied again gives the same table (idempotent, as the core requires);
3. the partitions the rows need exist first (added before the transaction);
4. `SavePosition`: the row of `replication_manager_schema.cdc_position` (one row per reader) in the
   same transaction (`cdc.Positioner`, the PostgreSQL branch of `dbhelper.SaveCDCPosition` /
   `CDCPosition`).

The public copy mode does the same with the checkpoint's own keys (its table's row key) in place
of the source keys: COPY keys, `DELETE ... USING`, COPY rows, `INSERT ... ON CONFLICT`, position:
one transaction.

### Row apply or accumulation

PostgreSQL is a transactional row store: like InnoDB, each checkpoint can be applied directly with
its position. Its cost is MVCC: every delete and re-insert leaves a dead tuple for autovacuum, and a
TPC-C payment rewrites ~300 order lines of its customer (CDC_CORE.md, "Accumulation of a column
store"). So the index takes the merge interval as the other engines:

- **0**: each checkpoint applied directly (above);
- **N seconds**: each checkpoint staged **in PostgreSQL itself**, in `replication_manager_schema`
  (`cdc_<index>_<schema>_<table>_stage_rows` and the `_skeys_<crc>` keys tables, the core's names),
  a later change of a key replacing the earlier one; every N seconds one transaction deletes the
  destination rows the staged keys reach (one `DELETE ... USING` per source table), inserts the
  staged rows, empties the staging and saves the position. Staging and destination are in one
  database, so **the merge and its position are one transaction** (no cross-system replay as with
  the InnoDB staging of a column store).
- The staging tables are **logged** (not `UNLOGGED`): an unlogged table is emptied by a crash
  recovery while the position that covers it is not, and it would not travel with a DRBD failover
  either. Only the per-checkpoint `TEMP` tables are unlogged.
- Proposed default: **direct (0)**, as a row engine; the bench measures 0 and 60 s during the TPC-C
  run (lag, dead tuples, autovacuum) and the default follows the numbers.

### Where the position is

In PostgreSQL, `replication_manager_schema.cdc_position` of the child's database, written in the
apply's (or the merge's) transaction. `applied.json` stays the plugin's record; at start the core
takes the PostgreSQL position when it is past it (a crash between the commit and the file), as for
InnoDB.

## 5. The init: COPY in parallel per partition

- The `-schema` element makes the table **without its primary key and indexes** when it is empty
  (an init), with its partitions from the earliest value of the init to the horizon.
- The init's parts are split by partition by the core (`applyInitPart`) and run on the core's pool
  (`threads`, one worker per partition, never two on one): each part is one
  `COPY <partition table> FROM STDIN` straight into its partition (no routing through the parent),
  sessions with `synchronous_commit = off` (the position is still committed after the part).
- The first part a process applies of a table deletes its keys first (the core's rule), through the
  temp-keys join: a restart in the middle of an init gives the same table.
- The last part: the primary key and the source-key indexes built **per partition in parallel** on
  the pool (`CREATE UNIQUE INDEX` on each partition, then the parent's constraint
  `ALTER TABLE ... ADD PRIMARY KEY` attaches the matching partition indexes without a rebuild: checked on a dev instance before it is relied on), `maintenance_work_mem` and
  `max_parallel_maintenance_workers` of the configurator; then `ANALYZE` of every partition and of
  the parent (a partitioned parent has no statistics until it is analyzed). The index is then ready.

## 6. Settings that make parallel query effective

Set by repman's PostgreSQL configurator (moduleset `postgres.svc.mrm.db`, ruleset
`postgres.svc.mrm.db.cnf.generic`), sized from the plan:

| Setting | Today | Needed for an analytic child |
|---|---|---|
| `max_worker_processes` | cores (the start script raises it to cores + 6, at least 8) | kept |
| `max_parallel_workers` | cores | kept |
| `shared_buffers`, `effective_cache_size`, `work_mem`, `maintenance_work_mem` | from the plan | kept |
| `max_parallel_workers_per_gather` | **not set** (PostgreSQL's 2) | cores / 2 |
| `max_parallel_maintenance_workers` | **not set** (2) | cores / 2 (the post-init index build) |
| `enable_partitionwise_aggregate`, `enable_partitionwise_join` | **not set** (off) | on |
| `parallel_setup_cost`, `parallel_tuple_cost` | **not set** (1000, 0.1) | 100, 0.01 |
| `random_page_cost` | **not set** (4) | 1.1 (SSD volumes) |

- These go in a **new ruleset `postgres.svc.mrm.db.cnf.analytic`** (file
  `replication-manager.d/03_analytic.conf`), applied on the configurator tag `analytic`, which the
  PostgreSQL CDC child kind adds: an OLTP PostgreSQL keeps PostgreSQL's defaults. Per T21 the
  ruleset is changed on the collector and exported; this branch ships only the Go getter for the
  half-cores value (`%%ENV:SVC_CONF_ENV_MAX_CORES_HALF%%`) and the tag, with the ruleset text in the
  PR for the collector.
- `max_worker_processes` stays in the start script (a known move to the configurator, not this
  branch).

## 7. Core changes (public)

- **Target kind in the wire**: `Endpoint.Kind` (generic, as `Config.SourceKind`): `endpointDB`
  opens the pgx `stdlib` driver for a PostgreSQL target, the MySQL driver otherwise; the target's
  version is read once at the apply's start and passed to the `dbhelper` calls that take a version
  and get `nil` today.
- **T23 on every `dbhelper` function the core calls on a target**: a PostgreSQL branch
  (`GetPartitionNames`, `AddRangePartitions`, `PartitionTable`, `DropPartitions`,
  `GetColumnNamesConn`, `DropTableConn`, `TableHasRows`, `AnalyzeTable`, `CDCPosition`,
  `SaveCDCPosition`, `DeleteRowsByKeyJoin`, `CreateTableFromColumnsIndexed`, `InsertSelectColumns`,
  `CreateStagingTables`, `CreateKeysTable`, `ListTablesWithPrefix`, `GetCommonColumnNames`) or a
  documented early return for what has no PostgreSQL meaning (`TableEngineConn`,
  `ConvertTableEngineConn`, `LoadDataLocal`, `ReplaceWithColumnstoreTable`: `ErrNoStorageEngine`,
  the existing one), each covered on both branches in its test. The core never sends MariaDB SQL to
  PostgreSQL; the engine-only paths are taken through the destination's interfaces (`EngineChecker`
  answers "transactional" for PostgreSQL).
- `ReplicationApplyProvider.Modes`, `cdcDef` of `repl-mariadb-postgresql-cdc` (alias `postgres`),
  its manifest (free, copy mode; index mode by its provider), the PostgreSQL CDC child kind.

## 8. GUI, API, states

- The New Child Cluster: the kind **PostgreSQL CDC**, its index list as for the MariaDB child
  (query, destination schema and table, partition column and period, merge interval), the engine
  choice absent (one engine). Disabled with its reason when the image cannot be pulled, the plan
  has no room, or (index mode) the provider is missing or not granted.
- The link in the PostgreSQL server's replication rows (IO capture, SQL apply), the same verbs and
  states as every CDC feed (CINF0017, WARN0242, WARN0243, CINF0030, WARN0341, WARN0372).
- No new endpoint: the existing child, index and replication-plugin endpoints (their ACL and
  Swagger) carry it.

## 9. Off switches (T14)

The link's `...-enabled` (start/stop), an empty destination (no feed), the provider absent (no
index mode); the `analytic` tag removed (PostgreSQL's defaults back).

## 10. Tests

- Unit: the type mapping both ways (round trip), the PostgreSQL DDL of each partition period, the
  PostgreSQL branch of each `dbhelper` function above (sqlmock), the apply provider by mode.
- Docker regtest (T13): `testAnalyticChildPostgres`, the pattern of `testCDCFeedPostgres` (API
  only; MariaDB 11.4/11.8 parent, PostgreSQL 16/17 child): table mode then index mode (the TPC-C
  `sales` query partitioned by a fixed-width range), checksums of the query on MariaDB against the
  table on PostgreSQL in a normalized text form, after the init, a change on each joined table, a
  delete and re-insert, a load, a stop and catch-up, a restart of the PostgreSQL server in the
  middle of an apply (the position in PostgreSQL), the partitions ahead.
- Bench (a large dedicated host pair, one big load at a time): a 200M-row index, the init time, the
  size, each analytic view timed three times with the parallel workers planned and launched
  (`EXPLAIN (ANALYZE, BUFFERS)`), the catch-up during a TPC-C run, and the failover of the
  PostgreSQL node during the run.

## Questions for the maintainer

1. `TINYINT(1)` → `smallint` (faithful: MariaDB stores 0…255 in it) rather than `boolean`?
2. Index default: direct apply (0) as a row engine, or 60 s accumulation as the consolidated
   engines? The bench measures both.
3. `applyProvider.modes` (a provider of the index mode of a plugin) as the extension of the
   engines-only provider: agreed?
4. The `analytic` configurator tag and its ruleset on the collector (T21): who applies the ruleset?
