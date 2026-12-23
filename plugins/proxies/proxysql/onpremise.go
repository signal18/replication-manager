package proxysql

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	rmcluster "github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
)

// onPremiseProxySQLApplyConfig makes the ProxySQL service run on the configuration the bootstrap
// wrote (/etc/proxysql/proxysql.cnf, the bootstrap's CONFIG_DIR): the packaged service reads
// /etc/proxysql.cnf, and ProxySQL reads its configuration file only without a configuration
// database (/var/lib/proxysql/proxysql.db, which its start by the bootstrap created from the
// packaged file). It replaces a sequence that copied from /bootstrap, which the bootstrap had
// already removed, then removed /etc/proxysql.cnf and ran "proxysql –initial" (an en dash: not the
// option), leaving ProxySQL on the packaged configuration.
const onPremiseProxySQLApplyConfig = `set -e; test -f /etc/proxysql/proxysql.cnf; systemctl stop proxysql; ` +
	`cp -f /etc/proxysql/proxysql.cnf /etc/proxysql.cnf; chown proxysql:proxysql /etc/proxysql.cnf 2>/dev/null || true; ` +
	`rm -f /var/lib/proxysql/proxysql.db; systemctl start proxysql; systemctl is-active proxysql`

// OnPremiseProvisionService installs ProxySQL on its host over SSH (HostInstalledProxy): its
// bootstrap, then onPremiseProxySQLApplyConfig. Moved unchanged from the cluster package
// (OnPremiseProvisionProxySQLService and its caller's error line); returns its result to its one
// caller (design 2.2).
func (prx *ProxySQLProxy) OnPremiseProvisionService() error {
	err := prx.onPremiseProvisionService()
	if err != nil {
		cluster := rmcluster.ClusterOf(prx.ClusterGroup)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Bootstrap Proxysql Failed")
	}
	return err
}

func (prx *ProxySQLProxy) onPremiseProvisionService() error {
	cluster := rmcluster.ClusterOf(prx.ClusterGroup)
	client, err := cluster.OnPremiseConnectProxyToProvision(prx)
	if err != nil {
		return err
	}
	defer client.Close()
	err = cluster.OnPremiseProvisionBootsrapProxy(prx, client)
	if err != nil {
		return err
	}
	out, err := client.Cmd(onPremiseProxySQLApplyConfig).SmartOutput()
	if err != nil {
		return fmt.Errorf("ProxySQL configuration of %s not applied: %w (%s)", prx.GetURL(), err, strings.TrimSpace(string(out)))
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "OnPremise Provisioning  : %s", string(out))
	return nil
}

// OnPremiseUnprovisionService (HostInstalledProxy): returns its result to its one caller (design 2.2).
func (prx *ProxySQLProxy) OnPremiseUnprovisionService() {
	// nothing to remove on the host
}

// OnPremiseStopService stops ProxySQL on its host (HostInstalledProxy).
func (server *ProxySQLProxy) OnPremiseStopService() error {
	cluster := rmcluster.ClusterOf(server.ClusterGroup)
	var strOut string
	var err error
	server.SetWaitStopCookie()
	client, err := cluster.OnPremiseConnectProxy(server)
	if err != nil {
		return err
	}
	defer client.Close()
	if cluster.Conf.OnPremiseSSHStopProxyScript == "" {
		out, err := client.Cmd("systemctl stop proxysql").SmartOutput()
		if err != nil {
			return err
		}
		strOut = string(out)
	} else {
		var stdout, stderr bytes.Buffer

		srcpath := cluster.Conf.OnPremiseSSHStopProxyScript
		filerc, err2 := os.Open(srcpath)
		if err2 != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxy, config.LvlErr, "Failed to load start script %s for SSH, err : %s", srcpath, err2.Error())
			return err2

		}
		defer filerc.Close()

		envBuf := strings.NewReader(server.GetSshEnv())
		r := io.MultiReader(envBuf, filerc)

		if err = client.Shell().SetStdio(r, &stdout, &stderr).Start(); err != nil {
			return err
		}
		strOut = stdout.String()
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "OnPremise stop ProxySQL  : %s", strOut)
	return nil
}

// OnPremiseStartService starts ProxySQL on its host (HostInstalledProxy).
func (server *ProxySQLProxy) OnPremiseStartService() error {
	cluster := rmcluster.ClusterOf(server.ClusterGroup)
	var strOut string
	var err error
	server.SetWaitStartCookie()

	client, err := cluster.OnPremiseConnectProxy(server)
	if err != nil {
		return err
	}
	defer client.Close()

	if cluster.Conf.OnPremiseSSHStartProxyScript == "" {
		out, err := client.Cmd("systemctl start proxysql").SmartOutput()
		if err != nil {
			return err
		}
		strOut = string(out)
	} else {
		var stdout, stderr bytes.Buffer

		srcpath := cluster.Conf.OnPremiseSSHStartProxyScript
		filerc, err2 := os.Open(srcpath)
		if err2 != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxy, config.LvlErr, "Failed to load start script %s for SSH, err : %s", srcpath, err2.Error())
			return errors.New("Cancel dbjob can't open script")

		}
		defer filerc.Close()

		envBuf := strings.NewReader(server.GetSshEnv())
		r := io.MultiReader(envBuf, filerc)

		if err = client.Shell().SetStdio(r, &stdout, &stderr).Start(); err != nil {
			return err
		}
		strOut = stdout.String()
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "OnPremise start ProxySQL  : %s", strOut)
	return nil
}
