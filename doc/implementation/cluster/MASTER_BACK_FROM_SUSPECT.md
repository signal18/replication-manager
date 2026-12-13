# The master back from Suspect after a short check failure

Issue: #2544. Code: `cluster/srv.go` (`Ping`, `isMasterBackFromSuspect`). Regtest:
`regtest/test_standby_master_back_from_suspect.go`. Unit test: `cluster/srv_master_back_test.go`.

## The bug

A check of the master that fails (a name lookup timeout, a refused connection) counts a failure
(`FailCount`) and moves the master from Master to Suspect (`Master Failure detected! Retry 1/5`);
`failover-falsepositive-ping-counter` failures declare it Failed. When the master answered again before
that, the server check did not bring it back:

- `Ping` resets the failure count of a server that is not Suspect only, and its branches return the
  designated master of active-passive and the lone server to Master, never the master of a master-slave
  topology;
- the topology pass did it for the active: the master it knows is re-armed at every pass (`SetMaster`), as
  long as the master has a binlog dump thread (a replica attached) or is in state Master. A standby goes to
  `standbyDesignateMaster` (GH-1847, `HEARTBEAT_AND_ARBITRATION.md`), which keeps the master it knows as it
  is and returns at once when its pointer already is that server; an active whose master has no replica
  attached goes to the "no slaves" branch.

So the standby of an arbitrated pair kept its master Suspect for good, with its count. Seen on a test
environment in December 2026: a name lookup timeout of the master's check at 19:35, the master answering
3 s later; 17 hours after, the standby still showed it Suspect, count 1, while the active showed it Master,
count 0. Consequences: the standby showed the master down (`IsDown`) while it served, and every later blip
added to the count kept, so a short failure could declare a live master Failed after fewer failed checks
than `failover-falsepositive-ping-counter`.

## The fix

When the check reads the cluster's master again (connected, `Refresh` done, no channel of
`replication-source-name`) while it is Suspect, `Ping` sets it back to Master and its failure count to 0
(`FailCount`, `FailSuspectHeartbeat`). Nothing is written on the server.

| Monitor | Before | Now |
|---|---|---|
| Active, master with replicas attached | back to Master by the pass of the failed check, which re-arms the master it knows (`SetMaster`), the count reset at the next check | unchanged: that pass re-arms it, the next check resets the count |
| Active, master with no replica attached (no binlog dump thread) | Suspect for good, the count kept | Master again at the check that reads it, the count at 0 |
| Standby (arbitration) | Suspect for good, the count kept | Master again at the check that reads it, the count at 0 |

- Never during a failover: the check skips its refresh while the failover state is held, and the condition
  checks it again for a failover started meanwhile (from the API), which decides the states of the old and
  the new master itself.
- The proxies are refreshed on the transition by the same end-of-check block as any state change
  (`backendStateChangeProxies`, when the state changed and is not Suspect), and the topology pass still
  runs its branch for the master: on the active the per-pass re-arm (`SetMaster`, which now finds it Master: no master change time)
  and the read-only check of the master, on the standby nothing (it never opens a master to writes).
- The master pointer does not move: the master is the one the monitor knew, only its state and its count
  come back.
- A master that answers between failed checks starts each failure sequence again at 1 of
  `failover-falsepositive-ping-counter`: it is declared Failed after that many failed checks in a row, not
  in total. The active already counted this way (its pass re-arms the master and the next check that reads
  it resets the count); the standby, and an active whose master has no replica attached, now do the same.
  This is the one place where the time to declare a flapping master Failed changes. Not `SetMaster`: the master did not change, so no master change time is recorded
  (`MasterChangeTs`, the anchor of the rejoin guards, `srv_rejoin_guard.go`).
- Out of scope, unchanged: a master that reached Failed (its return goes through the unconnected state,
  the rejoin and the discovery), the designated master of active-passive and the lone server (their own
  branch, before this one), Galera and group replication members (their own checks and topology pass), a
  master read again as a replica (the topology pass decides).
- No failover, switchover, election or rejoin decision changes. No replication link is stopped, repointed
  or reset (T27).
- Known and left as it is: the active's pass that re-arms a Suspect master records a master change time
  (`SetMaster` on a server that is not Master), once per failed check of the master; seen on the regtest
  (the active phase moves `MasterChangeTs`, the standby phase does not).

## Tests

- Unit: `TestIsMasterBackFromSuspect` (active and standby; not another server, not a Failed or
  unconnected master, not a Galera or group replication member, not while no master is known; the master
  told by its id, the virtual master).
- Regtest `testStandbyMasterBackFromSuspect` (in the list run by `all`): one failed check of the master,
  the split-brain simulator's cut of this monitor's own connection to it (`SimulateServerFailure`: the real
  check fails, nothing is cut on the network or the database), lifted as soon as the check failed once.
  The master must be Master again within a tick of answering, its count at 0, the same master, no
  failover, and on the standby no master change recorded. On an arbitrated pair it runs on the standby,
  by name through the standby's API (the active skips it); a cluster without arbitration plays the standby
  (status S, the standby's code path), then runs the same blip as active. Skipped when
  `failover-falsepositive-ping-counter` is under 3 (one or two failed checks must stay below it), or when
  the cluster is not calm or has no healthy master at the start.
- Results, 2026-12-13:
  - a real arbitrated pair in the lab (MariaDB 10.11 primary and replica, two replication-manager
    instances, an arbitrator), the regtest run on the standby, on the 4.0 and on the 3.1 line: before the
    fix FAIL (the standby's master still Suspect, count 1, 15 s after it answered; the active showed it
    Master, count 0: the picture of the bug), after the fix PASS (Master again, count 0, 2 s after it
    answered, master change time unchanged);
  - a dev instance, MariaDB 11.8, master-slave of three servers, no arbitration (plays the standby, then
    the active), on the 4.0 line: before FAIL (still Suspect, count 1, 15 s after it answered), after PASS
    (standby: 2.1 s, master change time unchanged; active: 2.1 to 3.6 s).
