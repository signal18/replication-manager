# Kubernetes native provisioning

Covers `cluster/prov_k8s.go`, `cluster/prov_k8s_db.go`, `cluster/prov_k8s_prx.go`,
`cluster/prov_k8s_manifest.go`. Broader feature tracking in issue #1497.

Verified against two deployment models:

- **Model A** — repman runs outside the cluster.
- **Model B** — repman runs as an in-cluster Deployment. Needs extra RBAC
  grants and a stable `monitoring-address` — see "Secrets, image pull
  policy, storage class" and "Bootstrap" below.

## Dispatch

`cluster.GetOrchestrator()` → `cluster.Conf.ProvOrchestrator` selects the
orchestrator. `cluster/prov.go`'s per-operation switch statements dispatch
straight to the `K8S*` functions — not through the `DatabaseOrchetrator`
interface in `cluster/orchestrator.go`.

## Database provisioning

### Provision flow (`K8SProvisionDatabaseService`)

1. Connect to the API (`K8SConnectAPI`).
2. Best-effort ensure Namespace `cluster.Name`. A `Create()` failure other
   than `AlreadyExists` is logged, not fatal — some clusters pre-create the
   namespace and grant repman only namespaced permissions, so `Forbidden`
   can be legitimate even when the namespace exists. A namespace that
   genuinely doesn't exist surfaces as a real error at the next step.
3. Create PVC `<cluster>-<server>-claim` (`k8sDatabasePVC`), `ReadWriteOnce`,
   sized from `prov-db-disk-size` (falls back to the default of the setting, `config.DefaultProvDiskSize` (`20G`), if unusable). Sizes (database and
   proxy, `prov-proxy-disk-size`) go through `k8sDiskQuantity`:
   - Portable repman values follow the shared gigabyte measurement (`G,bytes,required`):
     gigabytes, 1024-based, so the bare `20` the DBU alignment writes, `20G`, `20g` and
     `20GB` all mean 20 GiB, `1T` is 1024 GiB — the volume OpenSVC gets as `20g`.
   - The PVC request is that number in binary units (`20Gi`): the configuration default
     `20G` (both settings) requests `20Gi`.
   - A Kubernetes quantity with an explicit byte unit that the measurement does not accept
     (`20Gi`, `512Mi`, `500M`, `1.5G`) is kept as written for compatibility; it can reach the
     builder when `measurement` is off or through the runtime API, and it is not portable to
     OpenSVC.
   - Empty, zero, negative, bare fractions, exponents and unknown units log a warning and
     request the default (`20Gi`).
   Only a newly created PVC takes the size; an existing PVC is never resized.
   `AlreadyExists` is idempotent; anything else is fatal.
4. No config priming here — the config tarball is generated on demand when
   the init container's `wget` hits it (see "Bootstrap").
5. Resolve the node via `cluster.GetDatabaseAgent(s)`. Failure is fatal.
6. Create the Deployment: 1 replica, pinned to that node via a
   `NodeSelector` on `kubernetes.io/hostname`, an `alpine` init container,
   the DB container, PVC-backed volume, `Recreate` strategy. When the
   Deployment does not exist yet, first wait (`k8sWaitBeforeCreatingDeployment`,
   see "Single-writer safety") until no Pod references its data PVC; if that
   fails, no Deployment and no Service is created, but the earlier steps (the
   namespace, the credentials Secret, the PVC if it was absent, the headless
   Service with `prov-net-cni`) may already have been done: they are idempotent, a
   retry repeats them harmlessly. `AlreadyExists` is idempotent; anything else
   is fatal and skips the Service step.
7. Create the Service (`ClusterIP`, same port). `AlreadyExists` is
   idempotent.
8. `WaitDatabaseStart(s)`, the wait `OpenSVCProvisionDatabaseService` ends with, bounded by
   `monitoring-wait-retry` x `monitoring-ticker`; as on OpenSVC its result is ignored, and
   `ProvisionServices` gates on `WaitDatabaseCanConn`. No timeout is set on the Pod that OpenSVC
   leaves unset (no `terminationGracePeriodSeconds`; `prov-db-start-timeout` and `prov-timeout` are not
   consumed, they have no per-container Kubernetes equivalent).
9. Exactly one value is sent on `cluster.errorChan`.

### Bootstrap

The init container fetches the DB config over HTTPS on `api-port` (10005),
not `http-port` (10001) — matches every other orchestrator's bootstrap
fetch in this codebase:

```
wget --no-check-certificate -T 8 -qO /tmp/config.tar.gz --header="Authorization: Basic <base64(user:pass)>" https://<monitoring-address>:<api-port>/api/clusters/<cluster>/servers/<server>/<port>/config
```

Falls back to plain HTTP on `http-port`, with no `--no-check-certificate`,
when `api-server=false` — otherwise a deployment with the API server
disabled would hang the `wget` against nothing listening.

**Persistence, not ConfigMaps.** `/etc/mysql/conf.d` and
`/docker-entrypoint-initdb.d` are `subPath` mounts of the same PVC backing
`/var/lib/mysql` (`k8sConfPersistSubPath` = `.system/conf.d`,
`k8sInitPersistSubPath` = `.system/init`) — mirrors OpenSVC's own
`{name}/etc/mysql`/`{name}/init` living on the same service volume as its
data dir. A failed fetch leaves the last successful boot's config in place;
clear-and-replace only happens inside a verified fetch *and* extract:

```
if wget ...; then
  if tar xzf ...; then
    rm -f /etc/mysql/conf.d/*.cnf
    find /docker-entrypoint-initdb.d -mindepth 1 ! -name replication-manager-cli -delete
    cp /tmp/cfg/etc/mysql/conf.d/*.cnf /etc/mysql/conf.d/
    cp -r /tmp/cfg/init/. /docker-entrypoint-initdb.d/
  fi
fi
```

The `init` clear excludes `replication-manager-cli` so a config refresh
can't wipe an independently-cached CLI binary — that binary is fetched
separately from an unauthenticated `/static/...` endpoint, written to a
`.new` file first and only `cp`'d into place on confirmed success (busybox
`wget -O` has no atomic rename, so a truncated transfer would otherwise
silently corrupt a previously-good cached copy).

**Never blocks the pod on a fetch failure.** Kubernetes init containers
have no `optional=true` equivalent — any nonzero exit blocks the pod — so
the whole fetch/extract/apply sequence is best-effort, `;`-joined rather
than `&&`, with `mkdir`'s own exit code captured up front and used as the
container's final status:

```
mkdir -p ... ; MKDIR_STATUS=$? ; <fetch/extract/apply, entirely best-effort> ; exit "$MKDIR_STATUS"
```

If nothing has ever been persisted (first boot, repman unreachable) and the
fetch fails or is skipped, `mariadbd` just starts on the image's bare
defaults — matching OpenSVC's `optional=true`. The dbjobs sidecar degrades
the same way via its own guard (see below).

**`prov-db-start-fetch-config`** gates the fetch via a live
`need-config-fetch` check (`handlerMuxServerNeedConfigFetch`,
`CheckNeedConfigFetch`) evaluated on every pod start — not baked into the
Deployment spec, so toggling it takes effect on the pod's next restart with
no reprovision needed.

**This whole mechanism only updates on (re)provision**, never a plain pod
restart/eviction/`kubectl rollout restart`: `k8sDatabaseDeployment` is a
pure builder invoked only from the provision/reprovision path. A server
provisioned under an older repman build keeps its old spec until
reprovisioned; Kubernetes auto-creates a missing `subPath` directory on an
existing PVC, so no migration step is needed.

**Auth**: sent only when `api-credentials-secure-config=true`, as
`Authorization: Basic`, sourced from the cluster's shared Secret
(`REPMAN_AUTH_HEADER`, alongside `MYSQL_ROOT_PASSWORD`) via a
`SecretKeyRef` env var — never baked as literal text into the Deployment.
Uses the `admin` user, falling back to the documented default password
`repman` if unconfigured. Goes stale on an `api-credentials` change until
the next reprovision — the same characteristic OpenSVC's own
`REPLICATION_MANAGER_PASSWORD` secret has.

**Model B requirements:**

- `monitoring-address` must be a stable Service DNS name (e.g.
  `repman-incluster.repman-system.svc.cluster.local`), not the `localhost`
  default — an in-cluster repman pod's IP isn't stable across reschedules,
  and every already-provisioned server's init container has the old IP
  baked in verbatim.
- With `api-server=true` (the default), the in-cluster Service must expose
  `api-port` (10005), not just `http-port`.
- The ServiceAccount needs the permissions listed under "RBAC" below (the
  list of what the code calls, per database namespace). The repository ships no
  RBAC manifests: the cluster operator provides them, and what is actually
  granted is the operator's, not what this document lists.

#### RBAC

What replication-manager calls, derived from the code, in each database namespace
(the namespace is the cluster name; a `Role` and `RoleBinding` per namespace is
enough, a `ClusterRole` is only needed to avoid repeating them). Model A (repman
outside the cluster) uses the permissions of the kubeconfig it is given: that
kubeconfig's user needs the same permissions in each target database namespace.

| Resource | Verbs | Used by |
| --- | --- | --- |
| `apps/deployments` | `get`, `create`, `patch`, `delete` | provision (`create`; `get` before creating one and to refuse one that is being deleted), start, stop, restart, force re-pull and upgrade (`patch`; `get` for the current spec and, on start, the replica count), unprovision (`delete`, then `get` until `NotFound`) |
| `pods` | `list` | the PVC-consumer guard before a scale-up or the creation of a Deployment (detects Pods that still use the database PVC), the Manifest View, the resource sensor and native resize Pod lookup |
| `services` | `create`, `delete` (`get` for the Manifest View and an app's Service, `patch` for an app's) | provision, unprovision, an app's routes (`patch` of the ports) |
| `persistentvolumeclaims` | `create`, `get` (`delete` for an app's) | provision (`create`; `get` of one that already exists, to read its layout annotation, see "PVC layout"), the Manifest View (`get`) |
| `secrets` | `create`, `patch` (`get`, `list` as documented before) | the server credentials Secret, an app's Secret |
| `configmaps` | `get`, `create`, `patch` | an app's variables; `get` at a restart, to read which rendering of them the ConfigMap holds (without it the restart logs a warning and writes them each time) |
| `apps/statefulsets` | `get`, `create`, `patch`, `delete` | the same operations as `apps/deployments`, for an app with `app-stateful` |
| `networking.k8s.io/ingresses` | `get`, `create`, `patch`, `delete` | an app's routes: provision and update (`delete` when it has no route any more, or is dropped) |

An app's Deployment, StatefulSet, Service, Ingress and PVCs are read
(`get`) before they are reused, changed or deleted, because the name may be the one of a
database, of a proxy or of another app; a refused read ends the operation. An unprovision
deletes the app's PVCs, as OpenSVC purges the app's volumes; the PVCs of the databases and
of the proxies are never deleted. It keeps the app's Ingress, as OpenSVC keeps the routes on
the gateway; the Ingress goes when the app is dropped from the cluster, and a refusal there is
logged and the app dropped.

#### App services

The app services (#2639) take the common actions, as on OpenSVC: the API, the MCP tools and the
app menu of the dashboard.

- **An app is one pod**, whatever its topology setting. An action is on the whole app: a node given
  to a restart is ignored, and the restart waits for the end of the app's pod on whatever node it
  runs. The restart of one container (`rid`) is refused (501).
- **Restart** (API, dashboard): stop, wait for the end of the pod, refresh of the definition, start.
  Its end is the app's monitor state, not the pod's readiness: the pods are not listed as instances
  (`InstanceNodes`), as on OpenSVC v2, so the action can end before the new pod is ready. The MCP
  tool replaces the pod at once, on the refreshed definition, and does not write the variables.
- **Variables**: the ConfigMap and the Secret `<app>-app`, read by the pod when it starts. A refresh
  of the configuration writes both, then the annotation `replication-manager.signal18.io/maps` on the
  ConfigMap: the digest of what they were rendered from (`appMapsDigest`), the counterpart of the
  `repman-maps-` key on OpenSVC. A restart writes them, with the
  `prov-app-update-config-pre-script` and `-post-script` around, only when the annotation is not the
  digest of now. A provision writes no annotation, so the first restart after it writes them once.
  What the digest leaves out (the git clones, the S3 mounts) reaches the variables with another
  change or a provision, as on OpenSVC. The ConfigMap is read by its name: one made before the app
  takes part, and its other keys stay.
- **Routes**: one Ingress `<app>-app`, each name over https to its port on the app's Service. It names
  no class and no certificate: the cluster's default ingress class serves it with the certificate its
  controller has (cert-manager: #1146), and no DNS record is made. An Ingress is accepted without a
  controller, so it does not prove that the route answers.
- **Not on Kubernetes**: abort, clear, the reload command, the resource sensor, a port route, an S3
  mount, and the value of a variable for one agent (`NAME@agent` is not a key a ConfigMap or a Secret
  can have). The provision of an app with one of the last two fails.

#### PostgreSQL servers (engine apps)

A PostgreSQL server is an app (`app-monitor-mode` `postgres` or `rdbms`) that is also in
`db-servers-hosts`. Its actions as a database server are its app's, as on OpenSVC
(`engineApp`): there is no Deployment under the server's name and `prov-db-image` never
reaches it.

- **Pod**: the app's, plus the WAL archive mount, an init container that downloads
  `replication-manager-cli` (at most 300 s; a failure does not keep PostgreSQL down) and the
  `jobs` sidecar that runs `postgres_job.sh`. The data, `jobs` and `wal_archive` are directories
  of the app's first volume.
- **Name**: `<app>.<cluster>.svc.<domain>` with `prov-net-cni`, `<app>` without, for the server,
  its app and its jobs sidecar alike (`serverDomain`): not under `db`, the databases' Service.
  The app's Service is headless, so that this name is the pod: a restore is received by the
  sidecar on a port the Service does not list.
- **Replicated member** (streaming or logical): its first volume is on
  `prov-kube-storage-class` (empty: the cluster's default class) and, with exactly one agent in
  `prov-app-agents`, its pod runs on that node. A standalone server and any other volume use the
  default class.
- **Restart**: a plain restart (stop, start) keeps the image and the definition, and starts under
  the limits `prov-db-memory` and `prov-db-cpu-cores` give at that time. A rolling restart also
  refreshes the scripts and the definition, with the image of `prov-app-docker-img`.
- **Not as on OpenSVC**: a resize applies at the next restart, never live; the jobs script is
  renewed by a rolling restart, not by its own upgrade action, because a pod cannot restart one
  container on request with another definition; the sidecar reports no resource usage (no cgroup
  mount).
- **Known limit, the same on OpenSVC**: with the WAL archive on (`backup-binlogs`), the former primary
  may be unable to follow the new one after a switchover ("requested WAL segment has already been
  removed", then a timeline that forked before its recovery point). A rolling restart failed this way on
  both orchestrators. Validated on a real Kubernetes cluster, with PostgreSQL 17 and the archive off: a
  primary and a streaming standby. A standalone server and a logical member have unit tests only.

Cluster scope: `list` on `nodes` (node placement) and on
`storage.k8s.io/storageclasses` (the provisioning GUI); `create` on `namespaces`
when the namespace does not exist yet (a refusal is logged and tolerated when it
does). The native Pod resize additionally needs `patch` on `pods/resize` and `list`
on `apps/replicasets`.

`get` on `deployments` and `list` on `pods` were already used by rolling upgrade,
the Manifest View and the resize Pod lookup; since issue #2389 the start and
provision paths need them too, because they must see the Pods that still use the
database PVC before replacing a database. A refusal never turns into a scale-up
or a forced deletion. It fails at once with an error that names the missing
permission in these places: the Pod list of the PVC-consumer wait, the Deployment
re-read of a Start that is waiting, and the Deployment read of the Deployment-gone wait
of an unprovision. The other Deployment reads (the one that opens a Start, or a
provisioning's check of an existing Deployment) return the Kubernetes error as it came,
without that added hint, and the operation fails.

The permissions above are the contract of replication-manager's own provisioning and
lifecycle operations. The regression test `testK8SProvisionSchedulerVolumeBinding`
(`regtest/`) is not part of that contract. It calls the real unprovision and
provision (which need what the table lists) and, with the identity repman uses, also
reads the cluster itself to verify the result by identity: the old Deployment is gone,
the replacement is a new Deployment, its Pod is a new Pod owned through the new
Deployment's ReplicaSet, the PVC is Bound, and both persist. Its own reads, in the
database namespace:

| Read by the test | In the contract above? |
| --- | --- |
| `get` on `apps/deployments` (identity and deletion timestamp of the old and the new Deployment) | yes (`deployments` `get`) |
| `list` on `pods` (the old Pods, the replacement Pod) | yes (`pods` `list`) |
| `get` on `persistentvolumeclaims` (the PVC is Bound) | yes (`persistentvolumeclaims` `get`, Manifest View) |
| `get` on `pods` (the replacement Pod persists) | no: replication-manager only lists Pods |
| `get` on `apps/replicasets` (the Pod → ReplicaSet → Deployment owner chain) | no: replication-manager needs only `list` on `replicasets`, for the native Pod resize |

So a test run needs, in addition to the table, `get` on `pods` and `get` on
`apps/replicasets`. These two are requirements of the test only; the production table
above is unchanged. Of the test's reads, only the replacement-Pod lookup (`Pods.List` and
`ReplicaSets.Get`) fails at once on `Forbidden` or `Unauthorized`, with the verb and the
resource. A refusal of any other read of the test is not treated as an authorization
failure: it surfaces through that step's own failure message, which does not necessarily
name the permission (a refused `PersistentVolumeClaims.Get`, for instance, is reported as
"PVC did not bind within 90s").

The config archive itself is served by `handlerMuxServersPortConfig`
(`server/api_database.go`) via `GenerateDatabaseConfig`; only
`etc/mysql/conf.d/*.cnf` is copied in (MariaDB's `!includedir` isn't
recursive). The init container also pre-creates
`.system/{tmp,logs,repl,innodb/undo,innodb/redo,aria}` under the datadir,
mirroring OpenSVC's moduleset directory resources.

### PVC layout (#2395)

A database volume has one of two layouts. The layout is a property of the PVC, recorded when
replication-manager creates it (the annotation `replication-manager.signal18.io/pvc-layout`);
nothing is inferred from what a volume contains.

| | `service-dirs-v1` (annotation present) | legacy (no annotation) |
| --- | --- | --- |
| Created for | every PVC replication-manager creates, unless `prov-kube-pvc-layout = legacy` | every PVC that existed before the annotation, and every PVC created under `prov-kube-pvc-layout = legacy` |
| `/var/lib/mysql` | subPath `data` | the PVC root |
| `/etc/mysql` | subPath `etc/mysql`, whole, in the init, database and dbjobs containers | `/etc/mysql/conf.d` only (subPath `.system/conf.d`), init and database containers |
| `/docker-entrypoint-initdb.d` | subPath `init` | subPath `.system/init` |
| Init installer | OpenSVC's: clears `replication-manager.d/*` and `conf.d/*`, copies the archive's whole `etc/mysql` | the `conf.d/*.cnf` fragments only |
| `need-config-fetch` gate | asked for a refresh only: a volume with no usable `my.cnf` yet is always installed | asked at every start, as before |
| First install fails | the init container exits 1: no database starts without a usable `/etc/mysql` | exit 0, the database starts on what is there (unchanged) |
| Data ownership | the init container hands `/var/lib/mysql` (the `data` subPath, `.system` included) to `dbVolumeOwner()` at every start, as OpenSVC's bootstrap does after a successful configuration fetch, also when the owner is not managed | only when the owner is managed (`prov-db-volume-uid`, or a Percona Server image), as before |

`service-dirs-v1` is OpenSVC's service directory (`{name}/data`, `{name}/etc/mysql`, `{name}/init`
mounted whole into the containers, `OpenSVCGetDBContainerSection`); the `.system/` runtime directories
stay inside `data/`, where the generated configuration puts them. The archive is the one the generator
always produced (`etc/`, `init/`, `data/`), installed by the same init container logic.

**Fail closed on the first install.** `/etc/mysql` is a volume directory that hides the image's own
configuration, so a first start whose fetch failed (repman unreachable, HTTP 403, a truncated archive) is
not harmless: the server would start on compiled defaults and create new system files next to the
existing ones. After its best-effort fetch the init container therefore requires a non-empty
`/etc/mysql/my.cnf` and a `conf.d` with entries, and exits 1 otherwise; the pod stays in `Init` and
Kubernetes retries it. A later refresh that fails still finds the last installed tree and passes, so the
database starts on the last valid configuration.

**The first install does not ask `need-config-fetch`.** The route answers 500 for a server that carries the
no-config-fetch cookie (`prov-db-start-fetch-config = false`) or is ignored. On a legacy volume that only
skips the refresh; on `service-dirs-v1` it would skip the install of a volume that has no configuration yet,
and the guard would then hold the pod in `Init` with no state saying why. Nothing else populates `etc/mysql`
on Kubernetes (OpenSVC's service directory is populated by its own bootstrap), so the init container fetches
unconditionally while `/etc/mysql/my.cnf` is missing or empty, and asks the route only once a usable tree is
on the volume (`{ [ ! -s /etc/mysql/my.cnf ] || wget .../need-config-fetch; }`). With the cluster's jobs key
(`doc/implementation/security/JOB_LOGIN.md`) the gate tests the CLI instead and `replication-manager-cli job
config` asks the route itself, so the init container passes it `--force` while `my.cnf` is missing or empty
(`k8sJobsKeyInit`); a refresh asks. The legacy layout keeps the plain `job config`.

**Data ownership.** After a successful configuration fetch (which `prov-db-start-fetch-config`, true by default, makes every
start) OpenSVC's bootstrap runs `chown -R <owner> /bootstrap/data` (the owner is `dbVolumeOwner()`: `prov-db-volume-uid`,
1001:1001 for a Percona Server image, else the legacy 999:999), and the archive's `data/.system/*` directories reach the
volume owned by that call. On `service-dirs-v1` the init container does the same for `/var/lib/mysql`, which is the
`data` subPath, at every start whether or not a fetch ran: the existing selective `find ... -exec chown -h` (only entries that
differ are touched), now also when the owner is not managed, whatever the process identity (`prov-db-run-as-uid` is
independent: run-as `1234` alone leaves the data to the legacy 999:999, as on OpenSVC, and the mismatch is reported). It
runs before the guard, and a failure is a warning in the init container log, not an exit. Without it,
a non-root `prov-db-run-as-uid` (no root phase in the image entrypoint) found `.system/*` created by the init container,
root-owned, and `mysqld` aborted with `Could not open file '/var/lib/mysql/.system/logs/error.log' for error logging:
Permission denied`. The step touches nothing else: not `/etc/mysql` (which OpenSVC does not chown either: it keeps the
archive's owner and is read through its world-readable modes), not `/docker-entrypoint-initdb.d`, not the TLS files. A
legacy volume is unchanged. On a datadir with many entries the pass costs one `lstat` per entry at each start (about
2 s per million entries with warm caches, about 0.6 times the cost of OpenSVC's `chown -R` per start); the official
MariaDB and MySQL entrypoints scan the datadir in the same way when they start as root.

**Existing volumes.** A PVC that exists when a database is provisioned is read, never modified
(`k8sEnsureDatabasePVC`): no annotation means legacy and the Deployment is rendered exactly as it was
before; an annotation value this code does not know is an error. A legacy volume is not migrated and is
never reinterpreted as the new layout; moving one is an explicit operation that does not exist yet. The
Deployments already running are not touched either: only provisioning renders a Deployment, and the
update paths patch image, pull policy, resources and strategy.

**Off-switch: `prov-kube-pvc-layout`.** A cluster setting (`config.Config.ProvKubePVCLayout`, flag
`prov-kube-pvc-layout`, settings API `prov-kube-pvc-layout`, GUI "Kubernetes Database PVC Layout (new
volumes)" in the orchestrator settings), with the values `service-dirs-v1` (the default; an empty value, a
cluster configuration that predates the key, is the default too) and `legacy`. It decides the layout of a
database PVC that does not exist yet: under `legacy` the new PVC is created without the annotation, exactly
like one created before the layout existed, the Deployment is rendered for the legacy layout and the
volume is read as legacy at every later provisioning (`k8sConfiguredPVCLayout`, `k8sDatabasePVC`;
`k8sEnsureDatabasePVC` returns the layout read back from the created claim). An existing PVC keeps the
layout its annotation says whatever the setting, so changing it migrates nothing and sets no reprovision
cookie. Any other value is a configuration error: the setter (`SetProvKubePVCLayout`) refuses it and leaves
the setting, and provisioning refuses it before anything is created (log and `errorChan`). It is the
fallback for an operator hit by a defect of the new layout, short of downgrading replication-manager.

**An existing Deployment must match the volume.** When the Deployment `Create` reports `AlreadyExists`,
provisioning reads the existing Deployment and derives the layout it was rendered for from the
`/var/lib/mysql` mount of its database container (`k8sDeploymentLayoutOf`: subPath `data` is
`service-dirs-v1`, no subPath is legacy, anything else is an error). A layout that differs from the PVC's
is refused (`k8sExistingDeploymentMatchesPVCLayout`): the error names the Deployment, the PVC and both
layouts, and says what to do (unprovision the server so the Deployment is rendered again for this volume,
or restore the volume the Deployment was rendered for). Nothing is changed. Without this check a PVC deleted
and recreated under a kept legacy Deployment gets the `service-dirs-v1` annotation while the Pod writes the
datadir at the PVC root, and the next reprovision would render `data/` and initialise a new datadir beside
the real one.

The database container mounts `data` and `etc/mysql` but not `init` (it never mounted it, in either layout; the
init and dbjobs containers do). OpenSVC mounts `init` in the database container, where the image entrypoint runs
the `*.sql` and `*.sh` files of `/docker-entrypoint-initdb.d` once, when the data directory is created. The
shared configurator generates `init/galera_sst_account.sql` (the Galera SST account on MariaDB) for a cluster
with the `wsrep` tag. On Kubernetes that file is installed in the volume but is not run by the database
container. The monitor's `CheckGaleraSSTAccount` may create the account on a suitable running node (a Synced one
first), which does not establish that every Kubernetes Galera initialization or state transfer succeeds. Galera on
Kubernetes is not covered by the tests, and that fallback has not been validated there. This is unchanged by the
service-directory layout.

### Secrets, image pull policy, storage class

`MYSQL_ROOT_PASSWORD` lives in one Secret shared by the whole cluster
(`k8sClusterSecretName` = `<cluster>-secret`), referenced via
`SecretKeyRef` — never a raw `Env` value. One Secret per cluster, not per
server: every server in a topology shares the same root credential
(`RotatePasswords()` generates and applies exactly one). Retained on
unprovision, same as the PVC. Updates go through a merge `Patch`, not
`Update()` — a freshly-built object has no `resourceVersion`, and a merge
`Patch` leaves any other key on the Secret untouched.

`ProvisionRotatePasswords()` has a Kubernetes branch
(`k8sRotatePasswordsWithClient`) that patches this Secret on rotation —
without it, the live DB password would change immediately (direct SQL, no
restart involved) but the Secret would stay stale forever, breaking the
dbjobs sidecar's own auth and seeding the wrong password into any future
from-scratch reprovision. A patch failure only logs; `ProvisionRotatePasswords()`
still returns `nil` — matches the OpenSVC branch's own log-and-continue
behavior.

`prov-kube-image-force-pull` sets the DB container's `ImagePullPolicy`
(`Always`/`IfNotPresent`, `k8sImagePullPolicy`) at Deployment-build time
only — toggling it has no effect on an already-provisioned server by
itself. `K8SForceRepullDatabaseService` patches both `ImagePullPolicy` and
the pod template's `restartedAt` annotation together in one call;
`RestartDatabaseService`/`/actions/restart` routes to it for Kubernetes
instead of the generic stop/wait/start (lighter — no explicit scale-to-0
step).

Model B additionally needs the RBAC grants listed under Bootstrap above.
The current design makes no ConfigMap API calls at all — the persisted
config lives on the same PVC the ClusterRole already needs
`persistentvolumeclaims` access for.

The PVC (`k8sDatabasePVC`) takes `prov-db-disk-size` and an optional
`prov-kube-storage-class` (left `nil`, not a pointer to `""`, to use the
cluster's default StorageClass when unset). `K8SGetStorageClasses()` lists
the cluster's available StorageClasses for the provisioning GUI's dropdown.
Because `StorageClassName` is immutable on an existing PVC and the PVC is
retained forever (never auto-deleted, see "Unprovisioning" below), this
setting only ever takes effect for a server name whose PVC doesn't exist
yet — reprovisioning an existing server reuses its original PVC and
StorageClass regardless of a later config change. Proxies have the
equivalent `prov-kube-proxy-storage-class`, independent of the database
setting.

### dbjobs sidecar

A second container, `<server>-dbjobs`, runs `share/configurator/overlay/mariadb/generic/init/dbjobs_new`
(backups, optimize, config refresh, log collection) — same image as the DB
container, matching OpenSVC's own jobs container, and unconditional (no
gating flag, since OpenSVC creates its own jobs container unconditionally
too).

Guarded startup, since a server with nothing ever persisted has no
launcher script to exec:

```
if [ -f /docker-entrypoint-initdb.d/dbjobs_launcher_with_sigterm ]; then
  exec /bin/bash /docker-entrypoint-initdb.d/dbjobs_launcher_with_sigterm
else
  echo 'dbjobs_launcher_with_sigterm not found -- no config has ever been successfully persisted for this server; idling until the next pod restart' >&2
  exec sleep infinity
fi
```

It idles instead of crash-looping. The sidecar mounts the same PVC as the
DB container (`dbjobs_new.sh` does raw filesystem operations directly
against `$DATADIR`, e.g. moving restored `.ibd` files during a physical
restore) and shares its Secret. `.system/jobs` (`JOBS_DATADIR`) is
pre-created by the init container alongside the other `.system/*` paths,
as a hardcoded literal rather than a call to `s.GetJobDatadir()` (which
would violate `k8sDatabaseDeployment`'s pure-builder contract) — it matches
that function's own Kubernetes-path result unless the `nosplitpath` db-tag
is set, which isn't handled here.

**Known limitation.** `dbjobs_new.sh` streams status/log lines back to
repman over a `socat`-based channel (`send_lines_to_api`) using a
dynamically-allocated receiver port; live testing (Model A) saw "connection
refused" on that port. This is pre-existing `dbjobs_new.sh`/receiver-port
allocation machinery, not part of this feature, and needs separate
investigation. Core job functionality (DB connectivity, `.system/jobs`
cleanup) works regardless.

### Per-pod DNS (`prov-net-cni`)

The per-server `Service` (`ClusterIP`) always created resolves to a
virtual, in-cluster-only address — fine for a repman pod in the same
namespace, not for one running externally. `prov-net-cni` (the same flag
OpenSVC uses for its own domain suffix) opts into a real, routable per-pod
address instead:

- Every DB pod gets `role=db` added to its labels, plus `Hostname`/
  `Subdomain: db` on the Pod spec.
- A shared headless `Service` (`ClusterIP: None`, name `db`) selects on
  `app=repication-manager,role=db`.
- That combination makes CoreDNS publish
  `<server>.db.<namespace>.svc.<cluster-domain>` pointing at the pod's
  current real IP (`<cluster-domain>` = `prov-orchestrator-cluster`,
  falling back to `cluster.local`).

`cluster.GetDomain()`/`GetDomainHeadCluster()` (`cluster/cluster_get.go`)
build this suffix and feed `server.Host`/`server.Domain` everywhere a
server address is built, not just at provision time — each branches on its
own orchestrator explicitly, so the flag can't leak a domain meant for a
different one. With the flag off, Deployments/Services are byte-identical
to before this mechanism existed.

Proxy pods aren't part of this yet (no `role` label) — a `role=proxy`
follow-up is natural but not built.

### Manifest view

`GET /api/clusters/{cluster}/servers/{server}/service/{orchestrator}`
(`handlerMuxGetDatabaseServiceConfig`) — generalized from the old,
OpenSVC-only `service-opensvc` route into a dynamic `{orchestrator}`
segment; a mismatch against the cluster's actual orchestrator is a 400.

Unlike `GetDatabaseServiceConfig`'s locally-regenerated OpenSVC template,
`K8SGetDatabaseManifests` (`cluster/prov_k8s_manifest.go`) fetches every
section *live* from the API — Deployment, Service, PVC, and the server's
pods (same `app=repication-manager,tag=<server>` label selector
`k8sDatabaseDeployment` sets) — since PVC binding status and pod state only
exist live. Each object is marshaled to YAML with `TypeMeta` filled in and
`ManagedFields` stripped; a resource that doesn't exist yet renders as a
`# <error>` YAML comment in its own section rather than failing the whole
response. It needs `get`/`list` on `pods` for that section (see "RBAC").

Response shape is Content-Type-discriminated: OpenSVC returns raw text
(unchanged); Kubernetes returns `{deployment, service, pvc, pods}` as JSON,
each value a YAML string. The GUI's "Service Config" tab is shown only when
the cluster's orchestrator has a view to offer (`opensvc` or `kube`).

### Unprovisioning

`K8SUnprovisionDatabaseService()` requests the deletion of the Deployment
(foreground propagation) and of the Service, both idempotent via `NotFound`, then
waits until the Deployment API reports `NotFound` (`k8sWaitDeploymentGone`, 90s,
see "Single-writer safety" below): the foreground delete returns as soon as the
API accepts it and the Deployment stays, with a deletion timestamp, until its
ReplicaSets and Pods have been removed, so a reprovision that followed
immediately would find the old object still there. `NotFound` is control-plane
evidence that the old generation's objects are gone, not proof that a process has
exited or that the storage is fenced. The wait is for a deletion that has already
been requested: when it times out (or the Deployment cannot be read) the operation
returns an error, but the foreground deletion and the Service deletion stay
requested and go on by themselves, so the Deployment may still be terminating, or be
gone a moment later. Nothing more is deleted and nothing is force-deleted; the
operator retries once the Deployment is gone.
PVC and Namespace are retained — PVC deletion
would also destroy the persisted config (see "Bootstrap"), and Namespace
retention-vs-deletion semantics are an open question. The shared headless
Service, if created, is never deleted by a single server's unprovision,
since it's shared across every DB pod in the namespace.

### Start/stop/restart lifecycle

`K8SStopDatabaseService()`/`K8SStartDatabaseService()` do a real
scale-to-0/scale-to-1 cycle: Stop actually terminates the pod and detaches
the PVC (a genuine stop, not a no-op); Start always creates a fresh pod
when scaling up from 0, re-running the init container exactly like a
restart does. So Stop-then-Start ends up equivalent to a restart, just via
an explicit down step instead of a rolling replacement. Neither is
zero-downtime: single-replica Deployment, `ReadWriteOnce` PVC, no
availability guarantee either way. `ReadWriteOnce` is **not** what keeps the
old and the new pod apart (see "Single-writer safety" below): Start waits, on
its own, until no pod references the data PVC before it scales up.

- **`/actions/restart`** → `K8SForceRepullDatabaseService` (re-asserts
  `prov-kube-image-force-pull`'s current policy on every call), not the
  generic stop/wait/start.
- **`RollingRestart`** runs the same sequence as on OpenSVC, for every replica and for the
  original primary: maintenance on, `StopDatabaseService` (scales the Deployment to zero),
  `WaitDatabaseFailed` (the monitor has seen the database down), `UpgradeDatabaseDeploymentOnStart`
  (the definition refresh, run when `prov-orchestrator-deployment-upgrade-on-start` is on, which is
  the default: it patches the pod template, refuses a Deployment that is not at zero replicas, and
  keeps the running image; a failure is logged as a warning and the rolling restart goes on),
  `StartDatabaseWaitRejoin` (Start keeps the
  PVC-consumer guard, then waits for the rejoin of the returning database), then the replication
  synchronization and maintenance off. It does not use a rolling pod replacement:
  `K8SRestartDatabaseServiceWaitRejoin` and `K8SWaitRolloutComplete` are not called by it. A pod
  replaced without the monitor having seen the database Failed gives `WaitRejoin` nothing to wait for
  (it fires on the rejoin of a server that came back from Failed), and the Deployment's own readiness
  is the container started, not SQL available. With the Failed barrier the rejoin signal is the one of
  the restarted database, as on OpenSVC. When the refresh runs it applies the pull policy of the
  current `prov-kube-image-force-pull` setting and keeps the image; with
  `prov-orchestrator-deployment-upgrade-on-start` off it is skipped and the Deployment is left as it is.
- `RollingRestart` is deliberately **not** `K8SForceRepullDatabaseService`: it is triggered on a
  schedule (`scheduler-rolling-restart`) or in bulk (also backs the security-fix rolling-restart path)
  and does not change the Deployment's image reference (the refresh keeps it). When the pull policy
  is `Always` (`prov-kube-image-force-pull`) the new Pod pulls the tag again, so a mutable tag can
  resolve to a different image digest; the image reference itself changes only through the
  deployment-update path of the rolling upgrade.
- **`RollingUpgrade`/`/actions/upgrade`** → see "Rolling upgrade" below.
- **`RollingReprov`** unprovisions and reprovisions each server
  (`UnprovisionDatabaseService`, `InitDatabaseService`) rather than
  stopping/starting it, so it always picks up the current image via the full
  Deployment rebuild, and it goes through the unprovision wait and the provision
  guard like any other unprovision and provision. The `StartDatabaseWaitRejoin`
  that follows acts on a Deployment that already runs: no wait.

### Single-writer safety

The aim: a supported, repman-initiated lifecycle operation must not start a
second database process on a datadir while the previous one is still running
(issue #2389).

**`ReadWriteOnce` is not a single-Pod writer fence.** It limits how many nodes
may attach the volume, not how many Pods on one node may mount it, and the
database Pod is pinned to one node (`kubernetes.io/hostname`). Pod readiness and
Deployment status do not prove that the old database process has exited either
(the database container has no probe, and the ReplicaSet controller does not count a
Terminating Pod when it creates a replacement: a raw scale-up right after a scale-down
ran two sentinel containers together for about 8 seconds on Kubernetes v1.37).

What repman does, per operation:

- **Template rollouts** (restart, force re-pull, rolling restart, image change):
  the Deployment uses the `Recreate` strategy (`k8sDatabaseDeployment`): the
  Deployment controller waits until the old Pods have **terminated** (their
  containers have stopped and the Pod is in a terminal phase) before it creates the
  new one. It does not wait for the old Pod's API object to disappear, which can
  still exist for a moment when the new Pod is created; that is not a second
  running process. A Deployment created before the strategy was explicit is migrated by the
  patches those operations already send (`k8sRecreateStrategyPatch`:
  `type: Recreate`, `rollingUpdate: null`, in the same request, so the strategy
  change alone never touches the Pod template and starts no rollout). Whether an
  API server admits that patch on a given cluster is validated at runtime, not by
  the unit tests.
- **Scale-up and creation** (`K8SStartDatabaseService`, the stop/update/start
  cycle of a rolling upgrade, and the provisioning of a Deployment that does not
  exist yet, which starts at one replica): first wait until no Pod references
  the PVC claims of the Deployment's Pod template
  (`k8sWaitPVCConsumersGone`; the database Deployment mounts one claim, its data
  claim `<cluster>-<server>-claim`, and a Pod counts when any of its volumes
  references one of the template's claims). Every such Pod counts, whatever its
  labels, ReplicaSet, readiness or phase, Terminating ones included. A
  Deployment that already runs, or already exists, is not waited on: Start
  patches it to 1 as before and provisioning keeps its idempotent
  `AlreadyExists`. A genuine Start from zero replicas issues its scale-up patch only
  after that wait has succeeded; while it waits it only reads (Deployment, Pods). If the
  Deployment is seen to have left zero replicas meanwhile, because another operation scaled
  it up, the Start stops waiting at its next poll (within about 2s) and, at one replica,
  issues no patch of its own (see "The PVC check is not a distributed lock" below).
- **Unprovision / reprovision**: see "Unprovisioning". Provisioning refuses an
  existing Deployment that has a deletion timestamp instead of accepting it as
  success.

Each wait has one 90s deadline (`k8sLifecycleWaitTimeout`), each API request
inside it its own 5s bound. A timeout **fails closed**, and what it leaves depends on the
operation: for a Start (read-only while it waits) and for a Provision, no scale-up happens and
no database Deployment is created, see the Scale-up bullet above and the provision flow
(a provisioning may already have created its prerequisites); for an Unprovision, the deletions
were requested before the wait and go on by themselves, see "Unprovisioning". In no case
does repman force-delete anything. A stale Pod object (for instance an evicted Pod that keeps
its Failed phase) that references the PVC is named in the error and has to be removed by the
operator.

Pod listing is what lets the guards see an existing consumer of the database PVC before a
replacement. The whole namespace is listed, once per poll (2s), on purpose: a field selector
cannot filter on volumes, and a label selector would miss a Pod that does not carry
repman's labels. So `list` on `pods` and `get` on `deployments` are needed in the cluster
namespace (see "RBAC"). In the PVC-consumer wait, a refused read, or any read that cannot be
completed before the deadline, never counts as "no consumer": the Start or Provision fails
without scaling up or creating the Deployment. A permanent refusal (`Forbidden`,
`Unauthorized`) of the Pod list or of the waiting Start's Deployment re-read fails at once,
with an error that names the missing permission, not after the 90s.

**The 90s bound and the termination grace period.** The database Deployment sets no
`terminationGracePeriodSeconds`, so its Pods use the Kubernetes default of 30s, and the
kubelet kills a container that has not stopped by then: a Pod object normally disappears
within about 30s of the stop request, whatever the database shutdown does. In the real
MariaDB lifecycle validation of issue #2389 (see below), when the `dbjobs` sidecar was killed at
the end of the grace period (exit code 137) the old Pod object disappeared about 31 to 32s after
the stop request, and the Start, called about 10s after its stop, waited for the PVC consumer for
about 21 to 22s (the single-master rolling restart, and the clean phase of the image upgrade); when
the sidecar exited at once the Pod was gone within a couple of seconds and the Start did not wait
(stop then start, and the pull phase of the upgrade). A grace period raised outside
repman (for instance by editing the Deployment) can exceed the 90s bound: the operation
then fails closed, without starting another database process, and the operator can retry
once the previous Pod is gone. A longer timeout, or one derived from the Pod template's
grace period, is a possible later improvement and is not part of this change.

Where the waits run, and who waits for them:

- **Synchronous in the caller.** The API handlers for start, stop, provision,
  unprovision, cluster bootstrap and cluster unprovision call the lifecycle
  function in the HTTP request itself and return when it has finished: the
  request lasts as long as the wait (none, or about 21 to 22s when the old Pod was
  still terminating, was observed; 90s at most). `InitDatabaseService` and `UnprovisionDatabaseService` start the
  Kubernetes function in a goroutine but block on `cluster.errorChan` for its
  result. The rolling endpoint of the API (`/actions/rolling/...`) and the cron
  scheduler (`scheduler-rolling-restart`, `scheduler-rolling-reprov`) run the rolling
  operations in a goroutine; the sharding-add handler (`handlerMuxClusterShardingAdd`)
  is the exception, it calls `RollingRestart` synchronously in its HTTP request. The MCP
  start and stop tools call the lifecycle function in a goroutine. The
  single-master `RollingRestart` (stop, definition refresh, start) and
  `RollingReprov` therefore include the waits, and so do the replica and
  post-switchover restarts of `RollingRestart`, which use the same Stop and Start.
- **`provisioningMutex`** (one per cluster) is held by provision and unprovision
  operations only (`ProvisionServices`/bootstrap, `InitDatabaseService`,
  `UnprovisionDatabaseService`, the cluster-level `Unprovision`, `InitProxyService`,
  `InitAppService` and `UnprovisionProxyService`), for their whole duration, the new
  waits included. Start and Stop do not take it, and the monitoring loop never does.
- **The cluster's failover state** is set, for their whole duration and as it always
  was, by `InitDatabaseService`, `ProvisionServices` and the cluster-level
  `Unprovision` (not by the single-server `UnprovisionDatabaseService`, nor by Start
  and Stop). While it is set the monitor skips the topology refresh and detection of
  that cluster ("In Failover skip topology detection"), `MasterFailover` declines
  ("Cancel already in failover"), and the job schedulers hold back. The new waits
  lengthen that window when they wait: the provision guard waits only for a Pod that
  still references the data PVC (a stale or externally created Pod, or a deletion that
  was not waited for), never for the Pods of a Deployment whose unprovision returned
  (it did not wait in the validation runs), and then for at most 90s, after which that
  server's provisioning fails and its Deployment is not created. `InitDatabaseService`
  then clears the failover state, whatever the result. `ProvisionServices` goes on to
  `WaitDatabaseCanConn` and clears the state only when that succeeds: when it fails,
  `ProvisionServices` returns before clearing it (existing behaviour of
  `ProvisionServices`, not changed by this PR).
- **The restart-cookie path** (`/actions/restart`, `CheckRestartContainerCookies`)
  is the force re-pull: a patch, no wait.
- **Monitor tick and failover.** The MariaDB, MySQL and Percona monitoring and failover
  paths that were traced do not reach the new waits: `MasterFailover(true)` and
  `MasterFailover(false)` change the topology with SQL and call no lifecycle function
  (the trace is by reading the code and a name-based call graph, not a proof). One chain
  can reach a Kubernetes Start, for PostgreSQL streaming replication: `tickBody` takes the
  switchover signal and runs `MasterFailover(false)` synchronously, which reaches
  `postgresSwitchover`: `StopDatabaseService` on the primary, the wait for the standby's
  WAL receiver (up to 180s), the promotion, then `postgresStartServer` →
  `StartDatabaseService` of the old primary (retried for up to 3 minutes on a busy
  orchestrator), and `postgresSwitchoverRollback` → `postgresStartServer` when the promotion
  fails. That chain was already synchronous in the tick and long-running before this change;
  on Kubernetes the Start wait would add up to 90s to it, only while the previous Pod still
  references the PVC. `postgresFailover(true)` (the automatic failover) calls no lifecycle
  function, and `postgresRejoin` restarts through `RestartDatabaseService`, the force re-pull
  without a wait.
  **Status: an unconfirmed, support-limited risk.** The Kubernetes provisioner does not
  implement PostgreSQL: it renders a MariaDB/MySQL-style database Deployment (datadir, init
  container, jobs sidecar), and the PostgreSQL service definitions are OpenSVC's. Nothing
  rejects a PostgreSQL cluster configured with `prov-orchestrator = kube`, and nothing about
  that combination has been validated. No degradation of monitoring, and no effect on automatic
  failover, was observed or demonstrated for it; this section does not claim one.

Cost: `Recreate` means downtime for every template rollout (the old Pod's
graceful stop, then the new Pod's start); it does not guarantee data durability
or a successful recovery after a forced termination (the default grace period is
30s, a longer shutdown ends in a SIGKILL and crash recovery).

Outside this guarantee: a Pod deleted or a Deployment changed by someone else
(a Deployment deleted without foreground propagation, a Pod force-deleted while its
kubelet is unreachable: the object is gone, the process may still run), a
ReplicaSet replacement outside the normal Deployment upgrade path, a node
partition or an unreachable kubelet (a Pod stays Terminating and its process may
still run), and storage fencing. The PVC check is not a distributed lock: it
reads, then acts, and nothing serialises two Starts. Two overlapping Starts of a stopped
database can both read replicas 0 and both pass the check when no Pod exists yet, which is
harmless (the patch to one replica is idempotent and only one Pod is created). A Start that
is still waiting when another Start scales the Deployment up would find that Start's own Pod
holding the PVC and wait for it until its deadline, so before each poll after the first it
reads the Deployment again (`k8sWaitPVCConsumersGoneUnless`): no longer at zero replicas
means the scale-up is no longer its to make, and it returns without a second patch. It has
written nothing, so it did not scale up past a Pod it could see holding the claim; a Deployment found at
more than one replica is brought back to one, as on any Deployment that already runs. The
same holds when someone other than a guarded Start scaled the Deployment up while an old Pod
still held the claim: this Start writes nothing, and what that other actor did is outside
the guarantee. A scale-up undone before the next poll (a Stop) does not release the wait.
A re-read that fails never counts as a scale-up: it is retried until the deadline and
nothing is scaled meanwhile; a permanent refusal fails at once, naming the missing `get` on
`deployments`.

The PVC-consumer guard is deliberately stricter than `Recreate`: it waits until the
Pod objects that reference the claim are gone, not only terminated.

These guarantees rest on Kubernetes behaviour that the unit tests do not exercise.
For issue #2389 it was observed on Kubernetes v1.37 with a non-database sentinel
Deployment: the API server admits the strategy migration patch (and refuses it
without the explicit `rollingUpdate: null`); `RollingUpdate` ran the old and the new
container together for several seconds while `Recreate` never did; the guarded
Start scaled up only after the old Pod object was gone; a Pod held Terminating made
a Start fail at the 90s bound with nothing scaled up, and an unprovision fail at the
bound after its deletion requests had been issued, with nothing force-deleted and no
further deletion requested; and an orphan Pod holding the claim made provisioning fail
closed.

It was then validated with a real MariaDB server through the replication-manager API
(one server, a 2Gi PVC, `local-path` storage, MariaDB 11.8): provisioning, stop then start,
the single-master rolling restart, a Deployment moved back to `RollingUpdate` and returned
to `Recreate` by the force re-pull, the image upgrade 11.8.8 to 11.8.9, unprovision, and
reprovisioning on the retained PVC. The data (row count and table checksum) was unchanged after
every step and, from the kubelet timestamps, the new database container started 5 to 46s after the
previous Pod's containers had finished. Not covered by that validation: replication and
switchover, the multi-server rolling operations, the replica restart path
(`K8SRestartDatabaseService`), other engines and Kubernetes versions, other storage
classes, and a grace period above the default.

Overlapping Starts were also exercised in a real cluster, with the old Pod made slow to stop by a
`preStop` hook: two Starts issued one second apart while it was still terminating both wait for
it, the first scales the Deployment up, and the second returns successfully at its next poll, with
no second patch (the client log of that run shows a single scale-up request). The implementation
without the guard returns at once and starts the new database container while the old one is still
running; the new `mariadbd` then waits on the Aria control file lock held by the old one. The
guard exists to prevent exactly that.

The rolling restart and the end of provisioning that follow OpenSVC (see "Start/stop/restart
lifecycle") were validated in a real cluster (Kubernetes v1.37, `local-path` storage) on the
production code of commit `3029ba39e`. A fresh two-server MariaDB 11.8.9 provisioning through the API
returned after about 39s: `WaitDatabaseStart` was reached after about 22s and 24s,
`WaitDatabaseCanConn` succeeded, replication was bootstrapped and caught up with equal GTID. A
rolling restart of a fresh two-server MySQL 8.4.11 cluster through the API ran the shared sequence
on the replica and on the original primary: the monitor saw each server `Failed` (after about 10s
and 29s), each rejoined, and the original primary was the primary again at the end. The final
state was read from the databases, not from the end of the rolling operation (the last switchover is
signalled and runs asynchronously): replication threads running, executed GTID sets equal, and the
2000-row fixture and its table checksums unchanged. From the kubelet timestamps the new database
container started 13s (replica) and 33s (primary) after the previous one had finished, with no
overlap, and the Deployment and PVC identities were unchanged. Limits of these runs: one run, one
engine each, and not the multi-product Docker matrix; the previous Pod was already gone when each
Start ran, so the PVC-consumer wait was not exercised; the database processes were not sampled on the
node; the database containers ran without resource requests or limits
(`prov-db-docker-run-args-limit` off), so the memory-limit reconciliation of the definition refresh
was not exercised; and the refresh changed nothing observable in the Deployment (same image, same
pull policy, strategy already `Recreate`).

### Rolling upgrade (image update)

`UpdateDatabaseServiceConfig` (`cluster/prov.go`) has a Kubernetes branch,
`K8SUpdateDatabaseServiceConfig` (`k8sUpdateDatabaseServiceConfigWithClient`),
alongside the pre-existing OpenSVC one. It fetches the live Deployment and
patches `prov-db-docker-img` onto the main DB container and, if present,
the `<name>-dbjobs` sidecar — driven by `forcePull`: `true` sets
`PullAlways` unconditionally (the pull phase), `false` restores the
steady-state `k8sImagePullPolicy` (clean phase). Only container names
already present on the live Deployment are patched — a strategic merge
patch treats `containers` as merge-by-name, so patching an absent name
would otherwise silently create a new, incomplete container (missing
command, volume mounts, env). The main DB container is required and its
absence is a hard error; an older Deployment provisioned before the dbjobs
sidecar existed is patched on just the main container.

OpenSVC and Kubernetes need **opposite ordering** around this call, because
their config models behave differently once written: OpenSVC's is inert
until the container's next start, so the config can be pushed before the
stop and picked up by the following start. Kubernetes' Deployment patch is
instead something the controller can act on right away — patching it while
the pod is still live would race the controller's own rollout against the
explicit stop. `rollingUpgradeStopUpdateStart` (`cluster/cluster_roll.go`)
branches on orchestrator to place the patch after `WaitDatabaseFailed` and
before `StartDatabaseWaitRejoin` for Kubernetes, and before the stop for
everything else — so on Kubernetes the Deployment is always patched while
scaled to 0.

`k8sUpdateDatabaseServiceConfigWithClient` itself refuses to patch unless
`Replicas` is genuinely `0` (nil or non-zero both refused — `nil` is
apps/v1's own "default to 1", not "unset, assume safe"), independent of
whatever the caller already guarantees.

A failed patch's fatality depends on which phase, keyed off `forcePull`:
in the **pull** phase the patch *is* the image change, so a failure aborts
the whole upgrade (unwinding maintenance) rather than proceeding to start
the server back up on the unchanged image while reporting success. In the
**clean** phase the server was already upgraded by the preceding pull
phase, so a failure there is cleanup drift, not an upgrade failure — logged
as a warning and the server is started anyway. OpenSVC keeps its
pre-existing best-effort, log-only behavior in both phases, since its push
runs before the stop.

Deliberately **not** reusing `K8SForceRepullDatabaseService` for any of
this: that function backs plain restarts and does not change the Deployment's
image reference (it patches the pull policy and the restart annotation), so the
image-reference change stays isolated to `UpdateDatabaseServiceConfig`. A
re-pull of a mutable tag can still resolve to a different image digest.

`UpgradeDatabaseService`'s single-server `/actions/upgrade` path
(`server/api_database.go`) reuses `rollingUpgradeStopUpdateStart` directly
for the same two-phase pull-then-clean cycle `RollingUpgrade` runs per
node, so a single-server upgrade gets identical Kubernetes-safe ordering
and image-patch behavior — live-verified against a real `kind` cluster (a
replica's Deployment observed cycling `imagePullPolicy`
`IfNotPresent → Always → IfNotPresent` across the two phases, pod healthy
and replication resumed afterward). The handler's own SQL preamble (`SET
GLOBAL innodb_fast_shutdown = 0` / `SHUTDOWN WAIT FOR ALL SLAVES`) is
OnPremise-only — its ssh upgrade script doesn't run that SQL itself, while
the container-orchestrator path already gets it for free from
`StopDatabaseServiceClean` (the pull phase's stop step).

## Proxy provisioning

### Provision flow (`K8SProvisionProxyService`)

Creates a Deployment + Service, both type-aware via `k8sProxyImage()`/
`k8sProxyContainerPorts()`/`k8sProxyServicePorts()` switching on
`prx.GetType()`. **ProxySQL (`config.ConstProxySqlproxy`), HAProxy
(`config.ConstProxyHaproxy`), and MaxScale (`config.ConstProxyMaxscale`) are
implemented** (`k8sSupportedProxyTypes`). Every other family — Sphinx,
ShardProxy, external, janitor, MyProxy — gets an explicit error before any
API call, instead of silently deploying as
`ProvProxProxysqlImg`/`ProvProxHaproxyImg`/`ProvProxMaxscaleImg` under its
own name (which would look provisioned while running the wrong software
entirely).

- **ProxySQL** exposes two ports on both the container and the Service:
  `admin` (`prx.GetPort()`) and `sql` (`prx.GetWritePort()`).
- **HAProxy** exposes four: `admin` (`HaproxyAPIPort`, the Runtime
  API/stats socket), `write` (`HaproxyWritePort`), `read`
  (`HaproxyReadPort`), and `stat` (`HaproxyStatPort` — not on the
  `DatabaseProxy` interface, so read straight off cluster config, same as
  the generated `haproxy.cfg`'s own `listen stats` block).
- **MaxScale** exposes `admin`, `write`, `rw-split`, `binlog`, and an
  optional `maxinfo` — see "MaxScale" below.

The Deployment name and selector are unique per proxy
(`<cluster>-<proxy>-deployment`, label `tag: <proxy>`), and the PVC name
(`k8sProxyPVCName`) follows the same `<cluster>-<proxy>-claim` shape. The
Service is named after the proxy itself (`k8sProxyServiceName()` =
`prx.GetName()`, not the Deployment's prefixed form) — required for
`prov-net-cni`'s `<proxy>.<namespace>.svc.<cluster-domain>` DNS (baked into
`NewProxySQLProxy`/`NewHaproxyProxy`) to actually resolve.

Because it's used unchanged as a Service name, `prx.GetName()` (the raw
`haproxy-servers`/`proxysql-servers` entry) is held to Kubernetes' actual
Service constraint — a single RFC 1035 label (lowercase alphanumeric or
`-`, starting with a letter, no dots) — which is *stricter* than the RFC
1123 subdomain the Deployment/PVC names accept (dots allowed). This never
applied to proxies before this PR: provisioning only ever built a
Deployment (no Service), and the DB side's equivalent
(`k8sHeadlessServiceName`) is a constant, not derived from a per-server
host string. A literal IP address or dotted hostname — a normal,
pre-existing config on non-Kubernetes orchestrators — is invalid here.
`k8sProxyServiceNameErrs` (`validation.IsDNS1035Label`) checks this up
front in `k8sProvisionProxyServiceWithClient`, before any `Create()` call,
failing with an explicit error (`ERR00110`, `config/error.go`) instead of
leaving a Deployment/PVC provisioned with no Service after an opaque
Kubernetes API validation error. The name can only be validated, not
silently sanitized to something DNS-1035-safe: `k8sProxyServiceName` must
equal `prx.GetName()` unchanged for the `prov-net-cni` DNS host derivation
above to resolve, so sanitizing it here would just move the mismatch
somewhere harder to see.

All three names key on proxy *name* alone, never type — so "unique per
proxy" only holds if names are unique across the whole cluster regardless
of type. Two different-type proxies sharing a name but configured with
distinct write ports is a normal, valid setup (e.g. HAProxy and ProxySQL
colocated on the same host, necessarily on different write ports to
coexist at all), so `AddProxy` (`cluster/cluster.go`) deliberately does
*not* reject it — it has no orchestrator context to know whether that pair
is actually going to collide downstream, and on Localhost/OnPremise it
never does (`SetDataDir`, `cluster/prx_set.go`, keys a proxy's working
directory on `Host + "_" + Port` — the *admin* port, which differs by
default across types — not `Name` alone).

On Kubernetes it does collide, so the guard lives at the provisioning
layer instead: `k8sProxyNameOwnedByDifferentType`
(`cluster/prov_k8s_prx.go`) checks, before `k8sProvisionProxyServiceWithClient`
touches anything, whether the Deployment, Service, *or* PVC this proxy's
name maps to already exists with a different `proxy-type` label (set on
all three objects — Deployment, Service, PVC — for exactly this check). All
three are checked, not just Deployment/Service: a proxy's PVC is
deliberately retained on unprovision (see "Persistent storage" above), so
provision-A / unprovision-A / provision-B-under-the-same-name leaves no
Deployment or Service behind to catch the collision — only the orphaned
PVC's label still proves the name was already used. If any of the three
collide, provisioning fails with an explicit error (`ERR00109`,
`config/error.go`) instead of the second proxy's `Create()` calls coming
back `AlreadyExists` and being treated as an idempotent success, which
would otherwise leave it silently either with no running Pod (Deployment/
Service case) or running against the previous proxy type's leftover data
(PVC case). A Get() failure other than `NotFound` (RBAC, a transient API
error) is also a hard error here, not a silent "assume no collision". The
error names which object kind collided (`k8sProxyNameCollision.ObjectKind`)
and gives kind-specific recovery advice (`RecoveryHint`): unprovision the
live proxy for a Deployment/Service collision, or the exact
`kubectl delete pvc` command for a PVC-only one.

A retained-PVC collision has no automatic recovery today: the recovery
advice above (`kubectl delete pvc`) is a manual step, deliberately -- both
PVC deletion and the collision it's resolving are destructive/one-way
enough that this scope stops at detecting and reporting it clearly, not at
adding a delete path of its own.

Detection is label-only: a Deployment/Service/PVC that exists with the
colliding name but no `proxy-type` label passes through undetected. This
per-proxy naming scheme has no earlier history that shipped without the
label, so there's no real upgrade path with pre-existing unlabeled objects
today — the only way to hit this is an operator-created object with a
colliding name outside repman. Deliberately not inferring ownership from
anything else (e.g. container image) as a fallback: an image is expected to
legitimately change across a same-type reprovision (a version bump), so
comparing it would produce false-positive collisions on an ordinary
upgrade — worse than the gap it would close.

OpenSVC has the identical name-only keying in its own proxy service path
(`cluster.Name+"/svc/"+pri.GetName()`,
`OpenSVCProvisionProxyService`/`prov_opensvc_prx.go`) but no equivalent
guard yet — see "Known limitations".

`k8sProvisionProxyServiceWithClient` ensures the Namespace itself
(`k8sEnsureNamespace`, same best-effort/idempotent call the DB path uses)
rather than assuming DB provisioning already created it — a proxy can be
provisioned directly (`handlerMuxProxyProvision`,
`server/api_proxy.go`) with no DB ever provisioned in that
cluster/namespace. Matches `OpenSVCProvisionProxyService`
(`prov_opensvc_prx.go`), which never assumes DB provisioning ran either —
it creates its own service and maps unconditionally.

**Ordering**: name validation and the read-only collision/legacy-Deployment
checks run first, then the pure `k8sProxyDeployment` builder, and only then
`k8sEnsureNamespace` and any `Create()` call. The builder is where a
proxy-type-specific configuration error surfaces — currently MaxScale's
pinloki-without-REST combination (`k8sProxyPortSpecs`) — so an invalid
configuration is rejected before any Namespace, PVC, Deployment, or Service
gets created, rather than leaving a half-provisioned proxy behind.

`K8SUnprovisionProxyService()` deletes the Deployment and Service
independently (a Service delete failure doesn't stop the Deployment delete
from being attempted), idempotent via `NotFound` for each. The PVC is
deliberately **not** deleted — same retention rationale as the database
PVC.

### Persistent storage & config bootstrap

All three proxy types get a PVC (`k8sProxyPVC()`, `<cluster>-<proxy>-claim` via
`k8sProxyPVCName()`, sized from `prov-proxy-disk-size` (same rule as the database PVC, step 3), same StorageClass
handling as the database PVC) and an init container
(`k8sProxyFetchConfigCmds()`) that fetches and applies the config tarball
on every start — same HTTPS/HTTP-fallback, bounded `wget -T 8` calls, and
`need-config-fetch`-gated mechanics as the database bootstrap, plus the
same `prov-proxy-start-fetch-config` cookie wiring
(`Proxy.CheckNeedConfigFetch()`) `prov-db-start-fetch-config` already has.
Targets `prx.GetHost()`/`prx.GetPort()`, not `GetName()`, because the
server-side handlers resolve the target via `GetProxyFromURL()`, which
matches on exactly that pair. `GetProxyConfig()`/`GenerateProxyConfig()`
were already wired for every orchestrator (OpenSVC included) and needed no
changes to serve this.

- **ProxySQL**: the PVC is mounted three times — the full volume at
  `/var/lib/proxysql` (matching `GetConfigDatadir()`'s own resolution, so
  the generated `proxysql.cnf`'s `datadir=` line agrees with where it's
  mounted), a `subPath` at `/etc/proxysql` (`.system/etc-proxysql`), and a
  third at `/etc/ssl` (`.system/etc-ssl-proxysql`). The third mount exists
  because the generated `proxysql.cnf` expects its p2s certs
  (`ssl_p2s_cert`/`key`/`ca`) at `/etc/ssl/*.pem`
  (`GetConfigConfigdir()` resolves `CONFDIR` to bare `/etc` on Kubernetes),
  but the fetched tarball stages them at `etc/proxysql/ssl/*.pem` — the
  init container's `applyConfig` step copies between the two (a no-op when
  `have_ssl` is off). Main container command is set explicitly:
  `proxysql --initial -f -c /etc/proxysql/proxysql.cnf` — `--initial`
  re-derives ProxySQL's on-disk SQLite admin database from `proxysql.cnf`
  on every start, so a stale `proxysql.db` from a previous boot never wins
  over a freshly-fetched config.
- **HAProxy**: the PVC is mounted once, at `/usr/local/etc/haproxy`
  (`.system/etc-haproxy`) — the path the `haproxytech/haproxy-alpine`
  image's default entrypoint reads `haproxy.cfg` from. No second SSL mount
  needed: `GenerateProxyConfig` stages HAProxy's certs under
  `etc/haproxy/ssl/` inside that same tree.
  `k8sHaproxyBootstrapCommand()` copies the whole fetched `etc/haproxy/`
  tree plus `init/checkmaster`/`init/checkslave` (`chmod +x`'d) into the
  mount.
- **MaxScale**: see "MaxScale" below — its mount layout, config selection,
  and startup commands are distinct enough from ProxySQL/HAProxy to warrant
  their own section.

If `api-credentials-secure-config` is enabled, the auth header is ensured
on the cluster's shared Secret before the PVC is created, exactly as on
the database side — never a raw value baked into the Deployment spec.

Persistent storage and bootstrap apply to every type in
`k8sProxyTypeHasPersistentStorage()` (today: ProxySQL, HAProxy, and
MaxScale) — a future proxy family needs its own mount layout, command, and
bootstrap logic added explicitly, not an assumption that any existing
type's applies unchanged.

### MaxScale

Ports, config selection, persistence, and startup all derive from the same
two independent settings OpenSVC's own MaxScale provisioning
(`cluster/prov_opensvc_maxscale.go`) already keys on:

- `maxscale-mode` (`legacy`/`pinloki`/`auto`) — which generated config
  syntax to use (`Cluster.MaxscaleUsesPinloki()`, `cluster/prx_maxscale.go`).
  `auto` parses the tag on `prov-proxy-docker-maxscale-img`, isolating the
  last `/`-segment before splitting on `:` so a registry port (e.g.
  `myregistry:5000/mariadb/maxscale`) is never mistaken for a version tag;
  an unparseable tag falls back to legacy, same as the explicit `legacy`
  setting.
- `maxscale-rest-api` — REST API (`MxsRestPort`, default `8989`) vs the
  legacy MaxAdmin TCP protocol (`MxsPort`, default `6603`). Independent of
  `maxscale-mode`: a pre-2.2 MaxScale predates REST entirely, regardless of
  config syntax.

**Admin port** (`k8sProxyPortSpecs`, the MaxScale branch): REST enabled uses
`MxsRestPort` unconditionally; REST disabled parses `prx.GetPort()`
(`strconv.Atoi`, an explicit error on an unparseable value, never a silent
port `0`).

**Invalid combination — pinloki requires REST.** A pinloki config
(`maxscale-pinloki.cnf`, the `share/opensvc/moduleset_mariadb.svc.mrm.proxy.json`
variant with `[mysql-monitor]`/`[rw-split-router]`/etc.) never generates a
`[CLI]`/MaxAdmin listener — that router only exists in the legacy config
variant. So `maxscale-mode=pinloki` (or `auto` resolving to pinloki) combined
with `maxscale-rest-api=false` is rejected by `k8sProxyPortSpecs` with an
explicit error before any Kubernetes object is created (see "Ordering"
above) — the alternative would be a Service exposing an `admin` port nothing
inside the container is listening on. Explicit `legacy` mode with REST
disabled remains fully supported.

**Routing ports** are unconditional, regardless of mode: `write`
(`prx.GetWritePort()`, `MxsWritePort`), `rw-split`
(`prx.GetReadWritePort()`, `MxsReadWritePort`), and `binlog`
(`MxsBinlogPort`) — the binlogrouter service is generated in every config
variant regardless of `maxscale-binlog` (`MxsBinlogOn`). **No `read` port is
exposed**: neither the legacy nor the pinloki config generates a listener
for `MxsReadPort` (only `Read-Write-Connection-Router`/`rw-split-router`
listens for reads, alongside the master-only write router).

**`maxinfo`** is exposed only when `maxscale-get-info-method=maxinfo` *and*
the resolved mode is legacy — pinloki dropped the `maxinfo` HTTP plugin
entirely (2.5+), so requesting it under pinloki is **not** a provisioning
failure: the port is silently omitted while `admin`/`write`/`rw-split`/
`binlog` and REST monitoring are unaffected. This mirrors
`MaxscaleProxy.MaxscaleUsesMaxinfo()`'s runtime behavior (which additionally
raises `WARN0211`) without reproducing its side effect — `k8sProxyPortSpecs`
is a pure builder and checks `MxsGetInfoMethod == "maxinfo" &&
!cluster.MaxscaleUsesPinloki()` directly instead of calling that method.

**Persistent storage**: the PVC is mounted twice — a `subPath` at
`/etc/maxscale-persist` (`k8sMaxscaleConfPersistDir`,
`.system/etc-maxscale-cnf`) and another at `/var/cache/maxscale`
(`.system/var-cache-maxscale`, always mounted since the binlogrouter service
is always generated). Unlike ProxySQL/HAProxy, the persisted config is
**not** mounted directly onto `/etc/maxscale.cnf` — a `subPath` mount onto a
single not-yet-existing file fails on kubelet ("not a directory"), the same
limitation HAProxy's `checkmaster`/`checkslave` hit. Instead the persisted
directory is mounted, and the container's startup command copies the
selected file over `/etc/maxscale.cnf` before starting MaxScale.

**Bootstrap** (`k8sMaxscaleBootstrapCommand`) reuses
`k8sProxyFetchConfigCmds` (same HTTP/HTTPS selection, `need-config-fetch`
gate, bounded `wget -T 8`, `SecretKeyRef`-sourced `Authorization` header) and
selects the source file by `cluster.MaxscaleUsesPinloki()`:
`etc/maxscale/maxscale.cnf` (legacy) or `etc/maxscale/maxscale-pinloki.cnf`
(pinloki) — the same two files OpenSVC's
`OpenSVCGetMaxscaleContainerSection` selects between. No SSL copy step: no
generated `maxscale.cnf`/`maxscale-pinloki.cnf` variant references the
`ssl/*.pem` files `GenerateProxyConfig` stages for every proxy family, so
mounting/copying them here would be dead weight.

**Atomic replacement, last-known-good preservation.** The fetched file is
first copied to `/etc/maxscale-persist/maxscale.cnf.tmp`, and only a
*successful* copy is followed by `mv -f` onto the real
`/etc/maxscale-persist/maxscale.cnf` (same directory, so the rename is
atomic):

```
if cp /tmp/cfg/etc/maxscale/<selected-file> /etc/maxscale-persist/maxscale.cnf.tmp; then
  mv -f /etc/maxscale-persist/maxscale.cnf.tmp /etc/maxscale-persist/maxscale.cnf
fi
```

nested inside the same `need-config-fetch` → `wget` → `tar xzf` →
file-exists gate every other bootstrap step uses. A failure at any stage —
`need-config-fetch` says no, the remote fetch fails, the tarball doesn't
extract, the selected file is absent from it, or the `cp` itself fails —
leaves the previously persisted `maxscale.cnf` completely untouched, and a
partially-written `.tmp` file is never mistaken for the active config (the
`mv` only ever promotes a fully-written one).

**Startup** (`k8sMaxscaleContainerSpec`) both copies the persisted config to
`/etc/maxscale.cnf` first, then diverges by mode:

- **Legacy**: `cp ...; exec /usr/bin/docker-entrypoint.sh /bin/sh -c
  "maxscale-start && monit -I"` — the image's own normal entrypoint path,
  unchanged.
- **Pinloki**:
  ```
  cp ...;
  rm -f /var/run/*.pid;
  chown -R maxscale:maxscale /var/lib/maxscale;
  trap '/usr/bin/monit unmonitor all; /usr/bin/maxscale-stop; /usr/bin/monit quit' TERM;
  maxscale-start && monit -I &
  wait
  ```
  No `exec`: the shell must stay alive as PID 1 so a Kubernetes `TERM`
  reaches the trap and shuts MaxScale down gracefully through `monit`
  instead of killing it out from under a supervised process.

**The pinloki `rsyslogd` workaround** is deliberately *not* reproduced here.
It was a live-confirmed bug in `mariadb/maxscale:23.08`'s own entrypoint (a
bare `rsyslogd` call never daemonizes, hanging startup before
`maxscale-start` ever runs) — harmless to skip since MaxScale logs via
`maxlog`, not syslog, but specific to that entrypoint rather than something
this code needs to invoke itself. Nothing in `k8sMaxscaleContainerSpec`
calls `rsyslogd` in either mode.

**Retained PVC**: unprovisioning a MaxScale proxy deletes only the
Deployment and Service — the PVC (persisted config and
`/var/cache/maxscale`) is retained, identical to ProxySQL and HAProxy.

### HAProxy mode split

Four documented modes (`docs.signal18.io`, "Routing / HAProxy"): `standby`,
`runtimeapi` (default), `externalcheck`, `dataplaneapi`.

- **`runtimeapi`**: no container command override. The image's own
  entrypoint runs `haproxy -W -db -f /usr/local/etc/haproxy/haproxy.cfg`,
  exactly the file the init container populates.
- **`externalcheck`**: needs an explicit `container.Command`, for two
  reasons. First, `haproxy_check.cfg`'s external-check backends hard-code
  `/usr/bin/checkmaster`/`checkslave` (matching OpenSVC's own individual
  bind mounts), and Kubernetes has no safe equivalent of a single-file
  mount onto a path that doesn't already exist in the image — so the
  command copies the two scripts (already persisted alongside
  `haproxy.cfg`) into `/usr/bin` before exec'ing haproxy:
  ```
  cp /usr/local/etc/haproxy/checkmaster /usr/bin/checkmaster 2>/dev/null;
  cp /usr/local/etc/haproxy/checkslave /usr/bin/checkslave 2>/dev/null;
  chmod +x /usr/bin/checkmaster /usr/bin/checkslave 2>/dev/null;
  exec haproxy -W -db -f /usr/local/etc/haproxy/haproxy_check.cfg
  ```
  Second, `-W -db` is required explicitly: `haproxy_check.cfg`'s `global`
  section sets `daemon`, and without `-db` haproxy forks into the
  background — the exec'd foreground process (this container's PID 1)
  exits `0` immediately, which Kubernetes reports as a successful
  completion and restarts in a loop with no error logged.
- **`standby`** never reaches `k8sProxyDeployment()` at all. It's always a
  repman-local HAProxy process, started/reloaded via a local PID
  (`HaproxyProxy.Init()`), regardless of which orchestrator the cluster's
  *databases* are provisioned under — "the database might be provisioned
  anywhere, but standby HAProxy needs to be locally set by PID" is the
  explicit design call. `Init()`'s render+reload gate is
  `HaproxyMode != "standby"` (mode only, not orchestrator), and
  `proxyServiceOrchestrator()` (`cluster/prov.go`) overrides every
  proxy-service dispatch (`Start`/`Stop`/`(Un)ProvisionProxyService`) to
  route an HAProxy proxy in standby mode to the `Localhost*` handlers even
  under Kubernetes/OpenSVC — a database-only override, so ProxySQL and
  every non-standby combination keep following the cluster's own
  orchestrator unchanged.

  One consequence: `NewHaproxyProxy()`'s CNI DNS rewrite (needed for
  `runtimeapi`/`externalcheck`, which genuinely run as a separate,
  network-reachable resource) is skipped whenever `HaproxyMode ==
  "standby"` — `Init()` renders `prx.Host` into a local `stats socket
  ipv4@{{.Host}}:{{.ApiPort}}` bind, and a local HAProxy process can't bind
  a Kubernetes Service DNS name. `prx.Host` stays whatever
  locally-reachable address `haproxy-servers` configured (`127.0.0.1` by
  default).

**`Refresh()` only mutates HAProxy state in `runtimeapi` mode.** Per the
documented mode definitions, `standby` propagates a topology change
exclusively via a full config regeneration + reload (`Init()`/`Failover()`/
`setReadBackendMaintenance()`), and `externalcheck` propagates nothing at
all after provisioning (`checkmaster`/`checkslave` poll repman's HTTP
handlers directly) — so neither should ever have `Refresh()` issue a
Runtime API write. Both the per-row write-backend loop and the "no leader
resolved yet" fallback are gated on `HaproxyMode == "runtimeapi"`; the same
gate correctly covers `standby` too (its own write backend, via `Init()`,
holds only the current leader named by `server.Id` — a different shape
again from `externalcheck`'s positional list, but equally not
`runtimeapi`'s `leader`-alias convention).

The **read**-backend side of `Refresh()` (the `stateSlaveErr` drain, the
staging/`SetReady`/`SetDrain` calls) is pre-existing code that was never
gated to `runtimeapi` mode this same way — by the same mode definitions, it
shouldn't run for `standby`/`externalcheck` either, but that's a separate,
larger change not made here (see "Known limitations").

OpenSVC's own HAProxy provisioning (`OpenSVCGetHaproxyContainerSection`,
`prov_opensvc_haproxy.go`) fetches and applies the identical
`GenerateProxyConfig` tarball, so `externalcheck`'s "list everyone, let
checkmaster/checkslave filter" write-backend design is shared with
Kubernetes, not a Kubernetes-specific shortcut. `standby` never reaches
this tarball-based path on either orchestrator — it's routed to the
Localhost handlers instead, and its write backend comes entirely from
`Init()`'s own render/reload path, which adds the current leader to the
write backend too (by `server.Id`, delete-then-add each pass), not just to
the read backend.

`NewHaproxyProxy()` doesn't branch on `conf.ClusterHead` the way
`NewProxySQLProxy()` does. Not Kubernetes-specific: the
`if conf.ProvNetCNI && conf.HaproxyMode != "standby"` block this lives in
has no orchestrator guard at all, so the gap is identical on OpenSVC
(`prov-net-cni` is a real OpenSVC feature too — see `OpenSVCGetNetSection`'s
own `ProvNetCNI` branch). Checked this repo's example configs, the live
`kind` environment, and this host's other local OpenSVC-orchestrated
repman configs for a live `cluster-head` + `haproxy` + `prov-net-cni`
combination that would actually exercise this branch — found none. Left as
a documented follow-up rather than fixed speculatively; revisit if that
combination becomes a real requirement on either orchestrator.

### Legacy deployment name

Clusters provisioned before per-proxy naming existed share a single
`<cluster>-deployment` with selector `app: repication-manager` only (no
`tag`). That selector label-matches new per-proxy Deployments' pods too
(Kubernetes selector matching only requires the specified labels to be
present), so a lingering legacy Deployment isn't fully inert once new ones
exist. It's not automatically deleted — a single proxy's provision/
unprovision call has no way to prove the legacy Deployment belongs to it
rather than a different, not-yet-migrated proxy in the same cluster — so
both `K8SProvisionProxyService()` and `K8SUnprovisionProxyService()` call
`k8sWarnIfLegacyProxyDeploymentExists()`, a read-only check that logs a
warning. An operator should delete it manually once every proxy in a
cluster has been reprovisioned under the new naming.

### Start/stop

`K8SStopProxyService()`/`K8SStartProxyService()` do the same
scale-to-0/scale-to-1 cycle as the database lifecycle, against the
per-proxy Deployment. Both patches are idempotent no-ops at the target
replica count already, and both operate purely by name — never
auto-provisioning a missing Deployment, never touching the legacy shared
one. This phase intentionally stops at replica scaling: no proxy Service
exposure change, no rollout-wait/restart helper, and the API handlers still
discard the returned error (see "Idempotency and error propagation").

## Node discovery

`K8SGetNodes()` propagates a `List()` failure and never indexes
`Status.Addresses[0]` unguarded. `Agent.HostName` is the node's API object
name (`node.Name`), used to match operator-supplied `prov-db-agents`
entries.

Node pinning uses a `NodeSelector` on `kubernetes.io/hostname`, not
`Spec.NodeName`: `NodeName` bypasses the scheduler entirely, and
`WaitForFirstConsumer` volume binding — the default mode for most dynamic
provisioners, including `kind`'s local-path-provisioner and typical cloud
CSI drivers — only runs during scheduling. With `NodeName`, a PVC stays
`Pending` indefinitely and the pod never leaves `Init:0/1`; with
`NodeSelector`, the pod schedules normally and the PVC binds.

`node.Name` isn't guaranteed to equal the node's `kubernetes.io/hostname`
label value, so `k8sNodesFromClient()` captures each node's label during
the same `list` call `K8SGetNodes` already needs, caching it by
`node.Name`; `k8sHostnameLabel()` reads that cache when building the
Deployment's `NodeSelector`, falling back to `node.Name` if the label was
empty or the node was never seen.

Because pinning now goes through the scheduler, the target node must be
schedulable under normal predicates — a taint without a matching toleration
now blocks provisioning where a raw `NodeName` assignment previously
wouldn't have. No tolerations are added; nodes listed in `prov-db-agents`
are assumed schedulable.

## Idempotency and error propagation

- `apierrors.IsAlreadyExists`/`IsNotFound` (typed classification, not
  string matching) gate every create/delete path. Namespace is the one
  best-effort exception (see "Provision flow"); PVC, Deployment, and
  Service failures other than `AlreadyExists` stop the flow and report the
  error. Every `K8S*(Un)ProvisionService` function sends exactly one value
  on `cluster.errorChan`.
- Port parsing (`strconv.Atoi` on both the database and proxy ports)
  returns an explicit error and aborts, rather than silently defaulting to
  port `0`.
- **`AlreadyExists` means create-only idempotent, not reconciled to the
  current desired spec.** An existing Deployment/Service/PVC with an
  outdated spec is not corrected by reprovisioning — `Create()` returns
  `AlreadyExists`, treated as success, and the stale object is left as-is.
  There's no diff+`Update()`/`Patch()` reconciliation; the interim
  remediation is manual deletion and recreation.
- `K8SStop/StartDatabaseService` and `K8SStop/StartProxyService` returning
  a real error doesn't by itself surface to callers:
  `Stop/StartDatabaseService`/`Stop/StartProxyService` (`cluster/prov.go`)
  run their `*Script` hooks unconditionally regardless of the orchestrator
  result, and the API stop/start handlers discard the returned error
  entirely. Same for every orchestrator, not Kubernetes-specific, and not
  fixed here.

## Testing

Unit tests (`cluster/prov_k8s_test.go`, `cluster/prx_haproxy_test.go`,
`k8s.io/client-go/kubernetes/fake`) cover the builder/patch/idempotency
logic directly: node addressing and node-list error propagation, proxy
naming uniqueness, invalid-port rejection, `AlreadyExists`/`NotFound`
idempotency, the legacy proxy Deployment left untouched, an unsupported
proxy type erroring before any object is created, the `"local"` →
`cluster.local` DNS host fallback (Kubernetes-only, OpenSVC unaffected),
`k8sHostnameLabel()`'s cached label resolution, the bootstrap/dbjobs shell
logic (run through a real `sh`, not just asserted from the command's text
shape), the image/pull-policy patch (`k8sUpdateDatabaseServiceConfigWithClient`),
all three proxy types' PVC/mount/bootstrap builders (including ProxySQL's SSL
cert path, HAProxy's per-mode command, and MaxScale's admin-port selection,
pinloki/REST validation, port-set variations, atomic bootstrap replacement,
and legacy/pinloki startup commands — exercised both directly and through
representative image tags, e.g. `mariadb/maxscale:23.08` for pinloki and
`mariadb/maxscale:2.4.10-1` for legacy), the `standby` → Localhost
dispatch override (`TestProxyServiceOrchestratorRoutesHaproxyStandbyToLocalhost`),
and `Refresh()`'s mode-gated Runtime API mutations
(`TestHaproxyRefreshSkipsSetMasterInStandbyMode` and siblings).

The provisioning/unprovisioning logic is split into
`kubernetes.Interface`-parameterized helpers (e.g.
`k8sProvisionProxyServiceWithClient`, `k8sUnprovisionDatabaseServiceWithClient`,
`k8sNodesFromClient`) so a fake clientset can exercise them directly; the
public `K8S*` methods are thin live-connection wrappers.

**Live-verified against a real `kind` cluster** (both deployment models for
DB; a `clustera`/`clusterin` namespace with `prov-orchestrator=kube` for
proxies):

- **DB**: provision (Namespace/PVC/Deployment/Service, node scheduling, PVC
  binding, config bootstrap, MariaDB startup), stop/start, unprovision, the
  outage-fallback path (repman unreachable — persisted config applied
  unchanged, init container exits `0`), `/actions/restart`, `/actions/upgrade`'s
  two-phase image-patch cycle (a replica's `imagePullPolicy` observed
  cycling `IfNotPresent → Always → IfNotPresent`, pod healthy and
  replication resumed afterward), RBAC grants (`secrets`/`deployments`/
  `pods`).
- **ProxySQL**: provision/stop/start/unprovision, bootstrap (config and
  cert files present at the paths the config references, ports reachable,
  `prov-proxy-start-fetch-config` toggling the live endpoint, stop/start
  re-fetching, PVC retained on unprovision, the SSL cert-path fix verified
  separately with `have_ssl=true`), Service `ClusterIP` stable across
  stop/start, legacy Deployment left untouched.
- **HAProxy**: `runtimeapi` mode (config fully templated, `haproxy -c`
  valid, clean startup, `ProxyRunning`, stop/start preserving the persisted
  config) and `externalcheck` mode (pod stays `Running`, checkmaster/
  checkslave present and executable, correctly differentiate master/
  replica, write/read backend split confirmed via the stats page).

**Not live-verified**: the first-boot nothing-persisted case, a
corrupt-tarball download (both unit-tested only), and `standby` mode as a
Kubernetes/OpenSVC-database combination — since `proxyServiceOrchestrator()`
routes it to the Localhost handlers regardless of the databases'
orchestrator, what needs live coverage is a K8s- or OpenSVC-database
cluster with `haproxy-mode=standby`, confirming the local process starts
on the repman host, binds correctly, and reloads on topology change. Not
yet done.

**MaxScale is both unit-tested (`cluster/prov_k8s_test.go`) and
live-verified** against a real `kind` cluster — see
`MAXSCALE_K8S_LIVE_TEST_REPORT.md`: legacy-image (`2.4.10-1`) and
pinloki-image (`23.08`) provision/Deployment/Service/PVC, REST connectivity
and real per-server data, write/rw-split/binlog listeners confirmed bound
via `/proc/net/tcp` (no `read` port), `maxinfo` toggled on live via
unprovision/reprovision and confirmed reachable, the pinloki-without-REST
combination rejected against an already-running proxy with zero side
effects, absence of an `rsyslogd` process under pinloki (confirmed via
`/proc/*/comm`), and the full lifecycle (stop/start, unprovision retaining
the PVC, reprovision reusing the persisted config). No bugs found. Not yet
covered live: the first-fetch-ever-fails fallback path and a corrupt
tarball (both unit-tested only, same as ProxySQL/HAProxy above).

The live verification above was manual. The repository has regtests that run
against a real Kubernetes cluster, started by hand (see "Kubernetes regtests"
below); no CI job provisions a Kubernetes cluster, so none of them runs
automatically, and they do not replace the Docker multi-product matrix.

### Kubernetes regtests

| Test | In ALL | What it covers |
|---|---|---|
| `testK8SProvisionSchedulerVolumeBinding` | yes | unprovision/reprovision of a database on a real scheduler; the replacement Deployment uses `Recreate`, the data claim keeps its UID |
| `testK8SStopStartDatabaseService` | yes | Stop/Start of the database Deployment. It stops and restarts the database, is part of ALL, and does not detect two database processes overlapping |
| `testK8SSingleWriterLifecycle` | no, by name only | the single-writer guarantees of #2389/#2390 for stop, start, restart, force re-pull and the migration patch (below). It does not reprovision |
| `testK8SDatabaseConfigParity` | no, by name only | the `service-dirs-v1` layout of #2395: annotation, mounts, the installed `/etc/mysql` tree (hash of every generated file), a curated set of settings the running server reports with their origin, GTID and binary logging, and their persistence across a guarded Stop and Start (below). It is not complete coverage of every setting the server loads |
| `testK8SAppService` | no, by name only | an app (#2639), the catalogue's Grav: provision, stop, start, restart, unprovision, and its route through the cluster's ingress (below) |

The two regtests are independent coverage and are run separately. The reprovision (unprovision, provision, the
`Recreate` strategy and the retention of the data claim by its UID) is proven only by
`testK8SProvisionSchedulerVolumeBinding`; `testK8SSingleWriterLifecycle` does not reprovision and does not prove
the retention. `testK8SProvisionSchedulerVolumeBinding` is part of ALL and, unlike the lifecycle test, does not
check that the namespace is marked disposable (`regtest.replication-manager/disposable=true`) before it
unprovisions the database: the label is enforced only by `testK8SSingleWriterLifecycle`. The same holds for
`testK8SStopStartDatabaseService`: both are destructive and part of ALL, so **ALL must not be run on a
Kubernetes cluster that is not disposable**. Whether ALL should gate them is a separate regtest-safety policy
decision. When `testK8SProvisionSchedulerVolumeBinding` finds no server it records SKIP with a reason, not PASS. With a
retained claim it also requires the replacement Pod to mount that same claim at `/var/lib/mysql`.

`testK8SAppService` adds an app `regtest-grav` of its own, runs its lifecycle and drops it, in any
cluster with `prov-orchestrator = kube` (SKIP with another one). It needs the template `grav/grav`, a
default StorageClass, and an ingress controller that serves an Ingress without a class, or a default
ingress class, and publishes its address in the status of the Ingress. replication-manager must reach
that address on port 443; no DNS record is needed. Without such a controller it is a FAIL, never a PASS.
It needs no permission beyond those listed under "RBAC". Each time the app is started, the page behind
its route must be one Grav wrote, not only an answer with a good status, and a redirect is followed on
the same https name and port only; while the app is stopped, the ingress must answer something else. The
certificate is not checked, nor is the content of the volume: the test checks that the claim stays the
same one. The ConfigMap and the Secret `regtest-grav-app` stay after the test, as after any unprovision.

The name `regtest-grav` is reserved for this test: do not give it to an app. The test stops before any
change when the cluster has an app of that name, when the namespace has a workload, a Service, a claim or
an Ingress of it, or when a ConfigMap or a Secret `regtest-grav-app` lacks the label
`replication-manager.signal18.io/app=regtest-grav`, which replication-manager gives the ones it creates.
With the label they are taken as left by an earlier run, and their variables are written again. The label
tells the name of the app, not that the test made them.

`testK8SSingleWriterLifecycle` stops, restarts and patches its database, so it is
never part of ALL and has no declared targets. It is run by name:

```
POST /api/clusters/<cluster>/tests/actions/run/testK8SSingleWriterLifecycle
```

It is SKIP, before anything is changed, unless the cluster uses `prov-orchestrator = kube`,
has exactly one database server, and its namespace carries the label
`regtest.replication-manager/disposable=true` (set by the operator:
`kubectl label namespace <cluster> regtest.replication-manager/disposable=true`).
An absent label is never a PASS. A missing permission (checked with SelfSubjectAccessReview: `get` on the namespace;
`get`/`list`/`watch`/`create`/`delete` on pods; `get`/`list` on replicasets; `get`/`patch` on
deployments; `get` on persistentvolumeclaims) or a failed Kubernetes call is a FAIL, not a SKIP.

The two files of the test are `regtest/test_k8s_single_writer_lifecycle.go` (the steps) and
`regtest/test_k8s_single_writer_evidence.go` (the decisions that need no cluster, unit-tested with a fake
clientset in `regtest/test_k8s_single_writer_lifecycle_helper_test.go`).

Steps:

- **S0/S1**: eligibility and permissions. The data claim is resolved from the database container's mount of
  `/var/lib/mysql` and the Pod volume it names (not the first PVC of the template; none or several is a
  precondition failure). Exactly one database Pod (label `tag=<server>`, any state) must exist, running and
  ready, and owned by the Deployment through its ReplicaSet (kind, name and UID of the Pod's controller
  reference, the fetched ReplicaSet's own UID, and the ReplicaSet's controller being the Deployment by name and
  UID; a reference that is not a controller reference does not count). The same check
  (`k8sReplacementPod`, shared with the reprovision test) decides which Pod is a replacement;
  an ambiguous start is rejected. That Pod must also mount, in its database container, the same data claim
  the Deployment template names; every replacement Pod accepted later must mount that same recorded claim
  (a mismatch or an unidentifiable mount is a FAIL, never a PASS). Any other Pod that references the data claim, whatever its labels or
  owner, makes the run a SKIP. The original strategy and container lifecycle are recorded; a unique SQL
  fixture is created (row count and checksum); the Deployment and data-claim identities are recorded (an
  initial PVC UID is required, and every later step checks the claim is still that one and Bound). The Pod
  watch starts.
- **S2 (safety gate)**: a test-owned non-database Pod holds the data claim read-only (verified Running, on the
  database's node, mounted). One successful observation of the starting state is required before Start is
  called (retried within a bound; without it Start is not called). Start must then fail closed after its
  bounded wait with zero replicas. Polls made during the wait must see the holder present, and no stretch
  without a successful poll may exceed 10 s (failed polls are recorded and reported); the watch must show no
  database Pod. The polls are periodic samples, not a continuous observation. A build without the guard
  scales up: the test ends there (it stops what Start scaled up, normally) and no later scenario runs.
- **S2c (safety gate)**: the database Pod is completely gone; a holder with a bounded `preStop` delay is
  deleted and positively observed Terminating; after the same initial observation, `Start` is called while it
  is Terminating. The observer reads the Deployment and the database Pods first and the holder last, so a
  scale-up or a database Pod seen while the holder still exists is a violation without comparing any clock.
  `Start` must then succeed once the holder is gone. A Terminating window that no poll saw, or insufficient
  poll coverage, is INCONCLUSIVE.
- **S3 (migration patch at zero replicas)**: the database is stopped normally and its Pod is gone. The
  Deployment is re-read before the legacy strategy (`RollingUpdate`) is injected and again immediately before
  the production force re-pull: `spec.replicas` must be explicitly 0, no database Pod (terminating ones included)
  may remain, and the strategy must be the expected one, or the step stops before that mutation. These are
  point-in-time reads: they do not stop another actor from changing the cluster afterwards, the disposable
  namespace and its exclusive use by the test are operational preconditions. The legacy strategy is injected by
  a strategy-only patch; the Deployment controller must have
  observed its generation, the ReplicaSets must be unchanged and no Pod may appear. The production force
  re-pull patch must then move the Deployment to `Recreate` with the replicas still 0 and no Pod appearing,
  and `Start` through the guarded lifecycle must create one new Pod owned by the Deployment. This checks the
  migration patch and a controlled startup. **It does not check the overlap safety of a live migration**: no
  database runs while the legacy strategy is in place. The live migration is validated separately.
- **S5/S6/S7** (only after S2 and S2c passed): a temporary `preStop` delay is added to the database container
  by a JSON Patch (one rollout), then Stop and an immediate Start while the old Pod is Terminating (S5), two
  concurrent Starts (S6), and the exact original lifecycle is restored (S7, one rollout). Every
  template-changing patch is preceded by a fresh read: the strategy must be `Recreate`, because under
  `RollingUpdate` a template change surges a second database Pod.
- **S8**: force re-pull and restart through the lifecycle functions.

For each operation the number of replacement Pods is stated: one for a Pod-replacing operation, zero for a
strategy-only patch. The ordering evidence is a Pod watch opened before the operation, the identities and
container states of the old Pods read from the API before it, the replacement found through its
ReplicaSet-to-Deployment ownership chain, and the kubelet's container start and finish timestamps. The watch
is synchronised with a List taken after the operation (every listed Pod is, in the last watch event for it, in
the state the List shows: node, terminating, database container running or terminated and its timestamps; every
Pod the watch holds alive is in the List): there is no fixed delay and the opaque resourceVersions are not
compared. A required observation that is missing (no replacement seen, the end of an old running database
container, a start or finish timestamp) is INCONCLUSIVE; timestamps of Pods on different nodes are never
compared. This evidence is the state the kubelet reported to the API server. **Event order does not prove
that two database processes never ran together**: it shows that no overlap was reported. A finish timestamp
missing from the old Pod is a likely false negative to watch for at runtime; it is not weakened.

The runner records PASS, FAIL or SKIP. Every incomplete proof is a FAIL, and the log carries the failure
class on each `CHECK` line: `HARNESS` (the test could not act), `RESOURCE` (the cluster could not run the
workload), `PRODUCT` (a guarantee was seen not to hold), `INCONCLUSIVE` (not exercised or no evidence). A guard refusal while an earlier Pod still holds the
claim is not a product failure unless the test established a violation (a scale-up despite the refusal). SQL
errors are classified by their MySQL error number or kind: a missing table or schema after the fixture was
verified, and a digest mismatch, are PRODUCT; a refused permission is HARNESS; a connection or deadline error
is INCONCLUSIVE.

Cleanup is best effort. It inspects the real Deployment (the test only records that it attempted a change,
before sending the patch: an API server may apply a patch it answers with an error), restores the strategy to
`Recreate` first and sends no template patch if that fails, restores the lifecycle exactly (a JSON Patch, not
`lifecycle: null`) only when it differs from the original, waits for a rollout only when one is produced and
the database Pod state is certain, never starts a database, and logs `CLEANUP LEFT` for anything it could not
restore. A cleanup that leaves a holder Pod or an un-restored temporary change of the Deployment turns a
scenario that passed into a FAIL (HARNESS, step `CLEANUP`); the same holds for the SQL fixture the test created
and could not drop (a database that is not reachable is not started to drop it). The schema is dropped only if
this run confirmed its `CREATE DATABASE` (no `IF NOT EXISTS`, issued alone before the rest of the fixture): a
refusal by the server means nothing was created and nothing is dropped, an outcome that is unknown (connection,
deadline) is reported as possible residue and never dropped automatically. A scenario that failed keeps its
own class, and the cleanup problem is reported apart. After a failure the database may be left stopped, and the
log says so. The test deletes only its own holder Pods, by ordinary deletion with the recorded UID as a
precondition, through one call site: after a refusal the name is read once, an absent holder is told from a
different Pod now using its name, and nothing is deleted again by name. The holder is created once, never retried: its
intended name and run ID are recorded before `Create`; if `Create` returns an error that may hide an applied
creation, one bounded read of the name accepts the Pod only if its name, run ID, ownership labels, read-only
attachment of the data claim and UID match, and records that UID for the same UID-preconditioned deletion.
Otherwise nothing is deleted by name, the unresolved name is reported (the cleanup looks once more), and the
test cannot pass. The probe row the integrity check writes is removed with a parameterized statement whose
failure is classified like any other database error.

The probe write, read-back and removal are direct, parameterized SQL in `regtest/`: no `dbhelper` function
writes and reads back a row by value. Whether T1 ("never hand-roll SQL in `cluster/` or `server/`") reaches
`regtest/`, where other regtests also issue direct SQL, is left open for review; the fixture drop and the
configuration log line already use `dbhelper` and the monitor's variables.

The effective database configuration is logged but not asserted: Percona configuration loading is a
separate issue. This regtest is a single-server Kubernetes check; it is not the Docker multi-product
matrix required by T13. On MySQL and Percona the global GTID-tag gate of the runner applies before the test:
the preflight must use a cluster that legitimately declares the `mysqlgtid` tag, and a SKIP is never a PASS.

### `testK8SDatabaseConfigParity` (#2395)

The real-cluster regression test of the `service-dirs-v1` layout and of the installation of the generated
`/etc/mysql` tree (see "PVC layout (#2395)"). It compares with the archive replication-manager generates and
serves to the init container, produced by the same configurator that serves OpenSVC; it does not run OpenSVC and
does not compare with an OpenSVC instance. It stops and restarts its database once, so it is never part of ALL and has no
declared targets:

```
POST /api/clusters/<cluster>/tests/actions/run/testK8SDatabaseConfigParity
```

It is SKIP, with a reason and before anything is changed, unless the cluster uses `prov-orchestrator = kube`,
has exactly one database server, the namespace carries `regtest.replication-manager/disposable=true`, **the data
claim carries `replication-manager.signal18.io/pvc-layout=service-dirs-v1`** (an unannotated, legacy claim is a
SKIP, never a PASS; any other value is a FAIL) and, on MySQL and Percona, the cluster declares the `mysqlgtid`
tag. A required check that did not run is not a PASS: the summary line
`SUMMARY testK8SDatabaseConfigParity result=... engine=... checks=...` lists what passed, and a failure carries
its class (`PRODUCT`, `HARNESS`, `RESOURCE`, `INCONCLUSIVE`). A missing permission, a container that is not
available and a failed Kubernetes call are never `PRODUCT`.

**What is and is not covered.**
- **Effective settings:** a curated set, the settings listed in the C3 row (the ones with a reliable equivalent as
  a server variable). The other settings of the generated tree (between 100 and 130 options, by engine) are
  verified to be installed, not to be loaded with the right value, and a setting that the server does not expose
  as a variable is not asserted at all. This is not complete configuration-semantic coverage.
- **Generated files:** the content hash is compared only where the observation can produce it. It lists two
  levels below `/etc/mysql` and `/docker-entrypoint-initdb.d` and hashes files up to 1 MiB. A generated file
  that is larger, deeper, or outside those directories is not observed: C5 or C6 is then `INCONCLUSIVE` (never
  `PASS`, never `PRODUCT`) and names the files. The archive's `data/` and its two checksum files are not
  copied by the Kubernetes installer (the init container creates the `.system` directories itself, and nothing
  in the repository reads the checksum files), and they are not treated as gaps. The step log says how many files were hash-compared and
  how many were present with the content not compared.
- **Links and volatile files:** symbolic links are resolved for the content comparison. The identity of a link
  (a link replaced by a copy of the same content) is not asserted. `custom.d` and the files that differ between
  two generations are checked for presence, not for content.
- **Not verified at runtime:** file ownership, modes, stale extra files, and the preservation of operator files.
  The installer unit tests (`cluster/prov_k8s_pvc_layout_test.go`, run under `sh` and `busybox sh`) cover some of
  these: link targets, modes, operator files, and the removal of a `conf.d` entry the generator dropped.
- **Engines:** one server of MariaDB, MySQL or Percona. Galera is not covered.
- **Annotation:** a data claim without the annotation is a legacy claim and the test is `SKIP`. An annotation that
  is present but empty, or has any value other than `service-dirs-v1`, is a `FAIL`, as the product refuses to
  provision on a layout it does not know.

Each observation comes from the one source that can make it:

| Check | Source | What is asserted |
|---|---|---|
| C1, C8 | Kubernetes API | claim annotation and UID; Deployment strategy `Recreate`; the init and dbjobs containers mount `data`, `etc/mysql` and `init` of the claim at `/var/lib/mysql`, `/etc/mysql` and `/docker-entrypoint-initdb.d`, the database container `data` and `etc/mysql` (like OpenSVC); no `.system` subPath and no separate `conf.d` mount; the running Pod uses the claim. C8 repeats them after the lifecycle |
| C2 | lifecycle functions | guarded `StopDatabaseService` then `StartDatabaseService`; the replacement Pod mounts the same claim |
| C3 | SQL (`dbhelper.GetVariableOrigins`) | for a **curated set** of settings, `server_id`, `max_connections`, `log_bin` (the prefix, which is not the default one, and ON: both are derived variables with no option-file origin), `innodb_data_home_dir`, `innodb_log_group_home_dir`, and when the generated tree carries them `innodb_undo_directory`, `binlog_format`, on MariaDB `gtid_strict_mode`, on MySQL/Percona `gtid_mode` and `enforce_gtid_consistency` (required with the `mysqlgtid` tag): the value the server reports is the value of the generated configuration, **and** the server says it got it from an option file under `/etc/mysql` (MariaDB `GLOBAL_VALUE_ORIGIN = CONFIG`, MySQL/Percona `VARIABLE_SOURCE = GLOBAL` with the file in `VARIABLE_PATH`). A matching value from the command line or a default is not a pass |
| C4 | SQL | `log_bin` ON; MySQL/Percona `gtid_mode` and `enforce_gtid_consistency` ON and the server UUID in `gtid_executed`; MariaDB a binlog GTID position written by this `server_id` |
| C5, C6 | `pods/exec` | what the **running** database and dbjobs containers see: the contract paths are mount points (`/var/lib/mysql`, `/etc/mysql`, and `/docker-entrypoint-initdb.d` for dbjobs) and `/etc/mysql/conf.d` is not a mount of its own, a non-empty `my.cnf`, a `conf.d` with entries, no dangling link, every generated file of `etc/mysql` (and of `init` in dbjobs) present, with its content hash compared where the observation can produce it (see "What is and is not covered"); `custom.d` is checked for presence only (preserved and delta settings change at runtime). Which directory of the claim each mount comes from is the subPath contract of C1/C8; the roots a storage driver reports in `/proc/self/mountinfo` differ between drivers and are only logged |
| C7 | SQL | fixture digest, claim UID and a write intact; `server_id` (and `server_uuid`) unchanged; the GTID position did not go back (`GTID_SUBSET` on MySQL/Percona, per-domain sequence on MariaDB: a containment check, because the test's own writes advance it); every followed setting has the same value, origin and option file (a change of a data or identity setting is `PRODUCT`; a change of another one, which a configuration change between the two starts can explain, is `INCONCLUSIVE`) |

The expected values are not written in the test: they are read from the archive replication-manager serves to
the init container (`GetDatabaseConfig`, the same call as the `/config` endpoint), parsed the way the server
parses it (`my.cnf` includes in order, the option groups the engine and version read, `loose_`, last value
wins). The generation is run twice: a file that differs between the two (apart from the `# Generated by` stamp
line) is checked for presence only. The layout contract itself (the three directories and their mount paths) is
written out in the test, as an oracle independent of the product's constants. The content of a file is never
read or logged, only names, sizes and hashes.

`pods/exec` is used through `utils/k8sexec`, a Go helper with no HTTP route: one argument vector in one named
container, no stdin, no TTY, a timeout (30 s default, 5 min at most) and a bound on the bytes returned per
stream (64 KiB default, 1 MiB at most). It classifies failures (`DENIED`, `NOT_FOUND`, `UNAVAILABLE`, `TIMEOUT`,
`CANCELED`, `EXIT`, `INFRA`). **The permission is needed by this test only and is not part of the product's
Role**: create on `pods/exec` in the cluster namespace, in addition to the permissions of the lifecycle test.
Without it the test fails with class `HARNESS` and says which permission to grant. The test runs `sh`, `grep`,
`cut`, `wc`, `ls` and `sha256sum` in the container; an image without one of them fails with `HARNESS`, not
`PRODUCT`.

Files: `regtest/test_k8s_database_config_parity.go` (the steps),
`regtest/test_k8s_database_config_parity_evidence.go` (the decisions that need no cluster) and
`regtest/test_k8s_database_config_parity_helper_test.go` (their unit tests, including the observation script run
for real in a local shell). A unit test is not the T13 gate: the gate is the run against a real cluster on each
engine, and the Docker multi-product matrix.

## Known limitations

- OpenSVC has no equivalent of `k8sProxyNameOwnedByDifferentType`: two
  different-type proxies sharing a name (same host, distinct write ports —
  see "Proxy provisioning" above) still silently collide on
  `OpenSVCProvisionProxyService`'s `cluster.Name+"/svc/"+pri.GetName()`
  service path today. Left as a documented follow-up rather than fixed
  speculatively, since it needs the OpenSVC collector API's own tagging
  mechanism (`CreateTag`/`SetServiceTag`) rather than a Kubernetes label.
- Persisted config (database and proxy) can go stale: it's only refreshed
  on a successful live fetch, so a config change with no restart since
  leaves the persisted copy out of date. Matches OpenSVC's own bootstrap
  staleness characteristics.
- The bootstrap auth-header Secret key goes stale the same way on an
  `api-credentials` change without a reprovision — matches OpenSVC's
  `REPLICATION_MANAGER_PASSWORD` secret.
- A server or proxy never successfully provisioned gets no benefit from
  the persistence mechanism during an outage — it starts on the image's
  bare defaults, matching OpenSVC's `optional=true` behavior.
- No real K8s-capable regtest/CI coverage for the outage-fallback path.
- PVC and Secret deletion on unprovision is a deliberate retain-forever
  policy (for databases, ProxySQL, and HAProxy alike); Namespace deletion
  semantics remain undecided.
- No Kubernetes proxy support beyond ProxySQL, HAProxy, and MaxScale —
  Sphinx, ShardProxy, and other families return an explicit provisioning
  error instead of deploying as one of the supported types.
- No Kubernetes proxy manifest view (the DB-only `K8SGetDatabaseManifests`
  has no proxy equivalent). Per-pod DNS (`prov-net-cni`) covers DB pods
  only, not proxies.
- `standby` HAProxy mode is not live-verified on Kubernetes or OpenSVC at
  all (see "Testing").
- `Refresh()`'s **read**-backend reconciliation isn't yet gated to
  `runtimeapi` mode the way the write side now is — pre-existing code,
  untouched here; bringing it in line is a separate, larger follow-up.
- `NewHaproxyProxy()` doesn't branch on `conf.ClusterHead` (see "HAProxy
  mode split") — a real gap on both Kubernetes and OpenSVC, left as a
  documented follow-up with no known live usage to fix it against.
- The Localhost orchestrator's `LocalhostStartHaProxyService` still calls
  `prx.Init()` unconditionally for every HAProxy mode when the cluster's
  databases are also on Localhost, even though `Init()` no-ops beyond the
  one-time config-tarball fetch for anything other than `standby`. It now
  logs a warning instead of silently reporting success, but still doesn't
  start or manage HAProxy for `runtimeapi`/`externalcheck`/`dataplaneapi`
  there. Untested, live or unit.
- `AlreadyExists` never reconciles an existing object's stale spec to the
  current desired one.
- A `<cluster>-deployment` left over from before per-proxy Deployment
  naming requires manual operator cleanup.
- Since the one build (4.0, #2444) `--kube-config` is registered in every instance; it
  defaults to empty, and the `kube` orchestrator is in the default
  `prov-orchestrator-enable` list only with the `pro` install profile
  (`doc/implementation/build/ONE_BUILD.md`). It is settable via TOML/env on any profile.
- Stop/start errors from the orchestrator aren't surfaced to API callers
  (see "Idempotency and error propagation") — true for every orchestrator,
  not Kubernetes-specific.

All of the above require a design decision and are tracked under issue
#1497.
