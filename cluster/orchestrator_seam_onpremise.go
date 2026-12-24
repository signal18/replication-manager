// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"regexp"
	"strings"

	"github.com/signal18/replication-manager/cluster/configurator"
	"github.com/signal18/replication-manager/cluster/hostsession"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/orchestrators"
	"github.com/signal18/replication-manager/plugins/orchestrators/onpremise"
)

// The seam of the on-premise (SSH) backend (plugins/orchestrators/onpremise Orchestrator, which
// implements the Service itself, the proxy services included): the cluster as the backend sees it
// (onPremiseHost: the logger, the SSH login, the servers, the scripts, the masking of their
// output), the handles of the database servers and proxies it acts on (they wrap *ServerMonitor
// and the proxies and call the cluster's code: the VM of a backend that drives the hosts, the
// configurator's step), and the composition with the cluster-side part every host backend shares
// (hostSide: the layouts, the change-script resizer). This file is the only one of the cluster
// package that imports the backend (TestOrchestratorBackendImportedByItsAdapterOnly).

// hostSide is the cluster-side part of the host backends (on-premise, localhost, SlapOS, the VM
// backends): the layouts today's getters compute and the change-script resizer, whose signatures
// carry the cluster's types.
type hostSide struct{ cluster *Cluster }

func (h hostSide) Layout(server *ServerMonitor) ServiceLayout {
	return h.cluster.databaseLayout(server)
}

func (h hostSide) ProxyLayout(prx DatabaseProxy) ServiceLayout { return h.cluster.proxyLayout(prx) }

// DatabaseResizer: the client change-script, a restart when none is set.
func (h hostSide) DatabaseResizer() (ResourceResizer, error) { return scriptResizer{h.cluster}, nil }

// onPremiseOrchestrator is the on-premise backend composed with its cluster-side part. The
// backends built over it (proxmox, script) name themselves with it: name is theirs, and the
// not-supported answers name the embedding backend.
type onPremiseOrchestrator struct {
	backendOrchestrator
	hostSide
	hostUnsupported
	cluster *Cluster
	name    string
}

var _ Orchestrator = (*onPremiseOrchestrator)(nil)

func newOnPremiseOrchestrator(cluster *Cluster, name string) *onPremiseOrchestrator {
	o := &onPremiseOrchestrator{cluster: cluster, name: name, hostSide: hostSide{cluster}}
	o.hostUnsupported = hostUnsupported{&unsupportedOrchestrator{orch: o}}
	o.backendOrchestrator = cluster.onPremiseBackend(name, o.unsupportedOrchestrator)
	return o
}

// onPremiseBackend is the on-premise backend named name, answering what it does not do with u.
func (cluster *Cluster) onPremiseBackend(name string, u *unsupportedOrchestrator) *onpremise.Orchestrator {
	return onpremise.New(onpremise.Seam{
		Name:        name,
		Host:        onPremiseHost{cluster},
		Unsupported: u,
		Database: func(d ServiceDescription) onpremise.DatabaseHandle {
			return onPremiseDatabaseHandle{cluster, cluster.serviceOf(d).server}
		},
		Proxy: func(d ServiceDescription) onpremise.ProxyHandle {
			return onPremiseProxyHandle{cluster, cluster.serviceOf(d).proxy}
		},
	})
}

// onPremiseServices is the on-premise backend's own service operations, without the client's
// action scripts.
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

// The handles: a service as the backend acts on it.

// onPremiseDatabaseHandle is a database server.
type onPremiseDatabaseHandle struct {
	cluster *Cluster
	server  *ServerMonitor
}

func (h onPremiseDatabaseHandle) Server() orchestrators.Database { return onPremiseDatabase(h.server) }

// ProvisionVM: on a backend that drives the hosts the server's VM is created first
// (provisionHostFirst, prov_host_guest.go).
func (h onPremiseDatabaseHandle) ProvisionVM() error {
	return h.cluster.provisionHostFirst(DatabaseHost(h.server))
}

func (h onPremiseDatabaseHandle) ApplyConfiguration() error {
	return h.cluster.applyDatabaseHostConfiguration(h.server)
}

// UnprovisionVM: the VM created for the server is destroyed (unprovisionHostAfter,
// prov_host_guest.go).
func (h onPremiseDatabaseHandle) UnprovisionVM() error {
	return h.cluster.unprovisionHostAfter(DatabaseHost(h.server))
}

// onPremiseProxyHandle is a proxy.
type onPremiseProxyHandle struct {
	cluster *Cluster
	prx     DatabaseProxy
}

func (h onPremiseProxyHandle) GetsHost() bool { return proxyGetsHost(h.prx) }
func (h onPremiseProxyHandle) ProvisionVM() error {
	return h.cluster.provisionHostFirst(ProxyHost(h.prx))
}
func (h onPremiseProxyHandle) UnprovisionVM() error {
	return h.cluster.unprovisionHostAfter(ProxyHost(h.prx))
}
func (h onPremiseProxyHandle) RenderConfig() { h.prx.GetProxyConfig() }

func (h onPremiseProxyHandle) Shard() (onpremise.ShardProxy, bool) {
	prx, ok := h.prx.(DatabaseServerProxy)
	if !ok {
		return nil, false
	}
	return onPremiseShardProxy{h.cluster, prx}, true
}

func (h onPremiseProxyHandle) Installed() (onpremise.InstalledProxy, bool) {
	prx, ok := h.prx.(HostInstalledProxy)
	if !ok {
		return nil, false
	}
	return prx, true
}

// onPremiseShardProxy is a sharding proxy and the database server it runs on.
type onPremiseShardProxy struct {
	cluster *Cluster
	prx     DatabaseServerProxy
}

func (h onPremiseShardProxy) NewDatabase() onpremise.ShardDatabase {
	prx := h.prx
	srv, _ := h.cluster.newServerMonitor(prx.GetHost()+":"+prx.GetPort(), prx.GetUser(), prx.GetPass(), true, "", h.cluster.Name)
	return onPremiseShardDatabase{h.cluster, srv}
}

func (h onPremiseShardProxy) Database() ServiceDescription {
	return h.cluster.describeServiceIdentity(serverOfHandle(h.prx.DatabaseServer()))
}

func (h onPremiseShardProxy) ShutdownDatabase() error {
	return serverOfHandle(h.prx.DatabaseServer()).Shutdown()
}

func (h onPremiseShardProxy) BootstrapSharding() error { return h.prx.BootstrapSharding() }

// onPremiseShardDatabase is the new monitor of a sharding proxy's database server.
type onPremiseShardDatabase struct {
	cluster *Cluster
	srv     *ServerMonitor
}

func (h onPremiseShardDatabase) Describe() ServiceDescription {
	return h.cluster.describeServiceIdentity(h.srv)
}
func (h onPremiseShardDatabase) Connect() error { return h.srv.Refresh() }
func (h onPremiseShardDatabase) Attach()        { h.srv.ClusterGroup = h.cluster }
func (h onPremiseShardDatabase) Close()         { h.srv.Close() }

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

func (h onPremiseHost) StartDatabaseScript(db orchestrators.Database) string {
	server, _ := db.(*ServerMonitor)
	return h.cluster.hostScript(server, "start", h.cluster.Conf.OnPremiseSSHStartDbScript, h.cluster.Configurator.GetSshStartDBScript())
}

func (h onPremiseHost) UpgradeDatabaseScript(db orchestrators.Database) string {
	server, _ := db.(*ServerMonitor)
	return h.cluster.hostScript(server, "upgrade", h.cluster.Conf.OnPremiseSSHUpgradeDbScript, h.cluster.Configurator.GetSshUpgradeDBScript())
}

// RedactGuestOutput: every Database the seam hands the backend is a *ServerMonitor.
func (h onPremiseHost) RedactGuestOutput(db orchestrators.Database, out string) string {
	server, _ := db.(*ServerMonitor)
	return h.cluster.redactGuestOutput(server, out)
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
