# How repman deploys things vs how it monitors them (design, for decision)

**Status: analysis for a decision, nothing coded.** Read with `MONITOR_PLUGIN.md` (one `Monitor`
interface for everything repman watches, decided 30/11) and `APP_MONITOR_MODE.md` (the app checks).
This document answers one question those two leave open: **is "app" a way to deploy something, or a
way to monitor it?** Today it is both, and the PostgreSQL server is the place where the two meet
and the monitoring is doubled.

The rule this document proposes to write down, from the 02/12 clarification ("something with a
monitor on it is not considered an app"):

> **Deployment and monitoring are two separate axes. A deployed thing has at most one deployment
> and exactly one monitor. An app has exactly one monitor and delegates its check to it: the app's
> state is its monitor's state (one check, one state, one alert). The app's own checks are
> deployment checks (service definition, live resize, database provisioning, gateway conflicts,
> resource cap), feeding the same object's states: never a second monitor.**

---

## 1. Decision summary (one page)

### Family x deployment x monitor, today and target

| Family | Deployment today | Monitor today | Double? | Deployment target | Monitor target |
|---|---|---|---|---|---|
| MariaDB / MySQL / Percona server | database path (`GenerateDBTemplateMap`, every orchestrator) | `ServerMonitor.Ping` (monitor_rdbms) | no | database path (unchanged); template allowed for new clusters only if decided (Q2) | monitor_rdbms |
| PostgreSQL server | **app template only** (`postgres/postgres`, `-standby`, `-peer`), OpenSVC only | `ServerMonitor.Ping` **and** `App.Refresh` | **yes** | template (kept, works today); database-path branch only if a non-OpenSVC orchestrator needs it (Q3) | monitor_rdbms only |
| Proxies (MaxScale, ProxySQL, HAProxy, shard proxy, MyProxy, Consul, external) | proxy path (`OpenSVCGetProxyTemplateSectionMap`, every orchestrator) | `DatabaseProxy.Refresh` via `refreshProxies` | no | proxy path (unchanged) | monitor_proxy (one per proxy type) |
| Product apps (Valkey/Redis, Memcached, Manticore) | app template | `App.Refresh`, product plugin replaces the no-route probe | no | template | product plugin (monitor_redis, monitor_memcached, monitor_manticore) |
| HTTP app (web app with routes) | app template / image | `App.Refresh` (route checks) | no | template | monitor_http |
| TCP / background app (no route) | app template / image | `App.Refresh` (`port` or `ping` probe) | no | template | monitor_tcp |
| Monitor-only app (runs elsewhere) | none (`refuseMonitorOnlyApp`) | `App.Refresh` | no | none ("external") | monitor_http or monitor_tcp |
| App without monitor of its own (columnar storage nodes, workers) | app template | `App.Refresh` (port/ping) | no | template | monitor_tcp |
| CDC link | none (a replication-plugin instance) | `CDCLink` (monitor_cdc) | no | none | monitor_cdc |

### Options

| | (A) template for everything | (B) two strict worlds | (C) deployment chosen per object, one monitor (recommended) |
|---|---|---|---|
| Deployment | app template only | DB/proxy path for every monitored thing; template only for the rest | DB/proxy path **or** template, per object, named |
| PostgreSQL now | already on template: only the double monitor to fix | moves to a new PG branch of the DB path; existing PG clusters migrated | stays on template; the engine app delegates its check to its server monitor (one monitor) |
| Paying clients (MariaDB, DB path) | every service definition rewritten: a reprovision-class change, rejected | untouched | untouched |
| Orchestrators | app path exists on OpenSVC only: Kubernetes, on-premise, localhost, SlapOS lose databases | all keep everything | all keep everything; template stays OpenSVC-only |
| Cost | very high, years of two paths anyway | medium (PG branch + PG migration) | small first step, the rest rides on MONITOR_PLUGIN's steps |
| Unblocks the waiting PostgreSQL child cluster | after the whole migration | after the PG branch and a reprovision | **after step 1 (days)** |

**Recommendation: (C).** It is the 02/12 rule written as a model: deploy a monitored server with
whichever path fits (the database path for the paying clients' MariaDB, the template for the
marketplace PostgreSQL), and give every deployed thing exactly one monitor, chosen by its family.
Step 1 (an app delegates its check to its monitor; for PostgreSQL deployed from a template, that
monitor is its server's) is small, touches only engine servers, and unblocks the
waiting PostgreSQL child cluster.

### Questions for the maintainer

1. **The model**: (C), deployment and monitoring as two axes, "app" a deployment word only?
   Recommendation: yes.
2. **MariaDB from a template**: allowed for *new* marketplace clusters (the configurator already
   accepts `mariadb` and `mysql` as engines), never for an existing cluster? Recommendation: allowed
   later, not built now (no paying client asks; the DB path has more than the template, section 3).
3. **PostgreSQL outside OpenSVC** (Kubernetes, on-premise): needed? If yes, that is the trigger for a
   PostgreSQL branch in the database path (option B's work, for that orchestrator only).
   Recommendation: no, until a client asks.

---

## 2. Today, per family, with code

Code read on `release/4.0.1`. "Tick" = `cluster.go` main loop: servers (`cluster_topo.go`,
`go server.Ping(wg)`), then `go cluster.refreshProxies(wg)`, then `cluster.maybeRefreshAppsAsync()`
(asynchronous batch, one goroutine per app), and after the wait `EmitAppErrors()` and
`refreshMonitoredApps()`.

### 2.1 The three deployment paths

The orchestrator interface (`cluster/orchestrator.go`) already separates them, by object type:

| Interface | Methods (abridged) | Implemented by |
|---|---|---|
| `DatabaseOrchestrator` | `ProvisionDatabaseService`, `RefreshDatabaseServiceDefinition`, `RestartDatabaseService`, `UpgradeDatabaseService`, `DatabaseServiceDefinition`... | OpenSVC, Kubernetes, localhost, on-premise, SlapOS (the Proxmox orchestrator does not provision databases yet) |
| `ProxyOrchestrator` | `ProvisionProxyService`, `RefreshProxyServiceDefinition`, `ProxyWorkingNode`... | OpenSVC, Kubernetes, localhost, on-premise |
| `AppOrchestrator` | `ProvisionAppService`, `RestartAppService`, `RefreshAppServiceDefinition`, `ProvisionAppRoutes`, `WithdrawAppRoutes`... | **OpenSVC only** (`orchestrator_opensvc.go: ProvisionAppService`) |

What each OpenSVC renderer produces:
- **Database** (`prov_opensvc_db.go: GenerateDBTemplateMap`, `generateDBTemplateV3`): disks and file
  systems (`disk#`, `fs#`: loop, LVM, ZFS pools), volumes, `sync#01` (DRBD and active-passive
  placement, `prov_opensvc_db_failover.go`), `container#01..04` (namespace, the init container that
  downloads the jobs tarball, `container#db`, `container#jobs`), tasks; the moduleset
  `mariadb.svc.mrm.db` (collector reference, T21). **No PostgreSQL branch: no `postgres` in
  `GenerateDBTemplateMap`/`generateDBTemplateV3`.**
- **Proxy** (`prov_opensvc_prx.go: OpenSVCGetProxyTemplateSectionMap`): disks, volumes,
  `container#prx`, `container#sensor`, the per-type config (`prov_opensvc_haproxy.go`,
  `_proxysql.go`, `_maxscale.go`, `_shardproxy.go`), failover placement (`prov_opensvc_prx_failover.go`).
- **App template** (`prov_opensvc_app.go: OpenSVCProvisionAppV3`, `OpenSVCGetAppTemplateV3`): the
  namespace container, git and S3 init containers, `container#app`, the template's volumes and
  storages, the jobs sidecar when the template has one (`app_jobs.go: openSVCAddAppJobsSections`),
  the APU sensor, the configurator plugin (`app_configurator.go`), routes on the gateway, the
  template catalogue (`prov-app-template-repo`), the APU plan, live resize, sandbox runtime.

### 2.2 MariaDB / MySQL / Percona servers

- **Deployment**: database path (`prov.go: InitDatabaseService` → `DatabaseOrchestrator`).
- **Monitor**: `srv.go: ServerMonitor.Ping` → `Refresh` each tick (monitor_rdbms: `Kind()` in
  `monitor.go`, `var _ Monitor = (*ServerMonitor)(nil)`).
- **States and alerts**: the HA state machine (`ERR`/`WARN` keys of `config/error.go`), schema,
  security, workload, config machines (T3); "Server %s state changed" ALERT in `srv.go`.
- **Double monitoring**: no.
- **Server mechanisms**: rolling restart (`cluster_roll.go: RollingRestart`,
  `cluster_roll_plan.go` → `OpenSVCUpdateDatabaseTemplate` + restart), template refresh in place
  (`OpenSVCUpdateDatabaseTemplate`), jobs and dbjobs tarball (`srv_job*.go`, upgrade on checksum),
  backups and reseeds (`srv_job_backup*.go`, `srv_job_reseed.go`, restic), DBU sensor (the jobs
  sidecar), live resize and capping (`cluster_resize_dynamic.go`,
  `ServerMonitor.ApplyOpenSVCPGCapIfPending`), certificates (`CertificatesReload`), failover,
  switchover, rejoin.

### 2.3 PostgreSQL servers

- **Deployment**: **app template only**: `postgres/postgres` for the first member,
  `postgres/postgres-standby` (stream) or `postgres/postgres-peer` (logical) for the others
  (`server/server_cloud18_infra.go: postgresMemberTemplate`). The app's configurator names a
  database engine (`app_configurator.go: isDatabaseEngineApp`, engines `postgres`, `mariadb`,
  `mysql`), so `cluster_app.go: registerEngineAppAsServer` also adds it to `db-servers-hosts` as
  `host:port/postgres` and its agents to `prov-db-agents`. The object exists twice: an `App` and a
  `ServerMonitor`, matched on host/name + port.
- **The bridges between the two objects** (about twenty call sites of
  `engineAppOfServer`/`engineServerOfApp`/`appIsEngineServer`):
  - server → app (deployment goes to the template): `prov_opensvc_db.go:
    OpenSVCProvisionDatabaseService` (provisions the app's service), `OpenSVCUpdateDatabaseTemplate`
    (refreshes the app template, its start script and configurator keys, so the rolling restart
    works), `srv_job_postgres.go: checkPostgresJobsVersion`, `srv_wal_archive.go`, `prov.go`
    (agents), `cluster_resize_dynamic.go` (cap);
  - app → server (app mechanisms switched off for an engine server): `cluster_plan.go` and
    `cluster_apu_billing.go` (no APU, the DBU is the server's), `cluster_app.go:
    appPlanIncreaseAllowed`, `app_resize_dynamic.go: AppLiveResizeEnabled` (no app live resize),
    `prov_opensvc_app.go` (cap from `prov-db-*` on the PG slice, no APU sensor, database priority),
    `app_sandbox.go`, `app_set.go`, `app_configurator.go: AppConfiguratorScript` (sized from the
    database plan).
- **Monitor: two.**
  1. `ServerMonitor.Ping` (monitor_rdbms, the PostgreSQL branches of `dbhelper`), with its HA states.
  2. `App.Refresh` (`app.go`), run for **every** app by `maybeRefreshAppsAsync`, engine servers
     included: `CheckPrimaryRoute`, `adoptEngineAppCredential` (makes the generated password the
     cluster credential), `GetMonitoringStatus` (`app_chk.go`: with no route and no product mode,
     the default `port` probe, APPERR003), the app state machine (Running / Warning / Suspect /
     Failed with its own fail count and debounce), `App.ApplyOpenSVCPGCapIfPending` (inert for an
     engine server: it is armed only when `appCapOnSlice`, which requires `AppLiveResizeEnabled`,
     false for an engine server), its own "app %s state changed" ALERT (`appTransitionAlertLevel`),
     and its APPERR states fed to the HA view by `EmitAppErrors`. Template drift is checked by
     `RefreshAppTemplateMD5` (APPERR012).
- **What the double costs**: a stopped PostgreSQL raises two ALERTs (server and app) and two state
  lines in the HA view (T4: the HA view polluted), two fail counts and debounces that disagree for a
  few ticks, two pages in the GUI for one process, and actions offered twice (app restart and server
  restart: two paths to the same container).
- **Server mechanisms that reach it today** (thanks to the bridges): rolling restart and template
  refresh, the jobs sidecar (`postgres_job.sh`, its upgrade), WAL archiving, DBU via the jobs
  sidecar, capping on the PG slice, backups of the PostgreSQL job. Missing: every non-OpenSVC
  orchestrator (no `AppOrchestrator`).

### 2.4 Proxies

- **Deployment**: proxy path (`prov.go: InitProxyService` → `ProxyOrchestrator`).
- **Monitor**: `prx.go: refreshProxies` → `DatabaseProxy.Refresh` of each type
  (`prx_maxscale.go`, `prx_proxysql.go`, `prx_haproxy.go`, `prx_mariadbshardproxy.go`,
  `prx_myproxy.go`, `prx_consul.go`, `prx_external.go`, `prx_janitor.go`, and the retired
  `prx_sphinx.go`); the PostgreSQL backends of HAProxy/ProxySQL in `prx_postgres.go`. All embed
  `Proxy` (`prx.go`) behind `DatabaseProxy`.
- **States**: proxy states in the HA machine. **Double**: no.
- **Mechanisms**: template refresh (`RefreshProxyServiceDefinition`), APU sensor
  (`container#sensor`), failover placement, backends and routing (the janitor weights, backend
  maintenance), the runtime change materialized in the proxy config.
- **Could a proxy be an app?** Technically yes (a template with a configurator writing the
  proxy's config). But the proxy's config is regenerated by repman at runtime from the topology
  (backends, weights, maintenance): that is deployment work the proxy path already does on every
  orchestrator. A template brings nothing a proxy needs, and its monitor stays monitor_proxy anyway.

### 2.5 Product apps (Valkey/Redis, Memcached, Manticore)

- **Deployment**: app template (`valkey`, `memcached`, ...).
- **Monitor**: `App.Refresh`; `app_chk_ping.go: probeNoRoute` runs the product plugin chosen by
  `app-monitor-mode` (`monitor_app_redis.go`, `monitor_app_memcached.go`,
  `monitor_app_manticore.go`, registry `AppProductMonitor` in `monitor_app.go`); the product check
  **replaces** the no-route probe: one state. Shown with the servers as MASTER rows
  (`monitor_app_replication.go: refreshMonitoredApps`, `AppMonitorRow`).
- **States**: APPERR013..018, sent to their domain machine (`appProductStateDomain`).
- **Double**: no. **Mechanisms**: the app ones (template refresh, APU sensor, live resize, routes).

### 2.6 Plain HTTP and TCP apps

- **Deployment**: app template or docker image (`InitAppService`); monitor-only apps are never
  deployed (`refuseMonitorOnlyApp`).
- **Monitor**: `App.Refresh` → `app_chk.go: GetMonitoringStatus`: route checks (HTTP/TCP, local and
  through the gateway), or the no-route modes `port`, `ping`, `http`, `https`, `https-cert`, each on
  its interval (`app_chk_interval.go`). Gateway conflicts (`DetectIntraClusterGatewayConflicts`,
  `DetectCrossClusterGatewayConflicts`, APPERR005), certificates (APPERR010), live resize (APPERR011),
  service definition (APPERR012), db provisioning for the app (APPERR008).
- **Double**: no.

### 2.7 CDC links

- **Deployment**: none of their own (a replication-plugin instance; its readers/writers run where
  the plugin runs).
- **Monitor**: `monitor_cdc.go: CDCLink` (embeds `MonitorBase`, answers `Monitor` + `Replicator`),
  the remote read in `monitor_cdc_remote.go` (WARN0371 when unreachable).
- **Double**: no.

---

## 3. Deployment: could everything go through the app template?

What the template would have to gain before it could carry a paying client's MariaDB:

| Database-path feature | Template today | To build |
|---|---|---|
| Every orchestrator (Kubernetes, on-premise, localhost, SlapOS) | OpenSVC only | an `AppOrchestrator` per orchestrator |
| Disk pools (`disk#`, `fs#`: loop, LVM, ZFS), the data/log/backup volume layout | template volumes | the pools in the template model |
| Moduleset compliance (`mariadb.svc.mrm.db`, collector reference, T21) | configurator plugin | MariaDB configurator equal to the moduleset, kept in sync with the collector |
| dbjobs tarball init container + jobs upgrade on checksum | jobs sidecar exists (`openSVCAddAppJobsSections`, built for PostgreSQL) | MariaDB jobs script on it |
| DBU sensor | via the jobs sidecar for engine servers | same |
| Rolling restart, template refresh in place | via the bridge in `OpenSVCUpdateDatabaseTemplate` | nothing (bridge exists) |
| Active-passive on DRBD | yes (failover services) | nothing |
| Rolling reprovision, image upgrade pinning (`ResolveDatabaseImage`) | partial | port |

**Gained** by the template: one catalogue and its versioning, the marketplace sizing by plan, the
configurator plugins, one renderer for every product.
**Lost or at risk**: four orchestrators, the moduleset as the reference, and, above all, existing
clusters: moving a running server from the database renderer to the template rewrites its service
definition, which is a reprovision-class change on a paying client's production. That rules out
any migration of existing services. So "template for everything" can only mean "template for new
clusters", which keeps both paths for as long as one client runs the database path: the cost of
(A) without its benefit.

The converse is also true: the database path could gain a PostgreSQL branch (start script, the
jobs container running `postgres_job.sh`, the `postgres` moduleset which already exists in
`share/opensvc/`). It is option (B)'s work, worth doing only for an orchestrator that has no
template path (Q3).

**Conclusion**: keep both deployment paths, name which one each object uses, and never move an
existing object from one to the other.

---

## 4. Monitoring: one interface, families as plugins

### 4.1 The rule

- Every deployed thing has **exactly one monitor**, chosen by its **family** (what it is), never by
  how it was deployed.
- A monitor is the `Monitor` interface of `MONITOR_PLUGIN.md` (identity, placement, the per-tick
  check, states, actions, stats), its shared code in the embedded `MonitorBase`, its family work in
  the plugin, its extras as capabilities asked by type assertion (`Replicator`, `Failover`,
  `Backup`, `Backends`, `Routes`).
- A deployment is a separate object attached to the monitored thing (0 or 1): the database
  service, the proxy service, a template, or none (external).
- "App" means "deployed from a template". **Every app has exactly one monitor, and the app's check
  delegates to it**: monitor_http, monitor_tcp, a product plugin, or, for an app deployed from a
  database engine template (PostgreSQL), monitor_rdbms, which is its `ServerMonitor`. The app's
  state is its monitor's state: one check, one state, one alert.
- **Deployment checks stay with the app**: the service definition (APPERR012, template drift), the
  live resize (APPERR011), the database provisioning for the app (APPERR008), the gateway conflicts
  (APPERR005), the PostgreSQL resource cap (the PG slice update). They check the deployment, not
  the running thing; they feed the same object's states (its domain per T3) and never set its
  running state. They are not a second monitor.

### 4.2 The families

| Plugin | Covers | Check | Capabilities |
|---|---|---|---|
| monitor_rdbms | MariaDB, MySQL, Percona, PostgreSQL (one plugin, flavour in `dbhelper`, T1/T23) | `ServerMonitor.Ping`/`Refresh` | Replicator, Failover, Backup |
| monitor_proxy | one implementation per proxy type (MaxScale, ProxySQL, HAProxy, shard proxy, MyProxy, Consul, external) | `DatabaseProxy.Refresh` | Backends |
| monitor_http | a web app: its routes, or the `http`/`https`/`https-cert` no-route modes | `GetMonitoringStatus` route branch, `appMonitorHTTPRoute` | Routes |
| monitor_tcp | a TCP or background app: `port` or `ping` | `probeNoRoute` port/ping branch | Routes (TCP routes) |
| monitor_redis, monitor_memcached, monitor_manticore | product apps | the `AppProductMonitor` plugins | Replicator (the CDC links into them) |
| monitor_cdc | a CDC link | `CDCLink` | Replicator |

### 4.3 The Go shape

```go
// Deployment: how a thing is provisioned. Orthogonal to its monitor.
type Deployment interface {
	DeployKind() string // "db_service", "proxy_service", "template", "external"
	Provision() error
	Unprovision() error
	Start(node string) error
	Stop(node string) error
	Restart(node, rid string) error
	RefreshDefinition(keepImage bool) error // template refresh in place: the rolling restart's first half
	Definition() ([]byte, error)
	Plan() ResourcePlan // the DBU (database plan) or the APU (app plan): one per object, counted once
}

// Monitor: unchanged from MONITOR_PLUGIN.md (cluster/monitor.go).
// MonitorBase: unchanged (cluster/monitor_base.go), embedded by every family.

// A monitored object = one monitor + at most one deployment.
type Monitored interface {
	Monitor
	Deployment() Deployment // nil for an external (monitor-only) object
}

// Families embed the base; Go "inheritance" is embedding plus explicit hooks (no override).
type HTTPMonitor struct {
	MonitorBase
	routes []config.Route
	mode   string // http, https, https-cert
}
type TCPMonitor struct {
	MonitorBase
	mode string // port, ping
}
type ProductMonitor struct {
	TCPMonitor                // the connection, its debounce
	product AppProductMonitor // redis, memcached, manticore: replaces the probe
}
// ServerMonitor (monitor_rdbms), the proxy types (monitor_proxy), CDCLink (monitor_cdc): as in
// MONITOR_PLUGIN.md; ServerMonitor keeps its own fields until the 3.1 backports stop.

// The app holds its monitor and delegates its check to it.
type App struct {
	// ...deployment fields of today: template, plan, routes to publish, secrets, configurator...
	monitor Monitor // exactly one: *HTTPMonitor, *TCPMonitor, *ProductMonitor, or the engine's *ServerMonitor
}

func (app *App) Monitor() Monitor { return app.monitor }

// Check: one check, the monitor's. The app never probes on its own.
func (app *App) Check(wg *sync.WaitGroup) {
	if _, isServer := app.monitor.(*ServerMonitor); isServer {
		// monitor_rdbms: the server is checked by the servers' tick (Ping); checking it here
		// would be a second check. The app only reads the result.
		if wg != nil {
			wg.Done()
		}
	} else {
		app.monitor.Check(wg) // monitor_http / monitor_tcp / product: run in the apps batch
	}
	app.checkDeployment() // service definition, live resize, db provisioning, gateway, PG cap
}

// The app's state IS its monitor's: no State field of its own is computed.
func (app *App) GetState() string { return app.monitor.GetState() }
func (app *App) IsDown() bool     { return app.monitor.IsDown() }

// Which monitor an app gets, decided once at registration (and on a mode change):
func (cluster *Cluster) monitorForApp(app *App) Monitor {
	if s := cluster.engineServerOfApp(app); s != nil {
		return s // PostgreSQL (or any engine) from a template: monitor_rdbms
	}
	if p := appProductMonitorFor(app); p != nil {
		return newProductMonitor(app, p) // app-monitor-mode redis, memcached, manticore
	}
	if app.hasHTTPRoutes() || isHTTPMode(app.AppConfig.AppMonitorMode) {
		return newHTTPMonitor(app) // routes, http, https, https-cert
	}
	return newTCPMonitor(app) // port, ping, TCP routes
}

// Deployments: thin adapters over today's orchestrator families.
type dbServiceDeployment struct{ c *Cluster; s *ServerMonitor }   // DatabaseOrchestrator
type proxyServiceDeployment struct{ c *Cluster; p DatabaseProxy } // ProxyOrchestrator
type templateDeployment struct{ c *Cluster; a *App }              // AppOrchestrator, template, plan, routes, secrets
```

### 4.4 How today's types map

| Today | Target |
|---|---|
| `ServerMonitor` deployed by the DB path | monitor_rdbms + `dbServiceDeployment` |
| `ServerMonitor` + engine `App` (PostgreSQL) | the `App` (`templateDeployment`) whose monitor is its `ServerMonitor` (monitor_rdbms): its check delegated, its state the server's; its deployment checks kept |
| `Proxy` / `DatabaseProxy` types | monitor_proxy + `proxyServiceDeployment` |
| `App` with routes or `http*` mode | monitor_http + `templateDeployment` |
| `App` with `port`/`ping` mode | monitor_tcp + `templateDeployment` |
| `App` with a product mode | product monitor + `templateDeployment` |
| monitor-only `App` | monitor_http or monitor_tcp, no deployment |
| `CDCLink` | monitor_cdc, no deployment |

**The product path already works this way.** A product app's check is the plugin's:
`app_chk_ping.go: probeNoRoute` calls the `AppProductMonitor` chosen by `app-monitor-mode`
(`appProductMonitorFor`), its result is the app's `MonitorStatus`, its findings become the app's
states (`recordProductFindings`), and there is no port probe beside it. The model generalises that
dispatch: `monitorForApp` returns a monitor for every app, and the engine case returns the
`ServerMonitor` instead of a product plugin.

The `App` struct is not split in one move: the check fields (`ErrState`, fail and warn counts,
`MonitorStatus`) become its monitor's, the rest (template, plan, routes to publish, secrets,
configurator) its deployment's, step by step (section 5). Route **publishing** on the gateway is
deployment (`ProvisionAppRoutes`); route **checking** is monitor_http.

---

## 5. The options in detail

### (A) The app template is the single deployment path

- **Cost**: section 3's table, for every orchestrator; MariaDB and MySQL configurators equal to the
  moduleset; the proxies' runtime config in templates.
- **Risk to paying clients**: high. Their clusters are on the database path; any migration is a
  rewrite of their service definitions. Not migrating them means keeping both paths: (A) never
  completes. 3.1 backports become manual ports in the provisioning code.
- **PostgreSQL now**: no change of path; the double monitor is fixed only by (C)'s step 1 anyway.
- **Verdict**: rejected.

### (B) Two strict worlds: monitored things on the DB/proxy path, the template for the rest

- **Cost**: a PostgreSQL branch in `GenerateDBTemplateMap`/`generateDBTemplateV3` (start script,
  jobs container with `postgres_job.sh`, sensor, the `postgres` moduleset), the PostgreSQL
  replication bootstrap from the DB path, the marketplace's PostgreSQL offer rewired from templates
  to `prov-db-*`, the product apps (Valkey, Memcached, Manticore: monitored) moved off templates too
  (they have a monitor, so by (B)'s rule they leave the template), and the existing PostgreSQL
  clusters reprovisioned or kept as a legacy path.
- **Risk to paying clients**: none on MariaDB; the marketplace PostgreSQL clusters reprovisioned.
- **PostgreSQL now**: blocked until the branch exists and the members are reprovisioned.
- **Verdict**: correct in principle (it was the 06/10 rule), too expensive for what it buys; keep
  its PostgreSQL branch as the answer to Q3 only.

### (C) Deployment chosen per object, one monitor by family (recommended)

- **Cost**: small first step; the monitor work is the plan already decided in `MONITOR_PLUGIN.md`
  (steps 3 and 4), with the deployment named on the way.
- **Risk to paying clients**: none until the proxies move behind `Monitor` (MONITOR_PLUGIN step 3),
  which keeps that plan's gates. No object ever changes deployment path, so nothing is
  reprovisioned. The engine-app code also exists on the 3.1 line (`app_engine_member.go`,
  `app_random_password.go` on `develop`); step 1 is a candidate backport only if a 3.1 user runs
  PostgreSQL from templates.
- **PostgreSQL now**: unblocked by step 1.

**Migration steps of (C)**, each building, its unit tests green, and the gate named:

1. **The app delegates its check to its monitor; for an engine app, its `ServerMonitor`.**
   `monitorForApp` (section 4.3) gives every app its one monitor, decided at registration and on a
   mode change. In this step only the engine case is new: an app with `engineServerOfApp(app) !=
   nil` has its `ServerMonitor` (monitor_rdbms) as monitor. Its refresh in `maybeRefreshAppsAsync`
   runs no app check (no `GetMonitoringStatus`, no port probe, no app fail count or debounce, no
   "app state changed" ALERT): the server is checked once, by the servers' tick (`Ping`), and the
   app's state, `IsDown` and the row the GUI shows are read from it. What the app refresh does that
   is not a check stays: `adoptEngineAppCredential`, `GetAppsSubstitutionJSon` (other apps read its
   address). Its deployment checks stay and feed the same object's states: template drift
   (`RefreshAppTemplateMD5`, APPERR012), and the live resize, db provisioning, gateway and PG-cap
   checks where they apply (for an engine server, the cap is the server's, `ServerMonitor.
   ApplyOpenSVCPGCapIfPending`). The app actions (start, stop, restart) of an engine app are the
   server's (same service). Product, HTTP and TCP apps are unchanged in this step: the product path
   already delegates (section 4.4); the HTTP and TCP checks become their own monitor types in step 3.
   Unit tests: an engine app with its server down gives the server state and one ALERT, its app state
   equals the server's; a deployment check (APPERR012) still opens on it. Gate: the PostgreSQL
   stream regtests on a dev instance (failover, switchover, rejoin) and a stopped member giving one
   ALERT. No MariaDB code path touched.
2. **Name the deployment.** `DeployKind()` on every monitored object, derived, no config key
   (`db_service` / `proxy_service` / `template` / `external` from `engineAppOfServer`,
   `IsMonitorOnly`, the object type), shown in the server and app pages ("deployed from template
   postgres/postgres"). The twenty `engineAppOfServer`/`engineServerOfApp` checks call one accessor
   (T2). Behaviour identical.
3. **monitor_http and monitor_tcp.** The `App` answers `Monitor` already (kind monitor_app); its
   `Kind()` becomes `monitor_http`, `monitor_tcp` or the product's, from `app-monitor-mode` and its
   routes; the check code moves into the family types embedding `MonitorBase`. App JSON keeps its
   field names. (MONITOR_PLUGIN step 4.)
4. **monitor_proxy.** MONITOR_PLUGIN step 3, one proxy type at a time, its regtest gate.
5. **`Deployment` interface** over the three orchestrator families (adapters of section 4.3); the
   rolling restart, the plan accounting (DBU/APU, counted once by deployment) and the template
   refresh call it instead of branching on the object type.
6. **Only if decided (Q2/Q3)**: MariaDB from a template for new marketplace clusters; a PostgreSQL
   branch of the database path for an orchestrator without templates.

---

## 6. What it means for PostgreSQL right now

The PostgreSQL child cluster waiting on this decision can proceed on the template path as it is:
its deployment is correct under (C). What must change first is step 1: each member's app delegates
its check to the member's `ServerMonitor`, so the member is checked once, its app shows the
server's state, and a stop raises one alert. Without it, every member is watched twice and a stop
raises two alerts. The app keeps its deployment checks (template drift above all). Step 1 is in the
app refresh and the app's state accessors, no change to the provisioning, no reprovision of existing
PostgreSQL members.

Not part of this decision, noted for later: the PostgreSQL members cannot be deployed on an
orchestrator other than OpenSVC (Q3).
