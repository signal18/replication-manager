// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"regexp"
	"strings"

	"github.com/helloyi/go-sshclient"
	"github.com/signal18/replication-manager/cluster/configurator"
	"github.com/signal18/replication-manager/cluster/hostsession"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/orchestrators"
	"github.com/signal18/replication-manager/plugins/orchestrators/onpremise"
)

// onPremiseOrchestrator is the adapter of the on-premise (SSH) backend to the Orchestrator
// interface: the backend itself is plugins/orchestrators/onpremise, which sees the cluster only
// through onPremiseHost. This file is the only one of the cluster package that imports it
// (TestOrchestratorBackendImportedByItsAdapterOnly). What stays here is the cluster's part of each
// call: the VM of a backend that drives the hosts (proxmox) around a database's provisioning, the
// change-script resizer, the layouts, and the proxy services (prov_onpremise_prx.go, which still
// branch on the proxy kinds). A host has no service definition, no shared secret, no container:
// those operations answer ErrOrchestratorNotSupported.
type onPremiseOrchestrator struct {
	unsupportedOrchestrator
	cluster *Cluster
	name    string // the backends built over this one (proxmox, script) name themselves with it
	backend *onpremise.Backend
}

var _ Orchestrator = (*onPremiseOrchestrator)(nil)

func newOnPremiseOrchestrator(cluster *Cluster, name string) *onPremiseOrchestrator {
	o := &onPremiseOrchestrator{cluster: cluster, name: name, backend: onpremise.New(onPremiseHost{cluster}, name)}
	o.unsupportedOrchestrator.orch = o
	return o
}

// onPremiseServices is the on-premise backend's own service operations, without the client's
// action scripts: the sharding proxy paths of prov_onpremise_prx.go run its database server's
// provisioning and start through it, as they called the on-premise functions before.
func (cluster *Cluster) onPremiseServices() *onPremiseOrchestrator {
	return newOnPremiseOrchestrator(cluster, config.ConstOrchestratorOnPremise)
}

// onPremiseDatabase is server as the backend sees it; a nil server stays nil (an interface
// holding a nil pointer is not nil).
func onPremiseDatabase(server *ServerMonitor) orchestrators.Database {
	if server == nil {
		return nil
	}
	return server
}

func (o *onPremiseOrchestrator) Name() string               { return o.backend.Name() }
func (o *onPremiseOrchestrator) Type() string               { return o.backend.Type() }
func (o *onPremiseOrchestrator) Traits() OrchestratorTraits { return o.backend.Traits() }

// DatabaseResizer: the client change-script, a restart when none is set.
func (o *onPremiseOrchestrator) DatabaseResizer() (ResourceResizer, error) {
	return scriptResizer{o.cluster}, nil
}

func (o *onPremiseOrchestrator) Layout(server *ServerMonitor) ServiceLayout {
	return o.cluster.databaseLayout(server)
}

func (o *onPremiseOrchestrator) ProxyLayout(prx DatabaseProxy) ServiceLayout {
	return o.cluster.proxyLayout(prx)
}

// Check lists the nodes: the hosts answer on SSH when onpremise-ssh is on.
func (o *onPremiseOrchestrator) Check() error {
	_, err := o.Nodes()
	return err
}

func (o *onPremiseOrchestrator) Nodes() ([]Agent, error) { return o.backend.Nodes() }

// ProvisionDatabaseService runs the bootstrap of a database server over SSH and returns its
// result (design 2.2). On a backend that drives the hosts the server's VM is created first
// (provisionHostFirst, prov_host_guest.go).
func (o *onPremiseOrchestrator) ProvisionDatabaseService(server *ServerMonitor) error {
	if err := o.cluster.provisionHostFirst(DatabaseHost(server)); err != nil {
		return err
	}
	return o.backend.ProvisionDatabase(onPremiseDatabase(server))
}

// UnprovisionDatabaseService: an on-premise host keeps its database; on a backend that drives
// the hosts, the VM it created for the server is destroyed (unprovisionHostAfter,
// prov_host_guest.go).
func (o *onPremiseOrchestrator) UnprovisionDatabaseService(server *ServerMonitor) error {
	return o.cluster.unprovisionHostAfter(DatabaseHost(server))
}

func (o *onPremiseOrchestrator) StartDatabaseService(server *ServerMonitor) error {
	return o.backend.StartDatabase(onPremiseDatabase(server))
}

func (o *onPremiseOrchestrator) StopDatabaseService(server *ServerMonitor) error {
	return o.backend.StopDatabase(onPremiseDatabase(server))
}

// UpgradeDatabaseService runs the onpremise-ssh-upgrade-db-script.
func (o *onPremiseOrchestrator) UpgradeDatabaseService(server *ServerMonitor) error {
	return o.backend.UpgradeDatabase(onPremiseDatabase(server))
}

func (o *onPremiseOrchestrator) ProvisionProxyService(prx DatabaseProxy) error {
	return o.cluster.OnPremiseProvisionProxyService(prx)
}

func (o *onPremiseOrchestrator) UnprovisionProxyService(prx DatabaseProxy) error {
	return o.cluster.OnPremiseUnprovisionProxyService(prx)
}

func (o *onPremiseOrchestrator) StartProxyService(prx DatabaseProxy) error {
	return o.cluster.OnPremiseStartProxyService(prx)
}

func (o *onPremiseOrchestrator) StopProxyService(prx DatabaseProxy) error {
	return o.cluster.OnPremiseStopProxyService(prx)
}

// TerminalCommand is the SSH login on the service's host, as server_tty.go builds it.
func (o *onPremiseOrchestrator) TerminalCommand(req TerminalRequest) (TerminalCommand, error) {
	return o.backend.TerminalCommand(req), nil
}

// onPremiseHost is the cluster as the on-premise backend sees it (onpremise.Host).
type onPremiseHost struct{ cluster *Cluster }

var _ onpremise.Host = onPremiseHost{}

func (h onPremiseHost) Log(level string, format string, args ...interface{}) {
	h.cluster.LogModulePrintf(h.cluster.Conf.Verbose, config.ConstLogModOrchestrator, level, format, args...)
}

func (h onPremiseHost) SSH() hostsession.Config { return h.cluster.hostSessionConfig() }

func (h onPremiseHost) Databases() []orchestrators.Database {
	dbs := make([]orchestrators.Database, len(h.cluster.Servers))
	for i, server := range h.cluster.Servers {
		dbs[i] = onPremiseDatabase(server)
	}
	return dbs
}

func (h onPremiseHost) HaveDBTag(tag string) bool {
	return h.cluster.Configurator.HaveTag(configurator.TypeDB, tag)
}

func (h onPremiseHost) StartDatabaseScript() string {
	return h.cluster.Configurator.GetSshStartDBScript()
}

func (h onPremiseHost) UpgradeDatabaseScript() string {
	return h.cluster.Configurator.GetSshUpgradeDBScript()
}

func (h onPremiseHost) BootstrapCommand(path string) string { return onPremiseBootstrapCommand(path) }

// RedactGuestOutput: every Database the adapter hands the backend is a *ServerMonitor.
func (h onPremiseHost) RedactGuestOutput(db orchestrators.Database, out string) string {
	server, _ := db.(*ServerMonitor)
	return h.cluster.redactGuestOutput(server, out)
}

// onPremiseBootstrapPath is the on-premise bootstrap of a service type (onpremise.BootstrapPath),
// under the cluster's database tags.
func (cluster *Cluster) onPremiseBootstrapPath(typ string) string {
	return onpremise.BootstrapPath(typ, func(tag string) bool { return cluster.Configurator.HaveTag(configurator.TypeDB, tag) })
}

// onPremiseRunBootstrap runs the on-premise bootstrap of path on the host client is connected
// to (onpremise.RunBootstrap, the one way for a database server and a proxy).
func (cluster *Cluster) onPremiseRunBootstrap(client *sshclient.Client, url string, env string, path string, redact func(string) string) error {
	return onpremise.RunBootstrap(onPremiseHost{cluster: cluster}, client, url, env, path, onPremiseBootstrapCommand, redact)
}

// guestBearer is an API token a guest script traced (the bootstrap's set -x prints its calls).
var guestBearer = regexp.MustCompile(`Bearer [^\s'"]+`)

// redactGuestOutput masks, in what a guest script printed, the secrets GetSshEnv gave it: the
// database password, the API password, the jobs key, and the API tokens it got with them (F10).
func (cluster *Cluster) redactGuestOutput(server *ServerMonitor, out string) string {
	if server == nil {
		return cluster.redactGuestSecrets(out)
	}
	return cluster.redactGuestSecrets(out, server.Pass)
}

// redactGuestSecrets masks, in what a guest script printed, the service's own secrets (a database
// server's password, a proxy's admin password), the API password and the jobs key GetSshEnv gives
// the scripts, and the API tokens they got with them (F10).
func (cluster *Cluster) redactGuestSecrets(out string, own ...string) string {
	out = guestBearer.ReplaceAllString(out, "Bearer ****")
	secrets := append(append([]string{}, own...), cluster.GetJobsKey())
	if user, ok := cluster.GetAPIUsers()["admin"]; ok {
		secrets = append(secrets, user.Password)
	}
	for _, s := range secrets {
		if len(s) >= 4 {
			out = strings.ReplaceAll(out, s, "****")
		}
	}
	return out
}
