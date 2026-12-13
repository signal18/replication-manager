# Physical Reseed via SST (mariabackup / xtrabackup)

How replication-manager rebuilds a database node's whole dataset from a **physical
backup** (mariabackup or Percona xtrabackup) by streaming it over an SST channel.
This is the "reseed" / "SST reseed" path — used both as a manual operator action on
a slave and as one rung of the automatic crash-rejoin cascade.

> Scope: this documents the **as-built** monitor-side orchestration
> (`cluster/`, `server/`). The receiving end runs inside the DB host's **dbjob**
> agent (opens the SST receiver, runs `mariabackup --prepare` + copy-back, restarts
> the server); that agent is out of scope here and referenced where it matters.

---

## 1. Direction of the transfer (read this first)

**The monitor (replication-manager) is the SST _sender_.** It **dials** the target
DB host on its SST port and pushes the backup stream in:

```
cluster/cluster_sst.go — SSTRunSender():
    client, err := net.Dial("tcp", net.JoinHostPort(sv.Host, sv.SSTPort))
    if err != nil {
        return fmt.Errorf("SST Reseed failed connection to port %s server %s %s", ...)
    }
```

So the **receiver** must already be listening on the target — the dbjob agent opens
it (a `socat`/stream listener piped into `mariabackup`) when it picks up the reseed
task. This is why the classic failure is:

```
SST Reseed failed connection to port 4444 server db1.curepipe.svc.cloud18
  dial tcp 10.60.22.223:4444: connect: connection refused
```

= repman dialed the target's SST port but **nothing was listening** (dbjob/receiver
not up yet, mariadb service down, timing race, or a firewall). It is *not* the
backup being bad — it's the channel never opening.

---

## 2. Trigger points

### API
| Endpoint | Handler | Effect |
|----------|---------|--------|
| `GET …/servers/{server}/actions/reseed/physicalbackup` | `handlerMuxServerReseed` → `JobReseedPhysicalBackup("default")` | **mariabackup/xtrabackup SST reseed** |
| `GET …/servers/{server}/actions/reseed/logicalbackup` | → `JobReseedLogicalBackup` | mysqldump/mydumper restore |
| `GET …/servers/{server}/actions/reseed/logicalmaster` | → `RejoinDirectDump` | direct dump from the live master |
| `POST …/servers/{server}/actions/reseed-restic` | `handlerMuxServerReseedRestic` | reseed from a specific restic snapshot |
| `GET …/servers/{server}/actions/reseed-cancel` | `handlerMuxServerReseedCancel` | cancels `reseed{mariabackup,xtrabackup}`, `flashback{mariabackup,xtrabackup}` |

All are ACL-gated (`IsValidClusterACL`). `{backupMethod}` selects the family;
`physicalbackup` is the mariabackup path this doc covers.

### Automatic (crash-rejoin cascade)
When a failed/diverged leader rejoins, `cluster/crash.go` walks a method cascade —
**flashback → physical SST reseed → logical dump** — each rung gated by a flag
(`autorejoin-flashback`, `autorejoin-physical-backup`, `autorejoin-mysqldump` /
`autorejoin-logical-backup`). The physical rung calls the same
`JobReseedPhysicalBackup`. To exercise the reseed **in isolation** (e.g. on a
healthy slave), use the manual `reseed/physicalbackup` action instead of the rejoin
path.

---

## 3. Orchestration — `JobReseedPhysicalBackup` (`cluster/srv_job_backup.go:212`)

1. **Resolve tool.** `backtype = "default"` → `Conf.BackupPhysicalType`
   (`mariabackup` or `xtrabackup`). **Guard:** MariaDB ≥ 10.1 refuses `xtrabackup`
   (aborts the reseed for data safety).
2. **Preconditions.** Cluster must be discovered; a master must exist.
3. **Locate the backup file.** `<backtype>.xbtream[.gz]` in the master's backup
   directory — or a dedicated **backup server** if it holds the backup-type cookie
   and the file is present. If no file exists, the stale backup cookie is dropped
   and the reseed aborts: *"Cancelling reseed. No backup file found on master."*
4. **Version check.** `CheckPhysicalBackupToolVersion` — under
   `BackupRestoreVersionStrict`, a backup/restore tool-version mismatch aborts.
5. **Concurrency guard.** `TrySetInReseedBackup("reseed"+backtype)` — sets
   `IsReseeding`; a second reseed while one is in flight is blocked with
   *"Server is in reseeding state by …"*.
6. **PITR branch.** If the target is in point-in-time recovery, stop + `RESET SLAVE`
   first (ignoring error 1617).
7. **Queue the task.** `JobInsertTask(task, server.SSTPort, Conf.MonitorAddress)`
   writes a row into the target DB's job/task table — the **dbjob agent polls it**,
   and is told which **SST port** to open a receiver on and which monitor address to
   reach back to. (`…WithPayload` variant threads a JSON payload — backup path,
   type, PITR flag — for path-driven and restic-driven restores.)
8. **Stop the links.** `stopLinksForPhysicalRestore`: every channel stopped and recorded as the
   reseed's (WARN0252); the managed one positioned on the current master (`CHANGE MASTER …
   SLAVE_POS`, auto-position or positional by vendor) only when it points to it or does not
   exist yet; a link pointing to another source is left stopped, never moved (law T27,
   [BACKUP_COMPLETION.md](BACKUP_COMPLETION.md)). Skipped in PITR.

At this point the monitor has *armed* the reseed; the stream itself happens next.

---

## 4. The SST stream (`cluster/cluster_sst.go`)

- **Receiver (target/dbjob side):** listens on `SSTPort`; the monitor logs
  `"Listening for SST on port %d"` when it runs its own receiver variants
  (`SSTRunReceiverToFile` / `…ToGZip` / `…ToRestic`, used for the reverse direction —
  streaming backups *from* the DB; its lifecycle is in "The receiver of a physical backup" below).
- **Sender (monitor side):** `SSTRunSender` (whole file) or `SSTRunSenderStream`
  (streamed source) — `net.Dial` the target's `SSTPort` and `io.CopyBuffer` the
  backup in (buffer = `SSTSendBuffer`, default 16 KiB). Gzip may be decompressed
  **on the sender** per `shouldUncompressOnSenderForReseed()`
  (`cluster/backup_helpers.go`). SSL variants gate on `SchedulerReceiverUseSSL`.
- **Ports** come from `cluster.SstAvailablePorts` (`cluster/cluster.go`).

After the bytes land, the dbjob runs `mariabackup --prepare` + copy-back/move-back,
restarts the DB (`JobInsertTask("restart", …)`), and the monitor's slave re-point
(step 3.8) brings it back as a replica.

---

## 5. State & progress

- `ServerMonitor.IsReseeding` — human/GUI state; set by `TrySetInReseedBackup`,
  cleared on completion/cancel/error. `SetInReseedBackup` also unconditionally
  clears `reseedPhase` (both arming and releasing), so a phase from a prior
  reseed can never leak into the next one — and, on release (`value == ""`),
  calls `stopReseedProgress()` (nils `reseedInfo`, clears the rate window).
  Physical SST reseed has no single synchronous scope to `defer
  stopReseedProgress()` from the way the logical/splitdump/direct-stream paths
  do — `beginReseedProgress` runs inside `WaitAndSendSST`'s wait loop, but the
  outcome is only known inside a detached goroutine, and even that finishing
  (SST send done) isn't "done" (dbjob still has to apply the backup). Hooking
  the cleanup into `SetInReseedBackup("")` — the one signal every reseed path
  fires on true completion — is what actually closes it: without this,
  `assertReseedProgressStates` raises WARN0189 purely from `reseedInfo != nil`,
  independent of `IsReseeding`, so a finished/failed reseed would otherwise
  keep reporting as in-progress forever.
- **Phase** (`reseedPhase`, one of the `ReseedPhase*` constants in
  `restore_progress.go`, exposed as `ReseedProgressView.Phase`): set by
  `WaitAndSendSST` / `WaitAndSendSSTStream` (`cluster/srv_job_backup.go`) as the
  SST lifecycle advances —
  - `waiting_receiver` — armed, polling the target's job row for SQL state=2
    (dbjob's `pauseJob()` — receiver ready).
  - `sending_sst` — state=2 seen, actively streaming.
  - `applying_backup` — send finished; dbjob is running `mariabackup --prepare`
    + copy-back, not yet terminal. Not directly observed (repman has no signal
    for this dbjob-side sub-phase), only inferred from "send done, task not
    yet terminal."
- **Bytes/rate** (`reseedInfo` (`*ReseedProgress`), `reseedBytes`, `reseedTotal`,
  `reseedStart`, `reseedRateWindow` → the GUI's MB/s + percent): `beginReseedProgress`
  is called at the `sending_sst` transition.
  The SST send family itself (`SSTRunSendFile`, `SSTRunSendGzip`, `sstSendStream`
  — the last shared by `SSTRunSenderStream`/`…StreamSSL`) has **no knowledge of
  reseed at all**. It takes a `progress *SSTProgressSink` parameter (nil-able;
  `SSTProgressSink.AddBytes`/`SetTotal` are no-ops on a nil sink) and only ever
  calls that — it never touches `ServerMonitor` fields directly. This matters
  because `SSTRunSender` is **not reseed-only**: `UpgradeJobsScript`
  (`srv_job.go`) and the dummy-config sender (`srv_cnf.go`) call the same
  family for unrelated transfers. Gating on `sv.IsReseeding != ""` wouldn't
  actually separate the two, since a reseed can legitimately be in progress at
  the same time as one of those unrelated sends — the sink has to be an
  explicit per-call choice by the caller, not inferred from server state.
  `WaitAndSendSST`/`WaitAndSendSSTStream` pass `newReseedProgressSink(server)`
  (backed by `&server.reseedBytes`/`&server.reseedTotal`); `UpgradeJobsScript`
  and the dummy-config sender pass `nil`. `assertReseedProgressStates()` picks
  this up automatically once `reseedInfo` is non-nil, same as the
  logical/splitdump paths.
  **`SetTotal` (the percent-bar denominator) is called only where it's
  trustworthy** — bytes counted are always what's actually gone out over the
  wire, but the *denominator* to compare against differs by path:
  - `SSTRunSendFile` (raw send, no on-the-fly decompression): the on-disk file
    size — sent byte-for-byte, so it's exact.
  - `SSTRunSendGzip` (decompress-then-send): never calls `SetTotal`, so it stays
    0 (unknown). Bytes sent are the *decompressed* size; the on-disk file is
    compressed — the two numbers are unrelated, so there is no correct total
    to show.
  - `sstSendStream`: the opener's `expectedSize`, but **only** when `uncompress`
    is false. With `uncompress=true` the same compressed-vs-decompressed
    mismatch as `SSTRunSendGzip` applies.
  A physical reseed's progress bar therefore has real percent for the common
  raw-send case, and byte count + rate but no percent (same as the logical
  direct-stream path) when decompressing on the sender.
- **Cookies** (filesystem latches under the server datadir):
  `cookie_waitreseedmariabackup` / `…xtrabackup` / `cookie_waitresticreseed`.
  Set when a reseed is requested, checked/cleared in `cluster/srv_chk.go`
  (`HasWaitReseedMariabackupCookie` → `DelWaitReseedMariabackupCookie`).

---

## 6. Reading the logs (what to grep)

Log **modules** carry the story (enable verbosity / the relevant module):

| Module | Shows |
|--------|-------|
| `ConstLogModSST` | the transfer: `SST Reseed to port … server …`, `Listening for SST on port …`, `SST send/stream started/completed/failed …`, and the connection-refused error |
| `ConstLogModTask` | the task queue: `Receive reseed physical backup <tool> request for server …`, concurrency blocks |
| `ConstLogModBackupStream` | backup streaming details |
| `ConstLogModGeneral` | high-level `physical reseed restore failed …` from the API handler |

**Happy path (SST module):**
```
SST Reseed to port 4444 server <target>
SST send for reseedmariabackup started at <ts> (file: mariabackup.xbtream.gz)
SST streaming source: … to node: <target> port: 4444
Backup has been sent, closing connection!
SST send for reseedmariabackup completed in <dur>
```

**Failure — channel never opened (the port-4444 case):**
```
SST Reseed to port 4444 server <target>
SST Reseed failed connection to port 4444 server <target> dial tcp <ip>:4444: connect: connection refused
```
→ the receiver/dbjob wasn't listening. Check: is the target's mariadb service +
dbjob agent up? did the reseed task actually reach the target's task table
(`ConstLogModTask`)? is the SST port reachable (firewall)? For crash-rejoin,
confirm the target reached a state where the dbjob opens the receiver.

**Failure — send died mid-stream:**
```
SST send for reseedmariabackup failed after <dur>: <err>
Backup failed to send, closing connection!
```
→ channel opened but the copy broke (network drop, target restarted, disk full on
the receiver). This is distinct from "connection refused".

---

## 7. Testing a standalone slave reseed on a running cluster

To verify the mariabackup reseed **outside** the crash-rejoin flow:

1. Ensure a **physical backup exists** (Maintenance → Backups shows a
   `mariabackup` Success, or run `SwitchSchedulerBackupPhysical` / trigger a backup).
2. Pick a **slave** and call
   `GET …/servers/{slave}/actions/reseed/physicalbackup`.
3. Watch the **SST** and **Task** log modules (above). Success = the full happy-path
   sequence and the slave rejoining replication (`SLAVE_POS`) with no divergence.
4. If it aborts on *"connection refused"*, the data/backup is fine — it's the SST
   channel; debug the receiver/dbjob side, not the backup.
5. `reseed-cancel` clears an in-flight/stuck `reseedmariabackup` task.

---

*Related: crash-rejoin cascade and lost-events flow (`cluster/crash.go`,
`SPLIT_BRAIN_ORCHESTRATION.md`); restore/backup selection (`restore_selector.go`);
restic reseed (`srv_job_restic.go`).*

## A backup without a binary log position

A physical backup gets its position from the backup tool's log line (`MySQL binlog position:
filename '...', position '...', GTID of the last change '...'`), parsed by `ParseLogEntries`. The
GTID may be empty (a server without GTID, Galera among them): the file and position are kept.
`WriteBackupMetadata` waits for that line at most `binlogMetaWaitTimeout` (5 minutes) and not at
all when the server has no binary log. Without it, the metadata is written with no position and
a warning, and the backup slot is freed (#2250).

Such a backup restores as usual: a physical reseed reads the position from the restored files,
not from the metadata. A point-in-time restore with binary logs needs the metadata's position to
start the replay, so `ReseedPointInTime` refuses it for a backup without one, before anything is
restored (#2256). Without a start, the replay would begin at the oldest binlog and apply again
what the backup already holds. A point-in-time restore without binary logs is unchanged.

A position line that arrives after the deadline is still parsed into the server's physical
backup metadata. The metadata file was already written without it; the next backup's metadata
replaces it.

## The receiver of a physical backup

The stream of a physical backup (the DB host's `mariabackup`/`xtrabackup` piped to repman) has one
receiver per backup, and the backup owns it.

- **Opens:** `JobBackupPhysicalWithOptions` opens it on the backup's destination
  (`openPhysicalBackupReceiver`, a staging name when backup-encryption is on). In
  `scheduler-jobs-mode = api` it records the receiver's port (`registerPhysicalBackupReceiver`)
  before `JobInsertTask` publishes the task, so the jobs script can never ask before the port exists.
- **Lookup:** the jobs script asks `receive-task/mariabackup` (or `xtrabackup`), as often as it
  likes. The handler opens nothing: it answers the recorded port (`PhysicalBackupReceiverPort`), or
  `500 No physical backup <task> waiting for its stream on <server>` when no backup waits. A
  second receiver on the same file, never used, would rewrite the finished backup when its accept
  deadline ends. In SQL mode the port comes from the jobs table.
- **Ends:** at the end of the stream, or at the accept deadline when nobody connects
  (`tcp_con_handle_to_file` / `…_to_gzip`): it forgets its port (`releasePhysicalBackupReceiver`, a
  compare-and-delete, so a newer backup's port is kept), then `jobFinishReceiveFile(task, streamed)`.
- **`streamed`:** bytes were received, then EOF, with no read or write error. It is transport
  only: not proof that the sender sent everything, nor that the backup is valid. A receiver that is not
  `streamed` frees what it held but never completes, publishes, archives or sizes the backup, and
  sets no cookie; a gzip receiver that got no byte does not close its writer (that would write an
  empty member over the start of a backup another writer completed); a backup another
  receiver completed stays completed.
- **Completes:** with encryption on, the artifact is encrypted and published first; then
  `Completed` is set, under `backupMetaMutex` (`completeReceivedPhysicalBackup`). The job's `done`
  (`MarkBackupPhysicalDone`) sets the backup cookie only for a completed backup; if it came first,
  the receiver's end sets it. The job's `error` sets `SourceJobFailed` (under `backupMetaMutex`), which
  discards a staged stream or withdraws an encrypted artifact already published. In API mode
  this happens in `failPhysicalBackupRun`, BEFORE the terminal state is published: the receiver
  waits for that state, then writes the metadata and (backup-keep-until-valid) rolls back to the
  previous backup, so a handler running after the state could withdraw or rewrite that previous
  backup. The handler does not write the metadata; the receiver does.

Limits: a stream cut by the sender that still ends with a clean EOF is not detected. A done is not
a backup in SQL mode too (#2557): `AfterJobProcess` calls `MarkBackupPhysicalDone`, and a stream
that ended cleanly completes only when its artifact validates (holds data, an xbstream for
mariabackup and xtrabackup, a tar for pg_basebackup); otherwise the run ends failed, with an end
time and its reason, WARN0366 and WARN0115 ([BACKUP_COMPLETION.md](BACKUP_COMPLETION.md)).

A reseed that gives up waiting for its jobs (they never report ready to receive), whose stream is
cut, or whose recovery fails, opens WARN0410 with why until the next reseed of the server.
