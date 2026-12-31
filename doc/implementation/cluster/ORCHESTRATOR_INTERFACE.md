# Orchestrator plugin interface (design, refs #333, #338, #1775)

Status: design approved by the maintainer on 2026-11-18 (the decisions are recorded in
section 8; the three open points of section 8 stay open). Section 9 scopes the first
implementation pull request. No implementation code is in this branch.

The provisioning layer of replication-manager drives five backends (OpenSVC, Kubernetes,
on-premise over SSH, localhost processes, SlapOS) through `switch cluster.GetOrchestrator()`
and `if ... == config.ConstOrchestratorOpenSVC` statements spread over the `cluster`,
`server`, `mcp`, `configurator` and `regtest` packages. Law T7 asks for one Go interface
with several backends, as `DatabaseProxy` does for the routers; F6 asks that the client
can replace every action with a script. #333 (2021) asked for the interface and for named
orchestrators in the configuration; #338 for an external-script backend; #1775 for the
full service-definition refresh behind the interface. This document is the design the
next major implements.

Measured on `origin/develop` at `3fe5c6578` (2026-11-18):

```
git grep -n -E 'ConstOrchestrator|ProvOrchestrator\s*(==|!=)' -- '*.go' | grep -v _test | wc -l
227
```

Of the 227 lines: 15 are the constants and `GetOrchestratorsProv` in `config/config.go`,
16 are the regtest targets and skips; **196 are dispatch or capability checks in the
product** (`cluster/` 171, `server/` 21, `mcp/` 2, `cluster/configurator/` 6 counted in
`cluster/`). `cluster/prov.go` alone holds 79. On top of these, **27 calls from `server/`
and `mcp/` reach a backend method directly** (`mycluster.OpenSVC*`, `mycluster.K8S*`,
`mycluster.OnPremiseGetSSHKey`) with no dispatch at all: the app actions, abort and
clear-instance-state, the OpenSVC template push, the Kubernetes manifests and storage
classes, the OpenSVC pools, the SSH key for the terminal. They are the hidden half of the
inventory and are listed with the rest.

The precedent to copy is `DatabaseProxy` (`cluster/prx.go`): one interface, the
implementations in the `cluster` package (`cluster/prx_haproxy.go`, `prx_proxysql.go`,
`prx_maxscale.go`, `prx_mariadbshardproxy.go`, `prx_myproxy.go`, with the protocol clients
under `router/`), one registry (`newProxyList()`), the callers hold the interface. A
`DatabaseOrchetrator` interface (misspelled) already exists in `cluster/orchestrator.go`
since 2021 with eleven methods and no implementation: nothing calls it. The design
replaces it (T2, T19) rather than adding a second one beside it.

---

## 1. Inventory of the dispatch

Operations, where they dispatch today, which backends answer, and which backends fall
through a `default:` or a `return nil` without saying so ("silent no-op"). File paths are
relative to the repository root; line numbers are those of `3fe5c6578`.

### 1.1 Database service lifecycle

| Operation | Site (file:function) | OpenSVC | Kubernetes | on-premise | localhost | SlapOS | Silent no-op |
|---|---|---|---|---|---|---|---|
| provision (all) | `cluster/prov.go:ProvisionServices` | yes | yes | yes | yes | cookie only | unknown type falls through `default:` then blocks on `errorChan` |
| provision (one) | `cluster/prov.go:InitDatabaseService` | yes | yes | yes | yes | cookie only | unknown type returns nil |
| unprovision (all) | `cluster/prov.go:Unprovision` | yes | yes | yes | yes | cookie only | unknown type falls through |
| unprovision (one) | `cluster/prov.go:UnprovisionDatabaseService` | yes | yes | yes | default branch | cookie only | none: `default:` is localhost |
| start | `cluster/prov.go:StartDatabaseService` | yes | yes | SSH script | process | cookie only | unknown type: "No valid orchestrator" |
| stop | `cluster/prov.go:StopDatabaseService` | yes | yes | `OnPremiseStop` (SQL SHUTDOWN) | **`OnPremiseStop`**, not `LocalhostStop` | SQL shutdown | unknown type: error |
| clean stop (upgrade) | `cluster/prov.go:StopDatabaseServiceClean` | through stop | through stop | through stop | through stop | through stop | none |
| restart | `cluster/prov.go:RestartDatabaseService` | atomic restart with `rid` | pod repull | stop, wait, start | stop, wait, start | stop, wait, start | none |
| restart allowed (API) | `server/api_database.go:restartSupportedForOrchestrator` | yes | yes | 501 | 501 | 501 | the HTTP 501 is explicit |
| freeze / unfreeze | `cluster/prov.go:FreezeDatabaseService`, `UnfreezeDatabaseService` | v3 only | **nil** | **nil** | **nil** | **nil** | every other backend returns nil |
| upgrade (one) | `cluster/prov.go:UpgradeDatabaseService` | two-phase pull in the caller | two-phase pull | SSH upgrade script | two-phase pull (no image: no-op) | two-phase pull (no-op) | localhost and SlapOS run a pull cycle that changes nothing |
| abort | `server/api_database.go:2783` -> `OpenSVCAbortDatabaseService` | yes | - | - | - | - | API handler is OpenSVC-only, no dispatch |
| clear instance state | `server/api_database.go:2833` -> `OpenSVCClearDatabaseInstanceState` | yes | - | - | - | - | same |
| working node of a service | `cluster/srv.go:GetWorkingOrchestratorNode`, `cluster/prx.go:(*Proxy).GetWorkingOrchestratorNode` | yes | **nil** | nil | nil | nil | Kubernetes has a node (the pod's) and does not report it |
| placement node | `cluster/prov.go:placementNode` | yes | through agent | agent | agent | agent | none |
| database agent | `cluster/prov.go:GetDatabaseAgent`, `GetDatabaseAgentNames`, `GetAgentInOrchetrator` | agents | nodes | hosts | localhost | partitions | none (generic over `cluster.Agents`) |
| bootstrap jobs table (test) | `cluster/prov.go:Bootstrap:122` | yes | **no** | no | no | no | Kubernetes runs the same jobs containers |

### 1.2 Service definition (#1775)

| Operation | Site | OpenSVC | Kubernetes | on-premise | localhost | SlapOS | Silent no-op |
|---|---|---|---|---|---|---|---|
| update image / pull policy | `cluster/prov.go:UpdateDatabaseServiceConfig` | `image_pull_policy` | image + pull policy | **nil** | **nil** | **nil** | three |
| full definition refresh | `cluster/prov.go:UpgradeDatabaseDeploymentOnStart` | v3: `OpenSVCUpdateDatabaseTemplate`; v2: nil | `k8sUpdateDatabaseServiceConfigKeepImage` (image and pull policy only, not the full spec) | **nil** | **nil** | **nil** | the issue #1775 |
| full definition refresh (API) | `server/api_database.go:2934` `update-opensvc-template` -> `OpenSVCUpdateDatabaseTemplate` | yes | - | - | - | - | OpenSVC-named action, no dispatch |
| rolling plan: push definitions | `cluster/cluster_roll_plan.go:215,291` | yes | **no** | n/a (plan ends at 264) | no | no | Kubernetes definitions are not pushed by the plan |
| rolling restart/upgrade step | `cluster/cluster_roll.go:437,492` | generic | `isKubernetes` branch | `rollingUpgradeOnPremise` | generic | generic | none |
| current image of the service | `cluster/prov.go:openSVCCurrentDatabaseImage` | yes | - | - | - | - | OpenSVC-only helper, called from the OpenSVC branch |
| service definition read (API) | `server/api_database.go:4768` | `GetDatabaseServiceConfig` | `K8SGetDatabaseManifests` | default: error | error | error | explicit |
| image resolution | `cluster/prov_image.go:ResolveDatabaseImage:50` | yes | yes | **skipped** | yes | yes | on-premise has no image: correct, but by name |

### 1.3 Proxy services

| Operation | Site | OpenSVC | Kubernetes | on-premise | localhost | SlapOS | Silent no-op |
|---|---|---|---|---|---|---|---|
| provision / unprovision / start / stop | `cluster/prov.go:ProvisionServices`, `InitProxyService`, `Unprovision`, `UnprovisionProxyService`, `StopProxyService`, `StartProxyService` | yes | yes | yes | yes | cookie only | unknown type falls through; `proxyServiceOrchestrator` routes HAProxy standby to localhost whatever the cluster |
| start reapplies config | `cluster/prov.go:startReappliesProxyConfig` | if fetch-config | if fetch-config | false | true | false | capability by name |
| abort / clear instance state | `server/api_proxy.go:218,268` -> `OpenSVC*ProxyService` | yes | - | - | - | - | OpenSVC-only handlers |
| proxy FQDN | `cluster/prx_haproxy.go:273`, `prx_maxscale.go:53`, `prx_proxysql.go:51` | `prov-orchestrator-cluster` | `k8sClusterDomain` | n/a | n/a | n/a | capability by name |
| local HAProxy render | `cluster/prx_haproxy.go:359` | no | no | no | yes (and standby) | no | capability by name |
| ProxySQL default user | `cluster/cluster_get.go:799` | external | external | external | admin | external | by name |
| bind address, datadir, confdir | `cluster/prx_get.go:174,211,214,222` | `/var/lib/<type>` | same | same | same | partition paths | layout by name |
| DNS presence | `cluster/prx_has.go:80` | true | true | by host | by host | by host | capability by name |

### 1.4 App services

| Operation | Site | OpenSVC | Kubernetes | others | Silent no-op |
|---|---|---|---|---|---|
| provision | `cluster/prov.go:InitAppService` | yes | yes | refused (`Traits().AppServices`) | none (#2639) |
| unprovision | `cluster/orchestrator_service.go:UnprovisionAppService` | yes | yes | refused | none |
| start / stop / restart | `cluster/orchestrator_service.go:StartAppService`, `StopAppService`, `RestartAppService` | yes | yes | refused | none |
| abort / clear | `server/api_app.go:906,956` | yes | - | - | - |
| update config / template | `server/api_app.go:1104,1146,3501` | yes | by the restart and the apply-config actions only | - | - |
| update routes | `cluster/orchestrator_service.go:ProvisionAppRoutes` | the gateway's fragments | an Ingress | 500 | - |
| drop app: routes, DNS | `cluster/cluster_del.go:RemoveAppMonitor` | yes | the Ingress | - | none |
| layout, bind, DNS | `cluster/app_get.go:501,514,517,525`, `app_has.go:81` | as proxies | as proxies | as proxies | by name |
| compute sensor units | `cluster/cluster_compute_sensor.go:204` | v3 | **no** | **no** | by name |
| IPv6 forward sidecar (`app-ipv6-forward-ports`, APP_IPV6_FORWARD.md) | `cluster/app_ipv6_forward.go` | `container#v6fwd` | a sidecar of the pod | - | - |

**The refusal (#2639).** An orchestrator without app services (every one but OpenSVC and Kubernetes) refuses
the five actions on an app's service, before anything is done: no service, no provision cookie, no
client script. `RefuseAppAction` reads the trait, records `APPERR027` on the app (WARN, the
configuration domain: not its health; cleared by the next action on an orchestrator that runs app
services) and returns an error wrapping `ErrOrchestratorNotSupported`. The API answers 501, the MCP
tools an error result instead of "started". The restart is refused before its workflow, which runs
in the background after a 200. A monitor-only app keeps its own refusal, without the state. The
other operations of the table (abort, clear, update config, template) are unchanged. The
Kubernetes ones are in KUBERNETES_PROVISIONING.md (App services).

### 1.5 Cluster level and bootstrap

| Operation | Site | OpenSVC | Kubernetes | on-premise | localhost | SlapOS | Note |
|---|---|---|---|---|---|---|---|
| nodes / agents inventory | `cluster/cluster.go:initOrchetratorNodes:1104` | `OpenSVCGetNodes` | `K8SGetNodes` | `OnPremiseGetNodes` | `LocalhostGetNodes` | `SlapOSGetNodes` | unknown type: `log.Fatalln` (kills the monitor, F2) |
| storage inventory (API) | `server/api_cluster.go:10892,10939` | `OpenSVCGetPoolInfoList` | `K8SGetStorageClasses` | - | - | - | two endpoints, no dispatch |
| daemon node stats | `cluster/prov.go:ReloadOpenSVCDaemonNodeStats`, `cluster/cluster_get.go:GetOpenSVCStats:1845`, `cluster/cluster_chk.go:CheckOpenSVCTresholds:1294`, `server/server.go:2671,2676` | yes | no | no | no | no | OpenSVC-only, by name |
| service agents check | `cluster/cluster_chk.go:CheckClusterServiceAgents:1472` | yes | **no** | no | no | no | Kubernetes pods move too |
| jobs version / jobs containers | `cluster/cluster_chk.go:CheckJobsVersion:1425`, `cluster_set.go:SetRollingJobsUpgradeState:3089`, `srv_job_postgres.go:255`, `srv_wal_archive.go:97` | yes | **no** | n/a | n/a | n/a | Kubernetes runs jobs containers too |
| dbjobs need scheduler + SSH | `cluster/cluster_chk.go:1352,1404` | no | no | yes | yes | no | capability by name |
| certificate load check | `cluster/cluster_chk.go:CheckHasFailCertLoadP12:1504` | yes | - | - | - | - | OpenSVC-only, correct |
| orchestrator default | `cluster/cluster_set.go:SetProvOrchestrator:2208` | | | fallback | | | an unknown value becomes on-premise with an ERROR log and no state |
| add servers / proxies in test mode | `cluster/cluster_set.go:1814-1900` | `dbN` | `dbN` | none | free port | `dbN` | by name |
| DB tags for localhost | `cluster/cluster.go:1044` | | | | pkg, no docker | | by name |
| service plan DBU | `cluster/cluster.go:1603` | plan | plan | computed | computed | plan | by name |
| hosts known | `cluster/cluster_has.go:229` | | | true | | | by name |
| Galera SST account check | `cluster/cluster_sec_galera_sst.go:30` | yes | yes | skipped | yes | yes | by name |
| jobs login from container | `cluster/cluster_sec_job_login.go:395` | docker/podman | true | false | false | false | by name |
| child / staging cluster | `server/server_child_cluster.go:120` | yes | yes | refused | refused | refused | explicit error |
| self-service | `server/server_selfservice.go:56,418` | yes | yes | refused | refused | refused | explicit |
| bootstrap DR URL | `cluster/bootstrap_dr.go:98` | v3 | error | error | error | error | explicit "OpenSVC cluster API only" |
| domain of a service | `cluster/cluster_get.go:GetDomain:372,378`, `GetDomainHeadCluster:391,397` | `prov-orchestrator-cluster` | `k8sClusterDomain` | "" | "" | "" | by name |
| plan disk for the binlog budget | `cluster/srv_binlog_budget.go:152` | yes | yes | 0 | 0 | 0 | by name |
| provisioned TLS CA path | `cluster/srv_set.go:1165` | yes | yes | own | own | own | by name |
| container orchestrator | `cluster/configurator/configurator_get.go:isContainerOrchestrator` | yes | yes | no | no | no | by name |
| config rendering paths | `cluster/configurator/configurator.go:962,1383,1393,1397`, `cluster/srv_cnf.go:147-186`, `cluster/srv_get.go:208,1519` | container paths | container paths | host paths | `server.Datadir` | partition paths | layout by name |
| settings refused by orchestrator | `cluster/cluster_set.go:2239,2278` (xtrabackup image, run-as UID) | yes | yes | refused | refused | refused | explicit |
| Kubernetes resource sensor | `cluster/prov_k8s_db.go:962` | - | yes | - | - | - | correct, by name |
| OpenSVC pg cap | `cluster/cluster_resize_dynamic.go:1744,1758` | v3 | - | - | - | - | correct, by name |

### 1.6 Resize and dynamic resources

| Operation | Site | OpenSVC | Kubernetes | on-premise | localhost | SlapOS | Note |
|---|---|---|---|---|---|---|---|
| resizer selection | `cluster/cluster_resize_dynamic.go:resourceResizer:135` | `openSVCResizer` | `k8sResizer` or script | script | script | script | already an interface (`resourceResizer`); the switch picks the implementation |
| cpu step | `cluster/cluster_resize_dynamic.go:794,801` | v3 cgroup | pod patch | - | - | - | by name inside a generic loop |
| client change script | `cluster/prov_scripts.go:RunDynamicResourceChangeScript` | override | override | override | override | override | F6: already orchestrator-agnostic |

### 1.7 Secrets, credentials, password rotation

This is the inventory of today: a shared secret, a server credential store, the init
credentials, the root-password rotation and its drift check exist for OpenSVC and
Kubernetes only, and the on-premise, localhost and SlapOS clusters have none of it. **It is the
gap the design closes**: the secret facet is mandatory on every backend (2.5, section 11), and
the on-premise backend gets it in step 2, with the client script, because the paying client of
section 10 runs on-premise.

| Operation | Site | OpenSVC | Kubernetes | others | Note |
|---|---|---|---|---|---|
| orchestrator secret writer | `cluster/store_orchestrator.go:orchestratorStoreWriter:210` | `openSVCStore` | `k8sStore` | nil | already an interface (`orchestratorStore`); callers test for nil |
| server credential store | `cluster/store_orchestrator.go:ServerOrchestratorStore:287` | yes | yes | error | explicit |
| init credentials | `cluster/store_orchestrator.go:initCredentials:318` | `REPLICATION_MANAGER_PASSWORD` | `REPMAN_AUTH_HEADER` | nil | explicit |
| rotate root password | `cluster/prov.go:ProvisionRotatePasswords:1331` | `writeOpenSVCRootPassword` | `k8sRotatePasswordsWithClient` | **nil** | three silent |
| admin password follows rotation | `cluster/cluster_user_rotate.go:192` | queue | queue | nothing | by name |
| root password drift check | `cluster/cluster_secret_kv.go:checkOpenSVCRootPassword:1244` | yes | **no** | no | Kubernetes has the same secret and no drift check |
| unprovision secret | `cluster/prov.go:Unprovision:454` | `OpenSVCUnprovisionSecret` | **no** | no | the Kubernetes Secret stays after unprovision |
| mandatory server stores | `server/server_secret_kv.go:336` | yes | yes | - | table by type |

### 1.8 Terminal and exec

| Operation | Site | OpenSVC | others | Note |
|---|---|---|---|---|
| terminal enabled | `server/server.go:1933,1994` | kept | forced off at load | by name, before the cluster exists |
| terminal in a container | `server/server_tty.go:53,64`, `server/api.go:2714` (gotty) | container `rid` | refused | by name |
| SSH key for the terminal | `server/server_tty.go:151,241` -> `OnPremiseGetSSHKey` | - | on-premise | direct call |

### 1.9 Settings and GUI

`config.GetOrchestratorsProv` (`config/config.go:3157`) lists the five types with their
availability from `prov-orchestrator-enable`; the dashboard reads `provOrchestrator` in 33
places of `share/dashboard_react/src` (the Top, Home, Settings, ClusterDB, Terminal, Apps
and DBServers pages) to show or hide the provisioning actions and the terminal.

---

## 2. The interface

### 2.1 Shape

One value per orchestrator, several facets. A backend implements every facet; a facet
whose concept does not exist on that backend returns the sentinel (2.3), never nil. Callers
hold the facet they need, as `DatabaseProxy` callers hold `DatabaseProxy`.

```go
// cluster/orchestrator.go (replaces the 2021 DatabaseOrchetrator stub)

// Orchestrator drives the services of a cluster on one infrastructure: it creates,
// starts, stops and removes the database, proxy and app services, holds the shared
// secret the services read, and knows the nodes they run on. One value per named
// orchestrator (3.1); the cluster's servers resolve to one of them (3.3).
type Orchestrator interface {
	OrchestratorInfo
	NodeInventory
	DatabaseOrchestrator
	ProxyOrchestrator
	AppOrchestrator
	SecretOrchestrator
	TerminalOrchestrator
	HostOrchestrator // from step 3b: the VM under a server, for a hypervisor backend (10.4)
}

type OrchestratorInfo interface {
	Name() string            // the configured name ("infra1"), or the type for a synthesized one
	Type() string            // config.ConstOrchestratorOpenSVC, ...Kubernetes, ...OnPremise, ...Localhost, ...SlapOS, ...Script
	Traits() OrchestratorTraits
	Layout(server *ServerMonitor) ServiceLayout
	ProxyLayout(prx DatabaseProxy) ServiceLayout
	Check() error            // reachability and credentials, for the state WARN0326 (2.4)
}

// OrchestratorTraits replaces the "== OpenSVC || == Kubernetes" capability checks (1.5).
// A trait is a fact about the backend, not a per-cluster setting: the settings that
// refine it (prov-net-cni, haproxy-mode) stay where they are and are tested beside it.
type OrchestratorTraits struct {
	IsContainer         bool // configurator/configurator_get.go isContainerOrchestrator; TLS CA path; xtrabackup image; run-as UID
	HasDNS              bool // prx_has.go, app_has.go HasDNS
	HasSharedSecret     bool // store_orchestrator.go: a secret object the services read
	HasPlacement        bool // agents mean something: prov-db-agents, placementNode, CheckClusterServiceAgents
	HasPlanDisk         bool // srv_binlog_budget.go planDiskBytes
	HasImage            bool // prov_image.go ResolveDatabaseImage; the two-phase pull upgrade
	RunsJobsInContainer bool // cluster_chk.go WARN0170 gate, cluster_sec_job_login.go
	StartFetchesConfig  bool // prov.go startReappliesProxyConfig (with prov-*-start-fetch-config)
	ProvisionsNewHosts  bool // server_child_cluster.go, server_selfservice.go
	HasTerminal         bool // server_tty.go, api.go: a shell in the service container
	HasAtomicRestart    bool // restartSupportedForOrchestrator
	UpgradesByScript    bool // on-premise (and proxmox): the upgrade is the backend's script, no image passes (cluster action workflow)
	DefinitionReplaces  bool // Kubernetes: a pushed definition change replaces the running pod, so an upgrade's image goes after the stop (cluster action workflow)
	AppResourceSensor   bool // OpenSVC: an app's service carries the resource sensor sidecar (resource_sensor_state.go appHasResourceSensor)
	MakesDiskFS         bool // OpenSVC: the database's filesystem is made from prov-db-disk-fs (zfs datasets, split path at creation: cluster_split_path.go)
	AppServices         bool // OpenSVC, Kubernetes: the backend runs app services; without it the five actions on an app's service are refused (1.4)
}

// ServiceLayout replaces the path switches of srv_cnf.go, srv_get.go, prx_get.go and
// app_get.go: where the service keeps its data, configuration, binaries and socket, and
// what it binds to.
type ServiceLayout struct {
	Datadir, Confdir, Basedir, ClientBasedir, Binary, Socket, BindAddress, Domain string
}

type NodeInventory interface {
	Nodes() ([]Agent, error)        // cluster.go initOrchetratorNodes; the Agent type stays
	Storages() ([]Storage, error)   // OpenSVC pools, Kubernetes storage classes (api_cluster.go)
	NodeStats() ([]NodeStats, error) // OpenSVC daemon node stats; ErrOrchestratorNotSupported elsewhere
}

type DatabaseOrchestrator interface {
	ProvisionDatabaseService(server *ServerMonitor) error
	UnprovisionDatabaseService(server *ServerMonitor) error
	StartDatabaseService(server *ServerMonitor) error
	StopDatabaseService(server *ServerMonitor) error
	RestartDatabaseService(server *ServerMonitor, node, rid string) error // ErrOrchestratorNotSupported: the caller runs stop, wait, start
	FreezeDatabaseService(server *ServerMonitor) error
	UnfreezeDatabaseService(server *ServerMonitor) error
	UpdateDatabaseServiceConfig(server *ServerMonitor, forcePull bool) error      // image and pull policy
	RefreshDatabaseServiceDefinition(server *ServerMonitor, keepImage bool) error // #1775: the whole definition
	UpgradeDatabaseService(server *ServerMonitor) error // the backend's own upgrade (on-premise script); ErrOrchestratorNotSupported: the caller runs the two-phase pull
	DatabaseServiceDefinition(server *ServerMonitor) ([]byte, error) // the definition as the backend holds it
	RenderDatabaseServiceDefinition(server *ServerMonitor) error     // the definition rendered, not pushed: the check before a reprovision (cluster action workflow)
	DatabaseServiceImage(server *ServerMonitor) (string, error)      // the image the service runs
	DatabaseWorkingNode(server *ServerMonitor) (string, error)
	AbortDatabaseService(server *ServerMonitor) error
	ClearDatabaseInstanceState(server *ServerMonitor, node string) error // the node the existing OpenSVC method takes
}

type ProxyOrchestrator interface {
	ProvisionProxyService(prx DatabaseProxy) error
	UnprovisionProxyService(prx DatabaseProxy) error
	StartProxyService(prx DatabaseProxy) error
	StopProxyService(prx DatabaseProxy) error
	RestartProxyService(prx DatabaseProxy, node string, rid string) error // step 3: the backend's own restart, as the database's
	RefreshProxyServiceDefinition(prx DatabaseProxy) error
	ProxyWorkingNode(prx DatabaseProxy) (string, error)
	ProxyServiceImage(prx DatabaseProxy) (string, error) // step 3: the image or the package version the proxy runs
	AbortProxyService(prx DatabaseProxy) error
	ClearProxyInstanceState(prx DatabaseProxy, node string) error
}

type AppOrchestrator interface {
	ProvisionAppService(app *App) error
	UnprovisionAppService(app *App) error
	StartAppService(app *App, node string) error
	StopAppService(app *App, node string) error
	RestartAppService(app *App, node, rid string) error
	UpdateAppConfig(app *App) error            // variable maps and secrets, no restart
	RefreshAppServiceDefinition(app *App) error // the whole definition, no restart
	ProvisionAppRoutes(app *App) error          // the app's routes, as OpenSVCProvisionRoute takes the app
	WithdrawAppRoutes(app *App) error           // cluster_del.go
	AbortAppService(app *App) error
	ClearAppInstanceState(app *App, node string) error
	AppInstanceNodes(app *App) ([]string, error) // the nodes running an instance, so an action acts on one instance at a time (cluster action workflow)
	AppServiceStopped(app *App, node string) (bool, string, error) // the orchestrator observes the app (or its instance on node) stopped: the stop step of a restart / apply-config waits on it before the start
}

// ServiceObserver (added for Vigie's state of a cluster, ASSISTANT_PLUGIN.md): what the
// orchestrator observes of any service, read only, never an action.
type ServiceObserver interface {
	ServiceInstances(serviceName string) ([]ServiceInstance, error) // each instance: node, avail, monitor state, frozen, stopped on purpose, provisioned
}

type SecretOrchestrator interface {
	SecretStore() orchestratorStore // the existing interface of store_orchestrator.go; nil never: a backend without a secret returns a writer whose every method returns ErrOrchestratorNotSupported
	ServerSecretStore(namespace string) (credstore.StoreWriter, error)
	InitCredentials() []initCredential
	RotateDatabasePassword(password string) error
	UnprovisionSecret() error
}

type TerminalOrchestrator interface {
	TerminalCommand(req TerminalRequest) (TerminalCommand, error) // the shell into a service container, or the SSH login on its host
	DefaultContainer(target TerminalTarget) (string, bool)
}

// TerminalTarget is the kind of service a terminal session opens on: "server", "proxy", "app",
// the values server/server_tty.go routes on (it reads them from here).
type TerminalTarget string

// TerminalRequest names the service: a shell needs the service's name (a container) or its
// host (SSH), which a (target, rid) pair alone does not give.
type TerminalRequest struct {
	Target      TerminalTarget
	Host        string // for a shell on the host (SSH)
	ServiceName string // for a shell in the container
	Agent       string // the node the service runs on, when known
	RID         string // the container resource; empty for DefaultContainer
}

// TerminalCommand is how the shell is reached: a URL the orchestrator serves (gotty), or an
// SSH login. utils/tty has no command type, so the interface declares its own; the fields a
// backend does not use stay empty.
type TerminalCommand struct {
	URL, Node, Version              string // a shell in the container
	Host, Port, Username, Password, Key string // a shell on the host
}
```

What stays out of the interface, on purpose:

- **The orchestration itself.** `ProvisionServices`, `Unprovision`, `RestartDatabaseService`'s
  stop-wait-start, `UpgradeDatabaseService`'s two-phase pull, the rolling loops, the
  cookies, the failover state, the `provisioningMutex`, the client script hooks
  (the pre and post scripts of `cluster/prov_action_scripts.go`) are the
  orchestration layer in `cluster/prov.go`. They call the interface; they are not in it.
  The Galera provision order and the engine-app case of a PostgreSQL member stay there too.
- **The resizer.** `resourceResizer` (`cluster/cluster_resize_dynamic.go`) is already an
  interface with four implementations; the switch that picks one becomes
  `cluster.orchestrator(server).Resizer()` on `OrchestratorInfo` later, not in the first
  steps. Listed in 5.
- **The scripts of F6.** The client's pre and post scripts (`prov-<type>-<action>-pre-script`,
  `-post-script`, #2693, `PROV_ACTION_SCRIPTS.md`) run around every backend's action, from one
  place: `scriptedOrchestrator`, the orchestrator as the accessors hand it out, and the five
  database actions whose generic path is in `prov.go`. They are not the script backend of #338
  (section 4): a hook runs in addition to the backend; the script backend is the backend.

### 2.2 Synchronous methods, the `errorChan` stays in the orchestration layer

Every backend method returns its error. The `go backend(); err := <-cluster.errorChan`
pattern, its ~90 sends inside the backends and the cross-talk class of #1769
(`doc/implementation/cluster/ERRORCHAN_PROVISIONING.md`) move to one place:

```go
// cluster/prov.go
func (cluster *Cluster) provisionDatabaseAsync(orch DatabaseOrchestrator, server *ServerMonitor) {
	go func() { cluster.errorChan <- orch.ProvisionDatabaseService(server) }()
}
```

A backend can then no longer send twice for one operation (the intra-op multi-send of
#1769): it has no channel. The fan-out and its serialisation (`provisioningMutex`) are
unchanged. This is the largest behaviour-preserving change of the migration (5, step 2);
decided (section 8, decision 1): synchronous, in step 2.

**As implemented (2026-12, after step 2):** `cluster.errorChan` is gone. The wrapper is
`startServiceOp(results, op)` in `cluster/prov.go`, each operation with a result channel of its
own (`dbResults`, `prxResults`, `result`), read under `provisioningMutex`; the adapters call the
backend methods directly and return what they return. `TestNoBackendSendsOnErrorChan` locks it
(no field and no send named `errorChan` in the package). Details:
`ERRORCHAN_PROVISIONING.md`, Phase 2.

### 2.3 The sentinel

```go
// ErrOrchestratorNotSupported: the orchestrator has no such operation (a freeze on
// Kubernetes, an app service on on-premise, a shared secret on localhost). Returned,
// never nil: the caller decides between its generic path, a refusal to the user, or a
// state. Wrapped with the operation and the orchestrator name: errors.Is tests it.
var ErrOrchestratorNotSupported = errors.New("operation not supported by this orchestrator")
```

Named like `ErrOpenSVCAbortNotSupported` and `ErrOpenSVCClearNotSupported`
(`cluster/prov_opensvc_db_failover.go`), which it replaces. Three caller patterns, and
only three:

1. **Generic fallback**: `RestartDatabaseService` not supported -> stop, wait, start;
   `UpgradeDatabaseService` not supported -> two-phase pull; `FreezeDatabaseService` not
   supported -> continue (logged at DEBUG, as the OpenSVC v2 no-op is today).
2. **Refusal to the user**: an API action answers HTTP 501 with the error text (the
   `restartSupportedForOrchestrator` 501 today); the MCP tool answers its error result.
3. **A state** when the monitor needed the operation: `RotateDatabasePassword` not
   supported while a rotation is pending keeps WARN0275 open with the reason, as the
   failed write does today (2.4).

A `default:` that returns nil for an unknown orchestrator type disappears with the
switches: the registry refuses an unknown type at load (3.4).

### 2.4 States and logs (T3, T5)

Level and domain: an orchestrator failure is about one server's service, so a server-level
state in the HA machine (the main `StateMachine`), as the provisioning states are today
(WARN0170, WARN0275, WARN0324). Log module `config.ConstLogModOrchestrator`, as every
backend logs today. New states, numbered after the last ones (WARN0324, ERR00121):

| State | Level | Severity | When | Clears |
|---|---|---|---|---|
| ERR00149 | server (cluster for a cluster action) | ERROR | an orchestrator operation the monitor or the user asked for failed on this server (provision, start, refresh): the service cannot do its job until someone acts. Text: `Orchestrator %s: %s of %s failed (%s): %s`, the exit code or the kill at the timeout, the last line of the error with every secret of the environment masked. ERR00122 was this state's first number: the licence plugin uses it, one code keeps one meaning | the next successful operation of the same kind on the server |
| WARN0326 | cluster | WARNING | `Check()` of a configured orchestrator fails (unreachable, bad credentials, script missing or not executable): every provisioning action of the cluster will fail. Text: `Orchestrator %s (%s) unreachable: %s` | the next successful check |
| WARN0327 | cluster | WARNING | a configuration names an orchestrator that does not exist, or a server names one of another type than the cluster's and the operation needs the cluster's (3.3). Text: `Server %s names orchestrator %s: %s` | the configuration is fixed |
| WARN0342 | server | WARNING | the server is frozen for a rolling operation on a backend without a freeze of its own (the frozen flag, 2.5): the monitor rejoins, restarts and reprovisions nothing on it. Text: `Server %s frozen for a rolling operation: no rejoin, restart or reprovision until unfrozen` | `UnfreezeDatabaseService` |
| WARN0328 | server (the proxy) | WARNING | the proxy's runtime differs from its configuration (12.2): a materialization failed, a runtime change was refused for want of a hook, or the drift check found a difference. Text: `Proxy %s: runtime differs from configuration (%s): %s` | the materialization succeeds, or runtime and configuration agree |

The existing states keep their meaning: WARN0275 (the orchestrator secret lags the
rotation), WARN0170 (dbjobs need a scheduler and SSH), WARN0324 (jobs never reached
replication-manager). The error text never carries a secret (F10): the backends already
log the key, not the value.

### 2.5 Backend x method matrix

The rule, the maintainer's: **every operation of the interface has an implementation on every
backend.** A cell says **today** (the code exists and moves behind the method as is) or
**step N** with how it is done and what it reuses (T2). A cell says "not applicable" only
when the concept does not exist for that backend, and then only in the short table at the
end of this section, with its reason; such a method returns `ErrOrchestratorNotSupported`,
and a caller that depended on it opens a tracked state. **hook** = the script backend runs
the client's script with that action (4.2, 10.3, 11.3). Steps: 2 the database lifecycle and
the secret facet, 2b the script backend, 3 the proxy and app services on every backend, 3b
the Proxmox API backend, 4 the service definition, 5 the inventory, traits, layout and
terminal, 6 the configuration model (section 5).

| Method | OpenSVC | Kubernetes | on-premise | localhost | SlapOS | script |
|---|---|---|---|---|---|---|
| `Check` | step 1 (the nodes answer) | step 1 | step 1 (SSH dial) | step 1 | step 1 | hook `check` |
| `Traits`, `Layout`, `ProxyLayout` | step 1 | step 1 | step 1 | step 1 | step 1 | hook `traits`, `layout` |
| `Nodes` | today | today | today (`OnPremiseGetNodes`) | today | today (`SlapOSGetNodes`, the partitions) | hook `nodes` |
| `Storages` | today (pools) | today (storage classes) | step 5: `df` of the data directory's filesystem on each host over `OnPremiseConnect` | step 5: `df` locally | step 5: the partition's filesystem over the host session (11.3) | hook `storages` |
| `NodeStats` | today | step 5: the metrics API (`metrics.k8s.io`, node CPU and memory) | step 5: `/proc/loadavg`, `/proc/meminfo`, `/proc/stat` over the session, into a neutral `NodeStats` | step 5: the same locally | step 5: over the host session | hook `node-stats` |
| `ProvisionDatabaseService` | today | today | today | today | step 3: the two empty methods filled: the configurator's SlapOS paths (`configurator.go:1397`) rendered into the partition's `etc/mysql`, the partition's service started through the host session (`slapos node supervisorctl` of the partition), the result returned (no `errorChan` send: step 2 has removed them) | hook |
| `UnprovisionDatabaseService` | today | today | today | today | step 3: the service stopped and the partition's data directory emptied through the host session | hook |
| `StartDatabaseService` | today | today | today | today | today (cookie), step 3: the partition's service | hook |
| `StopDatabaseService` | today | today | today | step 2: `LocalhostStopDatabaseService` (exists, the switch never calls it) | today (SQL shutdown) | hook |
| `RestartDatabaseService` | today (`rid`) | today (repull) | step 2: `onpremise-ssh-restart-db-script` when set, else the backend's own stop then `OnPremiseStartDatabaseService` over one session | step 2: the process stopped then `LocalhostStartDatabaseService` | step 3: the partition's service restarted | hook `restart` |
| `FreezeDatabaseService`, `UnfreezeDatabaseService` | today (v3); v2: the frozen flag | step 2: the frozen flag | step 2: the frozen flag | step 2 | step 2 | hook `freeze`/`unfreeze`, else the flag |
| `UpdateDatabaseServiceConfig` | today | today | step 4: the release the next upgrade installs, pinned on the host (`<onpremise-credentials-dir>/../DB_RELEASE`, the repository URL from `config/catalog_distribution.go` `ResolveRepoURL`) | step 4: the same locally | step 3: the partition's software release | hook `update-service-config` |
| `RefreshDatabaseServiceDefinition` | today (`OpenSVCUpdateDatabaseTemplate`) | step 4: the full Deployment spec, not only the image (#1775) | step 4: the configurator's bundle (`config.tar.gz`) pushed to the host over the session, the service reloaded by the start script | step 4: the bundle written locally, the process reloaded | step 3: the bundle into the partition | hook `refresh-service-definition` |
| `UpgradeDatabaseService` | step 2: the backend runs the two-phase pull itself (`UpdateDatabaseServiceConfig(forcePull)`, restart, clean), so the caller has no fallback | step 2: the same | today (`onpremise-ssh-upgrade-db-script`) | step 2: the upgrade script run locally, same contract | step 3: the partition's software release changed and the service restarted | hook `upgrade` |
| `DatabaseServiceDefinition` | today (`GetDatabaseServiceConfig`) | today (`K8SGetDatabaseManifests`) | step 4: the rendered bundle | step 4 | step 3 | hook `service-definition` |
| `RenderDatabaseServiceDefinition` (added with the cluster action workflow) | today (`GenerateDBTemplateV3`/`V2`) | not supported | not supported | not supported | not supported | hook |
| `DatabaseServiceImage` | today | step 4: the pod spec's image (`k8sFindDatabasePod`) | step 2: `server.DBVersion` when up, `mysqld --version` over the session when down | step 2: the same locally | step 3: the partition's binary version | hook `service-image` |
| `DatabaseWorkingNode` | today | step 2: the pod's node (`k8sFindDatabasePod`) | step 2: the host (`server.Host`) | step 2: the monitor host | step 3: the partition's host | hook `working-node` |
| `AbortDatabaseService` | today (v3) | step 2: cancel the in-flight wait (`K8SWaitRolloutComplete`, `k8sWaitDeploymentGone` contexts) | step 2: close the session running the operation (the SSH command dies) | step 2: kill the in-flight local command | step 3 | hook `abort` |
| `ClearDatabaseInstanceState` | today (v3) | step 2: delete the failing pod, the Deployment recreates it | step 2: the restart and wait cookies removed, ERR00149 cleared, the start script run again | step 2 | step 3 | hook `clear` |
| `RemoveDatabaseBootstrapOption` (added with #2636) | today (v3: `galeraCommandPatch` on `container#db`, the patch a joining start applies); v2 and the collector API: not covered (the per-pod section) | not applicable (below) | not applicable | not applicable | not applicable | not applicable |
| `ProvisionProxyService` | today | today | today for HAProxy and ProxySQL (`OnPremiseProvisionHaProxyService`, `OnPremiseProvisionProxySQLService`, `OnPremiseProvisionBootsrapProxy`); step 3: MaxScale and the shard proxy, the packages from the distribution repositories, the configuration from `GetProxyConfig` | today for HAProxy and ProxySQL (`LocalhostProvisionHaProxyService`, `LocalhostProvisionProxySQLService`); step 3: MaxScale and the shard proxy as local processes | step 3: the two empty methods filled: the partition's proxy configured from `GetProxyConfig` and started through the host session, the error returned | hook |
| `UnprovisionProxyService` | today | today | today HAProxy/ProxySQL; step 3 the others | today HAProxy/ProxySQL; step 3 the others | step 3 | hook |
| `StartProxyService`, `StopProxyService` | today | today | today | today | today (cookie), step 3: the partition's service | hook |
| `RestartProxyService` (added in step 3) | step 3: the instance restart through the API (as the database's `OpenSVCRestartDatabaseService`) | step 3: a rollout restart of the Deployment | step 3: stop then start over one session (`OnPremiseStopHaproxyService`, `OnPremiseStartHaProxyService`, the ProxySQL pair) | step 3: stop then start locally | step 3 | hook `restart` |
| `RefreshProxyServiceDefinition` (the materialization of 12.2) | step 3: `OpenSVCGetProxyTemplateV3` pushed with the database's update call | step 3: the ConfigMap and the Deployment spec | step 3: the regenerated configuration written over the session and the proxy reloaded, the first fix of the client's case (12.3) | today: `HaproxyProxy.Init()` regenerates and reloads (`startReappliesProxyConfig`) | step 3 | hook `refresh-service-definition`, or the client's `prov-proxy-config-change-script` when not in charge (12.1) |
| `ProxyWorkingNode` | today | step 3: the pod's node | step 3: the host (`prx.GetHost()`) | step 3: the monitor host | step 3: the partition's host | hook `working-node` |
| `ProxyServiceImage` (added in step 3) | step 3: `env.docker_image` of the proxy service (`openSVCConfigValue`) | today (`k8sProxyImage`) | step 3: `haproxy -v`, `proxysql --version`, `maxscale --version` over the session | step 3: the same locally | step 3 | hook `service-image` |
| `AbortProxyService`, `ClearProxyInstanceState` | today (v3) | step 3: as the database's | step 3: as the database's | step 3 | step 3 | hook |
| `ProvisionAppService`, `UnprovisionAppService`, `StartAppService`, `StopAppService`, `RestartAppService` | today | today: a Deployment or a StatefulSet, and a Service, from the app template (image, command, environment, volumes) | step 3: a container on the agent host over the session (`docker run` from the template's image, command, environment and volumes; `prov-docker-daemon-private` already names the daemon), or a host process when the template has no image | step 3: the same locally | step 3: a partition service | hook |
| `UpdateAppConfig`, `RefreshAppServiceDefinition` | today | today: the ConfigMap and the Secret; the workload of a stopped app patched | step 3: the container recreated with the new environment and definition | step 3 | step 3 | hook |
| `ProvisionAppRoutes`, `WithdrawAppRoutes` | today (the gateway's HAProxy fragments) | today: an Ingress | step 3: the fragment on the cluster's own HAProxy on the host (`withdrawGatewayRoutes` generalized to that gateway) | step 3: the local HAProxy | step 3 | hook |
| `AbortAppService`, `ClearAppInstanceState` | today (v3) | step 3 | step 3 | step 3 | step 3 | hook |
| `AppInstanceNodes` (added with the cluster action workflow) | today (v3 daemon state; v2: not supported, the service acted on as a whole) | not supported | not supported | not supported | not supported | hook |
| `AppServiceStopped` (the stop step waits on the orchestrator, not on the app's check) | today (v3 daemon instances: avail and monitor state; v2: not supported, the app's monitor state decides) | today: the app's pods | not supported | not supported | not supported | hook |
| `ServiceInstances` (Vigie's state of a cluster: what the orchestrator observes of a database, proxy or app service) | today (v3 daemon instances: avail, monitor state, `frozen_at`, `stopped_at`, provisioned; v2: not supported) | an app's pods; not supported for a database or a proxy (next: the pods' phase) | not supported (next: systemd's unit state when known) | not supported | not supported | hook |
| `SecretStore` | today (`openSVCStore`) | today (`k8sStore`) | step 2: `hostCredentialStore`, the credentials directory on each database host (11.2) | step 2: `localCredentialStore` (11.3) | step 2: the host store over the SlapOS channel (11.3) | hook `secret-write`, value on fd 3 (11.3) |
| `ServerSecretStore` | today | today | step 2: the same directory, prefixed keys | step 2 | step 2 | hook `secret-write` with the server prefix |
| `InitCredentials` | today | today | step 2: `REPLICATION_MANAGER_PASSWORD`, `JOBS_API_KEY` in the directory | step 2 | step 2 | hook `init-credentials` |
| `RotateDatabasePassword` | today | today | step 2: the file rewritten over the session, `_OLD` kept | step 2 | step 2 | hook `rotate-root`, values on fd 3 and 4 |
| `UnprovisionSecret` | today | step 2: the cluster Secret deleted | step 2: the directory removed over the session | step 2 | step 2 | hook `secret-remove` |
| root-password drift check (WARN0275) | today | step 2: `ReadCurrent` on the Secret | step 2: `ReadCurrent` reads the file over the session | step 2 | step 2 | hook `secret-check` |
| `TerminalCommand` | today (gotty) | step 5: an exec into the pod through the API | today (SSH) | step 5: a local shell | step 5: SSH to the partition's host (the on-premise command) | hook `terminal`, stdout: the command |
| `DefaultContainer` | today (`container#db`, `container#app`) | step 5: the pod's database container name | step 5: no container: the service unit's name, the shell opens on the host | step 5: the same | step 5: the partition | hook `terminal` |
| `HostOrchestrator` (step 3b, 10.4) | not applicable (below) | not applicable | not applicable | not applicable | not applicable | hook `host-*` |

**The frozen flag.** Where the orchestrator has no freeze (Kubernetes, the hosts, the
partitions, OpenSVC v2), `FreezeDatabaseService` sets a server cookie `freeze` (the cookie
mechanism of `createCookie`, as `cookiePGCapPending`) that replication-manager's own
orchestration honours: no automatic rejoin, no restart, no reprovision of a frozen server
from the monitor, and the state WARN0342 (2.4) on the server while it is set;
`UnfreezeDatabaseService` removes the cookie and the state. The rolling loop freezes before
its stop and unfreezes after its start on every backend, so what the OpenSVC v3 freeze
protects (opensvc/om3#1142) is protected everywhere repman is the one that acts.

**Not applicable, and why** (the only cells allowed to answer `ErrOrchestratorNotSupported`
once the steps have landed):

| Method | Backends | Why | What a dependent caller does |
|---|---|---|---|
| `HostOrchestrator` (`StopHost`, `StartHost`, `RebootHost`, `HostStatus`) | OpenSVC, Kubernetes, on-premise, localhost, SlapOS | the backend does not own the machine under the server; only a hypervisor backend (Proxmox, 10.4) or the client's script does | the rolling upgrade with `prov-db-rolling-upgrade-host` on such a backend opens WARN0342 naming the server and skips the host step |
| `AbortDatabaseService`, `AbortProxyService`, `AbortAppService`, `Clear*InstanceState` | OpenSVC through the collector API (v2) | the v2 API has no abort and no instance-state clear; v2 is not developed further | the API action answers 501 with the reason; no state, the user asked |
| `secret-check`, `secret-remove` answering exit 3 | script | the client's tooling keeps no copy of the secret to check or remove | the drift check records WARN0275 as unverifiable and does not rewrite; the unprovision logs the absence |
| `RemoveDatabaseBootstrapOption` | Kubernetes, on-premise, localhost, SlapOS, script | no service definition holds a bootstrap start option: the bootstrap is the empty member list of the rendered configuration, rendered again at each start (Kubernetes: by the init container of each pod start) | the provisioning (`endGaleraBootstrap`) logs it at debug: there is nothing to remove |

Everything marked **step N** is a gap the inventory found: the operation another backend has
and this one lacks silently today. The matrix test (5.3) carries each cell with its status
(`implemented`, `todo` with the step, `notApplicable` for the table above) and a step cannot
land while a cell it owns is still `todo`.

### 2.6 One dispatch layer, one set of states (F7, T3, T5)

The maintainer's expectation of the single interface: **what the orchestrators do becomes
trackable by the state machine.** The requirement, stated: every orchestrator call goes
through the registry and its dispatch layer (`cluster.Orchestrator()`,
`cluster.orchestrator(server)`, `cluster.proxyOrchestrator(prx)`, the per-server sequence of
10.2), and **that layer is the only place where orchestration states open and close**,
uniformly for every backend, per target (server, proxy, app, cluster) and per operation. A
backend returns errors and values; it never opens a state, never logs as the only trace. One
set of codes for all backends, in the existing numbering, the existing ones reused:

| Condition | State | Level | Opened by the dispatch layer when | Cleared when |
|---|---|---|---|---|
| running | WARN0329 (INFO) | server, proxy, app, cluster | an operation starts: `Orchestrator %s: %s of %s running since %s` (the start time kept in the state) | the operation returns |
| failed | ERR00149 (ERROR) | the target | the backend returned an error: `Orchestrator %s: %s of %s failed: %s`, the backend's error text | the next successful operation of the same kind on the target |
| refused, not supported | WARN0331 (WARNING) | the target | a caller depended on an operation the backend answers `ErrOrchestratorNotSupported` to (2.3, pattern 3): `Orchestrator %s: %s not supported on %s, %s` (what the caller did instead) | the caller no longer needs it, or the configuration changes |
| slow | WARN0330 (WARNING) | the target | an operation runs past its threshold (`prov-orchestrator-slow-threshold`, seconds, default 300, T16): `Orchestrator %s: %s of %s running for %s, threshold %s` | the operation returns |
| unreachable | WARN0326 (WARNING) | cluster | `Check()` fails (2.4) | `Check()` succeeds |
| misnamed | WARN0327 (WARNING) | cluster | the configuration names an orchestrator wrongly (2.4, 3.3) | the configuration is fixed |
| frozen | WARN0342 (WARNING) | server | the frozen flag (2.5) | unfreeze |
| secret drift | WARN0275 (WARNING) | cluster | the shared secret differs from the reference (11.1) | the rewrite succeeds |
| proxy drift | WARN0328 (WARNING) | proxy | the proxy's runtime differs from its configuration (12.2) | they agree |

The dispatch layer wraps each call: it opens WARN0329 before, measures, opens WARN0330 past
the threshold, maps the return to ERR00149 or WARN0331 or clears, and logs the one line that
names the backend, the target, the operation and the duration (module `orchestrator`). The
GUI's orchestrator view reads these states per target: what is running, since when, what
failed and why, what the backend cannot do here, what drifted. An operator never has to open
a backend's log to learn one of those.

**The gap today:** the backend files open states themselves, 18 calls in 7 files
(`prov_k8s_db.go` 9, `prov_opensvc_app.go` 2, `prov_opensvc.go` 2, `prov_k8s_prx.go` 2,
`prov_opensvc_prx.go` 1, `prov_opensvc_db.go` 1, `prov_opensvc_cert.go` 1; the codes
WARN0212, WARN0215, ERR00082, WARN0275, WARN0099, WARN0045, WARN0046, ERR00109, ERR00110,
ERR00113 among them, several backend-specific). Each moves to the dispatch layer with the
step that routes its operation (the secret ones in step 2, the Kubernetes resource sensor's in
step 5), expressed in the codes above or kept as a general state the layer opens from the
backend's returned error. The dispatch lock (5.3) refuses a `SetState`, `AddState` or
`PreserveState` in a backend file from step 2 on, the 18 of today being the allowed list
that shrinks.

---

## 3. Configuration model (#333)

### 3.1 Named orchestrators

**Implemented** (decision 2, section 14): the blocks, their API and GUI, the compatibility of
3.2 and the load check of 3.4. The per-server override of 3.3 stays a later step.

A named orchestrator is a TOML table whose keys are **the same keys the flat configuration
uses today**, without renaming: the OpenSVC block carries `opensvc-host`,
`opensvc-admin-user`, `opensvc-user`, `opensvc-codeapp`, `opensvc-p12-certificate`,
`opensvc-p12-secret`, `opensvc-use-collector-api`, `opensvc-collector-account`,
`opensvc-v3-provision-delay`, `opensvc-image-force-pull`, `opensvc-use-orchestrated-start`,
`opensvc-register`, `prov-orchestrator-cluster`; the Kubernetes block `kube-config`,
`prov-kube-image-force-pull`, `prov-kube-storage-class`, `prov-kube-proxy-storage-class`,
`prov-net-cni-cluster`; the on-premise block `onpremise-ssh`, `onpremise-ssh-port`,
`onpremise-ssh-private-key`, `onpremise-ssh-credential` and the five
`onpremise-ssh-*-script`; the SlapOS block `slapos-config` and the `slapos-*-partitions`;
the script block the keys of section 4. One new key per block: `type`.

```toml
[orchestrator.infra1]
type = "opensvc"
opensvc-host = "collector.example:1215"
opensvc-admin-user = "hash_..."          # a secret, encrypted as in the flat form (F9)
opensvc-p12-secret = "hash_..."
prov-orchestrator-cluster = "infra1"

[orchestrator.infra2]
type = "kube"
kube-config = "/etc/replication-manager/kube/infra2.yaml"
prov-kube-storage-class = "fast"

[orchestrator.lab]
type = "script"
prov-orchestrator-script = "/usr/local/bin/repman-orchestrator"
prov-orchestrator-script-timeout = 600

[cluster1]
prov-orchestrator = "infra1"
db-servers-hosts = "db1,db2,db3"

[cluster2]
prov-orchestrator = "infra2"
```

Why the same key names (T19, T2): the synthesized orchestrator of 3.2 is then the identity
transform, the encryption of secrets (`GetDecryptedValue("opensvc-p12-secret")`) and the
immutable-key logic (`ImmuableMap`) apply by key name as they do today, and the user
documentation of each key stays valid. The alternative, short names inside the block
(`host`, `admin-user`), is a rename of fourteen keys and a second documentation.

Where it lives: in `config.Config` as `Orchestrators map[string]OrchestratorConfig`
(`mapstructure:"orchestrator" toml:"orchestrator" json:"orchestrators" scope:"server"`).
`OrchestratorConfig` is a struct with the `Type` field and the subset of the `Config`
fields above, with the same tags, so one `mapstructure` decode fills both. Every key is a
Viper key (T16): `orchestrator.infra1.opensvc-host`. Hot reload and the API: the blocks are
server-scope settings, changed through the global settings API and GUI (`GET/POST/DELETE
/api/orchestrators[/{name}]`, Swagger, grant `GrantGlobalSettings` in
`globalSettingsACLRules`; T6), immutable when set in `/etc` as every setting. They are
written by `repman.SaveCallBack()` only (T25).

Secrets of a block (F9, F10): every field tagged `secret:"true"` is encrypted with the local
key by one function, `EncryptOrchestratorBlockSecrets`, with the flat form's helper
(`EncryptSecretValue`: a user name stays readable, its password is encrypted), at load, on an
API change and again at the save; `IsEncryptedSecretValue` tells a stored ciphertext from a
clear value. The API view masks them (`RedactedOrchestratorBlock`), the event log carries the
ciphertext only. **Without a key** (no key file, or one repman cannot read) a secret cannot be
encrypted and is never written: the API change carrying it is refused (500,
`ErrOrchestratorSecretNoKey`, the error names the key, never the value), a peer's change
carrying a clear value is refused the same way, and a secret already held in clear in memory
(a file written before the key existed) is left out of `default.toml` with an ERROR line naming
`<block>.<key>`. It stays in memory for the backend until the restart. While a block holds a secret it cannot
encrypt, every API change of that block is refused the same way (500) until the secret is unset
(`unset`) or the key exists.

Discovery: `DiscoverClusters` (`server/server.go:1535`) treats every top-level table as a
cluster, except `default`, `saved-default` and `overwrite-default`. `orchestrator` joins
that list. A cluster named `orchestrator` is refused at load (6).

### 3.2 Compatibility: the synthesized orchestrator

An existing configuration carries `prov-orchestrator = "opensvc"` (a type) and the flat
keys at cluster level or in `[DEFAULT]`. It keeps working unchanged:

- When `prov-orchestrator` names no `[orchestrator.<name>]` block and is one of the five
  types, the registry builds a **synthesized orchestrator named after the type** from the
  cluster's flat keys. Its `Name()` is the type. Two clusters with the same type and
  different flat keys (two OpenSVC collectors) get two synthesized orchestrators, one per
  cluster, as today.
- A `prov-orchestrator` value equal to a block name uses that block.
- A block name equal to a type (`[orchestrator.opensvc]`) is refused at load: ambiguous.
- `prov-orchestrator-enable` keeps its meaning (which types the instance offers) and the
  GUI list (`GetOrchestratorsProv`) grows the named blocks beside the types.
- `GetOrchestrator()` keeps returning the string the configuration carries, so the 33
  dashboard uses and the regtest targets (`OrchestratorTarget`) match on it until the
  major; `cluster.Orchestrator().Type()` is what the code compares, never the name.

The flat keys are not deprecated by this design. They are the per-cluster form; the blocks
are the shared form. Deprecating the flat form is a separate decision for a later major.

### 3.3 Per-server override (a later step)

#333 and #338 want a server mapped to its own orchestrator. Today the only per-server
provisioning facts are ordered lists aligned on `db-servers-hosts` (`prov-db-agents`,
round-robin). The key, cluster level, `host=name` pairs, comma separated, as the
`prov-db-agents` family is a comma list:

```toml
[cluster1]
prov-orchestrator = "infra1"
prov-db-orchestrators = "db3=infra2"    # db1 and db2 stay on infra1
```

Resolution: `cluster.orchestrator(server)` returns the server's override, else the
cluster's. The orchestration layer resolves per server inside its loops
(`ProvisionServices`, `Unprovision`), so a cluster can span two OpenSVC collectors or an
OpenSVC and a Kubernetes site. `cluster.orchestrator(server)` exists from step 1 (it
returns the cluster's orchestrator until the key exists); the key itself comes after the
major's steps of section 5 (decision 2, section 8).

**The one rule.** A server may be placed on another orchestrator than its cluster's only
when the other servers of its cluster reach it at a private address: replication, the
proxies' backends and the monitor's connection use that address, and nothing else. The
rule is checked at load for each `host=name` pair (the server's host is an address of a
private range, or resolves to one) and refused with WARN0327 otherwise. It is a rule on
the addresses, not on the types: two OpenSVC sites, or an OpenSVC and a Kubernetes site,
are both allowed when the rule holds. The cluster-level facets (`Nodes`, `SecretStore`,
`InitCredentials`, `UnprovisionSecret`) run on every distinct orchestrator of the cluster
(the shared secret is written on each), so a server's init container logs in through its
own orchestrator's secret.

**The expected mechanism, outside replication-manager.** Two orchestrators each have a
gateway (the HAProxy replication-manager already provisions, or the site's own) with an
internal address. A tunnel between the two gateways, over those internal addresses, lets
each gateway route its orchestrator's private network to the other: the database servers
of one site reach those of the other at their private addresses, as they reach their own.
No database port is published; the nodes see nothing new (their routes do not change, the
gateway's do); replication-manager only needs each server's private address, which the
rule above requires. Backups and reseeds do not need the path: their streams go through
the receivers of replication-manager (the backup and reseed sockets of the monitor host),
on the connection the servers already have. The tunnel, its keys and its routes are the
infrastructure's and the orchestrators' job, not a replication-manager feature; this
document only states what replication-manager needs from them (a private address per
server) and what it checks (the rule).

**The tunnel, concretely: the OpenSVC `strongswan` template, om3 rc64 or later.** On
OpenSVC the gateway-to-gateway tunnel is the OpenSVC template `opensvc_template/strongswan`
v2: an IPsec (strongSwan) tunnel between the two gateways' internal addresses, routing each
side's private network to the other. It exists only on OpenSVC **om3 rc64 or later**. An
instance whose OpenSVC agents are older than om3 rc64 cannot use the per-server map: at load
the check reads the agents' version (`GetOrchestratorVersion`, the version the daemon reports)
and, below om3 rc64, refuses each `host=name` pair with WARN0327, the state text saying why
(`Server %s names orchestrator %s: the cross-orchestrator private path needs the OpenSVC
strongswan template, om3 rc64 or later, the agents run %s`). Deploying the template and the
tunnel stays out of replication-manager's scope: the infrastructure's operators instantiate
it on the gateways; replication-manager checks the version and the private address, nothing
more. On a non-OpenSVC orchestrator (a Kubernetes site, a hypervisor) the tunnel is the
site's own, and only the private-address rule applies.

The proxies and apps follow the cluster orchestrator; there is no per-proxy override (the
HAProxy standby exception of `proxyServiceOrchestrator` stays as the one routing rule,
expressed as the localhost orchestrator).

### 3.4 Load-time validation

The registry (`cluster.newOrchestratorList()`, built in `cluster.Init` beside
`newProxyList()`) refuses at load, with a WARN0327 state and the cluster held in the
"configuration invalid" condition it already has for a bad topology: an unknown type, an
unknown name, a name equal to a type, a per-server override whose server has no private
address (the rule of 3.3), a script path that is not an executable file. It never calls `log.Fatalln` (`cluster/cluster.go:1116` does
today for an unknown orchestrator: F2).

---

## 4. The script backend (#338)

Type `script`. A first-class backend, not a hook: when a cluster's orchestrator is of type
`script`, every method of section 2 runs the one configured executable with the operation
as its first argument. The client owns the whole provisioning (F6); replication-manager
keeps the orchestration (order, cookies, states, waits).

### 4.1 Settings (T16, T19)

| Key | Type | Default | Meaning |
|---|---|---|---|
| `prov-orchestrator-script` | string | "" | path of the executable; required for the type |
| `prov-orchestrator-script-timeout` | int (seconds) | 600 | one invocation's budget; `provision` and `unprovision` use it, the others use a third of it, as `backup-restic-timeout` is one number for the family |
| `prov-orchestrator-script-env` | string | "" | `KEY=VALUE,KEY=VALUE` added to the environment, for the client's own parameters (an API endpoint, a site name); never a secret, which belongs in `secret-kv` and reaches the script through the versioned store |

The three keys live in the flat form (cluster level or `[DEFAULT]`) and in an
`[orchestrator.<name>]` block of `type = "script"`, as every other backend's keys.

### 4.2 Contract

**Invocation**: `<script> <action> <kind> <host> <port> <cluster>`. The positional form of
the existing hooks (`cluster/prov_scripts.go`: host, port, user, password, cluster) minus
the credentials, which never go on the command line (F10: visible in `ps`).

- `action`: `provision`, `unprovision`, `start`, `stop`, `restart`, `freeze`, `unfreeze`,
  `update-service-config`, `refresh-service-definition`, `upgrade`, `service-definition`,
  `service-image`, `working-node`, `rotate-passwords`, `nodes`, `storages`, `traits`,
  `layout`, `check`. One action per method of section 2; the method name in kebab case
  without the kind.
- `kind`: `database`, `proxy`, `app`, `cluster` (for `nodes`, `storages`, `check`,
  `rotate-passwords`, `traits`).
- `host`, `port`: the service's; empty for `cluster`.

**Environment**: `cluster.GetExecEnv()` as every script hook gets today
(`REPLICATION_MANAGER_URL`, `REPLICATION_MANAGER_USER`, `REPLICATION_MANAGER_PASSWORD`,
`REPLICATION_MANAGER_CLUSTER_NAME`), plus:

| Variable | Value |
|---|---|
| `REPLICATION_MANAGER_ORCHESTRATOR` | the orchestrator's name |
| `REPLICATION_MANAGER_ORCHESTRATOR_WIRE_VERSION` | the contract's wire version (below), from 2 on: an executable of another wire refuses the run |
| `REPLICATION_MANAGER_ACTION`, `REPLICATION_MANAGER_KIND` | as argv, for scripts that read env only |
| `REPLICATION_MANAGER_SERVER_HOST`, `REPLICATION_MANAGER_SERVER_PORT`, `REPLICATION_MANAGER_SERVER_NAME`, `REPLICATION_MANAGER_SERVER_ID` | the service |
| `REPLICATION_MANAGER_DB_USER`, `REPLICATION_MANAGER_DB_PASSWORD` | the database credential (#338: "bdd user, bdd password"), in the environment only |
| `REPLICATION_MANAGER_PROXY_USER`, `REPLICATION_MANAGER_PROXY_PASSWORD` | for `kind = proxy` |
| `REPLICATION_MANAGER_FORCE_PULL`, `REPLICATION_MANAGER_KEEP_IMAGE` | `true`/`false` for `update-service-config` and `refresh-service-definition` |
| `REPLICATION_MANAGER_NODE`, `REPLICATION_MANAGER_RID` | for `restart` and the app actions |
| `REPLICATION_MANAGER_NEW_PASSWORD` | for `rotate-passwords` |
| the `prov-orchestrator-script-env` pairs | as given |

The existing hook variables of the resize scripts (`REPMAN_*`, `cluster/prov_scripts.go`)
keep their names there; the backend uses the `REPLICATION_MANAGER_*` prefix of
`GetExecEnv` (T19: the prefix of the environment this process exports). Unifying the two
prefixes is not in this design.

**Standard input**: for `kind = database`, the JSON of the server as the API serves it
(`GET /api/clusters/{cluster}/servers/{server}`, the `ServerMonitor` marshalled with its
`json` tags: `Pass` is `json:"-"` already, so the password is absent, F10). For `proxy`,
the proxy's JSON (`Pass` is `json:"-"` too); for `app`, the app's; for `cluster`, the
cluster's configuration JSON as `GET /api/clusters/{cluster}` serves it, with the secrets
redacted as that endpoint redacts them (as implemented: the cluster's identity only, 14.2). The
script may ignore stdin.

**Standard output**: logged line by line at DEBUG in module `orchestrator`, attributed to
the server (`server.copyLogs`) as the hooks do. Actions that answer something read stdout
as data: `nodes` and `storages` a JSON array (`[]Agent`, `[]Storage`); `service-definition`
raw bytes; `service-image`, `working-node` the last non-empty line; `traits` a JSON object
with the field names of `OrchestratorTraits`; `layout` a JSON object with the field names
of `ServiceLayout`; `check` nothing. **Standard error** is logged at WARNING line by line.

**Exit codes**: `0` success; `3` not supported (`ErrOrchestratorNotSupported`: the caller
takes its generic path or refuses, 2.3); `4` refused for good by the infrastructure (a
credential, a privilege, no such machine: a failure as below, wrapping `ErrOrchestratorRefused`,
that a wait does not retry: the rolling host step's wait for a rebooted host stops at once); any
other non-zero, or a kill on timeout, is a failure: the error carries the action, the host and the last stderr line, state ERR00149
opens on the server (2.4), and the operation reports the error to its caller exactly as a
Kubernetes API error would.

**Logging (F11)**: the full command line is logged at INFO before the run, as the hooks
log theirs; it carries no secret, so no masking is needed. The environment is not logged.
The user reproduces the action by running the same command with the same
`REPLICATION_MANAGER_*` environment, the credentials supplied by hand.

**Concurrency**: the backend runs one script per method call; the orchestration layer
already runs provisioning per server in parallel under `provisioningMutex`. A script that
cannot run concurrently takes its own lock. Each run has the timeout above: no run blocks
the monitor without a deadline (F2).

**Wire version** (`pluginsig.OrchestratorWireVersion`, signed into each delivered executable,
14.2): the version of this contract, raised when what an executable receives changes in a way an
older one would misread.

| Wire | What it carries |
|---|---|
| 1 | the host actions of a database server's VM (14.3) |
| 2 | the host actions of a proxy's VM too: `provision-host`, `unprovision-host` and `host-status` with `kind = proxy` (`prov-proxy-host-template`; ProxySQL and HAProxy proxies, `proxyGetsHost`), the proxy's size and data directory, and `REPLICATION_MANAGER_HOST_PORTS`, the service's TCP ports. An executable of wire 1 knew no proxy (one created a database's VM for it) |

A replication-manager runs a delivered executable of its own wire only: another wire is refused
before anything is asked of it, even where no public key is configured to verify signatures (the
signature trailer's meta is read, not verified, by `pluginsig.ReadMeta`). An unsigned executable
carries no wire: wherever the public key is configured (every package and image ships it) it is
refused as unsigned before the wire is asked; with no key (a source or development build) no
plugin is verified, as before, and only the executable's own check of
`REPLICATION_MANAGER_ORCHESTRATOR_WIRE_VERSION` (wire 2 and later) stands. Signal18 never
delivered an unsigned one: the orchestrator family was added after the embedded signature. The
refusal is a state: ERR00149 for each host action that needed the executable (`refused`, the
executable and both wires named) on its server or proxy; the provisioning that asked for a VM stops
with the reason, the unprovisioning keeps the VM and its entry. Any other action takes
replication-manager's own path, as the delivered executables' exit 3 to it gives, and opens nothing:
nothing failed (that holds because they implement the host actions only, `hostActions`, which
`TestHostActionsListed` keeps equal to the contract's host actions: a delivered executable that
implements a service action needs a refusal to fail that action instead). A refusal is the
executable's, not the action's: the next call that finds the executable accepted, or gone, closes
every refusal of the orchestrator, whatever action then runs (an exit 3 never closes a failure, so a
refusal kept until "the same action succeeds" could outlive its cause). Only a call looks at the
executable, never the monitoring tick (verifying a signature reads the whole binary): on Proxmox the
creation of a VM or the destruction of a recorded one, on the script and OpenStack backends any
action. An installation fixed in between keeps its ERR00149 until that next call. A client's own
script (`prov-orchestrator-script`)
is not signed and carries no wire: its author follows this table, and may check
`REPLICATION_MANAGER_ORCHESTRATOR_WIRE_VERSION`, as the delivered executables do (their contract
module refuses a run of another wire, the replication plugins' rule). The plugin build signs an
executable only for the wire its manifest declares (`"wire"`, none = 1;
`share/scripts/orchestrator_wire_check.sh` in `make plugins-enterprise`): an executable whose source
does not speak this build's wire is never signed for it, and a publishing build fails instead.

### 4.3 What #338 asked that this changes

#338 lists "bdd user, bdd password" as script parameters: they are passed, in the
environment, not on the command line (F10). #338 lists "json representation of the
replication-manager server (the database password is hidden)": on stdin, as the API
already redacts it. #338 wants "the default orchestrator for a cluster should be call
external scripts": today the default is `onpremise` (`opensvc` when built with OpenSVC).
Changing the default is a user-visible change; it is decision 3 of section 8 and, if taken,
belongs in section 6.

---

## 5. Migration plan

Strangler: the interface and the registry arrive first with every backend behind an
adapter that calls today's methods; then one operation group per pull request moves its
callers to the interface and deletes its switches; the backend methods move file by file
(`prov_opensvc_db.go` -> `orchestrator_opensvc.go` and so on) as their callers disappear.
Each step leaves `develop` releasable: the interface and the switches coexist until a
group's switches are all gone, and that group's regtests run on both paths before the
switches are deleted.

The regtest matrix per step (T13) is: **OpenSVC** on the dev instances (the regtest
framework on a provisioned cluster), **Kubernetes** on a `kind` cluster (the Kubernetes
provisioning was verified against `kind`, `KUBERNETES_PROVISIONING.md`; no CI job runs it
today, so the first step adds the `kind` job to the regtest workflow), **on-premise** with
the Docker regtest framework (real MariaDB, MySQL and Percona containers, the on-premise
backend driving them over SSH or, from step 7, the script backend driving `docker`). The
localhost and SlapOS backends have no regtest and get none here: localhost is the
developers' path, SlapOS is cookie-only; both are covered by the matrix unit test.

| Step | Pull request content | Switches removed | Regtests (T13) | Unit tests |
|---|---|---|---|---|
| 0 | this document | 0 | - | - |
| 1 | `cluster/orchestrator.go`: the interfaces of 2.1, `ErrOrchestratorNotSupported`, the states of 2.4 in `config/error.go`; five adapters (`orchestrator_opensvc.go`, `_k8s.go`, `_onpremise.go`, `_localhost.go`, `_slapos.go`) that call today's methods; `newOrchestratorList()` building the synthesized orchestrator per cluster (3.2); `cluster.orchestrator(server)`; the `DatabaseOrchetrator` stub deleted. No caller changes. | 0 | the full suite once per orchestrator, unchanged behaviour expected | `TestOrchestratorMatrix` (5.3); compile-time `var _ Orchestrator = (*openSVCOrchestrator)(nil)` per backend; `TestOrchestratorSynthesized`: a flat configuration and its block form build equal orchestrators |
| 2 | database lifecycle through the interface: `ProvisionServices`, `InitDatabaseService`, `Unprovision`, `UnprovisionDatabaseService`, `Start`, `Stop`, `StopClean`, `Restart`, `Freeze`, `Unfreeze`, `UpgradeDatabaseService` in `cluster/prov.go`; the `errorChan` sends leave the five backends (2.2); the localhost stop bug of 1.1 fixed by construction | ~55 (prov.go) | OpenSVC: provision, unprovision, start/stop, restart with rid, rolling restart; Kubernetes on kind: `testK8SStopStartDatabaseService`, `testK8SProvisionSchedulerVolumeBinding`, `testJobsRoundTrip`; on-premise: the failover and switchover suite with `prov-db-*-script` hooks set | `TestProvisionReportsOnce` (one send per operation, from the orchestration layer); the existing `prov_unprovision_test.go`, `prov_opensvc_start_timeout_test.go`, `prov_k8s_concurrent_start_test.go` rewired on the adapters |
| 3 | **proxy and app services on every backend** (the maintainer's rule, 2.5) and **a route changed at runtime materialized in the configuration** (section 12: `prov-proxy-apply-dynamic-config` and `prov-proxy-config-change-script` modelled on `prov-db-apply-dynamic-config`, the refusal with WARN0328, the drift check per tick, the on-premise HAProxy file first): `InitProxyService`, `UnprovisionProxyService`, `StartProxyService`, `StopProxyService`, `InitAppService` through the interface with `cluster.proxyOrchestrator(prx)` (9.4); `RestartProxyService` and `ProxyServiceImage` added to the facet; on-premise MaxScale and shard proxy on the host (the distribution repositories, `GetProxyConfig`), localhost the same as processes, SlapOS's empty provision and unprovision filled (the partition's service through the host session, the error returned); `ProxyWorkingNode`, abort and clear on every backend; the app services as a Deployment on Kubernetes, a container on the agent host over the session on on-premise (or a host process without an image), the same locally, a partition service on SlapOS, their routes on the cluster's own HAProxy; the 15 direct OpenSVC app, abort and clear calls of `server/api_app.go`, `api_proxy.go`, `api_database.go` and `mcp/tools_app.go` go through `AppOrchestrator` / `ProxyOrchestrator` and answer 501 on `ErrOrchestratorNotSupported` (the MCP "OpenSVC only" strings go) | ~25 | OpenSVC: `testAppConditionalVariablesOpenSVC`, `testAppConditionalProxiesOpenSVC`, proxy provision and start/stop; Kubernetes: proxy provision on kind; on-premise: proxy start/stop hooks | `TestAppActionsRefusedWithoutAppOrchestrator` (a guard test as `cluster_tst_proxy_guard_test.go`) |
| 3b | the Proxmox API backend (10.4): the `HostOrchestrator` facet and its four matrix rows, `HasHost`, the host step of the rolling upgrade behind `prov-db-rolling-upgrade-host`, the client's `prov-db-host-upgrade-script` hook, `orchestrator_proxmox.go` over the on-premise service operations, its configuration keys, the script backend's `host-*` actions | 0 | the rolling upgrade with the host step on a Proxmox lab or the client's cluster (10.4); the on-premise framework for the sequence without a host | `TestProxmoxHostFacet` against a fake Proxmox API, `TestRollingSequenceHostStep` on a recording fake backend (reboot between stop and upgrade, timeout, server without a vmid) |
| 4 | service definition (#1775): `UpdateDatabaseServiceConfig`, `UpgradeDatabaseDeploymentOnStart` -> `RefreshDatabaseServiceDefinition`; the Kubernetes full-spec refresh and the on-premise config push written; the generic action `update-service-definition` on servers and apps (Swagger, ACL `GrantProvDBProvision` / the app grant, GUI button renamed), `update-opensvc-template` kept as an alias until the major; `cluster_roll.go`, `cluster_roll_plan.go` use the method on every orchestrator | ~15 | OpenSVC: rolling upgrade, `testOpenSVCUpgradeWarnRecovery`, `testRollingReprovReseed`; Kubernetes on kind: rolling upgrade with a changed `prov-db-docker-run-args` observed in the pod spec; on-premise: `rollingUpgradeOnPremise` with the SSH upgrade script | `TestRefreshDefinitionRendersCurrentConfig` per backend with the fake clients already used by `prov_k8s_*_test.go` |
| 5 | inventory, secrets, terminal, traits, layout: `initOrchetratorNodes` (no `Fatalln`), `Storages`, `NodeStats`, `store_orchestrator.go` through `SecretOrchestrator`, `ProvisionRotatePasswords`, `cluster_user_rotate.go`, `UnprovisionSecret` on Kubernetes written, `server_tty.go` and `api.go` through `TerminalOrchestrator`, the ~40 capability checks of 1.5 through `Traits()`, the path switches of `srv_cnf.go`, `srv_get.go`, `prx_get.go`, `app_get.go`, `configurator.go` through `Layout()`; the resizer selection through the orchestrator | ~75 | OpenSVC: rotation (`testProvisionReplicationUser`, the secret-versions tests), terminal; Kubernetes on kind: rotation, unprovision leaves no Secret; on-premise: the SSH terminal, the dbjobs WARN0170 gate | `TestTraitsMatchLegacyChecks`: for each of the five types, each trait equals the boolean the deleted check computed; `TestLayoutMatchesLegacyPaths` |
| 6 | configuration model (3.1, 3.2, 3.4): `Orchestrators` in `config.Config`, `[orchestrator.<name>]` reserved in `DiscoverClusters`, `prov-orchestrator` accepting a name, load-time validation, the orchestrators API, Swagger, ACL and GUI page | 0 | the full suite on a configuration converted to blocks, and on the flat one | `TestOrchestratorNamedResolution` (name, type, unknown, ambiguous), `TestOrchestratorConfigRoundTrip` (save and reload of a block, secrets encrypted) |
| 2 (secrets) | the secret facet on every backend (section 11), in the same pull request as step 2's lifecycle routing or the next one: `hostCredentialStore` for on-premise (the credentials directory on each database host over the SSH session of the provisioning), `localCredentialStore` for localhost, the on-premise store over the SlapOS channel for SlapOS, the Kubernetes `UnprovisionSecret` and drift check; `orchestratorStoreWriter`, `initCredentials`, `ProvisionRotatePasswords`, `checkOpenSVCRootPassword` and `checkInitCredentials` become calls of `cluster.Orchestrator()`'s secret facet and lose their type switches; the step 1 adapters' not-supported writers are the recorded gap this step closes | ~15 (store_orchestrator.go, cluster_secret_kv.go, cluster_user_rotate.go, prov.go rotate) | on-premise framework: provision writes the directory, the jobs run with the key from it, a rotation rewrites it with `_OLD`, the drift check opens and clears WARN0275, unprovision removes it; OpenSVC and Kubernetes rotation unchanged | `TestHostCredentialStoreWriteAll` on a fake SSH session, `TestRotationRewritesHostCredentials`, the matrix test rows of 2.5 turned to implemented |
| 2b | the script backend (4) as `orchestrator_script.go`, in the same pull request as step 2 or the next one: the first client of the interface needs it (section 10), so it is the first new backend, before any other work on the proxies, the apps or the configuration model; the rolling restart, upgrade and reprov per-server sequence goes through the interface in the same step (10.2); its secret facet is the five hooks of 11.3 | 0 | on-premise framework with `prov-orchestrator = "script"` and a reference script `share/scripts/orchestrator-docker.sh` that drives `docker` for the regtest containers: the failover, switchover, provision and rolling suites | `TestScriptOrchestratorContract` with a fake script: argv, env, stdin JSON without password, exit 0/3/other, timeout kill, stdout data actions, no secret in the logged command; `TestRollingSequenceHooks`: the per-server sequence calls the interface in the order of 10.2 on a recording fake backend |
| 7 | the reference script run on a real on-premise cluster (the client case of section 10), its findings folded into section 4 | 0 | the client's own rolling upgrade, observed | - |
| 8 (the major) | the remaining switches deleted; `update-opensvc-template` alias removed; `GetOrchestrator()` returns the name, `GetOrchestratorType()` the type, the dashboard and `OrchestratorTarget` moved to the type; the backend files renamed | the rest (~25: the explicit refusals that stay as `Traits` tests, `GetOrchestratorsProv`) | the full matrix | `TestNoOrchestratorDispatchOutsideRegistry` (5.3) made strict |
| later | the per-server override (3.3): `prov-db-orchestrators`, the private-address rule checked at load, the cluster-level facets run on every distinct orchestrator of the cluster | 0 | two orchestrators of the regtest framework (two Docker networks, a route between them) with one server on the second | `TestOrchestratorPerServerRule` (private address accepted, public refused, unknown name refused) |

Step order is not negotiable in four places: 1 before everything, 2 before 4 (the refresh
rides the rolling loop that step 2 rewires), 2b right after 2 (the script backend is the
first new backend because a paying client's rolling upgrade needs it, section 10, so it
does not wait for the configuration model: in its flat form, `prov-orchestrator = "script"`
and the three keys of 4.1 at cluster level, it needs no block), and 3 after 2b (the Proxmox
backend, the objective of this work, rides the rolling sequence 2b proves on the client's
cluster). Steps 3b, 5 and 6 can be reordered. The per-server override comes after the major, when a client case brings the two
orchestrators and the path between them (3.3).

Issue tracking (T9): #333 covers steps 1, 2, 3, 5, 6; #1775 step 4; #338 step 7. The gaps
of 2.5 marked **write** are filed as issues when their step opens, with `opensvc`,
`Kubernetes`, `onpremise` labels, not now (no issue for undelivered work). One open pull
request per step and per session (T29).

### 5.3 The two tests that lock the matrix

`TestOrchestratorMatrix` (`cluster/orchestrator_matrix_test.go`): a table of every (type,
method) with the expected status `implemented`, `notSupported`, `todo`. For each cell it
calls the method on the backend built from a minimal `config.Config` with a fake client
(the Kubernetes fake clientset already used by `prov_k8s_test.go`; an OpenSVC collector
stub; a script that exits 3) and asserts `implemented` returns no
`ErrOrchestratorNotSupported`, `notSupported` returns it, `todo` is listed in the document.
A new method added to the interface without a row fails the test: the matrix of 2.5 and the
test are one.

`TestNoOrchestratorDispatchOutsideRegistry` (`cluster/orchestrator_dispatch_test.go`):
parses the `cluster`, `server` and `mcp` packages with `go/ast` and fails on a comparison
to `config.ConstOrchestrator*` or a call to a backend-prefixed method (`OpenSVC*`, `K8S*`,
`OnPremise*`, `Localhost*`, `SlapOS*`) outside the allowed files (the adapters, the
registry, the explicit-refusal list). The allowed list shrinks at each step and is empty
at step 8. This is the lock: a switch cannot come back.

---

## 6. What the next major changes for users, and the off-switch (T14)

Nothing changes for a configuration that is not touched: the flat keys and
`prov-orchestrator = "<type>"` keep working through the synthesized orchestrator (3.2),
with the same behaviour on every operation that works today. The changes:

- A cluster named `orchestrator` is refused at load (the TOML table is reserved, 3.1).
- The API action `update-opensvc-template` (servers and apps) is renamed
  `update-service-definition`; the old path answers until the major and is removed at the
  major. The dashboard button carries the new name from step 4.
- `GET /api/clusters/{cluster}` returns `provOrchestrator` as the configured value (a type
  or a name); `provOrchestratorType` is added. At the major the dashboard switches to the
  type for its show/hide logic.
- An unknown `prov-orchestrator` value no longer falls back to `onpremise` with a log line
  (`SetProvOrchestrator`) nor kills the process (`initOrchetratorNodes`): the cluster loads
  with WARN0327 and no provisioning action (3.4).
- Operations that were silent no-ops on a backend (1.1 to 1.7) either work (the **write**
  cells of 2.5) or answer "not supported" explicitly: an API caller sees HTTP 501 where it
  saw 200 with nothing done. The localhost stop calls the localhost stop.
- The MCP app tools answer the same "not supported" error on every non-OpenSVC
  orchestrator as today, from the sentinel instead of a string check: no change for the
  caller.
- The default `prov-orchestrator` does not change (`onpremise`, `opensvc` on a build with
  OpenSVC): the script backend is an opt-in type (decision 3, section 8).

Off-switch during the transition: `prov-orchestrator-legacy-dispatch` (bool, default
`false`, `scope:"server"`). When true, the orchestration layer calls the switch-based
functions of the current release for the operation groups whose step landed in that
release, instead of the interface. It exists for one release per step (the release that
carries the step), is removed when the step's switches are deleted (the next release), and
is documented as such. It is a refactor's safety net, not a feature switch: the interface
is not a feature a user turns off, and the perpetual-monitoring laws are untouched by it
(no state, buffer or bound depends on the dispatch). The script backend, the named blocks
and the per-server map are features and need no switch beyond not configuring them
(`type = "script"`, a block, `prov-db-orchestrators` empty).

---

## 7. Documentation and interfaces to ship with each step (T6, T8)

- User documentation (docs.signal18.io): the named orchestrators and the `[orchestrator]`
  table (step 6), the script backend contract (step 7), the generic
  `update-service-definition` action (step 4), the two new states (step 1).
- This document is updated at each step: the inventory rows of a group removed, the matrix
  cells moved from **write**/**today** to **implemented**.
- Swagger regenerated for every new or renamed endpoint (`doc/implementation/server/API_SWAGGER.md`).
- The dashboard: the orchestrators page in Settings (step 6), the renamed action (step 4),
  the type-based show/hide (step 8), and in step 3 the proxy configuration switch and its hook
  beside `prov-db-apply-dynamic-config` in the cluster settings, with "runtime differs from
  configuration" (WARN0328) on the proxy's card (section 12).

---

## 8. Decisions (taken by the maintainer, 2026-11-18)

1. **Synchronous backends (2.2): yes.** The backend methods return their error; the
   `errorChan` goroutine wrapper lives in `cluster/prov.go` only; done in step 2. This
   removes the ~90 sends from the backends and closes the #1769 class by construction.
2. **Configuration (3): yes to the blocks, the override later.** Top-level
   `[orchestrator.<name>]` blocks carrying today's key names, `prov-orchestrator` naming a
   block or a type, a flat configuration synthesized into an orchestrator named after its
   type. The per-server override `prov-db-orchestrators` stays in the design as a later
   step (after the major), gated on one rule and not on a mechanism: a server may be placed
   on another orchestrator only when the other servers of its cluster reach it at a private
   address (3.3). The path between the orchestrators is the infrastructure's job.
3. **Script backend (4): opt-in type in this major.** `onpremise` stays the default
   (`opensvc` on a build with OpenSVC); revisited once the reference script has run on a
   real cluster.

Open points, kept open (the Kubernetes column of the matrix is under a separate review):
whether `NodeStats` on Kubernetes reads the metrics API or stays `n/a`; the name of
the generic action (`update-service-definition` here, `update-service-template` in
#1775).

---

## 9. Step 1, scoped: the interface, the registry, the adapters

The first implementation pull request. It changes no caller and no behaviour: after it,
every switch of section 1 still runs; the interface exists beside them, implemented by
five adapters that call today's methods, and the two tests of 5.3 exist with their
allowed list equal to today's inventory. It references #333 (T9).

### 9.1 Files

| File | Content |
|---|---|
| `cluster/orchestrator.go` | rewritten: the seven interfaces of 2.1, `OrchestratorTraits`, `ServiceLayout`, `Storage`, `NodeStats`, `TerminalTarget`, `TerminalRequest`, `TerminalCommand`, `ErrOrchestratorNotSupported`, `notSupported(op string, orch OrchestratorInfo) error` (the wrap helper). The 2021 `Orchetrator` struct, `DatabaseOrchetrator` and `orchestratorList` are deleted. |
| `cluster/orchestrator_registry.go` | `newOrchestratorList()` called from `cluster.Init` beside `newProxyList()`; `cluster.Orchestrators map[string]Orchestrator` (the synthesized one under its type name) and its `orchestratorsMutex`; `cluster.Orchestrator() Orchestrator` (the cluster's, built on the spot when `prov-orchestrator` changed since `Init`, a `nullOrchestrator` for an unknown type: never nil); `cluster.orchestrator(server *ServerMonitor) Orchestrator` (returns the cluster's until 3.3 exists); `orchestratorConfig` and `synthesizedOrchestratorConfig` (the flat keys as a block, test only); `unsupportedOrchestrator`, the base every adapter embeds: a method an adapter does not declare falls through to it and answers the sentinel, so "not supported" is the absence of a method, visible in the file; `notSupportedStore`; `awaitProvisioning`; `databaseLayout`, `proxyLayout` (today's getters). The load-time refusal of an unknown type with WARN0327 instead of `log.Fatalln` is NOT in this step (it is a behaviour change: step 5). |
| `cluster/orchestrator_opensvc.go` | `type openSVCOrchestrator struct{ unsupportedOrchestrator; cluster *Cluster; name string }`; every method calls the existing `OpenSVC*` method or the existing helper (`openSVCStore`, `openSVCCurrentDatabaseImage`, `GetDatabaseServiceConfig`, `OpenSVCGetPoolInfoList`, `GetGottyServer`); `Freeze`/`Unfreeze` call `FreezeDatabaseService`/`UnfreezeDatabaseService` (the v2 nil kept, documented); `RefreshDatabaseServiceDefinition` is the v3 `OpenSVCUpdateDatabaseTemplate` with the `keepImage` rule, `notSupported` on v2; `RestartDatabaseService` with an empty `rid` returns `notSupported` (the caller's stop-wait-start stays in prov.go); `UpgradeDatabaseService` and `RefreshProxyServiceDefinition` are not declared (2.5). The methods that today report on `errorChan` (the database, proxy and app provision and unprovision) go through `awaitProvisioning`: `go run(); return <-cluster.errorChan`, received on the cluster's channel under the caller's `provisioningMutex` exactly as the switch statements receive it today (a private channel is not possible while the sends are inside the backends); the adapter is synchronous and today's code is untouched until step 2 removes the sends and deletes the helper. |
| `cluster/orchestrator_k8s.go` | `type k8sOrchestrator struct{ cluster *Cluster }`; the `K8S*` methods; `Storages` from `K8SGetStorageClasses`; `DatabaseServiceDefinition` from `K8SGetDatabaseManifests`; `Freeze`, `Unfreeze`, `NodeStats`, `DatabaseServiceImage`, `DatabaseWorkingNode`, `UnprovisionSecret`, the app methods, `Abort`/`Clear`, `TerminalCommand` return `notSupported` (the **write** cells of 2.5 are not written here). |
| `cluster/orchestrator_onpremise.go` | `type onPremiseOrchestrator struct{ cluster *Cluster }`; `OnPremise*` methods, `UpgradeDatabaseService` from `OnPremiseUpgradeDatabaseService`, `TerminalCommand` from `OnPremiseGetSSHKey` and the SSH command of `server_tty.go` (moved as a helper, the handler still builds its own in this step); the rest `notSupported`. |
| `cluster/orchestrator_localhost.go` | `type localhostOrchestrator struct{ cluster *Cluster }`; `Localhost*` methods; `StopDatabaseService` calls `LocalhostStopDatabaseService` (the adapter is correct; the switch keeps calling the on-premise stop until step 2, so no behaviour changes in this step: the discrepancy is a row of the matrix test marked `legacyDiffers`). |
| `cluster/orchestrator_slapos.go` | `type slapOSOrchestrator struct{ ... }`; the `SlapOS*` database methods and the proxy start and stop; the proxy provision and unprovision are not declared: today's methods are empty and never report (2.5). |
| `config/error.go` | ERR00149, WARN0326, WARN0327 texts (2.4). Not raised by anything in this step. |
| `cluster/cluster.go` | the `Orchestrators` field and its mutex; the `newOrchestratorList()` call in `Init` beside `newProxyList()`. |
| `server/server_tty.go` | its three `terminalTarget*` constants read `cluster.TerminalTarget*` (the one cross-package move). |
| `cluster/orchestrator_matrix_test.go` | `TestOrchestratorMatrix`, `TestOrchestratorNullAnswersEveryMethod` (9.3). |
| `cluster/orchestrator_dispatch_test.go` | `TestNoOrchestratorDispatchOutsideRegistry` (9.3) with the allowed list equal to the measure of today: 710 lines in 75 files. |
| `cluster/orchestrator_registry_test.go` | `TestOrchestratorSynthesized`, `TestOrchestratorRegistryBuildsEveryType`, `TestOrchestratorResolvesClusterOrchestrator`, `TestOrchestratorNotSupportedWraps`. |

No other change in `server/`, `mcp/`, `regtest/`, `config/config.go` (no new setting: the
off-switch of section 6 arrives with step 2, the first step that reroutes a caller), no
Swagger, no ACL, no GUI (no endpoint changes), no user documentation (nothing a user can
see; T8 is satisfied by this document until step 2). Implemented as pull request #2408.

### 9.2 The declaration

Exactly the Go of 2.1, with these fixed decisions:

- Package `cluster`, unexported adapters, exported interfaces and sentinel (as
  `DatabaseProxy` and `HaproxyProxy`). The adapters hold `cluster *Cluster` because every
  backend method is a `Cluster` method today; the field goes when the methods move (steps
  2 to 5).
- Compile-time checks at the top of each adapter file:
  `var _ Orchestrator = (*openSVCOrchestrator)(nil)` and the same for the four others.
- `Storage` is a new struct `{Name, Type string; Shared bool; Capabilities []string}`: what
  the two existing API endpoints hold (the OpenSVC `PoolInfo` has a name, a shared flag and
  capabilities; the Kubernetes storage class a name). There is no capacity or free space to
  report today; the endpoints keep their own types in this step.
- `NodeStats` aliases `opensvc.DaemonNodeStats` in this step (the only producer); a neutral
  struct comes with the Kubernetes answer, if any (open point).
- `TerminalTarget` carries the `"server"`, `"proxy"`, `"app"` values of
  `server/server_tty.go`, which now reads its own `terminalTarget*` constants from
  `cluster.TerminalTarget*`: the one cross-package move of the step, three lines.
- `notSupported(op string, orch OrchestratorInfo) error` returns
  `fmt.Errorf("%w: %s on %s (%s)", ErrOrchestratorNotSupported, op, orch.Name(), orch.Type())`.
  The OpenSVC adapter turns `ErrOpenSVCAbortNotSupported` and `ErrOpenSVCClearNotSupported`
  into errors that are both sentinels (`openSVCNotSupported`); their declarations stay
  until step 3 removes their last direct caller.
- The adapters do not spell out an unsupported method: they embed `unsupportedOrchestrator`
  and declare only what they implement. A reader of `orchestrator_k8s.go` sees the
  Kubernetes column of 2.5 as the list of declared methods; the matrix test reads it the
  same way.

### 9.3 Tests

- `TestOrchestratorMatrix`: a table method -> backend type -> status with one cell per
  method of 2.5 and per backend (`implemented`, `notSupported`, `legacyDiffers`: the
  localhost stop, right in the adapter, different in the switch of prov.go). The source of
  truth for "implemented" is the adapter file's AST: a method the file declares on its
  receiver is implemented, one it leaves to `unsupportedOrchestrator` is not. The
  `notSupported` cells are called through reflection with zero arguments on a backend built
  from a `config.Config` with `ProvOrchestrator` set, and must answer an error for which
  `errors.Is(err, ErrOrchestratorNotSupported)` (the `SecretStore` cell: its store's
  `ReadCurrent` answers it). The implemented cells are not called: they reach real
  orchestrators and wait on them; the regtest suite is what proves them (T13). A method of
  the interface without a row fails the test (reflection over the method set), and a row
  that names no method fails too. 50 methods, 5 backends, 250 cells: OpenSVC 48 implemented
  and 2 not supported, Kubernetes 24 and 26, on-premise 17 and 33, localhost 15 and 35,
  SlapOS 13 and 37. `TestOrchestratorNullAnswersEveryMethod` calls every method of the null
  orchestrator the same way.
- `TestNoOrchestratorDispatchOutsideRegistry`: `go/parser` over `cluster`, `server`,
  `mcp`, `cluster/configurator` (non-test files); a dispatch line is a line holding a
  `config.ConstOrchestrator*` selector, a `BinaryExpr` comparing a `ProvOrchestrator`
  selector to a string literal, or a `CallExpr` through a selector to a method named
  `OpenSVC*`, `K8S*`, `k8s*`, `OnPremise*`, `Localhost*` or `SlapOS*`. The distinct lines
  are counted per file and compared to the allowed list for equality: a file above its count
  added a switch, a file below it removed one and must lower its count in the same pull
  request, a file not listed is refused, a listed file with no line left must leave the
  list. From step 2 the same test carries a second rule (2.6): **no backend file opens a
  state** — a call to `SetState`, `AddState` or `PreserveState` in `prov_*.go`,
  `store_orchestrator*.go` or `orchestrator_*.go` fails it; the 18 calls of today in 7 files
  are that rule's allowed list, counted per file, shrinking with the steps as the dispatch
  list does. Measured at step 1 and locked: **710 lines in 75 files**. The grep of the preamble
  (227) sees the type comparisons only; the measure adds the backend-method calls, which
  are the dispatch the lock is for (the 27 direct calls from `server/` and `mcp/`, the
  backends calling one another). The heaviest files: `prov.go` 156, `prov_k8s_db.go` 57,
  `prov_opensvc_db.go` 49, `prov_opensvc_prx.go` 46, `prov_opensvc_app.go` 45. Each later
  step lowers its files' counts; at step 8 the list is the adapters and the registry.
- `TestOrchestratorSynthesized`: a cluster with `ProvOrchestrator = "opensvc"` and the flat
  keys, and the same keys as an `orchestratorConfig` block (the struct exists in this step
  for the test only, unexported, without the `config.Config` field: that field is step 6);
  `synthesizedOrchestratorConfig` of the flat keys equals the block, both build one
  orchestrator whose `Name()`, `Type()` and `Traits()` are equal, and the synthesized one is
  named after its type. `TestOrchestratorRegistryBuildsEveryType`: the five types build
  their backend under their name.
- `TestOrchestratorResolvesClusterOrchestrator`: `cluster.orchestrator(server)` returns
  `cluster.Orchestrator()` for every server (nil included); a cluster with an unknown
  `ProvOrchestrator` gets an empty registry and `cluster.Orchestrator()` returns a
  `nullOrchestrator`, never nil and never registered, whose methods return the sentinel; a
  type changed at runtime is built on the spot; a cluster without `Conf` (a test fixture)
  answers the null orchestrator too. `TestOrchestratorNotSupportedWraps`: the wrap text and
  the two OpenSVC sentinels being both sentinels.
- `go vet`, the existing unit tests of the `cluster` package, and the regtest suite once
  per orchestrator with no change expected (T13): OpenSVC on a dev instance, Kubernetes on
  kind, on-premise in the Docker framework, each on the step's head and on the `develop`
  it branched from, the gate being identical results. The adapters are not on any caller's
  path yet, so the regtest run is the proof that the step touched nothing: it is recorded
  in the pull request, as T28 asks.

Size, as implemented (#2408): 1,996 lines added (the interface file 236, the registry 405,
the five adapters 704, the three test files 661, the rest in `cluster.go`, `config/error.go`
and `server/server_tty.go`), one pull request, one review.

### 9.4 What step 2 inherits from the review of step 1

The two reviews of #2408 (both approve, no blocker) leave step 2 these points, recorded
here so the step is scoped from them and not rediscovered:

- **Per-proxy resolution.** `proxyServiceOrchestrator(prx)` (`prov.go`) routes an HAProxy in
  `haproxy-mode = standby` to the localhost backend whatever the cluster runs on. The
  registry resolves per cluster and per server; nothing resolves a proxy. Step 2 adds
  `cluster.proxyOrchestrator(prx DatabaseProxy) Orchestrator`, which returns the localhost
  orchestrator for that case and the cluster's otherwise, and routes `InitProxyService`,
  `UnprovisionProxyService`, `StartProxyService`, `StopProxyService` through it; the matrix
  test gets a row for the standby case. Rerouting them through `cluster.Orchestrator()` alone
  would be a behaviour change.
- **The sentinel on a provisioning path is a logged skip, not a failed provision.** When a
  caller of `ProvisionProxyService` or `UnprovisionProxyService` meets
  `ErrOrchestratorNotSupported` (the SlapOS proxies), it logs it at INFO, sets no error and
  leaves no failover state behind: a provision that does not exist is not a provision that
  failed (2.3, pattern 1).
- **`awaitProvisioning` has no bound.** `go run(); return <-cluster.errorChan` is as safe as
  the wrapped method's "send exactly once on every path", which today's callers already rely
  on. Step 2 deletes the helper with the sends; until then it is called by nothing. The
  pre-existing hang of a SlapOS cluster with a proxy (the two empty methods) is a bug of the
  current releases, to file as its own issue, not fixed inside the migration.
- **The lock's adapter counts do not move.** `orchestrator_*.go` and
  `orchestrator_registry.go` are the files that may name a type: their counts in
  `orchestratorDispatchAllowed` stay as they are through the migration (they grow only
  when a backend method moves in), and a migration step lowers the other files' counts.
- **The cache is keyed by name.** `Orchestrator()` returns the cached backend as long as
  `prov-orchestrator` is unchanged; the adapters read `cluster.Conf` live, so a flat key
  changed at runtime is seen. When step 6 reads `orchestratorConfig` into the backends, a
  changed block must rebuild its orchestrator (compare the config, or rebuild on reload); the
  stale entry of a type changed at runtime stays in the map, bounded by the five types.
- **`orchestratorConfig` copies secrets** (`onpremise-ssh-credential`, the p12 certificate
  path and, in step 6, its secret). It is never logged or serialized; step 6 gives it a
  redacting `String()` before anything reads it from a file (F10).
- **Two goroutines may build the same backend** on a cache miss; the last write wins and
  both are equivalent. Benign, noted.

---

## 10. The first new backends after step 1: the client script (step 2b), the Proxmox API (step 3b)

### 10.1 The case and the objective

A client on Proxmox runs their databases on-premise and orchestrates everything with
Ansible. Their requirement: during a replication-manager rolling restart, upgrade the
database **and** the host kernel at the same time, which means a reboot of each server's
host (its VM), one server after the other, the replicas first, the master last after a
switchover. replication-manager drives no hypervisor today and has no step for "the host"
in its rolling paths: the on-premise backend knows SSH into the database host, and nothing
above it.

The objective of this work is a **Proxmox API backend**: replication-manager drives the
VM under each database server itself (stop, start, reboot, status) through the hypervisor
API, and the rolling paths get a host step. It is step 3b (10.4), after the proxy and app
services exist on every backend (step 3). Its first step is the
**script backend** of #338 (step 2b, 10.2 and 10.3): the same rolling sequence, each
per-server step a call of the client's script, which runs the Ansible playbook they drive
everything with today, the host reboot included. The client keeps the orchestration they
have (F6) and moves to the Proxmox backend when it exists, by changing the cluster's
orchestrator; replication-manager keeps, on both, what only it knows: the order, the
election, the waits on replication, the maintenance flags, the states. The script backend
comes first because the client needs the rolling upgrade now and drives Proxmox from
Ansible already; the Proxmox backend comes second because the rolling sequence and the host
facet it needs are then in place and proven on the client's cluster.

### 10.2 The rolling paths through the interface

Today (`cluster/cluster_roll.go` on `develop`), the three rolling actions run a per-server
sequence each, by hand, with the type switches inside the functions they call:

| Action | Per replica, then switchover, then the old master | Where the type decides today |
|---|---|---|
| `RollingRestart` | maintenance on; wait for a running binlog backup; `FreezeDatabaseService`; `StopDatabaseService`; `WaitDatabaseFailed`; `UpgradeDatabaseDeploymentOnStart(keepImage)`; `StartDatabaseWaitRejoin`; `UnfreezeDatabaseService`; `WaitSyncToMaster`; maintenance off. A one-server cluster: `rollingRestartMasterInPlace`, the same without the switchover. | the freeze (OpenSVC v3 only), the stop, the deployment refresh, the start |
| `RollingUpgrade` | on-premise: `rollingUpgradeOnPremise`: maintenance on; `StopDatabaseServiceClean` (the SQL prelude, then the stop); `WaitDatabaseFailed`; `UpgradeDatabaseService` (the `onpremise-ssh-upgrade-db-script`, which upgrades the packages, runs the upgrade tool and starts the database); `WaitDatabaseStart`; `WaitSyncToMaster`; maintenance off. Container backends: `rollingUpgradeStopUpdateStart` twice (pull, clean): `UpdateDatabaseServiceConfig`; freeze; stop; `WaitDatabaseFailed`; `StartDatabaseWaitRejoin`; unfreeze. | `cluster_roll.go:492` picks the on-premise path by type; `rollingUpgradeStopUpdateStart` tests Kubernetes by type |
| `RollingReprov` | maintenance on; `UnprovisionDatabaseService`; `WaitDatabaseFailed`; `InitDatabaseService`; `StartDatabaseWaitRejoin`; `waitRollingReseed`; `WaitSyncToMaster`; maintenance off. | the provision and unprovision switches of `prov.go` |

Step 2 (with 2b) makes the three actions one per-server sequence, `rollingServer(server,
mode)` with `mode` in `restart`, `upgrade`, `reprov`, whose backend calls are the
interface's and nothing else:

```
maintenance on (repman)
wait for a running binlog backup of the server (repman)
orch.FreezeDatabaseService(server)                  ErrOrchestratorNotSupported: go on unfrozen
reprov:   orch.UnprovisionDatabaseService(server)
else:     orch.StopDatabaseService(server)          upgrade: after the SQL prelude of StopDatabaseServiceClean
WaitDatabaseFailed (repman: the monitor sees the server down)
upgrade:  orch.UpgradeDatabaseService(server)       ErrOrchestratorNotSupported: UpdateDatabaseServiceConfig(forcePull) then start, the two-phase pull of today
restart:  orch.RefreshDatabaseServiceDefinition(server, keepImage=true)   ErrOrchestratorNotSupported: go on
reprov:   orch.ProvisionDatabaseService(server)
orch.StartDatabaseService(server)                   unless the upgrade step started it (the backend says so by leaving the server up: WaitDatabaseStart below is the check)
WaitDatabaseStart, WaitRejoin, reprov: waitRollingReseed (repman)
orch.UnfreezeDatabaseService(server)
WaitSyncToMaster (repman: replication caught up)
maintenance off (repman)
```

The replicas run it one by one; then `SwitchoverWaitTest` (repman's election: the
candidate, the checks, the proxies); then the old master runs it. What repman still does
itself and no backend touches: the order and the switchover, the maintenance flag per
server (set before, cleared after, restored on every error path as today), the waits
(`WaitDatabaseFailed`, `WaitDatabaseStart`, `WaitRejoin`, `WaitSyncToMaster`,
`waitRollingReseed`, the binlog backup), the failover state of the cluster, the states of
the servers (ERR00149 on a failed step, 2.4), the client pre and post scripts of `prov_action_scripts.go` around
each backend call, the cookies, the logs. A backend sees one server at a time and the
action asked of it; it never sees the cluster's order.

### 10.3 The client's steps as the script's actions

With `prov-orchestrator = "script"` on the cluster, every call of 10.2 is
`<script> <action> database <host> <port> <cluster>` (4.2). The client's rolling upgrade
is then their playbook behind five actions:

| Action the script receives | When, in 10.2 | What the client's playbook does | Exit 3 (not supported) means |
|---|---|---|---|
| `freeze` | before the stop | nothing to freeze on a plain host: exit 3 | repman goes on unfrozen, as on Kubernetes |
| `stop` | after the maintenance flag and the binlog wait; `upgrade` mode: after repman's SQL prelude (`innodb_fast_shutdown = 0`, `SHUTDOWN WAIT FOR ALL SLAVES` on a master) | stop the database service on the host | not allowed here: a `stop` that cannot be done fails the server's step (ERR00149), the rolling stops at this server with its maintenance flag on |
| `upgrade` | `upgrade` mode only, once the monitor sees the server down | **the host step**: upgrade the kernel and the packages, reboot the VM (through Proxmox, Ansible, anything), wait for the host to be back, upgrade the database packages, start the database, run the upgrade tool. The server must be reachable on its port when the playbook returns: `WaitDatabaseStart` is repman's check | repman runs the container backends' two-phase pull: not what this client wants; their script answers 0 |
| `refresh-service-definition` | `restart` mode only, once the server is down | exit 3: a host has no service definition to push | repman goes on |
| `start` | after the upgrade step, or right after the stop in `restart` mode | start the database service if the upgrade step did not | repman's check is the same wait: a `start` that answers 0 on an already running server is right |
| `restart` | never in a rolling path (the rolling never asks a backend for its own restart: it needs the stop and the start apart to wait in between) | - | - |
| `provision`, `unprovision` | `reprov` mode | rebuild the server's data directory, or the VM | exit 3: the reprov is refused on that cluster |

The host reboot therefore lives in the `upgrade` action, which the **rolling upgrade**
action of the GUI, the API and the MCP runs; the rolling restart (`restart` mode) stops and
starts without upgrading anything, on this backend as on every other. The client who wants
a kernel upgrade runs a rolling upgrade: that is what the action means on every backend
(a new image on the containers, the upgrade script on-premise, the playbook here). The
on-premise backend's `onpremise-ssh-upgrade-db-script` is the same contract over SSH; the
script backend's is the same contract on the monitor host, with the Ansible inventory the
client already has.

**What the script receives** (4.2, with three additions for the rolling context):

- argv: the action, `database`, the server's host and port, the cluster name;
- environment: `REPLICATION_MANAGER_URL`, `REPLICATION_MANAGER_USER`,
  `REPLICATION_MANAGER_PASSWORD` (the API login, so the playbook can read the cluster or
  ask for a state through the API), `REPLICATION_MANAGER_CLUSTER_NAME`,
  `REPLICATION_MANAGER_ORCHESTRATOR`, `REPLICATION_MANAGER_ACTION`, `REPLICATION_MANAGER_KIND`,
  `REPLICATION_MANAGER_SERVER_HOST`, `REPLICATION_MANAGER_SERVER_PORT`,
  `REPLICATION_MANAGER_SERVER_NAME`, `REPLICATION_MANAGER_SERVER_ID`,
  `REPLICATION_MANAGER_DB_USER`, `REPLICATION_MANAGER_DB_PASSWORD`, and for the rolling
  paths: `REPLICATION_MANAGER_ROLLING` (`restart`, `upgrade`, `reprov`; empty outside a
  rolling action), `REPLICATION_MANAGER_ROLLING_STEP` (`n/total`, the server's rank in the
  run), `REPLICATION_MANAGER_SERVER_ROLE` (`master`, `slave`, `standalone`: what the
  monitor sees at the moment of the call, so a playbook can treat the old master's step
  differently). The `prov-orchestrator-script-env` pairs come last: the Proxmox API
  endpoint, the inventory path, anything the playbook wants, never a secret (4.1).
- stdin: the server's JSON as `GET /api/clusters/<cluster>/servers/<server>` serves it:
  `id`, `url`, `host`, `port`, `state`, `isMaster`, `replicationRole`, `dbVersion`,
  `agent`, `serviceName`, the replication status, the variables the monitor holds; the
  password is absent (F10). A playbook reads it with `jq` or the Ansible `from_json`
  filter and needs nothing else from repman.
- stdout is logged at DEBUG and stderr at WARNING, attributed to the server; the exit code
  decides (4.2). `prov-orchestrator-script-timeout` bounds each action: a kernel upgrade
  with a reboot takes minutes, so this client sets it to their reboot budget (the default
  600 s, a third of it for the other actions, 4.1).

**How the client switches it on, per cluster** (T14, T16): three keys in the cluster's
section, nothing instance-wide:

```toml
[cluster1]
prov-orchestrator = "script"
prov-orchestrator-script = "/usr/local/bin/repman-rolling"      # runs ansible-playbook with the action
prov-orchestrator-script-timeout = 1800                          # a reboot and a package upgrade
prov-orchestrator-script-env = "ANSIBLE_INVENTORY=/etc/ansible/hosts,PROXMOX_API=https://pve.example:8006"
```

Another cluster of the same instance stays on its own orchestrator; the setting is
reloadable like every other, and immutable when set under `/etc`. Turning it off is
`prov-orchestrator` back to its previous value. Before step 2b exists, the same client can
already approximate the flow with the post scripts of the actions (`prov-db-stop-post-script`,
`prov-db-start-post-script`, formerly `prov-db-stop-script`, `prov-db-start-script`), which run around the on-premise backend's own stop and start:
they cannot replace them and have no `upgrade` step, so they do not cover the reboot;
that is the gap step 2b closes.

### 10.4 Step 3b: the Proxmox API backend and the host facet

The database service and its host are two things: the on-premise backend stops and starts
the service on a host it does not own; a hypervisor backend owns the host (the VM) and
nothing inside it. So the Proxmox backend is not a fifth way to stop a database: it is the
on-premise backend's service operations (SSH into the guest, as today) **plus a new facet
for the host**, which only a backend that drives a hypervisor implements:

```go
// HostOrchestrator (step 3b) is the host under a database server, for a backend that
// drives a hypervisor. The other backends answer ErrOrchestratorNotSupported; the script
// backend maps it to the host-* actions (10.3).
type HostOrchestrator interface {
	StopHost(server *ServerMonitor) error
	StartHost(server *ServerMonitor) error
	RebootHost(server *ServerMonitor) error
	HostStatus(server *ServerMonitor) (HostStatus, error)
}

// HostStatus is what the hypervisor says of the VM: its node, its state, its uptime.
type HostStatus struct {
	Node   string // the hypervisor node the VM runs on
	VMID   string
	State  string // "running", "stopped", "paused", "unknown"
	Uptime time.Duration
}
```

`Orchestrator` (2.1) embeds `HostOrchestrator` from step 3b; `unsupportedOrchestrator`
answers the four methods for the backends without hosts, and the matrix test gets the four
rows. `OrchestratorTraits` gets `HasHost bool`: the rolling sequence reads it.

**The rolling upgrade with a host step** (10.2, `upgrade` mode, on a backend whose
`Traits().HasHost` is true and whose cluster has `prov-db-rolling-upgrade-host = true`):

```
orch.StopDatabaseService(server)             the service, inside the guest (SSH, as on-premise)
WaitDatabaseFailed (repman)
prov-db-host-upgrade-script (repman runs the client's hook: the kernel and package upgrade
                             inside the guest, F6: the hypervisor cannot upgrade a guest kernel)
orch.RebootHost(server)                      the VM, through the hypervisor API
wait orch.HostStatus(server).State == running, then the guest answers SSH (repman, bounded by prov-db-host-reboot-timeout)
orch.UpgradeDatabaseService(server)          the database packages and the upgrade tool, inside the guest
orch.StartDatabaseService(server)            unless the upgrade step started it
WaitDatabaseStart, WaitRejoin, WaitSyncToMaster (repman)
```

Without the host step (the setting off, or a backend without hosts) the sequence is the one
of 10.2. The host step is a feature with its own off-switch (T14: `prov-db-rolling-upgrade-host`,
default `false`), and the host upgrade itself is the client's script (F6): repman reboots,
it does not patch a kernel. A `RebootHost` that fails, or a host that does not come back
within the timeout, is ERR00149 on the server, the rolling stops at it with its maintenance
flag on, as any failed step.

*(Since 2026-12-24 this backend is no longer public: `prov-orchestrator = proxmox` runs the
script contract with the delivered orchestrator-proxmox, which holds the REST client and the
actions below; section 17.6. The design text is kept as written.)*

**The backend.** `orchestrator_proxmox.go`, `type proxmoxOrchestrator`, embedding the
on-premise adapter's service operations (SSH into the guest for provision, start, stop,
upgrade, the nodes as the configured hosts) and implementing `HostOrchestrator` through the
Proxmox REST API (`/nodes/{node}/qemu/{vmid}/status/{stop,start,reboot,current}`, token
authentication). Its traits are the on-premise ones plus `HasHost`. `Nodes()` lists the
hypervisor nodes (`/nodes`) so the inventory shows where each VM runs; `Storages()` the
storages of the node, `n/a` otherwise as on-premise.

**Its configuration** (T16, T19), the flat form at cluster level or a block of
`type = "proxmox"`:

| Key | Meaning |
|---|---|
| `proxmox-api-url` | the API endpoint |
| `proxmox-api-token` | the token (`user@realm!tokenid=secret`), a secret: encrypted in the file (F9), never logged (F10) |
| `proxmox-api-insecure` | accept the API's certificate without verification (a lab); default `false` |
| `prov-db-host-vmids` | `host=node/vmid` pairs, comma separated (`db1=pve1/101,db2=pve2/102`), the VM under each database server; a server without one has no host step (WARN0327 names it when the host step is on) |
| `prov-db-rolling-upgrade-host` | the host step in the rolling upgrade (above); default `false` |
| `prov-db-host-upgrade-script` | the client's host upgrade hook, run inside the guest step above; empty: no upgrade, a reboot only |
| `prov-db-host-reboot-timeout` | seconds for the VM to be `running` again and the guest to answer; default 600 |

The on-premise SSH keys (`onpremise-ssh-*`) stay the guest access. The client of 10.1
moves from the script backend to this one by changing `prov-orchestrator` from `script` to
`proxmox` and adding the keys above; their playbook's host step becomes
`prov-db-host-upgrade-script`, the reboot becomes repman's. Its secret facet is the
on-premise one (11.2): the credentials directory inside each guest, over SSH.

**Regtest (T13).** A Proxmox lab the project reaches (one node, three VMs, the on-premise
Docker framework inside them is not enough: the host step needs real VMs): the rolling
upgrade with the host step on and off, a VM that does not come back (the timeout and the
state), a server without a vmid. Until the lab exists the backend's unit tests run against
a fake Proxmox API (`httptest.Server` answering the four endpoints) and the matrix test;
the T13 column is filled on the client's cluster, with their agreement, or on the lab.

**The script backend's host actions.** From step 3b the script backend (4.2) maps the facet
to four actions, `host-stop`, `host-start`, `host-reboot`, `host-status` (stdout: the
`HostStatus` JSON), so a client without a Proxmox backend yet gets the same rolling
sequence with the host step: their script answers `host-reboot` with the playbook that
reboots the VM, and `upgrade` no longer has to do it.

### 10.5 Step 3b as implemented (#2442)

The Proxmox backend landed before steps 2, 2b and 3, because the paying client of 10.1 needs
it and its service side is the on-premise one, already behind the interface. What was built,
and where it differs from 10.4:

- **The facet.** `HostOrchestrator` and `HostStatus` in `cluster/orchestrator.go`, embedded
  in `Orchestrator`; `OrchestratorTraits.HasHost`; `unsupportedOrchestrator` answers the four
  methods with the sentinel, so every existing backend is unchanged. The matrix test has the
  four rows and a `proxmox` column, derived from the on-premise one (it embeds the on-premise
  adapter) plus the host rows implemented; `matrixFiles` lists both files of the backend.
- **The backend.** `cluster/orchestrator_proxmox.go`: `proxmoxOrchestrator` embeds
  `*onPremiseOrchestrator` (its `unsupportedOrchestrator.orch` repointed so a not-supported
  error names proxmox), overrides `Name`, `Type`, `Traits` (on-premise plus `HasHost`) and
  `Check` (`GET /version` with the token). `Nodes()` stays the on-premise one (the database
  hosts, what `cluster.Agents` shows); listing the hypervisor nodes (`/nodes`) is in the
  client and not wired into the inventory yet. `StopHost` uses `/status/shutdown`, the clean
  shutdown, not the `/status/stop` of 10.4: a hard power-off of a guest that holds a database
  is never what an operator wants from this button. `RebootHost` of a stopped VM starts it.
  Each action waits for its Proxmox task (`/nodes/{node}/tasks/{upid}/status`) until
  `hostActionDeadline(server)`, and logs the `pvesh` command that reproduces it (F11). A
  failed status read before a reboot is logged (WARNING) and the reboot asked anyway.
- **The API client.** `utils/proxmox`: seven calls, token in the `Authorization` header
  only, every request bounded (30 s), answers capped at 1 MB, no error carries the token. The
  PBS client of the archive plugin is another product's API and internal to that plugin, so
  nothing is shared with it.
- **The dispatch bridge.** Until step 2 routes the callers through the interface, ~120 call
  sites switch on `cluster.GetOrchestrator()`. `GetOrchestrator()` now returns
  `serviceOrchestratorType(prov-orchestrator)` (registry file): `onpremise` for `proxmox`, the
  type itself otherwise, so every switch treats a proxmox cluster as an on-premise one, with
  no new case anywhere (the dispatch lock counts only the registry's three lines and the
  backend's `Type()`). The configured value stays `Conf.ProvOrchestrator` (the GUI reads it),
  and `cluster.Orchestrator()` resolves it to the proxmox backend, so the host facet is
  reached through the interface only. The direct comparisons of `Conf.ProvOrchestrator` in
  `server/` test `opensvc` or `kube` only and are unaffected.
- **The rolling upgrade.** `cluster/cluster_roll_host.go`, `rollingUpgradeHostStep(server)`,
  called by `rollingUpgradeOnPremise` between `WaitDatabaseFailed` and
  `UpgradeDatabaseService`, for the replicas and the old master; an error restores the
  server's maintenance flag and stops the run, as the other steps of that function, and names
  the VM (`node/vmid`) as possibly stopped or mid-reboot. It runs
  `prov-db-host-upgrade-script` through `runGuestScript` (the SSH script runner the on-premise
  upgrade now shares, `prov_onpremise_db.go`), `RebootHost`, then waits for `HostStatus`
  `running` and a TCP answer on the guest's SSH port. The reboot and the wait share one
  deadline (`prov-db-host-reboot-timeout` from the reboot): the step stores it per server in
  `cluster.hostStepDeadlines`, the backend's task wait reads it through
  `hostActionDeadline`, and the wait gets what the reboot left, never a second timeout.
  The wait accepts only a new boot (the reboot race of the second review): the step reads
  the VM's uptime before asking the reboot (`hostBootBefore`), and `hostBoot.rebooted` takes
  the VM back only when its uptime is lower than before or no longer than the time since the
  request (plus 2 s of rounding), with the state `running` and the SSH port answering. The old
  guest's uptime only grows from before, so it never passes; a VM whose status could not be
  read before is judged on the time since the request alone. The Proxmox uptime is used
  rather than the guest's `boot_id` over SSH: it comes from the same API call as the state,
  and needs no session into a guest that is going down. Two limits, both failing closed (the step times out, the
  database is never upgraded on a guest that did not reboot): the rule needs the Proxmox
  uptime to restart on an API reboot (the QEMU process is restarted, so it should: the T13
  run checks it, with and without the guest agent); and a VM booted less than 2 s before the
  request is taken back only by a poll that lands while its new uptime is still lower than
  that, which the 2 s poll can miss (the upgrade script runs in the guest just before, so a
  guest that young does not happen in practice). A status the hypervisor refuses (4xx: the
  token, a privilege, no such VM) ends the wait at once; a network error, a 5xx, a 408 or a
  429 (a proxy under load) is retried until the deadline. The full `rollingServer` sequence of
  10.2 is still step 2's.
- **States.** `CheckRollingUpgradeHost`, each tick, config domain, WARNING, no I/O:
  `WARN0350` (host step on, backend without hosts; the design's WARN0342), `WARN0351` (servers
  without a VM; the design's WARN0327, a code taken since). A failed host step is a log line
  at ERROR and the rolling stops at the server: the per-server failure state of 2.4 is step
  2's (ERR00122 is used by the licence plugin today, the design's code needs a new number).
- **Settings and API.** The seven keys of 10.4 (`config.go`, `AddFlags`), settable by the
  settings API (the three free-text values in base64 like the other paths; the token through
  the credential chain, `SetProxmoxAPIToken`, masked in the change log; the two switches
  also by value for an idempotent Ansible call). Four endpoints in
  `server/api_database_host.go` (`actions/host-stop`, `host-start`, `host-reboot`, `GET
  host-status`), ACL rules reusing `db-stop`, `db-start`, both, and `db-show-status`; the
  actions run in the background (one per server at a time, 409 otherwise) and answer 202.
  The shutdown and the reboot are refused (409) by `HostActionRefusal` while the database on
  the VM runs, unless the server is in maintenance, and always on a running master; no
  override in this version. The rolling step does not ask it: it stopped the database. GUI:
  the server menu entries and the settings rows on a proxmox cluster. User doc:
  `doc/proxmox_orchestrator.md`.
- **Off-switch (T14).** `proxmox` is not in the default `prov-orchestrator-enable`; the host
  step has `prov-db-rolling-upgrade-host`, default false.
- **Follow-ups (review of #2447).** A cluster-scoped context for the background host
  actions and the host wait, so they end with the cluster instead of their timeout (they are
  bounded today); a `proxmox-api-ca` setting so a self-signed Proxmox certificate is trusted
  without `proxmox-api-insecure`.
- **Tests.** `TestProxmoxHostFacet` against a fake Proxmox API (`httptest`, the four VM
  endpoints, the task status, `/version`, token checked), `TestRollingSequenceHostStep` on a
  recording backend (off, on, server without a VM, reboot error, host not back within the
  timeout), `TestCheckRollingUpgradeHost`, `TestProxmoxServiceDispatchIsOnPremise`, the
  client's own tests in `utils/proxmox`. The T13 column (a Proxmox lab or the client's
  cluster) is open: no Proxmox VE host is reachable from the project's infrastructure today.

---

### 10.6 The Proxmox backend creates the VMs (#2624)

For a cluster provisioned on Proxmox the backend creates the VM of a server that has none, at
its provisioning, and destroys it at its unprovisioning. The creation through the Proxmox API
(the clone of `prov-db-host-template`, the SDN VNet, the IPAM address, the deletion) is a
commercial implementation: it is the delivered, signed `orchestrator-proxmox`, run through the
script contract's host actions (section 14.3). What stays here, the same for every backend that
creates VMs (`cluster/prov_host_guest.go`):

- `ProvisionHost` and `UnprovisionHost` on `HostOrchestrator`, asked by the on-premise
  provisioning (`provisionHostFirst`, `unprovisionHostAfter`) when `Traits().HasHost`.
- `prov-db-host-template` switches the creation on (empty: off, T14). With a template and no
  delivered executable the provisioning stops and says why; a recorded VM is kept.
- The checks before (a VM recorded and present, F5; a name already resolving; an immutable
  `prov-db-host-vmids`), the record `server=node/vmid` in `prov-db-host-vmids` as soon as the
  executable names the VM (a creation that then fails stays recorded for the unprovisioning),
  the tag `repman-<cluster>` the executable sets and checks before destroying, the domain
  `.<cluster>.<prov-orchestrator-cluster>`, and the waits of the first boot (SSH, cloud-init,
  the name).
- The host actions shipped since 4.0.1 (status, start, stop, reboot, the rolling host step) stay
  in `orchestrator_proxmox.go` over `utils/proxmox`, unchanged.

The implementation notes of the creation (SDN, IPAM, clone, the lab findings) live with the
executable's source in the plugin repository.

#### 10.6.1 Proxies and the template built from a cloud image (#2641)

- **One host facet for both kinds (T7).** `ProvisionHost` and `UnprovisionHost` take a
  `HostTarget`, a database server or a proxy (`DatabaseHost(server)`, `ProxyHost(prx)`), and the
  shared code of `prov_host_guest.go` (the record, the checks, the waits, the destruction) is the
  same for both: no per-kind copy. What differs is read from the target: the template
  (`prov-db-host-template`, `prov-proxy-host-template`), the size (`prov-db-*` or
  `prov-proxy-cpu-cores`, `-memory`, `-disk-size`), the data directory (the proxy layout's) and
  the contract's `kind` (`database`, `proxy`). The power and status methods stay on database
  servers: the rolling upgrade's host step is theirs.
- **`prov-proxy-host-template`** (`node/vmid`, the same validation; empty, the default: off, T14):
  `OnPremiseProvisionProxyService` asks for the proxy's VM first (`provisionHostFirst`) and
  `OnPremiseUnprovisionProxyService` destroys it after (`unprovisionHostAfter`), only when it
  carries the cluster's tag. The proxies the on-premise path installs get a VM (`proxyGetsHost`):
  ProxySQL, and HAProxy since its on-premise bootstrap exists (10.6.2), except an HAProxy in
  `haproxy-mode = standby`, which runs on the monitor's own host (`proxyRunsOnMonitor`); the other
  proxies have no on-premise installation, a VM would stay empty; a sharding proxy keeps its
  database path. `TestProxyHostBootstraps` fails when a type gets a VM without a bootstrap on each
  of the three paths. The proxies' VMs are recorded in `prov-db-host-vmids` beside the servers' (the
  one list of the VMs repman drives, keyed by the service's `host:port`): no new setting for it. A
  proxy's entry is looked up by its `host:port` only, never by a bare host or name an operator's
  entry for a database server may use. An empty `HostTarget` is refused.
- **The proxies' names.** With `prov-net-cni`, a proxy's host was suffixed with the container
  orchestrators' Service name (`.<cluster>.svc.<domain>`) on every backend, a name no DNS
  published on Proxmox. One helper now (`proxyHostSuffix`, used by the ProxySQL, HAProxy and
  MaxScale constructors, T2): on a backend that creates hosts, `.<cluster>.<prov-orchestrator-cluster>`
  when the proxies get VMs (the name Proxmox publishes), nothing otherwise (the operator's host
  keeps its name); the Service name elsewhere.
- **The packages of a created guest.** The on-premise bootstraps configure the service, they do
  not install it, and download themselves with `wget`. A template made by hand carries them (the
  documented recipe); one built from a plain cloud image does not, and Proxmox's API offers no way
  to add packages to an image or to a guest without a shell on the node or a guest agent. So once a
  created VM answers (SSH, cloud-init, its name), repman installs in it, over SSH, what its service
  needs and the guest lacks (`prepareCreatedGuest`): `wget`; `mariadb-server` for a database
  server, its service disabled and the distribution's `my.cnf` removed (the recipe's
  `virt-customize` step); `proxysql` from ProxySQL's apt repository (2.7 series, signed; it is not
  in Debian) or `haproxy` for a proxy. Nothing is installed when the template has them. It runs in
  the background of the guest and is polled (`waitGuestMarker`, shared with the data filesystem
  grow), bounded by `prov-db-host-reboot-timeout`.
- **The template built when it does not exist** is the executable's (commercial): it receives
  `REPLICATION_MANAGER_HOST_IMAGE_URL` and `_HOST_IMAGE_CHECKSUM` (`prov-db-host-image-url`,
  `prov-db-host-image-checksum`). Through the API only: the image downloaded by the node into a
  storage of content `import` (`download-url`, SHA-512 verified by Proxmox before the file is
  kept), a VM created at the template's id with its disk imported from it (`import-from`), a
  cloud-init drive and its card on the VNet, converted into a template, the image removed. Built
  once per template id, reused after; a build interrupted before its conversion (the VM tagged
  `repman-template`) is finished by the next one. **Proxmox VE 8.4 or later** (pve-manager 8.4,
  libpve-storage-perl 8.3.6: a disk image in an import storage); an older one is refused with the
  reason, the template is then made by hand as documented.
- **Two fixes of the on-premise ProxySQL provisioning, found on the lab** (needed by any
  on-premise ProxySQL, not only on a created VM): after the bootstrap it copied from `/bootstrap`,
  which the bootstrap had already removed, deleted `/etc/proxysql.cnf` and ran `proxysql –initial`
  (an en dash, not the option): ProxySQL stayed on the packaged configuration and repman's admin
  login was refused. It now copies the bootstrap's `/etc/proxysql/proxysql.cnf` to the file the
  packaged service reads, removes the configuration database the first start created (ProxySQL
  reads its file only without one) and restarts the service (`onPremiseProxySQLApplyConfig`). And
  the cluster's provisioning holds the failover state for its whole run (`ProvisionServices`),
  proxies included, and `OnPremiseConnectProxy` refused to connect in that state ("cancel during
  connect"): every on-premise proxy of a cluster provisioning failed. The provisioning connects
  without that check now (`onPremiseConnectProxyToProvision`), as the database path already did
  (its check is commented out in `OnPremiseConnect`); the start and stop paths keep it.
- **The image's defaults.** A dated Debian 12 genericcloud amd64 qcow2 and the SHA-512 Debian
  publishes for that exact file in its directory's `SHA512SUMS`, pinned in the release
  (`config.DefaultProvDbHostImageURL`, `DefaultProvDbHostImageChecksum`). Pinned rather than
  fetched: a `SHA512SUMS` read from the same server proves only that the server is consistent with
  itself (a compromised mirror serves both), while a checksum shipped in the signed release is a
  second channel; the build is reproducible (every replication-manager of a release builds the
  same template); Debian keeps every dated build (since 2023), so the URL does not move. A newer
  image is a setting change (URL and checksum together). A checksum is required: an empty or
  malformed one is refused before anything is downloaded, a wrong one fails the download task and
  nothing is created.

#### 10.6.2 The on-premise installation of HAProxy; one bootstrap runner for every service

The on-premise backend installed HAProxy with a sequence that removed `/etc/haproxy/haproxy.cfg`
and copied `/bootstrap/etc/haproxy.cfg`, a file no bootstrap wrote: there was no HAProxy
bootstrap, its download failed, and every on-premise HAProxy provisioning failed. That missing
script is what kept HAProxy out of the proxies that get a VM (10.6.1).

- **The bootstrap** (`static/configurator/onpremise/repository/debian/haproxy/bootstrap`, the
  same file under `repository/redhat` and `package/linux`, the paths the `rpm` and `package` tags
  select through `onPremiseBootstrapPath`; `TestProxyHostBootstraps` keeps the three identical, as
  the ProxySQL ones are): it logs in (the main URL, then the DR ones), fetches the proxy's
  configuration archive (`/api/clusters/<cluster>/servers/<host>/<port>/config`, the archive the
  container orchestrators fetch), takes `etc/haproxy/haproxy.cfg` (the runtime API
  configuration), or with `REPLICATION_MANAGER_HAPROXY_MODE=externalcheck` the external-check one
  (`etc/haproxy/haproxy_check.cfg`) and its checks (`init/checkmaster`, `init/checkslave`, installed
  in `/usr/bin`, where that configuration calls them). It checks the file with `haproxy -c` before
  it replaces `/etc/haproxy/haproxy.cfg`, the file the distribution's service reads (an operator's
  file found there before the first one is kept once, `haproxy.cfg.before-repman`), enables and
  restarts the service, and fails unless the service runs. The external checks are installed with
  the file, once `haproxy -c` accepted it; each file is written beside its destination and renamed
  over it. When the service does not start on the new file (a port another service holds:
  `haproxy -c` does not bind), the previous file and checks are put back the same way (a check that
  did not exist before is removed) and the service restarted on them, so a proxy that ran is not
  left down; at a first installation there is nothing to put back, the service stays down with the
  reason. Every failure exits non-zero with its reason. It is never traced. What it downloads lives
  in a directory of its own (`mktemp -d`, private to root, removed on exit): no predictable name in
  `/tmp`; an archive entry with an absolute path or a `..` is refused before anything is
  extracted, and a login answer that is not a token (a JWT) is no login. The password and the
  token reach `wget` through files of that directory (`--post-file`, `WGETRC`), never its
  arguments (F10). The archive's TLS keys are not copied: the TCP-mode
  configuration uses none. Like the bootstrap's own download (`onPremiseBootstrapCommand`) and the
  other bootstraps, the archive is fetched without verifying replication-manager's certificate
  (`--no-check-certificate`, often self-signed): the provisioning trusts the network between
  replication-manager and the host; a CA setting for the whole chain is a follow-up.
- **The package is not the bootstrap's** (the rule of 10.6.1: the bootstraps configure, they do
  not install): a created VM gets `haproxy` from its packages step (`guestPackagesScript`), a host of
  the operator has the distribution's package installed by the operator, as for ProxySQL and
  MariaDB; the bootstrap refuses with that reason when `haproxy` is missing.
- **One bootstrap runner** (`onPremiseRunBootstrap`, T2), the database servers' way, for the
  proxies too: a proxy's bootstrap used the public URL (`api-public-url`, by default
  `https://127.0.0.1:10005`), while the database hosts get `monitoring-address:api-port`. Now the
  proxy's `GetSshEnv` (single-quoted values, as a database server's: a password with a quote, a
  dollar sign or a backslash reaches the script unchanged) and the command go to one shell on its
  input, and a failure returns its last lines with the secrets masked (F10). HAProxy's
  environment adds `REPLICATION_MANAGER_HAPROXY_MODE` (`haproxy-mode`), also seen by the
  `onpremise-ssh-start-proxy-script` and stop scripts.
- **Unprovisioning:** nothing is removed on a host of the operator (as for ProxySQL); a VM
  replication-manager created is destroyed after (10.6.1).
- **The runtime changes are not written back to the file** (12.3, unchanged here): at a
  switchover replication-manager moves the write backend's `leader` slot through the runtime API
  (`haproxy-mode = runtimeapi`, the default); `/etc/haproxy/haproxy.cfg` keeps the leader of the
  provisioning, and at a cluster's first provisioning (the proxies are provisioned before the
  replication is bootstrapped, no server is the master yet) `GetConfigProxyModule`'s placeholder
  `192.0.2.1`, which takes no connection. A restart by hand reloads that leader, and the active
  replication-manager's next monitoring pass repoints it ("HAProxy has leader in cluster but not in
  ... fixing it to master"; on the lab the first query after the restart already reached the
  primary).
  Writing the file at each runtime change is section 12's step (the switch, the hook, the drift
  state), not this one. `haproxy-mode = externalcheck` makes no runtime change: its file lists every
  server and HAProxy's own checks ask replication-manager which one is the master (the proxy's host
  must then reach replication-manager's HTTP port).
- **MaxScale gets no on-premise installation here.** Its package comes from MariaDB's signed
  repository the way ProxySQL's comes from ProxySQL's, and replication-manager generates a
  configuration for MaxScale 2.5 and later (`maxscale-pinloki.cnf`, `maxscale-mode`), but: the
  on-premise backend has no MaxScale path at all (no bootstrap, no provisioning, start or stop
  branch: a new installation, not a missing script), MaxScale keeps its runtime changes in its own
  persisted configuration directory, which a bootstrap would have to reset as the ProxySQL one
  resets its database, and its licence (BSL 1.1; for 24.02 production use "with a total of less
  than three server instances" without a subscription, GPL after the change date) makes an
  automatic installation on a client's VM a product decision. `proxyGetsHost` stays false for it.

## 11. The secret facet on every backend: on-premise first

### 11.1 The rule

The `SecretOrchestrator` facet (2.1) is mandatory: `SecretStore`, `ServerSecretStore`,
`InitCredentials`, `RotateDatabasePassword`, `UnprovisionSecret`, and the root-password
drift check that `checkOpenSVCRootPassword` does for OpenSVC alone today, exist on every
backend. No backend answers `ErrOrchestratorNotSupported` to them once its step has landed;
until then the step 1 adapter's not-supported writer is the recorded gap of 2.5, and the
matrix test turns each cell to implemented with the step. What the facet guarantees,
whatever the backend:

- the cluster's services read the database root password, the jobs key and the
  replication-manager login from **one place the orchestrator owns**, written by
  replication-manager through the credential chain's version queue (`credstore.StoreWriter`,
  `WriteAll`), never by hand;
- a rotation reaches that place as it reaches the Vault entries, through the same queue, with
  the superseded value kept as `<KEY>_OLD` (as `openSVCStore` and `k8sStore` do);
- a drift between that place and replication-manager's reference is a state (WARN0275),
  rewritten at every tick until it clears; a failed write, a failed removal, a failed read is
  a state (ERR00149 on the server, WARN0326 on the orchestrator), never a log line alone
  (F7, T5);
- an unprovision removes it.

The one interface is the existing one: `orchestratorStore` (`store_orchestrator.go`) =
`credstore.StoreWriter` + `ReadCurrent(key)`. The on-premise, localhost and SlapOS backends
implement it; the script backend maps it to hooks. `orchestratorStoreWriter()`,
`initCredentials()`, `ProvisionRotatePasswords()`, `checkOpenSVCRootPassword()` and
`checkInitCredentials()` lose their type switches and call `cluster.Orchestrator()`'s facet.

### 11.2 On-premise: the credentials directory on each database host

What OpenSVC gives a database service today is a secret object (`<cluster>/sec/env`:
`MYSQL_ROOT_PASSWORD`, `JOBS_API_KEY`, `REPLICATION_MANAGER_PASSWORD`, `SHARDPROXY_ROOT_PASSWORD`)
projected as files in the container at `/credentials` (`{name}-sec/:/credentials` in
`OpenSVCGetVolumeDataSection`'s mounts, the `secrets` keyword of the `-sec` volume,
`prov_opensvc_db.go:1372-1383`). The jobs CLI already reads the key there
(`utils/jobapi/stream.go:99-104`: `$JOBS_API_KEY`, else `/credentials/JOBS_API_KEY`), and so
does the init container for its login. The on-premise backend gives the host the same thing:

- **Where:** a credentials directory on each database host, `/etc/replication-manager/credentials/`
  by default, root-owned, mode 0700, one file per key, mode 0600: `MYSQL_ROOT_PASSWORD`,
  `JOBS_API_KEY`, `REPLICATION_MANAGER_PASSWORD` (the login the config fetch uses, as the
  OpenSVC init container's), and the `<KEY>_OLD` files of a rotation. Setting
  `onpremise-credentials-dir` (T16, T19: the `onpremise-` family), default as above; a
  host where it cannot be created (not root, read-only) is ERR00149 on the server at provision.
- **How it is written:** over the SSH session the on-premise provisioning already opens,
  `OnPremiseConnect(server)` (`prov_onpremise_db.go:36`, `go-sshclient`, key or password from
  `onpremise-ssh-credential`), the one `JobRunViaSSH` (`srv_job.go:1543`) runs the jobs script
  through. The writer is `hostCredentialStore` (`cluster/store_orchestrator_onpremise.go`),
  implementing `orchestratorStore`: `WriteAll` opens the session once per call, writes each
  item to `<dir>/<KEY>.tmp` through the session's stdin (never on a command line, F10), moves
  it into place, keeps the previous content as `<KEY>_OLD`, with the version queue's timeout
  (`storeTimeout`); `ReadCurrent` reads the file over the same session. A server entry's store
  (`ServerOrchestratorStore`) is the same directory with the instance prefix on the file name
  (`<instance>_<KEY>`), as the OpenSVC and Kubernetes server stores prefix their keys.
- **Init credentials:** `initCredentials()` returns, for on-premise, `REPLICATION_MANAGER_PASSWORD`
  (the admin login the config fetch and the jobs use, `onlyIfPresent` false: there is no
  service definition to map it, the file is the mapping) and `JOBS_API_KEY`; `checkInitCredentials`
  repairs them once per activation as it does for OpenSVC. The jobs script reads
  `/credentials` today only inside a container: `JobRunViaSSH` exports the key in the SSH
  environment (`GetSshEnv`). Step 2 makes the SSH path read the directory too: `GetSshEnv`
  points `JOBS_API_KEY` and `MYSQL_ROOT_PASSWORD` at `<dir>/` when the directory exists (the
  CLI's `/credentials` lookup gains the directory as a second location, `utils/jobapi/stream.go`),
  so one script, one credentials path, every orchestrator.
- **Rotation:** `RotatePasswords` (`cluster_sec.go:228`) is orchestrator-independent until the
  orchestrator step: the chain sets the new values (`SetAllRevertible`), the SQL changes the
  accounts (`SetUserPassword`), then `ProvisionRotatePasswords(password)` hands the password
  to the orchestrator. On-premise that is `hostCredentialStore.WriteAll` of `MYSQL_ROOT_PASSWORD`
  on every database host of the cluster, the old value to `MYSQL_ROOT_PASSWORD_OLD`, through the
  queue (`queueOrchestrator`), so a host that does not answer is retried and WARN0275 stays open
  until it does; the same for `REPLICATION_MANAGER_PASSWORD` when the admin password changes
  (`cluster_user_rotate.go`).
- **Drift check:** `checkOpenSVCRootPassword` becomes `checkOrchestratorRootPassword`: it reads
  `ReadCurrent("MYSQL_ROOT_PASSWORD")` on every host, compares with `GetDbPass()`, opens WARN0275
  naming the host on a difference and queues the write; the text of WARN0275 names the store
  (`the credentials directory of <host>`) instead of the OpenSVC object. The check runs in the
  background, never on the tick, bounded by `storeTimeout`, as today.
- **Unprovision:** `UnprovisionSecret` removes the directory over SSH; a host it cannot reach
  leaves WARN0326 and the directory, named, for the operator.
- **What does not change:** the database itself (no SQL beyond the rotation's own), the client's
  scripts (`prov-db-*-script` keep running around each step), the immutable keys in `/etc`.
  Nothing of the host is read but the directory.

### 11.3 Localhost, script, SlapOS

- **Localhost:** `localCredentialStore` is `hostCredentialStore` without the SSH session: the
  directory is `<server.Datadir>/credentials/` (the layout's data directory, 2.1), written with
  the local file API, same files, same `_OLD`, same drift check, same removal at unprovision.
  The jobs run locally and read it through the same `GetSshEnv` path.
- **Script backend:** five hooks of the one script (4.2), kind `database` per server or
  `cluster` for the cluster's own store, the value **never on argv** (F10): `secret-write`
  (stdin: the server JSON, then the value on file descriptor 3, `REPLICATION_MANAGER_SECRET_KEY`
  the key name in the environment), `secret-remove` (the key, or the whole store for `cluster`),
  `init-credentials` (writes the two login keys; same contract as `secret-write`, called once per
  activation), `rotate-root` (the new password on fd 3, the old one on fd 4 for the `_OLD` the
  client keeps), `secret-check` (prints on stdout the current value of the key named in the
  environment, read by `ReadCurrent`; exit 3 = the client keeps no copy, the drift check then
  records WARN0275 as "unverifiable" and does not rewrite). The client of section 10 answers
  them with the Ansible task that writes their own vault or the host file; the reference script
  of step 2b writes the on-premise directory.
- **SlapOS:** SlapOS offers no secret object the services read; its databases are processes in
  partitions on hosts replication-manager reaches the same way as on-premise ones. The SlapOS
  backend inherits `hostCredentialStore` with the partition's directory as the location
  (`<partition>/etc/replication-manager/credentials/`, from `slapos-db-partitions`) over its own
  channel: the SlapOS backend has no SSH session today (its methods are cookies and a SQL
  shutdown), so step 2 gives it the on-premise session when `onpremise-ssh` is on for the
  cluster, and records ERR00149 on the server otherwise. SlapOS is not on any client's path; it
  gets the facet because the rule has no exception, not because a client waits.

### 11.4 What step 2 ships for the secret facet

`cluster/store_orchestrator_onpremise.go` (`hostCredentialStore`, `localCredentialStore`),
the five script hooks in `orchestrator_script.go`, the rewiring of `orchestratorStoreWriter`,
`initCredentials`, `ProvisionRotatePasswords`, `checkOpenSVCRootPassword`,
`checkInitCredentials`, `cluster_user_rotate.go` and `Unprovision` to the facet, the
`onpremise-credentials-dir` setting, the jobs CLI's second credentials location, the WARN0275
text naming the store, and the matrix rows of 2.5 turned to implemented. T13: the on-premise
Docker framework — provision writes the directory, the jobs run with the key from it, a
rotation rewrites it with `_OLD`, the drift check opens and clears WARN0275 when a file is
altered on the host, unprovision removes it; OpenSVC and Kubernetes rotation unchanged. Unit
tests: `TestHostCredentialStoreWriteAll` on a fake SSH session, `TestRotationRewritesHostCredentials`,
`TestScriptSecretHooks` (the value never in argv, the fd contract, exit 3 on `secret-check`).

---

## 12. Proxies: a route changed at runtime is materialized in the configuration

### 12.1 The principle (the maintainer's)

**If replication-manager changes a route in a proxy, whatever the orchestrator, the route
must be materialized in the configuration; if the backend cannot, the change is disabled for
that orchestrator.** The case behind it, at an on-premise client: replication-manager changed
HAProxy at runtime (the Runtime API), the configuration file on the host was never
regenerated, a hand restart of HAProxy reloaded the old file and the routes went back to the
wrong state. Nothing said so until the application failed.

It is the same concept as the database configurator's: replication-manager says whether it
is in charge of a configuration or not. For the databases that is
`prov-db-apply-dynamic-config` (`ProvDBApplyDynamicConfig`, "Dynamic database config
change"): on, replication-manager generates, pushes and reconciles the database configuration
(the configurator, the config bundle, the dynamic variables); off, it drives the database and
leaves the configuration to the client. The proxies get the sibling by the same transform:

| Setting | Field | Meaning |
|---|---|---|
| `prov-proxy-apply-dynamic-config` (bool, default the value of `prov-db-apply-dynamic-config`) | `ProvProxyApplyDynamicConfig`, json `provProxyApplyDynamicConfig` | **in charge:** replication-manager generates the proxy configuration (`GetProxyConfig`, the templates of `share/`), pushes it where the proxy reads it at start (`RefreshProxyServiceDefinition`: the OpenSVC template, the Kubernetes ConfigMap and Deployment, the file over SSH on-premise, the local file, the partition), and checks the drift. **not in charge:** replication-manager drives the proxy at runtime only; the client's hook materializes the change; without a hook the runtime change is refused. |
| `prov-proxy-config-change-script` (string, default empty) | `ProvProxyConfigChangeScript` | the client's hook that regenerates and reloads the proxy configuration when replication-manager is not in charge (an Ansible run, for instance), named as `prov-db-dynamic-resource-change-script` is: `<family>-<concept>-change-script`. It receives on stdin the proxy's JSON and the cluster's server list with their roles, as `GET /api/clusters/<cluster>/topology/proxies` and `.../topology/servers` serve them, the proxy's host and port on argv, the credentials in the environment (4.2); exit 0 = materialized, 3 = not supported, else failed. |

The two switches are one concept and share one place in the GUI: the cluster settings'
"configuration" group where `prov-db-apply-dynamic-config` sits, with the proxy switch and
its hook beside it, and the states of 12.2 shown on the proxy's card.

### 12.2 The transaction, the refusal, the drift

Every runtime change replication-manager makes to a proxy (12.3 lists them) is followed, in
the same operation, by the materialization of the regenerated configuration where the proxy
reads it at start:

- **in charge:** `RefreshProxyServiceDefinition(prx)` of the cluster's orchestrator (2.1),
  the backend's own push (2.5), through `cluster.proxyOrchestrator(prx)` (9.4);
- **not in charge, hook set:** the hook runs with the current server list; exit 0 closes the
  operation;
- **not in charge, no hook:** the runtime change is **not applied**: the method returns
  `ErrOrchestratorNotSupported` with the reason "proxy configuration not managed and no
  `prov-proxy-config-change-script`", and the state WARN0328 opens on the proxy; the feature
  (a failover's route switch, a maintenance, a weight) is visibly disabled for that proxy
  until the operator sets the switch or the hook. A failover never silently leaves a proxy
  pointing at the old master: the refusal is logged as the failover's own error on that
  proxy, and the state says what to set.

The runtime change and the materialization are one transaction from replication-manager's
point of view: a materialization that fails (the push refused, the file not written, the
hook exit non-zero) opens WARN0328 on the proxy, naming the proxy, the backend's target (the
template, the ConfigMap, the file, the hook) and the error; the GUI shows "runtime differs
from configuration" on the proxy. The runtime change itself is kept (the application is
routed right now); the state says the next restart of the proxy will not be.

**The drift check, per tick** (`CheckProxyConfigDrift`, in the proxy check loop of
`prx_chk.go`): the proxy's running definition (the HAProxy Runtime API's `show servers state`,
ProxySQL's `runtime_mysql_servers`, MaxScale's REST servers, the shard proxy's server
tables) compared with the configuration replication-manager expects for the current topology
(`GetProxyConfig` rendered in memory, not written); a difference opens WARN0328 with the
differing servers, whoever wrote the file, and clears it when they agree. The check reads,
never writes. The on-premise case of 12.1 would have been a state the day it happened.

| State | Level | Severity | When | Clears |
|---|---|---|---|---|
| WARN0328 | server (the proxy) | WARNING | the proxy's runtime differs from its configuration: a materialization failed, or a runtime change was refused for want of a hook, or the drift check found a difference. Text: `Proxy %s: runtime differs from configuration (%s): %s` | the materialization succeeds, or the drift check finds them equal |

### 12.3 Inventory of today's runtime changes without a regenerated configuration

| Proxy | Runtime change today | Where it is made | Configuration today, per orchestrator |
|---|---|---|---|
| HAProxy | `add server`, `del server`, `set server ... addr`, `set server ... fqdn`, `set server ... state maint/ready`, `set weight` through the Runtime API (stats socket) | `cluster/prx_haproxy.go`: `reconcileReadBackendServers`, `completeOrRollbackPendingAdd`, `removeReadBackendServer`, `SetMaintenance`, `setReadBackendMaintenance`, `Failover`, `BackendsStateChange`; `router/haproxy/runtime_api.go`, `runtime.go` | **localhost and `haproxy-mode = standby`:** `HaproxyProxy.Init()` renders `haproxy_config.template` to the local `haproxy.cfg` and reloads (`prx_haproxy.go:306-364`): materialized. **OpenSVC, Kubernetes:** the container fetches the generated configuration at start when `prov-proxy-start-fetch-config` is on (`startReappliesProxyConfig`): materialized at the next start, not written at the change. **On-premise:** the HAProxy bootstrap writes the generated configuration to `/etc/haproxy/haproxy.cfg` and restarts the service at provision (10.6.2; before it, the provisioning copied a file no bootstrap wrote and failed); **nothing rewrites it afterwards**: the client's case. `startReappliesProxyConfig` says so (on-premise never reapplies on start). **The first fix of step 3.** |
| ProxySQL | `INSERT`/`UPDATE`/`DELETE mysql_servers`, `LOAD MYSQL SERVERS TO RUNTIME`, the query rules, the users, through the admin interface | `router/proxysql/proxysql.go`: `AddServerAsReader`, `AddServerAsWriter`, `SetOffline`, `SetOnline`, `SetReader`, `SetWriter`, `DropReader`, `DropWriter`, `ReplaceWriter`, `AddUser`, `LoadQueryRulesToRuntime`; `cluster/prx_proxysql.go` | the proxy persists its own runtime through `SAVE MYSQL SERVERS TO DISK` (`proxysql.go:518`), `SAVE ... VARIABLES TO DISK` (533, 538): materialized in ProxySQL's own database on every orchestrator, as long as the proxy starts from that database and not from a configuration file (`prov-proxy-start-fetch-config` on OpenSVC and Kubernetes re-fetches the generated one). The drift check covers the case where a restart loads the file instead. |
| MaxScale | `SetServer`, `ClearServer` (maintenance, drain), `SetMasterAcceptReads`, `RestartMonitor` through the REST API (`PATCH`) or maxadmin | `router/maxscale/maxscale.go` | MaxScale persists REST changes in its own persisted configuration directory (its behaviour, to be verified in step 3); the generated `maxscale.cnf` is fetched at start on OpenSVC and Kubernetes; on-premise and localhost the file is the provision's. |
| Shard proxy (Spider) | the server and connection definitions changed in SQL on failover and backend change | `cluster/prx_mariadbshardproxy.go`: `Failover`, `BackendsStateChange` | the definitions live in the proxy's own system tables: materialized by the database itself. |
| MyProxy | in-process routing | `cluster/prx_myproxy.go` | the proxy is replication-manager's own process: its configuration is replication-manager's state; nothing to materialize (the one proxy outside the rule, and the reason it is not in the not-applicable table of 2.5: there is no file to drift from). |

Step 3 (section 5) carries the rule: the on-premise HAProxy first (the client's case), then
the on-premise ProxySQL and MaxScale file paths, then the switch, the hook, the refusal and
the drift check on every backend. **T13 scenario, on the on-premise Docker framework:** with
`prov-proxy-apply-dynamic-config` off and the hook set to a reference script that regenerates
the proxy configuration from the server list it receives: a switchover moves the writer, the
proxy's configuration on the host changes in the same operation, the proxy is restarted by
hand (the container restarted), the route survives; with the hook unset: the switchover's
route change on that proxy is refused, WARN0328 opens, the proxy keeps the old route and says
so; with the switch on: replication-manager writes the file over SSH and the same restart
keeps the route; a file altered by hand on the host opens WARN0328 at the next tick.

---

## 13. Step 2 as implemented: the provisioning through the interface (#2628)

The interface of step 1 was in place from 2026-11-18, but `cluster/prov.go` kept its switch
statements: no provisioning reached a backend through it, and a step every backend needs was
written once per backend (the replication user: inside the localhost backend, in `Bootstrap()` for
the others, a third copy on the way for on-premise). This step routes the provisioning through the
interface and gives the common steps one place.

### 13.1 What goes through the interface

| prov.go function | Reaches the backend through |
|---|---|
| `ProvisionServices` (databases, then proxies) | `cluster.orchestrator(server).ProvisionDatabaseService`, `cluster.proxyOrchestrator(prx).ProvisionProxyService` |
| `InitDatabaseService`, `UnprovisionDatabaseService` | `cluster.orchestrator(server)` |
| `Unprovision` (proxies, databases, the cluster secret) | `proxyOrchestrator(prx).UnprovisionProxyService`, `orchestrator(server).UnprovisionDatabaseService`, `Orchestrator().UnprovisionSecret` |
| `StartDatabaseService`, `StopDatabaseService` (and `StopDatabaseServiceClean`, `RestartDatabaseService`'s stop and start, which call them) | `cluster.orchestrator(server)` |
| `InitProxyService`, `UnprovisionProxyService`, `StartProxyService`, `StopProxyService` | `cluster.proxyOrchestrator(prx)` |
| `InitAppService` | `cluster.Orchestrator().ProvisionAppService` |

`cluster.proxyOrchestrator(prx)` is the per-proxy resolution of 9.4: the localhost backend for an
HAProxy in `haproxy-mode = standby` (`proxyRunsOnMonitor`), the cluster's otherwise.
`TestProvisioningFunctionsHaveNoDispatch` (`cluster/prov_orchestrator_dispatch_test.go`) names these
functions and fails on any dispatch line in them; the file lock's count for `prov.go` drops.

Still dispatching on the type in `prov.go`, for a later step: the atomic restart (`RestartDatabaseService`
with a resource id, the Kubernetes pod replacement), `UpgradeDatabaseService`, `UpdateDatabaseServiceConfig`,
`UpgradeDatabaseDeploymentOnStart` (step 4), the test bootstrap's jobs table.

### 13.2 What did not change

- **The backends keep their `errorChan` contract.** Each provisioning method of a backend still
  reports by a send on `cluster.errorChan`; the adapter reads it (`awaitProvisioning`). prov.go
  starts each operation in a goroutine of its own (`startServiceOp`) that reports the adapter's
  return on a channel local to the call, buffered for every operation started, and reads one result
  per operation while it holds `provisioningMutex`. The contract is exact: one send per
  operation, on every path, and none for an operation nobody reads (13.3 lists the paths that broke
  it and are fixed). Moving the sends out of the backends (2.2) is left for its own change, with the
  mid-flight sends of #1769 (`GetDatabaseServiceConfig`, `OpenSVCGetDBEnvSection`).
- **The localhost stop.** The localhost adapter's `StopDatabaseService` calls the on-premise stop (the
  SQL shutdown), which is what prov.go always ran for a localhost server (1.1). Switching to
  `LocalhostStopDatabaseService`, which also stops the replication link and returns the shutdown's
  error, changes a stop path and waits for its own decision.
- **Scripts and cookies.** The client hooks (`prov-db-*-script`, the proxy ones) run at the same
  place; the cookies are set and removed at the same places, with one exception (13.3).
- **Not supported.** An operation a backend does not have answers `ErrOrchestratorNotSupported`:
  for a provision or unprovision of a proxy or an app, a logged skip (9.4), never a failure; for a
  start or a stop, the "No valid orchestrator" error the switch's default returned.

### 13.3 What changed, and why

- **The proxies' results in `ProvisionServices` are read.** The old loop read `errorChan` only for
  proxies of type `*Proxy`, which no proxy is (`*HaproxyProxy`, `*ProxySQLProxy`, ...): no result
  was read, each proxy's provisioning goroutine stayed blocked on its send, and the next provisioning
  operation of the cluster (an unprovision, an added server) read those stale results instead of its
  own (#1769's cross-talk, since 2021). Every proxy's result is now read before the mutex is
  released; a proxy reported done gets its provision cookie, as `InitProxyService` always gave it.
  The bootstrap now waits for the proxies' provisioning. One OpenSVC path (v2 daemon API, ProxySQL
  template error) returned without a send: it sends now, so the wait cannot hang on it.
- **An unknown orchestrator type** fails the provisioning operations with the sentinel instead of
  blocking forever on `errorChan` (the switch launched nothing and then waited); SlapOS proxies, whose
  provision and unprovision are empty and never sent, are a logged skip instead of a hang.
- **One send per operation** on the paths the provisioning now waits for (each extra send stayed
  blocked until the next provisioning operation of the cluster read it as its own result; each
  missing one would block the wait for good, with the mutex held):
  - the on-premise and localhost HAProxy and ProxySQL provision and removal helpers sent, then their
    one caller sent again: the helpers return their error and send nothing, the caller sends once;
  - the localhost database provisioning had a path without a send (the copy of the initial datadir)
    and the on-premise one paths with two or three (environment setup, bootstrap): each is now a
    function that returns its error (`localhostProvisionDatabase`, `localhostUnprovisionDatabase`,
    `onPremiseProvisionDatabase`) behind a wrapper that sends exactly once; a failed environment
    setup now stops the on-premise provisioning instead of running the bootstrap without it;
  - the shard proxy paths ran a database provisioning (one more send) inside the proxy's: they call
    the functions that send nothing;
  - `LocalhostStartProxyService` and `OnPremiseStartProxyService` sent on `errorChan`, which nothing
    reads for a start: the start blocked for good. They return their result only.
- **The common post-provision step** (13.5).

### 13.4 Known, unchanged, for the `errorChan` change (closed by decision 1, 2.2)

- A result is not reliably the one of the server it is logged for: the backends' sends carry no
  identity, and several adapters wait on the shared channel at once. prov.go logs results in its own
  order, as before. The common step does not depend on it (it connects to every server).
- The wait has no bound of its own: a backend path that never sends would hold the wait, and the
  mutex. The paths were audited for it (13.3); a bound would be a new setting, which waits for the
  change that makes the methods return their error (2.2).
- The localhost adapter's stop is the on-premise SQL shutdown (13.2): any caller of the interface's
  `StopDatabaseService` on localhost gets it, not `LocalhostStopDatabaseService`, which only the
  localhost database removal still calls.

### 13.5 The common post-provision steps

A backend only gets the machine or container up and the database started, then reports done.
`ProvisionServices` then runs, once and for every backend: `WaitDatabaseCanConn` (bounded), then
`afterDatabasesProvisioned(servers)`: the replication user on a real connection to each database
server this provisioning brought up (`dbhelper.CreateReplicationUser`, outside the binary log, the
replication grant only), retried while it starts, a failure kept as WARN0390 on that server
(`doc/implementation/cluster/PROVISION_REPLICATION_USER.md`). The provision cookie stays where it was
(set when the backend reports the server done), then the proxies, then `Bootstrap()`'s replication
bootstrap. The servers are passed in, never re-derived from a marker or from the monitor's view: right
after a provisioning the monitor has not read them (`IsMaxscale` until the first read, the failover
state of the provisioning), which made the old cluster-level step skip every server (#2627). The
localhost backend's own copy is gone; the database user of a localhost server gets the grant option
on every host so the common step can grant.

A new backend (the Proxmox VM creation, the script backend of section 4) gets the machine up and the
database started, and inherits the step. It must not create the replication user itself.

On Galera the provisioning then ends its bootstrap (#2636, `endGaleraBootstrap`, design in
`GALERA_BOOTSTRAP.md`): once the node it bootstrapped (the pinned node of `ProvisionServices`, the
server of `InitDatabaseService`) is Synced in a Primary component another Synced node shares, read
on connections of its own within the same budget (`provisionStepWait`, `retryProvisionStep`,
`newProvisionStepDB`, shared with the replication user), the pin is released and each Synced node
goes through `RemoveDatabaseBootstrapOption`. The decision and the wait are common; only the
removal from a service definition is the backend's, and only OpenSVC v3 has one to remove.

| State | Level | Severity | When | Clears |
|---|---|---|---|---|
| WARN0390 | server | WARNING | the provisioning could not create the replication user on the server. Text: `Replication user %s not created on %s by its provisioning: %s -- ...` | a later provisioning creates it; the server is unprovisioned; the monitor sees the account with its replication grant (`CheckPrivileges`) |

## 14. The configuration model and the script contract as implemented

### 14.1 The blocks (section 3, decision 2)

- `config.OrchestratorConfig` (`config/orchestrator_block.go`) is the struct of a block: each
  setting is the field of `config.Config` of the same name with the same tags, `secret:"true"`
  included (`TestOrchestratorConfigTwins`), so encryption, masking and the secret cache read the
  tag (`secret_tags.go`); the `orchestrator` tag lists the types carrying a setting. The
  OpenStack settings (`openstack-auth-url`, `openstack-application-credential` (secret),
  `openstack-credential` (secret), `openstack-project`, `openstack-region`,
  `openstack-api-insecure`, `openstack-security-groups` default `none`) exist in a block only.
- A block carries every key of its type, a key it does not set at its default. In memory a
  cluster on a block holds the type in `ProvOrchestrator` (every comparison is on the type) and
  the name in `ProvOrchestratorName`; `ResolveOrchestrator` copies the block's keys onto the
  cluster's config and its secrets into the secret cache (`RebuildSecrets` overlays them);
  leaving the block gives the keys their own value back. The cluster's save writes the name and a copy of the keys the block sets (#2657, for the BO's per-cluster reload); the block stays the source of truth and the cluster settings API refuses one (409). A key of the block is never written in the cluster's `overwrite.toml`: a block value that differs from the configuration file under `/etc` (`prov-orchestrator-cluster`, `prov-net-cni-cluster` in `[Default]`) is the block's, not a change of the cluster to merge, and raised WARN0102 on every cluster of the block before.
- Blocks of a configuration file are read-only. Blocks set through the API are written by the
  global save into `default.toml` as top-level `[orchestrator.<name>]` tables, every secret
  encrypted with the local key (F9). `DiscoverClusters` skips the table; a cluster named
  `orchestrator` is refused.
- API: `GET /api/orchestrators`, `GET/POST/DELETE /api/orchestrators/{name}` (Swagger, the ACL
  rule `GrantGlobalSettings`, the local admin for a change, secrets masked); a block a cluster
  uses or from a file is not removed. GUI: Setup → Orchestrators.
- ERR00148 (config, cluster, ERROR) while `prov-orchestrator` names neither a block nor a
  type: the cluster loads without provisioning, the monitor never stops for it (F2).
- The peer (arbitration standby, DR) gets the blocks set at runtime as every other global
  setting, through the config event log (`doc/implementation/config/CONFIG_EVENT_LOG.md`), no
  other channel: the global save (`SaveDynamic`) key-diffs the `[orchestrator.<name>]` tables of
  `default.toml` against its previous save and appends each change to the instance's
  `event-changed.<id>.log` as `orchestrator.<name>.<key>`, with an empty cluster (a block is the
  instance's), the type first for a creation and last for a removal, a secret as its `hash_`
  ciphertext only. The peer's replay applies the events of one save of one block together,
  through the API's code (`putOrchestrator`, `deleteOrchestrator`, so a script block is checked
  whole and a block of the peer's own files is never changed), under the per-key LWW and the
  echo subtraction of the clusters' events, the provenance kept at the server level
  (`event-log-state.json`, cluster `""`). A replay applies the block changes before the
  clusters' events (a cluster's `prov-orchestrator` may name a new block) and the removals
  after them (a cluster leaves a block before it goes). An older peer ignores the events (no
  cluster of that name). The diff is taken against the content of the last save whose events
  were appended: an append that fails is emitted again by the next save. A change the peer
  refuses (a block of its own files, a block one of its clusters still uses) is consumed and
  logged at WARNING, as a refused cluster event. Trust: a peer applies a block of type `script`
  (an executable path) from the event log as it applies the clusters' hook scripts
  (`onpremise-ssh-*-script`, `prov-db-*-script`) today: the peers share the config repository
  and the encryption key, the channel is as trusted as the instance itself. Code:
  `server/orchestrator_blocks_eventlog.go`.
- Every comparison of a configured `prov-orchestrator` goes through the resolved type
  (`Config.OrchestratorTypeOf`), never the raw string: the terminal sessions' default at load
  (off unless OpenSVC) is decided once the blocks are read, so a cluster on a block of type
  `opensvc` keeps them, and a value saved at runtime stays the operator's.
- **Infrastructure in the block, the cluster attaches it (#2657).** A block carries the infrastructure the services run on:
  - its access (the API URL and credentials of its type);
  - the SSH port and scripts of its hosts;
  - on the backends that drive the hosts (`proxmox`, `script`, `openstack`: the `HasHost` trait), the VM templates (`prov-db-host-template`, `prov-proxy-host-template`), the image (`prov-db-host-image-url`, `-checksum`), the network (`prov-net-cni-cluster`), the DNS zone (`prov-orchestrator-cluster`), the host upgrade script and reboot timeout (`prov-db-host-upgrade-script`, `prov-db-host-reboot-timeout`).

  These are the same keys as the flat form (T16/T19), and the one mechanism of `ResolveOrchestrator` applies. These moved keys are tagged `orchestrator-fallback`:
  - Only a value the block **sets** (neither empty nor the setting's default, `orchestratorBlockHolds`) overrides the cluster's, is owned, and is refused per cluster with its own 409 (`errOrchestratorBlockSetting`).
  - A key the block leaves unset keeps the cluster's own value, and the cluster may still change it.
  - So a cluster that set a template, image, network, DNS zone or host upgrade key on itself before #2657 keeps working at the upgrade (F8). Setting the key in the block takes it over.
  - The keys a block owned before #2657 keep their rule: every key of the type is the block's.
  - **Limit:** a block value equal to the setting's default counts as unset, so a block cannot impose the default on a cluster that holds another value. A block created through the API starts with every key at its default, and the same test that lets those keys leave the cluster's values tells "set" from "created". To impose the default value, leave the key out of the clusters' own settings.
  - When an edit of the block a cluster stays on moves a key between the block and the cluster, the cluster log says so at INFO (`logOrchestratorKeysTaken`), with the key only, never the value. The network and DNS keys reach a script executable through `REPLICATION_MANAGER_HOST_*`, so they are tagged for `script` too.

  The cluster keeps:
  - which block it uses (`prov-orchestrator`);
  - the sizes of its services;
  - the VM under each of its servers (`prov-db-host-vmids`);
  - its rolling-upgrade switch (`prov-db-rolling-upgrade-host`);
  - its SSH identity;
  - the settings of its own services in the Orchestrator panel (start timeouts, service types, the docker, kube PVC layout, ColumnStore and engines bundle switches).

  A cluster without a block (the flat form) is unchanged.
- **The SSH identity is the cluster's (#2657).** `onpremise-ssh`, `onpremise-ssh-private-key` (the cluster's own key file, `GetOnPremiseSSHKeyFile`) and `onpremise-ssh-credential` (the credential chain) are tagged `orchestrator-legacy`: a block no longer lists, owns or locks them, and the block API refuses a value for one (`orchestratorSpecRefusal`), though it may clear one.
  - A block written before that still holds one is read without error, and is saved with it, encrypted (F9).
  - Its value is only the default of a cluster that has none of its own: for a non-secret key, the field still at the setting's default with no `/etc` or runtime value (`orchestratorOwnIsDefault`); for the credential, an empty value from the cluster's chain (`RebuildSecrets` overlays `orchestratorDefaultSecrets` only then).
  - Leaving the block gives the defaulted keys back.
  - **Corner case:** a cluster whose own value equals the setting's default (`onpremise-ssh` off, an empty key path) counts as having none, so it takes the block's legacy value. It cannot opt out while the block holds one; clearing the legacy value from the block (unset) ends it.
  - This fallback was chosen over a migration: a migration would write a credential into each cluster's file and could not run on an `/etc` block.
- **Rights (#2657).**
  - A block is created, changed and removed by the instance administrator only: `isGlobalSettingsAdmin`, checked before anything else in the PUT and DELETE handlers.
  - Reading blocks needs the global settings grant (`/api/orchestrators` ACL rule), with secrets masked.
  - Which orchestrator a cluster deploys on (`/settings/actions/set/prov-orchestrator/`) is allowed to the cluster settings grant (the generic rule) and to the provisioning settings grant (`GrantProvSettings`, a specific rule; the trailing slash keeps `prov-orchestrator-cluster` and `-script` out).
  - The choice lists names and types only: the monitor's `serviceOrchestrators`.
  - A change is refused (409, `ErrOrchestratorChangeWithServices`) while a database, proxy or app of the cluster carries a provision cookie, when the type changes or the backend drives the hosts. Attaching a block of the same type on a backend without hosts (onpremise) stays allowed.
- **One entry per type, inherited by its clusters (#2657, the maintainer's model A).**
  - Each type has an entry, a block named after the type (`[orchestrator.opensvc]`, allowed only for its own type).
  - Extra instances of a type stay named blocks, named `<type>-<suffix>` in the GUI, usually a remote site (14.4).
  - A cluster attached to an entry inherits its values. A flat cluster with `prov-orchestrator = "opensvc"` resolves to the `opensvc` entry once it exists: the attachment is the name, and the inheritance is `ResolveOrchestrator`. A value the entry leaves empty (a fallback key) keeps the cluster's own.
  - The source of truth is the entry. **The cluster stores a copy of its orchestrator's values, written at each change of the entry** (`setOrchestratorBlocks` saves every cluster through the save callback, T25), for the BO's per-cluster reload. The cluster never changes an inherited key (409, "change it in Setup → Orchestrators").
  - A key set in the instance's `/etc`, command line or environment wins over the type entry (overlaid at load, `loadOrchestratorBlocks`). It is shown locked (`lockedKeys`) and refused by the block API unless unchanged.
  - A type's entry is never removed.
  - The SSH identity and the sizes stay per cluster.
- **The upgrade migration (#2657)** runs at start, after the clusters are loaded and before they run (`runOrchestratorMigration`, planned by `config.PlanOrchestratorMigration`).
  - For each type enabled or in use without an entry, it creates the entry from the instance's values: `[Default]` with the `/etc` and runtime layers, secrets decrypted then encrypted again by the block API (F9).
  - Each flat cluster of that type is compared to the entry key by key, secrets decrypted. A fallback key the entry leaves unset is skipped.
  - When the values are equal, the cluster is attached to the type entry: its values were inherited.
  - When they differ, an extra instance `<type>-<cluster>` is created from the cluster's values, and the cluster is attached to it. So the first edit of a type entry never overwrites a cluster that ran with another collector or another API.
  - The extra instances are created before the type entries, so no cluster file ever holds the entry's values on its way to its own instance.
  - Nothing a cluster runs with changes; only its attachment (`prov-orchestrator`) does.
  - It is logged step by step (F11: names and keys, never a value) and idempotent: a type whose entry exists is never migrated again.
  - It needs `conf-rewrite`, because the entries are saved by the global save.
  - **Never a change of what a cluster runs with (review of #2658):**
    - The extra instance names are unique: a numeric suffix is added when two cluster names give the same name, or when another block holds it.
    - An extra instance a stopped migration already created (same type, exactly the cluster's values) is reused.
    - A type's entry is **held**, not created, while a cluster of the type with values of its own can't get its instance: no valid free name, or its creation or attachment failed. A flat cluster resolves to its type's entry by name and would otherwise run with its values. The next start tries again, and the log says why at ERROR. A type held for good (a cluster name that never gives a valid block name) is released by renaming the cluster, or by the admin creating the type's entry by hand.
  - **Cost:** each block creation re-resolves and saves every cluster. The migration does about one save per cluster and per block it creates, once, before the clusters run.
  - **With `conf-rewrite` off,** the migration is skipped and the clusters stay flat. An admin who later creates a type's entry by hand moves every flat cluster of that type onto it at once: that is the model.
- **A cluster's orchestrator is its own (#2657).** A `prov-orchestrator` set in the `[Default]` section of a configuration file is the instance's default, immutable for the instance (T16: the default can't be marked through the API), never a pin of each cluster.
  - At load, `GetClusterConfig` copies the instance's immutable map into the cluster's without that key (`config.ClusterImmutableFromDefault`, `IsInstanceDefaultKey`), so the cluster's saved value wins.
  - `AddCluster` does the same for a new cluster.
  - The cluster save always writes `prov-orchestrator`, also at the setting's default, so the orchestrator a cluster was created with or chose is kept, and a later change of the default never moves it.
  - The cluster's own section of a configuration file, the command line and the environment still pin it.
  - Before this, the `[Default]` value replaced the cluster's saved value at every restart, and the save never wrote it, so a block chosen through the API or the GUI was lost at restart. This is related to #2635 (a cluster added through the API lost at restart) but is a different bug: there the save and load directories disagree.
- **The instance's type-scoped values (#2681).** Some keys name one infrastructure of one orchestrator type: `prov-orchestrator-cluster` (the OpenSVC cluster, the domain of its services) and `prov-net-cni-cluster` (its network). They are tagged `orchestrator-instance` (`config.IsOrchestratorInstanceKey`). The instance's value of such a key (its `[Default]` in `/etc`, its command line or environment, its global settings) describes the instance's own type, and reaches the clusters of that type only.
  - **The instance's type** is its `prov-orchestrator` as the configuration file, command line or environment sets it, else the setting's default (`InstanceOrchestratorTypeOf`). Never the default the admin marks at runtime: marking another default never moves the instance's values onto other clusters.
  - **Only on an OpenSVC or Kubernetes instance.** The tag lists the types that own such an infrastructure (`orchestrator-instance:"opensvc,kube"`). On an onpremise, local, Proxmox or OpenStack instance the key names nothing of the instance itself, so its value stays the default of every cluster, as before (an instance's DNS zone for its Proxmox clusters keeps working, F8).
  - **At load,** `GetClusterConfig` (`scopeInstanceOrchestratorKeys`, before the saved section is read) works out the type the cluster will resolve (its own section's `prov-orchestrator`, else its saved one, else the instance's). The instance's copy always leaves the cluster's dynamic map, so a dynamic value is the cluster's own. For a cluster of another type, the instance's value also leaves its immutable map and the field goes back to the setting's default (`ScopeInstanceOrchestratorKeysAtLoad`): the cluster's saved value, or its block's, applies, and nothing is locked. A value the cluster's own section of a configuration file or its environment sets is the cluster's and never scoped. A cluster of the instance's type is unchanged: the `/etc` value is inherited and immutable for it (T16).
  - **At runtime,** a change of a cluster's orchestrator (`applyOrchestrator`, after `ResolveOrchestrator`) runs `ScopeInstanceOrchestratorKeys`: a cluster now of another type loses the instance's values (its own runtime value, else the default); back on the instance's type it gets them again, locked again when they come from `/etc`. A key the block in use sets keeps the block's value. `AddCluster` records the same scope for a new cluster, so a cluster created on an OpenStack or Proxmox block never starts with the OpenSVC cluster name.
  - **The type entries:** the overlay of the instance's `/etc` values (`loadOrchestratorBlocks`), the locked keys (`orchestratorLockedKeys`) and the upgrade migration (`orchestratorTypeEntryValues`) apply a type-scoped key to the entry of the instance's type only. Another type's entry starts at the setting's default.
  - **An empty value is empty.** A cluster's own empty value (cleared through the API, saved as `prov-orchestrator-cluster = ""`) is kept at load: no instance value overrides it any more for a cluster of another type. For a cluster of the instance's type whose instance value comes from the global settings (not `/etc`), the save writes the cluster's value even at the setting's default (`InstanceOrchestratorValueDiffers`), so the instance's value never comes back at the next load.
  - **Why:** on an OpenSVC instance, an OpenStack cluster inherited `prov-orchestrator-cluster = <opensvc cluster>` locked from `/etc`. Its servers were renamed `<address>.<cluster>.<opensvc cluster>` at the next start (`hostNetworkDomainFor`), no DNS answered, and they went Failed while the VMs ran; the block's own network and the cluster's empty zone were reported as immutable values changed at runtime (a false WARN0102).
  - No new key, no default changed.
- **The default orchestrator (#2657)** is the instance's `prov-orchestrator`, the key of the default section new clusters inherit. No new key.
  - The admin marks it in Setup → Orchestrators. That writes the key through the global settings API: local admin only, validated against the blocks and the enabled types, and never fanned out to the clusters, so a change of default never moves a cluster.
  - While the admin never set it (no `/etc`, no runtime value, the flag default) and a single extra instance exists, that instance is the default (a type's entry is the type itself).
  - A cluster created without a choice deploys on it (`newClusterOrchestrator`): the add-cluster API without `orchestrator`, the Cloud18 self-service path, a child cluster without one. The new cluster dialog preselects it (`monitor.defaultOrchestrator`).
  - The marked default block cannot be removed.
  - The mark is recorded as a runtime value of the key (`SetDynamicFlag`) and saved even when it equals the setting's default (`SaveDynamic`), so marking that type with a single block present is kept across restarts.
  - The instance-level checks compare a TYPE, never a block name. Self-service, and the veto script that receives the type, use the default's type (`defaultOrchestratorType`).
  - The instance's own OpenSVC stats and agents use `OrchestratorTypeOf` of the instance's `prov-orchestrator`, not the implicit single-block default. They connect with the instance's flat OpenSVC settings (`opensvc-host`, the admin user, the p12): they run on an OpenSVC instance, also once an OpenSVC block is marked as the default, and never against a host the instance does not configure. An OpenSVC block's own collector is reached through its clusters.
- **The GUI reads the orchestrator in one place, `share/dashboard_react/src/utility/orchestrator.js`,** never from a list of types of its own. The cluster API (`GET /api/clusters/{cluster}`, `buildClusterAPIPayload`) sends:
  - `config.provOrchestrator`: the resolved type;
  - `config.provOrchestratorName`: the block;
  - `orchestratorTraits`: the backend's `OrchestratorTraits`;
  - `orchestratorBlockSettings`: the keys the block sets.

  `hasHost` shows the host actions and host settings; `hostBySsh` shows the SSH settings.

  On a block, the Configs page shows a read-only summary of what the block provides (each key, its value from the cluster's masked config) and the cluster's own rows; without a block, every row stays editable. The block editor groups its keys: Access, SSH, VM templates and image, Network and DNS, Upgrade, Storage.

  Proxy Provision / Unprovision is offered where `ProvisionProxyService` does something:
  - every proxy on a container backend;
  - ProxySQL, HAProxy and the shard proxy on an SSH host backend;
  - none on SlapOS.

### 14.2 The script contract (section 4) and its host actions

- `cluster/orchestrator_script.go`: type `script` runs `prov-orchestrator-script`, a delivered
  type (`openstack`; `orchestrator-proxmox` for the proxmox VM creation) its signed executable
  found where the plugins are delivered, signature checked and started only with a licence of
  the instance. Without it every action answers not supported.
- A delivered executable is verified (signature, licence) and then run by its path, as the
  replication plugins are: the plugin directory must be writable by replication-manager's user
  only, or a binary could be replaced between the check and the run.
- A delivered executable is the plugin family `orchestrator` (`pluginsig.FamilyOf`: the prefix
  `orchestrator-`, its wire = this contract's version, 2 since the proxies' VMs: 4.2): the signer
  signs it and the delivery from the `-pull` repository copies it like the other plugin families.
  Without the family both refused it (`unknown plugin family`), and a publishing plugin build fails
  when one enterprise plugin is not signed: the plugin source of the executables reaches the
  signer's main only after this change is in the replication-manager that builds the plugins.
- **One orchestrator wire per published set.** The releases of a line and set wire share one set
  directory, replaced at each publish (`plugins/<platform>/<line>/embedded/[nightly/]wire-v<N>/`),
  and an instance runs only the executables of its own orchestrator wire: a release of wire 2
  publishing into the set of the wire-1 releases would have left those with executables they
  refuse. So the orchestrator wire 2 raised the set wire (`pluginsig.PluginSetWireVersion`, the
  Makefile's `PLUGIN_SET_WIRE`) from 4 to 5, the rule for any family wire, never a set name of its
  own (`wire-v4-orchestrator2`, the first form, was never published). The wire-1 releases keep
  `wire-v4/` and their release symlinks, a wire-2 release publishes `wire-v5/` with its symlink
  pointing there. The back office follows a release's symlink; for a nightly it reads the set of the
  build's own wire from the signer's `release-lines.json` (`embeddedWires`: set wire 5 from
  `v4.0.3-477`, the develop build that brought orchestrator wire 2), updated with the bump.
  The licence builder needs nothing: it builds the
  per-seat `plugin-licence` (a log plugin, keyed by the log wire) and, for an air-gapped seat, the
  public plugins of the requested release from that release's own source, all of one wire; it
  builds no enterprise executable.
- Exit 3 takes the generic path: the on-premise backend over SSH (database and proxy
  lifecycle, check, nodes, upgrade). The rolling upgrade's upgrade step goes through the
  backend, so a script cluster runs its `upgrade` action (10.3).
- A failure opens ERR00149 (the number of 2.4's state: ERR00122 is the licence plugin's) at
  the server's level for a service, the cluster's otherwise, with the action, the exit code or
  the kill at the timeout and the last error line, every secret of the environment masked; the
  next success of the same action on the same target closes it.
- The settings only a type carries (`proxmox-api-*`, `openstack-*`) reach its executable as
  `REPLICATION_MANAGER_<KEY>`, decrypted, in the environment only.
- Standard input of the `cluster` kind: `{"name", "orchestrator", "orchestratorType"}`, the
  cluster's identity only, not the cluster JSON of section 4.2. Why: the cluster-kind actions
  (`nodes`, `storages`, `traits`, `check`, `rotate-passwords`) need the cluster's name and its
  orchestrator, nothing else; the cluster JSON of `GET /api/clusters/{cluster}` is what the API
  handler serves to one user under its ACL, large (every server and state) and redacted by
  that handler, so handing its marshalled form to an executable outside that path is one more
  place a secret could leak (F10) for no use. A script that needs more reads the API with the
  `REPLICATION_MANAGER_URL`, `_USER`, `_PASSWORD` its environment already carries (4.2), under
  the ACL of that account.

### 14.3 The host actions (section 4, extended)

| Action | Kind | Extra environment | Answer (one JSON object, the last line of stdout) | Exit 3 |
|---|---|---|---|---|
| `provision-host` | database, proxy | `REPLICATION_MANAGER_HOST_NAME`, `_CORES`, `_MEMORY_MB`, `_DISK_GB`, `_DATA_VOLUME_TYPE`, `_DATA_FS` (prov-db-disk-fs), `_DATA_DIR` (the data directory), `_SSH_PORT` (onpremise-ssh-port), `_USER`, `_PUBLIC_KEY`, `_TAG`, `_DOMAIN`, `_TEMPLATE` (the kind's), `_IMAGE_URL`, `_IMAGE_CHECKSUM` (a missing template's image and its SHA-512), `_NETWORK`, `_ADDRESS`, `_PORTS` (the TCP ports the service listens on, comma separated: a database server's port; a proxy's admin port, then its write, read and read-write ports, each once) | `vmid`, `node`, `address` (and on a failure after the creation, `vmid` with a non-zero exit: the VM is recorded for the unprovisioning) | nothing to create |
| `unprovision-host` | database, proxy | `_HOST_NODE`, `_HOST_VMID`, `_HOST_TAG`, `_HOST_DOMAIN` (its DNS record) | `state`: `destroyed`, `absent` (the entry goes) or `kept` (a VM without the tag) | the VM and its entry kept |
| `host-status` | database (proxy: the stale-entry check before a creation) | `_HOST_NODE`, `_HOST_VMID` | `vmid`, `node`, `state` (`running`, `stopped`, `paused`, `absent`, `unknown`), `uptime` (s) | not supported (501) |
| `host-start`, `host-stop`, `host-reboot` | database | `_HOST_NODE`, `_HOST_VMID` | nothing required | not supported (501) |
| `resize-data-volume` | database | `_HOST_NODE`, `_HOST_VMID`, `REPLICATION_MANAGER_DISK_SIZE_GB` | `dataVolumeSerial`, `dataVolumeSizeGB`, `state` (`grown`, `unchanged`); a size above the one asked is a refused shrink (WARN0221) | the on-premise resize path |

After a grown volume replication-manager grows the filesystem of the data directory over SSH
(xfs_growfs, resize2fs), found by the volume's serial under `/dev/disk/by-id`.

`_DATA_FS`, `_DATA_DIR` and `_SSH_PORT` were added when the OpenStack executable left the
public tree: its guest formats and mounts the data volume at the first boot (cloud-init) and its
security group opens the SSH and database ports, which the variables above did not carry; the
domain on `unprovision-host` is where its DNS record goes. `_PORTS` came with the proxies' VMs
(10.6.2): the contract carried one port, a proxy's admin port, so a backend that opens a firewall
for the VM it creates (a security group) left the proxy's client ports closed
(`hostServicePorts`, the same rule for every executable, the client's own included). The proxy
kind and `_PORTS` are the contract's wire 2 (4.2): a delivered executable of wire 1 is refused. The answer comes as the last line of
stdout; an executable answers the VM as soon as it exists (a line with `vmid`), so a failure or
a kill at the timeout after still leaves it recorded for the unprovisioning.

The two delivered executables (`orchestrator-proxmox`, `orchestrator-openstack`) are commercial:
their source, tests and lab notes live in the plugin repository (`source/orchestrator-*`), built
and signed by the plugin pipeline as the other enterprise plugins. `orchestrator-proxmox` answers
`provision-host`, `unprovision-host`, `host-status`, the power actions and `check` (exit 3 for the
rest: the database and proxy services take the on-premise path; since 17.6 it is the only Proxmox
code, the public tree has none);
`orchestrator-openstack` answers the seven host actions and `check` (a sign-in), exit 3 for the
database and proxy services, which take the on-premise path over SSH. Its `host-status` uptime
counts from the later of Nova's launch time and the boot it last asked (a `repman-boot` server
metadata item): Nova keeps the launch time across a reboot, and the rolling host step compares the
uptime before and after.


### 14.4 The network path to a remote orchestrator (VPN)

**Not implemented in the orchestrator GUI change (#2657).** An extra instance of a type (`onpremise-bis`, `opensvc-bis`) usually means a remote site. repman needs a network path to its API and to every host, for SSH, SQL and the proxies' admin ports. Today repman assumes these are routable.

In Setup → Orchestrators, the form that adds an extra instance only shows a notice: "a remote orchestrator needs a network path (VPN) from this replication-manager to its hosts".

The design is `doc/implementation/cluster/ONPREMISE_REMOTE_TUNNEL.md`. The maintainer decided on 2026-12-18:
- the tunnel is WireGuard, embedded in pure Go, managed by repman;
- one tunnel per extra instance;
- it works in both directions;
- it is enterprise by default.

Its new keys and open questions wait for his approval there.

## 15. The common code calls the interface only (#2686)

### 15.1 The rule

The common code of the `cluster` package (every file but `orchestrator_<backend>.go` and
`prov_<backend>*.go`) names no backend: no `GetOrchestrator()` or `config.ConstOrchestrator*`
comparison, no `switch` on the type, no call to an `OpenSVC*`, `K8S*`, `Localhost*`,
`OnPremise*`, `SlapOS*` function. It calls the interface:

```go
func (cluster *Cluster) ProvisionDatabaseServer(server *ServerMonitor) error {
	return cluster.orchestrator(server).ProvisionDatabaseService(server)
}
```

and reads a fact about the backend from `Traits()`. Under the interface an implementation can be
a plugin (the script contract). `TestNoOrchestratorDispatchOutsideRegistry` keeps the count of
the dispatch lines per file and only lets it shrink.

What the common code may call:

| Call | When |
|---|---|
| `cluster.orchestrator(server)`, `cluster.Orchestrator()` | an operation the configured backend runs, the script contract's actions included (provision, start, stop, upgrade, the host facet, the resizer) |
| `cluster.serviceOrchestrator()` | an operation that dispatched on `GetOrchestrator()`: the backend whose own service operations the type reuses (proxmox, script, openstack: the on-premise one, as `serviceOrchestratorType`). The path keeps the backend it ran before this change |
| `cluster.proxyOrchestrator(prx)`, `cluster.proxyServiceOrchestrator(prx)` | the same for a proxy (the localhost backend for an HAProxy in standby mode) |
| `.Traits()` | a fact: `IsContainer`, `HasDNS`, `HasPlanDisk`, `UpgradesByScript`, `HostIsLocal`, `AlwaysProvisioned`, `RunsInPartition`, `StartAppliesConfig`, `VolumeOwnedByStorage`, `DefinitionPushedBeforeRestart`, `HasServiceConfigKeys`... |

A method returns `ErrOrchestratorNotSupported` where the concept does not exist; the caller maps
it to what its old default branch did (nothing, nil, the generic path), so the behaviour of each
backend stays the one it had.

### 15.2 What moved

- `prov.go`: the configuration update, the upgrade (`UpgradesByScript`), the deployment refresh
  on start (`RefreshDatabaseServiceDefinition`), the restart (`RestartDatabaseService`, then the
  generic stop, wait, start), the password rotation (`RotateDatabasePassword`), the freeze, the
  test bootstrap (`PrepareTestDatabase`), the pg cap of OpenSVC (`ArmDatabaseResourceCap`); the
  OpenSVC and Kubernetes helpers left `prov.go` for `prov_opensvc_db.go`, `prov_k8s_db.go`.
- New interface methods: `ArmDatabaseResourceCap`, `ApplyDatabaseResourceCap`,
  `PrepareTestDatabase`, `DatabaseResizer`, `ResizeDatabaseCPU`, `PushDatabaseServiceDefinition`,
  `RunsJobsContainer`, `ApplyDatabaseTagDefaults`, `FreeServicePort`, `ServiceDomain`,
  `RefreshProxyWorkingAgent`, `AppResourceCap`, `ApplyAppResourceCap`, `AppConfigKey`,
  `SetAppConfigKey`, `WithdrawDroppedApp`, `FollowAdminPassword`, `WriteClusterConfigKey`,
  `CheckDatabaseSecret`, `ScrapeResourceSensors`; `ServerSecretStore` takes the plugin. Each has
  its row in `TestOrchestratorMatrix`.
- The OpenSVC code of the common files moved to `prov_opensvc_resize.go`,
  `prov_opensvc_app_resize.go`, `prov_opensvc_store.go`, `prov_opensvc_secret.go`,
  `prov_opensvc_db_node.go`, `prov_opensvc_prx_node.go`, `prov_opensvc_compute_sensor.go`; the
  Kubernetes resizer and store were renamed `prov_k8s_resize.go`, `prov_k8s_store.go`.

### 15.3 Left for the maintainer

- `cluster.go` StateProcessing (the service plan DBU seeded on on-premise, localhost or an empty
  type) and `cluster_sec_galera_sst.go` (the SST account check skipped on on-premise or an empty
  type): monitoring tick code that tells an empty type from an unknown one, which no trait says.
- `cluster_chk.go` CheckOnPremiseSSHKey and CheckOnPremiseSSHConnect, `srv_job.go`,
  `srv_job_backup.go`, `srv_volume_snapshot.go` (`OnPremiseConnect`): the SSH session to a
  database host, used by the jobs whatever the backend when onpremise-ssh is on; it belongs to a
  host session helper, not to a backend, and its place is a choice.
- `app_resize_dynamic.go` ResizeAppDynamicResources: the app live resize is not gated on the
  backend and reaches the OpenSVC reload on any (reloadAppConfiguration, now in
  `prov_opensvc_app_resize.go`); gating it changes behaviour.
- The script contract's `update-service-config`, `refresh-service-definition`, `restart`,
  `freeze`, `unfreeze`, `nodes`, `working-node` actions: the common code never called them, it
  keeps the on-premise path there (`serviceOrchestrator`); which of them the common code should
  reach is a product choice.
- `prov_host_guest.go`: left to the pending on-premise HAProxy work that changes the file.

### 15.4 Phase 2: one package per backend, under `plugins/`

The boundary becomes the compiler's. Every family of implementations behind an interface follows
one layout (the maintainer's, 2026-12-22), a top-level `plugins/` tree:

```
plugins/
  orchestrators/   the interface; onpremise/ opensvc/ script/ k8s/ slapos/ localhost/ (Proxmox: the enterprise plugin, 17.6)
  proxies/         the interface and its capability interfaces; proxysql/ haproxy/ maxscale/ shardproxy/ ...
  monitors/        the interface; rdbms/ valkey/ manticore/ elasticsearch/ ...
  replication/     the contract (wire); binlog/ postgresql/ cdc/ ...   (today plugins/replication)
  archives/        the contract; restic/ plakar/ pbs/                  (today plugins/archives)
  snapshots/
  logs/            the contract; errorlog/ slowlog/ ...                (today plugins/logs)
  assistant/                                                            (today plugins/assistant)
```

- The family directory holds the interface or the contract; each subdirectory is one
  implementation, built in or external (an external one is its own Go module and binary). The
  signer repository mirrors it as `source/<family>/<name>`.
- `plugins/orchestrators` holds the `Orchestrator` interface and the types it names (traits,
  layout, terminal, host status, storage, service instance) and the narrow interfaces the backends
  reach the cluster through (the cluster's settings, its log, its states, its servers' identity and
  cookies, the credentials it serves), which `*Cluster`, `*ServerMonitor`, `*App` and the proxies
  implement. Each backend imports it and never `cluster`; `cluster` imports the backends only in
  its registry.
- The plugin binary names, manifests, wire versions and the layout of the delivered set do not
  change: the back office's plugin injection, the `-pull` repositories and the installed instances
  keep finding and loading the same files (the Makefile plugin targets and the signer build are
  checked at each move).
- One family per pull request, in this order: orchestrators, proxies, monitors; the existing plugin
  families (replication, archives, logs, assistant) later, one pull request each.
- Orchestrators, by real use: on-premise (the narrow interfaces proven there, section 17), OpenSVC
  (its proxy provisioning after the proxies), script, Kubernetes, then SlapOS and localhost moved
  mechanically. Proxmox leaves the public tree for the enterprise plugin (the maintainer, 2026-12-23;
  17.6). The plan, the method sets and the import graph are in the pull request of #2686.

## 16. Proxies: what every proxy does, and its capabilities (#2688)

`DatabaseProxy` (cluster/prx.go) is what every proxy does. What a proxy adds is a capability: a
small interface named after the capability, never after a product (cluster/prx_capability.go). The
common code asks for the capability by a type assertion on it, as monitor.go asks a monitored
object's (`if r, ok := pri.(QueryRuleRouter); ok`), never for `*ProxySQLProxy`; a proxy declares a
capability by implementing it, and a new proxy gets the behaviour with no change in the common code.

| Capability | What it adds | Implemented by |
|---|---|---|
| `QueryRuleRouter` | its query rules (the cluster's rule inventory), the sharding host group and query rules | ProxySQL |
| `TableSharder` | a table spread over several servers (a vtable) | the sharding proxy |
| `MonitorAccountHolder` | its own monitoring account, following the cluster's monitoring password | ProxySQL |
| `AdminAccountHolder` | its own admin account: the password rotation, the admin credential | ProxySQL |
| `DatabaseUsersHolder` | a database with its own users: a credential change reaches them | the sharding proxy |
| `ProvisionedSettingsHolder` | the settings its provisioned service was rendered with | HAProxy |
| `ActiveBootstrapper` | a bootstrap run again when the monitor becomes Active | ProxySQL |
| `MonitorReleaser` | a background listener stopped with its monitor | MyProxy |
| `ReadOnMasterPusher` | proxy-servers-read-on-master applied live when the setting changes | MaxScale |
| `FailoverFalsePositiveChecker` | the master still seen running before a failover (failover-falsepositive-maxscale) | MaxScale |

`TestNoConcreteProxyTypeOutsideItsImplementation` (cluster/proxy_dispatch_test.go) counts the
concrete proxy type assertions per file and only lets the count shrink. Left: the backends' proxy
provisioning (the next step: a proxy describes itself, its service, packages and files, and the
backend does the same generic gesture for all), the pending on-premise HAProxy work, the proxies'
own files, and two assertions on the base `*Proxy` that never match, since no proxy is a bare
`*Proxy` (cluster_has.go HasAllProxyUp, which therefore never sees a proxy down, and
srv_log_plugins.go, which never adds a proxy version, #2690). The MaxScale false-positive check of
the failover asks `FailoverFalsePositiveChecker` since MaxScale moved to plugins/proxies/maxscale:
the proxies' package split is in doc/implementation/plugins/proxies/PACKAGE_SPLIT.md.

### 16.1 The proxies describe themselves to the orchestrators (#2691)

The orchestrator knows no product: the proxy gives its data, the orchestrator does the same
gesture for every proxy.

| Capability | What the proxy gives | Implemented by | Used by |
|---|---|---|---|
| `ContainerProxy` | `ProxyContainer`: its image variable, its mounts per storage layout (the service's volume or its pod directory), its run arguments, entrypoint and command, its environment | HAProxy, ProxySQL, MaxScale, sharding proxy, Sphinx | OpenSVC (`openSVCProxyContainerSection`, container#prx) |
| `EnginesBundleProxy` | the engines its official database image needs and the image the bundle runs in | sharding proxy | OpenSVC (container#04, ENGINES_BUNDLE.md) |
| `ScheduledTaskProxy` | `ProxyTask`: a script of its service run on a schedule | Sphinx (the reindex) | OpenSVC (task#01) |
| `TemplatedProxy` | its placement (proxy, database or Sphinx agents), its server list separator, two push orderings, and its own whole service template, unchanged | HAProxy, ProxySQL, MaxScale, sharding proxy, Sphinx | OpenSVC v2 agent and collector API (opensvc-use-collector-api) |
| `SelfServingProxy` | already answering, so not provisioned again | sharding proxy | OpenSVC v2 and collector API |
| `HostProcessProxy` | its own process on the monitor's host: provision, unprovision, start, stop | HAProxy, ProxySQL, sharding proxy | localhost |

`TestOpenSVCProxyKindSectionsGolden` (testdata/opensvc_proxy_sections.golden.json, 80 cases:
every kind, container type, storage layout, HAProxy, MaxScale and Sphinx mode) was recorded from
develop before the change and proves the rendered definitions unchanged. The on-premise backend
comes after the pending on-premise HAProxy work, which rewrites the same files; the OpenSVC v2
collector-API path (no future) keeps its templates, moved unchanged into the proxies' own files.

## 17. Phase 2, first backend: on-premise in `plugins/orchestrators/onpremise` (#2696)

The first step of 15.4: the boundary between the common code and one backend is the compiler's.
No behaviour changes: the same commands reach the same hosts in the same order, with the same
log lines and errors; no setting, default, HA path, plugin binary, manifest or wire version is
touched.

### 17.1 The packages and the import graph

```
plugins/orchestrators              the family: the contract's value types (OrchestratorTraits,
                                   ServiceLayout, ServiceInstance, Storage, Agent and its SMT
                                   methods, TerminalTarget/Request/Command, HostStatus,
                                   ErrOrchestratorNotSupported) and the narrow interfaces a
                                   backend sees: Host (the cluster: its log), Database (a server:
                                   name, host, URL, its script environment, the wait-start cookie,
                                   the SQL shutdown, the upgrade preamble).
                                   Imports nothing of the cluster.
plugins/orchestrators/onpremise    the backend: Backend (database services, nodes, terminal login,
                                   traits) and onpremise.Host (what it needs of the cluster beyond
                                   the family's Host). Imports the family, config, cluster/hostsession.
cluster/hostsession                the SSH session to a service's host (Config, Dial, Run,
                                   RunScript): the one client configuration every SSH connection
                                   uses, whatever the backend (the jobs, the volume snapshots, the
                                   monitor's SSH check, the terminal, the guests of a host backend).
                                   Imports nothing of the cluster.
cluster                            keeps the Orchestrator interface; aliases the moved types under
                                   their names (same types, same JSON); its adapter
                                   orchestrator_onpremise.go is the only file that imports the backend.
```

The backend cannot import `cluster`: `cluster` imports it, and Go refuses the cycle. So the backend
can only use what `onpremise.Host` and `orchestrators.Database` declare.

### 17.2 Why an adapter stays in the cluster

The `Orchestrator` interface takes the cluster's own types (`*ServerMonitor`, `DatabaseProxy`,
`*App`, `HostTarget`, `ResourceResizer`, `orchestratorStore`). Moving it to the family now would
change the signatures of every backend at once (OpenSVC, Kubernetes, localhost, SlapOS, script,
Proxmox) and of the action-script wrapper (prov_action_scripts.go): the opposite of one backend per
step. So the interface stays where it is until its parameters are the family's narrow interfaces,
and each moved backend is wired by an adapter, `cluster/orchestrator_<name>.go`, which:

- converts the cluster's types into the backend's (`onPremiseDatabase`: a nil `*ServerMonitor`
  stays a nil `Database`, never an interface holding a nil pointer);
- implements the backend's `Host` (`onPremiseHost`: the orchestrator log module, the SSH settings,
  the servers in the cluster's order, the database tags, the start and upgrade scripts, the
  bootstrap command, the redaction of a guest's output);
- keeps the cluster's own part of a call: the VM of a backend that drives the hosts around a
  database's provisioning (`provisionHostFirst`, `unprovisionHostAfter`: common orchestration, the
  host facet of another backend), the change-script resizer, the layouts.

The adapter keeps its methods, so the backends built over it (script, OpenStack and Proxmox embed
`*onPremiseOrchestrator`) and the action-script wrapper (#2694) are unchanged, and the matrix test
still reads the methods each adapter declares.

### 17.3 What moved, what stayed

| Moved to `plugins/orchestrators/onpremise` | from |
|---|---|
| provision (the bootstrap over SSH), start (the start script), stop (SQL shutdown), upgrade (the upgrade script), the node list with its capacity commands (`NodeCommands`), the terminal login, the traits | `cluster/prov_onpremise_db.go` (removed), `cluster/orchestrator_onpremise.go` |

| Moved to `cluster/hostsession` | from |
|---|---|
| the SSH client configuration, the dial, the bounded runner of the monitor (#2532), the output cap, the script runner | `cluster/prov_onpremise_db.go` |

| Stayed in `cluster`, and why | file |
|---|---|
| `OnPremiseGetSSHKey`, `OnPremiseConnect`, `OnPremiseSSHRun`, `runGuestScript`, `dbConnectTimeout`: wrappers over hostsession for the jobs, the snapshots, the SSH check, the terminal, the host step of the rolling upgrade (every backend) | `cluster/host_session.go` |
| the innodb_fast_shutdown / SHUTDOWN WAIT FOR ALL SLAVES preamble of a script upgrade: SQL of the server (T1), now `ServerMonitor.PrepareScriptUpgrade` | `cluster/srv.go` |
| the redaction of a guest's output (it holds the cluster's secrets: the backend asks, F10) | `cluster/orchestrator_onpremise.go` |
| the on-premise proxy services: they branch on the proxy kinds (sharding proxy, ProxySQL, HAProxy) and the open on-premise HAProxy pull request rewrites them; they move with the proxies' on-premise capability (16.1). The sharding proxy's database server is provisioned and started through `onPremiseServices()`, the adapter without the client's action scripts, as before | `cluster/prov_onpremise_prx.go`, `_haproxy.go`, `_proxysql.go` |
| the settings of the on-premise SSH (`SetOnPremiseSSH*`): settings of the cluster, not orchestration | `cluster/cluster_set_onpremise.go` |

Two small consolidations made the move possible without a copy (T2): `lastLines` (the archive
plugins and the bootstrap) is `misc.LastLines`, and the localhost backend's database stop, which
called the on-premise one, is the same two lines of its own (a SQL shutdown).

### 17.4 The lock

- The compiler: the backend package cannot reach the cluster's internals.
- `TestOrchestratorBackendImportedByItsAdapterOnly` (cluster/orchestrator_plugins_test.go): no
  non-test file of cluster, server or mcp imports a backend package except its adapter, and every
  moved backend is imported by its adapter (`orchestratorBackendAdapters`, one line per moved
  backend).
- `TestNoOrchestratorDispatchOutsideRegistry`: its counts go down (the adapter 12 to 5, the proxy
  file 9 to 8, localhost 11 to 10, prov_onpremise_db.go gone) and `cluster/host_session.go` is
  listed with its two calls of the common SSH session.
- The backend's own tests run without a cluster (plugins/orchestrators/onpremise/onpremise_test.go,
  a fake Host); the SSH tests of the cluster (`TestOnPremiseGetNodes*`, `TestOnPremiseSSHRun*`)
  run unchanged through the adapter and the wrappers.

### 17.5 OpenSVC next

OpenSVC is 11 656 lines using 268 exported and 123 unexported members of the cluster package
(measure of #2686). It moves file by file, each a step with its golden files unchanged:

1. the family grows the narrow interfaces OpenSVC needs, read from its code: the secret store
   writer (`orchestratorStore`, `initCredential`), the app (`AppTarget`), the cluster's settings it
   renders, its states;
2. the definition renderers (`prov_opensvc_db*.go`, the v3 sections) and their golden tests, the
   first to move: pure functions of a server and the settings;
3. the secrets and the store (`prov_opensvc_secret.go`, `prov_opensvc_store.go`), then resize,
   cgroup, certificates, volume push, the compute sensor;
4. the apps (`prov_opensvc_app*.go`);
5. its proxy provisioning last, after the proxies' capability interfaces cover it (16.1).

### 17.6 Proxmox leaves the public repository (the maintainer, 2026-12-23)

**Done 2026-12-24** (develop; the plugin on the signer's main, `source/orchestrator-proxmox`):
`cluster/orchestrator_proxmox.go`, its test and `utils/proxmox` deleted; the registry builds the
script contract for `proxmox`; the "refused for good" is the contract's exit 4
(`ErrOrchestratorRefused`), mapped by the plugin from a 4xx other than 408 and 429 on
`host-status`; the template check is the plugin's (`provision-host`); the plugin answers `check`
(`/version`); a delivered executable is not asked for a VM without a template. Two things differ
from the built-in code, both accepted: without the delivered plugin the host actions answer not
supported, and a host power action (start, stop, reboot) is bounded by the whole
`prov-orchestrator-script-timeout` (600 s by default, as `prov-db-host-reboot-timeout`; the power
actions of the contract now get the whole timeout, for every executable) rather than by the
rolling step's own deadline (`hostActionDeadline`, gone). The plan as written:

Everything Proxmox goes to the enterprise plugin (`source/orchestrators/proxmox` in the signer
repository), never to `plugins/orchestrators/`. It is the step after this one, its own pull
request. What it needs:

- **The seam is the script contract**, which exists: Proxmox's VM creation and destruction already
  run the delivered orchestrator-proxmox (`provision-host`, `unprovision-host`). The power and
  status actions that still call the Proxmox API from the cluster (`orchestrator_proxmox.go`:
  `StopHost`, `StartHost`, `RebootHost`, `HostStatus`, `Check`) map to the contract's existing host
  actions (`host-stop`, `host-start`, `host-reboot`, `host-status`), implemented by the plugin.
- **What leaves**: `cluster/orchestrator_proxmox.go` (and its test), `utils/proxmox`, and the
  Proxmox knowledge the common code still holds: the `*proxmox.APIError` check of the rolling host
  step (`cluster_roll_host.go waitHostBack`), which becomes an answer of the contract (a
  host-status that refuses for good: an exit code of its own); the node/vmid check of
  `prov-db-host-template` and `prov-proxy-host-template` (`parseHostTemplate`, called by
  cluster_set.go), which becomes the plugin's (the contract's `provision-host` refuses a template it
  cannot read); the Proxmox wording of prov_host_guest.go (the default "Proxmox: " prefix of
  `logHostVM`, the comments of `hostVMRef` and `hostVMTag`). `prov_host_guest.go` is otherwise
  generic: it already serves OpenStack and the client's script.
- **What stays public, for OpenStack and the client's own script**: `HostTarget`, the guest spec
  (`hostGuestSpecFor`), the guest readiness waits (SSH, DNS, cloud-init), the packages and the
  data-volume grow scripts, `provisionHostThroughContract` / `unprovisionHostThroughContract`,
  `recordHostVM` / `prov-db-host-vmids`, `HostOrchestrator` in the interface and the host step of the
  rolling upgrade.
- **An existing `orchestrator = proxmox` keeps working**: the type `proxmox`, its settings
  (`proxmox-api-url`, `proxmox-api-token`, `proxmox-api-insecure`, the host templates) and
  `prov-db-host-vmids` stay; the registry builds the script-contract backend for it, as it does for
  `openstack` (`newScriptOrchestrator(cluster, name, ConstOrchestratorProxmox)`), and the Proxmox
  settings reach the plugin in its environment (`ownKeysEnv`, already). Without the delivered
  plugin every action answers exit 3, so the cluster keeps the on-premise path, as an OpenStack
  cluster without its plugin does: the host power actions then answer "not supported" where the
  built-in code answered today. That difference is the maintainer's to accept.
- This pull request gives Proxmox no new dependency: it still embeds `*onPremiseOrchestrator`,
  whose methods and fields are unchanged.
