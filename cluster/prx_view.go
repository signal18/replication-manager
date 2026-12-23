// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"github.com/signal18/replication-manager/cluster/configurator"
	"github.com/signal18/replication-manager/plugins/orchestrators"
	"github.com/signal18/replication-manager/plugins/proxies"
)

// The cluster as a proxy sees it (proxies.Cluster, PACKAGE_SPLIT.md "The cluster view"): the
// proxies of plugins/proxies reach the cluster through these methods and the existing ones the
// interface names, never through a field.

var _ proxies.Cluster = (*Cluster)(nil)

func init() {
	// the API's double marshal of a proxy decodes its own server back into a server monitor
	proxies.SetServerHandleDecoder(func() proxies.ServerHandle { return new(ServerMonitor) })
}

func (cluster *Cluster) GetConfigurator() *configurator.Configurator { return &cluster.Configurator }

func (cluster *Cluster) GetRepMgrVersion() string { return cluster.RepMgrVersion }

func (cluster *Cluster) GetOrchestratorTraits() orchestrators.OrchestratorTraits {
	return cluster.Orchestrator().Traits()
}

// HaveDBTLS: the databases are reached over TLS, with a certificate or auto-detected (error 3159).
func (cluster *Cluster) HaveDBTLS() bool { return cluster.HaveDBTLSCert || cluster.HaveAutoTLS }

func (cluster *Cluster) GetAPIUserPassword(user string) (string, bool) {
	u, ok := cluster.GetAPIUsers()[user]
	return u.Password, ok
}

func (cluster *Cluster) GetBootstrapDRURLs() string { return cluster.bootstrapDRURLs() }

// RefreshProxyWorkingAgent: the backend whose service operations the cluster uses tells the node.
func (cluster *Cluster) RefreshProxyWorkingAgent(prx *Proxy) error {
	return cluster.serviceOrchestrator().RefreshProxyWorkingAgent(prx)
}

// proxyServer is a server as the proxies see it (proxies.Server); nil stays nil.
func proxyServer(server *ServerMonitor) *proxies.Server {
	if server == nil {
		return nil
	}
	return &proxies.Server{
		Id:                          server.Id,
		URL:                         server.URL,
		Host:                        server.Host,
		Port:                        server.Port,
		IP:                          server.IP,
		State:                       server.State,
		PrevState:                   server.PrevState,
		IsMaster:                    server.IsMaster(),
		IsLeader:                    server.IsLeader(),
		IsSlave:                     server.IsSlave,
		IsRelay:                     server.IsRelay,
		IsSlaveOrSync:               server.IsSlaveOrSync(),
		IsStandAlone:                server.IsStandAlone(),
		IsIgnored:                   server.IsIgnored(),
		IsMaintenance:               server.IsMaintenance,
		HasBrokenReplicationForRead: server.HasBrokenReplicationForRead(),
		MxsServerName:               server.MxsServerName,
		MxsServerStatus:             server.MxsServerStatus,
	}
}

// GetProxyServers are the cluster's servers as the proxies see them, in order, empty slots
// skipped.
func (cluster *Cluster) GetProxyServers() []proxies.Server {
	out := make([]proxies.Server, 0, len(cluster.Servers))
	for _, server := range cluster.Servers {
		if s := proxyServer(server); s != nil {
			out = append(out, *s)
		}
	}
	return out
}

// ProxyServerOf is a server as the proxies see it, for the implementations not yet converted to
// the view; it goes with the last of them.
func ProxyServerOf(server *ServerMonitor) proxies.Server {
	if s := proxyServer(server); s != nil {
		return *s
	}
	return proxies.Server{}
}
