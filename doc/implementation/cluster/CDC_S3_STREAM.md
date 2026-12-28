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

**Source side.** One init query, one consistent snapshot, one GTID. Read by several sessions at
once since 04/12 (Stéphane): the lock step opens their snapshots at one point of the binary log
("The load speed of a build", 9). The snapshot is REPEATABLE READ, set for the init's session only, never the server's setting
(`dbhelper.StartConsistentSnapshot`; PostgreSQL: `BEGIN ISOLATION LEVEL REPEATABLE READ`): a source
whose default is READ COMMITTED ignored `WITH CONSISTENT SNAPSHOT`, every range read as of its own
statement (dev3, 04/12; the delta from the GTID made it converge, but it was not one snapshot). The
snapshot holds the source's purge for the length of the read (its history list grows with the
source's writes meanwhile): Stéphane's choice (04/12). The checkpoints keep splitting the rows per destination partition.

**The source read never holds a half-read result set.** Inside the one snapshot, the init reads
short range SELECTs: a table by ranges of its primary key, an index's query by ranges of its
driving table's primary key (the range's upper key read on that key, then the query restricted to
the range, pushed into the derived table). Each range is read whole, its result set closed, before
its rows go into the stream; at most two ranges are read ahead of the encoding, so a pause for room
in the transport stops the read after them. A pause on
the queue's cap then meets only `wait_timeout` (an idle transaction), never `net_write_timeout`
(04/12: the source aborted the init's single streamed query after 60 s at the cap, and the
restarted init emptied ~185M rows). An init restarted builds a new version again, never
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
the position is the highest checkpoint with every one before it applied. An init part carries
its rows only, no keys file (see "The load speed of a build" below). A version is never resumed:
its parts are plain inserts into tables this process made. An in-place build (the off-switch, a
destination without versions) keeps its delete pass: a process's first window, and the parts
after a failed one, delete their keys first (a part in flight at a stop may be half there), the
keys taken from the rows; every other part is a plain INSERT. Engines: a row-lock engine (InnoDB, RocksDB,
PostgreSQL; the S3 plugin, whose init goes to InnoDB delta tables) writes concurrently into the
table; a table-lock engine (Aria, MyISAM, the S3 work tables) writes one temporary table per
writer, merged per partition at the window's end or the init-end. Each destination declares which
(`ConcurrentInitLoader`).

**Stream mode** after the init-end, as before: checkpoints in order, the partitions of one in
parallel, the position in the same transaction as the rows.

**The build and the reload of an index: versions (decided 04/12, replaces the shadow and the
two-consumer model).** Every build of an index (its first, a reload, a reseed of its reader) makes a
new **version** of it; the clients only ever read the front `<t>`, which reads one version whole.

1. **The publisher splits per destination partition.** In each micro checkpoint it writes one CSV
   per destination partition per table, from the index's `partition-column` and `partition-period`
   (the partitioning code is shared: `splitByPartition` moves to the publisher, the reader no
   longer splits, T2); an index not partitioned has one CSV.
   **The publisher unpacks an index-mode delta** at the cut: it runs the index's query restricted
   to the source keys that changed, on its own source, and publishes the resulting rows (per
   destination partition) with the changed source keys (`SourceKeys`), each table's files tagged
   with the index id they were computed for (the live definition and a version's new one when a
   definition changed). The reader writes them as they are and needs no connection to the source:
   an index-mode index travels through S3 like a table-mode one (the refusals of the denormalize
   mode over S3 removed).
2. **A version** is identified by a UUID (32 hex digits, no dashes), recorded in the index's state
   with its snapshot GTID and its date. Its tables are one per destination partition,
   `<t>_<p>_<uuid>` (an index not partitioned: `<t>_<uuid>`); a name over 64 characters shortens
   `<t>`, never the UUID. A version's leftovers are found and dropped by its UUID only.
3. **The front.** InnoDB, RocksDB, Aria: the native partitioned table `<t>`, assembled by `EXCHANGE
   PARTITION` of the version's partition tables into an empty partitioned shadow `<t>_<uuid>`, which
   becomes `<t>` at the switch. S3: a Spider front over the version's partition tables (never a
   RENAME of an S3 table: it copies the objects, 54 s for 7.3M rows; never EXCHANGE on S3: it
   crashes MariaDB 12.3). Every Spider front runs with `spider_direct_aggregate` off (a wrong SUM on
   constant primary key lookups, 12.3.4).
4. **Every stream object belongs to a version.** A stream's checkpoints, its `applied.json`, its
   subscriber objects, its stale and takeover marks live under the version's path:
   `publishers/<plugin>/<instance>/<cluster>/<index>/<uuid>/` on S3, `<name>.checkpoints/<uuid>/` on
   the local queue. The live stream is the current version's path; no object is shared between two
   versions, so nothing collides (checkpoint numbers, positions, marks are per version). A build is
   written into the new version's path: one consistent snapshot read by ranged SELECTs (its init
   parts), then the deltas of a second binlog cursor from the snapshot GTID; a version-start element
   in the live stream announces it (UUID, tables). The reader loads it with N concurrent writers,
   insert only, into the new version's partition tables, out of the binlog (index mode,
   `sql_log_bin=0`), while the live version keeps serving and keeps receiving the live stream. The
   same on S3 and on the local queue, whatever instance the publisher runs on: the publisher builds
   a new version whenever an init is requested on a feed that has a position, it never needs to see
   the destination; every reader takes versions (4.0 is not released: no capability negotiation, no
   in-stream build). `replication-plugin-reload-shadow` false is the off-switch: the build goes in
   place, as before versions. A failure or a restart drops the new version and builds it again from
   scratch; the live version, its position and its state are untouched.
   **A Reload of an index whose tables are gone (04/12).** A child reprovisioned under a running
   index keeps the index's position and its applied file, without its tables: every reader round
   failed on the partitions ahead (`no column ... to partition by`), and a version built beside
   them had no live table to rename at its switch; only a remove and a put recovered it. The
   Reload now looks for the tables the index writes on the child's master
   (`ReplicationPluginIndex.WrittenTables`: its table, a slice's `<t>_s<n>`, each table of a table
   mode); one gone, the reload is the one from scratch (its files, position and work tables purged,
   its TOML kept: the remove and put without the remove), logged with the missing tables. An
   unknown answer (no master, an error) keeps the version reload.
5. **Catch-up and switch.** The reader applies the new version's deltas in order. A purged binlog at
   the snapshot GTID restarts the reload, with a state. When the new version's applied GTID covers
   the live applied GTID, the live apply pauses (one checkpoint), the front is rebuilt or repointed
   and swapped in by **one `RENAME TABLE`** (every table of the index in the same statement), and the
   reader moves to the new version's path: it is the live stream from then on. It writes the switch
   into that path; the publisher then stops the old version's cursor (the new version's cursor is
   the live one) and deletes the old path whole (a prefix delete). The old version's tables are kept
   as the rollback (the same RENAME) until the next successful live checkpoint or two minutes after
   the switch, whichever first (`versionRollbackWindow`, `IndexVersions.OldDropAt` in the status:
   an idle source sends no checkpoint, and a 41 GB previous version stayed beside the new one), then
   dropped. The status shows the versions as each reader round left them (a switch, a drop, an
   abandon change them without a live checkpoint: a switched version stayed "building" in the
   status of an idle source). The first
   build of an index needs no second cursor: the live stream starts at the snapshot GTID in the
   first version's path. Tested on dev3 (04/12, a 2M-row index-mode index partitioned by day, under
   a write load): the first build, a reload, a kill -9 during the init and right after the switch,
   each checked by a full line diff of the index against its query on the source (0 lines apart),
   the child's binlog unchanged.
   **S3 versions (decided 04/12).** An S3 table is never renamed (a RENAME copies its objects) and
   never exchanged. A version of an S3 index keeps its physical base `<t>_<uuid>` for its whole life:
   its delta tables `cdc_<index>_<schema>_<t>_<uuid>_*`, its S3 tables, its Spider front made as
   `<t>_<uuid>`. The switch renames the Spider fronts only (metadata): `<t>` to the old version's
   name, `<t>_<uuid>` to `<t>`. The base of each table is the core's (`IndexVersion.Base` in the
   index's state, given to the destination: one source of truth), never a table of the plugin.
   The rebuild of a partition never renames an S3 table either: it writes a new S3 table for the
   partition (`<base>_<p>` and `<base>_<p>_g` in turn), recreates the front with that partition
   reading it (metadata only, one RENAME of the front), then drops the S3 table it replaced; the
   front's partition comments are where a partition's current S3 table is read from. Every Spider
   front reads exact results: `spider_direct_aggregate=0` (a wrong SUM on constant primary key
   lookups, wrong group keys on large GROUP BYs on 12.3.4, a crash on RapidSpace), in the spider
   tag's fragment and set by the plugin at each front it makes; the parallel scan by connection
   keys waits for its own decision.
6. **`shadow-reload-engine`** (per index, beside `target-engine`): empty, the version is loaded in
   the target engine; set, it is loaded in that engine (InnoDB for a fast concurrent load) and each
   partition table is moved to the target engine (`ALTER TABLE ... ENGINE=`) before the switch.
7. **Several streams into one table:** each stream owns its slice (its identity as a source column,
   the first `RANGE` level), its own versions; the front combines the current version of each
   stream; a stream's switch repoints only its slice, by one RENAME. Built for the MariaDB
   destination (InnoDB, Aria, RocksDB): "Several streams: what is built" below.
8. **Free space:** a build needs a second copy beside the live version: the free space of the
   target's datadir is checked before it starts; short, the build waits with a state. The target's
   SQL tells it with information_schema.DISKS; without that plugin, the plugin reads what
   replication-manager knows of the datadir (the database jobs' report of its file system, else
   DISKS), written every minute beside the plugins' TOMLs (`target-space.json`, used when under 15
   minutes old). Unknown either way, a table over 1 GB is never doubled blind: the build waits with
   the reason (WARN0378); a test child's datadir filled up during a build and its server crashed
   (04/12).
9. **Every SQL destination:** InnoDB, RocksDB, Aria in the core first; S3, DuckDB, ColumnStore in
   their enterprise plugins; PostgreSQL with its own SQL in `dbhelper` (T23).
10. **A Spider front scans its partitions in parallel over DBU distinct connections.** Spider shares
    one connection between servers of the same key (host, port, socket, user, password, SSL; the
    server's name is not part of it) and `spider_casual_read` no longer splits it (MDEV-34849,
    12.3): partitions on one key serialize. The front gets as many distinct connection keys as the
    target server has DBU (a socket path or a loopback host per key, which one is measured on
    RapidSpace), each a `SERVER` copied from the plugin's server row (no password in any statement),
    the partitions mapped round robin (partition n to key n mod DBU), `spider_bgs_mode=1` in the
    analytic profile. The servers carry the version in their name and are dropped with it. The
    front is one interface of the version build (front kind: native, the partitioned table
    assembled by EXCHANGE; spider, over the version's partition tables): if the RapidSpace test
    shows the parallel scan, every per-table engine (InnoDB, RocksDB, Aria, S3) takes the Spider
    front, a change of the kind only.
11. **S3 tables are compressed:** every statement that moves a table to S3 sets
    `COMPRESSION_ALGORITHM=zlib` (`dbhelper.EngineClause`, one place);
    `replication-plugin-s3-compression` (zlib, none) is the off-switch.

**The queue's bound is the concurrency, self-tuned.** The publisher creates at most 2N micro
checkpoints ahead of the reader (not yet applied, in the queue: the window applied and the next one,
"The load speed of a build", 5); it cuts the next one only when the reader has taken one. That is the queue's bound, live stream and version sub-stream alike (no
retention, no size cap to abort a build). N is the number of checkpoints in flight that saturates
the receiving side, not a core count, and it tunes itself: it starts at `replication-plugin-threads`,
rises while the applied rows/s keeps rising, steps back when it stops rising (or when the target's
CPU, where replication-manager already measures it, is saturated), at most
`replication-plugin-threads-max`. The reader publishes its N with its acknowledgement (`applied.json`),
which the publisher reads. The same tuner (one implementation, T2) drives the publisher's network
push when the transport is remote (an S3 bucket between two instances, a remote receiver): it
uploads several checkpoints concurrently, the count raised while the pushed bytes/s keeps rising,
stepped back when it stops, at most `replication-plugin-threads-max`; a reader treats a hole
above the publisher's published mark as in flight, a hole below it as missing. Both current values
are in the index's status. The decided model is "Concurrent uploads at the publisher" below.

### Concurrent uploads at the publisher (decided 04/12)

One checkpoint uploaded at a time leaves the publisher's network push at the speed of one upload's
round trips. The publisher uploads up to N checkpoints at once:

1. **N, self-tuned.** N starts at `replication-plugin-threads` and is moved by the same tuner as the
   reader's load window (`tuner.go`, T2) on the bytes/s uploaded, measured over a window of 2 s at
   least in which the publisher had to wait for a free upload (a window where it never waited
   measures the source, not the upload, and moves nothing); at most `replication-plugin-threads-max`
   (0: 4 x threads). `replication-plugin-threads-max` 1 is the off-switch: one upload at a time and
   no mark, the stream as before. N is in the status (`pushInFlight`).
2. **Numbers are given in order, uploads end in any order.** The capture gives each checkpoint the
   next sequence when it cuts it, as before, and hands it to a free upload. A checkpoint becomes
   visible when its upload ends, so a later one can be visible before an earlier one. The uploads
   are created in sequence order (the transport's wait for room is in its `Create`): a later
   checkpoint never takes the room an earlier one waits for, which the reader, held at the gap,
   would never free. With one upload at a time the checkpoint is written in the capture's own
   goroutine, visible when it is cut, as before (`push.go`, `pusher`).
3. **What is committed is gap-free.** The publisher saves its State (its sequence and GTID) and
   tells its local reader (the published sequence and delay) only up to the highest checkpoint
   with every earlier one uploaded. A State never names a checkpoint whose predecessor may be
   missing.
4. **The published mark.** The publisher writes `published.json` (`wire.PublishedMark`: the highest
   checkpoint with every earlier one uploaded) in the stream's path, at most about once a second
   while it moves, and once when the publisher starts (before its first upload). A reader that
   finds its next checkpoint absent and a later one present:
   - next above the mark: in flight, it waits;
   - next at or below the mark: missing, `checkpoint N missing, needs reseed`, as before;
   - no mark in the path (a publisher before this, or the off-switch): missing, as before.
   A reader that never applied one starts at the first checkpoint waiting only when it is at or
   below the mark (with a mark), so it never starts past a checkpoint still uploading.
5. **A failed upload** stops the publisher as before: the uploads in flight are waited for, those
   below the failed one are committed, and the plugin exits with the upload's error.
6. **Restart.** The publisher takes the highest of its State's sequence and its reader's position
   (its local applied file, the S3 applied marker); the checkpoints present above it are kept only
   while they follow each other: every one after the first gap is deleted (an upload that ended
   after a crash cut its predecessor). The capture then starts again from the State's GTID and
   numbers after the last one kept, so the gap-free run is published again on top of itself
   (the overlap applied twice is the same table, crash case 1).
7. **Every other write into the stream waits for the uploads.** Before a version's start or abort
   element is followed by its path's removal, before `current.json` or a switch mark is written,
   before the live capture moves to a version's path, before stale ranges are marked, before the
   stream is cleared, and before the State records anything but a position (an init's start or end,
   a version, the stream), the publisher waits for every upload in flight and commits them. A
   version's own path (its init parts and its second cursor) has its own uploads and mark, waited
   for before its cursor starts and before its switch is read.

### The load speed of a build (decided 04/12)

Measured on a 16-core test host (04/12): a reload of a 214M-row InnoDB index (14 columns, partitioned)
loaded ~122k rows/s with nothing saturated (the target ~2.5 of 16 cores, the plugin ~1.5 cores),
the in-flight tuner settling at 11-13. Decided:

1. **An init part carries no keys.** Every init part (a version's, an in-place build's) is its
   rows only: no deletes file (it was 100,000 keys beside 100,000 rows, +23% bytes to build,
   compress, write and read). The manifest gives the key columns' places in a row
   (`TableFiles.KeyPositions`); a build that needs a delete pass (an in-place build's first window
   after a start, a part applied again after a failed one) takes the keys from the rows.
2. **A version build is never resumed (Stéphane, 04/12).** A stop of the reader in the middle of a
   build, a crash included, is like a backup that crashes in the middle: the partial version is
   dropped and built again from scratch. At its start, after the switches a stop cut are
   recovered (`recoverSwitches`), the reader drops every version still building and records
   **reload required** for its index with the reason (`Applied.ReloadRequired`, kept in the applied
   file until a new version of that table starts: a tracked state, F7, shown in the index status
   and the GUI). A version built beside the live stream gets the reader's abandon mark in its path
   (`abandoned.json`): its publisher's next write there is refused, the build fails, is aborted and
   built again after `versionRetry` (a publisher restarted with the reader aborts it already). A
   version built in the live stream (a first build, a destination building in the stream) pauses
   its index with the reason until its init is published again (the publisher's own restart
   publishes it again; else repman's Reload). No replayed init part reaches a version, so a
   version's parts are plain inserts: no delete pass, no IGNORE. Within a running process, the parts
   applied again after a failed one delete their keys first (taken from the rows), as before. An
   in-place build (the off-switch) keeps today's behaviour.
   **A switch the reader ran but did not record is adopted, never dropped (09/12).** On a test
   child a ClickHouse index's switch ran (its EXCHANGE on the target, the switched mark in the
   version's path, the publisher moved to that path), but the restarted reader still had the
   version as building: the position read back from the destination (`Committed`, ClickHouse keeps
   the whole applied state) was the old stream's, with a larger sequence (a binary of 07/12 did not
   commit the switch's own position yet), and was taken whole. The reader dropped the version as
   "interrupted", wrote the abandon mark into the path the publisher now wrote the live stream to,
   and every checkpoint after was refused: the link stopped, the version "built again from
   scratch" at each restart. Two changes: a position read back from the destination is taken only
   when it is of the stream the reader reads (`pos.Stream == done.Stream`: a sequence of another
   path is another numbering); and at the start, before the interrupted versions are
   dropped, `adoptRecordedSwitch` compares the publisher's current mark (`current.json`) and the
   version's switched mark with the applied file: a switch the target ran is the truth, the version
   becomes the current one, the reader reads its path from the switch's position (the checkpoints
   after it applied again: row images), the reload-required note of its index is cleared and an
   abandon mark an earlier run wrote there is removed (`SubStreamer.RemoveMark`). Test:
   `TestAdoptRecordedSwitch`.
   **A gap in the live stream is replaced by a version loaded beside (Stéphane, 09/12).** The
   reader never jumps a missing checkpoint (`MissingCheckpointError`), but a version of the index
   built beside replaces the whole stream at its switch, which is what a reload is for. On a gap,
   the checkpoints after it are read for their version elements only (`replaceGapByVersion`: a
   start opens the build as when applied); when every index of the reader has a version building
   beside, the gap is recorded per index (`Applied.Gaps`: the missing checkpoint, the version) and
   no longer an error: the live version waits, the version applies its path, and its switch
   (`moveStream`) moves the reader to the version's path from the version's GTID, the gap marked
   replaced by reload. The status carries it (`Status.StreamGaps`: waiting, then replaced for
   `wire.StreamGapHold`, an hour) and repman raises **WARN0388** on the target server, naming the
   index, the missing checkpoint and "replaced by reload". A table copy, or an index with no version
   announced after the gap, keeps the error: a reload of the index starts one. Test:
   `TestReplaceGapByVersion`.
3. **A part of a build is cut by bytes, at a gigabyte (Stéphane, 04/12).** Rows differ in width
   from one index to another (14 narrow columns, a JSON document), so a part is cut when its rows'
   encoded bytes reach `restore_batch_mb` (the plugin key the seed's restore already had, T2/T19;
   repman's `replication-plugin-restore-batch-gb`, a size in GB like its sibling
   `resource-manager-infra-disk-gb` (T19), 0.01 to 4, an input in GB in the GUI; default 1 GB; the
   plugin's key stays `restore_batch_mb`, given in MB), never by a row count, and with no time gate
   (`restore_batch_timeout_ms` is the stdin restore's; the stream after the init-end keeps
   `batch_timeout_ms`); the last part of an init is smaller. Rows stay a reported count. The seed's
   restore holds its checkpoint in memory: it takes `restore_batch_mb` up to 256 MB only.
   **A gigabyte never sits in the plugin's memory (T18, F3):** the publisher writes each
   destination partition's rows of the part being cut into a spool file of its own as they are
   encoded (`<config>.spool/`, a 64 KB buffer each), maps the files (mmap: the page cache, not the
   heap) and hands them to the upload, which compresses them into the checkpoint (pgzip, 1 MB
   blocks) and removes them once written; the reader extracts an entry of 16 MB or more into a
   spool file, mapped, removed once the checkpoint is applied. The spool is emptied at the plugin's
   start. In flight: the publisher holds its uploads' parts (`replication-plugin-threads-max`), the
   queue holds `max_pending_mb` of compressed checkpoints (`replication-plugin-max-pending-mb`, 0: max(1024,
   threads x 512): two load windows of one gigabyte parts compressed to a quarter; the fixed 1024 held four
   checkpoints, the reader's window three or four parts, 08/12), and a reader's load window is sized by its
   count, `replication-plugin-threads` parts, one writer each (08/12; a 4 GB bound made parts of a
   gigabyte a window of four, three or four LOAD sessions where 16 were in flight). Its bytes are a
   disk-safety bound only (F3, `loadWindowBytes`): half the spool's bound (`spool_max_mb`, default
   64 GB; 32 GB when the TOML has none) and half the free space above the spool's reserve, never under 4 GB; when it limits the
   window, the status says so (`versionNote`). Without a spool (parts in memory) the bound stays 4 GB.
   No windows since 08/12 (`applyInitStream`): one pool of `replication-plugin-threads` writers spans the
   init, each part read, prepared and handed to the pool as soon as the publisher has cut it, a writer
   that ends taking the next job at once (a window written whole before the next was read left the
   writers idle between windows and held only the parts queued when it started: 1, 8, 8, 3 for 16
   threads). At most twice the threads' parts and the window's bytes are held; the position moves to the
   highest part with every earlier one written whole, saved as it moves; the first threads' parts delete
   their keys first (what a previous attempt may have written), the next ones insert only. A column
   store's version that is not partitioned is sliced per thread. On the publisher, each lane's reader
   cuts its own range bounds on its session (one session cut them for every lane, 7 ms each: 320k
   rows/s); the stages `bound cut`, `in-flight wait` and `hand-over` time the readers' waits.
   Within the pool (08/12): each job (a part's
   partition, or slice) takes a writer once its turn has come, never while it waits for it; the threads
   split between the parts with each partition written in turn left 3 to 5 LOAD sessions. The turn (one
   writer per table, in the source's order, for contiguous pages) is kept for the key-ordered engines
   only (`keyOrderedLoad`: InnoDB, RocksDB, Aria, the S3 delta); a column store's version (DuckDB,
   ColumnStore) takes no turn and is sliced, every writer writing at once.
   Writer memory (08/12): the pool runs at most `replication-plugin-init-writer-memory-mb` (0: an eighth of
   prov-db-memory) over the destination's cost per writer (`InitWriterCoster`: a MyRocks LOAD DATA
   writer, measured, CDC_CORE.md "MyRocks version loads") writers at once, the status saying so when
   it bounds them.
   Only the engines that load an init concurrently take a window (`ConcurrentInitLoader`: InnoDB,
   RocksDB); Aria, ColumnStore and S3 keep one writer per table, and the store destinations
   (ClickHouse, Manticore, Elasticsearch) their own writers.
4. **Each stage of a build is timed** in the plugin's status (`stages`: busy milliseconds and count
   per stage, summed over the goroutines): the source read, the row encoding and split, the hand-off
   to an upload, the wait for room in the transport, the compression and write, the reader's read
   and decompression, the preparation, the write of the parts, the load windows, the reader's idle
   wait. repman shows them in the index status. The serial stage they show is the next fix.
5. **The publisher and the reader overlap.** The publisher may hold twice the reader's count in
   flight not applied (`aheadOfReader`: the window being applied and the next one ready), and the
   local queue looks for room every 100 ms; the reader starts its next round at once (50 ms) after a
   round that applied something, `applyEvery` (2 s) only when idle. Before, with N ahead and a 2 s
   pause after each window, the two sides took turns: the publisher cut a window while the reader
   slept, then waited for room while the reader applied it, whatever N (the tuner settled because
   more in flight did not help).
6. **What the first stage timings showed (dev3, 04/12), and fixed:** the source read was 70% of the
   publisher's time and the encoding 30%, one after the other: the ranges are now read by a
   goroutine of their own, at most two ranges ahead of the encoding (`prefetchRanges`; each range read
   whole and closed before it is handed over, so a pause of the publisher still leaves the source an
   idle transaction). A version's uploads were committed, and their published mark written, only at
   the next part's hand-off: with parts of a gigabyte the reader stayed one part behind the uploads
   and never filled a load window; the uploads are now committed every quarter second
   (`collectEvery`, the version's and the live init's). The reader's preparation of a part read
   every row of it for its latest partition value (27 s per gigabyte): a part the publisher split
   names its partition, read from the name (`startOf`).
7. **The init-end runs at once what it can (04/12).** The assembly of a version (`assembleVersion`)
   looked at, checked and exchanged its partitions' load tables one after the other: about a minute
   for 60 day partitions on dev3. What does not touch the version's table (a load table's rows, its
   engine, the range check of its rows) now runs on `replication-plugin-threads` sessions at once,
   the exchanges stay one after the other (each takes the version table's exclusive metadata lock:
   run at once they only queue on it), then the load tables are dropped at once. The status times
   the assembly, its exchanges and the ANALYZE (`init-end assembly`, `exchanges`, `analyze`).
9. **The source is read by several sessions (Stéphane, 04/12).** One REPEATABLE READ session read
   ~160k rows/s with one source core on the large host, the build's last serial stage. The init
   now opens `replication-plugin-threads` reading sessions (at most 16) on one point of the binary
   log: on a session of its own, `BACKUP STAGE START` and `BACKUP STAGE BLOCK_COMMIT` (commits wait,
   for milliseconds), each reader's REPEATABLE READ snapshot opened, the GTID read once, `BACKUP
   STAGE END` (`openReaders`, `dbhelper.BackupStage`). Every session is opened before the commit
   block, the source pool raised for them, and every statement under the block runs with a deadline
   (`lockStepMax`, 5 s), the END sent in any case: a reader session that waited for the pool (4
   sessions) under the block held the dev3 parent's commits for three minutes (04/12). One more
   session gives the ranges' bounds: a key of one integer column is cut by arithmetic from its MIN
   and MAX and the table's estimated rows (`dbhelper.IntegerKeySpan`, each range at most 4 x
   range-step keys), never walked; another key by the probe of the key range-step rows on
   (`SelectRangeUpperKey`, which walks each range's keys once more); each reader takes the next range, reads it
   whole on its snapshot and hands its rows to the one part builder, at most one range per reader
   read ahead (T18). One GTID for the version. A source that refuses the lock step (the BACKUP
   privilege, RELOAD before 10.5; a MySQL source, which has no commit block of the kind) is read by
   one session, the reason in the status (`sourceReadNote`, the index status's Source readers). A
   query with no keyed driving table is read in one statement, as before. PostgreSQL: one exported
   snapshot shared by the readers (`dbhelper.ExportSnapshot`, `StartSnapshotAt`: `pg_export_snapshot`,
   `SET TRANSACTION SNAPSHOT`), for its capture's own initial load (T23).
10. **Each side is measured alone (Stéphane, 04/12)** against a stub of the other, on dev3:
    `BenchmarkInitPublisher` (the index's init read from a real source, cut into parts, each part
    dropped at once or saved into a local queue) and `BenchmarkInitReceiver` (the saved parts
    replayed into an empty version of a real target as fast as it takes them), in
    `plugins/replication/cdc/bench_test.go`: the server and the index from the environment
    (`CDC_BENCH_*`, the command in the file's comment), skipped when it is not set, a CPU profile
    with `-cpuprofile`. On dev3 (24M rows, 16 columns, 1 GB parts): the publisher 441k rows/s with 8
    readers, its profile led by the allocations of every value scanned and the encoding on one
    goroutine; the receiver 247k rows/s, four LOAD DATA at a time at most.
11. **The readers encode their own ranges.** With several readers, each scans its range into raw
    values (`sql.RawBytes`, no value boxed nor copied) and encodes each row at once into the range's
    TSV per destination partition (`EncodeTSVBytes`, the document id from the raw key); the part
    builder only appends a range's bytes to its partitions' spool files (`eachEncoded`). A range in
    flight is its encoded bytes (~17 MB for 100k rows), no longer 100k rows of boxed values (2.8 GB
    held with 8 readers). Publisher alone: 560k rows/s (was 441k), the compression its first cost.
12. **The receiver writes with every session it is given.** The target's pool held 4 sessions (as
    every pool of the plugin): whatever the threads, four LOAD DATA at most. It now holds the
    writers of a window (`replication-plugin-threads`, or the parts in flight when more) and the
    apply's own sessions (`targetPoolSize`). The parts of a window are read and decompressed at
    once (they were read one after the other, 20 s per window of four gigabyte parts), and a
    partition's rows of a large part are loaded in slices of 64 MB at least, at once, into the
    partition's load table (`sliceGroups`): on dev3 five to six LOAD DATA at once, the child at its
    4-core quota the whole load (no session waiting: each loads its own key range). A load table
    per part, merged at the init-end, was not needed: with the slices in one table the target is
    saturated on CPU, not on its B-tree; the merge would copy every row twice.
    The next window's parts are read and decompressed while the current window writes
    (`readAhead`, at most a window's count and loadWindowBytesMax of them), and each part of a
    window is written as soon as it is prepared, the next one prepared meanwhile: the target no
    longer idles between windows (20 s per window of four gigabyte parts end to end, dev3).
13. **One source session reads one streamed SELECT (Stéphane, 04/12).** When the init reads its
    source with one session (the source refused the lock step: its BACKUP privilege; or
    `replication-plugin-threads` 1), the ranges only cost: each range's bound probed, a statement
    per range, a pause between them. The init is then ONE SELECT (the table's columns, or the
    index's query), no range and no probe, its rows scanned raw and encoded into the part's spool
    files (`eachStreamed`, `streamread.go`): the scan copies the rows into batches of 4 MB that a
    goroutine of its own encodes, at most two between them (T18). A part cut is queued on disk for an upload
    goroutine of its own (`partQueue`, its files closed while queued), so the read never waits for
    room in the transport: a half-read result set is never paused (`net_write_timeout` never
    met), the source only streams. The queue is bounded by the spool: `spool_max_mb` (repman's
    `replication-plugin-spool-max-gb`, default 64 GB, GUI: Spool Max) and a reserve of the spool's
    filesystem (10% of it, at least 2 GB: F3). Past either the build fails with the reason (its
    version aborted, the reason in the index status's version note), the queued parts removed, and
    it is built again after `versionRetry`. 0 is the off-switch: one session reads by ranges, as
    before. Ranges stay to split the work between parallel readers.
    Measured on dev3 (04/12, sales_idx: 24M rows, 16 columns, one source session): the publisher
    alone (`BenchmarkInitPublisher`, `CDC_BENCH_SPOOL_MB`), by ranges 2,387 range statements, 2 min
    05 s, 192,665 rows/s; streamed one statement, 1 min 37 s, 247,947 rows/s (+29%; its read and
    encoding on one goroutine, 82.5 s); then the scan and the encoding on two goroutines (the scan
    copies the rows into 4 MB batches, at most two between them): 1 min 07 s, 356,338 rows/s, the
    scan 52.7 s. End to end with `replication-plugin-threads` 1 the build is
    bound by its one writer (3 min 48 s by ranges, 4 min 09 s streamed: the write of the parts 132 s
    and 150 s). The streamed build's index against its query on the source, a full line diff:
    24,000,000 lines, 0 apart. The filesystem reserve is real: the bench's first run spooled under
    the container's `/tmp`, 1.4 GB free of 196 GB, and failed at once with the reason.
8. **The document id check runs after the switch (04/12).** The count of rows and distinct
   document ids of the loaded table (a collision: WARN0376, the rows kept) held the switch 45 s for
   24M rows. It now runs once the table serves (its version switched in), in the background, one
   table at a time on a session of its own (`docIDChecksInBackground`, `doc id check` in the
   status); no schema change. A key of one integer column is its own document id and cannot
   collide; a composite key's id is 64 bits of an MD5 and can, rarely.
14. **A version's InnoDB tables are loaded in primary-key order (04/12).** A cold scan of a
    partition loaded the way 12 describes read every page alone, no InnoDB read-ahead: 16.2 s for a
    7.4M-row partition of 1.6 GB on a large test host, 2.85 s once rebuilt (`ALTER TABLE ...
    REBUILD PARTITION`). Three causes, each fixed at the load, so no page is written twice:
    - **The join's order.** An index's query returned its rows in its plan's order (sales_idx,
      driven from its customers, in customer order): even one reader and one writer
      (`replication-plugin-threads` 1) gave no read-ahead. Each range is now read `ORDER BY` the
      driving key (`dbhelper.RangeQuery`: a sort of one range, nothing when the plan reads the
      key's order); the destination's key leads with it.
    - **The readers' finishing order.** The ranges are numbered as cut and handed to the part
      builder in that order (`eachEncoded`): a range read ahead of a slow one waits for it, at most
      2 ranges per reader between their cut and their hand-over (T18).
    - **Several writers in one table.** The slices of 12 loaded one partition's rows of a part at
      once, and the parts of a window wrote the same partitions at once. Now a load table has one
      writer at a time, in the order of the parts (`orderTurns`: a part's writer of a table waits
      for the previous part's, its write deadline counted from its turn); the load's parallelism is
      the partitions' (60 day partitions per part on the test index; a partition key that follows
      the source key, a warehouse range, gives fewer partitions per window: the window's parts of
      one partition then write one after the other).
    Measured on a 4-core test child (MariaDB 11.8.9, the 24M-row index in 60 day partitions of
    400k rows, 3,047 data pages each, 8 threads, version reloads, the buffer pool evicted before a
    single-thread scan of 5 partitions): as before 2 min 16 s and 0.78 s per partition, no
    read-ahead; loaded in order 2 min 16 s and 0.43 s, ~2,800 pages read ahead; rebuilt by
    `ALTER TABLE ... FORCE` (below) 2 min 39 s and 0.30 s.
    `replication-plugin-load-pk-order` (default on; `no_pk_order` in the plugin's TOML) is the
    off-switch of the writers' order (the slices at once again); the ordered reads stay (a range's
    sort, a bounded wait).
    **The rebuild, opt-in.** `replication-plugin-load-pk-rebuild` (default off; `pk_rebuild`) also
    rebuilds each InnoDB load table in primary-key order before its range check and its exchange
    (`ALTER TABLE ... FORCE`, `dbhelper.RebuildTableInKeyOrder`, on the assembly's
    `replication-plugin-threads` sessions, no deadline: an ALTER cut by one keeps running on the
    server), and a version not partitioned at its init-end; `pk order rebuild` in the stages. It
    is a second write of the whole version: on the large test host 16 rebuilds of 1.6 GB tables at
    once ran over 10 minutes (the disks writing ~280 MB/s), past the per-job deadline it then had,
    and failed the version. Per engine, read on the server (F5): **InnoDB** rebuilt; **RocksDB**
    not (an LSM tree, sorted by key whatever the load order); **Aria, MyISAM, S3** not (a heap file
    scanned in file order); **ColumnStore, DuckDB** not (columnar); **PostgreSQL** not (`CLUSTER`
    locks the table for no scan gain: the helper does nothing there, T23).

15. **The init is read in lanes, one per destination partition (Stéphane's design, 07/12).** Since
    14, the ranges are read in key order and a part is cut at a gigabyte: on a destination
    partitioned by the driving key's leading column (sales_ap_b4 on the large test host: 29 RANGE
    partitions of 25 warehouses, 7.4M rows each), every part held one partition, the parts of a
    window wrote the same partition, and the build wrote with one or two sessions. Now, with several
    source readers, the driving key's leading column (an integer: `dbhelper.IntegerKeySpan`, its
    index) is cut into lanes (`selectSource.lanes`, `cutLanes`): one lane per destination partition
    when the destination partitions by that column (`leadPartitioned`: the index's partition
    column comes from the driving table's first key column, or the copied table's), else as many
    equal spans as readers, each at least one range wide. Up to one lane per reader is open at
    once; the ranges are cut from the open lanes in turn (round-robin), a lane done opens the next
    one. Each range carries its lane's bounds (`dbhelper.KeyLead`: `RangeQueryWithin`,
    `SelectRangeUpperKeyWithin`, the leading column `BETWEEN` the lane's ends), and the chunks of a
    lane reach the part builder in their lane's order (`eachEncoded`, at most 2 ranges per reader
    in flight, T18, as before). A part then holds the rows of up to N partitions, each in key order,
    one file each: the reader writes them at once, one writer per partition. A key that does not
    lead with an integer, one reader, or a single lane: one lane, as before. The off-switch is
    `replication-plugin-init-lanes` (default on; `no_lanes` in the plugin's TOML; GUI: Analytic
    child settings, Read The Init In Lanes); the index status shows the lanes of the last init
    (`sourceLanes`, with the source readers). Equal spans on a destination partitioned by another
    column (a day) leave a partition's rows to two lanes at most at a span's edge.
16. **A version's rows are inserted, never replaced, and a fresh partition is packed by one
    INSERT (07/12).** A version is built from scratch (2): its init parts carry `Fresh`
    (`TableFiles.Fresh`, no delete pass) and their partition (`TableFiles.Partition`), and a
    destination that wrote them with REPLACE inserts them (the S3 destination's delta:
    `dbhelper.InsertRowsWithSeq`; the MariaDB destination already loads with LOAD DATA). The pack of
    a packed-Aria version (`PackVersion`) ran, per partition and one partition at a time
    (`replication-plugin-rebuild-threads` 1): a REPLACE ... SELECT of the delta into an InnoDB
    table, the order column dropped, then an `ALTER TABLE ... ENGINE=Aria` copy, under the engine DDL
    lock (measured on the large test host: 2 sessions, 21,000 rows/s, 106.8M rows in 85 min). A
    partition whose table is empty and that no change entry reaches (`IndexPartitionFresh`) is now
    rebuilt as an empty Aria table (`CREATE ... LIKE`, `REMOVE PARTITIONING`, `DROP COLUMN`, the
    engine changed: no row to copy) filled by ONE `INSERT ... SELECT` of the rows to put
    (`RebuildIndexPartitionStatements` fresh: a key is unique in the delta, no REPLACE); an S3
    partition is filled in Aria (S3's own format) and moved to S3 once filled. A version's
    partitions are packed (packed Aria) or published (S3, now before its switch too: they were
    published by the archive rounds after it, one at a time, 98 min for 29 partitions on the large
    test host) on `replication-plugin-threads` sessions at once (`versionPackThreads`; the live
    index's archive rounds keep `replication-plugin-rebuild-threads`). The engine conversions of a
    rebuild's own next table (to Aria, to S3: `ownDDL`) run outside the engine DDL lock, nobody
    reading that table before its repoint; its copy out of a packed table and the repoints stay one
    at a time. A version's rows reach an index-mode delta with one LOAD DATA LOCAL, the order column
    set (`LoadDataLocalWithSeq`, `cdc.LoadRowsLocalWith`): multi-row INSERTs held the large test
    host's target at ~75k rows/s on 9 cores. Packed Aria tables
    take `PAGE_CHECKSUM=0` (written once, packed, rebuilt from the delta after a crash, never
    repaired); they stay `TRANSACTIONAL=0` (concurrent insert has nothing to do with it).
18. **The pack of a version on the large test host (07/12).** Measured on the 214M-row
    sales_s3_b4 (16 cores, 16 GB, 29 partitions): the source read took 4 min (lanes, 16 readers);
    the load into the delta ~110-130k rows/s; the publish of 16 partitions at once ran at 97k rows/s
    with the 4 GB Aria page cache wholly dirty on its single segment, then OOM-killed the server:
    each fill of an empty Aria table rebuilds its keys with a sort buffer of its own
    (`aria_sort_buffer_size`, 256 MB by default), 16 of them on top of 14 GB of caches. Four
    publishers on 16 segments read their delta partitions one page per I/O (written by several parts
    at once: no read-ahead), 74k rows/s. Fixed: one writer per partition of the delta too
    (`orderTurns` on a destination keeping its version's objects), the delta's lookup indexes left
    out during a version's load and added back after its pack (`SecondaryIndexes`, the plugin's
    `restoreIndexes`), `replication-plugin-pack-threads` (0: `replication-plugin-threads`; GUI
    Pack Threads), `aria_pagecache_segments` in the memory model (`GetConfigAriaCacheSegments`, one
    per core, at least 128 MB each: its collector line waits until every supported release has the
    getter), and WARN0322 counts the pack writers' sort buffers and the S3 page cache. A build
    profile of an analytic child: InnoDB 8 GB + Aria 4 GB, `aria_pagecache_segments` 16,
    `aria_sort_buffer_size` 64 MB in 16 GB.
17. **Packed Aria: a version's parts go straight into their partitions' tables (07/12).** With
    `archive-load-direct` (the S3 plugin's setting, default on), a fresh part of a packed-Aria
    version is loaded with one LOAD DATA LOCAL into the table its front reads the partition from
    (`<base>_<p>`, made empty in Aria at the `-schema` element), no delta, no copy
    (`loadFresh`); the rule of the MariaDB destination applies (`cdc.LoadRowsLocal`: a target that
    refuses LOAD DATA LOCAL gets the delta's INSERTs from then on). At the init-end the partitions
    with rows in the delta (a part applied again after a failed one) are rebuilt as before (the
    loaded table and the delta merged by the rebuild), then every closed partition whose table holds
    rows and is not packed is sealed in place, one round (`packLoaded`: `aria_pack` by the database
    jobs, no repoint: the front reads it already). The open partition stays a plain Aria table,
    rebuilt by the archive rounds once it closes, with its delta.
    **What Aria allows, measured on the dev child (MariaDB 11.8.9, a 4-core quota, 1 GB Aria page
    cache, 2M rows per writer, binary log off):** several writers never write one Aria table at
    once, whatever the row format (PAGE, DYNAMIC, FIXED) and `concurrent_insert` (AUTO or ALWAYS):
    every other writer waits on the table lock ("Waiting for table level lock"), the total stays
    ~400-480k rows/s; concurrent insert lets readers run during one writer (1 writer and 3 readers:
    the writer at 423k rows/s on DYNAMIC, the readers never waiting). Writers on tables of their own
    do not wait on each other, but do not add up either: 4 writers 396k (PAGE), 454k (DYNAMIC),
    519k (FIXED) rows/s in total, 8 writers 157-203k. One LOAD DATA LOCAL per table: 97k rows/s for
    one, 77k in total for 16 at once (no lock wait, "Reading file"). FIXED stores a VARCHAR at its
    full width (3.0 GB for 8M rows against 632 MB DYNAMIC), for the same packed size (195 MB + 96 MB
    against 187 MB + 112 MB) and the same cold scan of the packed table (2.87 s against 2.77 s).
    Hence one writer per partition, the partitions at once, and no more than a few.
    **Measured on the dev child (sales_idx and sales_ap: the 24M-row index of 16 columns, 60 day
    partitions, 8 threads; sales_apw: the same query partitioned by its driving key, 25 partitions
    of 1M ids, the large test host's shape), from the reload to the switch:**

    | build | before (04480d122) | after |
    |---|---|---|
    | sales_ap, packed Aria, 8 equal lanes | 9 min 24 s: parts 3 min 40 s (REPLACE into the delta), pack 3 min 06 s on one session (REPLACE ... SELECT into InnoDB, ALTER to Aria, one partition after the other), aria_pack and switch 2 min 38 s | 5 min 46 s: parts 2 min 40 s (8 LOAD DATA at once, each into its partition's Aria table), no rebuild, aria_pack and switch 2 min 10 s; 24,000,000 rows, count and sums equal to the query on the source |
    | sales_idx, InnoDB, 8 equal lanes | 2 min 16 s, up to 8 LOAD DATA at once; cold scan 0.45 s per partition, 12,680 pages read ahead | 2 min 23 s, up to 8 LOAD DATA at once; cold scan 0.49 s per partition, 11,649 pages read ahead (unchanged) |
    | sales_apw, packed Aria, partitioned by its key: 25 lanes | lanes off: 5 min 55 s | lanes on: 5 min 04 s, 8 partitions written at once in turn |

    On the dev child a part of a gigabyte spans 4 partitions of 1M rows, so a window wrote several
    partitions even without lanes; on the large test host a partition (7.4M rows) outlasts several
    parts, which is where the lanes take the build from one or two writers to N. The cold scan
    evicted the buffer pool first (`innodb_buffer_pool_size` shrunk to 256 MB and back), then read 5
    partitions on one session.

### Several streams into one destination table (decided 04/12)

Two or more indexes (two sources, or two queries) may fill one destination table. Approved model
(decided 7 above), made concrete:

1. **The source column.** A table filled by several indexes carries one more column, `cdc_source`
   (`SMALLINT UNSIGNED NOT NULL`), first in its primary key: the index's **slice id**, a number given
   to the index once and kept in its definition (`replication-plugin-index` key `slice`, 1..65535,
   unique among the indexes of that table; the index put refuses a duplicate or a missing one when a
   second index names the table). The reader writes it on every row and key of its stream; the
   source never sees it. A table filled by one index has no such column, as today.
2. **The first RANGE level.** The table is partitioned `RANGE COLUMNS(cdc_source, <partition-column>)`
   (one level: MariaDB subpartitions only by HASH/KEY), each partition `(slice, bound)`; an index not
   partitioned by period has one partition per slice, `(slice, MAXVALUE)`. Partition names carry the
   slice: `s<slice>_<period partition>`.
3. **Per-stream slices with their own versions.** Each index keeps its own process, stream, position
   and versions, as now: a version of index A is A's slice only (its partition tables
   `<t>_s<slice>_<p>_<uuid>`), built, caught up and dropped by A's reader alone. Another index's
   reload never touches A's slice.
4. **The front combines the current version of each stream:** a Spider front `<t>` whose partitions
   read, for each slice, that slice's current version tables (native fronts by EXCHANGE cannot swap
   one slice by one RENAME: the multi-stream table always takes the Spider front, decided 10's kind).
   The front's own definition is where each slice's current tables are read from (as
   `FrontPartitionTables` does for the S3 rebuild): no shared state file between the two processes.
5. **A stream's switch repoints only its slice, by one RENAME.** Under the target's named lock
   `GET_LOCK('cdc_front:<schema>.<t>')` (two readers never rebuild the front at once), the switching
   reader reads the front's definition, builds the next front `<t>_<uuid>` with its slice's
   partitions reading its new version and every other slice's partitions as they are, and swaps it
   in by one `RENAME TABLE <t> TO <t>_o, <t>_<uuid> TO <t>`, then drops `<t>_o` (a Spider front holds
   no data). The old version's tables are dropped as now (after the next checkpoint).
6. **An index removed** from a shared table: its slice is taken out of the front the same way (one
   RENAME), then its tables dropped.
7. **The refusal goes.** `PutReplicationPluginIndex` no longer refuses a second index into a table; it
   refuses one without a slice id, or with a slice another index of that table holds, or whose
   destination is not partitionable by `RANGE COLUMNS` (a PostgreSQL target: its own front later,
   T23), each with the reason.
**How it is built (04/12, the Spider front confirmed over a UNION ALL view: MariaDB materializes a
UNION ALL view into a temporary table before a GROUP BY, unusable on a 214M-row index):**

- **repman names each slice's table.** An index with a slice is given to its plugin as the table
  `<t>_s<slice>` (`replPluginIndexOf`), and its query as `SELECT <slice> AS cdc_source, ...`: every
  engine, every version, every init and delta of that index carries the column with no plugin change,
  and its versions and switches are those of a single-stream index on `<t>_s<slice>`. Table-mode
  indexes (copies, no query) take no slice until their copy carries the column.
- **The shared front `<t>`** is a Spider front partitioned `RANGE COLUMNS(cdc_source)` (row and
  InnoDB-like engines) whose partition of each slice reads `<t>_s<slice>` by name: a slice's version
  switch (its RENAME of `<t>_s<slice>`) needs no change of the front. It is made, and made again when
  a slice is added or removed, by repman on the child's master (`dbhelper`, under
  `GET_LOCK('cdc_front:<schema>.<t>')`, one RENAME), `spider_direct_aggregate=0`, its Spider server
  the one the CDC fronts use; information_schema never asks it its statistics
  (`schema_spider_safe.go`).
- **S3 slices without Spider over Spider (built 04/12):** an S3 slice's table `<t>_s<slice>` is its
  plugin's Spider front over its per-partition S3 tables. The shared front reads those S3 tables
  directly: it is partitioned `RANGE COLUMNS(cdc_source, <period column>)`, a partition
  `s<slice>_<p>` per slice and period reading the S3 table the slice's own front reads for `<p>` now,
  then `s<slice>_cdcmax` `(slice, MAXVALUE)` reading the slice's empty table when its last period is
  bounded (else the next slice's first partition would be where its later rows go); a row-engine
  slice of the same table is one partition `(slice, MAXVALUE)` reading its table by name
  (`dbhelper.FrontSliceOf`, `SharedFrontStatements`). A front on an expression (`RANGE
  (UNIX_TIMESTAMP())`, a TIMESTAMP column) cannot go into `RANGE COLUMNS`: that slice is read whole,
  through its own front. The partitions are mapped to the connection keys by position (partition n
  to key n mod keys, `AssignFrontServers`), the same rule for repman and the plugin.
  **The S3 plugin repoints its slice** (`repl-mariadb-s3-cdc`, `repointShared`): every time it makes
  its own front again (a rebuild's `Repoint`, partitions added, a `-schema` element), when its
  version is switched in (`Switched`), and before it drops the S3 tables of purged partitions
  (`PartitionsDropped`), it calls `dbhelper.RepointSharedFrontSlice`: under
  `GET_LOCK('cdc_front:<schema>.<t>')` (waiting up to 60 s: repman holds it for a few metadata
  statements), it reads the shared front's definition, replaces its slice's partitions by what its
  own front reads now, keeps every other slice's as written, and swaps the next front in by one
  RENAME; the rebuild drops the replaced S3 table only after. The plugin learns that its table is a
  slice from its index (`wire.Index.SharedTable`, `Slice`; `cdc.SharedFrontOf`). The front is made
  from the columns of a slice's definition (`TableBodyOfDefinition`), never `CREATE TABLE ... LIKE`
  a table that may be Spider: changing the partitioning of a Spider table copies every row it reads.
  repman's pass every 15 s compares the same layout (`EqualFrontSlices`) and repairs a front a
  plugin could not repoint.
- **PostgreSQL target (built 04/12): a view, not partitions.** The shared front is `CREATE VIEW <t>
  AS SELECT * FROM <t>_s1 UNION ALL SELECT * FROM <t>_s2 ...`, dropped and made again in one
  transaction when a slice is added or removed, its comment naming the tables it reads (what repman
  compares: `dbhelper.SyncSharedFrontViewPostgres`). Why a view: PostgreSQL flattens a UNION ALL
  view into an Append of its tables (no materialization, unlike MariaDB), gives each branch the
  query's conditions, scans them in parallel (Parallel Append) and prunes each slice's own range
  partitions in its branch. A declarative parent with the slices attached (`ATTACH PARTITION`) would
  need its key to hold `cdc_source` and each slice table's unique index to match it (an index built
  on each slice), and takes a lock on a slice table its plugin is writing at each attach; a view is
  metadata only, the slices' tables untouched. A table `<t>` that is not a view is never dropped
  (WARN0379 says so).

8. **Tests:** unit tests of the put's refusals, the front statements (one slice repointed, the others
   kept from the definition), the named lock; on dev3 two sources (dev3 and a second parent cluster)
   into one table, a reload of one while the other streams, each checked by a full line diff of the
   table's slice against its query on its source.

### Several streams: what is built (04/12)

- **The index key `slice`** (`config.ReplicationPluginIndex.Slice`, TOML `slice`, JSON `slice`; the
  GUI's index form, its Slice field): 1 to 65535. `PutReplicationPluginIndex` takes a second index
  into a table when both have a slice, refuses one without, one whose slice another index of that
  table holds, a table copy with a slice, a query that does not start with a plain SELECT (no
  DISTINCT or other modifier: the slice's column goes first in its select list), each with the
  reason; the cluster takes a slice through the MariaDB destination, the S3 destination (the S3
  plugin repoints its slice's partitions of the shared front) or a PostgreSQL target (a view), and
  refuses any other destination with the reason.
- **repman names each slice's table** (`replPluginIndexOf`): the plugin gets `<t>_s<slice>` and the
  query `SELECT <slice> AS cdc_source, ...` (`config.SliceQuery`). No plugin change: every version,
  init, delta and switch of the slice is a single-stream index's on its own table.
- **The shared front** (`cluster_replplugin_front.go`, `syncSharedFronts`, every 15 s on the active
  replication-manager, on the child's master): for each table several sliced indexes fill, the
  slices whose table exists (made by its first build) are compared with the slices the front's
  definition reads (`SHOW CREATE TABLE`, `dbhelper.SharedFrontSlices`, never information_schema's
  statistics); different, the front is made again under `GET_LOCK('cdc_front:<schema>.<t>')`
  (`dbhelper.SharedFrontStatements`): `CREATE TABLE <t>_fnew LIKE` a slice's table, its partitioning
  removed, its primary key `(cdc_source, <the slice table's key>)`, moved to Spider partitioned
  `RANGE COLUMNS(cdc_source)` with a partition `s<slice>` per slice reading `<t>_s<slice>`, swapped in
  by one `RENAME TABLE <t> TO <t>_fold, <t>_fnew TO <t>`, `<t>_fold` dropped (no rows). Each slice's
  partition reads through a connection key of its own (`dbhelper.EnsureSpiderLinkKeys`: an account
  and a Spider server per key, `<link>_k<n>`, their passwords drawn on the target and never logged),
  at most the cluster's DBU per node keys, the slices mapped round robin; `spider_direct_aggregate`
  is set to 0. A `<t>` that exists and is not a Spider table (an index filled it alone before the
  slices) is never dropped: WARN0379 says so, as any failure of the front, with its reason.
- **Tests:** unit tests of the put's refusals and the slice query (`config`), the front statements,
  the definition read back, the primary key parse, the names (`dbhelper`), the groups and the keys
  (`cluster`). On dev3 (04/12, under a write load): two indexes of one query split by customer,
  slices 1 and 2, into one table; the shared front made by repman (two connection keys); a full line
  diff of the front against the slices' query on the source: 2,807,087 lines, 0 apart; a reload of
  slice 1 while slice 2 kept applying (the front readable throughout, slice 2's rows moving); a
  kill -9 of slice 1's plugin during its build (the version aborted, built again, switched); then a
  full diff: 2,845,924 lines, 0 apart, no version table left. S3 slices and a PostgreSQL target's
  view: "S3 slices without Spider over Spider" and "PostgreSQL target" above.

### Versions: what is built (04/12)

- **Reader** (`plugins/replication/cdc/version.go`): `startVersion` (a version of an in-stream build),
  `applyVersionElement` (a version built beside the live stream), `partLoadTables` (a table per
  partition, in the index's `shadow-reload-engine`), `assembleVersion` (each partition's table moved
  to the target engine, its rows checked inside its range, `EXCHANGE ... WITHOUT VALIDATION`; a part
  applied again after its partition was attached is copied into it, never exchanged),
  `applyVersions` (a turn of at most 10 s per version, the live apply held at most 30 s once the
  version reached the end of its path, the switch when its GTID covers the live one),
  `switchVersions` (one RENAME per schema), `moveStream` (the reader moves to the version's path),
  `recoverSwitches` (a stop between the RENAME and the position), `dropOldVersions`,
  `spaceForVersion` (WARN0378). The applied file holds `versions` per destination table and
  `stream`, the path it reads.
- **Publisher** (`versionbuild.go`): `versionBuildsBeside`, `runVersionBuild` (one UUID for every
  table of the build, the inits into the version's path, then `runVersionCursor`, a second canal
  from the first snapshot's GTID, replica id + 100000), `moveTo` (the live capture repointed to the
  version's path from the second cursor's last checkpoint, `current.json` rewritten, the old path
  deleted), `abortStaleVersions` (a stop: aborted, or recorded when its switch mark is there: the
  capture moves to the version's path and its `liveIndexes` become the configured definitions, as
  `moveTo` does; before 08/12 that path left them at the definitions before the re-put, the old SQL
  computed beside the new one and listed as the live one after every later start). Both switch
  paths record it through `versionSwitchedIn`: the version's init the live one, the previous
  definition's init forgotten, the index out of `rebuilding` (the running path left it there, the
  index marked superseded after its switch; `keepRebuilding` clears such an entry at the start),
  `takeRebuildRequest` (repman's "Reload index" keeps the position: `<toml>.rebuild`),
  `liveIndexesReplaced` (a changed definition computed in both until the switch). The State holds
  `stream`, `versions` and `liveIndexes`.
- **Split and unpack at the publisher**: `newInitSplit` (an init part per destination partition,
  `TableFiles.Partition`), `unpackAtCut` and `splitUnpacked` (an index-mode delta's rows and
  SourceKeys, tagged `TableFiles.Index`); the reader filters by index (`versionTables`) and needs no
  source.
- **In flight** (`tuner.go`): the load window's size, raised while the applied rows/s rise, at most
  `replication-plugin-threads-max`; told to the publisher by `inflight.json` in the stream's path
  (`overInFlight` holds its `Create`); the publisher's concurrent uploads (`push.go`, the same tuner).
- **repman**: subscriber objects under the version a reader reads, the publisher listing the readers
  of `current.json`'s version; WARN0378; the index status's `versions`, `versionNote`,
  `versionWaiting`, `inFlight`; `replication-plugin-s3-compression`, `replication-plugin-threads-max`,
  the index key `shadow-reload-engine` (GUI: Reload engine).
- **Built since**: versions of a staged destination (`dropStagedOf`), of the S3 plugin
  (VersionKeeper), of DuckDB (the plugin is a plain destination) and ColumnStore
  (`replication-plugin-columnstore-versions`, on by default since 08/12: CDC_CORE.md, "DuckDB and
  ColumnStore versions"). **Not built yet**: PostgreSQL (in place; the `dbhelper` functions answer
  for it); the
  Spider front's connection keys of a single-stream front; the S3 end-to-end run (it needs a Cloud18 login or a provider with keys).
- **Tested on dev3** (a 2.1M-row index-mode index partitioned by day, under a write load, every
  check a full line diff of the index against its query on the source): the first build, a reload,
  a changed definition (the live version updated during the build), two versions in flight, a
  kill -9 during the init and right after the switch, the publisher's split and unpack, a version
  loaded in Aria and moved to InnoDB; the child's binlog unchanged by every build.

### The progress of a build, in the API and the GUI (07/12)

A version being built is reported by its reader in the status line (`wire.Status.Builds`, one
`BuildProgress` per building version, `buildprogress.go`): its phase (`loading`, `finishing` at its
init's end, `catching-up` once loaded, `waiting` for room), the rows of its init loaded (the
reader's count, shared by the version's applier), its checkpoints applied and waiting (the version's
path listed once per version turn, never by the status), and at its end the destination's jobs per
partition done and given (`packVersion` counts each partition packed or published: S3, packed Aria).
replication-manager joins it with the source read (`InitProgress`) into the index status' `build`
(`IndexBuild`, `indexBuildOf`): the phase (`reading` while the source read is not done), its
percent (rows loaded against the rows read once the read is done; before, against the source read's
estimate, which a version built beside the live stream also takes from the driving table's statistics
on the source (a parent's plain table), else the rows of the version it replaces (`IndexVersion.Rows`,
kept at each version's init end), never 0 when one is known; before its first checkpoint applied, 0
rows loaded is known; then
partitions done against given; 100 catching up), the rows per second since the start and an ETA at
that pace (at the partitions' pace since the end began while finishing). The GUI's index view shows
it as a line of its own, a progress bar with the phase, the percent and the ETA; the live index's
lines are unchanged.

### Generated parallel views of an index (decided 04/12)

Validated by hand on a 214M-row partitioned index (04/12): one GROUP BY per partition sent through
spider_bg_direct_sql on distinct connection keys into a temporary table, merged, returned as JSON
and turned back into rows by JSON_TABLE, gives the native result exactly and about 10 times faster
than the same GROUP BY on the native InnoDB table (one thread). repman generates these objects for an
index, on the child's master:

1. **Where the definitions come from: the index's own option `views`** (`replication-plugin-index`
   key `views`, a list), each a named aggregate query over the index's destination table:
   `name` (letters, digits, `_`: the objects `v_<name>`, `f_<name>`, `p_<name>`), `group` (the
   group items, each a column or an `expression AS alias`), `measures` (each `COUNT(*)`,
   `COUNT(expr)`, `SUM(expr)`, `MIN(expr)`, `MAX(expr)` or `AVG(expr)` `AS alias`), `where` (an
   optional condition). No default list: a group or a measure names the index's columns, which
   only the operator knows (the bench's six cubes are its schema's); an empty list is the off-switch
   (T14). Refused at the put, with the reason: `COUNT(DISTINCT)` and any other aggregate (not
   mergeable from per-partition partials), a name twice, an alias twice, a table-mode index. GUI:
   the index form's Parallel Views (JSON); API: the index put (its grant), Swagger with the index's
   model.
2. **The connection keys:** the target's DBU keys (`frontKeys`), each a Spider server of its own
   account (`dbhelper.EnsureSpiderLinkKeys`, as the shared front: an account per key is a distinct
   connection key, Spider never shares their connections; their passwords drawn on the target, never
   in a statement we log nor returned, F10).
3. **The jobs:** one per partition of the index's table (a native partitioned table:
   `FROM <t> PARTITION (<p>)`; an S3 index: the S3 table its front's partition reads now; not
   partitioned: one job), `SELECT <n>, ROW_NUMBER() OVER (), <group expressions>, <partials> FROM
   ... [WHERE ...] GROUP BY <group expressions>`, job n through key n mod keys, in
   `replication_manager_schema.cdc_view_jobs` (schema, view, n, query, server). repman rewrites a
   view's jobs when the table's partitions (or an S3 partition's table) change, every 15 s; the
   function reads them at each call, so a new partition needs no new function.
4. **The function `f_<name>()`** (DEFINER, `sql_log_bin` untouched: the child's replicas get the
   objects): `CREATE TEMPORARY TABLE` (InnoDB, primary key `(part, rn)`: `sql_require_primary_key`,
   group values may be NULL), its columns typed from a probe of the job's query on the target
   (`CREATE TEMPORARY TABLE ... AS <query> LIMIT 0`, `SHOW CREATE TABLE`: the exact types,
   DECIMAL kept), `SELECT spider_bg_direct_sql(query, '<temp>', server) FROM cdc_view_jobs WHERE
   ...` (all jobs at once, the background calls waited for), then the merge: `GROUP BY` the group
   columns over the partials, `COUNT` and `SUM` summed (a count cast back to an integer), `MIN` of
   the minimums, `MAX` of the maximums, `AVG` as `SUM(sums)/SUM(counts)` (exact for DECIMAL and
   integers; a DOUBLE sum depends on the order, as the native one), returned as `JSON_ARRAYAGG` built
   in the final SELECT.
5. **The view `v_<name>`** `AS SELECT jt.* FROM (SELECT f_<name>() AS js LIMIT 1) d, JSON_TABLE(d.js,
   '$[*]' COLUMNS (...)) jt`, each column typed as the merge's result (from a second probe, DECIMAL
   exact). The `LIMIT 1` derived table is required: without it an `ORDER BY` on the view makes
   MariaDB call the function twice.
6. **Large results: the procedure `p_<name>()`** (`CALL`), the same jobs and merge returning its
   rows as a result set, no JSON: the form for a result over what one JSON value may hold
   (`max_allowed_packet`, about 10M rows of a few columns). The view is for results that fit.
7. **State and logs:** a failure is WARN0380 on the child cluster, with the view and the reason
   (the index is untouched: the views are read-side objects); every statement repman runs is logged
   (F11), the jobs' queries included. The function's comment carries the definition's checksum: a
   changed definition makes the objects again, an unchanged one is left alone.
8. **Tests:** unit tests of the parse and refusals, the jobs, the statements; on dev3 (sales_idx,
   24M rows) each view and procedure against the same GROUP BY on the native table, a full line
   diff.

## The reseed of a reader (decided)

A reader that needs a reseed (its next checkpoint is gone, or it is new on a stream already read)
builds a new version of each of its indexes, as above: the live version keeps serving its old data
the whole time, the new one is caught up from its snapshot GTID, then switched in by one RENAME.
Nothing is ever loaded into, nor emptied from, the table clients read.

**Store targets too (decided 07/12, coded):** a destination the core reaches by its own client, not
SQL (ClickHouse first; Elasticsearch, Manticore and the others when they implement it), takes the same
versions through `cdc.VersionTables` (CDC_CORE.md, "ClickHouse destination"): it brings only the
version's table (made at its `-schema` element), its apply, and the swap (`RenameTables`, atomic for a
reader); the core runs the sub-stream, keeps the live table applying the live stream during the
reload, catches the version up, switches it, keeps the old one for the rollback window, drops it.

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
  version rule).
  - The shared rebuild path is in the public core (`cdc.Rebuilder`, `rebuild.go`): the scheduling
    (archive interval, partition rows, the open partition deferred), the changed partitions, the
    table-mode and index-mode rebuild drivers and the delta accounting, around the
    `RebuildPartitionStatements` / `RebuildIndexPartitionStatements` statements and the partition
    pool, behind a `Packer` (`PackEngine`: the engine a partition's next table is moved to;
    `Repoint`: the front's partition made to read it).
  - **S3 stays enterprise:** the public plugin registers no S3 packer and refuses `target_engine S3`;
    an S3 index goes to the enterprise plugin `repl-mariadb-s3-cdc` (`IndexEngineDestination`),
    which refuses to run without the enterprise plan; the engine list shows it disabled with
    "requires the enterprise plan" when the seat lacks it.
  - **Packed Aria** (decided 04/12, the local equivalent of S3): see "Packed Aria, per partition" below.

### Packed Aria, per partition (decided 04/12)

A packed Aria table (`aria_pack` then `aria_chk -rq`: Row_format Compressed, read-only) cannot be a
partition of a partitioned table (`EXCHANGE PARTITION` refused on ROW_FORMAT, a partition packed in
place unreadable: CDC_CORE.md). It can be a table of its own behind a Spider front, exactly as an S3
table is. So packed Aria is the S3 path with another pack step:

1. **Where:** the per-partition destination of `repl-mariadb-s3-cdc` (its layout, delta tables,
   rebuilds, live view, versions, shared-front slices), its engine chosen per index: `target-engine
   aria-packed` routes the index to that plugin (`IndexEngineDestination`), whose packer moves a
   rebuilt partition to `ENGINE=Aria TRANSACTIONAL=0` and then packs it; `S3` stays its default.
   The per-partition machinery is the S3 plugin's (enterprise): packed Aria is enterprise with it.
   Making it public would mean publishing that machinery (a product choice for Stéphane).
2. **A rebuild round packs its partitions together** (`cdc.Sealer`, optional on a `Packer`): the
   round builds the next table of every partition it rebuilds (copy, delta applied, moved to the
   pack engine), then seals them all in one step, then repoints the front at each and drops the
   tables they replaced. A failed seal drops the next tables: the front still reads the packed
   tables it read, the delta is kept for the next round, the reason in the index status.
3. **The seal:** `FLUSH TABLES` of each table (no lock held: `FLUSH TABLES ... WITH READ LOCK` held
   during the pack leaves a stale page cache, error 176/1034 on RapidSpace), a request per table
   in `replication_manager_schema.cdc_pack_requests` (schema, table, state, result), then the wait
   for every request's end (`packWait`, 30 min), `FLUSH TABLES` again, and the row format checked
   (Compressed: `information_schema.TABLES` of the named table, never a Spider one).
4. **Who packs: the database jobs.** `aria_pack` and `aria_chk` need the closed table files: they
   run next to the datadir, in the jobs container (the official image carries both), as the files'
   owner. repman's pass (15 s) sees pending requests on the child's master and dispatches the
   remote task `ariapack` (API or SQL jobs mode; a client's own script replaces it: F6); the dbjobs
   script takes every pending request, `FLUSH TABLES`, `aria_pack` then `aria_chk -rq` on
   `$DATADIR/<schema>/<table>`, the ownership of the files kept, `FLUSH TABLES`, and marks the
   request done or failed with the commands' output (F11). The launcher runs it every 60 s: a round
   of N partitions waits one run, not N.
5. **The Aria writers are bounded:** the init's parts go to the InnoDB delta tables (as S3); Aria is
   written only by the rebuilds' copies into their next tables, `replication-plugin-rebuild-threads`
   at once (default 1): parallel loads into Aria contend on its page cache (8 at once about 3 times
   slower in total than one, RapidSpace).
6. **Packed before the switch** (`cdc.VersionPacker`): at a version's init-end the core hands the
   version's table to the destination, which rebuilds and packs every closed partition (one
   round, one seal) before the version catches up and is switched in; the open partition stays in
   the delta, read through `<t>_live`, as on S3.
7. **Tests:** unit tests of the round (seal between build and repoint, a failed seal), the dbjobs
   task's statements; on dev3 an index-mode `aria-packed` index, its first build and a reload, a
   full line diff of the front plus the delta against its query on the source; its size and the
   read speed against InnoDB with the parallel views.

### One table per partition, a Spider front (S3, 2026-12-04)

MariaDB 12.3.4 crashed the child three times (SIGSEGV in `ha_s3::discover_check_version`, 03-04/12)
whenever a partitioned S3 table was opened while another session exchanged one of its partitions or
moved a work table to S3: the rebuild's own copy out of a partition, or any reader, monitoring's
`information_schema` queries included. A lock in the plugin cannot cover the other readers. The
maintainer's decision: no partitioned S3 table any more.

- **Each partition is a plain S3 table** `<t>_<p>` (`dbhelper.PartitionTableName`, the name a
  PostgreSQL target gives its partitions too), made empty when the partition is made
  (`PartitionTableStatements`: made under its own name from the rows-to-put delta, its partitioning
  and the index mode's order column removed, moved to S3). A rebuild never renames an S3 table
  (04/12): it copies the table the front's partition reads into the partition's other table
  (`<t>_<p>` and `<t>_<p>_g` in turn, `cdc.NextPartTable`), applies the delta, moves it to S3 under
  its own name, has the plugin make the front again with that partition reading it
  (`Packer.Repoint`, one at a time, one RENAME of the front), then drops the table it replaced and
  empties the delta (`RebuildPartitionStatements`, `RebuildIndexPartitionStatements`: build, then
  after). A stop before the repoint leaves the front on the old table (the next rebuild drops the
  half-made one first); after it, on the new one (the next rebuild writes into the other name).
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

### Spider link passwords: kept, rotated only deliberately (decided 04/12)

A test child's MariaDB 11.8.9 crashed (04/12 18:30:55 UTC, SIGSEGV, exit 139, no stack trace in
mariadb.err) after ten minutes of "Access denied for user 'repman_spider_728110f4'@'localhost'"
and "..._k1" every pass (from 18:21), and "Unable to connect to foreign data source" on an
information_schema.KEY_COLUMN_USAGE read of a Spider version table. The link keys' passwords had
been drawn again while fronts were open through them (the parallel views' pass drew every key
again every 15 s, the S3 destination drew key 0 again at each version), and those fronts kept the
old one. Decided:

- **A link that exists is kept** (`ensureSpiderLinkNamed`: its server in `mysql.servers` and its
  account): only a missing key is made, with a new password. Built.
- **The primary key of a Spider table** is read from its definition, never from
  `information_schema.KEY_COLUMN_USAGE` (`spiderPrimaryKey`), as the statistics rule below. Built.
- **A deliberate rotation** of a link's password (a security rotation, an account compromised)
  never leaves an open front on the old one: under the named lock of each front that reads through
  the key (`cdc_front:<schema>.<t>`, the shared fronts; the per-index fronts' own), the account and
  its server are made again with the new password (`CREATE OR REPLACE USER`, `CREATE OR REPLACE
  SERVER`), then `FLUSH TABLES` of those fronts (or the fronts made again), in that order, so the
  next open reads the new server (`dbhelper.RotateSpiderLink`, the fronts found by their
  definitions' `srv`). Built: `POST /api/clusters/{cluster}/replication-plugin-actions/rotate-spider-links`
  (grant cluster-replication, every key of the child's index schemas, `Cluster.RotateSpiderLinks`),
  the GUI's "Rotate Spider Link Passwords" on the child's analytic settings.

### A Spider table reading a missing table is never opened; a version's front is dropped first (04/12)

The same test child crashed twice more (04/12 19:19:11 and 19:21:18 UTC, signal 11): the second
backtrace is `SHOW CREATE TABLE cdcver_idx.sales_ap_3db0...` -> `open_table` -> `ha_spider::info` ->
`spider_get_sts` -> `spider_db_show_table_status` -> SIGSEGV, at the plugin's cleanup of an old
version whose front still read partitions' tables already dropped. On MariaDB 11.8.9 even `SHOW
CREATE TABLE` opens the Spider handler and asks its statistics. Decided and built:

- **Never open a Spider table whose backing table is missing** (`dbhelper.SpiderBackingMissing`:
  the tables it reads from `mysql.spider_tables`, a plain table read without opening Spider, each
  checked by name): `GetSpiderDefinition` and `GetTableDefinition` refuse it with
  `ErrSpiderBackingMissing` before any `SHOW CREATE TABLE`. A front refused so is only dropped.
- **A version is dropped front first, then its backing tables** (`DropVersion` of the S3 / packed
  Aria destination): a stop between the two leaves plain tables, harmless and dropped by name,
  never a front reading dropped tables. The rebuild already repoints before it drops the table it
  replaced; a shared front is repointed before its slice drops a table; a parallel view's jobs read
  plain tables (a missing one fails the call, it never crashes).

### A full read of a Spider front never spools to tmpdir (04/12)

Two more crashes of the test child (19:19:11 and 19:35:55 UTC), both on a full read of a 24M-row
packed Aria front (its live view, then the front alone): "Disk got full writing '.(temporary)'",
then signal 11. Spider spools a large remote result into a temporary table (`spider_quick_mode` 3,
its default); the container's tmpdir is `/tmp`, a 256 MB tmpfs; MariaDB 11.8.9 crashes on that
ENOSPC. A COUNT over the same front (no rows returned) ran in 11.7 s. Decided: the database's
tmpdir on the datadir volume (`.system/tmp`, a dataset of its own), never the tmpfs: the
provisioning template (the nosplitpath variant of default_path.cnf, the collector's ruleset), and
on the test child the cluster's preserved variables (`tmpdir = ./.system/tmp`, which reached no
server before a fix: a known variable never took the cluster file's value). `spider_quick_mode` 1
was tried and reverted: it holds the remote result in memory, and the same full read had the server
OOM-killed (20:29:00 UTC, anon-rss 16.7 GB in its 16 GB container); `spider_quick_mode` stays 3,
its spool on the data volume. repman keeps `spider_direct_aggregate` off after a restart (compared
every minute, set only when it differs, each SET logged).

### information_schema never asks a Spider table its statistics (04/12)

A reload crashed MariaDB 12.3.4 four times on RapidSpace (SIGSEGV in `spider_db_set_names_internal`
<- `spider_get_sts` <- `ha_spider::info` <- `get_all_tables`): the free-space check of a version
(`spaceForVersion` -> `dbhelper.GetTablesByEngine`) ran a correlated `EXISTS` over
`REFERENTIAL_CONSTRAINTS`, which made information_schema open every table of the schema, the S3
plugin's Spider fronts included, and ask each its status. The rule since (`schema_spider_safe.go`):

- a table's engine is read from its definition only (TABLES' schema, name, engine, type), the table
  named;
- statistics (DATA_LENGTH, INDEX_LENGTH, TABLE_ROWS, PARTITIONS, STATISTICS) are read only on a named
  table that is not Spider, its schema and name bound; never a correlated subquery, never a read over
  a schema that may hold a Spider table;
- a Spider table's partitions come from its definition (SHOW CREATE TABLE: `FrontPartitionTables`,
  and `GetRangeLayout`, `CheckPartitionRange`, `GetPartitionNames` on a Spider table), its size from
  the tables it reads;
- foreign keys from InnoDB's dictionary (`INNODB_SYS_FOREIGN`, MySQL 8 `INNODB_FOREIGN`), else per
  named non-Spider table.

Commits 42fd45e5b (GetTablesByEngine), dd55ca972 (the partition helpers), 322474745 (repman's schema
monitor and the backup size estimate: with a Spider table on the server, per named non-Spider table;
without one, one read as before). **322474745 is a candidate for a 3.1 backport**: clients shard with
Spider, and a monitor that can crash the server it monitors breaks F2.

## Crash recovery

Three cases, read from the code (`plugins/replication/cdc` and the destination plugins). Each says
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
- The S3 rebuild of a partition (`rebuildIndex`): the table the front reads for the partition is
  copied into the partition's other table, its delta applied, that table converted to S3, the front
  made again reading it, then the table it replaced dropped and the partition's delta emptied. A
  crash can come at any of these steps.

**At restart.**
- The staging merge: the staging still holds every key and row it held, as it is emptied only
  after the destination was written.
- The S3 rebuild: the front reads either the old table or the new one, never a mix (the repoint is
  one RENAME of the front); the delta is still there until its last step; the other table may be
  left behind (dropped first by the next rebuild, or by the repointed one's).

**How it recovers.**
- The staging merge: the next merge deletes the same keys and inserts the same rows again, so a
  destination cut halfway is completed, and one already written gets the same rows again: the same
  table (`mergeWhenDue`, `applier.merge`, `mergeAll`, `mergeTable` in `staging.go`).
- The S3 rebuild: a partition whose rebuild failed keeps its S3 data and its delta for the next
  run. If the crash came after the exchange and before the delta was emptied, the next run applies
  the same delta again to the new data: by key, the same result.

**Open.**
- Neither move is crash-tested.
- A partition's next table left by a crash is dropped by the first statement of its next rebuild
  (the same name: the front still reads the other one).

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
