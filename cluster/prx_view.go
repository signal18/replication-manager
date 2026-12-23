// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"fmt"

	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/cluster/configurator"
	"github.com/signal18/replication-manager/plugins/orchestrators"
	"github.com/signal18/replication-manager/plugins/proxies"
	"github.com/signal18/replication-manager/utils/dbhelper"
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
	_, err := cluster.serviceOrchestrator().WorkingNode(cluster.describeBaseProxyIdentity(prx))
	return err
}

// proxyServer is a server as the proxies see it (proxies.Server); nil stays nil. The predicates
// that read the server's cluster (IsMaster, IsLeader, IsSlaveOrSync) are left false for a server
// built without one (a test fixture): a proxy that never asked them must not panic on them.
func proxyServer(server *ServerMonitor) *proxies.Server {
	if server == nil {
		return nil
	}
	s := &proxies.Server{
		Id:                          server.Id,
		URL:                         server.URL,
		Host:                        server.Host,
		Port:                        server.Port,
		IP:                          server.IP,
		State:                       server.State,
		PrevState:                   server.PrevState,
		IsSlave:                     server.IsSlave,
		IsRelay:                     server.IsRelay,
		IsStandAlone:                server.IsStandAlone(),
		IsIgnored:                   server.IsIgnored(),
		IsMaintenance:               server.IsMaintenance,
		HasBrokenReplicationForRead: server.HasBrokenReplicationForRead(),
		MxsServerName:               server.MxsServerName,
		MxsServerStatus:             server.MxsServerStatus,
	}
	if server.ClusterGroup != nil {
		s.IsMaster = server.IsMaster()
		s.IsLeader = server.IsLeader()
		s.IsSlaveOrSync = server.IsSlaveOrSync()
	}
	return s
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

func (cluster *Cluster) GetIsSplitBrain() bool { return cluster.IsSplitBrain }

func (cluster *Cluster) GetProxyMaster() *proxies.Server { return proxyServer(cluster.GetMaster()) }

func (cluster *Cluster) GetProxyOldMaster() *proxies.Server { return proxyServer(cluster.oldMaster) }

func (cluster *Cluster) GetProxyServerFromURL(url string) *proxies.Server {
	return proxyServer(cluster.GetServerFromURL(url))
}

func (cluster *Cluster) GetProxyStagingServer() *proxies.Server {
	return proxyServer(cluster.StagingServer)
}

func (cluster *Cluster) SetProxyStandaloneAsStaging() *proxies.Server {
	return proxyServer(cluster.SetStandaloneAsStaging())
}

// serverOfURL is the server whose URL is url (a proxy names a server by its URL), nil when none.
func (cluster *Cluster) serverOfURL(url string) *ServerMonitor {
	for _, server := range cluster.Servers {
		if server != nil && server.URL == url {
			return server
		}
	}
	return nil
}

// GetServerUsers: the users of the server at url (its monitor's Users), nil when none.
func (cluster *Cluster) GetServerUsers(url string) map[string]*dbhelper.Grant {
	server := cluster.serverOfURL(url)
	if server == nil || server.Users == nil {
		return nil
	}
	return server.Users.ToNewMap()
}

func (cluster *Cluster) SetServerProxyStatus(url string, name string, status string) {
	if server := cluster.serverOfURL(url); server != nil {
		server.MxsServerName = name
		server.MxsServerStatus = status
	}
}

func (cluster *Cluster) SetServerProxySQLHostgroup(url string, hostgroup string) {
	if server := cluster.serverOfURL(url); server != nil {
		server.ProxysqlHostgroup = hostgroup
	}
}

// dockerMinusRm: the collector-API templates end a container's run arguments with --rm.
var dockerMinusRm bool

func (cluster *Cluster) GetDockerMinusRm() bool { return dockerMinusRm }

func (cluster *Cluster) ServerHasReplicationIssue(url string) bool {
	if server := cluster.serverOfURL(url); server != nil {
		return server.HasReplicationIssue()
	}
	return false
}

func (cluster *Cluster) GetElectedMasterDSN() string {
	if cluster.master == nil {
		return ""
	}
	return cluster.master.DSN
}

func (cluster *Cluster) GetProxyElectedMaster() *proxies.Server { return proxyServer(cluster.master) }

func (cluster *Cluster) DuplicateServerUserPassword(url string, user string, host string, newUser string) (string, error) {
	server := cluster.serverOfURL(url)
	if server == nil {
		return "", fmt.Errorf("no server %s", url)
	}
	return dbhelper.DuplicateUserPassword(server.Conn, server.DBVersion, user, host, newUser)
}

// NewProxyDatabaseServer: newServerMonitor, the source named as the cluster; a monitor that could
// not be built is none (a nil handle, never a handle holding a nil monitor).
func (cluster *Cluster) NewProxyDatabaseServer(url string, user string, pass string, domain string) (proxies.ServerHandle, error) {
	server, err := cluster.newServerMonitor(url, user, pass, true, domain, cluster.Name)
	if server == nil {
		return nil, err
	}
	return server, err
}

// GetVariableValue is a global variable of the server as its monitor last read it.
func (server *ServerMonitor) GetVariableValue(name string) string { return server.Variables.Get(name) }

// GetStatusValue is a status value of the server as its monitor last read it.
func (server *ServerMonitor) GetStatusValue(name string) string { return server.Status.Get(name) }

// The cluster as the sharding proxy sees it (proxies.ShardingCluster).

var _ proxies.ShardingCluster = (*Cluster)(nil)

// serverHandle is server as a handle; a nil server is a nil handle (an interface holding a nil
// pointer is not nil).
func serverHandle(server *ServerMonitor) proxies.ServerHandle {
	if server == nil {
		return nil
	}
	return server
}

// serverHandles are servers as handles.
func serverHandles(servers []*ServerMonitor) []proxies.ServerHandle {
	if servers == nil {
		return nil
	}
	out := make([]proxies.ServerHandle, len(servers))
	for i, s := range servers {
		out[i] = serverHandle(s)
	}
	return out
}

// serverOfHandle is the server monitor behind a handle: every handle the cluster gives is one.
func serverOfHandle(h proxies.ServerHandle) *ServerMonitor {
	server, _ := h.(*ServerMonitor)
	return server
}

func (cluster *Cluster) GetElectedMasterHandle() proxies.ServerHandle {
	return serverHandle(cluster.master)
}

func (cluster *Cluster) GetMasterHandle() proxies.ServerHandle {
	return serverHandle(cluster.GetMaster())
}

func (cluster *Cluster) GetSlaveHandles() []proxies.ServerHandle {
	slaves := cluster.GetSlaves()
	out := make([]proxies.ServerHandle, 0, len(slaves))
	for _, s := range slaves {
		out = append(out, serverHandle(s))
	}
	return out
}

func (cluster *Cluster) RunServerQueryWithLog(server proxies.ServerHandle, query string) error {
	return cluster.RunQueryWithLog(serverOfHandle(server), query)
}

func (cluster *Cluster) GetServerTableDLLNoFK(schema string, table string, server proxies.ServerHandle) (string, error) {
	return cluster.GetTableDLLNoFK(schema, table, serverOfHandle(server))
}

func (cluster *Cluster) ShardProxyGetShardingClusters() map[string]proxies.ShardingCluster {
	return shardingClusters(cluster.ShardProxyGetShardClusters())
}

// ShardingClusters are the clusters as the sharding proxy sees them (the API's reshard).
func ShardingClusters(clusters map[string]*Cluster) map[string]proxies.ShardingCluster {
	return shardingClusters(clusters)
}

func shardingClusters(clusters map[string]*Cluster) map[string]proxies.ShardingCluster {
	if clusters == nil {
		return nil
	}
	out := make(map[string]proxies.ShardingCluster, len(clusters))
	for name, cl := range clusters {
		out[name] = cl
	}
	return out
}

func (cluster *Cluster) GetClusterGComm() string { return cluster.GetGComm(nil) }

func (cluster *Cluster) LocalhostProvisionServer(server proxies.ServerHandle) error {
	return cluster.localhostProvisionDatabase(serverOfHandle(server))
}

func (cluster *Cluster) LocalhostUnprovisionServer(server proxies.ServerHandle) error {
	return cluster.localhostUnprovisionDatabase(serverOfHandle(server))
}

// The server monitor as a handle (proxies.ServerHandle): the accessors the handle adds.

func (server *ServerMonitor) GetUser() string { return server.User }

func (server *ServerMonitor) GetPass() string { return server.Pass }

func (server *ServerMonitor) GetConn() *sqlx.DB { return server.Conn }

func (server *ServerMonitor) GetUsersMap() map[string]*dbhelper.Grant {
	if server.Users == nil {
		return nil
	}
	return server.Users.ToNewMap()
}

func (server *ServerMonitor) SetSlapOSDatadir(dir string) { server.SlapOSDatadir = dir }

func (server *ServerMonitor) GetShardingCluster() proxies.ShardingCluster {
	if server.ClusterGroup == nil {
		return nil
	}
	return server.ClusterGroup
}
