package cluster

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/anmitsu/go-shlex"
	"github.com/signal18/replication-manager/cluster/configurator"
	"github.com/signal18/replication-manager/config"
	k8sbackend "github.com/signal18/replication-manager/plugins/orchestrators/kubernetes"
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

// k8sAppFixture is an app for the Kubernetes builders: its variables come resolved, as the
// builders get them.
type k8sAppFixture struct {
	cluster *Cluster
	app     *App
	values  k8sbackend.AppValues
}

func (f k8sAppFixture) objects() (*k8sbackend.AppObjects, error) {
	return f.cluster.k8sBackend().AppObjects(f.cluster.describeApp(f.app), f.values)
}

func newK8sAppFixture(name, port string, appcnf *config.AppConfig, values k8sbackend.AppValues) k8sAppFixture {
	cl := renderGoldenCluster(func(c *config.Config) {
		c.ProvAppDockerRuntime = config.ConstAppDockerRuntimeSandbox // on every app that is not stateful
		c.MonitoringSystemResources = true                           // no sensor on Kubernetes
	})
	appcnf.ProvAppMem, appcnf.ProvAppCpuCores, appcnf.ProvAppDisk = "512", "0.5", "10"
	appcnf.ProvAppHATopology = "failover"
	a := &App{Id: "ap300", Name: name, Host: name + ".c1.svc.cluster", Port: port, ServiceName: "c1/svc/" + name, ClusterGroup: cl, AppConfig: appcnf}
	cl.Apps = []*App{a}
	return k8sAppFixture{cluster: cl, app: a, values: values}
}

// The Kubernetes app fixtures, from the values of the catalogue's templates.
func renderGoldenK8sAppFixtures() map[string]func() k8sAppFixture {
	path := func(srctype config.SourceType, src, volume, srcpath, dockerpath string) *config.PathMapping {
		return &config.PathMapping{SourceType: srctype, SourceName: src, VolumeName: volume, SourcePath: srcpath, DockerPath: dockerpath}
	}
	f := map[string]func() k8sAppFixture{}
	// its command has every form of $: the one of the catalogue's main branch (36e36575); the default
	// branch, release/4.0.1, has replaced it by the configurator's file and has no $
	f["valkey"] = func() k8sAppFixture {
		dep := config.NewDeploymentConfig()
		dep.Storages.Volumes = config.Volumes{{Name: "valkey-data", PoolName: "drbd", VolumeDir: "data"}}
		dep.Paths = config.PathMaps{path(config.SourceVolume, "valkey-data", "valkey-data", "data/", "/data")}
		return newK8sAppFixture("valkey", "6379", &config.AppConfig{ProvAppDockerImg: "valkey/valkey:8", AppStateful: true, AppMonitorMode: "redis",
			ProvAppDockerCmd: `sh -c 'l=$(cat /sys/fs/cgroup/memory.max 2>/dev/null || cat /sys/fs/cgroup/memory/memory.limit_in_bytes 2>/dev/null); ` +
				`case x$l in x|xmax|x*[!0-9]*|x????????????????*) l=0;; esac; m=; ` +
				`[ $l -gt 0 ] && m="--maxmemory $((l/100*70)) --maxmemory-policy allkeys-lru"; ` +
				`exec docker-entrypoint.sh valkey-server --appendonly yes --dir /data $m'`,
			Deployment: dep}, k8sbackend.AppValues{})
	}
	f["wordpress"] = func() k8sAppFixture {
		dep := config.NewDeploymentConfig()
		dep.Storages.Volumes = config.Volumes{{Name: "wordpress-data", PoolName: "drbd", VolumeDir: "data"}}
		dep.Paths = config.PathMaps{path(config.SourceVolume, "wordpress-data", "wordpress-data", "html/", "/var/www/html")}
		dep.Routes = config.Routes{{CName: "wordpress.example", Port: "80", Protocol: "https", Primary: true}}
		return newK8sAppFixture("wordpress", "80", &config.AppConfig{ProvAppDockerImg: "wordpress:apache", Deployment: dep}, k8sbackend.AppValues{
			Config: map[string]string{"WORDPRESS_DB_HOST": "haproxy1:3306", "WORDPRESS_DB_NAME": "wordpress", "WORDPRESS_DB_USER": "wordpress",
				"WORDPRESS_CONFIG_EXTRA": `if (isset($_SERVER['HTTP_X_FORWARDED_PROTO']) && $_SERVER['HTTP_X_FORWARDED_PROTO'] === 'https') { $_SERVER['HTTPS'] = 'on'; }`},
			Secret: map[string]string{"WORDPRESS_DB_PASSWORD": "fixture-db-password"},
		})
	}
	// the site from a private repository, as the template's comment describes it
	f["grav"] = func() k8sAppFixture {
		dep := config.NewDeploymentConfig()
		dep.Storages.Volumes = config.Volumes{{Name: "grav-data", PoolName: "drbd", VolumeDir: "data", Size: "5", User: "1000", Group: "1000", DirPerm: "0750"}}
		dep.Storages.GitClones = config.GitClones{{Name: "site", GitRepo: "https://git.example/org/site.git", GitBranch: "main",
			GitUser: "deploy", GitPass: "fixture-git-password", VolumeName: "grav-data", VolumeDir: "data/site"}}
		dep.Paths = config.PathMaps{
			path(config.SourceVolume, "grav-data", "grav-data", "config/www/user/config/security-private.php", "/config/www/user/config/security-private.php"),
			path(config.SourceVolume, "grav-data", "grav-data", "config/www/user/accounts/", "/config/www/user/accounts"),
			path(config.SourceGit, "site", "grav-data", "data/site/", "/config/www/user"),
			path(config.SourceVolume, "grav-data", "grav-data", "config/", "/config"),
		}
		dep.Routes = config.Routes{{CName: "grav.example", Port: "80", Protocol: "https", Primary: true}}
		return newK8sAppFixture("grav", "80", &config.AppConfig{ProvAppDockerImg: "lscr.io/linuxserver/grav:latest", Deployment: dep}, k8sbackend.AppValues{
			Config: map[string]string{"PUID": "1000", "PGID": "1000", "TZ": "UTC",
				"GIT_SITE_REPO": "git.example/org/site.git", "GIT_SITE_BRANCH": "main", "GIT_SITE_USER": "deploy"},
			Secret: map[string]string{"GIT_SITE_PASS": "fixture-git-password"},
		})
	}
	// a server of the cluster: the database plan, not its own
	f["postgresql"] = func() k8sAppFixture {
		dep := config.NewDeploymentConfig()
		dep.Storages.Volumes = config.Volumes{{Name: "postgres-data", PoolName: "drbd", VolumeDir: "data"}}
		dep.Paths = config.PathMaps{path(config.SourceVolume, "postgres-data", "postgres-data", "data/", "/var/lib/postgresql/data")}
		fx := newK8sAppFixture("postgres", "5432", &config.AppConfig{ProvAppDockerImg: "postgres:17", AppStateful: true, AppMonitorMode: AppMonitorModePostgres,
			ProvAppDockerCmd: `bash -c "printenv APP_START_SCRIPT > /tmp/app_start && exec bash /tmp/app_start"`, Deployment: dep},
			k8sbackend.AppValues{
				Config: map[string]string{"PGDATA": "/var/lib/postgresql/data/pgdata", "APP_START_SCRIPT": "exec docker-entrypoint.sh postgres\n"},
				Secret: map[string]string{"POSTGRES_PASSWORD": "fixture-superuser-password"},
			})
		s := fx.cluster.Servers[0]
		s.Name, s.Host, s.Port, s.URL = fx.app.Name, fx.app.Host, fx.app.Port, fx.app.Host+":"+fx.app.Port
		return fx
	}
	return f
}

func renderGoldenK8sAppCases() []RenderGoldenCase {
	cases := []RenderGoldenCase{}
	fixtures := renderGoldenK8sAppFixtures()
	for _, name := range goldenSortedKeys(fixtures) {
		fixture := fixtures[name]
		cases = append(cases, RenderGoldenCase{"kubernetes/app/" + name + ".yaml", func(t *testing.T) []byte {
			o, err := fixture().objects()
			if err != nil {
				return iniOrErr(nil, err)
			}
			objs := []interface{}{o.ConfigMap, o.Secret}
			for _, pvc := range o.PVCs {
				objs = append(objs, pvc)
			}
			objs = append(objs, o.Service)
			if o.StatefulSet != nil {
				objs = append(objs, o.StatefulSet)
			}
			if o.Deployment != nil {
				objs = append(objs, o.Deployment)
			}
			fx := fixture()
			if ingress, err := k8sbackend.AppIngress(fx.cluster.describeApp(fx.app)); err != nil {
				return iniOrErr(nil, err)
			} else if ingress != nil {
				objs = append(objs, ingress)
			}
			return yamlGolden(objs...)
		}})
	}
	return cases
}

// The settings no template of the goldens has: the IPv6 forward is a second container with its
// script unchanged for the shell, the database credentials come from the cluster's Secret, a route
// adds its port to the Service, and a path outside its volume is not mounted.
func TestK8SAppOptionalSettings(t *testing.T) {
	fx := renderGoldenK8sAppFixtures()["wordpress"]()
	fx.cluster.Conf.ProvAppIPv6Forward = true
	appcnf := fx.app.AppConfig
	appcnf.AppIPv6ForwardPorts = "80"
	appcnf.ProvAppDbCredentials = true
	appcnf.Deployment.Routes = append(appcnf.Deployment.Routes, config.Route{CName: "wordpress.example", Mode: "port", Port: "9000:9001"})
	appcnf.Deployment.Paths = append(appcnf.Deployment.Paths, &config.PathMapping{VolumeName: "wordpress-data", SourcePath: "../other", DockerPath: "/other"})
	appcnf.Deployment.Storages.GitClones = config.GitClones{{Name: "site", GitRepo: "git.example/site.git", GitBranch: "main", VolumeName: "wordpress-data", VolumeDir: "site"}}
	o, err := fx.objects()
	if err != nil {
		t.Fatal(err)
	}
	containers := o.Deployment.Spec.Template.Spec.Containers
	if len(containers) != 2 || containers[1].Image != k8sbackend.AppIPv6ForwardImage {
		t.Fatalf("containers %+v, want the app and the IPv6 forward", containers)
	}
	if got, want := k8sExpandedArgs(containers[1].Args)[1], appIPv6ForwardScript([]string{"80"}); got != want {
		t.Errorf("IPv6 forward script\n%s\nwant\n%s", got, want)
	}
	if env := containers[0].Env; len(env) != 1 || env[0].Name != "MYSQL_ROOT_PASSWORD" || env[0].ValueFrom.SecretKeyRef.Name != k8sbackend.ClusterSecretName("c1") {
		t.Errorf("app environment %+v, want the cluster's root password", env)
	}
	// OpenSVC gives the clone the environment of the app, the database credentials included
	section := fx.cluster.OpenSVCGetAppGitInitContainerSection(fx.app, appcnf.Deployment.Storages.GitClones[0])
	if section["configs_environment"] != "wordpress/*" || section["secrets_environment"] != "wordpress/* env/MYSQL_ROOT_PASSWORD" {
		t.Errorf("the clone's environment on OpenSVC changed: %v", section)
	}
	if clone := o.Deployment.Spec.Template.Spec.InitContainers[1]; !reflect.DeepEqual(clone.Env, containers[0].Env) || !reflect.DeepEqual(clone.EnvFrom, containers[0].EnvFrom) {
		t.Errorf("clone environment %+v %+v, want the app's", clone.EnvFrom, clone.Env)
	}
	if ports := o.Service.Spec.Ports; len(ports) != 2 || ports[0].Port != 80 || ports[1].Port != 9001 {
		t.Errorf("service ports %+v, want 80 and 9001", ports)
	}
	if mounts := containers[0].VolumeMounts; len(mounts) != 1 || mounts[0].MountPath != "/var/www/html" {
		t.Errorf("mounts %+v, want /var/www/html only", mounts)
	}
}

// k8sExpandedArgs is what the container receives: no $(NAME) is left to replace, $$ is one $.
func k8sExpandedArgs(args []string) []string {
	var out []string
	for _, arg := range args {
		out = append(out, strings.ReplaceAll(arg, "$$", "$"))
	}
	return out
}

func TestK8SAppS3MountRefused(t *testing.T) {
	fx := renderGoldenK8sAppFixtures()["wordpress"]()
	fx.app.AppConfig.Deployment.Storages.S3Mounts = config.S3Mounts{{Name: "uploads", Endpoint: "http://s3.example:9000", VolumeName: "wordpress-data"}}
	if o, err := fx.objects(); err == nil || o != nil || !strings.Contains(err.Error(), "S3 mount uploads") {
		t.Fatalf("objects %v, error %v, want a refusal that names the mount", o, err)
	}
}

func TestK8SAppPlanNotANumberRefused(t *testing.T) {
	for _, edit := range []func(a *config.AppConfig){
		func(a *config.AppConfig) { a.ProvAppMem = "a lot" },
		func(a *config.AppConfig) { a.ProvAppCpuCores = "all" },
	} {
		fx := renderGoldenK8sAppFixtures()["wordpress"]()
		edit(fx.app.AppConfig)
		if o, err := fx.objects(); err == nil || o != nil {
			t.Errorf("objects %v, error %v, want a refusal, never an app without limits", o, err)
		}
	}
}

// The init container creates the directories the volume section of the same volume names on OpenSVC,
// no other and no file. At every start they get the volume's owner and mode, as its root does, and
// so do the missing directories above them; without a mode the root keeps its own.
func TestK8SAppDirectoriesAsOnOpenSVC(t *testing.T) {
	fx := renderGoldenK8sAppFixtures()["grav"]()
	dep := fx.app.AppConfig.Deployment
	vol := dep.Storages.Volumes[0]
	uid, gid := fmt.Sprint(os.Getuid()), fmt.Sprint(os.Getgid())
	prepare := func() ([]string, string) {
		o, err := fx.objects()
		if err != nil {
			t.Fatal(err)
		}
		init := o.Deployment.Spec.Template.Spec.InitContainers[0]
		return k8sExpandedArgs(init.Args), init.VolumeMounts[0].MountPath
	}
	vol.User, vol.Group = uid, gid
	args, volume := prepare()
	root := t.TempDir()
	for i := range args {
		args[i] = strings.Replace(args[i], volume, root, 1)
	}
	named := map[string]bool{root: true}
	for _, directory := range strings.Fields(openSVCAppVolumeSection(vol, dep.Paths.GetVolumeDirs(), false)["directories"]) {
		named[filepath.Join(root, directory)] = true
	}
	for start := 1; start <= 2; start++ {
		if out, err := exec.Command("/bin/sh", args...).CombinedOutput(); err != nil {
			t.Fatalf("start %d: %v: %s", start, err, out)
		}
		found := 0
		err := filepath.WalkDir(root, func(p string, _ os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			above := false
			for directory := range named {
				above = above || strings.HasPrefix(directory+"/", p+"/")
			}
			if st, err := os.Stat(p); err != nil || st.Mode() != os.ModeDir|0o750 || !above {
				t.Errorf("start %d: %s: %v, %v, want only directories OpenSVC creates, of mode 0750", start, p, st, err)
			}
			if named[p] {
				found++
				return os.Chmod(p, 0o700)
			}
			return nil
		})
		if err != nil || found != len(named) {
			t.Fatalf("start %d: %d directories of %d, %v", start, found, len(named), err)
		}
	}

	vol.Group, vol.DirPerm = "", ""
	args, _ = prepare()
	if got := strings.Join(args[3:9], " "); got != uid+"  "+volume+" "+uid+":0 0755 "+volume+"/config" {
		t.Errorf("a volume with a user alone: %q", got)
	}
}

// The password of a private clone is in the app's Secret only. The clone script, run by a real
// shell with a git that asks its credential helper, puts it on no command line and in no output,
// answers get alone, and evaluates no value. A clone without a user answers "git".
func TestK8SAppGitPasswordOnlyInSecret(t *testing.T) {
	fx := renderGoldenK8sAppFixtures()["grav"]()
	o, err := fx.objects()
	if err != nil {
		t.Fatal(err)
	}
	const password = "fixture-git-password"
	if o.Secret.StringData["GIT_SITE_PASS"] != password {
		t.Fatal("the password is not in the Secret")
	}
	if strings.Contains(string(yamlGolden(o.ConfigMap, o.Service, o.Deployment)), password) {
		t.Fatal("the password is outside the Secret")
	}

	dir := t.TempDir()
	marker := dir + "/evaluated"
	if err := os.WriteFile(dir+"/git", []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$OUT/args\"\n"+
		"for operation in get store erase; do echo \"$operation:\"; sh -c \"${2#credential.helper=!} $operation\"; done > \"$OUT/answers\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	clone := o.Deployment.Spec.Template.Spec.InitContainers[1]
	args := k8sExpandedArgs(clone.Args)
	args[len(args)-1] = dir + "/clone" // /bootstrap/data/site in the container
	hostile := `p"w'\n; touch ` + marker + ` $(touch ` + marker + ")`touch " + marker + "`"
	for user, name := range map[string]string{"deploy": "deploy", "": "git"} {
		cmd := exec.Command(clone.Command[0], args...)
		cmd.Env = []string{"PATH=" + dir + ":/usr/bin:/bin", "TMPDIR=" + dir, "OUT=" + dir,
			"GIT_SITE_REPO=git.example/org/site.git", "GIT_SITE_BRANCH=main", "GIT_SITE_USER=" + user, "GIT_SITE_PASS=" + hostile}
		out, err := cmd.CombinedOutput()
		if err != nil || len(out) > 0 {
			t.Fatalf("%v: %s", err, out)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Fatal("a value was evaluated by the shell")
		}
		given, err := os.ReadFile(dir + "/args")
		if err != nil {
			t.Fatal(err)
		}
		if got := string(given); strings.Contains(got, hostile) || !strings.HasPrefix(got, "-c\ncredential.helper=!") ||
			!strings.HasSuffix(got, "\nclone\n-b\nmain\n--\nhttps://git.example/org/site.git\n"+dir+"/clone\n") {
			t.Errorf("git is given\n%s", got)
		}
		want := "get:\nusername=" + name + "\npassword=" + hostile + "\nstore:\nerase:\n"
		if got, err := os.ReadFile(dir + "/answers"); err != nil || string(got) != want {
			t.Errorf("the helper answers\n%s\n%v, want\n%s", got, err, want)
		}
	}
}

// The clone does what the clone of OpenSVC does, both commands run by a real shell on the same
// directory: git gets the same arguments, what the directory held is replaced, and after a clone
// that fails it is empty. The app starts all the same: OpenSVC marks the clone optional.
func TestK8SAppGitCloneAsOnOpenSVC(t *testing.T) {
	fx := renderGoldenK8sAppFixtures()["grav"]()
	gc := fx.app.AppConfig.Deployment.Storages.GitClones[0]
	gc.GitUser, gc.GitPass = "", "" // the password alone is given another way; one still stored is not used
	o, err := fx.objects()
	if err != nil {
		t.Fatal(err)
	}
	clone := o.Deployment.Spec.Template.Spec.InitContainers[1]
	section := fx.cluster.OpenSVCGetAppGitInitContainerSection(fx.app, gc)
	openSVC, err := shlex.Split(section["command"], true)
	if err != nil {
		t.Fatal(err)
	}
	if section["optional"] != "true" || section["start_timeout"] != "300s" || section["image"] != clone.Image {
		t.Fatalf("the clone of OpenSVC changed: %v", section)
	}
	for _, c := range []struct{ name, git, want string }{
		{"a clone", "echo cloned > \"$dir/page\"", "page"},
		{"a clone that fails", "exit 128", ""},
	} {
		var results []string
		for _, args := range [][]string{openSVC, k8sExpandedArgs(clone.Args)} {
			dir := t.TempDir()
			target := dir + "/data/site"
			if err := os.MkdirAll(target+"/held", 0o755); err != nil {
				t.Fatal(err)
			}
			script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$OUT/args\"\nfor dir; do :; done\n" + c.git + "\n"
			if err := os.WriteFile(dir+"/git", []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			args[len(args)-1] = target
			cmd := exec.Command("/bin/sh", args...)
			cmd.Env = []string{"PATH=" + dir + ":/usr/bin:/bin", "TMPDIR=" + dir, "OUT=" + dir,
				"GIT_SITE_REPO=git.example/org/site.git", "GIT_SITE_BRANCH=main",
				"GIT_SITE_USER=former", "GIT_SITE_PASS=former"}
			out, err := cmd.CombinedOutput()
			if len(results) == 1 && err != nil {
				t.Errorf("%s: %v: %s, want the app to start", c.name, err, out)
			}
			got, err := os.ReadFile(dir + "/args")
			if err != nil {
				t.Fatal(err)
			}
			entries, err := os.ReadDir(target)
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, entry := range entries {
				names = append(names, entry.Name())
			}
			if held := strings.Join(names, " "); held != c.want {
				t.Errorf("%s: the directory holds %q, want %q", c.name, held, c.want)
			}
			results = append(results, strings.ReplaceAll(string(got), dir, ""))
		}
		if results[0] != results[1] {
			t.Errorf("%s: git is given\n%s\nwant, as on OpenSVC,\n%s", c.name, results[1], results[0])
		}
	}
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
	cases = append(cases, renderGoldenK8sAppCases()...)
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
