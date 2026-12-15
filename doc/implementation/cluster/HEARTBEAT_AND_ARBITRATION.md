# Heartbeat and Arbitration Technical Documentation

## Overview

Replication-manager uses a two-level heartbeat and arbitration system for high-availability between two repman instances (active/DR). The system detects network partitions (split brain), computes majority from a 3-node quorum (this repman, peer repman, external arbitrator), and uses the external arbitrator to elect which instance manages each cluster.

## Three-Node Quorum

The arbitration system forms a 3-node quorum:

1. **This repman instance**
2. **Peer repman instance** — checked via HTTP GET `/api/heartbeat`
3. **External arbitrator** — checked via HTTP POST `/heartbeat` and `/arbitrator`

Majority requires 2 out of 3 reachable. The code tracks three boolean flags per cluster:

| Flag | Meaning | Set by |
|------|---------|--------|
| `IsSplitBrain` | Peer repman unreachable | `server.HeartbeatPeerSplitBrain()` → propagated to clusters |
| `IsFailedArbitrator` | Arbitrator unreachable | `cluster.SetArbitratorReport()` and `cluster.arbitratorElection()` |
| `IsLostMajority` | More than half of database servers failed | `cluster.LostMajority()` called in `SetArbitratorReport()` |

Quorum states:

| Peer | Arbitrator | State | Action |
|------|-----------|-------|--------|
| Reachable | Reachable | In Majority | Normal operation, no election needed |
| Reachable | Unreachable | In Majority | No election possible but peer visible |
| Unreachable | Reachable | In Majority (split brain) | Election via arbitrator decides Active/Standby |
| Unreachable | Unreachable | Lost Majority | Should go Standby — isolated, unsafe to manage |

## Architecture: Two Levels

### Server Level — Peer Split Brain Detection

**File**: `server/server.go` — `Heartbeat()` and `HeartbeatPeerSplitBrain()`

The server-level heartbeat runs periodically (every `monitoring-ticker` seconds) and pings each peer repman instance via HTTP GET to `/api/heartbeat`.

- **Peer reachable** → `SplitBrain = false`
- **Peer unreachable** → `SplitBrain = true`

The `SplitBrain` state is propagated to all clusters: `cl.IsSplitBrain = repman.SplitBrain`.

**Heartbeat exchange**: Each repman exposes `/api/heartbeat` (handler in `server/http.go`) which returns:
```json
{"uuid": "...", "id": N, "secret": "...", "status": "A|S"}
```
The `status` field is `repman.Status`. The `Heartbeat` struct also has `Cluster`, `Master`, `Hosts`, `Failed` fields but these are NOT populated at the server level (only used at cluster level for arbitrator communication).

**Server-level state**: `repman.SplitBrain` (bool, exposed as `"splitBrain"` in `/api/monitor` JSON). The server level does not directly determine Active/Standby — that is computed at cluster level via elections.

### Cluster Level — Arbitrator Reporting and Election

**File**: `cluster/cluster_split.go` — `ArbitratorHandler()`

Each cluster runs its own arbitrator handler per-cluster in the monitor loop. **It does NOT ping the peer.** It only communicates with the **external arbitrator service** and only when `IsSplitBrain == true`.

#### Flow when IsSplitBrain is true:

1. **Eligibility check**: `IsEligibleForArbitration()` — arbitration unlocked on this instance for its release line (`config.ArbitrationUnlocked`, below), or `Cloud18GitUser != ""` AND a paid plan (support/partner/support-services). If not eligible, sets `IsSplitBrainBck = IsSplitBrain` (consuming the transition) and returns.

2. **Heartbeat**: `SetArbitratorReport()` (`cluster/cluster_set.go`):
   - Computes `IsLostMajority` via `LostMajority()` — checks if more than half of database servers in the cluster are failed
   - HTTP POST to arbitrator's `/heartbeat` endpoint with: `uuid`, `secret`, `cluster`, `master` URL, `id` (ArbitrationSasUniqueId), `status` (cluster Active/Standby), `hosts` (server count), `failed` (failed server count)
   - On failure: sets `IsFailedArbitrator = true`
   - On success: sets `IsFailedArbitrator = false`

3. **Election**: `arbitratorElection()` — runs **every tick** during split-brain (not just on transition):
   - HTTP POST to arbitrator's `/arbitrator` endpoint with: `uuid`, `secret`, `cluster`, `master`, `id`, `status`, `hosts`, `failed`
   - On failure: sets `IsFailedArbitrator = true`
   - On "winner": `SetActiveStatus("A")` — cluster becomes Active
   - On "loser": `SetActiveStatus("S")` — cluster becomes Standby, calls `LostArbitration()` if master differs from winner's master (reattaches failed master to winner's master via GTID rejoin)

4. Updates `IsSplitBrainBck = IsSplitBrain`

**Important**: Heartbeat runs BEFORE election every tick. This matters because `WriteHeartbeat` (via INSERT OR REPLACE without status column) resets `status='E'` to `status='U'`. The election then re-evaluates and writes `status='E'` for the winner. If both instances report the same master, `WriteHeartbeat` preserves the existing election status. If masters diverge (`count(distinct master) > 1`), it resets all elections to force a new one.

#### Why election runs every tick (not one-shot)

During split-brain, the election must run continuously because:
- **Master comparison**: Each tick re-checks which master each side sees — critical for detecting split-brain resolution
- **Status recovery**: If one repman instance is stopped, the other needs to re-elect on the next tick to take over as Active
- **Heartbeat destroys election status**: `WriteHeartbeat` uses INSERT OR REPLACE which resets `status='E'` back to default `'U'`, so the election must re-assert the winner every tick

#### Election transfer on peer stop

When one repman instance stops (e.g., for maintenance), the remaining instance's `ArbitratorHandler` continues running every tick during split-brain. The stopped instance's heartbeat row goes stale (date > 10 seconds ago). The `RequestArbitration` algorithm filters stale rows, so the remaining instance wins the election and becomes Active on all its clusters.

**Critical path**: `CheckFailed()` runs on every monitor, active or standby (since the 2026-07-07 "3.0 failover model", which removed the `!cluster.IsActive()` early return). Its `ActiveArbitration` condition is `failoverArbitrationCheck()`: nothing is asked while the master is healthy; once it has failed, a **standby whose active peer is alive** (arbitration on, no split brain: the server-level peer heartbeat still answers) does not ask the arbitrator and does not fail over, and `ERR00022` stays open (#2040); in every other case the verdict of `isActiveArbitration()` decides. Reason: the active never reports to the arbitrator in calm, so its lease looks silent, and a standby that detected the master loss first asked first, won the lease and failed over under a healthy active (2026-10-14 and 2026-11-17 on preprod). A standby fails over only when it has lost its active peer (split brain), which is the settled model (#1578). The `ArbitratorHandler` handles the election during a split brain for both active and standby clusters. Regtest: `testStandbyNeverFailsOverWithLiveActive`.

**Deferral window**: `IsSplitBrain` is only as fresh as the last peer heartbeat. When the active really dies, the standby keeps deferring until the heartbeat fetch fails (its HTTP timeout, about 4 × `monitoring-ticker`, plus the heartbeat interval), then asks the arbitrator: up to about 4 ticks of extra delay on that path, never a double failover.

**Known limitation (liveness)**: "the peer heartbeat answers" means the active's API is up, not that its monitor loop runs. An active whose API answers while its tick is paused (`monitoring-pause`), deadlocked or blocked on a database keeps the standby deferring: the failover is delayed until the active recovers or its API stops answering. That is the lesser harm against a failover under a live active (split brain), so it ships as is; a bound (the active's last-tick time in the heartbeat payload) is tracked separately.

#### State alerts in TopologyDiscover (`cluster_topo.go`):

| Alert | Condition | Meaning |
|-------|-----------|---------|
| WARN0079 | `IsSplitBrain` | Peer repman unreachable |
| WARN0080 | `IsLostMajority` | More than half database servers failed |
| WARN0090 | `IsFailedArbitrator` | Arbitrator unreachable |

## Arbitrator Service

**Binary**: built with `make arb` (build tag `arbitrator`)
**Database**: SQLite (production, tested for years) or MySQL/InnoDB (newer, less tested)
**Code**: `utils/dbhelper/arbitration.go`

### Heartbeat Table Schema

```sql
CREATE TABLE heartbeat (
    secret      VARCHAR(64),
    cluster     VARCHAR(128),
    uid         INT,           -- ArbitrationSasUniqueId (identifies repman instance)
    uuid        VARCHAR(128),
    master      VARCHAR(128),
    date        TIMESTAMP,
    arbitration_date TIMESTAMP,
    status      CHAR(1) DEFAULT 'U',  -- U=Unelected, E=Elected
    hosts       INT DEFAULT 0,
    failed      INT DEFAULT 0,
    PRIMARY KEY(secret, cluster, uid)
);
```

### WriteHeartbeat

Called when a cluster reports via `/heartbeat`. Upserts the row and checks for split brain resolution:

- Counts `DISTINCT master` in the last 10 seconds
- `count > 1` → masters diverge (true split brain) → resets all `'E'` status to `'U'`
- `count <= 1` → no divergence → keeps elected status intact

### RequestArbitration

Called when a cluster requests an election via `/arbitrator`. Every `/arbitrator` request runs the election — this is the original 3.0 semantics, restored after the 2026-06 "read-mostly" shortcut ("masters agree → everyone is a winner, write nothing") was found to answer `winner` to BOTH sides of a same-master partition (the dual-active bug). Since 3.1.31 the clients only call `/arbitrator` during a real split brain (`arbitratorElection`) or a master-failure evaluation (`isActiveArbitration`), never as an idle peace-time probe, so running the election cannot flap peace time.

Uses a transaction with `FOR UPDATE` (MySQL) for row-level locking:

1. Checks if another instance has status `'E'` with `date > 10 seconds ago` (filters stale rows from dead instances) — **first winner holds** for the whole incident
2. If no other elected instance: checks if any other instance with status `'U'` has fewer failed nodes
3. Then checks if any other **fresh** (`date > 10 seconds ago`) instance with status `'U'` has a **lower uid** and an equal-or-lower failed count
4. If this instance wins: upserts row with `status='E'`

The `date > 10 seconds ago` filter prevents stale rows from dead instances blocking elections indefinitely.

### Election Decision Logic

Preference order:

1. **Fewer failed nodes wins** (majority view first).
2. **Lower uid wins** among fresh equal candidates: the main repman carries the lower `arbitration-external-unique-id` and is the URL users face; the DR is a backup that must only take over when the main stops reporting (its row goes stale after 10s). This decides the same-master split (triangle base cut: peer link down, both sides reach the arbitrator, both report the identical master) deterministically in favor of the main.
3. **First winner holds**: once an instance holds a fresh `'E'` row, every other requester is told `looser` until the incident ends and the row goes stale.

The loser of the election sets itself Standby during the split (`arbitratorElection`), so a dual-active never forms. Two Active peers that can see each other are deliberately NOT treated as split brain by the peer heartbeat (`HeartbeatPeerSplitBrain`) — an already-latched dual-active (pre-fix versions) is resolved manually via the calm-period active/standby toggle, and the normal aftermath of an incident (Active sitting on the DR) is relocated the same way.

### The SQLite store: one connection, kept when it is busy (#2561)

The SQLite store (`arbitrator-driver = "sqlite"`, `utils/dbhelper/connection.go` `SQLiteConnect`) is a local
file opened with a single connection (`prepareNewArbitratorConnection`: `SetMaxOpenConns(1)`), so the requests
take their turn on it. `getArbitratorDB` runs on every request and pings the handle, with the connect timeout
(`arbitrator-connect-timeout`, 3 s by default), to replace a MySQL connection a partition killed.

Found on a lab pair during the kill -9 of the active (3.1): under the split-brain load (heartbeats and
elections every tick) and slow disk writes, the ping waited behind the requests using the single connection
and passed its deadline. The handle was closed under those requests (`sql: database is closed`) and a second
handle opened next to the old connection, which still held its lock on the file (`SQLITE_BUSY`, no busy
timeout); each failed reopen started the 2 s cooldown, and the requests in between answered HTTP 500, for
about 30 s, while the standby needed the arbitrator to fail over.

- A SQLite handle whose connection is in use is returned at once, without a ping: a busy local file is not a
  lost one. A ping that passes its deadline (the connection taken between the check and the ping) keeps the
  handle too. Any other ping error (a handle closed, an I/O error) reopens it as before; MySQL is unchanged.
- The store is opened with `busy_timeout` 2000 ms (a connection that finds the file locked by another, an
  operator's `sqlite3` or a copy, waits for it instead of failing at once; under the 3 s connect timeout) and
  in WAL mode (`journal_mode=WAL`, persistent in the file): one synchronous write per transaction instead of
  the rollback journal's several. `synchronous` keeps its default (FULL): a committed lease survives a crash
  of the host. The `-wal` and `-shm` files sit next to `arbitrator.db` in the working directory. On a file system
  without working shared memory (a network mount) SQLite keeps its rollback journal: the arbitrator logs the
  journal mode of the store when it opens it. The request line logs the cluster, status and master quoted.

Tests: `arbitrator/arbitrator_test.go` `TestGetArbitratorDB_SQLiteBusyIsNotLost` (a request holds the single
connection in a write longer than the ping timeout: the next request gets the same handle at once and the
write commits; before the fix the handle was replaced), `TestSQLiteArbitratorStorePragmas`, and the existing
reconnect test (a closed handle is still reopened).

## LostArbitration — Failover on Election Loss

When a cluster loses the election AND its current master differs from the winner's master (`r.Master != mst`), `LostArbitration()` is called (`cluster/cluster.go`):

- If `ArbitrationFailedMasterScript` is configured: runs the external script with failed master host/port
- Otherwise: reattaches the failed master to the winner's master via GTID rejoin (`SetReplicationGTIDCurrentPosFromServer`)

This handles the case where the master is on the losing side of the partition — it gets demoted and rejoined to the winner's master.

## Known Issues (Resolved)

### ~~Hosts=0 in Arbitrator Stats~~ (Fixed)

`isActiveArbitration()` in `CheckFailed` was posting to `/arbitrator` without `hosts` and `failed` fields, causing them to default to 0 in the arbitrator DB. Fixed by adding `hosts` and `failed` to the JSON payload.

### ~~Hosts=0 Data Race~~ (Fixed)

Previously `TopologyDiscover()` and `Heartbeat()` ran as parallel goroutines, causing `SetArbitratorReport` to read `Servers` while `newServerList()` was recreating it. Fixed by restructuring the monitor loop into phases: `TopologyDiscover` runs alone in Phase 1, `ArbitratorHandler` runs in Phase 2 after topology is stable.

### ~~Status Flapping Active/Standby~~ (Fixed)

Two writers to the same arbitrator row caused flapping: `WriteHeartbeat` (POST `/heartbeat`) resets `status` to default `'U'` via INSERT OR REPLACE (omits status column), then `RequestArbitration` (POST `/arbitrator`) sets `status='E'` for the winner. When these ran in different order or from different code paths, the status flapped. Fixed by ensuring `ArbitratorHandler` always runs heartbeat THEN election every tick, so election writes last.

### ~~Election One-Shot Per Transition~~ (Fixed)

Previously `ArbitratorElection()` only fired on the split-brain transition (`IsSplitBrainBck != IsSplitBrain`). After the first tick, `IsSplitBrainBck` was updated to match, so subsequent ticks skipped the election. This broke election transfer when one repman was stopped. Fixed: election now runs every tick during split-brain via `arbitratorElection()`.

### ~~SetActiveStatus Goroutine Leak~~ (Fixed, GH-1674)

Because election runs every tick during split-brain (see above), `arbitratorElection()` (`cluster/cluster_split.go`) calls `SetActiveStatus(ConstMonitorActif)` or `SetActiveStatus(ConstMonitorStandby)` on *every* tick the verdict holds, not only on the tick it actually changes — the surrounding code already logs the transition once, but the status write and its scheduler side effect were unconditional.

`utils/cron.Cron.Start()` is not idempotent — it unconditionally does `go c.run()` on the same `*Cron` — so every redundant `SetActiveStatus(sameStatus)` call while a cluster stayed the winner (or loser) leaked another `run()` goroutine for the rest of the process. All leaked goroutines loop over the *same* shared `c.entries` slice (there is no per-goroutine copy), so each one independently fires `Job.Run()` for every entry whose schedule matches — a single scheduled tick gets executed once per leaked goroutine (duplicate backups, optimize/analyze runs, etc.). Since the election re-affirms the same verdict every tick, the leak scaled with the duration of the split brain, not with the number of real transitions — unbounded monitoring-loop growth (F2/F3/F4, T18).

Fixed in `cluster/cluster_set.go`: `SetActiveStatus()` now returns early when the requested status equals `cluster.Status`, making it safe to call redundantly from any caller rather than pushing "only call on an actual transition" bookkeeping onto `arbitratorElection()`. `cron.Cron.Start`/`Stop` remain non-idempotent, and this fix only guards the `SetActiveStatus` path — `SetMonitoringScheduler`, `SwitchMonitoringScheduler`, and `initScheduler` still call `scheduler.Start()`/`Stop()` directly and would need their own guard if a caller ever re-invoked them redundantly.

Regression coverage: `cluster/cluster_set_test.go` exercises a real `*cron.Cron` and asserts via `runtime.NumGoroutine()` diffs that (a) 20 redundant same-status calls after activation add no goroutines, and (b) a real actif↔standby flip still starts/stops the scheduler goroutine. Passes under `go test ./cluster/ -run TestSetActiveStatus -race -count=5`.

## A standby never opens a master nor repoints a proxy leader (GH-1847)

Preprod belair, 2026-09-27 11:30 UTC: the active switched db2 → db1; two seconds later the
STANDBY (repman-dr), whose topology discovery still saw db2 as "last non slave", ran
`SET GLOBAL read_only=0` on db2 and its HAProxy refresh repointed `service_write/leader` on both
proxies back to db2. The active's traffic marker (`InjectProxiesTraffic`, through the proxy RW
port, root bypasses read_only) then landed on db2, binlogged under db2's server id, and the
replica died on the GTID strict-mode collision. The standby was correctly standby: those two
DECISIONS had no active gate. The fix is at the decision level only, no primitive is gated:

- `cluster_topo.go`, the designation: from GH-1847 to #2544 a standby ran a designation of its own
  (`standbyDesignateMaster`): in calm it kept the last-known master whatever the local view said and
  took the local candidate only when none was known; it re-designated in split brain or once its
  last-known master had become a replica. Since #2544 (maintainer's rule, 2026-12-14: the active
  and the standby monitor the same way, they differ only in split brain and in what they write)
  the standby runs the active's designation (the extra-master branch, the last-non-slave branch,
  `SetMaster`); what stays the active's is every write of those branches: `SetReadWrite` of the
  designated master (the belair `read_only=0`) and the rejoin of an extra master. The minority
  (`IsFailedArbitrator`) holds its view as before (`MASTER_BACK_FROM_SUSPECT.md`).
- Outside split brain a standby writes nothing on a server and nothing in ProxySQL (#2544): besides
  the gates of this section, the writes the monitoring path made on both monitors are the active's: `SetReadWrite` of a group
  replication master and of the master outside master-slave (`cluster_topo.go`), the read_only of a
  server back from Failed (the standby's own branch in `Ping` is removed: when the standby alone had declared
  the live master Failed, after `failover-falsepositive-ping-counter` failed checks of its own, 10 s with the
  defaults, it set read_only on that master as soon as it answered again, refusing writes until the active
  reopened it), the read_only of a server
  that becomes unconnected (`Ping`, outside split brain only: in split brain both monitors keep it,
  with the minority fail-safe that marks the master it knows unconnected), every ProxySQL write
  (`prx_proxysql.go`: the bootstrap in `Init`, the writers, readers and online/offline states, the users
  copied from the leader, the multiplexing variable; the bootstrap, which creates the hostgroups, waits for
  the arbitration's decision at start: the instance made Active runs it at the next monitoring pass, the
  standby never does, and every later promotion runs it again (`proxysqlBootstrapDue`); without arbitration
  the instance is Active from the start and bootstraps at the first pass, as before) and the staging switch
  of the state-change hook
  (`cluster_bash.go`: the post-detach script, the read_only / read_write of the staging servers; both
  monitors record the new staging server). The states those paths compute stay on both. The HAProxy
  runtime writes of a standby (`prx_haproxy.go`: the leader row now a replica, the reader backend, the
  staging backend, the `Init` on a state change) are left as they are, by the maintainer's decision.
- `prx_haproxy.go`: in calm a standby never repoints `service_write/leader`; in split brain,
  or when the leader row is a fenced old master now attached as a replica, it repoints it off
  that node as before.
- A standby never purges binlogs (`CheckSlavesReplicationsPurge`) and never drives a dynamic
  resize (`DriveDynamicResize`, `DriveDailyDynamicResize`): both are the active's decisions
  (Stéphane 2026-09-29). The binlog-scan streamer seen under the `[purge]` log module on the
  DR (`ScanBinlogQueryEvents`) is the log plugins' read-only Binlog Dump, not the purge; it
  reconnects on its own after a database restart and stays ungated.
- A standby never enforces settings on a server (`CheckSlaveSettings`, `CheckMasterSettings`:
  semisync install, binlog format, heartbeat, GTID/exec/parallel modes, sync, checksum are all
  SET GLOBAL decided from this monitor's view); the active does it.
- The traffic marker is deliberately NOT gated (Stéphane: "traffic on all sides is what proves
  it was wrong"): the marker landing on the demoted master is the evidence.
- Regtest `testSwitchoverNoDivergenceOnOldMaster`: after a switchover, five marker injections
  through the proxies must not add an own-origin GTID on the demoted master and every replica
  keeps its SQL thread.

## A restart of the active after its peer failed over alone (#2538)

Found in a lab pair (two VMs, MariaDB primary and replica, an on-premise replication-manager pair with an
arbitrator), 3.1 and 4.0 alike:

1. The active instance A stops together with its master M (repman killed, MariaDB stopped).
2. The standby B loses its peer (split brain), wins the arbitration and fails over: the replica R is promoted.
3. A starts again while M is still down. Both are standby at the server level (B's split win is a cluster
   status, never rolled up to `repman.Status`), so A, the main instance (lower
   `arbitration-external-unique-id`), claims Active in calm and B yields (`HeartbeatPeerSplitBrain`, the calm
   reinforcement of `Heartbeat`, commits f64458775 and 7e61674e8 of 2026-07-13).
4. A's fresh discovery found no master: R is no replica (the promotion ended its link, `openNewMaster`) and has
   no replica (M is down), so no replica proves it (`masterFromReplicas`, FIRST_MASTER_ARMING.md), and a server
   is never armed for being alone and writable. ERR00012 and ERR00021: the cluster was not monitored until M
   came back, when the rejoin of M asked B for its crash and adopted R.

Who gets Active is not changed: in calm the server level decides, and the main instance takes Active back
after a restart; changing that is a product decision (it would need B's split win rolled up to its server
status, the rollup removed on 2026-07-13). What changes is that the instance that drives the cluster learns the
master its peer elected, as the design already says for the end of a split ("the winner is relearned
peer-to-peer at resolve", ARBITRATOR_ROLE.md). A restarted instance never sees that end, and the fetch at the
end of a split only kept the crash for the old master's rejoin: it designated nothing.

- **The ask** (`askPeerElection`, `cluster/cluster_topo_peer_election.go`, called by the tick after each
  discovery, from the first pass on): a monitor, arbitration on, knowing no master, out of a split brain and not
  the minority, on a target whose replicas prove the master (`armsMasterFromReplicas`), asks its peer at most
  every 30 s, one ask at a time and in the background (`readPeerElection`, a tracked tick goroutine: the tick never waits for the peer's API, whose
  calls are bounded by 5 s each). It signs in once (`peerLogin`) and reads the peer's last failover or switchover
  (`peerLastCrash`, the read half of `fetchMasterFromPeer`, with its stale guards) and the master the peer
  monitors now (`topology/master`), and keeps both (`peerElection`). Nothing else changes: the peer's crash is not
  kept here and no server is pinned Failed before the servers agree. A stale election kept here would pin a live
  master Failed, and its rejoin would put it under the peer's old choice (the active switched over since, its
  replica down at the restart): `fetchMasterFromPeer` is not called on that path for this reason. A standby asks
  too: the ask only reads, and only the active takes the election. A restarted instance is standby at its first
  pass and active from the next one; asked from `ArbitratorHandler` once active (before #2612), the election was
  taken at the third pass, and an old master back meanwhile answered before it was pinned (lab, 5 s after the
  restart: first answer at the second pass, pin at the third).
- **The designation** (`setMasterFromPeerElection`, in `TopologyDiscover` after `masterFromReplicas`): the
  elected server is set master only when every condition holds: active, calm, not the minority, every server's
  check of the pass done; no replica answers (the replicas prove the master, the peer's word never overrules
  them); the peer's answer is less than 60 s old, the peer still monitors the master it elected (its election
  is not history there), and the election is no older than a master change this instance recorded itself (its
  failover history); the elected server is a server of the cluster, not ignored, answered its last
  check (`answeredLastCheck`, the server check's verdict) and replicates from no server; no other server
  answered its last check. Then the peer's crash is kept here (`materializePeerCrash`, as at the end of a split):
  when the old master comes back, its rejoin (`RejoinMaster`) puts it under the elected master with that crash.
  Why the election is not taken is logged once per change.
- **Nothing is written and no link changes** (T27): the active opens its master at the next pass as for any
  master it keeps (it was opened by the failover that elected it); a standby never designates.
- **Another server answering** (a server reset by hand, an old master cut off that ran through the election):
  two writable servers are not told apart by the peer's word, so nothing is designated and nothing is kept: the
  operator chooses (switchover, bootstrap replication), as before. The one exception is the old master the
  election replaced, started again since it (`oldMasterBackSince`: the server of the crash, replicating from no
  server, its database uptime shorter than the election's age): the elected master is taken all the same and the
  old master is pinned with it (below). The start must follow the election by more than two monitoring ticks and
  5 s (`oldMasterBackMargin`): the uptime was read by the last check, up to a tick earlier, and the election's
  time is the peer's clock. The margin is deliberate, the safe side is refusal.
- **The old master is fenced and rejoined, however soon it comes back** (#2612). `materializePeerCrash` pins it
  Failed (`pinFailedOnPeerCrash`): its state and its previous state, and the pin holds through its failed checks
  (`setSuspectUnlessPinned`). The active fences it at its first answer (its previous check failed or only assigned
  its pool, `peerCrashFenceDueAtAnswer`), in the server check that sees it up and before anything else of that
  check (`fencePeerCrashPin`, `SET GLOBAL read_only=1` through `dbhelper.SetReadOnly` on that check's own
  connection, whatever the cached variables say), and, when the pin finds it answering
  already (a check connected to it within the last two ticks), at once, in the background. That answer is also
  the Failed->up edge of the server check (`cluster/srv.go`, `PrevState == stateFailed`), where the active starts
  its rejoin under the elected master with the peer's crash (`ReplicationLink().Rejoin()`, `RejoinMaster`); for a
  server down since the monitor started, whose first answer only assigns its pool, the edge is the next check.
  The fence of that edge (`SetReadOnly` of any server back from Failed) is not enough here: it waits for the
  discovered topology (`IsDiscovered`, a pass without an ERROR state), which a restarted active whose only replica
  is the old master never reaches (ERR00010 is open until the old master replicates again), and it came one check
  after the first answer: the old master was made read-only by its rejoin only, 5 to 7 s after its return, with 1
  to 4 writes on it through ProxySQL and a rejoin then refused on those transactions (SlaveErr). The standby of
  4.0.4 fenced it at its own first answer (2 s, no write). The fence's gates are those of the fence of any server
  back from Failed, without the discovered topology and the known master (`peerCrashFenceDue`: active, `read-only`
  on, not active-passive, not Galera, not ignored for read-only, not in failover, not the staging server).
  Before, the pin set the state only: in the restarted process the
  old master's failure count starts at 0, and a failed check below `failover-falsepositive-ping-counter` set it
  Suspect again, which became its previous state; an old master back within seconds of the restart answered with
  a previous state Suspect, so no edge: StandAlone, `read_only=0`, never rejoined, and nothing else picks it up
  (the extra-master branch of the discovery needs binary-log dump threads or the Master state). Kept down longer,
  the check declared it Failed itself (the failure count reaching the ping counter) and the edge came: hence a
  timing. With a ProxySQL that places servers by `read_only` (the replication hostgroups of the provisioned
  configuration), the writable old master joined the writer hostgroup next to the elected one, and writes were
  split between them (lab, 24 of 40). Up to 4.0.4 / 3.1.56 the standby fenced a server back from Failed; since
  #2544 a standby writes nothing, so the active does it. The pin is the active's only (`materializePeerCrash`
  pins nothing on a standby) and ends with its edge (`consumePeerCrashPin`): from then on the rejoin's own states
  report (its result, a reseed in progress, a refusal), and a later failed check is one like any other. WARN0389
  (cluster, HA, the server named) is open from the pin to that edge (`assertPeerCrashPins`); with autorejoin off
  it says the rejoin is the operator's. A pinned server made master since (a switchover), or a monitor that is no
  longer active, drops the pin. No link operation is added (T27): the rejoin the edge starts is the existing one,
  with its own divergence rules (the crash's GTID position, a flashback or a reseed when configured, else the
  server left in error with its states, never a replay of the old master's lost transactions).
- **How soon.** The fence lands at the active's first check that gets an answer, at most one monitoring tick after
  the database accepts connections again: the bound of the standby's fence up to 4.0.4. When the old master comes
  back within the first passes of a restarted active, the pin comes at its second pass (the ask of the first pass)
  and fences it at once if it answers already.
- **Topologies.** The peer's election is taken on targets whose replicas prove the master (`armsMasterFromReplicas`,
  master-slave). On an active-passive topology (`hasDesignatedMaster`) the Failed->up edge fences only: the rejoin
  is not started there, as for any server back from Failed on that topology.

Tests: `cluster/cluster_topo_peer_election_test.go` (the conditions one by one, the once-per-change log, the
answer kept, cleared or left by the ask and nothing else changed, the peer's current master, an election older
than a master change here, the crash kept once the master is set, `fetchMasterFromPeer` unchanged for its
callers, the gates of the ask); `cluster/cluster_topo_peer_election_pin_test.go` (#2612: the old master back since
the election taken, one that ran through it, an unknown uptime or another answering server refused; the pin on
both states, kept by a failed check, never on the master; the fence due on the active only, with its gates and
an undiscovered topology, its statement sent whatever the cached variables say; the pin fencing an old master
that answers already and not one that does not; WARN0389 opened and closed); regtest
`testActiveRestartAfterPeerFailover`, run by name on the active of an arbitrated pair (two servers): this
instance stops with its master (monitoring paused, heartbeat dark, arbitrator link cut, master stopped), the
peer fails over alone, this instance starts again (links back, `ReloadConfig`), and must be active with the
elected master and no failover of its own, then rejoin the old master. Failed before the change (no master),
passes after; the same sequence with real process kills on the lab pair.

## The minority fail-safe detaches the master between the tick's phases (#2560)

Found on a lab pair (3.1), in the failover window of the standby (kill -9 of the active, the arbitrator
answering HTTP 500, #2561): the standby's process stopped on a nil pointer in `MonitorVariablesDiff`, and no
failover happened.

In a split brain where it cannot confirm authority, the minority fail-safe (`arbitratorMinorityFailSafe`,
`cluster/cluster_split.go`) marks the master it knows StandAlone and detaches it from the cluster so the
topology is rediscovered at resolve. It runs from `ArbitratorHandler`, which the tick starts in its parallel
Phase 2 next to other readers of the master (`MonitorVariablesDiff` every 30 ticks, `MonitorTableSchemaDiff`,
the proxies' checks), and from the API (`ForceArbitratorElection`). It wrote `cl.master = nil` there.
`MonitorVariablesDiff` checked `GetMaster()` once and called it again for each variable of its scan: the master
detached during the scan, the next call returned nil, and the goroutines of that phase have no recover, so the
whole monitor stopped (F2). `GetMaster()` itself read `cluster.master` up to three times and could return nil
after its own check saw a server.

- **The drop is the tick's** (`applyMinorityMasterDrop`, called in `tickBody` right after Phase 2's
  `wg.Wait()`, before Phase 3 starts): the fail-safe records the master it detaches (`minorityMasterDrop`) and the
  tick drops the pointer when none of the readers it started in parallel runs, as the discovery (Phase 1) and the
  failover (the tick's tail) change the master. Phase 3 and the next discovery see the master dropped, as before
  (Phase 3 used to run after the fail-safe of the same tick). The drop is applied only while it holds: the split,
  this cluster standby, a master-slave target, and the master still the one the fail-safe detached; otherwise it
  is forgotten and the next fail-safe asks again (an API election between two ticks, a split that ended). The
  StandAlone state of the old master is still set at once. In the tick of the fail-safe, the rest of Phase 2 (the
  proxies' checks among them) still sees the old master, StandAlone and read-only by then; before, it raced to see
  it or nil. An election forced through the API (`toggleServerActiveStatus`, calm only, so it seldom reaches the
  fail-safe) has its drop applied at the next tick's point.
- **`GetMaster()` reads each pointer once.**
- **The readers read the master once** (`m := GetMaster()` then `m`): the ones the tick runs in parallel or in
  the background, which a change of the master can meet outside the tick's sequential parts (a late check, an
  API request, an asynchronous rejoin): `MonitorVariablesDiff`, `CompareSchemaBetweenMasterAndSlave` (Phase 2,
  `MonitorTableSchemaDiff`), `isPostgresLogical` (its PostgreSQL schema sync), `HasValidBackup` and
  `GetBackupServer` (Phase 3), `getDumpParameter` (the backups), `isMaxMasterFailedCountReached`, the log plugins'
  master checks, the arbitrator election, and `SetDbServersMonitoringCredential` (the monitoring
  credential rotation, off the tick), which also dereferenced a nil master: on the minority of a split, the
  master is nil for the whole split. The server, proxy and app checks run as subscriptions whose panics are
  recovered (`LogPanicToFile`): a nil there ends one check, not the process.
- **Not changed**: when the fail-safe runs, what it decides, the read-only and freeze of the minority master, the
  rediscovery at resolve, and every replication link (T27: no channel is stopped, repointed or reset).

Tests: `cluster/cluster_split_master_drop_test.go` (the fail-safe leaves the pointer to the tick and the tick
drops it; the drop forgotten when the split ended, the cluster is active again, another master was set or the
target is not master-slave; no drop outside the minority; `GetMaster` and its virtual master). Regtest
`testMinorityMasterDropReaders`, run on the standby of an arbitrated pair (in the all list, SKIP on the active):
the standby loses its peer both ways and its arbitrator (split-brain simulator), its fail-safe detaches the
master three times (the arbitrator link back until the master is found again, then cut again) while
`MonitorVariablesDiff`, `CompareSchemaBetweenMasterAndSlave` and `GetBackupServer` run without a pause; then the
links back: calm, the master known again, this instance standby, the peer active, no failover. Before the fix the
process stops during the cycles; after it, the test passes.

## Known Issues (Current)

### INSERT OR REPLACE Destroys Election Status

`WriteHeartbeat` uses INSERT OR REPLACE without the `status` column, which deletes the old row and inserts a new one with `status DEFAULT 'U'`. This destroys the `status='E'` set by `RequestArbitration`. Both instances can end up with `status='E'` (stale rows) — the arbitrator stats handle this by filtering stale heartbeats (date > 10 seconds ago) to determine the real winner.

### Two Code Paths Call /arbitrator

Both `ArbitratorHandler` (via `arbitratorElection()`, runs during split-brain) and `CheckFailed` (via `isActiveArbitration()`, runs for Active clusters every tick) POST to the arbitrator's `/arbitrator` endpoint. This is by design: `ArbitratorHandler` handles elections during split-brain for both Active and Standby clusters, while `isActiveArbitration` re-validates the Active status every tick after split-brain resolves.

### Server-Level Status Not Derived from Quorum

`repman.Status` is set to Standby at startup (when arbitration enabled) and is only changed by the manual toggle API. It does not reflect the actual quorum state. The GUI Navbar shows split brain state (`"In Majority"` / `"Split Brain"`) based on `repman.SplitBrain`, but this only checks peer reachability — not arbitrator reachability. A full lost-majority state (peer AND arbitrator unreachable) is not surfaced at the server level.

### No Regtest for Repeated Arbitration Reinforcement (GH-1674 follow-up)

The `SetActiveStatus` goroutine-leak fix above has unit coverage (`cluster/cluster_set_test.go`) but no Docker-backed `regtest/` scenario drives a real split-brain incident through many arbitration ticks end to end, per T13. GH-1674 also has no labels or milestone set yet (T11/T12).

### Split-Brain Badge Scope

The split-brain badge in the navbar only shows on top-level views (cluster list, global settings). When inside a cluster view, the Active/Standby badge on the cluster card is the relevant indicator — the split-brain badge is hidden to avoid stale global state confusing the per-cluster view.

## Arbitrator Stats Page

The `/stats` endpoint displays per-cluster election status with auto-refresh (10s).

### Winner Determination

The stats page mirrors the `RequestArbitration` algorithm to determine the winner:

1. **Filter stale instances**: heartbeat date older than 10 seconds is excluded (same threshold as `RequestArbitration`)
2. **Check elected status**: among non-stale instances, if one has `status='E'`, it is the winner
3. **Fewest failures fallback**: if no instance is elected, the non-stale instance with the fewest `failed` count would win (same as the `failed < ?` check in `RequestArbitration`)

### Display

- **Per-cluster header**: cluster name, "Same Master: Yes/No" (compares master URLs across instances — does NOT reveal hostnames in the public HTML), "Winner: UID X"
- **Per-instance rows**: UID, Winner/Looser status, last heartbeat timestamp, hosts count, failed count
- **Winner row**: highlighted with green accent background
- **JSON output** (`/stats?format=json`): includes master URLs and arbitration_date for programmatic use

### Security

The `/stats` endpoint is public (no auth). Master hostnames are intentionally excluded from the HTML view to avoid exposing internal infrastructure. They are included in the JSON output which can be access-controlled at the network level.

## Multi-Cluster Split Brain Scenarios

When multiple clusters are monitored and a split brain occurs:

- Each cluster runs its own independent election at the arbitrator
- A cluster whose master is on the **same partition** as this repman instance → wins election → stays Active → no failover
- A cluster whose master is on the **other partition** → loses election → becomes Standby → `LostArbitration()` rejoins master to winner

Different clusters on the same repman instance can have different Active/Standby states depending on where their masters are located relative to the network partition.

### Design Decision: Election Stays Per Cluster (2026-07-03)

A server-level election (elect once per repman pair, push the result down to
all clusters) was considered and REJECTED. What arbitration protects is each
cluster's **master**: during a partition, different masters legitimately sit
on different sides, and only a per-cluster election lets each cluster stay
active where its master is healthy. A server-level election would force
whole-side failovers on clusters whose masters are fine. Accepted
consequences: `repman.Status` is inferred from cluster outcomes, and
arbitrator election traffic scales with cluster count during split brain.

### Design Decision: Role-Free Git Config Sync (2026-07-03)

Per-cluster elections are incompatible with *role-based* git sync ("active
pushes, standby pulls"): with a mixed active/standby cluster set there is no
server-level role to gate on. The sync is therefore role-free and
change-driven:

- **Push on change, from wherever the change happened.** `GitPush` is
  ungated; since secrets keep a stable ciphertext across saves, nodes with no
  real edits push nothing.
- **Replay everywhere (2026-07-06, replaces the `.config/` clone).** Config
  changes are replicated peer-symmetrically through the **config event log**:
  each instance appends its locally-born mutations to
  `event-changed.<RRBid>.log` (derived from the save diff), and every peer
  fetches the others' logs from the remote-tracking ref — the working tree is
  never merged into — and replays events under per-key last-writer-wins.
  Mutations born on a peer that is *standby* for a cluster (e.g. a marketplace
  user signup) now reach the active peer too, which the one-way toml copy
  never allowed. Full design:
  `doc/implementation/config/CONFIG_EVENT_LOG.md`.

Two earlier implementations are gone: the original `git checkout --force` +
`pull --force` on the live working dir (destructive on mixed-role nodes,
push/pull/reload ping-pong when combined with unstable secret ciphertext),
and the intermediate `.config/` isolated clone that copied `<name>.toml` to
standby clusters only (one-directional: standby-born changes were stranded
and eventually overwritten).

## Peer Heartbeat Transport and Failure States (#1940, 2026-10-09)

The peer heartbeat is `GET <arbitration-peer-hosts entry>/api/heartbeat`. That route is served by the **http-port** listener (10001), not by the API port (10005), which answers 404 for it.

**Scheme:**
- An entry written without a scheme is called over `http://`.
- On a scheme mismatch, `fetchPeerHeartbeat` (`server/server_heartbeat_peer.go`) retries once over the other scheme. A mismatch is either an https-only answer to http (400 "Client sent an HTTP request to an HTTPS server") or http answering https ("server gave HTTP response to HTTPS client" / "first record does not look like a TLS handshake").
- The scheme that answers is kept per peer (`arbPeerScheme`).
- An entry written with a scheme is never changed. These matches depend on Go's error texts, and the tests in `server_heartbeat_peer_test.go` catch a rewording.

**States (`ErrKey` set explicitly; `AddState` does not fill it):**

| State | Meaning |
|---|---|
| GWARN018 | Peer heartbeat failed. The URL and error of every failing peer are joined in one description. When both schemes fail, both errors are kept, so a certificate problem shows. A 404 names the http-port. |
| GWARN019 | A peer written without a scheme answers only on the other one. The description gives the value to write. |
| GWARN020 | The peer has our own `arbitration-external-unique-id`. When both are Standby, the lower id claims Active, so equal ids leave the pair Standby. |

**`apiUrl` (#1942):**
- The heartbeat answer also carries `apiUrl` (`conf.MonitorAPIURL()`).
- The peer keeps it only if it is a plain `https://host[:port]` on the host of the configured peer entry (`validPeerAPIURL`).
- It feeds the bootstrap DR fallback (`BOOTSTRAP_DR_FALLBACK.md`).

**Open:** the answer still carries `secret` (`arbitration-external-secret`) to any caller. See #1955.

## Configuration

| Setting | Description |
|---------|-------------|
| `arbitration` | Enable external arbitration (bool) |
| `arbitration-external` | Use external arbitrator service (bool) |
| `arbitration-peer-hosts` | Comma-separated peer repman addresses |
| `arbitration-sas-hosts` | Arbitrator service URL |
| `arbitration-sas-secret` | Shared secret for arbitrator auth |
| `arbitration-sas-unique-id` | Unique ID for this repman instance (int) |
| `arbitration-read-timeout` | Timeout for arbitrator HTTP calls (ms) |
| `arbitration-failed-master-script` | External script called on lost arbitration |

## Flow Diagram

See [MONITOR_LOOP_FLOW.md](MONITOR_LOOP_FLOW.md) for the full phased execution diagram of the cluster monitor tick.

## The peer heartbeat and the unlock passed between the instances of a pair

`/api/heartbeat` and the http port's `/heartbeat` give one answer (`heartbeatAnswer`, `server_arbitration_unlock.go`):
the instance's identity and status, its API URL, and, when arbitration is unlocked on it, the release line
(`arbitrationUnlocked`). A standby that lost its registration before it could record the unlock takes it from its
peer (#2528, `takePeerArbitrationUnlock`), only with a proof that the answer comes from the same pair:

- each peer heartbeat (`HeartbeatPeerSplitBrain`) sends a fresh challenge, 128 random bits in hex, as the
  `nonce` query parameter (the same one for the retry on the other scheme);
- an unlocked instance answers a challenge of 32 to 128 hex characters with `arbitrationProof`, an HMAC-SHA256
  keyed by the pair's `arbitration-external-secret` over a domain tag, the challenge and the release line
  (`arbitrationUnlockProof`);
- the requester recomputes it from its own challenge and its own line and compares in constant time
  (`hmac.Equal`): a proof for another challenge (replayed), another line or another pair, or no proof, takes no
  unlock. A missing input (no randomness, no secret) gives no proof: the unlock fails closed.
- The challenge is in no log line and no state: `fetchPeerHeartbeat` takes it out of the transport error before
  it becomes GWARN018.

Both instances of a pair need this version for the unlock to pass between them, either way: an older peer
answers no proof, and an older requester finds no secret in a newer answer. Monitoring and arbitration are not
affected, and an instance already unlocked stays unlocked (T34), so a rolling upgrade only delays the unlock of
a standby that has none until its peer is upgraded. The heartbeat itself is plain http unless the peer is
written with `https://`: an on-path attacker can relay a challenge to the real peer, so on an untrusted network
the pair should use https (or a private link) between the instances.

Tests: `server/server_arbitration_unlock_test.go` (`TestPeerArbitrationUnlock`: the proof for its own challenge
and line, the refusals; the answer of both routes with no, a valid and an invalid challenge),
`server/server_heartbeat_peer_test.go` (`TestFetchPeerHeartbeatChallenge`).

## Arbitration once unlocked stays unlocked on its release line (T34, #2529)

A client's HA must never depend on a date. Once arbitration has been switched on with a support or
partner plan on an instance, nothing turns it off on that instance within the same release line
(3.1.x, 4.0.x):

- **The unlock is recorded** by `trackArbitrationUnlock` (`server/server_arbitration_unlock.go`, each tick of
  the server loop whether arbitration is on or not, on both instances of a pair): arbitration on (server or a cluster) and `IsEnterprisePlan()`
  writes the release line (`server.ReleaseLine`, else `config.ReleaseLineOf(Version)`) to the file
  `arbitration-unlocked` of the working directory, one row per line, once. It is a state of the instance,
  not a setting: never in the config repository, never pushed. It is read once per process
  (`config.LoadArbitrationUnlock`), so a restart and a package upgrade within the line keep it.
- **The pair is unlocked together.** The peer heartbeat answer carries the release line on which the
  answering instance is unlocked (`Heartbeat.ArbitrationUnlocked`); a peer of the same pair (same
  `arbitration-external-secret`) on that line records the unlock too (`takePeerArbitrationUnlock`).
  Found by the lab gate: a 3.1.54 standby lost its registration at its first restart (#2528), so after
  the upgrade it could not record an unlock of its own, and a split brain would have refused its
  election (ERR00104) while its active was unlocked.
- **`IsEligibleForArbitration()` = `ArbitrationUnlocked() || IsEnterprisePlan()`.** Every arbitration gate
  reads it: the split-brain election (`ArbitratorHandler`, ERR00104), the server heartbeat (GERR004, the
  transition reports), the `arbitration-external` switch of the global settings. The plan answered by the
  back office (`cloud18.toml` in the pull repository) is a view only and never changed the plan; a
  re-registration or an unregistration that clears the account no longer matters once unlocked.
- **The end of the licence (ERR00122, `LicenseExpired`) no longer touches arbitration**: the failover
  gate (`isActiveArbitration`) asks the arbitrator as usual and the standby monitor's tick is no longer
  paused. The flag stays a state shown to the operator.
- **Another line follows its own licence**: an instance unlocked on 3.1 and upgraded to 4.0 is not
  unlocked on 4.0 until its plan unlocks it there. A never-unlocked instance keeps the plan's rule.
- The dynamic cluster import from git stays a plan feature (`IsEnterprisePlan()`), not an arbitration one.
- **Persistence requirement:** the working directory must be persistent (the package's
  `/var/lib/replication-manager`, the images' data volume). A container recreated without its working
  directory loses the record, as it loses its config and secrets; it is recorded again at the first tick
  where its plan is eligible.
- **A never-unlocked instance whose plan is gone** keeps the plan's rule: the split-brain election is refused
  (ERR00104) while the failover gate still asks the arbitrator (no licence shortcut any more), so it fails over
  only when the arbitrator says it won.
