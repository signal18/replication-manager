# The proxies under plugins/proxies

The proxies are the oldest interface of replication-manager (`DatabaseProxy`, `cluster/prx.go`)
and its capability interfaces (`cluster/prx_capability.go`, ORCHESTRATOR_INTERFACE.md sections 16
and 16.1). Until now every implementation lived in the `cluster` package beside the common code,
so nothing but review stopped the common code from asserting `*ProxySQLProxy` or calling a
proxy's internals. This split puts each implementation in its own package, in the layout decided
for every family (ORCHESTRATOR_INTERFACE.md 15.4):

```
plugins/proxies/              the family: links the built-in implementations into the binary
plugins/proxies/proxysql/     ProxySQL
plugins/proxies/haproxy/      HAProxy
plugins/proxies/maxscale/     MaxScale
plugins/proxies/sphinx/       SphinxSearch / Manticore
plugins/proxies/myproxy/      the embedded proxy
plugins/proxies/consul/       the Consul registry
plugins/proxies/external/     the external proxy (a VIP driven by scripts)
plugins/proxies/janitor/      ProxyJanitor
plugins/proxies/shardproxy/   the sharding proxy (MariaDB Spider)
```

No concrete proxy type is left in the cluster package. There is no MySQL Router kind: its keys
are registered by no build (#2444). `prx_gobetween.go` held two empty functions nobody called: it
is deleted.

## The seam before the view (history): the implementation imported the cluster

Superseded by "The cluster view" below: no implementation imports the cluster package any more;
this section records how the split was first made.


A moved proxy imports `cluster` and registers its kind at init:

```go
func init() {
	rmcluster.RegisterProxyKind(rmcluster.ProxyKind{
		Type:     config.ConstProxyMaxscale,
		New:      func(placement int, c *rmcluster.Cluster, host string) rmcluster.DatabaseProxy { ... },
		Empty:    func() rmcluster.DatabaseProxy { return new(MaxscaleProxy) },
	})
}
```

`cluster/prx_registry.go` holds the registry: `newProxyList` builds a moved kind with
`newRegisteredProxy(type, placement, host)` at the place its constructor was called, and the
server registers its keys with `cluster.AddProxyKindFlags(type, flags, conf)` (the `AddFlags` of
the kind's `Empty`, a `new(<Kind>)`) at the place its `AddFlags` was called (same keys, same
order). `plugins/proxies` imports the implementations;
`server` imports `plugins/proxies`. The `cluster` package cannot import an implementation (the
import cycle is a compile error), so the compiler, not a review, refuses the common code any use
of a moved concrete type: it reaches the proxy through `DatabaseProxy` and the capabilities only.

Why this direction, and not the orchestrators' one (a backend that never imports `cluster`,
wired by an adapter in `cluster`): `DatabaseProxy` names the cluster's own types
(`SetCluster(*Cluster)`, `GetCluster() *Cluster`, `SetMaintenance(*ServerMonitor)`) and every
proxy embeds the shared base `cluster.Proxy` (its cookies, placement, configuration tarball). A
proxy that does not import `cluster` therefore needs an adapter type in `cluster` implementing
`DatabaseProxy` for it, and that adapter is a concrete proxy type the common code can still
assert. Registering from the implementation removes every concrete type from `cluster` now; the
interface moves to `plugins/proxies` when its methods stop naming the cluster's types (a narrow
`Host` view of the cluster, named as the orchestrators' `plugins/orchestrators.Host` with the
same `Log(level, format, args...)`), and the implementations then stop importing `cluster`.

What a moved proxy reached unexported before is exported once, next to the registry, as the
existing helper and never a copy (cluster/prx_registry.go): the server states (`StateMaster`,
`StateSlave`...), `ProxyHostSuffix`, `ProxyRunsOnMonitor`, `ServiceOrchestratorTraits`,
`OnPremiseConnectProxyToProvision`, `NewServerMonitor`, `GetElectedMaster`, `GetOldMaster`,
`IsPostgresCluster`, `ProxySQLClearUsers`, `IngestNetFromBackends`, `CredentialUserLabel`,
`ShellExport`, `DockerImageRepository`, `DockerMinusRm`, and, for the packages' tests,
`SetMasterForTesting`, `SetVirtualMasterForTesting`, `SetSlavesForTesting`. `clusterError` was
already `config.ClusterError`.

MaxScale-specific calls of the common code became capabilities (prx_capability.go):

| Capability | What it adds | Was |
|---|---|---|
| `ReadOnMasterPusher` | applies proxy-servers-read-on-master live (`master_accept_reads`) | `p.(*MaxscaleProxy)` in `PushMaxscaleReadOnMaster` |
| `FailoverFalsePositiveChecker` | tells whether the proxy still sees the master running before a failover | `p.(*MaxscaleProxy)` and its client in `isMaxscaleSupectRunning` (cluster_chk.go) |

`isMaxscaleSupectRunning` keeps its gates (`maxscale`, `failover-falsepositive-maxscale`) and the
choice of the first proxy that has the capability; the check itself moved unchanged into the
proxy, which reads the cluster's master through a function at each use, as before (it may change
during the check's wait). `MaxscaleUsesPinloki` stays a cluster method (`cluster/prx_maxscale_mode.go`): the
Kubernetes provisioning and the server's binlog detection read `maxscale-mode` too.

## Proof that nothing changed

- `TestOpenSVCProxyKindSectionsGolden` (80 cases, `cluster/testdata`) is unchanged; it became an
  external test (`package cluster_test`, with `cluster/export_test.go`) to build the moved kinds.
- `TestServiceTemplateGolden` in each moved package: the collector-API service template over
  container types, file system types and modes, recorded from develop before the move.
- `TestProxyKindsGolden` (cluster/testdata/proxy_kinds.golden.json, 324 cases): every kind's
  constructor result, configuration environment (GetEnv, the input of its rendered
  configuration) and collector-API template, over three orchestrators, prov-net-cni on and off and
  a parent cluster, recorded from develop before the move and read through the interfaces only.
- `TestProxyCapabilitiesMatchTheKindsTheyReplace` gives each kind exactly its capabilities (MaxScale
  the two new ones, ProxySQL and HAProxy `HostInstalledProxy`);
  `TestNoConcreteProxyTypeOutsideItsImplementation` lost the moved sites and also catches a
  qualified `*maxscale.MaxscaleProxy` in `server` or `mcp`.
- The moved tests run in their packages; the internal tests of the cluster package that need a
  moved kind build it through the registry (`newTestKindProxy`, prx_kind_testing_test.go).

## On-premise installation: the proxy's own code

`HostInstalledProxy` (prx_capability.go) is a proxy the on-premise path installs over SSH as a
packaged service: ProxySQL and HAProxy. The four operations the on-premise path asked
`*ProxySQLProxy` and `*HaproxyProxy` for (`OnPremiseProvision<Kind>Service`, unprovision, start,
stop, in prov_onpremise_proxysql.go and prov_onpremise_haproxy.go) moved unchanged into the
proxies (`plugins/proxies/{proxysql,haproxy}/onpremise.go`, `OnPremiseProvisionService`...), and
prov_onpremise_prx.go asks the capability once. The two implementations stay separate: their log
lines and cookies differ, and unifying them would change behaviour. Whether the proxy gets a VM of
its own is the other capability, `OwnHostProxy` (#2659).

## The sharding proxy

Its sharding operations were cluster methods taking `*MariadbShardProxy`; they are functions of
its package, with the cluster as first argument, bodies unchanged. What the common code and the
API asked of it is a capability:

- `TableSharder` gained `SetUniversalTable`, `ReshardTable` and `MoveTable`: the three API
  handlers (server/api_cluster.go) asserted `*cluster.MariadbShardProxy`.
- `DatabaseServerProxy` (`DatabaseServer`, `BootstrapSharding`): the on-premise path provisions,
  starts and stops the proxy's own database server (prov_onpremise_prx.go).
- `QueryRuleRouter.AddShardHostGroup` and `cluster.AddShardingHostGroup` take a `DatabaseProxy`:
  ProxySQL and ProxyJanitor read only its host and port.

The cluster keeps its view of its shards (`ShardProxyGetShardClusters`, `ShardProxyGetHeadCluster`)
and `RunQueryWithLog`, which the schema checks also use (cluster/cluster_shard.go).
`refreshMdbsproxy` and `MdbsproxyCopyTable` had no caller: dropped.

## The cluster view: the proxies stop importing the cluster (design, 2026-12-23)

Approved by the maintainer: the base `Proxy`, `DatabaseProxy`, its capabilities and the registry
move to `plugins/proxies`; an implementation reaches its cluster only through a narrow view, an
interface the cluster implements; it never imports `cluster`. Proof at every push:
`go list -deps ./plugins/proxies/... | grep -x github.com/signal18/replication-manager/cluster`
lists only the packages not yet converted, and nothing at the end.

### Layout

```
plugins/proxies/            the interface: DatabaseProxy, the capabilities, the base Proxy,
                            Backend, the registry (RegisterKind), the view (Cluster) and its
                            plain data (Server)
plugins/proxies/builtin/    links the built-in implementations (the blank imports of today's
                            proxies.go): the server imports it. It cannot stay in plugins/proxies,
                            which every implementation imports (an import cycle).
plugins/proxies/<name>/     one implementation, importing plugins/proxies, never cluster
```

The cluster keeps aliases of the moved names (`type DatabaseProxy = proxies.DatabaseProxy`,
`Proxy`, `Backend`, the capabilities, `ProxyKind`), as `plugins/orchestrators` did: the common
code, the server, the MCP tools and the cluster's tests read them unchanged. The registry moves
with the interface (`proxies.RegisterKind`, `proxies.NewKind`); `cluster.newRegisteredProxy` and
`cluster.AddProxyKindFlags` call it, with the same log line and panic.

### The view: `proxies.Cluster`, implemented by `*cluster.Cluster`

The base keeps its field `ClusterGroup`, now of the interface type `proxies.Cluster`. The
`*cluster.Cluster` implements it, so the code and the tests that set `ClusterGroup: cl` or call
`SetCluster(cl)` keep doing so; what changes is what a proxy can reach through it: the methods
below, never a field. The interface is split by concern (each its own small interface, embedded
in `Cluster`):

```go
// ClusterConfig: the configuration a proxy reads.
GetName() string                              // the cluster's name (Name)
GetConf() *config.Config                      // the live configuration, read at each use
GetConfigurator() *configurator.Configurator  // the tags, the proxy modules, the config tarball
GetCrcTable() *crc64.Table                    // the proxy's id (SetID)
GetRepMgrVersion() string                     // the generated files' header
GetOrchestratorTraits() orchestrators.OrchestratorTraits   // Orchestrator().Traits()
ServiceOrchestratorTraits() orchestrators.OrchestratorTraits

// ClusterLog: the log and the states.
LogModulePrintf(forcingLog bool, module int, level string, format string, args ...interface{}) int
SetState(key string, s state.State)           // filtered by monitoring-ignore-errors
GetStateMachine() *state.StateMachine         // AddState (unfiltered), CopyOldStateFromUnknowServer
AddMetrics(metrics []graphite.Metric)         // FetchStats

// ClusterStatus: what a proxy reads of the cluster's state.
IsActive() bool
IsInFailover() bool
IsDiscovered() bool
GetIsSplitBrain() bool                        // the IsSplitBrain field
HasNoValidSlave() bool
ShouldServeReadsFromMaster() bool
MaxscaleUsesPinloki() bool
IsPostgresCluster() bool
HaveDBTLS() bool                              // HaveDBTLSCert || HaveAutoTLS

// ClusterCredentials: the cluster's credentials a proxy uses (never logged, F10).
GetDbUser() string
GetDbPass() string
GetRplUser() string
GetProxysqlUser() string
GetAPIUserPassword(user string) (string, bool)   // GetAPIUsers()[user].Password
GetBootstrapDRURLs() string                      // bootstrapDRURLs, the proxy's SSH environment
ProxySQLClearUsers() ([]*dbhelper.Grant, bool)

// ClusterServers: the database servers as plain data (Server), built at each call from the
// servers the cluster monitors, never cached; nil when there is none.
GetProxyServers() []Server                    // Servers, in order, nil entries skipped
GetProxyMaster() *Server                      // GetMaster (the virtual master included)
GetProxyElectedMaster() *Server               // the elected master only
GetProxyOldMaster() *Server                   // the master the last failover replaced
GetProxyServerFromURL(url string) *Server     // GetServerFromURL
GetProxyStagingServer() *Server               // StagingServer
GetProxies() []DatabaseProxy                  // the cluster's proxies (ProxyJanitor, the sharding)

// ClusterOperations: what a proxy asks the cluster to do, each named.
SetStandaloneAsStaging() *Server              // HAProxy, ProxySQL staging
SetServerProxyStatus(url string, name string, status string)  // MaxScale, ProxySQL: what the
                                              // proxy reports of a server (MxsServerName/Status)
SetServerProxySQLHostgroup(url string, hostgroup string)      // ProxySQL
ServerHasReplicationIssue(url string) bool    // Consul: HasReplicationIssue, which sets the
                                              // server's state: never in the snapshot
OpenProxyConnection(host string, port int) (*sqlx.DB, error)  // GetClusterConnection's body
RefreshProxyWorkingAgent(prx DatabaseProxy) error             // GetWorkingOrchestratorNode
IngestProxyNetCounters(name string, at time.Time, rx, tx uint64) // ingestNetFromBackends

// ClusterProvisioning: the provisioning helpers a proxy's own provisioning code calls.
ProxyHostSuffix(head string, prx DatabaseProxy) string
ProxyRunsOnMonitor(prx DatabaseProxy) bool
OnPremiseConnectProxy(prx DatabaseProxy) (*sshclient.Client, error)
OnPremiseConnectProxyToProvision(prx DatabaseProxy) (*sshclient.Client, error)
OnPremiseProvisionBootsrapProxy(prx DatabaseProxy, client *sshclient.Client) error
GetProxiesEnv(collector opensvc.Collector, servers string, agent opensvc.Host, prx DatabaseProxy) string
GetPodNetTemplate(collector opensvc.Collector, pod string, i int) string
GetPodDiskTemplate(collector opensvc.Collector, pod string, agent string) string
GetDockerDiskTemplate(collector opensvc.Collector) string
GetPodPackageTemplate(collector opensvc.Collector, pod string) string
```

Most are existing methods of the cluster, unchanged; the new ones are one-line getters over a
field (`GetRepMgrVersion`, `GetIsSplitBrain`, `HaveDBTLS`, `GetConfigurator`,
`GetOrchestratorTraits`) or the existing helper under its exported name. The view grows only by
a named operation when a proxy is converted and needs one, in this section first.

**Why `GetConf() *config.Config` and not a struct of settings.** The proxies read 145 distinct
keys (their own and the shared `prov-proxy-*`, `proxy-servers-*` ones), and `AddFlags` already
binds each kind's keys to `*config.Config`. A per-kind struct would copy those fields (T2) and,
built once, lose the hot reload; built at each call, it is the same pointer read with more code.
`config` is no cluster type: the proxy still never sees the cluster. The orchestrators' settings
struct (SERVICE_DESCRIPTION.md section 3) fits a backend that reads a dozen keys; the proxies'
configuration is their product.

### The plain data of a backend: `proxies.Server`

```go
type Server struct {
	Id, URL, Host, Port, IP string
	State, PrevState string       // the server states (config.ConstState*)
	IsMaster      bool            // ServerMonitor.IsMaster(): the cluster's master
	IsLeader      bool            // IsLeader(): Master, or the Galera virtual master
	IsSlave       bool
	IsRelay       bool
	IsSlaveOrSync bool
	IsStandAlone  bool
	IsIgnored     bool
	IsMaintenance bool
	HasBrokenReplicationForRead bool
	DBVersion     *version.Version // ProxyJanitor's user copy (dbhelper)
}
```

Built by the cluster from a `*ServerMonitor` (`proxyServer`, one function), only from what the
proxies read and only from predicates without side effects: `HasReplicationIssue` runs
`CheckReplication`, which sets the server's state, so it is an operation of the view, never a
field. A server is compared by its `URL`, as `GetServerFromURL` finds it (the proxies compared
pointers, `s != cluster.GetMaster()`: the URL is unique in a cluster).
`RuntimeAPIAddr(resolverBacked)`, read by HAProxy only, moves from `ServerMonitor` to `Server`.

The server state names the proxies compare (`StateMaster`, `StateSlave`...) move from cluster's
unexported constants to `config` (`config.ConstStateMaster`...), which both read: one
definition. `cluster.StateMaster` and the others stay as aliases for the tests.

`SetMaintenance(server)` and `SetMaintenanceHaproxy(server)` of `DatabaseProxy` take a `Server`;
the cluster builds it from the server it puts in maintenance. The capabilities that named the
cluster's types take the view's: `TableSharder.AddShardTable(schema, table, duplicates []Server)`,
`ReshardTable(..., clusters map[string]Cluster)`, `MoveTable(..., dest Cluster)`,
`DatabaseServerProxy.DatabaseServer()` and `FailoverFalsePositiveChecker(master func() *Server)`.

### The proxy's own database server (the sharding proxy, the external proxy)

The base field `ShardProxy *ServerMonitor` (JSON `shardProxy`) is the monitor of a database
server the proxy owns: the sharding proxy's Spider server, the external proxy's VIP probe. It
becomes `ShardProxy proxies.ServerHandle`, an interface the cluster's `*ServerMonitor`
implements with the calls they make (`Ping`, `Refresh`, `Close`, `Shutdown`, `GetSchemas`,
`GetDatabaseConfig`, `CertificatesReload`, `SetCredential`, `IsRunning`, its connection and its
users), created by the view's `NewProxyDatabaseServer(url, user, pass, domain)`
(`NewServerMonitor`). Its JSON is the server's, as today: the API's double marshal of a proxy
(api_proxy.go, api_cluster.go, repmanv3.go) decodes it back into a `*ServerMonitor` through the
decoder the cluster registers (`proxies.SetServerHandleDecoder`), so the API answer is unchanged.
The sharding operations that read other clusters (`ShardProxyGetShardClusters`, the head
cluster) get them as views (`proxies.Cluster`), and `RunQueryWithLog`, `GetTableDLLNoFK`,
`GetCrcTable`, `GetSlaves`, `GetDomain` are the view's sharding interface (`ShardingCluster`),
asked by a type assertion as a capability, so only the sharding proxy sees them.

### What each proxy uses today, mapped onto the view

Surveyed with go/types over develop e3f1cc1da (every selector resolving into the cluster package).

| Proxy | Cluster today | On the view |
|---|---|---|
| base (cluster/prx*.go) | Conf, Name, Servers (Host, Port, IP, Id, IsMaster), Configurator, HaveAutoTLS/HaveDBTLSCert under the cluster lock, isPostgresMaster, postgresProxyConnection, GetDbUser/Pass, GetClusterName, RepMgrVersion, crcTable, Orchestrator().Traits(), serviceOrchestrator().RefreshProxyWorkingAgent, GetAPIUsers, bootstrapDRURLs, shellExport, AddMetrics, IngestNetStatusCounters, the states Failed/Suspect/ErrorAuth | ClusterConfig, ClusterLog, GetProxyServers, HaveDBTLS, OpenProxyConnection, RefreshProxyWorkingAgent, GetAPIUserPassword, GetBootstrapDRURLs, IngestProxyNetCounters; shellExport moves to utils/misc |
| HAProxy | Conf (185), LogModulePrintf (86), SetState (12), Servers, GetMaster, GetServerFromURL, StagingServer, SetStandaloneAsStaging, IsActive, IsSplitBrain, HasNoValidSlave, ShouldServeReadsFromMaster, Configurator, ProxyRunsOnMonitor, ServiceOrchestratorTraits, ProxyHostSuffix, the OpenSVC templates, the on-premise SSH helpers; servers: Host, Port, Id, URL, State, IsMaintenance, IsSlave, IsMaster, IsLeader, IsIgnored, IsStandAlone, HasBrokenReplicationForRead, RuntimeAPIAddr | ClusterConfig, ClusterLog, ClusterStatus, ClusterServers, SetStandaloneAsStaging, ClusterProvisioning; Server |
| ProxySQL | Conf (132), LogModulePrintf (78), SetState (34), Servers, GetMaster, GetOldMaster, StagingServer, SetStandaloneAsStaging, IsActive, IsInFailover, IsDiscovered, HasNoValidSlave, IsPostgresCluster, ProxySQLClearUsers, GetDbUser, GetRplUser, GetProxysqlUser, Configurator, HaveAutoTLS/HaveDBTLSCert, StateMachine.CopyOldStateFromUnknowServer, the templates, the on-premise helpers; servers: Host, Port, URL, State, PrevState, IsMaintenance, IsRelay, IsMaster, IsLeader, IsSlaveOrSync, IsIgnored, Users, ClusterGroup.Conf; writes MxsServerName, MxsServerStatus, ProxysqlHostgroup | the same groups, SetServerProxyStatus, SetServerProxySQLHostgroup, GetServerUsers(url) for the grants it copies |
| MaxScale | Conf (46), LogModulePrintf, SetState, StateMachine (AddState, CopyOldState), Servers, GetMaster, MaxscaleUsesPinloki, ShouldServeReadsFromMaster, the templates, ProxyHostSuffix; servers: Host, Port, URL, State, IsMaintenance, ClusterGroup.Conf, writes MxsServerName/Status | ClusterConfig, ClusterLog, ClusterStatus, ClusterServers, SetServerProxyStatus, ClusterProvisioning |
| Sphinx | Conf, Name, Configurator.TarGz, SetState, GetMaster (Host, Port), GetDbUser/Pass, the templates | ClusterConfig, ClusterLog, GetProxyMaster, ClusterCredentials, ClusterProvisioning |
| ProxyJanitor | Conf, LogModulePrintf, SetState, StateMachine, Name, Proxies, GetDbUser, GetMaster, GetElectedMaster (Conn, Users, URL, DBVersion), GetUniqueId, IsDiscovered, LogSQL, Configurator, HaveAutoTLS/HaveDBTLSCert | ClusterConfig, ClusterLog, GetProxies, ClusterServers, HaveDBTLS, GetUniqueId, a named operation for the user copy on the leader (DuplicateUserPassword + LogSQL) |
| Consul | Conf, Name, GetName, LogModulePrintf, Servers (Host, Port, Id, URL, State, IsSlave, IsMaster), GetMaster, IsActive, HasReplicationIssue | ClusterConfig, ClusterLog, ClusterServers, IsActive, ServerHasReplicationIssue |
| MyProxy | Conf, Name, LogModulePrintf, GetElectedMaster().DSN | ClusterConfig, ClusterLog, GetElectedMasterDSN() |
| external | Conf, Name, LogModulePrintf, StateMachine.AddState, GetMaster, GetDbUser/Pass, NewServerMonitor (Ping, Refresh, Host, Port, State) | ClusterConfig, ClusterLog, GetProxyMaster, ClusterCredentials, NewProxyDatabaseServer (ServerHandle) |
| sharding | Conf (55), RunQueryWithLog (50), GetElectedMaster (20, Conn), NewServerMonitor, ShardProxyGetShardClusters, GetTableDLLNoFK, GetCrcTable, GetSlaves, GetDomain, GetDomainHeadCluster, AddShardingQueryRules, AddShardingHostGroup, Proxies, LocalhostProvision/UnprovisionDatabase, ShardProxyEnginesBundle, the templates; its ServerMonitor: Conn, User, Pass, Users, Ping, Refresh, Shutdown, GetSchemas... | ClusterConfig, ClusterLog, ShardingCluster (the sharding capability of the view), ServerHandle |

### Step 2, done: the base, the interface and the registry in plugins/proxies

- `plugins/proxies`: `proxy.go` (Proxy, DatabaseProxy, Backend, FetchStats, GraphsOf,
  IngestNetFromBackends, GetOrchestrator, SetWorkingAgent, Base), `proxy_get.go`, `proxy_set.go`,
  `proxy_has.go`, `proxy_del.go`, `proxy_chk.go` (moved from cluster/prx_*.go, bodies unchanged but
  for the view's getters), `capability.go`, `registry.go` (RegisterKind, LookupKind,
  AddKindFlags), `cluster.go` (the view, Server, OwnServer). `plugins/proxies/builtin` links the
  kinds; the server imports it and calls `proxies.AddKindFlags` at the same places.
- The cluster: aliases (prx.go, prx_capability.go), the view's new methods (prx_view.go:
  GetConfigurator, GetRepMgrVersion, GetOrchestratorTraits, HaveDBTLS, GetAPIUserPassword,
  GetBootstrapDRURLs, GetProxyServers, RefreshProxyWorkingAgent; OpenProxyConnection in
  prx_get.go, the former body of GetClusterConnection; IngestProxyNetCounters in cluster_net.go),
  and `ClusterOf(view) *Cluster` for the common code and the server (server_tty.go,
  prov_k8s_prx.go). `ProxyServerOf(*ServerMonitor) Server` serves the kinds not yet converted.
- `ProxyContainer`, `ProxyBind`, `ProxyTask` are `plugins/orchestrators`' (the cluster's copy was
  the same type): aliases in cluster/prx_container.go.
- `MonitorGraph`, `MonitorGraphs` and the graph units moved to `graphite` (graphs.go), with
  `graphite.Token` (cluster.GraphiteToken calls it); aliases in cluster/monitor_graphs.go.
- `shellExport` is `misc.ShellExport` (utils/misc/shell.go); the server states are
  `config.ConstState*` (config/server_state.go), the cluster's unexported names read them.
- `DatabaseProxy`: `SetCluster`/`GetCluster` take the view, `SetMaintenance` a `Server`;
  `SetMaintenanceHaproxy` (no implementation, no caller) and `OpenSVCGetProxyDefaultSection`
  (called by two tests only) left the interface: the latter is the cluster's
  `OpenSVCGetProxyDefaultSection(prx)`.
- The kinds still import `cluster`, through `rmcluster.ClusterOf(proxy.ClusterGroup)`; each
  conversion removes it.

### Step 3, done: HAProxy and ProxySQL no longer import the cluster

Both packages reach the cluster through the view only. The view gained what they use: the
cluster status (`IsActive`, `IsInFailover`, `IsDiscovered`, `GetIsSplitBrain`, `HasNoValidSlave`,
`ShouldServeReadsFromMaster`, `IsPostgresCluster`), the credentials (`GetRplUser`,
`GetProxysqlUser`, `ProxySQLClearUsers`), the servers (`GetProxyMaster`, `GetProxyOldMaster`,
`GetProxyServerFromURL`, `GetProxyStagingServer`, `GetServerUsers`), the operations
(`SetProxyStandaloneAsStaging`, `SetServerProxyStatus`, `SetServerProxySQLHostgroup`: ProxySQL
wrote `MxsServerName`, `MxsServerStatus` and `ProxysqlHostgroup` on the server itself) and the
provisioning helpers (`ClusterProvisioning`). Where they compared server pointers
(`s == stagingsrv`, `s != s.ClusterGroup.GetMaster()`) they compare URLs (`isServer`).
`RuntimeAPIAddr` moved from `ServerMonitor` to `proxies.Server` (HAProxy was its only caller);
`CredentialUserLabel` and `DockerImageRepository` to `utils/misc`. A server built without its
cluster (a test fixture) gets its cluster predicates false instead of a panic.

### Step 4a, done: MaxScale, Sphinx, Consul and MyProxy

MaxScale's writes on a server (its name and status in MaxScale) are `SetServerProxyStatus`; its
`AddState` and `CopyOldStateFromUnknowServer` go through `GetStateMachine()`.
`FailoverFalsePositiveChecker` moved to plugins/proxies and takes `func() *Server`: the
failover's false-positive check (cluster_chk.go `isMaxscaleSupectRunning`) passes the cluster's
master as plain data, still read at each use; only the type of that closure changed there.
Consul asks `ServerHasReplicationIssue(url)` (the check sets the server's state, so it is no
plain data); MyProxy `GetElectedMasterDSN()`. A server is compared with `Server.Is(ref)`.

### Step 4b, done: ProxyJanitor and the external proxy

ProxyJanitor reads the other proxies through `GetProxies()` (now `[]DatabaseProxy`), the
master's users through `GetServerUsers(url)`, and creates its domain users on the master with
the named operation `DuplicateServerUserPassword(url, user, host, newUser)`; `LogSQL` and
`GetUniqueId` are on the view. The external proxy's probe of its VIP is a `ServerHandle` built by
`NewProxyDatabaseServer` (the cluster's `newServerMonitor`, a nil handle when it cannot be built);
the handle gives `Ping`, `Refresh`, `GetVersion`, `GetVariableValue` and `GetStatusValue`.

### Step 4c, done: the sharding proxy; no proxy imports the cluster any more

The sharding proxy's operations work on several clusters and on their servers' connections:
they take `proxies.ShardingCluster`, the view plus the sharding's own calls (the masters and
replicas as `ServerHandle`s, `RunServerQueryWithLog`, `GetServerTableDLLNoFK`, the clusters of the
sharding, the Spider engines bundle, the localhost provisioning of its own server). The cluster
implements it; the proxy gets it by a type assertion on its view (`shardingCluster()`), so no
other proxy sees it. `TableSharder` (`AddShardTable(duplicates []ServerHandle)`,
`ReshardTable(map[string]ShardingCluster)`, `MoveTable(ShardingCluster)`) and
`DatabaseServerProxy` (`DatabaseServer() ServerHandle`) moved to plugins/proxies; the cluster's
callers pass handles (`serverHandles`), the API's reshard `cluster.ShardingClusters(...)`, and the
on-premise path takes the monitor back from the handle (`serverOfHandle`). The proxy's own server
is the base's `ShardProxy.Server` handle; its accessors (`GetConn`, `GetUser`, `GetPass`,
`GetUsersMap`, `SetSlapOSDatadir`, `GetShardingCluster`) are methods of `ServerMonitor`.

Proof: `go list -deps ./plugins/proxies/... | grep -x github.com/signal18/replication-manager/cluster`
prints nothing. The exports that only the unconverted kinds used are gone from
cluster/prx_registry.go (NewServerMonitor, GetElectedMaster, GetOldMaster, the Localhost*Database
wrappers, ShellExport, CredentialUserLabel, DockerImageRepository, DockerMinusRm); the state
aliases, the *ForTesting setters and `ProxyServerOf` stay for the tests, which may build a real
cluster.

### Order, and what stays the same

1. This section. 2. The base, the interface, the capabilities and the registry move, with the
view; every implementation still compiles (it still imports `cluster`, now for the view's
concrete type only where not yet converted). 3. HAProxy and ProxySQL stop importing `cluster`;
dev3. 4. MaxScale, Sphinx, ProxyJanitor, Consul, MyProxy, external, the sharding proxy. dev3.

Byte-identical at every commit: the 80-case OpenSVC proxy golden, the 324-case proxy-kinds
golden, the orchestrator render and action goldens, the MaxScale and Sphinx collector templates.
Not touched: the configuration keys, the API (its JSON included), the states, the HA paths
(failover, switchover, rejoin, election). The tests of the implementations may keep importing
`cluster` to build a real cluster (`go list -deps` without `-test` does not see them).

## Next

`prx_postgres.go` is no proxy kind but the cluster's checks of the proxies of a PostgreSQL
cluster; it stays common code (its SQL to `dbhelper`, T1).

A commercial implementation can now live in the signer repository as `source/proxies/<name>`
like any other family: it imports `plugins/proxies` only. Left for later, noted and not on the
path: the *ForTesting setters are ordinary exported methods (a review suggested a test-only
helper package); the API's reshard handler writes into a nil map when a cluster list is given
(old behaviour, kept).
