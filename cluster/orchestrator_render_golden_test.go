package cluster

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/signal18/replication-manager/cluster/configurator"
	"github.com/signal18/replication-manager/config"
	"k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/yaml"
)

// The rendered service definitions of every backend, recorded on develop's code before the
// backends were moved behind the service description (#2696, doc/implementation/cluster/
// SERVICE_DESCRIPTION.md section 5). The files under testdata/render are never edited by hand:
// every commit of the move must render the same bytes. -update-render-golden rewrites them, and
// only on the commit that records them.
var updateRenderGolden = flag.Bool("update-render-golden", false, "rewrite testdata/render (only when recording the goldens)")

const renderGoldenDir = "testdata/render"

// renderGoldenAgents are the nodes of the fixtures: three OpenSVC agents, two cores each, 8G.
func renderGoldenAgents() []Agent {
	agents := []Agent{}
	for _, n := range []string{"node1", "node2", "node3"} {
		agents = append(agents, Agent{Id: n, HostName: n, CpuCores: 4, MemBytes: 8 << 30, OsName: "linux"})
	}
	return agents
}

// renderGoldenConf is the configuration every database fixture starts from.
func renderGoldenConf() *config.Config {
	return &config.Config{
		ProvType:                 "docker",
		ProvProxType:             "docker",
		ProvDiskType:             "volume",
		ProvProxDiskType:         "volume",
		ProvDisk:                 "20G",
		ProvProxDisk:             "2G",
		ProvMem:                  "1024M",
		ProvCores:                "1",
		ProvIops:                 "300",
		ProvDbDbu:                1,
		ProvDbImg:                "mariadb:11.4.4",
		ProvDBDockerTmpfsSize:    "256",
		ProvDBDockerRunArgs:      "--ulimit nofile=262144:262144",
		ProvDBJobsDockerRunArgs:  "--ulimit nofile=262144:262144",
		ProvProxDockerRunArgs:    "--ulimit nofile=1024:1024",
		ProvDBDockerRunArgsLimit: true,
		ProvAgents:               "node1,node2,node3",
		ProvProxAgents:           "node1,node2",
		ProvCodeApp:              "ns",
		ProvVolumeData:           "default",
		ProvProxMaxscaleImg:      "mariadb/maxscale:24.02",
		ProvProxHaproxyImg:       "haproxy:2.8",
		ProvProxProxysqlImg:      "proxysql/proxysql:2.7.1",
		ProvProxShardingImg:      "mariadb:11.4",
		ProvSphinxImg:            "manticoresearch/manticore:6.3",
		ProvSphinxCron:           "0 0 * * *",
		ProvGateway:              "192.168.0.254",
		ProvNetmask:              "255.255.255.0",
		HaproxyMode:              "runtimeapi",
		MxsMode:                  "pinloki",
		MonitorAddress:           "repman.example",
		HttpPort:                 "10001",
		APIPort:                  "10005",
		ProvNetCNICluster:        "cluster.local",
	}
}

// RenderGoldenProxy is the proxy part of a proxy fixture.
func RenderGoldenProxy(c *Cluster, typ, name, port string) Proxy {
	return Proxy{ClusterGroup: c, Type: typ, Name: name, Host: name + ".c1.svc.cluster", Port: port, Id: "px" + name,
		ServiceName: "c1/svc/" + name, Agent: "node1", User: "admin", Pass: "secretpx"}
}

// RenderGoldenCluster is renderGoldenCluster, for the external tests.
func RenderGoldenCluster(edit func(c *config.Config)) *Cluster { return renderGoldenCluster(edit) }

// renderGoldenCluster is a cluster of three servers db1..db3 on node1..node3.
func renderGoldenCluster(edit func(c *config.Config)) *Cluster {
	conf := renderGoldenConf()
	if edit != nil {
		edit(conf)
	}
	cl := &Cluster{Name: "c1", Conf: conf, resources: NewResourceManager()}
	cl.Agents = renderGoldenAgents()
	for i := 1; i <= 3; i++ {
		s := &ServerMonitor{
			Id:           fmt.Sprintf("db%010d", i),
			Name:         fmt.Sprintf("db%d", i),
			Host:         fmt.Sprintf("db%d.c1.svc.cluster", i),
			Port:         "3306",
			URL:          fmt.Sprintf("db%d.c1.svc.cluster:3306", i),
			ServiceName:  fmt.Sprintf("c1/svc/db%d", i),
			Agent:        fmt.Sprintf("node%d", i),
			ClusterGroup: cl,
		}
		cl.Servers = append(cl.Servers, s)
	}
	return cl
}

// RenderGoldenCase is one golden: its path under testdata/render and its rendering.
type RenderGoldenCase struct {
	Name   string
	Render func(t *testing.T) []byte
}

// RenderGoldenExternalCases are the goldens of the external tests (package cluster_test: the
// proxies moved under plugins/proxies, which import this package), registered by their init.
var RenderGoldenExternalCases []RenderGoldenCase

// iniOrErr is the rendered bytes, or the error as the golden.
func iniOrErr(b []byte, err error) []byte {
	if err != nil {
		return []byte("error: " + err.Error() + "\n")
	}
	return b
}

func jsonGolden(v interface{}) []byte {
	b, err := json.MarshalIndent(v, "", "\t")
	if err != nil {
		return []byte("error: " + err.Error() + "\n")
	}
	return append(b, '\n')
}

func yamlGolden(objs ...interface{}) []byte {
	var buf bytes.Buffer
	for _, o := range objs {
		b, err := yaml.Marshal(o)
		if err != nil {
			buf.WriteString("error: " + err.Error() + "\n")
			continue
		}
		buf.WriteString("---\n")
		buf.Write(b)
	}
	return buf.Bytes()
}

// The database fixtures: the engines, the Galera bootstrap node, the failover placement, the
// xtrabackup and engines bundles, ColumnStore, the pg cap on and off, the disk layouts.
func renderGoldenDatabaseFixtures() map[string]func() (*Cluster, *ServerMonitor) {
	f := map[string]func() (*Cluster, *ServerMonitor){}
	simple := func(edit func(c *config.Config)) func() (*Cluster, *ServerMonitor) {
		return func() (*Cluster, *ServerMonitor) {
			cl := renderGoldenCluster(edit)
			return cl, cl.Servers[1]
		}
	}
	f["mariadb"] = simple(nil)
	f["mariadb-podman"] = simple(func(c *config.Config) { c.ProvType = "podman" })
	f["mariadb-pgcap"] = simple(func(c *config.Config) { c.ProvDBDockerRunArgsLimit = false })
	f["mariadb-loopback"] = simple(func(c *config.Config) { c.ProvDiskType = "loopback"; c.ProvDiskFS = "ext4" })
	f["mariadb-zpool-snapshot"] = simple(func(c *config.Config) {
		c.ProvDiskType = "loopback"
		c.ProvDiskPool = "zpool"
		c.ProvDiskFS = "zfs"
		c.ProvDiskSnapshot = true
		c.ProvDiskSnapshotKeep = 7
	})
	f["mariadb-docker-private"] = simple(func(c *config.Config) { c.ProvDockerDaemonPrivate = true })
	f["mariadb-forcepull"] = simple(func(c *config.Config) { c.ProvOpensvcImageForcePull = true })
	f["mariadb-sensor"] = simple(func(c *config.Config) { c.MonitoringSystemResources = true })
	f["mariadb-dbu2-align-up"] = simple(func(c *config.Config) {
		c.ProvDbDbu = 2
		c.ProvMem = "4096M"
		c.ProvDBResourceAlign = config.ConstResourceAlignUp
	})
	f["mariadb-volume-uid"] = simple(func(c *config.Config) { c.ProvDBVolumeUID = "1001:1001" })
	f["mariadb-engines-bundle"] = func() (*Cluster, *ServerMonitor) {
		cl := renderGoldenCluster(func(c *config.Config) { c.ProvDbDockerEnginesBundle = true })
		cl.Configurator.SetTags(configurator.TypeDB, []string{"innodb", "spider", "mcs", "connect"})
		return cl, cl.Servers[1]
	}
	f["mysql-run-as"] = simple(func(c *config.Config) { c.ProvDbImg = "mysql:8.4.3"; c.ProvDBRunAsUID = "27:27" })
	f["mysql"] = simple(func(c *config.Config) { c.ProvDbImg = "mysql:8.4.3" })
	f["mysql-xtrabackup"] = simple(func(c *config.Config) {
		c.ProvDbImg = "mysql:8.4.3"
		c.ProvDbDockerXtrabackupImg = "percona/percona-xtrabackup:8.4"
	})
	f["percona"] = simple(func(c *config.Config) { c.ProvDbImg = "percona/percona-server:8.0.39" })
	f["postgresql-image"] = simple(func(c *config.Config) { c.ProvDbImg = "postgres:16.4" })
	f["galera-bootstrap"] = func() (*Cluster, *ServerMonitor) {
		cl := renderGoldenCluster(func(c *config.Config) { c.TopologyTarget = config.TopoMultiMasterWsrep })
		u := cl.Servers[0].URL
		cl.galeraProvisionBootstrap.Store(&u)
		return cl, cl.Servers[0]
	}
	f["galera-joiner"] = func() (*Cluster, *ServerMonitor) {
		cl := renderGoldenCluster(func(c *config.Config) { c.TopologyTarget = config.TopoMultiMasterWsrep })
		u := cl.Servers[0].URL
		cl.galeraProvisionBootstrap.Store(&u)
		return cl, cl.Servers[1]
	}
	f["active-passive-failover"] = func() (*Cluster, *ServerMonitor) {
		cl := renderGoldenCluster(func(c *config.Config) {
			c.TopologyTarget = config.TopoActivePassive
			c.ProvVolumeDataFailover = "drbd"
		})
		return cl, cl.Servers[0]
	}
	f["columnstore"] = func() (*Cluster, *ServerMonitor) {
		cl := renderGoldenCluster(func(c *config.Config) {
			c.TopologyTarget = config.TopoColumnstore
			c.ProvDbImg = "mariadb/columnstore:23.10"
		})
		return cl, cl.Servers[1]
	}
	return f
}

func renderGoldenDatabaseCases() []RenderGoldenCase {
	cases := []RenderGoldenCase{}
	fixtures := renderGoldenDatabaseFixtures()
	for _, name := range goldenSortedKeys(fixtures) {
		fixture := fixtures[name]
		cases = append(cases,
			RenderGoldenCase{"opensvc/db/" + name + ".v3.ini", func(t *testing.T) []byte {
				_, s := fixture()
				return iniOrErr(s.GenerateDBTemplateV3())
			}},
			RenderGoldenCase{"opensvc/db/" + name + ".v2.json", func(t *testing.T) []byte {
				_, s := fixture()
				return iniOrErr(s.GenerateDBTemplateV2())
			}},
			RenderGoldenCase{"kubernetes/db/" + name + ".yaml", func(t *testing.T) []byte {
				cl, s := fixture()
				client := fake.NewSimpleClientset()
				cl.k8sEnsureHeadlessService(client, 3306)
				svcs, _ := client.CoreV1().Services(cl.Name).List(t.Context(), metav1ListAll)
				objs := []interface{}{cl.k8sDatabasePVC(s), cl.k8sDatabaseDeployment(s, 3306, "node-a")}
				for i := range svcs.Items {
					objs = append(objs, &svcs.Items[i])
				}
				return yamlGolden(objs...)
			}},
		)
	}
	return cases
}

// The proxy fixtures: each kind over its modes, both disk layouts.
func renderGoldenProxyFixtures() map[string]func() (*Cluster, DatabaseProxy) {
	f := map[string]func() (*Cluster, DatabaseProxy){}
	add := func(name string, edit func(c *config.Config), mk func(c *Cluster) DatabaseProxy) {
		f[name] = func() (*Cluster, DatabaseProxy) {
			cl := renderGoldenCluster(edit)
			p := mk(cl)
			cl.Proxies = []DatabaseProxy{p}
			return cl, p
		}
	}
	proxy := RenderGoldenProxy
	for _, disk := range []string{"volume", "loopback"} {
		disk := disk
		for _, mode := range []string{"runtimeapi", "externalcheck"} {
			mode := mode
			add("haproxy-"+mode+"-"+disk, func(c *config.Config) { c.ProvProxDiskType = disk; c.HaproxyMode = mode }, func(c *Cluster) DatabaseProxy {
				return newTestKindProxy(c, config.ConstProxyHaproxy, func(b *Proxy) { *b = proxy(c, config.ConstProxyHaproxy, "haproxy1", "3306") })
			})
		}
		add("proxysql-"+disk, func(c *config.Config) { c.ProvProxDiskType = disk }, func(c *Cluster) DatabaseProxy {
			return newTestKindProxy(c, config.ConstProxySqlproxy, func(b *Proxy) { *b = proxy(c, config.ConstProxySqlproxy, "proxysql1", "6033") })
		})
		add("shardproxy-"+disk, func(c *config.Config) { c.ProvProxDiskType = disk }, func(c *Cluster) DatabaseProxy {
			return newTestKindProxy(c, config.ConstProxySpider, func(b *Proxy) { *b = proxy(c, config.ConstProxySpider, "shardproxy1", "3308") })
		})
	}
	add("proxysql-sensor", func(c *config.Config) { c.MonitoringSystemResources = true }, func(c *Cluster) DatabaseProxy {
		return newTestKindProxy(c, config.ConstProxySqlproxy, func(b *Proxy) { *b = proxy(c, config.ConstProxySqlproxy, "proxysql1", "6033") })
	})
	add("proxysql-docker-private", func(c *config.Config) { c.ProvDockerDaemonPrivate = true }, func(c *Cluster) DatabaseProxy {
		return newTestKindProxy(c, config.ConstProxySqlproxy, func(b *Proxy) { *b = proxy(c, config.ConstProxySqlproxy, "proxysql1", "6033") })
	})
	return f
}

func renderGoldenProxyCases() []RenderGoldenCase {
	return RenderGoldenProxyCases(renderGoldenProxyFixtures())
}

// RenderGoldenProxyCases are the goldens of proxy fixtures: OpenSVC v3 and v2, Kubernetes.
func RenderGoldenProxyCases(fixtures map[string]func() (*Cluster, DatabaseProxy)) []RenderGoldenCase {
	cases := []RenderGoldenCase{}
	for _, name := range goldenSortedKeys(fixtures) {
		fixture := fixtures[name]
		cases = append(cases,
			RenderGoldenCase{"opensvc/proxy/" + name + ".v3.ini", func(t *testing.T) []byte {
				cl, p := fixture()
				return iniOrErr(cl.OpenSVCGetProxyTemplateV3("db1:3306,db2:3306", p))
			}},
			RenderGoldenCase{"opensvc/proxy/" + name + ".v2.json", func(t *testing.T) []byte {
				cl, p := fixture()
				return iniOrErr(cl.OpenSVCGetProxyTemplateV2("db1:3306,db2:3306", p))
			}},
			RenderGoldenCase{"kubernetes/proxy/" + name + ".yaml", func(t *testing.T) []byte {
				cl, p := fixture()
				var objs []interface{}
				if pvc := cl.k8sProxyPVC(p); pvc != nil {
					objs = append(objs, pvc)
				}
				dep, err := cl.k8sProxyDeployment(p)
				if err != nil {
					objs = append(objs, map[string]string{"deploymentError": err.Error()})
				} else {
					objs = append(objs, dep)
				}
				svc, err := cl.k8sProxyService(p)
				if err != nil {
					objs = append(objs, map[string]string{"serviceError": err.Error()})
				} else {
					objs = append(objs, svc)
				}
				return yamlGolden(objs...)
			}},
		)
	}
	return cases
}

// The app fixtures: flex and failover, a git clone, an S3 mount, variables, an engine app (a
// PostgreSQL server of the cluster, rendered from its app template).
func renderGoldenAppFixtures() map[string]func() (*Cluster, *App) {
	f := map[string]func() (*Cluster, *App){}
	base := func(edit func(c *config.Config), app func(a *config.AppConfig)) func() (*Cluster, *App) {
		return func() (*Cluster, *App) {
			cl := renderGoldenCluster(edit)
			a := &App{Id: "ap100", Name: "web", Host: "web.c1.svc.cluster", Port: "80", ServiceName: "c1/svc/web", Agent: "node1", ClusterGroup: cl,
				AppConfig: &config.AppConfig{ProvAppDockerImg: "nginx:1.27", ProvAppMem: "1024", ProvAppCpuCores: "2", ProvAppDisk: "10G",
					ProvAppHATopology: "flex", ProvAppAgents: "node1,node2", Deployment: config.NewDeploymentConfig()}}
			a.AppConfig.Deployment.Storages.Volumes = config.Volumes{{Name: "data", PoolName: "default", VolumeDir: "data", Size: "5G"}}
			if app != nil {
				app(a.AppConfig)
			}
			cl.Apps = []*App{a}
			return cl, a
		}
	}
	f["flex"] = base(nil, nil)
	f["flex-sensor"] = base(func(c *config.Config) { c.MonitoringSystemResources = true }, nil)
	f["failover"] = base(nil, func(a *config.AppConfig) { a.ProvAppHATopology = "failover" })
	f["variables"] = base(nil, func(a *config.AppConfig) {
		a.Deployment.Variables = config.VariableMaps{
			{Name: "APP_MODE", Type: config.VariableTypeEnv, Value: "prod"},
			{Name: "APP_TOKEN", Type: config.VariableTypeSecret, Value: "s3cr3t"},
			{Name: "APP_RELOAD_COMMAND", Type: config.VariableTypeEnv, Value: "kill -HUP 1"},
		}
	})
	f["git-clone"] = base(nil, func(a *config.AppConfig) {
		a.Deployment.Storages.GitClones = config.GitClones{{Name: "site", GitRepo: "https://git.example/site.git", GitBranch: "main", VolumeName: "data", VolumeDir: "html"}}
	})
	f["s3-mount"] = base(nil, func(a *config.AppConfig) {
		a.Deployment.Storages.S3Mounts = config.S3Mounts{{Name: "bucket", Endpoint: "http://s3.example:9000", Bucket: "b1", Region: "us-east-1",
			AccessKey: "AK", SecretKey: "SK", MountDir: "/mnt/s3", VolumeName: "data", VolumeDir: "s3"}}
	})
	f["postgresql-engine"] = func() (*Cluster, *App) {
		cl := renderGoldenCluster(nil)
		s := cl.Servers[0]
		s.Name, s.Host, s.Port, s.URL = "pg1", "pg1.c1.svc.cluster", "5432", "pg1.c1.svc.cluster:5432"
		a := &App{Id: "ap200", Name: "pg1", Host: "pg1.c1.svc.cluster", Port: "5432", ServiceName: "c1/svc/pg1", Agent: "node1", ClusterGroup: cl,
			AppConfig: &config.AppConfig{ProvAppDockerImg: "postgres:16.4", ProvAppMem: "1024", ProvAppCpuCores: "1", ProvAppDisk: "20G",
				ProvAppHATopology: "flex", ProvAppAgents: "node1", AppMonitorMode: AppMonitorModePostgres, Deployment: config.NewDeploymentConfig()}}
		a.AppConfig.Deployment.Storages.Volumes = config.Volumes{{Name: "pgdata", PoolName: "default", VolumeDir: "data", Size: "20G"}}
		cl.Apps = []*App{a}
		return cl, a
	}
	return f
}

func renderGoldenAppCases() []RenderGoldenCase {
	cases := []RenderGoldenCase{}
	fixtures := renderGoldenAppFixtures()
	for _, name := range goldenSortedKeys(fixtures) {
		fixture := fixtures[name]
		cases = append(cases,
			RenderGoldenCase{"opensvc/app/" + name + ".v3.ini", func(t *testing.T) []byte {
				cl, a := fixture()
				wireRecordingAgent(t, cl)
				return iniOrErr(cl.OpenSVCGetAppTemplateV3(a))
			}},
			RenderGoldenCase{"opensvc/app/" + name + ".v2.json", func(t *testing.T) []byte {
				cl, a := fixture()
				wireRecordingAgent(t, cl)
				return iniOrErr(cl.OpenSVCGetAppTemplateV2(a))
			}},
		)
	}
	return cases
}

func goldenSortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func renderGoldenCases() []RenderGoldenCase {
	cases := renderGoldenDatabaseCases()
	cases = append(cases, renderGoldenProxyCases()...)
	cases = append(cases, renderGoldenAppCases()...)
	cases = append(cases, renderGoldenActionCases()...)
	cases = append(cases, renderGoldenLayoutCases()...)
	cases = append(cases, RenderGoldenExternalCases...)
	return cases
}

// TestOrchestratorRenderGolden: every backend renders, for every fixture, the bytes recorded
// on develop before the move (SERVICE_DESCRIPTION.md section 5).
func TestOrchestratorRenderGolden(t *testing.T) {
	prev := xtrabackupHelperCheck
	xtrabackupHelperCheck = func(_ ctxT, _ string) error { return nil }
	defer func() { xtrabackupHelperCheck = prev }()

	seen := map[string]bool{}
	for _, tc := range renderGoldenCases() {
		tc := tc
		if seen[tc.Name] {
			t.Fatalf("duplicate golden %s", tc.Name)
		}
		seen[tc.Name] = true
		t.Run(tc.Name, func(t *testing.T) {
			got := tc.Render(t)
			path := filepath.Join(renderGoldenDir, tc.Name)
			if *updateRenderGolden {
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, got, 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("no golden %s: %v", path, err)
			}
			if !bytes.Equal(want, got) {
				t.Errorf("%s differs from its golden:\n--- want\n%s\n--- got\n%s", tc.Name, want, got)
			}
		})
	}
	if !*updateRenderGolden {
		// a golden without its case: a fixture was dropped
		_ = filepath.Walk(renderGoldenDir, func(p string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() || filepath.Base(p) == "README" {
				return nil
			}
			rel, _ := filepath.Rel(renderGoldenDir, p)
			if !seen[filepath.ToSlash(rel)] {
				t.Errorf("golden %s has no case", rel)
			}
			return nil
		})
	}
}

// The paths of every service on every backend (SERVICE_DESCRIPTION.md section 8, the service
// root): the database's datadir, confdir, basedir, binary, socket and client basedir, the
// proxy's and the app's data and configuration directories and bind addresses (the
// configurator's paths, left as they are by the move). A SlapOS partition and a localhost
// datadir are part of the fixture.
func renderGoldenLayoutCases() []RenderGoldenCase {
	cases := []RenderGoldenCase{}
	for _, orch := range []string{config.ConstOrchestratorOpenSVC, config.ConstOrchestratorKubernetes, config.ConstOrchestratorOnPremise,
		config.ConstOrchestratorLocalhost, config.ConstOrchestratorSlapOS} {
		orch := orch
		cases = append(cases, RenderGoldenCase{"layout/" + orch + ".json", func(t *testing.T) []byte {
			cl := renderGoldenCluster(func(c *config.Config) {
				c.ProvOrchestrator = orch
				c.ProvDBBinaryBasedir = "/usr/local/mysql/bin"
				c.ProvDBClientBasedir = "/usr/local/mysql/client"
				c.WorkingDir = "/var/lib/replication-manager"
			})
			s := cl.Servers[1]
			s.Datadir = "/var/lib/replication-manager/c1/db2.c1.svc.cluster_3306"
			s.SlapOSDatadir = "/srv/slapgrid/slappart7/srv/runner/instance/slappart2"
			s.SensitiveVariables = config.NewStringsMap()
			p := newTestKindProxy(cl, config.ConstProxySqlproxy, func(b *Proxy) {
				*b = Proxy{ClusterGroup: cl, Type: config.ConstProxySqlproxy, Name: "proxysql1", Host: "proxysql1.c1.svc.cluster",
					Port: "6033", Id: "pxproxysql1", Datadir: "/var/lib/replication-manager/c1/proxysql1_6033",
					SlapOSDatadir: "/srv/slapgrid/slappart7/srv/runner/instance/slappart3"}
			})
			cl.Proxies = []DatabaseProxy{p}
			a := &App{Id: "ap100", Name: "web", Type: "nginx", Host: "web.c1.svc.cluster", Port: "80", ClusterGroup: cl,
				SlapOSDatadir: "/srv/slapgrid/slappart7/srv/runner/instance/slappart4",
				AppConfig:     &config.AppConfig{ProvAppDockerImg: "nginx:1.27", Deployment: config.NewDeploymentConfig()}}
			out := map[string]interface{}{
				"database": map[string]string{
					"datadir":       s.GetDatabaseDatadir(),
					"confdir":       s.GetDatabaseConfdir(),
					"basedir":       s.GetDatabaseBasedir(),
					"binary":        s.GetDatabaseBinary(),
					"socket":        s.GetDatabaseSocket(),
					"clientBasedir": s.GetDatabaseClientBasedir(),
					"bindAddress":   s.GetBindAddress(),
				},
				"databaseLayout": cl.Orchestrator().Layout(s),
				"proxy": map[string]string{
					"datadir":     p.GetConfigDatadir(),
					"confdir":     p.GetConfigConfigdir(),
					"bindAddress": p.GetBindAddress(),
				},
				"proxyLayout": cl.Orchestrator().ProxyLayout(p),
				"app": map[string]string{
					"datadir":     a.GetConfigDatadir(),
					"confdir":     a.GetConfigConfigdir(),
					"bindAddress": a.GetBindAddress(),
				},
			}
			return jsonGolden(out)
		}})
	}
	return cases
}
