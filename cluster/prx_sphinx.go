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
package cluster

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/router/sphinx"
	"github.com/signal18/replication-manager/utils/state"
	"github.com/spf13/pflag"
)

type SphinxProxy struct {
	Proxy
}

func NewSphinxProxy(placement int, cluster *Cluster, proxyHost string) *SphinxProxy {
	conf := cluster.Conf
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
		prx.Host = prx.Host + "." + cluster.Name + ".svc." + conf.ProvOrchestratorCluster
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

	if !cluster.Conf.SphinxOn {
		return
	}

	sphinx, err := proxy.Connect()
	if err != nil {
		cluster.SetState("ERR00058", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["ERR00058"], err), ErrFrom: "MON"})
		return
	}
	defer sphinx.Connection.Close()

}

func (proxy *SphinxProxy) BackendsStateChange() {
}

func (proxy *SphinxProxy) Refresh() error {
	cluster := proxy.ClusterGroup
	if !cluster.Conf.SphinxOn {
		return nil
	}

	sphinx, err := proxy.Connect()
	if err != nil {
		cluster.SetState("ERR00058", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["ERR00058"], err), ErrFrom: "MON"})
		return err
	}
	defer sphinx.Connection.Close()
	proxy.SetVersion(sphinx.GetVersion())

	proxy.BackendsWrite = nil
	proxy.BackendsRead = nil

	status, err := sphinx.GetStatus()
	var bke = Backend{
		Host:           cluster.Conf.ProvProxRouteAddr,
		Port:           cluster.Conf.ProvProxRoutePort,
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

func (proxy *SphinxProxy) SetMaintenance(s *ServerMonitor) {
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
	l := sphinxLayoutOf(cluster.Conf.ProvSphinxImg)
	if !l.manticore {
		return nil
	}
	host, port := "", ""
	if m := cluster.GetMaster(); m != nil {
		host, port = m.Host, m.Port
	}
	conf := manticoreConf(cluster.Conf.ProvSphinxIndexName, cluster.Conf.ProvSphinxIndexQuery, host, port, cluster.GetDbUser(), cluster.GetDbPass(), proxy.GetPort(), cluster.Conf.SphinxPort)
	dir := filepath.Join(proxy.Datadir, "init", l.confSub)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "manticore.conf"), []byte(conf), 0640); err != nil {
		return err
	}
	return cluster.Configurator.TarGz(proxy.Datadir+"/config.tar.gz", proxy.Datadir+"/init")
}
