package myproxy

import (
	"database/sql"
	"strconv"

	_ "github.com/go-sql-driver/mysql"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/proxies"
	"github.com/signal18/replication-manager/router/myproxy"
	"github.com/spf13/pflag"
)

func init() {
	proxies.RegisterKind(proxies.Kind{
		Type: config.ConstProxyMyProxy,
		New: func(placement int, cluster proxies.Cluster, host string) proxies.DatabaseProxy {
			return NewMyProxyProxy(placement, cluster, host)
		},
		Empty: func() proxies.DatabaseProxy { return new(MyProxyProxy) },
	})
}

// compile-time: the capabilities it declares (cluster/prx_capability.go)
var (
	_ proxies.DatabaseProxy   = (*MyProxyProxy)(nil)
	_ proxies.MonitorReleaser = (*MyProxyProxy)(nil)
)

type MyProxyProxy struct {
	proxies.Proxy
}

// NewMyProxyProxy follows the same signature as the other Proxies for future compatibility, simply pass 0 and "" for the values not needed
func NewMyProxyProxy(placement int, cluster proxies.Cluster, proxyHost string) *MyProxyProxy {
	prx := new(MyProxyProxy)
	prx.Type = config.ConstProxyMyProxy
	prx.Port = strconv.Itoa(cluster.GetConf().MyproxyPort)
	prx.Host = "0.0.0.0"
	prx.ReadPort = cluster.GetConf().MyproxyPort
	prx.WritePort = cluster.GetConf().MyproxyPort
	prx.ReadWritePort = cluster.GetConf().MyproxyPort
	prx.User = cluster.GetConf().MyproxyUser
	prx.Pass = cluster.GetConf().MyproxyPassword
	if prx.Host == "" {
		prx.Host = "repman." + cluster.GetName() + ".svc." + cluster.GetConf().ProvOrchestratorCluster
	}
	if prx.Name == "" {
		prx.Name = prx.Host
	}

	return prx
}

func (proxy *MyProxyProxy) BackendsStateChange() {
}

func (proxy *MyProxyProxy) SetMaintenance(s proxies.Server) {
}

func (proxy *MyProxyProxy) Refresh() error {
	return nil
}

func (proxy *MyProxyProxy) AddFlags(flags *pflag.FlagSet, conf *config.Config) {
	flags.BoolVar(&conf.MyproxyOn, "myproxy", false, "Use Internal Proxy")
	flags.BoolVar(&conf.MyproxyDebug, "myproxy-debug", true, "Use Internal Proxy")
	flags.IntVar(&conf.MyproxyLogLevel, "log-level-myproxy", 1, "Use Internal Proxy")
	flags.IntVar(&conf.MyproxyPort, "myproxy-port", 4000, "Internal proxy read/write port")
	flags.StringVar(&conf.MyproxyUser, "myproxy-user", "admin", "Myproxy user")
	flags.StringVar(&conf.MyproxyPassword, "myproxy-password", "repman", "Myproxy password")
}

func (proxy *MyProxyProxy) Init() {
	if proxy.InternalProxy != nil {
		proxy.InternalProxy.Close()
	}
	cluster := proxy.ClusterGroup
	db, err := sql.Open("mysql", cluster.GetElectedMasterDSN())
	if err != nil {
		cluster.LogModulePrintf(cluster.GetConf().Verbose, config.ConstLogModProxy, config.LvlErr, "Could not connect to Master for MyProxy %s", err)
		return
	}
	proxy.InternalProxy, _ = myproxy.NewProxyServer("0.0.0.0:"+proxy.GetPort(), proxy.GetUser(), proxy.GetPass(), db)
	go proxy.InternalProxy.Run()
}

func (proxy *MyProxyProxy) CertificatesReload() error {

	return nil
}

// ReleaseMonitor closes the internal MyProxy listener and its accept loop.
func (proxy *MyProxyProxy) ReleaseMonitor() {
	if proxy.InternalProxy != nil {
		proxy.InternalProxy.Close()
		proxy.InternalProxy = nil
	}
}
