// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

// The lifecycle of an app on Kubernetes (#2639), called on the backend itself, then through the common
// code (k8sAppCase.connected). The fake clientset proves what replication-manager reads, writes and refuses, not what an
// API server, a controller or a kubelet does with it.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/orchestrators"
	k8sbackend "github.com/signal18/replication-manager/plugins/orchestrators/kubernetes"
	"github.com/signal18/replication-manager/utils/state"
	appsv1 "k8s.io/api/apps/v1"
	apiv1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ktypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

const k8sAppNS = "c1"

// k8sAppCase is the app shop, with one volume and two variables, on an empty cluster.
type k8sAppCase struct {
	k8sAppHandle
	t      *testing.T
	client *fake.Clientset
	b      *k8sbackend.Backend

	steps              *[]string // the steps of the common code, when recorded
	databaseErr, token error
}

func newK8sAppCase(t *testing.T, name string, stateful bool, objects ...runtime.Object) k8sAppCase {
	t.Helper()
	dep := config.NewDeploymentConfig()
	dep.Storages.Volumes = config.Volumes{{Name: "data", PoolName: "default", VolumeDir: "data"}}
	dep.Paths = config.PathMaps{{SourceType: config.SourceVolume, SourceName: "data", VolumeName: "data", SourcePath: "data/", DockerPath: "/data"}}
	dep.Variables = config.VariableMaps{{Name: "MODE", Value: "live", Type: "env"}, {Name: "KEY", Value: "fixture-key", Type: "secret"}}
	fx := newK8sAppFixture(name, "80", &config.AppConfig{ProvAppDockerImg: "shop:1", AppStateful: stateful, Deployment: dep}, k8sbackend.AppValues{})
	return k8sAppCase{k8sAppHandle: k8sAppHandle{fx.cluster, fx.app}, t: t, client: fake.NewSimpleClientset(objects...), b: fx.cluster.k8sBackend()}
}

func (c k8sAppCase) step(name string) {
	if c.steps != nil {
		*c.steps = append(*c.steps, name)
	}
}
func (c k8sAppCase) ProvisionDatabase() error { c.step("database"); return c.databaseErr }
func (c k8sAppCase) RenewToken() error        { c.step("token"); return c.token }
func (c k8sAppCase) ValidateVolumeSizes() error {
	c.step("sizes")
	return c.k8sAppHandle.ValidateVolumeSizes()
}
func (c k8sAppCase) AdoptEngineCredential()     { c.step("credential") }
func (c k8sAppCase) ReportSecret(key, _ string) { c.step("report " + key) }
func (c k8sAppCase) Values() (k8sbackend.AppValues, error) {
	c.step("values")
	return c.k8sAppHandle.Values()
}

func (c k8sAppCase) must(err error) {
	c.t.Helper()
	if err != nil {
		c.t.Fatal(err)
	}
}

// refused checks an action's error, and that it changed nothing.
func (c k8sAppCase) refused(action string, err error, want string) {
	c.t.Helper()
	if err == nil || !strings.Contains(err.Error(), want) {
		c.t.Errorf("%s: %v, want an error with %q", action, err, want)
	}
	for _, a := range c.client.Actions() {
		if a.GetVerb() == "patch" || a.GetVerb() == "delete" {
			c.t.Errorf("%s: %s %s", action, a.GetVerb(), a.GetResource().Resource)
		}
	}
}

// workload is the replicas and the pod template of the app's workload.
func (c k8sAppCase) workload() (int32, apiv1.PodTemplateSpec) {
	c.t.Helper()
	name := k8sbackend.AppWorkloadName(c.Name())
	if c.app.AppConfig.AppStateful {
		s, err := c.client.AppsV1().StatefulSets(k8sAppNS).Get(context.TODO(), name, metav1.GetOptions{})
		c.must(err)
		return *s.Spec.Replicas, s.Spec.Template
	}
	d, err := c.client.AppsV1().Deployments(k8sAppNS).Get(context.TODO(), name, metav1.GetOptions{})
	c.must(err)
	return *d.Spec.Replicas, d.Spec.Template
}

// objects are the names of what the namespace holds, by kind.
func (c k8sAppCase) objects() map[string][]string {
	c.t.Helper()
	found := map[string][]string{}
	add := func(kind string, names []string) {
		if len(names) > 0 {
			slices.Sort(names)
			found[kind] = names
		}
	}
	ctx, all := context.TODO(), metav1.ListOptions{}
	deployments, _ := c.client.AppsV1().Deployments(k8sAppNS).List(ctx, all)
	statefulSets, _ := c.client.AppsV1().StatefulSets(k8sAppNS).List(ctx, all)
	services, _ := c.client.CoreV1().Services(k8sAppNS).List(ctx, all)
	pvcs, _ := c.client.CoreV1().PersistentVolumeClaims(k8sAppNS).List(ctx, all)
	configMaps, _ := c.client.CoreV1().ConfigMaps(k8sAppNS).List(ctx, all)
	secrets, _ := c.client.CoreV1().Secrets(k8sAppNS).List(ctx, all)
	ingresses, _ := c.client.NetworkingV1().Ingresses(k8sAppNS).List(ctx, all)
	add("Deployment", k8sNames(deployments.Items))
	add("StatefulSet", k8sNames(statefulSets.Items))
	add("Service", k8sNames(services.Items))
	add("PVC", k8sNames(pvcs.Items))
	add("ConfigMap", k8sNames(configMaps.Items))
	add("Secret", k8sNames(secrets.Items))
	add("Ingress", k8sNames(ingresses.Items))
	return found
}

func k8sNames[T any, P interface {
	*T
	metav1.Object
}](items []T) []string {
	var names []string
	for i := range items {
		names = append(names, P(&items[i]).GetName())
	}
	return names
}

func k8sMeta(name, app string) metav1.ObjectMeta {
	meta := metav1.ObjectMeta{Name: name, Namespace: k8sAppNS}
	if app != "" {
		meta.Labels = map[string]string{k8sbackend.AppLabel: app}
	}
	return meta
}

// fail makes a verb on a resource fail as an API server without the permission does.
func (c k8sAppCase) fail(verb, resource string) {
	c.client.PrependReactor(verb, resource, func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: resource}, "", errors.New("fixture"))
	})
}

// A provision takes OpenSVC's steps in their order, creates the app's objects with its label, and
// reuses them the next time, the stopped workload included.
func TestK8SAppProvision(t *testing.T) {
	for _, stateful := range []bool{false, true} {
		c := newK8sAppCase(t, "shop", stateful)
		c.steps, c.token = &[]string{}, errors.New("no token store") // a warning
		c.must(c.b.ProvisionApp(c.client, c))
		if want := []string{"database", "token", "sizes", "credential", "values", "report KEY"}; !reflect.DeepEqual(*c.steps, want) {
			t.Errorf("steps %v, want %v", *c.steps, want)
		}
		kind := map[bool]string{false: "Deployment", true: "StatefulSet"}[stateful]
		created := map[string][]string{kind: {"shop-app"}, "Service": {"shop"}, "PVC": {"shop-data-app"}, "ConfigMap": {"shop-app"}, "Secret": {"shop-app"}}
		if got := c.objects(); !reflect.DeepEqual(got, created) {
			t.Fatalf("created %v, want %v", got, created)
		}
		for _, a := range c.client.Actions() {
			if create, ok := a.(k8stesting.CreateAction); ok && a.GetResource().Resource != "namespaces" {
				if labels := create.GetObject().(metav1.Object).GetLabels(); labels[k8sbackend.AppLabel] != "shop" {
					t.Errorf("%s created with the labels %v", a.GetResource().Resource, labels)
				}
			}
		}

		c.must(c.b.StopApp(c.client, c))
		c.app.AppConfig.ProvAppDockerImg = "shop:2"
		c.must(c.b.ProvisionApp(c.client, c))
		if replicas, pod := c.workload(); replicas != 0 || pod.Spec.Containers[0].Image != "shop:1" {
			t.Errorf("a second provision changed the workload: %d replicas, image %s", replicas, pod.Spec.Containers[0].Image)
		}
		if got := c.objects(); !reflect.DeepEqual(got, created) {
			t.Errorf("a second provision left %v, want %v", got, created)
		}
	}

	// the app's database, or a value refused, stops it before anything is written
	c := newK8sAppCase(t, "shop", false)
	c.databaseErr = errors.New("foreign schema")
	c.refused("provision", c.b.ProvisionApp(c.client, c), "foreign schema")
	c.databaseErr, c.app.AppConfig.ProvAppDockerImg = nil, "--privileged"
	c.refused("provision", c.b.ProvisionApp(c.client, c), "prov-app-docker-img")
	if got := c.objects(); len(got) != 0 {
		t.Errorf("a refused provision left %v", got)
	}
	if c.app.getServiceDefinitionError() == "" {
		t.Error("the refused definition is not kept on the app (APPERR012)")
	}
}

// An object with the name of the app's that is another service's is never reused, changed nor
// deleted: a database server shop-app, the databases' shared Service db, the volume of another app.
func TestK8SAppForeignObjects(t *testing.T) {
	one := int32(1)
	for name, tc := range map[string]struct {
		app, refusal string
		foreign      runtime.Object
	}{
		"database server": {"shop", "Deployment shop-app already exists", &appsv1.Deployment{ObjectMeta: k8sMeta("shop-app", ""), Spec: appsv1.DeploymentSpec{Replicas: &one}}},
		"shared Service":  {"db", "Service db already exists", &apiv1.Service{ObjectMeta: k8sMeta("db", "")}},
		"other app":       {"shop", "PVC shop-data-app already exists", &apiv1.PersistentVolumeClaim{ObjectMeta: k8sMeta("shop-data-app", "shop-data")}},
	} {
		t.Run(name, func(t *testing.T) {
			c := newK8sAppCase(t, tc.app, false, tc.foreign)
			before := c.objects()
			c.refused("provision", c.b.ProvisionApp(c.client, c), tc.refusal)
			c.refused("start", c.b.StartApp(c.client, c), "not provisioned")
			c.refused("stop", c.b.StopApp(c.client, c), "not provisioned")
			c.refused("restart", c.b.RestartApp(c.client, c), "not provisioned")
			c.refused("refresh", c.b.RefreshAppDefinition(c.client, c), "not provisioned")
			c.must(c.b.UnprovisionApp(c.client, c))
			after := c.objects()
			for kind, names := range before {
				if !slices.Contains(after[kind], names[0]) {
					t.Errorf("the unprovision deleted %s %s", kind, names[0])
				}
			}
		})
	}

	// a volume the definition gained, whose name gives the one of another app
	c := newK8sAppCase(t, "shop", false, &apiv1.PersistentVolumeClaim{ObjectMeta: k8sMeta("shop-more-data-app", "shop-more")})
	c.must(c.b.ProvisionApp(c.client, c))
	c.must(c.b.StopApp(c.client, c))
	_, before := c.workload()
	c.app.AppConfig.Deployment.Storages.Volumes = append(c.app.AppConfig.Deployment.Storages.Volumes, &config.Volume{Name: "more-data", PoolName: "default"})
	if err := c.b.RefreshAppDefinition(c.client, c); err == nil || !strings.Contains(err.Error(), "PVC shop-more-data-app already exists") {
		t.Errorf("refresh with the volume of another app: %v", err)
	}
	if _, after := c.workload(); !reflect.DeepEqual(before, after) {
		t.Error("the refused refresh changed the workload")
	}
}

// An object that cannot be read is never changed.
func TestK8SAppUnreadableObjects(t *testing.T) {
	for _, resource := range []string{"deployments", "services", "persistentvolumeclaims"} {
		c := newK8sAppCase(t, "shop", false)
		c.must(c.b.ProvisionApp(c.client, c))
		before := c.objects()
		c.fail("get", resource)
		if err := c.b.ProvisionApp(c.client, c); err == nil || !strings.Contains(err.Error(), "read") {
			t.Errorf("%s: provision: %v", resource, err)
		}
		if err := c.b.UnprovisionApp(c.client, c); err == nil || !strings.Contains(err.Error(), "cannot read") {
			t.Errorf("%s: unprovision: %v", resource, err)
		}
		kind := map[string]string{"deployments": "Deployment", "services": "Service", "persistentvolumeclaims": "PVC"}[resource]
		if got := c.objects()[kind]; !reflect.DeepEqual(got, before[kind]) {
			t.Errorf("%s: the unprovision left %v of %v", resource, got, before[kind])
		}
		if resource == "deployments" {
			c.client.ClearActions()
			c.refused("start", c.b.StartApp(c.client, c), "cannot read")
			c.refused("stop", c.b.StopApp(c.client, c), "cannot read")
		}
	}
}

// Start, stop and restart act on the workload alone; a restart runs the present definition, or the
// current one when it is refused, and leaves a stopped app stopped.
func TestK8SAppStartStopRestart(t *testing.T) {
	const restartedAt = "kubectl.kubernetes.io/restartedAt"
	for _, stateful := range []bool{false, true} {
		c := newK8sAppCase(t, "shop", stateful)
		c.must(c.b.ProvisionApp(c.client, c))
		objects := c.objects()

		c.app.AppConfig.ProvAppDockerImg = "shop:2"
		c.must(c.b.RestartApp(c.client, c))
		replicas, pod := c.workload()
		if replicas != 1 || pod.Spec.Containers[0].Image != "shop:2" || pod.Annotations[restartedAt] == "" {
			t.Errorf("restart: %d replicas, image %s, annotations %v", replicas, pod.Spec.Containers[0].Image, pod.Annotations)
		}

		c.must(c.b.StopApp(c.client, c))
		c.must(c.b.RestartApp(c.client, c))
		if replicas, _ := c.workload(); replicas != 0 {
			t.Errorf("stopped, then restarted: %d replicas", replicas)
		}
		c.app.AppConfig.AppStateful = !stateful // the workload is the one that was provisioned
		c.must(c.b.StartApp(c.client, c))
		c.app.AppConfig.AppStateful = stateful
		if replicas, _ := c.workload(); replicas != 1 {
			t.Errorf("start: %d replicas", replicas)
		}

		c.app.AppConfig.ProvAppDockerImg = "--privileged"
		_, before := c.workload()
		before.Annotations = nil
		c.must(c.b.RestartApp(c.client, c))
		_, after := c.workload()
		if after.Annotations[restartedAt] == "" {
			t.Error("a restart on the current definition does not replace the pod")
		}
		if after.Annotations = nil; !reflect.DeepEqual(before, after) {
			t.Error("a refused definition changed the workload")
		}
		if got := c.objects(); !reflect.DeepEqual(got, objects) {
			t.Errorf("left %v, want %v", got, objects)
		}
	}
}

// The definition of a running app is refused, the one of a stopped app replaced: what it lost goes,
// a volume it gained gets its claim, the replicas stay.
func TestK8SAppRefreshDefinition(t *testing.T) {
	for _, stateful := range []bool{false, true} {
		c := newK8sAppCase(t, "shop", stateful)
		c.must(c.b.ProvisionApp(c.client, c))
		c.client.ClearActions()
		c.refused("refresh of a running app", c.b.RefreshAppDefinition(c.client, c), "not scaled to 0")

		c.must(c.b.StopApp(c.client, c))
		dep := c.app.AppConfig.Deployment
		dep.Paths = nil
		dep.Storages.Volumes = append(dep.Storages.Volumes, &config.Volume{Name: "more", PoolName: "default"})
		c.must(c.b.RefreshAppDefinition(c.client, c))
		replicas, pod := c.workload()
		if replicas != 0 || len(pod.Spec.Volumes) != 2 || len(pod.Spec.Containers[0].VolumeMounts) != 0 {
			t.Errorf("%d replicas, volumes %v, mounts %v", replicas, pod.Spec.Volumes, pod.Spec.Containers[0].VolumeMounts)
		}
		if got := c.objects()["PVC"]; !reflect.DeepEqual(got, []string{"shop-data-app", "shop-more-app"}) {
			t.Errorf("PVCs %v", got)
		}
	}
}

// The variables are written key by key, as in the cfg and sec objects of OpenSVC: a key that was
// removed from the app, that changed between the two or that somebody added stays where it is. The
// workload is not touched.
func TestK8SAppRefreshConfig(t *testing.T) {
	c := newK8sAppCase(t, "shop", false)
	variables := &c.app.AppConfig.Deployment.Variables
	*variables = append(*variables, config.VariableMapping{Name: "LEVEL", Value: "1", Type: "env"}, config.VariableMapping{Name: "OLD", Value: "x", Type: "env"})
	c.must(c.b.ProvisionApp(c.client, c))
	ctx, configMaps, secrets := context.TODO(), c.client.CoreV1().ConfigMaps(k8sAppNS), c.client.CoreV1().Secrets(k8sAppNS)
	configMap, err := configMaps.Get(ctx, "shop-app", metav1.GetOptions{})
	c.must(err)
	configMap.Data["ADDED"] = "by hand"
	_, err = configMaps.Update(ctx, configMap, metav1.UpdateOptions{})
	c.must(err)
	c.client.ClearActions()

	*variables = config.VariableMaps{{Name: "MODE", Value: "fixture-mode", Type: "secret"}, {Name: "KEY", Value: "plain", Type: "env"}, {Name: "LEVEL", Value: "2", Type: "env"}}
	for range 2 { // the second time without any variable: nothing is written, and nothing goes
		c.must(c.b.RefreshAppConfig(c.client, c))
		*variables = nil
		configMap, err = configMaps.Get(ctx, "shop-app", metav1.GetOptions{})
		c.must(err)
		secret, err := secrets.Get(ctx, "shop-app", metav1.GetOptions{})
		c.must(err)
		if want := map[string]string{"MODE": "live", "KEY": "plain", "LEVEL": "2", "OLD": "x", "ADDED": "by hand"}; !reflect.DeepEqual(configMap.Data, want) {
			t.Errorf("ConfigMap %v, want %v", configMap.Data, want)
		}
		// StringData: the clientset has no API server to store it as Data
		if want := map[string]string{"KEY": "fixture-key", "MODE": "fixture-mode"}; !reflect.DeepEqual(secret.StringData, want) || secret.Data != nil {
			t.Errorf("Secret %v and %d stored keys, want %v", secret.StringData, len(secret.Data), want)
		}
	}
	for _, a := range c.client.Actions() {
		if r := a.GetResource().Resource; r != "configmaps" && r != "secrets" {
			t.Errorf("%s %s", a.GetVerb(), r)
		}
	}
}

// An unprovision deletes the app's workload, Service and volumes, in this order and the volumes only
// once the workload and its pods are gone; the ConfigMap, the Secret and what is not the app's stay.
func TestK8SAppUnprovision(t *testing.T) {
	neighbours := []runtime.Object{
		&appsv1.Deployment{ObjectMeta: k8sMeta("db1", "")}, &apiv1.Service{ObjectMeta: k8sMeta("db1", "")},
		&apiv1.PersistentVolumeClaim{ObjectMeta: k8sMeta("c1-db1-claim", "")}, &apiv1.PersistentVolumeClaim{ObjectMeta: k8sMeta("blog-data-app", "blog")},
	}
	left := map[string][]string{"Deployment": {"db1"}, "Service": {"db1"}, "PVC": {"blog-data-app", "c1-db1-claim"}, "ConfigMap": {"shop-app"}, "Secret": {"shop-app"}}
	for _, stateful := range []bool{false, true} {
		c := newK8sAppCase(t, "shop", stateful, neighbours...)
		c.must(c.b.ProvisionApp(c.client, c))
		c.client.ClearActions()
		c.must(c.b.UnprovisionApp(c.client, c))
		if got := c.objects(); !reflect.DeepEqual(got, left) {
			t.Errorf("left %v, want %v", got, left)
		}
		var deleted []string
		for _, a := range c.client.Actions() {
			if a.GetVerb() == "delete" {
				deleted = append(deleted, a.GetResource().Resource)
			}
		}
		workload := map[bool]string{false: "deployments", true: "statefulsets"}[stateful]
		if want := []string{workload, "services", "persistentvolumeclaims"}; !reflect.DeepEqual(deleted, want) {
			t.Errorf("deleted %v, want %v", deleted, want)
		}
		c.must(c.b.UnprovisionApp(c.client, c)) // nothing left: done
		c.must(c.b.ProvisionApp(c.client, c))   // and new volumes
		if got := c.objects()["PVC"]; !slices.Contains(got, "shop-data-app") {
			t.Errorf("after a new provision: PVCs %v", got)
		}
	}

	// the end of the pods is not known: the volumes stay
	c := newK8sAppCase(t, "shop", false)
	c.must(c.b.ProvisionApp(c.client, c))
	c.fail("list", "pods")
	if err := c.b.UnprovisionApp(c.client, c); err == nil || !strings.Contains(err.Error(), "its volumes are kept") {
		t.Errorf("unprovision without the list of the pods: %v", err)
	}
	if got := c.objects()["PVC"]; !reflect.DeepEqual(got, []string{"shop-data-app"}) {
		t.Errorf("PVCs %v", got)
	}

	// a workload still being deleted: the volumes wait for its end, a provision is refused
	c = newK8sAppCase(t, "shop", false)
	c.must(c.b.ProvisionApp(c.client, c))
	leaving, err := c.client.AppsV1().Deployments(k8sAppNS).Get(context.TODO(), "shop-app", metav1.GetOptions{})
	c.must(err)
	now := metav1.Now()
	leaving.DeletionTimestamp = &now
	c.must(c.client.Tracker().Update(appsv1.SchemeGroupVersion.WithResource("deployments"), leaving, k8sAppNS))
	c.client.ClearActions()
	c.refused("provision during the deletion", c.b.ProvisionApp(c.client, c), "still being deleted")
	// inside a reactor the clientset is locked: its store is read directly
	store, reads := c.client.Tracker(), 0
	c.client.PrependReactor("delete", "deployments", func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, nil })
	c.client.PrependReactor("get", "deployments", func(k8stesting.Action) (bool, runtime.Object, error) {
		if _, err := store.Get(apiv1.SchemeGroupVersion.WithResource("persistentvolumeclaims"), k8sAppNS, "shop-data-app"); err != nil {
			t.Errorf("read %d of the workload: its volume: %v", reads+1, err)
		}
		if reads++; reads == 3 { // read for its label, then once in the wait
			if err := store.Delete(appsv1.SchemeGroupVersion.WithResource("deployments"), k8sAppNS, "shop-app"); err != nil {
				t.Error(err)
			}
		}
		return false, nil, nil
	})
	c.must(c.b.UnprovisionApp(c.client, c))
	if got := c.objects()["PVC"]; reads != 3 || len(got) != 0 {
		t.Errorf("%d reads, PVCs %v", reads, got)
	}
}

// The app's pods as the stop wait and the state of the service read them.
func TestK8SAppInstances(t *testing.T) {
	pod := func(app string, phase apiv1.PodPhase, ready, terminating bool) *apiv1.Pod {
		p := &apiv1.Pod{ObjectMeta: k8sMeta("pod", app), Spec: apiv1.PodSpec{NodeName: "node1"}, Status: apiv1.PodStatus{Phase: phase}}
		if ready {
			p.Status.Conditions = []apiv1.PodCondition{{Type: apiv1.PodReady, Status: apiv1.ConditionTrue}}
		}
		if terminating {
			now := metav1.Now()
			p.DeletionTimestamp = &now
		}
		return p
	}
	for name, tc := range map[string]struct {
		pod     *apiv1.Pod
		want    string
		stopped bool
	}{
		"running":       {pod("shop", apiv1.PodRunning, true, false), "up idle", false},
		"starting":      {pod("shop", apiv1.PodPending, false, false), "down starting", false},
		"stopping":      {pod("shop", apiv1.PodRunning, false, true), "down stopping", false},
		"evicted":       {pod("shop", apiv1.PodFailed, false, false), "", true},
		"other service": {pod("blog", apiv1.PodRunning, true, false), "", true},
	} {
		c := newK8sAppCase(t, "shop", false, tc.pod)
		instances, err := c.b.AppInstances(c.client, "shop")
		c.must(err)
		got := ""
		for _, i := range instances {
			got += i.Avail + " " + i.MonitorState
		}
		if stopped, _, _ := orchestrators.InstancesStopped(instances, ""); got != tc.want || stopped != tc.stopped {
			t.Errorf("%s: %q, stopped %v", name, got, stopped)
		}
	}
	c := newK8sAppCase(t, "shop", false)
	c.fail("list", "pods")
	if _, err := c.b.AppInstances(c.client, "shop"); err == nil {
		t.Error("pods that cannot be listed are no stopped app")
	}
}

// A monitor-only app has no service here.
func TestK8SAppMonitorOnlyRefused(t *testing.T) {
	c := newK8sAppCase(t, "shop", false)
	c.app.AppConfig.AppMonitorOnly = true
	for action, run := range map[string]func() error{
		"start": func() error { return c.b.StartApp(c.client, c) }, "stop": func() error { return c.b.StopApp(c.client, c) },
		"restart": func() error { return c.b.RestartApp(c.client, c) }, "unprovision": func() error { return c.b.UnprovisionApp(c.client, c) },
		"refresh of the definition":    func() error { return c.b.RefreshAppDefinition(c.client, c) },
		"refresh of the configuration": func() error { return c.b.RefreshAppConfig(c.client, c) },
	} {
		c.refused(action, run(), "monitor-only")
	}
	if len(c.client.Actions()) != 0 {
		t.Errorf("the API was called: %v", c.client.Actions())
	}
}

// connected puts the fake clientset behind the cluster's orchestrator: its actions go the way the API
// and the MCP tools take.
func (c k8sAppCase) connected() k8sAppCase {
	cl := c.cluster
	cl.Conf.ProvOrchestrator, cl.Conf.MonitorWaitRetry, cl.Conf.MonitoringTicker = config.ConstOrchestratorKubernetes, 1, 1
	cl.Conf.WorkingDir, c.app.Datadir, c.app.Mutex = c.t.TempDir(), c.t.TempDir(), &sync.Mutex{}
	c.app.AppConfig.AppHost, c.app.AppConfig.AppPort = c.app.Name, c.app.Port
	cl.Conf.Apps = []*config.AppConfig{c.app.AppConfig}
	cl.StateMachine = new(state.StateMachine)
	cl.StateMachine.Init()
	cl.Orchestrators = map[string]Orchestrator{config.ConstOrchestratorKubernetes: newK8sOrchestratorWith(cl, config.ConstOrchestratorKubernetes, c.client)}
	return c
}

// Each action of the common code on an app reaches the backend, and what Kubernetes has not is still
// not supported. A drop withdraws the routes; when it cannot, the app is dropped all the same.
func TestK8SAppActions(t *testing.T) {
	for _, forbidden := range []bool{false, true} {
		c := newK8sAppCase(t, "shop", false).connected()
		cl, orch, d := c.cluster, c.cluster.Orchestrator(), c.cluster.describeAppIdentity(c.app)
		check := func(when string, wantReplicas int32, wantIngress string) {
			t.Helper()
			replicas, _ := c.workload()
			if ingress, _ := c.published(); replicas != wantReplicas || ingress != wantIngress {
				t.Errorf("%s: %d replicas, Ingress %q", when, replicas, ingress)
			}
		}
		// refused without a call to the API: a scope an app has not, the restart of one container
		refused := func(when string) {
			t.Helper()
			calls := len(c.client.Actions())
			for operation, err := range map[string]error{
				"image": orch.Refresh(d, Refresh{Scope: refreshImage, ForcePull: true}), "bootstrap option": orch.Refresh(d, Refresh{Scope: refreshBootstrapOption}),
				"unknown scope": orch.Refresh(d, Refresh{Scope: "other"}),
				"container":     orch.Restart(d, "", "container#01"), "container on a node": orch.Restart(d, "node2", "container#01")} {
				if !errors.Is(err, ErrOrchestratorNotSupported) {
					t.Errorf("%s, %s: %v", when, operation, err)
				}
			}
			if made := c.client.Actions()[calls:]; len(made) != 0 {
				t.Errorf("%s: the API was called: %v", when, made)
			}
		}
		// patched runs an operation that changes the workload
		patched := func(operation string, run func() error) {
			t.Helper()
			calls := len(c.client.Actions())
			c.must(run())
			if !slices.ContainsFunc(c.client.Actions()[calls:], func(a k8stesting.Action) bool { return a.Matches("patch", "deployments") }) {
				t.Errorf("%s: the workload was not patched", operation)
			}
		}
		c.must(cl.InitAppService(c.app))
		check("provision", 1, "")
		if !c.app.HasProvisionCookie() {
			t.Error("no provision cookie")
		}
		c.app.AppConfig.Deployment.Routes = config.Routes{{CName: "shop.example.org", Port: "80"}}
		c.must(cl.ProvisionAppRoutes(c.app))
		const published = "shop.example.org; shop.example.org/>shop:80"
		check("routes", 1, published)
		c.must(cl.RestartAppService(c.app, ""))
		if _, pod := c.workload(); len(pod.Annotations) == 0 {
			t.Error("the restart did not replace the pod")
		}
		patched("restart, a node given", func() error { return orch.Restart(d, "node2", "") })
		refused("running")
		if err := orch.Refresh(d, Refresh{}); err == nil || !strings.Contains(err.Error(), "not scaled to 0") {
			t.Errorf("refresh of the definition of a running app: %v", err)
		}
		c.must(orch.Refresh(d, Refresh{Scope: refreshConfig}))
		current, err := orch.ConfigCurrent(d)
		c.must(err)
		instances, err := orch.Instances(d)
		c.must(err)
		if !current || instances == nil || len(instances) != 0 {
			t.Errorf("current %v, instances %v", current, instances)
		}
		c.must(orch.SetConfigKey(d, "ADDED", "1"))
		c.must(cl.StopAppService(c.app, ""))
		check("stop", 0, published)
		patched("refresh of the definition", func() error { return orch.Refresh(d, Refresh{}) })
		refused("stopped")
		c.must(cl.StartAppService(c.app, ""))
		check("start", 1, published)

		_, nodes := orch.InstanceNodes(d)
		_, databases := orch.Instances(cl.describeServiceIdentity(cl.Servers[0]))
		_, unnamed := orch.Instances(ServiceDescription{ServiceName: "c1/svc/shop"}) // the assistant's diagnosis
		for operation, err := range map[string]error{"reload": orch.Reload(d), "abort": orch.Abort(d), "nodes": nodes, "database": databases, "no kind": unnamed} {
			if !errors.Is(err, ErrOrchestratorNotSupported) {
				t.Errorf("%s: %v", operation, err)
			}
		}

		c.must(cl.UnprovisionAppService(c.app))
		if ingress, _ := c.published(); ingress != published || len(c.objects()["Deployment"]) != 0 {
			t.Errorf("unprovision: Ingress %q, left %v", ingress, c.objects())
		}
		want := ""
		if forbidden {
			c.fail("delete", "ingresses")
			want = published
		}
		c.must(cl.RemoveAppMonitor("shop", "80"))
		if ingress, _ := c.published(); ingress != want || len(cl.Apps) != 0 {
			t.Errorf("dropped, forbidden %v: Ingress %q, %d apps", forbidden, ingress, len(cl.Apps))
		}
	}
}

// A restart compares the marker of the app's ConfigMap with what replication-manager renders now, and
// pushes the variables, with the client's scripts, only when they differ. The marker is the one of the
// last push that ended: none after a provision, the former one after a push that failed. A ConfigMap
// that was there before the app, without its label, takes part and keeps its keys. A marker that cannot
// be read is one that differs.
func TestK8SAppRestartPushesChanges(t *testing.T) {
	savePoll := actionWaitPoll
	defer func() { actionWaitPoll = savePoll }()
	actionWaitPoll = time.Millisecond
	for _, external := range []bool{false, true} {
		var objects []runtime.Object
		if external {
			objects = append(objects, &apiv1.ConfigMap{ObjectMeta: k8sMeta("shop-app", ""), Data: map[string]string{"EXTERNAL": "x"}})
		}
		c := newK8sAppCase(t, "shop", false, objects...).connected()
		cl, ran := c.cluster, filepath.Join(t.TempDir(), "ran")
		script := filepath.Join(t.TempDir(), "script.sh")
		c.must(os.WriteFile(script, []byte("#!/bin/sh\necho >> "+ran+"\n"), 0o755))
		cl.Conf.ProvAppUpdateConfigPreScript, cl.Conf.ProvAppUpdateConfigPostScript = script, script
		forbidden := "" // the verb and the resource the API server refuses now
		c.client.PrependReactor("*", "*", func(a k8stesting.Action) (bool, runtime.Object, error) {
			if resource := a.GetResource().Resource; a.GetVerb()+" "+resource == forbidden {
				return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: resource}, "shop-app", errors.New("fixture"))
			}
			return false, nil, nil
		})
		marker := func() string {
			t.Helper()
			configMap, err := c.client.CoreV1().ConfigMaps(k8sAppNS).Get(context.TODO(), "shop-app", metav1.GetOptions{})
			c.must(err)
			if labelled := configMap.Labels[k8sbackend.AppLabel] == "shop"; labelled == external || (external && configMap.Data["EXTERNAL"] != "x") {
				t.Errorf("external %v: labels %v, %d keys", external, configMap.Labels, len(configMap.Data))
			}
			return configMap.Annotations[k8sbackend.AppMapsAnnotation]
		}
		variable := func(value string) { c.app.AppConfig.Deployment.Variables[0].Value = value }
		restart := func(when string, wantPush bool) {
			t.Helper()
			_ = os.Remove(ran)
			c.client.ClearActions()
			c.must(cl.RunAction(DeployAction{Kind: ActionRestart}, cl.AppActionMembers(c.app, "")))
			pushed := false
			for _, a := range c.client.Actions() {
				pushed = pushed || a.GetVerb() == "create" && a.GetResource().Resource == "configmaps"
			}
			scripts, _ := os.ReadFile(ran)
			if replicas, _ := c.workload(); replicas != 1 || pushed != wantPush || (len(scripts) == 2) != wantPush {
				t.Errorf("external %v, %s: %d replicas, pushed %v, scripts ran %d times", external, when, replicas, pushed, len(scripts))
			}
		}
		check := func(when string, wantPush bool) {
			t.Helper()
			restart(when, wantPush)
			if got, want := marker(), cl.appMapsDigest(c.app); got != want {
				t.Errorf("external %v, %s: marker %q, want %q", external, when, got, want)
			}
		}

		c.must(cl.InitAppService(c.app))
		if got := marker(); got != "" {
			t.Errorf("external %v: a provision left the marker %q", external, got)
		}
		check("the first restart", true)
		check("nothing changed", false)
		variable("changed")
		check("a variable changed", true)
		if got := c.configMap()["MODE"]; got != "changed" {
			t.Errorf("MODE %q", got)
		}
		check("after it", false)
		c.app.AppConfig.ProvAppMem = "1024"
		check("the memory changed", true)

		// replication-manager restarted: nothing remembered
		c.app = &App{Id: c.app.Id, Name: c.app.Name, Host: c.app.Host, Port: c.app.Port, Datadir: c.app.Datadir, ClusterGroup: cl, AppConfig: c.app.AppConfig, Mutex: &sync.Mutex{}}
		cl.Apps = []*App{c.app}
		cl.Orchestrators[config.ConstOrchestratorKubernetes] = newK8sOrchestratorWith(cl, config.ConstOrchestratorKubernetes, c.client)
		check("another replication-manager", false)

		for _, forbidden = range []string{"patch configmaps", "patch secrets"} {
			before := marker()
			variable("while forbidden: " + forbidden)
			restart(forbidden, true)
			if got := marker(); got != before {
				t.Errorf("external %v, %s: marker %q, was %q", external, forbidden, got, before)
			}
			forbidden = ""
			check("once allowed", true)
		}
		forbidden = "get configmaps"
		restart(forbidden, true)
		forbidden = ""
		check("read again", false)
	}

	// no ConfigMap any more: pushed, and created again
	c := newK8sAppCase(t, "shop", false).connected()
	c.must(c.cluster.InitAppService(c.app))
	c.must(c.client.CoreV1().ConfigMaps(k8sAppNS).Delete(context.TODO(), "shop-app", metav1.DeleteOptions{}))
	d := c.cluster.describeAppIdentity(c.app)
	if current, err := c.cluster.Orchestrator().ConfigCurrent(d); current || err != nil {
		t.Errorf("without a ConfigMap: current %v, %v", current, err)
	}
	c.must(c.cluster.Orchestrator().Refresh(d, Refresh{Scope: refreshConfig}))
	if got := c.configMap()["MODE"]; got != "live" {
		t.Errorf("MODE %q", got)
	}
}

// A restart is the whole app's: it waits for the end of the app's pod, on whatever node, before the
// start (of a StatefulSet: the start of a Deployment waits for it too).
func TestK8SAppRestartWaitsForThePod(t *testing.T) {
	savePoll := actionWaitPoll
	defer func() { actionWaitPoll = savePoll }()
	actionWaitPoll = time.Millisecond
	c := newK8sAppCase(t, "shop", true).connected()
	c.app.AppConfig.ProvAppAgents, c.app.Agent = "node1", "node1"
	c.must(c.cluster.InitAppService(c.app))
	now, reads := metav1.Now(), 0
	pod := apiv1.Pod{ObjectMeta: k8sMeta("shop-pod", "shop"), Spec: apiv1.PodSpec{NodeName: "node2"}, Status: apiv1.PodStatus{Phase: apiv1.PodRunning}}
	pod.DeletionTimestamp = &now
	c.client.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		if reads++; reads > 5 {
			return true, &apiv1.PodList{}, nil
		}
		return true, &apiv1.PodList{Items: []apiv1.Pod{pod}}, nil
	})
	c.client.PrependReactor("patch", "statefulsets", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if strings.Contains(string(a.(k8stesting.PatchAction).GetPatch()), `"replicas":1`) && reads <= 5 {
			t.Errorf("started after %d reads of a pod that still stops", reads)
		}
		return false, nil, nil
	})
	c.must(c.cluster.RunAction(DeployAction{Kind: ActionRestart}, c.cluster.AppActionMembers(c.app, "")))
	if replicas, _ := c.workload(); replicas != 1 || reads != 6 {
		t.Errorf("%d replicas after %d reads", replicas, reads)
	}
}

// With prov-net-cni an app of Kubernetes is known by the name of its Service, in the domain the
// databases and the proxies use; a monitor-only app and the other orchestrators keep theirs.
func TestK8SAppAddress(t *testing.T) {
	for _, tc := range []struct {
		orchestrator, domain string
		monitorOnly          bool
		want                 string
	}{
		{config.ConstOrchestratorKubernetes, "local", false, "cache.dev3.svc.cluster.local"},
		{config.ConstOrchestratorKubernetes, "", false, "cache.dev3.svc.cluster.local"},
		{config.ConstOrchestratorKubernetes, "k8s.example", false, "cache.dev3.svc.k8s.example"},
		{config.ConstOrchestratorKubernetes, "local", true, "cache.dev3.svc.local"},
		{config.ConstOrchestratorOpenSVC, "local", false, "cache.dev3.svc.local"},
	} {
		cl := newIdentityTestCluster(t, [2]string{"cache", "6379"})
		cl.Conf.ProvOrchestrator, cl.Conf.ProvOrchestratorCluster = tc.orchestrator, tc.domain
		cl.Conf.Apps[0].AppMonitorOnly = tc.monitorOnly
		if got := NewApp(0, cl, "cache:6379").GetHost(); got != tc.want {
			t.Errorf("%s, domain %q, monitor-only %v: %s, want %s", tc.orchestrator, tc.domain, tc.monitorOnly, got, tc.want)
		}
	}
}

// published is the app's Ingress, "class: names under tls; name/path>service:port ...", and the
// ports of its Service.
func (c k8sAppCase) published() (ingress string, ports []int32) {
	c.t.Helper()
	if i, err := c.client.NetworkingV1().Ingresses(k8sAppNS).Get(context.TODO(), "shop-app", metav1.GetOptions{}); err == nil {
		if i.Spec.IngressClassName != nil {
			ingress = *i.Spec.IngressClassName + ": "
		}
		for _, tls := range i.Spec.TLS {
			ingress += strings.Join(tls.Hosts, ",") + tls.SecretName + ";"
		}
		for _, rule := range i.Spec.Rules {
			for _, p := range rule.HTTP.Paths {
				ingress += fmt.Sprintf(" %s%s>%s:%d", rule.Host, p.Path, p.Backend.Service.Name, p.Backend.Service.Port.Number)
			}
		}
	} else if !apierrors.IsNotFound(err) {
		c.t.Fatal(err)
	}
	if service, err := c.client.CoreV1().Services(k8sAppNS).Get(context.TODO(), "shop", metav1.GetOptions{}); err == nil {
		for _, p := range service.Spec.Ports {
			ports = append(ports, p.Port)
		}
	}
	return ingress, ports
}

// The host routes are published at the provision, follow the configuration at an update, the ports of
// the Service with them, and go with the last route or when the app is dropped. An unprovision keeps
// them, as OpenSVC does, and the next provision uses the same Ingress.
func TestK8SAppRoutes(t *testing.T) {
	c := newK8sAppCase(t, "shop", false)
	routes := &c.app.AppConfig.Deployment.Routes
	check := func(when, wantIngress string, wantPorts ...int32) {
		t.Helper()
		if ingress, ports := c.published(); ingress != wantIngress || !slices.Equal(ports, wantPorts) {
			t.Errorf("%s: %q %v, want %q %v", when, ingress, ports, wantIngress, wantPorts)
		}
	}
	if err := c.b.ProvisionAppRoutes(c.client, c); err != nil || len(c.objects()) != 0 {
		t.Errorf("an app without routes: %v, %v", err, c.objects())
	}
	*routes = config.Routes{{CName: "Shop.example.org.", Port: "8080", Protocol: "https"}} // as the templates give it
	if err := c.b.ProvisionAppRoutes(c.client, c); err == nil || !strings.Contains(err.Error(), "not provisioned") {
		t.Errorf("routes of an app that is not provisioned: %v", err)
	}
	c.must(c.b.ProvisionApp(c.client, c))
	check("provision", "shop.example.org; shop.example.org/>shop:8080", 80, 8080)

	// the class the API server gave it stays
	setClass := func() {
		t.Helper()
		class := []byte(`{"spec":{"ingressClassName":"default"}}`)
		_, err := c.client.NetworkingV1().Ingresses(k8sAppNS).Patch(context.TODO(), "shop-app", ktypes.MergePatchType, class, metav1.PatchOptions{})
		c.must(err)
	}
	setClass()
	*routes = config.Routes{{CName: "www.example.org", DestinationPort: "9090"}, {CName: "api.example.org", DestinationPort: "80"}}
	changed := "default: www.example.org,api.example.org; www.example.org/>shop:9090 api.example.org/>shop:80"
	c.must(c.b.ProvisionAppRoutes(c.client, c))
	check("update", changed, 80, 9090)

	// a refused route: the provision stands, an update says why, what is published stays
	for want, route := range map[string]config.Route{
		"tcp.example.org:9306 -> 9306: a port route is not supported": {CName: "tcp.example.org", Mode: "port", Protocol: "tcp", Port: "9306"},
		"tcp.example.org:81 -> 80: a port route is not supported":     {CName: "tcp.example.org", Mode: "port", Protocol: "http", Port: "81:80"},
		"cname cannot start with":                                     {CName: "*.example.org", Port: "80"},
	} {
		*routes = config.Routes{{CName: "new.example.org", Port: "8081"}, route}
		if err := c.b.ProvisionAppRoutes(c.client, c); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("update: %v, want an error with %q", err, want)
		}
		c.must(c.b.ProvisionApp(c.client, c))
		check(want, changed, 80, 9090)
	}

	*routes = nil
	c.must(c.b.ProvisionAppRoutes(c.client, c))
	check("no route any more", "", 80, 9090)

	*routes = config.Routes{{CName: "shop.example.org", Port: "80"}}
	c.must(c.b.ProvisionAppRoutes(c.client, c))
	check("published again", "shop.example.org; shop.example.org/>shop:80", 80)
	setClass()
	c.must(c.b.UnprovisionApp(c.client, c))
	check("unprovision", "default: shop.example.org; shop.example.org/>shop:80")
	*routes = config.Routes{{CName: "shop.example.org", Port: "8080"}}
	c.must(c.b.ProvisionApp(c.client, c))
	check("provision again", "default: shop.example.org; shop.example.org/>shop:8080", 80, 8080)
	c.must(c.b.UnprovisionApp(c.client, c))
	c.must(c.b.WithdrawAppRoutes(c.client, c.Name()))
	check("dropped", "")

	// an Ingress the API server refuses leaves the ports the published one uses
	c = newK8sAppCase(t, "shop", false)
	c.app.AppConfig.Deployment.Routes = config.Routes{{CName: "shop.example.org", Port: "8080"}}
	c.must(c.b.ProvisionApp(c.client, c))
	c.fail("patch", "ingresses")
	c.app.AppConfig.Deployment.Routes = config.Routes{{CName: "shop.example.org", Port: "9090"}}
	if err := c.b.ProvisionAppRoutes(c.client, c); err == nil || !strings.Contains(err.Error(), "cannot change Ingress shop-app") {
		t.Errorf("an Ingress refused by the API server: %v", err)
	}
	check("a refused Ingress", "shop.example.org; shop.example.org/>shop:8080", 80, 8080)

	// an Ingress and a Service with the app's names that are not the app's are left as they are
	foreign := newK8sAppCase(t, "shop", false,
		&networkingv1.Ingress{ObjectMeta: k8sMeta("shop-app", "")}, &apiv1.Service{ObjectMeta: k8sMeta("shop", "")})
	foreign.app.AppConfig.Deployment.Routes = *routes
	foreign.refused("routes on the Service of a database", foreign.b.ProvisionAppRoutes(foreign.client, foreign), "not provisioned")
	foreign.must(foreign.client.CoreV1().Services(k8sAppNS).Delete(context.TODO(), "shop", metav1.DeleteOptions{}))
	foreign.must(foreign.b.ProvisionApp(foreign.client, foreign))
	if err := foreign.b.ProvisionAppRoutes(foreign.client, foreign); err == nil || !strings.Contains(err.Error(), "Ingress shop-app already exists") {
		t.Errorf("routes on another Ingress: %v", err)
	}
	foreign.must(foreign.b.WithdrawAppRoutes(foreign.client, foreign.Name()))
	if got := foreign.objects()["Ingress"]; !slices.Equal(got, []string{"shop-app"}) {
		t.Errorf("the withdrawal left the Ingresses %v", got)
	}
}
