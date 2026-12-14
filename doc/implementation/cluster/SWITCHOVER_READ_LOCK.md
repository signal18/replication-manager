# The switchover's read lock: one session, because nothing else runs on the old master's pool (#2553)

## The design

A switchover freezes the master it demotes (`freeze`, `cluster/srv.go`): `read_only`, the long writes
waited for, `max_connections` lowered, every other session killed (`KillThreads`), then
`FLUSH NO_WRITE_TO_BINLOG TABLES WITH READ LOCK`. Once the new master serves, phase 4 of `MasterFailover`
kills the sessions opened since and runs `UNLOCK TABLES`. Both statements go through the server's pool
(`server.Conn`, a `database/sql` pool). The global read lock belongs to the session that took it, so the
pair works only if the switchover is alone on that pool between the two: the pool hands its most recently
returned idle session (LIFO) to a single caller, the session that ran `KillThreads` and the read lock.

That is what the code has always relied on, since v1 (the freeze then set `max_connections=0` and killed
every other thread, the switchover ran in the monitoring loop): the monitoring does not refresh a server
while the cluster is in failover (`Ping` returns before `Refresh`, `TopologyDiscover` stops), and the
background work that could touch a server's pool checks the failover state (`GetSlowLogTable`, the binary
log purge: "Cancel job purge slave binlog during failover").

## The regression

The switchover refreshes the old master itself between the lock and its release
(`cluster.oldMaster.Refresh()`, "Get latest GTID pos"). Until July 2024 the binary log part of that refresh
ran in line: on the rotation that the freeze's `FLUSH BINARY LOGS` causes, `RefreshBinaryLogs` (one
`SHOW BINARY LOGS`) on the refresh's own goroutine. Commit edeec5b66 (2024-07-06, "refactoring binlog
functions", first released in 2.3.37, in every 3.0, 3.1 and 4.0 release) moved it into
`go server.CheckBinaryLogs(false)`, started by every refresh without a failover check: during a
switchover, `SHOW BINARY LOGS` (and on the rotation the binary log metadata read, a `go-mysql` dump
connection and its `KILL`) runs beside the switchover's statements, on the same pool.

Seen on a lab (three MariaDB 10.11 servers, an arbitrated pair of replication-manager 4.0.4 and 3.1.56
from the packages, a write load and short sessions, the general log on): at every switchover the active
ran `SHOW BINARY LOGS` on another session of the old master between its read lock and its `UNLOCK TABLES`.
Two ways it moves the rest of the switchover off the session holding the lock:

- the check takes the locked session while the refresh is between two statements (`FLUSH ... WITH READ
  LOCK` on session 13, `SHOW BINARY LOGS` on 13, phase 4 on session 11);
- the check opens a session of its own and gives it back to the pool after the refresh's last statement:
  the pool's most recent session is then the check's, and phase 4 runs on it (`FLUSH ... WITH READ LOCK`
  on session 59163, `SHOW BINARY LOGS` on new session 60713, then `KillThreads` and `UNLOCK TABLES` on
  60713).

In both cases the lock was released only because that `KillThreads` killed the locked session.
`KillThreads` returns at the first `KILL` that fails (a session that ended between its processlist read and
its `KILL`; seen in phase 4 too: `KILL 77732` of a client session that had just quit, the last `KILL`
sent). The processlist lists the newest sessions first and the locked session is an old one: when
`KillThreads` stops before it, `UNLOCK TABLES` runs on another session and the lock stays on an idle
session of the pool. Nothing written passes on the old master any more (its replication included), and the
next switchover promoting it back waits behind it in the monitoring tick (`STOP SLAVE` refused with 1192
on the locked session, `FLUSH TABLES` waiting for the backup lock: 17 minutes in the lab of #2553).

## The fix

`Refresh` starts its background statements on the server's pool out of a failover only, as the other
background work does: `go server.CheckBinaryLogs(false)` and `go server.GetPFSQueries()` (the digest
capture, every `monitoring-performance-schema-queries-interval` ticks, same pool). The switchover is alone
again on the old master's pool between the read lock and its release. The first refresh after the failover
sees the rotation (`BinaryLogFilePrevious` still names the file before it): the rotation script, the binary
log copy and the binary log list run then, one tick later.

Nothing else changes: the freeze, `KillThreads`, the read lock, phase 4 and the statements on the
replication links are the ones of the published 4.0.4 and 3.1.56. The pinned lock session of #2575 (and its
3.1 port #2576) is reverted by the same change.

## The test

`testSwitchoverReadLockReleased` (`regtest/test_switchover_read_lock_released.go`): general log on (its
table, truncated out of the binary log) on every server, short sessions coming and going on every server,
five round trips of the master, two monitoring ticks apart; on the old master of each switchover, the read
lock and `UNLOCK TABLES` on one session, no statement of replication-manager on another session of that
server between them, and no read lock left (a row written on the new master applied on the old one within
30 s; otherwise the old master's replication is logged with it).
