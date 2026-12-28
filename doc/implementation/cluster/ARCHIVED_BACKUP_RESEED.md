# Reseed from a logical backup kept only in its restic archive (#2398 follow-up)

`POST /api/clusters/{c}/servers/{s}/actions/reseed/backup/{backupID}` reseeds a replica from the
logical backup the operator chose. A backup whose original was removed after its archive push
(`backup-archive-remove-original`, `OriginalRemoved`) lives only in its snapshot. Its `Dest` may now
belong to a newer backup of the same source, so it is never fetched there.

Scope: mysqldump (single file and splitdump) and mydumper, from the attached **restic** archive.
Encrypted artifacts (`.enc`, `.tar.enc` with their `.hmac` sidecar) are supported by reuse of the
restore's own decryption. Physical backups, archive plugins' archives and the default (unselected)
reseed are outside it.

## Flow

Request (`Cluster.ReseedFromBackupID` → `reseedFromArchivedBackup`), before the replica is touched:

1. The existing refusals, unchanged: `backupUseRefusal`, `registeredReseedRefusal` (a failed
   verification of a registered backup, `backup-verification-registered-proven`), not completed, no
   position, primary, a backup running. `backupFileLocked` is not run for an archived record: it
   looks up the newest record of the path, which another backup may own.
2. `archiveStageRefusal`: a restic archive attached, a snapshot of it in the record's `ArchiveRefs`,
   and for an encrypted backup an artifact name `.enc`, the supported encryption and integrity
   formats (`openssl` / `hmac-sha256-v1`).
3. Coverage of the **recorded** position by the primary (`coverageOfBackup`, the PR #2663 rule),
   before anything is fetched. Unknown or not covered refuses.
4. `stageArchivedBackup`, in a work directory `.archive-restore-stage-*` of the source's backup
   directory (the scheduled push excludes `.archive-restore-*`), one at a time per server:
   - the snapshot lists the artifact (the integrity sidecar of an encrypted one, and the account
     sidecar of a single dump that has one), and the files it lists add up to the record's `Size`
     and `FileCount` (**not for an encrypted artifact**: the record measures the dump before it
     was encrypted, so the HMAC and the decryption are its check);
   - the record file of the backup read in the snapshot (`<tool>.<id>.meta.json`, else
     `<tool>.meta.json`) names the same id, tool, source, destination, position and format flags as
     the catalogue;
   - free space, then the fetch into the work directory (never `Dest`);
   - the staged copy is checked (an encrypted one is decrypted by `openRestoreArtifactStream` or,
     for a `.tar.enc` folder, `resolveRestoreArtifactPath` into a private temporary folder that goes
     when the check ends; the HMAC is verified before any plaintext is read, with the cluster's
     current and historical database passwords; no password that opens it refuses): mysqldump, the dump's footer and its position (file, position **and
     GTID**, read with `splitdump.ClassifyStream`, the reader the restore uses); splitdump, the
     manifest and its metadata; mydumper, `inspectDiscoveredFolder` (a finished metadata and a table
     file) and the position `JobMyLoaderParseMeta`, the parser the job uses, reads. Every part of the
     recorded position must be in the copy and equal;
   - a digest of every file name, size, time and mode of the staged artifact and of its sidecars (a
     folder's own stat does not change when a file in it does).
5. Coverage again, of the position the copy holds, and `primaryUnchanged`.
6. The prepare (`JobReseedLogicalBackupFromPathPrepare`) with the staged path and the payload keys
   `staged_backup_*`. These are not `selected_backup_id`: the default reseed's job recheck requires
   the backup to be the last of its source.

Job (`ProcessReseedLogical`): `recheckStagedArchiveBackup` repeats what can change: the source, the
snapshot reference, destination, completeness and position of the record, the existing refusals, the
work directory and the digest of its files, and the coverage, read now with the target's `server_id`.
It returns the chosen record, which the restore uses instead of the server's last backup's metadata
(`matchLogicalReseedBackupMeta` matches by `Dest`). The staged path is the restore's, with no
fallback to a discovered or last backup. The work directory is removed when the job ends, on every exit:
the job reads its staged selection before its first refusal, so a job refused early (no primary, the replica
no longer armed, super read-only, a ColumnStore replica, a source no longer monitored) removes its copy too.

## What the checks establish

| | |
|---|---|
| The catalogue points the id to a snapshot | `ArchiveRefs` of the record, as recorded |
| The artifact and metadata are consistent | the record read in the snapshot, the listing, and the copy's own position agree with the catalogue |
| The fetched copy passed an integrity read | footer or manifest or finished metadata; **not** a test restore |
| The fetched copy was test-restored | **no**; a reseed never runs a test restore |
| The artifact is the one the backup run wrote for that id | **evidence only**: no digest of a logical backup is recorded. The reseed does not refuse an old backup for lacking one; it refuses what contradicts the record (id, tool, source, destination, position, format, size and file count) or is unreadable |
| The copy a verification read is the copy a later reseed fetches | **compared at the request** (`associateStagedCopy`): when the backup's last archive verification passed for the same archive, snapshot and artifact, the reseed compares the SHA-256 of the files it fetched with the one the verification read (`archiveVerification.archive.sha256`). A copy with as many files and bytes as the verification recorded and another digest refuses the reseed, whatever the recorded tool and sidecars (the behaviour before). A copy with another file count or another total size refuses it when the result's scope (the artifact, its tool and its sidecars) is the one fetched; over another scope the verification may have read other files, and nothing is established. The refusal states that the fetched files and the verification record do not match, not which of them is wrong, and no other backup is taken in its place. A missing, failed, running, skipped or other-snapshot result, a result of another artifact, a result without a digest or without a file count, or a copy that cannot be read for the comparison, does not refuse (no gate), whatever the count and the size of the copy; the log says which it found. A result that recorded no total size does not refuse either when the staged count or size differs from the recorded one (`size` is `omitempty`: a zero size and an absent one are the same record); when the recorded and the staged count and size are equal, zero included, another digest refuses, as before. A match says these files are the files that passed, never that they are the original: the record holds no digest of the original |

Evidence that is missing refuses the request. Cases the checks cannot tell apart: a replacement of the
same size and position, and two dumps at the same position with the same GTID. The snapshot is not an
atomic capture (restic scans a live directory); the record and artifact are observed in the same
snapshot.

## What holds for an archive-only backup and what for a local one chosen by id

`ReseedFromBackupID` takes two routes. A record whose original was removed (`OriginalRemoved`) goes to `reseedFromArchivedBackup`
(this document). Any other record goes to `JobReseedLogicalBackupFromPathWithOptions` with the record's `Dest`, as before this change.
The guarantees below were read from the source (`ProcessReseedLogical` and its callees), not assumed; only the generation row is common.

| | archive-only (staged) | local, chosen by id |
|---|---|---|
| what the request carries to the job | the staged selection (`staged_backup_*`: id, tool, source, snapshot, destination, position, the digest of the staged files) | the path (`backup_path`) of the record's `Dest`; no `selected_backup_id`, so the job's `recheckSelectedReseedBackup` does not run |
| the file is gone or replaced before the job reads it | refused: the job rechecks the record, the snapshot, the work directory and its digest; the restore uses the staged copy, "never another backup, whatever the path is" | gone: `acceptLogicalPayloadPath` (not selected) returns no path, the job logs "falling back to discovered backup" and resolves a backup as a default reseed does (what it resolves is not examined here). Present but changed: restored as it is; the change check (`backupFileLocked`) ran at the request, and `chosenArtifactUnchanged` repeats it at the job only for a request that chose its backup, which an explicit-ID request does not |
| replication-position coverage | checked at the request on the recorded position and on the position of the copy, and again by the job (`recheckStagedArchiveBackup`) | the request checks that the record has a position (`hasReplicationPosition`); the job's own recheck by id does not run (no `selected_backup_id`) |
| the dispatcher and the request | a publication mark (`reseedPublishing`) holds the dispatch until the request has stored its job | none: the mark is set only by the staged request |
| a copy staged by the request | removed by the owner of the moment (request, cancel or job) at every exit | none is made |
| generation per reservation | yes | yes: every reservation and every state armed by name takes a generation, the job's end writes only under its own (`whileOwningReservation`) |

The regtest `testReseedExplicitBackupID` observes the local row rather than asserting it (F and S3: "what the build does there is the
finding"); a native PASS of that test does not say the local route behaves as the archive-only one. This change does not alter the local route
except through the generation (a job whose reservation was released and taken again by another owner leaves the new owner's state alone).

## Settings

`backup-verification` and `backup-verification-level` decide the automatic verification after a
backup. This request does not read them: it records no verification, replaces none, and never loads
the verification host. `verifiableLogicalBackup` is unchanged, so mydumper backups are still not
verified automatically.

| record | gate before the fetch |
|---|---|
| taken by replication-manager | none (a failed verification does not block, as before) |
| registered, `backup-verification-registered-proven` on | a passed test restore of the registered file |
| registered, last verification of its file failed | refused |

## Limits

- The fetch and the checks run in the HTTP request.
- One staged copy at a time per backup directory, shared by the reseed and the on-demand verification of an
  archived backup (a request that finds one in use is refused, naming whose it is; a verification is
  skipped). A copy left by a job that never ran or by a crash is not removed on a timer. A later staging
  request in the same backup directory (a reseed request or an archive verification) that finds it removes it
  (`removeStaleStagedWork`) when it is eligible: it holds a valid owner file (`.owner.json`) started more than
  24 hours ago, it is directly under the backup directory, it is not held by a verification of this process
  and no server of the cluster is reseeding. Until a request finds it eligible it stays, and the requests
  that find it are refused (a directory without a valid owner file is never removed by replication-manager).
  A job that still wanted it refuses at its recheck; it never restores another backup.
- A published job that is cancelled before it starts: the cancel removes the staged copy. The job's own removal runs
  when the job ends, and a job that never starts never ends; the cancel releases the reservation, so the dispatcher
  (which starts a job only for a replica armed for its task) never starts it. Exactly one side owns the copy at a
  time, decided in the cancel's one critical section (`cancelReleaseReseed`, under `reseedEntryMu`, reading and
  releasing the reservation under `reseedMutex`): the request while it is still publishing (it removes its own copy
  when its job is not stored); the job from the moment it read its payload (`reseedJobPayload` records the
  generation in `reseedJobGen` under the same mutex), because from then it may be reading the directory: a cancel
  that comes after that point releases the reservation and leaves the copy to the job, which removes it when it
  ends; the cancel in between (job published, not started), which removes the copy the entry's payload names. The
  removal is made after the cancel released its locks (`removeCancelledStagedWork`: no filesystem call under
  `reseedEntryMu` or `reseedMutex`), by the same checks and the same observed-outcome log as a job's removal
  (`removeJobStagedWork`): only that exact directory, only if it is this flow's staging directory of that backup
  and snapshot. A cancel that is delayed, or whose payload names a directory that no longer is that copy, removes
  nothing of a later request: the directory names are unique, the checks name the backup and the snapshot, and the
  cancel holds no reservation of the later request. What does not pass, or cannot be removed, stays and is logged
  (never reported as removed); it then follows the stale-copy rule above. The cancel's result does not depend on
  the removal: the entry is cancelled and the reservation released in every case.
- What a job removes when it ends is only the directory its payload names, once that directory passes
  these checks: directly under the backup directory of the source (the one the rule gives for the source's
  URL, whether or not the cluster still monitors the source; the payload never names it), a plain directory
  (not a link), with a regular owner file of a reseed staging that names the same backup, snapshot and
  source as the payload, and not held by a verification. The owner file records the backup, the snapshot and
  the source of the staging, not the replica or the job it was made for, so these checks show consistency
  with the payload, not a unique job: the identity is the path, a random name made for the request that
  armed the job. Anything else (no payload selection, no owner file, another backup, snapshot, source,
  cluster or purpose, a link, a path outside) is left where it is and the reason is logged as a warning.
  What is logged after a removal is what was observed after it: removed (the directory is gone), could not
  be removed (it is still there), or not confirmed (its state could not be read; its use stays registered);
  a removal is never reported that was not observed. A payload that is present and cannot be read is
  logged ("Invalid payload", also when the job is refused early) and identifies no directory; a job with
  no payload is an ordinary unstaged job and logs nothing. A copy left that way is not removed by the
  24-hour rule when its source is no longer monitored: that rule runs from a staging of the source's own
  backup directory.
- `backup-load-script`: refused. The script is called with the replica, the primary, the ports, the
  credentials and the cluster name; it is not told which backup to restore, so the chosen and checked backup
  can not be the one it restores. The request is refused before the fetch, the job and any change of the
  replica; a job that was accepted before the script was set refuses where it would have run the script,
  before the link is stopped, and its staged copy is removed. A backup kept on disk, a default reseed and a
  reseed from a path are not affected. The regtest skips a cluster with the script set.
- The snapshot must be a whole backup-directory snapshot: it carries the record file. A snapshot of
  `Dest` alone (registered/discovered backups pushed that way) has no record and is refused.
- Encrypted: the HMAC proves the artifact was not changed since the backup wrote it (given the key);
  the key must still be reachable (current password or history). A wrong or lost key refuses.
- Remaining races: the primary purging binary logs between the job's check and `START SLAVE`; a
  changed file the digest cannot see (same size, same time).
- mydumper's `.skip` renames of account tables happen in the staged directory, after the job's check.

### The request arms the replica before it stores its job

`JobReseedLogicalBackupFromPathPrepare` reserves the replica's reseed task (`TrySetInReseedBackup`) and only
then builds the payload and stores the task entry (`JobInsertTaskWithPayload`). In that interval the task
entry of the replica is the one of an earlier request, or none. The logical reseed dispatcher
(`launchLogicalReseed`, run from the tick for every open WARN0075) checks only that the replica is armed
for a logical task; it reads whatever entry it finds. WARN0075 comes from the entries: an entry that is not
done and waiting opens it at every tick. A finished job (done) opens none, and neither does a missing
entry, so the usual states never trigger the dispatcher in the interval. A waiting entry that no request
owns does: a reseed cancelled while its replica is down (`JobsCancelTasks` on a down server releases the
armed state and leaves the entry waiting) is one. A tick that falls in the interval then runs the old
entry: its payload's backup, or the `backup-load-script` or the default backup when it names none, on
the replica the request is about to restore, and ends the entry; the request then stores its own entry and
reports success for a replica that is no longer armed, so its job is never dispatched and its staged copy
stays until a later staging request finds it eligible for removal (see Limits).

A request for a staged (archived) backup therefore arms the replica with `TrySetInReseedBackupPublishing`: the
reservation and a publication mark are taken in the same critical section of `reseedMutex`, and
`launchLogicalReseed` does not launch while the mark is set (it logs it at debug level). The mark is
cleared when the request has stored its job or given up (a deferred `endReseedPublishingOf(gen)` with the
generation of the request's own reservation: a request that lost the reservation never touches it, and a request whose
reservation was released and taken again by another request leaves the mark of the new reservation alone) and by any
change of the armed state (`setInReseedBackupLocked`, which `SetInReseedBackup` and the releases go through). WARN0075 is opened again at the next tick, so a dispatch deferred by the mark is
delayed, not lost. The mark is a boolean in memory: it binds no backup id, snapshot or path, is not kept
across a restart (neither is the armed state), and only orders the dispatch after the publication. It is set only by the
staged request: the other reseeds (a default reseed, a local backup chosen by id) keep their behaviour,
including the same interval, which is not closed here. An orphan waiting entry still makes a request for the same task refuse with
"task ... is already in progress"; nothing in this change clears it.

The look at the mark in `launchLogicalReseed` is not atomic with the job: the job starts in a goroutine of its own and
finds the replica armed for its task name, as it expects. A cancel of the reservation and a request that reserves the same
task can both come in between (the dispatcher read the task and passed the gate, the earlier reservation is cancelled, the
request reserves and has not stored its job, the dispatcher goes on). Without a second check the job reads the entry of the
earlier request, runs its restore on the replica (the statements of a reseed reach it), and releases the reservation of the
request when it ends. `ProcessReseedLogical` therefore reads its task entry through `reseedJobPayload`, under `reseedMutex`, the lock the
mark is kept under: while the mark is set for the armed task the entry is not read, the job returns `errReseedNotPublished`
before it touches the replica, and the dispatch goroutine returns without marking the entry failed or releasing the
reservation (the reservation, the entry and the jobs row are the request's). The request stores its entry before it clears
the mark, so an entry read while the mark is down is the one of the reservation that is armed. If the request has stored its
job when the job reads, the job runs that job (the staged copy of the request), never the earlier one
(`srv_job_backup_archive_dispatch_barrier_test.go`, barriers by channels, real dispatcher, cancel and request).

### One generation per reservation: who writes the task entry, and in which order

Every owner of the armed state takes a new generation under `reseedMutex`: a reservation (`trySetInReseedBackupGen`,
which every reservation goes through, `TrySetInReseedBackup` and `TrySetInReseedBackupPublishing` included, and which
hands the number to the request that made it), and a state armed by name with `SetInReseedBackup(name)` (the direct
rejoin, the staging reseed of a parent cluster, PostgreSQL), in `setInReseedBackupLocked`: a different non-empty state
increments `reseedGen`, a re-arm of the state that is armed and a release do not. The job gets the generation of the
reservation it runs under together with its payload, read under the same lock (`reseedJobPayload`); a job that starts
when the replica is not armed for its task (a cancel released the reservation after the dispatcher read it) holds no
reservation and gets generation 0, which no reservation has. Its context carries the generation (`withReseedGen`).
What a request, a job or a cancel does to the armed state and to the task entry of the replica is its own only while that
generation is the current one:

- Request: `storeReseedEntryHeldBy(gen, ...)` takes `reseedEntryMu`, checks that the replica is still armed for the task
  by generation `gen` (`reseedHeldBy`) and, in the same critical section, stores the entry. A request whose reservation
  was released stores nothing, whether or not another request reserved the task since (`errReseedRequestSuperseded`);
  it removes its own staged copy, ends only its own publication mark and releases only its own reservation
  (`releaseReseedOf(gen)`, which does nothing when the generation is no longer the armed one).
- Job: the writes of its end go through `whileOwningReservation(gen, ...)`: the task entry state, the failure mark,
  the jobs-table row (SQL jobs mode) and the release of the reservation. Each takes `reseedEntryMu` and runs only
  if `reseedCurrent(gen)`. The restore functions of a logical reseed job release through `releaseReseedForJob`, which
  releases that generation only; the other callers of those functions still release by task name, as they did.
  A job that ends after its reservation was released and the task reserved again by a newer request therefore leaves
  that request's entry, failure mark, jobs row and reservation alone (and still removes its own staged copy).
- Cancel: a user's cancel of a reseed task takes `reseedEntryMu` (`lockReseedEntryForCancel`) before it marks the entry
  cancelled and releases the reservation: `cancelledByUser`, the branch for a server that is down, and the jobs-table
  branch of `JobsCancelTasks`, which takes it before the jobs-table lock. A cancel is thereby ordered against the
  request's check-and-store: before it (the request stores nothing and removes its staged copy, the entry stays the
  cancelled one) or after it (the cancel cancels the job the request stored). It does not stop a request that is
  fetching or checking: that request meets the cancel only at its store. The three branches decide who removes a
  staged copy in the same way (`cancelReleaseReseed`, see the staged copy above) and remove it after they released
  the locks.
  The branch for a server that is down releases, after the reservations of the tasks the cancel names, whatever else is
  armed, as the cancel of a down server always did (`releaseUnnamedReseed`), with one exception: the reservation of a
  request for an archived backup whose job is published and has not started stays. The reservation is what lets the
  dispatcher start that job when the server is back, and the copy it names has no other owner than the request's job
  or a cancel that names the task: a cancel of another task released the reservation and removed nothing, so the entry
  stayed waiting with nothing armed, the copy stayed, and a later staging request was refused as busy. A physical reseed,
  a state armed by name, a request that is still publishing (it removes its own copy when its store is refused), a job that
  has started and a job with no staged copy are released as before. The jobs-table branch opens its connection before it
  takes `reseedEntryMu`, so that the lock is not held across the wait for a connection.

Lock order, as documented at the lock declarations in `cluster/srv.go`: `Cluster.stateMutex`, then
`ServerMonitor.stateMutex`, then `reseedEntryMu`, then `reseedMutex`. `reseedMutex` is a leaf lock and is never held
across a call that does I/O. `reseedEntryMu` is held across the guarded write itself: in API jobs mode an update of
the in-memory task entry (and, for a remote task, the task cookie); in SQL jobs mode statements on the jobs table (the
request's insert, the update of the entry, `closeLogicalReseedJobRow`, and the cancel's `LOCK TABLES` .. `UNLOCK TABLES`; the
cancel's own connection is opened before it takes the lock).
A holder can therefore make another holder (a request, a job's end write or a cancel of the same replica) wait. The
statements run with `JobTimeout`, but the connection they run on comes from `GetConnNoBinlog`, which takes it from the
pool with a context that has no timeout (`db.Connx(context.Background())`): neither `JobTimeout` nor a deadline bounds the
wait for a connection, only the driver's dial timeout (`db-servers-connect-timeout`) and its read timeout
(`db-servers-read-timeout`, an hour by default, applied to each read of the handshake). That is unchanged for every other caller.
The cancel does not wait for its connection under `reseedEntryMu`. The two operations that do take a connection under it,
the request's insert (SQL jobs mode: `JobsCreateTableBudget`, then the insert in `jobInsertTaskBudget`, two acquisitions) and
the end-of-job write of a job (`closeLogicalReseedJobRow`, one), obtain it with `GetConnNoBinlogCtx` against a `connWaitBudget`
of `db-servers-connect-timeout` (5 s when the key is not positive; `reseedEntryConnWait`).

What the budget counts and what it does not: it is the total time one operation may spend preparing its connections
(`GetConnNoBinlogCtx`): the dial, the handshake, the authentication, and the `SET SESSION sql_log_bin=0` statement that makes
the connection ready. Each preparation gets a context with a deadline of what is left, and what it took is taken off. The
`sql_log_bin` statement runs with the earlier of that deadline and its own `JobTimeout` (1 s): a statement that stalls ends when the
remaining budget ends, or after `JobTimeout`, whichever comes first, and the connection that could not be prepared is dropped from
the pool (`NoBinlogConn.Close`) and not returned. Every connection of these paths is dropped when its user is done with it, so
each preparation opens a new connection. The statements between two preparations do not use the budget: the table preparation
and the insert run with `JobTimeout` each, whatever the budget says. A first preparation that stalls spends the whole budget, so
the second fails at once instead of waiting again; a first one that took 100 ms leaves the second 4.9 s. A spent budget fails the
next preparation without a connection attempt. So the lock is held at most for the budget plus the statements of the operation,
each of which has its own `JobTimeout`; no deadline bounds the operation as a whole, the number of statements is not bounded by it,
and the driver's own timeouts, and `GetConnNoBinlog` for every other caller, are unchanged (it passes a context without a deadline:
the dial depends on the driver's timeouts and the `sql_log_bin` statement on `JobTimeout`). An earlier form of this change took one
deadline when the publication began, so the time of the table preparation used the budget of the insert's connection, and gave the
`sql_log_bin` statement a context that ignored the budget, so a preparation could overrun it by up to `JobTimeout`; both are
tested.

When the budget ends, the publication returns the existing "Job can't connect" error before anything is stored; the request's
own `resetReseed` and the cleanup of its staged copy then run as for any other publication error, and a cancel that waited
behind it runs after it. The end-of-job close logs the existing warning and returns; it does not reach the jobs table. Both end
before the lock is released, so no part of an operation that timed out runs later, under another owner. API jobs mode and
PostgreSQL take no connection here and are unchanged.

The budget is tested in Go (`srv_job_entrylock_connbound_test.go`) with a fake database/sql driver: a connection that waits until
its context ends, and a small model of the jobs table. The normal path of the jobs table mode ran on a server: the named regtest
`testReseedSQLJobsMode` (publication, the cancel's UPDATE of a real row, the close of the row) passed on a MariaDB 11.8.10 pair.
A real connection or handshake stall was not run on a server, and no regtest injects one. The other named reseed tests run in the
API jobs mode.

What an unclosed row does (source-verified; the model of the Go tests follows these predicates, it was not run on a server).
The row the request inserted is in state 0, not done. The next request for the same task is refused while the latest row of
the task is open (`jobTaskStillOpen`: state 0 to 3 and not done): "is still open in the jobs table ... wait for it to end or
cancel it". Nothing in this change closes it. A cancel closes it only when the cancel reaches its UPDATE: the monitor's
super-read-only skip on a replica (WARN0114) returns before, the server must be up with a connection pool, the connection and
`LOCK TABLES` must succeed (`LOCK TABLES` fails without the jobs table), and the UPDATE must match the row. The cancel that is
not forced (the one the physical-backup handler issues, with its own task names) matches `done=0 AND state=0`; the one the
task-name handler issues is forced and matches the task whatever the row's state. The reservation is released by the cancel
only when the UPDATE affected a row. The monitor's `JobsCheckPending` also closes a row in state 0 that is older than one hour
("Timeout waiting for job to start"), when the server is not reseeding, the jobs mode is SQL and the tick reaches it. That
last path was read in the source and was not run.

From the source, the calls made under `reseedEntryMu` take no
`stateMutex`, and the cancel takes `reseedEntryMu` before the jobs-table lock; no lock cycle was found, and none was
reproduced or ruled out by a run (the transitive callees were not all traced).

What was tested: the check-and-store boundary, the cancel ordered before or after it, and an older job ending after a
newer request reserved the task are Go tests (`srv_job_backup_prepublish_cancel_test.go`,
`srv_job_backup_archive_running_job_test.go`, `srv_job_backup_archive_dispatch_barrier_test.go`). The two interleavings
(a cancel, then a second request, while the first request is between its reservation and its store) were reproduced
on the previous commit of this branch, where the first request released its reservation by task name and stored its
entry without checking that the reservation was still its own, with the order forced by a pause between the two
steps; they were not seen to happen without it. The Go tests of the cancel above call the real `JobsCancelTasks` on a replica with no connection and the monitoring
scheduler off, which returns after `cancelledByUser`, before the jobs-table branch. The branch for a server that is down is
covered by `srv_job_cancel_down_ownership_test.go` (real request, dispatcher, job and cancel, both API routes, the monitoring
scheduler on and off; the down state is set on the replica for the call, not a real failure): a cancel of another task keeps
the published job's reservation, entry and copy and the job then runs; a cancel naming the task releases it and removes the
copy; a started job keeps its copy; the other reservations are still released. The cancel's wait for a connection is covered by
`srv_job_cancel_entrylock_test.go` with a connector that blocks (a simulated wait, bounded by the test): the entry lock is free
during it. The runtime runs of this change used
the jobs mode `api`. The jobs-table (`LOCK TABLES`) branch of the cancel, and the order in which it takes `reseedEntryMu`
before that lock, were therefore not exercised by any Go test or run: they are reviewed from the source only. In the
`api` runs (monitoring scheduler off) the cancel returned an error from its `LOCK TABLES` after `cancelledByUser` had
released the reservation; this is not changed here.
A cancelled job that is still unwinding when a direct rejoin arms the replica (the order was the one reproduced on the
previous commit, where the armed state kept the generation of the cancelled job) is covered by Go tests with a mocked
database and stub commands, the order fixed by channels and named pipes
(`srv_job_backup_direct_gen_test.go`): the job, running or started by the dispatcher after the cancel, neither releases
the direct state nor writes the task entry or the failure mark. They use the real request, dispatcher, job, cancel and
`RejoinDirectDump`; no restore is made by them.
A published staged job cancelled before it starts is covered by Go tests with the real request, dispatcher, job and cancel
(`srv_job_backup_staged_cancel_test.go`): the copy is removed and the next request for the same source stages; the cancel
and the dispatcher at their boundary in both orders (the copy removed once, by the cancel or by the job); a cancel while the
job runs leaves the copy until the job ends; a cancel that is delayed past a later request's staging leaves that request's
copy, entry and reservation alone; a cancel while a request is still publishing removes nothing; an unreadable payload, a
foreign or missing owner file, a missing directory and a failed removal leave the copy and say so. The order is fixed by
channels and the seams `reseedDispatchHook`, `reseedJobOwnedHook` and `reseedCancelCleanupHook`; it shows that each order
is handled, not how often either happens. The jobs-table branch of the cancel uses the same function and is reviewed from the source,
except for its wait for a connection (above).
The release by task name of the other restore callers, and the rest of the cancel and job lifecycle, are as before.

## Verification of the same artifact (on demand)

`doc/backup_verification.md` ("A backup kept only in its archive") describes the user side. The code:

- `VerifyBackupByIDRun` (`backup_verification.go`) routes a record with `OriginalRemoved` to
  `verifiableArchivedBackup` and `verifyArchivedBackupRun` (`backup_verification_archive.go`); any other
  record keeps `verifiableLogicalBackup` (mysqldump on disk only), which also gates the automatic
  verification after a backup: no archived backup and no mydumper backup is ever verified
  automatically, so no automatic test restore starts for them.
- `stageArchivedBackupFor(meta, archiveStageUse{Purpose: verification, SkipFormatCheck: true})` is the
  same staging as the reseed's (listing, record, association, free space, fetch, signature); the format
  and position reads are the verification levels', which report them.
- integrity: `verifyLogicalBackupIntegrity` (mysqldump, splitdump) or `verifyMydumperIntegrity`; restore:
  `verifyLogicalBackupRestore` (mydumper through `loadMydumperForVerification`).
- the result: `BackupMetadata.ArchiveVerification` (`BackupVerification.Archive`: archive, snapshot, backup
  id, artifact, sidecars, files, size, SHA-256 of the fetched files); the run history entry carries the
  archive and snapshot. `writeVerificationMetaLocked` writes the record file only for a record that is the
  last of its method or discovered: the file of another path owner's record is never rewritten.
- ownership: every work directory holds `.owner.json` (purpose, backup, snapshot, run, server, start). A
  verification keeps its directory registered (`archiveStagesInUse`) until it ends; a directory started more
  than 24 h ago is removed, by a later staging request, only with a valid owner file, directly under the backup
  directory, not held by a verification of this process, and no server reseeding. A directory without an owner file is never
  removed and blocks staging (its path is in the refusal).
- PITR: a server in point-in-time recovery is refused before anything is fetched
  (`reseedFromArchivedBackup`) and again before its link is stopped (`JobReseedLogicalBackupFromPathPrepare`).

### What the job restores with

The job rebuilds its staged selection from the job payload, which until now carried only the identity of the
copy (id, source, snapshot, destination, path, work directory, signature, position); it then read the catalogue's
record. The payload now also carries `staged_backup_meta`: the fields of the request's record that the restore
and its checks read (method, tool, splitdump, split-out accounts, compression, encryption flag, formats and key
version, size, file count). The job refuses (`recheckStagedArchiveBackup`) when the payload carries none, when
the record is not the same in any of them, or when the request's backup type is not the record's tool. The
restore takes the catalogue's record only once it holds the same in all of them. Source-level, no writer of these
fields of a finished record exists (the encryption and tool writers act on the backup being taken or on a
registered file); the check is a guard for a record replaced while the job waits, tested by changing each field.

### Queued verification

`verifyBackupByIDRunThen` passes the archive and snapshot it accepted (the run history names them) through the
re-check of the goroutine, the run (`verifyArchivedBackupRunPinned`) and the staging (`archiveStageUse`
Archive/Snapshot); another recorded pair ends the run as skipped and nothing is fetched (`errArchiveRefChanged`).

### mydumper restore level: what it is and is not

`loadMydumperForVerification` (`backup_verification_mydumper.go`) reuses the statement runners of the
splitdump restore, with two differences required by the real mydumper layout recorded in
`MYDUMPER_SPLITDUMP_LOAD_TEST_REPORT.md`: the statement boundary (`forEachDumpStatement(rawEnd=true)`, the rule of
myloader) and the order (schema, tables, data, triggers, routines and events, views). It does not replace
myloader, and the product has no other in-process mydumper loader (`MYDUMPER_INTERNAL_LOAD_ANALYSIS.md`:
"Working today: no"). Not done: threads, myloader's session settings, `--checksum`, per-table row counts of the
metadata, `CHANGE SOURCE`, system schemas (skipped). Refused, nothing loaded, because the product's myloader
restore does not support them: a schema without its `-schema-create` file, and LOAD DATA folders. The result's
notes say so.
Evidence: Go tests with files laid out as that report records them and a recording SQL stub; no real mydumper
file and no database yet.

### Persistence of the verification of a historical record

A backup only in its archive that is neither the last of its method nor registered has no meta file of its own
(`verificationHasMetaFileLocked`: the file of its path is the newer backup's, and is never written for it). Its run
history and results are persisted by the catalogue file (`saveBackupCatalogue`), which the monitoring tick writes when
it changed on the active replication-manager. Before this change that was the only write: an accepted run, and its
result, existed in memory alone until the next tick (a crash in between lost them; a catalogue write failing was only
logged). Now, after the server lock is released (`saveVerificationCatalogue`, one save at a time, `catalogueSave`):

- the run is accepted once `backups.json` holds it; a catalogue that cannot be written refuses the run
  ("verification run not recorded in the backup catalogue") and rolls the history back;
- a result (passed, failed, skipped) is written when the run ends; a failure is logged and the next tick writes it
  again;
- a restart reads the record back (`loadBackupCatalogue`) and ends a run that was recorded running as failed,
  "interrupted";
- the newer backup's meta file is never written (tested byte for byte).

A standby replication-manager (not active) writes no catalogue, as before.

### The regtest's archive setup

`regtest/test_reseed_explicit_backup_id.go` sets, in memory only, the connected archive's restic password and mode
and puts them back. Traced: it calls no credential-chain write (`Chain.Set`, the only path that queues a Vault
version) and no `Save`; `Chain.Refresh` reads each held key from every store (a Vault store is read, never written).
The run now (a) uses only a repository it creates: the folder `<working dir>/<streaming>/archive-eid-<start>/<cluster>`
(beside, never inside, the default archive folder: the product reads any path inside that folder as the default
repository), made with an exclusive `mkdir`, so one that exists is never reused, emptied or written. A repository at the
cluster's default path is not taken as the run's: it may hold the snapshots of other runs, and a path does not say who
made them. The run attaches an archive entry of its own (`eid-<start>`) running that folder, beside the entries the
cluster lists, which stay detached and unchanged; the entry is deleted at the end. The repository setting is changed in
memory for the entry and put back. Connecting the entry is followed by the archive-mode setter (restic-local): when the cluster's file pins a mode key (`backup-restic-aws`), connecting alone leaves the mode at `none` and no restic manager starts (the test then ends SETUP_INVALID). (b) It requires that the password the cluster resolves after it set its own is that
password, before anything is initialised, (c) reports a failed removal of its password, and (d) compares a fingerprint
of the resolved password before and after (never the value).

The run reports a `terminal restore outcome` (an operator resolving a run left in doubt needs it whenever a restore was dispatched),
in the journal, in the `terminal_restore_outcome` evidence and in the RESULT line, also when a later setup step fails:
`NOT_APPLICABLE` when no restore was accepted and every refused request changed nothing; `ENDED` when every accepted
job's record shows its end and, three polls in a row, no member shows a reseeding state or a restore job not done
("by the flags and the job records only": no process is individually verified); `UNRESOLVED` otherwise, including
a job whose end was not shown, a member that cannot be read, or a request whose outcome is unknown. A timeout, a cleared
flag or a healthy channel establishes nothing. It writes nothing to the cluster. It is what an operator needs to resolve a
run that was left in doubt.

The scenarios of one run write into one table whose id is the primary key. The id blocks they write (the seed, S2, S4, S4b,
the S3 rotation, S3 and the three marker rows) are declared once (`eidRowPlan`), every scenario takes its block from
there, and a Go test checks that the blocks are pairwise disjoint and that `addRows` is never given numbers (S4 and S3
once both wrote 2001, and the run stopped at S3 with a duplicate key). Each archive-only scenario also writes one
`association_<format>_<scenario>` note: the backup id, its source, tool and recorded position, its Restic snapshot in
the run's archive, how its verification ended, what the restored data shows (marker rows, row counts, the newer
backup's file), the job's terminal result and the positions after; and the run ends with an `archive_accounting` note
(every catalogue record with its archive references, the run's repository snapshots, and the configured repository's
snapshot files before and after, which the run must not change).

The settings the run changes (autoseed, the autorejoin methods, the registered-proven switch, split dump, remote job
execution, the logical type, the archive removal switch, the repository setting) are read first of all, before the first
change, and written back on every way out of a finished run, a refused preflight included; the values before and after
are in the evidence, and a difference left is a cleanup failure. An ambiguous end keeps them as the run set them, since
a restore that may still run depends on them. The `saveConf` helper the older edge tests use restores four of them only.

The backups it requests by ID are the ones its own operations produced. A backup id is the Unix time its job started, so
it says nothing of who made it. The run reads the id of the record the primary created for the job it just ran
(`LastLogicalBackupIdentity`), and claims it only when it was not in the catalogue before the request, the job started
after the request, and it is the only new logical record of the primary. A scheduled backup that completed meanwhile
makes the catalogue gain a second record and the run stops; the test also refuses a cluster whose cron scheduler has a
backup registered. The records that were in the catalogue at the start are fingerprinted and reported at the end if
they changed or left, as evidence only.

What the first backup replaces is decided before it, and is nothing. The primary's backup folder has one fixed
artifact path per tool, so a new backup overwrites the last one of that tool and retires its record (deleted when no
archive snapshot holds it). The run lists what is in the folder under the tool's name and the live catalogue records of that
tool that point into it, with sizes, and refuses (`SETUP_INVALID`, stage `PREFLIGHT`, nothing changed) when the list is not
empty: whose that state is cannot be established, so it is neither replaced nor preserved. There is no consent file, marker or
flag. The folder is read again immediately before the run's first write. The same rule applies to `testReseedSQLJobsMode`, whose
local backup replaces the same artifact (`regtest/reseed_primary_backups.go`).

At its end the run removes the backups it made and nothing else: the catalogue records it attributed to its own backup jobs
(the id was not in the catalogue before, the job started after the request, the only new logical record of the primary),
newest first, through `DeleteBackupByID` (the artifact and its metadata file for a live record, the record alone for a replaced
one), and reads the folder again. It does so only when it started from a folder it saw empty and its restores are shown to have
ended (the terminal restore outcome is `ENDED` or `NOT_APPLICABLE`, the same observation that gates the drop of the schema) and
no backup of the cluster runs. Otherwise the backups are kept as evidence and the end says so. A record that is not the run's is
never removed; a file that no record of the run accounts for is left and named. Anything left is a `cleanup` entry
(`CLEANUP_FAILED`): the next run refuses until it is gone. The records are written to the evidence (`own_backups_before_removal`,
`own_backups_removed`) first. The run's archive repository (`archive-eid-<start>`, created by the run with an exclusive `mkdir`) and
its snapshots stay, as evidence, and are never reused. The removal of the run's own backups through `DeleteBackupByID` is covered
by Go tests of the decision (clean, existing, repeat run, refused removal, foreign record); the two archive tests removed their own backups this way on a MariaDB 11.8.10 pair.
Its registered copies are named for the run and each file is created exclusively. Cleanup unregisters only the new record attributed
to that registration, not a record that merely names the same path. Copies stay when the terminal restore outcome is `UNRESOLVED`.

Both archive names pass only when S4 restored the older backup, S5 refused the uncovered one and the S5 control restored the
covered one: a run with no failure but without all three (a baseline that refuses S4, a scenario not run) ends as
`ASSERTION_FAILED`. Staging checks read the path without creating it; unreadable staging or configured snapshot inventories cannot pass.
`testReseedExplicitBackupIDCleanupReport` takes what its deferred cleanup finds into its native result.

`testReseedSQLJobsMode` runs its C1/C3 cancels only after successful publication and observation of the open row, reservation and selected
backup. It does not attempt another cancel in failure teardown: a task name alone cannot identify its own reservation. A cancel releases
the reservation and closes the row whether or not the job had started, so it does not show that a restore returned. The successful end of
E1 proves that its restore and any earlier dispatched restore have ended (one logical reseed of a server is dispatched at a time).
A run that made a request and did not reach that end keeps the schema and backup even when a restore may not have started. Otherwise
they are removed only when, in addition, three looks in a row find no restore on any member: the flags and job records
(`restoreActiveIn`) and the replica's sessions for a statement of a restore (`restoreInFlight`, as the reseed coverage tests use it).
What is kept stays as evidence, and the end says why (`CLEANUP_FAILED`, `cleanup_kept`). The looks are samples, not a proof that no
process exists. The schema is the run's only when its own `CREATE DATABASE` succeeded, and after the drop it is read on both members:
whatever is not shown gone is reported.

The schema the run creates (`reseedtest`) is the run's own, and only the run's own CREATE DATABASE establishes that:
a schema that merely has the name is never dropped. Preflight checks for the fixture on both members. At the end the run drops it after recording both members' view of it
(`fixture_before_drop`), unless a restore of the run is not shown to have ended (then it stays, and the report says so and
why). A replica that is behind or has stopped does not keep the run from dropping it on the primary (an earlier version
returned before the drop in that case and left the schema, and the next run stopped at its preflight); the replica is
reported as a topology condition and the drop reaches it when it resumes. Whatever remains is listed under `cleanup` or
`topology`, with the server. When the schema already exists at the start, the refusal describes what is there (tables,
columns of `edge`, rows, creation time) and whether that has the shape of the fixture; the shape is not ownership, so the
run does not drop it: its owner preserves it and removes it, and the run is repeated. The result carries `stage`, set
on the first line of the run: `PREFLIGHT` while nothing durable has been changed (the preflight only reads; the run's
in-memory settings are changed and put back), `EXECUTED` from the second read of the backup folder, just before the first action
that writes. `SETUP_INVALID` alone does not say which: a failed restore control also
ends as `SETUP_INVALID`, with the stage `EXECUTED`. A run that ended in its preflight reports no `cleanup` and no
`topology` entry of its own (the configured repository is compared only when it was read).

`testReseedExplicitBackupIDMydumper` runs the older-backup scenario (S4) with real mydumper backups. It skips before
any change when the mydumper and myloader the product uses are not installed or the product reads no mydumper version.
Its restore is the product's own, which runs myloader; the run records the task, the staged folder and the data, and
that myloader ran is read from the journal. A configuration persisted by something else
while the run holds the archive attached (a config save by another event) would persist that temporary entry: the run
keeps nothing attached after an unambiguous end, and an ambiguous end leaves it attached on purpose, in memory.
