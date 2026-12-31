// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package kubernetes

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/kvstore"
	"github.com/signal18/replication-manager/plugins/orchestrators"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// The Service of the backend alone: a fake seam (no cluster) and a fake clientset.

const testNS = "c1"

// testUnsupported answers every operation with a named not-supported error.
type testUnsupported struct{}

func ns(op string) error { return fmt.Errorf("%w: %s", orchestrators.ErrOrchestratorNotSupported, op) }

func (testUnsupported) Provision(orchestrators.ServiceDescription) error   { return ns("Provision") }
func (testUnsupported) Unprovision(orchestrators.ServiceDescription) error { return ns("Unprovision") }
func (testUnsupported) Start(orchestrators.ServiceDescription, string) error {
	return ns("Start")
}
func (testUnsupported) Stop(orchestrators.ServiceDescription, string) error { return ns("Stop") }
func (testUnsupported) Restart(orchestrators.ServiceDescription, string, string) error {
	return ns("Restart")
}
func (testUnsupported) Freeze(orchestrators.ServiceDescription) error   { return ns("Freeze") }
func (testUnsupported) Unfreeze(orchestrators.ServiceDescription) error { return ns("Unfreeze") }
func (testUnsupported) Abort(orchestrators.ServiceDescription) error    { return ns("Abort") }
func (testUnsupported) ClearInstanceState(orchestrators.ServiceDescription, string) error {
	return ns("ClearInstanceState")
}
func (testUnsupported) Refresh(orchestrators.ServiceDescription, orchestrators.Refresh) error {
	return ns("Refresh")
}
func (testUnsupported) Definition(orchestrators.ServiceDescription) ([]byte, []byte, error) {
	return nil, nil, ns("Definition")
}
func (testUnsupported) Instances(orchestrators.ServiceDescription) ([]orchestrators.ServiceInstance, error) {
	return nil, ns("Instances")
}
func (testUnsupported) Resize(orchestrators.ServiceDescription) error { return ns("Resize") }
func (testUnsupported) Reload(orchestrators.ServiceDescription) error { return ns("Reload") }
func (testUnsupported) ConfigKey(orchestrators.ServiceDescription, string) ([]byte, error) {
	return nil, ns("ConfigKey")
}
func (testUnsupported) SetConfigKey(orchestrators.ServiceDescription, string, string) error {
	return ns("SetConfigKey")
}
func (testUnsupported) ConfigCurrent(orchestrators.ServiceDescription) (bool, error) {
	return false, ns("ConfigCurrent")
}
func (testUnsupported) ProvisionRoutes(orchestrators.ServiceDescription) error {
	return ns("ProvisionRoutes")
}
func (testUnsupported) WithdrawRoutes(orchestrators.ServiceDescription) error {
	return ns("WithdrawRoutes")
}
func (testUnsupported) WithdrawDropped(orchestrators.ServiceDescription, *config.AppConfig) error {
	return ns("WithdrawDropped")
}
func (testUnsupported) CreateNamespace(orchestrators.NamespaceDescription) error {
	return ns("CreateNamespace")
}
func (testUnsupported) RemoveNamespace(orchestrators.NamespaceDescription) error {
	return ns("RemoveNamespace")
}
func (testUnsupported) Secrets(orchestrators.NamespaceDescription) (kvstore.StoreWriter, error) {
	return nil, ns("Secrets")
}
func (testUnsupported) FreePort(orchestrators.NamespaceDescription) (string, error) {
	return "", ns("FreePort")
}
func (testUnsupported) Domain(orchestrators.NamespaceDescription) (string, error) {
	return "", ns("Domain")
}

// testServer is a database server handle that records what the backend asked.
type testServer struct {
	name   string
	asked  *[]string
	resize error
}

func (s testServer) ask(what string)               { *s.asked = append(*s.asked, what) }
func (s testServer) Name() string                  { s.ask("Name"); return s.name }
func (s testServer) URL() string                   { return s.name + ":3306" }
func (s testServer) Password() string              { s.ask("Password"); return "root-pass" }
func (s testServer) ResolveImage()                 { s.ask("ResolveImage") }
func (s testServer) DeployImage() string           { s.ask("DeployImage"); return "mariadb:11.4" }
func (s testServer) LiveResize(bool) error         { s.ask("LiveResize"); return s.resize }
func (s testServer) VolumeLayout(bool)             {}
func (s testServer) SensorForbidden(e error) error { return e }
func (s testServer) WaitStarted()                  {}
func (s testServer) EngineApp() (AppHandle, bool)  { return nil, false }
func (s testServer) Resources() orchestrators.Resources {
	s.ask("Resources")
	return orchestrators.Resources{}
}
func (s testServer) NodeHostnameLabel() (string, error) { return "node-a", nil }
func (s testServer) Describe() orchestrators.ServiceDescription {
	return orchestrators.ServiceDescription{Kind: orchestrators.KindDatabase, Name: s.name}
}

// testCredentials records the reports and the queue.
type testCredentials struct {
	reported, queued *[]string
	header, jobsKey  string
}

func (c testCredentials) StoreItem(key, value string) kvstore.StoreItem {
	return kvstore.StoreItem{Entry: "orchestrator", Key: key, Version: kvstore.Version{Value: value, At: time.Now()}}
}
func (c testCredentials) StoreTimeout() kvstore.Timeout { return kvstore.Timeout(5 * time.Second) }
func (c testCredentials) Report(key, _ string)          { *c.reported = append(*c.reported, key) }
func (c testCredentials) Queue(key, _ string)           { *c.queued = append(*c.queued, key) }
func (c testCredentials) AuthHeader() string            { return c.header }
func (c testCredentials) JobsKey() string               { return c.jobsKey }

type testRig struct {
	o                       *Orchestrator
	client                  *fake.Clientset
	asked, reported, queued []string
	scopes                  []Scope
	logs                    []string
}

func newTestRig(t *testing.T, objs ...appsv1.Deployment) *testRig {
	t.Helper()
	r := &testRig{client: fake.NewSimpleClientset()}
	for i := range objs {
		if _, err := r.client.AppsV1().Deployments(testNS).Create(context.TODO(), &objs[i], metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	r.client.ClearActions()
	r.o = NewOrchestrator("kube", Seam{
		Settings: func(scope Scope) Settings {
			r.scopes = append(r.scopes, scope)
			return Settings{Namespace: testNS, NetCNI: true, ClusterDomain: "cluster.local"}
		},
		Log:        func(level, format string, args ...interface{}) { r.logs = append(r.logs, fmt.Sprintf(format, args...)) },
		LogGeneral: func(level, format string, args ...interface{}) { r.logs = append(r.logs, fmt.Sprintf(format, args...)) },
		Database: func(d orchestrators.ServiceDescription) DatabaseServer {
			return testServer{name: d.Name, asked: &r.asked, resize: errors.New("no client")}
		},
		Unsupported:    testUnsupported{},
		Credentials:    testCredentials{reported: &r.reported, queued: &r.queued, header: "aGVhZGVy", jobsKey: "jobs"},
		ErrServerStore: errors.New("not this orchestrator"),
		Client:         r.client,
	})
	return r
}

func (r *testRig) verbs() []string {
	var out []string
	for _, a := range r.client.Actions() {
		out = append(out, a.GetVerb()+" "+a.GetResource().Resource)
	}
	return out
}

func db(name string) orchestrators.ServiceDescription {
	return orchestrators.ServiceDescription{Kind: orchestrators.KindDatabase, Name: name, ID: "id-" + name}
}

func deployment(name string, replicas int32) appsv1.Deployment {
	return appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNS}, Spec: appsv1.DeploymentSpec{Replicas: &replicas}}
}

func TestOrchestratorImplementsTheServiceAndTheNamespace(t *testing.T) {
	var _ orchestrators.Service = NewOrchestrator("kube", Seam{})
	var _ orchestrators.Namespace = NewOrchestrator("kube", Seam{})
}

func TestOrchestratorStopScalesTheServersDeploymentToZero(t *testing.T) {
	r := newTestRig(t, deployment("db1", 1))
	if err := r.o.Stop(db("db1"), ""); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(r.verbs(), ","); got != "patch deployments" {
		t.Fatalf("calls: %s", got)
	}
	dep, _ := r.client.AppsV1().Deployments(testNS).Get(context.TODO(), "db1", metav1.GetOptions{})
	if *dep.Spec.Replicas != 0 {
		t.Fatalf("replicas %d", *dep.Spec.Replicas)
	}
	if strings.Join(r.asked, ",") != "Name" {
		t.Fatalf("asked %v", r.asked)
	}
}

func TestOrchestratorRefreshImageAsksTheImageAfterTheName(t *testing.T) {
	r := newTestRig(t, deployment("db1", 0))
	_ = r.o.Refresh(db("db1"), orchestrators.Refresh{Scope: orchestrators.RefreshImage, ForcePull: true})
	if got := strings.Join(r.asked, ","); got != "Name,DeployImage,Resources" {
		t.Fatalf("asked %s", got)
	}
}

func TestOrchestratorUnsupportedAnswersTheSeamsErrors(t *testing.T) {
	r := newTestRig(t)
	app := orchestrators.ServiceDescription{Kind: orchestrators.KindApp} // no app services: Seam.App is nil
	_, instances := r.o.Instances(app)
	_, current := r.o.ConfigCurrent(app)
	for name, err := range map[string]error{
		"Provision":       r.o.Provision(app),
		"Unprovision":     r.o.Unprovision(app),
		"Start":           r.o.Start(app, ""),
		"Stop":            r.o.Stop(app, ""),
		"Restart":         r.o.Restart(app, "", ""),
		"SetConfigKey":    r.o.SetConfigKey(app, "KEY", "value"),
		"Instances":       instances,
		"ConfigCurrent":   current,
		"ProvisionRoutes": r.o.ProvisionRoutes(app),
		"WithdrawDropped": r.o.WithdrawDropped(app, nil),
		"Freeze":          r.o.Freeze(db("db1")),
		"Refresh":         r.o.Refresh(db("db1"), orchestrators.Refresh{Inert: true}),
		"Resize":          r.o.Resize(app),
	} {
		if !errors.Is(err, orchestrators.ErrOrchestratorNotSupported) || !strings.HasSuffix(err.Error(), ": "+name) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if len(r.client.Actions()) != 0 {
		t.Fatalf("an unsupported operation called the API: %v", r.verbs())
	}
}

func TestOrchestratorResizeNamesTheServerOnFailure(t *testing.T) {
	r := newTestRig(t)
	err := r.o.Resize(db("db1"))
	if err == nil || !strings.Contains(err.Error(), "Live cpu Pod resize failed on db1:3306") {
		t.Fatalf("got %v", err)
	}
}

func TestOrchestratorDomainReadsOnlyTheDomainScope(t *testing.T) {
	r := newTestRig(t)
	d, err := r.o.Domain(orchestrators.NamespaceDescription{Name: "c2"})
	if err != nil || d != "."+HeadlessServiceName+".c2.svc.cluster.local" {
		t.Fatalf("got %q %v", d, err)
	}
	if len(r.scopes) != 1 || r.scopes[0] != ScopeDomain {
		t.Fatalf("scopes %v", r.scopes)
	}
}

func TestOrchestratorSecretsStores(t *testing.T) {
	r := newTestRig(t)
	w, err := r.o.Secrets(orchestrators.NamespaceDescription{Name: testNS})
	if err != nil {
		t.Fatal(err)
	}
	if s := w.(*Store); s.Secret != ClusterSecretName(testNS) || s.Prefixed {
		t.Fatalf("cluster store %+v", s)
	}
	w, err = r.o.Secrets(orchestrators.NamespaceDescription{Name: "c9", Plugin: config.ConstSecretKvPluginKubernetes})
	if err != nil {
		t.Fatal(err)
	}
	if s := w.(*Store); s.Secret != config.ConstSecretKvKubernetesServerSecret || !s.Prefixed || s.Namespace != "c9" {
		t.Fatalf("server store %+v", s)
	}
	if _, err := r.o.Secrets(orchestrators.NamespaceDescription{Plugin: "secret_kv-vault"}); err == nil || err.Error() != "not this orchestrator" {
		t.Fatalf("got %v", err)
	}
}

// the provisioning's Secret writes: the root password, the jobs key, the auth header, in that
// order; the root password and the header reported, the derived jobs key not
func TestOrchestratorPublishSecretsOrder(t *testing.T) {
	r := newTestRig(t)
	h := databaseProvision{DatabaseServer: testServer{name: "db1", asked: &r.asked}, o: r.o}
	if err := h.PublishSecrets(r.client); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(r.reported, ","); got != SecretKeyRootPassword+","+SecretKeyAPIAuthHeader {
		t.Fatalf("reported %s", got)
	}
	sec, err := r.client.CoreV1().Secrets(testNS).Get(context.TODO(), ClusterSecretName(testNS), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{SecretKeyRootPassword, SecretKeyJobsKey, SecretKeyAPIAuthHeader} {
		if _, ok := sec.StringData[k]; !ok {
			if _, ok := sec.Data[k]; !ok {
				t.Errorf("%s not written", k)
			}
		}
	}
}

func TestOrchestratorFollowAdminPasswordQueuesTheHeader(t *testing.T) {
	r := newTestRig(t)
	if err := r.o.FollowAdminPassword("new"); err != nil {
		t.Fatal(err)
	}
	if strings.Join(r.queued, ",") != SecretKeyAPIAuthHeader {
		t.Fatalf("queued %v", r.queued)
	}
	if len(r.client.Actions()) != 0 {
		t.Fatal("the follow writes through the queue, never directly")
	}
}
