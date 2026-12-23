// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"github.com/helloyi/go-sshclient"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/proxies"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/misc"
)

// The proxy kinds are registered in plugins/proxies (registry.go): an implementation under
// plugins/proxies/<name> registers its kind at init; this package never imports it, so the
// compiler refuses any use of its concrete type here.

// newRegisteredProxy builds a proxy of a registered kind; nil, with an error line, when the
// binary does not link it (a build without plugins/proxies/builtin, never the server's).
func (cluster *Cluster) newRegisteredProxy(typ string, placement int, host string) DatabaseProxy {
	k, ok := proxies.LookupKind(typ)
	if !ok {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxy, config.LvlErr, "Proxy %s of type %s not created: the type is not linked in this binary", host, typ)
		return nil
	}
	return k.New(placement, cluster, host)
}

// ClusterOf is the cluster behind a proxy's view (GetCluster, ClusterGroup), for the common code
// and the server; nil when the view is no cluster. An implementation under plugins/proxies never
// calls it once converted: it does not import this package (PACKAGE_SPLIT.md, "The cluster view").
func ClusterOf(c proxies.Cluster) *Cluster {
	cl, _ := c.(*Cluster)
	return cl
}

// What a proxy implementation under plugins/proxies reaches of this package that was not
// exported before its move. Each is the existing helper, never a copy (T2).

// Server states a proxy reads on the cluster's servers (srv.go).
const (
	StateMaster      = stateMaster
	StateSlave       = stateSlave
	StateFailed      = stateFailed
	StateUnconn      = stateUnconn
	StateMaintenance = stateMaintenance
	StateSlaveErr    = stateSlaveErr
	StateSlaveLate   = stateSlaveLate
	StateRelay       = stateRelay
	StateRelayErr    = stateRelayErr
	StateRelayLate   = stateRelayLate
	StateWsrep       = stateWsrep
	StateWsrepDonor  = stateWsrepDonor
	StateWsrepLate   = stateWsrepLate
)

// ProxyHostSuffix is the DNS suffix a proxy constructor appends to the proxy's short name
// (proxyHostSuffix: head is the parent cluster of a child cluster, "" otherwise; whether the
// proxy's type gets a VM is proxyGetsHost).
func (cluster *Cluster) ProxyHostSuffix(head string, prx DatabaseProxy) string {
	return cluster.proxyHostSuffix(head, proxyGetsHost(prx))
}

// CredentialUserLabel names a credential's user in a log line by the credential's key, never by
// the user string (credentialUserLabel, F10).
func CredentialUserLabel(key string) string { return misc.CredentialUserLabel(key) }

// IsPostgresCluster tells whether the cluster's servers are PostgreSQL (isPostgresCluster).
func (cluster *Cluster) IsPostgresCluster() bool { return cluster.isPostgresCluster() }

// GetOldMaster is the master the last failover or switchover replaced (oldMaster).
func (cluster *Cluster) GetOldMaster() *ServerMonitor { return cluster.oldMaster }

// ProxySQLClearUsers are the database users a proxy in front of a PostgreSQL cluster gets in
// clear, and whether two of them conflict (proxySQLClearUsers, prx_postgres.go).
func (cluster *Cluster) ProxySQLClearUsers() (users []*dbhelper.Grant, conflict bool) {
	return cluster.proxySQLClearUsers()
}

// DockerImageRepository is an image reference without its tag, digest and Docker Hub host
// (dockerImageRepository).
func DockerImageRepository(ref string) string { return misc.DockerImageRepository(ref) }

// DockerMinusRm tells whether the collector-API service templates end a container's run
// arguments with --rm (dockerMinusRm).
func DockerMinusRm() bool { return dockerMinusRm }

// SetMasterForTesting sets the cluster's elected master, for the tests of the packages built over
// this one (the proxies under plugins/proxies), which cannot reach its unexported state. The
// monitor never calls it.
func (cluster *Cluster) SetMasterForTesting(master *ServerMonitor) { cluster.master = master }

// SetVirtualMasterForTesting sets the cluster's virtual master (vmaster), for the same tests.
func (cluster *Cluster) SetVirtualMasterForTesting(master *ServerMonitor) { cluster.vmaster = master }

// SetSlavesForTesting sets the cluster's replicas (slaves), for the same tests.
func (cluster *Cluster) SetSlavesForTesting(slaves []*ServerMonitor) { cluster.slaves = slaves }

// GetElectedMaster is the cluster's elected master, nil when none (master; GetMaster falls back on
// the virtual master).
func (cluster *Cluster) GetElectedMaster() *ServerMonitor { return cluster.master }

// NewServerMonitor builds the monitor of a server (newServerMonitor): a proxy's own database
// server (the sharding proxy's, the external proxy's).
func (cluster *Cluster) NewServerMonitor(url string, user string, pass string, compute bool, domain string, source string) (*ServerMonitor, error) {
	return cluster.newServerMonitor(url, user, pass, compute, domain, source)
}

// OnPremiseConnectProxyToProvision opens the SSH connection a proxy's provisioning installs it
// through (onPremiseConnectProxyToProvision, prov_onpremise_prx.go).
func (cluster *Cluster) OnPremiseConnectProxyToProvision(prx DatabaseProxy) (*sshclient.Client, error) {
	return cluster.onPremiseConnectProxyToProvision(prx)
}

// ProxyRunsOnMonitor tells whether the proxy runs on the monitor's own host (proxyRunsOnMonitor,
// orchestrator_registry.go: an HAProxy in haproxy-mode = standby).
func (cluster *Cluster) ProxyRunsOnMonitor(prx DatabaseProxy) bool {
	return cluster.proxyRunsOnMonitor(prx)
}

// ServiceOrchestratorTraits are the traits of the backend whose service operations the cluster
// uses (serviceOrchestrator, orchestrator_registry.go).
func (cluster *Cluster) ServiceOrchestratorTraits() OrchestratorTraits {
	return cluster.serviceOrchestrator().Traits()
}

// ShellExport is one export of an on-premise script's environment (shellExport, srv_get.go).
func ShellExport(name string, value string) string { return misc.ShellExport(name, value) }

// ShardProxyEnginesBundle are the engines the sharding proxy's official image needs
// (shardProxyEnginesBundle, prov_engines_bundle.go).
func (cluster *Cluster) ShardProxyEnginesBundle() []string { return cluster.shardProxyEnginesBundle() }

// LocalhostProvisionDatabase provisions a database server on the monitor's host
// (localhostProvisionDatabase, prov_localhost_db.go): the sharding proxy's own server.
func (cluster *Cluster) LocalhostProvisionDatabase(server *ServerMonitor) error {
	return cluster.localhostProvisionDatabase(server)
}

// LocalhostUnprovisionDatabase is localhostUnprovisionDatabase (prov_localhost_db.go).
func (cluster *Cluster) LocalhostUnprovisionDatabase(server *ServerMonitor) error {
	return cluster.localhostUnprovisionDatabase(server)
}
