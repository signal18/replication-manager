# Cluster actions: deployment primitives and the cluster workflow (as built)

The as-built form of the "Actions" section of `DEPLOY_VS_MONITOR_MODEL.md` (4.5): the deployment
gives the primitives, the cluster owns the workflow. Code: `cluster/cluster_action.go` (the
workflows, the runner, the script, the states), `cluster/cluster_action_members.go` (the
primitives of servers, proxies and apps, the rolling host, the waits), `cluster/cluster_roll.go`
(the rolling entry points).

## 1. The primitives

A member is one deployed instance: a database server, a proxy, an app service or one instance of
it on a node (`ActionMember`). It gives:

| Primitive | Meaning |
|---|---|
| `Stop(a)` | stop it, then wait until its monitor sees it down |
| `Act(a)` | the action on the stopped member (or before the stop, see `ActsBeforeStop`) |
| `Start(a)` | start it, then wait until its monitor state is back |
| `Restore(a, step)` | after a failed step, put it back as found; returns what it is left as |
| `IsDown()` | the monitor's view |
| `ScriptArgs()` | host and port for the client's script |

The action (`DeployAction`) is `restart`, `apply-config`, `upgrade` (with its `Pass`, "pull" then
"clean" on an image orchestrator) or `reprovision`.

The primitives call the cluster's existing service functions, unchanged: the cookies, the client
start and stop scripts, the freeze and the database waits stay where they were. A primitive an
orchestrator lacks returns `ErrOrchestratorNotSupported` (the orchestrator interface's sentinel).
They are not new methods of the `Orchestrator` interface: that interface stays the per-backend
service layer; the primitives sit one level up, where the cookies and scripts already live, so
that wrapping changed nothing.

### Servers (`serverActionMember`)

| Action | Stop | Act | Start |
|---|---|---|---|
| restart, apply-config | freeze, `StopDatabaseService` (retried while OpenSVC answers that an orchestration of the service is in progress, bounded like the idle restart), `WaitDatabaseFailed` | `UpgradeDatabaseDeploymentOnStart(keepImage)`, non-fatal as before | `StartDatabaseWaitRejoin` (in place: `StartDatabaseService` + `WaitDatabaseStart`), unfreeze |
| upgrade, image ("pull" / "clean") | freeze, `StopDatabaseServiceClean` (pull) or `StopDatabaseService` (clean), `WaitDatabaseFailed` | `UpdateDatabaseServiceConfig(forcePull)`: before the stop on OpenSVC, after it on Kubernetes; fatal on a Kubernetes pull, warned otherwise | `StartDatabaseWaitRejoin`, unfreeze |
| upgrade, on-premise | `StopDatabaseServiceClean`, `WaitDatabaseFailed` | the host step (`rollingUpgradeHostStep`), the upgrade script (`UpgradeDatabaseService`, which starts it) | `WaitDatabaseStart` |
| reprovision | the check: the orchestrator answers (`Check`) and, on OpenSVC, the definition renders. Nothing is stopped or destroyed | `UnprovisionDatabaseService`, `WaitDatabaseFailed`, `InitDatabaseService` | `StartDatabaseWaitRejoin` (the old master: `WaitDatabaseStart`), then the reseed wait (`waitRollingReseed`) |

### Proxies (`proxyActionMember`)

Stop: `StopProxyService`, wait down. Act: `RefreshProxyServiceDefinition` (skipped where the
orchestrator has none: the start re-fetches the configuration where it can). Start:
`StartProxyService`, wait up.

### Apps (`appActionMember`, `AppActionMembers`)

Members: the instance on the node given; else, on OpenSVC v3, one member per running instance
when the app runs several (a flex app keeps instances up while another restarts); else the
service as a whole (on OpenSVC v2, its default agent). Stop: `StopAppService(app, node)`, wait
down. Act: apply-config pushes the definition and the config and secret maps
(`RefreshAppServiceDefinition`, `UpdateAppConfig`), fatal; restart refreshes the definition,
non-fatal. Start: `StartAppService(app, node)`, wait up.

On OpenSVC v3, a stop and a start with a node act on that instance only (`StopInstanceV3`,
`StartInstanceV3`); the stopped instance is frozen so that the orchestrator does not start it
again or move it, and its start unfreezes it. This also changes `apps/{app}/actions/stop/{node}`
and `start/{node}` on v3, which stopped and started every instance before (the restart already
acted on one instance, #2223).

## 2. The workflows

`cluster.RunAction(action, members)` picks the workflow; the rolling entry points pick it
themselves (below).

- **Rolling with switchover** (`rollingSwitchoverWorkflow`), for the servers of a replicated
  cluster: for each pass, each replica in the cluster's replica order (`cluster.slaves`, ignored
  ones left out) is put in maintenance, its binlog backup awaited where the policy says, stopped,
  acted on, started, synced with the master, taken out of maintenance; then a switchover
  (`SwitchoverWaitTest`); if the master did not move, the old master is left as it is; else the
  workflow waits until the monitor sees the old master as a replica (`WaitDatabaseReplica`: a
  PostgreSQL switchover restarts the old primary as a standby; a MariaDB one is a replica at
  once), then the old master is put in maintenance, each pass run on it with a sync after each, taken out of
  maintenance; then the switchover back (`SwitchOver`). Two switchovers, as before.
- **Member by member** (`memberByMemberWorkflow`), for everything else: stop, act, start, one
  member after the other.

The differences between the rolling actions are kept as a policy (`rollingPolicyFor`), so the
sequence of each is the one it had:

| Action | Passes | A replica found down | Binlog backup wait | Old master down after the switchover |
|---|---|---|---|---|
| restart | one | not touched, still awaited in sync | yes | error |
| reprovision | one | skipped | no | skipped |
| upgrade, image | pull, then clean (all replicas per pass; both passes on the old master) | skipped | no | error |
| upgrade, on-premise | one | skipped | yes | error |

Entry points, their guards unchanged:

| Today's call | Workflow |
|---|---|
| `RollingRestart` (failover sync off, `InRollingRestart`) | rolling; with no replica, member by member on the master restarted in place |
| `RollingReprov` (reentrancy lock, autorejoin required, autoseed and a reseed method piloted) | rolling, whatever the replica count (with none, the switchover leaves the master alone, as before) |
| `RollingUpgrade` (the image resolved first) / `rollingUpgradeOnPremise` | rolling |
| `UpgradeDatabaseService` on one server (`rollingUpgradeStopUpdateStart`) | member by member, one pass at a time |
| app restart (`apps/{app}/actions/restart[/{node}]`), app apply (`settings/actions/apply-template`) | member by member over `AppActionMembers`, in the background |
| proxy restart (`proxies/{proxy}/actions/restart`, new) | member by member, in the background |
| `RollingJobsUpgrade` | outside the workflow: it starts and stops nothing (a cookie per server) |
| an app restart with a rid (OpenSVC `container#N`) | the orchestrator's own resource restart, outside the workflow |

## 3. The guard: only the cluster's own members

**Another cluster's servers are not members.** The member list of a cluster's actions
(`cluster_roll.go`, `serverActionMembers`) leaves out, silently, every server whose owning
cluster is another one (`SourceClusterName`: a child's server the parent monitors,
`AddChildServers`). That cluster's own actions act on it. One debug line in the maintenance log,
no state: it is how the topology is wired, not an anomaly. The guard does the same for any other
member list (one debug line, no state).

Before 2026-12-03 these servers were refused with ERR00144 at every rolling action of the
parent, and the state never cleared: it cleared only when an action on that member succeeded,
and a refused member never acts.

Before any workflow runs, `RunAction` (`actionRunner.guard`) refuses and skips, with
**ERR00144** naming the member and the reason, and goes on with the others. ERR00144 is kept for
real anomalies only:

- a server whose service is not one of the cluster's (`<cluster>/...`);
- a server whose service another member already acts on (a duplicate service).

The rolling workflow also skips, with ERR00144, a member it was about to act on as a replica
while it is the current master.

**Found, guarded, cause.** On dev3 the parent cluster monitors its child's `db1`
(`cluster/cluster_topo.go`, `AddChildServers`, which creates the monitor with the child as its
source and marks it ignored), and that monitor carried the parent's service name
`dev3/svc/db1`, the parent master's own service. Cause: `cluster/srv.go`, `newServerMonitor`,
named every server's service after the monitoring cluster (`cluster.Name + "/svc/" +
server.Name`). The rolling loops skipped it only because it is ignored.

Fixed in the same change:

- `newServerMonitor` names the service after the owning cluster (`SourceClusterName`, which is
  the cluster itself for its own servers): the child's `db1` seen from the parent is
  `dev3-child/svc/db1`. Unchanged for every server a cluster owns.
- The readers of `ServiceName`, after the fix, for a child's server seen from its parent: the
  OpenSVC database paths (`prov_opensvc_db.go`: provision, template refresh, config keys, start,
  stop, restart, abort, clear, unprovision, purge, the collector API lookups, which built the
  name by hand and now read `ServiceName`), freeze and unfreeze (`prov.go`), the working-node
  lookup (`srv.go` `GetWorkingOrchestratorNode`, built by hand before), the PostgreSQL cap and
  instance update (`cluster_resize_dynamic.go`), the server terminal (`server/server_tty.go`,
  built by hand before), the inventory and the GUI (`GetServiceName`), the log lines of
  `prov.go`: all now name the child's real service. Kubernetes names its objects from the
  cluster's namespace and the server's name, not from `ServiceName`: a child's server seen from
  its parent would still address the parent's namespace there; the loops below keep the parent
  from acting on it.
- The loops over `cluster.Servers` that act on a service or a link on behalf of the cluster
  take its own servers only (`ownServers`, the rule `resizeServers` already applied, now
  shared): the provision order (`galeraProvisionOrder`, used by `ProvisionServices`), both
  loops of `Unprovision`, the jobs table at `Bootstrap`, `BootstrapReplicationCleanup` (it reset
  the child's replication) and the links of `BootstrapReplication` (it repointed the child's
  link). Loops left as they are, on purpose: the failover, switchover and rejoin paths, which
  repoint a child's link from the parent by design and already test `SourceClusterName`; the
  read-only ones (states, counters, getters).
- Loops that still act on every monitored server, child included, through SQL (not a service,
  not a link), listed for a decision: `RotatePasswords`, `ApplyMonitorCredential`,
  `SetDBUserCredentials`, `RevokeDBUserGrants`, `fixAnonUsers`, `fixNoPasswordUsers`,
  `installPasswordPlugin` (`cluster_sec*.go`), `KeyRotation` (`cluster_key.go`),
  `SetDBDynamicConfig` (`cluster_set.go`), `DisableSemisync` / `EnableSemisync` (tests).

## 4. A failed step

The first failed step stops the workflow. The member is restored as found (`Restore`):

- the stop failed: left running (unfrozen);
- the action failed on a stopped member: started again on its previous definition (a server
  waits for its rejoin);
- the start failed: left as it is.

A reprovision cannot give data back once it is destroyed, so it checks before destroying: the
orchestrator answers and the definition renders. A failure in the check leaves the server
untouched. A failure after it (the unprovision, the provision, the start, the reseed) leaves the
server as it is, and ERR00143 says "destroyed and not provisioned again" or "provisioned again
but not back".

## 5. The client's script (F6)

`prov-db-action-script`, `prov-proxy-action-script`, `prov-app-action-script` (TOML, like the
other `prov-*-script` keys): when set, the script **replaces the Act step** of that member kind.
Stop and start stay repman's, with their pre and post scripts (`prov-db-stop-pre-script`,
`prov-db-start-post-script`... the former `prov-db-start-script` / `prov-db-stop-script` are the
post scripts: `PROV_ACTION_SCRIPTS.md`).

- Arguments: `action member host port cluster` (no secret).
- Environment: `GetExecEnv()` (the API credentials, never on the command line), plus
  `REPMAN_ACTION`, `REPMAN_ACTION_PASS`, `REPMAN_ACTION_MEMBER`, `REPMAN_ACTION_MEMBER_KIND`.
- Exit 0: done. Anything else fails the step (the member is restored, ERR00143).
- Its command line and output go to the maintenance log.

The older `prov-db-start-script`, `prov-db-stop-script`, `prov-db-bootstrap-script` and
`prov-db-cleanup-script` are now aliases of the post scripts of `PROV_ACTION_SCRIPTS.md` (#2693): the
new keys take the credentials from the environment only; a script still set under a former name
keeps the password on its command line, masked in the log, for compatibility.

## 6. Logs and states (F11, T3, T5)

- Every step goes to the maintenance log (`ConstLogModMaintenance`): the action and workflow
  with its members at the start, each step of each member, its error, the script's command line
  and output, the end. The service calls under a step log what they ran, as before.
- **CINF0043** (info, one per running action and member): "Action X running on cluster C:
  member M, step S, since T".
- **ERR00143** (error, per member): "Action X on M stopped at its S step: error -- the member is
  <what Restore left>". It stays until an action on that member succeeds.
- Both are raised by `checkActionStates` from the action registry (`cluster_action.go`, one per
  cluster, bounded: one entry per running action and per failed member).
- **ERR00144** (error, per member): the guard refused and skipped it, with the reason (a
  service not the cluster's, a duplicate service, a "replica" that is the current master). Each
  run judges its members again: the refusals of earlier runs are dropped when an action starts
  (`resetRefused`), so the state says what the latest run refused, and an action on that member
  that succeeds clears it too. Another cluster's server is never refused (section 3).
- The registry of a cluster is dropped when the cluster stops or is deleted (`releaseMonitors`).

## 7. The waits: on state, never a ping

Servers use the existing waits (`WaitDatabaseFailed`, `StartDatabaseWaitRejoin`,
`WaitDatabaseStart`), which read the monitor's state. Proxies and apps wait on `IsDown()`, read
every second (the member is marked due at each read) for at most `monitoring-wait-retry` ticks, plus twice the app's check interval for
an app. After each stop and start, the member is marked due (`MarkDue`): the monitor scheduler
checks it at the next tick instead of after its interval (60 s by default for an app). An app
checked through its server (an engine app in rdbms mode) marks its server. One instance of a
multi-instance app is waited on the orchestrator's instance state: the app's check still passes
on the other instances.

`MarkDue` belongs to the monitor subscription (`monitor_subscription.go`). Until it lands,
`cluster_action_due.go` defines it as a stand-in that asks for nothing; the waits then cover the
check interval. Whichever of the two changes lands second deletes the stand-in.

## 8. Replication links (T27)

The workflow itself runs no SQL on a link.

- Stopping a server stops every channel it applies, with the process; starting it starts them
  as they are defined.
- The switchover away and back moves the managed channel (`replication-source-name`) of the
  replicas to the new master, through the switchover code and its guards. No other channel.
- The clean stop of an upgrade sends `SHUTDOWN WAIT FOR ALL SLAVES` on a MariaDB master
  (`StopDatabaseServiceClean`), as before.
- **A reprovision destroys the replica's data, so every channel defined on it goes with it**,
  other channels included (a client's multi-source, a link from another cluster). The reseed and
  the rejoin rebuild the managed channel only. This is existing behaviour, unchanged here.

## 9. Known gaps

- An active-passive or single-server cluster gets no rolling reprovision or upgrade (the
  switchover finds no candidate and the master is left alone, as before); its restart is the
  in-place restart.
- A single restart of an engine app of a replicated PostgreSQL cluster runs the app's
  primitives, not the cluster's rolling workflow; the cluster's rolling restart does.
- The instance-level path of a multi-instance app on OpenSVC v3 is not covered by a regtest yet.
