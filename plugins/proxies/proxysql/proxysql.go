package proxysql

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	rmcluster "github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/cluster/configurator"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/proxies"
	"github.com/signal18/replication-manager/router/proxysql"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/misc"
	"github.com/signal18/replication-manager/utils/state"
	"github.com/spf13/pflag"
)

func init() {
	proxies.RegisterKind(proxies.Kind{
		Type: config.ConstProxySqlproxy,
		New: func(placement int, cluster proxies.Cluster, host string) proxies.DatabaseProxy {
			return NewProxySQLProxy(placement, rmcluster.ClusterOf(cluster), host)
		},
		Empty: func() proxies.DatabaseProxy { return new(ProxySQLProxy) },
	})
}

// compile-time: the capabilities ProxySQL declares (cluster/prx_capability.go)
var (
	_ rmcluster.DatabaseProxy        = (*ProxySQLProxy)(nil)
	_ rmcluster.QueryRuleRouter      = (*ProxySQLProxy)(nil)
	_ rmcluster.MonitorAccountHolder = (*ProxySQLProxy)(nil)
	_ rmcluster.AdminAccountHolder   = (*ProxySQLProxy)(nil)
	_ rmcluster.ActiveBootstrapper   = (*ProxySQLProxy)(nil)
	_ rmcluster.ContainerProxy       = (*ProxySQLProxy)(nil)
	_ rmcluster.TemplatedProxy       = (*ProxySQLProxy)(nil)
	_ rmcluster.HostProcessProxy     = (*ProxySQLProxy)(nil)
	_ rmcluster.HostInstalledProxy   = (*ProxySQLProxy)(nil)
	_ rmcluster.OwnHostProxy         = (*ProxySQLProxy)(nil)
)

type ProxySQLProxy struct {
	rmcluster.Proxy
}

func NewProxySQLProxy(placement int, cluster *rmcluster.Cluster, proxyHost string) *ProxySQLProxy {
	conf := cluster.Conf
	prx := new(ProxySQLProxy)
	prx.Name = proxyHost
	prx.Host = proxyHost
	prx.Type = config.ConstProxySqlproxy
	prx.Port = conf.ProxysqlAdminPort
	prx.ReadWritePort, _ = strconv.Atoi(conf.ProxysqlPort)
	prx.User = cluster.GetProxysqlUser()
	prx.Pass = cluster.Conf.Secrets.Get("proxysql-password").Value
	prx.ReaderHostgroup, _ = strconv.Atoi(conf.ProxysqlReaderHostgroup)
	prx.WriterHostgroup, _ = strconv.Atoi(conf.ProxysqlWriterHostgroup)
	prx.WritePort, _ = strconv.Atoi(conf.ProxysqlPort)
	prx.ReadPort, _ = strconv.Atoi(conf.ProxysqlPort)

	prx.SetPlacement(placement, conf.ProvProxAgents, conf.SlapOSProxySQLPartitions, conf.ProxysqlHostsIPV6, conf.ProxysqlJanitorWeights)

	// with prov-net-cni: the Service name on the container orchestrators, the VM's published
	// name on a backend that creates the proxies' VMs, nothing for a host the operator provides
	// (proxyHostSuffix)
	prx.Host = prx.Host + cluster.ProxyHostSuffix(conf.ClusterHead, prx)

	//prx.Pass = cluster.GetDecryptedPassword("proxysql-password", prx.Pass)

	return prx
}

func (proxy *ProxySQLProxy) AddFlags(flags *pflag.FlagSet, conf *config.Config) {
	flags.BoolVar(&conf.ProxysqlOn, "proxysql", false, "Use ProxySQL")
	flags.BoolVar(&conf.ProxysqlDebug, "proxysql-debug", true, "Extra info on monitoring backend")
	flags.IntVar(&conf.ProxysqlLogLevel, "log-level-proxysql", 1, "Extra info on monitoring backend")
	flags.BoolVar(&conf.ProxysqlSaveToDisk, "proxysql-save-to-disk", false, "Save proxysql change to sqllight")
	flags.StringVar(&conf.ProxysqlHosts, "proxysql-servers", "", "ProxySQL hosts")
	flags.StringVar(&conf.ProxysqlHostsIPV6, "proxysql-servers-ipv6", "", "ProxySQL extra IPV6 bind for interfaces")
	flags.StringVar(&conf.ProxysqlJanitorWeights, "proxysql-janitor-weights", "100", "Weight of each proxysql host inside janitor proxy")
	flags.StringVar(&conf.ProxysqlPort, "proxysql-port", "3306", "ProxySQL read/write proxy port")
	flags.StringVar(&conf.ProxysqlAdminPort, "proxysql-admin-port", "6032", "ProxySQL admin interface port")
	flags.StringVar(&conf.ProxysqlReaderHostgroup, "proxysql-reader-hostgroup", "1", "ProxySQL reader hostgroup")
	flags.StringVar(&conf.ProxysqlWriterHostgroup, "proxysql-writer-hostgroup", "0", "ProxySQL writer hostgroup")
	// empty: the login depends on the orchestrator (GetProxysqlUser): admin with localhost, where
	// ProxySQL runs on repman's own host, external otherwise, the login ProxySQL 2+ accepts from
	// another host and every generated config declares (#2360)
	flags.StringVar(&conf.ProxysqlUser, "proxysql-user", "", "ProxySQL admin user (empty: admin with the localhost orchestrator, external otherwise)")
	flags.StringVar(&conf.ProxysqlPassword, "proxysql-password", "admin", "ProxySQL admin password")
	flags.BoolVar(&conf.ProxysqlCopyGrants, "proxysql-bootstrap-users", true, "Copy users from master")
	flags.BoolVar(&conf.ProxysqlMultiplexing, "proxysql-multiplexing", false, "Multiplexing")
	flags.BoolVar(&conf.ProxysqlBootstrap, "proxysql-bootstrap", false, "Bootstrap ProxySQL backend servers and hostgroup")
	flags.BoolVar(&conf.ProxysqlBootstrapVariables, "proxysql-bootstrap-variables", false, "Bootstrap ProxySQL backend servers and hostgroup")
	flags.BoolVar(&conf.ProxysqlBootstrapHG, "proxysql-bootstrap-hostgroups", false, "Bootstrap ProxySQL hostgroups")
	flags.BoolVar(&conf.ProxysqlBootstrapQueryRules, "proxysql-bootstrap-query-rules", false, "Bootstrap Query rules into ProxySQL")
	flags.StringVar(&conf.ProxysqlBinaryPath, "proxysql-binary-path", "/usr/sbin/proxysql", "proxysql binary location")
}

func (proxy *ProxySQLProxy) Connect() (proxysql.ProxySQL, error) {
	psql := proxysql.ProxySQL{
		User:     proxy.User,
		Password: proxy.Pass,
		Host:     proxy.Host,
		Port:     proxy.Port,
		WriterHG: fmt.Sprintf("%d", proxy.WriterHostgroup),
		ReaderHG: fmt.Sprintf("%d", proxy.ReaderHostgroup),
		Weight:   proxy.Weight,
	}
	if rmcluster.ClusterOf(proxy.ClusterGroup).IsPostgresCluster() {
		psql.Flavor = proxysql.FlavorPgSQL
	}

	if err := psql.Connect(); err != nil {
		return psql, err
	}
	return psql, nil
}

func (proxy *ProxySQLProxy) UseSSL() string {
	if rmcluster.ClusterOf(proxy.ClusterGroup).Configurator.HaveTag(configurator.TypeDB, "ssl") || rmcluster.ClusterOf(proxy.ClusterGroup).HaveDBTLSCert || rmcluster.ClusterOf(proxy.ClusterGroup).HaveAutoTLS {
		return "1"
	}
	return "0"
}

func (proxy *ProxySQLProxy) AddShardProxy(shardproxy rmcluster.DatabaseProxy) {
	cluster := rmcluster.ClusterOf(proxy.ClusterGroup)
	if !cluster.Conf.ProxysqlOn {
		return
	}
	psql, err := proxy.Connect()
	if err != nil {
		cluster.SetState("ERR00051", state.State{ErrType: "ERROR", ErrDesc: fmt.Sprintf(config.ClusterError["ERR00051"], err), ErrFrom: "MON"})
		return
	}
	defer psql.Connection.Close()
	psql.AddShardServer(misc.Unbracket(shardproxy.GetHost()), shardproxy.GetPort(), proxy.UseSSL())
}

func (proxy *ProxySQLProxy) AddQueryRulesProxysql(rules []proxysql.QueryRule) error {
	cluster := rmcluster.ClusterOf(proxy.ClusterGroup)
	if !cluster.Conf.ProxysqlOn {
		return errors.New("No proxysql enable in config")
	}
	psql, err := proxy.Connect()
	if err != nil {
		cluster.SetState("ERR00051", state.State{ErrType: "ERROR", ErrDesc: fmt.Sprintf(config.ClusterError["ERR00051"], err), ErrFrom: "MON"})
		return err
	}
	defer psql.Connection.Close()
	err = psql.AddQueryRules(rules)
	return err
}

func (proxy *ProxySQLProxy) Init() {
	cluster := rmcluster.ClusterOf(proxy.ClusterGroup)
	// the bootstrap writes the proxy's hostgroups and servers: the active's only (#2544). With arbitration
	// an instance starts standby and runs it once the arbitration's decision makes it Active, and again at
	// every later promotion (proxysqlBootstrapDue); without arbitration it is Active from the start.
	if !cluster.Conf.ProxysqlBootstrap || !cluster.Conf.ProxysqlOn || !cluster.IsActive() {
		return
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlInfo, "ProxySQL %s:%s bootstrap by the active: hostgroups and servers", proxy.GetHost(), proxy.GetPort())

	psql, err := proxy.Connect()
	if err != nil {
		cluster.SetState("ERR00051", state.State{ErrType: "ERROR", ErrDesc: fmt.Sprintf(config.ClusterError["ERR00051"], err), ErrFrom: "MON"})
		return
	}
	defer psql.Connection.Close()

	if cluster.Conf.ProxysqlBootstrapHG {
		psql.AddHostgroups(cluster.Name)
	}
	//	proxy.Refresh()
	//	return
	for _, s := range cluster.Servers {
		if cluster.Conf.TopologyStaging && proxy.IsStaging {
			if s.State == rmcluster.StateUnconn {
				psql.SetMonitorIsAlsoWriter(true)

				err = psql.AddServerAsWriter(misc.Unbracket(s.Host), s.Port, proxy.UseSSL())
				if err != nil {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlErr, "ProxySQL could not add writer %s (%s) ", s.URL, err)
				}
				err = psql.AddServerAsReader(misc.Unbracket(s.Host), s.Port, "1", strconv.Itoa(s.ClusterGroup.Conf.PRXServersBackendMaxReplicationLag), strconv.Itoa(s.ClusterGroup.Conf.PRXServersBackendMaxConnections), strconv.Itoa(misc.Bool2Int(s.ClusterGroup.Conf.PRXServersBackendCompression)), proxy.UseSSL())
				if err != nil {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlErr, "ProxySQL could not add reader %s (%s)", s.URL, err)
				}
			} else {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlInfo, "ProxySQL add backend %s as offline", s.URL)
				err = psql.AddOfflineServer(misc.Unbracket(s.Host), s.Port, proxy.UseSSL())
				if err != nil {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlErr, "ProxySQL could not add backend %s as offline (%s)", s.URL, err)
				}
			}
		} else {
			if s.State == rmcluster.StateUnconn || s.IsIgnored() {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlErr, "ProxySQL add backend %s as offline (%s)", s.URL, err)
				err = psql.AddOfflineServer(misc.Unbracket(s.Host), s.Port, proxy.UseSSL())
				if err != nil {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlErr, "ProxySQL could not add backend %s as offline (%s)", s.URL, err)
				}
			} else {
				//weight string, max_replication_lag string, max_connections string, compression string
				if s.IsLeader() {
					err = psql.AddServerAsWriter(misc.Unbracket(s.Host), s.Port, proxy.UseSSL())
					if err != nil {
						cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlErr, "ProxySQL could not add writer %s (%s) ", s.URL, err)
					}
					if cluster.Configurator.HasProxyReadLeader() {
						err = psql.AddServerAsReader(misc.Unbracket(s.Host), s.Port, "1", strconv.Itoa(s.ClusterGroup.Conf.PRXServersBackendMaxReplicationLag), strconv.Itoa(s.ClusterGroup.Conf.PRXServersBackendMaxConnections), strconv.Itoa(misc.Bool2Int(s.ClusterGroup.Conf.PRXServersBackendCompression)), proxy.UseSSL())
						if err != nil {
							cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlErr, "ProxySQL could not add reader %s (%s)", s.URL, err)
						}
					}
				} else if s.State == rmcluster.StateSlave {
					err = psql.AddServerAsReader(misc.Unbracket(s.Host), s.Port, "1", strconv.Itoa(s.ClusterGroup.Conf.PRXServersBackendMaxReplicationLag), strconv.Itoa(s.ClusterGroup.Conf.PRXServersBackendMaxConnections), strconv.Itoa(misc.Bool2Int(s.ClusterGroup.Conf.PRXServersBackendCompression)), proxy.UseSSL())
					if err != nil {
						cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlErr, "ProxySQL could not add reader %s (%s)", s.URL, err)
					}
				}
				// if cluster.Conf.LogLevel > 2 || cluster.Conf.ProxysqlDebug {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlDbg, "ProxySQL init backend  %s with state %s ", s.URL, s.State)
				// }

			}
		}

	}
	err = psql.LoadServersToRuntime()
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlErr, "ProxySQL could not load servers to runtime (%s)", err)
	}
	if rmcluster.ClusterOf(proxy.ClusterGroup).Conf.ProxysqlSaveToDisk {
		psql.SaveServersToDisk()
	}
}

func (proxy *ProxySQLProxy) CertificatesReload() error {
	cluster := rmcluster.ClusterOf(proxy.ClusterGroup)
	psql, err := proxy.Connect()
	if err != nil {
		cluster.SetState("ERR00051", state.State{ErrType: "ERROR", ErrDesc: fmt.Sprintf(config.ClusterError["ERR00051"], err), ErrFrom: "MON"})
		return err
	}
	defer psql.Connection.Close()
	err = psql.ReloadTLS()
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlErr, "Reload TLS failed %s", err)
		return err
	}
	return nil
}

func (proxy *ProxySQLProxy) Failover() {
	cluster := rmcluster.ClusterOf(proxy.ClusterGroup)
	psql, err := proxy.Connect()
	if err != nil {
		cluster.SetState("ERR00051", state.State{ErrType: "ERROR", ErrDesc: fmt.Sprintf(config.ClusterError["ERR00051"], err), ErrFrom: "MON"})
		return
	}

	defer psql.Connection.Close()
	for _, s := range cluster.Servers {
		if cluster.Conf.TopologyStaging && proxy.IsStaging {
			if s.State == rmcluster.StateUnconn {
				psql.SetMonitorIsAlsoWriter(true)

				err = psql.DeleteAllWriters()
				if err != nil {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlErr, "ProxySQL could not delete old writer (%s)", err)
				}
				err = psql.AddServerAsWriter(misc.Unbracket(s.Host), s.Port, proxy.UseSSL())
				if err != nil {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlErr, "ProxySQL could not add writer %s (%s) ", s.URL, err)
				}
				err = psql.AddServerAsReader(misc.Unbracket(s.Host), s.Port, "1", strconv.Itoa(s.ClusterGroup.Conf.PRXServersBackendMaxReplicationLag), strconv.Itoa(s.ClusterGroup.Conf.PRXServersBackendMaxConnections), strconv.Itoa(misc.Bool2Int(s.ClusterGroup.Conf.PRXServersBackendCompression)), proxy.UseSSL())
				if err != nil {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlErr, "ProxySQL could not add reader %s (%s)", s.URL, err)
				}
			}
		} else {
			if s.State == rmcluster.StateUnconn || s.IsIgnored() {
				err = psql.SetOffline(misc.Unbracket(s.Host), s.Port)
				if err != nil {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlErr, "Failover ProxySQL could not set server %s offline (%s)", s.URL, err)
				} else {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlInfo, "Failover ProxySQL set server %s offline", s.URL)
				}
			}
			if s.IsMaster() && !s.IsRelay && cluster.GetOldMaster() != nil {
				err = psql.ReplaceWriter(misc.Unbracket(s.Host), s.Port, misc.Unbracket(cluster.GetOldMaster().Host), cluster.GetOldMaster().Port, cluster.Configurator.HasProxyReadLeader())
				if err != nil {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlErr, "Failover ProxySQL could not set server %s Master (%s)", s.URL, err)
				} else {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlInfo, "Failover ProxySQL set server %s master", s.URL)
				}
			}
		}
	}
	err = psql.LoadServersToRuntime()
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlErr, "Failover ProxySQL could not load servers to runtime (%s)", err)
	}
	if rmcluster.ClusterOf(proxy.ClusterGroup).Conf.ProxysqlSaveToDisk {
		err = psql.SaveServersToDisk()
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlErr, "Failover ProxySQL could not save servers to disk (%s)", err)
		}
	}

}

func (proxy *ProxySQLProxy) Refresh() error {
	cluster := rmcluster.ClusterOf(proxy.ClusterGroup)
	// if cluster.Conf.LogLevel > 9 {
	// cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlDbg, "ProxySQL port : %s, user %s, pass %s\n", proxy.Port, proxy.User, proxy.Pass)
	// }
	if !cluster.Conf.ProxysqlOn {
		return nil
	}

	psql, err := proxy.Connect()
	if err != nil {
		cluster.SetState("ERR00051", state.State{ErrType: "ERROR", ErrDesc: fmt.Sprintf(config.ClusterError["ERR00051"], err), ErrFrom: "MON"})
		cluster.StateMachine.CopyOldStateFromUnknowServer(proxy.Name)
		return err
	}
	defer psql.Connection.Close()
	proxy.SetVersion(psql.GetVersion())

	var updated bool
	bkWriters := make([]rmcluster.Backend, 0)
	bkReaders := make([]rmcluster.Backend, 0)

	stagingsrv := cluster.StagingServer
	if stagingsrv == nil {
		stagingsrv = cluster.SetStandaloneAsStaging()
	}

	for _, s := range cluster.Servers {
		isBackendWriter := true
		proxysqlHostgroup, proxysqlServerStatus, proxysqlServerConnections, proxysqlByteOut, proxysqlByteIn, proxysqlLatency, err := psql.GetStatsForHostWrite(misc.Unbracket(s.Host), s.Port)
		var bke = rmcluster.Backend{
			Host:           s.Host,
			Port:           s.Port,
			Status:         s.State,
			PrxName:        s.URL,
			PrxStatus:      proxysqlServerStatus,
			PrxConnections: strconv.Itoa(proxysqlServerConnections),
			PrxByteIn:      strconv.Itoa(proxysqlByteOut),
			PrxByteOut:     strconv.Itoa(proxysqlByteIn),
			PrxLatency:     strconv.Itoa(proxysqlLatency),
			PrxHostgroup:   proxysqlHostgroup,
		}

		s.MxsServerName = s.URL
		s.ProxysqlHostgroup = proxysqlHostgroup
		s.MxsServerStatus = proxysqlServerStatus

		if err == nil && proxysqlHostgroup != "" {
			bkWriters = append(bkWriters, bke)
		} else {
			isBackendWriter = false
		}

		IsBackendReader := true
		rproxysqlHostgroup, rproxysqlServerStatus, rproxysqlServerConnections, rproxysqlByteOut, rproxysqlByteIn, rproxysqlLatency, err := psql.GetStatsForHostRead(misc.Unbracket(s.Host), s.Port)

		var bkeread = rmcluster.Backend{
			Host:           s.Host,
			Port:           s.Port,
			Status:         s.State,
			PrxName:        s.URL,
			PrxStatus:      rproxysqlServerStatus,
			PrxConnections: strconv.Itoa(rproxysqlServerConnections),
			PrxByteIn:      strconv.Itoa(rproxysqlByteOut),
			PrxByteOut:     strconv.Itoa(rproxysqlByteIn),
			PrxLatency:     strconv.Itoa(rproxysqlLatency),
			PrxHostgroup:   rproxysqlHostgroup,
		}
		if err == nil && rproxysqlHostgroup != "" {
			bkReaders = append(bkReaders, bkeread)
		} else {
			IsBackendReader = false
		}

		// The writers, readers and online/offline states written below are the active's: outside
		// split brain a standby writes nothing (#2544). The states read above stay on both.
		if cluster.Conf.TopologyStaging && proxy.IsStaging {
			if cluster.IsDiscovered() && cluster.IsActive() {
				if s == stagingsrv {
					psql.SetMonitorIsAlsoWriter(true)

					if !isBackendWriter {
						err = psql.DeleteAllWriters()
						if err != nil {
							cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlErr, "ProxySQL could not delete old writer (%s)", err)
						}

						err = psql.AddServerAsWriter(misc.Unbracket(s.Host), s.Port, proxy.UseSSL())
						if err != nil {
							cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlErr, "ProxySQL could not add writer %s (%s) ", s.URL, err)
						}
						updated = true
					}

					if !IsBackendReader {
						// Add  leader in reader group if not found and setup
						cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlDbg, "Monitor ProxySQL add leader in reader group in %s", s.URL)
						err = psql.AddServerAsReader(misc.Unbracket(s.Host), s.Port, "1", "0", strconv.Itoa(s.ClusterGroup.Conf.PRXServersBackendMaxConnections), strconv.Itoa(misc.Bool2Int(s.ClusterGroup.Conf.PRXServersBackendCompression)), proxy.UseSSL())
						if err != nil {
							cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlErr, "ProxySQL could not add reader %s (%s)", s.URL, err)
						}
						updated = true
					}

					// Set staging server as writer
					if ((isBackendWriter && bke.PrxStatus == "OFFLINE_SOFT") || (IsBackendReader && bkeread.PrxStatus == "OFFLINE_SOFT")) && !s.IsMaintenance {
						cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlDbg, "Monitor ProxySQL setting staging server %s as writer", s.URL)
						err = psql.SetOnlineSoft(misc.Unbracket(s.Host), s.Port)
						if err != nil {
							cluster.SetState("ERR00068", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(config.ClusterError["ERR00068"], s.URL, err), ErrFrom: "PRX", ServerUrl: proxy.Name})
						}
						updated = true
					}
				} else {
					if isBackendWriter { // if not staging server
						cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlDbg, "Monitor ProxySQL drop non staging in writer group from %s", s.URL)
						err = psql.DropWriter(misc.Unbracket(s.Host), s.Port)
						if err != nil {
							cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlErr, "ProxySQL could not drop non staging in writer in %s (%s)", s.URL, err)
						}
						updated = true
					}

					if IsBackendReader {
						// Drop slave from writer HG if exists
						cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlDbg, "Monitor ProxySQL drop non staging in reader group from %s", s.URL)
						err = psql.DropReader(misc.Unbracket(s.Host), s.Port)
						if err != nil {
							cluster.SetState("ERR00070", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(config.ClusterError["ERR00070"], err, s.URL), ErrFrom: "PRX", ServerUrl: proxy.Name})
						}

						cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlErr, "ProxySQL add backend %s as offline (%s)", s.URL, err)
						err = psql.AddOfflineServer(misc.Unbracket(s.Host), s.Port, proxy.UseSSL())
						if err != nil {
							cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlErr, "ProxySQL could not add backend %s as offline (%s)", s.URL, err)
						}

						updated = true
					}
				}
			}
		} else if cluster.Conf.ProxysqlBootstrap && cluster.IsDiscovered() && cluster.IsActive() { // nothing should be done if no bootstrap
			// the configuration wants the master in the reader hostgroup: always, or while no
			// replica can serve reads
			leaderReadWanted := cluster.Configurator.HasProxyReadLeader() || (cluster.Configurator.HasProxyReadLeaderNoSlave() && (cluster.HasNoValidSlave() || !proxy.HasAvailableReader()))
			// if ProxySQL and replication-manager states differ, resolve the conflict
			if bke.PrxStatus == "OFFLINE_HARD" && s.State == rmcluster.StateSlave && !s.IsIgnored() {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlDbg, "Monitor ProxySQL setting online as reader rejoining server %s", s.URL)
				err = psql.SetReader(misc.Unbracket(s.Host), s.Port)
				if err != nil {
					cluster.SetState("ERR00069", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(config.ClusterError["ERR00069"], s.URL, err), ErrFrom: "PRX", ServerUrl: proxy.Name})
				}

				// Drop old status as writer
				if IsBackendReader {
					err = psql.DropWriter(misc.Unbracket(s.Host), s.Port)
					if err != nil {
						cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlErr, "ProxySQL could not drop slave in writer in %s (%s)", s.URL, err)
					}
				}
				updated = true
			} else if s.IsSlaveOrSync() && s.IsMaintenance && IsBackendReader && bkeread.PrxStatus == "ONLINE" {
				// if server is slave, and maintenance  set offline Soft in ProxySQL
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlDbg, "Monitor ProxySQL set %s as OFFLINE_SOFT from reader group cause by maintenance ", s.URL)
				err = psql.SetOfflineSoft(misc.Unbracket(s.Host), s.Port)
				if err != nil {
					cluster.SetState("ERR00094", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(config.ClusterError["ERR00094"], proxy.GetURL(), s.URL, err), ErrFrom: "PRX", ServerUrl: proxy.Name})
				}
				updated = true
			} else if s.State == rmcluster.StateUnconn {
				// Any live writer row, not only ONLINE: one ProxySQL still SHUNNED after the
				// outage must also leave the writer hostgroup. OFFLINE_HARD is a row already
				// removed that the connection pool still lists.
				if isBackendWriter && bke.PrxStatus != "OFFLINE_HARD" {
					if cluster.Conf.TopologyStaging { // Need to be dropped since standalone should not be writing in staging topology
						cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlDbg, "Monitor Non Staging ProxySQL: drop standalone in writer group from %s", s.URL)
						err = psql.DropWriter(misc.Unbracket(s.Host), s.Port)
						if err != nil {
							cluster.SetState("ERR00070", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(config.ClusterError["ERR00070"], err, s.URL), ErrFrom: "PRX", ServerUrl: proxy.Name})
						}
					} else {
						cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlDbg, "Monitor ProxySQL setting writer offline standalone server %s", s.URL)
						err = psql.SetOffline(misc.Unbracket(s.Host), s.Port)
						if err != nil {
							cluster.SetState("ERR00070", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(config.ClusterError["ERR00070"], err, s.URL), ErrFrom: "PRX", ServerUrl: proxy.Name})
						}
					}
					updated = true
				}

				if bkeread.PrxStatus == "ONLINE" && IsBackendReader {
					if cluster.Conf.TopologyStaging { // Need to be dropped since standalone should not be writing in staging topology
						cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlDbg, "Monitor Non Staging ProxySQL: drop standalone in reader group from %s", s.URL)
						err = psql.DropReader(misc.Unbracket(s.Host), s.Port)
						if err != nil {
							cluster.SetState("ERR00070", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(config.ClusterError["ERR00070"], err, s.URL), ErrFrom: "PRX", ServerUrl: proxy.Name})
						}
					} else {
						// if server is Standalone, and reader shunned it in ProxySQL; the reader row
						// only: draining the writer row too would leave it OFFLINE_SOFT in the writer
						// hostgroup, where SetOnline would not bring it back when the server is master again
						cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlInfo, "Monitor ProxySQL setting reader offline standalone server %s", s.URL)
						err = psql.SetReaderOfflineSoft(misc.Unbracket(s.Host), s.Port)
						if err != nil {
							cluster.SetState("ERR00070", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(config.ClusterError["ERR00070"], err, s.URL), ErrFrom: "PRX", ServerUrl: proxy.Name})
						}
					}
					updated = true
				}

			} else if s.IsLeader() && (s.PrevState == rmcluster.StateUnconn || s.PrevState == rmcluster.StateFailed || (len(proxy.BackendsWrite) == 0 || !isBackendWriter)) {
				// if the master comes back from a previously failed or standalone state, reintroduce it in
				// the appropriate HostGroup

				if psql.ExistAsWriterOrOffline(misc.Unbracket(s.Host), s.Port) {
					err = psql.SetOnline(misc.Unbracket(s.Host), s.Port)
					if err != nil {
						cluster.SetState("ERR00071", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(config.ClusterError["ERR00071"], proxy.Name, s.URL, err), ErrFrom: "PRX", ServerUrl: proxy.Name})
					}
				} else {
					//scenario restart with failed leader
					err = psql.AddServerAsWriter(misc.Unbracket(s.Host), s.Port, proxy.UseSSL())
					if err != nil {
						cluster.SetState("ERR00071", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(config.ClusterError["ERR00071"], proxy.Name, s.URL, err), ErrFrom: "PRX", ServerUrl: proxy.Name})
					}
				}
				updated = true

			} else if s.IsLeader() && isBackendWriter && bke.PrxStatus == "OFFLINE_SOFT" && !s.IsMaintenance && !cluster.IsInFailover() {
				// The master's writer row is drained while replication-manager has no reason to:
				// the reintroduction above ran once and failed, or something else drained it.
				// Nothing else ever brings it back, so retry every tick until it is ONLINE.
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlInfo, "Monitor ProxySQL setting OFFLINE_SOFT master %s back online as writer", s.URL)
				err = psql.SetOnline(misc.Unbracket(s.Host), s.Port)
				if err != nil {
					cluster.SetState("ERR00071", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(config.ClusterError["ERR00071"], proxy.Name, s.URL, err), ErrFrom: "PRX", ServerUrl: proxy.Name})
				}
				updated = true

			} else if s.IsLeader() && IsBackendReader && bkeread.PrxStatus == "OFFLINE_SOFT" && !s.IsMaintenance && !cluster.IsInFailover() {
				// The master's own reader row is drained while it is not in maintenance: left so by
				// the standalone drain before the server became master again (#2298). The branches
				// below only add a missing row or drop an ONLINE one, so settle it here: back
				// ONLINE if the master should serve reads, dropped otherwise (other readers are
				// ONLINE then, or leaderReadWanted would hold).
				if leaderReadWanted {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlInfo, "Monitor ProxySQL setting OFFLINE_SOFT master %s back online as reader", s.URL)
					err = psql.SetReaderOnlineSoft(misc.Unbracket(s.Host), s.Port)
				} else {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlInfo, "Monitor ProxySQL dropping OFFLINE_SOFT master %s from the reader group", s.URL)
					err = psql.DropReader(misc.Unbracket(s.Host), s.Port)
				}
				if err != nil {
					cluster.SetState("ERR00121", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(config.ClusterError["ERR00121"], proxy.Name, s.URL, err), ErrFrom: "PRX", ServerUrl: proxy.Name})
				}
				updated = true

			} else if s.IsLeader() && !IsBackendReader && leaderReadWanted {
				// Add  leader in reader group if not found and setup
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlDbg, "Monitor ProxySQL add leader in reader group in %s", s.URL)
				err = psql.AddServerAsReader(misc.Unbracket(s.Host), s.Port, "1", strconv.Itoa(s.ClusterGroup.Conf.PRXServersBackendMaxReplicationLag), strconv.Itoa(s.ClusterGroup.Conf.PRXServersBackendMaxConnections), strconv.Itoa(misc.Bool2Int(s.ClusterGroup.Conf.PRXServersBackendCompression)), proxy.UseSSL())
				if err != nil {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlErr, "ProxySQL could not add reader %s (%s)", s.URL, err)
				}

				if cluster.Conf.ProxysqlBootstrapVariables {
					// This is needed for preventing proxySQL removing leader as reader
					psql.SetMonitorIsAlsoWriter(true)
				}
				updated = true
			} else if s.IsLeader() && IsBackendReader && !cluster.Configurator.HasProxyReadLeader() { // Drop the leader in reader group if not found and setup

				// Cancel leader remove because only leader is a valid leader
				if !cluster.Configurator.HasProxyReadLeaderNoSlave() || (cluster.Configurator.HasProxyReadLeaderNoSlave() && proxy.CountAvailableReaders() > 1 && proxy.HasLeaderInReader()) {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlDbg, "Monitor ProxySQL Drop the leader in reader group from %s", s.URL)
					err = psql.DropReader(misc.Unbracket(s.Host), s.Port)
					if err != nil {
						cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlErr, "ProxySQL could not drop reader in %s (%s)", s.URL, err)
					}

					if cluster.Conf.ProxysqlBootstrapVariables {
						// This is needed for preventing proxySQL keeping leader as reader
						psql.SetMonitorIsAlsoWriter(false)
					}
					updated = true
				}
			} else if s.IsSlaveOrSync() && s.State == rmcluster.StateSlave && !s.IsIgnored() && (s.PrevState == rmcluster.StateUnconn || s.PrevState == rmcluster.StateFailed) {
				err = psql.SetReader(misc.Unbracket(s.Host), s.Port)
				// if cluster.Conf.ProxysqlDebug {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlDbg, "Monitor ProxySQL setting reader standalone server %s", s.URL)
				// }
				if err != nil {
					cluster.SetState("ERR00072", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(config.ClusterError["ERR00072"], proxy.Name, s.URL, err), ErrFrom: "PRX", ServerUrl: proxy.Name})
				}
				updated = true
			} else if s.IsSlaveOrSync() && !IsBackendReader && !s.IsIgnored() {
				err = psql.AddServerAsReader(misc.Unbracket(s.Host), s.Port, "1", strconv.Itoa(s.ClusterGroup.Conf.PRXServersBackendMaxReplicationLag), strconv.Itoa(s.ClusterGroup.Conf.PRXServersBackendMaxConnections), strconv.Itoa(misc.Bool2Int(s.ClusterGroup.Conf.PRXServersBackendCompression)), proxy.UseSSL())
				if err != nil {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlErr, "ProxySQL could not add reader %s (%s)", s.URL, err)
				}
				updated = true
			} else if s.IsSlaveOrSync() && s != s.ClusterGroup.GetMaster() && isBackendWriter {
				// Drop slave from writer HG if exists
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlDbg, "Monitor ProxySQL drop slave in writer group from %s", s.URL)
				err = psql.DropWriter(misc.Unbracket(s.Host), s.Port)
				if err != nil {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlErr, "ProxySQL could not drop slave in writer in %s (%s)", s.URL, err)
				}
				updated = true
			}
		} //if bootstrap

		// //Set the alert if proxysql status is OFFLINE_SOFT
		if (bke.PrxStatus == "OFFLINE_SOFT" || bkeread.PrxStatus == "OFFLINE_SOFT") && !s.IsMaintenance {
			cluster.SetState("ERR00091", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(config.ClusterError["ERR00091"], proxy.Name, s.URL), ErrFrom: "PRX", ServerUrl: proxy.Name})
			// s.SwitchMaintenance()
		}

		if !cluster.Conf.ProxysqlBootstrap && s.IsLeader() && !IsBackendReader && (cluster.Configurator.HasProxyReadLeader() || (cluster.Configurator.HasProxyReadLeaderNoSlave() && (cluster.HasNoValidSlave() || !proxy.HasAvailableReader()))) {
			cluster.SetState("ERR00093", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(config.ClusterError["ERR00093"], proxy.Name), ErrFrom: "PRX", ServerUrl: proxy.Name})
		}

		leader := s.IsMaster()
		if cluster.Conf.TopologyStaging && proxy.IsStaging {
			leader = stagingsrv == s
		}

		// load the grants
		if leader && cluster.Conf.ProxysqlCopyGrants {
			myprxusermap, _, err := dbhelper.GetProxySQLUsers(psql.Connection, psql.UsersTable())
			if err != nil {
				cluster.SetState("ERR00053", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(config.ClusterError["ERR00053"], err), ErrFrom: "MON", ServerUrl: proxy.Name})
			}
			uniUsers := make(map[string]*dbhelper.Grant)
			dupUsers := make(map[string]string)

			users := s.Users.ToNewMap()
			if psql.Flavor == proxysql.FlavorPgSQL {
				// PostgreSQL does not expose passwords and ProxySQL needs the
				// clear one to authenticate on the backend: load the cluster
				// credential and the write heartbeat one only.
				pgUsers, conflict := cluster.ProxySQLClearUsers()
				if conflict {
					cluster.SetState("WARN0233", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(config.ClusterError["WARN0233"], proxy.Name, rmcluster.CredentialUserLabel("db-servers-credential")), ErrFrom: "PRX", ServerUrl: proxy.Name})
				}
				for _, u := range pgUsers {
					if u.Password != "" {
						uniUsers[u.User+":"+u.Password] = u
					}
				}
				users = nil
			}
			// a caching_sha2_password hash (MySQL 8.4+) is no use to ProxySQL: it cannot check a
			// client's login with it, nor log in to the backend for the client (#2360, seen on a
			// dev instance: every client login refused). A user whose password repman knows is
			// loaded with it; any other is not loaded, and named in WARN0319.
			known := make(map[string]string)
			if clear, _ := cluster.ProxySQLClearUsers(); len(clear) > 0 {
				for _, g := range clear {
					known[g.User] = g.Password
				}
			}
			var unusable []string
			for _, u := range users {
				if dbhelper.IsCachingSha2Hash(u.Password) {
					clear, ok := known[u.User]
					if !ok || clear == "" {
						// not loaded; named in WARN0319 unless it is no client of the proxy: the
						// MySQL system accounts (mysql.sys, mysql.session, …) and the replication user
						if !strings.HasPrefix(u.User, "mysql.") && u.User != cluster.GetRplUser() {
							unusable = append(unusable, u.User)
						}
						continue
					}
					cp := *u
					cp.Password = clear
					u = &cp
				}
				user, ok := uniUsers[u.User+":"+u.Password]
				if ok {
					dupUsers[user.User] = user.User
					cluster.SetState("ERR00057", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(config.ClusterError["ERR00057"], user.User), ErrFrom: "MON", ServerUrl: proxy.Name})
				} else {
					if u.Password != "" && u.Password != "invalid" {
						if u.User != cluster.GetDbUser() {
							uniUsers[u.User+":"+u.Password] = u
						} else if cluster.Conf.MonitorWriteHeartbeatCredential == "" {
							//  load the repman DB user in proxy beacause we don't have an extra user to query master
							uniUsers[u.User+":"+u.Password] = u
						}
					}
				}
			}
			if len(unusable) > 0 {
				sort.Strings(unusable)
				cluster.SetState("WARN0319", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(config.ClusterError["WARN0319"], proxy.Name, strings.Join(unusable, ", ")), ErrFrom: "PRX", ServerUrl: proxy.Name})
			}
			changedUser := false
			for _, user := range uniUsers {
				// copying the users into the proxy is the active's (#2544); the states above stay on both
				if !cluster.IsActive() {
					break
				}
				if _, ok := myprxusermap[user.User+":"+user.Password]; !ok {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlInfo, "Add ProxySQL user %s ", user.User)
					err := psql.AddUser(user.User, user.Password)
					if err != nil {
						cluster.SetState("ERR00054", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(config.ClusterError["ERR00054"], err), ErrFrom: "MON", ServerUrl: proxy.Name})
					} else {
						changedUser = true
					}
				}
			}
			if changedUser {
				psql.SaveMySQLUsersToDisk()
			}
		}
	} //end for each server

	proxy.BackendsWrite = bkWriters
	proxy.BackendsRead = bkReaders

	if updated {
		err = psql.LoadServersToRuntime()
		if err != nil {
			cluster.SetState("ERR00095", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(config.ClusterError["ERR00095"], proxy.GetURL(), err), ErrFrom: "PRX", ServerUrl: proxy.Name})
		} else {
			err = psql.SaveServersToDisk()
			if err != nil {
				cluster.SetState("ERR00096", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(config.ClusterError["ERR00096"], proxy.GetURL(), err), ErrFrom: "PRX", ServerUrl: proxy.Name})
			}
		}
	}
	proxy.QueryRules, err = psql.GetQueryRulesRuntime()
	if err != nil {
		cluster.SetState("WARN0092", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(config.ClusterError["WARN0092"], err), ErrFrom: "MON", ServerUrl: proxy.Name})
	}
	proxy.Variables, err = psql.GetVariables()
	if err != nil {
		cluster.SetState("WARN0098", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(config.ClusterError["WARN0098"], err), ErrFrom: "MON", ServerUrl: proxy.Name})
	}
	// setting the proxy's variables is the active's (#2544)
	if rmcluster.ClusterOf(proxy.ClusterGroup).Conf.ProxysqlBootstrapVariables && cluster.IsActive() {
		if proxy.Variables[strings.ToUpper(psql.Variable("multiplexing"))] == "TRUE" && !rmcluster.ClusterOf(proxy.ClusterGroup).Conf.ProxysqlMultiplexing {
			psql.SetMySQLVariable(psql.Variable("multiplexing"), "FALSE")
			psql.LoadMySQLVariablesToRuntime()
			if rmcluster.ClusterOf(proxy.ClusterGroup).Conf.ProxysqlSaveToDisk {
				psql.SaveMySQLVariablesToDisk()
			}
		}
		if proxy.Variables[strings.ToUpper(psql.Variable("multiplexing"))] == "FALSE" && rmcluster.ClusterOf(proxy.ClusterGroup).Conf.ProxysqlMultiplexing {

			psql.SetMySQLVariable(psql.Variable("multiplexing"), "TRUE")
			psql.LoadMySQLVariablesToRuntime()
			if rmcluster.ClusterOf(proxy.ClusterGroup).Conf.ProxysqlSaveToDisk {
				psql.SaveMySQLVariablesToDisk()
			}
		}
	}
	return nil
}

// A reader is available when ProxySQL has it ONLINE and the monitor does not
// see it Failed: a dead former primary moved to the readers by Failover() is
// not a reader, else the leader is added to and dropped from the readers at
// every tick.
func (proxy *ProxySQLProxy) HasAvailableReader() bool {
	for _, b := range proxy.BackendsRead {
		if b.PrxStatus == "ONLINE" && b.Status != rmcluster.StateFailed {
			return true
		}
	}
	return false
}

func (proxy *ProxySQLProxy) CountAvailableReaders() (n int) {
	for _, b := range proxy.BackendsRead {
		if b.PrxStatus == "ONLINE" && b.Status != rmcluster.StateFailed {
			n++
		}
	}
	return n
}

func (proxy *ProxySQLProxy) HasLeaderInReader() bool {
	for _, b := range proxy.BackendsRead {
		master := rmcluster.ClusterOf(proxy.GetCluster()).GetMaster()
		if master != nil && b.Host == master.Host && b.Port == master.Port && b.PrxStatus == "ONLINE" {
			return true
		}
	}
	return false
}

func (proxy *ProxySQLProxy) BackendsStateChange() {
	proxy.Refresh()
}

func (proxy *ProxySQLProxy) SetMaintenance(s proxies.Server) {
	cluster := rmcluster.ClusterOf(proxy.ClusterGroup)
	// TODO ? check if needed
	/*	if cluster.GetMaster() != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose,config.ConstLogModProxySQL,config.LvlErr, "ProxySQL set maintenance cancel for server %s:%s as proxysql as no leader", s.Host, s.Port)
			return
	} */
	if !cluster.Conf.ProxysqlOn {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlErr, "ProxySQL set maintenance cancel for server %s:%s as proxysql off in config", s.Host, s.Port)
		return
	}

	psql, err := proxy.Connect()
	if err != nil {
		cluster.SetState("ERR00051", state.State{ErrType: "ERROR", ErrDesc: fmt.Sprintf(config.ClusterError["ERR00051"], err), ErrFrom: "MON"})
		return
	}
	defer psql.Connection.Close()

	if s.IsMaintenance {
		err = psql.SetOfflineSoft(misc.Unbracket(s.Host), s.Port)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlErr, "ProxySQL could not set %s:%s as offline_soft (%s)", s.Host, s.Port, err)
		}
	} else {
		err = psql.SetOnlineSoft(misc.Unbracket(s.Host), s.Port)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlErr, "ProxySQL could not set %s:%s as online (%s)", s.Host, s.Port, err)
		}
	}
	err = psql.LoadServersToRuntime()
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlErr, "ProxySQL could not load servers to runtime (%s)", err)
	}
}

func (proxy *ProxySQLProxy) RotateMonitoringPasswords(password string) {
	cluster := rmcluster.ClusterOf(proxy.ClusterGroup)
	psql, err := proxy.Connect()
	if err != nil {
		cluster.SetState("ERR00051", state.State{ErrType: "ERROR", ErrDesc: fmt.Sprintf(config.ClusterError["ERR00051"], err), ErrFrom: "MON"})
		return
	}
	defer psql.Connection.Close()

	vars, err := psql.GetVariables()
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlErr, "ProxySQL could not get mysql variables (%s)", err)
	}
	mon_user := vars[strings.ToUpper(psql.Variable("monitor_username"))]
	//cluster.LogModulePrintf(cluster.Conf.Verbose,config.ConstLogModProxySQL,LvlInfo, "RotationMonitorPasswords user %s", user)
	//cluster.LogModulePrintf(cluster.Conf.Verbose,config.ConstLogModProxySQL,LvlInfo, "RotationMonitorPasswords dbUser %s", cluster.dbUser)
	err = psql.SetMySQLVariable(psql.Variable("monitor_password"), password)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlErr, "ProxySQL could not set mysql variables (%s)", err)
	}

	if mon_user != strings.ToUpper(cluster.GetDbUser()) {
		err = psql.SetMySQLVariable(psql.Variable("monitor_username"), cluster.GetDbUser())
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlErr, "ProxySQL could not set mysql variables (%s)", err)
		}
	}
	err = psql.LoadMySQLVariablesToRuntime()
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlErr, "ProxySQL could not load varibles to runtime (%s)", err)
	}

	err = psql.SaveMySQLVariablesToDisk()
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlErr, "ProxySQL could not save admin variables to disk (%s)", err)
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlInfo, "Password rotation is done for the proxySQL monitor")
}

func (proxy *ProxySQLProxy) RotateProxyPasswords(password string) {
	proxy.SetAdminCredentials(proxy.User, password)
}

// SetAdminCredentials logs in with the login replication-manager uses now and makes user:password
// ProxySQL's admin credential: a credential setting that changes the user writes the new user,
// not the current one with the new password.
func (proxy *ProxySQLProxy) SetAdminCredentials(user string, password string) {
	cluster := rmcluster.ClusterOf(proxy.ClusterGroup)
	psql, err := proxy.Connect()
	if err != nil {
		cluster.SetState("ERR00051", state.State{ErrType: "ERROR", ErrDesc: fmt.Sprintf(config.ClusterError["ERR00051"], err), ErrFrom: "MON"})
		return
	}
	defer psql.Connection.Close()

	err = psql.SetMySQLVariable("admin-admin_credentials", user+":"+password)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlErr, "ProxySQL could not set mysql variables (%s)", err)
	}

	err = psql.LoadAdminVariablesToRuntime()
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlErr, "ProxySQL could not load admin variables to runtime (%s)", err)
	}

	err = psql.SaveAdminVariablesToDisk()
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlErr, "ProxySQL could not save admin variables to disk (%s)", err)
	}
	proxy.Pass = password
}

func (proxy *ProxySQLProxy) Shutdown() {
	cluster := rmcluster.ClusterOf(proxy.ClusterGroup)
	psql, err := proxy.Connect()
	if err != nil {
		cluster.SetState("ERR00051", state.State{ErrType: "ERROR", ErrDesc: fmt.Sprintf(config.ClusterError["ERR00051"], err), ErrFrom: "MON"})
		return
	}
	defer psql.Connection.Close()

	err = psql.Shutdown()
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlErr, "ProxySQL could not shutdown (%s)", err)
	}
}

// AddShardHostGroup adds the sharding proxy's servers to this ProxySQL (AddShardProxy).
func (proxy *ProxySQLProxy) AddShardHostGroup(shard rmcluster.DatabaseProxy) {
	proxy.AddShardProxy(shard)
}

// AddShardingQueryRules sends the queries of schema.table to the sharding host group (999).
func (proxy *ProxySQLProxy) AddShardingQueryRules(schema string, table string) {
	var qr proxysql.QueryRule
	var qrs []proxysql.QueryRule
	qr.Id = misc.Hash("dml." + schema + "." + table)
	qr.Active = 1
	qr.Match_Pattern.String = "SELECT|DELETE|UPDATE|INSERT|REPLACE .* " + table + " .*"
	qr.Apply = 1
	qr.DestinationHostgroup.Int64 = 999
	qrs = append(qrs, qr)
	proxy.AddQueryRulesProxysql(qrs)
}

// TrackedQueryRules are the query rules read from this ProxySQL.
func (proxy *ProxySQLProxy) TrackedQueryRules() []proxysql.QueryRule {
	return proxy.QueryRules
}

// RotateAdminAndMonitorPasswords: the monitoring password, the admin one, then the credential.
func (proxy *ProxySQLProxy) RotateAdminAndMonitorPasswords(monitorPassword string, adminPassword string) {
	proxy.RotateMonitoringPasswords(monitorPassword)
	proxy.RotateProxyPasswords(adminPassword)
	proxy.SetCredential(proxy.User + ":" + adminPassword)
}

// SetAdminCredential sets the admin account and the credential, then restarts the proxy.
func (proxy *ProxySQLProxy) SetAdminCredential(credential string) {
	user, pass := misc.SplitPair(credential)
	proxy.SetAdminCredentials(user, pass)
	proxy.SetCredential(credential)
	proxy.SetCredential(credential)
	proxy.SetRestartCookie()
}

// InitOnActivation: the ProxySQL bootstrap writes nothing on a standby, so it runs again when
// the monitor becomes Active (#2544).
func (proxy *ProxySQLProxy) InitOnActivation() {
	proxy.Init()
}

// ProxyContainer: the ProxySQL image with its configuration file, its directory and its data.
func (proxy *ProxySQLProxy) ProxyContainer() rmcluster.ProxyContainer {
	binds := []rmcluster.ProxyBind{
		{Root: rmcluster.BindHost, Path: "/etc/localtime", Target: "/etc/localtime", Mode: "ro"},
		{Root: rmcluster.BindService, Path: "etc/proxysql/proxysql.cnf", Target: "/etc/proxysql.cnf", Mode: "rw"},
		{Root: rmcluster.BindService, Path: "etc/proxysql", Target: "/etc/proxysql", Mode: "rw"},
		{Root: rmcluster.BindService, Path: "data", Target: "/var/lib/proxysql", Mode: "rw"},
	}
	return rmcluster.ProxyContainer{
		Image:       "proxysql_img",
		PodBinds:    binds,
		VolumeBinds: binds,
		RunCommand:  "proxysql --initial -f -c /etc/proxysql.cnf",
	}
}

func (proxy *ProxySQLProxy) GetEnv() map[string]string {
	env := proxy.GetBaseEnv()
	return env
}

// OwnHost: a ProxySQL always gets its VM (OwnHostProxy).
func (proxy *ProxySQLProxy) OwnHost() bool { return true }
