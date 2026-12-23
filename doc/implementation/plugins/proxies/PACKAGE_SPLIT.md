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

## The seam: the implementation imports the cluster, the cluster never imports it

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

## Next

`prx_postgres.go` is no proxy kind but the cluster's checks of the proxies of a PostgreSQL
cluster; it stays common code (its SQL to `dbhelper`, T1).

`DatabaseProxy` and the capability interfaces move to `plugins/proxies` with a narrow `Host` view
of the cluster, once their methods stop naming the cluster's types; the implementations then stop
importing the cluster package, and a commercial implementation can live in the signer repository
as `source/proxies/<name>` like any other family.
