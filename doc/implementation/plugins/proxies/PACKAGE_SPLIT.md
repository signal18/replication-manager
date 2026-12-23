# The proxies under plugins/proxies

The proxies are the oldest interface of replication-manager (`DatabaseProxy`, `cluster/prx.go`)
and its capability interfaces (`cluster/prx_capability.go`, ORCHESTRATOR_INTERFACE.md sections 16
and 16.1). Until now every implementation lived in the `cluster` package beside the common code,
so nothing but review stopped the common code from asserting `*ProxySQLProxy` or calling a
proxy's internals. This split puts each implementation in its own package, in the layout decided
for every family (ORCHESTRATOR_INTERFACE.md 15.4):

```
plugins/proxies/            the family: links the built-in implementations into the binary
plugins/proxies/maxscale/   MaxScale
plugins/proxies/sphinx/     SphinxSearch / Manticore
```

## The seam: the implementation imports the cluster, the cluster never imports it

A moved proxy imports `cluster` and registers its kind at init:

```go
func init() {
	rmcluster.RegisterProxyKind(rmcluster.ProxyKind{
		Type:     config.ConstProxyMaxscale,
		New:      func(placement int, c *rmcluster.Cluster, host string) rmcluster.DatabaseProxy { ... },
		AddFlags: new(MaxscaleProxy).AddFlags,
	})
}
```

`cluster/prx_registry.go` holds the registry: `newProxyList` builds a moved kind with
`newRegisteredProxy(type, placement, host)` at the place its constructor was called, and the
server registers its keys with `cluster.AddProxyKindFlags(type, flags, conf)` at the place its
`AddFlags` was called (same keys, same order). `plugins/proxies` imports the implementations;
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
existing helper and never a copy: the server states `StateMaster`, `StateSlave`, `StateFailed`;
`(*Cluster).ProxyHostSuffix` (`proxyHostSuffix` with `proxyGetsHost`); `DockerImageRepository`;
`DockerMinusRm`; and `(*Cluster).SetMasterForTesting` for the packages' tests. `clusterError` was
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
- `TestProxyCapabilitiesMatchTheKindsTheyReplace` gives MaxScale exactly the two new capabilities;
  `TestNoConcreteProxyTypeOutsideItsImplementation` lost the two MaxScale sites and also catches
  a qualified `*maxscale.MaxscaleProxy` in `server` or `mcp`.

## The plan for the other proxies

One pull request each, in this order, each with the same proof (golden sections, its template
recorded from develop, the assertion lock lowered):

1. **Consul, external, ProxyJanitor, MyProxy**: no assertion outside their files; a move like
   Sphinx's. MyProxy keeps `MonitorReleaser`. `prx_gobetween.go` holds two empty functions
   nobody calls: deleted, not moved.
2. **The sharding proxy** (`MariadbShardProxy`): `QueryRuleRouter.AddShardHostGroup` names
   `*MariadbShardProxy` (a capability taking the sharding proxy's view instead), its three
   self-assertions (a kind finding its siblings: a capability), `cluster_add.go`, the
   `server/api_cluster.go` handler, and the 11 assertions of `prov_onpremise_prx.go` shared with
   ProxySQL and HAProxy, which the on-premise backend move rewrites.
3. **ProxySQL**: after the on-premise backend moves to plugins/orchestrators/onpremise (it rewrites
   `prov_onpremise_prx.go` and `prov_onpremise_proxysql.go`) and after the on-premise HAProxy work
   (`prov_host_guest.go` `proxyGetsHost`, a capability then). Its `prov.go`, `prx_get.go`,
   `prx_set.go` and `app_get.go` sites, and the two regression tests that assert it (regtest can
   import the package).
4. **HAProxy**: after the on-premise HAProxy pull request is merged; same files as ProxySQL, plus
   `orchestrator_registry.go`.
5. **PostgreSQL**: `prx_postgres.go` is no proxy kind but the cluster's checks of the proxies of a
   PostgreSQL cluster; it stays common code (its SQL to `dbhelper`, T1).

When the last kind has moved, `DatabaseProxy` and the capability interfaces move to
`plugins/proxies` with the narrow `Host` view, and a commercial implementation can live in the
signer repository as `source/proxies/<name>` like any other family.
