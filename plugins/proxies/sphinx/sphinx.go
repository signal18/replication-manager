// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//
//	Stephane Varoqui  <svaroqui@gmail.com>
//
// This source code is licensed under the GNU General Public License, version 3.
// Redistribution/Reuse of this code is permitted under the GNU v3 license, as
// an additional term, ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integral text.

// Package sphinx is the SphinxSearch / Manticore proxy (sphinx, sphinx-servers): an
// implementation of cluster.DatabaseProxy under plugins/proxies, registered at init
// (plugins/proxies).
package sphinx

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/orchestrators"
	"github.com/signal18/replication-manager/plugins/proxies"
	"github.com/signal18/replication-manager/router/sphinx"
	"github.com/signal18/replication-manager/utils/misc"
	"github.com/signal18/replication-manager/utils/state"
	"github.com/spf13/pflag"
)

func init() {
	proxies.RegisterKind(proxies.Kind{
		Type: config.ConstProxySphinx,
		New: func(placement int, cluster proxies.Cluster, host string) proxies.DatabaseProxy {
			return NewSphinxProxy(placement, cluster, host)
		},
		Empty: func() proxies.DatabaseProxy { return new(SphinxProxy) },
	})
}

// compile-time: the capabilities Sphinx declares (cluster/prx_capability.go)
var (
	_ proxies.DatabaseProxy      = (*SphinxProxy)(nil)
	_ proxies.ContainerProxy     = (*SphinxProxy)(nil)
	_ proxies.ScheduledTaskProxy = (*SphinxProxy)(nil)
	_ proxies.TemplatedProxy     = (*SphinxProxy)(nil)
)

type SphinxProxy struct {
	proxies.Proxy
}

func NewSphinxProxy(placement int, cluster proxies.Cluster, proxyHost string) *SphinxProxy {
	conf := cluster.GetConf()
	prx := new(SphinxProxy)
	prx.SetPlacement(placement, conf.ProvProxAgents, conf.SlapOSSphinxPartitions, conf.SphinxHostsIPV6, conf.SphinxJanitorWeights)
	prx.Type = config.ConstProxySphinx

	prx.Port = conf.SphinxQLPort
	prx.User = ""
	prx.Pass = ""
	prx.ReadPort, _ = strconv.Atoi(prx.GetPort())
	prx.WritePort, _ = strconv.Atoi(prx.GetPort())
	prx.ReadWritePort, _ = strconv.Atoi(prx.GetPort())
	prx.Name = proxyHost
	prx.Host = proxyHost
	if conf.ProvNetCNI {
		prx.Host = prx.Host + "." + cluster.GetName() + ".svc." + conf.ProvOrchestratorCluster
	}

	return prx
}

func (proxy *SphinxProxy) AddFlags(flags *pflag.FlagSet, conf *config.Config) {
	flags.BoolVar(&conf.SphinxOn, "sphinx", false, "Turn on SphinxSearch detection")
	flags.BoolVar(&conf.SphinxDebug, "sphinx-debug", true, "Turn on SphinxSearch detection Debug")
	flags.IntVar(&conf.SphinxLogLevel, "log-level-sphinx", 1, "Set Log Level for SphinxSearch")
	flags.StringVar(&conf.SphinxHosts, "sphinx-servers", "127.0.0.1", "SphinxSearch hosts")
	flags.StringVar(&conf.SphinxJanitorWeights, "sphinx-janitor-weights", "100", "Weight of each Sphinx host inside janitor proxy")
	flags.StringVar(&conf.SphinxPort, "sphinx-port", "9312", "SphinxSearch API port")
	flags.StringVar(&conf.SphinxQLPort, "sphinx-sql-port", "9306", "SphinxSearch SQL port")
	if runtime.GOOS == "linux" {
		flags.StringVar(&conf.SphinxConfig, "sphinx-config", "/usr/share/replication-manager/shinx/sphinx.conf", "Path to sphinx config")
	}
	if runtime.GOOS == "darwin" {
		flags.StringVar(&conf.SphinxConfig, "sphinx-config", "/opt/replication-manager/share/sphinx/sphinx.conf", "Path to sphinx config")
	}
	flags.StringVar(&conf.SphinxHostsIPV6, "sphinx-servers-ipv6", "", "ipv6 bind address ")
}

func (proxy *SphinxProxy) Connect() (sphinx.SphinxSQL, error) {
	sphinx := sphinx.SphinxSQL{
		User:     proxy.User,
		Password: proxy.Pass,
		Host:     proxy.Host,
		Port:     proxy.Port,
	}

	if err := sphinx.Connect(); err != nil {
		return sphinx, err
	}
	return sphinx, nil
}

func (proxy *SphinxProxy) Init() {
	cluster := proxy.ClusterGroup

	if !cluster.GetConf().SphinxOn {
		return
	}

	sphinx, err := proxy.Connect()
	if err != nil {
		cluster.SetState("ERR00058", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(config.ClusterError["ERR00058"], err), ErrFrom: "MON"})
		return
	}
	defer sphinx.Connection.Close()

}

func (proxy *SphinxProxy) BackendsStateChange() {
}

func (proxy *SphinxProxy) Refresh() error {
	cluster := proxy.ClusterGroup
	if !cluster.GetConf().SphinxOn {
		return nil
	}

	sphinx, err := proxy.Connect()
	if err != nil {
		cluster.SetState("ERR00058", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(config.ClusterError["ERR00058"], err), ErrFrom: "MON"})
		return err
	}
	defer sphinx.Connection.Close()
	proxy.SetVersion(sphinx.GetVersion())

	proxy.BackendsWrite = nil
	proxy.BackendsRead = nil

	status, err := sphinx.GetStatus()
	var bke = proxies.Backend{
		Host:           cluster.GetConf().ProvProxRouteAddr,
		Port:           cluster.GetConf().ProvProxRoutePort,
		Status:         "UP",
		PrxName:        "",
		PrxStatus:      "UP",
		PrxConnections: status["CONNECTIONS"],
		PrxByteIn:      "0",
		PrxByteOut:     "0",
		PrxLatency:     status["AVG_QUERY_WALL"],
	}
	if err == nil {
		proxy.BackendsWrite = append(proxy.BackendsRead, bke)
	}
	return nil
}

func (proxy *SphinxProxy) SetMaintenance(s proxies.Server) {
}

func (proxy *SphinxProxy) CertificatesReload() error {
	return nil
}

// GetProxyConfig is the proxy's configuration tarball; with the official Manticore image, its
// manticore.conf (manticoreConf: searchd's ports, and the plain index of prov-sphinx-index-query on
// the cluster's master) is written into it, in place of the 2016 image's moduleset files.
func (proxy *SphinxProxy) GetProxyConfig() error {
	if err := proxy.Proxy.GetProxyConfig(); err != nil {
		return err
	}
	cluster := proxy.ClusterGroup
	l := sphinxLayoutOf(cluster.GetConf().ProvSphinxImg)
	if !l.manticore {
		return nil
	}
	host, port := "", ""
	if m := cluster.GetProxyMaster(); m != nil {
		host, port = m.Host, m.Port
	}
	conf := manticoreConf(cluster.GetConf().ProvSphinxIndexName, cluster.GetConf().ProvSphinxIndexQuery, host, port, cluster.GetDbUser(), cluster.GetDbPass(), proxy.GetPort(), cluster.GetConf().SphinxPort)
	dir := filepath.Join(proxy.Datadir, "init", l.confSub)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "manticore.conf"), []byte(conf), 0640); err != nil {
		return err
	}
	return cluster.GetConfigurator().TarGz(proxy.Datadir+"/config.tar.gz", proxy.Datadir+"/init")
}

// sphinxLayout is where a Sphinx image keeps its configuration, data and logs, and how it starts:
// the 2016 leodido/sphinxsearch image (indexall.sh, its configuration from the proxy moduleset), or
// the official Manticore image (its configuration manticore.conf written by replication-manager,
// writeManticoreConf; the indexer builds the index, then searchd runs in the foreground).
type sphinxLayout struct {
	manticore                   bool
	confDir, dataDirs, logDir   []string
	entrypoint, command         string
	confSub, dataSub, logSubDir string
}

func sphinxLayoutOf(image string) sphinxLayout {
	if isManticoreImage(image) {
		return sphinxLayout{manticore: true, confDir: []string{"/etc/manticoresearch"}, dataDirs: []string{"/var/lib/manticore"}, logDir: []string{"/var/log/manticore"},
			entrypoint: "/bin/sh", command: `-c "indexer --all --config /etc/manticoresearch/manticore.conf; exec searchd --nodetach --config /etc/manticoresearch/manticore.conf"`,
			confSub: "etc/manticoresearch", dataSub: "data", logSubDir: "log"}
	}
	return sphinxLayout{confDir: []string{"/usr/local/etc"}, dataDirs: []string{"/var/lib/sphinx", "/var/idx/sphinx"}, logDir: []string{"/var/log/sphinx"},
		command: "indexall.sh", confSub: "etc/sphinx", dataSub: "data", logSubDir: "log"}
}

// isManticoreImage: the official Manticore image (manticoresearch/manticore, any registry).
func isManticoreImage(image string) bool {
	return strings.Contains(misc.DockerImageRepository(image), "manticoresearch/manticore")
}

func (l sphinxLayout) binds(base string) []string {
	out := []string{"/etc/localtime:/etc/localtime:ro", base + "/" + l.confSub + ":" + l.confDir[0] + ":rw"}
	for _, d := range l.dataDirs {
		out = append(out, base+"/"+l.dataSub+":"+d+":rw")
	}
	return append(out, base+"/"+l.logSubDir+":"+l.logDir[0]+":rw")
}

func (l sphinxLayout) mounts(base string) string { return strings.Join(l.binds(base), " ") }

func (l sphinxLayout) runArgs(base string) string {
	var out []string
	for _, b := range l.binds(base) {
		out = append(out, "-v "+b)
	}
	return strings.Join(out, " ")
}

// manticoreConf is the configuration of the official Manticore image: searchd on the SphinxQL port
// (mysql41, the proxy's port) and the API port 9312 (SphinxSE), and, when prov-sphinx-index-query
// is set, one plain index of that query on the cluster's master, built by the indexer at start.
func manticoreConf(indexName, query, host, port, user, pass, sqlPort, apiPort string) string {
	var b strings.Builder
	if strings.TrimSpace(query) != "" {
		fmt.Fprintf(&b, "source %s_src\n{\n\ttype = mysql\n\tsql_host = %s\n\tsql_port = %s\n\tsql_user = %s\n\tsql_pass = %s\n\tsql_query = %s\n}\n\n", indexName, host, port, user, pass, strings.ReplaceAll(strings.TrimSpace(query), "\n", " "))
		fmt.Fprintf(&b, "index %s\n{\n\tsource = %s_src\n\tpath = /var/lib/manticore/%s\n}\n\n", indexName, indexName, indexName)
	}
	fmt.Fprintf(&b, "searchd\n{\n\tlisten = %s:mysql41\n\tlisten = %s\n\tlog = /var/log/manticore/searchd.log\n\tquery_log = /var/log/manticore/query.log\n\tpid_file = /var/run/manticore/searchd.pid\n\tbinlog_path = /var/lib/manticore\n}\n", sqlPort, apiPort)
	return b.String()
}

// ProxyContainer: the Sphinx or Manticore image (sphinxLayoutOf), kept when it stops (its
// indexes), its configuration, data and logs from the service's pod directory in both layouts.
func (proxy *SphinxProxy) ProxyContainer() orchestrators.ProxyContainer {
	l := sphinxLayoutOf(proxy.ClusterGroup.GetConf().ProvSphinxImg)
	binds := []orchestrators.ProxyBind{{Root: orchestrators.BindHost, Path: "/etc/localtime", Target: "/etc/localtime", Mode: "ro"}, {Root: orchestrators.BindPod, Path: l.confSub, Target: l.confDir[0], Mode: "rw"}}
	for _, d := range l.dataDirs {
		binds = append(binds, orchestrators.ProxyBind{Root: orchestrators.BindPod, Path: l.dataSub, Target: d, Mode: "rw"})
	}
	binds = append(binds, orchestrators.ProxyBind{Root: orchestrators.BindPod, Path: l.logSubDir, Target: l.logDir[0], Mode: "rw"})
	c := orchestrators.ProxyContainer{Image: "sphinx_img", KeepStopped: true, PodBinds: binds, VolumeBinds: binds}
	if l.entrypoint != "" {
		c.Entrypoint, c.Command = l.entrypoint, l.command
	} else {
		c.RunCommand = l.command
	}
	return c
}

// ScheduledTask: the reindex, on prov-sphinx-cron, as root.
func (proxy *SphinxProxy) ScheduledTask() orchestrators.ProxyTask {
	return orchestrators.ProxyTask{Schedule: proxy.ClusterGroup.GetConf().ProvSphinxCron, Path: "init/reindex.sh", User: "root"}
}
