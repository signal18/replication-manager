// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"errors"

	"github.com/helloyi/go-sshclient"
	"github.com/signal18/replication-manager/cluster/configurator"
	"github.com/signal18/replication-manager/config"
)

// The configuration step of a service on a host it reaches over SSH (on-premise, a VM): the
// configurator's bootstrap (configurator.RunHostBootstrap) fetches the configuration generated for
// the service, puts it in place and restarts the service. It is not an orchestrator action: it
// runs after the orchestrator's provision, which on-premise creates nothing and on a VM backend
// creates the VM (SERVICE_DESCRIPTION.md section 8).

// onPremiseBootstrapPath is the bootstrap of a service type under the cluster's database tags
// (Configurator.HostBootstrapPath).
func (cluster *Cluster) onPremiseBootstrapPath(typ string) string {
	return cluster.Configurator.HostBootstrapPath(typ)
}

// onPremiseRunBootstrap runs the bootstrap of path on the host client is connected to
// (configurator.RunHostBootstrap, the one way for a database server and a proxy).
func (cluster *Cluster) onPremiseRunBootstrap(client *sshclient.Client, url string, env string, path string, redact func(string) string) error {
	log := func(level string, format string, args ...interface{}) {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, level, format, args...)
	}
	return configurator.RunHostBootstrap(log, client, url, env, path, onPremiseBootstrapCommand, redact)
}

// applyDatabaseHostConfiguration runs the configuration bootstrap of a database server on its
// host over SSH, with its environment (GetSshEnv), its output masked (F10); it returns its error.
func (cluster *Cluster) applyDatabaseHostConfiguration(server *ServerMonitor) error {
	var client *sshclient.Client
	err := errors.New("OnPremise provisioning failed no server instance")
	if server != nil {
		client, err = cluster.onPremiseDial(server.Host)
	}
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "OnPremise provision database failed to connect : %s", err)
		return err
	}
	defer client.Close()
	redact := func(out string) string { return cluster.redactGuestOutput(server, out) }
	return cluster.onPremiseRunBootstrap(client, server.URL, server.GetSshEnv(), cluster.onPremiseBootstrapPath("mariadb"), redact)
}
