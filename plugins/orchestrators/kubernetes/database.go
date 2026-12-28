// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package kubernetes

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/orchestrators"
	appsv1 "k8s.io/api/apps/v1"
	apiv1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kclient "k8s.io/client-go/kubernetes"
)

// The database service: its PVC, its headless and own Services and its Deployment, translated
// from the service description. What the description carries that Kubernetes does not render is
// said where it is left out (SERVICE_DESCRIPTION.md section 6).

// HeadlessServiceName is the shared headless Service every DB pod belongs to, for per-pod DNS.
// Not cluster.Name-prefixed: Service names only need to be unique per namespace, and each
// cluster has its own.
const HeadlessServiceName = "db"

// RoleLabel distinguishes DB pods from proxy pods so the headless Service's selector doesn't
// also match proxies.
const RoleLabel = "role"
const RoleDB = "db"

// ConfPersistSubPath and InitPersistSubPath are subPath mounts of the PVC backing
// /var/lib/mysql, for /etc/mysql/conf.d and /docker-entrypoint-initdb.d -- persisted, not
// emptyDir, so a failed config fetch has something to fall back to. Under ".system/", the same
// repman-reserved subtree systemDirs uses, never touched by MariaDB itself.
const ConfPersistSubPath = ".system/conf.d"
const InitPersistSubPath = ".system/init"

// PVC layouts of a database volume (#2395). The layout is a property of the PVC, recorded when
// replication-manager creates it, never guessed from what the volume contains.
//
//   - legacy (no annotation): the datadir is the PVC root. Config and init persist under ".system/"
//     inside it (ConfPersistSubPath, InitPersistSubPath), and only /etc/mysql/conf.d is mounted.
//     This is what every PVC created before the annotation existed holds, and what is rendered for it,
//     unchanged: it is neither migrated nor reinterpreted.
//   - service-dirs-v1: the PVC is OpenSVC's service directory. data/ is /var/lib/mysql, etc/mysql/ is
//     /etc/mysql and init/ is /docker-entrypoint-initdb.d ({name}/data, {name}/etc/mysql, {name}/init
//     of OpenSVC's database container), so the whole generated tree is mounted in the database and the
//     dbjobs containers alike and the datadir holds only database files.
//
// A PVC without the annotation that already exists when a database is provisioned stays legacy: the
// annotation is added only by the Create of a new PVC, so an existing volume is never relabelled.
//
// prov-kube-pvc-layout chooses the layout of a PVC created from now on: the two values below,
// service-dirs-v1 by default, legacy as the off-switch (T14). A legacy PVC created under it gets no
// annotation, like one created before the layout existed.
const PVCLayoutAnnotation = "replication-manager.signal18.io/pvc-layout"
const PVCLayoutServiceDirsValue = "service-dirs-v1"
const PVCLayoutLegacyValue = "legacy"

const SvcDataSubPath = "data"
const SvcEtcMysqlSubPath = "etc/mysql"
const SvcInitSubPath = "init"

// PVCLayout is the layout of a database PVC.
type PVCLayout int

const (
	LayoutLegacy PVCLayout = iota
	LayoutServiceDirs
)

func (l PVCLayout) String() string {
	if l == LayoutServiceDirs {
		return PVCLayoutServiceDirsValue
	}
	return PVCLayoutLegacyValue
}

// ConfiguredPVCLayout is the layout a PVC created now gets, from prov-kube-pvc-layout:
// service-dirs-v1 (the default; an empty value, a cluster configuration that predates the key, is
// the default too) or legacy. Any other value is a configuration error: nothing is created on it.
func ConfiguredPVCLayout(value string) (PVCLayout, error) {
	switch value {
	case "", PVCLayoutServiceDirsValue:
		return LayoutServiceDirs, nil
	case PVCLayoutLegacyValue:
		return LayoutLegacy, nil
	}
	return LayoutLegacy, fmt.Errorf("prov-kube-pvc-layout is %q, want %s or %s", value, PVCLayoutServiceDirsValue, PVCLayoutLegacyValue)
}

// PVCLayoutOf reads the layout of an existing PVC from its annotation: absent means legacy, the
// one known value means service-dirs-v1, anything else is an error (a newer or foreign layout must
// not be rendered as one this code knows).
func PVCLayoutOf(pvc *apiv1.PersistentVolumeClaim) (PVCLayout, error) {
	v, ok := pvc.GetAnnotations()[PVCLayoutAnnotation]
	switch {
	case !ok:
		return LayoutLegacy, nil
	case v == PVCLayoutServiceDirsValue:
		return LayoutServiceDirs, nil
	}
	return LayoutLegacy, fmt.Errorf("PVC %s carries %s=%q, a layout this replication-manager does not know: refusing to provision a database on it", pvc.Name, PVCLayoutAnnotation, v)
}

// DBMounts are the volume mounts of the three database pod containers for one layout.
type DBMounts struct {
	Layout PVCLayout
	Volume string
}

func (m DBMounts) Data() apiv1.VolumeMount {
	vm := apiv1.VolumeMount{Name: m.Volume, MountPath: "/var/lib/mysql"}
	if m.Layout == LayoutServiceDirs {
		vm.SubPath = SvcDataSubPath
	}
	return vm
}

func (m DBMounts) Init() apiv1.VolumeMount {
	sub := InitPersistSubPath
	if m.Layout == LayoutServiceDirs {
		sub = SvcInitSubPath
	}
	return apiv1.VolumeMount{Name: m.Volume, MountPath: "/docker-entrypoint-initdb.d", SubPath: sub}
}

// Etc is the configuration mount of a container: legacy mounts only conf.d, in the init and the
// database containers; service-dirs-v1 mounts the whole /etc/mysql in all three, like OpenSVC.
func (m DBMounts) Etc(dbjobs bool) []apiv1.VolumeMount {
	if m.Layout == LayoutServiceDirs {
		return []apiv1.VolumeMount{{Name: m.Volume, MountPath: "/etc/mysql", SubPath: SvcEtcMysqlSubPath}}
	}
	if dbjobs {
		return nil
	}
	return []apiv1.VolumeMount{{Name: m.Volume, MountPath: "/etc/mysql/conf.d", SubPath: ConfPersistSubPath}}
}

// ImagePullPolicy mirrors opensvc-image-force-pull: PullAlways when set, otherwise an explicit
// PullIfNotPresent -- Kubernetes' own implicit default varies by tag, which is surprising to rely
// on implicitly.
func (b *Backend) ImagePullPolicy() apiv1.PullPolicy {
	if b.Settings.ImageForcePull {
		return apiv1.PullAlways
	}
	return apiv1.PullIfNotPresent
}

// DBAllocatorEnv maps the shared allocator tuning (#1749) onto the DB container env; nil when
// the feature is disabled.
//
// Section 6 item 2: Kubernetes gives the database a subset of the environment OpenSVC renders:
// the allocator and MARIADB_AUTO_UPGRADE, but not MYSQL_INITDB_SKIP_TZINFO, the MCS primary
// nor the HTTP proxy variables (Database.HTTPProxyEnvironment), which the description carries
// and this translator leaves out, as before.
func DBAllocatorEnv(db *orchestrators.DatabaseService) []apiv1.EnvVar {
	var env []apiv1.EnvVar
	if db.AutoUpgrade {
		env = append(env, apiv1.EnvVar{Name: "MARIADB_AUTO_UPGRADE", Value: "1"})
	}
	if db.AllocatorPreload == "" {
		return env
	}
	return append(env,
		apiv1.EnvVar{Name: "LD_PRELOAD", Value: db.AllocatorPreload},
		apiv1.EnvVar{Name: "MALLOC_ARENA_MAX", Value: db.AllocatorArenaMax},
	)
}

// SecretKeyRootPassword is the key MYSQL_ROOT_PASSWORD is stored under on the cluster's shared
// Secret. One value for the whole cluster, not per-server: every server in a replication topology
// shares the same root credential, so a per-server Secret would only ever hold duplicate copies
// of the same value.
const SecretKeyRootPassword = "MYSQL_ROOT_PASSWORD"

// SecretKeyAPIAuthHeader is the key the init container's bootstrap Basic Auth value is stored
// under, on the same shared Secret as SecretKeyRootPassword -- also the env var name the init
// container reads it from, matching OpenSVC's own REPLICATION_MANAGER_PASSWORD secret instead of
// baking the value into the Deployment's own command array, recoverable via a plain
// `kubectl get deploy -o yaml`.
const SecretKeyAPIAuthHeader = "REPMAN_AUTH_HEADER"

// ClusterSecretName is shared by every server's Deployment in the cluster -- all of them already
// live in the same namespace, so a single Secret works fine and matches OpenSVC's own single
// cluster-wide secret store instead of duplicating the same value once per server.
func ClusterSecretName(clusterName string) string {
	return clusterName + "-secret"
}

// DatabasePVCName mirrors ProxyPVCName for the database side.
func DatabasePVCName(clusterName, serverName string) string {
	return clusterName + "-" + serverName + "-claim"
}

// DatabaseVolumeName mirrors ProxyVolumeName for the database side. Just the Pod-internal
// identifier linking this one Volume to its VolumeMounts -- not a globally-unique object name like
// the PVC's own (DatabasePVCName), so it doesn't need the cluster name too.
func DatabaseVolumeName(serverName string) string {
	return serverName + "-data"
}

// DatabaseRunVolumeName is the database container's /run/mysqld (PID file, socket). It is an
// emptyDir, which Kubernetes creates world-writable, so any prov-db-run-as-uid can write there:
// some images ship that directory as 0775 owned by their own mysql account (Percona Server: 1001),
// and mysqld then aborts with "can't create PID file" under another UID. OpenSVC gets the same
// from its {name}/run/mysqld volume mount. Like the image directory it replaces, it lives as long
// as the Pod. Only mounted when prov-db-run-as-uid is set.
func DatabaseRunVolumeName(serverName string) string {
	return serverName + "-run"
}

// byteQuantity is a Kubernetes quantity with an explicit byte unit: the shapes
// resource.ParseQuantity reads as a volume size ("512Mi", "500M", "1.5G"), never a bare number,
// an exponent or milli-bytes.
var byteQuantity = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?(Ki|Mi|Gi|Ti|Pi|Ei|k|M|G|T|P|E)$`)

// DiskQuantity reads a disk size setting (prov-db-disk-size, prov-proxy-disk-size) as the
// volume size it declares. The setting is the repman measurement "G,bytes,required" -- the one
// the DBU alignment writes as a bare number ("20"), the binlog budget and the resize code read,
// and the OpenSVC size writes as "20g": gigabytes by default, 1024-based. Kubernetes reads a bare
// quantity as bytes and "20G" as 10^9, so that number is converted and handed over in Gi. A
// Kubernetes quantity with an explicit byte unit that the measurement does not accept ("20Gi",
// "512Mi", "500M", "1.5G") is kept as written, as it was before: it can reach here when the
// measurement is off or through the runtime API, and it is not portable to OpenSVC. A size that is
// not strictly positive is an error, never a zero-byte request.
func DiskQuantity(value string) (resource.Quantity, error) {
	if gb, err := config.ParseUnitMeasurementToInt("G,bytes,required", value, true); err == nil {
		if gb < 1 {
			return resource.Quantity{}, fmt.Errorf("size %q resolves to zero gigabytes", value)
		}
		return resource.ParseQuantity(strconv.Itoa(gb) + "Gi")
	}
	trimmed := strings.TrimSpace(value)
	if byteQuantity.MatchString(trimmed) {
		if q, err := resource.ParseQuantity(trimmed); err == nil && q.Sign() > 0 {
			return q, nil
		}
	}
	return resource.Quantity{}, fmt.Errorf("size %q is neither a size in gigabytes or larger units (a bare number of gigabytes, or a number with G, T, P, E, Z or Y, optionally followed by B) nor a Kubernetes quantity with a byte unit (Ki, Mi, Gi, Ti, Pi, Ei, k, M, G, T, P, E)", value)
}

// DiskQuantityOrDefault is DiskQuantity for a PVC builder: an unusable size is logged and the
// default of the setting (config.DefaultProvDiskSize, read like any other value) requested, so no
// PVC is ever created with an invalid size.
func (b *Backend) DiskQuantityOrDefault(setting, value string) resource.Quantity {
	size, err := DiskQuantity(value)
	if err != nil {
		b.Log(config.LvlWarn, "Cannot use %s %q (%s), falling back to the default %s ", setting, value, err, config.DefaultProvDiskSize)
		// The default is a constant of the config module that DiskQuantity accepts (tested).
		size, _ = DiskQuantity(config.DefaultProvDiskSize)
	}
	return size
}

// DatabasePVC is a pure builder, directly testable. StorageClassName is a *string specifically
// to distinguish "cluster default" (nil) from "no StorageClass" (pointer to ""), so
// prov-kube-storage-class empty must stay nil. Size comes from prov-db-disk-size, like every
// other orchestrator, as configured: a Kubernetes quantity is kept (the description's SizeGB is
// the gigabytes OpenSVC renders).
func (b *Backend) DatabasePVC(name string) *apiv1.PersistentVolumeClaim {
	size := b.DiskQuantityOrDefault("prov-db-disk-size", b.Settings.DiskSize)
	pvc := &apiv1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name: DatabasePVCName(b.Settings.Namespace, name),
		},
		Spec: apiv1.PersistentVolumeClaimSpec{
			AccessModes: []apiv1.PersistentVolumeAccessMode{
				apiv1.ReadWriteOnce,
			},
			Resources: apiv1.VolumeResourceRequirements{
				Requests: apiv1.ResourceList{
					apiv1.ResourceName(apiv1.ResourceStorage): size,
				},
			},
		},
	}
	// A volume replication-manager creates is service-dirs-v1 (#2395; see PVCLayoutAnnotation) unless
	// prov-kube-pvc-layout is the legacy off-switch: a legacy PVC created now gets no annotation, like one
	// created before the layout existed. The value is validated by ConfiguredPVCLayout before this builder
	// is called (ProvisionDatabase, the cluster's setter).
	if b.Settings.PVCLayout != PVCLayoutLegacyValue {
		pvc.Annotations = map[string]string{PVCLayoutAnnotation: PVCLayoutServiceDirsValue}
	}
	if b.Settings.StorageClass != "" {
		storageClass := b.Settings.StorageClass
		pvc.Spec.StorageClassName = &storageClass
	}
	return pvc
}

// EnsureHeadlessService creates the shared headless Service if it doesn't already exist,
// selecting every DB pod (app+role, not the per-server "tag") so each one's Hostname+Subdomain
// DNS record gets published.
func (b *Backend) EnsureHeadlessService(client kclient.Interface, port int) {
	svc := &apiv1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name: HeadlessServiceName,
		},
		Spec: apiv1.ServiceSpec{
			ClusterIP: apiv1.ClusterIPNone,
			Ports: []apiv1.ServicePort{
				{
					Name:     "mysql",
					Protocol: apiv1.ProtocolTCP,
					Port:     int32(port),
				},
			},
			Selector: map[string]string{
				"app":     "repication-manager",
				RoleLabel: RoleDB,
			},
		},
	}
	_, err := client.CoreV1().Services(b.Settings.Namespace).Create(context.TODO(), svc, metav1.CreateOptions{})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		b.Log(config.LvlErr, "Cannot create Kubernetes headless service %s ", err)
	}
}

// DatabaseService is the database server's own Service.
func DatabaseService(name string, port int) *apiv1.Service {
	return &apiv1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
		},
		Spec: apiv1.ServiceSpec{
			Ports: []apiv1.ServicePort{
				{
					Name:     "mysql",
					Protocol: apiv1.ProtocolTCP,
					Port:     int32(port),
				},
			},
			Selector: map[string]string{
				"app": "repication-manager",
				"tag": name,
			},
		},
	}
}

// fetchBase is how an init container reaches replication-manager: HTTPS on api-port (10005):
// the API server always terminates TLS with a self-signed cert (hence --no-check-certificate),
// matching every other orchestrator's own bootstrap fetch. Falls back to plain HTTP on http-port
// when api-server=false, since nothing listens on api-port in that case -- otherwise the wget
// would hang forever with no error.
func (b *Backend) fetchBase() (base, noCheckCert string) {
	s := b.Settings
	if !s.APIServer {
		return "http://" + s.MonitorAddress + ":" + s.HTTPPort, ""
	}
	return "https://" + s.MonitorAddress + ":" + s.APIPort, " --no-check-certificate"
}

// authHeaderEnv is the init container's environment with the API auth header: empty (nil)
// unless a Basic Auth header is actually needed, so a cluster with api-credentials-secure-config
// off gets a byte-identical init container to before this credential moved into a Secret.
func (b *Backend) authHeaderEnv() []apiv1.EnvVar {
	if !b.Settings.AuthHeader {
		return nil
	}
	return []apiv1.EnvVar{
		{
			Name: SecretKeyAPIAuthHeader,
			ValueFrom: &apiv1.EnvVarSource{
				SecretKeyRef: &apiv1.SecretKeySelector{
					LocalObjectReference: apiv1.LocalObjectReference{Name: ClusterSecretName(b.Settings.Namespace)},
					Key:                  SecretKeyAPIAuthHeader,
				},
			},
		},
	}
}

func (b *Backend) rootPasswordEnv() apiv1.EnvVar {
	return apiv1.EnvVar{
		Name: "MYSQL_ROOT_PASSWORD",
		ValueFrom: &apiv1.EnvVarSource{
			SecretKeyRef: &apiv1.SecretKeySelector{
				LocalObjectReference: apiv1.LocalObjectReference{Name: ClusterSecretName(b.Settings.Namespace)},
				Key:                  SecretKeyRootPassword,
			},
		},
	}
}

// DatabaseDeployment renders the database Deployment of the description d for one PVC layout
// (see PVCLayoutAnnotation). It is a pure builder -- no API calls -- so it's directly testable.
// NodeSelector, not Spec.NodeName: NodeName bypasses the scheduler, which breaks
// WaitForFirstConsumer StorageClass binding (that only happens during scheduling).
// LayoutLegacy is the Deployment this function always produced; LayoutServiceDirs is OpenSVC's
// service-directory layout, installed by the same init container logic and with the one addition
// that the init container fails, instead of letting the database start, when no usable
// configuration is on the volume after its fetch attempt.
//
// Section 6 item 1: the description's Galera bootstrap (Database.GaleraBootstrap, the
// --wsrep_new_cluster option) and name wait (Database.GaleraNameWait) are not rendered: Kubernetes
// writes neither, as before. Section 6 item 3: no start or stop timeout is set on any container
// (d.StartTimeout is OpenSVC's; pinned by prov_k8s_opensvc_timeout_parity_test.go).
func (b *Backend) DatabaseDeployment(d orchestrators.ServiceDescription, port int, nodeHostnameLabel string, layout PVCLayout) *appsv1.Deployment {
	db := d.Database
	ns := b.Settings.Namespace
	mounts := DBMounts{Layout: layout, Volume: DatabaseVolumeName(d.Name)}
	// api-credentials-secure-config requires Basic Auth, sent as a wget --header referencing an env
	// var sourced from the cluster's Secret (SecretKeyAPIAuthHeader) rather than baking the base64
	// value directly into this command string: the Deployment's own command array is plain-text
	// visible via `kubectl get deploy -o yaml`, while a Secret is a separate, often more tightly
	// RBAC-gated resource. Not raw user:pass@host userinfo either, which would let shell
	// metacharacters in the password reach the init container's shell.
	base, noCheckCert := b.fetchBase()
	// Active/standby (#1942): with the pair's URLs known, the init container first picks the first
	// of the main URL and the pair's URLs that answers the public /api/version, then uses it ($B)
	// for every call below. Without them the command is unchanged (no pod restart for clusters
	// without DR).
	baseRef := base
	pickBase := ""
	if b.Settings.APIServer {
		candidates := []string{base}
		for _, u := range strings.Fields(b.Settings.DRURLs) {
			if !slices.Contains(candidates, u) {
				candidates = append(candidates, u)
			}
		}
		if len(candidates) > 1 {
			baseRef = "$B"
			pickBase = "B=" + base + " ; for u in " + strings.Join(candidates, " ") + " ; do if wget" + noCheckCert + " -T 8 -qO /dev/null $u/api/version 2>/dev/null ; then B=$u ; break ; fi ; done ; "
		}
	}
	authHeaderInUse := b.Settings.AuthHeader
	// With the cluster's jobs key the init container logs in like the jobs, through the CLI
	// (JobsKeyInit), and gets no admin login, as OpenSVC's database init container does.
	jobsKey := db.JobsKey
	if jobsKey {
		authHeaderInUse = false
	}
	authHeader := ""
	if authHeaderInUse {
		authHeader = " --header=\"Authorization: Basic $" + SecretKeyAPIAuthHeader + "\""
	}
	// MariaDB's !includedir is non-recursive, so only conf.d fragments are copied in; those
	// reference ./.system/... paths under the datadir that mariadbd needs pre-created (OpenSVC's
	// moduleset does this via directory resources; nothing analogous exists for K8s).
	// .system/jobs is where the dbjobs launcher cleans up stale *.run dirs each cycle.
	systemDirs := "/var/lib/mysql/.system/tmp /var/lib/mysql/.system/logs " +
		"/var/lib/mysql/.system/repl /var/lib/mysql/.system/innodb/undo " +
		"/var/lib/mysql/.system/innodb/redo /var/lib/mysql/.system/aria " +
		"/var/lib/mysql/.system/jobs"
	// The server is found by its host -- the domain-qualified name when prov-net-cni is on -- not
	// the bare name.
	serverPath := d.Name + b.Settings.Domain
	// Bounded so an unreachable repman can't hang the init container forever. "-T", not the GNU
	// "--timeout"/"--tries" long forms: those aren't listed in busybox's own `wget --help`, and
	// depending on undocumented behavior of a floating base image tag is fragile. "-T SEC" is
	// documented and bounds both the connect and read phases.
	remoteFetchCmd := "wget" + noCheckCert + " -T 8 -qO /tmp/config.tar.gz" + authHeader + " " + baseRef + "/api/clusters/" + ns + "/servers/" + serverPath + "/" + db.Port + "/config"

	// need-config-fetch mirrors OpenSVC's own bootstrap gate exactly: prov-db-start-fetch-config is
	// read live, server-side, on every bootstrap attempt, not baked into this command at
	// Deployment-build time -- toggling it takes effect on the pod's next restart, no reprovision
	// required. wget treats the endpoint's HTTP 500 ("no fetch needed") as a failure, so an
	// unreachable repman and "fetch not needed" both skip the fetch the same way.
	needFetchCmd := "wget" + noCheckCert + " -T 8 -qO /dev/null" + authHeader + " " + baseRef + "/api/clusters/" + ns + "/servers/" + serverPath + "/" + db.Port + "/need-config-fetch"
	jobsKeyInit := b.JobsKeyInit(db.Port, serverPath, noCheckCert, baseRef, layout)
	jobsKeyPrep := ""
	if jobsKey {
		needFetchCmd, remoteFetchCmd, jobsKeyPrep = jobsKeyInit.Need, jobsKeyInit.Fetch, jobsKeyInit.Prep
	}

	// Mirrors OpenSVC's own bootstrap script: fetch into a scratch dir, and only on a successful
	// fetch *and* extract, clear the persisted /etc/mysql/conf.d and /docker-entrypoint-initdb.d
	// (subPath mounts of the same PVC as /var/lib/mysql, not emptyDir) and replace them -- so a
	// variable removed server-side actually disappears, and any failure leaves the last successful
	// boot's config untouched. The wipe excludes replication-manager-cli: it's fetched separately
	// below and shouldn't be destroyed by a config refresh whose own CLI re-fetch happens to fail.
	//
	// service-dirs-v1 (#2395) installs what OpenSVC installs: it clears
	// /etc/mysql/replication-manager.d/* and conf.d/* and copies the archive's whole etc/mysql over
	// /etc/mysql (custom.d and what an operator added stay; same-name files are overwritten).
	clearEtc := "rm -f /etc/mysql/conf.d/*.cnf 2>/dev/null; "
	copyEtc := "cp /tmp/cfg/etc/mysql/conf.d/*.cnf /etc/mysql/conf.d/ 2>/dev/null; "
	if layout == LayoutServiceDirs {
		clearEtc = "rm -f /etc/mysql/replication-manager.d/* /etc/mysql/conf.d/* 2>/dev/null; "
		copyEtc = "cp -a /tmp/cfg/etc/mysql/. /etc/mysql/ 2>/dev/null; "
	}
	// On service-dirs-v1 the first install fetches whatever need-config-fetch answers. The route returns 500
	// for a server that carries the no-config-fetch cookie (prov-db-start-fetch-config = false) or is
	// ignored: on a legacy volume that only skipped the refresh, but on a volume with no configuration yet
	// it would skip the install, leave /etc/mysql empty and keep the Pod in Init behind the guard below,
	// with no state saying why. Nothing else populates etc/mysql on Kubernetes, unlike the OpenSVC service
	// directory, so the route is asked only for a refresh (a usable my.cnf is on the volume). Legacy volumes
	// keep the gate they had.
	fetchGate := needFetchCmd
	if layout == LayoutServiceDirs {
		fetchGate = "{ [ ! -s /etc/mysql/my.cnf ] || " + needFetchCmd + " 2>/dev/null; }"
	}
	applyConfig := "if " + fetchGate + " 2>/dev/null; then " +
		"if " + remoteFetchCmd + " 2>/dev/null; then " +
		"if tar xzf /tmp/config.tar.gz -C /tmp/cfg 2>/dev/null; then " +
		clearEtc +
		"find /docker-entrypoint-initdb.d -mindepth 1 ! -name replication-manager-cli -delete 2>/dev/null; " +
		copyEtc +
		"cp -r /tmp/cfg/init/. /docker-entrypoint-initdb.d/ 2>/dev/null; " +
		"fi; fi; fi"

	// The configuration guard of service-dirs-v1 (#2395). The fetch above is best effort by design: a
	// failed first fetch must not become a database that starts on the image's defaults, because
	// /etc/mysql is then an empty volume directory that hides the image's own configuration and the
	// server would initialise new system files next to the existing data. After the fetch attempt, and
	// whatever its outcome, the database may start only if a usable tree is on the volume: a non-empty
	// my.cnf and a conf.d with entries. A later refresh that fails still finds the last installed tree
	// and passes; a first install that fails does not, so the pod stays in Init until the fetch works.
	// Legacy volumes keep the behaviour they had.
	configGuard := ""
	if layout == LayoutServiceDirs {
		configGuard = " ; if [ ! -s /etc/mysql/my.cnf ] || [ -z \"$(ls -A /etc/mysql/conf.d 2>/dev/null)\" ]; then " +
			"echo \"ERROR: no usable configuration in /etc/mysql (my.cnf missing or empty, or conf.d empty): " +
			"the database is not started; the init container is retried\" >&2; exit 1; fi"
	}

	var initEnv []apiv1.EnvVar
	if authHeaderInUse {
		initEnv = b.authHeaderEnv()
	}
	if jobsKey {
		initEnv = jobsKeyInit.Env
	}

	dbSecurityContext, runtimeChown, jobsSecurityContext := DBIdentity(d)
	// OpenSVC's bootstrap hands the data volume to its owner after a successful configuration fetch (by
	// default at every start): the configured owner, or the legacy 999:999 when it is not managed. The .system
	// directories created above are root-owned, which a non-root database process (prov-db-run-as-uid) cannot
	// use. Only the new layout follows OpenSVC here: a legacy volume keeps its rendering and its behaviour.
	if layout == LayoutServiceDirs && runtimeChown == "" {
		runtimeChown = DatadirChown(d.Volume.User, d.Volume.Group)
	}

	dbVolumeMounts := append([]apiv1.VolumeMount{mounts.Data()}, mounts.Etc(false)...)
	podVolumes := []apiv1.Volume{
		{
			Name: DatabaseVolumeName(d.Name),
			VolumeSource: apiv1.VolumeSource{
				PersistentVolumeClaim: &apiv1.PersistentVolumeClaimVolumeSource{
					ClaimName: DatabasePVCName(ns, d.Name),
				},
			},
		},
	}
	if dbSecurityContext != nil {
		// Explicit run-as user: see DatabaseRunVolumeName.
		dbVolumeMounts = append(dbVolumeMounts, apiv1.VolumeMount{Name: DatabaseRunVolumeName(d.Name), MountPath: "/run/mysqld"})
		podVolumes = append(podVolumes, apiv1.Volume{
			Name:         DatabaseRunVolumeName(d.Name),
			VolumeSource: apiv1.VolumeSource{EmptyDir: &apiv1.EmptyDirVolumeSource{}},
		})
	}

	// The CLI for the dbjobs container, fetched to a temp file first. With the jobs key it was fetched before the config
	// (JobsKeyInit): only copied here.
	cliTail := " ; wget" + noCheckCert + " -T 8 -qO /tmp/replication-manager-cli.new " + baseRef + "/static/configurator/bin/replication-manager-cli 2>/dev/null && cp /tmp/replication-manager-cli.new /docker-entrypoint-initdb.d/replication-manager-cli 2>/dev/null"
	if jobsKey {
		cliTail = jobsKeyInit.Tail
	}

	// MKDIR_STATUS is the only thing that determines this container's exit code. Kubernetes init
	// containers have no "optional" resource flag like OpenSVC's (a nonzero exit always blocks the
	// pod), so everything after mkdir -- config fetch/apply, CLI fetch, chmod -- is unconditional
	// and best-effort by construction instead.
	cmd := []string{
		"sh", "-c",
		"mkdir -p /tmp/cfg /docker-entrypoint-initdb.d " + systemDirs +
			" ; MKDIR_STATUS=$? ; " +
			pickBase +
			jobsKeyPrep +
			applyConfig +
			// replication-manager-cli persists across restarts like conf.d/init above -- a failed
			// fetch just means it isn't refreshed, not missing. Fetched to a temp file first, copied
			// into place only on success: busybox wget's "-qO" has no atomic rename, so a connection
			// dropped mid-transfer would otherwise corrupt a previously-good cached binary in place.
			cliTail +
			" ; chmod +x /docker-entrypoint-initdb.d/replication-manager-cli /docker-entrypoint-initdb.d/dbjobs_new /docker-entrypoint-initdb.d/dbjobs_launcher_with_sigterm 2>/dev/null" +
			runtimeChown +
			configGuard +
			" ; exit \"$MKDIR_STATUS\"",
	}
	// Subdomain/role label are gated on prov-net-cni so a cluster that hasn't opted in gets
	// byte-identical Deployments to before; the role label must match EnsureHeadlessService's
	// selector.
	var subdomain string
	podLabels := map[string]string{
		"app": "repication-manager",
		"tag": d.Name,
	}
	if b.Settings.NetCNI {
		subdomain = HeadlessServiceName
		podLabels[RoleLabel] = RoleDB
	}
	image := d.Delivery.Image
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name: d.Name,
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: int32Ptr(1),
			// Recreate, not the inherited RollingUpdate: with one replica the default creates the
			// new Pod BEFORE the old one is stopped, so two database processes could share the
			// datadir (ReadWriteOnce limits attachment per node, not per Pod, and the Pod is pinned
			// to one node). Under Recreate the Deployment controller waits until the old Pods have
			// TERMINATED (their containers stopped, the Pod in a terminal phase) before it creates the
			// new one; the old Pod's API object may still exist for a moment when the new Pod is
			// created, which is not a second running process. Observed with a non-database sentinel
			// Deployment on Kubernetes v1.37 (issue #2389), not yet with a real database. Normal
			// template rollouts only: see WaitPVCConsumersGone for the repman-controlled scale-up
			// and doc/implementation/cluster/KUBERNETES_PROVISIONING.md for the guarantee boundary.
			Strategy: appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType},
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{
					"app": "repication-manager",
					"tag": d.Name,
				},
			},
			Template: apiv1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: podLabels,
				},
				Spec: apiv1.PodSpec{
					Hostname: d.Name,
					// Hostname+Subdomain, paired with the headless Service, is what makes CoreDNS
					// publish this pod's current real IP.
					Subdomain: subdomain,
					NodeSelector: map[string]string{
						"kubernetes.io/hostname": nodeHostnameLabel,
					},
					InitContainers: []apiv1.Container{
						{
							Name:    d.Name + "-init",
							Image:   "alpine",
							Command: cmd,
							Env:     initEnv,
							// SubPaths of the one PVC, not emptyDir (see applyConfig above), matching
							// OpenSVC's {name}/etc/mysql and {name}/init.
							VolumeMounts: append(append([]apiv1.VolumeMount{mounts.Data()}, mounts.Etc(false)...), mounts.Init()),
						},
					},
					Containers: []apiv1.Container{
						{
							Name:            d.Name,
							Image:           image,
							ImagePullPolicy: b.ImagePullPolicy(),
							Resources:       DatabaseContainerResources(d.Resources),
							SecurityContext: dbSecurityContext,
							Ports: []apiv1.ContainerPort{
								{
									Name:          "mysql",
									Protocol:      apiv1.ProtocolTCP,
									ContainerPort: int32(port),
								},
							},
							Env:          append([]apiv1.EnvVar{b.rootPasswordEnv()}, DBAllocatorEnv(db)...),
							VolumeMounts: dbVolumeMounts,
						},
						// dbjobs sidecar: runs share/configurator/overlay/mariadb/generic/init/dbjobs_new (backups, optimize, config
						// refresh), fetched pre-resolved as part of the same archive the init container
						// already applies. Same pod as the DB container, so no netns sharing needed
						// (unlike OpenSVC's own jobs container) -- Kubernetes pods share network by
						// default, and the script connects over TCP.
						{
							Name:      d.Name + "-dbjobs",
							Image:     image,
							Resources: DBJobsContainerResources(),
							// Root whatever the image's own USER is (Percona Server images default to
							// mysql, 1001): dbjobs must read and chown a datadir owned by
							// prov-db-volume-uid (db_owner in dbjobs_new.sh). Only with a managed
							// identity; otherwise the image's own user, as before.
							SecurityContext: jobsSecurityContext,
							// Guarded, not a direct exec: on a legacy volume with nothing ever persisted
							// (a first boot with repman unreachable), /docker-entrypoint-initdb.d is empty
							// -- mariadbd degrades gracefully to the image's own defaults, but a bare exec
							// here would crash-loop this container on a missing file. Idles instead until
							// the next pod restart re-runs the init container. (A service-dirs-v1 pod never
							// gets here without a configuration: its init container fails first.)
							Command: []string{"/bin/sh", "-c",
								"if [ -f /docker-entrypoint-initdb.d/dbjobs_launcher_with_sigterm ]; then " +
									"exec /bin/bash /docker-entrypoint-initdb.d/dbjobs_launcher_with_sigterm; " +
									"else " +
									"echo 'dbjobs_launcher_with_sigterm not found -- no config has ever been successfully persisted for this server; idling until the next pod restart' >&2; " +
									"exec sleep infinity; " +
									"fi"},
							Env: []apiv1.EnvVar{b.rootPasswordEnv()},
							// service-dirs-v1 also mounts /etc/mysql here, like OpenSVC's jobs container
							// ({name}/etc/mysql:/etc/mysql:rw): dbjobs reads $MYSQL_CONF/my.cnf and what it includes.
							VolumeMounts: append([]apiv1.VolumeMount{mounts.Data(), mounts.Init()}, mounts.Etc(true)...),
						},
					},
					Volumes: podVolumes,
				},
			},
		},
	}
	b.AddXtrabackupBundle(dep, d)
	b.AddEnginesBundle(dep, d)
	b.AddJobsKey(dep, d)
	return dep
}

// DBIdentity maps the two independent identity settings to the pod: the database container's
// securityContext (prov-db-run-as-uid, nil when empty), an ownership fix appended to the init
// container's command (prov-db-volume-uid, or 1001 for a Percona Server image; empty when not
// managed), which runs as root like OpenSVC's bootstrap chown, and the dbjobs sidecar's
// securityContext (root whenever any of this is managed; it takes file ownership from the
// datadir: db_owner in dbjobs_new.sh). With nothing managed all three are empty: the pod is what
// it was before these settings (the service-dirs-v1 layout then adds the legacy owner step itself,
// DatabaseDeployment).
func DBIdentity(d orchestrators.ServiceDescription) (db *apiv1.SecurityContext, chown string, jobs *apiv1.SecurityContext) {
	if d.Database.RunAsSet {
		runAsUser, runAsGroup := int64(d.Database.RunAsUID), int64(d.Database.RunAsGID)
		db = &apiv1.SecurityContext{RunAsUser: &runAsUser, RunAsGroup: &runAsGroup}
	}
	if d.Database.VolumeOwnerManaged {
		chown = DatadirChown(d.Volume.User, d.Volume.Group)
	}
	if d.Database.IdentityManaged {
		root := int64(0)
		jobs = &apiv1.SecurityContext{RunAsUser: &root, RunAsGroup: &root}
	}
	return db, chown, jobs
}

// DatadirChown is the init container step that gives /var/lib/mysql to uid:gid. Only entries
// that differ are touched, so a restart of a pod whose volume already matches does not rewrite
// the whole datadir. Best effort like the rest of that command (the init container's exit code is
// only MKDIR_STATUS, and a volume the process can still use must not block the pod), but a
// failure is written to the init container log, where `kubectl logs -c <name>-init` shows why
// mysqld then cannot use the datadir.
func DatadirChown(uid, gid int) string {
	u, g := strconv.Itoa(uid), strconv.Itoa(gid)
	return " ; find /var/lib/mysql \\( ! -user " + u + " -o ! -group " + g + " \\) -exec chown -h " + u + ":" + g + " {} +" +
		" || echo \"WARNING: could not set the owner of /var/lib/mysql to " + u + ":" + g + "\" >&2"
}

// DatabaseMemoryMiB is the memory limit, in MiB, of the database container: the description's
// cap (Resources.MemoryMB, the DBU-tier cap that never goes below prov-db-memory), the value
// OpenSVC renders as `--memory=<n>m --memory-swap=<n>m` on container#db when
// prov-db-docker-run-args-limit is on. Kubernetes reads it everywhere it renders the limit -- the
// provisioning builder, the restart/repull template patch and the native resizer -- and computes
// nothing of its own: no carve-out for dbjobs, no floor. ok is false when there is no value (an
// unparseable prov-db-memory with no DBU tier); docker's `--memory=0m` then means no limit, and so
// no memory limit is set here either.
func DatabaseMemoryMiB(r orchestrators.Resources) (mb int, ok bool) {
	return r.MemoryMB, r.MemoryMB > 0
}

// DatabaseCPUTargetMilli is prov-db-cpu-cores in millicores (1 core per DBU), false when
// unset/unparseable (the container then carries no CPU pair, as before -- memory-only cap).
func DatabaseCPUTargetMilli(r orchestrators.Resources) (int64, bool) {
	if r.CPURequestCores <= 0 {
		return 0, false
	}
	return int64(r.CPURequestCores*1000 + 0.5), true
}

// DatabaseContainerResources returns the DB container's Requests/Limits -- gated by the same
// prov-db-docker-run-args-limit opt-in OpenSVC's own container run_args --memory/--cpus use
// (Resources.OnContainer), so a cluster that has chosen not to cap container resources on OpenSVC
// gets the identical choice honored on Kubernetes.
//
// Memory: the limit is DatabaseMemoryMiB. Request == limit is the existing Kubernetes mechanism
// (the resize target is then unambiguous, as docker's --memory == --memory-swap); OpenSVC itself
// reserves nothing at the orchestrator level, so the value of the request, which the scheduler
// does honor, is tracked as an open parity point (see K8S_DBJOBS_MEMORY.md).
//
// CPU rides the same Requests == Limits pair, from prov-db-cpu-cores, unchanged: CPU/SMT parity
// (the description's CPUCores) is a separate tracked gap.
func DatabaseContainerResources(r orchestrators.Resources) apiv1.ResourceRequirements {
	if !r.OnContainer {
		return apiv1.ResourceRequirements{}
	}
	rl := apiv1.ResourceList{}
	if mb, ok := DatabaseMemoryMiB(r); ok {
		rl[apiv1.ResourceMemory] = resource.MustParse(strconv.Itoa(mb) + "Mi")
	}
	if cpuMilli, ok := DatabaseCPUTargetMilli(r); ok {
		rl[apiv1.ResourceCPU] = *resource.NewMilliQuantity(cpuMilli, resource.DecimalSI)
	}
	if len(rl) == 0 {
		return apiv1.ResourceRequirements{}
	}
	return apiv1.ResourceRequirements{
		Requests: rl.DeepCopy(),
		Limits:   rl,
	}
}

// DBJobsContainerResources is the dbjobs sidecar's resources: none. OpenSVC's jobs container
// carries only prov-db-jobs-docker-run-args, whose default is `--ulimit nofile=262144:262144`: no
// memory or CPU limit and no reservation. Kubernetes sets none either. The dbjobs memory limit
// that used to be set here was OOMKilled during the configuration print at 128Mi (#2369) and has
// no OpenSVC counterpart. Translating an operator's own resource arguments in
// prov-db-jobs-docker-run-args to the sidecar is a separate tracked gap.
func DBJobsContainerResources() apiv1.ResourceRequirements {
	return apiv1.ResourceRequirements{}
}

// DBJobsContainerName is the dbjobs sidecar's container name convention (DatabaseDeployment).
func DBJobsContainerName(dbContainerName string) string {
	return dbContainerName + "-dbjobs"
}

// EnginesBundleSizeLimit and XtrabackupBundleSizeLimit bound the bundles' emptyDirs.
const EnginesBundleSizeLimit = "1Gi"
const XtrabackupBundleSizeLimit = "256Mi"

// AddEnginesBundle adds the bundle's emptyDir, its init container and, on the database
// container, the read-only mount, the plugin directory and the library path. An emptyDir lives
// with the pod: a new pod fetches the engines again. The description's engines are the ones a
// Kubernetes server is given (MCS is not: describeDatabaseForKubernetes), and no command means
// the bundle is not rendered (its error was logged when the description was built).
func (b *Backend) AddEnginesBundle(dep *appsv1.Deployment, d orchestrators.ServiceDescription) {
	if len(d.Database.Engines) == 0 || d.Database.EnginesCommand == "" {
		return
	}
	volume := d.Name + "-engines"
	limit := resource.MustParse(EnginesBundleSizeLimit)
	root := int64(0)
	spec := &dep.Spec.Template.Spec
	spec.Volumes = append(spec.Volumes, apiv1.Volume{
		Name:         volume,
		VolumeSource: apiv1.VolumeSource{EmptyDir: &apiv1.EmptyDirVolumeSource{SizeLimit: &limit}},
	})
	spec.InitContainers = append(spec.InitContainers, apiv1.Container{
		Name:            d.Name + "-engines",
		Image:           d.Delivery.Image,
		ImagePullPolicy: b.ImagePullPolicy(),
		Command:         []string{"/bin/sh", "-c", d.Database.EnginesCommand},
		SecurityContext: &apiv1.SecurityContext{RunAsUser: &root, RunAsGroup: &root},
		VolumeMounts:    []apiv1.VolumeMount{{Name: volume, MountPath: "/bundle"}},
	})
	for i := range spec.Containers {
		if spec.Containers[i].Name == d.Name {
			c := &spec.Containers[i]
			c.VolumeMounts = append(c.VolumeMounts, apiv1.VolumeMount{Name: volume, MountPath: orchestrators.EnginesBundleMount, ReadOnly: true})
			c.Env = append(c.Env, apiv1.EnvVar{Name: "LD_LIBRARY_PATH", Value: orchestrators.EnginesBundleLibraryPath()})
			c.Args = append(c.Args, orchestrators.EnginesBundleServerArgs())
		}
		if spec.Containers[i].Name == d.Name+"-dbjobs" {
			// the config check of the jobs (as OpenSVC's jobs container)
			c := &spec.Containers[i]
			c.VolumeMounts = append(c.VolumeMounts, apiv1.VolumeMount{Name: volume, MountPath: orchestrators.EnginesBundleMount, ReadOnly: true})
		}
	}
}

// AddXtrabackupBundle adds, when the injection is on, the bundle emptyDir, the helper init
// container (the only one that can write it) and the read-only mount in the dbjobs sidecar.
// Called on the finished Deployment so that the pod without the setting is untouched; no command
// means the bundle is not rendered (its error was logged when the description was built).
func (b *Backend) AddXtrabackupBundle(dep *appsv1.Deployment, d orchestrators.ServiceDescription) {
	image := d.Database.XtrabackupImage
	if image == "" || d.Database.XtrabackupCommand == "" {
		return
	}
	volume := d.Name + "-xtrabackup"
	limit := resource.MustParse(XtrabackupBundleSizeLimit)
	root := int64(0)
	spec := &dep.Spec.Template.Spec
	spec.Volumes = append(spec.Volumes, apiv1.Volume{
		Name:         volume,
		VolumeSource: apiv1.VolumeSource{EmptyDir: &apiv1.EmptyDirVolumeSource{SizeLimit: &limit}},
	})
	spec.InitContainers = append(spec.InitContainers, apiv1.Container{
		Name:            d.Name + "-xtrabackup",
		Image:           image,
		ImagePullPolicy: b.ImagePullPolicy(),
		Command:         []string{"/bin/sh", "-c", d.Database.XtrabackupCommand},
		SecurityContext: &apiv1.SecurityContext{RunAsUser: &root, RunAsGroup: &root},
		VolumeMounts:    []apiv1.VolumeMount{{Name: volume, MountPath: "/bundle"}},
	})
	for i := range spec.Containers {
		if spec.Containers[i].Name == d.Name+"-dbjobs" {
			spec.Containers[i].VolumeMounts = append(spec.Containers[i].VolumeMounts,
				apiv1.VolumeMount{Name: volume, MountPath: orchestrators.XtrabackupBundleMount, ReadOnly: true})
			if d.Database.XtrabackupPath != "" {
				spec.Containers[i].Env = append(spec.Containers[i].Env, apiv1.EnvVar{Name: "PATH", Value: d.Database.XtrabackupPath})
			}
		}
	}
}

// EnsureNamespace creates the namespace, best effort: a least-privilege RBAC setup may lack
// "namespaces" verbs entirely, so Create() can be Forbidden even when the namespace already
// exists. A genuinely missing namespace still surfaces at the PVC/Deployment/Service creates.
func (b *Backend) EnsureNamespace(client kclient.Interface, name string) {
	namespace := &apiv1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
	_, err := client.CoreV1().Namespaces().Create(context.TODO(), namespace, metav1.CreateOptions{})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		b.Log(config.LvlWarn, "Cannot create namespace %s ", err)
	}
}
