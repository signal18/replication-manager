// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package kubernetes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/orchestrators"
	apiv1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	ktypes "k8s.io/apimachinery/pkg/types"
	kclient "k8s.io/client-go/kubernetes"
)

// The lifecycle of an app service (#2639) on the objects of app.go, with the steps and the results
// of the OpenSVC backend's.
//
// An app's objects may have the name of another service's: its Deployment <app>-app the one of a
// database server, its Service <app> the databases' shared one (db), its claim <app>-<volume>-app
// the one of another app. So an object is read first, and only one that carries the app's label is
// reused, changed or deleted.

// AppHandle is the app as the backend asks it while an action runs.
type AppHandle interface {
	Name() string
	// RefuseMonitorOnly refuses an action on a monitor-only app (its service is not ours).
	RefuseMonitorOnly() error
	// ProvisionDatabase creates the app's schema and user before the service runs (#1870).
	ProvisionDatabase() error
	// RenewToken renews the app's API token when close to expiry (#2158).
	RenewToken() error
	// ValidateVolumeSizes refuses a volume size the orchestrator cannot make.
	ValidateVolumeSizes() error
	// AdoptEngineCredential: an engine app that is a monitored server brings the cluster its
	// credential.
	AdoptEngineCredential()
	// Values are the app's variables, resolved now; MapsDigest is the digest of what they are made
	// from, which the ConfigMap keeps (AppMapsAnnotation).
	Values() (AppValues, error)
	MapsDigest() string
	// Describe checks the app's configuration and describes the app as it is now.
	Describe() (orchestrators.ServiceDescription, error)
	// DefinitionResult is told whether the app's definition was accepted (nil) or why not.
	DefinitionResult(err error)
	// Volumes are the names of the app's volumes.
	Volumes() []string
	// EngineScripts are the scripts the containers of an engine app run, by the name of their
	// variable, as this build has them.
	EngineScripts() (map[string]string, error)
	// ReportSecret hands a value written to the app's Secret to the credential stores (never read
	// back).
	ReportSecret(key, value string)
}

// ProvisionApp provisions an app: its database and its token first, then its Service, its variables,
// its PVCs and its workload, last its routes. The app's workload, Service and PVCs that exist already
// are reused as they are, and nothing is undone after a failure. Routes that cannot be published are
// logged and the app stays provisioned, as on OpenSVC (update-routes publishes them later).
func (b *Backend) ProvisionApp(client kclient.Interface, h AppHandle) (err error) {
	defer func() { err = b.appActionError("provision", h, err) }()
	existing, err := b.appWorkload(client, h.Name())
	if err != nil {
		return err
	}
	if existing != nil {
		if err := reusableAppObject(existing.kind, h.Name(), existing.object); err != nil {
			return err
		}
	}
	if err := h.ProvisionDatabase(); err != nil {
		return err
	}
	// a failure keeps the current token, still valid, and the provision goes on
	if err := h.RenewToken(); err != nil {
		b.Log(config.LvlWarn, "App %s: API token not renewed: %s", h.Name(), err)
	}
	if err := h.ValidateVolumeSizes(); err != nil {
		return err
	}
	h.AdoptEngineCredential()
	values, err := h.Values()
	if err != nil {
		return err
	}
	objects, err := b.appObjectsNow(h, values)
	if err != nil {
		return err
	}

	ns := b.Settings.Namespace
	b.EnsureNamespace(client, ns)
	if err := ensureAppObject(client.CoreV1().Services(ns), "Service", h.Name(), objects.Service); err != nil {
		return err
	}
	if err := b.pushAppMaps(client, h, values); err != nil {
		return err
	}
	if err := b.ensureAppPVCs(client, h.Name(), objects.PVCs); err != nil {
		return err
	}
	if existing != nil {
		b.Log(config.LvlInfo, "App %s: %s %s exists already, reused as it is", h.Name(), existing.kind, existing.object.GetName())
	} else if err := b.createAppWorkload(client, h, objects); err != nil {
		return err
	}
	_ = b.ProvisionAppRoutes(client, h) // its error is logged
	return nil
}

func (b *Backend) createAppWorkload(client kclient.Interface, h AppHandle, objects *AppObjects) error {
	// as before a database's creation: a pod a failed operation left may still use the volumes
	if err := b.WaitPVCConsumersGone(client, appClaims(h), LifecycleWaitTimeout, RolloutPollInterval); err != nil {
		return err
	}
	if objects.StatefulSet != nil {
		return ensureAppObject(client.AppsV1().StatefulSets(b.Settings.Namespace), "StatefulSet", h.Name(), objects.StatefulSet)
	}
	return ensureAppObject(client.AppsV1().Deployments(b.Settings.Namespace), "Deployment", h.Name(), objects.Deployment)
}

// UnprovisionApp deletes the app's workload and Service, waits until the workload is gone, then
// deletes the app's PVCs, its data with them, as OpenSVC purges the app's volumes. The ConfigMap
// and the Secret stay, as the app's cfg and sec objects do, and the Ingress, as the app's routes on
// the gateway do. What is not there, or not the app's, is left alone. When the end of the workload is
// not confirmed, the PVCs stay.
func (b *Backend) UnprovisionApp(client kclient.Interface, h AppHandle) (err error) {
	defer func() { err = b.appActionError("unprovision", h, err) }()
	if err := h.RefuseMonitorOnly(); err != nil {
		return err
	}
	ns, workload := b.Settings.Namespace, AppWorkloadName(h.Name())
	workloadErr := errors.Join(
		deleteAppObject(client.AppsV1().Deployments(ns), "Deployment", h.Name(), workload),
		deleteAppObject(client.AppsV1().StatefulSets(ns), "StatefulSet", h.Name(), workload),
	)
	err = deleteAppObject(client.CoreV1().Services(ns), "Service", h.Name(), AppServiceName(h.Name()))
	if workloadErr == nil {
		workloadErr = b.waitAppWorkloadGone(client, h.Name(), LifecycleWaitTimeout, RolloutPollInterval)
	}
	if workloadErr == nil {
		workloadErr = b.WaitPVCConsumersGone(client, appClaims(h), LifecycleWaitTimeout, RolloutPollInterval)
	}
	if workloadErr != nil {
		return errors.Join(err, fmt.Errorf("its volumes are kept: %w", workloadErr))
	}
	for _, claim := range appClaims(h) {
		err = errors.Join(err, deleteAppObject(client.CoreV1().PersistentVolumeClaims(ns), "PVC", h.Name(), claim))
	}
	return err
}

// StartApp scales the app's workload to its one pod.
func (b *Backend) StartApp(client kclient.Interface, h AppHandle) (err error) {
	defer func() { err = b.appActionError("start", h, err) }()
	w, err := b.liveAppWorkload(client, h)
	if err != nil {
		return err
	}
	if w.kind == "Deployment" {
		// a Deployment does not wait for the pod of a stop still running: a database's start does
		return b.StartDatabase(client, w.object.GetName())
	}
	return b.patchAppWorkload(client, w, ktypes.MergePatchType, appReplicasPatch(1))
}

// StartEngineApp starts the app of a database server under the limits the server has now: a start
// caps the server again on OpenSVC too (ArmResourceCap). Without it a restart, which renders no
// definition, would come back under the former limits and end the request for it. The image and the
// rest of the definition stay.
func (b *Backend) StartEngineApp(client kclient.Interface, h AppHandle, limits orchestrators.Resources) error {
	w, err := b.liveAppWorkload(client, h)
	if err == nil && w.replicas != nil && *w.replicas == 0 { // one that runs would replace its pod
		err = b.patchAppWorkload(client, w, ktypes.JSONPatchType, []map[string]any{
			{"op": "test", "path": "/spec/template/spec/containers/0/name", "value": appContainerName},
			{"op": "add", "path": "/spec/template/spec/containers/0/resources", "value": DatabaseContainerResources(limits)},
		})
	}
	if err != nil {
		return b.appActionError("start", h, err)
	}
	return b.StartApp(client, h)
}

// StopApp scales the app's workload to zero; its volumes stay.
func (b *Backend) StopApp(client kclient.Interface, h AppHandle) (err error) {
	defer func() { err = b.appActionError("stop", h, err) }()
	w, err := b.liveAppWorkload(client, h)
	if err != nil {
		return err
	}
	return b.patchAppWorkload(client, w, ktypes.MergePatchType, appReplicasPatch(0))
}

// RestartApp replaces the app's pod, on the definition its configuration gives now; on its current
// one, with a warning, when that fails. A stopped app stays stopped, as on OpenSVC.
func (b *Backend) RestartApp(client kclient.Interface, h AppHandle) (err error) {
	defer func() { err = b.appActionError("restart", h, err) }()
	w, err := b.liveAppWorkload(client, h)
	if err != nil {
		return err
	}
	restarted := map[string]string{"kubectl.kubernetes.io/restartedAt": time.Now().Format(time.RFC3339)}
	pod, err := b.appDefinition(client, h)
	if err != nil {
		b.Log(config.LvlWarn, "App %s restarts on its current definition, the refresh failed: %s", h.Name(), err)
		return b.patchAppWorkload(client, w, ktypes.MergePatchType, map[string]any{"spec": map[string]any{"template": map[string]any{
			"metadata": map[string]any{"annotations": restarted}}}})
	}
	pod.Annotations = restarted
	return b.patchAppWorkload(client, w, ktypes.JSONPatchType, appDefinitionPatch(pod))
}

// RefreshAppDefinition gives the app's workload the definition its configuration gives now; the
// replicas stay. Only on a stopped app: OpenSVC keeps the definition for the next start, a workload
// that runs would replace its pod at once (UpdateDatabaseImage has the same rule). The restart of
// an app stops it first.
func (b *Backend) RefreshAppDefinition(client kclient.Interface, h AppHandle) (err error) {
	defer func() { err = b.appActionError("refresh the definition of", h, err) }()
	w, err := b.stoppedAppWorkload(client, h)
	if err != nil {
		return err
	}
	pod, err := b.appDefinition(client, h)
	if err != nil {
		return err
	}
	return b.patchAppWorkload(client, w, ktypes.JSONPatchType, appDefinitionPatch(pod))
}

// RefreshEngineApp refreshes the definition of a database server's app and, before it, the scripts
// its containers run, as OpenSVC does (UpdateDatabaseTemplate). The jobs script is one of them: its
// own upgrade there restarts one container, which a pod cannot.
func (b *Backend) RefreshEngineApp(client kclient.Interface, h AppHandle) error {
	_, err := b.stoppedAppWorkload(client, h)
	if err == nil {
		var scripts map[string]string
		if scripts, err = h.EngineScripts(); err == nil {
			err = b.SetAppConfigKeys(client, h.Name(), scripts)
		}
	}
	if err != nil {
		return b.appActionError("refresh the scripts of", h, err)
	}
	return b.RefreshAppDefinition(client, h)
}

// SetAppConfigKeys writes variables of the app in its ConfigMap; any other key stays.
func (b *Backend) SetAppConfigKeys(client kclient.Interface, appName string, keys map[string]string) error {
	configMap, _ := appMaps(appName, AppValues{Config: keys})
	return writeAppMap(client.CoreV1().ConfigMaps(b.Settings.Namespace), configMap, "data", keys)
}

// RefreshAppConfig writes the app's ConfigMap and Secret, then the marker of what they hold. Nothing
// restarts: the pod reads them when it starts.
func (b *Backend) RefreshAppConfig(client kclient.Interface, h AppHandle) (err error) {
	defer func() { err = b.appActionError("refresh the configuration of", h, err) }()
	if err := h.RefuseMonitorOnly(); err != nil {
		return err
	}
	values, err := h.Values()
	if err != nil {
		return err
	}
	if err := b.pushAppMaps(client, h, values); err != nil {
		return err
	}
	return b.markAppMaps(client, h)
}

// AppMapsAnnotation on an app's ConfigMap is the digest of the rendering its ConfigMap and its Secret
// were last refreshed from, as the marker key of the app's config object on OpenSVC: a change made
// while replication-manager was down is still seen.
const AppMapsAnnotation = "replication-manager.signal18.io/maps"

// markAppMaps records the rendering the maps were just pushed from. The digest is taken now: the push
// itself can change what the app is rendered from (the sizing an engine app brings its cluster).
func (b *Backend) markAppMaps(client kclient.Interface, h AppHandle) error {
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{"annotations": map[string]string{AppMapsAnnotation: h.MapsDigest()}}})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), APICallTimeout)
	defer cancel()
	if _, err := client.CoreV1().ConfigMaps(b.Settings.Namespace).Patch(ctx, AppWorkloadName(h.Name()), ktypes.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
		return fmt.Errorf("maps pushed, their marker not written: %w", err)
	}
	return nil
}

// AppMapsCurrent: the app's ConfigMap has the marker of the rendering digest. It is read by its name
// alone, as it is written: one that was there before the app has no owner label.
func (b *Backend) AppMapsCurrent(client kclient.Interface, appName, digest string) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), APICallTimeout)
	defer cancel()
	configMap, err := client.CoreV1().ConfigMaps(b.Settings.Namespace).Get(ctx, AppWorkloadName(appName), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return configMap.Annotations[AppMapsAnnotation] == digest, nil
}

// AppInstances are the app's pods as instances (orchestrators.InstancesStopped judges them). A pod
// that ended for good (evicted) runs nothing and stays listed: it is no instance.
func (b *Backend) AppInstances(client kclient.Interface, appName string) ([]orchestrators.ServiceInstance, error) {
	ctx, cancel := context.WithTimeout(context.Background(), APICallTimeout)
	defer cancel()
	pods, err := client.CoreV1().Pods(b.Settings.Namespace).List(ctx, metav1.ListOptions{LabelSelector: labels.Set(appLabels(appName)).String()})
	if err != nil {
		return nil, err
	}
	instances := []orchestrators.ServiceInstance{}
	for _, pod := range pods.Items {
		if pod.Status.Phase == apiv1.PodSucceeded || pod.Status.Phase == apiv1.PodFailed {
			continue
		}
		instance := orchestrators.ServiceInstance{Node: pod.Spec.NodeName, Avail: "down", MonitorState: "starting", Provisioned: "true"}
		for _, condition := range pod.Status.Conditions {
			if condition.Type == apiv1.PodReady && condition.Status == apiv1.ConditionTrue {
				instance.Avail, instance.MonitorState = "up", "idle"
			}
		}
		if pod.DeletionTimestamp != nil {
			instance.MonitorState = "stopping"
		}
		instances = append(instances, instance)
	}
	return instances, nil
}

func (b *Backend) appActionError(action string, h AppHandle, err error) error {
	if err == nil {
		return nil
	}
	err = fmt.Errorf("cannot %s app %s: %w", action, h.Name(), err)
	b.Log(config.LvlErr, "%s", err)
	return err
}

// appClaims are the names of the app's PVCs.
func appClaims(h AppHandle) []string {
	var claims []string
	for _, volume := range h.Volumes() {
		claims = append(claims, AppPVCName(h.Name(), volume))
	}
	return claims
}

// pushAppMaps creates the app's ConfigMap and Secret, or writes its keys in the ones that exist: any
// other key stays, as in the app's cfg and sec objects.
func (b *Backend) pushAppMaps(client kclient.Interface, h AppHandle, values AppValues) error {
	ns := b.Settings.Namespace
	configMap, secret := appMaps(h.Name(), values)
	if err := writeAppMap(client.CoreV1().ConfigMaps(ns), configMap, "data", values.Config); err != nil {
		return fmt.Errorf("ConfigMap %s: %w", configMap.Name, err)
	}
	if err := writeAppMap(client.CoreV1().Secrets(ns), secret, "stringData", values.Secret); err != nil {
		return fmt.Errorf("Secret %s: %w", secret.Name, err)
	}
	for key, value := range values.Secret {
		h.ReportSecret(key, value)
	}
	return nil
}

// ensureAppPVCs creates the PVCs of the app that do not exist yet.
func (b *Backend) ensureAppPVCs(client kclient.Interface, appName string, pvcs []*apiv1.PersistentVolumeClaim) error {
	for _, pvc := range pvcs {
		if err := ensureAppObject(client.CoreV1().PersistentVolumeClaims(b.Settings.Namespace), "PVC", appName, pvc); err != nil {
			return err
		}
	}
	return nil
}

// appObjectsNow builds the app's objects from its configuration as it is now.
func (b *Backend) appObjectsNow(h AppHandle, values AppValues) (objects *AppObjects, err error) {
	defer func() { h.DefinitionResult(err) }()
	d, err := h.Describe()
	if err != nil {
		return nil, err
	}
	return b.AppObjects(d, values)
}

// appDefinition is the app's pod as its configuration gives it now. A volume it gained gets its PVC
// first, as OpenSVC makes the volume object of a definition it pushes.
func (b *Backend) appDefinition(client kclient.Interface, h AppHandle) (apiv1.PodTemplateSpec, error) {
	objects, err := b.appObjectsNow(h, AppValues{}) // the pod names the ConfigMap and the Secret, not their values
	if err != nil {
		return apiv1.PodTemplateSpec{}, err
	}
	if err := b.ensureAppPVCs(client, h.Name(), objects.PVCs); err != nil {
		return apiv1.PodTemplateSpec{}, err
	}
	if objects.StatefulSet != nil {
		return objects.StatefulSet.Spec.Template, nil
	}
	return objects.Deployment.Spec.Template, nil
}

func appReplicasPatch(replicas int) map[string]any {
	return map[string]any{"spec": map[string]any{"replicas": replicas}}
}

// appDefinitionPatch replaces the whole pod template: a merge would keep what the app lost.
func appDefinitionPatch(pod apiv1.PodTemplateSpec) []map[string]any {
	return []map[string]any{{"op": "replace", "path": "/spec/template", "value": pod}}
}

// appWorkload is the app's workload as it stands, its Deployment or its StatefulSet: app-stateful
// may have changed since the provision.
type appWorkload struct {
	kind     string
	object   metav1.Object
	replicas *int32
}

// appWorkload reads the app's workload, nil when it has none.
func (b *Backend) appWorkload(client kclient.Interface, appName string) (*appWorkload, error) {
	name := AppWorkloadName(appName)
	deployment, found, err := readAppObject(client.AppsV1().Deployments(b.Settings.Namespace), appName, name)
	if err != nil {
		return nil, fmt.Errorf("cannot read Deployment %s: %w", name, err)
	}
	if found {
		return &appWorkload{kind: "Deployment", object: deployment, replicas: deployment.Spec.Replicas}, nil
	}
	statefulSet, found, err := readAppObject(client.AppsV1().StatefulSets(b.Settings.Namespace), appName, name)
	if err != nil {
		return nil, fmt.Errorf("cannot read StatefulSet %s: %w", name, err)
	}
	if found {
		return &appWorkload{kind: "StatefulSet", object: statefulSet, replicas: statefulSet.Spec.Replicas}, nil
	}
	return nil, nil
}

// liveAppWorkload is the workload of an app an action needs provisioned.
func (b *Backend) liveAppWorkload(client kclient.Interface, h AppHandle) (*appWorkload, error) {
	if err := h.RefuseMonitorOnly(); err != nil {
		return nil, err
	}
	w, err := b.appWorkload(client, h.Name())
	if err == nil && w == nil {
		err = fmt.Errorf("it has no Deployment nor StatefulSet %s: it is not provisioned", AppWorkloadName(h.Name()))
	}
	return w, err
}

// stoppedAppWorkload is liveAppWorkload for an action a workload that runs refuses.
func (b *Backend) stoppedAppWorkload(client kclient.Interface, h AppHandle) (*appWorkload, error) {
	w, err := b.liveAppWorkload(client, h)
	if err == nil && (w.replicas == nil || *w.replicas != 0) {
		err = fmt.Errorf("%s %s is not scaled to 0 replicas: its pod would be replaced at once", w.kind, w.object.GetName())
	}
	return w, err
}

func (b *Backend) patchAppWorkload(client kclient.Interface, w *appWorkload, patchType ktypes.PatchType, patch any) error {
	body, err := json.Marshal(patch)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), APICallTimeout)
	defer cancel()
	if w.kind == "Deployment" {
		_, err = client.AppsV1().Deployments(b.Settings.Namespace).Patch(ctx, w.object.GetName(), patchType, body, metav1.PatchOptions{})
	} else {
		_, err = client.AppsV1().StatefulSets(b.Settings.Namespace).Patch(ctx, w.object.GetName(), patchType, body, metav1.PatchOptions{})
	}
	return err
}

// waitAppWorkloadGone is WaitDeploymentGone for either kind of workload, and for the app's own one
// only: a database server's Deployment may have the same name.
func (b *Backend) waitAppWorkloadGone(client kclient.Interface, appName string, timeout, poll time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		w, err := b.appWorkload(client, appName)
		if err == nil && w == nil {
			return nil
		}
		if time.Now().After(deadline) {
			if err != nil {
				return err
			}
			return fmt.Errorf("%s %s still exists %s after its deletion was requested, retry once it is gone", w.kind, w.object.GetName(), timeout)
		}
		time.Sleep(poll)
	}
}

// appObjectClient is the client of one kind of object, as the functions below use it.
type appObjectClient[T metav1.Object] interface {
	Create(ctx context.Context, object T, opts metav1.CreateOptions) (T, error)
	Get(ctx context.Context, name string, opts metav1.GetOptions) (T, error)
	Patch(ctx context.Context, name string, patchType ktypes.PatchType, data []byte, opts metav1.PatchOptions, subresources ...string) (T, error)
	Delete(ctx context.Context, name string, opts metav1.DeleteOptions) error
}

// readAppObject reads an object by its name; found: it exists and carries the app's label.
func readAppObject[T metav1.Object](api appObjectClient[T], appName, name string) (object T, found bool, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), APICallTimeout)
	defer cancel()
	object, err = api.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return object, false, nil
	}
	if err != nil {
		return object, false, err
	}
	return object, object.GetLabels()[AppLabel] == appName, nil
}

// ensureAppObject creates an object of the app, or reuses the one that exists.
func ensureAppObject[T metav1.Object](api appObjectClient[T], kind, appName string, object T) error {
	ctx, cancel := context.WithTimeout(context.Background(), APICallTimeout)
	defer cancel()
	_, err := api.Create(ctx, object, metav1.CreateOptions{})
	if !apierrors.IsAlreadyExists(err) {
		if err != nil {
			return fmt.Errorf("cannot create %s %s: %w", kind, object.GetName(), err)
		}
		return nil
	}
	existing, err := api.Get(ctx, object.GetName(), metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("%s %s already exists but cannot be read: %w", kind, object.GetName(), err)
	}
	return reusableAppObject(kind, appName, existing)
}

// reusableAppObject refuses an existing object that is another service's, or that is being deleted
// (it would disappear under the app).
func reusableAppObject(kind, appName string, existing metav1.Object) error {
	if existing.GetLabels()[AppLabel] != appName {
		return fmt.Errorf("%s %s already exists and is not the one of this app", kind, existing.GetName())
	}
	if existing.GetDeletionTimestamp() != nil {
		return fmt.Errorf("%s %s is still being deleted: wait for its unprovision to complete, then provision again", kind, existing.GetName())
	}
	return nil
}

// writeAppMap creates the app's ConfigMap or Secret, or merges its keys into the one that exists (as
// PatchNamedSecret, which has no owner label to give).
func writeAppMap[T metav1.Object](api appObjectClient[T], object T, field string, keys map[string]string) error {
	ctx, cancel := context.WithTimeout(context.Background(), APICallTimeout)
	defer cancel()
	_, err := api.Create(ctx, object, metav1.CreateOptions{})
	if !apierrors.IsAlreadyExists(err) {
		return err
	}
	patch, err := json.Marshal(map[string]any{field: keys})
	if err != nil {
		return err
	}
	_, err = api.Patch(ctx, object.GetName(), ktypes.MergePatchType, patch, metav1.PatchOptions{})
	return err
}

// deleteAppObject deletes an object of the app; none, or another service's, is left alone.
func deleteAppObject[T metav1.Object](api appObjectClient[T], kind, appName, name string) error {
	_, found, err := readAppObject(api, appName, name)
	if err != nil {
		return fmt.Errorf("cannot read %s %s: %w", kind, name, err)
	}
	if !found {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), APICallTimeout)
	defer cancel()
	foreground := metav1.DeletePropagationForeground // a workload stays until its pods are gone
	if err := api.Delete(ctx, name, metav1.DeleteOptions{PropagationPolicy: &foreground}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("cannot delete %s %s: %w", kind, name, err)
	}
	return nil
}
