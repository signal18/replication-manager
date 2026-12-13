# The end of a backup run, the stop of a reseed, the links of a restore (#2557)

Five failures seen together on a monitored cluster, all of the same kind: replication-manager
believed a report instead of what it could observe (law F5).

| What was seen | Cause in the code | Now |
|---|---|---|
| Physical backups catalogued completed at 25 bytes for a week | SQL mode's `AfterJobProcess` set `Completed` and the cookie when the job row said done | the job's done completes nothing: the receiver's end does, once the artifact validates |
| A mysqldump `running` in the catalogue forever, no file, no end time, no error | `writeBackupMetadata` set `EndTime` only when the artifact exists; runs that returned early never ended | every run ends: an end time, its reason (`BackupMetadata.Error`) |
| A reseed that gave up after its wait, no reason at the default level | the give-up of `WaitAndSendSST` returned an error nobody logged; WARN0074 closed | WARN0410 says why, until the next reseed |
| A link repointed by a reseed (seen as WARN0352 on 4.0) | the physical reseed pointed the managed channel at the primary whatever its source, with no state | positioned on its source only (law T27), WARN0252 says what the reseed stopped |
| A CPU shrink of the service during a restore | `driveDynamicShrink` had no restore gate | no shrink while a restore or reseed runs |

## 1. A backup is completed only when its artifact validates

`cluster/backup_artifact_completion.go`, `backupArtifactProblem(meta)`: reads the head of the
artifact (512 bytes, decompressed), never the whole file.

- mariabackup, xtrabackup: the stream holds data and starts with the xbstream magic `XBSTCK01`
  (it opens every chunk of `--stream=xbstream`);
- pg_basebackup: holds data and is a tar (`ustar` at offset 257);
- a logical dump: holds data (a file decompressed; a folder: one regular file with data);
- encrypted: holds data (ciphertext is not read; the checks run before the encryption).

The floor is on the decompressed content: the gzip container of an empty stream is 20 bytes from
a standard writer, 25 from the parallel writer of the receiver (`klauspost/pgzip`), and is no
data. Not detected here: a stream cut in the middle of a chunk that still ended with a clean EOF
(`TestPhysicalBackupTruncatedStreamEndingCleanlyIsNotDetected`); the job's own report
(mariabackup's `completed OK!`) and the checks of the restore catch it. The artifact of
`backup-save-script` is the client's script's (law F6): its exit status decides, as before.

Where it runs:

- physical: the end of the receiver (`jobFinishReceiveFile`), after the stream ended cleanly and
  before `completeReceivedPhysicalBackup` (which encrypts and completes). A plaintext staging
  that is no backup is discarded.
- logical: `completeLogicalBackup`, in each tool's branch of `JobBackupLogicalWithOptions`, before
  the encryption; a failure is the job's failure (state 5, its reason as the result).
- `AfterJobProcess` (SQL mode, the job's done) calls `MarkBackupPhysicalDone`, as API mode does:
  the cookie follows a completed backup, nothing is completed there.

## 2. Every run ends, failed when it did not complete

- `writeBackupMetadata` sets the end time when the artifact is gone (a failed dump, a staging
  discarded); a run that did not complete gets its reason: the first one recorded
  (`markBackupRunFailed`: the stream's, the artifact's), else the job's result.
- `endFailedBackupRunLocked` reports it: a warning line; the run recorded for WARN0366
  (`ServerMonitor.lastFailedBackupRun`, one per server, bounded); WARN0115 for a physical run
  whose job did not report the error itself (the job error opens it: `JobsCheckErrors` in SQL
  mode, `failPhysicalBackupRun` in API mode); the cookie of its tool removed when the run wrote
  over the artifact the cookie vouched for (`removeOverwrittenBackupCookie`: no
  backup-keep-until-valid rollback, and the artifact in place changed since the run started, or
  is gone). A cookie of an artifact the run did not touch stays: it still is a backup.
- `JobBackupLogicalWithOptions`: the accounts check (skip_name_resolve) runs before the previous
  backup is retired and the run catalogued; a run that returns before its end (an error before
  its tool ran, a panic) is ended by a deferred `endUnfinishedBackupRun`: failed, an end time, its
  reason; nothing written to disk, no cookie touched.
- `JobBackupPhysicalWithOptions`: the free-space check (`backup-check-free-space`) runs before
  the previous backup is renamed and the receiver opened. Refused after them, the receiver stayed
  open on the previous backup's file and its end rewrote the previous backup's metadata.

On 3.1 a logical backup job in error keeps ERR00118 (config domain, server, ERROR; closed by the
next logical backup that ends OK). WARN0366 (config domain, server, WARNING, the code and text
4.0 uses) reports the last failed run, physical or logical, that ERR00118 does not report already
(`LastFailedBackup`): a physical backup, or a logical run that failed without its job in error (a
run stopped before its end, an encryption failure). A backup of the server completed after it,
logical or physical, closes it (`LastCompletedBackup`, which ERR00118 also reads, logical only).

The catalogue: `BackupMetadata.Error` (JSON `error`), persisted with the metadata. The GUI shows a
backup not completed with an end time as `failed`, its reason in the tooltip and in the reseed
refusal. A failed backup is never a restore source: `buildBackupCatalog` takes completed backups
only, and the cookie-based paths lost the cookie of an overwritten artifact.

## 3. A reseed that stops says why: WARN0410

`cluster/srv_reseed_failure.go`. `lastReseedFailure` (one per server): the task, the reason, when.
Recorded, the first reason of a reseed kept:

- the give-up of `WaitAndSendSST` / `WaitAndSendSSTStream` (`sstWaitGiveUpReason`: the wait
  `sst-wait-max-loop` x `sst-wait-retry-delay`, the state of the task where replication-manager
  reads it, its jobs row in sql mode or its last report in api mode, and the mode: a jobs script
  in the other mode never matches);
- the stream of the backup cut (`SSTRunSender*` error);
- the request that could not be processed (`dispatchPhysicalJob`);
- the job of the server in error (`JobsCheckErrors`, `FinishReseedJobState` "job-error");
- the recovery after the restore failing (`RecoverPhysicalRestore`).

The give-up is also logged as an error and recorded for the reconciliation (`MarkReseedFailed`, a
reseed only, as `dispatchPhysicalJob` does). WARN0410 is asserted every tick
(`checkReseedFailureStates`, from `TopologyDiscover`, no flap) until the next reseed of the server
is armed (`TrySetInReseedBackup`, `SetInReseedBackup` with another task) or the server replicates
from the primary again (both threads, at least two ticks after the record).

Level server, domain HA (the main state machine, where the reseed's states live), severity
WARNING: an ERROR there makes the cluster not failable (`StateMachine.IsFailable`), and one
replica's reseed must never block a failover (F2).

## 4. A restore moves no link (law T27)

`stopLinksForPhysicalRestore` (`srv_reseed_link.go`) replaces the "stop every channel then point
the managed one at the primary" of `JobReseedPhysicalBackup` and `JobReseedPhysicalBackupWithPayload`:

- every channel is stopped (the hot restore replaces the data all of them apply to) and recorded
  as the reseed's (WARN0252), the managed one included when it does not exist yet;
- the managed channel is positioned on the primary (`pointSlaveToMasterAutoDetect`) only when it
  points to it or does not exist yet (a new replica), the rule of the logical reseed
  (`reseedLinkPointsToPrimary`, #2093);
- a link pointing to another source is left as it is, stopped, WARN0252 saying why. "Points to the
  primary" compares the link's host with the primary's host name and IP (and its port): a link that
  reaches the primary through a VIP, a proxy or another DNS name is taken as pointing elsewhere and
  left stopped, the safe side (a rejoin, or a START SLAVE by the operator, starts it);
- the decision on the managed channel is taken when the reseed is requested and kept for the
  recovery (`physicalRestoreLinkOnSource`, read once): the restored data may lack the channel (a
  backup of the primary carries no replica position), which read afresh would look like a new
  replica's and move a link that pointed elsewhere; after a replication-manager restart between
  the two, the server is read as it is. The decision lives as long as its reseed: stored once the
  request went through (never by a failed one), dropped when a reseed is armed or released, so an
  aborted request never leaves it to another restore (the recovery runs before the release, in
  both jobs modes);
- `RecoverPhysicalRestore` restores the GTID state the backup carries as before, and positions
  (non-GTID MySQL: `applyPhysicalRestorePositional`) and starts the managed channel only on the
  primary; a link elsewhere stays stopped, the warning says so.

The channels the reseed stops, the managed one included, are WARN0252's (3.1 has no record of the
other link changes). The reseed with `backup-load-script` follows the same rule.

Channels each restore path stops, positions or resets (file:line in the PR description):

| Path | Stops | Positions / repoints | Resets |
|---|---|---|---|
| physical reseed (`JobReseedPhysicalBackup`, `...WithPayload`) | every channel | managed one, on the primary only | none (PITR: the managed link removed, an operator's PITR) |
| physical restore recovery (`RecoverPhysicalRestore`) | none | managed one, on the primary only, non-GTID MySQL | GTID state (`RESET MASTER` + backup's GTID) |
| physical flashback (`JobFlashbackPhysicalBackup`) | every channel | managed one to the primary: a rejoin (T27 allows it) | none |
| logical reseed (`ProcessReseedLogical`, mysqldump) | every channel | managed one, on the primary only | positions of the managed one (single channel) |
| logical reseed, mydumper | managed one | managed one, on the primary only | none |
| logical reseed, `backup-load-script` | managed one | managed one, on the primary only | none |
| direct dump rejoin (`RejoinDirectDump`, `JobRejoinMysqldumpFromSource`) | every channel | managed one to the primary: a rejoin | binlog (`RESET MASTER`) |

## 5. No resource shrink while a restore runs

`cluster_resize_dynamic.go`, `restoreInFlight`: a server of the cluster reseeding
(`HasAnyReseedingState`: reseeds, flashbacks, restores, backup verification on a replica) or
streaming a restore (`reseedInfo`, WARN0189). `driveDynamicShrink` does not move while it runs
(the raise to the plan still does: more for the restore is not a risk), the daily memory window
waits for it before a shrink. The restore's consumption is not the load to size for, and a cap
lowered under it slows it down or stops it. An operator's own change of the resources is applied
as before.

## Tests

`backup_artifact_completion_test.go` (the artifact rules, the logical completion, the end of
unfinished runs, WARN0366 from a physical run, the cookie, a run without artifact),
`srv_job_backup_receiver_test.go` (`TestPhysicalBackupStreamThatIsNoBackupFails`: a real receiver
in API mode), `srv_job_test.go` (`TestAfterJobProcessPhysicalDoneIsNotABackup`),
`srv_reseed_failure_test.go` (the give-up, WARN0410 until the next reseed, the recovery failure),
`srv_reseed_link_test.go` (the links of a physical reseed and of its recovery, sqlmock),
`cluster_resize_dynamic_test.go` (`TestDynamicShrinkWaitsForRestore`).
