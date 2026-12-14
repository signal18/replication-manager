# The switchover's read lock: taken and released on one pinned connection (#2553)

## What was wrong

A switchover freezes the master it demotes (`freeze`, `cluster/srv.go`): `read_only`, the long writes waited
for, `max_connections` lowered, every other session killed (`KillThreads`), then
`FLUSH NO_WRITE_TO_BINLOG TABLES WITH READ LOCK`. Once the new master serves, phase 4 of `MasterFailover` kills
the sessions opened since and runs `UNLOCK TABLES`. All of it went through the server's pool (`server.Conn`, a
`database/sql` pool), and the global read lock belongs to the session that took it: `UNLOCK TABLES` released it
only when the pool happened to give it the same session.

It did not always. The refresh the switchover runs on the old master between the two (`oldMaster.Refresh()`)
starts the binary log check in a goroutine on the same pool (`go server.CheckBinaryLogs(false)`, since
edeec5b66, first released in 2.3.37), and the pool hands its most recently returned idle session to whichever
statement asks first. Seen on a lab (three MariaDB 10.11 servers, an arbitrated pair of the published 4.0.4 and
3.1.56 packages, a write load, the general log on), the old master's general log at each switchover:

- the binary log check ran on another session of the old master between the lock and its release at every
  switchover (34 of 34 on 4.0.4, 10 of 10 on 3.1.56);
- twice the rest of the switchover went on with another session than the lock's: `FLUSH ... WITH READ LOCK` on
  thread 13, `SHOW BINARY LOGS` on 13, the phase-4 `KillThreads` and `UNLOCK TABLES` on thread 11 (4.0.4);
  `FLUSH ... WITH READ LOCK` on 59163, `SHOW BINARY LOGS` on a new session 60713, then `KillThreads` and
  `UNLOCK TABLES` on 60713 (3.1.56). Both times the lock was released only because that `KillThreads`, run on
  another session, killed the locked one.

`KillThreads` returns at the first `KILL` that fails (a session that ended between its processlist read and its
`KILL`, seen in phase 4 too), and the processlist lists the newest sessions first, the locked one last: when it
stops before the locked session, the lock stays on an idle session of the pool. Nothing written passes on the
old master any more (its replication included), and the next switchover promoting it back waits behind it in the
monitoring tick (`STOP SLAVE` refused with 1192 on the locked session, `FLUSH TABLES` waiting for the backup
lock: 17 minutes in the lab of #2553).

## The fix: one pinned connection from the kills to the release

`freeze` pins one live session out of the old master's pool (`openLockSession`: `db.Connx`, a ping, a dead idle
session dropped), before `max_connections` is lowered, and returns it (`lockSession`). On that session run:

- the freeze's `KillThreads`: it leaves the session it runs on (`Id != CONNECTION_ID()`), so the pinned session
  survives it;
- `FLUSH NO_WRITE_TO_BINLOG TABLES WITH READ LOCK` (`dbhelper.FlushTablesWithReadLock`, which takes a pinned
  `*sqlx.Conn`);
- `FLUSH BINARY LOGS` (#378), as before on the session holding the lock;
- phase 4's `KillThreads`;
- `UNLOCK TABLES` (`lockSession.release`). The session then goes back to the pool: it holds nothing, and the
  statements of phase 4 that follow (`CHANGE MASTER`, `START SLAVE`, `max_connections` restored) need a session of
  the pool while `max_connections` is still lowered and the kills ended the other ones. When `UNLOCK TABLES` fails,
  the session is discarded (`dbhelper.DiscardConn`) and the lock ends with it.

`MasterFailover` and `VMasterFailover` defer the release, so every way out of the switchover after the freeze
releases it. When no session can be pinned or the lock cannot be taken, the switchover goes on without its read
lock, as it did when `FLUSH TABLES WITH READ LOCK` failed before. The other statements of the freeze and of
phase 4 (`read_only`, `max_connections`, the replication links) still go through the pool: they do not belong to
a session. The pooled `dbhelper.UnlockTables` is gone.

## What is kept from #2575 / #2576, what is not

Kept (the pinned connection): `lockSession`, `openLockSession` (ping and drop of dead sessions,
`lockSessionAttempts`), `close`, `release`, `dbhelper.DiscardConn`, `FlushTablesWithReadLock` on a pinned
session, `FlushBinaryLogs` on a pool or a session, the deferred release in both master failovers, the regtest's
pool noise.

New: both `KillThreads` of the span run on the pinned session (`dbhelper.KillThreads` takes a pool or a session);
after a successful `UNLOCK TABLES` the session goes back to the pool (#2575 discarded it in every case: phase 4's
next statements then needed a new connection while `max_connections` was still lowered).

Dropped (not this concept): `lock_wait_timeout` on the session and the client deadlines of the lock statements,
WARN0415, the bounded `FLUSH TABLES` before the freeze and on the new master, `SET GLOBAL read_only` within
`db-servers-exec-timeout`, the split-brain freeze (`FreezeWithReadLock`) on a lock session, the backup DDL block
and the ColumnStore swap on pinned sessions.

## The test

`testSwitchoverReadLockReleased` (`regtest/test_switchover_read_lock_released.go`): the general log on (its table,
truncated out of the binary log, restored after) on every server, replication-manager's own pool of every server
kept busy (as the binary log check, the collectors and the API keep it) and short sessions coming and going on
every server, five round trips of the master two monitoring ticks apart. On the old master of each switchover,
`FLUSH TABLES WITH READ LOCK` and `UNLOCK TABLES` on one thread id, and no read lock left (a row written on the new
master applied on the old one within 30 s; otherwise the old master's replication is logged with it). The other
statements of replication-manager on the old master between the two are counted, not a failure.

A switchover started within a monitoring tick of the previous one does not set the old master read-only (the
freeze reads the cached read-only state): a separate fault, out of this change; the test's two-tick spacing keeps
it out of the rounds.
