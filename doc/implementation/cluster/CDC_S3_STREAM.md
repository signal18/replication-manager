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
  - the S3 engine: the destination is a partitioned S3 table maintained by `EXCHANGE PARTITION`;
    whether `RENAME TABLE` of an S3 table is cheap (metadata only) or rewrites its objects is not
    verified;
  - the DuckDB engine: whether its tables take a `RENAME TABLE` in the same statement as an InnoDB
    one, and atomically, is not verified;
  - `RENAME TABLE` between engines is not needed: `t` and `t_reseed` always have the same engine.

## Open

- **What an index is (1b, proposed):** a user-named index of the cluster (the
  `replication-plugin-index` entries, table mode). With no index named, the whole
  `replication-plugin-publish-tables` pattern is one stream named `all`, a name reserved for that.
- **How a destination says which streams it reads (2a, proposed):** the destination names the
  indexes it reads, possibly by declaring them in its subscriber object.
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

## Crash recovery

What the code does today when replication-manager or the plugin process stops in the middle of
a micro checkpoint (read from the code, `cluster/replplugin/cdc`).

### The publisher

1. **The local queue, a crash before the rename.** A checkpoint is written to `<seq>.tar.gz.tmp`
   and renamed when complete (`diskQueue.Create`, `diskStream.Close`, `transport.go`): a reader
   never sees a partial one (`pendingCheckpoints` lists complete names only). A failure inside the
   process removes the `.tmp` (`diskStream.Abort`). **Gap (open):** after a crash of the process
   the `.tmp` stays; nothing removes it at restart, and the next run of the same sequence truncates
   it only if it reaches the same number.
2. **S3, a crash in a multipart upload.** An object is visible only once its upload completes
   (`S3Queue.Create`, `s3Stream.Close`; `TestS3QueuePartialNeverVisible`). A failure inside the
   process aborts the upload (`s3Stream.Abort`). **Gap (open):** after a crash of the process the
   incomplete upload's parts stay in the bucket, billed, until a lifecycle rule of the bucket
   removes them; nothing lists and aborts them at restart (F3).
3. **The capture's position.** The binlog position (GTID) and the last sequence are in the plugin's
   State file, written **after** the checkpoint is visible (`capture.flushLocked`,
   `publishLocked`: `publish` then `wire.WriteState`). A crash between the two restarts the capture
   from the previous position, and the sequence after the highest one present (`nextSeqBase`,
   `S3Queue.LastSeq`; `TestNextSeqBase`): the same binlog events are captured again into the next
   checkpoint. Nothing is lost; the overlap is applied twice, which the apply's idempotence covers
   (point 5).

### The reader

The intended design: a checkpoint first lands in InnoDB on the destination server, its rows and
the reader's position (`replication_manager_staging.replplugin_position`) in one transaction, and
moves from there to a non-transactional engine (S3, DuckDB), so a crash anywhere is recovered from
InnoDB. What the code does today, per destination:

| Destination, mode | Where a checkpoint lands | Position in the same transaction | Recovered after a crash |
|---|---|---|---|
| InnoDB (`repl-mariadb-mariadb-cdc`), direct apply (merge interval 0) | the destination tables, one transaction (`applier.applyOne`) | yes, `replplugin_position` (`InnoDB.SavePosition`) | yes |
| S3 engine (`repl-mariadb-s3-cdc`, on an unmerged branch of the enterprise plugins) | the InnoDB delta tables `<t>_replace` / `<t>_delete` beside the S3 table | yes: it embeds the InnoDB destination's position | yes, by design; the rebuild below is not crash-tested |
| DuckDB engine (`replplugin-duckdb`), direct apply | the DuckDB tables, table by table, no transaction | **no**: no position in the database, only the reader's `applied.json` file | by applying the whole checkpoint again (idempotent by key) |
| any destination, through the staging (merge interval > 0) | `replication_manager_staging` rows and keys tables, one InnoDB transaction (`stage`) | **no**: the staging transaction carries no position, `applied.json` is written after | by staging the checkpoint again (idempotent by key) |

4. **A crash in the middle of an apply.** Where the position commits with the rows (the first two
   rows of the table), the checkpoint is applied whole or not at all. Elsewhere (DuckDB direct, the
   staging) the checkpoint is applied again whole at restart, as below. **Gap (open):** the design
   says every destination lands in InnoDB with its position in one transaction; DuckDB's direct
   apply and the staging path do not.
5. **A crash after the apply, before `applied.json`.** With a position in the database, the
   reader reads it back at restart and takes it when it is ahead of `applied.json`
   (`applier.runOnce`): the checkpoint is not applied again. Without one, the checkpoint is applied
   again; the apply is idempotent by key: each table deletes its keys, then loads its rows
   (`Destination.Apply`, `ApplyDeleteThenLoad`; `TestPeriodBuffer`). **Gap (open):** no test
   applies a checkpoint twice on a destination and compares the table; a DDL element applied twice
   is not covered.
6. **The move from InnoDB to the analytic engine.**
   - The staging merge (`mergeTable`, `staging.go`): per table, the staged keys deleted from the
     destination and the staged rows inserted, then the staging emptied in a second transaction.
     On a non-transactional destination a crash can cut the first step halfway; the staging is kept
     until it is emptied, so the next merge deletes and inserts the same keys again: recoverable,
     idempotent by key. A crash between the destination's commit and the staging's purge merges the
     same rows again: the same result.
   - The S3 rebuild (`rebuildIndex`): a partition is copied to an InnoDB work table, its delta
     applied, converted to S3 and swapped in with `EXCHANGE PARTITION`, then the work table dropped
     and the partition's delta emptied; a failed partition keeps its S3 data and its delta for the
     next run. A crash after the swap and before the delta is emptied applies the same delta again
     at the next run: idempotent by key. **Gap (open):** not crash-tested; a work table left by a
     crash is dropped by the rebuild's first statement only when that statement is its drop (to
     check).
7. **Which `applied.json` is the position.** There are two. The reader's own `applied.json`, a
   file next to its plugin's TOML on its replication-manager, is its position: with a database
   position, a fallback the database position overrides when ahead; without one (DuckDB direct, the
   staging), the only position. The `applied.json` object in the bucket, written by the reader's
   acknowledgement (`S3Queue.Ack`) just before it deletes the checkpoint, is the notice to the
   publisher only. **Gap (open):** with the design above, the database position would be the only
   position and the file only a copy.
8. **A crash after `applied.json`, before the delete.** The leftover checkpoint is never applied
   again: the reader lists only the ones above its position (`Pending(done.Seq)`). **Gap (open):**
   nothing deletes it later; on the local queue it still counts in the bytes that pause the capture
   (`wire.PendingBytes`), and in S3 it stays until the stream's cap deletes it as the oldest.
