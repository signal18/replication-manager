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
  applied. Two readers on one stream is a configuration error: the second is refused with a
  message naming the stream and the reader already on it, never served.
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
  last-seen time, written every checkpoint interval even when nothing is applied. On the
  publisher's side a reader whose last-seen time is older than the delay is stale: its external
  replica is SlaveErr, the state of any stopped replica, and the GUI's signal turns red and blinks,
  as for a stopped link.

## Open

- **What an index is (1b, proposed):** a user-named index of the cluster (the
  `replication-plugin-index` entries, table mode). With no index named, the whole
  `replication-plugin-publish-tables` pattern is one stream named `all`, a name reserved for that.
- **How a destination says which streams it reads (2a, proposed):** the destination names the
  indexes it reads, possibly by declaring them in its subscriber object.
- **The liveness delay (3, proposed):** `replication-plugin-subscriber-timeout`, in seconds,
  default 300; 0 switches the staleness off.
- **Where a new reader starts.** A reader with no position yet starts at the stream's first
  checkpoint. A stream that was already read and deleted up to N starts above N: the reader would
  meet the continuity check at once. Proposed: the stream's manifest records the checkpoint its
  current init starts at, and a new reader starts there; when that one is gone, it needs a reseed.
- **The cap on the local queue.** On one instance the publisher and its reader are one process
  that pauses the binlog reading when its queue is full (`max_pending_mb`, never a dropped change).
  Proposed: the cap and its deletion apply to a publisher with a separate reader (the capture role,
  through S3); the local queue keeps its pause.
