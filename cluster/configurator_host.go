// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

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
	path, err := cluster.onPremiseBootstrapPath(cluster.Configurator.DBProduct(server.configVersion()))
	if err != nil {
		return err
	}
	redact := func(out string) string { return cluster.redactGuestOutput(server, out) }
	return cluster.onPremiseRunBootstrap(client, server.URL, server.GetSshEnv(), path, redact)
}

// hostScript is the local file of a database server's host script action (start, upgrade) a
// start or an upgrade sends over SSH: the setting's (onpremise-ssh-<action>-db-script) when set,
// else the one of the server's configuration archive for the host's architecture
// (bootstrap/<uname -m>/<action>, the overlay's host scripts of its product and delivery, read on
// the host over SSH: never guessed), the configuration rendered first when the archive lacks it;
// "" when there is none (the start then fails with a clear error).
func (cluster *Cluster) hostScript(server *ServerMonitor, action string, setting string) string {
	if setting != "" || server == nil || server.Datadir == "" {
		return setting
	}
	out, err := hostGuestRun(cluster, server.Host, "uname -m")
	arch := strings.TrimSpace(out)
	if err != nil || arch == "" || strings.ContainsAny(arch, "/. \n") {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "OnPremise %s of %s: the architecture of the host not read (uname -m: %q, %v)", action, server.URL, arch, err)
		return ""
	}
	rendered := filepath.Join(server.Datadir, "init", "bootstrap", arch, action)
	if st, err := os.Stat(rendered); err == nil && st.Mode().IsRegular() {
		return rendered
	}
	if server.ClusterGroup != nil {
		if err := server.GetDatabaseConfig(); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "OnPremise %s of %s: configuration not rendered: %s", action, server.URL, err)
		}
	}
	if st, err := os.Stat(rendered); err == nil && st.Mode().IsRegular() {
		return rendered
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "OnPremise %s of %s: the configuration archive has no bootstrap/%s/%s (the overlay's branch %s of the server's product)", action, server.URL, arch, action, cluster.Configurator.DBBootstrapDir())
	return ""
}
