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

None qualifies: the request returns `errNoReseedBackup` and WARN0392 is raised on the server, saying why for each
candidate and that nothing was stopped, restored or changed. It is the last refusal, not the current validity of the
backups: see "The state a refusal leaves" below for what closes it.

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
check are the API, the rejoin (`autorejoin-physical-backup`) and the waiting-reseed trigger (WARN0112). Source-read:
the rejoin does not retry, it records a refusal as a successful one-shot rejoin (see Compatibility); the waiting-reseed
trigger runs on the resolved edge of WARN0111 or WARN0112 for the servers that hold a wait cookie, which a refused
request leaves as it was.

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

After those checks pass, the oldest log's list suffices only if it names every backup domain. For each missing
domain, inspect at most three binary logs, oldest first. In a later log, a GTID list that names the domain settles
it: the backup must reach the highest sequence listed there, or the answer is unknown. For domains not named in
that log's list, `dbhelper.FirstBinlogGTIDs` reads at most 10 events per log (60 if the primary's state names more
than one domain). Compare the first retained transaction of that domain with the highest sequence recorded for
the domain in the backup:

| First retained transaction | Earlier than the backup | Equal sequence | Later than the backup |
| --- | --- | --- | --- |
| Same server ID | Covered | Covered | Unknown (even one sequence later) |
| Different server ID | Covered | Unknown | Not covered |

A later first transaction of a different server means a replica resuming from the backup would not receive that
transaction. A numerical gap does not prove transaction loss. Unreadable or missing evidence is unknown; a
confirmed refusal takes precedence over unknown. The extra readings are cached per evaluation and share its
five-second deadline. This never reverses an earlier refusal or changes WARN0111's retention of an unknown result.

The conservative check can refuse an otherwise usable backup when its position immediately precedes the first
retained transaction, when a numbering gap results from a replication filter or a hand-set sequence, or when the
history of one of its domains cannot be established within the bounded inspection, for example because the domain
first appears late in the binary logs or not within the three oldest. The last case mainly affects primaries with
several GTID domains: a domain that becomes active later than the others can first appear beyond the inspected logs,
and a single unestablished domain prevents a covered verdict for the whole backup. On MariaDB before 10.5.2, a
monitoring user without `REPLICATION SLAVE` cannot read `SHOW BINLOG EVENTS`: the verdict is unknown whenever the
check needs that reading.

A new qualifying backup normally resolves refusals caused by an adjacent GTID position or an unverified sequence gap.
For a domain whose history cannot be established within the bounded inspection, taking a new backup does not
necessarily resolve the refusal. Coverage remains unknown until sufficient GTID evidence becomes available within the
inspection limits, for example following binary log rotation or retention. Where the required monitoring privilege is
missing, that privilege must be granted.

The check still cannot distinguish reused sequence numbers; it does not check domains absent from the backup
or reconstruct transactions the primary did not log because it does not log replicated transactions.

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
`TestPositionalCoverage` as a documented limit). A reset also affects MariaDB GTID replicas: a new log can
start with an empty list even when the primary no longer holds the transactions between the backup and that log.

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

Source-derived counterexample, reproduced once on an engineered fixture and not observed in a natural failover: the
server enforces that order only when
`gtid_strict_mode` is ON. It is OFF by default (`sql/sys_vars.cc`, `Sys_gtid_strict_mode`, `DEFAULT(FALSE)`), and
`rpl_binlog_state::update` accepts a GTID whose sequence is lower than the domain's last one when the flag is off
(`sql/rpl_gtid.cc`; the caller in `sql/log.cc` passes `opt_gtid_strict_mode`). With it OFF the primary's binary log can
hold, in this order, `0-1-100` and then `0-2-50` authored by the target (server_id 2: a split-brain merge, or a
`gtid_seq_no` set by hand). The state is `0-1-100,0-2-50`; for a backup of the primary at `0-1-100` the rule compares
50 with 100 and answers covered, although the target's transaction follows the backup's position in the log and the
target would discard it. The same state answers not covered for a backup at `0-1-40`, which is right. Such a history
cannot be told from the state. The rule can also refuse a backup that would have been fine. `gtid_strict_mode` ON
(strictly increasing sequence per domain in every binary log) removes the counterexample. The unit tests and the
named regtests below used servers with it OFF and did not exercise an out-of-order history, so they passing does not
cover this case. A separate test-only probe (not in this commit) ran once, on a disposable MariaDB 11.8.10 cluster, on
one build: the base `08447cc` plus a patch whose tree equals `c910b776` plus the probe and its registration (compared
by tree; not a build of `c910b776` itself), with no baseline run of the probe. It did not include the WARN0392
correction described below. It wrote marker rows on the primary with a session `server_id` set to the target's and a
lower `gtid_seq_no`, which simulates events attributed to the target and is not a transaction it authored. Its ordered
control was refused; the out-of-order request was accepted, the restore completed and those markers were absent on the
target. A natural former-primary failover with an out-of-order history was not observed.
The rule does not read `gtid_strict_mode`; making a non-strict server "unknown" would refuse most reseeds of
a former primary on a default installation, and was not done: it is a design decision.

Validation status of the rule, by path:

- MariaDB GTID replica, logical reseed: unit-tested (mutation-checked) and run once by the named regtest on a
  disposable MariaDB 11.8.10 cluster, patched and unpatched (see Tests). Runtime-validated for the scenario of that
  test only: gtid_strict_mode OFF, one domain, no out-of-order history.
- Physical reseed: the same predicate through `checkPhysicalReseedBackup` and
  `recheckSelectedPhysicalReseedBackup`. Run at runtime once per build, by a named test that is not in this commit
  (baseline: the PR base `08447cc` plus the test code; patched: `c910b776` plus the same test code, before the
  WARN0392 correction described below), for the request-time retention refusal only: the
  primary's logs purged past the only physical backup; the baseline accepted the request, the job completed a partial
  restore and the replica stopped with error 1236; the patched build refused before any change. The own-server_id
  rule on the physical path and the job-time re-check were not run at runtime (unit tests only). That a restored
  physical backup is subject to the same discard follows from the IO thread's behaviour, which does not depend on the
  backup type; it was not observed.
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
it, and the request for that replica is refused on its own (WARN0392, with the reason), which a WARN0111 evaluation
does not close. The physical path shares the
check (`checkPhysicalReseedBackup`, `recheckSelectedPhysicalReseedBackup`): a physical backup's position is the tool's
"GTID of the last change" log line, applied by the restore as the replica's GTID state; the request-time retention
refusal ran at runtime once (see above), the rest is unit-tested.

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
- **The state a refusal leaves.** WARN0392 is the last refusal on the server: it says what the last request was told,
  not whether that request would be refused now. It is closed when a request of the same kind passes the check and
  takes the replica's reseed state (the point where the refusal is cleared, before any restore starts: nothing is
  claimed about the restore or the replication that follows), when the primary changes, and, for a logical refusal
  that changed nothing and that the primary's retention alone explained, when a backup that can seed a replica of the
  primary exists (WARN0111 closed; the next request looks again). A logical refusal on the replica's own transactions
  (the own-server_id rule, which includes an identity that could not be read) is not closed by that last condition:
  WARN0111 does not evaluate the rule, so finding a backup servable says nothing about that replica, and the same
  request would be refused again. A refusal by the job is not closed by it either. How a job's logical refusal is
  tracked depends on what the request did, which the request tells the job in the payload
  (`request_stop_attempted`). Only a mysqldump request with at most one native channel (none included) attempts to
  stop the link and reset its positions, and records the managed channel as WARN0252; it records it whether or not
  the statements succeeded (a failed one is logged and the request goes on), so the request knows the attempt, not
  the state of the link. The refusal of such a request says so ("attempted to stop and reset replication of the
  server and recorded the link (WARN0252); a failed statement is only logged, so the link may be stopped, running or
  absent; the job does not start it again"). It is tracked by the record: once published while the
  WARN0252 list is not empty, it ends when the list is empty (a link seen running again, or gone from the server's
  status), and a valid backup elsewhere does not end it. Any record in the list counts, including one of another
  channel that another operation left, so it can outlive its own link. The refresh drops the record of a channel that
  runs or is absent two monitoring ticks after the request, which can be before the job refuses (the job is
  dispatched on a tick and re-checks against the primary first) or between its refusal and the first tick that
  publishes it. A refusal whose list is already empty at its first look is therefore published, never dropped
  unseen, and kept as a refusal without a record: it then follows the rule below, ends with a logical request that
  passes the check, the primary changing or no primary, and is not looked at again when the link changes. The list
  cannot tell a link the operator started in that interval from one that never stopped, so such a refusal can
  stay after what it explained is over. For a request that did not attempt it (mydumper,
  mysqldump with two or more channels) the refusal says so ("did not stop or reset replication of the server and
  the job refused before doing so: a link that is not running was not stopped by this reseed") and is not judged by
  the WARN0252 list at all: a record in it is another operation's, and neither changes the text nor ends the
  refusal. It follows the physical rule below: it is kept until a logical request passes the check, the primary
  changes or there is no primary. Nothing else is looked at, so it can be stale: an operator action, a changed link
  or a new backup does not show that the refused request would pass now (nor that it would be refused again; the
  cluster's verdict does not evaluate what the job may have refused, such as the replica's own transactions). The
  absence of the marker means the request did not attempt it: a payload that names a selected backup is written only
  by the request that chose it, in the same call that decides the marker (`JobReseedLogicalBackupPrepare`, in memory
  only: no jobs-table row), and a job runs only for a server that request armed in the running process
  (`IsReseeding` is not restored at start); a payload kept in `serverstate.json` across a restart arms nothing, and the
  next request replaces it. A physical job
  refusal is not tracked either: the physical request records what it stopped or repointed as link changes of the server (WARN0352; a WARN0252 only when an earlier
  reseed left one), which say nothing of this reseed, so the refusal is kept until a physical request passes the
  check, the primary changes or there is no primary. It is not looked at again when the operator starts the link (that does not show
  that the refused request would pass), and stays until one of those; a later refusal of either kind replaces it (the server keeps one). The message says that the request
  may already have stopped or repointed replication (a failed stop is logged and the request goes on) and that the
  job does not start it again; it names no warning. No retry is added. Limits, source-read: a refusal that is kept is not evaluated again, so it can be stale: a
  backup taken since, or a change of the replica, does not close it, and neither does an explicit-ID reseed. A request
  of the same kind closes it only when it reaches that point: a request that is refused again does not close it (it
  records its own refusal, or leaves the previous one), nor one that fails before that point (a backup tool version
  refusal, a server already reseeding). The refusals of the request's file verification and of an archive fetch, which
  WARN0111 does not evaluate either, are still closed by a servable verdict, as is a refusal explained by an
  unreadable primary while WARN0111 keeps its previous verdict (`logicalBackupUnknownRetained`). The refusal is stored
  and cleared without a lock around the load and the store (`atomic.Value`), so a refusal recorded in the same instant
  as a clear can be lost.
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
| logical, mysqldump, at most one channel | request: attempts STOP and `RESET SLAVE` (no ALL), records WARN0252 whether or not they succeeded (a failure is logged); job: STOP all, reset, load, point, START managed | nothing | the request's attempt has been made, so the link may be stopped (and its positions reset), running or absent; nothing is loaded; WARN0392 says so and is tracked by the WARN0252 record |
| logical, mysqldump 2+ channels, mydumper | job: STOP channels (mydumper: managed only), load, point, START managed, extras stay stopped | nothing | nothing: the request did not stop or reset anything and the job refuses before it stops anything; WARN0392 says so and is not judged by the WARN0252 list (see "The state a refusal leaves") |
| logical dump that starts replication itself | its footer START runs inside the load | n/a | not re-checkable: the check precedes the load |
| physical | request: STOP all, repoint to the primary; job: stream, restore, restart managed | nothing (validation precedes the wait-cookie deletes) | the request may already have stopped or repointed the channels (a failed stop is logged, the request goes on; recorded as link changes, WARN0352); nothing is sent; the reseed is released; WARN0392 stays (see "The state a refusal leaves") |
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
- The default reseed is reached by the rejoin only through `ReseedMasterSST` (`autoseed`, no crash record, a node
  proven fresh, `autorejoin-logical-backup` or `autorejoin-physical-backup`). Source-read, in code this change does
  not touch: a refusal there is logged, the call returns no error and the rejoin is recorded as successful and
  one-shot, so it is not retried until re-armed; the physical call's result is not read. The rejoin backup selector
  (WARN0190/WARN0191) and the old-master flashback restore are not changed.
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
- T13: the named regtests `testReseedCoverageAfterFailover` and `testReseedCoverageRefusal` ran once per build on a
  disposable MariaDB 11.8.10 cluster (baseline: the PR base `08447cc` plus the regtest files; patched: `08447cc` plus
  a patch whose product code and unit tests are identical to `c910b776`, while its documentation text and its regtest
  file differ in labels, messages and a helper signature). The runs were not repeated on `c910b776` after those
  edits (see Tests: the assertions are unchanged). The runs of test-only code that is not in this commit (a replica's
  backup selected, on `c910b776` itself against the base; the physical request-time refusal; the out-of-order probe)
  are reported in the PR description. None of the runtime runs included the WARN0392 correction of this change: it
  is covered by the unit test only.
- Not run at runtime: the own-server_id rule and the job-time re-check on the physical path, a physical backup taken
  on a replica, MySQL and Percona, other MariaDB versions, and a natural failover with `gtid_strict_mode` OFF and an
  out-of-order history (the engineered probe above is not one).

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
  `TestHasValidBackup_OwnEventsRefusalSurvivesClusterVerdict`: a request for db2 is refused on its own transactions
  (second case: on an identity that could not be read); the test checks that the cluster-level verdict (the one
  WARN0111 uses) finds the same backup servable, runs two `HasValidBackup` evaluations with ticks between them, and
  checks that WARN0392 is still open and still gives the reason. It calls `clearReseedRefusal` directly, and sets the
  new primary by hand, to check that the intended clears still close it: it does not run a successful reseed
  request. A refusal that the retention explained is still closed by a servable backup. Unit test only. It was run
  against the unmodified PR product code (`c910b776`) with the test adapted: its two references to the
  `TargetSpecific` fields, which that code does not have, removed. The three cases that depend on the correction
  failed, the retention-only case passed; with the correction all pass. The lifetime of WARN0392 was not observed at
  runtime on either build.
- Unit, the logical job-time refusal (#2398): `cluster/reseed_logical_job_refusal_test.go`, `_request_test.go`, `_timing_test.go` and
  `_cas_test.go` (the request tells the job whether it attempted the stop; the text of a refusal follows what the request did; a
  refusal published while its WARN0252 record stood ends with it; one whose record was gone at its first look is published and kept
  until a logical request passes, the primary changes or there is no primary; the tick's two transitions use compare-and-swap, so
  they leave a newer refusal whose value differs from the one they judged: a statistical test, which fails when the swap is made a
  plain store; a newer refusal with an identical value is not told apart),
  and `TestJobRefusalLifecycleOtherKindsUnchanged` of `cluster/reseed_physical_job_refusal_test.go`, adapted to that rule. The
  clears that load a refusal, judge it and then store an empty value are not covered by those tests.
  Run at runtime once on each of two builds of `330ca8f4` with identical test-only instrumentation (not in this commit): a hook that
  delays the dispatch of the logical job and asserts WARN0075 again while it holds it. A narrower variant of this change failed
  exactly the two checks that cover the publication of a refusal whose record was already gone; the full change passed. The
  ordering was forced, neither build is the unmodified head, and the test's own accounting of whether a restore ran was UNRESOLVED
  for its control and gated phases (the job's record, the refusal text and the replication counters are point-in-time observations
  of it). A refusal of a request that did not attempt the stop (mydumper, mysqldump with two or more channels) is unit-tested only.
- Named regtest `testReseedCoverageAfterFailover` (disposable MariaDB cluster only; not in ALL): failover db2 to
  db1 with an old backup in db1's folder and a newer one from db2, purge past the old one. Phase 1: the reseed of db2
  is refused (B is retained, but db2 wrote after it); phase 2: db1 takes a backup, the reseed restores it, and all rows
  and markers are on both servers.
- Named regtest `testReseedCoverageAfterRebuild` (three-node disposable MariaDB cluster only; not in ALL):
  switchover, direct-dump rebuild of the former primary, and switchover back, with and without a transaction
  replicated after the rebuild. An independent replica is refused the old backup without changing its channel or
  data; a new backup resolves WARN0111 and reseeds that replica. The test checks the empty GTID list, the missing
  transaction and the first retained transaction on the rebuilt primary without attempting an unsafe control restore.
- Labels of the named tests: `[observable]` checks are facts of the servers or of the request's answer;
  `[patch-specific]` checks read what only the patched build records (the job payload's `selected_backup_id`, the
  reason text, WARN0392, the in-memory reseed state, the job table). On an unpatched build they fail for that reason
  alone. The phase-2 data checks of `testReseedCoverageAfterFailover` pass on an unpatched build too (backup C is a
  complete copy from the primary); only phase 1 tells the builds apart.
- Named regtest `testReseedCoverageRefusal` (same guards, its own fresh fixture, no failover and no restore): the
  primary purges past its only backup; the request is refused with nothing touched (counters, channel, position, rows,
  no job, WARN0392).
