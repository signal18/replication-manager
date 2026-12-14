# Marshaling the cluster for the API

The cluster list (`GET /api/clusters`, `Cluster.GetCompactJson`) and the cluster detail
(`GET /api/clusters/{name}` and the v3 `GetCluster`, `buildClusterAPIPayload`) both marshal
the live `*Cluster` with `encoding/json` while the monitor tick, the jobs and the API
handlers keep writing it. Both go through `Cluster.MarshalForWire` (`cluster/cluster_get.go`).

## The rule: no map the walk reads is ever written in place

`encoding/json` ranges over every map it meets. If another goroutine writes that map
during the range, the Go runtime stops the whole process with
`fatal error: concurrent map iteration and map write`. It is not a panic: no `recover`
(RecoveryMiddleware included) catches it, the monitor dies (F2). This happened in
production on 2026-12-14: `FalsePositiveChecks`, rewritten key by key by `CheckFailed` on
every tick, was ranged by `GET /api/clusters`; the monitor died and stayed down.

So every map reachable from the walk is one of:

- **published whole** (`published[T]`, `cluster/published.go`): the writer builds a new
  map and stores it; a stored map is never written again. A read-modify-write is done under
  a mutex of its own, on a copy (`maps.Clone`), then stored.
- **copy on write under its owner's lock** (`APIUsers` with `apiUsersMu`,
  `GatewayConflicts` with the cluster lock, `BackupMetadata.ArchiveRefs`): the field is
  replaced by a new map, never written in place.
- **marshaled under its owner's lock** (`DiskStatManager.MarshalJSON` takes `mu`).
- **not marshaled** (`json:"-"`) when it has its own locked accessor and endpoint
  (`ServerMonitor.PFSExplainCache`, served by `GetAllCachedExplainPFS` under
  `PFSExplainCacheMu`).

`MarshalForWire` never walks the live servers, proxies and apps: a view struct shadows
`servers`, `proxies` and `apps` with empty placeholders (a field of the view wins over the
embedded `Cluster` field of the same JSON name; a `json:"-"` shadow would not suppress it).
The configuration is the wire snapshot taken under the cluster lock
(`GetConfigSnapshotForWire`, `Apps` cleared) and the API users the map published by
`GetAPIUsers`. The child servers (`childServers`) are still walked: the GUI reads them.

## The maps reachable from the walk (audit of 2026-12-14)

| JSON path | Writer | Before | Now |
|---|---|---|---|
| `falsePositiveChecks` | `CheckFailed`, every tick | in place, no lock: **the crash** | `published`, one map per tick |
| `sstAvailablePorts` | SST jobs (`SSTGetSenderPort`/`SSTSenderFreePort`), cpimport arm | in place, no lock (jobs also raced each other) | `published`, copy on write under `sstPortsMu` |
| `diskStat.stats` | `DiskStatManager.UpdateStat` | written under `mu`, marshaled without it | marshaled under `mu` |
| `servers[]`/`childServers[]`.`PFSExplainCache` | PFS explain capture | written under `PFSExplainCacheMu`, marshaled without it | `json:"-"`; the list no longer walks the servers |
| `config.pluginConfig` | `plugin-config-*` setting handler | in place, no lock | copy on write |
| `apiUsers` (+ `grants`, `roles`) | ACL load, user add/update | copy on write (`apiUsersMu`) | unchanged |
| `gatewayConflicts` | gateway conflict detection | copy on write (cluster lock) | unchanged |
| `toolsVersions`, `unitRatios` | version check, DBU | a new map assigned | unchanged |
| `monitorType`, `topologyType`, `fsType`, `diskType`, `vmType` | cluster init | set once | unchanged |
| `configurator.modules` | configurator load | a new map assigned | unchanged |
| `monitoredApps[].dbVersion`, `apps[].monitor.values` | app monitors | built on a fresh row/status, then published | unchanged; the list no longer walks the apps |
| `servers[].lastBackupMeta.*.archiveRefs` | backup archive | copy on write (`setArchiveRefs`) | unchanged |

A new map field on `Cluster` (or on anything the walk reaches) follows the same rule; a
test that marshals while writing it under `go test -race` belongs with it
(`cluster/cluster_json_race_test.go`).
