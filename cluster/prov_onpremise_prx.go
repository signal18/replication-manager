// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017 Signal 18 SARL
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"errors"
	"fmt"
	"github.com/signal18/replication-manager/cluster/configurator"
	"strconv"

	"github.com/helloyi/go-sshclient"
	sshcli "github.com/helloyi/go-sshclient"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/misc"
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

func (cluster *Cluster) OnPremiseConnectProxy(server DatabaseProxy) (*sshclient.Client, error) {

	if cluster.IsInFailover() {
		return nil, errors.New("OnPremise Provisioning cancel during connect")
	}
	if !cluster.Conf.OnPremiseSSH {
		return nil, errors.New("onpremise-ssh disable ")
	}

	user, password := misc.SplitPair(cluster.Conf.GetDecryptedValue("onpremise-ssh-credential"))

	key := cluster.OnPremiseGetSSHKey()
	if password != "" {
		client, err := sshcli.DialWithPasswd(misc.Unbracket(server.GetHost())+":"+strconv.Itoa(cluster.Conf.OnPremiseSSHPort), user, password)
		if err != nil {
			return nil, fmt.Errorf("OnPremise Provisioning via SSH %s %s", err.Error(), key)
		}
		return client, nil
	} else {
		client, err := sshcli.DialWithKey(misc.Unbracket(server.GetHost())+":"+strconv.Itoa(cluster.Conf.OnPremiseSSHPort), user, key)
		if err != nil {
			return nil, errors.New("OnPremise Provisioning via SSH %s" + err.Error())
		}
		return client, nil
	}
}

func (cluster *Cluster) OnPremiseProvisionProxyService(pri DatabaseProxy) error {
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
		cluster.OnPremiseProvisionDatabaseService(srv)
		err = srv.Refresh()
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Bootstrap MariaDB Sharding Cluster Failed")
			cluster.errorChan <- err
			return err
		}
		srv.Close()
		cluster.ShardProxyBootstrap(prx)
	}

	if prx, ok := pri.(*ProxySQLProxy); ok {
		err := cluster.OnPremiseProvisionProxySQLService(prx)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Bootstrap Proxysql Failed")
			cluster.errorChan <- err
			return err
		}
	}

	if prx, ok := pri.(*HaproxyProxy); ok {
		err := cluster.OnPremiseProvisionHaProxyService(prx)
		cluster.errorChan <- err
		return err
	}

	cluster.errorChan <- nil
	return nil
}

func (cluster *Cluster) OnPremiseUnprovisionProxyService(pri DatabaseProxy) error {
	if prx, ok := pri.(*MariadbShardProxy); ok {
		cluster.OnPremiseUnprovisionDatabaseService(prx.ShardProxy)
	}

	if prx, ok := pri.(*HaproxyProxy); ok {
		cluster.OnPremiseUnprovisionHaProxyService(prx)
	}

	if prx, ok := pri.(*ProxySQLProxy); ok {
		cluster.OnPremiseUnprovisionProxySQLService(prx)
	}

	cluster.errorChan <- nil
	return nil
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

	cluster.errorChan <- err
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
