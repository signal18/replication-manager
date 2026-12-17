# The failover state of a provisioning (#2642)

## The problem

A provisioning sets the cluster's failover state (`StateMachine.SetFailoverState`) while it creates the
services: the monitor must not discover a topology, refresh the servers or fail over in the middle of it.
While it is set:

- the topology discovery returns at once ("In Failover skip topology detection");
- a server that answers is not refreshed ("Inside failover, skiping refresh");
- the failover check returns at once and keeps ERR00001 ("Monitor freeze while running critical section") open;
- the per-tick checks of the cluster (the proxies' refresh, the backups, the jobs, the states re-asserted
  every tick) do not run.

`ProvisionServices` (the full provisioning, the provision API) waits, once the database services are
provisioned, for every database to answer (`WaitDatabaseCanConn`: `monitoring-wait-retry` ticks of
`monitoring-ticker`, 120 s by default). When one never answered, it returned the error there, before its
`RemoveFailoverState`: the failover state stayed until another provisioning of the cluster or a restart of
replication-manager. The monitor stopped monitoring that cluster (F2), and the only trace of why was a log line
and the HTTP 500 of the API call. Seen on a dev instance: a new 3-node Galera cluster created through the API,
the third node's state transfer aborted, its database never answered, `inFailover: true` until the next
provisioning.

`InitDatabaseService` (one server) released it after the orchestrator's answer, but not on a panic, which the
HTTP server recovers: the process lives on, the failover state set.

## The rule

- **Held, released once, on every way out** (`holdFailoverState`, `cluster/prov_failover_state.go`). It sets
  the failover state and returns its release. `ProvisionServices` and `InitDatabaseService` release it where
  they are done with the servers (the end of the full provisioning; the orchestrator's answer for one server)
  and defer the release for every other way out: an error, a panic. The release removes the state once: a
  failover state another operation sets after it (a failover, a switchover, while `InitDatabaseService`
  finishes) is not removed by the deferred call. The failover state is one flag, not a count: the explicit
  release at the end removes it as `RemoveFailoverState` did there before, whoever else set it meanwhile.
- **The failure is a state, not a frozen monitor** (`ErrProvisionStopped`, WARN0391, HA domain, cluster level).
  A full provisioning that does not reach its end records why: the error of the step it stopped at
  (`WaitDatabaseCanConn` names the servers that did not answer), or "interrupted before its end" on a panic.
  The state says that the steps after that point did not run (the replication user, the proxies, the
  replication bootstrap) and that the cluster must be provisioned again. It is opened at once, re-asserted
  every tick (`checkProvisionStopped`, beside `CheckOrchestratorFailures`), and goes when a provisioning of the
  cluster reaches its end or when the cluster is unprovisioned.
  - A WARNING, not an ERROR: an ERROR of the HA state machine keeps the cluster from being marked discovered
    (`CanMonitor`), which gates the backups and the read-only handling; what the operator acts on (a database
    that does not answer, a replica without its master) has its own state already. This one says why, and
    what did not run.
  - Cluster level: the provisioning of the cluster stopped; the servers are named in its text.
  - Not cleared by an observation (a server that answers later): the steps after the stop still did not run.
    It is the outcome of the last provisioning operation, as ERR00149 is the outcome of an orchestrator action.
- **`WaitDatabaseCanConn` names the servers** it waited for in its error and its log line
  (`unconnectedDatabases`, which `AllDatabaseCanConn` uses too).

## Case matrix (old / new)

| Outcome of the provisioning | Failover state, old | Failover state, new | State, old | State, new |
|---|---|---|---|---|
| `ProvisionServices` reaches its end | released at the end | released at the end | none | none; a WARN0391 of an earlier provisioning goes |
| `ProvisionServices`: a database never answers (`WaitDatabaseCanConn`) | **left until another provisioning or a restart**: no discovery, no refresh, no failover check, ERR00001 | released when it returns | none | WARN0391 naming the servers |
| `ProvisionServices` panics (recovered by the HTTP server) | left | released (deferred) | none | WARN0391, "interrupted before its end" |
| `ProvisionServices`: a service's provisioning fails, every database answers | released at the end (the error is logged, the provisioning goes on) | same | none | none (not a stop) |
| `InitDatabaseService`: the orchestrator answers, done or an error | released after the answer | released after the answer | none (the API's error) | same |
| `InitDatabaseService` panics | left | released (deferred) | none | none |
| Another operation sets the failover state after `InitDatabaseService` released its own | kept | kept (the deferred release does nothing) | | |
| `Unprovision` | released (deferred since #1994) | same | | WARN0391 goes |

## Not covered

- `BootstrapReplication` and `BootstrapReplicationCleanup` (the replication bootstrap that follows the
  provisioning in `Bootstrap`) set the failover state and release it on every return, not on a panic.
  Unchanged: the replication bootstrap is its own change (T27).
- `InitProxyService` and `InitAppService` remove a failover state they never set: they can end another
  operation's. Unchanged.
- `WaitDatabaseCanConn` waits for the monitor's connection pool of each server (`server.Conn`), made at the
  server's first answer and kept for the life of its monitor. It fails only for a server that never answered
  since the monitor started (a new cluster, a server added, a restart or a reload): after an unprovision, the
  pool of the previous life makes the wait pass at once, and a database that does not come back is met by the
  next steps, which retry on their own (the replication user: WARN0390). Unchanged.
- A failure of the replication bootstrap after `ProvisionServices` (in `Bootstrap`) is not WARN0391: the
  provisioning reached its end; the error is the API's.

No setting (T14): releasing the failover state is the monitoring invariant (F2), and WARN0391 is a state like
any other (`monitoring-ignore-errors` hides it). No replication link is stopped, repointed or reset (T27), no
database statement: the change is where the failover state is released, and one state.

## Tests

`cluster/prov_failover_state_test.go`: `TestHoldFailoverStateReleasedOnce` (released, then a failover state set
by another operation kept), `TestHoldFailoverStateReleasedOnPanic`, `TestProvisionServicesDatabaseNeverAnswers`
(the error names the server, no failover state, WARN0391 opened and re-asserted; the next provisioning with the
database answering reaches its end, clears it and leaves no failover state), `TestUnprovisionClearsProvisionStopped`,
`TestInitDatabaseServiceErrorReleasesFailoverState`. Regtest (T13): `testProvisionNodeNeverAnswers`
(`doc/implementation/regtest/REGTEST_TARGETS.md`).
