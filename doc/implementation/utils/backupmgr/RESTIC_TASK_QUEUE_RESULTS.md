# Restic task queue: every task leaving the queue delivers its result

`utils/backupmgr/restic.go`. A task queued with a result channel (`resultCh`, capacity 1: a
backup push from `AddBackupTaskWithOptions`, a restore) is waited on by its caller.
`cluster.(*ServerMonitor).backupResticWith` (behind `BackupRestic`) waits on it in a goroutine
whose deferred function clears the in-archive flag (`InResticLogicalBackup` /
`InResticPhysicalBackup`); while that flag is set, `IsInBackup()` is true and the logical and
physical backups wait (WARN0110), as do the reseed from a chosen backup and the registered
backups' change check.

So a task that leaves the queue always gets a result and its channel closed, whichever way it
leaves:

| Way out | Result |
|---|---|
| run by the worker | the task's result (`FinalizeCurrentTask`, sent with a 5 s timeout) |
| dropped by a repository wipe | error `task dropped: a repository wipe is in progress` |
| `CancelTask` (API `task-queue/cancel/{id}`) | error `task cancelled` (#2110) |
| `ClearQueue` (API `task-queue/reset`) | error `task queue reset` (#2110) |

A removed task never ran, so nothing else wrote or closed its channel: the send under
`repo.Mutex` does not block (capacity 1) and the channel is closed once. A caller without a
reader (the restore) loses nothing: the buffered result is dropped with the task.

Before #2110, Cancel and Reset removed the task without a result: the push goroutine waited
forever, the flag stayed set, and every backup waited until replication-manager restarted.

Tests: `utils/backupmgr/restic_cancel_result_test.go` (a queued backup task cancelled or reset
delivers an error result and closes its channel), `cluster/restic_cancel_flag_test.go` (a
`BackupRestic` push cancelled or reset clears its in-archive flag). Both fail on the code
before #2110.

## Every restic command ends: output read to its end, a deadline on each run (#2537)

The worker runs one task at a time, so a restic command that never returns freezes the queue
of its cluster for good. That happened once the snapshot list passed 64 KB: `restic snapshots
--json` prints it as one line, the `bufio.Scanner` that read stdout stopped with "token too
long" and stopped reading, restic blocked writing to its full pipe, the stderr reader waited for
an EOF that never came, and `RunCommand` (started with `exec.Command`, no deadline) waited on
both.

Now `RunCommand`, `RunCommandWithContext` and `runBackupCommand` share one runner (`runRestic`):

- stdout and stderr are `exec.Cmd` writers (`misc.LineWriter`): `exec` reads both pipes to EOF,
  lines of any length; a line is cut only for the log (64 KB), captured output stays whole.
- every run has a deadline: the caller's context deadline, else `backup-restic-timeout`
  (`GetOperationTimeout`, also added inside `runRestic` when a caller's context has none); the
  start log line gives it. restic runs in its own process group: at the deadline the group gets
  SIGINT (`cmd.Cancel`, restic removes its lock), restic is killed `resticWaitDelay` (30 s)
  later, `WaitDelay` closes the pipes even when a grandchild (the ssh of an sftp repository)
  keeps them open, and the rest of the group is killed, never left an orphan.
- a line cut for the log is not handed to the archive push's progress parser.
- the task then fails with a timeout error, which raises its archive state (WARN0093 for a
  fetch) like any other failure; the next task runs.

`misc.ReadLines` is the same reader for an `io.Reader`; the backup/reseed tool log copiers
(`copyLogs*`, `myDumperCopyLogs`) and the replication/analytic plugin status readers use it.

Tests: `utils/misc/linewriter_test.go`, `utils/backupmgr/restic_runcommand_pipe_test.go` (hangs
on the code before #2537), `utils/backupmgr/restic_runcommand_timeout_test.go`.
