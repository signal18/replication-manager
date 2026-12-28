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
)

// OnPremiseProvisionBootsrapProxy runs the on-premise bootstrap of a proxy on its host
// (onPremiseBootstrapPath of its type: proxysql, haproxy), the way a database server's runs
// (onPremiseRunBootstrap): the proxy's environment (GetSshEnv: the API URL and login the database
// servers get, the DR URLs, the proxy's host and port) and the command go to one shell on its
// input, so the API password never shows in the host's process list; the output is logged with the
// secrets masked (F10). It replaces a command line that carried the password in clear and the
// public API URL (api-public-url) instead of the one the database hosts already reach.
func (cluster *Cluster) OnPremiseProvisionBootsrapProxy(server DatabaseProxy, client *sshclient.Client) error {
	path, err := cluster.onPremiseBootstrapPath(configurator.Product(server.GetType()))
	if err != nil {
		return err
	}
	redact := func(out string) string { return cluster.redactGuestSecrets(out, server.GetPass()) }
	if err := cluster.onPremiseRunBootstrap(client, server.GetURL(), server.GetSshEnv(), path, redact); err != nil {
		return fmt.Errorf("OnPremise bootstrap of %s via SSH (%s): %w", server.GetURL(), path, err)
	}
	return nil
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
