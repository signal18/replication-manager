// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package kubernetes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/orchestrators"
	appsv1 "k8s.io/api/apps/v1"
	apiv1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ktypes "k8s.io/apimachinery/pkg/types"
	kclient "k8s.io/client-go/kubernetes"
)

// The lifecycle of a database service: provision, start, stop, restart, the image and
// configuration refresh, the unprovision, and the waits that keep a single writer on its volume.

// CurrentReplicaSet returns the Deployment's CURRENT ReplicaSet -- the one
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
func (b *Backend) CurrentReplicaSet(ctx context.Context, client kclient.Interface, dep *appsv1.Deployment) (*appsv1.ReplicaSet, error) {
	sel, err := metav1.LabelSelectorAsSelector(dep.Spec.Selector)
	if err != nil {
		return nil, err
	}
	rsList, err := client.AppsV1().ReplicaSets(b.Settings.Namespace).List(ctx, metav1.ListOptions{LabelSelector: sel.String()})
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

// ContainerReady reports whether the named container is Ready in the
// Pod's own status -- Running Phase alone does not mean the DB container
// itself has passed its readiness probe.
func ContainerReady(pod *apiv1.Pod, containerName string) bool {
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name == containerName {
			return cs.Ready
		}
	}
	return false
}

// FindDatabasePod finds the live Pod backing a server's Deployment,
// controller-aware: Deployment -> its CURRENT ReplicaSet (CurrentReplicaSet)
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
func (b *Backend) FindDatabasePod(ctx context.Context, client kclient.Interface, name string) (*apiv1.Pod, error) {
	dep, err := client.AppsV1().Deployments(b.Settings.Namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	rs, err := b.CurrentReplicaSet(ctx, client, dep)
	if err != nil {
		return nil, err
	}
	if rs == nil {
		return nil, nil
	}
	pods, err := client.CoreV1().Pods(b.Settings.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: "app=repication-manager,tag=" + name,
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
		if !ContainerReady(p, name) {
			continue
		}
		if candidate != nil {
			return nil, nil // ambiguous: more than one eligible Pod, cannot confirm a single target
		}
		candidate = p
	}
	return candidate, nil
}

// WaitBeforeCreatingDeployment is the scale-up guard for a Deployment that is about to be CREATED
// (it starts at one replica, so it never goes through StartDatabaseWithWait). When the
// Deployment does not exist yet, it waits (bounded) until no Pod references the PVC claims of its Pod
// template: a foreground delete followed by NotFound is control-plane evidence that the Deployment and
// its dependent API objects are gone, not a proof for a Pod an earlier, external or failed operation
// left behind. An existing Deployment (running, stopped or being deleted) is not created again, so
// nothing is waited for: the Create then reports AlreadyExists and ExistingDeploymentUsable decides.
// A Deployment that cannot be read is an error, never a go-ahead.
func (b *Backend) WaitBeforeCreatingDeployment(client kclient.Interface, deployment *appsv1.Deployment, timeout, poll time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), APICallTimeout)
	_, err := client.AppsV1().Deployments(b.Settings.Namespace).Get(ctx, deployment.Name, metav1.GetOptions{})
	cancel()
	if err == nil {
		return nil
	}
	if !apierrors.IsNotFound(err) {
		return fmt.Errorf("cannot read Deployment %s before creating it: %w", deployment.Name, err)
	}
	return b.WaitPVCConsumersGone(client, DeploymentPVCClaims(deployment, DatabasePVCName(b.Settings.Namespace, deployment.Name)), timeout, poll)
}

// ExistingDeploymentUsable says whether the Deployment a Create reported as already existing can
// stand for a successful provisioning: it must be readable and not being deleted. A Deployment with a
// deletion timestamp (a foreground delete still waiting for its Pods) vanishes when that completes, so
// accepting it would report success and leave no database.
func (b *Backend) ExistingDeploymentUsable(client kclient.Interface, name string) error {
	ctx, cancel := context.WithTimeout(context.Background(), APICallTimeout)
	defer cancel()
	dep, err := client.AppsV1().Deployments(b.Settings.Namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("Deployment %s already exists but cannot be read: %w", name, err)
	}
	if dep.DeletionTimestamp != nil {
		return fmt.Errorf("Deployment %s is still being deleted (since %s): wait for its unprovision to complete, then provision again", name, dep.DeletionTimestamp.Format(time.RFC3339))
	}
	return nil
}

// DeploymentLayoutOf derives the PVC layout an existing database Deployment was rendered for from the
// /var/lib/mysql mount of its database container (DBMounts.data): subPath "data" is service-dirs-v1, no
// subPath is legacy. Any other shape (no such container, no such mount, another subPath) is an error,
// never a guess.
func DeploymentLayoutOf(dep *appsv1.Deployment, dbContainerName string) (PVCLayout, error) {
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
				return LayoutLegacy, nil
			case SvcDataSubPath:
				return LayoutServiceDirs, nil
			}
			return LayoutLegacy, fmt.Errorf("Deployment %s mounts /var/lib/mysql from subPath %q in container %s, a layout this replication-manager does not know", dep.Name, m.SubPath, c.Name)
		}
		return LayoutLegacy, fmt.Errorf("Deployment %s has no /var/lib/mysql mount in container %s: its layout cannot be told", dep.Name, c.Name)
	}
	return LayoutLegacy, fmt.Errorf("Deployment %s has no container %s: its layout cannot be told", dep.Name, dbContainerName)
}

// ExistingDeploymentMatchesPVCLayout refuses a Deployment a Create reported as already existing when the
// layout it was rendered for (DeploymentLayoutOf) is not the one read from the PVC (#2395). The two
// drift when the PVC is deleted and recreated under a kept Deployment (the new claim carries the
// service-dirs-v1 annotation, the Pod writes the datadir at the PVC root) or when a Deployment is kept
// across a volume restore: the next provisioning would render the other layout and initialise a new
// datadir beside the real one. The error says what to do; nothing is changed.
func (b *Backend) ExistingDeploymentMatchesPVCLayout(client kclient.Interface, name, dbContainerName, pvcName string, pvcLayout PVCLayout) error {
	ctx, cancel := context.WithTimeout(context.Background(), APICallTimeout)
	defer cancel()
	dep, err := client.AppsV1().Deployments(b.Settings.Namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("Deployment %s already exists but cannot be read to tell its layout: %w", name, err)
	}
	depLayout, err := DeploymentLayoutOf(dep, dbContainerName)
	if err != nil {
		return err
	}
	if depLayout != pvcLayout {
		return fmt.Errorf("Deployment %s was rendered for the %s layout but PVC %s carries the %s layout: the Pod would write the datadir where the volume has none. Unprovision the server so the Deployment is rendered again for this volume, or restore the volume the Deployment was rendered for", name, depLayout, pvcName, pvcLayout)
	}
	return nil
}

// EnsureDatabasePVC creates the database PVC and returns the layout its Deployment must be rendered
// for (#2395). A PVC that does not exist is created as DatabasePVC built it (the service-dirs-v1
// annotation, or none under the prov-kube-pvc-layout = legacy off-switch) and the layout returned is the
// one actually created, read back from the claim. A PVC that already exists is read, never modified: its
// annotation decides (absent: legacy, the datadir is the PVC root, as before; service-dirs-v1; or an
// error for a value this code does not know). Nothing is inferred from the files on the volume, so a
// legacy volume is never reinterpreted as the new layout.
func (b *Backend) EnsureDatabasePVC(client kclient.Interface, pvc *apiv1.PersistentVolumeClaim) (PVCLayout, error) {
	claims := client.CoreV1().PersistentVolumeClaims(b.Settings.Namespace)
	ctx, cancel := context.WithTimeout(context.Background(), APICallTimeout)
	defer cancel()
	created, err := claims.Create(ctx, pvc, metav1.CreateOptions{})
	if err == nil {
		layout, lerr := PVCLayoutOf(created)
		if lerr != nil {
			return LayoutLegacy, lerr
		}
		b.Log(config.LvlInfo, "Created Kubernetes physical volume claim %q (layout %s).\n", created.GetObjectMeta().GetName(), layout)
		return layout, nil
	}
	if !apierrors.IsAlreadyExists(err) {
		return LayoutLegacy, err
	}
	existing, gerr := claims.Get(ctx, pvc.Name, metav1.GetOptions{})
	if gerr != nil {
		return LayoutLegacy, fmt.Errorf("PVC %s already exists but cannot be read to tell its layout: %w", pvc.Name, gerr)
	}
	layout, lerr := PVCLayoutOf(existing)
	if lerr != nil {
		return LayoutLegacy, lerr
	}
	if layout == LayoutLegacy {
		b.Log(config.LvlWarn, "PVC %s has no %s annotation (created before the service-directories layout, or with prov-kube-pvc-layout = legacy): the database is provisioned on it with the legacy layout, datadir at the PVC root. It is not migrated.", pvc.Name, PVCLayoutAnnotation)
	}
	return layout, nil
}

// StopDatabase scales the Deployment to 0 replicas --
// a genuine stop, not a no-op. Not a Delete of the Deployment itself, so
// K8SStartDatabaseService can bring it back with a plain scale-up.
func (b *Backend) StopDatabase(client kclient.Interface, name string) error {
	patch := []byte(`{"spec":{"replicas":0}}`)
	_, err := client.AppsV1().Deployments(b.Settings.Namespace).Patch(context.TODO(), name, ktypes.StrategicMergePatchType, patch, metav1.PatchOptions{})
	if err != nil {
		b.Log(config.LvlErr, "Cannot stop database %s: %s ", name, err)
	}
	return err
}

// LifecycleWaitTimeout is the one deadline of the waits an explicit database lifecycle operation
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
// Each API request inside a wait is bounded on its own (APICallTimeout). The waits belong to
// explicit lifecycle operations (API actions, rolling operations, bootstrap, deletion), which block
// their caller until they finish. The monitoring and failover paths traced for MariaDB, MySQL and
// Percona do not reach them. The generic PostgreSQL planned-switchover chain (postgresSwitchover ->
// postgresStartServer -> StartDatabaseService) can structurally reach a Kubernetes Start, but
// PostgreSQL provisioning on Kubernetes is not implemented or validated: that is an unconfirmed,
// support-limited risk, with no monitoring degradation demonstrated (see "Single-writer safety" in
// doc/implementation/cluster/KUBERNETES_PROVISIONING.md).
const LifecycleWaitTimeout = 90 * time.Second

// DeploymentPVCClaims lists the PersistentVolumeClaims the Deployment's Pod template mounts: the
// database's actual data claim, not a name rebuilt from a convention. fallback is used only when the
// template names none.
func DeploymentPVCClaims(dep *appsv1.Deployment, fallback string) []string {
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

// PVCConsumers lists the Pods of the cluster namespace whose volumes reference one of claims: every
// such Pod, whatever its labels, owner (old ReplicaSets included), readiness, phase or deletion state.
// A Terminating Pod still runs its containers until the kubelet has stopped them, so it counts.
// The whole namespace is listed on purpose: a field selector cannot filter on volumes, and a label
// selector would miss a Pod that does not carry ours; the cost is one list per poll.
func (b *Backend) PVCConsumers(client kclient.Interface, claims []string) ([]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), APICallTimeout)
	defer cancel()
	pods, err := client.CoreV1().Pods(b.Settings.Namespace).List(ctx, metav1.ListOptions{})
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

// WaitPVCConsumersGone returns nil only once no Pod references any of claims. A list that fails is
// retried until the deadline (a scale-up never follows a failed read); at the deadline the error names
// the Pods still holding the claim or the last API error. Nothing is deleted or scaled here, a stale
// Pod object (for instance an evicted one) is for the operator to remove.
func (b *Backend) WaitPVCConsumersGone(client kclient.Interface, claims []string, timeout, poll time.Duration) error {
	_, err := b.WaitPVCConsumersGoneUnless(client, claims, timeout, poll, nil)
	return err
}

// WaitPVCConsumersGoneUnless is WaitPVCConsumersGone with one more way out, for a caller whose
// goal another operation may reach while it waits: before every poll after the first, superseded (nil
// for none) is asked whether that is so, and when it says true the wait ends at once, with true and no
// error, whether or not the Pods are gone. The wait itself never scales or deletes anything, so ending
// it early cannot start a process. A superseded that fails never counts as "no": that poll is not
// completed (no Pod list, nothing proceeds), the error is retried until the deadline, and a permanent
// refusal (Forbidden, Unauthorized) ends the wait at once.
func (b *Backend) WaitPVCConsumersGoneUnless(client kclient.Interface, claims []string, timeout, poll time.Duration, superseded func() (bool, error)) (bool, error) {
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
				return false, fmt.Errorf("not allowed to read Deployment in namespace %s (replication-manager's Kubernetes identity needs `get` on `deployments` there), not scaling up: %w", b.Settings.Namespace, err)
			}
			lastErr = err
		}
		if lastErr == nil {
			holders, lastErr = b.PVCConsumers(client, claims)
			if lastErr == nil && len(holders) == 0 {
				return false, nil
			}
		}
		if apierrors.IsForbidden(lastErr) || apierrors.IsUnauthorized(lastErr) {
			// permanent, not worth the deadline: the Pods cannot be checked, so nothing proceeds
			return false, fmt.Errorf("not allowed to list Pods in namespace %s (replication-manager's Kubernetes identity needs `list` on `pods` there), not scaling up or creating the Deployment: %w", b.Settings.Namespace, lastErr)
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

// StartDatabase scales the Deployment to 1 replica -- idempotent (a Deployment
// that already runs is patched to 1 as before, with no wait, since Start is called unconditionally
// regardless of whether Stop actually ran). Creates a brand new pod when scaling up from 0,
// re-running the init container. A genuine 0 -> 1 first waits (WaitPVCConsumersGone) until no
// Pod, terminating ones included, still references the data PVC: the scale-down returns when the
// patch is accepted, not when the old database process has exited, and the ReplicaSet controller does
// not count a Terminating Pod when it creates the replacement (observed on Kubernetes v1.37 with a
// sentinel workload: a raw scale-up right after the scale-down ran both containers together).
// A genuine 0 -> 1 issues its scale-up PATCH only after that wait has succeeded; while it waits it only
// reads. If the Deployment is seen to have left zero replicas meanwhile (another operation scaled it
// up), the wait ends and, at one replica, this call issues no PATCH of its own.
// On timeout or API error nothing is scaled.
func (b *Backend) StartDatabase(client kclient.Interface, name string) error {
	return b.StartDatabaseWithWait(client, name, LifecycleWaitTimeout, RolloutPollInterval)
}

func (b *Backend) StartDatabaseWithWait(client kclient.Interface, name string, timeout, poll time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), APICallTimeout)
	dep, err := client.AppsV1().Deployments(b.Settings.Namespace).Get(ctx, name, metav1.GetOptions{})
	cancel()
	if err != nil {
		b.Log(config.LvlErr, "Cannot start database %s: cannot read its Deployment: %s ", name, err)
		return err
	}
	if dep.Spec.Replicas != nil && *dep.Spec.Replicas == 0 {
		claims := DeploymentPVCClaims(dep, DatabasePVCName(b.Settings.Namespace, name))
		// While this Start waits, another Start may scale the Deployment up and its Pod then holds the
		// claim; waiting for that Pod to go would only time out. So the Deployment is read again before
		// each later poll: no longer at zero replicas means this call has no scale-up of its own to issue,
		// and it issues no scale-up PATCH. That is the decision a Start already makes on a Deployment that
		// runs (no wait, no Pod list). It does not know who changed the replicas, nor whether that change
		// was safe: the PVC-consumer guard is not a distributed lock and cannot protect against another
		// Start that did not check, an operator or another controller.
		var observed *int32
		superseded := func() (bool, error) {
			ctx, cancel := context.WithTimeout(context.Background(), APICallTimeout)
			defer cancel()
			current, err := client.AppsV1().Deployments(b.Settings.Namespace).Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				return false, err
			}
			if current.Spec.Replicas != nil && *current.Spec.Replicas == 0 {
				return false, nil
			}
			observed = current.Spec.Replicas
			return true, nil
		}
		scaledUp, err := b.WaitPVCConsumersGoneUnless(client, claims, timeout, poll, superseded)
		if err != nil {
			b.Log(config.LvlErr, "Cannot start database %s: %s ", name, err)
			return err
		}
		if scaledUp && (observed == nil || *observed == 1) {
			b.Log(config.LvlInfo, "Database %s was scaled up by another operation while this start waited: no second patch ", name)
			return nil
		}
		// scaled to more than one by someone else: falls through to the patch, which only brings it back to one
	}
	patch := []byte(`{"spec":{"replicas":1}}`)
	pctx, pcancel := context.WithTimeout(context.Background(), APICallTimeout)
	defer pcancel()
	_, err = client.AppsV1().Deployments(b.Settings.Namespace).Patch(pctx, name, ktypes.StrategicMergePatchType, patch, metav1.PatchOptions{})
	if err != nil {
		b.Log(config.LvlErr, "Cannot start database %s: %s ", name, err)
	}
	return err
}

// MemoryResourcesFragment is the strategic-merge "resources" sub-map for
// one container's memory Requests==Limits.
func MemoryResourcesFragment(mb int) map[string]interface{} {
	memStr := strconv.Itoa(mb) + "Mi"
	return map[string]interface{}{
		"requests": map[string]string{"memory": memStr},
		"limits":   map[string]string{"memory": memStr},
	}
}

// NoMemoryResourcesFragment is the strategic-merge "resources" sub-map that deletes a
// container's memory request AND limit (a null removes the key): what makes an existing
// Deployment, whose dbjobs template still carries the old request == limit, match the
// no-resources dbjobs container of DBJobsContainerResources.
func NoMemoryResourcesFragment() map[string]interface{} {
	return map[string]interface{}{
		"requests": map[string]interface{}{"memory": nil},
		"limits":   map[string]interface{}{"memory": nil},
	}
}

// DBJobsHasLegacyMemory reports whether dep's dbjobs container still carries a memory request or
// limit: what earlier versions gave it (a fixed 128Mi, #2369). OpenSVC's jobs container has none, in
// either prov-db-docker-run-args-limit mode.
func DBJobsHasLegacyMemory(dep *appsv1.Deployment, name string) bool {
	if dep == nil {
		return false
	}
	for _, c := range dep.Spec.Template.Spec.Containers {
		if c.Name != DBJobsContainerName(name) {
			continue
		}
		_, req := c.Resources.Requests[apiv1.ResourceMemory]
		_, lim := c.Resources.Limits[apiv1.ResourceMemory]
		return req || lim
	}
	return false
}

// DeploymentReadTimeout bounds the read of the Deployment a Pod-replacing path inspects before it
// patches. A variable only so a test can make the deadline short; it is APICallTimeout.
var DeploymentReadTimeout = APICallTimeout

// GetDeploymentForResources reads the Deployment a Pod-replacing path is about to patch, to know
// whether its template still carries the old dbjobs resources (and, with the limit on, which
// containers exist). The read has its OWN bounded context (DeploymentReadTimeout): the caller
// patches under a context of its own, created after this returns, so a read that ran into its
// deadline cannot leave the patch with an expired one.
//
// With prov-db-docker-run-args-limit on the read is required, as it always was, and a failure is an
// error (fail closed). With it off the patch does not depend on the read -- a clean Deployment is
// patched exactly as before -- so a failed or timed-out read only skips the dbjobs clean-up of a
// legacy Deployment (nil, nil) and the restart goes on.
func (b *Backend) GetDeploymentForResources(client kclient.Interface, name, action string) (*appsv1.Deployment, error) {
	ctx, cancel := context.WithTimeout(context.Background(), DeploymentReadTimeout)
	defer cancel()
	dep, err := client.AppsV1().Deployments(b.Settings.Namespace).Get(ctx, name, metav1.GetOptions{})
	if err == nil {
		return dep, nil
	}
	if b.Settings.ContainerLimits {
		b.Log(config.LvlErr, "Cannot %s %s: %s ", action, name, err)
		return nil, err
	}
	b.Log(config.LvlWarn, "Cannot read %s to clean any legacy dbjobs resources, %s goes on without: %s ", name, action, err)
	return nil, nil
}

// RecreateStrategyPatch is the strategic-merge "strategy" value that moves an existing database
// Deployment to Recreate: the type, and a null that removes the old rollingUpdate block (the API
// rejects Recreate with a rollingUpdate left in place). It is sent inside the Deployment patches the
// restart, force re-pull and update-config operations already make, so a Deployment created before
// the strategy was explicit migrates on its next lifecycle operation. A strategy change alone does not
// touch the Pod template, so it never replaces a Pod by itself: no separate migration restarts a
// healthy database. nil when dep is known and already Recreate; dep may be nil (unknown), the patch
// is then sent (it changes nothing on a Deployment that already is Recreate).
func RecreateStrategyPatch(dep *appsv1.Deployment) map[string]interface{} {
	if dep != nil && dep.Spec.Strategy.Type == appsv1.RecreateDeploymentStrategyType && dep.Spec.Strategy.RollingUpdate == nil {
		return nil
	}
	return map[string]interface{}{"type": string(appsv1.RecreateDeploymentStrategyType), "rollingUpdate": nil}
}

// ContainerMemoryResourcesPatch is the SINGLE authoritative source for the
// strategic-merge "containers" entries every Pod-replacing restart path
// (RestartDatabase, ForceRepullDatabase)
// patches onto the Deployment template, so none of them can ever drift onto
// different numbers (the exact drift that let a fallback restart recreate
// the OLD template limit even after Repman had already confirmed/applied a
// new DB memory target). Two independent parts:
//   - with prov-db-docker-run-args-limit on, the DB container to the limit the
//     provisioning builder renders (DatabaseMemoryMiB) -- the Kubernetes
//     counterpart of OpenSVC re-rendering the full deployment on a restart
//     (UpgradeDatabaseDeploymentOnStart). With the flag off the database memory is
//     left exactly as it was;
//   - in either mode, when dep's template still carries a dbjobs memory request or
//     limit from an earlier version, a null that removes both, so an existing
//     Deployment migrates to the no-resources dbjobs container (OpenSVC's jobs
//     container carries none either way). Only included when dep already has the
//     container AND the resources: patching a name that doesn't exist would create
//     a NEW, incomplete container (missing image, command, volume mounts), the same
//     landmine UpdateDatabaseServiceConfigWithClient's own doc comment describes.
//
// nil when there is nothing to patch: with the flag off, a clean Deployment (no legacy dbjobs
// resources) gets no entry at all, so its patch body is as before this change. Callers only send
// it when it is not empty (a null list would delete the containers). dep may be nil (unknown):
// only the database part.
func ContainerMemoryResourcesPatch(dep *appsv1.Deployment, name string, r orchestrators.Resources) []map[string]interface{} {
	var patch []map[string]interface{}
	if r.OnContainer {
		if mb, ok := DatabaseMemoryMiB(r); ok {
			patch = append(patch, map[string]interface{}{"name": name, "resources": MemoryResourcesFragment(mb)})
		}
	}
	if DBJobsHasLegacyMemory(dep, name) {
		patch = append(patch, map[string]interface{}{"name": DBJobsContainerName(name), "resources": NoMemoryResourcesFragment()})
	}
	return patch
}

// RestartDatabase triggers a rolling pod replacement
// like `kubectl rollout restart`, patching only the restartedAt annotation
// -- unlike ForceRepullDatabase, never ImagePullPolicy:
// a plain restart (used by RollingRestart, often on a schedule) must never
// silently re-pull a different image.
//
// The SAME patch also carries what ContainerMemoryResourcesPatch computes: with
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
// Needs a bounded Get first (GetDeploymentForResources, a context of its own; the patch
// below has another) to know whether dep still carries the old dbjobs resources -- still not
// Update(): the Get is read-only and the Patch call below never uses its resourceVersion, so
// this does not reintroduce the resourceVersion problem EnsureDatabaseSecret has with Update().
func (b *Backend) RestartDatabase(client kclient.Interface, name string, r orchestrators.Resources) error {
	templatePatch := map[string]interface{}{
		"metadata": map[string]interface{}{
			"annotations": map[string]string{"kubectl.kubernetes.io/restartedAt": time.Now().Format(time.RFC3339)},
		},
	}
	dep, err := b.GetDeploymentForResources(client, name, "restart")
	if err != nil {
		return err
	}
	if containers := ContainerMemoryResourcesPatch(dep, name, r); len(containers) > 0 {
		templatePatch["spec"] = map[string]interface{}{"containers": containers}
	}
	specPatch := map[string]interface{}{"template": templatePatch}
	if strategy := RecreateStrategyPatch(dep); strategy != nil {
		specPatch["strategy"] = strategy
	}
	patch, err := json.Marshal(map[string]interface{}{"spec": specPatch})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), APICallTimeout) // its own, after the read
	defer cancel()
	_, err = client.AppsV1().Deployments(b.Settings.Namespace).Patch(ctx, name, ktypes.StrategicMergePatchType, patch, metav1.PatchOptions{})
	if err != nil {
		b.Log(config.LvlErr, "Cannot restart %s: %s ", name, err)
	}
	return err
}

const RolloutCompleteTimeout = 90 * time.Second
const RolloutPollInterval = 2 * time.Second

// WaitRolloutComplete polls the Deployment until the rolling
// replacement genuinely completes -- the same condition `kubectl rollout
// status` checks -- or returns an error on timeout. Needed because
// WaitRejoin's own signal (K8SRestartDatabaseServiceWaitRejoin,
// cluster/cluster_tst.go) only fires on a PrevState==stateFailed
// transition, which a clean rollout may never trigger: without this check
// a stalled rollout (image pull failure, scheduling problem, PVC attach
// issue) is indistinguishable from a fast successful one.
func (b *Backend) WaitRolloutComplete(client kclient.Interface, name string, timeout, pollInterval time.Duration) error {
	deploymentsClient := client.AppsV1().Deployments(b.Settings.Namespace)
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

// ForceRepullDatabase triggers a rolling pod
// replacement like `kubectl rollout restart`, by patching the pod
// template's restartedAt annotation -- the Deployment controller treats
// that as a spec change and rolls out even though nothing else differs.
// ImagePullPolicy is patched in the same call to the *current* setting,
// since DatabaseDeployment only sets it at creation time. Not Update():
// same resourceVersion problem as EnsureDatabaseSecret.
//
// This is the fallback path a native Kubernetes resize dispatch reaches
// on timeout/Deferred/Infeasible (server.SetRestartCookie, cluster_resize_k8s.go)
// AND the path CheckRestartContainerCookies (reachable every monitor tick,
// see cluster.go) drives automatically for any RestartRidJobsContainer
// cookie -- so it MUST carry the current database memory limit and the dbjobs
// clean-up too (ContainerMemoryResourcesPatch, the same single source
// RestartDatabase uses): without it, a replacement Pod
// created by this path would revert to whatever the Deployment template held
// at last (re)provision even though Repman may have already applied a new
// DB-side memory configuration expecting the larger cgroup. Bounded by
// APICallTimeout, not context.TODO(): this call is reachable from the
// perpetual monitor loop (F2), which must never be allowed to stall on a
// hung API request. Needs a bounded Get first (GetDeploymentForResources,
// a context of its own; the patch has another) to know whether dep still
// carries the old dbjobs resources -- still not Update(): the Get is read-only
// and the Patch call below never uses its resourceVersion.
//
// With the flag off the database memory is never part of the patch; a clean
// Deployment is patched as before (an extra, tolerated read aside) and only a
// legacy Deployment gets the dbjobs clean-up entry (see
// RestartDatabase).
func (b *Backend) ForceRepullDatabase(client kclient.Interface, name string, r orchestrators.Resources) error {
	containers := []map[string]interface{}{
		{"name": name, "imagePullPolicy": string(b.ImagePullPolicy())},
	}
	dep, err := b.GetDeploymentForResources(client, name, "force image re-pull")
	if err != nil {
		return err
	}
	for _, c := range ContainerMemoryResourcesPatch(dep, name, r) {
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
	if strategy := RecreateStrategyPatch(dep); strategy != nil {
		specPatch["strategy"] = strategy
	}
	patch, err := json.Marshal(map[string]interface{}{"spec": specPatch})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), APICallTimeout) // its own, after the read
	defer cancel()
	_, err = client.AppsV1().Deployments(b.Settings.Namespace).Patch(ctx, name, ktypes.StrategicMergePatchType, patch, metav1.PatchOptions{})
	if err != nil {
		b.Log(config.LvlErr, "Cannot force image re-pull for %s: %s ", name, err)
	}
	return err
}

// UpdateDatabaseImage patches the Deployment's pod
// template so the main DB container (named exactly like the Deployment) and,
// if present, its dbjobs sidecar (named "<deployment>-dbjobs",
// DatabaseDeployment) both track image (the description's: prov-db-image's release) -- the
// Kubernetes counterpart of OpenSVC's database service config update, used by
// RollingUpgrade (cluster/cluster_roll.go) to actually change the running
// image instead of only restarting the existing spec.
//
// forcePull=true patches PullAlways regardless of prov-kube-image-force-pull,
// so the upgrade's pull phase re-fetches the tag even when it was already
// cached locally under a different digest; forcePull=false restores the
// steady-state ImagePullPolicy.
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
//
// Section 6 item 5: Kubernetes refreshes only the image, the pull policy and the memory (the
// resources contract below) of a live database's Deployment (#1775), where OpenSVC pushes the
// whole definition; the rest of the description is not re-rendered here.
func (b *Backend) UpdateDatabaseImage(client kclient.Interface, name, image string, r orchestrators.Resources, forcePull bool, keepImage bool) error {
	deploymentsClient := client.AppsV1().Deployments(b.Settings.Namespace)
	dep, err := deploymentsClient.Get(context.TODO(), name, metav1.GetOptions{})
	if err != nil {
		b.Log(config.LvlErr, "Cannot fetch Kubernetes deployment %s: %s ", name, err)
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
		b.Log(config.LvlErr, "%s", err)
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
		b.Log(config.LvlErr, "%s", err)
		return err
	}

	pullPolicy := b.ImagePullPolicy()
	if forcePull {
		pullPolicy = apiv1.PullAlways
	}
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
	// and the force re-pull use (ContainerMemoryResourcesPatch) -- the Kubernetes counterpart of
	// OpenSVC re-rendering the full deployment before the start (UpgradeDatabaseDeploymentOnStart).
	// With prov-db-docker-run-args-limit on the database container takes the memory limit and
	// request of GetDBContainerMemoryCapMB; with it off the database memory is left as it is. In
	// either mode an old dbjobs memory request and limit are removed. Image and pull policy are
	// unchanged by it.
	for _, c := range ContainerMemoryResourcesPatch(dep, name, r) {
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
	if strategy := RecreateStrategyPatch(dep); strategy != nil {
		specPatch["strategy"] = strategy
	}
	patch, err := json.Marshal(map[string]interface{}{"spec": specPatch})
	if err != nil {
		return err
	}

	_, err = deploymentsClient.Patch(context.TODO(), name, ktypes.StrategicMergePatchType, patch, metav1.PatchOptions{})
	if err != nil {
		b.Log(config.LvlErr, "Cannot update database image for %s: %s ", name, err)
	}
	return err
}

// PVC and Namespace are intentionally retained — PVC deletion is
// destructive (and now also destroys the persisted conf.d/init subPaths
// mounted from it, ConfPersistSubPath/InitPersistSubPath, not just
// the database's own data) and retention semantics are an open question.
func (b *Backend) UnprovisionDatabase(client kclient.Interface, name string) error {
	return b.UnprovisionDatabaseWithWait(client, name, LifecycleWaitTimeout, RolloutPollInterval)
}

// WaitDeploymentGone returns nil only once the Deployment API reports NotFound. The delete is
// foreground, so the Deployment stays (with a deletion timestamp) until the garbage collector has
// removed its dependents, its ReplicaSets and their Pods. NotFound is therefore control-plane
// evidence that the Deployment and the relevant dependent API objects have been removed. It is not
// proof that a database process has exited (a Pod force-deleted while its kubelet is unreachable, or
// a Deployment deleted without foreground propagation, can leave one running) nor of storage
// fencing: WaitPVCConsumersGone covers the Pods that still reference the claim. A Deployment that
// is still there at the deadline is an error; it is never force-deleted.
func (b *Backend) WaitDeploymentGone(client kclient.Interface, name string, timeout, poll time.Duration) error {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for {
		ctx, cancel := context.WithTimeout(context.Background(), APICallTimeout)
		_, err := client.AppsV1().Deployments(b.Settings.Namespace).Get(ctx, name, metav1.GetOptions{})
		cancel()
		if apierrors.IsNotFound(err) {
			return nil
		}
		if apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err) {
			return fmt.Errorf("not allowed to read Deployment %s in namespace %s (replication-manager's Kubernetes identity needs `get` on `deployments` there), cannot confirm it is gone: %w", name, b.Settings.Namespace, err)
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

// UnprovisionDatabaseWithWait deletes the Deployment and the Service, then waits (bounded,
// LifecycleWaitTimeout) for the Deployment to be gone: the foreground delete returns as soon as the
// API accepts it, and a reprovision that followed would find the old Deployment still there. The PVC
// and the namespace are retained as before. Exactly one error is returned.
func (b *Backend) UnprovisionDatabaseWithWait(client kclient.Interface, name string, timeout, poll time.Duration) error {
	deletePolicy := metav1.DeletePropagationForeground
	var firstErr error

	deploymentsClient := client.AppsV1().Deployments(b.Settings.Namespace)
	deploymentDeleteFailed := false
	delCtx, delCancel := context.WithTimeout(context.Background(), APICallTimeout) // every request of a wait-holding operation is bounded
	delErr := deploymentsClient.Delete(delCtx, name, metav1.DeleteOptions{PropagationPolicy: &deletePolicy})
	delCancel()
	if err := delErr; err != nil && !apierrors.IsNotFound(err) {
		b.Log(config.LvlErr, "Cannot delete Kubernetes deployment %s %s ", name, err)
		firstErr = err
		deploymentDeleteFailed = true
	} else {
		b.Log(config.LvlInfo, "Deleted Kubernetes deployment %s.", name)
	}

	servicesClient := client.CoreV1().Services(b.Settings.Namespace)
	svcCtx, svcCancel := context.WithTimeout(context.Background(), APICallTimeout)
	svcErr := servicesClient.Delete(svcCtx, name, metav1.DeleteOptions{PropagationPolicy: &deletePolicy})
	svcCancel()
	if err := svcErr; err != nil && !apierrors.IsNotFound(err) {
		b.Log(config.LvlErr, "Cannot delete Kubernetes service %s %s ", name, err)
		if firstErr == nil {
			firstErr = err
		}
	} else {
		b.Log(config.LvlInfo, "Deleted Kubernetes service %s.", name)
	}

	if !deploymentDeleteFailed {
		if err := b.WaitDeploymentGone(client, name, timeout, poll); err != nil {
			b.Log(config.LvlErr, "Unprovision of %s: %s ", name, err)
			if firstErr == nil {
				firstErr = err
			}
		}
	}

	return firstErr
}

// DatabaseHandle is what ProvisionDatabase asks the cluster for while it runs, in this order.
type DatabaseHandle interface {
	// PublishSecrets writes the cluster's Secret before any Deployment maps it: the root
	// password, the jobs key, the API auth header (through the store writer, reported to the
	// credential stores).
	PublishSecrets(client kclient.Interface) error
	// VolumeLayout reports the layout of the data volume once known (the run-as warning).
	VolumeLayout(serviceDirs bool)
	// NodeHostnameLabel is the node label the Deployment is placed with (the server's agent);
	// an error is logged by the handle and ends the provisioning.
	NodeHostnameLabel() (string, error)
	// Describe is the server's full description, built when the Deployment is rendered.
	Describe() orchestrators.ServiceDescription
	// SensorForbidden is the error of a namespace policy that refuses the resource sensor's
	// shared process namespace (its states and its log line).
	SensorForbidden(err error) error
	// WaitStarted waits for the database to start; its result is not the provisioning's.
	WaitStarted()
}

// ProvisionDatabase creates the database service of d (its identity: name and port): the
// namespace, the Secret's credentials, the PVC, the headless Service with prov-net-cni, the
// Deployment and the Service, then waits for the start as OpenSVC does.
func (b *Backend) ProvisionDatabase(client kclient.Interface, d orchestrators.ServiceDescription, h DatabaseHandle) error {
	ns := b.Settings.Namespace
	b.EnsureNamespace(client, ns)
	// The credentials (the root password, the jobs key, the auth header) are in the Secret before
	// any Deployment maps them; a monitor that becomes active later repairs them.
	if err := h.PublishSecrets(client); err != nil {
		return err
	}

	// the layout a new PVC would get is a configuration error before anything is created on it (#2395)
	if _, cfgErr := ConfiguredPVCLayout(b.Settings.PVCLayout); cfgErr != nil {
		b.Log(config.LvlErr, "Cannot provision %s: %s ", d.Name, cfgErr)
		return cfgErr
	}
	pvcLayout, pvcerr := b.EnsureDatabasePVC(client, b.DatabasePVC(d.Name))
	if pvcerr != nil {
		b.Log(config.LvlErr, "Cannot deploy Kubernetes pvc %s ", pvcerr)
		return pvcerr
	}
	// reported once the layout of the volume is known: the new layout gives the data to the volume owner like OpenSVC
	h.VolumeLayout(pvcLayout == LayoutServiceDirs)

	// Nothing to prime: config now persists on the PVC itself, written by the init container's own
	// fetch at pod-start time. The live endpoint the init container's wget hits already regenerates
	// config.tar.gz fresh on every request.
	deploymentsClient := client.AppsV1().Deployments(ns)

	port, err := strconv.Atoi(d.Database.Port)
	if err != nil {
		b.Log(config.LvlErr, "Invalid database port %s: %s ", d.Database.Port, err)
		return err
	}
	if b.Settings.NetCNI {
		b.EnsureHeadlessService(client, port)
	}
	nodeHostnameLabel, err := h.NodeHostnameLabel()
	if err != nil {
		return err
	}
	// The container resources (rendered by the builder below) are the description's, read fresh:
	// the dynamic resize updates prov-db-memory BEFORE it is dispatched, so a genuine recreate here
	// picks up the last confirmed target with no separate persistence mechanism needed.
	deployment := b.DatabaseDeployment(h.Describe(), port, nodeHostnameLabel, pvcLayout)

	// Enable the DBU resource sensor's pod requirement: a shared PID namespace so the "-dbjobs"
	// sidecar reads the database container's own cgroup via /proc/<pid>/root (no hostPath, no node
	// access). monitoring-system-resources is a capability that changes the service definition --
	// the same way enabling OpenSVC's own resource-sensor capability changes the service definition
	// there, and OpenSVC does not retry with that capability silently dropped. So if the cluster's
	// admission (PodSecurity) forbids shareProcessNamespace, provisioning does NOT fall back to a
	// sensor-less Deployment: that would let an operator believe the DBU sensor is active when it
	// can never run under this namespace policy. It fails the provisioning call instead (ERR00113)
	// so the operator sees the capability gap immediately, not as a silently-degraded WARN0212
	// discovered later. A Cloud18-managed cluster (we set the policy) admits it and never hits this
	// path. See doc/implementation/cluster/DBU_RESOURCE_SENSOR.md.
	sensorEnabled := b.Settings.SystemResources
	if sensorEnabled {
		share := true
		deployment.Spec.Template.Spec.ShareProcessNamespace = &share
	}

	// A new Deployment starts at one replica: the scale-up rule applies, no Pod may still use the data
	// PVC (retained across an unprovision). Nothing to wait for on a first provisioning, and an
	// existing Deployment is not created again, so it is not checked.
	if guardErr := b.WaitBeforeCreatingDeployment(client, deployment, LifecycleWaitTimeout, RolloutPollInterval); guardErr != nil {
		b.Log(config.LvlErr, "Cannot provision %s: %s ", deployment.Name, guardErr)
		return guardErr
	}

	// Create Deployment
	b.Log(config.LvlInfo, "Creating Kubernetes deployment...")
	result, err := deploymentsClient.Create(context.TODO(), deployment, metav1.CreateOptions{})
	if sensorEnabled && apierrors.IsForbidden(err) {
		return h.SensorForbidden(err)
	}
	if err != nil && !apierrors.IsAlreadyExists(err) {
		b.Log(config.LvlErr, "Cannot deploy Kubernetes deployment %s ", err)
		return err
	}
	if apierrors.IsAlreadyExists(err) {
		// idempotent only for a Deployment that stays: one still being deleted is not a provisioned
		// service, it disappears when its deletion completes
		if existErr := b.ExistingDeploymentUsable(client, deployment.Name); existErr != nil {
			b.Log(config.LvlErr, "Cannot provision %s: %s ", deployment.Name, existErr)
			return existErr
		}
		// and only for a Deployment rendered for the layout the volume has (#2395)
		if layoutErr := b.ExistingDeploymentMatchesPVCLayout(client, deployment.Name, d.Name, DatabasePVCName(ns, d.Name), pvcLayout); layoutErr != nil {
			b.Log(config.LvlErr, "Cannot provision %s: %s ", deployment.Name, layoutErr)
			return layoutErr
		}
	}
	if err == nil {
		b.Log(config.LvlInfo, "Created Kubernetes deployment %q.\n", result.GetObjectMeta().GetName())
	}
	// The admin-login warning is about the Deployment that stands (the one just created, or the existing one a
	// provisioning keeps), not about what this replication-manager would render now.
	var created *appsv1.Deployment
	if err == nil {
		created = result
	}
	if msg := b.AdminGrantWarning(d.Name, b.DeploymentInEffect(client, created, deployment.Name, apierrors.IsAlreadyExists(err))); msg != "" {
		b.Log(config.LvlWarn, "%s", msg)
	}
	servicesClient := client.CoreV1().Services(ns)

	service := DatabaseService(d.Name, port)
	b.Log(config.LvlInfo, "Creating service...")
	result2, err2 := servicesClient.Create(context.TODO(), service, metav1.CreateOptions{})
	if err2 != nil && !apierrors.IsAlreadyExists(err2) {
		b.Log(config.LvlErr, "Cannot deploy Kubernetes service %s ", err2)
		return err2
	}
	if err2 == nil {
		b.Log(config.LvlInfo, "Created Kubernetes service %s.\n", result2.GetObjectMeta().GetName())
	}
	if b.Settings.NetCNI {
		b.Log(config.LvlInfo,
			"Server %s reachable via CoreDNS at %s (in-cluster clients, or an external repman with its resolver pointed at CoreDNS)", d.Name, d.Name+b.Settings.Domain)
	}
	// The same wait OpenSVC's database provisioning ends with, and handled the same way: it is bounded by
	// monitoring-wait-retry x monitoring-ticker, its result is not the provisioning's, and
	// the provisioning of the services gates on WaitDatabaseCanConn.
	h.WaitStarted()

	return nil
}

// PatchNamedSecret creates or merge-patches the Secret namespace/name with the given key/value
// pairs, without reporting them anywhere. Update path is a merge Patch, not Update() (which
// requires the current resourceVersion a freshly-built object never has); a merge Patch also
// leaves any other key already on the Secret untouched.
func (b *Backend) PatchNamedSecret(ctx context.Context, client kclient.Interface, namespace, name string, values map[string]string) error {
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
		// json.Marshal, not manual string concatenation: a credential can contain arbitrary
		// characters, and Go's own quoting syntax (strconv.Quote) isn't guaranteed identical to JSON's.
		patch, marshalErr := json.Marshal(struct {
			StringData map[string]string `json:"stringData"`
		}{StringData: values})
		if marshalErr != nil {
			return marshalErr
		}
		_, err = secretsClient.Patch(ctx, name, ktypes.MergePatchType, patch, metav1.PatchOptions{})
	}
	if err != nil {
		b.Log(config.LvlErr, "Cannot provision Kubernetes secret %s ", err)
		return err
	}
	return nil
}
