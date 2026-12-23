// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017 Signal 18 SARL
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"errors"
	"fmt"

	"github.com/helloyi/go-sshclient"
	"github.com/signal18/replication-manager/cluster/configurator"
	"github.com/signal18/replication-manager/config"
)

func (cluster *Cluster) OnPremiseProvisionBootsrapProxy(server DatabaseProxy, client *sshclient.Client) error {
	adminuser := "admin"
	adminpassword := "repman"
	if user, ok := cluster.GetAPIUsers()[adminuser]; ok {
		adminpassword = user.Password
	}
	envs := "export REPLICATION_MANAGER_URL=\"" + cluster.Conf.APIPublicURL + "\""
	envs += " REPLICATION_MANAGER_USER=\"" + adminuser + "\""
	envs += " REPLICATION_MANAGER_PASSWORD=\"" + adminpassword + "\""
	envs += " REPLICATION_MANAGER_HOST_NAME=\"" + server.GetHost() + "\""
	envs += " REPLICATION_MANAGER_HOST_PORT=\"" + server.GetPort() + "\""
	envs += " REPLICATION_MANAGER_CLUSTER_NAME=\"" + cluster.Name + "\""
	envs += " REPLICATION_MANAGER_URL_DR=\"" + cluster.bootstrapDRURLs() + "\""
	// One script path: the rpm and package variants used to be appended to the
	// debian command instead of replacing it.
	path := "repository/debian/" + server.GetType()
	if cluster.Configurator.HaveTag(configurator.TypeDB, "rpm") {
		path = "repository/redhat/" + server.GetType()
	}
	if cluster.Configurator.HaveTag(configurator.TypeDB, "package") {
		path = "package/linux/" + server.GetType()
	}
	cmd := envs + " && " + onPremiseBootstrapCommand(path) // main URL, then the DR ones (bootstrap_dr.go)

	out, err := client.Cmd(cmd).SmartOutput()
	if err != nil {
		return errors.New("OnPremise Bootsrap via SSH %s" + err.Error())
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "OnPremise Bootsrap  : %s", string(out))
	return nil
}

// onPremiseConnectProxyToProvision opens the SSH connection a proxy's provisioning installs it
// through. Without OnPremiseConnectProxy's failover check: the cluster's provisioning holds the
// failover state for its whole run (ProvisionServices), proxies included, so that check refused
// every on-premise proxy of a cluster provisioning ("cancel during connect", seen on the lab); the
// database path dropped the same check before (OnPremiseConnect, host_session.go).
func (cluster *Cluster) onPremiseConnectProxyToProvision(prx DatabaseProxy) (*sshclient.Client, error) {
	return cluster.onPremiseDial(prx.GetHost())
}

func (cluster *Cluster) OnPremiseConnectProxy(server DatabaseProxy) (*sshclient.Client, error) {

	if cluster.IsInFailover() {
		return nil, errors.New("OnPremise Provisioning cancel during connect")
	}
	return cluster.onPremiseDial(server.GetHost())
}

// OnPremiseProvisionProxyService provisions a proxy over SSH. On a backend that drives the hosts
// with prov-proxy-host-template set, the VM of a ProxySQL proxy is created first
// (provisionHostFirst, as for a database server; proxyGetsHost); a sharding proxy's database
// server takes the database path below.
func (cluster *Cluster) OnPremiseProvisionProxyService(pri DatabaseProxy) error {
	if proxyGetsHost(pri) {
		if err := cluster.provisionHostFirst(ProxyHost(pri)); err != nil {
			return err
		}
	}
	pri.GetProxyConfig()

	if prx, ok := pri.(*MariadbShardProxy); ok {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "Bootstrap MariaDB Sharding Cluster")
		// Source name will equal to cluster name
		srv, _ := cluster.newServerMonitor(prx.Host+":"+prx.GetPort(), prx.User, prx.Pass, true, "", cluster.Name)
		err := srv.Refresh()
		if err == nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn, "Can connect to requested signal18 sharding proxy")
			//that's ok a sharding proxy can be decalre in multiple cluster , should not block provisionning
			return nil
		}
		srv.ClusterGroup = cluster
		// sends nothing: this proxy's result is its one send below (#2628); the Refresh is the check
		perr := cluster.onPremiseServices().ProvisionDatabaseService(srv)
		if perr != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Bootstrap MariaDB Sharding Cluster provisioning: %s", perr)
		}
		err = srv.Refresh()
		if err != nil && perr != nil {
			err = fmt.Errorf("%w (its provisioning failed: %v)", err, perr)
		}
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Bootstrap MariaDB Sharding Cluster Failed")
			return err
		}
		srv.Close()
		cluster.ShardProxyBootstrap(prx)
	}

	if prx, ok := pri.(*ProxySQLProxy); ok {
		err := cluster.OnPremiseProvisionProxySQLService(prx)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Bootstrap Proxysql Failed")
			return err
		}
	}

	if prx, ok := pri.(*HaproxyProxy); ok {
		err := cluster.OnPremiseProvisionHaProxyService(prx)
		return err
	}

	return nil
}

// OnPremiseUnprovisionProxyService unprovisions a proxy; on a backend that drives the hosts, the
// VM it created for the proxy is destroyed after (unprovisionHostAfter, as for a database
// server: only a VM carrying the cluster's tag).
func (cluster *Cluster) OnPremiseUnprovisionProxyService(pri DatabaseProxy) error {
	// a shard proxy's database server: an on-premise host keeps its database, nothing to remove
	// (the on-premise UnprovisionDatabaseService only reports, and the result is the one send below)

	if prx, ok := pri.(*HaproxyProxy); ok {
		cluster.OnPremiseUnprovisionHaProxyService(prx)
	}

	if prx, ok := pri.(*ProxySQLProxy); ok {
		cluster.OnPremiseUnprovisionProxySQLService(prx)
	}

	if !proxyGetsHost(pri) {
		return nil
	}
	return cluster.unprovisionHostAfter(ProxyHost(pri))
}

func (cluster *Cluster) OnPremiseStartProxyService(pri DatabaseProxy) error {
	var err error
	if prx, ok := pri.(*MariadbShardProxy); ok {
		err = cluster.onPremiseServices().StartDatabaseService(prx.ShardProxy)
	}

	if prx, ok := pri.(*HaproxyProxy); ok {
		err = cluster.OnPremiseStartHaProxyService(prx)
	}

	if prx, ok := pri.(*ProxySQLProxy); ok {
		err = cluster.OnPremiseStartProxySQLService(prx)
	}

	return err
}

func (cluster *Cluster) OnPremiseStopProxyService(pri DatabaseProxy) error {
	var err error
	if prx, ok := pri.(*MariadbShardProxy); ok {
		err = prx.ShardProxy.Shutdown()
	}

	if prx, ok := pri.(*HaproxyProxy); ok {
		err = cluster.OnPremiseStopHaproxyService(prx)
	}
	if prx, ok := pri.(*ProxySQLProxy); ok {
		err = cluster.OnPremiseStopProxySQLService(prx)
	}

	return err
}
