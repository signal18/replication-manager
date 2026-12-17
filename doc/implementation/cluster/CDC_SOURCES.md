# CDC sources: feeds from other engines, and what we take from SymmetricDS

The CDC core (`CDC_CORE.md`) reads a MariaDB binlog. This note adds **capture sources**: a feed
whose source is another engine, PostgreSQL first, into a MariaDB cluster. It also records which
ideas of SymmetricDS we take, rewritten in Go from the concepts (never its code: it is GPL v3,
which would block the enterprise plugins), and in which order.

## SymmetricDS, our CDC, the gaps

| SymmetricDS | What it does | Our CDC today | Gap, and our way |
|---|---|---|---|
| Capture by triggers | Triggers on each table write the changes into its own tables in the client's database | The log: MariaDB binlog (go-mysql canal) | **No triggers, ever** (F1: they change the client's database and its write path). PostgreSQL: logical decoding (pgoutput) through a publication and a replication slot |
| Routing | A change goes to the nodes or groups a router selects (by column, by node) | One feed, one destination, its table rules | Step 2: a row filter per destination, declared |
| Transforms | Column and table transforms in flight | The denormalize mode (a query) | Step 3: declared transforms (rename, cast, drop column), applied at unpack |
| Batches over HTTP with acks | Batches sent to remote nodes, acknowledged, retried | Local checkpoints (tar.gz), applied in order, idempotent | Step 4: remote delivery of the same checkpoints over HTTP, acknowledged by sequence, retried |
| Bidirectional sync with conflict resolution | Every node writes, conflicts resolved by rules | One direction | Later, and for migrations only (below): one writable side at a time, no conflict resolution |
| Initial load | Reload of a table to a node | Analytic child: the seed (a backup); denormalize: a consistent query | A capture source loads from its own consistent snapshot |

Order, after PostgreSQL to MariaDB: routing, declared transforms, remote delivery over HTTP with
acks, then the bidirectional migration.

## The capture source contract (public, in the core)

A plugin whose source is not a MariaDB binlog calls `cdc.MainSource(dest, src)` with a
`cdc.Source`. The core keeps everything else: the periods and their bounds, the checkpoints, the
apply and its position, the staging, the status. The source:

- `Prepare`: before the apply starts. With no initial load done it makes the destination's tables
  (`cdc.PrepareTable`: a table of the same columns is emptied, a missing one created from the
  source's description, `dbhelper.CreateTableFromColumns`, a table of other columns refused,
  never dropped). The apply is not running yet, so no checkpoint of an earlier attempt can land
  after a table is emptied; the checkpoints of an unfinished load are removed first.
- `Run`: the initial load (`Sink.Load`, `Sink.FinishLoad` at the position the stream starts
  from), then the changes (`Insert`, `Update`, `Delete`, `Truncate`, `Commit` at each
  transaction's end with the source's position and commit time: the period's first commit time
  is where the link's delay counts from).
- `Truncate`: the source emptied a table. The rows buffered for it in the open period are void;
  the checkpoint's table carries `Truncate` (`wire.TableFiles`), and the apply empties the
  destination table in the checkpoint's transaction (a `DELETE`, never `TRUNCATE TABLE`, which
  would commit it) before the deletes and inserts that followed. Applied twice, the same table.
  A staged destination refuses it (the feed stops with the reason: rebuild).
- `SourceEpoch` / `SetSourceEpoch`: the source's lineage at the position (PostgreSQL:
  `<system identifier>/<timeline>`), kept in the State. A source whose positions restart on a new
  line after a failover checks, at its resume on another epoch, that the position is not past
  the fork. A period closes only at a commit. The source acknowledges its log only
  up to `Sink.Applied()` (what the destination committed), or up to its position when
  `Sink.Idle()` (nothing captured waits).
- `Dropper` (optional): the plugin run with `-drop` removes what the source created on the
  source server for the feed, listed in the State (`Owned`), nothing else.

The position is the source's own: `State.GTID` holds a PostgreSQL LSN for that source. The wire
gains generic fields only: `Config.SourceKind`, `Config.SourceOptions`, `Endpoint.Database`;
`State.NeedsInit`, `Reason`, `Owned`, `SourceEpoch`; `TableFiles.Truncate`; `Status.Truncates`; `Status.SourceKind`, `SourceRetainedMB`,
`SourceRetainedMaxMB`, `SourceWarning`, `InitialLoad`, `InitialLoadTables`, `SourceStatements`;
the state `needs_init`. The InnoDB destination moved into the core (`cdc.InnoDB`) so a capture
plugin reuses it.

## In replication-manager

- Settings of the destination cluster (T16, T14): `replication-plugin-feed-source-cluster` (a
  PostgreSQL cluster of this replication-manager; empty is the off switch),
  `replication-plugin-feed-enabled` (true: the feed's start and stop, the single switch the GUI and
  the replication interface's cdc link set; only `syncReplicationFeed` writes the TOML's
  `enabled`),
  `replication-plugin-feed-database`, `replication-plugin-feed-tables`,
  `replication-plugin-feed-create-source-objects` (false by default),
  `replication-plugin-feed-retained-max` (MB, 10240). GUI: Settings, High Availability, CDC Feed.
- `syncReplicationFeed` writes the feed's TOML (`replication-plugins/feed.toml`) from them every
  tick, the source being the source cluster's master and the target this cluster's master; the
  usual supervisor runs it (`replplugin-<plugin>`, signature, manifest tier gate ERR00132).
  Stopped (or without source), the TOML is disabled and the position and the source objects
  are kept. `ReinitReplicationPlugin` (the rebuild) and `holdReplPluginAt` (the stop-wait) are the
  one implementation the replication interface's cdc link calls; neither touches the source.
  - The hold keeps the supervisor from starting the plugin again while its files and State
    change (`replPluginsHeld`, under `replPluginsMu`); the drop checks again, once held, that the
    feed was not switched on meanwhile.
  - The rebuild does not need the feed switched off: once released, the next tick starts it on
    the new initial load.
  - A new initial load from the start (no restore done, no checkpoint) sets the position a
    transactional destination keeps on the target (`cdc_position`) back to zero before it
    applies anything: the old position would skip the new checkpoints as applied.
  - A State that can not be read is ERR00132, the plugin not started, never "no new initial load
    needed".
- States (HA domain of the destination cluster): **CINF0040** what the source keeps for the feed
  and its bound (and the initial load's progress); **WARN0360** a warning about the source
  (`max_slot_wal_keep_size` unset, a slot over the bound that is not the feed's); **ERR00140** the
  feed waits for a new initial load, with the reason; the usual CINF0017, WARN0242 and WARN0243.
  Each statement the source ran on the source server is logged once (F11).
- API (GUI buttons, Swagger, ACL `cluster-replication`):
  `replication-plugin-actions/reinit/{plugin}` (the feed's rejoin: a new initial load, the
  owned objects kept for it to replace), `replication-plugin-actions/drop-source-objects/{plugin}`
  (the feed switched off: its own slot and publication dropped, the statements returned).
- The feed appears through the generic replication interface as a link of kind cdc (lag,
  position read and applied, last error, from its status line); its rejoin is the resume from
  its slot, or a new initial load when the slot is gone.
- Dashboard: the feed is a link into the destination's master from another cluster, so its row
  (`replicationRow`, MONITOR_PLUGIN.md "The row of a monitored object") is a plain SLAVE row under
  the master, named `<source master host> (postgresql-feed)` (`linkKind`: a plugin
  `repl-<engine>-mariadb-cdc` whose engine is not MariaDB is `<engine>-feed`), its IO and SQL the
  plugin's capture and apply, its delay the apply's (now minus the commit time of the oldest
  transaction not applied; 0 when nothing waits), its position the LSN applied (the details: the
  LSN read).
- Source failover: the TOML follows the source cluster's master (`replFeedConfig`), so after a
  failover of the PostgreSQL cluster the supervisor restarts the plugin on the new primary. What
  happens to the slot is the plugin's, below.

## PostgreSQL to MariaDB (enterprise plugin)

The plugin is private (enterprise tier); its design is with its source. What the product
guarantees:

- **Capture**: logical decoding, pgoutput, a publication and a replication slot named
  `repman_<cluster>`; the position is the LSN; the WAL is acknowledged only once the destination
  committed it. The protocol layer is go-pq-cdc (MIT): its replication connection, pgoutput
  decoder, keepalives and standby status. Not its connector: it writes metadata tables into the
  source for its snapshots, may `ALTER TABLE ... REPLICA IDENTITY` and opens an HTTP port.
- **Initial load**: from the snapshot the slot exports at its creation, so the load and the
  stream join at the slot's consistent point, without a gap.
- **Types**: each PostgreSQL type maps to one MariaDB type and a checked conversion; a type
  without a faithful equivalent refuses its table with the reason, a value the MariaDB type
  cannot hold (NaN, infinity, a BC date) stops the feed with the table and column. Never a
  silent conversion (LOAD DATA LOCAL would only warn).
- **DDL**: pgoutput carries none. With the plugin's setting `replication-plugin-capture-ddl`
  (off by default: the client's consent) the feed carries the schema changes, below "Schema
  changes". Off, a relation whose columns changed stops the feed (schema drift) with the state; it
  resumes once the destination has the same columns, or after a new initial load.
- **TRUNCATE**: streamed (every table a `TRUNCATE ... CASCADE` empties that the feed carries),
  in its transaction: the destination table emptied, then the rows written after it. A
  publication the feed did not create that does not publish truncate is a warning (WARN0360):
  the destination would keep its rows.
- **Source failover** (the PostgreSQL cluster's primary replaced by a standby):
  - PostgreSQL 17: the slot is created with `FAILOVER` (`CREATE_REPLICATION_SLOT ... LOGICAL
    pgoutput (SNAPSHOT 'export', FAILOVER true)`). A standby that synchronizes slots
    (`sync_replication_slots = on`, `hot_standby_feedback = on`, `primary_slot_name`, a `dbname`
    in `primary_conninfo`: the client's configuration, never changed by the feed) holds a copy;
    after its promotion the feed resumes from the slot, no new initial load.
  - Before 17, or a standby that did not synchronize the slot: the slot is not on the new primary,
    the feed stops with ERR00140 (a new initial load), the reason naming the failover (timeline A
    to B), the new primary and why the slot is missing. Warned beforehand (WARN0360).
  - The fork: the State keeps the timeline of the position (`SourceEpoch`). Resumed on another
    timeline, the plugin reads `TIMELINE_HISTORY` and refuses (ERR00140) a position past the point
    where its timeline ended: those changes were the old primary's alone (an asynchronous standby
    promoted) and are on the destination. `synchronized_standby_slots` on the primary (17) makes
    the walsender wait for the standbys before it sends a change, so the feed never gets ahead of
    them; unset, it is a warning. Another system identifier (another cluster) is refused too.
  - A slot of the same name left on the old primary, now a standby (the feed's slot from before a
    switchover), blocks the synchronization of the new primary's slot to it (PostgreSQL keeps a
    local slot over a synced one): it must be dropped on that standby for the next failover to
    keep the feed (dev3 03/12). The feed never connects to the standbys, so it does not drop it.
- **Safety**:
  - creating the publication and the slot is an explicit opt-in, off by default, each statement
    logged as it ran; without it the feed says which statement to run;
  - the slot's retained WAL is a state (CINF0040); from 80% of the bound a warning (WARN0360);
    above the bound the feed drops its own slot, stops with ERR00140 and needs a new initial
    load; `max_slot_wal_keep_size` unset is a warning;
  - the client's other slots and publications are never changed: a publication the feed did not
    create must already carry the tables, a slot of the same name the feed did not create is
    refused;
  - a table without a primary key, or with a replica identity that does not carry it, is refused
    (a publication would also make the client's `UPDATE` and `DELETE` fail on it).

Product questions left to the maintainer: the tier of each further capture source.

## Schema changes (#2630)

PostgreSQL replicates rows, never DDL. replication-manager already has a DDL capture for its own
PostgreSQL logical replication (#1850): an event trigger writes each DDL statement into
`replication_manager_schema.ddl_log`, a published table. That capture is one piece of code,
`dbhelper.PostgresDDLCaptureSQL` (schema, log table, `log_ddl()`, the two event triggers), shared by
the two replication plugins that carry a PostgreSQL source's DDL. Each plugin replays it its own
way:

| | `repl-postgresql-postgresql-native` (logical replication) | `repl-postgresql-mariadb-cdc` (this feed) |
|---|---|---|
| capture | the shared capture, installed by repman on every server of the cluster | the shared capture, installed by the plugin on the source, with consent |
| replay | its apply trigger on the PostgreSQL subscribers (`postgresDDLApplyInstall`, with the `replication_manager` role) | the CDC core: a DDL element per table, applied by the InnoDB destination (`DDLMapper`) |
| setting | `replication-plugin-capture-ddl`, default **true** (`replication-pg-logical-ddl` still read as its alias) | `replication-plugin-capture-ddl`, default **false** |

Both declare the setting in their manifest (`ReplicationManifest.Settings`); repman shows and stores
it per cluster (`[[repl-plugin]]`, Settings, High Availability, Replication Plugins) and hands it
over (a CDC plugin's environment `REPMAN_REPL_SETTING_REPLICATION_PLUGIN_CAPTURE_DDL`).

**Active while one consumer wants it (Stéphane, 16/12).** The capture of a source has several
consumers: its own logical replication (the native setting, else `replication-pg-logical-ddl`) and
every feed of this replication-manager that reads it with its consent. It is ACTIVE (its event
triggers enabled) while at least one wants it, and INACTIVE (`ALTER EVENT TRIGGER ... DISABLE`:
nothing logged) when none does. A setting turned off never drops its objects; they go only with an
explicit removal (the feed's `-drop` of what it installed). One place decides,
`reconcileDDLCapture` (`cluster/cluster_ddl_capture.go`): run on each server of the source at the
native bootstrap, subscription and promotion, when either plugin's setting changes, and when a
feed's source cluster changes (the former and the new source). The native replication wanting it
installs it whole (capture and replay, enabled); otherwise its event triggers are enabled when a
feed wants it and disabled when nobody does. A feed with its consent installs the capture when it is
missing and enables it when it is disabled, at its start: the consent turned on while the feed runs
reaches it at its next start (stop and start the link), and until then the capture may be missing
(enabled at once when it is installed). On a physical (streaming) source only the primary is set:
its standbys follow it by replication and refuse a change in recovery. The changes of a setting
(either plugin's) and of a feed's source run one at a time (`pgCaptureApplyMu`); the bootstrap,
subscription and promotion paths are not serialized with them (no global lock in those paths: a
hung server must never hold them), which is harmless: every path is idempotent and reads the
consumers at run time, so the end state converges.

**The capture on a feed source (F1).** Installing an event trigger and a table in the client's
database is a change of it: only with the setting on. The plugin installs the capture part only
(never the apply trigger, never the role), records `ddl-capture` in `State.Owned` when it created
the log, puts the log in the feed's own publication (`ALTER PUBLICATION ... ADD TABLE`, or in the
publication it creates). A publication that is not the feed's is never changed: a warning gives the
statement. A source where the install fails (an event trigger needs a superuser) is a warning
(WARN0360): the feed runs as before. Switched off, the capture stays installed, disabled when no
other consumer wants it (above); `-drop` (the operator's removal of the feed's source objects) drops
the event triggers, the function, the log and the schema the feed installed, unless another
publication carries the log (the native replication's): then it stays.
The guard of `log_ddl()` that keeps a subscriber from logging now only looks at subscriptions
owned by the `replication_manager` role (repman's own): a client's server that subscribes to
something else still logs.

**In the stream.** The log row arrives in the DDL's transaction at its place (after the rows before
the statement, before the relation and the rows after it); a rolled back DDL never arrives. The
plugin:
- splits the query string into statements (strings, dollar quotes, comments respected) and parses
  the subset it carries (no cgo: no libpg_query);
- resolves an unqualified table with the logged `search_path` (`$user` the session user) and a new
  type by asking the source (`SELECT NULL::<type>` in a read-only transaction: the row description
  gives its OID and modifier), then maps it with its one type mapping (`mapColumn`);
- carries a type change without USING within one family, wider or narrower (Stéphane, 16/12):
  the integers, varchar and text, numeric, timestamp and time of one kind. A narrowing PostgreSQL
  logged succeeded on every value (its ALTER fails on one that does not fit); the destination's
  ALTER runs in a strict session (STRICT_ALL_TABLES, TIME_ROUND_FRACTIONAL), so a value that does
  not fit there is an error that pauses the table with MariaDB's error, never a silent truncation;
- reads the value the rows already in the table take for a column added with a default
  (`pg_attribute.attmissingval`); no stored value means the source rewrote the table (a volatile
  default): not carried;
- publishes one DDL element per carried table (`Sink.DDL`), the changes in MariaDB types
  (`DDLElement.Changes`), or the reason it is not carried (`DDLElement.Reason`), and updates its own
  description of the table;
- skips a log row of a query string it already handled in the transaction (a DROP is logged twice,
  by `sql_drop` and `ddl_command_end`; each statement of a multi-statement string is logged with the
  whole string).

Carried: ADD COLUMN (nullable, or with a constant default), DROP COLUMN, RENAME COLUMN (key columns
included), ALTER COLUMN TYPE within one family, wider or narrower (integers, varchar and text,
numeric, timestamp or time of one kind), DROP NOT NULL. Accepted
with no change on the destination: SET/DROP DEFAULT, SET NOT NULL, constraints other than the
primary key, storage and owner settings, CREATE/DROP INDEX. Not carried (the table paused): DROP
TABLE, a rename of the table, a primary key added or a key column dropped, a type change with USING
(values rewritten outside the log) or across families, a serial, identity or generated column added, SET UNLOGGED, REPLICA IDENTITY NOTHING or
USING INDEX, an enum label added to a carried column's type, a DDL inside a function or a DO block
whose effect then shows as a relation drift. A new table that matches the feed's tables is a
warning: a rejoin carries it.

**The cut inside a transaction.** `Sink.DDL` flushes the open period (the rows of the transaction
before the DDL included), publishes the element, and records in the State the number of elements of
that transaction published (`State.TxCuts`, `<commit LSN>:<n>`), committed with them (`saveState`).
The position does not move before the commit. After a restart the plugin reads the transaction again
from its start and skips everything before its n-th element: the rows before a DROP COLUMN are never
applied after it.

**The apply.** `applyDDL` gains the branch of the tables of the rules (a capture source's tables;
before, an element reached the indexes and copies only), for an element with `Changes` or `Reason`
(a MariaDB source's statement alone keeps WARN0341). A denormalizing index whose source table
changes columns is paused (its own table is the query's).

**Which edition translates (Stéphane, 16/12: every new implementation of an interface is commercial
by default, only the contract is public).** The public core carries the contract only: the
element (`Changes`, `Reason`), `Sink.DDL` and its cut counter, the `DDLMapper` interface, the
rule-table branch and the per-table pause. The public InnoDB destination (`cdc.InnoDB`) does **not**
implement `DDLMapper`: a DDL element there pauses the table, as before. The translation of the
column changes into MariaDB ALTERs is the enterprise edition of that destination, in the
PostgreSQL feed plugin (signer repository, `source/replplugin-postgresql`, signed and
licence-gated): one ALTER per change, rendered with `dbhelper.ColumnDefSQL` and the dbhelper
quoting, each checked against the table's columns first (an added column there, a dropped or
renamed one gone: skipped), so an element applied twice after a crash gives the same table.

**Pause: one decision, one place.** `ddlNotCarried` pauses the table (its key `table:<destination
schema>.<table>` in `applied.json` Paused, beside the indexes'): its later rows are not applied, the
others go on, the reason with the statement is the apply's error (WARN0243), a rejoin clears it (a
new initial load). The rejoin makes the destination tables the feed made (`dest:` entries of
`State.Owned`, kept by a rejoin) again from the source's description now, so a paused table comes
back with the source's current columns and types; a table the feed did not make is emptied or
refused as before, never dropped; the source is never touched. Stopping the whole feed instead is a one-line change there (return the error).

**Guards.** Each relation that follows is checked against the description the elements made (names,
type OID and modifier); a difference no element explains pauses the table, with the last statement
the plugin could not read. The first relation of a table after a start gives its columns at that
place of the stream (the source's catalog may already be past the feed's position after a restart).
A row of a table whose relation has not come again after a DDL stops the feed: never a row placed
in columns that moved. The drift check now also compares the type modifier (a `varchar(50)` to
`varchar(20)` kept the OID and passed before).

**The initial load.** The tables are described again inside the slot's exported snapshot (its
catalog is the snapshot's): a DDL between the first description and the slot is in the load. A table
rewritten after the snapshot (a rewriting ALTER, a TRUNCATE) looks empty to the snapshot (not
MVCC-safe, PostgreSQL's documentation): its `relfilenode` read in the snapshot and again after its
read differ, the load fails with the reason and starts again.

**The log stays bounded (F3/F4, on the client's disk).** Only when the feed owns the log: every
check (30 s), above 1000 rows, the rows the destination has applied are deleted down to the last 500,
each DELETE logged (F11).

## Bidirectional, for migrations only (design, not coded)

The purpose is a **migration** with a way back, not multi-master.

1. **Forward feed** old to new (e.g. PostgreSQL to MariaDB), with its initial load.
2. **Cut-over**, one orchestrated action, a state per step, each step logged with its exact
   statement and reproducible by hand (F11), each step a client script hook (F6):
   1. stop writes on the old side (the client's script, or read-only where repman can set it);
   2. wait for the forward lag to be 0 (applied position = the old side's current position);
   3. record both positions: the old side's (LSN or GTID) and the new side's (its GTID);
   4. start the **reverse feed** new to old from the new side's recorded position;
   5. release writes on the new side.
   A rollback is the same action the other way.
3. **One writable side at a time**: no conflict resolution. A write that reaches the side that
   must be passive (a change captured there that the feed did not apply) stops the feed with a
   state, never merges.
4. **Loop prevention**, mandatory: a change applied by a feed is never captured back.
   - MariaDB destination: an index (index mode) is applied with `sql_log_bin=0` since 04/12
     (CDC_CORE.md "An index is a stream, a copy is replicated"), so it is never captured back.
     A migration feed is a copy (table or full mode), which keeps the binlog on so the
     destination's own replicas follow it: `sql_log_bin=0` cannot be its loop prevention. Its
     reverse feed needs another way, none of which exists today (the capture skips no
     transaction by a marker, nor by server id): a marker its transactions carry that the
     capture skips, or a server id filter, decided at its design.
   - PostgreSQL destination: the apply session sets a replication origin
     (`pg_replication_origin_session_setup`), and the capture asks pgoutput for `origin = none`
     (PostgreSQL 16+). go-pq-cdc's `StartOptions` has no origin option today: the capture would
     send its own `START_REPLICATION` with it, or the option is added upstream (MIT).
5. **What step 1 already prepares**: the capture source contract (a reverse feed is another
   source and destination pair on the same core); positions recorded per feed in its State and
   its destination (`Positioner`), which the cut-over reads; the lag and applied position in the
   status; the owned-objects list for the slot a reverse feed would create; the needs-init state
   for a side that lost its position.

## The enterprise boundary

The PostgreSQL capture is enterprise: its code (pgoutput, the publication and slot, the type
mapping) is only in the private plugin set (`source/replplugin-postgresql` of the signer
repository), built with `PLUGIN_ENTERPRISE=ON`, signed, its manifest `tier: enterprise`, and the
binary refuses to run without `REPMAN_REPLPLUGIN_ENTERPRISE_PLAN=1`. replication-manager keeps the
generic part: the capture source contract and the core (`cdc.MainSource`, `Sink`), the settings,
the supervisor, the states, the row. It knows the plugin's name as enterprise
(`enterpriseOnly` in `cdcPlugins`): without its binary (a public build) the feed is refused with
ERR00132 "is an enterprise plugin, not installed on this replication-manager...", and with its
binary on a plan that does not grant it, "needs an enterprise plan".

## What a destination would change on load

A capture source converts every value to the destination's type, so a LOAD DATA LOCAL warning on
its rows (a value the column refused, truncated or turned into its zero: LOCAL turns errors into
warnings) is never applied: the checkpoint is rolled back and the feed stops with the warning
(`dbhelper.SessionWarnings` after each table's load, capture sources only). Found on dev3 03/12:
MariaDB's UUID type refuses the UUID versions RFC 4122 does not define (PostgreSQL accepts any
128-bit value), and 1197 of 5000 md5-made uuids were stored as `00000000-...`; the plugin maps
uuid to CHAR(36) since.

## Tests

- Unit: the sink (`cdc/source_test.go`: load then changes, closing at commit only, tables not
  carried); `dbhelper.CreateTableFromColumnsSQL`; the plugin's type table and conversions.
- Unit: the truncate in the sink and its checkpoint (`TestSinkTruncate`), the source epoch; the
  plugin's fork check (`TestForkCheck`), failover slot command and warnings; the feed's row
  (`TestReplicationRowOfAPostgreSQLFeed`).
- dev3 03/12 (PostgreSQL 17.11 stream pair to MariaDB 11.4 pair, tables of 5,000 rows of every
  mapped type and 500,000 to 970,000 narrow rows): initial load equal (row-by-row checksum),
  inserts, updates (key changes too), deletes, a TRUNCATE in a transaction; SIGKILL of the plugin
  during the load's capture (twice), the load's apply (three times) and the stream (three times),
  a repman restart during a 7-minute write load: equal each time; the slot's WAL at 82% of the
  bound (warning), over it (slot dropped, ERR00140, rebuild); a switchover without slot sync
  (ERR00140 naming the failover), and with a synchronized failover slot (resumed, no new initial
  load, equal).
- Real (T13): `regtest/test_cdc_feed_postgres.go` (`testCDCFeedPostgres`, run by name with
  `REPMAN_REGTEST_CDC_SOURCE_CLUSTER`): initial load of varied types, inserts, updates (one of the
  key), deletes, a TRUNCATE inside a transaction, three SIGKILL of the plugin while the source
  writes, a stop with writes and the catch-up, the slot's retained WAL state, a rebuild.
