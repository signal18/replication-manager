# Unified rejoin design — one rejoin, one crash (2026-07-15)

Design agreed with Stephane after the split-brain rejoin work of 2026-07-14/15.
NOT YET IMPLEMENTED — this is the target to build (carefully, rested), replacing
the fragmented election-specific paths added during the night.

## What a failover guarantees (the maintainer's rule, 2026-11-27)

- **A failover is the AP choice**: availability, at the cost of the transactions the old master had
  not sent to any replica yet.
- **Semi-sync is a guarantee between the master and a replica, never between the master and the
  client.** An acknowledgement proves the transaction reached a replica; nothing tells the server or
  repman whether the application received its OK (a connection can drop right after the commit,
  MDEV-31596). So repman cannot know which lost transactions the client considers done.
- **Hence: the new master is the truth; the old master rewinds** (flashback, REJOIN_FLASHBACK.md, or
  reseed); **the lost transactions are kept, never replayed by repman**: captured before the rejoin
  (autorejoin-backup-binlog), shown in the lost-events viewer with the exact replay command (F11);
  the operator, who knows the application, decides (F1).
- Replaying them automatically was considered and rejected: a client who retried, or a user who saw a
  payment missing and paid again, would be charged twice (FAILOVER_CATCH_UP.md). Holding all traffic
  until the old master returns is not a failover any more.
- The semi-sync state is still used where it gives a replica fact: choosing the candidate, and the
  guards of the flashback binlog drop (an async old master only).

## Principle

**A rejoin is a rejoin. A crash is a crash.** Single-repman and election
(arbitration / multi-repman) are NOT two rejoin implementations. They differ in
exactly ONE thing: *where the crash record comes from*. Everything downstream is
one shared path that cannot tell the difference.

- Single repman / majority: the crash is generated locally by its own failover.
- Minority: the crash is fetched from the peer's durable failoverHistory.

Once the record is a normal crash in the node's own store, the rejoin is identical.

## Target flow (one RejoinMaster)

```
RejoinMaster(server):
    crash = getCrashFromJoiner(server)          # local crash

    if crash == nil and Conf.Arbitration:       # THE only election-specific step
        fetchMasterFromPeer() -> materialize the peer crash as a NORMAL crash
        crash = getCrashFromJoiner(server)       # now it is just "a crash"

    # --- from here, ONE shared path, no election awareness ---
    if crash != nil:
        if cluster.master == nil:
            master = server matching crash.ElectedMasterURL   # crash names the winner
        if crash has divergence (delta):
            capture lost events; flashback or SST under the elected master
        else:
            re-slave on CURRENT GTID (no capture, nothing diverged)
    else:
        re-slave on CURRENT GTID                 # no crash / peer unreachable / transient split

    # exactly ONE attempt; then a VISIBLE STATE either way; never a retry storm
```

## The rejoin is self-terminating (the loop's proper end)

The cycle is NOT nonsense — it has a correct ending, and the ending is the rejoin
EXECUTION itself. Every rejoin ends by doing two things atomically:

1. **Remove the crash from the working set** (`Crashes`), and
2. **Preserve it in history** (`FailoverHistory`) **stamped with the rejoin RESULT.**

The result records the outcome / why:
`success | no-crash-found | not-flashback-able | no-rejoin-method | peer-unreachable | ...`

Consequences:

- **Execution consumes its own crash.** After ONE rejoin the working crash is gone
  (it lives in history with a result), so there is no per-tick re-fetch, no purge
  race, no storm. The rejoin execution is the terminator — not a timer, not a
  state-classification, not the HasAllDbUp purge.
- **The history result drives the visible state.** One record tells the operator
  it rejoined clean, or exactly why it could not.
- **Retry is EXPLICIT, never automatic:** "replaying a rejoin on a previously
  failed rejoin is just a copy back from crash history to the working crash."
  A deliberate re-arm (operator action, or a controlled condition) that grants
  exactly ONE more attempt. Not a loop.

This closes the 2026-07-14/15 loop directly: the minority fetched from the peer,
the rejoin failed (DDL + no SST), and NOTHING marked it attempted, so it
re-fetched forever. Under this law the failed rejoin writes the crash to history
with `result = no-rejoin-method`, and re-fetch is REFUSED because the event is
already recorded as attempted — until someone explicitly copies it back.

Re-fetch guard (minority peer source): materialize a peer crash into the working
set ONLY if that event is not already in our history with a result. Same event =
same (loser URL, elected URL, peer failover ts). Already-attempted => leave it in
history with its state, do nothing.

## Execution model — RejoinMaster runs in a goroutine (async by design)

*(Added 2026-07-23 — this was implicit in the code but never written down, and its
absence led the topology caller to run synchronously.)*

A rejoin can run a logical/physical reseed that takes minutes, hours, or days. It
MUST NOT run on the monitor tick, or the entire cluster loop — health checks,
failover, everything — freezes for the whole restore.

So `RejoinMaster` is **always spawned asynchronously**, and is safe to fire per tick:

- `go server.RejoinMaster()` at every edge that detects a server needing rejoin:
  the Failed→up edge (`srv.go`), the armed/operator path (`crash.go`), and the
  topology extra-master path (`cluster_topo.go`).
- **Re-entrancy** is guarded by `server.rejoinInProgress` (atomic CompareAndSwap):
  a second spawn while one is running returns immediately, so per-tick spawning
  never stacks duplicates.
- **One-shot** is guarded by `rejoinAlreadyAttempted` (crash-history result): once
  the first attempt records a result, later spawns are no-ops until an explicit
  re-arm. (This is the "Retry is EXPLICIT, never automatic" law above.)

### The reseed stays async; the RECORD is reconciled at TRUE completion

The reseed does NOT need to be synchronous — the monitor loop is never blocked
(rejoin is a goroutine; the logical handler is `trackTickGoroutine`). The one thing
the async restore broke was the **record**: `finishRejoin` fired at ARM time and
stamped `success` before the restore had run.

**The trap I fell into first (and the review caught):** there is no reliable
"the reseed returned" signal to hook. **Every** reseed method arms a DETACHED
goroutine and returns before the restore runs:

| Reseed method | Arming call | What it does | Completion signal |
|---|---|---|---|
| logical backup | `ProcessReseedLogical` (WARN0075, off-tick) | runs the restore in the tick goroutine, `StartSlave`, clears `IsReseeding` | `IsReseeding` clear |
| physical SST | `ProcessReseedPhysical` (WARN0074) | `go WaitAndSendSST → go SSTRunSender`, **returns `nil` immediately** | `IsReseeding` clear (in the goroutine) |
| direct mysqldump | `RejoinDirectDump` | `go JobRejoinMysqldumpFromSource`, **returns `nil` immediately**, no WARN state | `IsReseeding` clear (`defer`) |

So reconciling in the WARN0074/WARN0075 handlers on their return value was wrong:
physical would stamp success at *arm* time, and direct-mysqldump (no WARN state)
would never reconcile at all — leaving `reseedFromRejoin` set forever and
permanently blocking `RejoinMaster` for that server.

**Fix (2026-07-23) — reconcile from OBSERVED health at the ONE shared completion
signal (`IsReseeding` clears):**

- **`recordOrDeferRejoin(server, err)`** (`srv_rejoin.go`): arm failed → record now;
  else (reseed in flight, `HasAnyReseedingState()`) set `reseedFromRejoin` +
  `rejoinReseedStart`, return **without** recording.
- **`reconcileDeferredRejoinReseeds()`** (`srv_lostevents.go`, per tick, before
  `assertRejoinResultStates`): for each server with `reseedFromRejoin` set —
  - still reseeding → hold; surface a generic `WARN0189` "rejoin reseed in progress,
    started T" for methods without byte instrumentation (instrumented ones are shown
    by `assertReseedProgressStates`);
  - `IsReseeding` cleared (completed) → record from observed health: a **healthy
    slave of the current master** is `success`, otherwise `failed`. finishRejoin
    first, then clear the marker (one-shot has no gap).
- **Self-correcting:** a node still establishing replication right after the reseed
  is rewritten `failed → recovered` by `assertRejoinResultStates` once it becomes a
  healthy slave — so a transient `failed` never sticks.
- **One-shot hold:** `RejoinMaster` early-returns while pending
  (`HasAnyReseedingState() || reseedFromRejoin.Load()`).
- **Never a retry:** one record, one-shot; retry stays EXPLICIT (operator re-arm).

The WARN0074/WARN0075 handlers no longer reconcile — they only *execute* the reseed
(for rejoin and non-rejoin triggers alike).

### Status
- ✅ All rejoin call sites are `go`-spawned (topology caller fixed 2026-07-23).
- ✅ Async-reseed rejoin record reconciled at completion (2026-07-23): rejoin
  history records the real restore outcome, not arm-time success. Scope: the
  `Autoseed` → `ReseedMasterSST` path (logical + physical). Flashback and
  operator-method paths are unchanged — their restores are synchronous or
  operator-observed, so their arm-time record is already the real result.

## Rejoin workflow — triggers, gates, and the state each path emits

*(Added 2026-07-23. Map of `RejoinMaster` in `srv_rejoin.go` as built.)*

### Triggers — every one is async (`go`-spawned)
| Edge | Site | When |
|---|---|---|
| Failed→up | `srv.go:759` | a monitored server that was Failed comes back standalone |
| Armed / operator | `crash.go:511` | a re-armed crash (operator chose a method in the delta viewer) |
| Topology extra-master | `cluster_topo.go:320` | a 2nd node still acts as master (colocated old master after split-brain; never got a Failed→up edge) |

### Entry gates — each returns WITHOUT acting (top of `RejoinMaster`)
| Gate | Condition | Why |
|---|---|---|
| re-entrancy | `rejoinInProgress` CAS fails | one rejoin goroutine per server |
| active-passive | `Conf.ActivePassive` | a passive node never rejoins |
| wsrep | `TopoMultiMasterWsrep` | Galera self-heals |
| in failover | `StateMachine.IsInFailover()` | never rejoin mid-failover |
| **reseed in flight** | `HasAnyReseedingState() \|\| reseedFromRejoin` | rejoin not finished — its record lands at reseed completion; hold the one-shot *(2026-07-23)* |
| **one-shot** | `rejoinAlreadyAttempted(url)` | a result already sits in crash history → done until explicit re-arm |

### Role resolution (before the rejoin paths)
- No local crash + `Conf.Arbitration` → `fetchMasterFromPeer()` materializes the peer verdict as a normal crash (the crash SOURCE).
- **Winner** (`getCrashFromMaster` names this server) → **crown it master**, `return` (it is the elected master, not a rejoiner — no result recorded).
- `cluster.master == nil` + crash names `ElectedMasterURL` → adopt that master, then converge with the paths below.

### The paths (server ≠ master → a returning replica / old master)
Prelude for all: `WARN0022` (server ≠ master) + `RejoinScript`. If `MultiMasterGrouprep` → `StartGroupReplication` and stop.

**A. `crash == nil` (no divergence record) → raises `ERR00066`, then:**

| Sub-path | Gate | Restore action | Result recorded |
|---|---|---|---|
| old master | `oldMaster.URL == server.URL` | `refuseRestoreIfNotFresh` first (#2579), then `RejoinMasterSST` (flashback/SST) | `success` / `no-rejoin-method` / `restore-refused` (not proven fresh: nothing restored, nothing attached) |
| **fresh-provision seed** | `Conf.Autoseed` | `ReseedMasterSST` → logical/physical backup or direct mysqldump (all async) | **deferred** → observed-health outcome at reseed completion (`success` / `failed`, self-corrects to `recovered`) |
| peer unreachable | `Conf.Arbitration && peerFetchTried && peerFetchErr` | fence read-only, NO re-slave | `peer-unreachable` (RETRYABLE — not terminal) |
| default | — | `attachAsReadOnlySlave` on current GTID | `no-divergence` |

A node recorded `restore-refused` stays out of the cluster (StandAlone, its data kept) until an operator reseeds,
attaches or re-arms it. What the operator sees with `autoseed` off, the default: the log line `Automatic restore
refused on <node>: not a fresh node, <reason>`, the result in the rejoin history (a failed rejoin in the GUI), and
WARN0186 naming the node and `restore-refused`, raised at every tick by `assertRejoinResultStates` until the node
replicates from its elected master (the outcome is then reconciled to `recovered` and the warning closes, #2656).
With `autoseed` on, WARN0237 (why the node is not fresh) is open as well.

**B. `crash != nil` (divergence record) →**
- if `AutorejoinBackupBinlog` → capture the lost tail first (`freezeThenCaptureLostEvents`).
- if `crash.RejoinMethod != ""` (operator chose) → `rejoinWithMethod`: flashback / logical-dump / logical-bkp / physical-bkp / ignore-force / reset-master-reslave / bootstrap-ftwrl / script → `success` / `no-divergence` / `not-flashback-able` / `no-rejoin-method`.
- else automatic → `rejoinMasterIncremental` (flashback):
  - success → `success` (or `no-divergence` if the delta was empty),
  - fail → `RejoinMasterSST`; on its failure → `not-flashback-able` (diverged + DDL) or `no-rejoin-method`, and **always** `attachAsReadOnlySlave` (fenced RO — never a floating writable standalone; strict mode then guards a divergent tail as SlaveErr).

If no master is discovered at all, RejoinMaster falls through to rediscover from `lastmaster` (no rejoin/record).

### Result states (`finishRejoin` → crash history, one-shot)
`success` · `no-divergence` · `not-flashback-able` · `no-rejoin-method` · `peer-unreachable` · `failed` · `restore-refused` · `recovered`
(`recovered` = a previously-`failed` rejoin whose node later became a healthy slave by other means — reconciled so history stops showing a stale failure.)

### Dashboard states raised during the workflow
`WARN0022` (server ≠ master) · `ERR00066` (no-crash SST/reseed) · `ERR00063` (extra master) · `WARN0074`/`WARN0075` (physical/logical reseed armed) · `WARN0114` (super-read-only blocks the reseed) · `WARN0189` (reseed in progress — byte progress or generic "started T").

### Reseed record timing (the async-reseed reconcile)
- **All** rejoin reseeds are async (each arms a detached goroutine and returns nil).
  `recordOrDeferRejoin` sets `reseedFromRejoin` + `rejoinReseedStart`.
- `reconcileDeferredRejoinReseeds` (per tick) records `finishRejoin` from **observed
  health** at the ONE shared completion signal — `IsReseeding` clearing — not from any
  arming call's return. `RejoinMaster` holds the one-shot via `reseedFromRejoin`
  meanwhile. See "The reseed stays async; the RECORD is reconciled at TRUE completion".

## Reseed progress instrumentation (WARN0189)

*(Added 2026-07-23.)*

A reseed can run for hours; without progress it shows only a silent "processing".
The mechanism (`restore_progress.go`):

- **`startReseedProgress(info, reader, total)`** stamps the server (`reseedInfo`,
  `reseedBytes`, `reseedTotal`, `reseedStart`) and returns a `countingReader` that
  tallies bytes streamed through it. `total` is the compressed backup size (0 =
  unknown). `defer stopReseedProgress()` clears it.
- **`assertReseedProgressStates()`** runs **per tick** (`cluster_topo.go:158`) and,
  for any server with a live `reseedInfo`, raises **`WARN0189`** with a human line:
  `"<streamed> streamed out of <total> compressed backup, started 14:32:01 (1h23m, avg 45M/s)"`.
  Rate is the average over elapsed (per-table speed varies too much for instantaneous).

### Coverage — what is and isn't byte-instrumented
| Reseed path | Byte progress? |
|---|---|
| `JobReseedMysqldump` (monolithic `mysqldump.sql.gz`) | ✅ yes |
| native-Go splitdump loader (`fix/splitdump-native-restore` PR #1627) | ✅ yes (per-shard accumulating counter) |
| splitdump via mysql CLI (this branch) | ❌ no |
| physical / restic | ❌ no |

### Generic fallback so a rejoin ALWAYS shows progress (proof-of-work)
Independent of byte instrumentation, `reconcileDeferredRejoinReseeds` raises a
**generic `WARN0189`** — `"rejoin reseed in progress, started 14:32:01 (3m12s)"` —
from `rejoinReseedStart` for any rejoin-armed reseed whose method has no byte
counter (physical SST, direct mysqldump, CLI splitdump). So the GUI always shows a
running rejoin (generic timer), and upgrades to `<streamed> out of <total>` when the
method instruments bytes. The progress line landing its true outcome at completion
is the visible proof that the reconciliation works.

### To instrument splitdump (the multi-file shape)
`countingReader` accumulates into a single `reseedBytes` atomic, so the multi-file
restore fits with a small change to the reset semantics:
1. **Once**, before the restore: set `reseedTotal = Σ shard sizes`, `reseedBytes = 0`,
   `reseedStart = now`, `reseedInfo = {Backup: dir}` (a start-without-reset variant,
   since the current `startReseedProgress` resets bytes on every call).
2. Wrap **each shard's file reader** with a plain `countingReader` (adds to the
   shared `reseedBytes`), so bytes accumulate across all shards.
3. `stopReseedProgress()` at the end.

Then WARN0189 reports the same live line for a splitdump reload. Same hook applies to
the native-Go loader (wrap each shard's `os.Open` reader before pgzip).

## What this deletes (the night's fragmentation)

- `rejoinFromElection` (srv_rejoin.go) — was a SECOND rejoin. Delete.
- topology extra-master branch calling `getFreshCrashForLoser` (cluster_topo.go)
  — was a THIRD rejoin driven from topology per tick (the loop source). Delete.
- `consumeServedCrashes` (crash.go) — wrong deletion path (ate GUI history). Delete.

The election contributes ONLY a crash SOURCE ("no local crash -> try the peer"),
feeding the same `getCrashFromJoiner`, so the shared path is election-blind.

## Design requirements (Stephane's, this session)

1. **No crash -> re-slave on current GTID.** No divergence record means nothing
   diverged (or we could not learn what did): point the returning server at the
   master on current GTID, safely, no capture.
2. **Always a visible state.** Every outcome raises a state the operator sees:
   "last split-brain rejoined, no divergence", "rejoin pending: peer verdict
   unavailable", "rejoin needs manual repair (not flashback-able, no SST)", etc.
   The state IS the handoff — replaces silent behaviour and retry storms.
3. **One attempt, never retry.** Once a rejoin is entered for an event, it does
   not loop; it ends in a state. A genuinely NEW election gets its own attempt.
4. **Rejoin is based on crash HISTORY (durable), not the transient working set.**
   The transient `Crashes` is purged on heal; the record driving a multi-tick
   rejoin must be durable. Minority must persist the fetched peer crash into its
   own durable history (so it also appears in node1's viewer and survives restart).
5. **Real-world robustness.** The failure this replaces is not just the sim bug:
   a transient split where the peer does not answer, a peer momentarily down, etc.
   must all resolve to a safe re-slave + visible state, never a loop.

## Crash vs crash history (the distinction that was blurred)

- `Crashes` (`dbServersCrashes`) — recovery WORKING SET, purged on all-db-up.
  Read by `getCrashFromJoiner` (drives the rejoin). Transient BY DESIGN.
- `FailoverHistory` (`failoverHistory`) — durable, for PITR + the divergence
  viewer, loaded from `failover.<ts>.json`. Survives restart.

We already read the peer's DURABLE history (fetchMasterFromPeer, correct). The
gap: on the local side we only wrote to the TRANSIENT `Crashes`, never to durable
history — so the record vanished to the purge mid-rejoin and had to be re-fetched
every tick (the loop). Requirement 4 closes this.

## Side-effect check already done (single-repman is safe)

Verified 2026-07-15 that the split-brain-time / age gating does NOT touch the
single-repman failover+rejoin path:
- Normal rejoin uses `getCrashFromJoiner` (master!=nil branch, srv_rejoin.go:74/88)
  — matches by URL only, NO age cap, NO split-brain-time filter.
- `fetchMasterFromPeer`'s `SplitBrainStartTs` gate is unreachable with no peer
  (early return on empty `ArbitrationPeerHosts`).
- `rejoinFromElection`'s age cap is in the master==nil branch, which a
  single-repman-post-failover (master!=nil) never enters.
- ONE spot to add a regtest: the new topology extra-master path (age-capped) is
  the only new age-gated code a single-repman path can reach — belt-and-suspenders
  with getCrashFromJoiner today, but prove it. (Moot once that branch is deleted.)

## Implementation plan — concrete, function by function

What each code change DOES (documented before coding, per Stephane's process rule).

### crash.go — DONE (struct only, no behaviour yet)
- `Crash.RejoinResult` (string) + `RejoinResultTs` (int64): the outcome stamped
  when the rejoin execution ends. `""` = not yet attempted. Codes: success,
  no-divergence, not-flashback-able, no-rejoin-method, peer-unreachable, failed.

### crash.go — to add
- `finishRejoin(url, result)`: the LOOP TERMINATOR. Finds the working crash for
  `url`, stamps `RejoinResult`+`RejoinResultTs`, MOVES it out of `cluster.Crashes`
  into durable `FailoverHistory` (StoreLastN) and Saves the `failover.<ts>.json`,
  then raises the visible state for that result. After this the working set has no
  crash for `url` → nothing re-drives automatically.
- `rejoinAlreadyAttempted(url) bool`: true if `FailoverHistory` holds a crash for
  `url` that already carries a `RejoinResult` (and is from THIS split window, not a
  stale prior run). The re-fetch/re-run guard.
- `rearmRejoin(url)`: EXPLICIT retry — copies the history crash for `url` back into
  the working set with `RejoinResult` cleared. Grants exactly one more attempt.
  (Wired to an operator API action later; not automatic.)
- DELETE `getFreshCrashForLoser`, `crashMaxVerdictAge`, `consumeServedCrashes`
  (night's fragmentation; the terminator replaces the age cap and the wrong purge).

### cluster_split.go — "moving peer crash recovery at rejoin"
- Keep `fetchMasterFromPeer` (reads the peer's DURABLE failoverHistory — correct).
- The materialize step (append to `cluster.Crashes`) gains ONE guard: skip if
  `rejoinAlreadyAttempted(url)` — so a peer crash already tried is NOT pulled back
  in (kills the re-fetch loop). Keep the `SplitBrainStartTs` stale guard.
- REMOVE the resolve-time prefetch I added in ArbitratorHandler: the fetch now
  happens on demand inside RejoinMaster (the crash SOURCE), so no separate prefetch.

### srv_rejoin.go — the ONE unified RejoinMaster
- At the TOP, before the master==nil/!=nil split:
  - if `rejoinAlreadyAttempted(server)` → re-raise its state and `return` (idempotent
    per tick, truly one-shot).
  - `crash = getCrashFromJoiner(server)`; if nil AND `Conf.Arbitration` →
    `fetchMasterFromPeer()` (the crash SOURCE), then `getCrashFromJoiner` again.
  - if `cluster.master == nil` AND crash names `ElectedMasterURL` → adopt that
    server as master (crash answers "who won"); the two branches converge.
- Existing flashback/SST internals are REUSED unchanged, but every exit path ends
  by calling `finishRejoin(server.URL, <result>)`:
  - incremental/flashback OK → success
  - not flashback-able + no SST method armed → no-rejoin-method (fence RO, state)
  - crash == nil, no divergence → re-slave on current GTID → no-divergence
  - crash == nil but `rejoinAlreadyAttempted` was false and peer unreachable →
    peer-unreachable (state, no blind re-slave)
- DELETE `rejoinFromElection` (folded into the above).

### cluster_topo.go — reach the ONE path, don't reimplement it
- Extra-master branch: keep `SetState(ERR00063)`, and call `go extra.RejoinMaster()`
  (async — see "Execution model" below) — NO getFreshCrashForLoser, NO age gate.
  RejoinMaster is one-shot via finishRejoin, so the per-tick topology call is
  harmless after the first attempt (crash in history-with-result →
  rejoinAlreadyAttempted true → returns). This is how the COLOCATED old master
  (never gets a Failed->up edge on the minority) reaches the unified rejoin.
- REMOVE the `consumeServedCrashes()` call.
- NOTE (2026-07-23): this branch historically called `extra.RejoinMaster()`
  **synchronously** — the one rejoin caller that ran on the monitor tick. That is
  why the reseed had to be decoupled (arm WARN0075 and return). It is now
  `go`-spawned like the others; see "Execution model".

### States (config/error.go) — the visible outcomes
- Reuse WARN0184 (flashback-able) / WARN0185 (not flashback-able) where they fit;
  add codes for: rejoin succeeded no-divergence (INFO), rejoin needs manual repair
  (no method), rejoin pending peer-unreachable. Asserted from the history result so
  they persist until the operator acts / re-arms.

## Operator rejoin choices (GUI delta viewer) — design

Once a rejoin ends unresolved (WARN0186 needs-repair), the operator picks HOW to
rejoin from the Last Divergence viewer. The choice = the METHOD the ONE re-armed
attempt uses. Built on rearmRejoin (copy history->working set, one attempt), now
carrying a chosen method that OVERRIDES the config-flag cascade for that attempt.

Choices -> existing functions (no new recovery code, just routing):
- `flashback`        -> `rejoinMasterFlashBack(crash)`   (row-DML reversible only)
- `logical-backup`   -> `JobFlashbackLogicalBackup()`     (Conf.AutorejoinLogicalBackup path)
- `physical-backup`  -> `JobFlashbackPhysicalBackup()`    (Conf.AutorejoinPhysicalBackup path)
- `logical-dump`     -> `RejoinDirectDump()`              (mysqldump from master; AutorejoinMysqldump path)
- `ignore-delta-force` -> force re-slave on current GTID, DISCARDING a divergent delta
     (operator accepts the data loss; RESET MASTER + attach). ~ rejoinMasterAsSlave forced.
- `reset-master-reslave` -> RESET MASTER on the failed slave + re-slave: clears a stuck
     GTID/binlog position (e.g. strict-mode out-of-order SlaveErr) and restarts clean
     replication. The manual repair Stephane does by hand today.

Mechanism:
1. `Crash.RejoinMethod` (string): the operator's chosen method for the next attempt,
   set by rearmRejoin, cleared when the attempt ends.
2. `rearmRejoin(url, method)`: copy the history crash back to the working set,
   clear RejoinResult, set RejoinMethod. Grants exactly one attempt with that method.
3. RejoinMaster: when `crash.RejoinMethod != ""` route directly to the chosen
   function (bypass the auto flashback/SST cascade); finishRejoin records the
   outcome as always. `ignore-delta-force` bypasses capture entirely.
4. API: `POST /api/clusters/{cl}/servers/{id}/actions/rejoin/{method}` (cluster-admin
   grant) -> rearmRejoin. Returns the method armed.
5. GUI: the Last Divergence viewer shows the delta + verdict and a button row of the
   choices. ALL choices are ALWAYS selectable — do NOT limit testing: flashback is
   offered even when `!crash.DeltaFlashable` (trying it and watching it fail is a
   valid test; finishRejoin records the outcome). The verdict is informational, not
   a gate. `ignore-delta-force` keeps a confirm dialog (data loss) — a safety
   acknowledgement, not a restriction on which methods can run.

SCOPE NOTE: backend (RejoinMethod + rearmRejoin(method) + RejoinMaster routing) +
API endpoint are small and self-contained. The React viewer buttons are the bigger
piece and can land after the backend is proven. Every method must be runnable on
any crash so all recovery paths are testable end to end.

## Build order (rested)

1. Revert `consumeServedCrashes` and its call.
2. Persist the materialized peer crash into durable history (requirement 4).
3. Fold peer-fetch into `RejoinMaster` as the no-local-crash crash source; delete
   `rejoinFromElection` and the topology `getFreshCrashForLoser` branch.
4. No-crash -> current-GTID re-slave endpoint (requirement 1).
5. One-attempt + visible states (requirements 2, 3); freshness applied once, shared.
6. Regtest: single-repman failover+rejoin unchanged; minority rejoin via the same
   path; transient-split / peer-unreachable -> safe re-slave + state, no loop.

## Staleness guards (2026-09-14, #1793 — the belair replication ring)

**Incident.** During a rolling restart on dbaas-fr-2 the switchover promoted db2; nine seconds
later db2's state edge fired `RejoinMaster(db2)`. db2 had no local crash, arbitration is on, so
the rejoin fetched the peer's verdict — the DR's LAST `failoverHistory` entry, a **4-day-old**
crash naming db2 as the loser and db1 as the winner. `fetchMasterFromPeer` only checks staleness
against `SplitBrainStartTs`, which is 0 outside a split, so the entry was materialized, db2 was
treated as the old master and `CHANGE MASTER TO db1` ran **on the live master**: a ring, both
sides writable, then "reconciled to recovered" because db2 was indeed replicating from db1.

**Two guards, both anchored on `Cluster.MasterChangeTs`** (stamped in `SetMaster` on a real
transition and at the end of `MasterFailover` for failover AND switchover):

1. `rejoinWouldDemoteMaster(server)` — at the top of `RejoinMaster`, after the one-shot: the
   CURRENT master is never re-slaved unless a crash **newer than its promotion** names it as the
   loser (`getCrashFromJoiner`). No crash, or an older one → skip with an INFO line. A newer crash
   (the split-brain colocated old master whose pointer was just re-designated) still passes.
2. `peerCrashStaleReason(last)` — in `fetchMasterFromPeer`, before materializing: outside a split
   brain an entry that predates `MasterChangeTs`, or that names the live master as the loser, is
   history, not a verdict. During a split the existing `SplitBrainStartTs` guard applies instead.

The one-shot terminator (`rejoinAlreadyAttempted`) is unchanged: it covers entries that already
carry a result; these guards cover the never-attempted stale entry it could not see.

**Tests.** Unit: `srv_rejoin_guard_test.go`. Regtest: `testRejoinStaleCrashKeepsMaster` seeds a
stale crash naming the master as loser, fires `RejoinMaster` on the master, and asserts the
topology stays master-slave (no channel on the master, slave still replicating).

## Unprovision leaves repman with nothing of the old life (2026-09-30, `ForgetInstance`)

Observed on dev3 while validating the zfs quota template: db2 was unprovisioned and provisioned
again, came up as a fresh standalone, the automatic rejoin fired once on the Failed→up edge, logged
"Rejoining standalone server" and stopped: `rejoinAlreadyAttempted` found in the failover history
a terminal outcome ("no-divergence", 2026-09-19) for the OLD db2 and treated the new one as a retry
of that event. Unprovision only dropped three cookies and `Crashes`; the history on disk, the datadir
and the per-instance memory survived, and there is no API to rejoin a standalone without crash
history (the cluster-level rejoin resolves its target from `LatestCrashURL`).

Rule: **a successful unprovision is a clean slate on repman's side too**, on disk and in memory,
without a restart. `cluster.ForgetInstance(server)` (cluster/prov_forget.go), on every unprovision
success path (`Unprovision`, `UnprovisionDatabaseService`; `ForgetProxyInstance` for
`UnprovisionProxyService` and the proxy loop):

1. every FILE of the server datadir is deleted, the directory tree is kept (Stéphane: keep the
   structure), `log/ var/ init/` ensured, the log tailers re-armed on the new files;
2. every crash event whose failed server is the instance is deleted from disk (`crash-bin-<ts>/`
   with its binlog delta, and the legacy `failover.<ts>.json`), `Crashes` filtered, and
   `FailoverHistory` rebuilt from what remains on disk (`LoadFailoverHistory`);
3. the tracked per-instance memory is reset: fail count, `IsReseeding`, `reseedFromRejoin`, the
   resize in-flight marks, the consumed axes, `DBUConsumed`, and the ResourceManager drops the
   consumed reading (`SetConsumed(k, nil)` now deletes the key).

Nothing here changes the rejoin's one-shot-per-event rule: an unprovisioned instance simply has no
events left. The declared side (config, plan, agents) is untouched. Test:
`TestForgetInstance_CleanSlateWithoutRestart`.

## MySQL without GTID and the archive-less outcome (2026-10-28, #2226)

Seen on a MySQL 8.0 cluster provisioned without the `mysqlgtid` tag (`gtid_mode=OFF`): after a failover
the elected master, now an extra master, was rejoined under the old one every tick, each attempt
`Error 1777 ... GTID_MODE = OFF`, each ending "no-divergence". Three causes, three fixes:

- `SetReplicationGTIDCurrentPosFromServer` / `SetReplicationGTIDSlavePosFromServer` chose
  `MASTER_AUTO_POSITION` from the version alone. They now go through `mysqlGTIDRejoinError`: `gtid_mode`
  `ON` on the source, `ON` or `ON_PERMISSIVE` on the replica, and `force-slave-no-gtid` off. Otherwise
  they return `errNoMySQLGTID`, naming the cause, without sending anything: without GTID there is no
  position to rejoin on, and positional coordinates are needed. It reads `gtid_mode` itself, not
  `HasMySQLGTID`, which is also true for `enforce_gtid_consistency=ON` with `gtid_mode` still OFF (the
  first step of the OFF → ON migration).
- `attachAsReadOnlySlave` returns the CHANGE MASTER error (and no longer starts the channel after a
  failed CHANGE). The no-crash rejoin then ends `failed` (WARN0186), not `no-divergence`.
- `finishCrash` never kept the outcome of a rejoin without a crash: it built a marker with no archive and
  the rebuild from disk (`LoadFailoverHistory`) had nothing of it, so `rejoinAlreadyAttempted` was false at
  the next tick. The marker now goes into `FailoverHistory` and the rebuild keeps the newest one per server
  (`rejoinMarkers`, bounded by the servers). `forgetRejoinMarker` drops it when the server comes back
  after a failure (a new event is owed its attempt) and in `ForgetInstance`. These slice swaps, and
  the reads of the one-shot guard and of the re-arm, take `rejoinMarkerMu`, a leaf lock: `Ping` runs one
  goroutine per server.
- Found by the re-arm test: `rearmRejoin` with the automatic method (`""`) produced a copy the one-shot
  guard could not tell apart from the outcome it came from, so the re-arm never ran. The copy is now
  marked `Rearmed`, which the guard honours like a chosen method, and `finishCrash` clears it.

Provisioning adds the `mysqlgtid` tag (`addMySQLGTIDTag`) when the image repository's last segment is
`mysql`, `mysql-server`, `percona` or `percona-server`. That excludes Percona XtraDB Cluster and any
name that merely contains `mysql`, and group replication or Galera topologies are skipped too. The tag
is added only while no database server runs (`hasDatabaseServerUp`). Failed counts as down. Suspect
counts as down only while the server has never answered in this process (`neverAnswered`: its version is
still the `serverVersionPlaceholder` it is created with, MySQL 0.0.0), since a running server goes Suspect on
one failed ping. A failed version read leaves an empty version without a flavor, which counts as answered. ErrorAuth
counts as up: the server runs and only refuses our login. Accepted limit: right after a restart of
replication-manager, before the first ping, a running server is Suspect with no version, so a
`Bootstrap` issued in that window would add the tag: `ProvisionServices` also runs from
`Bootstrap` on an existing cluster, and turning GTID on for running servers is an operator procedure.

Not fixed here: the old master was designated master again when it came back, its replica having
reconnected to it on its own; which topology rule did it is not in the logs (topology module not
logged) and is to be reproduced on a cluster without GTID.

