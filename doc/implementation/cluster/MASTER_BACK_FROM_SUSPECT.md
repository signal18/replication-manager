# The master back from Suspect after a short check failure

Issue: #2544. Code: `cluster/cluster_topo.go` (`TopologyDiscover`, the extra-master and last-non-slave
branches). Regtests: `regtest/test_standby_master_back_from_suspect.go`,
`regtest/test_switchover_nodivergence_oldmaster.go` (GH-1847).

## How a master comes back from Suspect

A check of the master that fails (a name lookup timeout, a refused connection) counts a failure
(`FailCount`) and moves the master from Master to Suspect (`Master Failure detected! Retry 1/5`);
`failover-falsepositive-ping-counter` failures declare it Failed. The server check (`Ping`) never puts a
master-slave master back to Master: it resets the failure count of a server that is not Suspect only,
and its branches return the designated master of active-passive and the lone server to Master, nothing
else. The topology discovery does it: in its last-non-slave branch (a server that is no replica and has
a binlog dump thread, or is in state Master) the master the monitor knows is set master again at every
pass (`SetMaster`, "Set master when master reconnect after become suspect", 2024). The next check that
reads it resets its count.

## The regression (v3.1.43, eca6887c4)

Up to v3.1.42 every monitor, active or standby, ran that branch. GH-1847 (eca6887c4, then 3dd631e59, both
2026-09-29, first in v3.1.43) sends a standby to `standbyDesignateMaster` instead
(`HEARTBEAT_AND_ARBITRATION.md`): a standby keeps its last-known master, never opens a master to writes,
never repoints a proxy leader. Its first test returned at once when the candidate already was the master
it knows (`if local == nil || cluster.master == local { return }`), so on a standby nothing set that
master master again. The active was unchanged.

Conditions: a standby replication-manager (arbitrated pair, not the minority), master-slave topology, a
master whose check failed fewer times than `failover-falsepositive-ping-counter` and that answers again.
The standby then shows it Suspect for good, with its failure count, while the active shows it Master with a
count of 0. Seen on a test environment in December 2026 for about 17 hours, count 1. Consequences: the
standby shows the master down (`IsDown`) while it serves, and every later blip adds to the count kept, so a
short failure can make the standby declare a live master Failed after fewer failed checks than the setting.

## The fix: one designation for the active and the standby

The maintainer's rule: the active and the standby monitor the same way; they differ only in split brain
(the arbitration, `LostArbitration`, the minority fail-safe) and in what they write. Outside split brain a
standby writes nothing.

- The standby runs the active's designation in `TopologyDiscover`: the extra-master branch (a second
  non-slave while a master is known: ERR00063, the master its arbitration peer names or, failing that, the
  local non-slave when the known master became a replica) and the last-non-slave branch (`cluster.master =
  sv; SetMaster`, the master it knows set master again at every pass). `standbyDesignateMaster`, the
  standby's own designation since GH-1847 (keep the last-known master in calm, take the local candidate only
  when none is known), is removed.
- The writes of those branches stay the active's: `SetReadWrite` of the designated master (GH-1847: a standby
  ran `SET GLOBAL read_only=0` on a demoted master) and the rejoin of the extra master.
- The minority (`IsFailedArbitrator`) holds its view as before; the active's conditions are unchanged.

`SetMaster` changes the monitor's view only: the server's state, the master change time when the server was
not Master (`MasterChangeTs`, as on the active), nothing written on a database, no replication link
stopped, repointed or reset (T27). The proxies are refreshed on the transition by the end-of-check block of
any state change (`backendStateChangeProxies`), as on the active. No failover, switchover, election or rejoin
decision changes.

During a switchover of the active, the standby can see the new master as an extra master for a pass or two
(its view of the old master lags by a check): it raises ERR00063 and re-designates the master its peer
names, as the active would; it writes nothing.

A first fix (#2547 on this line, #2546 on develop, server check) set the master back to Master in `Ping`; it was reverted: a standby does not
decide the master's state from its own check, the topology does.

Side effects of the call, the same as on the active and as on every monitor up to v3.1.42:

- `SetMaster` on a server that is not Master records a master change time (`MasterChangeTs`, #1793, already in
  v3.1.42), once per failed check of the master. The rejoin guards anchored on it (`srv_rejoin_guard.go`:
  `rejoinWouldDemoteMaster`, `peerCrashStaleReason`) only become more conservative with a later time: they skip
  re-slaving the live master on an older crash record and ignore older peer crash entries. A standby runs no
  rejoin.
- The `SetMaster called from` line is a topology INFO line: not printed at the default `log-level-topology` (2).
- At a switchover by the active, the standby sees, for one or two passes, two servers that are not replicas (the
  old master not yet attached to the new one): it runs the extra-master branch as the active would, re-designates the
  master the arbitration peer names (`Re-designating real master ...`) and opens ERR00063 until the old master is
  a replica (2 to 3 s in the lab). View only: the writes of that branch are the active's. Outside a split brain
  ERR00063 reads "Extra master in master-slave topology" and the branch's lines carry no "after split-brain":
  neither a split brain nor, on the standby, a rejoin happens there (`extraMasterDesc`, `afterSplitBrain`).

Unchanged and not part of this regression: a master with no replica attached (no binlog dump thread) does not
reach the last-non-slave branch, on the active or on the standby, so after a short check failure it stays
Suspect (from the code, not tested here). That was so before GH-1847 too; the server-check fix of #2547, now
reverted, also covered it. Left as it is: a separate concept from this regression.

## Tests

- Regtest `testSwitchoverNoDivergenceOnOldMaster` (GH-1847): after a switchover of the active, the standby
  never reopens the old master to writes nor repoints a proxy leader, no divergence on the old master.
- Regtest `testStandbyMasterBackFromSuspect` (in the list run by `all`): one failed check of the master, the
  split-brain simulator's cut of this monitor's own connection to it (`SimulateServerFailure`: the real check
  fails, nothing is cut on the network or the database), lifted as soon as the check failed once. The master
  must be Master again within two checks of answering, its count at 0, the same master, no failover. On an
  arbitrated pair it runs on the standby, by name through the standby's API (the active skips it); a cluster
  without arbitration plays the standby (status S, the standby's code path), then runs the same blip as
  active. Skipped when `failover-falsepositive-ping-counter` is under 3, or when the cluster is not calm or
  has no healthy master at the start.
- A real cut: the standby host refuses its monitor's connections to the master's port for a few seconds
  (the replicas' links untouched); the standby must show the master Master again, count 0.
- Results: in the pull request of the fix.
