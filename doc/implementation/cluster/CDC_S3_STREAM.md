# The S3 stream model (#2473)

How a publisher and its reader share a stream of micro checkpoints, through a bucket between
two replication-manager instances or through the local queue on one. It follows the rules of a
binary log and its replicas, because those rules are what operators already know:

| Binary log                         | Stream                                             |
|------------------------------------|----------------------------------------------------|
| a transaction                      | a micro checkpoint (`<seq>.tar.gz`)                |
| the binary log of a master         | the stream of one index                            |
| a replica's position               | the reader's `applied.json`                        |
| binlog purge (size, age)           | the stream's cap (the same settings)               |
| a replica behind a purged binlog   | a reader behind a deleted checkpoint: needs reseed |
| a replica gone silent              | a reader whose last-seen time is stale             |

**Why a stream and not a copy of the binlog:** keeping a full binlog copy for every reader is
too heavy on a large database. A stream carries only the rows of the tables its index needs, cut
in micro checkpoints, and is deleted as it is applied.

The stream's transport, its roles and the keys are described in
[CDC_CORE.md](CDC_CORE.md#the-s3-stream-between-instances-2473); this page is the model the
publisher and the reader follow.

## Decided

- **One publisher per index stream.** The stream's path carries the index:
  `publishers/<plugin>/<source instance uri>/<source cluster>/<index>/`, under the Cloud18
  account's folder on a Cloud18 storage. The local queue (the default transport, one instance)
  has the same layout under the cluster's plugin directory.
- **One reader per stream.** A stream has one reader, as a micro checkpoint is deleted once it is
  applied. A new reader (the child failed over, a reseed) takes the stream over: it writes a
  takeover event with its starting position, and the old reader, seeing it lost the stream,
  stops itself (see "The reader as a replica").
- **Filtered capture.** A publisher captures only the tables its index needs. The capture already
  keeps only the rows of its indexes' tables in its checkpoints (the rules, `OnRow`); one capture
  per index keeps only that index's.
- **Continuity check.** The reader applies its last applied checkpoint + 1 only:
  - the next one absent and nothing above it: the reader waits (the publisher has not cut it yet);
  - the next one absent and higher ones present: the reader stops applying and says
    `checkpoint N missing, needs reseed`. It never jumps over a missing checkpoint. That error is
    the link's last error, so the link is stopped by the monitor's own rule: the stopped-following
    state on the reader's master (WARN0368), SlaveErr on the publisher's side.
- **Bounded stream.** A stream is capped by the binary log's purge settings, with no new setting:
  its size by the binlog budget (`force-binlog-purge-total-size`, or the budget it follows when 0:
  `BinlogBudget`), its age by the master's own binlog expiry (`binlog_expire_logs_seconds`, else
  `expire_logs_days`: `binlogRetention`). Past the cap the publisher deletes the oldest
  checkpoints, whole; a reader that had not applied them then meets the continuity check.
- **Acknowledgement**, unchanged: the reader writes `applied.json`, then deletes the checkpoint it
  applied.
- **Liveness.** The reader's own object in the stream (`subscribers/<uri>/<cluster>`) carries a
  last-seen time, written every checkpoint interval, applying, idle or stopped. How the publisher's
  side reads it is "The reader as a replica".

## Indexes and their streams (decided)

- **An index lives on the destination.** It is a user-named index of the destination cluster (a
  `replication-plugin-index` entry): its tables (table mode) or its query (index mode), its
  destination schema and table, and the destination plugin it goes through (`destination`, the
  per-index form of the cluster's `replication-plugin-destination`; empty, the cluster's own). One
  child holds InnoDB, S3 and DuckDB indexes side by side: each destination plugin is a process of
  its own, with its own binlog reader and its own position (`index-<plugin>.toml` beside the
  child's own plugin, `writeReplPluginIndexes`, `cluster_replplugin_index.go`).
- **The destination names the indexes it reads,** by declaring them in its subscriber object; the
  publisher captures one stream per declared index, at
  `publishers/<plugin>/<uri>/<cluster>/<index>/`.
- **The default index `all`.** With no index named, the whole table pattern
  (`replication-plugin-publish-tables`) is one stream named `all`. The name is reserved: no index
  can be called `all`.
- **An empty destination table keeps the source table's name** (table mode), as today.
- **In the code** (`cluster_replplugin_s3.go`, `cluster_external_replica.go`): the destination
  writes one feed TOML per index stream it reads (`feed.toml` for `all`, `feed-<index>.toml`,
  `replFeedIndexes`) and one subscriber object per stream, under
  `<stream>/subscribers/<uri>/<cluster>`, declaring the index (`S3Subscriber.Stream`,
  `S3Subscriber.Index`). The publisher lists the streams beside `all` and their subscribers
  (`listReplSubscribers`), and runs one capture per stream (`publish.toml` for `all`,
  `publish-<index>.toml` for a declared table-mode index, with that index's tables only:
  `replPublishIndexes`, `replPublishConfig`); a stream no longer wanted is stopped, its position
  kept. A declared index is taken from the first subscriber that declares it; a query-mode index
  does not travel through S3.
- **The engines on the destination server** come from the server's own plugins, as provisioning
  loads them (the `s3` configurator tag, the DuckDB engine of MariaDB's DuckDB image): no image of
  ours.

## The channel name of a link

The external replica's name and row, and WARN0368, show a link's channel (`linkChannel`): a CDC
link its index stream, `all` or the index's name, for display only; a native link its real channel
name, and the empty name for the default channel, never a label: in MariaDB `CHANGE MASTER
'default'` names another connection. No action reads these names: the GUI's link actions send the
server's id and cluster, and the server's own replication rows keep their real channel. Test:
`TestLinkChannelNames`.

## Restarting a stream from zero

Asked on the reader's cluster (`POST /api/clusters/{cluster}/replication-plugin-actions/reset-stream/{stream}`,
grant cluster-replication; MCP `cluster-reset-replication-stream`; the GUI's "Restart Stream From
Zero" on the cluster's S3 stream settings), for one stream of its feed (`all`, or a table-mode index):

1. **The reader** (`ResetReplicationStream`) writes its request (`<feed TOML>.reset`, an id), which
   keeps its feed stopped from then on (`syncReplicationFeed`); it stops, drops its checkpoints, its
   applied and merged files and its row of `replication_manager_schema.cdc_position` on the master,
   and names the request in its subscriber object (`S3Subscriber.Reset`, the link shown stopped).
   CINF0041 says it waits.
2. **The publisher's replication-manager** (`handleReplStreamResets`, at its next pass over the
   subscribers) stops its capture of that stream, deletes every object of the stream but the
   subscribers' (`deleteReplStreamObjects`: the checkpoints, the manifest, the applied and reset
   markers), drops its capture's local position (its State then holds no GTID: a new initial load,
   by select, the source only read), writes the stream's reset marker (`reset.json`, the request's
   id) and records the request as done (`<publish TOML>.reset-done`), so a request is carried out
   once. Its capture starts again at the next tick.
3. **The reader** reads the marker (`checkReplStreamResets`): once it names its request, it removes
   the request and its feed starts again, from the new initial load (the init empties or makes each
   destination table first), never from an old checkpoint.

Every step is logged with what it did. Tests: `TestDeleteReplStreamObjects`,
`TestResetReplicationStreamRefusals`, `TestDeleteCDCPosition`.

## The reader as a replica (decided)

The publisher's side shows a reader exactly as a replica: its link to the stream is its IO thread,
its apply its SQL thread, and its state comes from the monitor's own checks on those fields
(`replicaRowState`, `externalReplicaState`), with no rule of its own (`subscriberRow`,
`cluster_external_replica.go`):

| The reader                                                  | IO thread    | SQL thread | Last error                              |
|-------------------------------------------------------------|--------------|------------|-----------------------------------------|
| reading and applying                                        | Yes          | Yes        |                                         |
| stopped on purpose by its own replication-manager (`stopped` in its object, its feed switched off) | No | No | none: a STOP SLAVE |
| silent past `replication-plugin-subscriber-timeout`, no stop | Connecting   | as written |                                         |
| its next checkpoint missing                                 | Yes          | No         | `checkpoint N missing, needs reseed`    |

- A silent reader is a replica that lost its master past `slave_net_timeout`: it takes whatever
  state the monitor gives a replica in Connecting.
- SlaveErr and the stopped-following state come from the same checks as for any replica; the red
  blinking signal follows SlaveErr on the external replica.
- `replication-plugin-subscriber-timeout` is the IO side's timeout, as `slave_net_timeout`;
  0 switches it off. Its default (300 s in the code) is **open**.
- **Takeover (open, not built yet):** a new reader writes a takeover event with its starting
  position; the old reader sees it lost the stream and stops itself. It replaces refusing a second
  reader.

## The init and the reload of an index (decided 04/12)

Measured on a 214M-row S3 index (04/12): the source read is about 10 times faster than the
writer; the reader applied one init checkpoint after the other, so one writer session (500-row
statements, a round trip and a commit each, 21-36k rows/s, the target at 14% CPU). The decided
model:

**Source side.** One init query, one consistent snapshot, one GTID: no lock step, no second source
reader. The checkpoints keep splitting the rows per destination partition.

**The source read never holds a half-read result set.** Inside the one snapshot, the init reads
short range SELECTs: a table by ranges of its primary key, an index's query by ranges of its
driving table's primary key (the range's upper key read on that key, then the query restricted to
the range, pushed into the derived table). Each range is read whole, its result set closed, before
its rows go into the stream; the next range is read only when the transport has room. A pause on
the queue's cap then meets only `wait_timeout` (an idle transaction), never `net_write_timeout`
(04/12: the source aborted the init's single streamed query after 60 s at the cap, and the
restarted init emptied ~185M rows). An init restarted resumes or restarts into the shadow, never
empties a table that serves.

**Two control events in the stream.** The init-start is the `-schema` element (the snapshot GTID,
the table, tagged when it is a reload); the init-end is the last init part, carrying the
rows read on the source (`InitPart.Rows`). The "init done" state comes from the init-end received.
The reader checks the rows it wrote against that count; another count pauses the index with the
reason (a lost or skipped checkpoint never leaves an index short silently).

**An interrupted init.** The publisher records the checkpoint its init started at (`State.InitFrom`);
found set at a restart, the init was interrupted: its checkpoints, from there to the last one
published, are marked stale in the transport (`stale.json` beside the checkpoints, local queue or
S3 stream, its newest 16 ranges) before anything else runs, and the init is published again. The
reader skips a stale checkpoint without applying it (before: an index restarted during its init
applied 11 minutes of old parts before the new init emptied its table).

**Load mode.** Between init-start and init-end the reader applies up to N init checkpoints at once
(N = `replication-plugin-threads`; 1 switches it off), insert only, unordered, then the next N;
the position is the highest checkpoint with every one before it applied. A process's first window,
and the parts after a failed one, delete their keys first (a part in flight at a stop may be half
there); every other part is a plain INSERT. Engines: a row-lock engine (InnoDB, RocksDB,
PostgreSQL; the S3 plugin, whose init goes to InnoDB delta tables) writes concurrently into the
table; a table-lock engine (Aria, MyISAM, the S3 work tables) writes one temporary table per
writer, merged per partition at the window's end or the init-end. Each destination declares which
(`ConcurrentInitLoader`).

**Stream mode** after the init-end, as before: checkpoints in order, the partitions of one in
parallel, the position in the same transaction as the rows.

**The reload: a shadow table, loaded a table per partition.** The live index keeps serving
queries and keeps receiving the stream, without interruption, while a shadow of the whole table is
built beside it; the clients then switch to it at once, never to a mix of old and new partitions:

- *Names.* The shadow is `<t>_rs_<h>`; the table each destination partition `p` is loaded into
  `<t>_<p>_rs_<h>` (the CDC's partition names start with `p`); the live table swapped out
  `<t>_old_<h>`. `h` is a short hash of the stream's identity (the source instance, the source
  cluster, the index's name and generation, the table), `<t>` cut so the whole stays within 64
  characters. A load's leftovers are dropped by these names only: never another stream's tables.
- *Publisher.* The init query runs **concurrently** with the binlog read: the stream carries the
  live changes (checkpoints for the live table, as always) and the init parts tagged for the
  reload, interleaved. The init-start is published in the same critical section as the
  snapshot's GTID is read (no checkpoint can be cut between them), so every change after the
  snapshot is in a checkpoint after the init-start. A reload from a changed index definition
  computes both definitions until the swap: the old one for the live table, the new one for the
  shadow (the capture reads the tables of both).
- *Receiver.* Two consumers, two positions: the live position (every live change in order, the
  reload's parts skipped) and the reload's. The reload's consumer loads the init parts in load
  mode, each row into its partition's table: one writer per table, no lock between writers (the
  per-writer table of a table-lock engine is that table: no separate merge). At the init-end it
  checks the count, attaches the partition tables into the shadow (InnoDB, RocksDB: `EXCHANGE
  PARTITION` into the shadow, never into the live table; an index not partitioned is loaded into
  the shadow directly), then catches the shadow up with the live changes from the init-start on,
  in order, those the snapshot already holds skipped. A checkpoint is deleted only once both
  consumers have applied it. What the reload holds back is bounded by the stream's cap: past it,
  the reload is aborted with a state (its tables dropped, the live table and its position
  untouched), never the live apply paused.
- *Swap.* Once the shadow reaches the live position (a short pause of the live apply, the final
  catch-up): one `RENAME TABLE t TO <t>_old_<h>, <t>_rs_<h> TO t`, the old table dropped, one
  position again. The S3 destination (never EXCHANGE on S3: it crashes MariaDB 12.3) builds a new
  Spider front over the new partition tables, then RENAMEs the front. A full double copy on disk
  during the reload is expected: the free space is checked before it starts, a state raised when
  short.
- *Several streams into one table* (several readers or indexes writing one `schema.table`,
  decided 04/12): the table's partitioning gets the stream's identity as a source column, its
  first RANGE level, and the table is stored as one table per (stream, partition) behind a Spider
  front, for every engine (as the S3 destination already is), so each stream's slice is
  independent. A stream's reload loads its own new partition tables and catches them up to its
  live position; then the front is rebuilt over that stream's new tables and the other streams'
  current ones and swapped in by one `RENAME TABLE` (atomic for readers); the stream's old tables
  are dropped. A table written by one stream keeps the shadow with native partitioning and one
  RENAME. Until this is built, a reload into a table written by several streams is refused with a
  state naming them. Spider rule: `spider_direct_aggregate` off (a wrong SUM on constant primary
  key lookups, MariaDB 12.3.4).
- *DuckDB and ColumnStore* have no MariaDB partitions: their index is loaded into the shadow
  directly and swapped by `RENAME TABLE` (ColumnStore takes it; DuckDB's engine to be verified on a
  test child before it is relied on).
- *A failure or a restart* of the reload drops its tables and starts the reload again; the live
  table, its position and its state stay as they were.

## The reseed of a reader (decided)

A reader that needs a reseed (its next checkpoint is gone, or it is new on a stream already
read) never touches the live destination table while it reseeds:

- the fresh copy is loaded into `<table>_reseed`, next to the live table, which keeps serving its
  old data the whole time;
- after the load, the reader replays the stream from the checkpoint the copy was taken at (the
  recorded start checkpoint) into `<table>_reseed`, until it has caught up;
- then the two are swapped atomically.

Open, proposed:

- **The swap:** one statement, `RENAME TABLE t TO t_old, t_reseed TO t`, so a client never sees
  the table missing. That is the existing `dbhelper.SwapTables` (the ColumnStore conversion's
  swap), to reuse (T2). Then `t_old` is dropped at once, or kept until the next checkpoint applied
  to `t` succeeds (proposed: kept until then, so a failure right after the swap can swap back).
- **A failed or interrupted reseed** drops `<table>_reseed` and leaves the live table, its
  position and its stopped-following state as they were: nothing half done.
- **Across engines**, to check before it is built:
  - a table-mode index's destination (InnoDB): a multi-table `RENAME TABLE` is atomic;
  - a query-mode (denormalized) index: the same, its table being one table of the destination;
  - the S3 engine: one S3 table per partition behind a Spider front (below), each swapped by
    `RENAME TABLE`; MariaDB's S3 engine renames an S3 table by moving its objects in the bucket
    (a copy on the S3 side, not through the server);
  - the DuckDB engine: whether its tables take a `RENAME TABLE` in the same statement as an InnoDB
    one, and atomically, is not verified;
  - `RENAME TABLE` between engines is not needed: `t` and `t_reseed` always have the same engine.

## Open

- **The liveness timeout (3):** `replication-plugin-subscriber-timeout`, in seconds, 0 off; its
  default, 300 in the code for now.
- **Where a new reader starts.** A reader with no position yet starts at the stream's first
  checkpoint. A stream that was already read and deleted up to N starts above N: the reader would
  meet the continuity check at once. Proposed: the stream's manifest records the checkpoint its
  current init starts at, and a new reader starts there; when that one is gone, it reseeds as
  above.
- **The cap on the local queue.** On one instance the publisher and its reader are one process
  that pauses the binlog reading when its queue is full (`max_pending_mb`, never a dropped change).
  Proposed: the cap and its deletion apply to a publisher with a separate reader (the capture role,
  through S3); the local queue keeps its pause.

## Destination engines (decided)

The engines of the MariaDB child, the plugin each goes through behind the scenes, their partition
option and why one is disabled are the model of
[CDC_CORE.md](CDC_CORE.md#destination-engines-of-the-mariadb-child): InnoDB, Aria, TidesDB, RocksDB,
DuckDB, S3, packed Aria. Here, what the stream needs of them:

- **Writable family** (InnoDB, Aria, TidesDB, RocksDB), applied by the MariaDB destination:
  InnoDB, TidesDB and RocksDB directly, the position in the rows' transaction; Aria (not
  transactional) through the InnoDB staging, the checkpoint and its position committed there in
  one transaction, then merged every round (`applier.staged`, `nonTransactionalIndex`, `stage`),
  the merge idempotent by key. The engine is checked on the target (`EngineChecker`,
  `information_schema.ENGINES`: supported, transactional); the table is made with its columns then
  moved to the engine (`ConvertTableEngineConn`).
- **Rebuild family** (S3, packed Aria): changes land in the index's InnoDB delta tables
  (`cdc_<index>_<schema>_<table>_replace`, `_delete`, `_applied`, in `replication_manager_schema`)
  with the position in that transaction; a rebuild then copies the partition (S3) or the whole
  table (packed Aria) into a writable work copy, applies the delta, packs it and swaps it in
  with `RENAME TABLE`, and empties the delta after the swap. A work copy left
  by a crash is dropped and redone; the live table is untouched until the one-statement swap (the
  `_reseed` rule).
  - The shared rebuild path is in the public core (`cdc.Rebuilder`, `rebuild.go`): the scheduling
    (archive interval, partition rows, the open partition deferred), the changed partitions, the
    table-mode and index-mode rebuild drivers and the delta accounting, around the
    `RebuildPartitionStatements` / `RebuildIndexPartitionStatements` statements and the partition
    pool, behind a `Packer` (`PackEngine`: the engine the work table is moved to before the swap).
  - **S3 stays enterprise:** the public plugin registers no S3 packer and refuses `target_engine S3`;
    an S3 index goes to the enterprise plugin `repl-mariadb-s3-cdc` (`IndexEngineDestination`),
    which refuses to run without the enterprise plan; the engine list shows it disabled with
    "requires the enterprise plan" when the seat lacks it.
  - **Packed Aria** (designed, not built): whole tables only, as checked in CDC_CORE.md.

### One table per partition, a Spider front (S3, 2026-12-04)

MariaDB 12.3.4 crashed the child three times (SIGSEGV in `ha_s3::discover_check_version`, 03-04/12)
whenever a partitioned S3 table was opened while another session exchanged one of its partitions or
moved a work table to S3: the rebuild's own copy out of a partition, or any reader, monitoring's
`information_schema` queries included. A lock in the plugin cannot cover the other readers. The
maintainer's decision: no partitioned S3 table any more.

- **Each partition is a plain S3 table** `<t>_<p>` (`dbhelper.PartitionTableName`, the name a
  PostgreSQL target gives its partitions too), made empty when the partition is made
  (`PartitionTableStatements`: built as `<t>_w_<p>` from the rows-to-put delta, its partitioning and
  the index mode's order column removed, moved to S3, renamed). A rebuild copies `<t>_<p>` into the
  InnoDB work table `<t>_w_<p>`, applies the delta, moves it to S3, then
  `RENAME TABLE <t>_<p> TO <t>_<p>_old, <t>_w_<p> TO <t>_<p>` and drops `<t>_<p>_old`
  (`RebuildPartitionStatements`, `RebuildIndexPartitionStatements`). A stop leaves either the old or
  the new table under the name; the next rebuild drops a work or old table first.
- **The destination `<t>` is the front:** a Spider table of the same `RANGE` partitioning whose
  every partition reads `<t>_<p>` on the same server (`SpiderFrontStatements`), so a query still
  reads one table and is pruned to its partitions; Spider can scan partitions in parallel
  (`spider_bgs_mode`). A view `UNION ALL` of the tables was rejected: MariaDB materializes such a
  view into a temporary table before any `GROUP BY` (every row of the index). The front is made
  again (metadata only, from an empty InnoDB table LIKE the delta, `RENAME` swap) at every `-schema`
  element and whenever the core adds partitions; a partition added by the core reads the empty table
  `<t>_empty` until then. A front of the former layout (a partitioned S3 table) is dropped and
  replaced at the next `-schema` element (an init: its rows are reloaded).
- **The link:** a Spider server per schema (`repman_spider_<checksum>`, `EnsureSpiderLink`) to a local
  account of the same name, `@localhost` through the server's socket, `SELECT` on the schema only, its
  password drawn by the plugin at each `-schema` element and kept only in the server's `mysql.servers`,
  never returned nor logged (F10). A socket-only `unix_socket` account was tried first: Spider's client
  is refused by it on 12.3.4.
- **The target needs Spider:** the db tag `spider` (the engines bundle fetches `mariadb-plugin-spider` of
  the server's release; its fragment sets `spider_same_server_link`, needed to read tables of the same
  server). The plugin refuses a target without it, with the reason.
- **The live view** `<t>_live` is unchanged: it reads the front and the delta.

## Crash recovery

Three cases, read from the code (`cluster/replplugin/cdc` and the destination plugins). Each says
what happens at the moment of the crash, what is found at restart, how it recovers, and what is
open.

### 1. The publisher crashes while capturing or writing a checkpoint

**At the moment of the crash.**
- On the local queue, the checkpoint being written is a file `<seq>.tar.gz.tmp`; it is renamed
  to `<seq>.tar.gz` only once complete.
- On S3, the checkpoint being written is a multipart upload; S3 shows the object only once the
  upload is completed.
- The capture's position (the binlog GTID and the last sequence) is in the plugin's State file. It
  is written after a checkpoint is visible, never before.

**At restart.**
- The `.tmp` file is still on disk, and the multipart upload's parts are still in the bucket. A
  reader sees neither: it lists complete checkpoints only.
- The State file holds the position of the last checkpoint written before the one that was cut,
  or of the last one written if the crash came after it was visible and before the State.

**How it recovers.**
- The capture restarts from the State's GTID (`runBinlog`) and numbers its next checkpoint after
  the highest one present: the State's, the reader's position, and the checkpoints still waiting
  (`nextSeqBase`, `S3Queue.LastSeq`; `TestNextSeqBase`).
- The binlog events after the State's GTID are captured again. If the crash came after a
  checkpoint was visible and before the State was written, the same events go into the next
  checkpoint as well: nothing is lost, and the reader applies the overlap twice, which is safe
  (case 2, idempotent by key).
- Files: `capture.go` (`flushLocked`, `publishLocked`), `transport.go` (`diskQueue.Create`,
  `diskStream.Close`, `diskStream.Abort`), `transport_s3.go` (`S3Queue.Create`, `s3Stream.Close`,
  `s3Stream.Abort`; `TestS3QueuePartialNeverVisible`).

**Open.**
- The stale `.tmp` is not removed at restart. It is overwritten only if the capture writes the same
  sequence again.
- The parts of an unfinished multipart upload stay in the bucket, billed, until a lifecycle rule of
  the bucket removes them. Nothing lists and aborts them at restart (F3).
- A failure inside the running process does remove the `.tmp` and abort the upload; only a crash of
  the process leaves them.

### 2. The reader crashes while applying a checkpoint

Per destination:

| Destination | What one transaction holds | Where the position is read back from |
|---|---|---|
| InnoDB, direct apply (merge interval 0) | the checkpoint's rows on every destination table, and the position (`replication_manager_schema.cdc_position`) | the position table, when it is ahead of the reader's `applied.json` |
| The staging path, any destination (merge interval above 0) | the checkpoint's rows and keys in the InnoDB staging tables; no position | the reader's `applied.json` only |
| DuckDB, direct apply | nothing: the tables are applied one after the other, no transaction | the reader's `applied.json` only |
| S3 (`repl-mariadb-s3-cdc`, on an unmerged branch of the enterprise plugins) | the checkpoint's rows in the InnoDB delta tables `<t>_replace` and `<t>_delete`, and the position (it embeds the InnoDB destination's) | the position table |

**At the moment of the crash.**
- InnoDB direct and S3: the transaction is not committed; the database rolls it back.
- The staging path: the staging transaction is committed or not; `applied.json` is written after
  it, so a crash between the two leaves the rows staged and the position behind.
- DuckDB direct: some tables of the checkpoint are applied, others not.

**At restart.**
- The reader reads its `applied.json` (the file next to its plugin's TOML), then, on a destination
  with a position in the database, reads that position and takes it when it is ahead
  (`applier.runOnce`).
- It applies the checkpoints above that position, the one that was cut included.

**How it recovers.**
- InnoDB direct and S3: the cut checkpoint was rolled back whole; it is applied again whole. A
  checkpoint committed before the crash is not applied again: the position committed with it says
  so.
- The staging path and DuckDB direct: the cut checkpoint, or the one committed but not yet in
  `applied.json`, is applied again whole.
- A re-apply is safe because the apply is idempotent by key: each table of a checkpoint deletes the
  keys it carries, then loads its rows, so a checkpoint applied twice gives the same table
  (`Destination.Apply`, `ApplyDeleteThenLoad`, `stage`; the buffer's rule in `TestPeriodBuffer`).
- Files: `apply.go` (`applier.runOnce`, `applier.applyOne`), `staging.go` (`stage`), `innodb.go`
  (`InnoDB.Position`, `InnoDB.SavePosition`).
- The reader's `applied.json` file is its position. The `applied.json` object in the bucket,
  written by the acknowledgement just before the checkpoint is deleted (`S3Queue.Ack`), is only the
  notice to the publisher.
- After `applied.json` and before the delete, a crash leaves the applied checkpoint in the queue.
  It is never applied again: the reader lists only the checkpoints above its position
  (`Pending(done.Seq)`).

**Open.**
- The staging transaction carries no position, and DuckDB's direct apply has neither a transaction
  nor a position in the database. The design wants every checkpoint to land in InnoDB with its
  position in one transaction.
- No test applies a checkpoint twice on a destination and compares the table; a DDL element applied
  twice is not covered.
- A checkpoint left after `applied.json` and before its delete is never deleted. On the local queue
  it still counts in the bytes that pause the capture (`wire.PendingBytes`); in S3 it stays until
  the stream's cap deletes it as the oldest.

### 3. A crash during the move from InnoDB into the analytic engine

**At the moment of the crash.**
- The staging merge, for DuckDB or any destination with a merge interval (`mergeTable`): per
  table, a first transaction deletes the staged keys from the destination and inserts the staged
  rows; a second one empties the staging. On a non-transactional destination such as DuckDB, the
  first step can be cut halfway: some keys deleted, some rows inserted.
- The S3 rebuild of a partition (`rebuildIndex`): the partition's table `<t>_<p>` is copied to an
  InnoDB work table `<t>_w_<p>`, its delta applied, the work table converted to S3, swapped in with
  `RENAME TABLE` (the live table to `<t>_<p>_old`), then the old table dropped and the partition's
  delta emptied. A crash can come at any of these steps.

**At restart.**
- The staging merge: the staging still holds every key and row it held, as it is emptied only
  after the destination was written.
- The S3 rebuild: the partition's table holds either its old S3 data or the new one, never a mix
  (the swap is one statement); the delta is still there until its last step; a work or old table
  may be left behind (dropped first by the next rebuild).

**How it recovers.**
- The staging merge: the next merge deletes the same keys and inserts the same rows again, so a
  destination cut halfway is completed, and one already written gets the same rows again: the same
  table (`mergeWhenDue`, `applier.merge`, `mergeAll`, `mergeTable` in `staging.go`).
- The S3 rebuild: a partition whose rebuild failed keeps its S3 data and its delta for the next
  run. If the crash came after the exchange and before the delta was emptied, the next run applies
  the same delta again to the new data: by key, the same result.

**Open.**
- Neither move is crash-tested.
- Whether a work table left by a crash is dropped before the next rebuild of its partition is to
  check: the rebuild runs its first statement again on an error, which drops it only if that
  statement is the work table's drop.

### Proposals, open (awaiting Stéphane)

- **The position in the staging transaction:** the staging path records the checkpoint's position
  in `cdc_position` in the same transaction as its staged rows, so the staging path, and
  DuckDB through it, recover from InnoDB like the InnoDB and S3 destinations.
- **Clean up at restart:** the publisher removes a stale `.tmp` from its local queue, and lists and
  aborts the unfinished multipart uploads under its stream's prefix, when it starts.
- **A double-apply test:** a test applies the same checkpoint twice on a destination, the staging
  path included, and compares the table with a single apply.

## The reader's databases (replication-plugin-feed-schema-map)

A reader writes the tables of a source schema into another database of its cluster:
`replication-plugin-feed-schema-map`, `source:destination` comma separated (dev4-tpcc 30/11:
`replication_manager_schema:tpcc`, the TPC-C tables out of repman's own schema). The feed's TOML
carries it (`schema_map`) and the apply maps every checkpoint's manifest as it reads it
(`wire.MapManifestSchemas`): the tables' deltas, the init parts, the schema elements (the
destination database is created), a DDL's default schema; the CDC's own tables (`cdc_*`) never.
`replication_manager_schema` is never a destination. A DDL's statement text is not rewritten. A
change applies to what comes next: a stream reset moves what is already there (the old copies stay
where they were: dropping them is the operator's).


## The S3 engine on the Cloud18 storage (cloud18-s3-engine)

MariaDB's S3 engine reads its keys from `engine_s3.cnf` at start: the short-lived STS keys of the
Cloud18 SSO cannot back it (`s3EngineBackendOf` refuses an SSO provider). `SetupCloud18S3Engine`
(`cluster/cluster_cloud18_s3_engine.go`; API `POST .../settings/actions/cloud18-s3-engine`, grant
`cluster-settings`; the button of the S3 Engine Provider setting):

1. signs in to the storage with the registered account's stored credential (its identity token,
   `AssumeRoleWithWebIdentity`, `cluster_s3_sso.go`);
2. creates the bucket `<sub>-dwh`, `sub` the token's subject (the storage's role policy lets an
   identity create and use `${jwt:sub}-*`);
3. creates an access key of that identity through MinIO's admin API
   (`PUT /minio/admin/v3/add-service-account`, signed with the STS keys, AWS signature v4, service
   `s3`), its policy the bucket only. The body and the answer are encrypted with the caller's
   secret key, as MinIO's admin API expects (`minioAdminEncrypt`: salt, algorithm id, nonce, then a
   `sio` stream under an Argon2id key; written for this call, the AGPL client library is not used);
4. keeps it as the S3 provider `cloud18-dwh` (the providers' save path encrypts the keys at rest;
   the API never returns them; no log line holds them), reused on the next call while its bucket is
   the same: no new key each time;
5. sets `prov-db-s3-provider` to it and adds the `s3` db tag; a rolling restart loads the engine.

A refusal of the storage (the bucket, the key) is returned with the storage's code and message.
