# Config Sync (as built)

How replication-manager persists config and synchronizes it over git. This describes the
current implementation after the config-sync rework (commits `6197888df`, `678dfeb76`,
`46fe33147`).

## The two git repos — do not conflate them

| Repo | Config var | Direction | Who acts |
|---|---|---|---|
| **Config repo** | `GitUrl` | repman **→** git (push) and fetch/replay | Active repman pushes; peers replay its event log |
| **`.pull` repo** | `GitUrlPull` (cloud18) | BO **→** cluster (pull only) | Every node pulls, independent of active/standby |

- The **config repo** is how repman publishes its own config/state outward — the BO reads
  `agents.json` (agent cpu/mem) and the cluster `.toml` from it.
- The **`.pull` repo** is the **inbound** channel: the **back office sends config to clusters**
  by writing there; repman pulls it via `PullCloud18Configs()`. It is a **sibling** block in the
  serve loop (`if Cloud18 && GitUrlPull != ""`), *not* gated by the active status or the
  config-push logic, so the BO→cluster path works on every node regardless of arbitration role.

The rework below only touches the **config repo** save+push. The `.pull` BO channel is untouched.

## The -pull repository repairs itself (28/12/2026)

The `.pull` clone is read-only for replication-manager: the remote is always right, so the local
clone can always be brought back on it, by the instance itself, on the active and on the standby
alike (`PullCloud18Configs` runs on both). Before, any pull error deleted `.pull/.git` and recloned
at once, every pull cycle, and `CloneConfigFromGit` returned "already up-to-date" as an error, so
an unchanged repository was recloned every cycle too; a clone that could not finish within its
timeout left `.pull` without a repository for good, and a refused pull token was never renewed
(only a refused push asks the renewal, and the standby never pushes).

One classifier, `manager.ClassifyPullFailure` (`config/manager/pull_repair.go`), and one sync,
`ConfigManager.SyncPullRepo`, called from `server.syncPullRepo` (`server/server_git_pull_repair.go`):

| Failure | Action | State |
|---|---|---|
| none / up-to-date / empty remote | nothing | cleared |
| network, timeout, connection refused, git server 5xx or 429 | `.git` kept, next try spaced | GWARN003@git |
| token refused (401, 403) | `.git` kept, forced token renewal (`rotateCloud18GitTokens(conf, true)`, the push side's renewal), then the registration again through the Cloud18 realm when GitLab refuses it (GWARN022 when a person is needed) | GERR003@git, reason "the git server refused the pull token" |
| repository not found | `.git` kept | GERR003@git |
| anything else: the remote history rewritten (non-fast-forward, an orphan commit pushed with force), missing objects, a corrupt or missing `.git` | fetch + hard reset to the remote (`config.ForcePullFromRepo`, which now returns its errors); when that fails, a fresh shallow clone into `<working dir>/.tmp/repman-pull-clone-*`, its `.git` swapped in (`swapGitMetadata`, the old one kept until the new one is in place), then the remote head checked out over the working tree | cleared when repaired, GERR003@git when not |

- The clone is never removed before its replacement exists: a failed clone leaves `.pull` as it
  was. Untracked files of the working tree stay. A side clone left by a crash is removed by the
  next one (never more than one on disk, F3).
- The tries after a failure are spaced in pull cycles (`pullRetry`): 1, 2, 4, then every 8 cycles
  while it keeps failing, reset by a success. No new setting: the spacing follows the existing pull
  cadence. During a git server outage an instance asks it at most every 8 cycles, and never reclones.
- The token renewal is safe on a pair: each instance has its own project tokens, named after its
  arbitration unique id (`cloud18Declare`, #2528), and the renewal rotates the token it holds
  (self rotation), so a standby's renewal never revokes the active's token.
- An index replication-manager may not open is removed and the reset made again, before any
  reclone: a git command run as root inside `.pull` (`git status` refreshes the index) rewrites
  `.git/index` as root, and every pull and reset of the replication-manager user then fails with
  "open .pull/.git/index: permission denied" (seen on a dev instance, 28/12: one needless reclone).
  The index is derived data and its directory is the instance's own. Inspect `.pull` as the
  replication-manager user, never as root.
- A successful repair logs a WARN line "Cloud18 pull repository repaired by itself (reset|reclone)".
- Tests: `config/manager/pull_repair_test.go` (a local git remote: first clone, plain pull,
  rewritten history reset without reclone, corrupt `.git` recloned aside and swapped, failed reclone
  keeps the directory, 502/503/refused keep `.git` as a warning, 401/403 an error),
  `server/server_git_pull_repair_test.go` (spacing, the renewal asked on a standby, GERR003 vs
  GWARN003).

## Save is an event; the work is a callback

Config persistence is split so the heavy work never rides a caller's goroutine or the monitor tick:

- **`cluster.Save()`** — the **event**. Sets `IsNeedConfigSave`; no I/O. Every place that wants a
  save (API setters, topology changes, etc.) calls this (directly or via the `SaveConfig`
  dispatcher). `repman.Save()` is the same for the global/`[Default]` config.
- **`cluster.SaveCallBack()`** — the **work**: writes the cluster `.toml`, the runtime json
  (`agents.json`, `clusterstate.json`, `sla.json`, `queryrules.json`), and appends the peer
  event log (`event-changed.<id>.log`). Sets `IsNeedGitPush` when the config content actually
  changed. `repman.SaveCallBack()` = `SaveGlobalConfigs()` for the global config.
- **`ConfigManager.SaveConfig(cluster, wait)`** is now a queue-less **dispatcher**:
  `wait=false` → `Save()` (event); `wait=true` → `SaveCallBack()` (synchronous, for
  shutdown/register). No queue, no worker goroutine.

- **`cluster.WaitConfigSaved()`** — for a caller that must know its change is on disk before
  acting on it (the password rotation, a regtest's start config): asks `Save()`, then waits until
  `ConfigSavedAsOf()` (the *start* of the last save completed, a version file not written
  excluded) is after the ask. Bounded: two gate periods, 30 s at least. Never on the monitor tick.
  While a caller waits and no save completed since its ask (`WaitsConfigSave()`), the serve loop
  runs the same gate cycle within 5 ticks instead of at the next `counter%60`
  (`configSyncGate(false, false)`: no forced push, no `GWARN013` when a cycle is still running).
  A config change the waiter saved is then pushed by that cycle (dirty-gated push), not at the
  60-tick period. A
  regression test's start config used to wait up to two periods (about 2 minutes per test).

## The single config-sync gate (single writer)

One guarded goroutine in the serve loop (`counter%60`) is the **only** writer of config. It runs
**only on the active repman**, and if a prior cycle is still busy it skips and raises `GWARN013`
rather than blocking the monitor loop (go-git has no timeout — a hung pull once froze every state
producer). In order, on one goroutine (so no lock is needed for save-before-push):

1. **SAVE phase** — for every cluster, `SaveCallBack()` (config + runtime json + event log), then
   `repman.SaveGlobalConfigs()`. Runs every cycle so the `agents.json` BO feed stays fresh.
2. **PUSH phase** — dirty-gated: push only if a real config change happened (`IsNeedGitPush`, just
   set by step 1) **or** the periodic `GitMonitoringTicker` elapsed. `ReplayPeerConfigEvents()`
   (fetch+replay peer event logs) runs before `GitPush`, so the active absorbs peer events, then
   pushes. Dirty flags are cleared on dispatch; a failed push is recovered by the next timer cycle.

This replaced **two** older mechanisms: the per-cluster save queue (`ClusterManager` +
`processClusterQueue` worker goroutines + cond vars) **and** the redundant cluster-monitor-loop
save. In a single-writer model that machinery only existed to serialize concurrent savers that no
longer exist.

## Active/standby authority is server-level (`repman.Status`)

The gate is gated on **`repman.Status == ConstMonitorActif`**, not per-cluster `cluster.IsActive()`.

- `repman.Status` is the **arbitration-driven** server-level authority: under arbitration the
  repman starts standby and the **heartbeat** promotes it (CALM anti-peer resolution); without
  arbitration it is always active. The heartbeat then **pushes `repman.Status` down onto the
  clusters** — so `cluster.Status` is *derived* from it.
- Config-sync is a **server-level** concern (one repman, one git repo, one pusher), so the server
  status is the correct authority. Only the arbitration-elected active repman saves/pushes.
- During **split-brain**, per-cluster `cluster.Status` flaps (a cluster yields to standby) while
  `repman.Status` stays the **stable anchor**. Gating on `repman.Status` means the active repman
  keeps persisting **all** its clusters' config straight through a split-brain incident — exactly
  when the config and crash records most need saving. (The old code used `cluster.IsActive()` as a
  stand-in for "repman is active" before this server-level gate existed.)

## Dirty-gated push, decoupled from the agents feed

The original bug: config sync was chained to `GitMonitoringTicker`, the **same timer** that
throttles the `agents.json` feed. Slowing agents to hourly (the `1ac3fa9f5` interim) also slowed
DR/peer config sync to hourly. Now:

- **Config** pushes on `IsNeedGitPush` (dirty) within ~60s — independent of the agents cadence.
- **`GitMonitoringTicker`** is the periodic safety-net full push **and** the cadence on which the
  throttled `agents.json` is staged for the BO. It can be tuned for BO freshness without affecting
  config latency.

Result: commits are dominated by (throttled agents) + (rare real config changes), so the
`commits >= 10 → RefreshGitMetadata` reclone that pinned the active repman fires on a days
timescale instead of every ~50 min.

## The BO constraint and the staging whitelist

`agents.json` is runtime state, not config, but the **BO has no channel but git** to read agent
capacity — so it must keep flowing through the config repo. `PushConfigToGit` stages an explicit
**whitelist** (not `git add -A`): cluster `.toml`, `apps/*.toml`, `queryrules.json`,
`clusterstate.json`, `restic.config.bak`, `default.toml`, `event-changed.*.log`, and
`agents.json` **throttled** via `shouldStageAgents`/`gitAgentsSyncInterval`. `cache.toml` is
excluded; `sla.json` is never staged. Anything not on the list can churn freely with zero git
impact.

The throttle does not apply in a **forced cycle** (`forceStageAll`: after a metadata refresh, or
after the index was reset onto the remote head). The refresh clones with no checkout, so the
index starts empty and the commit holds only what this cycle stages: a throttled `agents.json`
was committed as deleted, and stayed deleted while its content did not change (an unchanged
file is never re-staged). With the refresh every 10 commits, every cluster's `agents.json`
vanished from the repo every few hours and the BO lost the cluster's nodes. Test:
`TestPushAfterRefreshKeepsAgentsJSON`.

## Staging is O(files), not O(files x tree) — and only what changed (#1852, 2026-09-30)

Observed on the preprod active: `GWARN013@gitsync` opened at every gate (~1550 times a day),
resolving 10 s later. Not the network (pull 1-2 s, push 90 ms): **`Total file add took 2m10s-2m46s`**.
go-git's `Worktree.Add(path)` computes the FULL worktree status (walk + hash of the ~650-file
checkout) before staging one path — 2-3.5 s per file — and the `CommitManager` added the ~67
whitelisted files one by one: quadratic, longer than the 120 s gate period, and 2.5 min of hashing
every 4 min on the active (the "git-sync starvation" of the monitoring loop).

- `addFileToCommit` stages with `AddWithOptions{Path, SkipStatus: true}`: the index update alone.
- `stageIfChanged`: a file is enqueued only when its content hash differs from `pushedHash` (the
  content as of the last SUCCESSFUL push, promoted from `pendingHash` after the push; a failed push
  drops `pendingHash` so the same files retry). Zero staged files → no commit, no push. `ForceFullStage()` re-stages everything once
  after a (re)clone, a metadata refresh or a reset of the local branch onto the remote head — the
  cases where the remote may not hold what `pushedHash` remembers. It is deliberately NOT tied to
  the gate's safety push: on preprod `git-monitoring-ticker=30` makes that push due at every gate.
  Log line per cycle: `Staged N changed files (M unchanged skipped, force=..) in X`.
- The gate times its phases and logs at WARN `Config sync cycle took X, longer than its Y period:
  save A, git push B` when a cycle overruns; GWARN013's text no longer asserts a network hang (a
  hung pull/push hits its own context timeout).

## Deferred follow-ups
- Rename `ConfigManager` → `GitManager` (what remains is git push/pull only) and rename the inner
  `GitManager` queue → `pushQueue`.
- Replace the git push/pull **worker queue** with direct calls + a single git-op mutex. This is
  deeper than the save-queue removal because the pull path crosses into server code
  (`PullCh`/`DonePullCh`, `PullCloud18Configs`), so it is its own change.
- Convert the remaining `ConfigManager.SaveConfig(cluster, false)` call sites to plain
  `cluster.Save()` (drop the dispatcher indirection for the event path).

## Safety notes
- crm is **production**; the config repo push is strictly *less* git activity than before (only on
  real change), and the `.pull` BO channel is untouched — so this is a safe reduction.
- The git push/pull worker still serializes push vs pull on the local working tree; keeping it is
  why the deeper git-queue removal is deferred rather than rushed.
