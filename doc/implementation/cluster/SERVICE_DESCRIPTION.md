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
    Delivery   Delivery         // how the product reaches the service (section 8): nothing, image, packages, software release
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

## 8. The interface: service + namespace

Rule (the maintainer, 2026-12-23): **a service is exactly what the orchestrator interface
defines**: provision, unprovision, start, stop (restart and the other lifecycle actions), and its
jobs, the same for a database, a proxy or an app. **A cluster is operations over several services,
plus a namespace and its access** (the OpenSVC namespace, the Kubernetes namespace: secrets,
access rules). So the orchestrator interface has two levels, and nothing per kind:

```go
// One service, whatever its kind: every method takes the plain-data description (section 2).
// A kind-specific need is a field of the description, never a method per kind.
type Service interface {
    Provision(d ServiceDescription) error
    Unprovision(d ServiceDescription) error
    Start(d ServiceDescription, node string) error            // node "": where it runs
    Stop(d ServiceDescription, node string) error
    Restart(d ServiceDescription, node, rid string) error     // rid "": the whole service
    Freeze(d ServiceDescription) error
    Unfreeze(d ServiceDescription) error
    Abort(d ServiceDescription) error
    ClearInstanceState(d ServiceDescription, node string) error
    Refresh(d ServiceDescription, how Refresh) error          // push the definition (live, inert until restart, force pull)
    Definition(d ServiceDescription) (live []byte, rendered []byte, err error)
    Instances(d ServiceDescription) ([]ServiceInstance, error) // nodes, avail, frozen, stopped, image
    Resize(d ServiceDescription) error                       // the description's Resources, applied live
    Reload(d ServiceDescription) error
    ConfigKey(d ServiceDescription, key string) ([]byte, error)
    SetConfigKey(d ServiceDescription, key, value string) error
}

// The cluster's namespace: created once, holds the secrets the services read, and the access.
type Namespace interface {
    CreateNamespace(n NamespaceDescription) error  // namespace, its maps, its access rules
    RemoveNamespace(n NamespaceDescription) error
    Secrets(n NamespaceDescription) (credstore.StoreWriter, error) // read, write, rotate, _OLD kept
    FreePort(n NamespaceDescription) (string, error)
    Domain(n NamespaceDescription) (string, error)
}
```

### How a backend reaches the service's handle

Every `Service` method gets the identity description of the service from the common code
(`describeServiceIdentity`, `describeProxyIdentity`, `describeAppIdentity`, `describeHostIdentity`
in cluster/prov_describe.go and cluster/orchestrator_service.go: cheap, no side effect a backend
sees, no log line), never the service itself. A backend that needs more than the description (the
cookies, the render of its definition, the values it asks lazily, a SQL shutdown) reaches the
service through its seam: a resolver the cluster gives it at its construction, which turns the
description's `Kind` and `ID` back into the service it was made from (`serviceOf`; the cluster
keeps the last description of each service, bounded by the services it holds). It is never a
method argument, so the interface stays plain data and the order of the agent calls, the log
lines and the states stays the one of the per-kind methods. The host under a database server or
a proxy is a service of its own, `KindHost`, whose `Guest` says which.

The jobs of a service are in its description, not in a method: the jobs container (role `jobs`,
the dbjobs script that logs in to repman at each run) and the scheduled tasks (`Tasks`: the
Sphinx reindex). A backend that cannot run them answers not supported at Provision.

Today's methods (cluster/orchestrator.go, develop f1ba6faf0), mapped:

| Today | Becomes | Level |
|---|---|---|
| `Provision{Database,Proxy,App}Service` | `Provision(d)` | service |
| `Unprovision{Database,Proxy,App}Service`, `WithdrawDroppedApp` | `Unprovision(d)` (the dropped app's description, built from its last `AppConfig`) | service |
| `Start{Database,Proxy,App}Service`, `Stop...` | `Start(d, node)`, `Stop(d, node)` | service |
| `RestartDatabaseService`, `RestartAppService` | `Restart(d, node, rid)`; a proxy gets it too (not supported where it is not today) | service |
| `FreezeDatabaseService`, `UnfreezeDatabaseService` | `Freeze(d)`, `Unfreeze(d)` | service |
| `Abort{Database,Proxy,App}Service`, `Clear{Database,Proxy,App}InstanceState` | `Abort(d)`, `ClearInstanceState(d, node)` | service |
| `RefreshDatabaseServiceDefinition(keepImage)`, `RefreshProxyServiceDefinition`, `RefreshAppServiceDefinition`, `UpdateDatabaseServiceConfig(forcePull)`, `PushDatabaseServiceDefinition` | `Refresh(d, how)`: the kept image is the description's image (the common code resolves it), force pull and "inert until restart" are the `how` | service |
| `RemoveDatabaseBootstrapOption` | `Refresh(d, live)` with a description whose main container has no bootstrap option | service |
| `DatabaseServiceDefinition`, `RenderDatabaseServiceDefinition` | `Definition(d)`: the live one and the rendered one | service |
| `ServiceInstances`, `AppInstanceNodes`, `AppServiceStopped`, `DatabaseWorkingNode`, `ProxyWorkingNode`, `DatabaseServiceImage` | `Instances(d)`; the working node, "stopped on node" and the running image are read from the instances by the common code | service |
| `ArmDatabaseResourceCap`, `ApplyDatabaseResourceCap`, `ResizeDatabaseCPU`, `ApplyAppResourceCap`, `AppResourceCap` | `Resize(d)` (the description's `Resources`); the arm flag and the periodic reconciliation are common code; the read of the applied cap is part of `Definition` | service |
| `ReloadAppService` | `Reload(d)` | service |
| `AppConfigKey`, `SetAppConfigKey`, `UpdateAppConfig`, `AppConfigCurrent` | `ConfigKey`, `SetConfigKey`; the variable maps and their digest are the description's `Config` | service |
| `SecretStore`, `ServerSecretStore`, `InitCredentials`, `RotateDatabasePassword`, `FollowAdminPassword`, `WriteClusterConfigKey`, `CheckDatabaseSecret`, `UnprovisionSecret` | `Secrets(n)` (one store writer) and `RemoveNamespace(n)`; the rotation, the follow and the check are common code over the store | namespace |
| the namespace creation inside the provisions (`OpenSVCCreateMaps`, `k8sEnsureNamespace`, the headless Service) | `CreateNamespace(n)` | namespace |
| `FreeServicePort`, `ServiceDomain` | `FreePort(n)`, `Domain(n)` | namespace |
| `DatabaseResizer`, `ApplyDatabaseTagDefaults`, `UpgradeDatabaseService` on container backends (refresh with the new image, then restart), the provisioning of a whole cluster (prov.go), the rolling restarts and upgrades | loops of the common code over `Service` | common code |
| `RefreshProxyWorkingAgent` | common code over `Instances(d)` | common code |
| `StopHost`, `StartHost`, `RebootHost`, `HostStatus`, `ProvisionHost`, `UnprovisionHost` | the VM half of a VM backend's `Service`: `Provision` and `Unprovision` create and destroy the VM, the host power actions are its `Start`/`Stop`/`Restart` of the host service | service (VM backends) |
| `Layout`, `ProxyLayout` | the configurator's paths (above), left as they are | configurator |
| `RunsJobsContainer` | a trait (the description carries the jobs container where the backend runs one) | backend |
| `Name`, `Type`, `Traits`, `Check`, `Nodes`, `Storages`, `NodeStats`, `ScrapeResourceSensors` | the backend itself, not a service nor a namespace | backend |

### Provision creates where the service runs; the configuration is the configurator's

- **The orchestrator's `Provision` creates where the service runs**: a VM and its packages, a
  container service, a SlapOS instance. On-premise has nothing to create: its `Provision` does
  nothing, its `Unprovision` is today's cleanup.
- **The delivery of a service: the configurator serves it, the orchestrator says which one it
  needs** (decided by the maintainer, 2026-12-24). The configuration content is one thing for
  every backend: the configurator renders it from the product's moduleset and the cluster's tags,
  and repman serves it as the archive `/api/clusters/{c}/servers/{host}/{port}/config`. What
  brings it onto the machine (and installs the product there) differs per product and per
  orchestrator, so it is chosen, never hard-wired:
  - **The configurator serves the delivery artefacts** of every product: today the on-premise
    bootstrap scripts under share/dashboard/static/configurator/onpremise
    (`repository/{debian,redhat}/<product>`, `package/linux/<product>`), the container image and
    its init, the SlapOS software release. They are attached to the product (its monitor plugin
    declares the product; the configurator owns its artefacts), never to a type string written in
    the caller.
  - **The script is chosen from four inputs**: the repository information (which product
    repository), the orchestrator's packaging kind (docker image, OS packages from a repository,
    binary package, SlapOS software release: the orchestrator knows which one it delivers), the OS
    type of the host (debian or redhat family), and the product version the configurator chose.
    One selection function in the configurator takes the four and returns the artefact, or a clear
    "not delivered on this backend" error for a product that has none for that packaging (the
    application products have no host bootstrap today).
  - **The orchestrator interface knows what to do with it**: on-premise and the VMs run the
    selected bootstrap over SSH (`configurator.RunHostBootstrap`); OpenSVC and Kubernetes put the
    image and the init container (which reads the same archive) in the service definition; SlapOS
    requests its software release. The VM backends' package installation
    (`guestPackagesScript`, cluster/prov_host_guest.go) is the same selection, OS packages kind.
  - **Done (2026-12-24)**: `configurator.SelectDelivery(DeliveryRequest) (string, error)`
    (cluster/configurator/delivery.go). The request is the typed `Product` (mariadb, mysql,
    proxysql, haproxy, or an app's monitor product), the orchestrator's `orchestrators.DeliveryKind`
    (`OrchestratorTraits.Delivery`: on-premise `none`, the VM backends (script, Proxmox)
    `packages`, OpenSVC, Kubernetes and localhost `image`, SlapOS `software-release`; the new kind
    `tarball` is the binary package, the image catalogue's tarball deploy method), the
    `OsFamily` (debian, redhat), the repository (the catalogue's `DistributionOsFamily`) and the
    version. It returns the product's directory under the on-premise tree for a host kind
    (`package/linux` for a binary package, else `repository/<os family>`), and
    `ErrNotDelivered` for a product without it (an app, MySQL outside debian) and for an image or a
    software release (those stay in the description, prov_describe.go). Its table of host
    artefacts is checked against the tree by a test, both ways.
  - `Configurator.HostDelivery(product, kind)` fills the request from the database tags when the
    orchestrator does not tell: `rpm` gives redhat, `package` turns a host kind into the binary
    package; exactly what `HostBootstrapPath` did (no behaviour change, no new setting). The
    callers (the database server's `applyDatabaseHostConfiguration`, run inside the on-premise
    Provision through the handle's `ApplyConfiguration`, and the HAProxy and ProxySQL bootstraps)
    give a typed product and the orchestrator's kind; a selection error is logged ERR at the
    orchestrator module and returned (not reachable today: no app takes a host bootstrap).
  - The start and upgrade scripts of a database server (`GetSshStartDBScript`,
    `GetSshUpgradeDBScript`) go through the same selection. They have always taken `rpm` over
    `package` (the bootstrap the reverse): kept as is, one line in `dbScriptURL`. Whether a
    cluster carrying both tags should get the binary package's start script is a question for
    the maintainer; package/linux/mariadb has no upgrade script.
  - `guestPackagesScript` (cluster/prov_host_guest.go) is the `packages` kind of the same
    delivery on a VM: it stays a shell switch on the guest's package manager, not folded into the
    selection (its output would change).
  - The bootstrap scripts also start the product (`systemctl start`): that is the `Start` of the
    service, kept as it is until a separate decision.
- **The modulesets are source files in the repository** (2026-12-24): share/opensvc/modulesets/<moduleset>
  holds each moduleset as a tree (moduleset.json; rulesets/<ruleset>/ruleset.json, the ruleset's
  type, public flag, filterset, children and variables; one file per file variable's content, a cnf
  fragment or a script, as it is). `make modulesets` (tools/moduleset, utils/moduleset) builds
  share/opensvc/moduleset_<name>.json from it byte for byte, `make modulesets-check` fails on an
  export that is not the build of its tree (TestExportsAreTheBuildOfTheTree), and the round trip of
  every export is tested (TestRoundTrip). The reason, in the maintainer's words: a contributor fixes
  or adds a product's configuration or delivery script with a normal pull request on the public
  repository, without access to the collector; the build feeds the collector from the tree. A
  contributor's script follows the same tag hierarchy (a ruleset's filterset is the tag it is written
  for) and is covered by the tree's tests. `make modulesets-check` can run on every build; the
  collector is fed from the tree (`go run ./tools/moduleset feed`, additive only, its connection from
  COLLECTOR_API, COLLECTOR_USER, COLLECTOR_PASSWORD, COLLECTOR_DRY_RUN=1 for a dry run) only from a
  release build, never from a nightly (a nightly is development: compliance is not created from
  it); wiring it into the release pipeline waits for the maintainer's word. A change made on the
  collector is taken into the tree with `go run ./tools/moduleset decompile`.
- **The fix path of a moduleset**: an instance prefers the back office's pull copy of a moduleset
  over the embedded one and applies a new one after its accept (its CRC). A moduleset fix for our
  own cloud does not wait for a release: the tree is fixed on develop, `make modulesets` builds the
  export, the back office delivers it as the pull copy to the named instances only (never to every
  paid instance: the on-premise clients get release snapshots), and they accept it as usual. The
  next release carries the fix and feeds the collector.
- **The host scripts are in the moduleset tree** (2026-12-24): one ruleset per product, packaging
  and OS family, `<moduleset>.cnf.host.<packaging>.<os>.<product>` (packaging `repository` or
  `package`, OS `debian`, `redhat` or `linux`; filterset system.deb, system.rpm, system.package),
  each script a file variable at `init/host/<product>/<action>` of config.tar.gz, mode 755. `make
  modulesets` also writes the tree the hosts download from
  (share/dashboard/static/configurator/onpremise/<packaging>/<os>/<product>/<file>, raw: a file that
  needs an `%%ENV%%` substituted is in the archive only); TestHostScriptsAreTheBuildOfTheTree
  checks it. The actions:
  - `install` (MariaDB, ProxySQL, HAProxy, repository debian and redhat): the product part of the
    installation in a guest replication-manager created (`guestPackagesScript` runs it inside its own
    first lines, wget and the package manager): the product's package, for MariaDB the allocator
    library (libjemalloc2 / jemalloc) when prov-db-docker-jemalloc-preload is set, and
    `after_install`, which enables the unit so the product starts again at each boot of the guest
    (MariaDB's package install used to leave it disabled: the guest did not bring it back after a
    reboot). It never runs on a host of the client.
  - `bootstrap` (the configuration, the entry point the host downloads): after it extracts the
    archive, an action asked (`REPLICATION_MANAGER_ACTION`) runs the archive's own script of it;
    the bootstrap itself goes on inline (the served script and the archive's are one build). For
    MariaDB on a repository install, it writes the allocator's systemd drop-in
    (`/etc/systemd/system/mariadb.service.d/jemalloc.conf`: `LD_PRELOAD` from
    prov-db-docker-jemalloc-preload, `MALLOC_ARENA_MAX` from prov-cores, GetDBAllocatorEnv, the
    container's pair) only when the library is on the host, else says so in its output; an empty
    preload writes none.
  - `start`, `upgrade`: a start and an upgrade of a database server send the script of the server's
    rendered archive (`init/host/mariadb/<action>`) when it holds one, else the served file, the
    onpremise-ssh-*-db-script setting first (cluster/configurator_host.go hostScript).
  - `remove`: no command exists anywhere (an on-premise Unprovision leaves the host as it is): no
    script, a gap.
  - Gaps: no install for the binary package (package/linux); no upgrade for the proxies; the
    proxies' start is still the inline `systemctl start` of their plugin; the MySQL scripts
    (repository/debian/mysql) are never run, every database server takes the mariadb ones; the
    package/linux MariaDB gets no drop-in (no systemd unit of the distribution).
  - On a host of the client (on-premise), the boot behaviour is left as it is: replication-manager
    installs nothing there and enables nothing (the HAProxy bootstrap enables its service, as it
    always did).
  - Interim choices, each in one place, reversible: the moduleset tree is the one source of the
    served scripts (utils/moduleset/static.go); the rpm/package precedence is today's (the
    bootstrap takes package over rpm, the start and upgrade scripts rpm over package:
    configurator/delivery.go dbScriptURL; both host rulesets match a cluster carrying both tags);
    the allocator key keeps its name, prov-db-docker-jemalloc-preload.
- **A file rule's mode and a script's interpreter** (2026-12-24): the configurator applies a file
  rule's numeric mode (755: an executable in config.tar.gz; an unresolved `%%ENV%%` or 0 is no mode)
  and writes the generated header on the second line of a `#!` script. The host scripts' rulesets
  (`<moduleset>.cnf.host.<packaging>.<os>.<product>`, files at `init/host/<product>/<action>`) are
  matched against the tags in force plus the ones the orchestrator's delivery implies
  (cluster/configurator/host_rulesets.go: rpm and package from the database tags, deb when neither,
  package for a binary package delivery, nothing for an image or a software release), never stored;
  every other rule matches as before.
- **What a database server's configuration may hold depends on its release series** (decided by
  the maintainer, 2026-12-24; CONFIGURATOR_TYPES.md, "Release-series option lists"). The
  configuration is still one render for every backend; the render knows the server's version (the
  monitored one, else the image's: `DBVersionEnv`) and takes two things from it:
  - **the series' option list** (share/opensvc/variables/<flavor>-<major>.<minor>.txt, captured
    from `--verbose --help` on the official image of the series by
    share/scripts/capture_db_variables.sh, embedded): an option of a server group the list does
    not name is left out, also a preserved one (then the config state WARN0394 names the server,
    the option and the preserved source); no list for the series (Percona, a series never
    captured): nothing is left out, CINF0045 says so; no version: nothing is left out, an INFO
    log line. The server's own config check (dbjobs, `unknown-variable`) stays the reconciliation:
    it still marks what a list missed (WARN0395), and an option the running server reports is
    never left out;
  - **the values a template imposes for a version**: a file variable's value may carry
    `"imposed": [{"flavor", "from", "to", "section", "name", "value"}]` beside path and fmt, in the
    tree, the export and the collector alike. A preserved value wins over an imposed one.
  Both rules are one function, `configurator.ResolveConfigValue`: unknown to the series, never
  written; then preserved; then imposed; then the template.
- **On-premise**: a service is a process on an existing host of the client. `Start`, `Stop`,
  `Restart`, the upgrade script and the jobs are commands over SSH.
- **The VM backends** (Proxmox, OpenStack, the script contract's host actions) differ from
  on-premise **only** by `Provision` (create the VM, install the product's repositories and
  packages) and `Unprovision` (destroy the VM). Every other action is exactly the on-premise code,
  over SSH, with no copy and no second path; the configuration step after their `Provision` is the
  same configurator step.
- So a VM backend's `Service` is the on-premise `Service` with `Provision` and `Unprovision`
  added, by composition: plugins/orchestrators/onpremise exports its `Service`, and a VM backend
  embeds it. `HostOrchestrator` is not a separate interface: it is the Provision/Unprovision half
  of a VM backend's `Service`. Proxmox and OpenStack themselves are enterprise executables
  (orchestrator-proxmox, orchestrator-openstack, in the plugin repository): the public side is
  this composition point only, the script contract (plugins/orchestrators/script) that runs them.
- Nothing changes in what runs: the same scripts, in the same order, with the same result; the
  goldens prove it.

### How the product is delivered: one part of the description, one variant per family

What differs between the backend families is how the product reaches the service, nothing else.
The description has one `Delivery` part:

| Family | `Delivery` |
|---|---|
| on-premise | nothing: the product is already on the host |
| OpenSVC, Kubernetes | the container image (from the catalogue, the per-server override) |
| VM backends | the product's repositories and packages (the catalogue's distribution block) |
| SlapOS | the software release (its URL and version) that SlapOS builds and deploys |

SlapOS gets no service code of its own beyond translating the description: its `Provision`
requests the software release of `Delivery`, its other actions are not supported as today.

No path is part of the description nor of the `Service` interface. Where a service keeps its
data, configuration, binary and socket (a SlapOS partition, whose binary runs chrooted under the
partition directory; a localhost datadir) is the configurator's concern (cluster/configurator):
the path getters (srv_cnf.go `GetDatabaseDatadir`, `GetDatabaseConfdir`, `GetDatabaseBinary`,
prx_get.go, app_get.go, `SlapOSDatadir`) are left as they are in this pull request. Follow-up
work for the configurator: build every path of a service as the service's root plus the standard
path, the root given by the backend, so that the generated configuration stays correct under the
chroot. The goldens record those paths today (testdata/render/layout).

Leftovers, named, not forced into the model:

- `UpgradeDatabaseService` on the host-based backends (the upgrade script on the host) is a
  service action with no container equivalent: kept as `Upgrade(d)`, not supported on container
  backends, where the common code loops (refresh, restart).
- `PrepareTestDatabase` (the jobs table of the test bootstrap): a test-mode step, kept beside the
  interface until the test bootstrap reads it from the description.
- `ProvisionAppRoutes`, `WithdrawAppRoutes`: they write into another service (the gateway's HAProxy
  fragments and DNS), so they are common code over that service's `SetConfigKey`; until then a
  leftover of the OpenSVC backend.
- `TerminalOrchestrator`: the login of a terminal, not a service action; it stays the backend's.

The per-kind method families collapse into `Service` in this pull request, not in a second pass:
the thin adapters in cluster/orchestrator_<name>.go exist only during the work and are deleted
before the final review. The goldens (section 5) are the safety net of every step.

## 9. State of the work

Done on develop, each step with the goldens byte-identical (cluster/testdata/render, recorded on
00ffa35c3 before the move, cluster/orchestrator_render_golden_test.go):

- the goldens themselves: OpenSVC v3 and v2 definitions and Kubernetes manifests of the database,
  proxy and app fixtures, the service paths of every backend, the agent calls and the Kubernetes
  actions of the lifecycle;
- the configuration bootstrap on a host as a configurator step (cluster/configurator/host_bootstrap.go);
- the delivery selection (cluster/configurator/delivery.go, section 8): one function from the
  product, the orchestrator's delivery kind (`OrchestratorTraits.Delivery`), the OS family, the
  repository and the version, for every host bootstrap and the database start and upgrade scripts;
- the description types (plugins/orchestrators/service.go) and their builders
  (cluster/prov_describe.go: describeDatabase, describeProxy, describeApp, the identity ones);
- the OpenSVC definitions of databases, proxies and apps translated by plugins/orchestrators/opensvc;
- SlapOS in plugins/orchestrators/slapos: its lifecycle takes the description and a handle of the
  service (orchestrators.ServiceHandle: the cookies, the SQL shutdown), delivery software release.

- the OpenSVC backend's connection (ConnSettings and ConnHooks, the certificate state; the client
  library takes a log predicate, no configuration) and its actions on the description: start,
  stop, restart, freeze, unfreeze, abort, clear, the pull policy refresh, the unprovision, one
  method each for every kind (service.go; the values asked to the agent only when needed, the
  running node and the collector API's agent, come through a handle so the calls keep their
  order); the secret store (store.go, the shared sink rules in plugins/kvstore/sink.go);
  the keyword writes, pg update and volume resize (resize.go); the growth of a pushed
  definition's volume objects (volume_push.go); one CreateAndProvision and one PushDefinition
  (provision.go); the namespace level, its env secret and config, the nodes, the terminal
  (namespace.go);
- localhost in plugins/orchestrators/localhost (its database processes; a proxy runs its own);
- a run on dev3 (OpenSVC, 2026-12-23, develop 97bf3586b): stop, start, restart, definition push
  and provision of an existing replica, the ProxySQL and an app; the live resize not exercised
  there (its containers are capped by docker run args, its disk is plan-owned), proven by the
  goldens.

- step 3a, the per-kind method families collapsed: cluster/orchestrator.go's `Orchestrator` is
  `OrchestratorInfo`, `NodeInventory`, `orchestrators.Service`, `orchestrators.Namespace`
  (plugins/orchestrators/interface.go) and the named leftovers (`Upgrader`,
  `TestDatabasePreparer`, `AppRoutes`, `Terminal`, `HostStatusReader`, and three kept because
  folding them would change the calls: `InstanceReads` (the working node, the instance nodes and
  the running image read other agent endpoints than `Instances`), `ConfigMaps` (the digest of an
  app's maps object) and `ResourceCaps` (the arm flag and the armed, periodic pg update of OpenSVC);
  in the cluster `NamespaceSecrets` (the keys each backend names in its secret) and
  `DatabaseBackend` (the resizer, the jobs container, the tag defaults)). The common code calls
  every method with the identity description; each adapter dispatches on `d.Kind`, resolves the
  description to its service (`serviceOf`) and calls the same functions as before; the
  not-supported errors keep their former operation names (`legacyOp`). The host of a VM backend
  is `KindHost`: the script contract's `Provision`, `Unprovision`, `Start`, `Stop`, `Restart`
  of it are the former host methods (the host actions of the executable); the "stopped on node" of an app is common code over `Instances`
  (`orchestrators.InstancesStopped`). Goldens byte-identical.

- the rest of OpenSVC (2026-12-24): the app's variable maps, their digest marker and the v2
  environment keywords (appconfig.go), the gateway routes (route.go), the sensor prerequisites and
  the jobs key (sensor.go), the collector-API templates and provisioning (collector*.go), the
  compute sensor scrape and the failover placement reads moved to plugins/orchestrators/opensvc;
  their common parts to app_maps.go, app_route.go, prov_placement.go, prov_service_common.go and
  volume_resize_refusal.go; no cluster/prov_opensvc*.go file is left;
- Kubernetes in plugins/orchestrators/kubernetes: its own Settings (scoped: base, database,
  proxy, domain) and clientset seam (a test injects the fake clientset), the database and proxy
  manifests from the description with the six divergences of section 6 named in the translator,
  the actions, the live resize, the jobs key and the secret store; no cluster/prov_k8s*.go file is
  left; no Kubernetes test environment exists, the goldens and the fake-clientset tests are the
  proof;
- steps 3b, 3c and 3d: every public backend implements `orchestrators.Service` and
  `orchestrators.Namespace` in its own package (opensvc, kubernetes, onpremise, localhost, slapos,
  script; `var _` assertions), built once per orchestrator by the registry with its seam (the
  settings function, the logger, the states, the not-supported answers of
  `orchestrators.Fallback`, the handle resolvers); the adapters cluster/orchestrator_<name>.go are
  deleted. What the cluster keeps of a backend is one cluster/orchestrator_seam_<name>.go: the
  settings built from the configuration, the handles (they wrap the server, the proxy, the app),
  the cluster-typed part of the cluster's `Orchestrator` interface (`Layout`, `ProxyLayout`,
  `NamespaceSecrets`, `DatabaseBackend`), and the former exported names the API, the server
  package and regtest call, as wrappers; no seam file implements a Service method. The script
  contract embeds the on-premise Service (the generic path of an exit 3), and the bounded script
  runner is shared in plugins/orchestrators (script_run.go). Proxmox and OpenStack are enterprise
  plugins (the private signer repository); no public code is added for them;
- Proxmox leaves the public tree (2026-12-24, ORCHESTRATOR_INTERFACE.md 17.6): the last old-style
  adapter cluster/orchestrator_proxmox.go and the REST client utils/proxmox are deleted; the
  registry builds the script contract for `prov-orchestrator = proxmox`, as for `openstack`
  (`newScriptOrchestrator(cluster, name, ConstOrchestratorProxmox)`), so every host action (the
  rolling upgrade's reboot, the API's host start, stop, reboot and status, the creation, the
  destruction, `check`) runs the delivered orchestrator-proxmox, which holds the client, and every
  service action is the on-premise path (exit 3). Its settings (`proxmox-api-url`,
  `proxmox-api-token`, `proxmox-api-insecure`, `prov-db-host-vmids`, the templates) are unchanged
  and reach it in its environment (`ownKeysEnv`; a secret from the cluster's secret cache, never
  on its command line). What moved with it: the node/vmid check of the templates (the
  executable's, at each creation, no longer at the setting's change); the "refused for good" of a
  host status, which the rolling host step does not retry, is now the contract's exit 4
  (`ErrOrchestratorRefused`, the executable maps a 4xx other than 408 and 429 to it); the host
  power actions (start, stop, reboot: a guest's shutdown) are bounded by the whole
  `prov-orchestrator-script-timeout` (600 s by default, as `prov-db-host-reboot-timeout`), no
  longer by the rolling step's own deadline. A delivered executable is not asked for a VM without a template (both
  create from a template only). Without the delivered executable (not installed, refused, no
  licence) the services keep the on-premise path and the host actions answer not supported.
  `go list -deps ./... | grep -i proxmox` in the public tree is empty;
- a run on dev3 (OpenSVC, 2026-12-23, develop 2624f5ab1, after the rest of OpenSVC and
  Kubernetes): stop, start, restart, definition push and provision of the replica db3, the ProxySQL
  and an app, and the app's config push, every action answered and the service back.

- the release-series option lists and the values imposed by version (2026-12-24, section 8):
  utils/dbvariables (the lists' parser, `Knows`), tools/dbvariables and
  share/scripts/capture_db_variables.sh (the capture, also the manual workflow
  .github/workflows/capture-db-variables.yml, which returns the lists as an artifact),
  cluster/configurator/db_variables.go (`SeriesVariables`, `ResolveConfigValue`, the filter of the
  template fragments and of the preserved and delta files), db_imposed.go (`ImposedValue`),
  cluster/srv_cnf_series.go (the facts the cluster gives the render, the config states CINF0045,
  WARN0394, WARN0395, asserted each tick); the goldens byte-identical (no version in their
  environment), the moduleset exports unchanged (no template imposes a value yet).

Left, named, not forced into the model in this pull request: the delivery selection of section 8
(the bootstrap runs inside the on-premise `Provision`, which is right: the orchestrator runs the
delivery; what is left is choosing the artefact from the four inputs instead of a type string); `NamespaceSecrets` as common code over `Secrets` (needs a map
of the keys each backend names); `CreateNamespace` out of the provisions; `DatabaseBackend` as
loops of the common code; the Kubernetes tests that build a cluster for their settings (about 12k
lines) stay in cluster/.
