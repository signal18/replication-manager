# Starting a cluster's services, and stopping them (design)

*Decided on 2026-12-18 and built: the start (`cluster/cluster_services_start.go`), then the stop
(`cluster/cluster_services_stop.go`), approved by the maintainer with its safeguards, since stopping
a master can trigger a failover.*

## What existed before

There was no cluster-level start or stop of services. Each service had its own action: a database
server (`.../servers/{serverName}/actions/start|stop`, MCP `database-start`, `database-stop`), a
proxy (`.../proxies/{proxyName}/actions/start|stop`, `proxy-start`, `proxy-stop`) and an app
(`.../apps/{appName}/actions/start|stop`, `app-start`, `app-stop`). `Cluster.Stop()` is something
else: the monitor's own shutdown of a cluster's monitoring, which stops no service.

## The start (built)

- **REST:** `POST /api/clusters/{clusterName}/services/actions/start` starts it; `GET` on the same
  path returns the last start. The path sits next to `services/actions/provision` and
  `unprovision`.
  - It is not `/actions/start` because the ACL rules match by substring and fall back from one
    matching rule to the next. A `/actions/start` rule would also match `/actions/start-traffic`,
    so anyone holding db-start could start traffic.
- **MCP:** `cluster-start` and `get-cluster-services`, calling the same function.
- **GUI:** the cluster menu's Provision group, item "Start Cluster Services", with the same
  confirmation as Provision.
- **Vigie:** the diagnosis "the services are stopped on the orchestrator" offers it as a card.
- **What it starts:** every *failed* service. A suspect server, or one whose sign-in fails, may be
  running, and an orchestrated start (OpenSVC abort plus restart) would restart it, so those are
  left alone.
- **The order:**
  1. The database servers. The master as last known goes first; with no known master, the
     preferred masters (`db-servers-prefered-master`) go first. This way the cluster comes back on
     its master, never through an election among replicas started first.
  2. The proxies, once their backends are up.
  3. The apps, once their databases and proxies are up.
- **How each service starts:** through its own start, one after the other: `StartDatabaseService`,
  `StartProxyService`, and the orchestrator's `StartAppService`. These are the starts behind
  `database-start`, `proxy-start` and `app-start`. No new start logic is added (T2).
- **Rights:** the route's rule accepts any of `db-start`, `proxy-start` or `app-start`. Each
  service is started only with its own start's grant, checked on its own path. A service the
  caller may not start is skipped, and the start says why.
- **Other skips:** a server in maintenance is skipped ("take it out of maintenance, or start it
  alone"), and so is an app that is not provisioned ("provision it first").
- **Bounded and outside the monitor loop (F2):** the start runs in a goroutine of its own. There is
  one start at a time per cluster; a second one gets 409 with the running start's state. The
  cluster keeps only the last start.
- **Recorded (F11):**
  - the plan is logged in the cluster's log with who asked;
  - so is each service's outcome (started, or failed with its error);
  - and the end of the start.

  Each service's own REST path is part of its outcome (`path`), so an operator can replay one
  start alone.

## The stop (built, decided on 2026-12-18 with its safeguards)

- **REST:** `POST /api/clusters/{clusterName}/services/actions/stop`.
  - **MCP:** `cluster-stop`, destructive. Vigie asks for the cluster's name to be typed, and the
    server checks it too.
  - **GUI:** cluster menu → Provision → **Stop Cluster Services**, with a confirmation saying the
    failover is held.
  - The path is `/services/actions/stop` for the same reason as the start's: an `/actions/stop`
    rule would also match `/actions/stop-traffic`.
- **The failover is held before anything stops** (`holdServices`). It reuses the existing gate:
  failover-mode manual. Failure detection then elects nobody (`isAutomaticFailover`), and when the
  master is failed the existing ERR00002 says that a failover waits for an operator.
  - The mode is saved with the cluster's settings, so the peers read it through the
    configuration's sync: a standby repman does not fail the stopped cluster over either, and the
    arbitrator is never asked, since no failover is attempted.
  - The hold sits inside an **intervention** that names the stop and who asked
    (`StartIntervention`, the tracked WARN0173). The stop opens one, or uses the operator's if one
    is already running.
  - The intervention is kept across a restart (`interventions.json`), together with the hold
    (`InterventionEntry.ServicesHold`: who, when, the mode before).
  - Notifications are muted during the intervention, as for any intervention: the cluster is down
    on purpose.
  - The state answer says it first: "the services of X were stopped on purpose by Y at T: its
    failover is held".
- **The order:**
  1. the apps, so nothing writes;
  2. the proxies, so no traffic comes;
  3. the replicas, so no failover candidate is left up;
  4. the master last.

  Only the cluster's own servers are stopped: a child cluster's server shown in this cluster's
  topology (`ownsServer`) belongs to the child and is left alone. Each service goes through its own
  stop (`StopDatabaseService`, `StopProxyService`, the orchestrator's `StopAppService`), one after
  the other, in the background.

  The order is the order of the requests. An orchestrator whose stop returns before the service is
  down takes the services down almost together: OpenSVC v3 posts the action, and on the dev
  instance the three requests left within 10 ms. The hold is what keeps that safe. Waiting for
  the monitor to see each group down before stopping the next would need a wait bound, a new
  setting: it is proposed, not built.
- **Down is the monitor's failed checks, not the displayed state** (`Cluster.DatabaseDown`). A
  server is down when it is Failed, or when its checks keep failing past
  `failover-falsepositive-ping-counter`. The start plan, the stop plan and Vigie's state answer
  all read it this way.
  - On the dev instance (2026-12-18), a stopped master whose own replicas were all down read
    "Master" at every tick for 7 minutes while each check of it failed: the parent re-infers its
    master from a child cluster's server that replicates from it. This is an older monitor
    behaviour, reported apart.
  - A start that read the state left that master stopped.
- **Refused before anything changes:**
  - a failover or a switchover is running;
  - a running service the caller may not stop. Its own stop's grant (`db-stop`, `proxy-stop`,
    `app-stop`) is checked on its own path, because a cluster half stopped for lack of a right is
    never what was asked.
  - a start or a stop is already running (409).
- **A stop that fails half-way ends the run there.** The services after it stay as they are, and
  each service's outcome says exactly what is stopped: `stopped`, `failed`, or `not_stopped` ("still
  runs: the stop ended at an earlier failure"). The hold stays. This is "leave it as found, or
  stopped at worst".
  - A panic of one orchestrator call is that service's failure (`endServicesRunOnPanic`), never the
    process's (F2). The services after it are `not_stopped`, or `skipped` for a start.
- **A server in maintenance** is the operator's: the stop skips it, as the start does ("take it out
  of maintenance, or stop it alone").
- **A server whose sign-in fails** (ErrorAuth) may run: the start leaves it, the stop stops it, and
  the lift waits until its sign-in works.
- **No replication link is changed (T27):** STOP is not DROP. A server's links stop with it and
  resume from their positions when it starts. A CDC feed into the cluster, or from it into a child,
  pauses while its end is down and resumes after the start.
- **The hold's changes are serialized** under the cluster's `servicesHoldMu`, each from its check
  to its last write: the hold (`holdServices`), the start's request for the lift, and the tick's
  check with its release (`checkServicesHold`). The release takes the hold only while its lift is
  still asked.
  - The monitor never waits for that lock. When a stop holds it, the tick's check is left to the
    next tick (`TryLock`), and the stop being held closes the gate itself. The start's request for
    the lift is one write under `interventionMu`, not under this lock: a stop cannot run while that
    start is not done, and the release reads the request again.
  - The setup of a start or a stop releases `servicesMu` by `defer`, so a panic never leaves it
    taken.
  - Without it, a lift decided on a view that a new stop changed in between would give
    failover-mode back while that stop stops the services.
  - Lock order: `servicesMu`, then `servicesHoldMu`, then the package's `interventionMu`, never the
    reverse. The monitor takes the last two only.
- **An operator's intervention reused by a stop** keeps its scheduled end on hold while it carries
  the stop's hold. An INFO line says so once (`EndPostponed`). It ends at the first tick after the
  lift, so the hold and the intervention end together.
- **The hold waits for every database server of the cluster.** One that never answers again (a
  decommissioned server, a sign-in that keeps failing) keeps it, with the intervention's
  notifications muted. End the intervention to drop the hold, then set failover-mode yourself.
- **Lifting the hold takes two steps.**
  1. A start in which every database server's start went through (started, or already running)
     asks for the lift (`ServicesHold.LiftAskedBy`).
  2. The monitor lifts the hold at the first tick where its last check of the master, and of every
     other database server of the cluster, succeeded (the fail count reset, `servicesSeenUp`).
     - With no master known (none elected while the mode was manual), every server of the
       cluster's own must answer, and there must be at least one.
     - That check runs after the topology's refresh and before the failure check
       (`checkServicesHold`).

  The start's word alone is never enough (F5), and neither is the displayed state. On the dev
  instance, a first build lifted the hold as soon as the replica answered, because the stopped
  master read Master. Two seconds later the master read Failed: in automatic mode, the failover
  would have elected the replica. Once
  lifted, failover-mode is given back as it was, and the intervention is ended if the stop opened it.
  A start that leaves a database server unstarted asks for nothing, and the hold stays. A new stop
  withdraws a lift that was asked for but has not happened yet.
- **The hold is kept while the services are down:** each monitoring tick, before the failure check,
  sets failover-mode manual again if something set it back (`checkServicesHold`, a WARNING line
  says so):
  - a restart that read `failover-mode = "automatic"` from `/etc` (an immutable value is never
    saved over, so only the intervention's record carries the hold across a restart);
  - a reload of the configuration;
  - a settings change.

  To drop the hold without a start, end the intervention. failover-mode then stays manual, and a
  WARNING line says to set it back by hand. An operator's intervention with a scheduled end drops
  the hold the same way when its end comes.
- **An operator's intervention reused by the stop:** its WARN0173 keeps the operator's reason and
  adds "cluster services stopped by X: failover held until a start".
- **Galera:** failover-mode does not gate the move of the virtual master (#2350). The stop stops the
  virtual master last, so it stays in place while the other nodes stop. This is not proven on a
  Galera cluster.
- **Not proven on an active/passive pair:** the dev instance has none. The peer's side rests on the
  configuration's sync of failover-mode; the regtest pair has to prove it (T13).
