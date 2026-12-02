# CDC destination MariaDB → PostgreSQL (`repl-mariadb-postgresql-cdc`)

Status: **go given 02/12; coded** (the public edition, the enterprise edition's index apply, the
child kind, the regtest), the accumulation into PostgreSQL and the post-init index build not yet
(below, "Not built yet").

The purpose: keep the index of a MariaDB cluster (CDC_CORE.md, "Denormalize": one denormalizing
query per index, applied set-based) in **RANGE-partitioned PostgreSQL tables**, so analytic queries
get PostgreSQL's parallel query (several workers per query, partition-wise aggregates and joins).
The opposite direction exists (`repl-postgresql-mariadb-cdc`, CDC_SOURCES.md); this one reuses its
PostgreSQL code and the CDC core unchanged in shape.

## 1. One plugin, two editions (the rule of 26/11, decided 02/12)

One plugin name, `repl-mariadb-postgresql-cdc`, two editions of the same destination:

| Edition | Built in | What it applies |
|---|---|---|
| **public** | replication-manager: `cluster/replplugin/plugins/postgres` (binary `replplugin-postgres`), the destination `cdc/pgdest.PostgreSQL` (a package of the public CDC core, so only this plugin links the pgx driver) | **table mode**: tables copied as they are (indexes of mode `table`), the type mapping, the PostgreSQL connection, COPY, the position, the RANGE partitions |
| **enterprise** | plugin-signer `source/repl-mariadb-postgresql-cdc` (`release/4.0.1`), built with the Go build tag `enterprise` and signed (`scripts/build-sign-enterprise.sh`), binary `repl-mariadb-postgresql-cdc` | table mode, and the **index mode**: the same `pgdest.PostgreSQL` with the set-based apply by source key added |

- An instance ships one edition or the other. Its manifest says which: `edition` (`public` or
  `enterprise`), a new field of `wire.PluginManifest`; the edition alone says what it applies
  (public: table mode; enterprise: table and index mode), there is no list of modes. The public build ships no manifest file: repman knows it by name (an edition
  without a manifest is the public one). replication-manager looks for the binary named after the
  plugin first, then the build name (`replplugin-postgres`).
- The public edition refuses an index of a query with the reason naming the enterprise edition
  (`cdc.ModeRefuser`, at the index's `-schema` element: WARN0243); the New Child Cluster refuses the
  plan of such an index on an instance without the enterprise edition.
- **Public, generic** (in this repository): the MariaDB → PostgreSQL type mapping and every PostgreSQL
  branch of the `dbhelper` target functions (T23), the target kind in the wire, the PostgreSQL
  connection of the core, `pgdest.PostgreSQL` (COPY of rows and keys, `DELETE ... USING`, the position).
- **Private**: the index mode's apply (`cdc.SourceKeyApplier` on PostgreSQL), in the enterprise
  edition's source; it reuses the public helpers (`pgdest.PostgresDeleteKeys`, `pgdest.PostgresCopyRows`).
- No apply provider and no `modes` field: the edition is the plugin's own build.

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
- **The server is an engine app** of the infrastructure's `postgres/postgres` template, the
  path of every PostgreSQL member repman deploys (Cloud18 PostgreSQL clusters): the app
  registers itself as the server `db1:5432/postgres` (`registerEngineAppAsServer`), and its
  service mounts PostgreSQL's data on the template's failover volume. The child's topology is
  neither pg-stream nor pg-logical, so the member keeps the template's active-passive shape
  (`isReplicatedEngineCluster` false). Never the database template: it renders a MariaDB service
  (data under `/var/lib/mysql`, `MYSQL_*` environment) with PostgreSQL's image (RapidSpace 02/12,
  the first `dm-dwh-pg` never provisioned).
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
2. the rows the restricted query gave back are COPYed straight into the destination (PostgreSQL
   routes each to its partition): their keys were deleted in step 1, so a checkpoint applied again
   gives the same table;
3. the partitions the rows need exist first (added before the transaction);
4. `SavePosition`: the row of `replication_manager_schema.cdc_position` (one row per reader) in the
   same transaction (`cdc.Positioner`, the PostgreSQL branch of `dbhelper.SaveCDCPosition` /
   `CDCPosition`).

The public copy mode does the same with the checkpoint's own keys (its table's row key) in place
of the source keys: COPY keys, `DELETE ... USING`, COPY rows, position: one transaction.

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
- `cdcDef` of `repl-mariadb-postgresql-cdc` (alias `postgres`), `wire.PluginManifest.Edition`, the PostgreSQL CDC child kind.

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

## Decisions (02/12)

- `TINYINT(1)` → `smallint` (faithful).
- The index applies directly by default, as a row engine; the accumulation is optional and is
  measured on the bench.
- One plugin, two editions (section 1), not an apply provider.
- The `analytic` configurator ruleset is applied on the collector (T21) by this work's author.
- No GitHub issue: this pull request is the record.

## As built, and what is not built yet

- A PostgreSQL child is created in index mode: its tables are copied by indexes of mode `table`
  (each into its own `slave-schema`), its denormalized tables by indexes of a query (enterprise).
  A table copy into the schema of the same name as its source is refused by the index validation
  (written for a copy on the same server); to relax for a child of another server.
- The apply deletes the checkpoint's keys (`DELETE ... USING` a temporary table filled by COPY),
  then COPYs the rows straight into the destination: the core always deletes a row's key before it
  loads the row (a replayed checkpoint gives the same table), so no `ON CONFLICT` is needed; a
  duplicate key stops the apply with its error rather than hiding a bug.
- A failover database service (active-passive on a DRBD pool) is started by repman right after its
  provision (`openSVCStartOrRecoverV3`, as an app's): OpenSVC's provision leaves it stopped and its
  orchestrator does not start it while the instance holding the volume is in warn (the peer still
  syncing), so the first PostgreSQL child stopped at "provision" on the bench.
- **Not built yet**: the accumulation into PostgreSQL (a merge interval on a PostgreSQL destination
  stops the apply with that reason, WARN0243: its staging is MariaDB SQL today); the primary key
  built after the init (the init loads into the keyed table); `max_parallel_maintenance_workers`
  therefore unused.
- **The document id** (`replication_manager_doc_id`, the core's 64-bit hash of the index's key, a
  core feature in progress for every denormalized index): on PostgreSQL a `NUMERIC(20,0)` column
  (an unsigned 64-bit value), carried by this destination as soon as the core writes it; the type
  mapping already maps `BIGINT UNSIGNED` to `numeric(20,0)`.
