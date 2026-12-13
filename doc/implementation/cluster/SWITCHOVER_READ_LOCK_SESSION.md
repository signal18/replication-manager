# The read lock of a switchover, on a session of its own

Issue: #2553. Code: `cluster/srv_lock.go` (`lockSession`), `cluster/srv.go` (`freeze`),
`cluster/cluster_fail.go` (`MasterFailover`, `VMasterFailover`, `flushTablesBeforeSwitchover`),
`cluster/srv_set.go` (`FreezeWithReadLock`, `SetReadOnly`), `utils/dbhelper/transaction.go`.
Regtest: `regtest/test_switchover_read_lock_released.go`. Unit tests: `cluster/srv_lock_test.go`,
`utils/dbhelper/transaction_lock_test.go`.

## The bug

A switchover freezes the master it demotes with `FLUSH TABLES WITH READ LOCK` and releases it with
`UNLOCK TABLES` once the new master serves. Both ran through the server's pool (`server.Conn`). The global
read lock belongs to the session that took it: when the pool gave `UNLOCK TABLES` another session, the lock
stayed on the session that took it, idle in the pool. Seen in a lab (two MariaDB 10.11 servers, an
arbitrated pair of replication-manager): an idle session of replication-manager kept the lock for 1105 s;
the next switchover promoted that server back, its `STOP SLAVE` got that session (`Error 1192: ... active
locked tables`), and its `FLUSH TABLES` (the new master's first transaction) waited behind the lock
(`Waiting for backup lock`, 1223 s), inside the monitoring tick: the goroutine dump showed
`MasterFailover -> dbhelper.FlushTables` in `IO wait` for 17 minutes, nothing logged for the cluster,
the next switchover request blocked on its channel. Killing the idle session freed it at once.

Two faults, both fixed:

- a lock taken and released through a pool;
- statements that wait for a lock with no deadline but the pool's read timeout
  (`db-servers-read-timeout`, an hour by default), run by the monitoring tick.

## The fix

A lock is taken on a `lockSession`: one session pinned out of a pool (`db.Connx`), for the lock's
lifetime, never given back to the pool. `close` discards it (`dbhelper.DiscardConn`: the pool closes the
connection), so whatever it holds ends with it, on every path.

| Step | Before | Now |
|---|---|---|
| Freeze of the old master (`freeze`) | `FLUSH TABLES WITH READ LOCK` through the pool | `takeReadLock`: a session pinned, `lock_wait_timeout` set to `switchover-wait-trx` on it, the lock taken within `switchover-wait-trx` plus 2 s; `freeze` returns the session |
| Binary log rotation under the lock (#378) | `FLUSH BINARY LOGS` through the pool | on the session that holds the lock (as a consistent dump does), within the same bound |
| Release, the old master demoted | `UNLOCK TABLES` through the pool | `UNLOCK TABLES` on the lock's session within `db-servers-exec-timeout`, then the session closed whatever it answered |
| Any other path out of the switchover (a panic) | lock left | the release deferred in `MasterFailover` / `VMasterFailover` (a no-op once released) |
| `FLUSH TABLES` before the freeze | in a goroutine through the pool; the switchover stopped waiting after `switchover-wait-trx`, the statement went on on the master (MariaDB 11.1+: `max_statement_time`) | `flushTablesBeforeSwitchover`: on a session of its own, `lock_wait_timeout` and the client deadline both `switchover-wait-trx`; out of time, the switchover is cancelled as before |
| New master's first transaction (`FLUSH TABLES`) | through the pool, no deadline | on a session of its own, bounded the same way |
| `SET GLOBAL read_only` / `super_read_only` | through the pool, no deadline | through the pool within `db-servers-exec-timeout` |

A lock session is opened (the session pinned, its `lock_wait_timeout` set) within
`db-servers-connect-timeout`, before the deadline of its statement starts: opening a session on a slow
server never eats into the margin the server's own lock wait timeout needs to answer first. A session that
cannot be opened (`errLockSessionOpen`) waited for no lock: it is logged and handled as the failed
statement was before (the switchover goes on), never reported as WARN0415.

The two bounds:

- the client's: the statement's context. At the deadline the driver closes the connection; the server
  notices a closed client during a metadata lock wait within a second and gives up;
- the server's: the session's `lock_wait_timeout`. A `FLUSH TABLES` waiting for a table flush does not
  notice a closed client: left waiting, every new query on the tables it flushes waits behind it. With
  `lock_wait_timeout` the server gives it up at the same time as replication-manager.

That is why a statement that waits for a lock runs on a session of its own (`execOnLockSession`) even when
it holds nothing afterwards: the session's `lock_wait_timeout` never reaches a session of the pool.

`openLockSession` checks the session it pins (`PingContext`): the `KillThreads` of a switchover kills the
idle sessions of the pool on the server, and a pinned session has no retry of the pool. A dead one is
discarded and the next one tried (at most 32, within the deadline), then a new one is opened.

In phase 4 the `KillThreads` that kills the sessions opened on the old master during the switchover kills
the lock's session too (it is not the session that runs the kill): the lock ends there, as before, and the
`UNLOCK TABLES` that follows answers a connection error, logged at INFO (`lockSessionGone`); any other
error of the release is logged at WARN. The session is closed either way. Unlocking before the kill would
open a window for the writers between the two: the order of the old code is kept.

A switchover that stops after the freeze (a panic: no early return follows `freeze`) unlocks the old master
through the deferred release, and leaves it `read_only`: before, its lock leaked on an idle pooled session.

When the read lock cannot be taken within `switchover-wait-trx` the switchover goes on without it, as it
did when the statement failed: `read_only` stops the writes of the application, not those of a SUPER
session. WARN0415 opens (at the first tick after the switchover, as ERR00100 and WARN0217), naming the
server, the statement and the outcome; the same state for the `FLUSH TABLES` before the freeze (the
switchover cancelled) and for the new master's first transaction (not written).

## The other lock helpers

| Helper | Change |
|---|---|
| `FreezeWithReadLock` (minority freeze of a split brain, freeze before the lost events capture of a rejoin, the `bootstrap-repli-ftwrl` rejoin method) | `takeReadLock` within `db-servers-exec-timeout`; the lock was on a dedicated single-session pool already. `freezeMu` is no longer held across the statement: `IsFrozen`, read by the monitoring tick, never waits behind a lock being taken. An `UnfreezeReadLock` that comes while the lock is being taken wins (`freezeGen`): the lock taken is let go and `FreezeWithReadLock` answers `errFreezeReleased` (its callers log it as a freeze that could not be taken). Two freezes taken at once both take the lock; the second one finds the first held and lets its own go. |
| `BACKUP STAGE START` / `BLOCK_DDL` of a logical backup (mysqldump, mydumper before 0.12.3) | `blockDDLForBackup`: both stages on one session pinned out of the backup's own pool (the pool could run `BLOCK_DDL` on a session without `START`), each stage within its own deadline of `db-servers-read-timeout` (the wait the pool's read timeout gave it before: a `BLOCK_DDL` behind a long DDL holds that session up to an hour, in the backup's job, never in the tick), the session closed when the backup ends. A failed stage is logged and the dump goes on, as before. |
| ColumnStore table swap (`swapTableCopy`) | the session that holds `FLUSH TABLES t WITH READ LOCK` is discarded at the end instead of given back to the pool. |
| `InjectLongTrx` (regtests) | its transaction on one session (each statement could run on another session of the pool: the INSERT committed alone); it no longer raises the idle sessions of replication-manager's pool to 16. |
| CDC lock step (`openReaders`) | unchanged: already on one session, every statement under `lockStepMax`, the session dropped when `BACKUP STAGE END` fails. |
| Cancel of jobs (`LOCK TABLES ... jobs WRITE`) | unchanged: a `NoBinlogConn`, discarded at the end, every statement under `JobTimeout`. |

The pooled helpers are gone: `dbhelper.FlushTablesWithReadLock`, `FlushTables` and `FlushTablesNoLog`
take a pinned session (`*sqlx.Conn`), `dbhelper.UnlockTables` (any session of a pool) is removed in favour
of `UnlockTablesConn`, `MariaDBFlushTablesNoLogTimeout` is replaced by the session's `lock_wait_timeout`.
A lock can no longer be taken or released through a pool by mistake.

## PostgreSQL (T23)

PostgreSQL has no `FLUSH TABLES`, no global read lock and no backup stage: `FlushTablesWithReadLock`,
`FlushTables` and `FlushTablesNoLog` answer an error without sending anything, `UnlockTablesConn` has
nothing to release (nil), `openLockSession` refuses a PostgreSQL server. `SetSessionLockWaitTimeout` sets
`lock_timeout`. `SetReadOnly` sets the read-only default (`PostgresSetDefaultReadOnly`: `ALTER SYSTEM` and a
configuration reload, which wait for no lock; its context is not passed down), `SetSuperReadOnly` answers an
error, `FlushBinaryLogs` switches to the next WAL segment
(`pg_switch_wal()`). A PostgreSQL switchover never reaches `freeze` (`postgresFailover`).

## Replication links (T27)

No channel is stopped, repointed or reset by this change: `freeze` stops the replication channels of the
old master (`StopAllSlaves`) and the switchover repoints the replicas exactly as before. Only the sessions
that take, hold and release the locks change.

## Not changed

- `STOP SLAVE` and the other replication statements of a switchover: no deadline but the pool's read
  timeout. The `Error 1192` of the lab came from the pooled locked session, which no longer exists.
- `ReadAllRelayLogs` waits for the candidate to apply its relay log without a deadline; a candidate whose
  replication waits on a lock held on it (any lock, not only a leftover read lock) keeps the switchover,
  and the monitoring tick, waiting. Old behaviour, left for its own issue.
- The switchover still runs on the monitoring tick: the tick waits for it, now at most the sum of its
  bounded steps.
