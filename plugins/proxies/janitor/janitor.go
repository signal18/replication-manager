package janitor

import (
	"errors"
	"fmt"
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
		Type: config.ConstProxyJanitor,
		New: func(placement int, cluster proxies.Cluster, host string) proxies.DatabaseProxy {
			return NewProxyJanitor(placement, rmcluster.ClusterOf(cluster), host)
		},
		Empty: func() proxies.DatabaseProxy { return new(ProxyJanitor) },
	})
}

// compile-time: the capabilities it declares (cluster/prx_capability.go)
var (
	_ rmcluster.DatabaseProxy = (*ProxyJanitor)(nil)
)

type ProxyJanitor struct {
	rmcluster.Proxy
}

func NewProxyJanitor(placement int, cluster *rmcluster.Cluster, proxyHost string) *ProxyJanitor {
	conf := cluster.Conf
	prx := new(ProxyJanitor)
	prx.Name = proxyHost
	prx.Host = proxyHost
	prx.Type = config.ConstProxyJanitor
	prx.Port = conf.ProxyJanitorAdminPort
	prx.ReadWritePort, _ = strconv.Atoi(conf.ProxyJanitorPort)
	prx.User = cluster.Conf.ProxyJanitorUser
	prx.Pass = cluster.Conf.GetDecryptedValue("proxyjanitor-password")
	prx.WritePort, _ = strconv.Atoi(conf.ProxyJanitorPort)
	prx.ReadPort, _ = strconv.Atoi(conf.ProxyJanitorPort)

	//	prx.SetPlacement(placement, conf.ProvProxAgents, conf.SlapOSProxyJanitorPartitions, conf.ProxyJanitorHostsIPV6)

	/*	if conf.ProvNetCNI {
		if conf.ClusterHead == "" {
			prx.Host = prx.Host + "." + cluster.Name + ".svc." + conf.ProvOrchestratorCluster
		} else {
			prx.Host = prx.Host + "." + conf.ClusterHead + ".svc." + conf.ProvOrchestratorCluster
		}
	}*/

	prx.Pass = cluster.Conf.GetDecryptedPassword("proxyjanitor-password", prx.Pass)

	return prx
}

func (proxy *ProxyJanitor) AddFlags(flags *pflag.FlagSet, conf *config.Config) {

	flags.BoolVar(&conf.ProxyJanitorDebug, "proxyjanitor-debug", true, "Extra info on monitoring backend")
	flags.IntVar(&conf.ProxyJanitorLogLevel, "log-level-proxyjanitor", 1, "Log level for monitoring backed")
	flags.StringVar(&conf.ProxyJanitorHosts, "proxyjanitor-servers", "", "ProxyJanitor hosts")
	flags.StringVar(&conf.ProxyJanitorHostsIPV6, "proxyjanitor-servers-ipv6", "", "ProxyJanitor extra IPV6 bind for interfaces")
	flags.StringVar(&conf.ProxyJanitorPort, "proxyjanitor-port", "3306", "ProxyJanitor read/write proxy port")
	flags.StringVar(&conf.ProxyJanitorAdminPort, "proxyjanitor-admin-port", "6032", "ProxyJanitor admin interface port")
	flags.StringVar(&conf.ProxyJanitorUser, "proxyjanitor-user", "external", "ProxyJanitor admin user")
	flags.StringVar(&conf.ProxyJanitorPassword, "proxyjanitor-password", "admin", "ProxyJanitor admin password")
	flags.StringVar(&conf.ProxyJanitorBinaryPath, "proxyjanitor-binary-path", "/usr/sbin/proxysql", "proxysql binary location")
}

func (proxy *ProxyJanitor) Connect() (proxysql.ProxySQL, error) {
	psql := proxysql.ProxySQL{
		User:     proxy.User,
		Password: proxy.Pass,
		Host:     proxy.Host,
		Port:     proxy.Port,
		WriterHG: "0",
		Weight:   "1",
	}
	if err := psql.Connect(); err != nil {
		return psql, err
	}
	psql.GetHostgroupFromJanitorDomain(proxy.GetJanitorDomain())

	return psql, nil
}

func (proxy *ProxyJanitor) UseSSL() string {
	if rmcluster.ClusterOf(proxy.ClusterGroup).Configurator.HaveTag(configurator.TypeDB, "ssl") || rmcluster.ClusterOf(proxy.ClusterGroup).HaveDBTLSCert || rmcluster.ClusterOf(proxy.ClusterGroup).HaveAutoTLS {
		return "1"
	}
	return "0"
}

func (proxy *ProxyJanitor) AddShardProxy(shardproxy rmcluster.DatabaseProxy) {
	cluster := rmcluster.ClusterOf(proxy.ClusterGroup)

	psql, err := proxy.Connect()
	if err != nil {
		cluster.SetState("ERR00051", state.State{ErrType: "ERROR", ErrDesc: fmt.Sprintf(config.ClusterError["ERR00051"], err), ErrFrom: "MON"})
		return
	}
	defer psql.Connection.Close()
	psql.AddShardServer(misc.Unbracket(shardproxy.GetHost()), shardproxy.GetPort(), proxy.UseSSL())
}

func (proxy *ProxyJanitor) AddQueryRulesProxysql(rules []proxysql.QueryRule) error {
	cluster := rmcluster.ClusterOf(proxy.ClusterGroup)

	psql, err := proxy.Connect()
	if err != nil {
		cluster.SetState("ERR00051", state.State{ErrType: "ERROR", ErrDesc: fmt.Sprintf(config.ClusterError["ERR00051"], err), ErrFrom: "MON"})
		return err
	}
	defer psql.Connection.Close()
	err = psql.AddQueryRules(rules)
	return err
}

func (proxy *ProxyJanitor) Init() {
	cluster := rmcluster.ClusterOf(proxy.ClusterGroup)
	if cluster.Conf.ProxyJanitorHosts == "" {
		return
	}

	psql, err := proxy.Connect()
	if err != nil {
		cluster.SetState("ERR00051", state.State{ErrType: "ERROR", ErrDesc: fmt.Sprintf(config.ClusterError["ERR00051"], err), ErrFrom: "MON"})
		return
	}
	defer psql.Connection.Close()

	/*	if cluster.Conf.ProxysqlBootstrapHG {
		psql.AddHostgroups(cluster.Name)
	} */
	//	proxy.Refresh()
	//	return
	for _, s := range cluster.Proxies {
		if s.GetType() != config.ConstProxyJanitor {
			if s.GetState() == rmcluster.StateUnconn || s.IsIgnored() {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxyJanitor, config.LvlErr, "ProxyJanitor add backend %s as offline (%s)", s.GetURL(), err)
				err = psql.AddOfflineServer(misc.Unbracket(s.GetHost()), strconv.Itoa(s.GetWritePort()), proxy.UseSSL())
				if err != nil {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxyJanitor, config.LvlErr, "ProxyJanitor could not add backend %s as offline (%s)", s.GetURL(), err)
				}
			} else {
				//weight string, max_replication_lag string, max_connections string, compression string
				psql.Weight = s.GetJanitorWeight()
				err = psql.AddServerAsWriter(misc.Unbracket(s.GetHost()), strconv.Itoa(s.GetWritePort()), proxy.UseSSL())

				// if cluster.Conf.LogLevel > 2 || cluster.Conf.ProxysqlDebug {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxyJanitor, config.LvlWarn, "ProxyJanitor init backend  %s with state %s ", s.GetURL(), s.GetState())
				// }
			}
		}
	}
	err = psql.LoadServersToRuntime()
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxyJanitor, config.LvlErr, "ProxyJanitor could not load servers to runtime (%s)", err)
	}
	psql.SaveServersToDisk()

}

func (proxy *ProxyJanitor) CertificatesReload() error {
	cluster := rmcluster.ClusterOf(proxy.ClusterGroup)
	psql, err := proxy.Connect()
	if err != nil {
		cluster.SetState("ERR00051", state.State{ErrType: "ERROR", ErrDesc: fmt.Sprintf(config.ClusterError["ERR00051"], err), ErrFrom: "MON"})
		return err
	}
	defer psql.Connection.Close()
	err = psql.ReloadTLS()
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxyJanitor, config.LvlErr, "Reload TLS failed %s", err)
		return err
	}
	return nil
}

func (proxy *ProxyJanitor) Failover() {

}

func (proxy *ProxyJanitor) GetJanitorDomain() string {
	cluster := rmcluster.ClusterOf(proxy.ClusterGroup)
	return cluster.Name + "." + cluster.Conf.Cloud18SubDomain + "-" + cluster.Conf.Cloud18SubDomainZone + "." + cluster.Conf.Cloud18Domain
}

func (proxy *ProxyJanitor) Refresh() error {
	//return nil
	cluster := rmcluster.ClusterOf(proxy.ClusterGroup)
	if cluster.Conf.ProxyJanitorHosts == "" {
		return errors.New("No proxy janitor hosts defined")
	}

	// if cluster.Conf.LogLevel > 9 {
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxyJanitor, config.LvlDbg, "ProxyJanitor port : %s, user %s, pass %s\n", proxy.Port, proxy.User, proxy.Pass)
	// }

	psql, err := proxy.Connect()
	if err != nil {
		cluster.SetState("ERR00051", state.State{ErrType: "ERROR", ErrDesc: fmt.Sprintf(config.ClusterError["ERR00051"], err), ErrFrom: "MON"})
		cluster.StateMachine.CopyOldStateFromUnknowServer(proxy.Name)
		return err
	}
	defer psql.Connection.Close()
	proxy.SetVersion(psql.GetVersion())

	var updated bool
	proxy.BackendsWrite = nil
	proxy.BackendsRead = nil

	for _, s := range cluster.Proxies {
		if s.GetType() != config.ConstProxyJanitor {
			isFoundBackendWrite := true
			proxysqlHostgroup, proxysqlServerStatus, proxysqlServerConnections, proxysqlByteOut, proxysqlByteIn, proxysqlLatency, err := psql.GetStatsForHostWrite(misc.Unbracket(s.GetHost()), strconv.Itoa(s.GetWritePort()))
			var bke = rmcluster.Backend{
				Host:           s.GetHost(),
				Port:           strconv.Itoa(s.GetWritePort()),
				Status:         s.GetState(),
				PrxName:        s.GetURL(),
				PrxStatus:      proxysqlServerStatus,
				PrxConnections: strconv.Itoa(proxysqlServerConnections),
				PrxByteIn:      strconv.Itoa(proxysqlByteOut),
				PrxByteOut:     strconv.Itoa(proxysqlByteIn),
				PrxLatency:     strconv.Itoa(proxysqlLatency),
				PrxHostgroup:   proxysqlHostgroup,
			}

			if err != nil {
				//	cluster.LogModulePrintf(cluster.Conf.Verbose,config.ConstLogModProxyJanitor,config.LvlErr, "Backend %s:%s not found error:%s ", misc.Unbracket(s.GetHost()), strconv.Itoa(s.GetWritePort()), err)
				isFoundBackendWrite = false
			} else {
				proxy.BackendsWrite = append(proxy.BackendsWrite, bke)
			}

			// nothing should be done if no bootstrap
			if cluster.IsDiscovered() {
				// if ProxyJanitor and replication-manager states differ, resolve the conflict

				// if proxy writer set offline in ProxyJanitor

				if s.GetPrevState() == rmcluster.StateUnconn || s.GetPrevState() == rmcluster.StateFailed || (len(proxy.BackendsWrite) == 0 || !isFoundBackendWrite) {
					// if the proxy comes back from a previously failed or standalone state, reintroduce it in
					// the appropriate HostGroup
					errstr := ""
					if err != nil {
						errstr = err.Error()
					}
					cluster.SetState("ERR00071", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(config.ClusterError["ERR00071"], proxy.Name, s.GetURL(), errstr), ErrFrom: "PRX", ServerUrl: proxy.Name})
					if psql.ExistAsWriterOrOffline(misc.Unbracket(s.GetHost()), strconv.Itoa(s.GetWritePort())) {
						err = psql.SetOnline(misc.Unbracket(s.GetHost()), strconv.Itoa(s.GetWritePort()))
						if err != nil {
							cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxyJanitor, config.LvlErr, "Monitor ProxyJanitor setting online failed proxy %s", s.GetURL())
						}
					} else {
						//scenario restart with failed leader
						psql.Weight = s.GetJanitorWeight()
						_ = psql.AddServerAsWriter(misc.Unbracket(s.GetHost()), strconv.Itoa(s.GetWritePort()), proxy.UseSSL())
					}
					updated = true

				}
			} //if bootstrap
		}

	} //end for each proxy
	// load the grants
	s := rmcluster.ClusterOf(proxy.GetCluster()).GetMaster()
	if s != nil {
		myprxusermap, _, err := dbhelper.GetProxySQLUsers(psql.Connection, "mysql_users")
		if err != nil {
			cluster.SetState("ERR00053", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(config.ClusterError["ERR00053"], err), ErrFrom: "MON", ServerUrl: proxy.Name})
		}
		uniUsers := make(map[string]*dbhelper.Grant)
		dupUsers := make(map[string]string)

		for _, u := range s.Users.ToNewMap() {

			//		cluster.LogModulePrintf(cluster.Conf.Verbose,config.ConstLogModProxyJanitor,LvlInfo, " %s,  %s", u.User, cluster.Name+".")
			if !strings.Contains(u.User, cluster.Name+".") && !strings.Contains(u.User, "mysql.") && !strings.Contains(u.Host, "localhost") {

				user, ok := s.Users.CheckAndGet("'" + u.User + "@" + proxy.GetJanitorDomain() + "'@'" + u.Host + "'")
				if !ok {
					//		cluster.LogModulePrintf(cluster.Conf.Verbose,config.ConstLogModProxyJanitor,config.LvlErr, "lookup %s %s%v", u.User, proxy.GetJanitorDomain(), s.Users)
					// create domain user in master
					logs, err := dbhelper.DuplicateUserPassword(s.Conn, s.DBVersion, u.User, u.Host, u.User+"@"+proxy.GetJanitorDomain())
					cluster.LogSQL(logs, err, cluster.GetElectedMaster().URL, "Add Janitor user to leader", config.LvlDbg, "Refresh ProxyJanitor")

				}
				user, ok = uniUsers[u.User+":"+u.Password]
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
		}
		changedUser := false
		for _, user := range uniUsers {
			if _, ok := myprxusermap[user.User+"@"+proxy.GetJanitorDomain()+":"+user.Password]; !ok {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxyJanitor, config.LvlInfo, "Add ProxyJanitor user %s ", user.User+"@"+proxy.GetJanitorDomain())
				err := psql.AddUser(user.User+"@"+proxy.GetJanitorDomain(), user.Password)
				psql.AddFastRouting(user.User+"@"+proxy.GetJanitorDomain(), "replication_manager_schema", strconv.FormatUint(rmcluster.ClusterOf(proxy.GetCluster()).GetUniqueId(), 10))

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

	if updated {
		err = psql.LoadServersToRuntime()
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxyJanitor, config.LvlErr, "ProxyJanitor could not load servers to runtime (%s)", err)
		} else {
			err = psql.SaveServersToDisk()
			if err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxyJanitor, config.LvlErr, "ProxyJanitor could not save servers to disk (%s)", err)
			}
		}
	}
	/*proxy.QueryRules, err = psql.GetQueryRulesRuntime()
	if err != nil {
		cluster.SetState("WARN0092", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(config.ClusterError["WARN0092"], err), ErrFrom: "MON", ServerUrl: proxy.Name})
	}*/
	proxy.Variables, err = psql.GetVariables()
	if err != nil {
		cluster.SetState("WARN0098", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(config.ClusterError["WARN0098"], err), ErrFrom: "MON", ServerUrl: proxy.Name})
	}

	if proxy.Variables["MYSQL-MULTIPLEXING"] == "TRUE" {
		psql.SetMySQLVariable("MYSQL-MULTIPLEXING", "FALSE")
		psql.LoadMySQLVariablesToRuntime()
		psql.SaveMySQLVariablesToDisk()

	}

	return nil
}

func (proxy *ProxyJanitor) HasAvailableReader() bool {
	for _, b := range proxy.BackendsRead {
		if b.PrxStatus == "ONLINE" {
			return true
		}
	}
	return false
}

func (proxy *ProxyJanitor) HasLeaderInReader() bool {
	for _, b := range proxy.BackendsRead {
		master := rmcluster.ClusterOf(proxy.GetCluster()).GetMaster()
		if master != nil && b.Host == master.Host && b.Port == master.Port {
			return true
		}
	}
	return false
}

func (proxy *ProxyJanitor) BackendsStateChange() {
	//proxy.Refresh()
}

func (proxy *ProxyJanitor) SetMaintenance(s proxies.Server) {

}

func (proxy *ProxyJanitor) RotateMonitoringPasswords(password string) {
	cluster := rmcluster.ClusterOf(proxy.ClusterGroup)
	psql, err := proxy.Connect()
	if err != nil {
		cluster.SetState("ERR00051", state.State{ErrType: "ERROR", ErrDesc: fmt.Sprintf(config.ClusterError["ERR00051"], err), ErrFrom: "MON"})
		return
	}
	defer psql.Connection.Close()

	vars, err := psql.GetVariables()
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxyJanitor, config.LvlErr, "ProxyJanitor could not get mysql variables (%s)", err)
	}
	mon_user := vars["MYSQL-MONITOR_USERNAME"]
	//cluster.LogModulePrintf(cluster.Conf.Verbose,config.ConstLogModProxyJanitor,LvlInfo, "RotationMonitorPasswords user %s", user)
	//cluster.LogModulePrintf(cluster.Conf.Verbose,config.ConstLogModProxyJanitor,LvlInfo, "RotationMonitorPasswords dbUser %s", cluster.dbUser)
	err = psql.SetMySQLVariable("mysql-monitor_password", password)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxyJanitor, config.LvlErr, "ProxyJanitor could not set mysql variables (%s)", err)
	}

	if mon_user != strings.ToUpper(cluster.GetDbUser()) {
		err = psql.SetMySQLVariable("mysql-monitor_username", cluster.GetDbUser())
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxyJanitor, config.LvlErr, "ProxyJanitor could not set mysql variables (%s)", err)
		}
	}
	err = psql.LoadMySQLVariablesToRuntime()
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxyJanitor, config.LvlErr, "ProxyJanitor could not load varibles to runtime (%s)", err)
	}

	err = psql.SaveMySQLVariablesToDisk()
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxyJanitor, config.LvlErr, "ProxyJanitor could not save admin variables to disk (%s)", err)
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxyJanitor, config.LvlInfo, "Password rotation is done for the proxySQL monitor")
}

func (proxy *ProxyJanitor) RotateProxyPasswords(password string) {
	cluster := rmcluster.ClusterOf(proxy.ClusterGroup)
	psql, err := proxy.Connect()
	if err != nil {
		cluster.SetState("ERR00051", state.State{ErrType: "ERROR", ErrDesc: fmt.Sprintf(config.ClusterError["ERR00051"], err), ErrFrom: "MON"})
		return
	}
	defer psql.Connection.Close()

	err = psql.SetMySQLVariable("admin-admin_credentials", proxy.User+":"+password)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxyJanitor, config.LvlErr, "ProxyJanitor could not set mysql variables (%s)", err)
	}

	err = psql.LoadAdminVariablesToRuntime()
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxyJanitor, config.LvlErr, "ProxyJanitor could not load admin variables to runtime (%s)", err)
	}

	err = psql.SaveAdminVariablesToDisk()
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxyJanitor, config.LvlErr, "ProxyJanitor could not save admin variables to disk (%s)", err)
	}

}

func (proxy *ProxyJanitor) Shutdown() {
	cluster := rmcluster.ClusterOf(proxy.ClusterGroup)
	psql, err := proxy.Connect()
	if err != nil {
		cluster.SetState("ERR00051", state.State{ErrType: "ERROR", ErrDesc: fmt.Sprintf(config.ClusterError["ERR00051"], err), ErrFrom: "MON"})
		return
	}
	defer psql.Connection.Close()

	err = psql.Shutdown()
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxyJanitor, config.LvlErr, "ProxyJanitor could not shutdown (%s)", err)
	}
}
