// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"errors"
	"os"
	"path/filepath"

	"github.com/helloyi/go-sshclient"
	"github.com/signal18/replication-manager/cluster/configurator"
	"github.com/signal18/replication-manager/config"
)

// The configuration step of a service on a host it reaches over SSH (on-premise, a VM): the
// configurator's bootstrap (configurator.RunHostBootstrap) fetches the configuration generated for
// the service, puts it in place and restarts the service. It is not an orchestrator action: it
// runs after the orchestrator's provision, which on-premise creates nothing and on a VM backend
// creates the VM (SERVICE_DESCRIPTION.md section 8).

// onPremiseBootstrapPath is the host bootstrap of product the configurator selects
// (configurator.SelectDelivery) for the orchestrator's delivery kind, the database tags filling the
// OS family and the binary package the orchestrator does not tell. A product without one (an app)
// is a clear error, logged at the orchestrator module.
func (cluster *Cluster) onPremiseBootstrapPath(product configurator.Product) (string, error) {
	path, err := configurator.SelectDelivery(cluster.Configurator.HostDelivery(product, cluster.Orchestrator().Traits().Delivery))
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "OnPremise provisioning: %s", err)
	}
	return path, err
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
	path, err := cluster.onPremiseBootstrapPath(configurator.ProductMariaDB)
	if err != nil {
		return err
	}
	redact := func(out string) string { return cluster.redactGuestOutput(server, out) }
	return cluster.onPremiseRunBootstrap(client, server.URL, server.GetSshEnv(), path, redact)
}

// hostScript is the local file of a database server's host script action (start, upgrade) a
// start or an upgrade sends over SSH: the setting's (onpremise-ssh-<action>-db-script) when set,
// else the one of the server's configuration archive (init/host/mariadb/<action>, the moduleset's
// host scripts rendered for its tags, the same build as the served one) when the archive holds it,
// else builtin, today's served file.
func (cluster *Cluster) hostScript(server *ServerMonitor, action string, setting string, builtin string) string {
	if setting != "" || server == nil || server.Datadir == "" {
		return builtin
	}
	rendered := filepath.Join(server.Datadir, "init", "init", "host", string(configurator.ProductMariaDB), action)
	if st, err := os.Stat(rendered); err == nil && st.Mode().IsRegular() {
		return rendered
	}
	return builtin
}
