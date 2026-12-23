# The monitor plugin: one interface for everything repman monitors (design)

**Decided as the direction (Stéphane, 30/11), design only, nothing coded yet.** One monitor
interface for every object repman monitors and provisions: database servers, proxies, apps and CDC
links. A *monitor plugin* is the implementation of that interface for one family, next to the
replication, orchestrator and snapshot plugins (T7: one interface, many backends). "Engine" keeps
its MariaDB meaning only (InnoDB, Aria, RocksDB...): a monitor plugin is never called an engine.

The interface itself is decided, not to design later. What follows is its contract, its first two
plugins, the evidence that it removes duplicated code (T2), and the path to it, each step building
and passing its tests.

## The monitored object and its contract

`ServerMonitor` becomes the generic monitored object: a named thing of a cluster, placed,
provisioned, checked every tick, with states, actions, jobs and stats. Its family's work is its
monitor plugin's. The common contract (`MonitorPlugin`), what every family answers:

| Concern | What the plugin answers |
|---|---|
| Identity | its kind (`monitor_rdbms`, `monitor_cdc`, `monitor_proxy`, `monitor_app`), name, host, port, version and flavor (its logo) |
| Placement | its agent, its orchestrator service, its node (the orchestrator plugin places it; the monitor plugin names what it needs) |
| Provisioning | its service definition for the orchestrator (the templates of today: `OpenSVCGet*Section`, the Kubernetes counterparts) |
| The per-tick check | connect and ping; status and variables as key/values; its role (primary, replica, standalone, or none); health (up, suspect, failed) |
| States and errors | its states, each with its level and domain (T3), through the cluster's state machines |
| Actions | start, stop, restart, reprovision; and what its capabilities add |
| Jobs | the jobs it runs, if any (the database jobs container for monitor_rdbms) |
| Stats | its metrics for the graphs (carbon), bounded (T18) |

**Capabilities**, declared by each plugin, and checked by every caller before it asks anything:
replication links (in the shape of `SHOW ALL SLAVES STATUS`: IO thread = copy, SQL thread = apply,
lag, position, last error; start, stop, position reset), failover candidate and election, backup,
SQL jobs, backends and routing (proxies), routes (apps), stream and remote repman (cdc). A
monitored object never gets work its plugin does not declare: a non-RDBMS server is monitored and
fed, never a failover candidate unless its plugin says so.

## How it maps onto Go and onto out-of-process plugins (decided)

- **The common contract is an interface**, `Monitor` (identity, placement, provisioning section,
  the per-tick check, states, actions, jobs, stats).
- **Shared code lives in an embedded base struct**, the way every proxy embeds `Proxy` behind
  `DatabaseProxy` today: the state and previous state, the fail count and suspect, maintenance,
  credentials, certificates, the agent and service name, the stats sink are written once in the
  base, and every monitored kind embeds it.
- **Family capabilities are small separate interfaces**: `Replicator` (the links, in the shape of
  `SHOW ALL SLAVES STATUS`, start, stop, position reset), `Failover` (candidate, election, promote),
  `Backup`, `Backends` (a proxy's backends and routing), `Routes` (an app's routes). A caller asks
  with a type assertion (`if r, ok := m.(Replicator); ok`), never by the kind's name.
- **Where the base needs family behaviour, it is passed explicitly** (a function or a small
  interface given to the base), never a virtual override: Go has none, and an embedded base that
  calls "its" method gets its own, not the family's.
- **One plugin, several interfaces.** An in-process type implements as many interfaces as it has
  methods for. An out-of-process plugin declares its capabilities in its manifest (`monitor`,
  `replication`, `failover`, `backup`...) and answers the matching wire calls; repman's host adapter
  for it exposes exactly the Go interfaces its manifest declares, no more: the same principle as the
  replication plugins' manifests today.
- **Examples**: monitor_rdbms is `Monitor` + `Replicator` + `Failover` + `Backup`; monitor_cdc is
  `Monitor` + `Replicator` + the remote-repman proxy; Sphinx, later, `Monitor` + `Replicator`, never
  elected (no `Failover`).

## The interface (decided)

```go
// Monitor is what every monitored object answers (cluster/monitor.go).
type Monitor interface {
	Kind() string                // "monitor_rdbms", "monitor_cdc", later "monitor_proxy", "monitor_app"...
	GetId() string               // identity
	GetName() string
	GetHost() string
	GetPort() string
	GetURL() string
	GetState() string            // states and errors, through the base
	GetPrevState() string
	IsDown() bool
	IsRunning() bool
	Check(wg *sync.WaitGroup)    // the per-tick check (ServerMonitor.Ping today)
	Version() *version.Version   // version and flavor (its logo)
	Role() string                // primary, replica, standalone, or "" for a kind without one
	StatusValues() map[string]string   // status and variables as key/values (the server page, the graphs)
	StatusSummary() (string, string)   // its product's status in one word and its level, "" for a server or a link
	VariableValues() map[string]string
	GetServiceName() string      // placement: its orchestrator service, its agent
	GetAgent() string
	ProvisionSections() map[string]map[string]string // its service sections for the orchestrator
	Row(c *Cluster) MonitorRow   // its row in cluster c's servers table (monitor_row.go)
}

// The capabilities, each asked by a type assertion.
type Replicator interface{ ReplicationLinks() ReplicationList }  // the existing replication interface's links
type Failover interface{ IsFailoverCandidate() bool }             // election and promotion (cluster_fail*.go ask it)
type Backup interface{ BackupMethods() []string }                 // logical, physical, snapshot
type Backends interface{ Backends() []Monitor }                   // a proxy's routing targets
type Routes interface{ Routes() []AppRoute }                      // an app's HTTP and TCP routes
```

Coded in `cluster/monitor.go` (step 1): `ServerMonitor` answers it as monitor_rdbms, with thin
methods over its own fields (`Kind`, `GetId`... `Role`, `StatusValues`, `VariableValues`,
`ProvisionSections` = `GenerateDBTemplateMap`, `Check` = `Ping`, `ReplicationLinks` =
`server.Replications`), checked at compile time. The stats stay in the check until a second kind
needs them.

The base, embedded by every kind (cluster/monitor_base.go), **created with the first kind that has
no field of its own yet, CDCLink (step 2)**: `MonitorBase{Id, Name, Host, Port,
State, PrevState, FailCount, FailSuspect..., ClusterGroup, ServiceName, Agent}` with its methods
(`SetState`, `SetPrevState`, `SetSuspect`, `IsDown`, `SetMaintenance`, `SetCredential`,
`CertificatesReload`...): the fields stay promoted, so the JSON the GUI reads and every caller keep
their names. Where the base needs a kind's behaviour (the check after a failure, the provisioning
section), the kind passes it explicitly.

## The two first monitor plugins

### monitor_rdbms

**One monitor plugin for MariaDB, MySQL and PostgreSQL together.** One plugin per flavor was
rejected and stays rejected: the per-flavor differences stay where they are today, in `dbhelper`'s
engine branches (T1, T23). Never split it per flavor.

It is today's SQL-server monitoring, **moved, not wrapped**: the code is tested, so the step is a
move of code behind the interface.

What moves from `ServerMonitor` into it:
- the connection and the check: `Ping`, `Refresh` and what they call (`srv.go`): the version
  (`GetDBVersion`, MaxScale's), the variables and status, the plugins, the replication rows, about
  136 distinct `dbhelper` functions over `srv*.go`, branched on `IsPostgreSQL()` in some 18 places;
- the `Has*` checks (`srv_has.go`: binlog, GTID, semisync, read_only, slow log, PFS...) and the
  `Check*` of the server (`srv_chk.go`: settings, privileges, disks, binlogs, max connections...);
- the replication links (`server.Replications`, the native and the CDC rows of the replication
  interface, `replication.go`), the rejoin and reseed (`srv_rejoin*.go`), the backups and the
  binlog services, the schema and PFS monitoring, the jobs (`srv_job*.go`, the jobs container);
- its provisioning section (`prov_opensvc_db*.go`, `prov_k8s_db.go`).

What stays on the generic object: its identity, placement, states, actions dispatch, stats sink.
The failover and the election stay in the cluster, asking the capability (only monitor_rdbms
declares "failover candidate" for now).

### monitor_cdc

A CDC link or destination is a **real monitored object** of kind `monitor_cdc`, with its own
per-tick check from the stream: the publisher, the reader, the position, the lag, the continuity,
the liveness; its states (WARN0368's stopped-following, CINF0041's reset, the stream's errors);
and its actions (start, stop, reset the stream). It **replaces `ExternalServer`** and the disguised
JSON rows: the servers table shows it because it is a monitored object, not because the API mimics
a server.

What moves into it:
- `cluster/cluster_external_replica.go`: `ExternalReplica`, `ExternalServer`, `externalServerOf`,
  `subscriberReplica`, `subscriberRow`, `subscriberSilent`, `listReplSubscribers`,
  `GetRemoteChildClusters`, `publishReplSubscriber`, `writeReplSubscriber`, `linkChannel`,
  `checkParentLinks` (its rule on a CDC link);
- the stream status (`cluster/cluster_replplugin_s3.go`: `ReplicationStreams`, `replStreamStatus`,
  the publish and feed TOML sync stays the supervisor's), and the reset
  (`cluster_replplugin_reset.go`);
- the GUI reads it as any monitored object: its row, its menu (start, stop, reset), its logo.

**The remote repman.** A cross-instance link gets the same features monitor_rdbms has for a server:
monitor_cdc connects to the repman on the other side of the link and proxies its status and
objects.
- It reads, from the remote repman API: the remote cluster's servers and their states, the link's
  apply side (the reader's position, lag, last error), the remote cluster's topology and alerts.
  The local view then shows the real remote state, not only what the bucket says.
- Actions go through the remote API with the remote side's own ACL: start or stop the reader, reset
  the stream, maybe a failover of the remote cluster. Nothing bypasses the remote repman's rights.
- Identity: what was decided for the S3 link: the logged-in user on both sides, no password asked
  when the login user is the registered user, the peer and Cloud18 SSO mechanisms already there.
- When the remote repman is unreachable, monitor_cdc falls back to what the bucket shows (the
  subscriber object, its last-seen time), with a state "remote repman unreachable", as a server
  that does not answer.
- Boundary: repman to repman only. Never the CRM (the standing rule: no CRM and repman
  communication).

What exists today for it (T2): the peer client (`peer/client.go`: `PeerLogin`,
`PeerLoginWithBearer` with the instance's realm token, `Get`/`Post`), the peer poll that pulls a
peer's `/api/clusters` (`peer.PeerManager.GetClusterDetails`, `connectPeer`), the per-user peer
sessions acting as the logged-in user on a Cloud18 infrastructure (`server_cloud18_infra.go`:
`peerLoginAs`, `peerIdentityFor`, `peerSessions` with their TTL), and the Cloud18 SSO. The only
websocket is the terminal (`api.go`, `handlerTerminal`): no event channel between instances.
What is missing: a per-link session to the remote instance (the peer sessions are per user and per
infrastructure, not per link), the remote endpoints a link needs in one call (the link's apply side
of one cluster), and the liveness channel. The liveness question (websocket or heartbeat) is
answered by this same connection: the per-tick read of the remote API is the heartbeat; a
websocket would only lower the delay, so it is not needed first.

## The row of a monitored object (decided 03/12)

The servers table and the cards show one row per monitored object and one per replication link, each
described by the back end in one shape, `MonitorRow`; the GUI renders it with no per-kind branch.
- **Where it is built:** each kind describes itself once, `Row(c *Cluster) MonitorRow` on the `Monitor` interface, as seen from cluster c (a child's master is a Slave in its parent's table)
  (`ServerMonitor`, `CDCLink`, `App`, from their existing fields); each link describes itself once,
  `Row()` on `Replication` (its own row, its state by `replicationLinkState`). `cluster.MonitorRows()`
  orders them, in the same order at every call: the master and the links into it, its other servers
  by name, the links out of it (a child's master, a CDC link) by name, then the apps of data products
  by name, each followed by the links into it. An application (php) is no row of this table: its
  product monitor declares `IsApplication()` (`AppProductMonitorApplication`), the app keeps its
  place among the cluster's apps. Served at
  `GET /api/clusters/{clusterName}/topology/rows` (Swagger, the read ACL rule of `topology/servers`).
- **Fields:** `id`, `name`, `kind`; `product` and `flavor` (the logo: mariadb, mysql, postgresql,
  redis/valkey, memcached, manticore; a link: the product it writes into, its target's: an index into
  a MariaDB table is MariaDB's, whatever its engine (InnoDB, ColumnStore, DuckDB, S3)); `role`
  (Master, Slave, Relay, StandAlone, as the server states name them) and `roleSuffix` (VMaster, Idx
  for an index link, Cdc for a CDC link into an app or another instance, ""); `state` (running, late,
  error, failed, suspect, maintenance); `parentId` (the row it hangs from: a link's target, a child
  master's or CDC link's source master; "" at the top); `source` (cluster and server it replicates
  from); `io`, `sql`, `delay`, `position` (its link's, or the server's first channel); `actions`
  (ids, each one existing endpoint with its ACL rule: stop-slave, start-slave, cdc-link start/stop/
  reset-stream, open-instance, status...).
- **Rendered by:** one icon map (product/flavor to logo, the Simple Icons already in the dashboard;
  none for a product without an official mark there); the badge = role, suffix, its colour from
  `state` through the existing badge colour function (ServerStatus), which also colours the └→ of a
  row with a `parentId`, in the signal slot after the logo; the menu from `actions`. The cards read
  the same rows. The row is a view: each object keeps its one state and its own JSON.
- **Coded (03/12):** `cluster/monitor_row.go` (`MonitorRow`, `Row` of `ServerMonitor`, `CDCLink`,
  `App`, `replicationRow`, `MonitorRows`), `server/api_monitor_row.go`; GUI `DBServers/index.jsx`
  (the table), `DBServerGrid` (the cards), `RowCells.jsx` (logo, signal slot, badge), `RowMenu.jsx`
  (a server's menu, an app's, else `RowActionMenu.jsx` from `actions`), the icon map in
  `components/Icons/DBFlavourIcon` (official marks: the icon sets' for MariaDB, MySQL, PostgreSQL,
  Redis, and Simple Icons' Elasticsearch, Apache Kafka and RabbitMQ marks drawn at 24 px; in `ProductMarks.jsx`:
  Valkey and Manticore from their projects (SVG), Memcached (selfh.st's icon, CC BY 4.0); every mark
  monochrome in the theme colour, at the weight of the MariaDB seal). A badge with a
  suffix and a long state (SLAVE_ERROR-Idx) is set smaller, on two lines if it must. The actions a link
  row adds, each with its endpoint, Swagger and ACL rule (T6): `POST .../servers/{server}/
  replication-link-actions/{link}/{stop|start|skip-event|reset-positions}` (db-replication: one link
  by its name through its plugin's verbs; a stop or a reset records WARN0352, a failure WARN0373),
  `POST .../replication-plugin-index-actions/reload/{index}` (cluster-replication: the index's
  position, checkpoints and work tables purged, its definition kept, its next init empties and
  refills its table, WARN0352 while it reloads), and an app's `POST .../apps/{app}/actions/reload`
  (app-config: its template's APP_RELOAD_COMMAND through the orchestrator's `ReloadAppService`,
  OpenSVC's task#reload, the step a live resize ends with; disabled in the menu without one).
  A CDC index link into an app (ClickHouse, Elasticsearch, Manticore, Memcached, Valkey) offers the
  same Stop Link, Start Link and Reload Index as one into a server (10/12: its menu had only Show
  Status and Edit Index; the link actions find its feed through the cluster, `appFeedLink`). An
  index link's row name ends with its index, `host (plugin, index)`: two indexes of one plugin read
  from one host were two identical rows. A row's details open and close on a click of its logo or
  name, and a Close button above them closes them too (the table applied its expand updater to no
  previous state: a click never closed them, and opening one closed the others).
  While an index loads or reloads, its link row shows it: the status cell is a RELOADING n% badge
  (a version built beside the live one) or LOADING n% (an init in place) instead of the role, its
  phase and what it waits for in the title (`MonitorRow.loading`, `indexLoading`); its details and
  card start with the progress the index card of the analytic child's settings shows (`details.build`,
  `details.initProgress`: the phase, "waiting for the source query, N s", rows loaded of total or
  partitions done of total, rate and time left, elapsed, the version built beside), refreshed by
  the table's polling. No new column.
- **A link stopped by its operator (03/12):** a CDC link whose stop action switched it off
  (`enabled = false`) reports `Slave_SQL_Running_State` "stopped by operator at <time>" (the TOML's
  last write) and no error; its row is a stopped replica, as a native channel stopped by hand:
  SLAVE (or SLAVE-Idx) with IO/SQL No, `signalStopped` carrying the reason, its └→ red with the
  reason as its title. SLAVE_ERROR stays for a real capture or apply error (a last error set).
- **An app's state comes from this tick's probe (03/12):** an app without a route fails only on
  its own probe's failure, confirmed by its debounce (APPERR013 for a product check, APPERR003 a
  port, APPERR009 a ping, APPERR001/002 an http check). Its other open states never fail it: a
  certificate to renew, a refused live resize or service definition, a database provision refused, a
  gateway conflict make it a warning; the config facts (template drift APPERR019, file conflict
  APPERR020) leave its state alone. Before, any of them failed the app and, recorded once (at a
  restart) and kept until their own action went through, held it Failed while its product answered.
  A busy app: a product check that fails (or a check that outlives its tick, `CheckLate`) within
  `appProductGraceChecks` (5) check intervals of the product's last answer (`monitor.lastOk`) is
  APPERR022, a warning with the probe's error, never a failed observation; past it the failure
  counts as before. A failed check carries `lastOk` over. Every open state of an app is served in
  its API view (`states`: key, type, desc) and listed in its page (States, above Monitor); the
  alert of a state change carries their texts.

## The other families, later steps

- **monitor_proxy**: today's `DatabaseProxy` family (MaxScale, ProxySQL, HAProxy, the Spider shard
  proxy...) moves behind the interface; `DatabaseProxy` becomes the proxy family's capability set
  (backends, routing, maintenance of a backend, janitor weights).
- **monitor_app**: `App` (routes over HTTP and TCP, its checks, its resize) moves behind it. The
  October rule, "a monitored thing is never an app" (two monitors of one thing), loses its reason:
  there is one family of monitored objects.
- **Non-RDBMS servers**, each a monitor plugin: Sphinx / Manticore first (SphinxQL, its client in
  `router/sphinx`; its link the CDC apply into its RT indexes, CDC_CORE.md), then ClickHouse (the
  MySQL protocol too: its replicas and its `system.replicas` as links), then MongoDB (its replica
  set members and their oplog lag), Redis (its `INFO replication`: role, master link, offset lag)
  and Elastic (its cluster health, its shard recovery). Each declares what it does; none is a
  failover candidate unless it says so.
- **Delivery**: out-of-process plugins, as the replication plugins are (a manifest, signed, the wire
  protocol), so a monitor plugin adds no Go dependency to repman; free or enterprise per plugin,
  decided later. monitor_rdbms and monitor_cdc stay in the binary (they are repman's core).

## The T2 evidence: one concern, three implementations today

| Concern | ServerMonitor | DatabaseProxy (Proxy) | App |
|---|---|---|---|
| state and previous state | `SetState`, `SetPrevState` | `GetState`, `SetState`, `GetPrevState`, `SetPrevState` | `SetState`, `SetPrevState` |
| fail count, suspect, down | `SetSuspect`, `IsDown`, `IsRunning` | `GetFailCount`, `SetFailCount`, `SetSuspect`, `IsDown`, `IsRunning` | `SetFailCount`, `SetSuspect`, `IsDown`, `IsRunning` |
| the per-tick check | `Ping`, `Refresh` | `Refresh` | `Refresh`, `app_chk*.go` (routes, intervals, ping) |
| maintenance | `SetMaintenance` | `SetMaintenance`, `SetMaintenanceHaproxy` | `SetMaintenance` |
| credentials | `SetCredential` | `SetCredential` | `SetCredential` |
| certificates | `CertificatesReload` | `CertificatesReload` | `CertificatesReload` |
| stats | the metrics of the refresh | `FetchStats` | `FetchStats` |
| placement and service | `GetWorkingAgent`, `GetEnv` | `GetAgent`, `GetWorkingAgent`, `GetServiceName`, `GetEnv` | `SetServiceName`, `GetEnv` |
| provisioning template | `prov_opensvc_db*.go` | `prov_opensvc_prx*.go` | `prov_opensvc_app.go` |
| flags | `AddFlags` (cluster) | `AddFlags` | `AddFlags` |

Each family keeps its own copy of the same state, failure and maintenance bookkeeping, its own
provisioning section builder and its own check loop: one implementation per concern is the
interface's base, the family's own work its plugin.

## One scheduler: the cluster tick (as built)

*DEPLOY_VS_MONITOR_MODEL.md section 4.7 and step 7a, as built in `cluster/monitor_subscription.go`.*

There used to be two monitoring loops: the cluster tick pinged the servers under `cluster.Lock()`
and refreshed the proxies one after the other, and an app batch (`maybeRefreshAppsAsync`) ran
next to it, single-flight, waited for at most `timeout` + 1 s. Now there is one: **every member
subscribes to its cluster's monitor, and the tick is the only scheduler.**

**The subscription.**

```go
type Checker interface { GetId() string; Check(wg *sync.WaitGroup) } // the part of Monitor the tick runs

type MonitorSubscription struct {
	Member   string        // server/<id>, proxy/<id>, app/<id>
	Monitor  Checker       // the object monitor; a proxy through its proxyChecker
	Interval time.Duration // 0 = every tick (servers, proxies); an app: its shortest check interval
	Deadline time.Duration // 0 = monitorSubscriptionDeadline(timeout) = db-servers-connect-timeout + 1 s
	Source   string        // an rdbms-mode app: server/<id>, whose result it takes; no ping of its own
}
func (cluster *Cluster) Subscribe(s MonitorSubscription) error
func (cluster *Cluster) Unsubscribe(member string)
func (cluster *Cluster) MarkDue(member string) bool // checked at the next tick whatever its interval, once
func ServerMember(*ServerMonitor) string; func ProxyMember(DatabaseProxy) string; func AppMember(*App) string
```

`MarkDue` is for an action waiting on the state of what it just stopped or started: one tick,
not the app's 60 s interval. Idempotent, the mark used by the next check that starts (never a
second check in flight); an rdbms-mode app follows its server, so the server is the one marked.

The registry has its own mutex, never the cluster's. `syncMonitorSubscriptions` (first thing in
`TopologyDiscover`) keeps it in step with `cluster.Servers`, `cluster.Proxies` and `cluster.Apps`.
Those lists are the truth (F5): a member created or loaded is subscribed at the next tick, a
member dropped is unsubscribed and its app findings leave the aggregate, and an app's interval and
rdbms source are refreshed.

**The tick.**

| Phase | Where | What | Waited? |
|---|---|---|---|
| servers | `TopologyDiscover` → `pingServers` | the ignored servers, then the others, one goroutine each, **without the cluster lock**; the lock is taken after, for the topology | each at most its deadline |
| proxies | phase 2, `refreshProxies` | one goroutine per proxy (they were sequential), `proxyChecker.Check` = `Refresh` + `applyProxyRefresh` + `FetchStats` | each at most its deadline |
| apps | phase 2, `startAppChecks` | the due apps, one goroutine each; each publishes its findings when it ends (`publishAppCheck`) | **no** |
| failover | end of the tick, `CheckFailed` | unchanged, never behind an app | |

**Due rule** (`subscriptionDue`):
- a member is due when it has never run, when its interval is 0, when a failure is pending
  (`CheckPending`: an app with a failed check, a fail count, or a debounce below its threshold; it
  is then checked at every tick, as before), or when its interval has elapsed (`appCheckSlack`);
- a `Source` member is due once its source has ended a check since its own last run.

Inside an app, `runCheck` still keeps each check on its own interval.

**Deadline** (F2, T18):
- A check runs in its own goroutine. A watcher closes `settled` at its end or at its deadline,
  whichever comes first, and the phase waits on `settled` only.
- A member still running is skipped at the next tick (single-flight, counted). A caller that finds
  it within its deadline (a provisioning's `TopologyDiscover` next to the tick's) waits for it like
  one of its own.
- Past its deadline, the member's `CheckLate` is called once per tick for as long as the check runs:
  - **an app**: a failed check (`applyFailedObservation`, Suspect then Failed at MaxFail, the
    transition alerted from `commitStateTransitionAlert`, the one place);
  - **a proxy**: a failed refresh (`applyProxyRefresh`, the same path as a failed `Refresh`);
  - **a database server**: **no failure counted.** Only a failed connect counts. The connect is
    bounded by `db-servers-connect-timeout` (`connectBounded`, and the `agent` check type's HTTP
    client), so it counts itself. A slow collection on a busy master would otherwise end in a false
    failover. WARN0377 (HA view, the server) says the check is still `connecting` or `collecting`
    (`ServerMonitor.monitorPhase`), set at every tick while it runs.
- The observation of a member is applied under its own mutex (`App.stateApplyMu`,
  `proxyChecker.applyMu`), so a late check and `CheckLate` never interleave. `CheckLate` runs on
  the tick and only *tries* that mutex: a check holding it (an app's orchestrator call, a
  proxy's change-state script) is applying its own observation, and the tick never waits on it.
- **The race left on purpose (F8):** a server's collection past its deadline goes on while the
  topology reads that server. Before, the same case froze the whole monitor, and this only happens
  when the collection outlives the deadline. Moving the collection into locals, published under the
  server's lock, is the follow-up that removes it.

**What was removed:** `maybeRefreshAppsAsync`, `appRefreshInProgress`, the `appsDone` wait and
`appRefreshTickWait` (now `monitorSubscriptionDeadline`), and the sequential loop of
`refreshProxies`.

**What stays:**
- `publishedAppErrStates` is read by `EmitAppErrors` as before, now rebuilt from each app's last
  check.
- `AppRefreshLast*`: the oldest check in flight, the last end, the longest duration, the app count.
  `AppRefreshSkippedCount` is the number of apps still checking at this tick.
- APPERR007 fires on a stuck check only. "Stale" has no meaning once apps run on their interval.

**Tests:** `cluster/monitor_subscription_test.go`:
- a hung server bounded by its deadline and not waited for again;
- a hung app that never delays the servers or the failover detection;
- unsubscribe stops the calls;
- the interval;
- an rdbms app reads its server's result;
- no goroutine leak over 200 ticks;
- a late proxy counts its failures.

The app-side tests are in `cluster/cluster_app_refresh_test.go`.

## The path, every step building and passing its tests

1. **The interface, monitor_rdbms behind it** (one monitor plugin for MariaDB, MySQL and PostgreSQL,
   the code moved, not wrapped), in commits that each build and pass the tests:
   1. `Monitor` and the capability interfaces; `var _ Monitor = (*ServerMonitor)(nil)` and the
      capability assertions; `Kind()` returns `monitor_rdbms`; the few missing methods added as thin
      accessors (behaviour-free). **Not** the move of ServerMonitor's fields onto an embedded
      `MonitorBase`: some 370 composite literals in 146 files name those fields, and Go refuses
      promoted fields in a literal, so every 3.1 backport touching them would become a manual port.
      **The duplication this leaves, with its end date**: until the 3.1 backports stop,
      `ServerMonitor` keeps its own state, fail-count, suspect and placement fields and methods
      beside `MonitorBase` (CDCLink's, step 2) and `Proxy`'s; when they stop, its fields move onto
      `MonitorBase` and its files are renamed, in one step.
   2. (merged into 1.)
   3. The callers that need the contract only (the servers table, the states, the stats) take a
      `Monitor`; the election, failover, rejoin and backups ask `Failover`, `Replicator`, `Backup`
      first.
   4. The files stay where they are (`srv*.go`): `Kind()` and the package documentation name
      monitor_rdbms. Their rename to `monitor_rdbms_*.go` comes **later, once the 3.1 backports
      stop**: the paying clients' fixes are backported from release/4.0.1 to 3.1.x, and a rename of
      every server file would make each backport a manual port.

   **The gate of step 1** (failover is client-critical, T13): every commit keeps the behaviour
   identical, its unit tests green, and step 1 ends with these regtest scenarios on MariaDB and on
   MySQL, run on the dev instances, before step 2 starts:
   - failover: the master killed, a replica elected and promoted, the old master rejoined;
   - switchover: a planned switchover and its return;
   - rejoin: a stopped replica restarted and rejoined, and the old master's flashback or dump
     rejoin after a failover;
   - reseed: a replica reseeded from a logical backup and from a physical one.

   The regtests run for it (`/api/clusters/{cluster}/tests/actions/run/{test}`), on a 3-node
   MariaDB cluster and a 3-node MySQL 8 cluster of a dev instance:
   `testSwitchover2TimesReplicationOkNoSemiSyncNoRplCheck`, `testFailoverNoRplChecksNoSemiSync`,
   `testFailoverAssyncAutoRejoinFlashback` (MariaDB) or `testFailoverAssyncAutoRejoinDump` (MySQL),
   `testResticReseedDump`, and `testResticReseedMariabackup` (MariaDB) or
   `testResticReseedXtrabackup` (MySQL).

   Each reseed step of the gate reads the current master from the topology first and reseeds a
   replica (a reseed of the master is a legitimate operator action, WARN0075 its signal, but not
   what the gate tests). Findings of the first run (30/11), for later: the restic reseed regtests
   fail on their setup (the
   repository already exists from an earlier run; on MySQL 8 the dump client of the image is
   MariaDB's, which cannot dump MySQL 8: set `backup-mysqldump-path` to a MySQL client). Fixed at
   once: mydumper 0.17's empty `executed_gtid_set = ""` was read as a lone quote
   (`SET GLOBAL gtid_slave_pos='"'`, error 1941): one parser now, an empty set kept empty.
   The MySQL 8 physical (xtrabackup) reseed of the gate stopped on disk space, not on a stall: the
   job's receiver caps the stream at its volume's budget (1.2 GiB datadir: free space minus a 10%
   floor minus a 512 MiB reserve, about 210 MiB) and the uncompressed stream was 337 MB; repman's
   sender got "connection reset by peer" at 220 MB, xbstream failed on the truncated stream, and the
   receiver's own "Backup transfer stopped: less than 10% free" message never reached repman (the
   job ended on xbstream's error), so the replica was left stopped with WARN0352 only. Same receiver
   on MariaDB: to fix later, the budget message must survive the unpack tool's failure. Not a step-1
   regression; the replica's datadir was untouched (replication started again through repman).
2. **monitor_cdc replaces ExternalServer**:
   1. `MonitorBase` created (`cluster/monitor_base.go`), and `CDCLink`, embedding it, implementing
      `Monitor` + `Replicator`: its check every tick
      from the stream (the publish status, the subscriber objects, the reader's position, lag,
      continuity, liveness), its states, its actions (start, stop, reset the stream); the code of
      `cluster_external_replica.go` and the stream status moves into it.
   2. The cluster keeps its links as monitored objects; the servers API lists them with their kind;
      the GUI reads the kind; `ExternalServer`, `externalServerOf` and the disguised rows are
      removed in the same commit.
   3. The remote repman read (a per-link session over the peer client, the logged-in user's
      identity), with its fallback to the bucket and its "remote repman unreachable" state.
   **Done (30/11):** `MonitorBase` (`cluster/monitor_base.go`) and `CDCLink` (`cluster/monitor_cdc.go`,
   `Kind()` monitor_cdc) for the links to destinations of other instances (S3 subscribers) and a
   publish no one reads yet, with their CDC info section (`CDCInfo`: index, stream path, storage,
   runs as / started by, checkpoints published and applied, lag, last checkpoint, checkpoint size and
   bytes published, the stream's checkpoints and bytes in the bucket against its cap counted by
   repman with its keys, destination schema and engine, a pending reset). A local child's link is
   shown by the child's **real master** (monitor_rdbms, decided 30/11: its own state, Master of its
   cluster; the link's IO and SQL threads in its replication row; a stopped link said by
   `parentLinkStopped`, its cluster's WARN0368, so the "))" signal blinks red in the parent's table).
   `ExternalServer` and the disguised rows are removed; the cluster's JSON lists `childServers` and
   `cdcLinks`. The GUI shows the CDC info section in the card and in the table's expanded row (the
   same table component).
   **Link rows (03/12):** a child's master shows, right under it, one replica row per replication
   running into it from a parent (a native channel: SLAVE; a CDC index link: SLAVE-Idx), and the
   parent's table shows its children's masters under its master as SLAVE rows: built by the back end
   as rows of the servers table, see "The row of a monitored object". Each replication's JSON
   carries its state (`replicationLinkState`): Slave, SlaveLate, SlaveErr; SlaveIdx, SlaveIdxLate,
   SlaveIdxErr for an index link (named as Relay, RelayLate, RelayErr). The external replica of an
   index link (`cdc:index-<index>`) is named by its index (it read `all`).
   **Done (30/11), 2.3:** the remote read (`cluster/monitor_cdc_remote.go`). For each subscriber link,
   repman reads the destination's replication-manager at its public API address (`APIPublicURL` of the
   subscriber object): the remote cluster's servers and states (`topology/servers`), its open states
   (`topology/alerts`, at most 20 of each), and the link's reader (`replication-plugin-stream`, its feed
   for the link's stream), shown as `remote` on the link and in the CDC info section; the applied
   checkpoint and the lag then come from the reader, not from the bucket.
   - Identity: the background read signs in with the Cloud18 token of audience
     `replication-manager-api` that repman obtains from the credential it keeps for the account the
     instance is registered with (`Cloud18InstanceLoginToken`, the same token the peer logins use). An
     action (start, stop or reset-stream of the remote reader:
     `POST /api/clusters/{cluster}/cdc-links/{linkId}/actions/{action}`, MCP `cluster-cdc-link-action`,
     the link's menu in the GUI) is sent as the logged-in user's own Cloud18 identity (the session's
     token, `cloud18TokenFor`), refused without one. Never a typed password, never a token copied by
     hand, never the CRM. The remote side's ACL decides what either sees or does; the local ACL
     (`/cdc-links/`, cluster-replication) only gates sending it.
   - Bounded (F2): every call has a deadline (10 s read, 15 s action, the peer client's bounded
     transport); the read runs in the background at most every 30 s per remote, never on the
     monitor's goroutine (the tick takes the last read); the cache holds at most 64 remotes (past
     that, a link says it is not read) and the remote answer is capped (32 servers, 20 errors, 20
     warnings).
   - Unreachable: WARN0371 (cluster, TOPO) names the link, the remote and the reason; the link stays
     shown from the bucket (the subscriber object, its last-seen time).
   `CDCLink` declares `Replicator`: its one replication decoded from its row as a detached object
   (its verbs answer an error; acting on it goes to its remote replication-manager).
3. **Proxies move behind it**: `Proxy` becomes the proxy family's use of `MonitorBase`,
   `DatabaseProxy` its capability set (`Backends`), one proxy type at a time.
4. **Apps move behind it** (`Routes`), then the non-RDBMS monitor plugins (Sphinx first).

Nothing is big-bang: each step leaves the tree building, the unit tests and the regtests green.

### Apps behind the Monitor interface: product monitor plugins for Redis (Valkey) and Memcached

A cache provisioned as an app (the `valkey` and `memcached` templates) keeps its provisioning on the
app path, and becomes **one monitored object** through the `Monitor` interface: the app answers
`Monitor` (kind `monitor_app`), and a **product monitor plugin** chosen by the app's configuration
does its check. There is no second monitor next to the app: the product check **replaces** the
app's no-route probe, so the app keeps a single state.

#### 1. The App answers Monitor (kind monitor_app)

**Coded (02/12, `cluster/monitor_app.go`, `monitor_app_redis.go`, `monitor_app_memcached.go`).**

- `var _ Monitor = (*App)(nil)`, `Kind()` = `monitor_app`, the missing methods added as thin
  accessors over the App's own fields (`GetVersion`, `Role`, `StatusValues`, `VariableValues`,
  `Check` = `Refresh`). Same approach as step 1 of monitor_rdbms: no move of App's fields onto
  `MonitorBase` while the 3.1 backports run. `ProvisionSections` answers nil: an app's service is
  rendered from its template (`OpenSVCProvisionAppV3`), not from a section map yet.
- **A product-monitored app is a MASTER in its own right** (decided 02/12, Stéphane). `Role()` is
  `primary` for every app a product monitor plugin checks, Valkey/Redis and Memcached alike;
  `StatusValues()` are the plugin's values. Several Memcached masters in one cluster are normal.
- **Its Replicator capability = the replication-plugin links that target it.** `*App` has the
  methods of `Replicator`; `App.CanReplicate()` is true when the product plugin of a data product checks the app (never
  for an application's monitor, `IsApplication()`: php), and
  callers ask `ReplicatorOf(m)` (the type assertion, then `CanReplicate` when the kind has it).
  `ReplicationLinks()` holds the CDC / replication-plugin links from a parent cluster into the
  app, shown as its replication rows like a database master's links from its parent: the feeds whose
  target (or member, a cluster of memcache) is the app's endpoint (`cdcFeedsOfApp`: the Manticore,
  Valkey and Memcached destinations, CDC_CORE.md).
  A product's own replication (a Redis `role:slave`, `master_link_status`, its offsets) is
  product information in the Monitor panel (and APPERR015 when such a link is down), never a
  replication row: an app never replicates another app. No `Failover`: an app is never elected.
- **Shown with the servers.** Each tick `refreshMonitoredApps` lists the product-monitored apps as
  `cluster.MonitoredApps` (`AppMonitorRow`: the app's id, its state in the servers' words,
  Master, or Failed / Suspect / Maintenance as the app's own, its replication rows, its product
  version, its Monitor status, shown ignored). The servers table and the cards show them as rows
  of the same table (no new column; the expanded row shows the Monitor panel; the name links to
  the app page; no server menu). The app keeps its one state: the row is a view of it.
  `cluster.Topology` is not derived from apps (it drives the database failover).

#### Version, status and tags of an app, as a database's (coded 10/12)

- **Version.** `GetVersion()` of an app is its product's, read from the live service by its
  monitor at each check (ClickHouse `version()`, Elasticsearch `GET /`, Manticore its status,
  Memcached `stats`, Valkey `INFO server`, RustFS `/health/ready`). The inventory reads every row
  through the interface (`inventoryMonitorFields`): ENGINE and VERSION of an app are its product's,
  as a server's are its flavor and version; the version shown is the product's own first word
  (`DisplayVersion`: ClickHouse 26.8.57.3, the parsed version keeping three numbers for comparisons).
- **Release support** (`monitor_support.go`, `utils/releases/support.go`): the same release table
  (`lts-versions.json`: `lts`, `lines`, now `endOfSupport` per line or major and `sources`, the
  vendor page each product's data was read from) and image list (`repos.json`, the back office's
  Docker Hub harvest, which now takes `clickhouse/clickhouse-server`, `elasticsearch`,
  `valkey/valkey`, `memcached`, `manticoresearch/manticore`, `rustfs/rustfs`: `ProductRepos`) as the
  databases' LTS score and rolling upgrades. `Catalog.SupportOf(flavor, version)` gives the line, LTS
  or not, the end of support, the newest release of the line and the next LTS release; a four-number
  tag (ClickHouse) is a release, its fourth number the build. The inventory has it per row
  (`support`), an app's product status too (its Monitor panel), and `applyAppsLTSScore` adds every
  app whose vendor publishes LTS lines to the cluster's `HasLastLTS` (AND with the servers). The
  image catalog is read at most every 10 minutes (`supportCatalog`). Data (2026-12-10): ClickHouse
  LTS 26.3 and 26.8; Valkey long-term 7.2, 8.1, 9.2 with their security end dates; Elasticsearch no
  LTS line, end of support 7.17 and 8.x; Memcached, Manticore, RustFS no policy.
- **Flap guard (T5).** A finding becomes a state after `app-error-debounce-threshold` consecutive
  product checks (each check counted once by its time: the findings are re-applied at every refresh,
  a check runs at its own interval), and closes at the first check without it.
- **A route that cannot be published** (`APPERR025`, config): a route named in the instance's Cloud18
  DNS zone while no gateway domain is set never gets its record (`BashScriptProvDNS` refuses): its
  external check is not run, the state says why, the local check stands for the route.
- **Status: key/values, one word derived.** `StatusValues()` is the product's status as key/values
  (Valkey INFO fields, Memcached stats, Elasticsearch health and indices, ClickHouse metrics and
  parts, Manticore status, RustFS health), a fixed list of keys per product, per-table keys capped
  (F4). The app page shows it in the generic grid of the database Status tab (search, sort), no
  screen per product. `StatusSummary()` is one word and a level derived from chosen keys: the
  plugin's own word when its product has one (Elasticsearch GREEN/YELLOW/RED, Valkey LOADING,
  ClickHouse READONLY when a replicated table is read only, RustFS READY/DEGRADED/NOT READY), else
  OK/WARNING/ERROR from its findings; a failed check is DOWN. The level is the gravest finding's.
  A bad status is a finding, so a state of the app (APPERR0xx, debounced, its domain by
  `appProductStateDomain`, HA ones making the app warn): it alerts as a database state does. The
  word and its level are internal (not in the JSON of the row, the inventory or the app's status):
  the GUI speaks one vocabulary for every monitor (decided 10/12, "we are here to unify"): the row
  shows the role (MASTER) and state like a database's, the inventory the app state (APPRUNNING,
  APPWARNING, FAILED), the WARN/ERR states their message, where the product's own term may appear;
  the product's word stays only in the raw key/values (`status`).
- **Tags.** The inventory TAGS of every row are the tags its configurator type selected
  (`Conf.TypeTags(m.ConfiguratorType())`): prov-db-tags for a MariaDB server, prov-postgres-tags for
  a PostgreSQL one, prov-valkey-tags for a Valkey app, none for a type without tags. (A PostgreSQL
  server listed the MariaDB tags before: every server read prov-db-tags.)
- **An engine app is listed once.** An app that runs a database server of the cluster
  (`engineServerOfApp`: a PostgreSQL or MariaDB server provisioned as an app) is its database row in
  the inventory, never a second "app" row.
- **RustFS** (`monitor_app_rustfs.go`, app-monitor-mode `rustfs`): its unauthenticated
  `/health/ready` on the app's port: version, ready, read and write quorum, missing and unavailable
  drives, degraded reasons. Not ready or a quorum lost: APPERR021 ERROR; a drive missing: WARNING.
  No moduleset (configurator type none).

#### Graphs of a monitor (coded 10/12)

The cluster's Monitoring > Graphs page draws any monitored object from what its monitor
**declares**, with no page code per product (T2, T7) (`monitor_graphs.go`):

- `MonitorGraph{Key, Label, Chart, Unit, Counter, Aggregate}`: one value drawn. `Key` is a key of
  `StatusValues()` and the last segment of its carbon series; the values with the same `Chart` are
  drawn together (one unit, all counters or all levels: a test holds every plugin to it). `Unit` is
  `bytes`, `percent`, `seconds`, `bool` (true/false sent as 1/0) or a plain word. `Counter`: a total
  that only grows (queries served, keys evicted), drawn as its rate per second; else a level
  (memory, documents, a lag). `Aggregate` (sum or max): how several series of ONE object fold (a
  proxy reports per backend).
- `AppProductMonitor.Graphs()`: every product monitor declares its list (ClickHouse memory, running
  queries and merges, parts, rows, size, replication queue; Elasticsearch documents, store, shards,
  indices, nodes; Manticore queries/s, connections/s, documents, index size on disk and in memory;
  Memcached and Valkey memory, commands/s, hits and misses/s, hit ratio, items or keys, evictions,
  clients, replica lag; RustFS ready and quorums, drives missing or unavailable; Kafka, RabbitMQ and
  PHP likewise). At most `maxMonitorGraphs` (24) per monitor.
- `MonitorGraphs{Path, Metrics, Rates}`: what the page reads for one object. An app's is in its API
  view (`AppAPIView.Graphs`, from `App.GraphsOf()`, absent without a product monitor); a proxy's is
  set by the proxies handler (`Proxy.GraphsOf()`, the four `proxyGraphs`: bytes to and from the
  backends, backend connections summed, worst backend latency).
- **Series.** An app's values go to carbon as `app.<cluster>.<app>.<key>` (the cluster raw, the app
  through `GraphiteComputeToken`, as `apu.<cluster>.<app>`; before 10/12 they were
  `app.<app>.<key>` with one fixed key list for every product, no cluster segment). Only the
  declared keys are sent, never a per-table or per-index key: a fixed series count per app (F4), on
  the cluster's bounded metrics queue (T18), carbon only, never the config git (T17). An app is
  checked once a minute on carbon's 10 s grid, and carbon's `perSecond` needs two consecutive points:
  so repman sends a counter as its **rate** between two checks (`Rates: true`; nothing the first
  time, after a failed check or a restart). A proxy is sampled at every tick and keeps its raw totals
  (`proxy.<type><id>.<rw|ro>-<backend>.<key>`, `Rates: false`): the page takes their `perSecond`.
  (Its `bytes_received` series carried the bytes sent until 10/12.)
- **The page** (`Pages/Graphs`, `components/MonitorGraphs`): a *Monitor type* selector lists the
  types present: Databases (the page as before), Proxies when the cluster has proxies, and one entry
  per app product whose apps declare graphs; a *Show* selector, All or one member. A counter is
  summed over the members drawn; a level is one line per member, never summed nor maxed into one.
  Levels are drawn through `keepLastValue(..., 30)` (a sample stands until the next check, 5
  minutes at most). One database server alone scopes `mysql.<host>` and `dbu.<cluster>.<host>` to
  it and hides the cluster's own units (Compute, backups, archive, gateway), which belong to no
  server.
- **Aggregation of the database graphs (audited 10/12).** A count or a rate is summed over the
  servers, a level is the maximum (or per server). Fixed: the replication delay was
  `sumSeries` (two replicas 10 s behind read 20 s), now `maxSeries`; PostgreSQL live and dead tuples
  were summed (a standby holds the same rows), now the maximum; the InnoDB mutex and latch waits are
  cumulative counters drawn raw (a mutex one as the max of the totals), now the sum of their rates
  per second; the redo log file size, a setting, is the maximum instead of the average.

#### Future work: a Redis cluster, a cluster of memcache, and their CDC destinations

Design items, not coded.

- **Redis with replicas is a Redis cluster**: a repman cluster of Redis/Valkey servers with its own
  monitor plugin and topology (master, replicas, their links from `INFO replication`, a failover
  designed then, if ever), never an app replicating another app.
- **A cluster of memcache**: a repman cluster made of Memcached masters, each its own MASTER row,
  with its own monitor. Memcached has no replication: several masters are the cluster.
- **The CDC destination of these clusters**: one replication-plugin link from a parent cluster
  targets the Redis cluster or the cluster of memcache (Redis and Memcached are CDC destinations,
  like the DuckDB and Manticore ones). For a cluster of memcache the link spreads the keys across
  the masters by **consistent hashing, a parameter of the link**: the hash function, the ring and
  its virtual nodes, the members (the cluster's memcache masters). Each master shows, as its
  replication rows, the link rows of the keys it receives (copy = the link reads the parent,
  apply = the writes into this master). A Redis cluster takes the same link, its own sharding
  (Redis Cluster slots, or the same consistent hashing over standalone masters) a parameter too.

#### 2. How a product plugin attaches to an app

- **The key**: the existing `app-monitor-mode` (how an app without a route is probed: `port`,
  `ping`, `http`, `https`, `https-cert`) takes two more values, `redis` and `memcached` (T2, T19:
  one key for one concept, no new "product" key). The templates set it:
  `app-monitor-mode = "redis"` in `valkey`, `"memcached"` in `memcached`.
- **Moved (23/12, #2702)**: the product monitors live in `plugins/monitors/<product>`, behind the
  interface derived from the database monitor's (`plugins/monitors`: `Refresh` reads, `Checks`
  returns the findings, the cluster opens the states; `doc/implementation/plugins/monitors/RDBMS_SEAM.md`
  section 7). `Check` below is the contract before the move; `AppProductMonitor` is now the cluster's
  name for `monitors.Monitor`, the registry `monitors.Register`, linked through
  `plugins/monitors/builtin`.
- **The registry**: `cluster/monitor_app.go` holds `AppProductMonitor` (in-process, as monitor_cdc
  and monitor_sphinx; out-of-process with the other non-RDBMS plugins once the monitor wire exists)
  and a map product name -> plugin:
  ```go
  type AppProductMonitor interface {
      Product() string                                     // "redis", "memcached"
      Check(ctx context.Context, t AppProductTarget) (*AppProductStatus, error)
  }
  type AppProductTarget struct{ Host, Port, Password string; Timeout time.Duration }
  type AppProductStatus struct {
      Version  string; Role string
      Values   map[string]string   // a fixed list of keys per product (bounded)
      Links    []AppProductLink    // Redis replicas / master link
      Findings []AppProductFinding // key, severity, domain, text (become states)
  }
  ```
- **Where it runs**: in `probeNoRoute` (`app_chk_ping.go`), the branch of the mode; so it runs on
  the check interval of the app (#2362), in the app's own goroutine of the apps batch, with the
  cluster timeout as deadline (F2: a hanging cache costs its timeout, never the monitor's tick).
  A failed connection or AUTH is the app's failure exactly as a failed port probe is today: the
  same debounce, the same Suspect / Failed / AppRunning states.
- **The credential**: read at check time from the app's secret values (`appSecretValues`: the
  `VALKEY_PASSWORD` / `requirepass` key, or the app's random password when the template uses it),
  never stored on the status, never logged (F10): an AUTH error is reported as "authentication
  refused", without the value.

#### 3. monitor_redis (Valkey and Redis)

A minimal RESP client (`AUTH`, `PING`, `INFO`), no new dependency, every read under a deadline.
- version (`redis_version` / `valkey_version`), mode, uptime;
- memory: `used_memory` against `maxmemory`, `maxmemory_policy`, `evicted_keys`, `expired_keys`;
- hit ratio from `keyspace_hits` / `keyspace_misses`, `connected_clients`, `blocked_clients`,
  `rejected_connections`, `instantaneous_ops_per_sec`;
- persistence: `rdb_last_save_time`, `rdb_last_bgsave_status`, `aof_enabled`,
  `aof_last_write_status`, `aof_last_bgrewrite_status`;
- role and replication: `role`; on a replica `master_host`, `master_port`, `master_link_status`,
  the offset lag (`master_repl_offset` minus `slave_repl_offset`); on a master each
  `slaveN` line. Shown as replication links (IO = the link, SQL = applied offset).

#### 4. monitor_memcached

The text protocol `version` and `stats`: `curr_items`, `bytes` against `limit_maxbytes`,
`evictions`, the hit ratio from `get_hits` / `get_misses`, `curr_connections` against `max_connections`,
`rejected_connections` / `listen_disabled_num`, uptime. Its own small client (gomemcache in go.mod
does not expose `stats`).

#### 4b. monitor_elasticsearch, monitor_kafka and monitor_rabbitmq (coded 04/12)

Three more product plugins, one file each, nothing added to the mechanism (`cluster/monitor_app_elasticsearch.go`,
`cluster/monitor_app_kafka.go`, `cluster/monitor_app_rabbitmq.go`), for the `elasticsearch`, `kafka` and `rabbitmq` app templates (CDC destinations,
CDC_CORE.md):
- **elasticsearch**: HTTP on the app's port, basic authentication as `elastic` with the app's
  `ELASTIC_PASSWORD` secret (added to `appProductPasswordKeys`, never logged): `GET /` (version, cluster
  name), `_cluster/health` (the colour, nodes, active and unassigned shards), `_cat/indices` (per index
  its documents, store bytes and health). Values: the totals over the visible indices (a hidden one,
  starting with `.`, left out) and the 16 largest by documents (F4); each answer read up to 4 MiB.
  The health colour is a state of the app, `APPERR021` (HA view): yellow a WARNING (replica shards
  unassigned), red an ERROR (a primary unassigned).
- **kafka**: the Kafka protocol with franz-go (pure Go, the client of the Kafka CDC destination, T2):
  `Metadata` (brokers, controller, cluster id, every topic, each partition's leader and ISR),
  `ListOffsets` latest of the user topics (the first 32 by name, F4) summed per topic, `ApiVersions`
  for the release. A partition without a leader is `APPERR021` ERROR, one with fewer in-sync replicas
  than replicas a WARNING. PLAINTEXT, as the template's listener on the cluster network.
- **rabbitmq** (`cluster/monitor_app_rabbitmq.go`): the management HTTP API on the app's port (15672), as
  `RABBITMQ_DEFAULT_USER` (`appProductUser`, the app's variable, new field `AppProductTarget.User`) with
  `RABBITMQ_DEFAULT_PASS`: `/api/overview` (version, connections, channels, exchanges, queues, consumers,
  messages ready and unacknowledged, publish and deliver rates), `/api/nodes` (running, memory and disk
  alarms, memory, file descriptors), `/api/queues` (sorted and paged by the server, the 32 largest kept).
  A node not running, or a memory or disk alarm (publishers blocked), is `APPERR021` ERROR.
- **An app with routes** (rabbitmq: its management UI is a route) gets its product check too
  (`app_chk.go`): the routes give the app's state, the plugin its values and findings, on the app's
  interval; a failed product check is `APPERR013` WARN (debounced like the routes), never Failed.
  Before, a product plugin ran only for an app without a route.
- All three under the check's context deadline (F2); their graphed values are the keys each declares
  (`Graphs()`, see "Graphs of a monitor").

#### 4c. monitor_clickhouse and monitor_php (coded 08/12)

Two more product plugins (`cluster/monitor_app_clickhouse.go`, `cluster/monitor_app_php.go`), so the
ClickHouse and PHP apps get their configurator type from a monitor (CONFIGURATOR_TYPES.md: each
monitor declares `ConfiguratorType()`, here `clickhouse` and `php`):
- **clickhouse**: the HTTP interface on the app's port (8123), basic authentication as
  `CLICKHOUSE_USER` (default `default`) with `CLICKHOUSE_PASSWORD`: `GET /ping`, then read-only GET
  queries (TabSeparatedWithNames, each answer read up to 1 MiB): version, uptime, the tracked memory
  (`MemoryTracking`) against `max_server_memory_usage` (`system.server_settings`, its own query: an
  older server answers the rest), merges and queries running, the active parts, rows, bytes and
  tables of the user databases, the partition with the most active parts. Findings: memory at 90% of
  the limit `APPERR016` WARN (workload); a partition at `parts_to_delay_insert` (1000) `APPERR021`
  WARN, at `parts_to_throw_insert` (3000) ERROR (inserts refused: the merges do not keep up).
- **php**: `GET /` on the app's port (an answer below 500 is up; 502/504 is nginx without its
  PHP-FPM: the app's failure), then the pool status `GET /fpm-status?json` on port 9180, the server
  the php configurator writes (APP_CONFIGURATOR.md): processes active, idle, total and the most
  active, connections accepted and their rate, listen queue, `max children reached`, slow requests.
  The pool at `pm.max_children` since the last check, or requests in its listen queue, is
  `APPERR018` WARN (workload). A status not served is `APPERR024` WARN in the config domain (an app
  whose files predate the status server), never a failure.

#### 5. States (T3), alerts (T5), bounds (F4/T18)

Every state is **server level** (`ServerUrl` = the app host), new keys in `config.ClusterError`:

| State | Severity | Domain |
|---|---|---|
| connection / AUTH refused (the existing app failure) | WARN then Failed by debounce, as today | HA (the app's state) |
| persistence failing (bgsave or AOF write `err`) | ERROR: the dataset is not saved | HA |
| replica link down (`master_link_status:down`) | WARN | HA |
| memory at 90% of maxmemory with evictions rising / memcached evicting | WARN | workload |
| no maxmemory set (a cache that can grow to the node's memory) | WARN | config |
| connections rejected | WARN | workload |
| the product's health (Elasticsearch yellow / red, a Kafka partition under-replicated / offline, a RabbitMQ node down or alarm), APPERR021 | WARN / ERROR | HA |

Alerts come from the state machines' transitions (T5), debounced as the app's checks are. Stats are
a fixed key list per product, replaced each check, never appended (F4); the graphs get the same
fixed gauges through the existing bounded metrics queue (T18), nothing new to bound (the declared
keys, see "Graphs of a monitor").

#### 6. GUI, API (T6)

No new endpoint: the app JSON gains a `monitor` object (kind, product, version, role, values, links,
last check), read by the app page. The app page's Overview shows a **Monitor** panel (version, role,
memory bar used/max, hit ratio, ops/s, clients, persistence, replication links). If an action is
added later (e.g. a Redis `BGSAVE`), it ships with Swagger and its ACL rule.

#### 7. Off switch (T14)

Per app: `app-monitor-mode = port` brings back the plain TCP probe. Per cluster:
`monitor-app-product` (default true) turns every product plugin off, the apps then probed by port.

#### How it is coded

- `AppProductMonitor{Product(); Check(ctx, AppProductTarget)}` and its registry
  (`registerAppProductMonitor` in each plugin file's `init`, `appProductMonitorByName`,
  `AppProductMonitorNames`). A new product (Manticore: `monitor_app_manticore.go`,
  `app-monitor-mode = "manticore"`) adds one file and nothing else.
- `AppProductTarget{Host, Port, Password, Timeout, Prev}`: `Prev` is the app's previous status, for
  the counters read as deltas (evictions, rejected connections, ops/s of memcached).
- `AppProductStatus{Kind, Product, Flavor, Version, Role, Values, Counters, Links, Findings, Error,
  CheckedAt}` on `App.MonitorStatus` (JSON `monitor`, also in `AppAPIView`), replaced whole at each
  check, never mutated once published.
- `probeNoRoute` (app_chk_ping.go) runs the plugin when `appProductMonitorFor` finds one; the
  check's signature carries `product=true|false` so turning the cluster switch re-runs it at once.
  `GetMonitoringStatus` (app_chk.go) turns the findings into the app's states
  (`recordProductFindings`): an HA finding makes a running app `AppWarning`, never `Failed`.
- `EmitAppErrors` (cluster_app.go) sends each app state to its domain's state machine
  (`appProductStateDomain`): APPERR016/018 to the workload machine, APPERR017 to the config machine,
  every other app state to the HA view, as before.
- The password: `appProductPassword` reads `VALKEY_PASSWORD`, `REDIS_PASSWORD`, `REQUIREPASS` or
  `MEMCACHED_PASSWORD` from `appSecretValues` at each check; every error and finding text goes
  through `maskSecret` (F10).
- Bounds: one INFO reply at most 1 MiB, 512 memcached stat lines, 32 links; the check runs under the
  cluster timeout in the app's own goroutine of the apps batch (F2). Graph values: the keys the
  product declares (`Graphs()`) on the cluster's bounded metrics queue (T18), as
  `app.<cluster>.<app>.<key>` (see "Graphs of a monitor").
- Off switches: `app-monitor-mode` per app (GUI: app Overview, "Monitor mode"), and
  `monitor-app-product` per cluster (default true; GUI: Settings, Monitoring, "App Product
  Monitors"; `switch` and `set` API cases in api_cluster.go).

#### 8. Tests and validation

Unit tests: the RESP and memcached parsers on recorded INFO / stats outputs (master, replica, link
down, AOF error, maxmemory 0), the findings mapping, the secret never in an error. On dev3: a small
test cluster, one Valkey and one Memcached app provisioned through repman; the panel, the stats; the
app stopped (state opens), started (state closes). A regtest only if the framework provisions apps
(checked before writing one).

**Done (02/12).** Unit tests in `cluster/monitor_app_test.go` (the parsers, the findings, a fake
RESP server with AUTH: a wrong password never in the error, the domains, APPERR013 recorded, the
off switch, the full app-host rule). Regtest `testAppMonitorProduct` (any cluster): a monitor-only
app in mode redis on an in-process RESP server, through the monitoring loop: running with its
status and APPERR017, Failed with APPERR013 when the server stops answering, recovery, then
`monitor-app-product` off. On dev3 (OpenSVC), cluster `dev3-cache`: `valkey1` (failover, drbd),
and `memcached1` provisioned from the templates through the API (a `valkey2` replica of valkey1
was tried then removed: the app-replica model was dropped for the Redis cluster above). Seen: the
Monitor panel; APPERR017 in the config states; valkey1 and memcached1 shown as MASTER in the
servers table; an app stopped: Failed with APPERR013, started: back. APPERR015 was seen live on
the replica while it existed. Not triggered live (unit-tested only): APPERR014
(a failing save) and APPERR016/018 (memory full, refused connections).

Found and fixed on the way: APPERR013 was not in the app's list of check keys (a stopped cache
was Failed with no state saying why); a monitor-only app with a full app-host was checked on its
cluster address; and, older than this work, a monitor-only app on an OpenSVC cluster went Failed
with APPERR012 (its service definition was hashed and refused for its missing image),
`RefreshAppTemplateMD5` now skips it.
