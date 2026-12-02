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
| MariaDB / MySQL / Percona server | database path (`GenerateDBTemplateMap`, every orchestrator) | `ServerMonitor.Ping` (monitor_rdbms) | no | existing: database path, kept; new: from a template on any orchestrator implementing the Deployment layer, when decided (Q3) | monitor_rdbms |
| PostgreSQL server | **app template only** (`postgres/postgres`, `-standby`, `-peer`), OpenSVC only | `ServerMonitor.Ping` **and** `App.Refresh` | **yes** | template (kept, works today), on each orchestrator as it implements the layer | monitor_rdbms only |
| Proxies (MaxScale, ProxySQL, HAProxy, shard proxy, MyProxy, Consul, external) | proxy path (`OpenSVCGetProxyTemplateSectionMap`, every orchestrator) | `DatabaseProxy.Refresh` via `refreshProxies` | no | existing: proxy path, kept; new: from a template (flex or failover) on any orchestrator implementing the layer, Q2 | monitor_proxy (one per proxy type) |
| Product apps (Valkey/Redis, Memcached, Manticore) | app template | `App.Refresh`, product plugin replaces the no-route probe | no | template | product plugin (monitor_redis, monitor_memcached, monitor_manticore) |
| HTTP app (web app with routes) | app template / image | `App.Refresh` (route checks) | no | template | monitor_http |
| TCP / background app (no route) | app template / image | `App.Refresh` (`port` or `ping` probe) | no | template | monitor_tcp |
| Monitor-only app (runs elsewhere) | none (`refuseMonitorOnlyApp`) | `App.Refresh` | no | none ("external") | monitor_http or monitor_tcp |
| App without monitor of its own (columnar storage nodes, workers) | app template | `App.Refresh` (port/ping) | no | template | monitor_tcp |
| CDC link | none (a replication-plugin instance) | `CDCLink` (monitor_cdc) | no | none | monitor_cdc |

### Options

| | (A) template for everything | (B) two strict worlds | (C) path chosen per object | (D) one orchestrator-agnostic Deployment layer (recommended) |
|---|---|---|---|---|
| Deployment | app template only, existing objects migrated | DB/proxy path for every monitored thing; template for the rest | DB/proxy path or template, per object, named | one `Deployment` interface; **new objects from a template on any orchestrator that implements it**; existing objects keep the DB/proxy implementations behind it |
| Units, placement, topology, volumes, routes | template's, OpenSVC only | per path and per orchestrator, as today | per path and per orchestrator, as today | one layer: one ledger feed, one resize, single/failover/flex topologies and routes, each orchestrator implementing them (or answering "not supported") |
| Orchestrators | Kubernetes, on-premise, localhost, SlapOS, Proxmox lose databases | all keep everything | all keep everything; templates OpenSVC-only | all keep everything; templates on OpenSVC first, then Kubernetes (most parts exist), Proxmox through the orchestrator interface |
| PostgreSQL now | on template; the double monitor to fix | moves to a new PG branch of the DB path, reprovisioned | stays on template; its app delegates its check to its server monitor | same as (C) |
| Paying clients | definitions rewritten: reprovision, rejected | untouched | untouched | untouched (their objects keep their implementation); the Proxmox client's orchestrator-interface work is not delayed by it |
| Cost | very high | medium | small, then the monitor plan | small first steps (adapters); per orchestrator: Kubernetes M-L, Proxmox per need; new proxies S-M per type; new MariaDB several weeks + regtests |
| Unblocks the waiting PostgreSQL child cluster | after the migration | after the PG branch and a reprovision | after step 1 (days) | after step 1 (days) |

**Recommendation: (D).** Resource management and orchestration (units, placement, topology,
volumes, routes, sidecars, image, configuration) are one Deployment layer for every object and
every orchestrator. A template is the abstract description; each orchestrator implements it:
OpenSVC first (today's app-template implementation, the strongest at failover and load-balanced
placement, the only one with gateway routes), Kubernetes next (most of the parts exist in its
database and proxy code), Proxmox through the orchestrator interface, on-premise and localhost
where a concern applies. **New objects come from a template on any orchestrator that implements
the layer**; existing objects keep their implementation behind the same interface: no paying
client is reprovisioned. Monitoring is unchanged: every app delegates its check to its one
monitor; for PostgreSQL from a template, its server monitor. Order by commercial effect: step 1
(PostgreSQL, one monitor) unblocks the waiting PostgreSQL child cluster now; the paying client's
Proxmox work follows the orchestrator interface and is not delayed by this layer; the Deployment
interface comes as adapters with no behaviour change; then new proxies from templates; then new
MariaDB from templates when the marketplace needs it.

(D) is (C) with a direction: (C) allows both paths and stops there, (D) says what new work builds
on and makes units, placement and topology one layer instead of one per path and per orchestrator.

### Questions for the maintainer

1. **The model**: (D), deployment and monitoring as two axes, "app" a deployment word, one
   orchestrator-agnostic Deployment layer for every object, the template its description, new
   objects from a template on any orchestrator that implements it?
   Recommendation: yes.
2. **New proxies from templates** (flex, load-balanced, gateway routes): the next deployment item
   after PostgreSQL? Recommendation: yes, HAProxy first.
3. **New MariaDB clusters from templates**: when? It needs the configuration reference decided
   (moduleset by compliance, recommended, or configurator parity), disk resize, image pinning, the
   jobs sidecar and a full regtest campaign (section 3.5). Recommendation: after the proxies, on
   demand from the marketplace.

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
- **Could a proxy be deployed from a template?** Yes, and it gains there (section 3.5): a proxy is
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

Every deployed object, whatever its family and whatever the orchestrator, needs the same things
from its deployment: **units** (the plan it reserves, what it consumes, the caps, the live resize),
**placement** (which nodes or hosts), a **topology** (single, failover with a moving volume,
load-balanced instances), **volumes**, **routes** (how a client reaches it), **sidecars and jobs**,
an **image** and its **configuration**. That is one layer, common to all objects and
**orchestrator-agnostic**:

- a **template** is an abstract deployment description of those concerns, nothing in it names an
  orchestrator;
- each **orchestrator implements** the layer: OpenSVC first (today's app-template implementation),
  Kubernetes (from the existing Kubernetes provisioning code), Proxmox (through the orchestrator
  interface of `ORCHESTRATOR_INTERFACE.md`), on-premise and localhost where a concern applies, the
  rest answered `ErrOrchestratorNotSupported` (that design's sentinel).

Monitoring is a separate axis and is not bound to any orchestrator: monitor_rdbms watches an
existing MariaDB or PostgreSQL server wherever it runs (on-premise included). Only provisioning
from a template is OpenSVC-only today.

### 3.1 What is already common: the units ledger

The ledger is already one: `resource_ledger.go` (DBU, APU and BKU as projections of the same
metal; the plan pot and the over-commit pot; plans win over borrowing; the for-sale room),
`resource_manager.go` (the ratios, `DBUReservation`, `CanGrowBeyondPlan` with
`prov-db-overcommit-pct`), `cluster_plan.go` (plans and floors), `cluster_bku.go` (BKU,
WARN0225), `cluster_apu_billing.go`. What is **not** common is everything that feeds it: the plan
source, the sensor, the cap and the resize driver are written per path and per orchestrator.

### 3.2 The template as an abstract description

What today's app template already describes, orchestrator-free (`config.AppConfig`, the template
TOML, `share/app/templates/TEMPLATE_STRUCTURE.md`), and what it lacks to describe a database or a
proxy:

| Concern | In the template today | To add for databases and proxies |
|---|---|---|
| Topology | `prov-app-ha-topology`: failover, flex | single (pinned, the replicated server's case) named explicitly |
| Volumes | `deployment.storages` (volumes, git clones, S3 mounts) and `deployment.paths` | data, logs and backups as roles, sized from the plan; failover-capable or local |
| Units | the APU plan, or the DBU of a stateful app; an engine uses the database plan | the plan kind per object (DBU, APU, BKU) declared by the template |
| Routes | HTTP and TCP routes, published on the gateway | none for a replicated database (reached through its proxy); TCP routes for a proxy |
| Sidecars and jobs | the jobs sidecar (built for PostgreSQL), the sensor, git and S3 init containers | the MariaDB jobs script; the proxy's config fetch at start |
| Image | `app_img` | release pinning (`ResolveDatabaseImage`) |
| Configuration | configurator plugins, start script, config keys, secrets | the configuration reference for MariaDB (moduleset by compliance, or configurator parity) |

### 3.3 Each concern, per orchestrator, with code

| Concern | OpenSVC: template (reference) | OpenSVC: database / proxy paths | Kubernetes (today's code) | Proxmox (today's code) | On-premise, localhost |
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
A replicated server is pinned by design (replication is its HA), but no path offers a
load-balanced proxy tier, a failover topology chosen per object rather than per cluster setting,
or gateway routes; proxies have no live resize on OpenSVC. On Kubernetes the gap is the same:
one replica per object, Services but no Ingress or Gateway, no sensor.
**Where the OpenSVC template is weaker:** disk live resize, the data/log/backup volume roles,
release image pinning, the moduleset as configuration reference.
**Kubernetes is already close to the description**: requests and limits, in-place resize, PVCs with
a StorageClass, Services, init containers, Secrets are all there for databases and proxies; what it
lacks is the template reading (apps), flex (replicas > 1 for proxies and apps), routes (an Ingress
or Gateway), and the sensor.
**Proxmox** today drives the VM under a database server (power, status) and provisions inside it as
on-premise does. Its implementation of the layer is lifecycle first, on existing VMs; sizing a VM
(units), its disks (volumes) and Proxmox HA (failover) come only if a client asks, through the
orchestrator interface's facets.

### 3.4 The Deployment interface

```go
// DeploySpec: the abstract description a template renders into, orchestrator-free.
type DeploySpec struct {
	Topology DeployTopology    // single, failover, flex
	Nodes    []string          // candidate agents or hosts, ordered
	Volumes  []DeployVolume    // role (data, logs, backups, app), size, failover-capable
	Units    ResourcePlan      // DBU / APU / BKU, with its floor
	Routes   []config.Route    // gateway routes; empty for a server reached on the cluster network
	Sidecars []DeploySidecar   // jobs, sensor, init (git, S3, config fetch)
	Image    string            // pinned release
	Config   DeployConfig      // configurator or moduleset, start script, secrets by reference
}

type DeployTopology string

const (
	TopologySingle   DeployTopology = "single"   // one instance pinned to one node
	TopologyFailover DeployTopology = "failover" // one instance, moves with its volume
	TopologyFlex     DeployTopology = "flex"     // n instances, load-balanced
)

// Deployment: one per deployed object, orthogonal to its monitor.
type Deployment interface {
	DeployKind() string // "template", "db_service", "proxy_service", "external"
	Spec() DeploySpec
	Orchestrator() Orchestrator

	// Units: one plan per object, counted once in the ledger (resource_ledger.go).
	Consumed() *ResourceReading
	Resize(target ResourcePlan) (applied bool, err error) // live where the orchestrator can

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

// The orchestrator facet that renders a spec (a facet of ORCHESTRATOR_INTERFACE.md's
// Orchestrator). A backend answers ErrOrchestratorNotSupported for a concern it lacks, per
// concern, never silently: a flex topology on an orchestrator without it is refused at
// provision, not degraded.
type DeploymentRenderer interface {
	Render(spec DeploySpec, name string) ([]byte, error) // OpenSVC sections, Kubernetes objects...
	Apply(name string, def []byte) error
	ResizeLive(name string, target ResourcePlan) (bool, error)
	Supports(c DeployConcern) bool // topology flex, failover, routes, live resize, sensor...
}

// The implementations: thin adapters over today's code first, no behaviour change.
type templateDeployment struct{ c *Cluster; a *App }              // OpenSVC: prov_opensvc_app.go, app_resize_dynamic.go, routes
type dbServiceDeployment struct{ c *Cluster; s *ServerMonitor }   // DatabaseOrchestrator of each backend
type proxyServiceDeployment struct{ c *Cluster; p DatabaseProxy } // ProxyOrchestrator of each backend
```

The ledger, the plan gate (`CanGrowBeyondPlan`), the rolling restart (`cluster_roll_plan.go`) and
the billing then ask the `Deployment`, not the object type nor the orchestrator name. The twenty
`engineAppOfServer`/`engineServerOfApp` branches of today (section 2.3) are this interface written by
hand for one case, and the orchestrator-name comparisons that `ORCHESTRATOR_INTERFACE.md` removes
for the service lifecycle are removed here for units, placement, topology and routes.

### 3.5 A new database or proxy deployed through the layer

The question: can a **new** MariaDB cluster or a **new** proxy be deployed from a template, on any
orchestrator that implements the layer, while every existing cluster keeps its path? Moving an
existing service from one renderer to the other rewrites its definition, a reprovision-class
change on a paying client's production: that stays excluded. New objects are free.

What a new MariaDB server from a template needs, and its size:

| Gap | Work | Size |
|---|---|---|
| The orchestrator's implementation of the layer | OpenSVC: exists. Kubernetes: map the spec onto today's code (Deployment, PVC, Service, init containers, resize), add the template reading, flex, routes, sensor. Proxmox: lifecycle on existing VMs through the orchestrator interface. Until an orchestrator implements it, a new cluster there keeps the database path | OpenSVC -, Kubernetes M-L, Proxmox per client need |
| Volume roles (data, logs, backups) | template volumes by role, sized from the plan, on any orchestrator's storage (pools, StorageClasses) | M |
| Disk live resize | `openSVCResizeDisk` reached from the template deployment; a PVC expansion on Kubernetes | M |
| Configuration reference (T21) | the engine template applies the moduleset by compliance as the database path does (one reference), or the MariaDB configurator renders the same (two references to keep equal) | M (compliance) to L (parity) |
| Release image pinning | `ResolveDatabaseImage` applied to an engine template's image | S |
| dbjobs: tarball, upgrade on checksum, backups and reseeds | the jobs sidecar running the MariaDB jobs script, the same paths as the database container | M |
| DBU sensor | through the jobs sidecar, as for PostgreSQL; to add on Kubernetes | S |
| Server mechanisms through the interface | each server mechanism asks the `Deployment` (the PostgreSQL bridges, generalized) | M |
| The T13 gate | failover, switchover, rejoin and reseed regtests on MariaDB and MySQL from a template, per orchestrator implementing it | L |

A **new proxy** from a template is much cheaper and gains the most: a proxy is stateless (its
configuration is fetched from repman at every start, on OpenSVC and on Kubernetes alike), so it
needs no volume roles, no jobs, no moduleset; it gains the flex topology (load-balanced instances:
several replicas on Kubernetes) and routes. Size: S to M per proxy type and orchestrator, plus the
proxy regtests.

**Conclusion**: one orchestrator-agnostic Deployment layer, the template its description, each
orchestrator an implementation (OpenSVC first, the reference); the database and proxy renderers stay
as implementations for existing objects. No object ever changes implementation.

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
// Deployment: section 3.4.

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

// Deployments: the adapters of section 3.4.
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

### (D) One orchestrator-agnostic Deployment layer: new objects from a template on any orchestrator that implements it (recommended)

- **Cost**: the monitor steps of (C) unchanged; the `Deployment` interface as adapters first (no
  behaviour change); each orchestrator's implementation of the template description (OpenSVC
  exists; Kubernetes M-L from its database and proxy code; Proxmox through the orchestrator
  interface, as its client needs); then each family's new objects from templates when it is worth it
  (section 3.5: proxies S-M per type and orchestrator, MariaDB several weeks and a regtest campaign).
- **Risk to paying clients**: none. An existing object keeps its implementation forever (no
  reprovision); its code moves behind the interface, under the regtest gates of the steps that
  touch it. 3.1 backports: the provisioning files stay in place while the adapters wrap them.
- **PostgreSQL now**: unblocked by step 1, as (C).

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
5. **The `Deployment` interface** (section 3.4), adapters over today's code for every
   orchestrator: the OpenSVC template, and each backend's database and proxy renderers. The ledger
   feed (plan, sensor, caps), the live resize, the plan gate, the rolling restart and the billing ask
   it instead of branching on the object type or the orchestrator name; the engine-app bridges
   disappear into the template adapter. Built on the orchestrator interface's registry and facets,
   not beside them. Behaviour identical; gate: the ledger and resize unit tests, the orchestrator
   matrix test, the MONITOR_PLUGIN step-1 regtests.
6. **The Kubernetes implementation of the template description**: the spec mapped onto today's
   Kubernetes code (Deployment, PVC and StorageClass, Services, init containers, Secrets, in-place
   resize), plus what it lacks: the template reading (apps on Kubernetes), flex (replicas), routes
   (an Ingress or Gateway), the sensor. Gate: the Kubernetes regtests (kind).
7. **New proxies from templates**: HAProxy first, then ProxySQL and MaxScale, on every orchestrator
   that implements the layer, `flex` or `failover`, monitor_proxy. Only new proxies. Gate: the proxy
   regtests per orchestrator.
8. **New MariaDB clusters from templates**, when decided (Q3): the gaps of section 3.5 closed, then
   the full failover, switchover, rejoin and reseed regtests on MariaDB and MySQL from a template,
   per orchestrator.
9. **Proxmox**: its implementation of the layer through the orchestrator interface, lifecycle on the
   existing VMs first; VM sizing (units), disks (volumes) and Proxmox HA (failover) only on a
   client's request. Scheduled by the paying client's need, never behind steps 6 to 8.

---

## 6. What it means for PostgreSQL right now

The PostgreSQL child cluster waiting on this decision can proceed on the template path as it is:
its deployment is correct under (D) (and (C)). What must change first is step 1: each member's app delegates
its check to the member's `ServerMonitor`, so the member is checked once, its app shows the
server's state, and a stop raises one alert. Without it, every member is watched twice and a stop
raises two alerts. The app keeps its deployment checks (template drift above all). Step 1 is in the
app refresh and the app's state accessors, no change to the provisioning, no reprovision of existing
PostgreSQL members.

PostgreSQL members provisioned from a template run on OpenSVC today; on Kubernetes or Proxmox
they follow each orchestrator's implementation of the layer (steps 6 and 9). Monitoring an existing
PostgreSQL anywhere already works (monitor_rdbms).
