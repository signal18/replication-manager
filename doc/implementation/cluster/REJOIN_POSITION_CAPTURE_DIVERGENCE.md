# Rejoin position, lost-events capture, diverged replicas

Issues: #2554 (rejoin position, prepared XA), #2555 (lost-events capture), #2556 (diverged
replica). Code: `cluster/srv_rejoin_position.go`, `cluster/srv_rejoin_xa.go`,
`cluster/srv_rejoin_capture.go`, `cluster/srv_replica_divergence.go`, `cluster/srv_rejoin.go`,
`utils/dbhelper/xa.go`.

## What was seen

A MariaDB 13.0 master-slave cluster, GTID strict mode, three servers:

1. A replica was made master by a switchover, wrote for a week, then failed over away. Its
   `gtid_slave_pos` was still the position it had replicated before it became master; its own
   transactions were only in its `gtid_binlog_pos`. It ended up replicating on that old position:
   the new master sent its own transactions again, it applied them a second time and stopped on
   error 1396 (CREATE USER of an account it had), then 1032 and 1062: its replica position,
   captured by the monitor that day, advanced through its own `server_id`'s sequences. The
   monitor log of that day is gone (rotated), so the path is not observed; from the code, the
   paths that re-slave a server on `SLAVE_POS` without setting a position first are the RESET
   MASTER rejoin methods (`ignore-delta-force`, `reset-master-reslave`, the same as the
   server-menu repair reset-master then start-slave), the rejoin of a replica pointing to the
   wrong source and the CHANGE MASTER before a direct dump.
2. It stayed broken for two months: its only state was ERR00042 (out of the election).
3. At the rejoin of the next old master, the capture of its lost events (`mariadb-binlog
   --read-from-remote-server`, client 11.4 on the monitor host) failed: `Could not find server
   version: Master reported unrecognized MariaDB version '13.0.2-MariaDB-...'`. The stderr was a
   line of the job log module only, the rejoin ended `success`, WARN0182 was resolved 3 seconds
   later, and the crash kept `deltaAnalyzed: false`: the lost-events view showed nothing, as for no
   lost event.

## The rejoin position (#2554)

A MariaDB link on `SLAVE_POS` resumes at `gtid_slave_pos`. A server that wrote as a master since
it last replicated is behind its own transactions there: `ownWritesPastReplicaPosition` compares,
domain by domain, the last GTID of `gtid_binlog_pos` with `gtid_slave_pos` and finds a domain
whose binary log ends on a transaction of the server's own `server_id` past the replica position
(MariaDB's own rule for `gtid_current_pos`). `rejoinReplicaPositionStale` reads both variables on
the server at the moment of the re-slave (F5), never from the cached variables.

| Path | Before | Now |
|---|---|---|
| Rejoin of a replica pointing to the wrong source (`rejoinSlave`) | `SLAVE_POS` | `SetReplicationGTIDRejoinPosFromServer`: current position (`CURRENT_POS`, which dbhelper writes `SLAVE_POS, MASTER_DEMOTE_TO_SLAVE=1` from 10.10) when the replica position is behind its own writes, `SLAVE_POS` otherwise |
| CHANGE MASTER before a direct dump (`RejoinDirectDump`) | `SLAVE_POS` | the same choice: a dump that stops before it sets its own position leaves a link that does not replay the server's writes |
| `ignore-delta-force` (RESET MASTER, CHANGE MASTER `SLAVE_POS`, START SLAVE) | old replica position | `resetMasterKeepingReplicaPosition`: after the reset, `gtid_slave_pos` = the crash's `FailoverIOGtid` (what the new master received from it, the tail it discards stays as data), else the pre-reset `gtid_current_pos` |
| `reset-master-reslave` (RESET MASTER, START SLAVE) | old replica position | the same; a position that cannot be read stops before the reset, the rejoin ends `failed` |
| Operator flashback on a crash without `FailoverIOGtid` | `gtid_slave_pos` emptied | refused before anything is changed |
| Automatic sync rejoin, attach read-only, switchover | `CURRENT_POS` | unchanged |
| Server menu reset-master, then start-slave | explicit operator actions | unchanged; a replica that then applies its own transactions again is ERR00150 (#2556) |
| Flashback, restored backups (explicit position set first) | `SLAVE_POS` after the position | unchanged |

Unchanged: MySQL and Percona (`MASTER_AUTO_POSITION` reads the executed set, which holds the
server's own transactions), PostgreSQL, failover and switchover. The failover's repointing of the
other replicas keeps `SLAVE_POS` (a replica that wrote is then a divergence, #2556).

Links (T27): no new statement. The re-slave paths repoint the managed channel
(`replication-source-name`) as they did; the RESET MASTER methods add `SET GLOBAL
gtid_slave_pos` between the reset and the start, the link stopped around it.

### Prepared XA transactions at rejoin

Before it re-slaves a returning server, the rejoin lists its prepared transactions
(`dbhelper.GetPreparedXATransactions`: `XA RECOVER` on MariaDB, MySQL and Percona; `SELECT gid FROM
pg_prepared_xacts` on PostgreSQL; the count exact, the first 20 identifiers as the statement that
ends one names them). They survive a restart and keep their locks: a replication applying the
same rows waits on them. Found, they are WARN0400 (HA domain, warning) every tick until a check
finds none; the server is checked again every 30 seconds in the background (`CheckPreparedXA`, one
check at a time per server, the tick never runs the query; each read bounded to 10 seconds,
`preparedXAReadTimeout`, so a server that does not answer never holds the rejoin or the next
check). Nothing is committed or rolled back:
that belongs to the application. A refused `XA RECOVER` (MySQL 8 without `XA_RECOVER_ADMIN`) is
logged and keeps the previous result: an unknown is never read as none.

## The lost-events capture (#2555)

`backupBinlog` runs the client first, as before (`captureLostEventsWithClient`), with its stderr
logged in the general module and its last 5 lines in the error. When it fails, the binary log is
read again with the replication protocol (`captureLostEventsWithProtocol`: go-mysql, the reader of
the binary log metadata, raw mode, a replica server id leased from the pool, the replication
account of the client capture, `GetRplUser`, which reads the binary log, and the TLS of the other
binary log readers), at most twice, 2 seconds apart. It writes what `mariadb-binlog --raw` writes:
the binary log header, the format description, the events from the failover position, the fake
rotate left out, up to the end of that one file, as the client without `--to-last-log`: its
rotate, or the fake rotate the server sends when it moves to the next file (a file closed by a
stop event at a restart, or cut by a crash, has no rotate; the next file is not written). The
server's binary log position is read before the read (`SHOW MASTER STATUS`; under the rejoin's
read lock, the end of what the old master wrote): in the file the server writes, the read stops
there (the replication protocol waits for new events, so a server still written, the read lock
not taken, would never end it), else after 3 seconds without an event. On a server still written
the capture is the state at that position: what is written after it is not in it (the rejoin
warns that the read lock was refused). A failover position past the end of the file the server
writes (the file reset, `RESET MASTER` reusing its name, or cut by the crash) is not read: the
lost events cannot be known, and an empty read would claim there were none. The end is checked
(`lostEventsCaptureComplete`): a read that stopped on the 3 seconds short of that position, or in
a file the server no longer writes before its end, is an error (a slow or stalled link), never a
capture, so a flashback never runs on part of the lost events. The file is written beside the staging name and
renamed once whole; the analysis and the archive read it as before. The client keeps its account;
its stderr is in the general module at error level (it was in the job module), and the line of a
client that does not start masks the replication password it carries (it masked the database
one).

The client writes the staging file itself: when it fails, what it left there is removed before
the protocol read (which writes beside it and renames it into place only once whole), and
`saveBinlog` archives nothing for a crash whose capture failed (`deltaCaptureError`), whatever
file is found: a partial capture is never decoded next to "not captured".

A capture that fails every way (`lostEventsNotCaptured`): the reason (600 bytes at most, cut on a
character boundary) and
the time in the crash (`deltaCaptureError`, `deltaCaptureTs`), written to its `crash.json`;
WARN0182 at once, then every tick (`assertLostEventsCaptureStates`) for each server whose latest
crash has it, until a capture of that crash succeeds (a re-armed rejoin captures again) or a newer
crash of the server takes its place. The rejoin result keeps its meaning (the server rejoined or
not); the lost-events view and the crash list show "not captured" with the reason, and the counts
only once the capture was analysed.

## Diverged replicas (#2556)

`CheckDivergedReplicas` (every tick) reads the managed channel of each replica of the cluster
(not the master, not PostgreSQL). Its SQL thread stopped on a divergence error is a divergence:

| Error | Meaning |
|---|---|
| 1062, 1032 | duplicate key, row not found |
| 1396 | account exists or does not exist |
| 1007, 1008, 1050, 1051, 1146 | database or table exists or does not exist |
| 1054, 1060, 1061, 1091, 1677 | column or key missing, duplicate, of another type |

- ERR00150 (HA domain, error, in the default `monitoring-alert-trigger`): the server, the error,
  since when, the SQL error text masked (`sqlmask.Secrets`, a CREATE USER carries its password)
  and the action. The same every tick while the SQL thread stays stopped on such an error; closed
  by itself once it applies again or stops on another error.
- One episode from the first tick it is seen (a new error number is a new episode).
- With `autorejoin`, a rejoin reseed method armed (`autorejoin-mysqldump`, `backup-load-script`,
  `autorejoin-logical-backup`, `autorejoin-physical-backup`, in that order: `rejoinReseedMethod`
  names it and `reseedWithRejoinMethod` dispatches on it, one choice for both) and
  `autorejoin-diverged-slave-reseed` (default on, API switch and GUI Rejoin settings): one reseed
  with that method (`reseedWithRejoinMethod`, the body of `ReseedMasterSST` without its
  fresh-node proof: the node is a replica of the cluster proven diverged by its own replication
  error, and the operator armed the reseed of a rejoin), started off the tick on an active
  monitor, the master up, the replica in no maintenance, reseed or rejoin, in a goroutine whose
  panic is recovered (`LogPanicToFile`, panic.log) and recorded as the reseed's error. Its data
  is replaced with the master's, rows written on the replica only included.
- While the replica is reseeded, rejoined or restarted, ERR00150 stays (its text says the reseed
  runs): it is never closed and reopened by the action (T5).
- Not in a loop: the reseed clears the error it is meant to repair (its RESET SLAVE, a physical
  restore restarting the server), so the episode goes on while the replica is reseeded, rejoined
  or restarted, and the server's last automatic reseed (`divergenceLastReseed`: when, with what,
  for which error) outlives the episode. A divergence that comes back on that replica is not
  reseeded by itself until it has replicated (both threads, no divergence, no reseed, rejoin or
  restart) for `divergedReplicaReseedRearm` (one hour) after it: sooner, the reseed did not remove
  the cause (a writer on the replica, a filter), and a reseed per divergence would replace its
  data again and again. The process start re-arms it (in memory).
- Otherwise, or once that reseed did not repair it, ERR00150 says what to do: reseed it by hand,
  or arm the automatic reseed. It is not retried by itself.
- Upgrade: a cluster that armed `autorejoin` with a reseed method gets this reseed from this
  release; `autorejoin-diverged-slave-reseed = false` keeps the state alone.

## Tests

- Unit: `cluster/srv_rejoin_position_test.go` (the position rule, the protocol capture's file and
  its end check, WARN0182 kept and closed, the divergence of a slave status, the episode and
  ERR00150, the reseed arming, no second reseed when the divergence comes back and the re-arming
  after an hour of replication, WARN0400),
  `utils/dbhelper/xa_test.go` (MariaDB and PostgreSQL branches, the bounded list, a refused
  `XA RECOVER`), `cluster/cluster_acl_test.go` (`TestDatabaseServerJobsReadRule`).
- Regtest `testRejoinOldMasterReplicaPosition` (`regtest/test_rejoin_old_master_replica_position.go`):
  a replica made master by a switchover writes 100 rows, fails over away, comes back with
  autorejoin off and is rejoined with `ignore-delta-force`; PASS when it replicates the new
  master, its SQL thread running, with the 110 rows. Results in the PR.
