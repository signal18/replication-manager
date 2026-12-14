# Restic output: snapshot lists streamed, standard error bounded

`utils/backupmgr/restic.go`, `restic_stderr.go`, `restic_snapshots_json.go`, `utils/misc/tailbuffer.go`.
Issue #2542 (follow-up of #2537), pull request #2591 (develop), #2604 (release/3.1).

## Why

Every restic command runs through one runner. Before this change it held two things whole in memory:

- **The snapshot list.** `restic snapshots --json` prints the whole list as one JSON value. The fetch
  and the purge captured that output completely, then decoded it. A repository with 100,000
  snapshots cost about 350 MiB of heap at the peak.
- **The standard error.** It was kept in a `bytes.Buffer` without a limit. A restic run that prints
  a lot on stderr (a repository in a bad state, a network loop) grew the monitor's memory with it.

Both break the perpetual-monitoring invariant (F3, F4, T18): a backup feature must never be able to
grow repman's memory without a bound.

Measured on synthetic workloads:

| Workload | Before | After |
|---|---:|---:|
| 100k snapshots, peak heap increase | 349.5 MiB | 94.9 MiB |
| 100k snapshots, cumulative allocations | 413.7 MiB | 173.1 MiB |
| 64 MiB of stderr, peak heap increase | 170.4 MiB | 2.5 MiB |

The cost is time: 494 ms to 543 ms for the list, 86 ms to 206 ms for the stderr (it is now scanned).

## The runner: `runResticWith`

`runResticWith(ctx, args, loglevel, resticRunOpts)` is the one way restic is run. `RunCommand`,
the snapshot listings and the callers that classify stderr all go through it. It returns a
`resticRunResult` (stdout when asked, the stderr information, the consumer's error) and the run's
error.

Unchanged by this work: the operation timeout applied when the context has no deadline, the
cancellation, the process-group kill on the deadline, `WaitDelay`, and both OS pipes read to EOF.

`resticRunOpts` chooses what happens to stdout:

| Option | Stdout |
|---|---|
| `captureStdout` | returned whole (small outputs: `unlock`, the commands that always did) |
| `onStdoutLine` | each line handed to the caller, cut at `resticMaxLoggedLine` |
| `stdoutConsumer` | read by the consumer while restic prints it (the snapshot lists) |
| none | only logged at debug |

### The consumer contract

`stdoutConsumer func(r io.Reader) error` runs in its own goroutine, fed by a pipe from restic's
stdout.

- It may return early, on an error. The runner then reads the rest of the pipe itself, so restic
  is never blocked writing its stdout, and the run still ends.
- A panic in the consumer is recovered and becomes its error (`runStdoutConsumer`).
- The pipe's writer is closed right after `cmd.Run` returns, and the runner joins the consumer
  before it returns. A caller reading what the consumer set (the decoded list) after the runner
  returned sees a finished value.
- The consumer must make progress only by reading `r`: no lock, no channel, no blocking call. A
  blocked consumer would block restic, and with it the backup worker.

## Snapshot lists: `decodeResticSnapshots`

`runSnapshotsJSON` runs `snapshots --json` with a consumer that decodes the list one snapshot at a
time (`decodeResticSnapshots`, `encoding/json`'s `Decoder`, token by token). No copy of the whole
output is made; the decoder's buffer grows only to the largest single snapshot.

It accepts exactly what `json.Unmarshal` into `[]BackupSnapshot` accepted:

- `null` gives a nil list, `[]` an empty one;
- unknown fields are ignored;
- only white space may follow the value. Trailing content is checked in a fixed buffer, never
  decoded.

One documented difference: `json.Unmarshal` counted the array's own level against the 10,000-level
nesting limit, and each element is now decoded alone. A list whose deepest element nests exactly
10,000 levels was refused and is now accepted. restic prints flat objects, so this never happens
with restic.

**Failure keeps the previous state.** The list is used only when both the command and the decoding
succeeded:

- the fetch (`FetchRepo`) keeps the cached list when either fails;
- the purge (`purgeWithRules`) applies no retention policy to a partial list: it forgets nothing.

The decoded list itself still grows with the number of snapshots in the repository: it is the cache
the GUI and the purge read. Capping it is a separate question, not part of this change.

## Standard error: kept tail, facts over the whole stream

The runner writes stderr into a `resticStderrScanner`, which does two things on every write:

1. **Keeps the end** in a `misc.TailBuffer`: the last `misc.DefaultTailSize` bytes (64 KiB). This
   is the text that goes into error messages and logs. When bytes were dropped, a
   `[restic stderr: …]` line first says so.
2. **Computes facts over every byte**, with bounded state (the tail, a 32 KiB scratch, a few bytes
   per pattern). Patterns split across two writes and UTF-8 sequences cut between writes are
   handled.

The result is `ResticStderrInfo`:

| Field | Meaning |
|---|---|
| `Text` | the kept end, for messages only |
| `Bytes`, `Dropped`, `Truncated()` | the complete length, the bytes not kept |
| `Sum` | SHA-256 of the complete stderr |
| `Blank` | the stderr is only white space |
| `InitRequired` | the repository is not initialised ("repository does not exist", "is there a repository", "please initialize the repository", case-insensitive) |
| `FatalLine` | a line starts with `Fatal:` once trimmed (restic's own fatal error) |
| `WrongPassword`, `DoesNotExist`, `IsThereARepository` | the case-sensitive markers the archive code tested |

**Callers decide on the facts, never on `Text`.** This is the point of the split: a long stderr
could push a "wrong password" line out of the kept end. A caller reading only the end would then
see "repository missing" and run `init` over a repository it cannot read.

- `validateRepoAccessReadOnly` returns "init required" from `InitRequired`.
- The archive probes (`cluster/cluster_archive.go` `probeArchive`, `SizeArchive`, and
  `cluster_archive_catalog.go`) read the facts through `backupmgr.ResticStderrFacts(err, stderr)`.
  It returns the facts the error carries when it is a `*ResticCommandError`, else it computes them
  from the bytes it is given.
- `UnlockRepo` on develop fails on `FatalLine`.
- The repeated-init-error backoff compares `initErrorIdentity`: the length and SHA-256 of the
  complete error, a fixed-size key. Two errors with the same end but a different beginning are not
  taken for the same error, and nothing unbounded is retained.

`ResticCommandError` keeps the runner's error as its `Error()` and `Unwrap()`, so `errors.Is` and
`errors.As` still find `context.Canceled`, `context.DeadlineExceeded` and `*exec.ExitError`.

## The bound and its setting

`TailBuffer` has no unbounded mode: a size of 0 or less gives the default (64 KiB), and any size is
capped at `misc.MaxTailSize` (1 MiB). Its `Write` always takes all of its input and never fails, so
a copy from restic's pipe never stops early. The bound is always on (T14's exception for
perpetual-monitoring safety): only its size could ever be tuned.

`ResticManager.stderrMaxSize` exists, but nothing sets it: it is 0 and the default applies. Making
it a configuration key is a maintainer decision (no new parameter without asking). Until then the
limit is an internal constant, and a truncation is logged, not tracked as a state.

## release/3.1

The backport (#2604) is the same change with one difference. On 3.1, `UnlockRepo` keeps its earlier
check: the unlock succeeded when stdout or the kept stderr says "successfully removed" or "no locks
were found". develop had replaced that check with `FatalLine` in an earlier change that was not
backported. The 3.1 check now reads the bounded text. In theory a stderr longer than 64 KiB could cut
the marker and report a good unlock as failed; `restic unlock` prints a line or two.

## Tests

- `utils/misc/tailbuffer_test.go`: the kept end, the default size and the cap.
- `utils/backupmgr/restic_stderr_test.go`: every fact over a complete stream, markers split across
  writes, cut UTF-8, a marker outside the kept tail still seen.
- `utils/backupmgr/restic_snapshots_json_test.go`: parity with `json.Unmarshal` (null, empty,
  unknown fields, trailing content, malformed input).
- `utils/backupmgr/restic_runcommand_stream_test.go`: stdout and stderr together, a consumer that
  returns early or panics, timeout and cancellation.
- `cluster/cluster_archive_restic_classify_test.go`: the archive classification when the
  decisive line comes first and the stderr is longer than the tail.
- Reported in #2591: runs against real restic 0.14.0 and 0.18.1.

Not yet run: the multi-product Docker regtest (T13) on the backup and restic paths.
