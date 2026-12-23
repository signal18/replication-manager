package haproxy

import (
	"bytes"
	"io"
	"os"
	"strings"

	rmcluster "github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
)

// OnPremiseProvisionService (HostInstalledProxy, OnPremiseProvisionHaProxyService before its move
// from the cluster package) installs, on the proxy's host, the configuration
// replication-manager generates for an HAProxy: its on-premise bootstrap
// (repository/<distribution>/haproxy) writes it where the distribution's service reads it
// (/etc/haproxy/haproxy.cfg: the runtime API configuration, or the external-check one and its
// checks with haproxy-mode = externalcheck, from REPLICATION_MANAGER_HAPROXY_MODE), after haproxy
// -c accepted it, then enables and restarts the service and fails unless it runs. The haproxy
// package is the host's (a VM replication-manager creates gets it, guestPackagesScript). It
// replaces a sequence that removed /etc/haproxy/haproxy.cfg and copied /bootstrap/etc/haproxy.cfg,
// a file no bootstrap wrote (there was no HAProxy bootstrap): every on-premise HAProxy provisioning
// failed. Returns its result to its one caller (design 2.2).
func (prx *HaproxyProxy) OnPremiseProvisionService() error {
	cluster := rmcluster.ClusterOf(prx.ClusterGroup)
	client, err := cluster.OnPremiseConnectProxyToProvision(prx)
	if err != nil {
		return err
	}
	defer client.Close()
	return cluster.OnPremiseProvisionBootsrapProxy(prx, client)
}

// OnPremiseUnprovisionService (HostInstalledProxy): returns its result to its one caller (design 2.2).
func (prx *HaproxyProxy) OnPremiseUnprovisionService() {
	// nothing to remove on the host
}

// OnPremiseStopService stops HAProxy on its host (HostInstalledProxy).
func (server *HaproxyProxy) OnPremiseStopService() error {
	cluster := rmcluster.ClusterOf(server.ClusterGroup)
	var strOut string
	var err error
	server.SetWaitStartCookie()
	client, err := cluster.OnPremiseConnectProxy(server)
	if err != nil {
		return err
	}
	defer client.Close()
	if cluster.Conf.OnPremiseSSHStopProxyScript == "" {
		out, err := client.Cmd("systemctl stop haproxy").SmartOutput()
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
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "OnPremise Stop Haproxy  : %s", strOut)
	return nil
}

// OnPremiseStartService starts HAProxy on its host (HostInstalledProxy).
func (server *HaproxyProxy) OnPremiseStartService() error {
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
		out, err := client.Cmd("systemctl start haproxy").SmartOutput()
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

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "OnPremise start HaProxy  : %s", strOut)
	return nil
}
