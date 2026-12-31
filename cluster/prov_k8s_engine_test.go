// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

// A PostgreSQL engine on Kubernetes (#2639): a server of the cluster that runs as an app, through the
// Orchestrator, with the app services opened as they will be. The fake clientset proves what
// replication-manager asks for, not what PostgreSQL, a controller or a kubelet does with it.

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/signal18/replication-manager/config"
	k8sbackend "github.com/signal18/replication-manager/plugins/orchestrators/kubernetes"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/version"
	appsv1 "k8s.io/api/apps/v1"
	apiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// newK8sEngineCase is the engine server postgres (its app has the values of the catalogue's template)
// next to the MariaDB server db2, on Kubernetes; opened: with the app services.
func newK8sEngineCase(t *testing.T, opened bool) (k8sAppCase, *k8sOrchestrator) {
	t.Helper()
	fx := renderGoldenK8sAppFixtures()["postgresql"]()
	cl := fx.cluster
	cl.Conf.ProvOrchestrator = config.ConstOrchestratorKubernetes
	fx.app.Mutex, fx.app.AppConfig.AppHost, fx.app.AppConfig.AppPort = &sync.Mutex{}, fx.app.Name, fx.app.Port
	cl.Conf.ProvMemSharedPct, cl.Conf.ProvMemThreadedPct = "threads:10,innodb:45,pfs:4,fscache:20", "tmp:70,join:20,sort:10"
	cl.Configurator.ClusterConfig = *cl.Conf
	for _, s := range cl.Servers {
		s.DBVersion, _ = version.NewMySQLVersion("11.4.4-MariaDB", "")
		s.Variables, s.Status, s.SensitiveVariables, s.VariablesMap = config.NewStringsMap(), config.NewStringsMap(), config.NewStringsMap(), config.NewVariablesMap()
	}
	cl.Servers[0].DBVersion = &version.Version{Flavor: "PostgreSQL", Major: 17}
	client := fake.NewSimpleClientset(&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "db2", Namespace: k8sAppNS},
		Spec: appsv1.DeploymentSpec{Replicas: new(int32), Template: apiv1.PodTemplateSpec{Spec: apiv1.PodSpec{Containers: []apiv1.Container{{Name: "db2", Image: "mariadb:11.4.3"}}}}}})
	orch := newK8sOrchestratorWith(cl, config.ConstOrchestratorKubernetes, client)
	if opened {
		orch.Orchestrator = k8sbackend.NewOrchestrator(config.ConstOrchestratorKubernetes, k8sbackend.Seam{
			Settings: cl.k8sSettingsOf, Log: cl.k8sLog, Unsupported: &orch.unsupportedOrchestrator, Client: client,
			Database: func(d ServiceDescription) k8sbackend.DatabaseServer {
				return k8sDatabaseHandle{cl, cl.serviceOf(d).server}
			},
			App: func(d ServiceDescription) k8sbackend.AppHandle { return k8sAppHandle{cl, cl.serviceOf(d).app} },
		})
	}
	cl.Orchestrators = map[string]Orchestrator{config.ConstOrchestratorKubernetes: orch}
	return k8sAppCase{k8sAppHandle: k8sAppHandle{cl, fx.app}, t: t, client: client, b: cl.k8sBackend()}, orch
}

func (c k8sAppCase) configMap() map[string]string {
	c.t.Helper()
	m, err := c.client.CoreV1().ConfigMaps(k8sAppNS).Get(context.TODO(), k8sbackend.AppWorkloadName(c.Name()), metav1.GetOptions{})
	c.must(err)
	return m.Data
}

// Every action of an engine server is its app's, as on OpenSVC, and the cluster's database image never
// reaches it: a plain restart (stop, start) keeps the image and takes the limits of now, a rolling
// restart (stop, refresh with KeepImage, start) takes the app's image and the scripts of this build.
func TestK8SEngineServerLifecycle(t *testing.T) {
	c, orch := newK8sEngineCase(t, true)
	conf, d := c.cluster.Conf, c.cluster.describeServiceIdentity(c.cluster.Servers[0])
	check := func(step string, wantReplicas int32, image, memory string) {
		t.Helper()
		replicas, pod := c.workload()
		app := pod.Spec.Containers[0]
		if got := app.Resources.Limits.Memory().String(); replicas != wantReplicas || app.Image != image || got != memory {
			t.Errorf("%s: %d replicas, image %s, memory %s, want %d, %s, %s", step, replicas, app.Image, got, wantReplicas, image, memory)
		}
		for _, container := range append(pod.Spec.InitContainers, pod.Spec.Containers...) {
			if strings.Contains(container.Image, "mariadb") {
				t.Errorf("%s: container %s runs %s", step, container.Name, container.Image)
			}
		}
	}

	c.must(orch.Provision(d))
	check("provision", 1, "postgres:17", "4Gi")
	if got, want := c.objects(), (map[string][]string{"Deployment": {"db2"}, "StatefulSet": {"postgres-app"}, "Service": {"postgres"},
		"PVC": {"postgres-postgres-data-app"}, "ConfigMap": {"postgres-app"}, "Secret": {"postgres-app"}}); !reflect.DeepEqual(got, want) {
		t.Errorf("provision made %v, want %v", got, want)
	}

	conf.ProvMem, c.app.AppConfig.ProvAppDockerImg = "8192M", "postgres:18"
	ctx, configMaps := context.TODO(), c.client.CoreV1().ConfigMaps(k8sAppNS)
	configMap, err := configMaps.Get(ctx, "postgres-app", metav1.GetOptions{})
	c.must(err)
	configMap.Data[appJobsScriptKey], configMap.Data[appStartScriptKey], configMap.Data["ADDED"] = "old", "old", "by hand"
	_, err = configMaps.Update(ctx, configMap, metav1.UpdateOptions{})
	c.must(err)
	c.client.ClearActions()
	for action, err := range map[string]error{"restart": orch.Restart(d, "", ""), "image": orch.Refresh(d, Refresh{Scope: refreshImage, ForcePull: true}),
		"inert refresh": orch.Refresh(d, Refresh{Inert: true})} {
		if !errors.Is(err, ErrOrchestratorNotSupported) {
			t.Errorf("%s: %v", action, err)
		}
	}
	if len(c.client.Actions()) != 0 {
		t.Errorf("the restart or the image refresh called the API: %v", c.client.Actions())
	}
	if err := orch.Refresh(d, Refresh{KeepImage: true}); err == nil || !strings.Contains(err.Error(), "not scaled to 0") {
		t.Errorf("refresh of a running engine: %v", err)
	}
	if c.configMap()[appJobsScriptKey] != "old" {
		t.Error("a refused refresh wrote the scripts")
	}
	c.must(orch.Start(d, ""))
	check("start of a running engine", 1, "postgres:17", "4Gi")

	c.must(orch.Stop(d, ""))
	check("stop", 0, "postgres:17", "4Gi")
	c.must(orch.Start(d, ""))
	limits := k8sbackend.DatabaseContainerResources(c.cluster.describeContainerResources()).Limits
	memory := limits.Memory().String()
	check("plain restart", 1, "postgres:17", memory)
	if data := c.configMap(); memory == "4Gi" || data[appJobsScriptKey] != "old" {
		t.Errorf("memory %s, or a plain restart wrote the scripts", memory)
	}

	c.must(orch.Stop(d, ""))
	c.must(orch.Refresh(d, Refresh{KeepImage: true}))
	c.must(orch.Start(d, ""))
	check("rolling restart", 1, "postgres:18", memory)
	if _, pod := c.workload(); pod.Spec.Containers[1].Image != "postgres:18" {
		t.Errorf("the jobs sidecar runs %s", pod.Spec.Containers[1].Image)
	}
	want := map[string]string{"ADDED": "by hand", appJobsScriptKey: appJobsScript(c.app), appStartScriptKey: appStartScript(c.app)}
	for key, value := range want {
		if data := c.configMap(); data[key] != value || value == "" {
			t.Errorf("%s after a rolling restart: %.40q", key, data[key])
		}
	}

	conf.ProvDBDockerRunArgsLimit = false
	c.must(orch.Stop(d, ""))
	c.must(orch.Start(d, ""))
	check("without prov-db-docker-run-args-limit", 1, "postgres:18", "0")

	c.must(orch.Unprovision(d))
	if got, want := c.objects(), (map[string][]string{"Deployment": {"db2"}, "ConfigMap": {"postgres-app"}, "Secret": {"postgres-app"}}); !reflect.DeepEqual(got, want) {
		t.Errorf("unprovision left %v, want %v", got, want)
	}
}

// A MariaDB server of the same cluster keeps its Deployment's actions, with the app services opened or
// not; and an engine server takes its app's only once they are opened.
func TestK8SEngineServerOpening(t *testing.T) {
	for _, opened := range []bool{false, true} {
		c, orch := newK8sEngineCase(t, opened)
		database, engine := c.cluster.describeServiceIdentity(c.cluster.Servers[1]), c.cluster.describeServiceIdentity(c.cluster.Servers[0])
		if orch.Traits().AppServices != opened || orch.Traits().HasServiceConfigKeys {
			t.Errorf("opened %v: %+v", opened, orch.Traits())
		}
		c.must(orch.Refresh(database, Refresh{Scope: refreshImage}))
		c.must(orch.Start(database, ""))
		c.must(orch.Restart(database, "", ""))
		db2, err := c.client.AppsV1().Deployments(k8sAppNS).Get(context.TODO(), "db2", metav1.GetOptions{})
		c.must(err)
		if *db2.Spec.Replicas != 1 || db2.Spec.Template.Spec.Containers[0].Image != c.cluster.Conf.ProvDbImg {
			t.Errorf("opened %v: db2 %d replicas, image %s", opened, *db2.Spec.Replicas, db2.Spec.Template.Spec.Containers[0].Image)
		}
		c.must(orch.Unprovision(database))

		c.client.ClearActions()
		err = orch.SetConfigKey(c.cluster.describeAppIdentity(c.app), "PG_WAL_ARCHIVE", "on")
		if errors.Is(err, ErrOrchestratorNotSupported) == opened || (len(c.client.Actions()) == 0) == opened {
			t.Errorf("opened %v: a key: %v, API calls %v", opened, err, c.client.Actions())
		}
		c.client.ClearActions()
		_ = orch.Stop(engine, "") // not provisioned
		_ = orch.Refresh(engine, Refresh{})
		resources := []string{}
		for _, a := range c.client.Actions() {
			resources = append(resources, a.GetVerb()+" "+a.GetResource().Resource)
		}
		if slices.Contains(resources, "get statefulsets") != opened {
			t.Errorf("opened %v: %v", opened, resources)
		}
	}
}

// A changed backup-binlogs reaches the next start of the engine as one key of its ConfigMap.
func TestK8SEngineWalArchiveKey(t *testing.T) {
	c, orch := newK8sEngineCase(t, true)
	c.must(orch.Provision(c.cluster.describeServiceIdentity(c.cluster.Servers[0])))
	want := c.configMap()
	if want["PG_WAL_ARCHIVE"] != "off" {
		t.Fatalf("PG_WAL_ARCHIVE %q", want["PG_WAL_ARCHIVE"])
	}
	c.cluster.Conf.BackupBinlogs = true
	c.cluster.Servers[0].postgresRefreshWalArchiveKey()
	want["PG_WAL_ARCHIVE"] = "on"
	if got := c.configMap(); !reflect.DeepEqual(got, want) {
		t.Errorf("%v, want %v", got, want)
	}
}

// An engine server and its app are one service under one name, the one its jobs sidecar gives and a
// standby copies from; every other server keeps its own, and nothing changes while the app services
// are closed or on OpenSVC.
func TestK8SEngineServerName(t *testing.T) {
	for _, tc := range []struct {
		orchestrator string
		opened, cni  bool
		engine, db   string
	}{
		{config.ConstOrchestratorKubernetes, true, true, "pg1.c1.svc.cluster.local", "db1.db.c1.svc.cluster.local"},
		{config.ConstOrchestratorKubernetes, true, false, "pg1", "db1"},
		{config.ConstOrchestratorKubernetes, false, true, "pg1.db.c1.svc.cluster.local", "db1.db.c1.svc.cluster.local"},
		{config.ConstOrchestratorOpenSVC, false, true, "pg1.c1.svc.cloud18", "db1.c1.svc.cloud18"},
		{config.ConstOrchestratorOpenSVC, false, false, "pg1", "db1"},
	} {
		cl := newTestClusterForAddApp(t, "c1")
		cl.Conf.ProvOrchestrator, cl.Conf.ProvNetCNI = tc.orchestrator, tc.cni
		if tc.orchestrator == config.ConstOrchestratorOpenSVC {
			cl.Conf.ProvOrchestratorCluster = "cloud18"
		}
		cl.Conf.Apps = append(cl.Conf.Apps, &config.AppConfig{AppHost: "pg1", AppPort: "5432", AppMonitorMode: AppMonitorModePostgres, Deployment: config.NewDeploymentConfig()},
			&config.AppConfig{AppHost: "db1", AppPort: "80", Deployment: config.NewDeploymentConfig()}) // an ordinary app with a server's name
		if tc.opened {
			orch := newK8sOrchestratorWith(cl, tc.orchestrator, nil)
			orch.Orchestrator = k8sbackend.NewOrchestrator(tc.orchestrator, k8sbackend.Seam{Settings: cl.k8sSettingsOf, Unsupported: &orch.unsupportedOrchestrator,
				App: func(ServiceDescription) k8sbackend.AppHandle { return nil }})
			cl.Orchestrators = map[string]Orchestrator{tc.orchestrator: orch}
		}
		app := NewApp(0, cl, "pg1:5432")
		if got := "pg1" + cl.serverDomain("pg1:5432/postgres"); got != tc.engine || (tc.opened && got != app.Host) {
			t.Errorf("%+v: engine server %s, its app %s", tc, got, app.Host)
		}
		if got := "db1" + cl.serverDomain("db1:3306"); got != tc.db {
			t.Errorf("%+v: database server %s", tc, got)
		}
		// a parent cluster finds a child's server under the name the child gave it, and adds it once
		parent := newTestClusterForAddApp(t, "parent")
		parent.Conf.MasterConn, parent.clusterList, cl.Conf.ClusterHead = "feed", map[string]*Cluster{cl.Name: cl}, parent.Name
		cl.Conf.WorkingDir, parent.Conf.WorkingDir = serverMonitorTestDir(t), serverMonitorTestDir(t)
		for _, url := range []string{"pg1:5432", "db1:3306"} {
			s, err := cl.newServerMonitor(url, "", "", false, cl.serverDomain(url), cl.Name)
			if err != nil {
				t.Fatal(err)
			}
			cl.Servers = append(cl.Servers, s)
		}
		for tick := 0; tick < 4; tick++ {
			for _, s := range append(slices.Clone(cl.Servers), parent.Servers...) {
				if cl.GetServerFromURL(s.URL) != nil { // the one of a name that exists connects
					s.Replications = nativeRows(dbhelper.SlaveStatus{ConnectionName: sql.NullString{String: "feed", Valid: true}})
				}
			}
			if err := parent.AddChildServers(); err != nil {
				t.Fatal(err)
			}
		}
		var urls []string
		for _, s := range parent.Servers {
			urls = append(urls, s.URL)
		}
		if want := []string{tc.engine + ":5432", tc.db + ":3306"}; !slices.Equal(urls, want) {
			t.Errorf("%+v: the parent monitors %v, want %v", tc, urls, want)
		}
		if tc.opened {
			cl.Servers = []*ServerMonitor{{Id: "db1", Name: "pg1", Host: app.Host, Port: "5432", ClusterGroup: cl}}
			env := map[string]string{}
			app.AppConfig.ProvAppDockerImg, app.ClusterGroup, app.AppConfig.ProvAppDisk = "postgres:17", cl, "10"
			app.AppConfig.Deployment.Storages.Volumes = config.Volumes{{Name: "data"}}
			objects, err := cl.k8sBackend().AppObjects(cl.describeApp(app), k8sbackend.AppValues{})
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range objects.Deployment.Spec.Template.Spec.Containers[1].Env {
				env[e.Name] = e.Value
			}
			if server := cl.GetServerFromURL(env["REPLICATION_MANAGER_HOST_NAME"] + ":" + env["REPLICATION_MANAGER_HOST_PORT"]); server != cl.Servers[0] || env["REPLICATION_MANAGER_CLUSTER_NAME"] != "c1" {
				t.Errorf("%+v: the sidecar is unknown as %v", tc, env)
			}
		}
	}
}

// A member of a replicated cluster has one node and its data on the databases' storage class; its other
// volumes, a standalone engine and an ordinary app of the same cluster have neither.
func TestK8SEngineMember(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		stream, logical, plain     bool
		agents, class              string
		node, wantClass, wantError string
	}{
		{name: "standalone", agents: "node2", class: "fast"},
		{name: "stream", stream: true, agents: "node2", class: "fast", node: "node-2.example", wantClass: "fast"},
		{name: "logical", logical: true, agents: "node2", class: "fast", node: "node-2.example", wantClass: "fast"},
		{name: "default class", stream: true, agents: "node3", node: "node3"},
		{name: "several agents", stream: true, agents: "node1,node2", class: "fast", wantClass: "fast"},
		{name: "unknown agent", stream: true, agents: "gone", wantError: "agent gone"},
		{name: "ordinary app", stream: true, plain: true, agents: "node2", class: "fast"},
	} {
		c, _ := newK8sEngineCase(t, true)
		conf := c.cluster.Conf
		conf.MasterSlavePgStream, conf.MasterSlavePgLogical, conf.ProvKubeStorageClass = tc.stream, tc.logical, tc.class
		c.cluster.setK8sNodeHostnameLabels(map[string]string{"node2": "node-2.example"})
		c.app.AppConfig.ProvAppAgents = tc.agents
		if tc.plain {
			c.app.AppConfig.AppMonitorMode = ""
		}
		volumes := &c.app.AppConfig.Deployment.Storages.Volumes
		*volumes = append(*volumes, &config.Volume{Name: "more", PoolName: "tank"})
		d, err := c.k8sAppHandle.Describe()
		if tc.wantError != "" {
			if err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Errorf("%s: %v", tc.name, err)
			}
			continue
		}
		c.must(err)
		o, err := c.b.AppObjects(d, k8sbackend.AppValues{})
		c.must(err)
		class := func(i int) string {
			if name := o.PVCs[i].Spec.StorageClassName; name != nil {
				return *name
			}
			return ""
		}
		if node := o.StatefulSet.Spec.Template.Spec.NodeSelector["kubernetes.io/hostname"]; node != tc.node || class(0) != tc.wantClass || class(1) != "" {
			t.Errorf("%s: node %q, classes %q and %q, want %q, %q and the default", tc.name, node, class(0), class(1), tc.node, tc.wantClass)
		}
		if o.PVCs[1].Spec.StorageClassName != nil || (tc.wantClass == "" && o.PVCs[0].Spec.StorageClassName != nil) {
			t.Errorf("%s: an empty class is the cluster's default only when it is not set at all", tc.name)
		}
		if (o.Service.Spec.ClusterIP == apiv1.ClusterIPNone) == tc.plain {
			t.Errorf("%s: Service address %q", tc.name, o.Service.Spec.ClusterIP)
		}
	}
}
