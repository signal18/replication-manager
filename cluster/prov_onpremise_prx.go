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

// OnPremiseProvisionBootsrapProxy runs the on-premise bootstrap of a proxy on its host
// (onPremiseBootstrapPath of its type: proxysql, haproxy), the way a database server's runs
// (onPremiseRunBootstrap): the proxy's environment (GetSshEnv: the API URL and login the database
// servers get, the DR URLs, the proxy's host and port) and the command go to one shell on its
// input, so the API password never shows in the host's process list; the output is logged with the
// secrets masked (F10). It replaces a command line that carried the password in clear and the
// public API URL (api-public-url) instead of the one the database hosts already reach.
func (cluster *Cluster) OnPremiseProvisionBootsrapProxy(server DatabaseProxy, client *sshclient.Client) error {
	path := cluster.onPremiseBootstrapPath(server.GetType())
	redact := func(out string) string { return cluster.redactGuestSecrets(out, server.GetPass()) }
	if err := cluster.onPremiseRunBootstrap(client, server.GetURL(), server.GetSshEnv(), path, redact); err != nil {
		return fmt.Errorf("OnPremise bootstrap of %s via SSH (%s): %w", server.GetURL(), path, err)
	}
	return nil
}

// onPremiseBootstrapPath is the on-premise bootstrap of a service type (mariadb, proxysql,
// haproxy) under static/configurator/onpremise: repository/debian/<type>, repository/redhat/<type>
// with the rpm database tag, package/linux/<type> with the package tag. One path: the rpm and
// package variants used to be appended to the debian command instead of replacing it.
func (cluster *Cluster) onPremiseBootstrapPath(typ string) string {
	path := "repository/debian/" + typ
	if cluster.Configurator.HaveTag(configurator.TypeDB, "rpm") {
		path = "repository/redhat/" + typ
	}
	if cluster.Configurator.HaveTag(configurator.TypeDB, "package") {
		path = "package/linux/" + typ
	}
	return path
}

// onPremiseConnectProxyToProvision opens the SSH connection a proxy's provisioning installs it
// through. Without OnPremiseConnectProxy's failover check: the cluster's provisioning holds the
// failover state for its whole run (ProvisionServices), proxies included, so that check refused
// every on-premise proxy of a cluster provisioning ("cancel during connect", seen on the lab); the
// database path dropped the same check before (OnPremiseConnect).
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
// with prov-proxy-host-template set, the VM of a proxy the on-premise path installs (ProxySQL,
// HAProxy: proxyGetsHost) is created first (provisionHostFirst, as for a database server); a
// sharding proxy's database server takes the database path below.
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
		perr := cluster.onPremiseProvisionDatabase(srv)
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
	// (OnPremiseUnprovisionDatabaseService only reports, and the result is the one send below)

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
		err = cluster.OnPremiseStartDatabaseService(prx.ShardProxy)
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
