# The service description: one description per service, the backends translate it

Status: design, for the maintainer's review before the move (#2696, pull request #2698).
Rule (the maintainer, 2026-12-23): **a service is a service.** The common code builds one
description of each service (database server, proxy, app), once; a backend translates it into
its own objects and actions. A backend never reaches into the cluster, a server, a proxy or an
app.

## 1. Why

Today each backend renders its services from the cluster's internals, and the same concept is
computed more than once (surveyed on develop f1ba6faf0):

| Concept | Computed in |
|---|---|
| database image, and the image a restart keeps | OpenSVC: `ServerMonitor.deployImage` with `DeployImageOverride`, set by its RefreshDatabaseServiceDefinition; Kubernetes: `Cluster.deployImage` and its own keep-image patch (`k8sUpdateDatabaseServiceConfigWithClientImage`): one rule, two mechanisms |
| proxy image, ports, command, binds | `ProxyContainer` (OpenSVC) and again per type in `k8sProxysqlContainerSpec`, `k8sHaproxyContainerSpec`, `k8sMaxscaleContainerSpec`, `k8sProxyImage` |
| disk size | `provDiskSizeForOpenSVC`, `provProxyDiskSizeForOpenSVC`, `k8sDiskQuantityOrDefault`, `k8sProxyPVC` |
| database mounts | a literal string (prov_opensvc_db.go) and `k8sDBMounts` |
| container caps | `GetDBContainerMemoryCapMB`/`CPUCapCores` read three times: the OpenSVC definition, Kubernetes resources, the OpenSVC resize |
| configuration archive URL (main + DR) | the OpenSVC init container, the Kubernetes database init, `k8sProxyFetchConfigCmds` |
| ini writer | three copies (database, proxy, app) |

That is what makes the backends impossible to move as they are: OpenSVC uses about 390 members
of the cluster package and Kubernetes about 240.

## 2. The description

Plain data in `plugins/orchestrators` (no `*Cluster`, `*ServerMonitor`, proxy or app in it),
built by the common code at each render, never cached:

```go
type ServiceDescription struct {
    Kind       ServiceKind      // database, proxy, app
    Name       string           // the service name (namespace/kind/name for OpenSVC)
    Namespace  string           // the cluster's
    Layout     ServiceLayout    // paths, bind address, domain (exists)
    Containers []Container      // ordered: the pause, the inits, the main one, the sidecars
    Volumes    []Volume
    Secrets    []Secret         // objects and keys; values only where the backend writes them
    Env        map[string]string
    Resources  Resources
    Placement  Placement
    Config     ConfigArchive
    Tasks      []Task           // scheduled scripts (the Sphinx reindex)
    Ports      []Port
}

type Container struct {
    Role         ContainerRole  // pause, init, main, jobs, sensor, bundle, v6fwd...
    Image        string         // resolved (catalogue version, per-server override), never an env key name
    PullPolicy   PullPolicy
    Entrypoint   []string
    Command      []string
    Env          map[string]string
    SecretEnv    []SecretRef    // MYSQL_ROOT_PASSWORD from <secret>/<key>
    Mounts       []Mount        // volume + subpath + target + read-only
    StartTimeout time.Duration  // 0: the backend's default
    StopTimeout  time.Duration
    Shared       bool           // moves with a failover instance
}

type Volume    struct { Name string; SizeBytes int64; Class string; Moving bool }  // Class: pool or storage class
type Resources struct { MemoryMB int; CPUCores float64; CapOnSlice bool }         // CapOnSlice: today's OpenSVC pg cap
type Placement struct { Nodes []string; Failover bool }
type ConfigArchive struct { URLs []string; User string; PasswordRef SecretRef; ForceFetch bool }
```

One builder per kind, in the common code, made of shared parts (T2): `describeDatabase(server)`,
`describeProxy(prx)` (from the proxies' own capabilities, `ContainerProxy` and its siblings,
#2692, turned from their OpenSVC shape into this data), `describeApp(app)` (from `AppConfig` and
`Deployment`), over one image resolver, one disk size parser, one caps reader, one configuration
archive builder, one placement builder.

## 3. The seam: what a backend gets besides the description

- **Its settings**: a small struct of the keys it reads, copied at each call: OpenSVC (agent
  address, p12 path and secret, API version, collector-API switch, v3 provision delay, event
  timeout, docker daemon private...), Kubernetes (kubeconfig, namespace, storage class, PVC layout,
  service type...). Never `*config.Config`.
- **A logger**: `Log(level, format, args)`, the orchestrator module.
- **States**: `OpenState(code, desc)`, `CloseState(code)` (WARN0099 for a certificate that
  cannot be loaded, the store-behind state...).
- **Its own connection**: the backend builds and owns its client (OpenSVC agent client and its
  certificate state, Kubernetes clientset), from its settings.

What the backend returns is data too: an error (`ErrOrchestratorNotSupported` included), the
observed instances (`ServiceInstance`), the nodes (`Agent`), the storages, a rendered
definition for the reprovision check.

## 4. What each backend translates

| Backend | Description becomes | Actions |
|---|---|---|
| OpenSVC | the v3 ini sections (DEFAULT, ip, volume, container#*, task, env) and the v2 JSON, one writer | `om` / agent API: create, provision, start, stop, update object, purge, pg update |
| Kubernetes | Deployment, PVC, headless Service, Service, Secret | client-go create, patch, delete |
| on-premise, script, SlapOS, localhost | nothing to render: they run scripts or processes, set cookies; they take the description's identity, layout and environment only | SSH scripts, the contract executable, local processes |

## 5. No behaviour change: the goldens come first

Before any change, recorded on develop's code (one commit, the files never edited after):

- OpenSVC v3 and v2: the whole database template (standalone, Galera bootstrap node, failover
  placement, xtrabackup and engines bundles, columnstore, the pg cap on and off), the whole proxy
  template (ProxySQL, HAProxy runtime and externalcheck, MaxScale, sharding proxy, Sphinx: the
  existing per-kind golden extended to DEFAULT, env, init and placement), the app templates of the
  catalogue apps (flex and failover, git clone, S3 mount, variables).
- Kubernetes: the database Deployment, PVC and Services, the ProxySQL, HAProxy and MaxScale
  Deployments and Services, rendered from the builders without a cluster (client-go objects to
  YAML).

Every commit of the move keeps them byte-identical.

## 6. Divergences that one builder cannot absorb without a decision

The survey found differences between the backends that are behaviour, not duplication. With one
builder, the description carries the value, and the translator either keeps ignoring it (today's
behaviour, made explicit) or uses it (a change). Each needs the maintainer's word; until then the
translator keeps today's output, and the golden proves it:

1. Kubernetes writes no Galera bootstrap option (`--wsrep_new_cluster`) and no name wait.
2. Kubernetes gives the database a subset of the environment: the allocator and
   `MARIADB_AUTO_UPGRADE` as OpenSVC, but no `MYSQL_INITDB_SKIP_TZINFO`, no `COLUMNSTORE_PRIMARY`
   and no HTTP proxy variables.
3. Kubernetes proxies get no resources and no placement; Kubernetes sets no start/stop timeouts
   (pinned on purpose by prov_k8s_opensvc_timeout_parity_test.go).
4. Kubernetes has no app backend and no ShardProxy/Sphinx proxy: the description exists, the
   translator answers not supported.
5. Kubernetes refreshes only the image, pull policy and memory of a live database (#1775); OpenSVC
   pushes the whole definition; no backend refreshes a proxy's definition.
6. `ProxyContainer` is OpenSVC-shaped (an env key name for the image, docker run-args strings):
   the proxies' capabilities change shape, behind the proxy golden.

## 7. Order of the work, one pull request

1. The goldens on develop's code (section 5).
2. The description types and the builders, behind today's render functions: each render function
   becomes "describe, then translate", inside the cluster package; goldens identical.
3. The translators move to `plugins/orchestrators/opensvc` and `plugins/orchestrators/kubernetes`
   with the seam; SlapOS and localhost too. `TestOrchestratorBackendImportedByItsAdapterOnly` and a
   grep prove that no backend package imports `cluster`.
4. dev3 (OpenSVC): provision, start, stop, configuration update and resize of an existing
   database, the ProxySQL and an app, with Coordination posts. Kubernetes has no test
   environment in the infrastructure reference: unit and golden tests only, said so in the pull
   request.

Size, honestly: OpenSVC (about 8 700 lines) and Kubernetes (about 14 000) are rewritten from
"read the cluster" to "translate a description". That is several days of work and the largest
change the orchestrators have had. The HA paths (failover, switchover, rejoin) and the config
keys and API are not touched; the risk is in the rendered definitions, which is why the goldens
gate every commit.
