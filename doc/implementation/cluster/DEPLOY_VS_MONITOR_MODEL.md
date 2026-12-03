# How repman deploys things vs how it monitors them (design, for decision)

**Status: analysis for a decision, nothing coded.** Read with `MONITOR_PLUGIN.md` (one `Monitor`
interface for everything repman watches, decided 30/11) and `APP_MONITOR_MODE.md` (the app checks).
This document answers one question those two leave open: **is "app" a way to deploy something, or a
way to monitor it?** Today it is both, and the PostgreSQL server is the place where the two meet
and the monitoring is doubled.

The model this document proposes, from the maintainer's 02/12 statements ("something with a monitor
on it is not considered an app", then "an app can declare a moduleset and configs, which means an
app is available for every monitor"):

> **The App is the universal deployment object. It declares its template, its monitor plugin
> (`app-monitor-mode`), its configs (rendered files, start-script keys, preserved overrides), its sidecars (jobs, analytic engines, init containers), its units, volumes,
> topology and routes; it is versioned as configuration. Any monitor attaches to an app (monitor_rdbms,
> monitor_proxy, monitor_http, monitor_tcp, the product monitors, monitor_cdc where relevant), and
> the app delegates its check to it: one check, one state, one alert. The monitor pings, collects and
> dies; the cluster orchestrates the actions; the deployment layer gives the primitives. **The
> moduleset belongs to the monitor plugin, not to the App**: monitor_rdbms declares the database
> moduleset (151 rulesets), monitor_php the PHP moduleset, each product monitor its own; an App gets
> it by selecting its monitor plugin. A database server is an app selecting monitor_rdbms (so the
> database moduleset and its configurator), declaring the jobs and analytic sidecars and its
> data/log/backup volumes; today's database and proxy paths are
> the first implementations of that App, wrappers with no behaviour change and no reprovisioning.**

---

## 1. Decision summary (one page)

### Family x App x monitor, today and target

| Family | Deployed today | Monitor today | Double? | Target: the App declares | Target monitor |
|---|---|---|---|---|---|
| MariaDB / MySQL / Percona server | database path (`GenerateDBTemplateMap`, every orchestrator) | `ServerMonitor.Ping` | no | monitor plugin `rdbms` (bringing the `mariadb.svc.mrm.db` moduleset, 151 rulesets, and the configurator), jobs / engines / xtrabackup sidecars, data/log/backup volumes; rendered by today's database path (wrapper, same definition) | monitor_rdbms |
| PostgreSQL server | app template (`postgres/postgres`, `-standby`, `-peer`), OpenSVC only | `ServerMonitor.Ping` **and** `App.Refresh` | **yes** | already an App with monitor plugin `rdbms` (implied): monitor_rdbms's PostgreSQL moduleset `postgres.svc.mrm.db` and configurator part to grow; the App gains jobs and analytic sidecars, data/WAL/backup volumes | monitor_rdbms (the app delegates to it) |
| Proxies (MaxScale, ProxySQL, HAProxy, shard proxy, MyProxy, Consul, external) | proxy path (every orchestrator) | `DatabaseProxy.Refresh` | no | monitor plugin `proxy` (bringing the `mariadb.svc.mrm.proxy` moduleset), the config repman builds from the topology, sensor; rendered by today's proxy path (wrapper); a new proxy may declare flex | monitor_proxy |
| PHP app | app template + the app configurator (`php`) | `App.Refresh` (routes, port) | no | monitor plugin `php` (bringing the `php.svc.mrm.db` moduleset: pool and php.ini sizing) | monitor_php (decided) |
| Valkey / Redis, Memcached, Manticore | app template | `App.Refresh` + product plugin | no | its template configs (sizing from the plan), template = configuration (3.9) | monitor_redis, monitor_memcached, monitor_manticore |
| HTTP app | app template / image | `App.Refresh` (route checks) | no | its template | monitor_http |
| TCP / background app | app template / image | `App.Refresh` (`port`/`ping`) | no | its template | monitor_tcp |
| Monitor-only (an existing server or service anywhere) | none | `App.Refresh` or `ServerMonitor.Ping` | no | an App with no deployment ("external") | its family's monitor |
| CDC link | none (a replication-plugin instance) | `CDCLink` | no | no App unless its reader runs as a deployed service | monitor_cdc |

### Options

| | (A) template for everything | (B) two strict worlds | (C) path chosen per object | (D) one App object, any monitor (recommended) |
|---|---|---|---|---|
| Object | App and server and proxy, separate | separate | separate, named | **one App** for every deployed thing; the server, proxy or app check is its monitor |
| Deployment | app template only, existing objects migrated | DB/proxy path for monitored things, template for the rest | DB/proxy path or template, per object | the App's declarations, rendered by an orchestrator; today's database and proxy paths are the first renderers (wrappers), the template renderer the third |
| Configuration | per path | per path | per path | the App's configs, versioned as configuration (3.9); the moduleset comes from the App's monitor plugin; the configurator = that moduleset + plan-driven rendering |
| Orchestrators | Kubernetes, on-premise, localhost, SlapOS, Proxmox lose databases | all keep everything | all keep everything | all keep everything: each renders what it supports, "not supported" otherwise |
| PostgreSQL | template; double monitor to fix | PG branch of the DB path, members reprovisioned | template | already an App: step 1 gives it one monitor; its declarations grow (moduleset, configurator part, sidecars) without moving its deployment |
| Paying clients | reprovisioned: rejected | untouched | untouched | untouched: their servers and proxies get an App wrapper whose rendered definition is byte-identical (the gate), no reprovision |
| Cost | very high | medium | small | small first steps; the wrappers M (the identity gate); PostgreSQL declarations several weeks (configurator, regtests); monitor_php M |
| Unblocks the waiting PostgreSQL child cluster | after the migration | after the branch and a reprovision | after step 1 | after step 1 (days) |

**Recommendation: (D), refined into one object.** The App is the universal deployment object and any
monitor attaches to it. "Database deployer vs app template" collapses into one App with richer or
poorer declarations: a MariaDB server is an App selecting monitor_rdbms (which brings the database
moduleset and its configurator) and declaring the jobs and analytic sidecars and its volumes; a PHP
site an App selecting monitor_php (which brings the PHP moduleset); a Valkey an App with its template
configs, watched by monitor_redis. The moduleset belongs to the monitor plugin (decided); the
configurator is that moduleset plus the rendering from the App's plan. Today's database and proxy paths become the first implementations of that App, as
wrappers, with no behaviour change and no reprovisioning. Monitoring and actions as written: the
app delegates its check to its monitor (ping, collect, die), the cluster orchestrates the actions
over the deployment's primitives. Order by commercial effect: step 1 (PostgreSQL, one monitor)
first; the paying client's Proxmox work follows the orchestrator interface undelayed; then the
template as configuration, the App wrappers, PostgreSQL's declarations, monitor_php, proxies.

**Decided (Stéphane, 02/12): the one-App model is adopted**, with: "the app proxies to its monitor,
at least when a monitor exists, so an app gets a monitor-plugin option".
- The per-app monitor-plugin option is the existing **`app-monitor-mode`** (T2, T19: one key for one
  concept), extended with `rdbms`, `proxy`, `php` next to `redis`, `memcached`, `manticore`. Its
  existing values stay and name the two plain families: `http`, `https`, `https-cert` select
  monitor_http; `port` (with `tcp` as its alias) and `ping` select monitor_tcp.
- When a monitor plugin is set, or implied (a database engine app is `rdbms`; a proxy `proxy`), the
  app delegates its whole check to it (`monitorForApp`, section 4.3): no app probe beside it.
- **The moduleset belongs to the monitor plugin, not to the App** (decided 02/12): monitor_rdbms
  declares the database moduleset (151 rulesets; the PostgreSQL one for that flavor), monitor_php the
  PHP moduleset, the redis, memcached and manticore monitors theirs; an App gets it by selecting its
  monitor plugin.
- **The cluster's configuration becomes a cluster view** (decided 02/12): the topology and HA, the
  cluster workflows, the replication links and CDC indexes, the plan and units, alerts, ACLs, users,
  and the **defaults for its members**. Each member (server, proxy, app) = the cluster defaults + its
  App's template + its overrides.
- **Databases and proxies migrate to one App per server or proxy, in two steps** (decided 02/12):
  - **v4**: the App of each server and proxy is **derived at load, read-only, never written**; its
    rendering is byte-identical to today's, and there is no double monitoring;
  - **later, once proven on a dev instance and the marketplace**: the entries are persisted in
    `[[saved-<cluster>.apps]]`. Settings in `/etc` stay immutable (T16), and on-premise clients keep
    their `/etc` file, with the derived view only.
- Step 1 (the PostgreSQL app delegating to monitor_rdbms) is being implemented.

### Questions for the maintainer

1. ~~The model~~ **decided**: one App object, any monitor attached, chosen by `app-monitor-mode` (above).
2. ~~The App of an existing server or proxy~~ **decided**: derived at load, read-only, in v4; persisted in `[[saved-<cluster>.apps]]` later, once proven on a dev instance and the marketplace (above).
3. **PostgreSQL's declarations** (the `postgres` moduleset grown on the collector, a configurator
   part, jobs and analytic sidecars): the target, built after the wrappers? And which extensions
   does the first PostgreSQL analytic tag load? Recommendation: yes; the extensions are his call.
4. **New proxies as Apps with a flex topology**: a candidate after PostgreSQL, or not at all?
   Recommendation: after PostgreSQL, HAProxy first, only if a marketplace offer needs a load-balanced
   proxy tier.
5. ~~PHP configurator~~ **decided**: monitor_php and the PHP moduleset (3.8).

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
| `DatabaseOrchestrator` | `ProvisionDatabaseService`, `RefreshDatabaseServiceDefinition`, `RestartDatabaseService`, `UpgradeDatabaseService`, `DatabaseServiceDefinition`... | OpenSVC, Kubernetes, localhost, on-premise, SlapOS; Proxmox through its embedded on-premise backend, plus the VM power actions |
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
  sidecar, capping on the PG slice, backups of the PostgreSQL job. Monitoring a PostgreSQL server is
  not bound to OpenSVC (monitor_rdbms watches an existing one anywhere, on-premise included); only
  its provisioning from a template is, since `AppOrchestrator` exists on OpenSVC only.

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
- **Could a proxy be deployed from a template?** Yes, and it gains there (section 3.7): a proxy is
  stateless (its configuration is fetched from repman at every start), so a template needs no disk
  layout and no jobs, and brings the flex topology (load-balanced instances) and gateway routes the
  proxy path lacks. Its monitor stays monitor_proxy.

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

## 3. The Deployment layer: resource management and orchestration, on every orchestrator

Every deployed object, whatever its family and whatever the orchestrator, needs things from its
deployment: **units** (the plan it reserves, what it consumes, the caps, the live resize),
**placement**, a **topology** (single, failover with a moving volume, load-balanced instances),
**volumes**, **routes**, **sidecars** (jobs, analytic engines, init containers), an **image**, and
for some a **configurator**. That is one interface, `Deployment`, **orchestrator-agnostic**: each
orchestrator implements its primitives (OpenSVC, Kubernetes, Proxmox through the orchestrator
interface of `ORCHESTRATOR_INTERFACE.md`, on-premise and localhost where a concern applies, the
rest answered `ErrOrchestratorNotSupported`).

**Three renderers implement it today, of very different richness; with the App (3.0) they become the renderers of one object whose declarations are richer or poorer:**

- the **RDBMS deployer** (today's database path): the full implementation, for MariaDB, MySQL and
  Percona, and the target for PostgreSQL (3.5). Its sidecars and its configurator are what make it
  more than a template (3.2), exactly as monitor_rdbms is more than an app check;
- the **proxy deployer** (today's proxy path): per proxy type, its configuration built by repman
  from the topology;
- the **app template deployer**: a simple implementation for apps, a template being an abstract
  description (topology, volumes, units, routes, a jobs or init container, an image). A candidate for
  new proxies (3.7).

**The rule: the app template is configuration** (3.9): a product's configuration lives in its
template (start-script keys, files rendered from the plan) or in its moduleset, with the guarantees
of the cluster configuration either way. A product that needs a real configurator does not hide it
in a template: a database is deployed by the RDBMS deployer, any other product gets its own monitor
family with its configuration from its moduleset (3.8). Today's app configurator (`app_configurator.go`, #1850) breaks the rule in two
places: the PostgreSQL engine templates (moved by 3.6) and the `php` runtime configurator (moved by
3.8: monitor_php and the PHP moduleset, decided).

Monitoring is a separate axis and is not bound to any deployer or orchestrator: monitor_rdbms
watches an existing MariaDB or PostgreSQL server wherever it runs, on-premise included.

### 3.0 The App: the universal deployment object

Everything in this section is the App's content. An App declares:

| Declaration | MariaDB server (today's database path) | PostgreSQL (today's template) | Proxy (today's proxy path) | PHP app | Valkey app | HTTP / TCP app |
|---|---|---|---|---|---|---|
| Template | the database "template" written in Go (`GenerateDBTemplateMap`) | `postgres/postgres`... | the proxy "template" in Go (`OpenSVCGetProxyTemplateSectionMap`) | its template | its template | its template |
| Moduleset (from its monitor plugin) | `mariadb.svc.mrm.db` (151 rulesets) | `postgres.svc.mrm.db` (2 rulesets, to grow) | `mariadb.svc.mrm.proxy` | `php.svc.mrm.db` | none | none |
| Configs | the configurator's rendering from the DBU plan, preserved variables | the app configurator's rendering (to become the configurator part) | the configuration repman builds from the topology | pool, php.ini from the plan | start-script keys from the plan | its files and keys |
| Sidecars | jobs (tarball, checksum upgrade), engines bundle, xtrabackup bundle | jobs (`postgres_job.sh`) | sensor, config fetch at start | sensor | sensor | sensor, git/S3 init |
| Units | DBU (+ BKU) | DBU (the database plan) | APU | APU | APU | APU |
| Volumes | data, logs, backups | data (WAL, backups to add) | config | template's | template's | template's |
| Topology | single (replicated) or failover (active-passive) | single or failover | single, single failover, (flex: new) | failover, flex | failover | failover, flex |
| Routes | none | none | (TCP routes: new) | HTTP | none | HTTP / TCP |
| Monitor | monitor_rdbms | monitor_rdbms | monitor_proxy | monitor_php | monitor_redis | monitor_http / monitor_tcp |

```go
// App: the universal deployment object (cluster/app.go grows into it).
type App struct {
	Name     string
	Template TemplateRef      // name and version (the template repo commit or a content hash)
	Configs  AppConfigs       // rendered files, start-script keys, preserved overrides (3.9)
	Sidecars []DeploySidecar  // jobs, engines, xtrabackup, sensor, init (3.5)
	Units    ResourcePlan     // DBU / APU / BKU (3.1)
	Volumes  []DeployVolume
	Topology DeployTopology
	Routes   []config.Route

	deployment Deployment // the renderer: rdbms (today's database path), proxy, template; nil = external
	monitor    Monitor    // monitor_rdbms, monitor_proxy, monitor_http, monitor_tcp, product, monitor_cdc
}

// The moduleset belongs to the monitor plugin (decided 02/12): the App gets it by selecting its
// monitor plugin (app-monitor-mode).
type ModulesetOwner interface {
	Moduleset() ModulesetRef // monitor_rdbms: mariadb.svc.mrm.db / postgres.svc.mrm.db by flavor;
	                         // monitor_php: php.svc.mrm.db; monitor_proxy: mariadb.svc.mrm.proxy; product monitors: theirs
}

// The configurator is the monitor plugin's moduleset plus the rendering from the App's plan.
type Configurator interface {
	Render(app *App) (map[string]string, error) // file -> content, overrides applied
	Diff(app *App) (ConfigDiff, error)          // drift: WARN0179 for a database, its state for any app
}

func (app *App) Configurator() Configurator // the MariaDB configurator for mariadb.svc.mrm.db, the PostgreSQL part, PHP...
func (app *App) Check(wg *sync.WaitGroup)  // delegates to app.monitor (4.3)
func (app *App) RunAction(a DeployAction) error { return app.ClusterGroup.RunAction(app, a) } // 4.5

// Today's objects as Apps, wrappers first:
//   ServerMonitor -> its App derived from the cluster's prov-db-* settings; deployment =
//                    rdbmsDeployment (GenerateDBTemplateMap, the K8s and on-premise renderers);
//                    monitor = the ServerMonitor itself (monitor_rdbms).
//   DatabaseProxy -> its App derived from prov-proxy-*; deployment = proxyDeployment; monitor = the proxy.
//   App           -> deployment = templateDeployment; monitor chosen by monitorForApp.
```

The gate of the wrappers is the **identity of the rendered definition**: for every existing server
and proxy, the definition rendered through its App equals, byte for byte, the one rendered today,
on OpenSVC and on Kubernetes. Nothing is reprovisioned, nothing is refreshed by the change.

The rest of this section describes the parts of the App: the units (3.1), why a database's
declarations are richer (3.2), what a plain template declares (3.3), each concern per orchestrator
(3.4), the `Deployment` renderer interface (3.5), PostgreSQL's declarations (3.6), proxies (3.7),
products with a configurator (3.8), the template as configuration (3.9). Where they say "RDBMS
deployer", read "the App's database declarations and their renderer".

### 3.1 What is already common: the units ledger

The ledger is already one: `resource_ledger.go` (DBU, APU and BKU as projections of the same
metal; the plan pot and the over-commit pot; plans win over borrowing; the for-sale room),
`resource_manager.go` (the ratios, `DBUReservation`, `CanGrowBeyondPlan` with
`prov-db-overcommit-pct`), `cluster_plan.go` (plans and floors), `cluster_bku.go` (BKU,
WARN0225), `cluster_apu_billing.go`. What is **not** common is everything that feeds it: the plan
source, the sensor, the cap and the resize driver, written per deployer and per orchestrator.

### 3.2 Why the RDBMS deployer is richer than a template

**Sidecars and init containers**, each tied to the database's release:
- the **jobs sidecar**: the dbjobs tarball delivered by the init container, its upgrade on checksum
  (WARN0147, WARN0325), the backups, reseeds, binlog and log collection it runs (`srv_job*.go`,
  `prov_opensvc_db.go` `container#jobs`, `prov_k8s_jobs_key.go`), and the DBU sensor it carries
  (`srv_dbu.go`);
- the **analytic engines bundle** (`prov_engines_bundle.go`, `ENGINES_BUNDLE.md`): an init container
  of the database's own image fetches the engines its db tags ask for (S3, DuckDB, ColumnStore and
  its CMAPI, TidesDB, RocksDB) for that exact release, with the libraries the image lacks; a failed
  fetch is a state (WARN0369), never a broken server;
- the **xtrabackup bundle** (`prov_xtrabackup_bundle.go`), the same shape for MySQL's physical backup.

**The configurator** (`cluster/configurator/`), a core part of the deployer:
- **memory split from the DBU plan** between InnoDB, ColumnStore, DuckDB, Aria, the threads and the
  file-system cache (`prov-db-memory-shared-pct`, `configurator_engine_mem.go: memoryPctShared`:
  an analytic engine's share counts only when its tag loads it, taken from InnoDB's, InnoDB never
  below 10%), so two engines in one container never OOM it;
- **engines and tags**: the db tags select the rulesets and the bundle's engines (`HaveDBTag`);
- **engine settings**: ColumnStore's (`GetConfigColumnstoreMemory`, `GetConfigColumnstoreUMMemory`,
  its `Columnstore.xml` on its etc volume) and DuckDB's variables (`GetConfigDuckDBMemoryLimit`,
  `GetConfigDuckDBMaxThreads`, its temp directory);
- **the moduleset as the reference**: the collector's rulesets (`share/opensvc/moduleset_mariadb.svc.mrm.db.json`,
  151 rulesets: one per engine, disk option, charset, version...), updated from the back office
  (WARN0168), never hand-edited (T21);
- **preserved variables**: the operator's own values kept over the generated ones
  (`cluster_cnf.go: GetPreservedVarsPath`), checked against the container's memory (WARN0322);
- **the config diff and drift states**: changes to resolve (WARN0177), a server differing from the
  generated config (WARN0179), an immutable parameter changed (WARN0102), the configurator not usable
  (WARN0170);
- **dynamic apply**: a dynamic variable applied live (`GetDatabaseDynamicConfig`); a static one
  asks the cluster for a restart action, whose workflow is the cluster's (section 4.5).

**Volumes and lifecycle integration**: data, logs and backups as separate volumes (`disk#`/`fs#`/
`volume#`, a PVC layout on Kubernetes), DRBD failover for active-passive, the disk live resize, the
release image pinning (`prov_image.go`), the reseed and backup integration (the jobs sidecar, the
backup volume, restic). The rolling restart, upgrade and reprovision are not the deployer's: they
are the cluster's workflow over the deployer's stop/act/start primitives (section 4.5).

A template can carry a container, a volume and a start script. It cannot carry a memory split
between engines, a ruleset reference with preserved variables and drift states, or a release-bound
engines bundle without becoming the RDBMS deployer, written a second time. That is why databases
keep their deployer on every orchestrator, and new MariaDB clusters from templates are **not** a
goal.

### 3.3 What a template describes (the app template deployer)

| Concern | In the template today |
|---|---|
| Topology | `prov-app-ha-topology`: failover, flex |
| Volumes | `deployment.storages` (volumes, git clones, S3 mounts) and `deployment.paths` |
| Units | the APU plan, or the DBU of a stateful app |
| Routes | HTTP and TCP routes, published on the gateway |
| Sidecars | a jobs sidecar, the APU sensor, git and S3 init containers |
| Image | `app_img` |
| Configuration | a start script, config keys, secrets; **no configurator** under the rule above |

### 3.4 Each concern, per orchestrator, with code

| Concern | OpenSVC: app template deployer | OpenSVC: RDBMS and proxy deployers | Kubernetes (today's code) | Proxmox (today's code) | On-premise, localhost |
|---|---|---|---|---|---|
| **Units: plan and caps** | APU or DBU; PG slice keywords (`appPGKeywords`) or docker caps (`OpenSVCGetAppContainerSection`) | `prov-db-*` per node; PG slice or docker run_args (`generateDBTemplateV3`); proxies docker caps | container requests and limits from the database plan (`prov_k8s_db.go: k8sDatabaseMemoryMiB`, `k8sDatabaseDeploymentWithLayout`), proxy requests (`prov_k8s_prx.go`) | none: the VM is the client's (`prov-db-host-vmids`), repman never sizes it | none |
| **Units: live resize** | CPU, memory (`app_resize_dynamic.go: openSVCResizeApp`) | CPU, memory, disk (`cluster_resize_dynamic.go: openSVCResize`, `openSVCResizeCPU`, `openSVCResizeDisk`); none for proxies | in-place Pod resize, memory and CPU (`cluster_resize_k8s.go: k8sResizer`) | none | a client change script (the resize driver's script path) |
| **Units: sensor** | APU `container#sensor` (`cluster_compute_sensor.go`); engine via the jobs sidecar | DBU via the jobs container (`srv_dbu.go`); proxies `container#sensor` | no sensor container in `prov_k8s_*.go`: to add | none | none |
| **Placement** | the app's agents, any count (`OpenSVCGetAppDefaultSection`) | pinned per server; failover nodes for active-passive/ColumnStore (`dbFailoverPlacement`) and a single proxy (`proxyFailoverPlacement`) | pinned: a node selector on the agent's hostname label (`k8sHostnameLabel`) | the VM named per server (`hostVM`) | the host |
| **Topology** | single, **failover** (moving volume), **flex** (n instances) | single, failover (DRBD) for active-passive and a single proxy | one `Deployment` with one replica per server or proxy; no failover beyond the Pod's restart on its node, no multi-replica proxy tier | single; VM power actions (`StopHost`, `StartHost`, `RebootHost`) | single |
| **Volumes** | template storages and paths on OpenSVC pools | `disk#`/`fs#`/`volume#` (loop, LVM, ZFS, pools), DRBD `sync#` | a PVC per server with its StorageClass and layout (`k8sDatabasePVC`, `k8sPVCLayout`), a PVC for a stateful proxy (`k8sProxyPVC`) | the VM's disks, untouched | the host's paths |
| **Routes** | gateway routes HTTP/TCP (`ProvisionAppRoutes`), conflicts, DNS | none | a headless Service for the databases (`k8sEnsureHeadlessService`), a ClusterIP Service per proxy (`k8sProxyService`); no Ingress or Gateway | none | none |
| **Sidecars and jobs** | jobs sidecar (`openSVCAddAppJobsSections`), git/S3 init containers | init container with the jobs tarball, `container#jobs` | init container and the jobs key (`prov_k8s_jobs_key.go`) | jobs over SSH (on-premise embedded) | jobs over SSH |
| **Image** | `app_img` | pinned release (`prov_image.go`) | pull policy (`k8sImagePullPolicy`), proxy images (`k8sProxyImage`) | the guest's packages | the host's packages |
| **Configuration and secrets** | configurator plugins, config keys, OpenSVC secrets | moduleset (collector reference), OpenSVC secrets | a Secret per cluster (`k8sEnsureDatabaseSecret`), proxy config fetched at start (`k8sProxyFetchConfigCmds`) | on-premise scripts | on-premise scripts |
| **Templates (apps)** | yes | - | **no**: `AppOrchestrator` not implemented | no | no |

**Where the database and proxy paths are weaker, on every orchestrator:** placement and topology.

A replicated server is pinned by design (replication is its HA). What no database or proxy path
offers: a load-balanced proxy tier, a failover topology chosen per object rather than per cluster
setting, gateway routes; proxies have no live resize on OpenSVC. On Kubernetes: one replica per
object, Services but no Ingress or Gateway, no sensor container.
**Kubernetes** already implements most of the RDBMS deployer (requests and limits from the plan,
in-place resize, a PVC layout, Services, the jobs init container and key, the engines bundle in an
emptyDir, Secrets); it lacks templates (apps), flex (replicas > 1), routes and the sensor.
**Proxmox** today drives the VM under a database server (power, status) and provisions inside it as
on-premise does. Its implementation is lifecycle first, on existing VMs; VM sizing (units), disks
(volumes) and Proxmox HA (failover) come only if a client asks, through the orchestrator
interface's facets.

### 3.5 The Deployment interface

```go
// Deployment: one per deployed object, orthogonal to its monitor, orchestrator-agnostic.
type Deployment interface {
	DeployKind() string // "rdbms", "proxy", "template", "external"
	Orchestrator() Orchestrator

	Topology() DeployTopology  // single, failover, flex
	Nodes() []string           // candidate agents or hosts, ordered
	Volumes() []DeployVolume   // role (data, logs, backups, app), size, failover-capable
	Sidecars() []DeploySidecar // jobs, analytic engines bundle, sensor, init (git, S3, config fetch)
	Image() string             // pinned release

	// Units: one plan per object, counted once in the ledger (resource_ledger.go).
	Plan() ResourcePlan        // DBU / APU / BKU, with its floor
	Consumed() *ResourceReading
	Resize(target ResourcePlan) (applied bool, err error) // live where the orchestrator can

	Routes() []config.Route    // gateway routes; empty for a server reached on the cluster network
	PublishRoutes() error
	WithdrawRoutes() error

	Provision() error
	Unprovision() error
	Start(node string) error
	Stop(node string) error
	Restart(node, rid string) error
	RefreshDefinition(keepImage bool) error // refresh in place: the rolling restart's first half
	Definition() ([]byte, error)
}

type DeployTopology string

const (
	TopologySingle   DeployTopology = "single"   // one instance pinned to one node
	TopologyFailover DeployTopology = "failover" // one instance, moves with its volume
	TopologyFlex     DeployTopology = "flex"     // n instances, load-balanced
)

// DeploySidecar: a container beside or before the main one.
type DeploySidecar struct {
	Kind    string // "jobs", "engines", "xtrabackup", "sensor", "init-git", "init-s3", "config-fetch"
	Image   string // the database's own image for "engines" (its exact release)
	Upgrade string // how it is upgraded: "checksum" (the dbjobs tarball), "release", "none"
}

// Configured: the capability of a deployment with a configurator (the RDBMS deployer only,
// by the rule: an app template has none). Asked by type assertion, like the monitor
// capabilities.
type Configured interface {
	Configurator() DeployConfigurator
}

type DeployConfigurator interface {
	Reference() string                   // the moduleset (collector rulesets) it renders
	Tags() []string                      // db tags: rulesets and engines
	MemorySplit() map[string]int         // engine -> MB, from the DBU plan (InnoDB, ColumnStore, DuckDB, Aria, fscache...)
	Render() (map[string]string, error)  // file path -> content, preserved variables applied
	Diff() (ConfigDiff, error)           // generated vs running: WARN0177 / WARN0179
	ApplyDynamic() error                 // live variables now; a static change asks the cluster for a restart (4.5)
}

// Each orchestrator renders a deployment with its primitives (a facet of the Orchestrator of
// ORCHESTRATOR_INTERFACE.md), and says per concern what it supports, never silently degraded.
type DeploymentRenderer interface {
	Render(d Deployment) ([]byte, error) // OpenSVC sections, Kubernetes objects, on-premise scripts
	Apply(d Deployment, def []byte) error
	ResizeLive(d Deployment, target ResourcePlan) (bool, error)
	Supports(c DeployConcern) bool       // flex, failover, routes, live resize, sensor, sidecar kind...
}

// The deployers: adapters over today's code first, no behaviour change.
type rdbmsDeployment struct{ c *Cluster; s *ServerMonitor }      // + Configured; DatabaseOrchestrator of each backend
type proxyDeployment struct{ c *Cluster; p DatabaseProxy }       // ProxyOrchestrator of each backend
type templateDeployment struct{ c *Cluster; a *App }             // AppOrchestrator (OpenSVC today)
```

The ledger, the plan gate (`CanGrowBeyondPlan`), the rolling restart and the billing then ask the
`Deployment`, not the object type nor the orchestrator name.

### 3.6 PostgreSQL: the target is the RDBMS deployer

**With the App (3.0):** a PostgreSQL member is already an App; the target is that its App declares
what a database declares (the jobs and analytic sidecars, the data/WAL/backup volumes), and its
monitor plugin, monitor_rdbms, brings the PostgreSQL moduleset and configurator part, grown for it, rendered on every orchestrator. Its deployment is never moved: its
declarations grow. The pieces and costs below are the same.

PostgreSQL is a database: it needs a jobs sidecar (it already has one, built for the template:
`postgres_job.sh`, `checkPostgresJobsVersion`), its own analytic extensions as a release-bound
sidecar (the engines bundle's shape), a configurator, data/WAL/backup volumes, the rolling restart,
the reseed and backup integration. Today it gets the parts through twenty bridges between an app
and a server (section 2.3). The target is **a PostgreSQL branch of the RDBMS deployer**, with the
template kept only for the members deployed so far.

**Its configurator part.** What exists: the app configurator renders the engine's moduleset
(`share/opensvc/moduleset_postgres.svc.mrm.db.json`) with tokens computed from the plan's memory,
cores and iops (`app_configurator.go: AppConfiguratorScript`, the database plan for an engine
server). That moduleset has **two rulesets** (`postgres.svc.mrm.db.cnf`, `.cnf.generic`: the
generic `postgresql.conf` sizing), against 151 for MariaDB; only unfiltered rulesets are rendered
(no tags). What a PostgreSQL configurator in `cluster/configurator/` needs:
- the memory split from the DBU plan (`shared_buffers`, `effective_cache_size`, `work_mem`,
  `maintenance_work_mem`, `max_connections`, `wal_buffers`), and an analytic extension's share
  taken from it as DuckDB's is taken from InnoDB's;
- tags and their rulesets, starting with the **analytic ruleset**, the gap today: no ruleset loads
  or sizes an analytic extension, none exists in the collector;
- preserved variables (the operator's `ALTER SYSTEM` values), the diff against `pg_settings`
  through `dbhelper` (T1/T23), WARN0177/WARN0179 on PostgreSQL servers;
- dynamic apply by `pg_settings.context`: a reload for `sighup`/`user`; a `postmaster` setting asks
  the cluster for a restart action (its rdbms workflow, section 4.5).

**Cost**, each piece reusing what exists:

| Piece | Exists | Work | Size |
|---|---|---|---|
| OpenSVC service of a PostgreSQL server (`GenerateDBTemplateMap` branch: the PostgreSQL image, `postgres_start.sh`, the jobs container with `postgres_job.sh`, data/WAL/backup volumes, the sensor) | the scripts, the jobs upgrade, the moduleset | the branch | M |
| Kubernetes (`k8sDatabaseDeploymentWithLayout` branch) | the database Deployment, PVC layout, jobs init | the branch | M |
| Configurator part (above) | the two-ruleset moduleset, the app configurator's rendering | the PostgreSQL configurator, the analytic ruleset on the collector (T21), diff and dynamic apply | M-L |
| Replication bootstrap (stream, logical) | done today by the `-standby` and `-peer` templates | the `repl-postgresql-postgresql` plugin's `Bootstrap` (REPLICATION_INTERFACE) | M |
| Analytic extensions sidecar | the engines bundle's shape | a PostgreSQL bundle fetching the extensions for the image's release | M |
| Marketplace builder (`server_cloud18_infra.go: postgresMemberTemplate`) | template names | new PostgreSQL clusters on `prov-db-*` | S |
| T13 gate | PostgreSQL stream regtests | stream and logical, on OpenSVC and Kubernetes | L |

Several weeks in all, the configurator and the regtests being the largest part. **Existing members
deployed from templates are not moved** (no reprovision): the template deployer and its bridges stay
for them, and step 1 (one monitor) applies to them now. A member moves only when its operator
reprovisions it in a window of their choosing. **Recommendation**: yes as the target, built after
the Deployment interface adapters, before any proxy-from-template work, for new PostgreSQL clusters.

### 3.7 Proxies from a template (candidate)

A proxy is stateless (its configuration is fetched from repman at every start, on OpenSVC and on
Kubernetes alike) and needs no configurator under the rule (repman builds its configuration from the
topology): no volume roles, no jobs, no moduleset. From a template it gains the flex topology
(load-balanced instances) and routes, which the proxy deployer lacks. Size: S to M per proxy type
and orchestrator, plus the proxy regtests. Only new proxies; existing ones keep the proxy deployer.

### 3.8 Products with configuration: their own monitor and their moduleset (PHP first)

**Decided (Stéphane, 02/12): no exception for PHP.** The general rule:

- **any product that needs a configurator gets its own monitor family, which declares its
  moduleset** (its rulesets on the collector, exported to `share/opensvc/` per T21), the way
  monitor_rdbms declares the database moduleset and its 151 rulesets; an App gets the moduleset by
  selecting that monitor plugin (`app-monitor-mode = "php"`), never by declaring it itself;
- **no configurator hidden in an app template**: simple sizing rules may live in the template,
  which is configuration (3.9); a product with real configuration needs is a product family, with its
  monitor plus its moduleset.

**PHP today.** The app configurator (`app_configurator.go`, #1850) renders the engine's moduleset
when a template sets `prov-app-configurator = "php"`. The moduleset exists:
`share/opensvc/moduleset_php.svc.mrm.db.json`, rulesets `php.svc.mrm.db.cnf` and
`php.svc.mrm.db.cnf.generic`, variables `php_fpm_pool_sizing` and `php_ini_sizing`. But the sizing is
computed in Go, not in the rulesets: `appConfiguratorSizing` derives from the APU plan the opcache
memory (memory/16 in [64, 256] MB), the php-fpm pool (`pm.max_children` = pool/64 MB in
[2, 8 x cores], min, max and start spare servers) and `memory_limit`, as `%%ENV:SVC_CONF_ENV_PHP_*%%`
tokens. The live resize re-runs the configurator script in `container#app` then sends USR2 to the
php-fpm master through the template's `APP_RELOAD_COMMAND` (`app_resize_dynamic.go`). No monitor
looks inside PHP: the app is probed by its routes or by `port`.

| Today | Target |
|---|---|
| `appConfiguratorSizing` PHP tokens (Go formulas) | the **PHP moduleset**: the formulas as ruleset variables on the collector (pool sizing from the plan's memory and cores, opcache, `memory_limit`), `php.ini` and the pool file rendered from them; Go only passes the plan (memory, cores) |
| `prov-app-configurator = "php"` in the template | the template names its product (`app-monitor-mode = "php"`), the configuration comes with the product |
| the reload task (`APP_RELOAD_COMMAND`, USR2) | a deployment primitive (`Act: apply-config`), the cluster's default workflow around it (4.5) |
| route or port probe | **monitor_php**: **ping** the php-fpm status page (`pm.status_path`, its `ping.path`); **collect** the pool (active, idle and total processes, `listen queue`, `max children reached`, accepted connections), opcache (`opcache_get_status`: memory used and wasted, hit rate, cached scripts, restarts), slow requests (`slow requests` counter, the slowlog when exposed); **die** when the status page does not answer within the timeout, with the fail count and its states |
| none | states (T3): `max children reached` rising (workload, WARN), opcache full or restarting (config, WARN), listen queue growing (workload, WARN), slow requests rising (workload); the HTTP routes keep being checked by the same monitor (monitor_php embeds monitor_http's route checks) |

**Other app templates with configuration logic** (the catalogue lives outside this repository; to
inventory there): they keep their sizing in their template once the template is configuration
(3.9), and take the monitor family + moduleset path only if their rules grow into a configurator:
- **Valkey / Redis**: `maxmemory`, the eviction policy and persistence from the plan (APPERR017 says
  when `maxmemory` is missing); monitor_redis exists;
- **Memcached**: the memory (`-m`) and connections from the plan; monitor_memcached exists;
- **Manticore**: `searchd` memory and its RT index settings; monitor_manticore exists;
- any template whose start script or `APP_RELOAD_COMMAND` writes configuration from the plan.

### 3.9 The app template is configuration

**Refined (Stéphane, 02/12):** a product's configuration can live in its **app template** (start
script keys, config files the template renders from the plan) or in its **moduleset**. Either way
**the template is configuration**, with the same guarantees as the cluster configuration. A product
whose sizing is simple rules over the plan (Valkey's `maxmemory`, Memcached's `-m`) may keep it in
its template, **if** the template meets these guarantees; a product that needs a real configurator
(engines sharing memory, tags, many rulesets: PHP's pool and opcache, the databases) takes the
monitor family + moduleset path (3.8, 3.2).

| Guarantee (cluster config has it) | App templates today | Missing |
|---|---|---|
| **Versioned and tracked** in the config repo, written only through the save path (T25) | the app's config is `<cluster>/apps/<app>.toml`, written by `cluster_app.go: SaveApp`; `SaveCallBack` calls `SaveAppConfigs` (good), but `SaveApp` is also called directly from `ClearAppProvisioned` (`cluster.go`), `app_api_token.go`, `cluster_app_import.go`, `sync_s3_provider.go` and the API (`api_app.go`); **`PushConfigToGit` stages `<cluster>/*.toml` only, not `<cluster>/apps/*.toml`**. The templates themselves live in `.templates/apps` (global and per cluster, editable local copies) and `.templates/repos/apps` (a pull-only cache of `prov-app-template-repo`), none staged | stage `apps/*.toml` and the cluster's local templates in the config repo; every app write through `SaveCallBack` only (the other callers set state and call `Save()`); the app records **which template version** it was rendered from (the template repo commit or a content hash): today it records the template name only (`ProvAppTemplate`; `AppConfigVersion` is a schema migration marker, not a template version) |
| **Per-key overrides**, like preserved variables | a field-level split in the reset: template-owned fields overwritten, identity fields preserved (`api_app.go: applyTemplateOwnedProjection`); the app settings API changes keys, but nothing remembers that a key was overridden on purpose | an override list per app (key, value, who, when), kept over a template refresh and shown as overridden, the preserved-variables model applied to template keys |
| **Drift detection** as a state | `RefreshAppTemplateMD5` compares the rendered service definition with the orchestrator's (APPERR012); the reset has an impact preview (`handlerMuxAppResetFromTemplatePreview`, `buildTemplateProjectionImpact`), on demand only | a state when the app's rendered config differs from its template's current version (a new template commit, a local edit), the counterpart of WARN0179, with the diff; checked on the template's refresh, never per tick (T17) |
| **Changes applied through the cluster's action workflow** | the reset from template rewrites the app config; the change reaches the service by a refresh or reprovision the operator runs; the live resize has its reload task (`APP_RELOAD_COMMAND`) | "apply config" as the deployment primitive (`Act: apply-config`), run by the cluster's workflow over the app's instances (4.5): stop, apply, start, node by node, or the reload when the template declares one |
| **Visible and editable in the GUI, with history** | the templates API and GUI (`/api/clusters/{cluster}/templates/apps`, local copies, reset and its preview) | the history: the config repo's log of the app's file and of its template (once staged), shown per app with the diff between versions; the override list and the drift state on the app page |

So the four missing pieces are: **the app files and the local templates in the config repo with
the template version recorded**, **per-key overrides**, **a drift state against the template's
version**, and **apply-config through the cluster workflow**; the GUI history follows from the first.

---

## 4. Monitoring: one interface, families as plugins

### 4.1 The rule

- Every deployed thing has **exactly one monitor**, chosen by its **family** (what it is), never by
  how it was deployed.
- A monitor **pings, collects and dies**; the **cluster** decides and orchestrates; the
  **deployment** acts (section 4.6).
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
| monitor_php | a PHP application (php-fpm), its configuration from the PHP moduleset | the php-fpm status page; its routes as monitor_http | Routes |
| monitor_redis, monitor_memcached, monitor_manticore | product apps | the `AppProductMonitor` plugins | Replicator (the CDC links into them) |
| monitor_cdc | a CDC link | `CDCLink` | Replicator |

### 4.3 The Go shape

```go
// Deployment: section 3.5.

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

// Which monitor an app gets (decided 02/12: the option is app-monitor-mode, extended with rdbms,
// proxy, php; implied rdbms for a database engine app), decided at registration and on a mode change:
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

// Deployments: the deployers of section 3.5.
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

### 4.5 Actions: the deployment gives the primitives, the cluster owns the workflow

Lifecycle actions are delegated like the check, but **upward, to the cluster**. Rolling is neither
a configurator nor a deployer feature, nor a per-object monitor's: it is the cluster's workflow
across its members.

- The **deployment** (any deployer, any orchestrator) provides three primitives per instance:
  `Stop`, `Act(action)` (apply a configuration, upgrade the image, resize, refresh the definition,
  reprovision...) and `Start`.
- The **app or server passes the action up to its cluster** (the `Cluster` object, the cluster
  monitor), which orchestrates the workflow across its members: the order of the replicas, the
  switchover, the old master last; for apps, their placement across nodes (one node at a time, a
  flex app keeping instances up while another restarts).
- The **per-object monitor** (monitor_rdbms, monitor_http, monitor_tcp, a product plugin) supplies
  the facts the cluster needs: role, health, whether it can be switched over, whether it has rejoined.
  It decides no order.
- The workflow is **selected by the cluster's topology and family**: a replicated database cluster
  gets the rolling workflow with a switchover; an active-passive one stop, act, start on its single
  server (its volume moves, no switchover); apps the default, node by node; a product family may add
  steps (a Redis `BGSAVE` before a restart, for example).
- So a PostgreSQL app deployed from a template, being a server of a replicated PostgreSQL cluster,
  gets that cluster's rdbms workflow: its restart, upgrade or resize is rolling with a switchover,
  never the app's plain restart.

```go
// The deployment's primitives (part of Deployment, section 3.5).
type DeployAction struct {
	Kind string // "restart", "apply-config", "upgrade", "resize", "refresh-definition", "reprovision"
	Args map[string]string
}

type ActionPrimitives interface {
	Stop() error
	Act(a DeployAction) error // the action itself, the instance stopped (or live when the action allows)
	Start() error
}

// The facts a member's monitor gives the cluster (monitor_rdbms answers from the topology,
// an app monitor from its state).
type ActionFacts interface {
	Role() string          // primary, replica, standalone, "" (Monitor.Role)
	IsHealthy() bool       // running, not suspect, not in maintenance
	CanSwitchover() bool   // a valid switchover target (monitor_rdbms: the election's checks)
	HasRejoined() bool     // back in the topology after a start (monitor_rdbms: replication running)
}

// A member as the workflow sees it: its facts (monitor) and its primitives (deployment).
type ActionMember struct {
	Facts ActionFacts
	Do    ActionPrimitives
	Node  string
}

// The cluster-level workflow hook.
type ClusterWorkflow interface {
	Run(members []ActionMember, a DeployAction) error
}

// The cluster selects it by its topology and family.
func (cluster *Cluster) workflowFor(family string) ClusterWorkflow {
	switch {
	case family == "rdbms" && cluster.isReplicatedTopology():
		return rollingSwitchoverWorkflow{cluster} // replicas, switchover, old master last
	case family == "rdbms": // active-passive, standalone
		return defaultWorkflow{}
	default: // apps, product apps, proxies: node by node
		return defaultWorkflow{}
	}
}

// defaultWorkflow: stop, act, start, one member after the other, waiting for its health.
type defaultWorkflow struct{}

func (defaultWorkflow) Run(members []ActionMember, a DeployAction) error {
	for _, m := range members {
		if err := m.Do.Stop(); err != nil {
			return err
		}
		if err := m.Do.Act(a); err != nil {
			return err // left stopped, with a state saying why
		}
		if err := m.Do.Start(); err != nil {
			return err
		}
	}
	return nil
}

// rollingSwitchoverWorkflow: each replica stopped, acted on, started, its rejoin awaited
// (HasRejoined); then a switchover to a member that CanSwitchover; then the old master.
type rollingSwitchoverWorkflow struct{ cluster *Cluster }

// An action asked on one object goes up to its cluster.
func (app *App) RunAction(a DeployAction) error {
	return app.ClusterGroup.RunAction(app.monitorFamily(), a)
}
```

**Today's code, already at cluster level, mapped onto it:**

| Today | Workflow (cluster) | Facts (per-object monitor) | Primitives (deployment) |
|---|---|---|---|
| `cluster_roll.go: RollingRestart` (scheduled by `GetRollingRestartFunction`, `SetSchedulerRollingRestart`) | the loop over `cluster.slaves`, the binlog backup wait, the rejoin wait, `SwitchOver`, then the old master (`rollingRestartMasterInPlace` for the in-place case) | the master, the slaves, their state and rejoin (monitor_rdbms) | `StopDatabaseService`, act = refresh the definition (`OpenSVCUpdateDatabaseTemplate` / `RefreshDatabaseServiceDefinition`), `StartDatabaseService`; on Kubernetes stop = scale to zero, act = patch the pod template, start = scale up |
| `cluster_roll.go: RollingReprov` | the same order, the switchover between replicas and master | the same | act = `UnprovisionDatabaseService` + `ProvisionDatabaseService` (destroys the data: the reseed follows) |
| `cluster_roll.go: RollingUpgrade`, `rollingUpgradeOnPremise`, `rollingUpgradeStopUpdateStart`; the host step `cluster_roll_host.go: rollingUpgradeHostStep` | the same order | the same | act = pin the release and refresh the definition (`OpenSVCUpdateDatabaseServiceConfig`), the on-premise upgrade script, or the VM reboot (Proxmox) |
| `cluster_roll.go: RollingJobsUpgrade` | the same order | the same | act = the jobs script upgrade |
| `cluster_roll_plan.go` (a plan resize applied by restart) | the same order | the same | act = the plan's caps in the definition |
| `cluster_actions.go: Switchover`, `cluster.go: SwitchOver`, `cluster_fail.go: MasterFailover` | a step of the rolling workflow | the election's facts (candidate, positions) | none (a topology action, not a deployment one) |
| an app's restart (`prov_opensvc_app.go: OpenSVCRestartAppService`, per node) | the default workflow, node by node | the app's monitor state | `RestartAppService` split into stop, act, start |

The rolling code stays where it is, in the cluster: it becomes the rolling workflow's `Run`, the
facts it reads (`cluster.slaves`, the master, the rejoin) come from the members' monitors, and the
calls it makes on services become the deployment primitives. The configurator, on its side, renders
and diffs; a static change it finds asks the cluster for a restart action.

### 4.6 Three layers: object monitor (ping, collect, die), cluster monitor, deployment

- **An object monitor** (monitor_rdbms, monitor_http, monitor_tcp, the product plugins,
  monitor_cdc) does three things only: **ping** (is it alive?), **collect** (status, variables,
  replication rows, metrics, findings) and **die** (declare itself suspect then failed, with its fail
  count and its states). It orchestrates nothing.
- **The cluster monitor** (the `Cluster` object) owns the intelligence: the topology, the election,
  failover and switchover, the rejoin and reseed decisions, the rolling restart, upgrade and
  reprovision workflows, the delegation of actions across members (4.5), and placement.
- **The deployment layer** provides the primitives (stop, act, start, provision, resize, sidecars,
  configurator rendering), section 3.
- The **replication plugin** (REPLICATION_INTERFACE) provides the link verbs (start and stop of
  copy and apply, change source, reset positions, bootstrap) that the cluster calls; a monitor only
  reads the links.

**Today's `ServerMonitor` against "ping, collect, die".** Its `Ping` and `Refresh` (`srv.go`) do
ping, collect (`dbhelper` reads, `CheckVersion`, `CheckBinaryLogs`, `GetPFSQueries`, the `Has*`
and `Check*` findings) and die (`stateSuspect`, `stateFailed`, the fail count) as they should. What
in it is really cluster or deployment logic, **listed, not moved now** (the 3.1 backports touch these
files; each move is its own step with the MONITOR_PLUGIN step-1 regtest gate):

| In ServerMonitor today | What it really is | Belongs to |
|---|---|---|
| The auto-rejoin trigger in `Ping` (`srv.go`: `go server.ReplicationLink().Rejoin()` when a server comes back, `rejoinSlave` after a Suspect replica, the gates on `Autorejoin`, `IsActive`, split brain, staging, designated master) | the decision to rejoin a member | cluster monitor |
| The read-only fencing in `Ping` (`SetReadOnly` on a non-master, on a standby under arbitration) | a topology decision | cluster monitor |
| The rejoin workflows (`srv_rejoin.go`: `RejoinLoop`, `rejoinWithMethod`, `RejoinMasterSST`, `RejoinDirectDump`, `RejoinLogicalBackupPick`, `RejoinPreviousSnapshot`, `RejoinScript`; `srv_rejoin_flashback_drop.go`, `srv_rejoin_guard.go`) | a workflow across members (the old master, the new one, the method, the flashback) | cluster monitor (the workflow), replication plugin (the link verbs), deployment (a reseed's stop/act/start) |
| The reseed and its source choice (`JobReseed*`, `JobReseedMyLoaderFromParent`, `ReseedPointInTime`, `ReseedMasterSST`, `ReseedFailedSince`) | which backup, which source, which member: a cluster decision; the transfer and load: the jobs sidecar | cluster monitor (decision), deployment (jobs sidecar primitive) |
| The backup jobs (`JobBackup*`) and their scheduling | the schedule and the choice of member are the cluster's; the run is the jobs sidecar's | cluster monitor (schedule), deployment (run) |
| `SetEventScheduler(true)` on the master in `Refresh` | a role-driven action after a role change | cluster monitor (a step of failover and switchover) |
| `SetMaster`, `ChangeMasterTo`, `SetReplicationChannel`, `SetReadWrite` | link and role verbs | replication plugin verbs, called by the cluster |
| `ApplyOpenSVCPGCapIfPending` in `Refresh` (`cluster_resize_dynamic.go`) | applying a resource cap on the orchestrator | deployment (resize primitive) |
| `JobsCheckStates`, `JobsCheckRunning`, the jobs script upgrade (`checkPostgresJobsVersion`, WARN0147) | the jobs sidecar's state | deployment (a deployment check feeding the server's states) |
| `checkPreservedMemoryFitsContainer` (WARN0322), `CheckDBConfigPath`, `SetConfigRefreshCookie`, `srv_cnf*.go` | configurator rendering and drift | deployment (the configurator, a deployment check) |
| `srv_reprov.go` (reprovision cookies, `ReprovCookieReasons`) | a deployment's pending action | deployment |
| `CheckDisks` | a finding on the volume | collect (stays), its resize remedy the deployment's |

The same reading applies to the other families: an app's route publishing and gateway conflicts
are deployment checks (section 4.1), its restart the cluster's default workflow (4.5); a proxy's
backend weights and maintenance (`prx_janitor.go`, `SetMaintenanceHaproxy`) are the cluster's
routing decisions applied through the proxy's capability.

### 4.7 Two monitoring loops today; one scheduler in the target

**The maintainer (02/12): "that's the problem, we have 2 monitor loops."** Verified on `release/4.0.1`:

| Loop | Where | What it checks | Cadence | Waited by the tick? |
|---|---|---|---|---|
| **1. The cluster tick** | `cluster.go`: the run loop sleeps `monitoring-ticker` seconds (default 2) between ticks; `tickBody` | servers: `cluster_topo.go: TopologyDiscover` starts one goroutine per server (`go server.Ping(wg)`, ignored servers first), waits for all; each connect bounded by the cluster `timeout` (`srv_get.go: connectBounded`). Proxies: `prx.go: refreshProxies`, **one** goroutine refreshing the proxies **one after the other** (`pr.Refresh()`), in the same wait group. Then the failover detection, the states, `IsFailable`, `refreshExternalReplicas` (the CDC link rows) | every tick | yes (servers and proxies) |
| **2. The app batch** | launched by each tick (`trackTickGoroutine(maybeRefreshAppsAsync)`), `cluster_app.go: maybeRefreshAppsAsync` | one goroutine per app, `App.Refresh` → `GetMonitoringStatus` (routes, no-route probe, product plugins: `app_chk_ping.go: probeNoRoute`); each check on its **own interval** (`app_chk_interval.go`: `app-monitor-interval`, a route's `monitor.interval`, 0 = 60 s), bounded by `timeout` | started every tick, but single-flight (`appRefreshInProgress`: a tick that finds a batch still running skips, `AppRefreshSkippedCount`); a check runs only when its interval is due | no: the tick waits **at most** `appRefreshTickWait` (timeout + 1 s) after its own work, then goes on; the batch may outlive the tick |
| Others | `monitor_cdc_remote.go` (the remote repman read, background, at most every 30 s per remote, `cdcRemoteEvery`); `ScrapeComputeSensors` (every 10 ticks, not waited); `RefreshAllAppTemplateMD5` (a tracked goroutine) | CDC remote state; APU sensors; app definition drift | their own | no |

**Where they share state, lock, or disagree:**
- **Disagreement**: an engine server (PostgreSQL from a template) is checked by loop 1 each tick and by
  loop 2 on the app's interval (60 s by default): for up to an interval, the server is Failed while
  its app is Running, or the reverse; each raises its own alert (section 2.3).
- **Published state**: loop 2's results are published at the end of a batch
  (`publishedAppErrStates`, one atomic store) and emitted by the tick (`EmitAppErrors`,
  `refreshMonitoredApps`): what the tick shows of an app is the last *completed* batch, possibly
  several ticks old (APPERR007 when it is stale).
- **Locks**: `TopologyDiscover` holds `cluster.Lock()` for the whole ping phase of the servers (each
  ping bounded by `timeout`); the app batch takes `cluster.Lock()` for its snapshots
  (`maybeRefreshAppsAsync`, `appsSnapshot`, `GetAppsSubstitutionJSon`), so a batch still running from
  an earlier tick waits behind the server ping phase, and the reverse for its short sections.
- **Proxies**: refreshed sequentially inside the waited group: one slow proxy delays the others and
  the end of the server phase of the tick.

**Target: one scheduler, the cluster tick.** Each tick walks every member, servers, proxies, apps and
CDC links, and calls its object monitor: ping, collect, die. The cluster decides HA, workflows and
alerts from what the monitors return. The app never schedules monitoring: it only describes the
deployment. A member's check interval (`app-monitor-interval`, a route's interval) stays a property
of its monitor, read by the tick ("due this tick or not"), never a loop of its own.

**An app's ping is a subscription to the cluster monitor** (the maintainer, 02/12):
- on create or load, a member registers with its cluster: its monitor plugin, its interval, its
  deadline;
- the cluster tick is the only scheduler: it calls the subscriptions that are due, one goroutine per
  member, each with its deadline;
- the result is published to the member (its state, its GUI row) and to the cluster (HA, alerts,
  workflows);
- removing the member unsubscribes it;
- an `rdbms`-mode app registers no ping of its own: it subscribes to its server's result (the
  server's subscription is the database server's, checked once).

```go
// Naming (T19): no monitor subscription exists yet; the nearest pair in the tree is
// RegisterBackup / UnregisterBackup (backup_discovery_register.go), a different concept (a record),
// so the maintainer's word is used: Subscribe / Unsubscribe.
type MonitorSubscription struct {
	Member   string        // the member's id (server, proxy, app, CDC link)
	Monitor  Monitor       // its object monitor: ping, collect, die
	Interval time.Duration // 0 = every tick (servers); an app's app-monitor-interval
	Deadline time.Duration // the cluster timeout by default
	Source   string        // for an rdbms-mode app: the server whose result it takes; no ping of its own
}

func (cluster *Cluster) Subscribe(s MonitorSubscription) error // on create or load
func (cluster *Cluster) Unsubscribe(member string)             // on removal

// The tick: snapshot the due subscriptions under the lock, run them without it, one goroutine each
// with its deadline (over it = a failed ping), then publish: servers first and the failover
// detection, then the others; each result to its member and to the cluster. A subscription with a
// Source is fed the source's result, never pinged.
func (cluster *Cluster) runDueSubscriptions(tick int64)
```

**F2 guard (the perpetual-monitoring invariant):** a slow or hung member, an app above all, must
never stall the monitoring of the database servers:
- one goroutine per member, each with a deadline (the cluster `timeout`): what `TopologyDiscover`
  already does for servers (`go server.Ping(wg)`, `connectBounded`), reused for every member (T2);
  proxies leave their sequential loop for the same fan-out;
- no lock held across a ping: the member list is snapshotted under the lock, the pings run without
  it, the results are applied under it (the pattern of `maybeRefreshAppsAsync`'s snapshot, applied to
  the server phase, which today holds `cluster.Lock()` across the pings);
- a member over its deadline is a **failed ping**, counted towards its fail count, not waited for:
  the tick never waits beyond the deadline (the bound `appRefreshTickWait` gives apps today, applied
  to every member), and a member whose previous check is still running is skipped and counted
  (`AppRefreshSkippedCount`'s single-flight, per member);
- the database servers' results are applied and the failover detection runs first; the other
  members' results are applied after, never in front of a failover decision (as today).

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
  its PostgreSQL branch: not needed, a PostgreSQL template rendered by another orchestrator's implementation of the layer does the same.

### (C) Deployment chosen per object, one monitor by family

- **Cost**: small first step; the monitor work is the plan already decided in `MONITOR_PLUGIN.md`
  (steps 3 and 4), with the deployment named on the way.
- **Risk to paying clients**: none until the proxies move behind `Monitor` (MONITOR_PLUGIN step 3),
  which keeps that plan's gates. No object ever changes deployment path, so nothing is
  reprovisioned. The engine-app code also exists on the 3.1 line (`app_engine_member.go`,
  `app_random_password.go` on `develop`); step 1 is a candidate backport only if a 3.1 user runs
  PostgreSQL from templates.
- **PostgreSQL now**: unblocked by step 1.

(C)'s weakness, from section 3: units, placement and topologies stay written three times, and
new databases and proxies keep the weaker placement of their paths.

### (D) One App object, any monitor attached (recommended)

(D) refined into one object: the `Deployment` interface of the earlier (D) is the App's renderer;
the "RDBMS deployer", the proxy deployer and the app template are one App with richer or poorer
declarations (section 3.0).

- **Cost**: the monitor steps unchanged; the template as configuration (3.9, M); the App wrappers for
  servers and proxies (M, most of it the byte-identity gate); PostgreSQL's declarations (3.6: several
  weeks, the configurator part and the regtests the largest part); monitor_php and its moduleset (M);
  new flex proxies as a candidate (S-M per type and orchestrator).
- **Risk to paying clients**: none. Their servers and proxies get an App wrapper whose rendered
  definition is byte-identical to today's (the gate of step 4): no reprovision, no refresh caused by
  the change; each step touching the database path keeps the regtest gates. 3.1 backports: the
  provisioning files stay in place while the wrappers call them.
- **PostgreSQL now**: unblocked by step 1; its target is richer declarations on the App it already is.

**Migration steps of (D)**, each building, its unit tests green, and the gate named:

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
   server's (same service) and go up to the cluster's rdbms workflow (section 4.5). Product, HTTP and TCP apps are unchanged in this step: the product path
   already delegates (section 4.4); the HTTP and TCP checks become their own monitor types in step 3.
   Unit tests: an engine app with its server down gives the server state and one ALERT, its app state
   equals the server's; a deployment check (APPERR012) still opens on it. Gate: the PostgreSQL
   stream regtests on a dev instance (failover, switchover, rejoin) and a stopped member giving one
   ALERT. No MariaDB code path touched.
2. **The template is configuration** (section 3.9): `apps/*.toml` and the cluster's local templates
   staged in the config repo, every app write through `SaveCallBack` (T25), the template version
   recorded on the App, per-key overrides kept over a refresh, a drift state against the template's
   version, history and overrides in the GUI. Gate: the save path and staging unit tests, the config
   sync between two peers, a template change on a dev instance raising then clearing the drift state.
3. **monitor_http and monitor_tcp** (MONITOR_PLUGIN step 4): the App's check code moves into the
   family types embedding `MonitorBase`, `monitorForApp` choosing. App JSON keeps its field names.
4. **The App wrappers for servers and proxies** (section 3.0), with the `Deployment` interface
   (3.5) and the cluster's action workflow (4.5): every `ServerMonitor` and `DatabaseProxy` gets its
   App, derived at load from the cluster configuration, read-only and never written (decided), its deployment today's database or proxy
   renderer, its monitor the object itself; the ledger feed, live resize, plan gate, rolling workflows
   and billing ask the App. The twenty engine-app bridges disappear (a PostgreSQL member is one App
   with monitor_rdbms). Gate: the rendered definitions byte-identical for every existing server and
   proxy (OpenSVC, Kubernetes), the orchestrator matrix test, the MONITOR_PLUGIN step-1 regtests.
5. **monitor_proxy** (MONITOR_PLUGIN step 3), one proxy type at a time, its regtest gate.
6. **PostgreSQL's declarations** (section 3.6): monitor_rdbms's `postgres` moduleset grown on the collector with
   the analytic ruleset (T21), the PostgreSQL configurator part (memory split, tags, overrides, diff,
   dynamic apply), the jobs and analytic sidecars, data/WAL/backup volumes, the replication bootstrap
   in the `repl-postgresql-postgresql` plugin, rendered on OpenSVC and Kubernetes. Existing members
   keep their definition until their operator applies the new declarations. Gate: PostgreSQL stream
   and logical regtests on OpenSVC and Kubernetes.
7. **monitor_php and the PHP moduleset** (section 3.8): the Go sizing of `appConfiguratorSizing`
   moved into the PHP moduleset's rulesets on the collector, monitor_php (php-fpm status, pool,
   opcache, slow requests) embedding monitor_http's route checks, the reload as the `apply-config`
   primitive. Gate: unit tests on recorded status pages, a PHP app resized live on a dev instance.
7a. **One monitoring scheduler: the cluster tick** (section 4.7), after the derived Apps (v4) and
   before persisting them: the app batch stops being a loop of its own; every member subscribes to
   the cluster monitor on create or load (`cluster.Subscribe`: its monitor plugin, interval, deadline;
   `Unsubscribe` on removal; an `rdbms`-mode app takes its server's result); each tick calls the due
   subscriptions, servers, proxies, apps and CDC links, each member's object monitor in its own goroutine with the
   cluster `timeout` as deadline (the `TopologyDiscover` fan-out reused, proxies included), member
   intervals read as "due or not", no lock held across a ping, a member over its deadline counted as
   a failed ping, servers applied and failover detection first. Gate: the failover regtests
   (`testFailoverNoRplChecksNoSemiSync`, `testSwitchover2TimesReplicationOkNoSemiSyncNoRplCheck`)
   with their timing unchanged, and the same failover with an app that hangs on purpose (a route that
   never answers, a product port that accepts and never replies): the failover is not delayed.
7b. **Persisted Apps** (later, once the v4 derived Apps are proven on a dev instance and the marketplace):
   each server's and proxy's App written in `[[saved-<cluster>.apps]]` through the save path (T25);
   `/etc` settings stay immutable (T16); on-premise clients keep their `/etc` file with the derived
   view only. The cluster configuration becomes the cluster view plus the members' defaults.
8. **New proxies as Apps with a flex topology** (candidate, Q4): HAProxy first, on each orchestrator
   that renders flex. Only new proxies. Gate: the proxy regtests per orchestrator.
9. **Proxmox**: its renderer through the orchestrator interface, lifecycle on the existing VMs first;
   VM sizing (units), disks (volumes) and Proxmox HA (failover) only on a client's request. Scheduled
   by the paying client's need, never behind steps 2 to 8.

---

## 6. What it means for PostgreSQL right now

The PostgreSQL child cluster waiting on this decision proceeds on the template as it is. What must
change first is step 1: each member's app delegates its check to the member's `ServerMonitor`, so
the member is checked once, its app shows the server's state, and a stop raises one alert. The app
keeps its deployment checks (template drift above all). Step 1 is in the app refresh and the app's
state accessors: no change to the provisioning, no reprovision of existing members.

The target for PostgreSQL (section 3.6): each member is already an App; its App gains the
database declarations (the jobs and analytic sidecars, data/WAL/backup volumes), and monitor_rdbms
brings the `postgres` moduleset, grown with an analytic ruleset, and its configurator part, rendered on OpenSVC and Kubernetes.
Nothing is moved or reprovisioned: an existing member takes the new declarations when its operator
applies them, through the cluster's workflow. Monitoring an existing PostgreSQL anywhere already works (monitor_rdbms).
