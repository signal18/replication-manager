# Starting a cluster's services, and stopping them (design)

*Decided on 2026-12-18. The start is built (`cluster/cluster_services_start.go`). The stop is only
written below and waits for the maintainer's decision: it is HA behaviour, since stopping a master
can trigger a failover.*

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
- **MCP:** `cluster-start` and `get-cluster-start`, calling the same function.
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

## The stop (proposed: not built)

A stop of a cluster's services is the reverse of the start, but it touches high availability. When
a master stops while replicas run, the monitor sees the master failed. With `failover-mode`
automatic, it elects a replica and fails over to it, which is exactly what a stop of the whole
cluster must never do. The proposal:

- **API:** `POST /api/clusters/{clusterName}/services/actions/stop` and the MCP tool `cluster-stop`
  (destructiveHint: Vigie asks for the cluster's name to be typed). Its rule is any of `db-stop`,
  `proxy-stop` or `app-stop`, and each service needs its own grant, as for the start.
- **Order:** the reverse of the start.
  1. The apps, so that nothing writes.
  2. The proxies, so that no traffic arrives.
  3. The replicas, each through `StopDatabaseService`. Then no replica is left as a failover
     candidate.
  4. The master last.
- **Failover held:** for the duration of the stop, the cluster's failover is held. The stop takes
  the same guard as a switchover in progress (`IsInFailover`), so the master's stop starts no
  election even with automatic failover. The guard is released when the master's stop has
  returned. To decide: whether the cluster then stays in maintenance until the start (the start
  would release it), or the failed state is simply expected and the start is what brings it back.
- **Replication links (T27):** no link is touched. Stopping a server stops its threads with it.
  Starting it again resumes them from their positions, so no `RESET` and no `CHANGE MASTER`.
  - A CDC feed into the cluster (its child clusters, a parent's feed) stops reading while the
    master is down and resumes after the start. That is the behaviour of a server's own stop today.
- **Refusal:** a stop asked while a failover, a switchover, a reseed or a rolling action runs is
  refused.

**To decide (maintainer):**
1. Is the stop wanted at all? If yes, should the failover be held as above, or should the cluster
   be put in maintenance first?
2. Should replicas stop before the master as proposed, or the reverse (master first, then replicas,
   with the failover held)?
