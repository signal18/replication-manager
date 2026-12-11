// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017 Signal 18 Cloud SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"fmt"
	"github.com/signal18/replication-manager/cluster/configurator"
	"os"
	"strings"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/misc"
)

func (cluster *Cluster) RemoveServerFromIndex(index int) {
	if index >= 0 && index < len(cluster.Servers) && cluster.Servers[index] != nil {
		cluster.Servers[index].Release()
	}
	newServers := make([]*ServerMonitor, 0)
	newServers = append(newServers, cluster.Servers[:index]...)
	newServers = append(newServers, cluster.Servers[index+1:]...)
	cluster.Servers = newServers

	// The removed server's canonical DB log paths no longer belong to any
	// current server; close any writers cached for them (see
	// pruneStaleDBLogWriters -- other still-valid entries are left alone).
	cluster.pruneStaleDBLogWriters()
}

func (cluster *Cluster) RemoveServerMonitor(host string, port string) error {
	newServers := make([]*ServerMonitor, 0)
	newList := make([]string, 0)
	index := -1
	var dropped *ServerMonitor
	//Find the index
	for i, srv := range cluster.Servers {

		//Skip the server
		if srv.Host == host && srv.Port == port {
			index = i
			dropped = srv
			continue
		}

		newServers = append(newServers, srv)
		newList = append(newList, srv.HostCnf)
	}

	if index >= 0 && cluster.inImmutableServerList(dropped) {
		// the entry it was made from is in the system config list (a short name there, the
		// server's FQDN here): refused, nothing removed, in memory either
		return fmt.Errorf("server %s:%s: %w", host, port, ErrServerListImmutable)
	}
	if index >= 0 {
		cluster.Conf.Hosts = strings.Join(newList, ",")
		cluster.recordServerRemoved(dropped.HostCnf, cluster.Conf.Hosts)
		cluster.StateMachine.SetFailoverState()
		cluster.Lock()
		cluster.Servers = newServers
		cluster.Unlock()
		cluster.StateMachine.RemoveFailoverState()
		dropped.Release() // its tailers, watchers and binlog stream leave with it
		// Same as RemoveServerFromIndex: the removed server's canonical DB
		// log paths no longer belong to any current server, so close any
		// writers cached for them.
		cluster.pruneStaleDBLogWriters()
		cluster.RunDropMonitorScript(cluster.monitorHookDatabase(host, port, dropped))
	} else {
		return fmt.Errorf("host with address %s:%s: %w", host, port, ErrServerNotFound)
	}
	return nil
}

func (cluster *Cluster) CancelRollingRestart() error {
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "API receive cancel rolling restart")
	for _, pr := range cluster.Proxies {
		pr.DelRestartCookie()
	}
	for _, db := range cluster.Servers {
		db.DelRestartCookie()
	}
	return nil
}

func (cluster *Cluster) CancelRollingReprov() error {
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "API receive cancel rolling re-provision")
	for _, pr := range cluster.Proxies {
		pr.DelReprovisionCookie()
	}
	for _, db := range cluster.Servers {
		db.DelReprovisionCookie()
	}
	return nil
}

func (cluster *Cluster) DropDBTag(dtag string, dynamic bool) {

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Dropping database tag %s ", dtag)
	cluster.markTagChanged(dtag)
	if cluster.Conf.ProvDBApplyDynamicConfig || dynamic {
		for _, srv := range cluster.Servers {
			cmd := "mariadb_default"
			if !srv.IsMariaDB() {
				cmd = "mysql_default"
			}
			srv.GetDatabaseConfig()
			_, needrestart := srv.ExecScriptSQL(strings.Split(srv.GetDatabaseDynamicConfig(dtag, cmd), ";"))
			if needrestart {
				if dtag == "nosplitpath" {
					srv.SetConfigPathCookie()
				} else {
					srv.SetRestartCookie()
				}
			}
		}
	}

	changed := cluster.DropDBTagConfig(dtag)
	if changed {
		if !cluster.Conf.ProvDBApplyDynamicConfig {
			if dtag == "nosplitpath" {
				cluster.SetDBConfigPathCookie()
			} else {
				cluster.SetDBRestartCookie()
			}
		}

		cluster.SetConfigChangeCookie()
	}

}

func (cluster *Cluster) DropDBTagConfig(dtag string) bool {
	changed := cluster.Configurator.DropTag(configurator.TypeDB, dtag)
	cluster.Conf.ProvTags = strings.Join(cluster.Configurator.Tags(configurator.TypeDB), ",")
	cluster.SetClusterCredentialsFromConfig()
	return changed
}

func (cluster *Cluster) DropProxyTag(dtag string) {
	cluster.Configurator.DropTag(configurator.TypeProxy, dtag)
	cluster.Conf.ProvProxTags = strings.Join(cluster.Configurator.Tags(configurator.TypeProxy), ",")
	cluster.SetClusterCredentialsFromConfig()
	cluster.SetProxiesRestartCookie()
}

func (cluster *Cluster) RemoveProxyMonitor(prx string, host string, port string) error {
	newProxies := make([]DatabaseProxy, 0)
	index := -1
	var prxhost string
	var dropped DatabaseProxy
	for i, pr := range cluster.Proxies {
		if pr.GetHost() == host && pr.GetPort() == port {
			index = i
			dropped = pr
			prxhost = pr.GetName() // use name since host might be altered by provNetCNI
			break                  // found the proxy
		}
	}
	if index >= 0 {
		cluster.StateMachine.SetFailoverState()
		cluster.Lock()
		if len(cluster.Proxies) > 1 {
			newProxies = append(cluster.Proxies[:index], cluster.Proxies[index+1:]...)
		}
		cluster.Proxies = newProxies

		switch prx {
		case config.ConstProxyHaproxy:
			cluster.Conf.HaproxyHosts = misc.RemoveFromList(cluster.Conf.HaproxyHosts, prxhost)
		case config.ConstProxyMaxscale:
			cluster.Conf.MxsHost = misc.RemoveFromList(cluster.Conf.MxsHost, prxhost)
		case config.ConstProxySqlproxy:
			cluster.Conf.ProxysqlHosts = misc.RemoveFromList(cluster.Conf.ProxysqlHosts, prxhost)
		case config.ConstProxySpider:
			cluster.Conf.MdbsProxyHosts = misc.RemoveFromList(cluster.Conf.MdbsProxyHosts, prxhost)
		}
		cluster.Unlock()
		cluster.StateMachine.RemoveFailoverState()
		releaseProxyMonitor(dropped)
		cluster.RunDropMonitorScript(cluster.monitorHookProxy(prx, host, port, dropped))
	} else {
		return fmt.Errorf("proxy with address %s:%s: %w", host, port, ErrServerNotFound)
	}

	return nil
}

func (cluster *Cluster) DelWaitDBACredCookie() {
	for _, srv := range cluster.Servers {
		srv.DelWaitDBACredCookie()
	}
}

func (cluster *Cluster) DelWaitSponsorCredCookie() {
	for _, srv := range cluster.Servers {
		srv.DelWaitSponsorCredCookie()
	}
}

func (cluster *Cluster) RemoveAppMonitor(host string, port string) error {
	newApps := make([]*App, 0)
	app, index := cluster.GetAppByHostPort(host, port)
	if app == nil {
		return fmt.Errorf("app with address %s:%s: %w", host, port, ErrServerNotFound)
	}

	appcnf := app.GetAppConfig()
	if index >= 0 {
		cluster.StateMachine.SetFailoverState()
		cluster.Lock()
		if len(cluster.Apps) > 1 {
			newApps = append(cluster.Apps[:index], cluster.Apps[index+1:]...)
		}
		cluster.Apps = newApps
		cluster.bumpAppListVersion()
		for i, a := range cluster.Conf.Apps {
			if a == appcnf {
				if len(cluster.Conf.Apps) > 1 {
					cluster.Conf.Apps = append(cluster.Conf.Apps[:i], cluster.Conf.Apps[i+1:]...)
				} else {
					cluster.Conf.Apps = make([]*config.AppConfig, 0)
				}
				os.Rename(cluster.WorkingDir+"/apps/"+app.GetName()+".toml", cluster.WorkingDir+"/apps/"+app.GetName()+"toml.bak")
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Removed app %s from cluster", app.GetName())
				break
			}
		}
		cluster.Unlock()
		cluster.Save() // the app leaves the cluster's config (APP_CONFIG_SECTION.md)
		cluster.StateMachine.RemoveFailoverState()
		// What the app left on the gateway and in the DNS goes with it (curepipe
		// 2026-10-02: a dropped app kept its HAProxy fragment and its CNAME), and so does
		// its provision cookie, so a new app of the same name starts clean.
		if cluster.GetOrchestrator() == config.ConstOrchestratorOpenSVC {
			if err := cluster.withdrawGatewayRoutes(app); err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Drop app %s: gateway routes not withdrawn: %s", app.GetName(), err)
			}
			if appcnf != nil && appcnf.Deployment != nil {
				for _, route := range appcnf.Deployment.Routes {
					if route.CName == "" {
						continue
					}
					if _, managed := cluster.ManagedHostCNAME(route.CName); managed {
						if err := cluster.BashScriptDeprovDNS(route.CName); err != nil {
							cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Drop app %s: CNAME %s not removed: %s", app.GetName(), route.CName, err)
						}
					}
				}
			}
		}
		cluster.revokeAppAPIToken(appcnf) // its API token (#2158) goes with it
		app.DelProvisionCookie()
		cluster.RunDropMonitorScript(cluster.monitorHookApp(appcnf, app))
	} else {
		return fmt.Errorf("app with address %s:%s: %w", host, port, ErrServerNotFound)
	}

	return nil
}
