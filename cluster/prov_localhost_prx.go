// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import "github.com/signal18/replication-manager/config"

func (cluster *Cluster) LocalhostProvisionProxyService(pri DatabaseProxy) error {
	pri.GetProxyConfig()

	if prx, ok := pri.(*MariadbShardProxy); ok {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "Bootstrap MariaDB Sharding Cluster")
		// Source name will equal to cluster name
		srv, _ := cluster.newServerMonitor(prx.Host+":"+prx.GetPort(), prx.User, prx.Pass, true, "", cluster.Name)
		err := srv.Refresh()
		if err == nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn, "Can connect to requested signal18 sharding proxy")
			//that's ok a sharding proxy can be decalre in multiple cluster , should not block provisionning
			cluster.errorChan <- err
			return nil
		}
		srv.ClusterGroup = cluster
		err = cluster.localhostProvisionDatabase(srv) // sends nothing: this proxy's result is the one send below
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Bootstrap MariaDB Sharding Cluster Failed")
			cluster.errorChan <- err
			return err
		}
		srv.Close()
		cluster.ShardProxyBootstrap(prx)
	}

	if prx, ok := pri.(*ProxySQLProxy); ok {
		err := cluster.LocalhostProvisionProxySQLService(prx)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Bootstrap Proxysql Failed")
			cluster.errorChan <- err
			return err
		}
	}

	if prx, ok := pri.(*HaproxyProxy); ok {
		err := cluster.LocalhostProvisionHaProxyService(prx)
		cluster.errorChan <- err
		return err
	}

	cluster.errorChan <- nil
	return nil
}

// LocalhostUnprovisionProxyService reports one result on errorChan: the helpers below send
// nothing (#2628), the first error of the proxy's removal is the result.
func (cluster *Cluster) LocalhostUnprovisionProxyService(pri DatabaseProxy) error {
	var err error
	if prx, ok := pri.(*MariadbShardProxy); ok {
		err = cluster.localhostUnprovisionDatabase(prx.ShardProxy)
	}

	if prx, ok := pri.(*HaproxyProxy); ok {
		err = cluster.LocalhostUnprovisionHaProxyService(prx)
	}

	if prx, ok := pri.(*ProxySQLProxy); ok {
		err = cluster.LocalhostUnprovisionProxySQLService(prx)
	}

	cluster.errorChan <- err
	return err
}

func (cluster *Cluster) LocalhostStartProxyService(pri DatabaseProxy) error {
	if prx, ok := pri.(*MariadbShardProxy); ok {
		prx.ShardProxy.Shutdown()
	}

	if prx, ok := pri.(*HaproxyProxy); ok {
		cluster.LocalhostStartHaProxyService(prx)
	}

	if prx, ok := pri.(*ProxySQLProxy); ok {
		cluster.LocalhostStartProxySQLService(prx)
	}

	// a start returns its result: nothing reads errorChan for it, a send there blocked this
	// goroutine for good and was read by the next provisioning of the cluster (#2628)
	return nil
}

func (cluster *Cluster) LocalhostStopProxyService(pri DatabaseProxy) error {
	if prx, ok := pri.(*HaproxyProxy); ok {
		cluster.LocalhostStopHaProxyService(prx)
	}
	if prx, ok := pri.(*ProxySQLProxy); ok {
		cluster.LocalhostStopProxySQLService(prx)
	}

	return nil
}
