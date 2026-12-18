# Default reseed: a backup the current primary can still serve

Issue #2398. Code: `cluster/reseed_coverage.go`, `utils/dbhelper/reseed_coverage.go`.

## Problem

The default logical reseed restored the backup found in the backup server's folder, else the primary's folder,
without asking whether the primary still held that backup's position. After a failover the primary's folder can
hold an old backup of its own whose position the primary has purged: the restore succeeded, "Reseed completed",
then the replica stopped for good with error 1236 (MariaDB: "Could not find GTID state requested by slave in any
binary log files"). WARN0111 was resolved by the mere existence of a logical backup cookie.

## Behaviour

### Logical (`JobReseedLogicalBackupPrepare`)

Before any cookie, archive fetch, lock or replication statement, the request lists the catalogued backups it can
restore (`logicalReseedCandidates`), newest first, and takes the first one the CURRENT primary can serve
(`selectLogicalReseedBackup`). Candidates: each server's last logical backup of the configured tool, completed,
not discovered (a backup found in the folder is reseeded on request only), `backupUseRefusal` nil, artifact
present or, for the last backup of a server removed by `backup-archive-remove-original`, fetchable from the archive.
This is the set the default reseed could restore before; the explicit-ID reseed restores any record and is unchanged.

None qualifies: the request returns `errNoReseedBackup` and WARN0392 stays open on the server, saying why for each
candidate and that nothing was stopped, restored or changed.

The chosen backup travels in the job payload (`backup_path`, `selected_backup_id`, `selected_backup_source`).
`ProcessReseedLogical` restores that backup or refuses: it re-checks, at its start and before anything is stopped,
that the record is still the last of its server, still usable, its artifact the one chosen and present, and the
primary still serves it. It never falls back to another artifact when the choice carries an identity, and it reads
the position from the chosen backup's own record, not the primary's.

Not subject to the check (unchanged): point-in-time restore (it replays the archived binary logs, not the
primary's), a `backup-load-script` (the script seeds the replica), the staging standalone (it does not replicate
from the primary), the explicit-ID, from-path and restic-snapshot reseeds.

### Physical (`JobReseedPhysicalBackup`)

The file the request resolves (as before: the backup server's folder, else the primary's) is bound to its record
(`reseedablePhysicalBackup`): the server's last physical backup of the tool, completed, `Dest` equal to the file
(encryption suffixes ignored), a binary log position recorded. The position is then checked against the primary.

Order, which differs from the logical path: the resolution of the file runs first, unchanged, and can already
fetch the server's last backup back from the archive (`backup-archive-remove-original`) or remove a backup cookie
whose file is missing. The coverage check comes next and precedes everything else the request does: the wait
cookies are deleted, the reseed is armed (`TrySetInReseedBackup`), the job is inserted, the channels are stopped
and repointed, and the restore. A refusal therefore leaves the wait cookies, the reseed state, the jobs and the
channels as found (`TestJobReseedPhysicalBackup_RefusesBeforeCookiesAndChannels`); it does not undo a fetch or a
false-cookie removal the selection made. Moving the check before the resolution would need the resolution split
in two (where is the file, then fetch or clean); it was not done: it would touch behaviour outside #2398.

Refused when the record is missing, running, of another tool, for another file, without a position, or not
servable. The file is passed to the job as `backup_path` and the job re-checks as above. No re-selection among
other physical backups: the check applies to the file the default reseed would send.

Compatibility effect of the own-server_id rule on this path: it reads the target's `server_id` through the target's
database connection, at the request and again at the job. When the target cannot answer then (a stopped or crashed
database, a connection that is not usable), the verdict is unknown and the request is refused, where before it was
not judged on that point. Whether reseeding a stopped target by the physical method is a supported use was not
examined, and no fallback (a last known `server_id`, for example) was implemented: the monitor's `ServerID` is a
placeholder until the first refresh, so a fallback needs its own design decision. The callers that reach this
check are the API, the rejoin (`autorejoin-physical-backup`) and the waiting-reseed trigger (WARN0112); how often
the last two retry a refused request was not examined.

### WARN0111

`HasValidBackup` sets or deletes WARN0111 on each evaluation (an evaluation that does neither is read as
"resolved" by the monitor after the carry-over of the other ticks, and runs the waiting reseeds):

| Situation | WARN0111 |
|---|---|
| a candidate qualifies | closed |
| candidates read, none qualifies | open, with why |
| coverage could not be read (primary or position unreadable) | the previous "servable" answer of the same primary is kept for 2 consecutive evaluations, then open, "could not tell" |
| the primary changed | nothing retained: re-evaluated |

`isValidBackup` (API) keeps its meaning "logical or physical backup", its logical half being the above.
WARN0112 (physical) is unchanged: cookie-based.

## The coverage rule

A go/no-go on retention only. It does not prove that the restore or the replication will succeed.

MariaDB, replica pointed by GTID (`evaluateReseedCoverage`, `mariadbReseedCoverage`), with the backup's recorded
GTID position:

- lower bound: the position of the primary's oldest binary log (`BINLOG_GTID_POS(file, 4)`, through
  `dbhelper.BinlogGtidPosChecked`, which keeps NULL apart from the empty position); the backup must be at or past
  it in every domain it names;
- history and upper bound: the primary's `gtid_binlog_state` (a superset of `gtid_binlog_pos`: the last sequence of
  every domain and server_id pair) must hold the backup's pair with a sequence at least the backup's; a pair the
  primary lacks in a domain it has is refused as another history, a domain it lacks is unknown.

MySQL / Percona with GTID, both must hold (`dbhelper.GtidPurgedSubsetOf`, `dbhelper.GtidSetInExecuted`):

- the primary purged nothing the backup lacks: `GTID_SUBSET(@@GLOBAL.gtid_purged, backup set)`;
- the backup holds nothing the primary never executed: `GTID_SUBSET(backup set, @@GLOBAL.gtid_executed)`. A backup
  ahead of the primary, or on another history, makes the primary answer error 1236 ("the replica has more GTIDs
  than the source"); the purge check alone accepted it.

No GTID (a replica pointed by file and position): the position is comparable only when the backup was taken from the
primary itself. A binary log file name belongs to the server that wrote it; the same name on two servers is two
unrelated files, so a position recorded from another server is unknown whatever its name looks like (the earlier
check compared the file name with the primary's oldest one and accepted it). From the primary itself the file must
be in its `SHOW BINARY LOGS` (`dbhelper.ListBinaryLogs`) and the position within the file's size; before the first
file it is purged, after the last it is ahead, absent from a gap or under another name base it is unknown.

Established versus unknown: covered means the primary is known to hold the position and the position is on the
primary's own history. A position that cannot be related to the primary (another server's file position, a domain the
primary never had, an unreadable answer) is unknown and refuses the reseed, with the reason.

NULL, empty and malformed positions are never "covered": the verdict is unknown. `mariadbGtidCovers` and
`dbhelper.BinlogGtidPos` (backup verification) are not changed: they fail open by design.

Why the state and not the position: `gtid_binlog_pos` names the last GTID of each domain, which after a failover is the
new primary's. The former primary's events, which a replica's position is made of (backup B of the issue,
`0-15733912-6`, against a primary whose position is `0-10141662-8` and whose state is `0-15733912-7,0-10141662-8`),
are visible only in `gtid_binlog_state`. With the position as the bound the newer backup, the one that should be
chosen, would be refused as not on the primary's history (`TestMariadbReseedCoverage_StateNotPositionIsTheUpperBound`).
No false accept of the state over the position was found; this is source reading, not a measured result.

A file position on the same server is not proof either: after `RESET MASTER`, or a rebuild of the server under the same
name, the primary reuses `binlog.000001...` for other content, and the backup record holds no server uuid and no log
creation time to tell the two apart. That case is accepted and cannot be established from what is recorded (pinned in
`TestPositionalCoverage` as a documented limit). GTID replicas are not affected: their sets name the history.

The MariaDB rule is read from the 11.8 source (`sql/sql_repl.cc`: `contains_all_slave_gtid`,
`check_slave_start_position`); it has not been compared with a live server except by the named regtest.

### The replica's own transactions (MariaDB GTID replicas, #2398)

What the primary retains is not enough. A MariaDB replica's IO thread does not queue an event that carries its own
`server_id` (`sql/slave.cc`, `queue_event`, MariaDB 11.8.10; the exceptions are `replicate_same_server_id`, which the
server refuses together with `log_slave_updates`, and the semisync-and-strict-mode `do_accept_own_server_id`). When the
target authored transactions that sit in the primary's binary log after the backup's position (a former primary,
written to after the backup, then replaced), restoring the backup and replicating from its position loses them
silently: the primary sends them, the replica discards them, the threads stay healthy and `gtid_slave_pos` moves past
them. Observed by `testReseedCoverageAfterFailover` on a disposable cluster (rows 21 and 22 and a marker written on db2
after its backup B: in db1's binary log, absent on db2 after B was restored, while db1's later rows arrived).
MariaDB behaviour that predates the change: it affects whichever candidate is chosen, and the issue's own example
(B is db2's backup `0-15733912-6`, the primary's state holds `0-15733912-7`) is such a case for db2.

The rule (`mariadbOwnEventsCoverage`, applied by `evaluateReseedCoverageFor` after the retention check): for each domain in
which the primary's `gtid_binlog_state` holds an entry of the target's own `server_id` with sequence S, the backup's
position in that domain must be at or past S. Otherwise the candidate is **not covered** (it names the sequence and
says what to do: a backup taken after them, on the primary for instance). It is **unknown**, which refuses too, when:

- the target's `server_id` cannot be read (no connection, NULL, 0, not an unsigned 32-bit number): it is read live,
  `SELECT @@GLOBAL.server_id` through `dbhelper.ServerIDContext`, once per evaluation and again by the job. The
  monitor's `ServerID` is a placeholder until the first refresh and is never used;
- the target authored in a domain the backup's position has no entry for (whether the backup holds those
  transactions cannot be told);
- the state or the position is empty or malformed (any entry that is not three numbers, a `server_id` past 32 bits).

The parser keeps every `(domain, server_id)` entry; the answer does not depend on the order of the state. A backup that
passes says only that no transaction of the target is known to be lost: it is not proof that the backup holds the data,
which is the position the backup recorded, taken as recorded.

Assumption: sequence order. Within a domain the primary allocates a sequence number from one counter that a
replicated GTID raises (`sql/rpl_gtid.cc`, `update_with_next_gtid` and `update`), so sequence numbers rise along the
binary log across servers and "after the backup in the log" is taken to mean "above its sequence". The rule compares
sequence numbers, never positions in the log.

Source-derived counterexample (not reproduced at runtime): the server enforces that order only when
`gtid_strict_mode` is ON. It is OFF by default (`sql/sys_vars.cc`, `Sys_gtid_strict_mode`, `DEFAULT(FALSE)`), and
`rpl_binlog_state::update` accepts a GTID whose sequence is lower than the domain's last one when the flag is off
(`sql/rpl_gtid.cc`; the caller in `sql/log.cc` passes `opt_gtid_strict_mode`). With it OFF the primary's binary log can
hold, in this order, `0-1-100` and then `0-2-50` authored by the target (server_id 2: a split-brain merge, or a
`gtid_seq_no` set by hand). The state is `0-1-100,0-2-50`; for a backup of the primary at `0-1-100` the rule compares
50 with 100 and answers covered, although the target's transaction follows the backup's position in the log and the
target would discard it. The same state answers not covered for a backup at `0-1-40`, which is right. Such a history
cannot be told from the state. The rule can also refuse a backup that would have been fine. `gtid_strict_mode` ON
(strictly increasing sequence per domain in every binary log) removes the counterexample. The unit and runtime tests
below used servers with it OFF and did not exercise an out-of-order history, so the named test passing does not cover
this case. The rule does not read `gtid_strict_mode`; making a non-strict server "unknown" would refuse most reseeds of
a former primary on a default installation, and was not done: it is a design decision.

Validation status of the rule, by path:

- MariaDB GTID replica, logical reseed: unit-tested (mutation-checked) and run once by the named regtest on a
  disposable MariaDB 11.8.10 cluster, patched and unpatched (see Tests). Runtime-validated for the scenario of that
  test only: gtid_strict_mode OFF, one domain, no out-of-order history.
- Physical reseed: the same predicate through `checkPhysicalReseedBackup` and
  `recheckSelectedPhysicalReseedBackup`; unit-tested only, never run against a cluster. That a restored physical
  backup is subject to the same discard follows from the IO thread's behaviour, which does not depend on the backup
  type; it was not observed.
- MySQL and Percona: the rule is not applied (`reseedTargetFor` returns an empty target for a replica that is not a
  MariaDB GTID replica). The MySQL 8.4 source holds the same kind of condition in the replica IO thread
  (`sql/rpl_replica.cc`, `queue_event`: an event whose server_id is the replica's own is not written to the relay log
  unless `replicate_same_server_id`); the consequence for repman's MySQL and Percona paths, where the GTID set
  difference decides what is sent, was neither examined nor run. Do not read the absence of the rule there as
  evidence that the problem does not exist.
- Other MariaDB versions than 11.8.10: not examined.

Not applied: to WARN0111 (below), to MySQL and Percona replicas (above), and to positional (non-GTID) backups
(for those, the existing positional rule accepts only a backup taken from the primary itself). WARN0111 is a cluster-level warning (is there a backup that can
seed a replica of the primary) and does not read any replica; a backup that is unsafe for one replica does not open
it, and the request for that replica is refused on its own (WARN0392, with the reason). The physical path shares the
check (`checkPhysicalReseedBackup`, `recheckSelectedPhysicalReseedBackup`): a physical backup's position is the tool's
"GTID of the last change" log line, applied by the restore as the replica's GTID state; unit-tested only.

Compatibility: more refusals, for a former primary reseeded from its own older backup, which silently lost data
before. A fresh backup taken on the current primary resolves it. The request and the job both read the target's
`server_id` themselves, and the job judges against the primary it reads, not the request's.

## What can change under the check

- **A physical backup starting.** `JobBackupPhysicalWithOptions` sets the in-backup state and the server's progress,
  opens (truncates, or renames to `.old`) its file, and only then replaces `LastBackupMeta.Physical`. For that while
  the completed record on file describes a file being rewritten, and nothing about a reseed takes a backup slot.
  `reseedablePhysicalBackup` refuses while the source server has a physical backup in progress (its progress is a
  per-server `sync.Map` entry, set before the file is touched and ended with the backup), reads the record, looks
  again, and refuses if the record changed in between. The same check runs at the request and in the job. A logical
  candidate is rejected while a logical backup of its server runs. Residual: a backup that starts after the job's
  check, while the file is being sent, is not stopped (it was not before either).
- **The chosen logical artifact.** The job restores the path the request chose or refuses: the fingerprint check
  (`backupFileLocked`, the file against what was recorded when it was written) runs again where the job takes the
  path, and a changed or missing file is a refusal, never another backup. A fingerprint is a stat, not a lock: the
  file can change after it, and a backup recorded without a fingerprint is not checked.
- **The primary.** One evaluation reads one server: the probe and the identity a file position is compared with are
  the same `*ServerMonitor`, passed down (`coverageOfBackup(probe, primary, target, meta)`). A request refuses when
  the cluster's primary is no longer the one it evaluated, before it changes anything. The job takes the primary once,
  at its start, for the re-check and for the refusal it records. A purge or failover during a long restore is not
  covered.
- **The state a job's refusal leaves.** WARN0392 of a refusal that changed nothing is closed when a backup that can
  seed a replica exists. A refusal by the job is not: its replica's replication was stopped by the request
  (WARN0252) and a valid backup elsewhere does not start it. It is closed when that link runs again, when a request of
  the same kind passes the check, or when the primary changes. No retry is added.
- **The monitor's tick.** WARN0111 is evaluated in a goroutine the tick waits on, and a statement to a primary that
  accepted the connection and does not answer waits for the connection's read timeout (`db-servers-read-timeout`,
  3600 s by default). The reads of one evaluation share one deadline (`reseedCoverageBudget`, 5 s) through context-aware
  `dbhelper` statements: the driver drops the connection at the deadline, an unread answer is unknown, and the
  retention of the previous verdict applies. The candidate screen of the tick does not fingerprint files (a stat or
  walk, in the bucket a sync and a listing), only the in-memory change record and a stat; the request that chooses
  does. A changed file can therefore keep WARN0111 closed until a request refuses it.

## Channels (law T27)

The change adds no replication statement and changes none. It adds refusals before the existing ones.

| Path | Stopped / reset / repointed / started today | After a request-time refusal | If the job-time re-check refuses |
|---|---|---|---|
| logical, mysqldump, one channel | request: STOP, `RESET SLAVE` (no ALL), WARN0252; job: STOP all, reset, load, point, START managed | nothing | the request's STOP and `RESET SLAVE` have run; nothing is loaded; the channel stays stopped (WARN0252) |
| logical, mysqldump 2+ channels, mydumper | job: STOP channels (mydumper: managed only), load, point, START managed, extras stay stopped | nothing | nothing yet |
| logical dump that starts replication itself | its footer START runs inside the load | n/a | not re-checkable: the check precedes the load |
| physical | request: STOP all, repoint to the primary; job: stream, restore, restart managed | nothing (validation precedes the wait-cookie deletes) | the channels were already stopped and repointed by the request; nothing is sent; the reseed is released |
| PITR, explicit-ID, rejoin-selected backups, multi-source extras | unchanged | unchanged | unchanged |

Two windows remain: the primary can purge between the job's re-check and the first byte restored, and during a
long restore; nothing re-checks before the channel is positioned after the load.

## Compatibility to review

- Replicas pointed by file and position (no GTID): the default reseed now accepts only a backup taken from the
  primary itself. A backup taken on a replica (or on a former primary) is refused as "cannot be compared", where it
  used to be restored. Taking a backup on the primary, or using GTID replication, lifts it. The explicit-ID and
  from-path reseeds are unchanged.
- A default reseed that used to proceed with a logical backup without a usable recorded position, a discovered
  backup, or a backup of another tool, is now refused.
- Physical backups with no recorded position (taken before positions were recorded, or when the tool's position
  was not received) are no longer sent by the default physical reseed; an explicit path reseed is unchanged.
- The rejoin methods that call the default reseed (`autorejoin-logical-backup`, `autorejoin-physical-backup`) get
  the same refusal; the rejoin backup selector (WARN0190/WARN0191) is not changed.
- A former primary reseeded from a backup older than the transactions it authored itself, which the primary's binary
  logs still hold, is now refused with the reason (MariaDB GTID replicas); it used to be restored and lost them. A
  backup taken on the primary after those transactions lifts it. The issue's own example is such a case for the
  failed server.
- Physical reseed of a target whose database cannot be reached at the request is refused as unknown (see the
  physical section above); not applied to MySQL and Percona.
- WARN0111 no longer follows the cookie: a cluster whose logical backups record no position keeps it open, and
  the waiting-reseed trigger (its resolved edge) fires only when a backup qualifies.

## Open against the development laws

Work in progress, listed so a review does not have to find them:

- T14: no configuration key disables the check. The default reseed always judges the backup against the current
  primary and refuses when it cannot be served. A key (default on) is a design decision for the review; the check
  was not made switchable here.
- T6 and T8: the user documentation on docs.signal18.io is not written, and the GUI surface of the refusal
  (WARN0392 and the reason it carries) was not verified.
- T13: the named regtests ran once per build on a disposable MariaDB cluster. The results belong in the PR when it
  is opened; the labels of the regtest were edited after those runs (see Tests: the assertions are unchanged, the
  runs were not repeated).
- Not examined: the physical path at runtime, MySQL and Percona, other MariaDB versions, `gtid_strict_mode` OFF with
  an out-of-order history (all above).

## Tests

- Unit: `cluster/reseed_coverage_test.go` (verdicts, candidate order and rejection, refusal before any change,
  WARN0111 transitions, physical binding), `cluster/reseed_coverage_concurrency_test.go` (a physical backup starting
  at each point of the check, the chosen artifact changed or gone through `ProcessReseedLogical`, a failover during the
  evaluation for both requests, the job's refusal outliving a valid backup, an unresponsive primary against a real
  protocol endpoint, the `dbhelper` statements), `regtest/test_reseed_coverage_failover_test.go`.
- Unit, the own-server_id rule: `cluster/reseed_own_events_test.go` (the observed B refused, a backup taken after the
  target's transactions accepted, an unsafe candidate rejected on its own verdict and skipped when a safe one is older,
  a different target, unknown identity / state / domain, several domains, WARN0111 not judged per replica, the job's
  own read of the identity and of the primary, the physical path, the `dbhelper` statement). Mutation-checked.
- Named regtest `testReseedCoverageAfterFailover` (disposable MariaDB cluster only; not in ALL): failover db2 to
  db1 with an old backup in db1's folder and a newer one from db2, purge past the old one. Phase 1: the reseed of db2
  is refused (B is retained, but db2 wrote after it); phase 2: db1 takes a backup, the reseed restores it, and all rows
  and markers are on both servers.
- Labels of the named tests: `[observable]` checks are facts of the servers or of the request's answer;
  `[patch-specific]` checks read what only the patched build records (the job payload's `selected_backup_id`, the
  reason text, WARN0392, the in-memory reseed state, the job table). On an unpatched build they fail for that reason
  alone. The phase-2 data checks of `testReseedCoverageAfterFailover` pass on an unpatched build too (backup C is a
  complete copy from the primary); only phase 1 tells the builds apart.
- Named regtest `testReseedCoverageRefusal` (same guards, its own fresh fixture, no failover and no restore): the
  primary purges past its only backup; the request is refused with nothing touched (counters, channel, position, rows,
  no job, WARN0392).
