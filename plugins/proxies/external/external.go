// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package external

import (
	"errors"
	"strconv"
	"sync"

	_ "github.com/go-sql-driver/mysql"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/proxies"
	"github.com/signal18/replication-manager/utils/misc"
	"github.com/signal18/replication-manager/utils/state"
	"github.com/spf13/pflag"
)

func init() {
	proxies.RegisterKind(proxies.Kind{
		Type: config.ConstProxyExternal,
		New: func(placement int, cluster proxies.Cluster, host string) proxies.DatabaseProxy {
			return NewExternalProxy(placement, cluster, host)
		},
		Empty: func() proxies.DatabaseProxy { return new(ExternalProxy) },
	})
}

// compile-time: the capabilities it declares (cluster/prx_capability.go)
var (
	_ proxies.DatabaseProxy = (*ExternalProxy)(nil)
)

type ExternalProxy struct {
	proxies.Proxy
}

func NewExternalProxy(placement int, cluster proxies.Cluster, proxyHost string) *ExternalProxy {
	prx := new(ExternalProxy)

	prx.Type = config.ConstProxyExternal
	prx.Host, prx.Port = misc.SplitHostPort(cluster.GetConf().ExtProxyVIP)
	prx.User = cluster.GetDbUser()
	prx.Pass = cluster.GetDbPass()
	prx.WritePort, _ = strconv.Atoi(prx.GetPort())
	prx.ReadPort = prx.WritePort
	prx.ReadWritePort = prx.WritePort
	if prx.Name == "" {
		prx.Name = prx.Host
	}
	// Source name will equal to cluster name
	prx.ShardProxy.Server, _ = cluster.NewProxyDatabaseServer(prx.Host+":"+prx.Port, prx.User, prx.Pass, "")
	if prx.ShardProxy.Server != nil {
		//DB Version always exist due to nature of new
		prx.ShardProxy.Server.GetVersion().Suffix = "ShardProxy"
	}
	return prx
}

func (proxy *ExternalProxy) AddFlags(flags *pflag.FlagSet, conf *config.Config) {

	flags.BoolVar(&conf.ExtProxyOn, "extproxy", false, "External proxy can be used to specify a route manage with external scripts")
	flags.StringVar(&conf.ExtProxyVIP, "extproxy-address", "", "Network address when route is manage via external script,  host:[port] format")

}

func (proxy *ExternalProxy) Init() {

}

func (proxy *ExternalProxy) Refresh() error {
	cluster := proxy.ClusterGroup
	if proxy.ShardProxy.Server == nil {
		//proxy.ClusterGroup.LogModulePrintf(cluster.GetConf().Verbose,config.ConstLogModProxy,config.LvlErr, "Sharding proxy refresh no database monitor yet initialize")
		proxy.ClusterGroup.GetStateMachine().AddState("ERR00086", state.State{ErrType: "WARNING", ErrDesc: config.ClusterError["ERR00086"], ErrFrom: "PROXY", ServerUrl: proxy.GetURL()})
		return errors.New("Sharding proxy refresh no database monitor yet initialize")
	}
	wg := new(sync.WaitGroup)
	wg.Add(1)
	go proxy.ShardProxy.Server.Ping(wg)
	wg.Wait()

	err := proxy.ShardProxy.Server.Refresh()
	if err != nil {
		//proxy.ClusterGroup.LogModulePrintf(cluster.GetConf().Verbose,config.ConstLogModProxy,config.LvlErr, "Sharding proxy refresh error (%s)", err)
		return err
	}
	proxy.SetVersion(proxy.ShardProxy.Server.GetVariableValue("VERSION"))
	proxyByteOut := proxy.ShardProxy.Server.GetStatusValue("BYTES_SENT")
	proxyByteIn := proxy.ShardProxy.Server.GetStatusValue("BYTES_RECEIVED")
	proxyCnx := proxy.ShardProxy.Server.GetStatusValue("THREADS_CREATED")

	proxy.BackendsWrite = nil
	proxy.BackendsRead = nil
	srv := cluster.GetProxyMaster()
	if srv != nil {
		var bke = proxies.Backend{
			Host:           srv.Host,
			Port:           srv.Port,
			PrxName:        srv.Host + ":" + srv.Port,
			Status:         srv.State,
			PrxLatency:     "0",
			PrxConnections: proxyCnx,
			PrxByteIn:      proxyByteOut,
			PrxByteOut:     proxyByteIn,
			PrxStatus:      "ONLINE",
			PrxHostgroup:   "WRITE",
		}

		proxy.BackendsWrite = append(proxy.BackendsWrite, bke)

		var bkeread = proxies.Backend{
			Host:           srv.Host,
			Port:           srv.Port,
			PrxName:        srv.Host + ":" + proxy.Port,
			Status:         srv.State,
			PrxLatency:     "0",
			PrxConnections: proxyCnx,
			PrxByteIn:      proxyByteOut,
			PrxByteOut:     proxyByteIn,
			PrxStatus:      "ONLINE",
			PrxHostgroup:   "READ",
		}
		proxy.BackendsRead = append(proxy.BackendsRead, bkeread)
	}
	// Internal network fallback (cluster_net.go): ProxySQL's own cumulative byte
	// counters, SQL traffic only (Source=status), when no pod sensor reports.
	proxy.IngestNetFromBackends()
	return nil
}

func (proxy *ExternalProxy) Failover() {
	proxy.Init()
}

func (proxy *ExternalProxy) BackendsStateChange() {
	proxy.Init()
}

func (proxy *ExternalProxy) SetMaintenance(s proxies.Server) {
	proxy.Init()
}
