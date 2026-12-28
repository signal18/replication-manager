# The CDC core, its destinations and the analytic child

The ColumnStore child (#2002, #2015) carries a parent's tables into an engine that native
replication cannot feed, with a plugin that reads the parent's binlog. That plugin's code is now
the **CDC core**, a library shared by every **destination plugin**: one plugin per destination,
each built from the core and its own destination code. Each is a replication plugin of the
replication interface (`REPLICATION_INTERFACE.md`, step 4), named `repl-<source>-<target>-cdc`:
`repl-mariadb-duckdb-cdc`, `repl-mariadb-columnstore-cdc`, `repl-mariadb-mariadb-cdc` (InnoDB),
`repl-postgresql-mariadb-cdc`. Its binary is named after it, or as before `replplugin-<name>`
(`replplugin-duckdb`, ...): replication-manager looks for the new name first, then the old one,
and the short names the settings and TOMLs hold (`duckdb`, `columnstore`, `innodb`,
`postgresql`) stay valid as aliases.

- The core is the Go module `github.com/signal18/replication-manager/plugins/replication/cdc`
  (its own `go.mod`), so a plugin kept in another repository imports it at a tag
  (`plugins/replication/cdc/vX.Y.Z`, with the root module at the matching tag).
- `plugins/replication/columnstore` is the ColumnStore destination on it, public.
- `plugins/replication/innodb` is `repl-mariadb-mariadb-cdc` (binary also
  `replplugin-innodb`), the MariaDB destination on it, public: `target_engine` InnoDB, the copies
  and the denormalized tables plain InnoDB tables, partitioned when the index says so, applied
  directly in transactions that keep their position.
- Other destinations are external plugins installed next to replication-manager's plugins, with
  a manifest (below). A destination of the enterprise tier is refused unless the seat's plan
  grants the enterprise plugins (`EnterprisePluginsPlan`, the archive plugins' gate).

## What the core does

- **Capture**: go-mysql canal reads the source's binlog from a GTID. Per period it writes a tar.gz
  checkpoint, closed at a transaction boundary at `replication-plugin-checkpoint-interval` seconds
  or 64 MB. Per table it holds the keys to delete and the rows to load, in `LOAD DATA`'s format.
  - An update is a delete of its key and an insert of its new row.
  - An insert then a delete in one period cancel out.
  - The keys of the loaded rows are in the deletes, so a checkpoint applied twice gives the same
    table.
  - The capture pauses while the checkpoints not applied exceed `max_pending_mb` (the bound, F3).
    The pause is told without the capture's lock (it holds it while it waits), and a status
    line keeps coming while it lasts.
  - A period closes only at a transaction's end: a GTID event closes the previous transaction,
    an XID or not (a COMMIT of a non-transactional table). One source transaction is held whole
    in memory: a transaction of more row events than `max_pending_mb` (counted per transaction,
    from its GTID event) stops the plugin with that reason (WARN0242) instead of growing without
    bound (F4).
  - The pause shows in the plugin's status description, so in CINF0017 ("paused: N MB of
    checkpoints wait to be applied").
  - A crash between a checkpoint's file and the State that records it: at its start the plugin
    numbers its next checkpoint past every number used (State, applied, files waiting), so an
    applied checkpoint is never shadowed by a new one of the same number.
  - A plugin binary of wire 1 is refused by replication-manager's wire check (WARN0242 with the
    reason): rebuild or upgrade the plugin with this release.
  - A `RENAME TABLE` or `DROP TABLE` on the source is a DDL like any other: WARN0341, the copy
    keeps its rows.
- **Apply** (wire 2): the plugin applies its checkpoints itself, in order: to the destination, or
  to the staging (below). The last one applied is in `<name>.applied.json`, and its file is then
  removed. A failure is retried; its text is in the status (WARN0243). The first checkpoint
  applied after a failure clears it, without waiting for the end of the round: a round applies
  the whole backlog first, and a link catching up after its target's restart showed the old
  error (SQL thread stopped) for as long as the backlog took.
- **Position**: the State (`<name>.state.json`, the GTID and the last checkpoint written) and the
  applied file. A restart reads again from the State's GTID, and a checkpoint applied again is
  harmless.
- **Status**: one JSON line per period (`wire.Status`) with the GTID captured and applied, the lag,
  the counts, the apply error and the last merge. replication-manager raises the states from it:
  - CINF0017 while the plugin runs;
  - WARN0242 while it is stopped (restart with backoff);
  - WARN0243 while an apply fails;
  - the link's delay (`lagSeconds`, its row's Seconds_Behind_Master), for every destination: 0
    when no checkpoint waits (an idle source is not late), else now minus the source time of the
    oldest transaction not applied: the first transaction of the oldest checkpoint waiting, which
    the capture notes when it publishes it, else the last one applied (`sourceTime` in
    `<name>.applied.json`, after a restart). The row is SlaveLate past the cluster's
    `failover-max-slave-delay`, as a native replica; its details carry `lagTransactions`, the
    transactions read and not applied (read minus applied GTID, domain by domain). Before, the
    delay was the capture's only: 0 while an index was 270,000 transactions behind;
  - CINF0030 for the merges;
  - **WARN0341** for a DDL on the source, which no checkpoint carries: the destination keeps the
    old structure. Measured: after an `ADD COLUMN` on the parent, the next `LOAD DATA` into the
    old table silently dropped the new field. The state is what tells the operator.
- **A stall is read live, and a plugin never runs twice (07/12)**: every CDC plugin writes a
  goroutine dump to its stderr on SIGQUIT and goes on (`dumpGoroutinesOnQuit`; `kill -QUIT <pid>`);
  replication-manager keeps each plugin's stderr whole in `logs/<toml>.stderr.log` beside its TOML,
  rotated at 16 MB with one previous file (F3, F4), and names that file when the plugin dies (it
  kept only the last line: a stalled reload's dump was lost). A plugin runs in its own process group
  with a parent-death signal (SIGTERM when repman dies, Linux), and before a plugin starts, any
  process still running its TOML (left by a killed repman) is ended, SIGTERM then SIGKILL after
  10 s: eleven Elasticsearch plugins of one index and a Manticore one beside its successor were
  found running at once on a test host.
- **An app target's connections are pooled and bounded (07/12)**: a link whose target is an app
  over the MySQL protocol (Manticore, `TargetIsApp`) keeps its connections idle and reuses them
  (no session of the link to leave behind), and every read and write, the handshake included, is
  bounded by the init part's deadline. Each writer of an init part opened a new connection: 16 per
  part while Manticore saved its disk chunks, and 9 of them waited for their handshake's answer
  with no timeout (the driver's `Timeout` bounds the dial only): the reload, its index and the
  publisher behind it stalled for good, read live in the plugin's goroutine dump. A MariaDB or
  MySQL target has no driver read or write timeout: its statements are bounded by their context
  (the part's deadline, `replication-plugin-ddl-timeout` for a pack or convert ALTER, a partition's
  rebuild, a load table's rebuild, `replication-plugin-switch-timeout` for a version's RENAME or
  EXCHANGE, 600 s by default), since a pack ALTER or a RENAME waiting for a metadata lock
  legitimately sends nothing for long (ALTER FORCE: over 11 min); its connections are never kept
  idle. And each attempt at a
  connection is bounded on its own (`connectBounded`, 30 s: dial, handshake, wait for a free one)
  and tried again until the caller's deadline: one handshake in eight from the Go driver to
  Manticore 32.1.3 was never answered (reproduced with a bare client; the mysql CLI was answered
  160 times in 160), so a part waited its whole deadline, failed and waited again.
- **Create** (`replplugin-<name> -create`): at an analytic child's seed, each table of the rules
  on the target, as restored from the parent's backup, is examined. The destination refuses it
  with the reason, or makes it its own. One `wire.CreateResult` line per table.

A destination plugin brings two things only, the `cdc.Destination` interface, and two optional
ones (a destination without them works as before):

- `cdc.Truncater`: empties a table its own way, for an init of the denormalize mode (without it,
  the core deletes every row);
- `cdc.Positioner`: a transactional destination keeps the last checkpoint applied in its own
  transaction. The core then applies each checkpoint in one transaction that ends with
  `SavePosition`, and at start takes `Position` when it is past `applied.json` (a crash between
  the commit and that file). The InnoDB destination keeps it in
  `replication_manager_schema.cdc_position`, one row per reader (see "The tables of the CDC").

The two things:

1. its table, made from the source's table described on the target (`TableDesc`: options,
   columns, primary key), or a refusal with the reason;
2. the apply of a checkpoint's table (`cdc.ApplyDeleteThenLoad` for a MariaDB engine). Its
   `Session()` names the statements its sessions run first. An engine without row-level update
   or delete takes an UPDATE or DELETE statement whole only when the session's binlog format is
   not ROW: `dbhelper.SessionNoBinlogMixed`, `sql_log_bin=0` and `binlog_format=MIXED`. Such a
   copy is not binlogged whatever its mode, so its child has one database (manifest
   `singleServer`). Every other MariaDB destination follows the link's mode (next section).

## The stream and its transport (the seam)

The core has three parts and one seam: **capture** (the init's row stream, the binlog delta) →
**micro checkpoint** (the tar.gz: its manifest, sequence and GTID, the keys to delete, the rows to
load) → **transport** → **apply** (the destination). The apply reads nothing of the capture but what
the transport gives, in sequence order (`cdc.Transport`, `transport.go`):

- `Create(seq)` opens a checkpoint as a **stream** (`io.Writer`), never a file path: `Close` makes it
  visible whole, `Abort` drops it, and it waits while the transport is over its bound
  (`max_pending_mb`: the capture pauses, it never drops a change). An init streams each part into it
  while it reads the dump's chunks or the SELECT's ranges, a part held in memory up to its bound
  (10000 rows or 16 MB), so a transport to an object store needs no local spool;
- `Pending(after)`, `Open(seq)`, `Ack(seq)` (applied: the transport may free it), `PendingBytes()`,
  `Clear()`.

The local-disk queue (`<name>.checkpoints`, a temporary file renamed whole) is the default
transport. **The S3 transport** (`transport_s3.go`, `S3Queue`, issue #2473) is the second: the
capturing replication-manager publishes each element to a bucket, another replication-manager
reads the stream in order and applies it with its own destination plugin and its own position, so
a CDC travels across replication-manager instances that cannot reach each other. The apply's own
configuration (which index, where its tables go, how its destination is partitioned) is the
consumer's.

- One stream is one prefix of the bucket; each element the object `<prefix>/<wire.CheckpointName(seq)>`,
  the name of the local queue. A listing ignores the keys of a deeper prefix (another stream).
- `Create` buffers in memory up to one part (8 MiB): a smaller checkpoint is one `PutObject` at
  `Close`, a larger one a multipart upload completed at `Close`. S3 lists an object only once its
  `PutObject` or `CompleteMultipartUpload` succeeded: a partial checkpoint is never seen by the apply.
  `Abort` or a failure aborts the multipart upload (no orphan parts). A stream holds one part in
  memory whatever its size (T18), no local spool.
- `Create` waits while the checkpoints of the prefix take more than `max_pending_mb`; a bucket that
  can not be listed counts as no room (the bound is never passed blind): the capture stays paused.
- `Ack` writes `<prefix>/applied.json` (the last sequence applied), then deletes the checkpoint: the
  bucket holds only what waits (F4). `LastSeq` (the marker or the highest object waiting) is what a
  capture numbers past after a restart, the consumer's own `applied.json` being on the other
  instance; it returns its error rather than a guess (a reused number would be skipped as applied).
- Every request runs under `s3helper.UploadPartTimeout`; the client is `s3helper.NewUploadClient`,
  the bucket made by `s3helper.EnsureBucket` when asked. The keys reach the plugin in its
  environment only (F9, F10).
- Tests (`transport_s3_test.go`, an in-memory S3 that lists a multipart upload only once completed):
  round trip in one put and in parts, a partial or aborted checkpoint never listed, ack deletes and a
  restarted transport numbers past it, the bound waits then resumes after an ack (and a listing
  error keeps it paused), paged listings, `Clear` keeps the marker.
- `stream.json` (`wire.S3StreamManifest`): written by the capture at its start, the table-mode
  indexes it publishes; the apply end takes them as its own.

### The S3 stream between instances (#2473)

The model the publisher and its reader follow (one stream per index, one reader, the continuity
check, the cap, liveness) is in [CDC_S3_STREAM.md](CDC_S3_STREAM.md).

- **Roles** (`wire.Config.Role`, `role.go`): empty, the plugin captures and applies as before;
  `capture` publishes into the S3 transport and runs no apply; `apply` waits for `stream.json`,
  applies, and never connects to the source. A role needs the S3 transport; through S3 the table
  mode only (`checkRoleTransport`: the denormalize mode's unpack queries the source at the apply;
  the rules' copy needs a seed restore on the capture side). Through S3 a table keeps its schema and
  name: the destination is another instance's server (`copyDests`).
- **Layout**: `publishers/<replication plugin>/<source instance uri>/<source cluster>/`
  (`ReplicationStreamRoot`, `ReplicationStreamPath`; the URI is `Config.Cloud18InstanceURI`,
  domain.subdomain.zone), under the Cloud18 account's folder (the token's sub) on a Cloud18 SSO
  storage, whose policy opens that folder only.
- **Settings** (`cluster/cluster_replplugin_s3.go`): the source's `replication-plugin-publish-*`
  write `publish.toml` (capture role, the master as source, one table-mode index per table of
  `replication-plugin-publish-tables`, `schema.*` read from the master's table dictionary, schema
  names case-sensitive); the destination's `replication-plugin-feed-s3-*` write `feed.toml` (apply
  role, the master as target, merge interval and threads of the cluster). An empty provider is the
  off switch; `...-enabled` starts and stops. A first start writes a State whose restore is done
  (the init is the plugin's own, by SELECT on a consistent snapshot). A refusal is ERR00132 with the
  reason (no instance URI, no account, a denormalize index on the cluster, both feed sources set).
- **Identity** (`server/server_repl_stream.go`, `replStreamAccountOf`): on a Cloud18 SSO storage
  the link runs as a Cloud18 account, recorded when it starts (its provider set or switched on), on
  both sides, in `replication-plugin-publish-cloud18-user` / `replication-plugin-feed-cloud18-user`,
  with who started it in `replication-plugin-*-started-by`; only cleared through the API, never set.
  - A Cloud18 user who starts it: the link runs as that account.
  - **An instance admin** (the global-admin grant), **or an agent through the admin API**: the link
    runs as the account this replication-manager is registered with. Repman **keeps** that
    account's credential in its versioned secret store (`cloud18-gitlab-password`, rotatable, read
    through the credential chain at each use) and its kept login, and **uses that stored credential
    itself**, on the server side, for everything that runs as that account (`Cloud18IdentityToken`):
    nobody types it. A human signed in as the registered user is simply not asked to retype it.
    Only that one account, for links of clusters of this instance; never another user's identity.
  - Any other user: refused, as before.
  The state CINF0042 says "runs as <account>, started by <user>" (F7, F11). Rotation: the stored
  credential is read at each pass, so a new version is used without a restart. Revocation: when the
  kept login has ended and the stored credential is absent or refused (`Config.Cloud18LoginRevoked`),
  the link stops with WARN0370 and starts again by itself once a valid credential is kept. The
  config git pull and push sign in with the same stored credential (`Cloud18GitUser`,
  `cloud18-gitlab-password`): removing it, or no longer storing or reading it, is a regression
  (`TestCloud18LoginRevokedAndRotation`). Another account than the registered one signs in with
  `...-cloud18-password` (credential store, F9) through `Config.Cloud18AccountToken` (password grant,
  the token cached in memory, nothing written). The credential never reaches a log, git, an API
  answer or MCP output (F9, F10). A provider with its own keys has no account; its bucket is made
  when missing.
- **Keys**: replication-manager trades the token at the storage's STS (`cluster_s3_sso.go`,
  `newCloud18SSOCredentialsFor`), gives the keys to the plugin in its environment
  (`wire.EnvS3*`) and writes fresh ones every 20 minutes to its stdin
  (`wire.InputS3Credentials`, `renewReplStreamKeys`): the plugin is never restarted for them, they
  never reach a file or a log. Keys of another folder than the stream's are refused.

The transport carries **one ordered sequence of elements**, all with the same sequence numbers:

1. **`<index>-schema`** (`wire.SchemaElement`, `Manifest.Schema`), first for each destination table:
   its columns (MariaDB types: a source column's own type from `information_schema`, an expression's
   from its result type), its key, the indexes an unpack looks rows up by, the partitioning, the
   earliest value of the partition column, the source GTID of the init that follows. The apply makes
   or empties the destination from it (never from the source): a table of the same columns is
   emptied; a denormalized table of other columns (its query changed) is dropped and made again; a
   table-mode destination of other columns is refused, never dropped.
2. **The init's parts** (`wire.InitPart`, `Manifest.Init`): the rows to load and their keys to
   delete first, so a part applied twice gives the same table. The last part records the init's GTID
   (`applied.json` `inits`); an index-mode init then marks its index ready.
3. **The delta**: the micro checkpoints of the binlog.
4. **A DDL element** (`wire.DDLElement`, `Manifest.DDL`): a DDL on a source table of an index closes
   the open micro checkpoint and is published as its own element (statement, schema, the tables it
   touched, its GTID); none mixes rows from before and after it. The apply hands it to the
   destination (`cdc.DDLMapper`), which maps it to its own DDL; a destination that does not, as
   `repl-mariadb-mariadb-cdc` today, **pauses the index** (`applied.json` `paused`, its parts no longer
   applied, the reason in the apply error: WARN0243) until a rebuild. The `-schema` element is the first
   DDL of the stream. A DDL on a table of the rules only keeps the old behaviour (WARN0341).
   A capture source that parses its own DDL (PostgreSQL, CDC_SOURCES.md "Schema changes") gives the
   change as a list (`DDLElement.Changes`, in MariaDB types) or the `Reason` it is not carried, through
   `Sink.DDL` (which may cut inside a source transaction, `State.TxCuts`); such an element also
   reaches the tables of the rules; a destination that implements `DDLMapper` maps it (the
   enterprise edition of the InnoDB destination, in the PostgreSQL feed plugin: one idempotent
   ALTER per change; the public `cdc.InnoDB` does not), and one it cannot carry pauses that table
   only (`ddlNotCarried`).

## Modes, init and the GTID start

An index (`[[index]]` in the plugin TOML, `[[<cluster>.replication-plugin-index]]` in the cluster
configuration) has two modes, and every destination takes both:

- **index** (`mode` empty or `index`): the denormalizing query `sql` (below, "Denormalize").
- **table** (`mode = "table"`): the tables of `tables` (`["logs.access", "logs.audit"]`) copied as they
  are, each into `<slave_schema>.<its name>` (`slave_table` renames a single table), keyed on its
  row key (its primary key, else a unique key of NOT NULL columns: "Partitioning"). Large log tables
  are the first case. Refused when the destination is its own source, the table has no row key, a
  generated or BIT column. Its delta is the binlog's row images (copy
  mode: `binlog_row_image=FULL`).

The init is **one streamed SQL**: rows flowing into the loader, which does not know their source.

- `init = "select"` (the default, the only one of the index mode): `@@gtid_current_pos` read, then
  `START TRANSACTION WITH CONSISTENT SNAPSHOT`; in table mode the table read by ranges of its primary
  key (`range_step` rows, keyset `a > ? OR (a = ? AND b > ?)`), in index mode the query streamed. The
  GTID is read **before** the snapshot opens: the transactions between the two are in the rows and in
  the delta, which applies them again (whole row images); none is missed.
- `init = "backup"` (table mode): the parent's logical backup a child is seeded from
  (`ParentLogicalBackup`: the mydumper folder, or the mysqldump `splitdump` folder), when it is a
  split dump; replication-manager writes its folder in `backup_dir`. The table's data files are read
  chunk by chunk, gzip or not (not zstd); the GTID is the backup's metadata's. No load on the source. The earliest partition value costs a first pass over the
  table's files.

Only the first init part an applier process applies of each table deletes its keys first
(`initPartDeletes`): the init emptied the table (its schema element), its parts carry disjoint keys,
and the apply resumes after the last checkpoint it recorded, so only the part in flight when a
process stopped may be there. That is an in-place build's rule: an init part carries its rows only,
the keys of such a delete pass taken from the rows (`TableFiles.KeyPositions`), and a version is
never resumed (dropped at the reader's start, built again), so its parts are plain inserts
(CDC_S3_STREAM.md, "The load speed of a build"). A delete per part made an init quadratic on an engine without an
index (DuckDB: 11 checkpoints in 10 minutes, about 9 hours for 3M rows, dev4-dwh 30/11, WARN0372).
On the row stores (ApplyDeleteThenInsert), the keys of a batch of 20 or more are deleted through a
join with a session temporary table of the keys; the column stores (ApplyDeleteThenLoad: DuckDB)
keep explicit keys, a DELETE joined to another table having crashed MariaDB's DuckDB engine (11.8.9).
The join (`DeleteRowsByKeyJoin`: MEMORY, in the destination's schema, dropped after), one `eq_ref`
per key; an OR list of 200 conjunctions made the optimizer estimate every range on every index, and
on a table filled from empty (an Aria index, dev4-dwh 30/11: `w_id` estimated at 14,500 values for
10) it took a secondary index and scanned a warehouse per statement, 2.7 minutes per checkpoint of
10,000 rows. The last part of an init runs `ANALYZE TABLE` on the destination: its statistics are
then measured, for the apply's queries and the user's. The status line carries each init's rows read
against the source's estimate (`inits`), the index list API each index's state.

## An index is a stream, a copy is replicated (decided 04/12)

Whether an apply writes the target's binary log depends on the link's mode, never on the
destination engine:

- **Index mode** (a query, the denormalized index): the index is a **stream, not replicated**. Every
  connection of the link to a MariaDB or MySQL target opens with `sql_log_bin=0`
  (`wire.Config.IndexStream`; `endpointDB` puts `dbhelper.SessionNoBinlogVariable` in the driver's
  DSN, which runs `SET sql_log_bin=0` at each connect, so the apply sessions, the `-create`, the
  key-value and changelog stores and a stream's mirror are all covered by one place). Nothing of the
  index reaches the child's binlog nor its replicas. Several servers of the child (its master and
  its slaves) can each keep the same index, each through its own link: its own reader, its own
  position. Before, the InnoDB, Aria, RocksDB and ColumnStore apply wrote every index row into the
  child's binlog (a child's binlog full of 500-row REPLACEs, 1 GB every 3 to 4 minutes).
- **Copy, table or full mode** (the rules, an index in table mode: the source's tables as they
  are, the child a real copy of the data): the apply **keeps the binary log on**, so the child's
  slaves follow the copy by their own replication. This holds for every source: a PostgreSQL
  source copied into MariaDB applies with the binlog on. A PostgreSQL destination writes its WAL
  as any session (the CDC sets no `session_replication_role` nor anything that skips replicas):
  its standbys follow.
- **One mode per link**: the sessions set `sql_log_bin` once, when they open, and a checkpoint is
  applied in one transaction, inside which MariaDB refuses to change `sql_log_bin`. A link mixing a
  copy and an index-mode index is refused at the plugin's start with the reason
  (`wire.Config.CheckModes`). replication-manager never writes one: each index has its own TOML (one
  index each, next section), the rules' copy is in the child's own TOML.
- The DuckDB apply provider writes out of the binlog in every mode (its engine refuses row
  events, `dbhelper.SessionNoBinlogMixed`), hence its `singleServer` child.
- Only a target with a binary log (a MariaDB or MySQL server: the SQL destinations) gets it
  (`wire.Config.TargetNoBinlog`): an app written over the MySQL protocol has none, and Manticore
  refused the session (`Unknown session variable 'sql_log_bin'`): every apply of an index failed and
  its init never ended (a test host, 07/12).
- `sql_log_bin` needs SUPER or BINLOG ADMIN on the target: without it every connection of an index's
  link fails with the server's error, said in the link's status.

## One process per index (decided 01/12)

Each index of an analytic child runs in a process of its own: `index-<name>.toml` in the child's
plugin directory (`writeReplPluginIndexes`), made from the child's own TOML (the same source,
target and settings), with that index only. So each index has its own binlog reader (its server
id), its own position (`cdc_position` is keyed by the TOML's name: one row per index), its own State
and init, its own staging and its own merge interval: a slow, stalled or failed index delays and
blocks no other, and the indexes load in parallel. The child's own TOML keeps the tables of its
rules (table mode); in index mode it runs nothing.

**Why this shape:** the replication plugin interface (REPLICATION_INTERFACE.md) supervises one
process per link (`superviseReplPlugin`), and an index of another destination already ran in its
own process (`index-<plugin>.toml`). Making every index such a process is the change of one key
(the TOML is the index's, not the destination's), with no new mechanism; independent appliers
inside one process would have needed a scheduler, positions and stagings per applier in the plugin,
and would still share its capture. **Its cost:** one binlog dump thread on the source per index
(each reads the same binlog), and one connection set per index on the child.

**Merge interval per index** (`merge-interval` of the index, 0 to 86400; none: the child's
`replication-plugin-merge-interval`): the process of the index takes it as its
`merge_interval_ms`. A column store (DuckDB, S3) whose deletes scan merges hourly while the other
indexes apply each checkpoint directly. Set back to 0, the staging is merged once, as for the child.
Its maximum merge period (`merge-interval-max`; none: the child's
`replication-plugin-merge-interval-max`) goes the same way as `merge_interval_max_ms` (see "Self-tuning
merge period"). A change of the child's intervals writes the index TOMLs again from the indexes
(`writeReplPluginIndexes`): before, it wrote the child's merge interval into every index TOML, and an
index lost its own interval (a column store got the child's 0) until its next put.

**An index removed and added again is a new index.** An index's id in the plugin is its name and
the checksum of its definition (query, destination), and the plugin's State and applied record
keep the inits done by id: the same definition put back after a removal kept its id, and nothing
filled it again, its table dropped or not (dev4-dwh 30/11). Adding an index (not replacing one)
sets its `generation` (`PutReplicationPluginIndex`), part of its id when set (`indexID`): added
again, it gets a new id and its init runs; replaced, it keeps its generation (a changed definition
has a new id anyway). An index stored before has none and keeps its id.

**A feed that does not get through its work is a state (WARN0372).** Once per window
(`replication-plugin-stall-timeout`, 600 s by default, 0 never), a feed that has work (an init
running, checkpoints or bytes waiting) is judged: nothing applied and nothing read in the window is
"no progress"; a backlog that would take more than six windows at the window's pace is "crawling",
with its estimate. The state names the indexes not ready, the checkpoints applied, the rows read
(rows/s) and the MB waiting; it is set every tick until a window shows the feed moving again
(`cluster_replplugin_stall.go`).

**An index whose engine the child has not loaded** (RocksDB, DuckDB, S3, TidesDB, loaded by the
engines bundle) gets its db tag added to the child when it is stored (`indexEngineTag`): the
child's engines are its own. WARN0369 then says the engine is not loaded until a rolling restart of
the database, which re-renders the service and its bundle init container, fetches it; the index
waits for it. An engine nothing can load (the bundle off, an image that is not an official MariaDB
one) is refused, nothing stored. The tags the manifest of the index's destination plugin names are
added too, applied live where dynamic (`indexPluginTags`: DuckDB's `localinfile`, or its init
fails with error 4166), as the child's own destination plugin's are (`addAnalyticTags`).

**The `analytic` tag** (`AnalyticDBTag`) marks an analytic server: `childEngineTags` gives it to a
child created with indexes, `indexPluginTags` to the cluster an index is added to (live),
`addAnalyticTags` to an analytic child, and a PostgreSQL child had it already. Only those clusters
carry it, never a client's own servers: settings a CDC destination needs and a client server must
not get go in its ruleset, not in an engine's tag (the myrocks tag reaches every MyRocks server).
Its ruleset on the collector, `mariadb.svc.mrm.db.cnf.generic.opt_withanalytic` (filterset
`mariadb.optimizer.analytic`, file variable `db_cnf_opt_with_analytic` in the generic ruleset,
symlink `conf.d/99_with_opt_analytic.cnf`), carries `loose_rocksdb_max_row_locks = 1073741824`,
applied live (`SET GLOBAL`): a version load into MyRocks is one LOAD DATA in one transaction
(7.4M rows on a test child) and failed with Error 1296 at the 1M default. Since 09/12 a version's
part commits in the middle on its own session (below, "MyRocks version loads: commits in the
middle"): the maximum stays the safety net for `replication-plugin-rocksdb-commit-rows` 0.

The inits run in the capture, **before the binlog is read**, and publish into the transport; the
delta follows them in the stream. Where the delta starts:

- a feed with a position (State): its GTID. A **backup older than it is refused** (the transactions
  between the two would be lost): the plugin stops with the reason (WARN0242); take a new backup or
  init by select. The comparison is per domain, on the domains the backup knows: an analytic child's
  position (its `gtid_slave_pos`) also carries the child's own domain, which the source never had;
  no domain in common is refused;
- a feed without one: `start_gtid`, else the oldest backup an init reads, else the source's
  `@@gtid_current_pos` (read before any init's snapshot).

On the apply, the delta of a table-mode table is not applied before its init is (the init holds it),
nor when the checkpoint's GTID is within the init's (per domain, on the init's domains:
`coversKnownDomains`); after that
it goes to the destination. An index's packs are unpacked only once its init is applied. A restart
during an init publishes it again from its `-schema` element (the State's `inits` lists those
published whole); nothing is resumed halfway.

Nothing is written on the source (F1): the reads are `SELECT`s and a consistent snapshot; the
source's links are never touched (T27). The source is `replication-plugin-source` (a replica of the
parent, or its master).

## Partitioning

Partitioning is an **option of a row-store index** (InnoDB, Aria, TidesDB, RocksDB, S3), never an
engine of its own and never required: `partition_column` and `partition_period`, `partitions_ahead`
(0: 3). Off, the destination is a plain table (for S3 every round then rebuilds the whole table, a
note of the plan says so). A column store (DuckDB, ColumnStore) partitions itself: no option. The
validation never refuses an index for having no partitions.

**The column, when the option is on and none is picked** (the decided order, never silent: the
editor and the plan say which one applies and why):

1. a date column, or an integer id column, of the result: the editor proposes the option ticked
   with that column pre-filled when the source has one; the user can untick it;
2. `RANGE` on the primary key's leading integer column, by id ranges (the steps below): most
   denormalizing joins, the driving table's id leading the key. No time purge (an id has no age);
3. `KEY` partitions on the whole primary key, a fixed count: equal units for parallel workers, but
   no rotation, no purge, no closed partition, every change anywhere; accepted for the writable
   engines only, refused for S3 (every round would rebuild every partition).

The editor's proposal and the fallback are the next step to build; today an index names its column
and period.

Two kinds of period, one key:

- **a time**: `day`, `week` (from Monday), `month` or `year` on a DATE, DATETIME or TIMESTAMP
  column; one partition per period named `p<YYYYMMDD of its start>`; the `partitions_ahead` periods
  after the current one always exist;
- **a range of ids** (an auto-increment id): exactly `1M`, `2M`, `5M`, `10M`, `20M` or `50M` ids on an
  INT or BIGINT column (signed or unsigned; TINYINT, SMALLINT and MEDIUMINT are refused, too small);
  bounds multiples of the step; one partition per step named `p<its start on 14 digits>`
  (`p00000010000000` holds 10M to 20M; the names sort, up to 99,999,999,999,999); the
  `partitions_ahead` steps after the step of the highest id written always exist (an id range moves
  with its values, not with time).

Any other period, or a period that does not go with the column's type, is refused with the reason.

- The destination is `PARTITION BY RANGE COLUMNS(col)` on a DATE, DATETIME or integer, `RANGE
  (UNIX_TIMESTAMP(col))` on a TIMESTAMP (RANGE COLUMNS does not take one), from the period of the
  earliest value of the init to the horizon. The first partition takes every lower value and NULL.
- **No earliest value, the rows make the partitions (09/12)**: `SELECT MIN(col)` of a column without
  an index on the source reads the whole table (21.8M rows, 2.1 GB on dev3: EXPLAIN type ALL), and
  it ran in the init's `open`, before the first row; read beside the rows it competed with the
  readers (dev3 sales_ch 110 s against 98 s). An init reads every row, so the lowest period is
  known for free: its -schema element is published at once with no `PartitionFrom` (the reader
  makes the table from the current period), each row goes to its own period (`initSplit.unbounded`),
  and the reader makes the partitions below its first one as the parts routed to them come
  (`partitionedTable.ensureBelow`, `dbhelper.SplitFirstRangePartition`: MariaDB one `REORGANIZE
  PARTITION` of the first partition, PostgreSQL the first one detached and made again from
  MINVALUE), before they are written and swapped in. The rows whose partition value is NULL are held
  from part to part and sent with the init-end to the lowest period routed (the first partition).
  A destination whose partitions live in objects of its own (a VersionKeeper: S3) and a publisher
  whose reader is elsewhere keep the earliest value, read beside the rows (`selectSource.earliest`).
  The live stream is unchanged. ClickHouse partitions by its expression, Manticore makes a table per
  partition as rows come, DuckDB takes no partition: none of them read it.
- **The purge** (`partition_purge_after_days`, 0 = off, the default; a time period only, refused on
  an id range): the apply drops every partition whose whole range ended more than that many days ago
  (`ALTER TABLE ... DROP PARTITION`, `dbhelper.DropPartitions`), never the partition being written,
  never during an init (a destination whose init is not applied is not maintained), never the last
  one. Each drop is in the status (`targetStatements`), which replication-manager logs with its exact
  statement (F11), and counted (`partitionsDropped`). A row of the init or of the delta older than the
  purge horizon (the start of the oldest period kept) is not written: it would land in the first
  partition and undo the purge; it is counted (`purgedRowsSkipped`). Both counts are in the feed's
  CINF0017.
- **The destination's primary key** is the concatenation of the row key of every source table of the
  index, then the partition column when the index is partitioned (MariaDB requires it in the primary
  key, error 1503). A source table's **row key** is its primary key, or when it has none its first
  unique key **by name** whose columns are all NOT NULL and whole (no prefix)
  (`dbhelper.GetRowKeyColumns`); a table with neither is refused. canal knows a PRIMARY only: the
  capture gives such a table the resolved key, so its rows are found by it in the packs and the
  copies. The partition column must be NOT NULL (in index mode: a column of a source table,
  NOT NULL there; an expression is refused). It is in the delete key too, so a delete reaches one
  partition, in both modes.
- **Ahead of time**: every apply round keeps `partitions_ahead` periods after the current one; before
  a checkpoint's transaction (a DDL commits) the partitions its latest row needs are added. At most
  400 at once and 8000 in all: a value far in the future is refused with the reason, never thousands
  of empty partitions (F3).
- **Routing**: every row goes to its partition by the column's value, at the init (the part split by
  partition) as for the delta (MariaDB's own routing, the partitions ensured first).
- **The pool** (`pool.go`, `replication-plugin-threads`, `threads` in the TOML, default 2, at most 64):
  the jobs of one round, one per partition, on that many workers, never two on one partition, each
  under its deadline (10 minutes for an init part); a failed partition is reported by name and the
  others go on. The init's apply uses it; the S3 destination's partition exchange is its next user.

**A destination with partition work of its own** (S3, next): `cdc.PartitionListener` is told of
every partition the core adds ahead or drops by the purge, outside any transaction, before a
checkpoint writes into it (its own tables of the same partitioning follow: S3's delta tables);
`cdc.PartitionMaintainer` is called every apply round, after the round's checkpoints, with the
partitioned destinations whose init is done, a session, the pool (`Run`, the `threads` workers,
never two on one partition, each under its deadline) and `Closed(name)`: a time partition whose
period ended, or an id range below the step of the highest id written since the plugin started.

**A destination whose rows the core cannot look up** (S3: a row may be in its delta only):
`cdc.SourceKeyDeleter`. An index's unpack then resolves no destination key: its micro checkpoint
carries, per source table, the keys that changed (`TableFiles.SourceKeys`) and the rows the query
gives re-run after the change, both with the checkpoint's order (`TableFiles.Seq`). The destination
deletes every row those keys reach that is older than the change; the re-queried rows survive (a
JOIN that no longer matches: the row is gone; a LEFT JOIN: it comes back with its NULLs).
The S3 destination also keeps a view `<t>_live` (`dbhelper.LiveView`, off with its
`archive-live-view` setting): the closed partitions from the S3 table, the changes still in its delta
applied (the open period included), each row once in its newest version; in index mode a row's
partition is found by its range, which `PartitionedDest.Range` gives the destination.
`cdc.SchemaCreator` is told of each `-schema` element, with the index's mode and its sources
(`SchemaElement.SourceKeys`), once its table is made or emptied.

The InnoDB destination writes its rows with multi-row `INSERT`s after the keys' `DELETE`
(`cdc.ApplyDeleteThenInsert`), never `LOAD DATA LOCAL`: replication-manager's hardening turns
`local_infile` off on the target (seen on dev3, error 4166), and an InnoDB table takes inserts well.
A batch is at most 500 rows, 60000 placeholders and 4 MB of values (under `max_allowed_packet`); a
batch refused with error 1153 is split in halves and tried again, down to one row. Its sessions run
with `sql_mode = 'NO_AUTO_VALUE_ON_ZERO,NO_ENGINE_SUBSTITUTION'`: a row the source accepted (a zero
date, a value LOAD DATA took with a warning) is written as it is under a strict target, and an id
0 stays 0. A value that needs more partitions than one apply adds (400) stops the apply on that
checkpoint with the value in its error (WARN0243): it is never written elsewhere. A destination
found unpartitioned when its `-schema` element is applied again (a stop between its `CREATE` and its
partitioning) is partitioned then, empty.
It takes the engines of "Destination engines of the MariaDB child" below; another engine is
refused with the reason.

## The accumulation (InnoDB staging)

`replication-plugin-merge-interval` seconds is the client's choice, per child, in the GUI. The
default 0 exists only so that an unset key works. It is capped at 86400 (one day): the staging
grows on the child's disk until its merge (F3).

- **0**: each checkpoint goes to the destination at once.
- **More**: each checkpoint goes at once to an InnoDB staging on the child, in
  `replication_manager_schema` (see "The tables of the CDC"). Each destination table of an index
  has two staging tables:
  - `cdc_<index>_<schema>_<table>_stage_rows`: the rows to put, with the table's structure, and a
    key `replication_manager_key` on the key columns when the structure has none (a ColumnStore
    destination has no key: without it, each checkpoint's delete by key read the whole rows table,
    and a 5M-row checkpoint never finished; an existing staging gets it at the next checkpoint);
  - `cdc_<index>_<schema>_<table>_stage_keys`: every key deleted or replaced, as its primary key.

  The staging is written in one InnoDB transaction per checkpoint:
  - a later change of a key overwrites the earlier one;
  - a delete removes the key's row and records the key;
  - a checkpoint staged twice gives the same staging.

  Every merge interval, per table, one destination transaction deletes the staged keys (batches
  of 1000 explicit keys) and inserts the staged rows (`INSERT ... SELECT` of the columns both
  tables have, by name: a destination changed by hand after a DDL keeps merging). Only then is
  the staging purged, both tables in one InnoDB transaction. The tables merged are the carried
  ones and every table the staging holds for one of the reader's own indexes (its rows tables
  name the index and the table in their comment), so rows staged for a table no longer carried
  are not lost, and another reader's staging on the same target is never merged here. The apply's connections are never pooled:
  each one leaves with its session and any transaction.

  There is no transaction across InnoDB and the destination, so a merge stopped anywhere is run
  again whole and gives the same table. The last merge is `<name>.merged.json`, its state
  CINF0030. A merge interval set back to 0 merges the staging once before the checkpoints go to
  the destination.
- The keys are deleted by explicit key batches, never by `DELETE ... WHERE (k) IN (SELECT k FROM
  staging)`. On a columnar engine without indexes, that cross-engine statement crashed the whole
  MariaDB server (SIGSEGV in the engine's `delete_row`, the multi-table delete path).
- **No statement deeper than the server's stack.** An OR list of explicit keys is, in DuckDB's
  optimizer, a recursion as deep as its keys (`ConstantOrNullSimplification`), and it runs on the
  MariaDB connection thread, whose stack is `thread_stack` (292 KB by default). A merge deleting
  1000 keys by one OR list overflowed it: the server died by SIGSEGV with no "got signal" trace
  in its error log (the stack overflow leaves the signal handler no stack), and died again each
  time the merge was resumed (a test child, MariaDB 12.3.4 with ha_duckdb, 03/12). Reproduced
  from a copy of its DuckDB file under gdb, the stack: `ha_duckdb::direct_delete_rows` ->
  `duckdb::Planner::Optimize` -> 2000 frames of `ConstantOrNullSimplification::SimplifyExpression`.
  An OR list of 400 keys passed, one of 1000 crashed; an IN list of tuples of 5000 keys passed.
  So: the merge into a DuckDB table deletes its staged keys by IN lists of tuples
  (`deleteStagedKeys`, a key with a NULL part by `IS NULL`); and `dbhelper.DeleteRowsByKey`
  never sends more than `DeleteRowsByKeyOrMax` (100) keys in one statement, whatever its
  caller's batch. The defect is the engine's (upstream `mariadb-plugin-duckdb`): it must not
  recurse on the connection thread's stack unbounded; the CDC keeps its statements shallow
  meanwhile. It was not caused by the plugin being killed: a merge run to its end crashes the
  same way. The CDC is crash-safe by its positions (a merge is run again whole, see above), never
  by a clean stop.
- Why a staging: on a destination without indexes, each batch of keys deleted scans the table.
  Applying each checkpoint costs about the table's size times the change rate. Staging costs
  InnoDB lookups by primary key, and the merge scans the table once per 1000 keys. Measured on a
  columnar engine, 4 CPU / 8 GB containers, ~190 transactions/s:

  | table | each checkpoint applied (2 s checkpoints) | staged checkpoint | merge |
  |---|---|---|---|
  | 325k rows | p50 298 ms, max 406 ms | 20-90 ms | 26.5k keys + 23k rows in 2.9 s |
  | 5M rows | p50 1.3 s, p90 1.8 s, 2.3 cores of 4 on average | 20 ms, ~0 CPU | 36k keys + 24k rows in 6.0 s |

  The GUI suggests 3600 (one hour) when a carried table has 3 million rows or more.
- Crash tests on that engine, each followed by equal row checksums with the parent:
  - the child killed (`kill -9`) in the middle of a checkpoint's apply: the checkpoint was
    applied again;
  - the child killed in the middle of a merge, inside the destination's transaction: the table
    was exactly as before the merge and the staging intact, and the merge run again gave the
    parent's rows.

### Self-tuning merge period

A consolidated destination (ColumnStore, DuckDB, S3) whose merges take long would spend its time
merging: with a 60 s interval and 50 s merges, the staging is never quiet and the destination is
always busy. The merge period therefore self-tunes:

- **period = max(merge interval, 2 x average merge duration)**, at most the **maximum**
  (`wire.MergePeriodMs`, the factor `wire.MergeSelfTuneFactor`). At most half of the time goes to
  merging. The average is an exponential moving average of the merges that had something to merge
  (`wire.MergeAvgMs`: the first merge is its own average, each next one moves it by a quarter of
  the difference, so the last ~8 merges count). A round with nothing staged keeps the average.
- **The maximum**: per index `merge-interval-max`, else the child's
  `replication-plugin-merge-interval-max` (default 3600 s; 0 or unset gives 3600), at most 86400,
  never below the merge interval (a lower value counts as the merge interval). The plugin receives it
  as `merge_interval_max_ms` (`wire.MergeIntervalMaxMs` resolves the default, the cap and the floor;
  repman's `indexMergeIntervalMax` uses the same function).
- **Off-switch (T14)**: a maximum equal to the merge interval turns the self-tuning off: the period is
  the merge interval, as before, and WARN0375 never opens. A merge interval of 0 (each checkpoint
  applied, or an Aria index merged every round) is never self-tuned.
- **Computed in the plugin**, which knows the durations: `mergeWhenDue` (`apply.go`) waits the
  period, `fill` publishes it. The average is kept in `<name>.merged.json` (`avgMs`, beside `tookMs`),
  so a restarted plugin keeps its period; a file written before has no average and the next merge
  starts it.
- **Scheduled from the end of the previous merge**: the merged record's `at` is taken after the
  merge returns (`next.At` in `mergeWhenDue`), and the next merge is due `at + period`
  (`NextMergeAt`).
- **A merge never overlaps the previous one.** The apply loop (`runOnce`) runs in one goroutine per
  process, started once (`go ap.run`), and calls the merge synchronously between checkpoints: a slow
  merge delays the next round, it does not run beside it. `mergeWhenDue` also holds `merging`
  (`TryLock`) across a merge, so any other caller skips its round instead of starting a second one
  (`TestMergeNeverOverlaps`).
- **When the merges cannot keep up at the maximum** (2 x average > maximum: the period is held at the
  maximum, the staging grows between merges), the plugin says so (`mergeBehind`) and repman opens
  **WARN0375** on the target server (server level, workload domain, beside WARN0353), naming the
  index, the average duration, the maximum and the period. The verdict comes from the moving
  average, so one slow merge does not open it; it is set from the status at each tick and cleared
  with the workload states, like WARN0353 (no pstates needed). WARN0353 (merge late) is now measured
  against the self-tuned period.
- **Status** (`wire.Status`): `mergeTookMs` (the last merge that had something to merge),
  `mergeAvgMs`, `mergePeriodMs`, `mergeIntervalMaxMs`, `mergeBehind`, `nextMergeAt`. The index list
  (`replication-plugin-index-list`, `CDCIndexStatus`): `mergeEvery` (the minimum, s), `mergeEveryMax`
  (the maximum, s, 0 for a live index), `mergePeriodMs`, `lastMergeTookMs`, `mergeAvgMs`,
  `mergeBehind`. The GUI shows them in the index details ("Merge period"), never as a server table
  column; the maximum is set in the index form and in the Analytic Child settings.

**Only what the accumulated keys touch is merged or rebuilt** (checked 02/12, no change needed):

- ColumnStore and DuckDB (`mergeTable`, `staging.go`): the merge deletes the staged keys (explicit key
  batches, or the staged source keys joined) and inserts the staged rows: nothing else of the
  destination is rewritten. These engines have no partitions to rebuild; a delete by key may still
  scan the key column inside the engine (ColumnStore extent elimination, DuckDB IN lists), which is
  the engine's cost per key batch, not a rebuild.
- S3 (`Rebuilder`, `rebuild.go`): table mode, `changedPartitions` lists the partitions whose InnoDB
  delta partition has rows (the delta is partitioned like the destination: no read of the S3 data);
  index mode, `MaintainIndex` rebuilds a partition when its rows to put are not empty or a deleted
  source key reaches one of its rows, and marks every other partition applied without touching it.
  The second test (`IndexPartitionTouchedSQL`, a `LIMIT 1` join of the partition with the deleted
  keys) reads the closed partitions whose applied order is behind, once per archive round: a source
  key carries no partition value, so without a key-to-partition map (a change of the index model)
  that probe stays. The rebuild itself is touched-only. The S3 rebuilds are scheduled by the
  `Rebuilder` (archive interval, partition rows); the self-tuned period schedules the staging merge.

## The tables of the CDC

The CDC keeps its own tables on a target in `replication_manager_schema`, beside
replication-manager's other tables, never in a schema of their own (`wire.CDCSchema`):

- **`cdc_position`**: one row per reader (`reader` = the reader's TOML name: `feed`, `feed-<index>`,
  `index-<destination>`, `replication-plugin`), its last checkpoint and GTID, written in the same
  transaction as the rows it applied (`dbhelper.CDCPosition`, `SaveCDCPosition`). A reader is one
  stream into one destination: with one stream per index (the S3 transport) that is one position
  per index; a local reader that carries several indexes in one process keeps one position for
  them.
- **The intermediate tables of each index**: `cdc_<index>_<destination schema>_<destination
  table>_<role>` (`cdc.TableName`). The index is in the name: one source table feeds several
  indexes of one child, each with its own tables, never shared. The destination table is in the
  name, not the source one: when the rows are staged they are already routed to it, and two
  indexes never share a destination. The default stream (the whole table pattern, no index named)
  is the index `all`. The roles:
  - `stage_rows`, `stage_keys`: the InnoDB staging of a merge (a merge interval, or Aria);
  - `replace`, `delete`, `applied`: the delta of a destination rebuilt by partition (S3).
  A name past 64 characters keeps its head and ends with the CRC32 of index, schema and table
  before the role; the table it stands for is in its comment (a staging rows table's comment:
  `replication-manager CDC staging of index <index>: <schema>.<table>`, which the merge reads).
- **The capture never takes them** (`wire.IsCDCTable`, in `Config.Matches`): a pattern
  `replication_manager_schema.*` (the TPC-C tables of the dev instances live there) captures the
  source tables of that schema, never `cdc_%`.
- **A child's channel never replicates its parent's**: the seed appends
  `replication_manager_schema.cdc\_%` (the `_` escaped) to the channel's
  `replicate_wild_ignore_table`, the client's own rules kept, and writes it in the channel's option
  line (the backslash doubled, as an option file reads it). A fresh seed drops the target's
  `cdc_%` tables (`dbhelper.DropTablesWithPrefix`), nothing else of the schema.

## Destination engines of the MariaDB child

The New Child Cluster offers one kind per replication plugin type: **Native**
(`repl-mariadb-mariadb-native`), **MariaDB CDC** (`repl-mariadb-mariadb-cdc`, in table or index
mode) and **ColumnStore native** (`repl-columnstore-columnstore-native`). Every MariaDB engine is an
engine of an index of the MariaDB CDC kind, never a kind; the
user picks an engine, never a plugin: the plugin that writes it is chosen behind the scenes
(`Cluster.IndexEngineDestination`, `analyticIndexDest`; DuckDB: its apply provider, below). The list, in the order the user sees
(`childEngines`):

| Engine | Written by | Position | Partition option | Shown disabled when |
|---|---|---|---|---|
| InnoDB | the MariaDB destination | in the rows' transaction | yes | never |
| Aria | the MariaDB destination, through the InnoDB staging | in the staging's transaction | yes | never (built in) |
| TidesDB | the MariaDB destination, directly | in the rows' transaction | yes | engine not loaded (the `tidesdb` tag, a release with its package) |
| RocksDB (MyRocks) | the MariaDB destination, directly | in the rows' transaction | yes | engine not loaded (the `myrocks` tag) |
| ColumnStore | the MariaDB destination, through the InnoDB staging, deleted then loaded | in the staging's transaction | no (a column store) | engine not loadable (the `mcs` tag: the engines bundle on an official image) |
| DuckDB | the MariaDB destination's link, applied by its apply provider, the DuckDB plugin (enterprise) | its own | no (a column store) | the DuckDB plugin not installed, or the plan does not grant it (the reason names `repl-mariadb-duckdb-cdc`); engine not loaded (the `duckdb` tag) |
| S3 | the S3 plugin (enterprise), rebuilt by partition | in the delta's transaction | yes (off: the whole table rebuilt every round) | requires the enterprise plan; plugin not installed |
| Aria, packed | designed, not built | in the delta's transaction | no: whole table only | not available yet |

**The apply of each engine** is a property of its storage, one table in the MariaDB destination
(`cdc.EngineApplyOf`, `plugins/replication/cdc/innodb.go`):

- **row**: InnoDB, Aria, RocksDB, TidesDB: the events applied as they come (`ApplyDeleteThenInsert`,
  multi-row INSERTs: the target's local_infile may be off);
- **consolidated**: ColumnStore, DuckDB: engines that cannot take row-level deletes and updates
  cheaply. The index's InnoDB staging (`_stage_rows`/`_stage_keys`) accumulates the checkpoints with
  their position over the merge interval (every round with 0), then the merge deletes the changed
  keys and bulk-loads the rows (`ApplyDeleteThenLoad`, LOAD DATA LOCAL; the child gets the
  `localinfile` tag with a ColumnStore index); packed Aria (designed, whole-table rebuild, below)
  belongs here too;
- **consolidated by partition**: S3: the same staging, the merge rebuilds the partition touched (or
  the whole table) and swaps its own table in with `RENAME TABLE` (one S3 table per partition behind a
  Spider front, CDC_S3_STREAM.md), the path of `repl-mariadb-s3-cdc`.

The merge interval and the staging only make sense for the consolidated kinds. ColumnStore is
written by the MariaDB destination itself (`repl-mariadb-mariadb-cdc`, the engine a parameter of
the index, no plugin of its own, `IndexEngineDestination` "" for it): `CheckEngine` counts it as not
transactional, so its checkpoints go through the staging; its table is made from the index's
columns only (`dbhelper.ReplaceWithColumnstoreTable`, the conversion of the ColumnStore seed:
no key, ColumnStore's types, COLUMNSTORE_CONVERSION.md), never an `ALTER ... ENGINE=Columnstore`
of the InnoDB table with its key; `Apply` asks the table's engine on the target
(`dbhelper.TableEngineConn`) and deletes then loads a ColumnStore table. S3 is written by its own
plugin (enterprise, `repl-mariadb-s3-cdc`, its partition path); DuckDB by its apply provider, below.

### Engine apply providers (DuckDB, decided 01/12)

DuckDB stays enterprise: its apply is the private DuckDB plugin's (Signal18 Cloud Enterprise
License, never in this repository nor in the public CDC library), and DuckDB is still an engine of
the MariaDB destination for the user: an index of `repl-mariadb-mariadb-cdc` with `targetEngine`
DuckDB, a consolidated apply. The DuckDB plugin is its **apply provider**: what the engine needs and
the public MariaDB destination cannot give (every session out of the binlog with
`binlog_format=MIXED`, `dbhelper.SessionNoBinlogMixed`: the engine refuses row events; the tables it
refuses: no primary key, partitioned, other character sets, generated, invisible or BIT columns;
the `INSTALL SONAME` of the engine) is in its binary, which runs the public CDC core like any
destination.

- **The mapping** is declared by the manifests (`applyProvider`: `{"plugin":
  "repl-mariadb-mariadb-cdc", "engines": ["duckdb"]}`), read from the plugin directories
  (`Cluster.indexEngineApplyProvider`, an installed provider first). repman declares it for the
  DuckDB plugin by name (`cdcPlugins`), so a binary delivered before its manifest carried the field
  is still the provider. `Cluster.IndexEngineDestination` (a method now: it reads the plugin
  directories) is S3's plugin for S3, the apply provider for any other engine, "" for the engines
  the MariaDB destination writes itself.
- **The process**: `analyticIndexDest` routes a DuckDB index of the MariaDB destination to the
  provider (also an index whose `destination` names the MariaDB destination explicitly): its
  `index-<name>.toml` says `plugin = "repl-mariadb-duckdb-cdc"`, as the TOMLs written before did,
  so an existing child's TOMLs are not rewritten (same bytes, same time: the supervisor restarts
  nothing) and their positions (keyed by the TOML's name) stay. The old names stay aliases
  (`duckdb`, `replplugin-duckdb`, an index with `destination = "duckdb"` and no engine).
  `TestDuckDBIndexOfAnOlderChildKeepsItsTOML` proves it on a child shaped like a running one.
- **The link** (`cdcLinkManifest`): a feed of an index whose engine its plugin provides is shown and
  managed as `repl-mariadb-mariadb-cdc` (name, label "MariaDB CDC", icon), with `engine` and
  `applyPlugin` in its JSON; the provider's tier, actions and settings kept. The index list gives
  `plugin` (the link's) and `applyPlugin` (the binary's), the GUI "written by
  repl-mariadb-mariadb-cdc, DuckDB applied by repl-mariadb-duckdb-cdc".
- **Not installed or not granted**: the New Child Cluster lists DuckDB greyed with the reason naming
  the provider ("plugin not installed on this instance (repl-mariadb-duckdb-cdc)", "requires the
  enterprise plan (repl-mariadb-duckdb-cdc)"), the plan and the index put refuse it; an index kept
  anyway stops with the supervisor's reason. Never another engine: the public MariaDB destination
  refuses a DuckDB index (`InnoDB.RefuseEngine`, at the index's schema and at the apply), it never
  writes one with a row session.
- **The DuckDB child in table mode** (`replication-plugin-destination = repl-mariadb-duckdb-cdc`,
  below) is unchanged: a feed without an index stays a link of the DuckDB plugin.
- S3 is out of this model: its own plugin, its partition path.

**Not yet: the insert-only merge.** A merge window that holds only INSERT events for an index's
tables could skip the delete step (ColumnStore and DuckDB append, S3 loads into the current
partition). It needs the event kind per table in the checkpoint (today a table's deletes carry the
keys of its inserted rows too, which makes a replayed checkpoint give the same table), recorded in
the staging, and a merge whose rows and staging purge commit together (today two transactions: a
crash between them would load the appended rows twice into a table without a key). Then the
index status says the last merge was append-only or consolidated.

- **No MyISAM** (not crash safe; Aria is the non-transactional engine) and no page-compressed
  InnoDB: the MariaDB destination refuses `target_engine MyISAM` (`RefuseEngine`), the plan refuses
  any engine outside the list.
- **RocksDB's limits for the apply** (checked on MariaDB 11.5 with `ha_rocksdb.so`): partitioning
  works (`RANGE COLUMNS` by period, `RANGE` by id, `KEY`; `ADD` and `DROP PARTITION`); MyRocks takes
  READ COMMITTED and REPEATABLE READ only (a write under SERIALIZABLE fails, error 4057) and takes no
  gap locks, which the apply never needs (it writes by key); a table without a primary key gets a
  hidden one, but the core refuses a source without a row key anyway; a transaction that locks more
  rows than `rocksdb_max_row_locks` (1048576 by default) fails ("Failed to acquire lock due to
  rocksdb_max_row_locks limit"): a checkpoint is one transaction, so its rows must stay below it (the
  64 MB checkpoint cut keeps them far below with ordinary rows; the plan's note says so); bulk load
  (`rocksdb_bulk_load`) is not used: it needs sorted, non-overlapping input and is not
  transactional. The package (`mariadb-plugin-rocksdb`) comes from the engines bundle with the
  existing `myrocks` configurator tag (ENGINES_BUNDLE.md).
- **Packed Aria** (proposed, PR "packed Aria as a consolidated engine"): `aria_pack` then
  `aria_chk -rq` on a flushed, unused table (both in the official image, run on the datadir) gives a
  read-only table (Row_format Compressed). Checked again on MariaDB 12.3.4 (2026-12-02): `EXCHANGE
  PARTITION` of a packed Aria table is still refused ("Non matching attribute 'ROW_FORMAT' between
  partition and table", whatever the partitioned table's ROW_FORMAT: default, COMPRESSED, DYNAMIC,
  PAGE), and a partition packed in place makes the partitioned table unreadable (error 174). What
  works: one packed Aria table per range (`<t>_p0`, `<t>_p25`... the index's RANGE plan) behind a
  `UNION ALL` view named as the index; MariaDB pushes a condition on the range column into each
  branch (EXPLAIN: the other branches "no matching row in const table"), and a range rebuilt into a
  work table, packed, is swapped in by one `RENAME TABLE` (atomic). The proposal: the S3 rebuild
  path of the public core (`cdc.Rebuilder`: the changed ranges only, from the InnoDB delta) with a
  RENAME swap instead of EXCHANGE, and the pack as a remote task of the child's database jobs
  (the dbjobs script, overridable: F6). Not built until the PR's questions are answered.
- **ColumnStore** is an engine of an index of the MariaDB child (above), from the engines bundle on
  the official image (ENGINES_BUNDLE.md). The ColumnStore native kind
  (`repl-columnstore-columnstore-native`) stays for a child whose every table is ColumnStore, fed by
  native replication.

## The document id of an index (decided 02/12, coded)

Every denormalized index (index mode) carries a **document id**: one 64-bit number per row, computed
by the core from the row's primary key, the same in every destination. Manticore uses it as its
document id; every other engine carries it, so the rows of one index can be matched across engines
and joined back by id (a SphinxSE result to its MariaDB rows, a check between two engines of the same
query).

- **The column**: `replication_manager_doc_id`, the core's prefix for its own columns (as
  `replication_manager_seq`, `replication_manager_key`), `BIGINT UNSIGNED NOT NULL`, the last column
  of the destination. Indexed on the row engines (InnoDB, Aria, RocksDB, TidesDB: a secondary index,
  not unique, so a collision never refuses a row), carried as a plain column on the column stores
  (ColumnStore, DuckDB, S3), `NUMERIC(20,0)` on PostgreSQL (no unsigned 64-bit type), the document id
  itself on Manticore.
- **The value**:
  - a primary key of **one integer column**: that value as is (a value of 0 or below is refused, see
    below);
  - otherwise **the first 64 bits of the MD5 of the key**, the MySQL-compatible form:
    `CAST(CONV(LEFT(MD5(CONCAT_WS('|', k1, k2, ...)), 16), 16, 10) AS UNSIGNED)`, so the same id can
    be computed in MariaDB SQL. It is the form repman already uses for the 64-bit id of a MySQL/MariaDB
    user (`CONV(LEFT(MD5(concat(user,host)), 16), 16, 10)`, `dbhelper` schema.go), with `CONCAT_WS('|', …)`
    instead of `concat(…)`: the separator keeps two different keys from giving one string (`"ab"`+`"c"`
    and `"a"`+`"bc"` both give `"abc"` with `concat`). (And in PostgreSQL:
    `('x' || left(md5(concat_ws('|', k1, k2, ...)), 16))::bit(64)::bigint`, read as unsigned);
  - the key is the index's primary key (`indexMeta.key`: every source table's row key, deduplicated (a
    key column joined by an equality appears once), in key order;
    a partition column added for MariaDB's partitioning is not part of it);
  - **the exact bytes**: each key value as MariaDB's text protocol renders it (the bytes the core
    already reads, `ParseTime` off, and writes to its TSV: an integer in decimal, a `DECIMAL` with its
    scale, a `DATETIME` as `YYYY-MM-DD hh:mm:ss[.ffffff]`, a string in its bytes), joined by `|`, then
    MD5; the id is the first 8 bytes of the digest, big-endian. Go (`cdc.DocID`) and SQL
    (`dbhelper.DocIDExpr`, MariaDB and PostgreSQL, T23) are tested against each other on the same rows.
- **Refused, with the reason, before anything is written** (the index's schema element): a `NULL`-able
  key column (`CONCAT_WS` skips NULLs: two keys would give one id), a `FLOAT` or `DOUBLE` key column
  (its text form is not stable), a key column in a character set other than utf8mb4, utf8mb3, ascii
  or binary (the SQL form must hash the same bytes). At the apply, a NULL key part or a single integer
  key of 0 or below stops the index with its state (never a guessed id).
- **Collisions, detected by the core, never silent** (a 64-bit hash of 200M keys collides with a
  probability near 1/1000; accepted, so detected):
  - **at the init**: at its last part, the distinct ids against the rows the init read (kept in the
    reader's applied record with each part, so a restart keeps the count); fewer distinct ids is a
    collision;
  - **on the apply**: on the row engines and Manticore, each batch's ids are looked up first (the id
    is indexed there) and an id held by a row with another key is a collision; on the column stores
    (no index to look up), the distinct-id count after each merge (one column scanned, at the merge
    interval);
  - a collision is the state **WARN0376**, a WARNING of the child's HA domain, naming the index, the id and the two keys. On
    an engine where the key is the primary key (the SQL engines) both rows are kept; on Manticore,
    where the id is the document, the row already there is kept and the newer one is not written
    (the state names it). The feed goes on.
- **The option** (T14): the index's `doc-id` in the cluster configuration (`docId` in the index API,
  `doc_id` in the plugin's own index file written by repman), on by default
  for an index added from now on (written explicitly at its creation), off for an index stored
  before (it has none): an existing index does not change. Turning it on or off changes the index's
  definition, so its id, so it is re-initialized. Manticore refuses an index without it unless its
  key is one integer column.
- **Table mode** keeps its source table's own key: no document id (later, if a cross-engine match of
  copies is needed).


## Ready for parallel query

Not a promise: MariaDB is prototyping parallel query
([MDEV-39492](https://jira.mariadb.org/browse/MDEV-39492),
[MDEV-39495](https://jira.mariadb.org/browse/MDEV-39495)). The indexes are built so they would
use it as it comes:

- an index is a denormalized wide table: the joins are done once, at the apply, so a query reads
  one table;
- its partitions are natural units for parallel workers: RANGE partitions only (a period, or a
  fixed-width range of an integer column), never HASH or KEY;
- the row-store indexes are plain MariaDB tables (InnoDB, Aria, TidesDB, RocksDB, S3), readable by
  a parallel query of the server itself, with no DuckDB needed.

## Non-native destinations

**What they are**: Redis, Memcached, Elastic, Kafka, RabbitMQ are
not child clusters. They cannot be a replica of the cluster: no GTID of their own, no failover, no
reseed like a database.

- **The same interface**: each is a replication plugin like every other one on the CDC core: one
  stream per index, the same wire, the same replication interface (its status in the shape of
  `SHOW ALL SLAVES STATUS`, with its kind; start, stop, position reset).
- **The same monitoring**: each is a replication link of the source cluster, an external replica
  row with its kind's logo. Its IO thread is the link to the stream, its SQL thread the apply into
  the endpoint. The same continuity check, the same stopped-following state, the same "))" signal,
  the same SlaveErr rules: a replication is a replication.
- **The endpoint** is the client's: its host, port and credentials. replication-manager does not
  provision it.
- **Where it is added**: on the source cluster, as a new replication link of that plugin's kind.
  The New Child Cluster offers native children only (MariaDB fed by replication, or by CDC with
  the engine choice).
- **Tiers** (decided 26/11): Redis, Memcached and RabbitMQ free; Kafka enterprise; Elastic not
  decided, so enterprise by default. (The Elasticsearch and Kafka destinations of 04/12 are built in
  this public repository like the others; moving them to the enterprise edition is a packaging step.)
- **Redis and Memcached destinations**: coded 03/12, below. A Redis cluster (its own topology,
  replicas included) stays future work; a cluster of memcache is several Memcached apps of the
  cluster, each a MASTER, the keys spread over them by consistent hashing, a parameter of the link.

### Valkey and Memcached destinations (coded 03/12; Valkey enterprise since 04/12)

Valkey is an **enterprise plugin** since 04/12 (`source/repl-mariadb-valkey-cdc` in the plugin signer
repository, signed, tier enterprise; the public `plugins/valkey` stays until the signed plugin is deployed
where the live indexes run, then goes). Memcached is free and stays public. Both on the key-value
destination below (kv.go, public, also Elasticsearch's, the SQL key-value shape's and the mirror's).

Two plugins on the CDC core, one implementation (`plugins/replication/cdc/kv.go`, the `KeyValue`
destination over a `kvStore`, T7): `repl-mariadb-valkey-cdc` (binary `plugins/valkey`, the store
`valkey.go` over RESP, `utils/resp`, shared with the Valkey product monitor, T2) and
`repl-mariadb-memcached-cdc` (`plugins/memcached`, `memcached.go`, the text protocol). Public and free.

- **Set up**: an index of the child with `target-engine = "valkey"` (or `redis`) or `"memcached"`,
  and `target-app` the app (several Memcached apps separated by commas: a cluster of memcache). Index
  mode only, a document id required (`doc-id`), no partitioning, merge interval 0 (no staging). Per
  index: `target-ttl` (seconds each key lives, 0 = no expiry, the default), and for Memcached
  `target-hash` (`ketama`, the only one) and `target-vnodes` (points per app, 0 = 160). Written into
  the plugin TOML as `target`, `target_members`, `target_ttl`, `target_hash`, `target_vnodes`
  (zero values not written: the TOML of every other index is unchanged).
- **The keys**: `<slave_table>:<document id>` holds the row as a JSON object (numbers for the integer
  and decimal columns, `null` for NULL, strings otherwise; the document id is the key, not a field).
  A deleted row deletes its key.
- **The core without SQL on the target** (`cdc.StoreTarget`): the core opens no SQL connection; the
  destination opens its own client (`OpenStore`, the target password of the plugin's environment),
  every hook gets a nil connection, and the core skips its SQL on the target (table checks,
  partitions, staging, ANALYZE, positions). The position is the reader's `applied.json`.
- **Deletes by source key, with a reverse index in the store**: a micro checkpoint carries the changed
  source keys and the rows re-queried (`SourceKeyDeleter`, as Manticore). A source table whose key is
  the index key gives the document id directly. A joined table's key reaches documents the store
  cannot query, so the destination keeps, per joined table and key,
  `<slave_table>:_sk:<md5(source table, key)>` = the set of the document ids it reaches (a Valkey set;
  on Memcached a value of ids changed by gets/cas). A member is checked against its document before
  the delete (a stale member is removed, never followed); a deleted document leaves every set it was
  in. The index's description (columns, key, source tables) is `<slave_table>:_schema`, written at
  the init, read back at a restart.
- **Collisions**: each row's id is read before its write; an id held by another key is WARN0376, the
  key already there kept (as on Manticore).
- **Init**: the core's streamed SELECT into SET batches. Valkey clears `<slave_table>:*` first (SCAN +
  UNLINK). Memcached cannot list its keys: the keys of a former init stay until their TTL, or are
  overwritten.
- **Memcached, no persistence assumed**: an evicted document comes back at its next change; an evicted
  reverse set misses the delete of the documents it held, which stay until their TTL: a TTL is the
  advice on Memcached. The ring is libmemcached's ketama (`target_vnodes` points per app, four per
  MD5 of `<addr>-<i>`): an app added or removed moves only the keys of its arcs; a key written before
  may then stay on its former app until its TTL.
- **A store that comes back empty is told (03/12)**: a Memcached restart (or a Valkey without
  persistence, a FLUSHALL, an eviction of the schema key) empties the store while the position says
  every document is applied; the apply went on writing the new changes into an empty store, a silent
  divergence (seen on a test child after a resize restarted its Memcached app). Each apply now first
  reads the index's schema key (`<slave_table>:_schema`, written with no expiry when the table is
  made, `storeStillHolds`): gone, the apply stops with an error that says the store lost the index
  (the plugin's apply error, WARN0243), and the index is reloaded
  (`replication-plugin-index-actions/reload`). An index whose source is idle is told at its next
  change. Since 09/12 repman starts that reload itself: the plugin reports the index in its status
  (`Status.StoreLost`, by index name, until its process ends), repman raises **WARN0387** (workload
  domain, on the target server) and reloads the index out of the tick (`reloadLostStoreIndex`, at
  most once per 10 minutes per index; its link's WARN0352 says "by its store lost the index"):
  never left failed. That reload is always in place (its table emptied and filled again), never a
  version built beside: the live apply would keep failing on the store's missing index.
- **An init waiting for its source query (09/12)**: a query the source sorts or joins whole sends
  no row for minutes (two dev3 indexes showed 0 rows and "init 0%" for 6 minutes and looked stuck).
  From the moment the init's query is sent until its first row (`selectSource.queryWait`), its
  progress says "waiting for the source query, N s" (`InitProgress.Waiting`): the index's badge
  (settings) and card (dashboard) show it instead of 0 rows, and the link's row says "initial load of
  <index>: waiting for the source query, N s".
- **A source that lost the feed's position (09/12)**: a binlog source that refuses the feed's GTID
  with error 1236 (purged, or a former master's GTID its state lost at a reset) is never retried:
  the capture records it in its State (`NeedsInit`, `sourceLostPosition`), repman keeps the feed
  stopped with ERR00140, and the index's reload (API or GUI) is then in place (a version beside
  would read from the same lost position). Seen on a test child: indexes at a former master's GTID
  retried 1236 for ever after a switchover.
- **Memcached evicts the schema key: written again (09/12)**: Memcached pins no key, so under
  memory pressure it evicts the schema key like any document; the apply then stopped for good
  ("no schema in the store", a test child after a switchover, 09/12). A store that evicts
  (`KeyValue.evicts`, Memcached only) keeps a copy of each schema key it writes in a file of the
  reader (`<plugin>.storeschema.json` beside its TOML, `wire.SchemaCopyPath`; one entry per table of
  the index: bounded), and when the key is gone it writes it again, with no expiry, from the schema
  in memory or that copy (`rewriteEvictedSchema`), and the apply goes on: the documents of a cache
  that were evicted are misses, never wrong values. The rewrite is a tracked state: the plugin's
  status carries it per table for an hour (`Status.StoreNotes`, `wire.StoreNoteHold`, renewed at
  each rewrite) and repman raises **WARN0386** (workload domain, on the target server): the store is
  short of memory. Valkey keeps the error above: a key missing there is a store flushed or restarted
  empty, the index is reloaded (WARN0387); so is a Memcached index whose reader has no copy (made
  before the copy existed). Test: `TestKeyValueEvictedSchemaRewritten`.
- **Valkey**: `SET key value [EX ttl]`, `UNLINK`, `SADD`/`SREM`/`SSCAN` (+ `EXPIRE ttl` on a set), `MGET`,
  pipelined by batches of 1000; `AUTH` with the app's `VALKEY_PASSWORD` (also `REDIS_PASSWORD`,
  `REQUIREPASS`), given in the plugin's environment by replication-manager
  (`replPluginTargetPass`), never logged.
- **Bounds (F4, T18)**: one value read at most 64 MiB, one source key reaching at most 1,000,000
  documents (an error naming the key, never a silent cut), batches of 1000 keys, one connection per
  server with a 60 s deadline per call.
- **Shown as the app's rows**: `App.ReplicationLinks` (monitor_app_replication.go) holds the CDC feeds
  whose target or member is the app's endpoint, so the servers table shows each index as a SLAVE-Idx
  row under the app's MASTER row (`linkRowsOf`), its logo the engine's.
- **Tests**: `kv_test.go` (an in-memory store: inserts, a joined key's change, a driving key's delete, a
  stale member, a collision, the refusals, an integer key, the ring's balance and its stability when
  an app leaves). Live: dev3-cache (valkey1, memcached1) and RapidSpace dm-dwh (valkey1, memcache1).

### Payload and format: the CDC core's one encoder (coded 04/12)

The CDC does not differ between plugins: what each destination writes is decided by two settings of
the index, carried in the plugin TOML (`wire.Config`) and checked against **one capability table in the
core** (`wire.DestinationFormats`, keyed by the destination's kind, `wire.DestinationKindOf`):

| Kind (target-engine) | target-format (default first) | target-payload |
|---|---|---|
| SQL: InnoDB, Aria, RocksDB, TidesDB, PostgreSQL (ColumnStore, DuckDB, S3: `columns` only) | `columns`, `json`, `msgpack`, `avro` | `row`, `event` |
| Valkey (or Redis) | `json`, `msgpack`, `avro`, `columns` | `row`, `event` |
| Memcached | `json`, `msgpack`, `avro` | `row`, `event` |
| Kafka | `json`, `msgpack`, `avro` | `row`, `event` |
| RabbitMQ | `json`, `msgpack`, `avro` | `row`, `event` |
| Elasticsearch | `columns` (the document's fields) | `row`, `event` |
| Manticore | `columns` | `row` |

An unsupported pair is refused when the index is stored (`config.ValidateReplicationPluginIndex`) and
again by the plugin, with the allowed values. An empty value is the destination's default, so every
index stored before has its value implicitly.

- **The shapes on a SQL destination** (`cdc/sqlstore.go`, `ShapedDestination`: every SQL destination
  plugin swaps its destination at start, the plugin itself never decides):
  - `columns` + `row`: the row in its columns, as before.
  - `json` / `msgpack` / `avro` + `row`: **the key-value shape**, the key-value destination (kv.go) over
    an `sqlStore`: `<table>` (`replication_manager_doc_id` primary key, `value` JSON / jsonb for json,
    LONGBLOB / bytea otherwise), `<table>_rm_meta` (the description), `<table>_rm_sets` (the reverse
    sets of the joined keys).
  - `event` (any format): **the changelog**, a stream (below) whose publisher appends one row per change
    to `<table>`: `rm_seq` (the checkpoint) and `rm_n` (its order in it) the primary key, `op`, the
    document id, `gtid`, `ts`, then the row's columns (`columns`; NULL on a delete) or one `value` column
    (the event encoded), its rows and its position (`rm_cdc_store_position`) committed together.
  - Both need a keyed, transactional engine (`wire.RefuseStoreEngine`): InnoDB, Aria, RocksDB, TidesDB
    or PostgreSQL; index mode, no partitioning, merge interval 0. The SQL is `dbhelper` (T1, T23:
    `schema_cdc_store.go`, both engines).
- **Valkey `columns`**: a hash per document (HSET field = column, a NULL column no field, read back by
  HGETALL as the JSON codec's object); the index's own keys stay strings and sets.
- **The payload**: `row` (the default) is the row itself, its columns and values, no envelope (unlike
  Debezium: no before/after, no op). `event` wraps it: `{op, id, table, gtid, ts, row}`, `op` `upsert` or
  `delete` (the core applies an index by key: it does not tell an insert from an update), `id` the
  document id as decimal text (a 64-bit unsigned number, past what a JSON reader's double holds), `gtid`
  and `ts` the checkpoint's (`cdc.CheckpointTeller`), `row` null on a delete. A delete stays a delete:
  a tombstone on Kafka (after the delete event with `event`), a key, document or row deleted elsewhere.
- **The encoder** (`plugins/replication/cdc/encoding.go`, `RowCodec`): one interface, `Encode(RowEvent)` and
  `Decode`, built from the index's columns and their MariaDB types (`NewCodecColumns`). **json is the
  public format**, built in: an object of the columns in order, numbers for the numeric columns, null for
  NULL, byte for byte the value the Valkey and Memcached destinations wrote since 03/12. **msgpack and avro
  are enterprise formats**, registered by `cdc.RegisterFormat` from the signer repository's
  `source/cdc-formats` (imported by the enterprise plugins); a public plugin asked for them says so.
  - msgpack: a map of the columns in order; integers as integers, FLOAT/DOUBLE as float 64, DECIMAL and
    BIGINT UNSIGNED as their exact digits.
  - avro: a record derived from the columns (each a union of null and `long` | `double` | `string`), the
    event payload a record `<table>_event`, its schema in Avro's parsing canonical form; Avro's
    **single-object encoding** (`C3 01`, the CRC-64-AVRO fingerprint, the body) by default, **Confluent's
    wire format** (`0`, the schema id, the body) with `target-schema-registry` (Kafka).
- **A change of format or payload on a live index** takes effect at its next init (a rebuild): the
  key-value destinations and the mirror keep the format in the index's description and refuse a
  mismatch with that reason, never half the values in one format and half in another.

### Stream destinations: one path, a mirror and an outbox (coded 04/12)

Kafka, RabbitMQ and the SQL changelog publish an index as messages into a log that is never read back
(`cdc/stream.go`, `Stream`). A product brings a `StreamPublisher` only (`Open`, `Prepare` its topic,
exchange or table and the schema, `Publish` messages and position in one transaction, `Position`), the
rest is one code path:

- **The mirror**: the CDC keeps its own state of the index in the child's database (`state_target`, the
  target of the child's own feed, its password `REPMAN_REPLPLUGIN_STATE_PASSWORD`; a changelog's target
  itself): the key-value destination over an `sqlStore`, `<table>_rm_mirror` (the documents as encoded),
  `_rm_meta`, `_rm_sets` (the reverse sets of the joined keys), like the staging tables of an index child.
- **Joined tables**: a joined table's change finds the documents it reaches in the mirror, never in the
  destination; the core re-queries their rows (`unpackBySourceKey`), each recomputed document is one
  message (a category renamed: one message per product of it), a document that left the join a delete
  (a tombstone, a delete message). No index is refused for a join.
- **Exactly once, the transactional outbox**: a checkpoint's mirror changes and the messages they make
  (`<table>_rm_mirror_rm_outbox`, one per document, its last change wins) and the mirror's position are
  committed in one transaction of the child's database; then the outbox is published with the position in
  one transaction of the stream (`Publish`); then emptied. At start (`Committed`) a mirror ahead of the
  stream publishes its outbox again: a kill -9 at any moment loses nothing and writes nothing twice.
  A large checkpoint (an init part) is published in transactions of 10000 messages, each recording its
  progress in the stream's position (`Partial`, the last message's table and order); a restart, or the
  core applying the checkpoint again after a failed publish (`replay`: the mirror is not changed twice),
  resumes after it. (RabbitMQ raised its memory alarm, publishers blocked, on one transaction of an
  init part of 170000 messages.)
- **Collisions** are checked against the mirror (WARN0376), as on Valkey.
- **One message per value**: the apply re-queries the joined rows from the source, which may already
  hold a later checkpoint's value; a document written back, within a checkpoint, to the value the
  mirror held before it makes no message (`sqlStore.orig`). So a later value is published once, early,
  never again with its own checkpoint, and a document deleted and written back unchanged makes no
  delete. With the event payload every value carries its checkpoint's gtid and ts: one event per
  checkpoint that touches the document.

**DuckDB and ColumnStore versions** (08/12). A DuckDB index builds its versions beside the live
index like InnoDB: the enterprise plugin is a plain destination (`versioned`, `versionBuildsBeside`),
`emptyOrMake` makes `<t>_<uuid>` and the plugin's Create converts it to DuckDB, the switch is one
RENAME TABLE (seen on a test child: the version built 07:49-08:23, RENAME then DROP of the old one).
Its version load was one writer (102k rows/s) and, in its first load window, deleted its keys (each
DELETE a scan of the table on every core: 5,000 rows/s for 16 writers). Now: a version's table made
by this process loads its init without a delete pass from the first part (`versionTableMade`: the
parts are `Fresh`; a failed part brings the deletes back, a process that did not make the table
deletes on its first part as before), and the plugin declares `ConcurrentInitLoader` for DuckDB, so
the parts of a load window write the one table at once (16 writers 1.1M rows/s on a test host).
ColumnStore builds versions by default (`replication-plugin-columnstore-versions`, on since this
test; off builds in place). The swap was tested on MariaDB 12.3.4 with the engines bundle (ColumnStore
25.10.8, DuckDB), 4 sessions reading during `RENAME TABLE t TO t_old, t_new TO t`: every read saw the
old or the new table, none failed. A view over a ColumnStore table follows the swap (bound by name).
A view over a DuckDB table fails on that engine whatever the swap (error 122, the select handler
sends the view's name to DuckDB; ALGORITHM=TEMPTABLE fails too): to check on the child's own views.

**MyRocks version loads: plain LOAD DATA, small parts** (08/12): a version's init part into a RocksDB
table is one LOAD DATA in one transaction, like InnoDB. MyRocks' bulk load mode (`rocksdb_bulk_load`)
was tried and removed: it ingests each part's SST files at the bottom of the tree and refuses rows
overlapping the table's (Error 4055, sorted or not), which the parts of one partition can do, and an
unsorted bulk load sorted in memory, about 130 MB a session, part of it kept: 16 sessions killed a 16
GB server three times. A part's transaction holds its rows' write batch and one row lock each until
the commit, so RocksDB parts are kept small through `replication-plugin-restore-batch-gb` (about 0.1
GB, about 1M rows: under `rocksdb_max_row_locks`' 1M default), and the analytic tag's
`loose_rocksdb_max_row_locks` stays the safety net. The pool's writers are bounded by the writer memory
over the measured cost of one such writer (`InitWriterCoster`, `rocksdbWriterMB`).
A MyRocks version is loaded straight into its table's partitions (`VersionPartitionLoader`, LOAD DATA
... PARTITION (p), `dbhelper.LoadDataLocalPartition`): MyRocks refuses EXCHANGE PARTITION with any
table, even one of the same definition, PK only (Error 1736, tested 08/12 on 12.3.4: InnoDB exchanges
the same tables), so the per-partition load tables of the other engines could never be put in place.
The version table is made partitioned and its partitions added ahead as for the others; the parts of a
partition are written one after the other (`orderTurns`), the init-end has no exchange to run.

**MyRocks version loads: commits in the middle** (09/12, `rocksdbLoadCommitRows`,
`dbhelper.SetRocksdbLoadCommitRows`, `replication-plugin-rocksdb-commit-rows`, wire
`rocksdb_commit_rows`): the LOAD DATA of a version's init part (`TableFiles.Fresh`: its rows new to
the table, no delete pass) into a RocksDB table runs with `rocksdb_commit_in_the_middle = 1` and
`rocksdb_bulk_load_size = <rows>` on its session, given back after (`SET SESSION ... = DEFAULT`), also
when the load fails. Never `SET GLOBAL`, never another engine, never a live checkpoint nor a part with
a delete pass (their one transaction carries the position, or replaces the rows). A session whose
restore fails (or times out, `sessionRestoreTimeout`) is dropped from the pool (`dropConn`), never
handed back with commits in the middle; the load's own outcome is kept.

Why: in one transaction MyRocks keeps the whole part (about 1M rows x 3 keys) in its write batch and
writes it at the commit. RocksDB joins a write group only while the group stays under
`max_write_batch_group_size_bytes` (1 MB by default): a batch of hundreds of MB is always written
alone, its WAL write and memtable insert serialized behind the others'. On a 214M-row index
(RapidSpace, 16 cores) 7 of the 8 writers sat in "Commit" 3 to 19 s each, "1.0 writes per commit
group", disk 7%, CPU 96% idle: 38.5 min against 15.7 on InnoDB. Commits small enough to group (a batch
under 1 MB: about 1000 rows of 3 keys) are written together, their memtable inserts concurrent
(`rocksdb_allow_concurrent_memtable_write`, on in MariaDB's default).

Atomicity: a part is no longer one transaction. That is acceptable on a version's table only: a part
cut by a failure has its rows in the version's table, never in the live one; the part is applied
again with its delete pass (`initPartFailed`: its own rows replaced), and the version's count is
checked against the source at its init-end (a version short of rows is never switched in, it is
built again).

Writer memory: with commits in the middle one writer holds `rows` rows of write batch, not its
part: `InitWriterMB` gives `rocksdbCommitWriterMB` instead of `rocksdbWriterMB`, so the pool of
`replication-plugin-init-writer-memory-mb` runs more writers (64 MB against 160: more than twice as many writers in the same budget).

Measured (09/12, a test child, MariaDB 11.8.9, a 24.0M-row RocksDB index partitioned by id, 8
writers, 0.1 GB parts, block cache 128 MB; a reload each, count and checksum equal to the source's
join every time). The build there is bound by its source read (77 to 95 s whatever the setting), so
the writers' own time (`write part`, summed over the 32 parts) is the measure:

| rows per commit | write part (s) | writes per group | LOAD sessions sampled in Commit | memory outside the memtables |
|---|---|---|---|---|
| 0 (one transaction) | 401 | 1.00 | 29 of 121 | +1.36 GB |
| 250 | 233 | 2.10 | 0 | +0.46 GB |
| 500 | 349 | 1.99 | 0 | +0.40 GB |
| 1000 (default) | 262 | 1.76 | 1 | +0.49 GB |
| 10000 | - | 1.01 | 6 | - |
| 50000 | 317 | 1.00 | 6 | - |

From 10000 rows a commit's batch passes 1 MB and is written alone again (1.0 writes per group). The
default, 1000, is MyRocks' own `rocksdb_bulk_load_size` and keeps the batch of a row of a few
hundred bytes under 1 MB. The writer's cost, `rocksdbCommitWriterMB`, is 64 MB (about 60 MB a writer
measured).

**Elasticsearch versions beside the live index** (07/12, `elasticsearch_versions.go`): an
Elasticsearch index without `target_name` is versioned by the core like ClickHouse and Manticore
(`VersionTables`, through `KeyValue` when its store is a `kvVersionStore`; `VersionsTables` says so
from the configuration, before the store is opened, so the capture builds a reload beside the live
stream; Valkey and Memcached still build in place). A version is its own documents' and meta indexes
`<t>_<uuid>` and `<t>_<uuid>-rm-meta`; `<t>` and `<t>-rm-meta` are aliases. The switch
(`RenameTables`) moves both in one `_aliases` call (atomic in Elasticsearch: a reader sees the old
index or the new one); the front's own index keeps its version's name (`<t>_<old uuid>`), dropped
with that version (`DropTable` deletes only indexes no other alias names). An index made before
versions (a concrete index `<t>`) is deleted, then aliased, by the first switch: the one gap. A
reload used to delete the live index (count 0 for the whole load).

**Parallel init of the key-value destinations** (04/12): the key-value destination (Valkey,
Memcached, Elasticsearch, the SQL key-value shape) is an `InitRowsSplitter`, like Manticore: an init part
is applied by `replication-plugin-threads` workers, its documents distinct and the reverse sets taking
concurrent adds (SADD, cas retries, `retry_on_conflict`, INSERT IGNORE). A stream's mirror is written in
one transaction and is not split. The checkpoints after the init keep one apply at a time; per-key
parallel workers for them, and several Kafka producers or RabbitMQ channels per checkpoint, are the next
step (each worker its own transaction and position, the checkpoint's position the lowest of them).

### The cpimport loader (ColumnStore versions, 08/12)

**Why.** A ColumnStore index loads through LOAD DATA, which MariaDB pipes row by row from one
`mariadbd` thread into a cpimport child: 168k to 248k rows/s, one core. cpimport fed directly reads
1.92M rows/s from stdin, 2.38M with `-r 4 -w 8` (more threads add nothing): about ten times faster.
Two loaders on one ColumnStore table do not work: the second LOAD DATA or cpimport waits for the
table lock about 10 s, then fails with ERROR 1030 and its rows are lost. ColumnStore needs a
`/dev/shm` of about 2 GB, otherwise its workernode dies ("DBRM is in READ-ONLY mode").

**Measured** (dev child, ColumnStore 25.10 from the engines bundle, TPC-C order_line: 15.13M rows):
a version reload loaded by cpimport in 15 s (1.0M rows/s; cpimport 1.5 to 2.8 cores in the jobs
container, the server idle), by LOAD DATA in about 38 s (about 400k rows/s, 1.8 cores in `mariadbd`);
the first init by LOAD DATA about 190k rows/s. The checksum per warehouse and district (count, sums,
`BIT_XOR(CRC32(...))` of every column) equal to the parent's InnoDB table. The rows cross the network
from replication-manager's host (about 75 MB/s there): below the 2M rows/s of a local stdin. dbjobs'
poll adds about 30 s before cpimport starts, so the loader pays off on tables larger than a few
million rows.

**Setting.** `replication-plugin-columnstore-cpimport`, off by default (cluster setting, its switch in
the analytic child settings), written into the index TOMLs as `columnstore_cpimport` with
`cpimport_bind` (repman's `http-bind-address`) and `cpimport_ports`
(`scheduler-db-servers-sender-ports`, the range the database nodes reach repman on; empty: a port the
system chooses). Only a **version's init** of a ColumnStore index uses it (a version built beside the
live table, not partitioned, its table made by this process); the live stream keeps LOAD DATA.

**The flow** (no file: the request and the result go over the plugin's wire):

1. Plugin (`plugins/replication/cdc/cpimport.go`): at the first part with rows, it opens a TCP
   receiver for the version's table (the first free port of `cpimport_ports`) and adds a
   `wire.CpimportRequest{ID, Schema, Table, Addr, Token}` to every status line until answered. The
   parts of the init are streamed **in order**, in the order the apply reaches them, into the one
   connection that sent the token first, re-encoded for cpimport (`wire.EncodeCpimport`).
2. repman (`cluster/cluster_replplugin_cpimport.go`): a new request ID arms the jobs task `cpimport`
   on the child's server, the remote backup's path: the cookie dbjobs finds through
   `needs/cpimport`, then `receive-task/cpimport` answers `RECEIVER_PORT=<port>
   CPIMPORT_ARGS=<base64>` (the token, the database, the table, then `wire.CpimportArgs()`). The
   port is kept out of the sender ports while armed. A request the plugin drops is withdrawn.
3. dbjobs (`share/configurator/overlay/mariadb/generic/init/dbjobs_new`, `run_cpimport`): a preflight (cpimport in the image or the
   engines bundle's ColumnStore, `/etc/columnstore/Columnstore.xml`, `/dev/shm` of 1 GB or more, the
   DBRM controller 8616 and the WriteEngineServer 8630), then `exec 4<>/dev/tcp/<repman>/<port>`, the
   token written first, and `cpimport -s '\t' -E '"' -e 0 -r 4 -w 8 <db> <table> <&4`. It
   reports `job-state/cpimport/done|error` with the body's `result` member
   (`replication-manager-cli job state --result`): rows, refused rows, exit code, message, preflight.
4. repman writes `Input{Type:"cpimport-result"}` with `wire.CpimportResult{ID, Rows, Errors, Exit,
   Message, Fallback}` on the plugin's stdin (the frame channel of the restores and the stream keys).
5. The plugin ends the init only when cpimport loaded every row it streamed and refused none; then
   `finishInit` as for LOAD DATA (the rows checked against the source's count, the version's catch-up
   and switch).

**Failures.**

- The load never started (no connection within 3 min, or a fallback answer: the preflight failed,
  no API jobs mode, the setting off, the target not a running server): nothing was streamed, the
  part and the rest of the init go through LOAD DATA. A failed preflight raises **WARN0383** on the
  server (configuration domain) until a load succeeds there.
- A load that broke after its first row (the stream, cpimport's exit code, a refused row, a count
  that differs): the version is dropped and built again from scratch (`rebuildVersion`, the path of
  a version a stop interrupted: its abandon mark tells the publisher), with LOAD DATA for that table
  in this process.
- A version dropped (aborted, abandoned) closes its load: the stream breaks, cpimport rolls back.

**Position.** A version's build is never resumed after a restart (it is dropped and built again), so
its recorded position over parts streamed but not yet confirmed is never used to skip rows; the init
is not done, nor the version switched, before cpimport's result says every row is loaded.

**Never two loaders on one table.** One session per table in the plugin (a second is refused, no LOAD
DATA into a table a session holds); one armed load per server and per table in repman (the jobs
task's slot: a second request waits and its plugin falls back after its pickup wait).

**The format** (`wire.EncodeCpimport`): what LOAD DATA stores, checked on ColumnStore 25.10 against
LOAD DATA and InnoDB with NULL, empty strings, tabs, newlines, carriage returns, quotes, backslashes,
the text `\N`, DECIMAL and DATETIME(6) values. LOAD DATA's escapes are undone; NULL is `\N`; a value
holding a tab, a newline, a carriage return or a double quote, and the empty string, are enclosed in
double quotes with a backslash and a quote inside escaped by a backslash (cpimport's default escape,
which acts inside an enclosure only; `-C '"'` broke a newline inside an enclosure); any other value
as it is (outside an enclosure a backslash is data). ColumnStore stores the empty string and the text
`\N` as NULL with either loader. One difference: a NUL byte is kept by cpimport, where LOAD DATA cut
the value at it (InnoDB keeps it).

**cpimport in the jobs container.** The front end runs `/usr/bin/cpimport.bin` by its full path (the
node is a PM): from the engines bundle, `run_cpimport` links it there in the jobs container. It runs
as the owner of `/var/lib/columnstore` (the server's processes' user), so the extents it writes stay
theirs. Its front end can exit 0 when the loader failed ("Error in loading job data"): dbjobs reads
the output, and the plugin checks the rows loaded against the rows streamed anyway.

**Provisioning.** The jobs container of a ColumnStore server mounts ColumnStore's storage, its
configuration (read-only) and the server's `/dev/shm` (where the BRM lives), and that `/dev/shm` is
capped at 2 GB (it was 512 MB). Both come with the service definition, re-rendered at a restart from
repman: no reprovision. cpimport comes from the image (signal18/mariadb-columnstore) or the engines
bundle, mounted read-only in the jobs container.

### The sort key of a version (09/12)

**Why.** The source is read in its primary key's order (the publisher's ranges of the driving key),
so a version's rows reach the target in that order. ColumnStore writes a string of 9 characters or
more into a dictionary and deduplicates a value only when it comes back close by: an item's name
(100,000 distinct, scattered over the sales in primary-key order) wrote about one dictionary entry
per row, 4.86 GB on a 214M-row index, and the items' GROUP BY took 117 s. On 10M rows: 194 MB of
dictionary and 3.76 s in primary-key order, 18 MB and 0.51 s sorted by `i_id` (cpimport and LOAD DATA
alike, utf8mb4 and latin1). `replication-plugin-load-pk-order` decides the writers' turns per
partition, not the rows' order.

**Setting.** Per index, `sort-key` (`[[<cluster>.replication-plugin-index]]`, `sortKey` in the index
API `replication-plugin-index-actions/put`, **Sort key** in the index form of the analytic child
settings, shown on the index line): the columns of the index's rows, separated by commas, at most 8.
Empty (the default): nothing changes. Written into the index TOML as `sort_key` (`wire.Index.SortKey`).
It is not part of the index's id (`indexID`): changing it builds nothing, the next reload (or build)
takes it.

**Measured** (dev child, ColumnStore 11.8 from the engines bundle, LOAD DATA, 9,982,900 rows of sales
joined to 100,000 items, `i_name` a 20-character string; two indexes of the same query, one with
`sort-key = "i_id"`): the `i_name` dictionary 138.8 MB in primary-key order; sorted, 26.0 MB with
parts of 0.1 GB (10 parts), 15.5 MB with one part of 1 GB sorted in 2 runs (256 MB of sort
memory, WARN0385 raised), 14.2 MB sorted whole (512 MB). All the columns: 492.8 MB against 296.8 MB.
`SELECT i_name, COUNT(*), SUM(amount) ... GROUP BY i_name`: 1.60 to 1.88 s against 0.37 to 0.51 s.
Count and checksum (`SUM(CRC32(CONCAT_WS(...)))` of every column) equal to the source's for both.

**Where it sorts: in the plugin, per part, never on the source.** `runInit`'s `send` sorts each part
(each destination partition of it) before it is mapped and handed to its upload
(`sortKey.sortCut`, `plugins/replication/cdc/sortkey.go`): both the parallel readers and the one
streamed SELECT go through it. No ORDER BY is sent to the source: a sort of a non-indexed column on
the client's production server is the load F1 and F2 forbid. Within a part (1 GB by default, about
7M sales rows) each item comes back about 50 times, so the dictionary shrinks by about that factor;
a reload is then a set of sorted runs of one part each. The live stream (micro checkpoints) is not
sorted.

**Order.** An integer column (`TINYINT` to `BIGINT`, unsigned too) by value; any other column by its
encoded bytes (equal values together, a date or a datetime in time order, a string in byte order);
NULL first; ties keep their source order (a stable sort). Each entry holds the line's place and the
first key (parsed when an integer); the next keys are read from the lines on a tie.

**Bounded (F3, F4, T18).** One entry of 32 bytes per row, at most
`replication-plugin-sort-key-memory-mb` (default 256, about 8M rows; `sort_key_memory_mb` in the
plugin TOML; GUI **Sort Key Memory (MB)**) at once, and one part sorted at a time in the process
(`sortMu`). A part with more rows is sorted in runs of what the memory holds, each sorted alone,
never held whole: its values are grouped within each run. The sorted rows of a spooled part are
written into a new spool file (disk) and the old one released: a spooled part is never copied into
memory (the mapped pages are the page cache's). A part in memory (no spool directory: tests) is
copied once.

**State.** A part sorted in runs, a column the index's rows do not have, a refused engine or a shadow
engine leave the parts unsorted or partly sorted, with the reason in `Status.SortKeyNotes` (per
index, per destination table, set again when that table's init starts) and **WARN0385** on the
target server (workload domain) until the next build of the index sorts it whole. The index status
shows it (`sortKeyNote`, the "Sort key" line of the index in the dashboard).

**Engines** (`wire.SortKeyRefusal`, checked by repman at the put and again by the plugin):

| Engine | Sort key | Why |
|---|---|---|
| ColumnStore | taken | its string dictionary deduplicates close values; each extent's min and max eliminate it from a scan |
| DuckDB | taken | each row group's dictionary and run-length encoding, and its min and max (zone map) |
| S3, packed Aria | taken | their blocks compress better with equal values together |
| InnoDB, RocksDB, TidesDB, PostgreSQL | refused | stored in primary-key order: rows loaded in another order cost random inserts for no gain |
| Aria | refused | a heap without compression gains nothing |
| ClickHouse | refused | it sorts every insert by its table's own ORDER BY (the index's primary key) |
| apps (Elasticsearch, Kafka, Valkey, Memcached, Manticore, RabbitMQ) | refused | documents, not a table's parts |

An empty target engine is refused unless the index's destination is a column store's (`duckdb`,
`s3`): the child's default engine is a row store. With a `shadow-reload-engine` other than the target
engine it is refused: the version moved to its target engine by an ALTER is copied in its primary
key's order, the sort lost.

### Elasticsearch destination (coded 04/12)

`repl-mariadb-elasticsearch-cdc` (binary `plugins/elasticsearch`), the **KeyValue destination** (kv.go)
over an `esStore` (`plugins/replication/cdc/elasticsearch.go`): the same deletes by source key, collision
checks, init and restart as Valkey (T2), only the store differs.

- **Set up**: an app from the `elasticsearch` template, then an index with `target-engine =
  "elasticsearch"`, `target-app` the app, optionally `target-name` (the Elasticsearch index; empty: the
  slave table lowercased). Index mode, a document id, no partitioning, no TTL, no merge interval.
- **The documents**: one per row, `_id` the index's document id, the row's columns its fields (format
  `columns`: the JSON codec's object; with `event`, the event object); the `_bulk` API (`index`,
  `delete`, 10,000 actions per call: `kvBatcher`), `_mget` to read (real time, no refresh needed). A
  deleted row is a document delete.
- **The fields are typed** at the init from the columns' MariaDB types (`kvMapper`, an explicit
  mapping): integers `long` (`bigint unsigned` `unsigned_long`), DECIMAL(p,s) a `long` holding the
  value x 10^s (cents for a DECIMAL(6,2), written and read back by digits, never through a float; the
  scales in the mapping's `_meta.replication_manager.scaled_decimals`, so a reader divides), floats
  `double`, datetime,
  timestamp and date `date` (`yyyy-MM-dd HH:mm:ss`, `ignore_malformed`: a zero date stays in `_source`),
  char/varchar/enum/set `keyword` with a `.text` full-text subfield, text/blob/json `text` with a
  `.keyword` subfield. Dynamic mapping guessed them from the first value: a datetime was a text field
  (no `date_histogram`), a decimal a 32-bit `float`.
- **Exact money** (04/12): Elasticsearch's sum aggregation adds in double, exact for integers up to
  2^53. A DECIMAL of more than 15 digits (one value past 2^53) refuses the index; otherwise the mapping
  records `max_exact_rows` = 2^53 / (10^p - 1) (9,007,208,254 rows for a DECIMAL(6,2)), and an init of
  more rows fails at its end (InitFinished) instead of giving sums that drift. A `double` or a
  `scaled_float` was refused: their sums are binary fractions, off by cents over millions of rows.
- **No reverse sets** (`kvSearcher`, 04/12): the documents a changed joined key reaches are found by a
  search on their fields, as Manticore's `DELETE ... WHERE` does: one `_refresh`, then one `_msearch` of
  `term` filters per 100 keys (`must_not exists` for a NULL), a key past 10,000 hits read whole through a
  point in time sorted on `_shard_doc`. Before, every document added its id to one set per joined table
  by a painless scripted update (an item's set grew to about 2,000 members at 212M rows, every add
  rewriting it). An index written before keeps its sets in its meta index, no longer read nor written.
- **The destination's records** in `<index>-rm-meta` (mapped `dynamic: false`, so nothing of it is
  indexed): `_schema` (the description, as `{"v": ...}`).
- **Shards**: the documents' index gets one primary shard per processor of the busiest data node
  (`allocated_processors`, the app's cores; 1 to 32): an aggregation runs one thread per shard, a
  composite aggregation never splits within one (one shard used under 2 of 16 cores on the bench).
- **Init** (`kvIniter`, like Manticore's, 04/12): both indices dropped and made again, the fields typed,
  `refresh_interval -1` and no replica during the load; the rows written without the `_mget` id lookup
  nor any delete (the index this process made holds none of the keys), one writer per init slice (the
  core already splits a part over `replication-plugin-threads`). At its end (`InitFinished`) the refresh
  and `auto_expand_replicas 0-1` come back and the documents are counted: fewer than the rows applied is
  a collision, reported (WARN0376) and an error. A process restarted during the init looks every batch
  up again and checks nothing at its end.
- **Auth**: basic, user `elastic`, the target password = the app's `ELASTIC_PASSWORD` secret (given by
  `replPluginTargetPass`, never logged). Plain HTTP on the cluster network (the template keeps TLS off on
  the HTTP layer).
- **Bounds**: 60 s per call, 64 MiB read per answer, 1,000,000 documents per joined key.

### Kafka destination (coded 04/12, enterprise)

`repl-mariadb-kafka-cdc`, an **enterprise plugin**: its source is in the private plugin signer repository
(`source/repl-mariadb-kafka-cdc`, signed, manifest tier enterprise; a public build says so,
`cdcPluginDef.enterprise`, `replPluginAllowed`), a `StreamPublisher` on the stream destination above, on
franz-go (`github.com/twmb/franz-go`: pure Go, the only client with a transactional producer; also the
public Kafka monitor's client).

- **Set up**: an app from the `kafka` template, then an index with `target-engine = "kafka"`,
  `target-app` the app, optionally `target-name` (the topic; empty: the slave table), `target-format`,
  `target-payload`, `target-schema-registry`.
- **The messages**: one per document changed, key the document id as decimal text, value the row
  encoded, headers `rm-format`, `rm-payload` and, for Avro without a registry, `rm-schema` (the
  fingerprint in hex). A deleted document is a **tombstone** (with `event`, a delete event first).
  Partitioned by the key (Kafka's murmur2). The topic is made at the init when missing: compacted with the
  row payload, deleted by retention with `event`; never emptied: a new init writes every row again.
- **Publish**: one producer transaction (transactional id `repman-cdc.<source cluster>.<topic>`), the
  outbox's messages then a record on `<transactional id>.position` (the whole position and the indexes'
  descriptions); a consumer reading committed records sees each checkpoint once, whole; a kill -9 is
  fenced and aborted by the broker at the next start.
- **Connection**: PLAINTEXT, no SASL (the template's listener is on the cluster network only). Bounds: a
  transaction times out after 10 min, an admin call after 60 s, 1000 messages per synchronous produce.

### RabbitMQ destination (coded 04/12)

`repl-mariadb-rabbitmq-cdc` (binary `plugins/rabbitmq`, free), a `StreamPublisher` on the stream
destination above (`plugins/replication/cdc/rabbitmq.go`), on the official AMQP 0-9-1 client
`github.com/rabbitmq/amqp091-go` v1.16.0 (pure Go, maintained by the RabbitMQ team, no dependency).

- **Set up**: an app from the `rabbitmq` template, then an index with `target-engine = "rabbitmq"`,
  `target-app` the app, optionally `target-name` (the exchange, default `repman-cdc`, a durable topic
  exchange declared when missing), `target-routing-key` (`table`, the default: the slave table; `id`: the
  document id), `target-format`, `target-payload`.
- **The endpoint**: the template's app port is the management API (15672, the monitor's); the CDC publishes
  on AMQP 5672 (`App.cdcEndpoint`), as `RABBITMQ_DEFAULT_USER` with the app's `RABBITMQ_DEFAULT_PASS`.
- **The messages**: persistent, one per document changed, `content_type` the format's, `message_id` the
  document id, headers `rm-op` (`upsert` | `delete`), `rm-id`, `rm-table`, `rm-format`, `rm-payload`, and for
  Avro `rm-schema` (its schema published once with the routing key `_schema.<slave table>`). A delete has
  an empty body and `rm-op = delete` (the delete event with the event payload). A message the exchange
  routes to no queue is dropped by the broker: bind the queues before the init.
- **Publish**: the channel in AMQP transaction mode, the outbox's messages and a position message on the
  durable queue `<id>.position` (`x-max-length` 1) committed by one `tx.commit`, whose commit-ok is the
  broker's confirm for the whole checkpoint (confirms and transactions cannot share a channel).
- **Bounds**: 60 s per broker call (the connection closed when it is passed), heartbeats every 10 s.

### ClickHouse destination (coded 07/12, enterprise)

`repl-mariadb-clickhouse-cdc`, an **enterprise plugin** (signer `source/repl-mariadb-clickhouse-cdc`,
manifest tier enterprise, `enterpriseOnly` here): an index of a query, or a table copy (index `mode =
"table"`), kept in a ClickHouse app of the child. A **store target** (`StoreTarget`): the core opens no
SQL connection to ClickHouse, the plugin speaks its HTTP interface. Two core changes: `applier.partitioned`
is nil for a store target, so the core never reads, adds nor drops SQL partitions on it, while the
publisher still splits each part's rows by destination partition; and **the versions of a store target**
(`VersionTables`, below), so a reload is built beside the live table as on a SQL target.

- **Set up**: an app from the `clickhouse` template (cloud18-templates: the official
  `clickhouse/clickhouse-server` 26.8 LTS image, `app-stateful`, a failover volume, its `default` user's
  password `CLICKHOUSE_PASSWORD` generated for the app), then an index with `target-engine =
  "clickhouse"`, `target-app` the app. Partitioning and table mode are taken (the only app engine that
  takes them, `isAppTableEngine`); the document id is optional; `partition-purge-after-days` is refused
  until it is built. The endpoint is the app's port (8123), its user `CLICKHOUSE_USER` (`cdcEndpoint`), its
  password the app's secret (`appProductPasswordKeys`), given in the plugin's environment, never logged.
- **The table** (`TableMaker`): the index's columns in the rows' order, then `replication_manager_version
  UInt64` and `replication_manager_deleted UInt8`; `ReplacingMergeTree(version, deleted)` `ORDER BY` the
  index's primary key (the schema element's `Key`: the source row keys, then the partition column),
  `PARTITION BY` the partition rule (`toYYYYMMDD`, `toMonday`, `toYYYYMM`, `toYear`; `intDiv` for a range
  of ids). Types: integers of the same width and sign, **DECIMAL as `Decimal(P,S)` (exact sums)**, DATE
  `Date32`, DATETIME and TIMESTAMP `DateTime64(fsp, 'UTC')` (the wall-clock text kept), the strings,
  binaries, JSON and TIME `String`, Nullable as the column (`allow_nullable_key` when a key column is). A
  bloom filter per source key column that does not lead the key. When the server knows them, the settings
  that merge a partition idle for an hour into one part and drop its deleted rows in that merge
  (`min_age_to_force_merge_on_partition_only`, `enable_replacing_merge_with_cleanup_for_min_age_to_force_merge`):
  deletes do not accumulate (F4).
- **The apply** (`SourceKeyDeleter`): per checkpoint a version `v` from a clock that never goes back
  (in the process, nor below the table's highest version, read once per process); the rows the changed
  source keys reach found in ClickHouse with `FINAL` and written again deleted at `v` (the keys as an
  external table, one `INSERT ... SELECT ... FROM t FINAL WHERE key IN (SELECT * FROM rm_keys)`); the
  keys a checkpoint deletes written deleted at `v` straight from its file; its rows inserted at `v + 1`
  with `INSERT ... SELECT *, v+1, 0 FROM input(...) FORMAT TabSeparated`: the checkpoint's files go as
  they are (the core's TSV is ClickHouse's TabSeparated), ClickHouse parses them. **A checkpoint's deletes run at its
  commit**, after all its rows, before its position (`CommitCheckpoint`): ClickHouse has no transaction
  over several inserts, and the core applies one checkpoint in several calls (the changed keys in one,
  each destination partition's rows in others, the keys first); a reader between them saw every row a
  changed customer reaches missing (201,000 to 273,000 rows short under `FINAL` during reload tests on
  dev3, 07/12). Deferred, a reader may see a row about to be deleted for a moment, never miss one that
  stays (a delete keeps its call's version `v`, below every row of the checkpoint). A version's
  sub-stream (no client reads it before its switch) deletes at once. A row re-queried
  survives the deletes of its change; a row reached and not re-queried is gone; a NULL key reaches the
  NULL rows (`transform_null_in`). Without `FINAL` the reach could take an old version's value and delete
  a row whose key moved.
- **The init**: each part's partitions written at once (`replication-plugin-threads`), an unpartitioned
  index's part in one slice per thread (`InitRowsSplitter`). Every build is a **version** of the core
  (CDC_S3_STREAM.md, "The init and the reload of an index", "The reseed of a reader"): its table
  `<table>_<uuid>` made by the plugin at the `-schema` element, loaded with plain inserts (no delete pass),
  its count with `FINAL` checked against the rows the init applied (`InitFinisher`, told the version's
  table; a count that differs fails the index, the version is never switched in). A reload is built
  beside the live stream from its own sub-stream while **the live table keeps applying the live
  stream**, caught up, then switched by the core through the plugin's `RenameTables`: `EXCHANGE TABLES`
  (atomic for a reader) then a `RENAME` of the old table to `<table>_<its uuid>`, dropped after the
  rollback window. A build a stop interrupted is dropped and built again, as on a SQL target.
- **Store versions** (`VersionTables`, `version_store.go`, coded 07/12): the core's version lifecycle
  (start, build beside from the sub-stream, catch-up, switch, rollback window, interrupted and abandoned
  versions, a switch a stop cut, the space check) runs for any store target that implements five table
  operations: `TableExists`, `TablesWithSuffix`, `DropTable`, `RenameTables` (one switch a reader sees at
  once) and `SpaceForVersion`; it makes the version's table itself (`TableMaker`, the `-schema` element
  naming `<table>_<uuid>`). The core calls them where it calls dbhelper on a SQL target (`tableExists`,
  `tablesWithSuffix`, `dropTableOn`, `renameTables`). A store target without them (Manticore,
  Elasticsearch, the key-value stores, the streams today) builds in place as before; each gets versions by
  implementing the five operations (Elasticsearch: an index per version and an alias swap).
- **The position** (`StoreTransactor`): `replication_manager_schema.cdc_position` in ClickHouse (the
  names of the MariaDB destination's), one row per reader (source cluster, index, table),
  `ReplacingMergeTree(written)`, the whole applied record as JSON, written once the checkpoint's rows
  are. ClickHouse has no transaction over several inserts: a checkpoint cut by a crash is applied again
  whole, the same values at a newer version, the same table; at start the position in ClickHouse wins
  when it is past `applied.json`. As every `StoreTransactor`, the init parts are applied one checkpoint at
  a time (no load window), each with its partitions in parallel.
- **Exact reads**: `SELECT ... FROM t FINAL` (the newest version of each key, the deleted rows left
  out). Without `FINAL` a key may count twice until its parts merge. The dev3 numbers are in the
  analytics bench page.
- **Not built yet**: the partition purge, a ClickHouse product monitor (the template checks the port;
  MONITOR_PLUGIN.md), the source DDL (WARN0341, as every destination).

### Sphinx and Manticore: an app fed by the CDC

**Coded (02/12)**: the document id (above), the product monitor plugin
(`cluster/monitor_app_manticore.go`), the `manticore` app template (cloud18-templates), the
destination (`plugins/replication/cdc/manticore.go`, binary `plugins/replication/manticore`).
How it is set up: an app `manticore1` of the analytic child from the `manticore` template, then an
index of the child with `target-engine = "manticore"` and `target-app = "manticore1"`: its plugin
TOML targets the app's SphinxQL endpoint, with no merge (no InnoDB on that target). The Manticore
table is named after the index's `slave-table` (Manticore has no schemas); the core's
`TableMaker` hook lets the destination make or empty it, `DeletesBySourceKey` sends it the changed
source keys (deleted by their attributes), `CollisionReporter` lets it check each batch's ids
before its REPLACE. Not coded yet: the findings of the product plugin (a table that does not answer,
`binlog_flush`), the SphinxSE tables made by repman, a Manticore replication cluster's peers.

Design (02/12):

Decided 30/11, revised 02/12: a Manticore node is **an app** (a Cloud18 app template, as `valkey`
and `memcached`), and the app is a monitored object: `App` implements the one `Monitor` interface
(MONITOR_PLUGIN.md, monitor_app) and a **product monitor plugin** (`app-monitor-mode = "manticore"`) attaches to
the app, the same mechanism the Valkey and Memcached apps use, so the app has one state and is never
monitored twice. It is **fed by a CDC destination** (REPLACE and DELETE into its real-time indexes over
its MySQL protocol), a replication link from the source cluster to the app's endpoint, and **read from
MariaDB through SphinxSE**. Free and public. It is no longer a proxy, and it is not a child-cluster
kind with a provisioning path of its own. Nothing of it is coded yet.

#### Why it was a proxy, and what the new model keeps

Sphinx was filed as a proxy because MariaDB was its front: the application queries MariaDB, and a
SphinxSE table (`ENGINE=SPHINX`, `CONNECTION='sphinx://host:9312/index'`) forwards the query to
searchd. That read path is kept and documented as **the** way an application reads a search index.

| The proxy gave | The new model |
|---|---|
| the read path through MariaDB (SphinxSE) | kept: one SphinxSE table per Manticore index, created by repman on request (below) |
| a SphinxQL client, status and version (`router/sphinx`) | kept: the monitor plugin's connection and per-tick check |
| an OpenSVC container section (`OpenSVCGetSphinxContainerSection`, the Manticore layout) | removed: the app's provisioning (the `manticore` app template) replaces it |
| a plain index rebuilt by the `indexer` every 5 minutes (`prov-sphinx-reindex-schedule`, `reindex.sh`, `OpenSVCGetSphinxTaskSection`) | removed: the CDC stream replaces the batch rebuild (fresh to the checkpoint interval, not to the cron) |
| a plain index of `prov-sphinx-index-query` on the cluster's master (`manticoreConf`), rebuilt from scratch at every container start | removed: RT indexes created over SQL from the CDC index, kept across restarts |
| the `leodido/sphinxsearch` image of 2016, `GetSphinxTemplate`, `GetPodDockerSphinxTemplate`, janitor weights | removed |

A configuration with `sphinx = true` (or `sphinx-servers`, `prov-sphinx-*`) keeps starting and its
proxy keeps being monitored during the deprecation; a WARNING of the config domain, one per Sphinx
host, says the proxy type is deprecated and names the replacement (a `manticore` app fed by a CDC
link of the source cluster). The flags stay readable (T16) until a later
major removes them.

#### 1. The product monitor plugin (`app-monitor-mode = "manticore"`)

The mechanism shipped on release/4.0.1 for Redis/Valkey and Memcached (`cluster/monitor_app.go`,
MONITOR_PLUGIN.md): the app answers `Monitor` as `monitor_app`, and its product plugin is selected by
`app-monitor-mode`. Manticore adds one file, `cluster/monitor_app_manticore.go`, an
`AppProductMonitor` registered as `manticore`, and nothing to the mechanism. Its check replaces the
app's no-route probe, on the app's interval and goroutine, with the app's debounce and states: one
state, never monitored twice. No `Replicator` (as for the other product apps: the links show in the
app's Monitor panel), no `Failover`, no `Backup` (a reseed is a re-init of its RT indexes from the
source, which the CDC core already does).

What its `Check` returns (`AppProductStatus`):
- **Version and flavor**: `SHOW STATUS` `version` (`manticore`, Manticore `x.y.z`).
- **Role**: `standalone`, or the node's state in a Manticore replication cluster.
- **Values** (a fixed key list, bounded F4): uptime, connections, queries and their rate (deltas from
  `Prev`), average query time, the number of tables, and per table (at most a bounded number) its
  documents, disk bytes and RAM bytes (`SHOW TABLES`, `SHOW TABLE <t> STATUS`).
- **Links**: a Manticore replication cluster's peers (`cluster_<name>_*` status), read only (T27).
  The CDC feeds into its tables are links of the source cluster (its replication links, IO = stream
  read, SQL = apply) and are listed in the app's Monitor panel beside them.
- **Findings**, which become the app's states (keys added to the fixed list): a table that does not
  answer its status (ERROR), the binlog flush not per commit (`binlog_flush` other than 1, WARN: an
  acknowledged checkpoint can be lost on a crash), a replication cluster node not `primary` (WARN).
- **Connect**: SphinxQL on the app's port (9306) with the existing client (`router/sphinx`),
  `interpolateParams`, the target's timeout on every call (F2); the password, if the client set one,
  from `AppProductTarget.Password`, never logged (F10).

#### 2. The app template (`manticore` in cloud18-templates)

- **Image**: the official `manticoresearch/manticore` at a fixed tag (checked on a dev instance first:
  its default configuration is the RT mode, `data_dir = /var/lib/manticore`, SphinxQL on 9306, the API
  port 9312 that SphinxSE needs, HTTP on 9308; the columnar library in the image or through its `EXTRA`
  switch).
- **Configuration**: the image's own RT-mode configuration, tuned by its `searchd_*` environment
  variables (`binlog_flush = 1`, so a commit is on disk before the apply records its position; the
  threads from the cores); no `index` block, no `source`, **no database credential** (the RT mode reads
  nothing from a database; the CDC writes into it). No configuration file written by repman.
- **Topology and storage**: `prov-app-ha-topology = "failover"`, one volume for `/var/lib/manticore`
  (its tables and binlog) on the replicated pool, as valkey's `/data`. No route: it answers on
  `{{app.name}}.{{name}}.svc.cloud18:9306` (and 9312) inside the cluster network only.
- **Sized in DBU, not APU**: valkey and memcached size from the plan's app values (APU); Manticore
  holds the indexes, a data store, so its template sets `app-stateful = true` (as minio): the app is
  accounted on the Database profile in whole DBU (one DBU = 1 core, 4 GB, 20 GB), reserved in the DBU
  pool. Same keys as every app (`prov-app-memory`, `-cpu-cores`, `-disk-size`), only the accounting
  differs. The 212M-row bench gives the rule of thumb (DBU per hundred million rows) for the user doc.
- **IPv6**: Manticore listens on IPv4 only (no IPv6 listen syntax). On an IPv6-only infrastructure the
  template's `app-ipv6-forward-ports = "9306 9308 9312"` adds a forward sidecar (APP_IPV6_FORWARD.md).
- **The old proxy settings** (`prov-sphinx-*`) are not reused: the app's own `prov-app-*` keys size it.


#### 3. The CDC destination (`repl-mariadb-manticore-cdc`, public)

**The keys of an init's part are not deleted during its init (07/12).** The core gives the parts a
process applies first (and a part applied again) their own keys to delete. On a table this process
made for the init (`fresh`), Manticore skips them: each row is a `REPLACE` by its document id (the
key's), so a row already there is replaced. Deleted by key, they cost one `DELETE` per row (grouped by
every key column but the last): the first load window of a 214M-row reload took hours (RapidSpace).

A destination plugin on the CDC core (`plugins/replication/manticore`), its target the
Manticore app's endpoint (`app.GetHost()`:`GetPort()`, the getters the product plugins use; a
password, if the client sets one, read at connect time from the app's secret, never stored or
logged), its connection SphinxQL.
The link is added on the source cluster as a replication link to the app, shown on both: in the
source's replication links and in the app's Monitor panel. Both modes (index and table).

- **Who creates the RT index: the plugin**, from the description every destination gets: in index
  mode the fields of the denormalizing query described on the source (`indexFromFields`), in table
  mode the source table's columns. `CREATE TABLE <index> (...)` over SphinxQL when it is missing, a
  check of its columns when it exists (a mismatch refuses the index with the reason). The type map:
  integers to `integer` / `bigint` (unsigned 32 bits when the source is unsigned and fits, else
  signed 64), `FLOAT` / `DOUBLE` to `float`, `DECIMAL(p,s)` to an exact `bigint` of value x 10^s
  (03/12: Manticore has no decimal and its float is 32 bits, so a SUM of amounts was wrong in the
  cents; the plugin learns each column's scale from the source's description, `ColumnScaler`, and
  writes the scaled integer from the value's text, never through a float: a query divides by
  10^s, `SUM(ol_amount)` is in cents), `DATE` / `DATETIME` / `TIMESTAMP` to `timestamp`,
  `CHAR` / `VARCHAR` / `TEXT` to `string attribute indexed` (a full-text field and a string attribute
  of the same name: searchable and groupable), `JSON` to `json`; `BLOB`, `BIT`, a generated column are
  refused. Table option `engine='columnar'` by default (an analytic index: GROUP BY over attributes),
  row-wise as a choice of the index (a full-text search index with few attributes).
- **The document id**: the index's core document id (`replication_manager_doc_id`, "The document
  id of an index" above): Manticore's document id is that column. A single integer key is its value
  as is; any other key the MD5-based id. A collision on apply (an id already held by a row of
  another key, looked up by id) keeps the row already there and raises the core's collision state.
  The key columns stay attributes, so a query can filter on them and the collision check compares
  them.
- **The apply**: per checkpoint and index, `BEGIN`, `DELETE FROM <index> WHERE id IN (...)` for the
  keys deleted, `REPLACE INTO <index> (...) VALUES (...)` for the rows, `COMMIT` (Manticore's
  transaction on one RT index: the checkpoint applies whole). The batching is the core's
  delete-then-insert (`ApplyDeleteThenInsert`) with REPLACE as a statement option, not a copy (T2);
  a batch stays under searchd's `max_packet_size`.
- **What the core must stop assuming of the target** (one small interface, `cdc.SQLTarget` false):
  no `replication_manager_schema` on it (no `cdc_position` row, no staging, no `cdc_%` tables), no
  `information_schema`, no `ANALYZE TABLE` after the init, `TRUNCATE TABLE <index>` for an init
  (`Truncater`).
- **Where its position is stored**: Manticore cannot commit a position with the rows of another
  table, so the position is the reader's `applied.json` (the core's default without `Positioner`),
  written after `COMMIT`. A mirror row in a small RT table of the node
  (`replication_manager_cdc_position`: reader, checkpoint, GTID), written after the data, tells the
  plugin at start whether the node lost writes it had acknowledged.
- **Crash behaviour**:
  - the plugin killed between `COMMIT` and `applied.json`: the checkpoint is applied again; REPLACE
    and DELETE by id are idempotent, the index ends the same;
  - searchd killed: with `binlog_flush = 1` every committed transaction is replayed from its binlog at
    restart; a client node set to flush every second can lose its last second, which the mirror
    position shows (behind `applied.json`); the checkpoints after it are already freed, so the index
    is re-initialized and a state says why (never a silent gap);
  - the source lost or moved: the core's rules (ERR00130, ERR00131, the failover's new master).
- **Accumulation: none.** An RT index takes row-level REPLACE and DELETE cheaply (RAM chunk, then disk
  chunks merged by its auto-optimize), so the apply is of the **row** kind, merge interval 0, no
  InnoDB staging. The knobs that matter are Manticore's (`rt_mem_limit`: fewer, larger disk chunks
  during the init).
- **Init**: the core's streamed SELECT into REPLACE batches. If the bench shows it too slow at 200M
  rows, the faster init is the indexer: a plain index built from the same query in a consistent
  snapshot (GTID read before it), then `ATTACH TABLE <plain> TO TABLE <rt>`, the delta from that GTID
  (idempotent, so the overlap is harmless). Measured first, decided after.
- **Init speed, measured (03/12, RapidSpace, 212M rows, 14 columns)**: one worker per init part
  (a table not partitioned is one group) applied about 9,400 rows/s, the plugin on one core
  (92%) and Manticore nearly idle: the cost is the plugin's, per row (TSV decoding, literals, the id
  lookup), on one goroutine. First step, in the core and not Manticore's alone: a destination whose
  writes of an init's rows are independent (`InitRowsSplitter`, Manticore: a REPLACE by document id)
  has each part's rows split into one slice per thread (`replication-plugin-threads`), each applied
  on its own session (`splitRows`, the pool of the partitions); an init's keys are distinct, so no
  key is written by two workers, and the checkpoints after the init keep their order, one at a time.
  REPLACE batches of 5,000 rows (16 MB, under `max_packet_size`). The main + delta of Sphinx is what
  an RT table already is: the RAM chunk takes the changes (the delta), its disk chunks are merged by
  auto-optimize (the merge), queries read both; a second RT table for the delta behind a distributed
  index would add a table and a merge job for what the engine does itself, so it is not added. If the
  parallel REPLACE still falls short of the other engines, the indexer path above is the next step;
  its blocker is that the plugin reaches Manticore over SphinxQL only (no file in the app's
  container), so the plain index would be built by a task of the app (its template), the plugin then
  running `ATTACH TABLE` over SphinxQL.
- **Second step (03/12, after the 212M run)**: with 8 workers the init ran at 27,000 rows/s, then
  fell to 19,000 past 60M documents: Manticore at 12 of its 16 cores, each 5,000-row batch one
  REPLACE (about 290 ms) and five id lookups (`SELECT id ... WHERE id IN (1000 ids)`, about 98 ms
  each, slower as the table grows). Two changes: an init into the table the process made
  (`MakeTable`) skips the lookup, and its end (`InitFinisher`) checks one document per row the
  init applied (the core counts the rows of each part applied whole, a part retried once): fewer is
  a collision, reported (WARN0376) and an error, the index fails with its state, never silently; a
  process restarted during the init cannot tell its rows and looks every batch up again. The RT
  table takes `rt_mem_limit` from the app's memory (`target_memory_mb` in the plugin's TOML, written
  by repman from the app's plan; 1/32 of it, 128 MB to 2 GB): the 128 MB default made dozens of
  disk chunks that auto-optimize merged again and again. Manticore's own speed on the same table (16 cores, 5M rows,
  a Go client): REPLACE of 5,000 rows by 8 workers 168,000 rows/s, of 20,000 rows by 16 workers
  210,000 (INSERT 148,000, the HTTP `/bulk` 155,000, a 2 GB RAM chunk no faster at that size): the
  REPLACE batches go to 20,000 rows (32 MB) and the workers are the cluster's
  `replication-plugin-threads` (16 for a 16-core app). The 212M run with these then fell from 63,000 to 34,000 rows/s
  as the table grew: auto-optimize merging its chunks during the load. A table made for an init now
  holds its merges (`ALTER TABLE ... optimize_cutoff='100000'`), given back at the init's end
  (`optimize_cutoff='32'`, twice a 16-core app's cores, Manticore's own default rule) with one
  `OPTIMIZE TABLE ... OPTION cutoff=32` in the background: one merge at the end, not hundreds during.
- **One real-time table per partition under a distributed one, every build a version beside the
  live index (07/12)**: one RT table took the 16 writers' REPLACEs nearly one at a time (a test
  host, 16-core app: Manticore at 2.5 cores, all 16 writers waiting on its answer, 40k rows/s, half
  the time in disk-chunk saves of up to 37 s), and a reload emptied the live table. A Manticore
  index `<t>` is now a distributed table over real-time tables (`manticore_layout.go`): one per
  partition of the index's partitioning (`partition_column`, `partition_period`: a time period or
  a width, 25 warehouses each), or one (`all`) without a partitioning or with
  `replication-plugin-manticore-per-partition` off. The core keeps out of the partitioning
  (`PartitionOwner`); the index's partitioning still cuts the init's read into lanes, so a part is
  one partition's rows and the writers fill different tables.
  - **Versions** (`VersionTables`, the core's lifecycle as for ClickHouse): a build is the version
    `<t>_<uuid>`, its own distributed table over its own RT tables `<t>_<uuid>_<partition>`,
    written from the version's sub-stream while `<t>` keeps applying the live stream. The switch
    (`RenameTables`: the front to `<t>_<old uuid>`, the version to the front) redefines `<t>` over
    the version's tables in one statement, `ALTER TABLE <t> local='...' ...`: a reader sees the
    old tables or the new ones, never an empty or missing `<t>`; the old tables stay under
    `<t>_<old uuid>` until the core drops that version (`DropTable`: its distributed table and its
    RT tables no other distributed table lists). A front from before the versions (a plain RT
    table) is replaced by the first switch (DROP then CREATE: the one time a reader can miss it).
  - **Room for a version** (08/12): a version is as large as the live index and is built beside it
    on the app's disk, which Manticore's SQL does not report. replication-manager writes the app's
    disk into the TOML (`wire.Config.TargetDiskMB`, from `prov-app-disk-size`, filled where the
    index resolves its target app, beside `TargetMemoryMB`, and written again when the app's
    memory or disk changes, `App.refreshIndexTargets`); `SpaceForVersion` takes that disk less
    what the app's tables hold (`SHOW TABLE <t> STATUS` `disk_bytes` of each real-time table) and
    needs the live index's size and a tenth more. Short of it the build waits with the reason in
    its version's state (`Building.Waiting`, the status' `versionWaiting`), checked again each turn,
    as on a SQL target (`spaceForVersion`). It cannot tell, and builds, when the app's disk is
    unknown, when there is no live index yet (its size unknown, as on a SQL target) or when the app
    does not answer. Before, it never checked: on a test cluster a 4 GB app took a 24M-row index's
    version to 55%, then searchd refused every part (`unable to write to binlog: No space left on
    device`), retried for ever; a live grow of the app's disk (`prov-app-disk-size` with
    `prov-app-dynamic-resource`) let the next build through. The searchd binlog is not counted.
  - **A partition's table** is made with its first rows (`ensurePartitions`, one at a time:
    `CREATE TABLE IF NOT EXISTS` from the definition `MakeTable` kept, or `LIKE` an existing one
    after a restart, its merges given back), then its distributed table is defined again in the
    same one statement (CREATE the first time, ALTER after), and each table's `rt_mem_limit` set
    to its share: an eighth of the app's memory over the partitions (never over fewer than the
    threads: the first tables do not take it all), 128 MB to 2 GB, or
    `replication-plugin-manticore-rt-mem-limit`; a quarter over the first tables (2 GB each) took
    searchd past its 16 GB with the version's and the live index's RAM chunks together, OOM-killed. A live table's new partition is named
    `<t>_<partition>_v<stamp>`, never the name of a table an older version still keeps.
  - The layout is read back from the app (`SHOW TABLES`, `DESC <t>`: its locals, each one's
    partition the last `_p<digits>` or `_all` of its name). Deletes by attribute run on every
    table of the index; the id lookup, the init's count and every query go through `<t>`. The
    version operations run on the destination's own pool of the app (`Configure`).
  - **A restart in the middle of an init** (07/12): the core tells the destination which tables
    an init part loads (`InitTableMarker`, from the part it applies, never from the process's
    memory), so a restarted process writes them as the one that made them: no key deletes, no id
    lookups (they took every part of a cut init past its deadline, for good).
  - **A reload while an in-place init was pending** (07/12): the parts of that init still in the
    live stream are skipped once the capture builds the index as a version beside it
    (`initSuperseded`, from the State's versions copied at each save, read without the capture's
    lock): the version rebuilds every row, and the live table keeps serving until its switch.
  - **A cut init's settings given back** (08/12): the first write of a table outside an init in a
    process reads its tables' settings and gives back what a cut init left (held merges, a RAM
    chunk above its share): `restoreLoadSettings`. searchd's own caches are sized by the
    configurator (MANTICORE_CONFIGURATOR.md).
  - Next: a partition's purge drops its table.
  The applier also keeps its target pool across its rounds (`targetPool`): reopened each round, an
  app target opened all its connections again.

#### The read path from MariaDB (SphinxSE)

- The application queries MariaDB; a SphinxSE table reaches the Manticore index.
- **repman creates it on request, never by default** (F1: a table on the client's database): a
  setting of the Manticore index, `sphinxse-table = <schema>.<table>` on the source cluster (or any
  cluster of the instance the application reads). repman then
  - adds the existing `sphinx` db tag to that cluster (`plugin_load_add = ha_sphinx`, every server:
    `INSTALL SONAME` is not replicated), applied live where possible, a rolling restart otherwise
    (the state says which);
  - creates on its master `CREATE TABLE <schema>.<table> (id BIGINT UNSIGNED NOT NULL, weight INT
    NOT NULL, query VARCHAR(3072) NOT NULL, <the index's attributes> , INDEX(query)) ENGINE=SPHINX
    CONNECTION='sphinx://<app host>:9312/<index>'` (the app's name inside the cluster network;
    replicated to its replicas by the binlog), and changes its `CONNECTION` when the app moves; dropped with the index only if repman created it.
- Its limits, said in the user doc: SphinxSE passes a query string (`;filter=`, `;groupby=`,
  `;select=SUM(...)`, `;limit=`), so a cube query is written in that string or in SphinxQL on 9306 for
  the full Manticore SQL; a MariaDB `GROUP BY` over the SphinxSE table pulls every matching row
  through the engine. The bench measures both.

## The source

Setting `replication-plugin-source` (`cluster/cluster_repl_source.go`):

- `master` (the default): the parent's current master. After a failover or a switchover the
  TOML is rewritten to the new master, and the plugin restarts from its State GTID there (a
  MariaDB cluster's GTIDs are the same on every server of its replication). Each index TOML is
  followed on its own; the child's own TOML, off in index mode, is not, so an index put keeps the
  source an index TOML already has (`writeReplPluginIndexes`) and only a new index starts from the
  child's TOML, followed before its first start. Proven on dev3 (2026-12-03, MariaDB 11.8, six
  indexes: Elasticsearch, Kafka json/msgpack/avro, RabbitMQ, InnoDB, a write load of 19k
  transactions through ProxySQL): a switchover moved every link within 2 s, a failover (kill -9 of
  the master) within 8 s of the election, each from its State GTID with no new initial load; the
  destinations equal the source afterwards (count, row digest, ES aggregates, Kafka last value per
  key), no acknowledged write lost, no message out of order. A stream re-reads the joined
  documents from the source at apply time, so a document changed again before its checkpoint is
  applied is published with its later value, then once more with its own checkpoint: about one
  repeated message per checkpoint period under a constant load, never an older value after a
  newer one.
- `host:port`: a dedicated replica of the parent. When it is lost (down, removed), the plugin is
  paused with **ERR00131** and never moved to another server: the operator points the setting
  elsewhere.
- **Lost** means no server, a failed one or one refusing the credentials (`replSourceLost`), never
  a **suspect** one: the failure detection is still counting its retries, and the plugin's binlog
  reader rides out a short loss by itself. Before 08/12 a suspect master paused the plugins: one
  DNS lookup that timed out made a test cluster's master suspect for 2 s, every index of its child
  was stopped and started again 3 s later, and the versions they were building (a 24M-row
  Elasticsearch index at 71% of a 15-minute load) were dropped and built again from scratch, by
  design for a stopped build: on a shared dev instance an index never reached its switch.
- The source is checked every tick before the plugin runs. It is refused with **ERR00130** (HA
  domain of the child, ERROR: the copies stop until someone acts) when:
  - `log_bin` is OFF;
  - `binlog_format` is not ROW;
  - `binlog_row_image` is not FULL (a copy needs every column);
  - `log_slave_updates` is OFF on a replica;
  - there is no GTID.

  Nothing is changed on the source (F1).

  Only a value the source reported refuses it: a variable absent from its last read is unknown,
  not OFF. A running plugin is stopped only once the refusal has held, without a break, for
  `failover-falsepositive-ping-counter` monitoring ticks (at least 2); a one-shot start (a seed,
  a feed's rejoin) refuses at once. Why (11/12, an analytic child on a partner instance): the
  monitor of the source emptied its variables map then refilled it (`config.FromNormalStringMap`),
  and replaced it with nothing when a read failed. The child's supervisor, in another goroutine,
  read a half-filled map, saw `log_bin` absent as OFF, and stopped 1 to 4 of its 11 index plugins
  for one tick, 19 times in 36 hours, each restart dropping the versions under build. The map is
  now refilled in place (new values written, then only the vanished keys deleted), a failed read
  keeps the last complete one, and the refusal needs the hold above.

## The analytic child

A child cluster with `replication-plugin-destination` (a plugin name; empty means none, the off
switch; `duckdb` and `repl-mariadb-duckdb-cdc` name the same plugin) and
`replication-plugin-tables` (`schema.table` or `schema.*`, comma separated, the operator's
choice). It is created by `create-child` with `destination` and `tables`. The plugin's manifest
(`<binary>.manifest.json`, `wire.PluginManifest`, and in the same file its replication fields,
`REPLICATION_INTERFACE.md` "The manifest") gives:

- its tier and licence;
- the configurator tags its servers need (added to the child);
- its default image: `{version}` in it stands for the parent master's release (an engine
  package that must match its server release exactly). The release is the parent master's
  `DBVersion` as the monitor parsed it (`utils/version`), written `X.Y.Z` without a suffix
  (`11.8.10`, never `11.8.10-MariaDB-log`). No list of releases is kept: when the registry has
  no tag for the parent's release, the child's provisioning fails on the pull, with its state.
  The image is resolved when the child is created only: a later upgrade of the parent does not
  change the child's image;
- `flavor`, the database flavor the destination exists for, as `utils/version` names it
  (`MariaDB` for the DuckDB engine): a parent master of another flavor is refused at the plan;
- `singleServer`, a child of one database.

The plan is refused when the plugin is missing or the plan does not grant its tier. The
supervisor refuses such a plugin with **ERR00132**, and sets `REPMAN_REPLPLUGIN_ENTERPRISE_PLAN=1`
in the plugin's environment only for a granting plan.

At the seed (`cluster_staging.go`, `prepareAnalyticChild`), after the parent's backup is restored
on the child master and **before its channel from the parent starts**:

1. the plugin is checked (installed, plan);
2. the previous plugin is stopped, and its State, checkpoints, merges and staging are removed;
3. the source is resolved and checked;
4. the start position is read: the child master's `gtid_slave_pos`, where the channel resumes;
5. the plugin runs with `-create`, in the seed's goroutine (never on the monitor tick), its
   results read line by line; **CINF0031** says so while it runs (a conversion copies its table).
   Each table it leaves as it is gets **WARN0340** in the schema domain, raised every tick from
   `analytic.skipped.json` (an unreadable file raises WARN0340 too). Those tables keep replicating
   natively. If `-create` fails, the tables it made before are added to the channel's ignore list
   all the same, and the channel stays stopped with the reseed's failure.
6. the channel's `replicate_ignore_table` is set to the tables made, live and in the
   configuration bundle for the next start (`replPluginReplicateIgnore`);
7. the State is written (restore done, the tables made) and the TOML enabled. The next tick
   starts the plugin.

A failure stops the reseed with the channel stopped and its state (WARN0252): a table made by
the destination must never receive native row events.

## The DuckDB child

An analytic child of destination `duckdb`: its chosen tables become MariaDB DuckDB-engine
tables (`ha_duckdb`, MariaDB's own plugin), columnar copies the client queries with plain
MariaDB SQL. The destination is an enterprise plugin, `repl-mariadb-duckdb-cdc` (its binary
`repl-mariadb-duckdb-cdc`, or `replplugin-duckdb` as delivered before), delivered with the
enterprise plugins and gated by its manifest's tier like any other (`EnterprisePluginsPlan`,
ERR00132 otherwise). This repository holds no DuckDB code: everything below is the analytic
child's, the plugin brings its two things (refuse or convert a table, apply a checkpoint).

- **Create**: `create-child` (API, the GUI's Create Child with "Analytic copies", MCP
  `cluster-create-child`) with `destination=duckdb` and `tables`. The manifest gives:
  - the image `ghcr.io/mariadb/duckdb:{version}`, MariaDB's public image (its mariadb-docker CI,
    `Containerfile.plugin` with `PLUGIN=duckdb`): the engine package must match its server
    release, so `{version}` is the parent master's release as the monitor parsed it. No list
    of releases: a release the registry has no tag for fails at the child's pull, and the
    creation stops at its `master` step with WARN0239 naming the image;
  - one database (`singleServer`): the copies are written out of the binlog;
  - the tags `duckdb` and `localinfile`. `duckdb` loads the engine from the configurator; until
    its ruleset exists on the collector (T21), the plugin's `-create` loads it with
    `INSTALL SONAME 'ha_duckdb'` on the child (persisted in `mysql.plugin`).
- **Feed**: native replication cannot feed the engine (error 1031 on every UPDATE or DELETE row
  event): the chosen tables are fed by the CDC core from the parent's binlog, every apply
  session with `sql_log_bin=0` and `binlog_format=MIXED` (`dbhelper.SessionNoBinlogMixed`). The
  channel from the parent ignores the converted tables; the others replicate natively.
- **Refused tables** (WARN0340 with the reason, the table stays InnoDB): not InnoDB, no primary
  key, partitioned, a character set other than utf8mb4/utf8mb3/ascii, a generated, invisible or
  BIT column.
- **Merge interval**: with 0, each checkpoint is applied to the DuckDB tables; on tables of
  millions of rows, 3600 stages them in InnoDB and merges once an hour (the measures above).
- **Denormalize**: an index's denormalized table is made InnoDB from the query, then converted
  by the plugin like a copied table; the init and the micro checkpoints are applied to it as to
  any table of the destination.
- **The parent**: only read. Its binlog is read from `replication-plugin-source`, no channel,
  setting or table of it changes (F1, T27).
- **Off**: the plugin not delivered, or a plan without the enterprise plugins, refuses the
  create plan and stops the feed (ERR00132); an empty `replication-plugin-destination` makes the
  child a plain child at its next seed. Stopping and starting the feed itself is the
  replication interface's (below).

### The feed as a replication link

The feed is a `Replication` of the plugin `repl-mariadb-duckdb-cdc` in the child master's
`server.Replications`, beside its native channel from the parent, as every CDC feed
(`cluster/replication_cdc.go`, the one adapter of every CDC binary): its row (capture and apply
running, GTID captured and applied, lag, errors), its four ends (source the parent's server,
target the child master), `kind` `cdc` and `plugin` `repl-mariadb-duckdb-cdc` in the JSON. Its
verbs are the supervisor's: `Status` (the last status line), `Start` and `Stop` (the TOML's
enabled flag, WARN0352 on a stop), `Rejoin` (resume, or a new initial load); the copy and apply
verbs only when the binary's manifest lists them, every other verb `ErrReplicationNotSupported`.
A feed is never promoted nor repointed by a failover (`CanFailover` false).

`Cluster.AnalyticFeedStatus()` (`cluster/cluster_analytic_feed.go`) reads it through that object
(`CDCReplication.Feed`): the plugin and the link's name, the destination, tables, source as set
and as read, intervals, whether the plugin runs or why it is stopped and when it restarts, the
`-create` running since, the plugin's last status line (GTID captured and applied, lag, counts,
apply error, last merge) and the tables left InnoDB. Read only and cheap (the TOML, the
supervisor's lock briefly, the runner's atomics, one small file), never a database: callable from
any goroutine. The indexes ready (the API's index list, MCP `list-cluster-analytic-indexes`) are
read through the feeds' objects too (`ReplicationPluginIndexesReady`), and MCP
`get-database-replication` returns every replication of a server with its plugin. A child seeded
under one name of the plugin keeps its TOML (`duckdb.toml`) when the destination is set to another
of its names. Tests `TestAnalyticFeedStatus`, `TestDuckDBChildFeedIsAReplication`,
`TestAnalyticPluginPathAcrossNames`.

## Denormalize

The analytic tables are rarely the source's tables as they are: a report joins an entity with
its children and its dimensions every time. The denormalize mode keeps **the result of a
denormalizing query** up to date on the child, in a **denormalized table**. Free, in the core,
toward every destination.

**Configuration.** An **index** is one denormalization: `[[<cluster>.replication-plugin-index]]`
in the cluster configuration, with `name`, `sql` (the denormalizing query, run on the source),
`slave-schema` and `slave-table` (the denormalized table on the child, in its own schema) and
`max-keys-per-batch` (0: 10000). API: `replication-plugin-index-list`,
`replication-plugin-index-actions/put`, `.../remove/{indexName}` (ACL `GrantClusterSettings`);
GUI: the Analytic Child settings. The cluster writes the list into the plugin TOML (`[[index]]`,
`wire.Index`) and the plugin restarts with it. Nothing is given per source table:

- the query's **source tables** and the result columns that hold their columns come from the
  query's result metadata (the query run with `LIMIT 0` on the source: each column's original
  schema, table and column), and their **primary keys** from `information_schema`;
- the query must return the primary key columns of every table it reads, each under one name:
  together they are the denormalized table's **primary key**, and each source table's columns are
  indexed there (what an unpack looks rows up by), unless the index is PK-only (below: its
  primary key alone). A missing column, a table joined twice, two
  result columns of one name are refused when the plugin starts: it stops with the reason
  (WARN0242) and restarts with its backoff until the index is fixed or removed;
- inner joins: a primary key column is never NULL.
- **deduplicated keys** (`joinkeys.go`): a primary key column the query does not return is held by
  a returned column it equals on every row, read from the query's text: `a = b` between two
  qualified columns of named tables, in the ON of an inner join or the WHERE, as a term of an AND,
  directly or through other equalities (customer's warehouse = orders' = order_line's). The
  TPC-C `sales` index returns `ol_w_id, ol_d_id, ol_o_id` once for order_line, orders and
  customer; a column held for two tables is one column of the destination's key. Not used: the ON
  of an outer join (and any join under its NULL-extended side), USING/NATURAL, an unqualified
  column, a derived table's column, an OR. A query the parser (TiDB's, MySQL syntax) does not
  read gives no equality: every key column must then be returned.

**Init.** Once per index (`applied.json` lists the indexes done by name and a checksum of their
query and table, so a changed query runs its init again; the status's `indexesReady` names them),
through the stream ("The stream and its transport"):

1. the `-schema` element describes the denormalized table: each column of a source table with that
   column's type, an expression with its result's, the primary key and the indexes in the same
   `CREATE` (a server with `innodb_force_primary_key=ON`, which replication-manager's configurator
   sets, refuses a table created without a key, error 1173); the destination makes it its own
   (`Create`), an existing table of the same columns is emptied instead (`Truncater`). The target no
   longer needs the source's tables to make it;
2. the query runs on the source in one `START TRANSACTION WITH CONSISTENT SNAPSHOT`, its rows
   published in parts of 10000 (16 MB at most); into a column store (ColumnStore, DuckDB) in parts
   of 500000 rows (128 MB at most, `initPartLimits`): each part is one bulk load, whose fixed cost
   made an init of 10000-row parts load 3000 rows/s.

**Capture: the micro_checkpoint_pack.** For the source tables of the indexes, the capture keeps
the primary keys touched, nothing else, per source table: the keys to replace and the keys to
delete. A deleted key stays deleted; inserted again it is back to replace. An update that changes
the primary key deletes the old key. The pack goes into the checkpoint (`wire.Manifest.Packs`),
bounded as every checkpoint (64 MB of row events per period, `max_pending_mb`).

**Unpack: the micro checkpoint.** At apply, for each index and each batch of packed keys:

1. the denormalized rows whose source-table primary key columns hold a packed key are looked up
   on the child (and in the accumulation's rows when there is one): their keys are deleted;
2. the denormalizing query restricted to the same keys runs on the source, one query per source
   table (`SELECT * FROM (<sql>) AS d WHERE (d.k1, d.k2) IN (...)`), all in one read-only
   repeatable-read transaction (one snapshot), each streamed, a row two of them reach kept once by
   its key (`restrictedRows`): MariaDB pushes each query's condition into the derived table, on that
   table's primary key; an `OR` across the joined tables would read the whole join. The rows they
   give are loaded, their keys deleted first. Until 07/12 the branches were one `UNION`, whose
   distinct built a temporary table of every row reached: 30 changed customers of 24,000 sales each
   took it past the source session's `max_session_mem_used` (256 MB, error 1290), then, spilled to
   disk, past its tmpdir (a 256 MB tmpfs, error 126), and the feed failed on that checkpoint for ever
   (dev3, three indexes).

Together they are the micro checkpoint, a checkpoint's table like any other: the destination, the
accumulation and the merge interval apply it unchanged. A customer renamed rewrites the rows of
its orders; an item deleted removes its lines, inserted again it brings them back; an order line
moved to another item is rewritten with it. The keys are split across batches, never dropped
(`max-keys-per-batch`, and 60000 placeholders at most per query).
A target that refuses a long `IN` list gets the lookup of step 1 in halves: ColumnStore answers
error 1178 above its `columnstore_max_allowed_in_values` (6000 by default, below the default
10000 keys of a batch). The lookup is split and tried again, and the half becomes the cap of the
index's next lookups (`indexMeta.lookupCap`), so the apply never stalls on that limit, whatever
`max-keys-per-batch` says.

**Set-based apply (the MariaDB destination, `SourceKeyApplier`).** The MariaDB destination does
not look up the rows touched: every source table's key columns are columns of the denormalized
table (and indexed there), so the rows a changed source key reaches are the rows holding it. The
micro checkpoint carries, per source table, its changed keys (`TableFiles.SourceKeys`, as for S3)
and the rows the restricted query gives back; its batches are 50000 keys (`max-keys-per-batch` when
set): only the source's restricted query lists them, on its primary key, never the target.

- direct apply (a transactional engine, no merge interval): per source table, its keys in a keyed
  temporary table (bulk INSERTs under the placeholder limit) and one `DELETE dest JOIN keys`; then
  the rows inserted;
- staged (a column store, Aria, or a merge interval): the rows table gets a key on each source
  table's columns; per source table its keys accumulate in `cdc_<index>_<schema>_<table>_skeys_<crc>`
  (InnoDB, keyed), and the checkpoint's own keys delete the staged rows they reach (one join); the
  merge deletes from the destination with one join per source table, then `INSERT … SELECT` the
  staged rows. A column store cannot join another engine's table without its cross-engine
  credentials (ColumnStore CAL0002): the keys are first copied into `…_dkeys_<crc>`, a table of its
  own engine, and the join is between two ColumnStore tables. A join the engine refuses falls back
  to explicit keys (1000 at a time, halved on error 1178).

Statements of a 5M-key checkpoint of a one-table ColumnStore index, before and after: before, about
1000 lookups (IN lists of 5000 to 10000 keys on ColumnStore), 500 source queries, 25000 staging
deletes of 200 keys (each four statements), 25000 key inserts, 10000 row inserts, then a merge of
5000 DELETEs of 1000 keys on ColumnStore; after, 100 source queries, per batch one key insert, one
join delete on the staging and the row inserts (10000 in all), then a merge of four statements per
source table (copy, empty, fill, join delete) and one `INSERT … SELECT`. The DuckDB engine keeps its
own apply (the enterprise DuckDB plugin): it does not apply by source key yet.

**PK-only target (`replication-plugin-index-pk-only`, 08/12).** The secondary keys above exist only
for the unpack's lookups by a joined table's key. On a large MyRocks index (214M rows) they tripled
the keys each row writes at commit, and the commit is what bounds the load (serial write batches,
about 11k rows/s per writer). With the setting on (default), the publisher resolves on the
**source** which index rows a changed key reaches, and the target is made with its primary key
only (`indexMeta.lookups` is empty; a doc_id index stays). Code: `cdc/pkonly.go`.

- **The leading table** (the query's first, whose key starts the index's primary key) and any table
  whose key is a prefix of it: its changed keys go as source keys (`TableFiles.SourceKeys`), deleted
  on the target's primary key prefix (`ApplySourceKeys`, a keyed join, on the PK). For a destination
  that takes no source keys, its rows are looked up on that prefix of the target, as before. It is
  never resolved on the source: a deleted fact row, or one whose foreign key changed, leaves no trace
  there of the index row it made (only the binlog's before-image knew it).
- **A dimension** (every other table: a customer, an item): `SELECT <index key as leading-table
  columns> FROM <leading table> WHERE (<its foreign key>) IN (<changed keys>)` on the source, the
  leading table alone, so a deleted customer's sales are found too. Its rows go as deletes by
  primary key (`TableFiles.Deletes`); the query restricted to the same keys gives the rows to write.
  Both read in one read-only repeatable-read snapshot per batch (`max-keys-per-batch` dimension keys,
  a hot dimension split across batches like any key). Order on the target: source keys, then deletes
  by key, then the rows: applied twice, the micro checkpoint gives the same table.
- **Correctness.** At the previous checkpoint the target held, for a customer k, the sales whose
  `customer_id` was k then. Every sale that changed since is in this pack as a sale (its prefix
  deleted and re-queried); every other one still holds k on the source. The set read is therefore a
  superset of the rows to remove; a key read that was never on the target deletes nothing. A change
  after the cut is read now and again at its own pack, as for any unpack.
- **Refused, with the reason in the status** (`Status.PkOnlyRefused`, the index's details in the GUI:
  **Target keys**), the index keeping its lookup keys and the previous unpack: an index key column not
  equal, by an inner-join equality, to a column of the leading table (an outer-joined dimension, a
  snowflake joined through another table, a partition column taken from a dimension); or no index of
  the source's leading table starting with a dimension's foreign key columns (each change of that
  dimension would scan the fact table: `dbhelper.TableIndexes`, any order of those columns).
- **Every destination.** The micro checkpoint is source keys + deletes by key + rows, which every
  apply already takes: InnoDB, RocksDB, Aria and ColumnStore (direct, `ApplyDeleteThenInsert` /
  `ApplyDeleteThenLoad`, or staged: the deletes to the keys table, the source keys to `_skeys_`),
  DuckDB, PostgreSQL, the key-value, Manticore and stream destinations (deletes by document key), and
  the S3 stream, whose publisher unpacks at the cut (`unpackAtCut`: a partitioned index's deletes go
  with its source keys, before any partition's rows).
- **Default on**: the lookups it removes are what limits the load of a large index, every destination
  applies its output, and an index the source cannot resolve falls back by itself, with its reason. Off,
  every index keeps one key per joined table and the target lookups, as before.
- **A table is never altered.** The setting decides the keys of a table when it is made (a first build,
  or a reload's new version); a live table keeps its keys until then. The unpack follows the setting, so
  a table made PK-only and then the setting turned off has its dimension changes looked up on
  unindexed columns until it is reloaded: reload those indexes after turning it off.

**Accumulation of a column store.** An index on ColumnStore, DuckDB or S3 never applies each
checkpoint: with no merge interval (or the child's 0) it merges every 60 s
(`ConsolidatedMergeIntervalDefault`), and an explicit 0 is refused at its put. Its checkpoints go
to the InnoDB staging, where the changes of one key collapse: the staged rows a checkpoint's source
keys reach are deleted before its rows go in (one row per key), and the source keys tables are
keyed (`INSERT IGNORE`). The merge then deletes once per source table and loads once. A TPC-C
payment rewrites the ~300 order lines of its customer: applied per checkpoint, ColumnStore fell
behind the source and DuckDB applied 1000 transactions a minute. Row engines (InnoDB, Aria,
RocksDB) apply directly unless an interval is set. The delete on the destination depends on its
engine: a row engine joins the keys table; ColumnStore joins a copy of the keys in its own engine;
DuckDB, whose joins and `IN (SELECT ...)` delete row by row (minutes for 50000 keys), takes IN lists
of 5000 explicit keys (0.4 s each, under `in_predicate_conversion_threshold`). `RUN_IN_DUCKDB` would
run a native `DELETE ... USING` inside DuckDB, but it needs `duckdb_allow_run_in_duckdb`, a
configurator decision left off.

**Row engine inits and bulk parts.** An init into a row engine publishes parts of 100000 rows
(64 MB); a part of 5000 rows or more goes in with one `LOAD DATA LOCAL` when the target allows
it, the multi-row INSERTs when it refuses (`local_infile` off: 1148, 3948, 4166, remembered for
the process). The capture prints its status line during the inits too, so the index list shows the
rows read of an init while it runs.

**Removing an index** (`DeleteReplicationPluginIndex`): its process stopped, its files removed (TOML,
State, applied, merged, checkpoints), its position row on the child's master deleted and its CDC
work tables there dropped (`stage_rows`, `stage_keys`, `replace`, `delete`, `applied`, `_skeys_*`,
`_dkeys_*`); its destination table, the index's data, is kept. An index added again under the same
name starts from its own init (#2479: a disabled TOML kept its position and replayed it). A TOML an
older release's removal left (disabled, no index) is purged at the next write of the index TOMLs.
The whole-table feed of an index-mode child (off by design) is not listed as a link.

The unpack reads the source as it is when it runs, past the pack: a change after the pack is read
then, and again at its own pack, which gives the same rows. The packs published before the
index's init are skipped (the init's snapshot holds them), those after it unpack on the current
source. The unpack (but a PK-only index's) still reads the source and the target at the apply: it does not travel across
replication-manager clusters yet (an open point of the S3 stream).

**Where the design moved, and why.**

- No per-source-table mapping query: the primary key columns of every source table are in the
  denormalized table, so the old owner of a changed row is found there and the new one by the
  restricted query.
- The restricted query is one query per source table (one snapshot), not an `OR`, for the index use
  above, and not a `UNION` (its temporary table, above).
- The index mode's init streams the query on one consistent snapshot instead of key ranges: one
  consistent read, no range scan per step, the same snapshot cost on the source. The table mode reads
  its table by ranges of its primary key in the snapshot.
- The key of the denormalized table is derived (every source table's primary key), not a `key`
  setting.
- The InnoDB destination comes first (public); a columnar destination takes the same micro
  checkpoints through its plugin.

Version 1 builds the denormalized table on the existing analytic child, seeded from the parent as
any child; its copied tables (`replication-plugin-tables`) are carried as before.

## Capture on MariaDB 11.4.13 and later (go-mysql)

Since 11.4.13 / 11.8.9, `binlog_legacy_event_pos=OFF` is the default, so the events inside a
transaction carry `end_log_pos 0`. go-mysql v1.8.0's canal dropped every event with a zero
position as a fake rotate. The plugin then captured **no row** while its GTID went forward: the
copy stayed stale forever, with no error. The core now uses go-mysql v1.16.0, which tells a fake
rotate by its zero timestamp. Every ColumnStore child of such a parent needs the new plugin.

## ColumnStore: open source, community-maintained

The ColumnStore destination stays open source, maintained as a community destination:

- one regtest (`testColumnstoreChildCDC`), on the MariaDB LTS release we already test;
- no ColumnStore-specific features beyond what the core gives every destination;
- fixes as they come;
- guaranteed support only under a support contract.

## Files

- `plugins/replication/cdc/`: the core (capture `capture.go`, checkpoints `checkpoint.go`, apply
  `apply.go`, staging `staging.go`, destination interface `destination.go`, create `create.go`).
- `plugins/replication/cdc/transport.go`: the transport and the local-disk queue;
  `transport_s3.go`: the S3 transport.
- `plugins/replication/cdc/initstream.go`, `copy.go`, `apply_init.go`: the init stream and its
  sources, the table mode, the apply of the `-schema`, init and DDL elements.
- `plugins/replication/cdc/partition.go`, `pool.go`: the partitioning and the pool.
- `utils/dbhelper/schema_cdc_partition.go`, `schema_cdc_init.go`: their SQL (MariaDB and MySQL; a
  PostgreSQL server never reaches it, T23).
- `plugins/replication/cdc/denormalize.go`: the denormalize mode (indexes, pack, unpack).
- `plugins/replication/cdc/pkonly.go`: the PK-only target (its plan and refusal, the unpack resolved on the source).
- `plugins/replication/cdc/source.go`, `innodb.go`: the capture sources of other engines and the
  InnoDB destination they reuse (`CDC_SOURCES.md`).
- `plugins/replication/columnstore/main.go`: the ColumnStore destination.
- `plugins/replication/cdc/cpimport.go`, `cluster/cluster_replplugin_cpimport.go`: the cpimport loader
  of ColumnStore versions (the plugin's receiver, repman's task), `run_cpimport` in
  `share/configurator/overlay/mariadb/generic/init/dbjobs_new`.
- `plugins/replication/cdc/sortkey.go`: the sort key of a version (each init part sorted, bounded,
  WARN0385); `wire.SortKeyRefusal` the engines that take it.
- `plugins/replication/innodb/main.go`: the InnoDB destination.
- `config/replplugin_index.go`, `cluster/cluster_replplugin_index.go`,
  `server/api_replplugin_index.go`: the index list, its save, its API.
- `utils/dbhelper/schema_denormalize.go`: the denormalize SQL and the destination position
  (MariaDB and MySQL; a PostgreSQL server never reaches it, T23).
- `plugins/replication/wire/wire.go`: the contract (wire 2, status, create results, manifest).
- `plugins/replication/wire/merge_period.go`: the self-tuned merge period (shared by the plugin and
  repman).
- `cluster/cluster_replplugin.go`: the supervisor, the states, the manifest and the plan gate.
- `cluster/cluster_repl_source.go`: the source and its checks.
- `cluster/cluster_analytic_child.go`: the analytic child's seed, tags, states, settings.
- `cluster/replication_cdc.go`: the replication interface's adapter of every CDC plugin (names
  and aliases, manifests, the feed's `Replication`, `CDCReplication.Feed`).
- `cluster/cluster_analytic_feed.go`: `AnalyticFeedStatus`, the feed read through its `Replication`.
- `mcp/tools_analytic.go`: the MCP tools of the indexes (the DuckDB child itself: `cluster-create-child`).
- `utils/dbhelper/schema_repl_staging.go`: the SQL (MariaDB; PostgreSQL has no storage engine
  to choose, `ErrNoStorageEngine`).
- `regtest/test_replication_plugin_child.go`: `testColumnstoreChildCDC` and
  `testAnalyticChildCDC` (the destination named by `REPMAN_REGTEST_ANALYTIC_DESTINATION`).
- `regtest/test_replication_plugin_denormalize.go`: `testAnalyticChildDenormalize`, TPC-C
  (order_line ⋈ orders ⋈ customer ⋈ item), checksums `COUNT(*)` and
  `BIT_XOR(CRC32(CONCAT_WS(...)))` of the query on the parent against the denormalized table, after
  the init, a change on each joined table, a deleted item inserted again and a load.
