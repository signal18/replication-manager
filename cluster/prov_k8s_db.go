package cluster

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/config/credstore"
	"github.com/signal18/replication-manager/utils/state"
	appsv1 "k8s.io/api/apps/v1"
	apiv1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ktypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
)

// k8sPatchSecretValues creates or updates the cluster's shared Secret with
// the given key/value pairs. Update path is a merge Patch, not Update():
// Update() requires the current resourceVersion, which a freshly-built
// object never has; a merge Patch also leaves any other key already on the
// Secret (e.g. the other credential) untouched.
func (cluster *Cluster) k8sPatchSecretValues(client kubernetes.Interface, values map[string]string) error {
	if err := cluster.k8sPatchSecretValuesRaw(context.TODO(), client, values); err != nil {
		return err
	}
	// the values set go to the credential stores, never read back (#2227 rule 7)
	for k, v := range values {
		cluster.reportOrchestratorSecret("env", k, v)
	}
	return nil
}

// k8sPatchSecretValuesRaw creates or merge-patches the cluster's shared Secret with the given
// key/value pairs, WITHOUT reporting them to the credential stores. The StoreWriter copy path
// (k8sStore, #2356) uses it: the version queue is already the store copy, so a report would
// loop the orchestrator's value back into the stores. Update path is a merge Patch, not
// Update() (which requires the current resourceVersion a freshly-built object never has); a
// merge Patch also leaves any other key already on the Secret untouched.
func (cluster *Cluster) k8sPatchSecretValuesRaw(ctx context.Context, client kubernetes.Interface, values map[string]string) error {
	return cluster.k8sPatchNamedSecretRaw(ctx, client, cluster.Name, k8sClusterSecretName(cluster.Name), values)
}

// k8sPatchNamedSecretRaw is k8sPatchSecretValuesRaw on any Secret: namespace/name (the server
// level's repman-system goes through it too).
func (cluster *Cluster) k8sPatchNamedSecretRaw(ctx context.Context, client kubernetes.Interface, namespace, name string, values map[string]string) error {
	secretsClient := client.CoreV1().Secrets(namespace)
	secret := &apiv1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
		},
		Type:       apiv1.SecretTypeOpaque,
		StringData: values,
	}
	_, err := secretsClient.Create(ctx, secret, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		// json.Marshal, not manual string concatenation: a credential can
		// contain arbitrary characters, and Go's own quoting syntax
		// (strconv.Quote) isn't guaranteed identical to JSON's.
		patch, marshalErr := json.Marshal(struct {
			StringData map[string]string `json:"stringData"`
		}{StringData: values})
		if marshalErr != nil {
			return marshalErr
		}
		_, err = secretsClient.Patch(ctx, name, ktypes.MergePatchType, patch, metav1.PatchOptions{})
	}
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Cannot provision Kubernetes secret %s ", err)
		return err
	}
	return nil
}

// k8sEnsureDatabaseSecret is k8sPatchSecretValues for just
// MYSQL_ROOT_PASSWORD. Takes password explicitly rather than reading
// s.Pass, so ProvisionRotatePasswords (prov.go) can call it directly with
// the freshly rotated value.
func (cluster *Cluster) k8sEnsureDatabaseSecret(client kubernetes.Interface, password string) error {
	// through the store writer, which keeps the superseded value in <KEY>_OLD (#2356), then the
	// stores get the value (rule 7), as k8sPatchSecretValues does
	if _, err := cluster.k8sStore().writeWith(context.TODO(), client, []credstore.StoreItem{{
		Entry: orchestratorStoreEntry, Key: k8sSecretKeyRootPassword, Version: cluster.selfVersion(password),
	}}, cluster.storeTimeout()); err != nil {
		return err
	}
	cluster.reportOrchestratorSecret("env", k8sSecretKeyRootPassword, password)
	return nil
}

// k8sAPIAuthHeaderValue computes the base64 "admin:<password>" Basic Auth
// value the init container's bootstrap wget calls send. Uses "admin",
// falling back to the default password "repman" -- same convention as
// every other bootstrap credential injection in this codebase. Returns ""
// when api-credentials-secure-config is off, since the endpoint doesn't
// enforce auth in that case and embedding a real credential regardless
// would be needless exposure.
func k8sAPIAuthHeaderValue(cluster *Cluster) string {
	if !cluster.Conf.APISecureConfig {
		return ""
	}
	adminPass := "repman"
	if u, ok := cluster.GetAPIUsers()["admin"]; ok {
		adminPass = u.Password
	}
	return base64.StdEncoding.EncodeToString([]byte("admin:" + adminPass))
}

// k8sCurrentReplicaSet returns the Deployment's CURRENT ReplicaSet -- the one
// with the highest "deployment.kubernetes.io/revision" annotation among the
// ReplicaSets it owns. That revision counter is assigned by the Deployment
// controller itself each time the Pod template changes, so it is the
// authoritative "this is the desired generation" marker (the same one
// `kubectl rollout history` reads) -- unlike Pod phase alone, it survives a
// RollingUpdate window where an OLD-generation Pod is still Running while the
// NEW-generation Pod is still Pending (e.g. an RWO PVC blocking the new Pod
// from scheduling until the old one releases it -- exactly the scenario a
// label+phase-only lookup gets wrong). Returns (nil, nil), not an error, when
// the Deployment does not yet own any ReplicaSet (not rolled out yet).
func (cluster *Cluster) k8sCurrentReplicaSet(ctx context.Context, client kubernetes.Interface, dep *appsv1.Deployment) (*appsv1.ReplicaSet, error) {
	sel, err := metav1.LabelSelectorAsSelector(dep.Spec.Selector)
	if err != nil {
		return nil, err
	}
	rsList, err := client.AppsV1().ReplicaSets(cluster.Name).List(ctx, metav1.ListOptions{LabelSelector: sel.String()})
	if err != nil {
		return nil, err
	}
	var current *appsv1.ReplicaSet
	currentRev := int64(-1)
	for i := range rsList.Items {
		rs := &rsList.Items[i]
		owned := false
		for _, ref := range rs.OwnerReferences {
			if ref.UID == dep.UID {
				owned = true
				break
			}
		}
		if !owned {
			continue
		}
		rev, _ := strconv.ParseInt(rs.Annotations["deployment.kubernetes.io/revision"], 10, 64)
		if rev > currentRev {
			currentRev = rev
			current = rs
		}
	}
	return current, nil
}

// k8sContainerReady reports whether the named container is Ready in the
// Pod's own status -- Running Phase alone does not mean the DB container
// itself has passed its readiness probe.
func k8sContainerReady(pod *apiv1.Pod, containerName string) bool {
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name == containerName {
			return cs.Ready
		}
	}
	return false
}

// k8sFindDatabasePod finds the live Pod backing a server's Deployment,
// controller-aware: Deployment -> its CURRENT ReplicaSet (k8sCurrentReplicaSet)
// -> exactly one non-terminating, Running, DB-container-Ready Pod OWNED by
// that ReplicaSet. A label+phase-only lookup (the previous implementation)
// can select an old-generation Pod that is still Running while its
// replacement (new ReplicaSet) is still Pending -- e.g. an RWO PVC blocking
// the new Pod from scheduling until the old one releases it -- and resizing
// or confirming against that old Pod would target a Pod already on its way
// out while the replacement serves traffic at the OLD memory limit.
//
// Zero or multiple eligible candidates both return (nil, nil), not an error:
// callers that need "cannot confirm" vs. "confirmed absent" to differ check
// for a nil Pod explicitly, and every caller of this function already treats
// a nil Pod as "wait / cannot confirm" rather than a hard failure. A missing
// Deployment or ReplicaSet (not provisioned/rolled out yet) is the same
// "cannot confirm" case, not an error.
func (cluster *Cluster) k8sFindDatabasePod(ctx context.Context, client kubernetes.Interface, s *ServerMonitor) (*apiv1.Pod, error) {
	dep, err := client.AppsV1().Deployments(cluster.Name).Get(ctx, s.Name, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	rs, err := cluster.k8sCurrentReplicaSet(ctx, client, dep)
	if err != nil {
		return nil, err
	}
	if rs == nil {
		return nil, nil
	}
	pods, err := client.CoreV1().Pods(cluster.Name).List(ctx, metav1.ListOptions{
		LabelSelector: "app=repication-manager,tag=" + s.Name,
	})
	if err != nil {
		return nil, err
	}
	var candidate *apiv1.Pod
	for i := range pods.Items {
		p := &pods.Items[i]
		if p.DeletionTimestamp != nil || p.Status.Phase != apiv1.PodRunning {
			continue
		}
		owned := false
		for _, ref := range p.OwnerReferences {
			if ref.UID == rs.UID {
				owned = true
				break
			}
		}
		if !owned {
			continue // belongs to an old/other ReplicaSet, not the Deployment's current one
		}
		if !k8sContainerReady(p, s.Name) {
			continue
		}
		if candidate != nil {
			return nil, nil // ambiguous: more than one eligible Pod, cannot confirm a single target
		}
		candidate = p
	}
	return candidate, nil
}

// k8sResourceSensorCheckEveryNHeartbeats throttles the Deployment/Pod reads behind
// WARN0212/WARN0215 to a slow cadence; PreserveState keeps the state alive on the
// ticks in between so it does not flap (pstates contract).
const k8sResourceSensorCheckEveryNHeartbeats = 30

// k8sResourceSensorFreshnessWindow is how stale the last successful DBU reading
// (server.DBUConsumed.WindowEnd) may be before the sensor is considered not
// actually delivering data. Generous relative to the dbjobs launcher's own ~60s
// push cadence so a couple of missed/slow cycles don't flap WARN0215.
const k8sResourceSensorFreshnessWindow = resourceSensorFreshnessWindow // one notion of "stale" for every orchestrator

// CheckK8SResourceSensor observes, from the Kubernetes API, whether the DBU
// resource sensor can actually run -- both the provisioning-time precondition
// and the ongoing runtime reality, not just the Deployment template boolean:
//
//   - WARN0212: the database Deployment must carry shareProcessNamespace (so
//     the sidecar reads the DB cgroup via /proc/<pid>/root). Missing means the
//     namespace policy (PodSecurity) forbade it at provision, so provisioning
//     fell back without it. Cluster-scoped: the namespace policy applies to
//     every server alike, so one missing Deployment is enough to raise it.
//   - WARN0215: per-server runtime prerequisites -- the DB Pod is Running, the
//     dbjobs sidecar (the container that actually runs collect_dbu) is Ready,
//     and a reading has arrived within k8sResourceSensorFreshnessWindow. A
//     Deployment can carry the shareProcessNamespace policy correctly and
//     still not be delivering real data (Pod not scheduled yet, dbjobs
//     crash-looping, sensor silently failing every push).
//
// Both are derived from live state (not a stored flag), so they clear by
// themselves once the underlying condition is fixed and this re-observes it.
func (cluster *Cluster) CheckK8SResourceSensor() {
	if !cluster.Conf.MonitoringSystemResources || cluster.GetOrchestrator() != config.ConstOrchestratorKubernetes {
		return
	}
	// Slow cadence: only hit the API every N heartbeats, preserve in between.
	if cluster.StateMachine.GetHeartbeats()%k8sResourceSensorCheckEveryNHeartbeats != 0 {
		cluster.GetStateMachine().PreserveState("WARN0212")
		cluster.GetStateMachine().PreserveState("WARN0215")
		return
	}
	client, err := cluster.K8SConnectAPI()
	if err != nil {
		cluster.GetStateMachine().PreserveState("WARN0212") // API unreachable: keep the last verdict
		cluster.GetStateMachine().PreserveState("WARN0215")
		return
	}
	cluster.checkK8SResourceSensorWithClient(client)
}

// checkK8SResourceSensorWithClient is the *WithClient testable half of
// CheckK8SResourceSensor (same split as every other prov_k8s_*.go entry
// point) -- everything past the cadence throttle and the K8SConnectAPI call.
func (cluster *Cluster) checkK8SResourceSensorWithClient(client kubernetes.Interface) {
	ctx, cancel := context.WithTimeout(context.Background(), k8sAPICallTimeout)
	defer cancel()

	// The Deployment-policy scan (WARN0212, cluster-scoped) and the per-server
	// runtime scan (WARN0215) are tracked independently across the WHOLE loop:
	// a confirmed runtime problem on one server must never cut the scan short
	// and leave a LATER server's missing shareProcessNamespace undiscovered,
	// so both warnings stay cluster-wide-accurate for this pass regardless of
	// which server triggers which condition.
	spnMissing := false
	deploymentPolicyUnconfirmed := false
	runtimeBroken := false
	runtimeUnconfirmed := false
	var runtimeBrokenURL, runtimeBrokenReason, firstUnconfirmedURL string

	for _, s := range cluster.Servers {
		if s == nil || !s.HasProvisionCookie() {
			continue
		}
		dep, err := client.AppsV1().Deployments(cluster.Name).Get(ctx, s.Name, metav1.GetOptions{})
		if err != nil {
			// A transient Get failure verifies NEITHER prerequisite for this
			// server: it must not be allowed to silently clear a real,
			// previously-known WARN0212 (the policy could not be re-checked)
			// nor look confirmed-good on WARN0215 just because this pass
			// could not check either.
			deploymentPolicyUnconfirmed = true
			runtimeUnconfirmed = true
			if firstUnconfirmedURL == "" {
				firstUnconfirmedURL = s.URL
			}
			continue
		}
		if spn := dep.Spec.Template.Spec.ShareProcessNamespace; spn == nil || !*spn {
			spnMissing = true
			continue // still worth checking other servers' runtime prerequisites below
		}
		if runtimeBroken {
			// Already have a confirmed runtime problem to report this pass --
			// keep walking the loop for the Deployment-policy scan above,
			// just skip the (redundant) runtime check itself.
			continue
		}
		verdict, reason := cluster.k8sResourceSensorRuntimeIssue(ctx, client, s)
		switch verdict {
		case k8sSensorBroken:
			runtimeBroken = true
			runtimeBrokenURL, runtimeBrokenReason = s.URL, reason
		case k8sSensorUnconfirmed:
			runtimeUnconfirmed = true
			if firstUnconfirmedURL == "" {
				firstUnconfirmedURL = s.URL
			}
		}
	}

	if spnMissing {
		// A positively-confirmed missing capability always wins over an
		// unrelated inconclusive check on some OTHER server this same pass --
		// an unconfirmed condition elsewhere must never suppress a confirmed
		// one (finding: a real db1 failure was being swallowed by a
		// transient db2 API/RBAC error in the same scan).
		cluster.SetState("WARN0212", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0212"], cluster.Name), ErrFrom: "CONF"})
	} else if deploymentPolicyUnconfirmed {
		cluster.GetStateMachine().PreserveState("WARN0212")
	}

	switch {
	case runtimeBroken:
		cluster.SetState("WARN0215", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0215"], runtimeBrokenURL, runtimeBrokenReason), ErrFrom: "CONF"})
	case runtimeUnconfirmed:
		// Explicitly SET (not merely preserved): a service whose sensor has
		// never been positively verified -- newly provisioned, or every check
		// so far has been inconclusive (missing/ambiguous Pod, API error) --
		// must get a tracked non-ready state from its very FIRST observation,
		// not only once a pre-existing WARN0215 already happens to exist
		// (PreserveState is a no-op when there is nothing to preserve).
		cluster.SetState("WARN0215", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0215"], firstUnconfirmedURL, "sensor state not yet verified"), ErrFrom: "CONF"})
	}
}

// k8sSensorRuntimeVerdict distinguishes a positively-confirmed sensor problem
// from "could not check this pass" -- the two must never be conflated, or a
// transient API hiccup would silently clear a real WARN0215.
type k8sSensorRuntimeVerdict int

const (
	k8sSensorHealthy k8sSensorRuntimeVerdict = iota
	k8sSensorUnconfirmed
	k8sSensorBroken
)

// k8sResourceSensorRuntimeIssue checks the runtime prerequisites the DBU sensor
// needs beyond the Deployment's shareProcessNamespace policy: a Running DB Pod,
// a Ready dbjobs sidecar, and a reading fresh enough to prove the sensor is
// actually delivering data, not just theoretically able to. An API error, an
// ambiguous Pod set, or a not-yet-scheduled Pod is k8sSensorUnconfirmed --
// distinct from k8sSensorHealthy -- so the caller preserves rather than clears
// the existing state.
func (cluster *Cluster) k8sResourceSensorRuntimeIssue(ctx context.Context, client kubernetes.Interface, s *ServerMonitor) (k8sSensorRuntimeVerdict, string) {
	pod, err := cluster.k8sFindDatabasePod(ctx, client, s)
	if err != nil {
		return k8sSensorUnconfirmed, ""
	}
	if pod == nil {
		return k8sSensorUnconfirmed, ""
	}
	jobsName := s.Name + "-dbjobs"
	jobsFound := false
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name != jobsName {
			continue
		}
		jobsFound = true
		if !cs.Ready {
			return k8sSensorBroken, fmt.Sprintf("dbjobs sidecar %s is not Ready on Pod %s", jobsName, pod.Name)
		}
	}
	if !jobsFound {
		return k8sSensorBroken, fmt.Sprintf("dbjobs sidecar container %s not found on Pod %s", jobsName, pod.Name)
	}
	if s.DBUConsumed == nil {
		return k8sSensorBroken, "no DBU reading has ever been received"
	}
	// resourceReadingAge, not time.Since(s.DBUConsumed.WindowEnd): prefers ReceivedAt
	// (repman's own clock, stamped on ingest) so a skewed sensor clock cannot make a
	// stale reading look fresh to this check either -- same clock CheckResourceConsumed's
	// ResourceReadingStale() already uses for the orchestrator-agnostic WARN0218 gate.
	if age, _ := s.resourceReadingAge(); age > k8sResourceSensorFreshnessWindow {
		return k8sSensorBroken, fmt.Sprintf("last DBU reading is %s old (window %s)", age.Round(time.Second), k8sResourceSensorFreshnessWindow)
	}
	return k8sSensorHealthy, ""
}

// k8sWaitBeforeCreatingDeployment is the scale-up guard for a Deployment that is about to be CREATED
// (it starts at one replica, so it never goes through k8sStartDatabaseServiceWithWait). When the
// Deployment does not exist yet, it waits (bounded) until no Pod references the PVC claims of its Pod
// template: a foreground delete followed by NotFound is control-plane evidence that the Deployment and
// its dependent API objects are gone, not a proof for a Pod an earlier, external or failed operation
// left behind. An existing Deployment (running, stopped or being deleted) is not created again, so
// nothing is waited for: the Create then reports AlreadyExists and k8sExistingDeploymentUsable decides.
// A Deployment that cannot be read is an error, never a go-ahead.
func (cluster *Cluster) k8sWaitBeforeCreatingDeployment(client kubernetes.Interface, deployment *appsv1.Deployment, timeout, poll time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), k8sAPICallTimeout)
	_, err := client.AppsV1().Deployments(cluster.Name).Get(ctx, deployment.Name, metav1.GetOptions{})
	cancel()
	if err == nil {
		return nil
	}
	if !apierrors.IsNotFound(err) {
		return fmt.Errorf("cannot read Deployment %s before creating it: %w", deployment.Name, err)
	}
	return cluster.k8sWaitPVCConsumersGone(client, k8sDeploymentPVCClaims(deployment, k8sDatabasePVCName(cluster.Name, deployment.Name)), timeout, poll)
}

// k8sExistingDeploymentUsable says whether the Deployment a Create reported as already existing can
// stand for a successful provisioning: it must be readable and not being deleted. A Deployment with a
// deletion timestamp (a foreground delete still waiting for its Pods) vanishes when that completes, so
// accepting it would report success and leave no database.
func (cluster *Cluster) k8sExistingDeploymentUsable(client kubernetes.Interface, name string) error {
	ctx, cancel := context.WithTimeout(context.Background(), k8sAPICallTimeout)
	defer cancel()
	dep, err := client.AppsV1().Deployments(cluster.Name).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("Deployment %s already exists but cannot be read: %w", name, err)
	}
	if dep.DeletionTimestamp != nil {
		return fmt.Errorf("Deployment %s is still being deleted (since %s): wait for its unprovision to complete, then provision again", name, dep.DeletionTimestamp.Format(time.RFC3339))
	}
	return nil
}

// k8sDeploymentLayoutOf derives the PVC layout an existing database Deployment was rendered for from the
// /var/lib/mysql mount of its database container (k8sDBMounts.data): subPath "data" is service-dirs-v1, no
// subPath is legacy. Any other shape (no such container, no such mount, another subPath) is an error,
// never a guess.
func k8sDeploymentLayoutOf(dep *appsv1.Deployment, dbContainerName string) (k8sPVCLayout, error) {
	for _, c := range dep.Spec.Template.Spec.Containers {
		if c.Name != dbContainerName {
			continue
		}
		for _, m := range c.VolumeMounts {
			if m.MountPath != "/var/lib/mysql" {
				continue
			}
			switch m.SubPath {
			case "":
				return k8sLayoutLegacy, nil
			case k8sSvcDataSubPath:
				return k8sLayoutServiceDirs, nil
			}
			return k8sLayoutLegacy, fmt.Errorf("Deployment %s mounts /var/lib/mysql from subPath %q in container %s, a layout this replication-manager does not know", dep.Name, m.SubPath, c.Name)
		}
		return k8sLayoutLegacy, fmt.Errorf("Deployment %s has no /var/lib/mysql mount in container %s: its layout cannot be told", dep.Name, c.Name)
	}
	return k8sLayoutLegacy, fmt.Errorf("Deployment %s has no container %s: its layout cannot be told", dep.Name, dbContainerName)
}

// k8sExistingDeploymentMatchesPVCLayout refuses a Deployment a Create reported as already existing when the
// layout it was rendered for (k8sDeploymentLayoutOf) is not the one read from the PVC (#2395). The two
// drift when the PVC is deleted and recreated under a kept Deployment (the new claim carries the
// service-dirs-v1 annotation, the Pod writes the datadir at the PVC root) or when a Deployment is kept
// across a volume restore: the next provisioning would render the other layout and initialise a new
// datadir beside the real one. The error says what to do; nothing is changed.
func (cluster *Cluster) k8sExistingDeploymentMatchesPVCLayout(client kubernetes.Interface, name, dbContainerName, pvcName string, pvcLayout k8sPVCLayout) error {
	ctx, cancel := context.WithTimeout(context.Background(), k8sAPICallTimeout)
	defer cancel()
	dep, err := client.AppsV1().Deployments(cluster.Name).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("Deployment %s already exists but cannot be read to tell its layout: %w", name, err)
	}
	depLayout, err := k8sDeploymentLayoutOf(dep, dbContainerName)
	if err != nil {
		return err
	}
	if depLayout != pvcLayout {
		return fmt.Errorf("Deployment %s was rendered for the %s layout but PVC %s carries the %s layout: the Pod would write the datadir where the volume has none. Unprovision the server so the Deployment is rendered again for this volume, or restore the volume the Deployment was rendered for", name, depLayout, pvcName, pvcLayout)
	}
	return nil
}

// k8sEnsureDatabasePVC creates the database PVC and returns the layout its Deployment must be rendered
// for (#2395). A PVC that does not exist is created as k8sDatabasePVC built it (the service-dirs-v1
// annotation, or none under the prov-kube-pvc-layout = legacy off-switch) and the layout returned is the
// one actually created, read back from the claim. A PVC that already exists is read, never modified: its
// annotation decides (absent: legacy, the datadir is the PVC root, as before; service-dirs-v1; or an
// error for a value this code does not know). Nothing is inferred from the files on the volume, so a
// legacy volume is never reinterpreted as the new layout.
func (cluster *Cluster) k8sEnsureDatabasePVC(client kubernetes.Interface, pvc *apiv1.PersistentVolumeClaim) (k8sPVCLayout, error) {
	claims := client.CoreV1().PersistentVolumeClaims(cluster.Name)
	ctx, cancel := context.WithTimeout(context.Background(), k8sAPICallTimeout)
	defer cancel()
	created, err := claims.Create(ctx, pvc, metav1.CreateOptions{})
	if err == nil {
		layout, lerr := k8sPVCLayoutOf(created)
		if lerr != nil {
			return k8sLayoutLegacy, lerr
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "Created Kubernetes physical volume claim %q (layout %s).\n", created.GetObjectMeta().GetName(), layout)
		return layout, nil
	}
	if !apierrors.IsAlreadyExists(err) {
		return k8sLayoutLegacy, err
	}
	existing, gerr := claims.Get(ctx, pvc.Name, metav1.GetOptions{})
	if gerr != nil {
		return k8sLayoutLegacy, fmt.Errorf("PVC %s already exists but cannot be read to tell its layout: %w", pvc.Name, gerr)
	}
	layout, lerr := k8sPVCLayoutOf(existing)
	if lerr != nil {
		return k8sLayoutLegacy, lerr
	}
	if layout == k8sLayoutLegacy {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn, "PVC %s has no %s annotation (created before the service-directories layout, or with prov-kube-pvc-layout = legacy): the database is provisioned on it with the legacy layout, datadir at the PVC root. It is not migrated.", pvc.Name, k8sPVCLayoutAnnotation)
	}
	return layout, nil
}

func (cluster *Cluster) K8SProvisionDatabaseService(s *ServerMonitor) error {
	cluster.ResolveDatabaseImage(false) // the deployment carries a release, not a pointer (#1862)

	client, err := cluster.K8SConnectAPI()
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Cannot init Kubernetes client API %s ", err)
		return err
	}
	cluster.k8sEnsureNamespace(client, cluster.Name)
	if err := cluster.k8sEnsureDatabaseSecret(client, s.Pass); err != nil {
		return err
	}
	// The jobs key (OpenSVC: openSVCPublishJobsKey) is in the Secret before any Deployment maps it; a monitor that
	// becomes active later repairs it (initCredentials).
	if err := cluster.k8sPublishJobsKey(client); err != nil {
		return err
	}
	// Written here at provision/reprovision; an admin password change
	// afterward is followed by followAdminPassword (cluster_user_rotate.go),
	// as OpenSVC's REPLICATION_MANAGER_PASSWORD is.
	if authHeaderValue := k8sAPIAuthHeaderValue(cluster); authHeaderValue != "" {
		if err := cluster.k8sPatchSecretValues(client, map[string]string{k8sSecretKeyAPIAuthHeader: authHeaderValue}); err != nil {
			return err
		}
	}

	// the layout a new PVC would get is a configuration error before anything is created on it (#2395)
	if _, cfgErr := k8sConfiguredPVCLayout(cluster.Conf.ProvKubePVCLayout); cfgErr != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Cannot provision %s: %s ", s.Name, cfgErr)
		return cfgErr
	}
	pvcLayout, pvcerr := cluster.k8sEnsureDatabasePVC(client, cluster.k8sDatabasePVC(s))
	if pvcerr != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Cannot deploy Kubernetes pvc %s ", pvcerr)
		return pvcerr
	}
	// reported once the layout of the volume is known: the new layout gives the data to dbVolumeOwner() like OpenSVC
	cluster.warnDBRunAsVolumeMismatchFor(pvcLayout == k8sLayoutServiceDirs)

	// Nothing to prime: config now persists on the PVC itself, written by
	// the init container's own fetch at pod-start time. The live endpoint
	// the init container's wget hits already regenerates config.tar.gz
	// fresh on every request.
	deploymentsClient := client.AppsV1().Deployments(cluster.Name)

	port, err := strconv.Atoi(s.Port)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Invalid database port %s: %s ", s.Port, err)
		return err
	}
	if cluster.Conf.ProvNetCNI {
		cluster.k8sEnsureHeadlessService(client, port)
	}
	agent, err := cluster.GetDatabaseAgent(s)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not provision database  %s ", err)
		return err
	}
	nodeHostnameLabel := cluster.k8sHostnameLabel(agent.HostName)
	// k8sDatabaseContainerResources/k8sDBJobsContainerResources (called by the
	// builder below) read cluster.Conf.ProvMem fresh -- SetDBMemorySize
	// (cluster/cluster_set.go) already updates it BEFORE a dynamic resize is
	// dispatched, so a genuine recreate here automatically picks up the last
	// confirmed target with no separate persistence mechanism needed (the
	// same guarantee every other dynamic prov-db-* setting already has: it
	// survives for the life of this process, and durably across a restart
	// only once config-merge writes it back to TOML -- not a gap unique to
	// this feature).
	deployment := cluster.k8sDatabaseDeploymentWithLayout(s, port, nodeHostnameLabel, pvcLayout)

	// Enable the DBU resource sensor's pod requirement: a shared PID namespace so
	// the "-dbjobs" sidecar reads the database container's own cgroup via
	// /proc/<pid>/root (no hostPath, no node access). monitoring-system-resources
	// is a capability that changes the service definition -- the same way
	// enabling OpenSVC's own resource-sensor capability changes the service
	// definition there, and OpenSVC does not retry with that capability silently
	// dropped. So if the cluster's admission (PodSecurity) forbids
	// shareProcessNamespace, provisioning does NOT fall back to a sensor-less
	// Deployment: that would let an operator believe the DBU sensor is active
	// when it can never run under this namespace policy. It fails the
	// provisioning call instead (ERR00113) so the operator sees the capability
	// gap immediately, not as a silently-degraded WARN0212 discovered later. A
	// Cloud18-managed cluster (we set the policy) admits it and never hits this
	// path. See doc/implementation/cluster/DBU_RESOURCE_SENSOR.md.
	sensorEnabled := cluster.Conf.MonitoringSystemResources
	if sensorEnabled {
		share := true
		deployment.Spec.Template.Spec.ShareProcessNamespace = &share
	}

	// A new Deployment starts at one replica: the scale-up rule applies, no Pod may still use the data
	// PVC (retained across an unprovision). Nothing to wait for on a first provisioning, and an
	// existing Deployment is not created again, so it is not checked.
	if guardErr := cluster.k8sWaitBeforeCreatingDeployment(client, deployment, k8sLifecycleWaitTimeout, k8sRolloutPollInterval); guardErr != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Cannot provision %s: %s ", deployment.Name, guardErr)
		return guardErr
	}

	// Create Deployment
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "Creating Kubernetes deployment...")
	result, err := deploymentsClient.Create(context.TODO(), deployment, metav1.CreateOptions{})
	if sensorEnabled && apierrors.IsForbidden(err) {
		cluster.SetState("WARN0212", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0212"], cluster.Name), ErrFrom: "CONF"})
		capErr := fmt.Errorf(clusterError["ERR00113"], s.Name, err)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "%s", capErr)
		return capErr
	}
	if err != nil && !apierrors.IsAlreadyExists(err) {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Cannot deploy Kubernetes deployment %s ", err)
		return err
	}
	if apierrors.IsAlreadyExists(err) {
		// idempotent only for a Deployment that stays: one still being deleted is not a provisioned
		// service, it disappears when its deletion completes
		if existErr := cluster.k8sExistingDeploymentUsable(client, deployment.Name); existErr != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Cannot provision %s: %s ", deployment.Name, existErr)
			return existErr
		}
		// and only for a Deployment rendered for the layout the volume has (#2395)
		if layoutErr := cluster.k8sExistingDeploymentMatchesPVCLayout(client, deployment.Name, s.Name, k8sDatabasePVCName(cluster.Name, s.Name), pvcLayout); layoutErr != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Cannot provision %s: %s ", deployment.Name, layoutErr)
			return layoutErr
		}
	}
	if err == nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "Created Kubernetes deployment %q.\n", result.GetObjectMeta().GetName())
	}
	// The admin-login warning is about the Deployment that stands (the one just created, or the existing one a
	// provisioning keeps), not about what this replication-manager would render now.
	var created *appsv1.Deployment
	if err == nil {
		created = result
	}
	if msg := cluster.k8sAdminGrantWarning(s, cluster.k8sDeploymentInEffect(client, created, deployment.Name, apierrors.IsAlreadyExists(err))); msg != "" {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn, "%s", msg)
	}
	servicesClient := client.CoreV1().Services(cluster.Name)

	service := &apiv1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name: s.Name,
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
				"tag": s.Name,
			},
		},
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "Creating service...")
	result2, err2 := servicesClient.Create(context.TODO(), service, metav1.CreateOptions{})
	if err2 != nil && !apierrors.IsAlreadyExists(err2) {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Cannot deploy Kubernetes service %s ", err2)
		return err2
	}
	if err2 == nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "Created Kubernetes service %s.\n", result2.GetObjectMeta().GetName())
	}
	if cluster.Conf.ProvNetCNI {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
			"Server %s reachable via CoreDNS at %s (in-cluster clients, or an external repman with its resolver pointed at CoreDNS)", s.Name, s.Name+cluster.GetDomain())
	}
	// The same wait OpenSVCProvisionDatabaseService ends with, and handled the same way: it is bounded by
	// monitoring-wait-retry x monitoring-ticker, its result is not the provisioning's, and
	// ProvisionServices gates on WaitDatabaseCanConn.
	cluster.WaitDatabaseStart(s)

	return nil
}

// k8sStopDatabaseServiceWithClient scales the Deployment to 0 replicas --
// a genuine stop, not a no-op. Not a Delete of the Deployment itself, so
// K8SStartDatabaseService can bring it back with a plain scale-up.
func (cluster *Cluster) k8sStopDatabaseServiceWithClient(client kubernetes.Interface, name string) error {
	patch := []byte(`{"spec":{"replicas":0}}`)
	_, err := client.AppsV1().Deployments(cluster.Name).Patch(context.TODO(), name, ktypes.StrategicMergePatchType, patch, metav1.PatchOptions{})
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Cannot stop database %s: %s ", name, err)
	}
	return err
}

func (cluster *Cluster) K8SStopDatabaseService(s *ServerMonitor) error {
	client, err := cluster.K8SConnectAPI()
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Cannot init Kubernetes client API %s ", err)
		return err
	}
	return cluster.k8sStopDatabaseServiceWithClient(client, s.Name)
}

// k8sLifecycleWaitTimeout is the one deadline of the waits an explicit database lifecycle operation
// makes on objects the previous generation still owns. It is a failure boundary, not a permission, and
// what a timeout leaves depends on the wait:
//   - the PVC-consumer wait (a Start from zero replicas, the creation of a Deployment that does not
//     exist yet): after a failed guard nothing is scaled up and no database Deployment is created; the
//     wait only reads. A provisioning may already have created its namespace, credentials Secret, PVC
//     and headless Service.
//   - the Deployment-gone wait (unprovision): the foreground deletion of the Deployment and the
//     deletion of its Service were requested before the wait began and may go on after the timeout;
//     the wait itself force-deletes nothing and requests no further deletion.
//
// Each API request inside a wait is bounded on its own (k8sAPICallTimeout). The waits belong to
// explicit lifecycle operations (API actions, rolling operations, bootstrap, deletion), which block
// their caller until they finish. The monitoring and failover paths traced for MariaDB, MySQL and
// Percona do not reach them. The generic PostgreSQL planned-switchover chain (postgresSwitchover ->
// postgresStartServer -> StartDatabaseService) can structurally reach a Kubernetes Start, but
// PostgreSQL provisioning on Kubernetes is not implemented or validated: that is an unconfirmed,
// support-limited risk, with no monitoring degradation demonstrated (see "Single-writer safety" in
// doc/implementation/cluster/KUBERNETES_PROVISIONING.md).
const k8sLifecycleWaitTimeout = 90 * time.Second

// k8sDeploymentPVCClaims lists the PersistentVolumeClaims the Deployment's Pod template mounts: the
// database's actual data claim, not a name rebuilt from a convention. fallback is used only when the
// template names none.
func k8sDeploymentPVCClaims(dep *appsv1.Deployment, fallback string) []string {
	var claims []string
	for _, v := range dep.Spec.Template.Spec.Volumes {
		if v.PersistentVolumeClaim != nil && v.PersistentVolumeClaim.ClaimName != "" {
			claims = append(claims, v.PersistentVolumeClaim.ClaimName)
		}
	}
	if len(claims) == 0 && fallback != "" {
		claims = append(claims, fallback)
	}
	return claims
}

// k8sPVCConsumers lists the Pods of the cluster namespace whose volumes reference one of claims: every
// such Pod, whatever its labels, owner (old ReplicaSets included), readiness, phase or deletion state.
// A Terminating Pod still runs its containers until the kubelet has stopped them, so it counts.
// The whole namespace is listed on purpose: a field selector cannot filter on volumes, and a label
// selector would miss a Pod that does not carry ours; the cost is one list per poll.
func (cluster *Cluster) k8sPVCConsumers(client kubernetes.Interface, claims []string) ([]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), k8sAPICallTimeout)
	defer cancel()
	pods, err := client.CoreV1().Pods(cluster.Name).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	var consumers []string
	for i := range pods.Items {
		pod := &pods.Items[i]
		for _, v := range pod.Spec.Volumes {
			if v.PersistentVolumeClaim == nil || !slices.Contains(claims, v.PersistentVolumeClaim.ClaimName) {
				continue
			}
			state := string(pod.Status.Phase)
			if pod.DeletionTimestamp != nil {
				state += ", terminating"
			}
			consumers = append(consumers, fmt.Sprintf("%s (%s)", pod.Name, state))
			break
		}
	}
	return consumers, nil
}

// k8sWaitPVCConsumersGone returns nil only once no Pod references any of claims. A list that fails is
// retried until the deadline (a scale-up never follows a failed read); at the deadline the error names
// the Pods still holding the claim or the last API error. Nothing is deleted or scaled here, a stale
// Pod object (for instance an evicted one) is for the operator to remove.
func (cluster *Cluster) k8sWaitPVCConsumersGone(client kubernetes.Interface, claims []string, timeout, poll time.Duration) error {
	_, err := cluster.k8sWaitPVCConsumersGoneUnless(client, claims, timeout, poll, nil)
	return err
}

// k8sWaitPVCConsumersGoneUnless is k8sWaitPVCConsumersGone with one more way out, for a caller whose
// goal another operation may reach while it waits: before every poll after the first, superseded (nil
// for none) is asked whether that is so, and when it says true the wait ends at once, with true and no
// error, whether or not the Pods are gone. The wait itself never scales or deletes anything, so ending
// it early cannot start a process. A superseded that fails never counts as "no": that poll is not
// completed (no Pod list, nothing proceeds), the error is retried until the deadline, and a permanent
// refusal (Forbidden, Unauthorized) ends the wait at once.
func (cluster *Cluster) k8sWaitPVCConsumersGoneUnless(client kubernetes.Interface, claims []string, timeout, poll time.Duration, superseded func() (bool, error)) (bool, error) {
	deadline := time.Now().Add(timeout)
	var lastErr error
	var holders []string
	for attempt := 0; ; attempt++ {
		holders, lastErr = nil, nil
		if superseded != nil && attempt > 0 {
			done, err := superseded()
			if err == nil && done {
				return true, nil
			}
			if apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err) {
				return false, fmt.Errorf("not allowed to read Deployment in namespace %s (replication-manager's Kubernetes identity needs `get` on `deployments` there), not scaling up: %w", cluster.Name, err)
			}
			lastErr = err
		}
		if lastErr == nil {
			holders, lastErr = cluster.k8sPVCConsumers(client, claims)
			if lastErr == nil && len(holders) == 0 {
				return false, nil
			}
		}
		if apierrors.IsForbidden(lastErr) || apierrors.IsUnauthorized(lastErr) {
			// permanent, not worth the deadline: the Pods cannot be checked, so nothing proceeds
			return false, fmt.Errorf("not allowed to list Pods in namespace %s (replication-manager's Kubernetes identity needs `list` on `pods` there), not scaling up or creating the Deployment: %w", cluster.Name, lastErr)
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		time.Sleep(min(poll, remaining))
	}
	if lastErr != nil {
		return false, fmt.Errorf("cannot confirm that no Pod uses PVC %s within %s, not scaling up or creating the Deployment: %w", strings.Join(claims, ","), timeout, lastErr)
	}
	return false, fmt.Errorf("Pod(s) still use PVC %s after %s, not scaling up or creating the Deployment and nothing deleted: %s", strings.Join(claims, ","), timeout, strings.Join(holders, ", "))
}

// k8sStartDatabaseServiceWithClient scales the Deployment to 1 replica -- idempotent (a Deployment
// that already runs is patched to 1 as before, with no wait, since Start is called unconditionally
// regardless of whether Stop actually ran). Creates a brand new pod when scaling up from 0,
// re-running the init container. A genuine 0 -> 1 first waits (k8sWaitPVCConsumersGone) until no
// Pod, terminating ones included, still references the data PVC: the scale-down returns when the
// patch is accepted, not when the old database process has exited, and the ReplicaSet controller does
// not count a Terminating Pod when it creates the replacement (observed on Kubernetes v1.37 with a
// sentinel workload: a raw scale-up right after the scale-down ran both containers together).
// A genuine 0 -> 1 issues its scale-up PATCH only after that wait has succeeded; while it waits it only
// reads. If the Deployment is seen to have left zero replicas meanwhile (another operation scaled it
// up), the wait ends and, at one replica, this call issues no PATCH of its own.
// On timeout or API error nothing is scaled.
func (cluster *Cluster) k8sStartDatabaseServiceWithClient(client kubernetes.Interface, name string) error {
	return cluster.k8sStartDatabaseServiceWithWait(client, name, k8sLifecycleWaitTimeout, k8sRolloutPollInterval)
}

func (cluster *Cluster) k8sStartDatabaseServiceWithWait(client kubernetes.Interface, name string, timeout, poll time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), k8sAPICallTimeout)
	dep, err := client.AppsV1().Deployments(cluster.Name).Get(ctx, name, metav1.GetOptions{})
	cancel()
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Cannot start database %s: cannot read its Deployment: %s ", name, err)
		return err
	}
	if dep.Spec.Replicas != nil && *dep.Spec.Replicas == 0 {
		claims := k8sDeploymentPVCClaims(dep, k8sDatabasePVCName(cluster.Name, name))
		// While this Start waits, another Start may scale the Deployment up and its Pod then holds the
		// claim; waiting for that Pod to go would only time out. So the Deployment is read again before
		// each later poll: no longer at zero replicas means this call has no scale-up of its own to issue,
		// and it issues no scale-up PATCH. That is the decision a Start already makes on a Deployment that
		// runs (no wait, no Pod list). It does not know who changed the replicas, nor whether that change
		// was safe: the PVC-consumer guard is not a distributed lock and cannot protect against another
		// Start that did not check, an operator or another controller.
		var observed *int32
		superseded := func() (bool, error) {
			ctx, cancel := context.WithTimeout(context.Background(), k8sAPICallTimeout)
			defer cancel()
			current, err := client.AppsV1().Deployments(cluster.Name).Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				return false, err
			}
			if current.Spec.Replicas != nil && *current.Spec.Replicas == 0 {
				return false, nil
			}
			observed = current.Spec.Replicas
			return true, nil
		}
		scaledUp, err := cluster.k8sWaitPVCConsumersGoneUnless(client, claims, timeout, poll, superseded)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Cannot start database %s: %s ", name, err)
			return err
		}
		if scaledUp && (observed == nil || *observed == 1) {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "Database %s was scaled up by another operation while this start waited: no second patch ", name)
			return nil
		}
		// scaled to more than one by someone else: falls through to the patch, which only brings it back to one
	}
	patch := []byte(`{"spec":{"replicas":1}}`)
	pctx, pcancel := context.WithTimeout(context.Background(), k8sAPICallTimeout)
	defer pcancel()
	_, err = client.AppsV1().Deployments(cluster.Name).Patch(pctx, name, ktypes.StrategicMergePatchType, patch, metav1.PatchOptions{})
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Cannot start database %s: %s ", name, err)
	}
	return err
}

func (cluster *Cluster) K8SStartDatabaseService(s *ServerMonitor) error {
	client, err := cluster.K8SConnectAPI()
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Cannot init Kubernetes client API %s ", err)
		return err
	}
	return cluster.k8sStartDatabaseServiceWithClient(client, s.Name)
}

// k8sMemoryResourcesFragment is the strategic-merge "resources" sub-map for
// one container's memory Requests==Limits.
func k8sMemoryResourcesFragment(mb int) map[string]interface{} {
	memStr := strconv.Itoa(mb) + "Mi"
	return map[string]interface{}{
		"requests": map[string]string{"memory": memStr},
		"limits":   map[string]string{"memory": memStr},
	}
}

// k8sNoMemoryResourcesFragment is the strategic-merge "resources" sub-map that deletes a
// container's memory request AND limit (a null removes the key): what makes an existing
// Deployment, whose dbjobs template still carries the old request == limit, match the
// no-resources dbjobs container of k8sDBJobsContainerResources.
func k8sNoMemoryResourcesFragment() map[string]interface{} {
	return map[string]interface{}{
		"requests": map[string]interface{}{"memory": nil},
		"limits":   map[string]interface{}{"memory": nil},
	}
}

// k8sDBJobsHasLegacyMemory reports whether dep's dbjobs container still carries a memory request or
// limit: what earlier versions gave it (a fixed 128Mi, #2369). OpenSVC's jobs container has none, in
// either prov-db-docker-run-args-limit mode.
func k8sDBJobsHasLegacyMemory(dep *appsv1.Deployment, name string) bool {
	if dep == nil {
		return false
	}
	for _, c := range dep.Spec.Template.Spec.Containers {
		if c.Name != k8sDBJobsContainerName(name) {
			continue
		}
		_, req := c.Resources.Requests[apiv1.ResourceMemory]
		_, lim := c.Resources.Limits[apiv1.ResourceMemory]
		return req || lim
	}
	return false
}

// k8sDeploymentReadTimeout bounds the read of the Deployment a Pod-replacing path inspects before it
// patches. A variable only so a test can make the deadline short; it is k8sAPICallTimeout.
var k8sDeploymentReadTimeout = k8sAPICallTimeout

// k8sGetDeploymentForResources reads the Deployment a Pod-replacing path is about to patch, to know
// whether its template still carries the old dbjobs resources (and, with the limit on, which
// containers exist). The read has its OWN bounded context (k8sDeploymentReadTimeout): the caller
// patches under a context of its own, created after this returns, so a read that ran into its
// deadline cannot leave the patch with an expired one.
//
// With prov-db-docker-run-args-limit on the read is required, as it always was, and a failure is an
// error (fail closed). With it off the patch does not depend on the read -- a clean Deployment is
// patched exactly as before -- so a failed or timed-out read only skips the dbjobs clean-up of a
// legacy Deployment (nil, nil) and the restart goes on.
func (cluster *Cluster) k8sGetDeploymentForResources(client kubernetes.Interface, name, action string) (*appsv1.Deployment, error) {
	ctx, cancel := context.WithTimeout(context.Background(), k8sDeploymentReadTimeout)
	defer cancel()
	dep, err := client.AppsV1().Deployments(cluster.Name).Get(ctx, name, metav1.GetOptions{})
	if err == nil {
		return dep, nil
	}
	if cluster.Conf.ProvDBDockerRunArgsLimit {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Cannot %s %s: %s ", action, name, err)
		return nil, err
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn, "Cannot read %s to clean any legacy dbjobs resources, %s goes on without: %s ", name, action, err)
	return nil, nil
}

// k8sRecreateStrategyPatch is the strategic-merge "strategy" value that moves an existing database
// Deployment to Recreate: the type, and a null that removes the old rollingUpdate block (the API
// rejects Recreate with a rollingUpdate left in place). It is sent inside the Deployment patches the
// restart, force re-pull and update-config operations already make, so a Deployment created before
// the strategy was explicit migrates on its next lifecycle operation. A strategy change alone does not
// touch the Pod template, so it never replaces a Pod by itself: no separate migration restarts a
// healthy database. nil when dep is known and already Recreate; dep may be nil (unknown), the patch
// is then sent (it changes nothing on a Deployment that already is Recreate).
func k8sRecreateStrategyPatch(dep *appsv1.Deployment) map[string]interface{} {
	if dep != nil && dep.Spec.Strategy.Type == appsv1.RecreateDeploymentStrategyType && dep.Spec.Strategy.RollingUpdate == nil {
		return nil
	}
	return map[string]interface{}{"type": string(appsv1.RecreateDeploymentStrategyType), "rollingUpdate": nil}
}

// k8sContainerMemoryResourcesPatch is the SINGLE authoritative source for the
// strategic-merge "containers" entries every Pod-replacing restart path
// (k8sRestartDatabaseServiceWithClient, k8sForceRepullDatabaseServiceWithClient)
// patches onto the Deployment template, so none of them can ever drift onto
// different numbers (the exact drift that let a fallback restart recreate
// the OLD template limit even after Repman had already confirmed/applied a
// new DB memory target). Two independent parts:
//   - with prov-db-docker-run-args-limit on, the DB container to the limit the
//     provisioning builder renders (k8sDatabaseMemoryMiB) -- the Kubernetes
//     counterpart of OpenSVC re-rendering the full deployment on a restart
//     (UpgradeDatabaseDeploymentOnStart). With the flag off the database memory is
//     left exactly as it was;
//   - in either mode, when dep's template still carries a dbjobs memory request or
//     limit from an earlier version, a null that removes both, so an existing
//     Deployment migrates to the no-resources dbjobs container (OpenSVC's jobs
//     container carries none either way). Only included when dep already has the
//     container AND the resources: patching a name that doesn't exist would create
//     a NEW, incomplete container (missing image, command, volume mounts), the same
//     landmine k8sUpdateDatabaseServiceConfigWithClient's own doc comment describes.
//
// nil when there is nothing to patch: with the flag off, a clean Deployment (no legacy dbjobs
// resources) gets no entry at all, so its patch body is as before this change. Callers only send
// it when it is not empty (a null list would delete the containers). dep may be nil (unknown):
// only the database part.
func (cluster *Cluster) k8sContainerMemoryResourcesPatch(dep *appsv1.Deployment, name string) []map[string]interface{} {
	var patch []map[string]interface{}
	if cluster.Conf.ProvDBDockerRunArgsLimit {
		if mb, ok := cluster.k8sDatabaseMemoryMiB(); ok {
			patch = append(patch, map[string]interface{}{"name": name, "resources": k8sMemoryResourcesFragment(mb)})
		}
	}
	if k8sDBJobsHasLegacyMemory(dep, name) {
		patch = append(patch, map[string]interface{}{"name": k8sDBJobsContainerName(name), "resources": k8sNoMemoryResourcesFragment()})
	}
	return patch
}

// k8sRestartDatabaseServiceWithClient triggers a rolling pod replacement
// like `kubectl rollout restart`, patching only the restartedAt annotation
// -- unlike k8sForceRepullDatabaseServiceWithClient, never ImagePullPolicy:
// a plain restart (used by RollingRestart, often on a schedule) must never
// silently re-pull a different image.
//
// The SAME patch also carries what k8sContainerMemoryResourcesPatch computes: with
// prov-db-docker-run-args-limit set, the CURRENT database memory limit (the helper
// the provisioning builder uses, GetDBContainerMemoryCapMB); in either mode, the
// removal of the memory resources an older dbjobs template still carries: an explicit
// restart already replaces the Pod by design, so this is the one safe moment
// to reconcile the Deployment's own template (which the resize subresource
// never touched) with the contract, instead of the replacement Pod reverting
// to whatever the template held at last (re)provision.
//
// With the flag off the database memory is never part of the patch. A clean Deployment (no old
// dbjobs memory resources) gets the same patch body as before this change, only the restartedAt
// annotation; the one difference is an extra read of the Deployment, whose failure or timeout is
// tolerated. A legacy Deployment (an old dbjobs request or limit) additionally gets the dbjobs
// clean-up entry -- the one flag-off change -- and, if that read failed, goes without it.
//
// Needs a bounded Get first (k8sGetDeploymentForResources, a context of its own; the patch
// below has another) to know whether dep still carries the old dbjobs resources -- still not
// Update(): the Get is read-only and the Patch call below never uses its resourceVersion, so
// this does not reintroduce the resourceVersion problem k8sEnsureDatabaseSecret has with Update().
func (cluster *Cluster) k8sRestartDatabaseServiceWithClient(client kubernetes.Interface, name string) error {
	templatePatch := map[string]interface{}{
		"metadata": map[string]interface{}{
			"annotations": map[string]string{"kubectl.kubernetes.io/restartedAt": time.Now().Format(time.RFC3339)},
		},
	}
	dep, err := cluster.k8sGetDeploymentForResources(client, name, "restart")
	if err != nil {
		return err
	}
	if containers := cluster.k8sContainerMemoryResourcesPatch(dep, name); len(containers) > 0 {
		templatePatch["spec"] = map[string]interface{}{"containers": containers}
	}
	specPatch := map[string]interface{}{"template": templatePatch}
	if strategy := k8sRecreateStrategyPatch(dep); strategy != nil {
		specPatch["strategy"] = strategy
	}
	patch, err := json.Marshal(map[string]interface{}{"spec": specPatch})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), k8sAPICallTimeout) // its own, after the read
	defer cancel()
	_, err = client.AppsV1().Deployments(cluster.Name).Patch(ctx, name, ktypes.StrategicMergePatchType, patch, metav1.PatchOptions{})
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Cannot restart %s: %s ", name, err)
	}
	return err
}

func (cluster *Cluster) K8SRestartDatabaseService(s *ServerMonitor) error {
	client, err := cluster.K8SConnectAPI()
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Cannot init Kubernetes client API %s ", err)
		return err
	}
	return cluster.k8sRestartDatabaseServiceWithClient(client, s.Name)
}

const k8sRolloutCompleteTimeout = 90 * time.Second
const k8sRolloutPollInterval = 2 * time.Second

// k8sWaitRolloutCompleteWithClient polls the Deployment until the rolling
// replacement genuinely completes -- the same condition `kubectl rollout
// status` checks -- or returns an error on timeout. Needed because
// WaitRejoin's own signal (K8SRestartDatabaseServiceWaitRejoin,
// cluster/cluster_tst.go) only fires on a PrevState==stateFailed
// transition, which a clean rollout may never trigger: without this check
// a stalled rollout (image pull failure, scheduling problem, PVC attach
// issue) is indistinguishable from a fast successful one.
func (cluster *Cluster) k8sWaitRolloutCompleteWithClient(client kubernetes.Interface, name string, timeout, pollInterval time.Duration) error {
	deploymentsClient := client.AppsV1().Deployments(cluster.Name)
	deadline := time.Now().Add(timeout)
	for {
		dep, err := deploymentsClient.Get(context.TODO(), name, metav1.GetOptions{})
		if err != nil {
			// NotFound fails fast -- the Deployment genuinely doesn't
			// exist, retrying won't change that. Any other error (a
			// transient API server hiccup, rate limiting) is retried like
			// "not yet rolled out" instead of aborting the whole wait.
			if apierrors.IsNotFound(err) || time.Now().After(deadline) {
				return err
			}
			time.Sleep(pollInterval)
			continue
		}
		wantReplicas := int32(1)
		if dep.Spec.Replicas != nil {
			wantReplicas = *dep.Spec.Replicas
		}
		if dep.Status.ObservedGeneration >= dep.Generation &&
			dep.Status.UpdatedReplicas >= wantReplicas &&
			dep.Status.ReadyReplicas >= wantReplicas &&
			dep.Status.Replicas == wantReplicas {
			return nil
		}
		if time.Now().After(deadline) {
			return errors.New("timed out waiting for Kubernetes rollout of " + name + " to complete")
		}
		time.Sleep(pollInterval)
	}
}

func (cluster *Cluster) K8SWaitRolloutComplete(s *ServerMonitor) error {
	client, err := cluster.K8SConnectAPI()
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Cannot init Kubernetes client API %s ", err)
		return err
	}
	return cluster.k8sWaitRolloutCompleteWithClient(client, s.Name, k8sRolloutCompleteTimeout, k8sRolloutPollInterval)
}

// k8sForceRepullDatabaseServiceWithClient triggers a rolling pod
// replacement like `kubectl rollout restart`, by patching the pod
// template's restartedAt annotation -- the Deployment controller treats
// that as a spec change and rolls out even though nothing else differs.
// ImagePullPolicy is patched in the same call to the *current* setting,
// since k8sDatabaseDeployment only sets it at creation time. Not Update():
// same resourceVersion problem as k8sEnsureDatabaseSecret.
//
// This is the fallback path a native Kubernetes resize dispatch reaches
// on timeout/Deferred/Infeasible (server.SetRestartCookie, cluster_resize_k8s.go)
// AND the path CheckRestartContainerCookies (reachable every monitor tick,
// see cluster.go) drives automatically for any RestartRidJobsContainer
// cookie -- so it MUST carry the current database memory limit and the dbjobs
// clean-up too (k8sContainerMemoryResourcesPatch, the same single source
// k8sRestartDatabaseServiceWithClient uses): without it, a replacement Pod
// created by this path would revert to whatever the Deployment template held
// at last (re)provision even though Repman may have already applied a new
// DB-side memory configuration expecting the larger cgroup. Bounded by
// k8sAPICallTimeout, not context.TODO(): this call is reachable from the
// perpetual monitor loop (F2), which must never be allowed to stall on a
// hung API request. Needs a bounded Get first (k8sGetDeploymentForResources,
// a context of its own; the patch has another) to know whether dep still
// carries the old dbjobs resources -- still not Update(): the Get is read-only
// and the Patch call below never uses its resourceVersion.
//
// With the flag off the database memory is never part of the patch; a clean
// Deployment is patched as before (an extra, tolerated read aside) and only a
// legacy Deployment gets the dbjobs clean-up entry (see
// k8sRestartDatabaseServiceWithClient).
func (cluster *Cluster) k8sForceRepullDatabaseServiceWithClient(client kubernetes.Interface, name string) error {
	containers := []map[string]interface{}{
		{"name": name, "imagePullPolicy": string(k8sImagePullPolicy(cluster))},
	}
	dep, err := cluster.k8sGetDeploymentForResources(client, name, "force image re-pull")
	if err != nil {
		return err
	}
	for _, c := range cluster.k8sContainerMemoryResourcesPatch(dep, name) {
		if c["name"] == name {
			containers[0]["resources"] = c["resources"]
		} else {
			containers = append(containers, c)
		}
	}
	specPatch := map[string]interface{}{
		"template": map[string]interface{}{
			"metadata": map[string]interface{}{
				"annotations": map[string]string{"kubectl.kubernetes.io/restartedAt": time.Now().Format(time.RFC3339)},
			},
			"spec": map[string]interface{}{
				"containers": containers,
			},
		},
	}
	if strategy := k8sRecreateStrategyPatch(dep); strategy != nil {
		specPatch["strategy"] = strategy
	}
	patch, err := json.Marshal(map[string]interface{}{"spec": specPatch})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), k8sAPICallTimeout) // its own, after the read
	defer cancel()
	_, err = client.AppsV1().Deployments(cluster.Name).Patch(ctx, name, ktypes.StrategicMergePatchType, patch, metav1.PatchOptions{})
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Cannot force image re-pull for %s: %s ", name, err)
	}
	return err
}

func (cluster *Cluster) K8SForceRepullDatabaseService(s *ServerMonitor) error {
	client, err := cluster.K8SConnectAPI()
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Cannot init Kubernetes client API %s ", err)
		return err
	}
	return cluster.k8sForceRepullDatabaseServiceWithClient(client, s.Name)
}

// k8sUpdateDatabaseServiceConfigWithClient patches the Deployment's pod
// template so the main DB container (named exactly like the Deployment) and,
// if present, its dbjobs sidecar (named "<deployment>-dbjobs",
// k8sDatabaseDeployment) both track cluster.Conf.ProvDbImg -- the Kubernetes
// counterpart of OpenSVCUpdateDatabaseServiceConfig, used by
// RollingUpgrade (cluster/cluster_roll.go) to actually change the running
// image instead of only restarting the existing spec.
//
// forcePull=true patches PullAlways regardless of prov-kube-image-force-pull,
// so the upgrade's pull phase re-fetches the tag even when it was already
// cached locally under a different digest; forcePull=false restores the
// steady-state k8sImagePullPolicy.
//
// The Deployment is fetched first and only container names already present
// are included in the patch: a strategic merge patch treats "containers" as
// a merge-by-name list, so patching a name that doesn't exist would create a
// new, incomplete container (missing command, volume mounts, env) rather
// than erroring. The main DB container is required; an older Deployment
// without the dbjobs sidecar is patched on just the main container.
//
// Refuses to patch unless the Deployment is already scaled to 0 replicas
// (enforced below, not just documented on the exported wrapper) -- patching
// a live pod's image would race the Deployment controller's own rollout
// against the caller's explicit stop/start.
func (cluster *Cluster) k8sUpdateDatabaseServiceConfigWithClient(client kubernetes.Interface, name string, forcePull bool) error {
	return cluster.k8sUpdateDatabaseServiceConfigWithClientImage(client, name, forcePull, false)
}

// k8sUpdateDatabaseServiceConfigKeepImage is the rolling-restart entry: the Deployment is
// re-rendered with the image its main container runs today, not prov-db-image (#1861).
func (cluster *Cluster) k8sUpdateDatabaseServiceConfigKeepImage(s *ServerMonitor, keepImage bool) error {
	client, err := cluster.K8SConnectAPI()
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Cannot init Kubernetes client API %s ", err)
		return err
	}
	return cluster.k8sUpdateDatabaseServiceConfigWithClientImage(client, s.Name, false, keepImage)
}

func (cluster *Cluster) k8sUpdateDatabaseServiceConfigWithClientImage(client kubernetes.Interface, name string, forcePull bool, keepImage bool) error {
	deploymentsClient := client.AppsV1().Deployments(cluster.Name)
	dep, err := deploymentsClient.Get(context.TODO(), name, metav1.GetOptions{})
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Cannot fetch Kubernetes deployment %s: %s ", name, err)
		return err
	}

	// Enforced, not just documented: a nil Replicas is apps/v1's "default to
	// 1" case, so both nil and any non-zero value mean pods may still be
	// live. Patching the image while live would race the Deployment
	// controller's own rollout against the caller's explicit stop/start
	// (RollingUpgrade, cluster/cluster_roll.go) -- refusing here turns that
	// precondition into a guarantee instead of relying on every future
	// caller to remember it.
	if dep.Spec.Replicas == nil || *dep.Spec.Replicas != 0 {
		replicas := "nil"
		if dep.Spec.Replicas != nil {
			replicas = strconv.Itoa(int(*dep.Spec.Replicas))
		}
		err := fmt.Errorf("deployment %s is not scaled to 0 replicas (replicas=%s): refusing to patch database image while pods may be live", name, replicas)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "%s", err)
		return err
	}

	jobsName := name + "-dbjobs"
	hasMain := false
	hasJobs := false
	currentImage := ""
	for _, c := range dep.Spec.Template.Spec.Containers {
		switch c.Name {
		case name:
			hasMain = true
			currentImage = c.Image
		case jobsName:
			hasJobs = true
		}
	}
	if !hasMain {
		err := fmt.Errorf("deployment %s has no container named %s: cannot update database image", name, name)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "%s", err)
		return err
	}

	pullPolicy := k8sImagePullPolicy(cluster)
	if forcePull {
		pullPolicy = apiv1.PullAlways
	}
	image := cluster.deployImage()
	if keepImage && currentImage != "" {
		image = currentImage // a restart keeps the running image (#1861)
	}

	container := func(cname string) map[string]interface{} {
		return map[string]interface{}{
			"name":            cname,
			"image":           image,
			"imagePullPolicy": pullPolicy,
		}
	}
	containers := []map[string]interface{}{container(name)}
	if hasJobs {
		containers = append(containers, container(jobsName))
	}
	// The rolling upgrade (scale 0, patch, scale 1) is a Pod-replacing path like a restart: the
	// Deployment is reconciled with the resources contract here too, from the same helper the restart
	// and the force re-pull use (k8sContainerMemoryResourcesPatch) -- the Kubernetes counterpart of
	// OpenSVC re-rendering the full deployment before the start (UpgradeDatabaseDeploymentOnStart).
	// With prov-db-docker-run-args-limit on the database container takes the memory limit and
	// request of GetDBContainerMemoryCapMB; with it off the database memory is left as it is. In
	// either mode an old dbjobs memory request and limit are removed. Image and pull policy are
	// unchanged by it.
	for _, c := range cluster.k8sContainerMemoryResourcesPatch(dep, name) {
		for _, entry := range containers {
			if entry["name"] == c["name"] {
				entry["resources"] = c["resources"]
			}
		}
	}

	// Plain nested maps, not a named Go struct: StrategicMergePatchType's
	// merge-by-name semantics on the "containers" list only need name/image/
	// imagePullPolicy present -- a struct would either omit unrelated
	// Container fields as their JSON zero values (fine for MergePatchType,
	// but silently wrong for a *strategic* merge, which instead relies on
	// the caller sending exactly the fields meant to change) or require
	// pointer fields to make the omission explicit. Maps sidestep the
	// question entirely.
	specPatch := map[string]interface{}{
		"template": map[string]interface{}{
			"spec": map[string]interface{}{
				"containers": containers,
			},
		},
	}
	if strategy := k8sRecreateStrategyPatch(dep); strategy != nil {
		specPatch["strategy"] = strategy
	}
	patch, err := json.Marshal(map[string]interface{}{"spec": specPatch})
	if err != nil {
		return err
	}

	_, err = deploymentsClient.Patch(context.TODO(), name, ktypes.StrategicMergePatchType, patch, metav1.PatchOptions{})
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Cannot update database image for %s: %s ", name, err)
	}
	return err
}

// K8SUpdateDatabaseServiceConfig is the Kubernetes implementation of
// UpdateDatabaseServiceConfig (cluster/prov.go). Errors, including "not
// scaled to 0", if called while the Deployment still has live pods (see the
// Kubernetes ordering in RollingUpgrade, cluster/cluster_roll.go): patching
// the pod template at that point would race the Deployment controller's own
// rollout against the caller's explicit stop/start, unlike OpenSVC where a
// service-config update is inert until the next container start.
func (cluster *Cluster) K8SUpdateDatabaseServiceConfig(s *ServerMonitor, forcePull bool) error {
	client, err := cluster.K8SConnectAPI()
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Cannot init Kubernetes client API %s ", err)
		return err
	}
	return cluster.k8sUpdateDatabaseServiceConfigWithClient(client, s.Name, forcePull)
}

// PVC and Namespace are intentionally retained — PVC deletion is
// destructive (and now also destroys the persisted conf.d/init subPaths
// mounted from it, k8sConfPersistSubPath/k8sInitPersistSubPath, not just
// the database's own data) and retention semantics are an open question.
func (cluster *Cluster) k8sUnprovisionDatabaseServiceWithClient(client kubernetes.Interface, name string) error {
	return cluster.k8sUnprovisionDatabaseServiceWithWait(client, name, k8sLifecycleWaitTimeout, k8sRolloutPollInterval)
}

// k8sWaitDeploymentGone returns nil only once the Deployment API reports NotFound. The delete is
// foreground, so the Deployment stays (with a deletion timestamp) until the garbage collector has
// removed its dependents, its ReplicaSets and their Pods. NotFound is therefore control-plane
// evidence that the Deployment and the relevant dependent API objects have been removed. It is not
// proof that a database process has exited (a Pod force-deleted while its kubelet is unreachable, or
// a Deployment deleted without foreground propagation, can leave one running) nor of storage
// fencing: k8sWaitPVCConsumersGone covers the Pods that still reference the claim. A Deployment that
// is still there at the deadline is an error; it is never force-deleted.
func (cluster *Cluster) k8sWaitDeploymentGone(client kubernetes.Interface, name string, timeout, poll time.Duration) error {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for {
		ctx, cancel := context.WithTimeout(context.Background(), k8sAPICallTimeout)
		_, err := client.AppsV1().Deployments(cluster.Name).Get(ctx, name, metav1.GetOptions{})
		cancel()
		if apierrors.IsNotFound(err) {
			return nil
		}
		if apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err) {
			return fmt.Errorf("not allowed to read Deployment %s in namespace %s (replication-manager's Kubernetes identity needs `get` on `deployments` there), cannot confirm it is gone: %w", name, cluster.Name, err)
		}
		lastErr = err
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		time.Sleep(min(poll, remaining))
	}
	if lastErr != nil {
		return fmt.Errorf("cannot confirm that Deployment %s is gone within %s: %w", name, timeout, lastErr)
	}
	return fmt.Errorf("Deployment %s still exists %s after its deletion was requested (foreground deletion waits for its Pods to stop); nothing was force-deleted, retry the operation once it is gone", name, timeout)
}

// k8sUnprovisionDatabaseServiceWithWait deletes the Deployment and the Service, then waits (bounded,
// k8sLifecycleWaitTimeout) for the Deployment to be gone: the foreground delete returns as soon as the
// API accepts it, and a reprovision that followed would find the old Deployment still there. The PVC
// and the namespace are retained as before. Exactly one error is returned.
func (cluster *Cluster) k8sUnprovisionDatabaseServiceWithWait(client kubernetes.Interface, name string, timeout, poll time.Duration) error {
	deletePolicy := metav1.DeletePropagationForeground
	var firstErr error

	deploymentsClient := client.AppsV1().Deployments(cluster.Name)
	deploymentDeleteFailed := false
	delCtx, delCancel := context.WithTimeout(context.Background(), k8sAPICallTimeout) // every request of a wait-holding operation is bounded
	delErr := deploymentsClient.Delete(delCtx, name, metav1.DeleteOptions{PropagationPolicy: &deletePolicy})
	delCancel()
	if err := delErr; err != nil && !apierrors.IsNotFound(err) {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Cannot delete Kubernetes deployment %s %s ", name, err)
		firstErr = err
		deploymentDeleteFailed = true
	} else {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "Deleted Kubernetes deployment %s.", name)
	}

	servicesClient := client.CoreV1().Services(cluster.Name)
	svcCtx, svcCancel := context.WithTimeout(context.Background(), k8sAPICallTimeout)
	svcErr := servicesClient.Delete(svcCtx, name, metav1.DeleteOptions{PropagationPolicy: &deletePolicy})
	svcCancel()
	if err := svcErr; err != nil && !apierrors.IsNotFound(err) {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Cannot delete Kubernetes service %s %s ", name, err)
		if firstErr == nil {
			firstErr = err
		}
	} else {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "Deleted Kubernetes service %s.", name)
	}

	if !deploymentDeleteFailed {
		if err := cluster.k8sWaitDeploymentGone(client, name, timeout, poll); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Unprovision of %s: %s ", name, err)
			if firstErr == nil {
				firstErr = err
			}
		}
	}

	return firstErr
}

// K8SUnprovisionDatabaseService removes the server's Deployment and Service and returns the result
// (design 2.2: the backends return their error).
func (cluster *Cluster) K8SUnprovisionDatabaseService(s *ServerMonitor) error {
	client, err := cluster.K8SConnectAPI()
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Cannot init Kubernetes client API %s ", err)
		return err
	}
	return cluster.k8sUnprovisionDatabaseServiceWithClient(client, s.Name)
}

// k8sRotatePasswordsWithClient patches the cluster's shared Secret
// (k8sEnsureDatabaseSecret) with the freshly rotated password -- one Secret
// for the whole cluster, matching OpenSVC's own single secret store, so a
// single patch here covers every server's Deployment. Without it, the
// dbjobs sidecar (which reads MYSQL_ROOT_PASSWORD as a live credential)
// would keep authenticating with the pre-rotation password indefinitely,
// and a future from-scratch reprovision would seed a fresh datadir with the
// wrong initial root password.
func (cluster *Cluster) k8sRotatePasswordsWithClient(client kubernetes.Interface, password string) error {
	if err := cluster.k8sEnsureDatabaseSecret(client, password); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "ProvisionRotatePasswords error: Cannot update Kubernetes secret: %s ", err)
		return err
	}
	return nil
}

// RollingRestart no longer calls K8SRestartDatabaseServiceWaitRejoin: on Kubernetes it runs the
// stop, wait Failed, refresh, StartDatabaseWaitRejoin sequence it runs on OpenSVC (cluster_roll.go).
//
// K8SRestartDatabaseServiceWaitRejoin mirrors StartDatabaseWaitRejoin's
// synchronization contract (spawn WaitRejoin, prime the need-config-fetch
// cookie, wait for rejoin completion) but drives the restart via
// K8SRestartDatabaseService -- lighter than the generic
// StopDatabaseService -> WaitDatabaseFailed -> StartDatabaseService dance
// (no explicit scale-to-0 step), though not zero-downtime: the database
// Deployment uses the Recreate strategy, under which the controller waits until
// the old pod has terminated (its container stopped) before it creates the new
// one; the old pod's API object may still exist for a moment (issue #2389).
// ReadWriteOnce is NOT what keeps the two apart: it limits attachment per node,
// not per pod, and the pod is pinned to one node. The strategy covers template
// rollouts; the repman-controlled scale-up waits for every pod that references
// the data PVC to be gone (k8sWaitPVCConsumersGone).
// WaitRejoin's completion signal (rejoinCond) fires from repman's monitoring
// loop observing PrevState==stateFailed (srv.go, srv_rejoin.go) --
// orchestrator-agnostic, so it fires correctly here too. WaitDatabaseStart
// alone (raw connectivity) isn't equivalent -- it doesn't confirm the server
// actually rejoined the replication topology.
func (cluster *Cluster) K8SRestartDatabaseServiceWaitRejoin(server *ServerMonitor) error {
	wg2 := new(sync.WaitGroup)
	wg2.Add(1)
	go cluster.WaitRejoin(wg2)

	if cluster.Conf.ProvDbStartFetchConfig && server.HasNoConfigFetchCookie() {
		server.DelNoConfigFetchCookie()
	} else if !cluster.Conf.ProvDbStartFetchConfig && !server.HasNoConfigFetchCookie() {
		server.SetNoConfigFetchCookie()
	}

	err := cluster.K8SRestartDatabaseService(server)
	if err == nil {
		// Positive confirmation the pod was genuinely replaced -- see
		// k8sWaitRolloutCompleteWithClient (prov_k8s_db.go) for why this is
		// needed in addition to (not instead of) the WaitRejoin wait below.
		err = cluster.K8SWaitRolloutComplete(server)
	}
	wg2.Wait()
	return err
}
