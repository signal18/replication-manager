# Backup verification

A logical backup is marked completed when the dump client exits without
error. Backup verification checks that the backup can actually be restored,
at two levels:

- **integrity**: the backup is read as a restore would read it, without a
  database;
- **restore**: the integrity checks, then the backup is loaded into a
  verification server outside the cluster and compared with the dump.

Verification covers mysqldump backups, as a single file or a splitdump, taken
locally or on the database node (dbjobs), plain or encrypted. Other backup
types (mydumper on disk, physical backups) are not verified: asking for it
returns an error, nothing is recorded. A mysqldump or mydumper backup kept only
in its restic archive is verified on demand from its snapshot (see
[A backup kept only in its archive](#a-backup-kept-only-in-its-archive)).

## Settings

| Setting | Default | |
|---|---|---|
| `backup-verification` | `false` | verify each logical backup once it completes |
| `backup-verification-level` | `integrity` | `integrity` or `restore` |
| `backup-verification-host` | | the verification server, `host:port`: an external server marked for it (below), or a replica of the cluster |
| `backup-verification-credential` | | `user:password` on the verification server, encrypted like the other credentials |
| `backup-verification-timeout` | `14400` | seconds a test restore (its load and comparison) may run before it is canceled and fails; `0` disables |
| `backup-verification-run-history` | `16` | on-demand verification runs kept per backup in its run history (`verificationRuns`); beyond it the oldest finished runs are dropped; `0` or less: the default |

> **An external verification server is disposable.** A test restore drops
> there every schema the backup holds (other than the system ones), and loads
> the backup's `mysql` schema, its accounts included. replication-manager
> loads a backup only into an external server marked as a verification server:
> the table `replication_manager_schema.backup_verification_server` exists
> there. A server that holds no schema of its own (the system schemas aside,
> and a `replication_manager_schema` without tables) is marked on its first
> test restore. One that holds schemas is refused until it is marked with
> **Mark as verification server** in Settings. Never mark a server that holds
> data of its own.

```toml
[mycluster]
backup-verification = true
backup-verification-level = "restore"
backup-verification-host = "verify1:3306"
backup-verification-credential = "root:secret"
```

Dashboard: **Settings → Backups → Backup Verification**, **Backup
Verification Level**, **Backup Verification Server** and **Backup
Verification Credentials**. **Backup Verification Server** lists **External
server** (then the host and the credentials) and the servers of the cluster:
any replica can be picked, the primary and a relay are shown disabled. Picking
a replica asks for a confirmation; one not yet in `db-servers-ignored-hosts`
is added to them with it. The confirmation warns, without blocking, when it is
the last replica available for failover.

For an external server, the row shows its state: marked, without schemas
(marked on its first test restore), or not marked with the schemas it holds and
a **Mark as verification server** button (grant `db-restore`), which lists
them again before it marks the server. The same from the API:

```
GET  /api/clusters/{clusterName}/backups/verification-server
POST /api/clusters/{clusterName}/backups/verification-server/mark
```

## On demand

In **Maintenance → Current Backups**, each mysqldump backup has two actions:
**Verify integrity** and **Test restore** (the latter needs
`backup-verification-host`). The same from the API (grant `db-backup`; the
restore level also needs `db-restore`, the grant of a reseed):

```
POST /api/clusters/{clusterName}/backups/{backupID}/verify
POST /api/clusters/{clusterName}/backups/{backupID}/verify/{integrity|restore}
```

Without a level, `backup-verification-level` applies. The call returns once
the verification started (`409` while the backup or a verification of it
runs, `400` for a backup that is not verifiable). A backup can not be deleted
while it is verified.

The same from the command line, through the API:

```
replication-manager-cli backup verify <backupID> --cluster <name> [--level integrity|restore] [--wait] [--timeout 14400]
```

With `--wait` the command waits for the outcome of the run it started, and of no
other: the API returns the run's `runId` and `sequence`, and each run is recorded
in the backup's `verificationRuns`, running as soon as it is accepted, then
passed, failed or skipped. It prints the outcome, with the warnings and notes of
a run that ran, and needs the `cluster-show-backups` grant to poll the backup
list. It exits 0 when the backup passed, 1 when it failed (or the verification
did not start), 3 when it was not run (skipped: no backup slot as
replication-manager stops, the backup busy too long, or no longer verifiable;
an earlier result of the backup is kept), 4 when the run is no longer in the
history (see `backup-verification-run-history`). A run still running when
replication-manager stops is recorded as failed, interrupted, when it starts
again.

## What each level checks

**Integrity**

- An encrypted backup has its HMAC checked before any plaintext is read.
- Single file: the gzip stream reads to its end, the dump ends with the
  client's `-- Dump completed` line, the binlog position in the dump matches
  the backup metadata, and the user sidecar (`mysql.users.sql.gz`, with
  `backup-split-mysql-user`) reads to its end. A dump written without
  comments (`--skip-comments`, `--compact` in `backup-mysqldump-options`) has
  no `-- Dump completed` line: that check is skipped and noted.
- Splitdump: the `manifest` is valid, every file it lists exists and reads to
  its end, no file on disk is missing from it, and the position in its
  `metadata` matches the backup metadata.

**Restore**

The backup is loaded into `backup-verification-host` with one connection, as
`backup-verification-credential`:

- The whole backup is loaded, the `mysql` schema included: the verification
  server's accounts become the backup's. Use an account the backups hold for
  `backup-verification-credential`, such as the cluster's database
  credentials, and a verification server of the same flavor and version as
  the cluster.
- The backup's other schemas are dropped on the verification server before
  the load and after the comparison: a schema of an earlier verification
  never mixes in.
- Replication statements are not run, nor the GTID state: they would make the
  verification server replicate from the cluster (a backup taken by an older
  release has an active `CHANGE MASTER TO` and `START SLAVE`).
- The events of the backup never run there: the event scheduler of the server
  the backup is loaded into is switched off for the load and the comparison,
  and back on afterwards when it was on (both logged).
- For each schema other than the system ones, the tables, views, procedures,
  functions, triggers and events the dump creates must all exist, and each
  table must hold as many rows as the dump inserts.
- The backup is then compared with its source server, by kind of object: a
  kind the source has in a schema and the backup none of (views, procedures,
  functions, triggers, events) is a warning, not a failure. Such a backup
  restores, without those objects: a dump leaves the events out while the
  server's event scheduler is off, and the routines or triggers when
  `backup-mysqldump-options` drops `--routines` or `--triggers`. An object
  created or dropped since the backup is not a difference. When the source is
  down, the comparison is skipped and noted.

The verification server is a server outside the cluster marked for it (the
`replication_manager_schema.backup_verification_server` table, see above), or a replica of the
cluster designated for it. On an external server, replication-manager's own
schema of the source (`replication_manager_schema`, its jobs) is not loaded:
it is replication-manager's state, not data, and on a server replication-
manager monitors it would replace that server's own.

The comparison reads the statements of a dump as mysqldump and mariadb-dump
write them: the rows of each `INSERT`/`REPLACE ... VALUES` are counted, an
`INSERT ... SELECT` or a dump edited by hand may not count as written and
fail the comparison. The settings of a verification (the host and its
credential) are read once when it starts.

### A replica of the cluster as the verification server

`backup-verification-host` can name a replica of the cluster listed in
`db-servers-ignored-hosts` (never a failover candidate). Any other server of
the cluster is refused, the primary and a relay too: a test restore replaces
the data and the accounts of the server it loads into.

On such a replica the restore level is a reseed from the backup being
verified. Before the replica is touched, the backup is refused when the
replica could not replicate from its position afterwards: a replica
replicating with MySQL GTID needs a backup with a GTID set, and the primary
must still have the backup's position in its binary logs (MySQL: the GTIDs it
purged are all in the backup; MariaDB GTID: the backup is at or past the start
of its oldest binary log in each domain; positional: the backup's binary log
file is not purged). An older backup is verified on an external server.

1. the replica goes to maintenance (the proxies stop sending it traffic) and
   its replication stops;
2. the backup is loaded and compared, as on a verification server; its
   schemas are not dropped afterwards, they are the replica's data;
3. the events the load created enabled are set to `DISABLE ON SLAVE`
   (`DISABLE ON REPLICA` on MySQL and Percona from 8.2), as replication
   creates them on a replica, before its event scheduler comes back;
4. its binary logs are reset, its replication restarts from the backup's
   position (GTID or binary log file and position) and catches up, and it
   leaves maintenance (unless it was in maintenance before).

This proves more than a load into a separate server: the backup reseeds a
replica, and its recorded position is the one replication resumes from. The
replica is out of service during each verification at the restore level, and
after every backup with `backup-verification` at the restore level. The
comparison counts the rows of every table (`COUNT(*)`): on a large replica it
reads all its data once more. When the test restore fails once its load has
started, or `backup-verification-timeout` cancels it, the replica stays in
maintenance with its replication stopped: reseed it. When it fails before
anything is loaded (the replica's event scheduler, its session, its
replication), the replica's data is intact: its replication restarts and it
leaves maintenance.

If replication-manager stops during a verification, the backup's meta file
still says it runs: at its next start, replication-manager records it as
failed ("interrupted") and logs it, naming the verification server. When that
server is a replica of the cluster, the replica stays in maintenance, its
replication stopped, and its event scheduler off when it was on: reseed it and
switch its event scheduler back on.

## Result

The result is stored in the backup metadata (`verification`: level, status,
start and end time, error, notes, warnings) and in its meta file, and shown in
the backup list's status column by a shield: green for a backup that passed
the integrity level, blue for one that passed a test restore, amber for one
that passed but lacks objects its source has, red for a failure,
pulsing while a verification runs, a dashed outline when it was never
verified (its tooltip gives the details). Verifications run in a backup slot
(`backup-concurrent-slots`): one on demand waits for a free slot, then for the
logical backup of the cluster running, its archive push included; while it
reads a scheduled backup, the next logical backup of that server (which
rewrites the same file) waits for it, and the archive does not remove the
original of the backup it reads. These waits last at most
`backup-verification-timeout`, and never less than 4 hours (a short timeout
caps a test restore, not these waits): then the backup goes on (the
verification still reading fails; its log names the verification server, a
replica under a test restore then stays in maintenance: reseed it), the
archive removes the original, or a verification still waiting for a backup is
not run: on a backup with no verification result yet it is recorded as
skipped ("not run", shown in the backup list, no ERR00117); a backup that has
one keeps it, and the skip is only logged. The automatic one runs in the backup's own
slot, right after the backup, before its archive push, so that the archive can
not remove the original before it is verified: at the restore level, the
backup completes once the test restore has ended, which lengthens every
backup window by the test restore.

| State | |
|---|---|
| CINF0016 | a backup is being verified |
| ERR00117 | a server's last logical backup failed its verification: a restore from it would fail, take a new backup |
| WARN0248 | a server's last logical backup passed its test restore but lacks objects its source has: check `backup-mysqldump-options` and the event scheduler |
| WARN0253 | a registered backup (registered from a backup folder) failed its verification: it is not reseeded from nor archived without a new test restore, see [Backups placed in a backup folder](backup_folder_discovery.md) |

A registered backup is reseeded from on request only once proven, with
`backup-verification-registered-proven` (on by default), and its archive can
run a test restore first; see [Backups placed in a backup
folder](backup_folder_discovery.md).

A backup that passed a test restore (the restore level; an integrity pass
does not count), whose file is still on disk unchanged, is **proven** in the
restore catalog (its restic snapshot is not: the test restore loaded the local
file): an automatic rejoin
selector that requires it, `autorejoin-backup-selector-logical =
'{"proven":true}'`, only picks such a backup, and raises WARN0190 while no
server's last logical backup is proven. A rejoin with that selector checks the
picked file again before restoring it, and is refused when there is no proven
backup, or when the file changed since: it never restores another file instead.

ERR00117 stays raised while that backup is the server's last logical backup.
It clears when a new backup of the server is taken, or when the backup passes
a new verification (after the cause is fixed, e.g. a verification server
reachable again). A backup kept only in its archive (its original removed)
can not be verified from a file: verify its copy in the archive, or take a new backup. A reseed from such a backup,
asked by its id, does not verify it (verify it on demand from its snapshot, see
below): it fetches the backup from its snapshot
into a work directory, reads it as a restore does and checks its position
against its record and the primary (a test restore is never run for a reseed,
whatever `backup-verification` and `backup-verification-level` say, and no
verification result is recorded or replaced).

A logical restore (a reseed from a mysqldump backup) reads its backup first,
as the integrity level does, and refuses a truncated or damaged one before the
server is touched. It skips that read for a backup that passed a verification
and is unchanged since: the same size, modification time, inode and status
change time (for a splitdump directory, the same files, total size, newest
modification and change times, and the directory's inode) as when the
verification read it. A file replaced or rewritten since, even with its size and
modification time put back, is read again. Backups verified before the inode and
change time were recorded (replication-manager versions up to 3.1.44) are read
again once by their next restore, and are not proven, until they are verified
again: after an upgrade, run a test restore of a backup that must be proven
(Test restore, or `replication-manager-cli backup verify <id> --level restore`).

## A backup kept only in its archive

A mysqldump (single file or splitdump, plain or encrypted) or mydumper backup
whose original was removed (`backup-archive-remove-original`) or replaced by a
newer backup of its type lives only in a snapshot of the attached restic
archive. It is verified on demand (API, GUI, CLI), at either level, whatever
`backup-verification` says: that switch only governs the verification after a
backup, which never takes an archived backup nor a mydumper backup. A reseed
request never starts one.

The snapshot the catalogue records for the backup is fetched into a staging
directory of the source's backup directory (`.archive-restore-stage-*`, one at
a time per backup directory, shared with the reseed from an archived backup:
a verification that finds it in use is skipped, "not run"). The levels then
run on that copy, never on the file at the backup's path, which a newer backup
may own:

| | mysqldump, splitdump | mydumper |
|---|---|---|
| **integrity** | the checks above, on the fetched copy; an encrypted copy has its HMAC checked first | the metadata is finished (`Finished dump at`), a table file exists, the position (file, position and GTID) is the recorded one, and **every** dump file (`.sql`, `.sql.gz`, `.sql.zst`) is read to its end: a compressed file is checked by its checksum; a plain file only read, as mydumper records no size or digest. Not a SQL parse, not a restore |
| **restore** | integrity, then the load and comparison above, with the same host, credential and timeout | integrity, then the files' SQL is loaded **in-process** (not by myloader) with mydumper's statement boundary (a line ending in `;` with nothing after it: the bodies of triggers, routines and events carry no `DELIMITER`), in the order myloader documents (schemas, tables and sequences, data, triggers, routines and events, then views); each table's rows and each schema's objects are then compared with what the files hold |

The restore level of a mydumper backup is **not a myloader restore**, and its verdict is not myloader's
(the result says so in its notes, and the dashboard tags it "archive loaded (not myloader)"):

- It does not run threads, myloader's session settings, `--checksum` (the checksums and per-table row
  counts of the `metadata` file are not compared) or `CHANGE SOURCE`; the definer handling is the one of
  the splitdump restore (the statement is retried without `DEFINER` unless `backup-restore-definer-strict`).
- A folder with a schema that has no `-schema-create` file fails at this level, nothing loaded: the
  product restores a mydumper folder with myloader, which does not support it (from the product's analysis of
  myloader 0.17.1, not run here). The integrity level notes it.
- The system schemas (`mysql`, `sys`, ...) are not loaded, as the reseed of a fresh node does not load them.
- A folder taken with mydumper's LOAD DATA format (`.dat`, `.csv` files) is refused at this level: no SQL
  file of it carries rows. Only myloader restores it.
- It can still pass for a folder myloader refuses (a myloader version or option mismatch, a failing
  `--checksum`), and fail for a folder myloader restores (a construct the statement
  reader does not handle). The loader was written from mydumper 0.17.1's documented file layout
  (`doc/implementation/cluster/MYDUMPER_SPLITDUMP_LOAD_TEST_REPORT.md`); it has not yet been run against
  mydumper-produced files on a real server (named regression test: planned, not run).

When `backup-verification-host` is a replica of the cluster, the restore level
reseeds that replica from the historical backup, after its own check that the
primary still serves the backup's position (it refuses otherwise).

The result is the backup's `archiveVerification`, shown as its own tag in the
backup list (`archive verified`, `archive test restored`, ...). It names what
was read: `archive.archive`, `archive.snapshot`, `archive.backupId`,
`archive.artifact`, its sidecars, and the number, size and a SHA-256 digest of
the files fetched. It never replaces or edits `verification`, the result of a
verification of the file, and it does not count as the test restore of the
registered file that `backup-verification-registered-proven` asks for. The run
history (`verificationRuns`) names the snapshot of each such run. A run
interrupted by a stop of replication-manager is recorded as failed when it
starts again. The record of a backup that is not the last of its type is kept
in the global backup catalogue, not in a backup directory file (the file of its
path belongs to the newer backup).

A run waits for a backup slot after it is accepted and recorded in the history with the archive and snapshot it
was accepted for. When it gets its turn it reads that archive and snapshot or nothing: if the catalogue records
another by then (another archive attached, another snapshot recorded for the backup), the run ends as skipped,
"not run", naming both, and nothing is fetched. The staging checks the same pair again before it fetches.

The result does not gate a reseed. A reseed by ID of the same backup reads the copy itself and never reads
`archiveVerification`:

| `archiveVerification` | backup taken by replication-manager | registered backup (`backup-verification-registered-proven`) |
|---|---|---|
| absent | the reseed goes on | refused unless its file was test-restored (the file's own `verification`) |
| passed (either level) | the reseed goes on | as absent: it does not count as that test restore |
| failed (either level) | the reseed goes on; a warning in the log names the failed level and error when the failure is of the snapshot being fetched | as absent: the file's own failed verification refuses, an archive one does not |

`backup-verification` is not a reseed gate: a test restore can fail for the verification host's sake, and the
reseed checks the copy as the integrity level does before it touches the replica.

What the result proves: that the copy fetched from that snapshot, identified by
the digest, read as stated (integrity) or loaded and compared (restore). It does
not prove that the copy is the bytes the backup run wrote (no digest of a logical
backup is recorded).

The integrity level of a single-file mysqldump is as strict as its records: a dump written without comments only
gets a note, and a record that holds no binary log file has no position to match. An empty uncompressed dump whose
record holds no binary log file therefore passes the integrity level, with a total size of zero (which the record
does not write: `size` is omitted for zero). The reseed by ID does not accept such a copy: its staging asks for the
dump header and footer, and the request first checks the recorded position. A passed result says what was read; it
is neither a test restore nor a restore by myloader, and it does not identify the copy with the original backup.

When a reseed by ID fetches the copy, it compares the digest of the files it fetched with the digest the last
**passed** result of this backup recorded, for the same archive, snapshot and artifact, and says what it found in
the log of the request:

| the backup's last archive verification | the reseed |
|---|---|
| none | goes on, "no archive verification is recorded" |
| of another archive, snapshot or backup | goes on, "not of this copy" |
| failed, or running, for this snapshot | goes on (warning for a failed one) |
| passed, but it recorded no digest or no file count, or it read another artifact | goes on, "not comparable", whatever the count and the size of the copy |
| passed, same file count and total size as the copy (a recorded size of zero equals a copy of size zero), **same digest** | goes on: these files are the files that passed (never "the original") |
| passed, same file count and total size as the copy (zero included), **another digest** | **refused**, nothing is restored: the fetched files do not match what the passed verification recorded |
| passed, recorded size zero or absent (the record does not write a zero, so the two can not be told apart), and the copy has **another file count or total size** | goes on, "not comparable": the size may be missing |
| passed, recorded size above zero, **another file count or total size**, over the same scope | **refused**, nothing is restored: the same |
| passed, recorded size above zero, another file count or total size, but another scope (tool or sidecars) | goes on, "not comparable": the verification may have read other files |

The scope is the artifact, the tool and the sidecars (the integrity sidecar of an encrypted backup, the account
sidecar of a dump) the verification recorded; the file count, the size and the digest were taken over it. For a passed
result: one without a digest or a file count, or of another artifact, is not compared with anything. Otherwise a
copy with as many files and bytes as were recorded (a recorded size of zero, or none, equals a copy of size zero)
and another digest is refused whatever the recorded scope. Only when the count or the size
differs do a recorded size of zero or absent and another scope make the result not comparable. The refusal says
only that the fetched files and the verification record do not match; it does not say which of them is wrong. It is
no policy on verification: a missing, failed, running or skipped result, or one that is not comparable, is never a
reason to refuse. The comparison is made at the request, on the files the job then restores (the job refuses when a
staged file changed after it).

A run on a backup that has no meta file of its own (an older backup kept only in its archive, whose path is a newer
backup's) is recorded in the backup catalogue (`backups.json`, in the cluster's working directory). The API answers
only after the catalogue file holds the accepted run (a catalogue that cannot be written refuses the run), and the
result is written when the run ends; before this, both waited for the next monitoring tick. Only the active
replication-manager writes the catalogue.

## Large backups

The time a verification takes grows with the size of the backup; checking
whether a proven backup is unchanged does not (it reads the files' status, not
their content: one file for a single-file dump, one per file for a splitdump).

- **Integrity level**: the backup is read and decompressed once, end to end, on
  the replication-manager host. Decompression runs on one core, typically a few
  hundred MB of dump per second: count minutes per tens of GB, and more when the
  backup storage reads slower than that.
- **Restore level**: the whole backup is loaded into the verification server by
  replication-manager itself, over one connection, statement after statement (a
  splitdump file after file), then compared. For hundreds of GB, count hours,
  which can exceed the default `backup-verification-timeout` (4 hours): the test
  restore is then canceled and fails, and a replica used as the verification
  server stays in maintenance until it is reseeded.
- With `backup-verification` on, the automatic verification runs inside the
  backup's slot: every backup completes only once it has ended, so a restore
  level lengthens each backup window by a test restore.

For a cluster with large backups:

- keep `backup-verification-level = integrity` for the automatic verification,
  and run the restore level on demand (Test restore, `replication-manager-cli
  backup verify <id> --level restore --wait`), when a long run suits;
- raise `backup-verification-timeout` to what a test restore of that backup
  takes on the verification server, with margin;
- time one verification of each level on the cluster's own backup before
  relying on it: the figures above depend on the storage, the CPU and the
  verification server.
