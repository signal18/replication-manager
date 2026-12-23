// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package proxies

import (
	"encoding/json"
	"hash/crc64"
	"sync"
	"time"

	"github.com/helloyi/go-sshclient"
	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/cluster/configurator"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/graphite"
	"github.com/signal18/replication-manager/opensvc"
	"github.com/signal18/replication-manager/plugins/orchestrators"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/state"
	"github.com/signal18/replication-manager/utils/version"
)

// Cluster is the cluster as a proxy sees it: the only way an implementation reaches its cluster
// (PACKAGE_SPLIT.md, "The cluster view"). *cluster.Cluster implements it; the base Proxy holds it
// in ClusterGroup. It grows only by a named operation a converted proxy needs.
type Cluster interface {
	ClusterConfig
	ClusterLog
	ClusterStatus
	ClusterCredentials
	ClusterServers
	ClusterOperations
	ClusterProvisioning
}

// ClusterConfig: the configuration a proxy reads.
type ClusterConfig interface {
	// GetName is the cluster's name.
	GetName() string
	// GetConf is the cluster's live configuration, read at each use (a reload changes it); a
	// proxy reads it, never writes it.
	GetConf() *config.Config
	GetConfigurator() *configurator.Configurator
	// GetCrcTable hashes the proxy's id (SetID).
	GetCrcTable() *crc64.Table
	// GetRepMgrVersion is the release that heads the generated files.
	GetRepMgrVersion() string
	// GetOrchestratorTraits are the traits of the cluster's orchestrator (Orchestrator()).
	GetOrchestratorTraits() orchestrators.OrchestratorTraits
	// ServiceOrchestratorTraits are the traits of the backend whose service operations the
	// cluster uses (the on-premise path's, under a script orchestrator).
	ServiceOrchestratorTraits() orchestrators.OrchestratorTraits
}

// ClusterLog: the cluster's log, states and metrics.
type ClusterLog interface {
	LogModulePrintf(forcingLog bool, module int, level string, format string, args ...interface{}) int
	// SetState opens a state, unless monitoring-ignore-errors names it.
	SetState(key string, s state.State)
	// GetStateMachine: AddState (unfiltered), CopyOldStateFromUnknowServer.
	GetStateMachine() *state.StateMachine
	AddMetrics(metrics []graphite.Metric)
	// LogSQL logs what a statement sent to a database did (the SQL module).
	LogSQL(logs string, err error, url string, from string, level string, format string, args ...interface{})
}

// ClusterStatus: what a proxy reads of the cluster's state.
type ClusterStatus interface {
	// HaveDBTLS: the databases are reached over TLS (a certificate, or auto-detected).
	HaveDBTLS() bool
	// IsActive: this monitor is the active one (arbitration), it writes to the proxies.
	IsActive() bool
	IsInFailover() bool
	IsDiscovered() bool
	// GetIsSplitBrain: the arbitration found a split brain.
	GetIsSplitBrain() bool
	HasNoValidSlave() bool
	ShouldServeReadsFromMaster() bool
	IsPostgresCluster() bool
	// MaxscaleUsesPinloki: maxscale-mode selects the pinloki configuration.
	MaxscaleUsesPinloki() bool
	// GetUniqueId is the cluster's unique id (ProxyJanitor routes its users by it).
	GetUniqueId() uint64
}

// ClusterCredentials: the cluster's credentials a proxy uses, never logged (F10).
type ClusterCredentials interface {
	GetDbUser() string
	GetDbPass() string
	// GetAPIUserPassword is the password of the API user, false when there is no such user.
	GetAPIUserPassword(user string) (string, bool)
	// GetBootstrapDRURLs are the DR monitors' URLs a proxy's SSH environment gives its scripts.
	GetBootstrapDRURLs() string
	GetRplUser() string
	GetProxysqlUser() string
	// ProxySQLClearUsers are the users a proxy in front of a PostgreSQL cluster gets in clear,
	// and whether two of them conflict.
	ProxySQLClearUsers() (users []*dbhelper.Grant, conflict bool)
}

// ClusterServers: the database servers, as plain data built at each call, never cached.
type ClusterServers interface {
	// GetProxyServers are the cluster's servers, in order, empty slots skipped.
	GetProxyServers() []Server
	// GetProxyMaster is the cluster's master (GetMaster: the virtual master of a multi-master
	// cluster included), nil when none.
	GetProxyMaster() *Server
	// GetProxyOldMaster is the master the last failover or switchover replaced, nil when none.
	GetProxyOldMaster() *Server
	// GetProxyServerFromURL is the server at url (GetServerFromURL), nil when none.
	GetProxyServerFromURL(url string) *Server
	// GetProxyStagingServer is the staging server, nil when none.
	GetProxyStagingServer() *Server
	// GetServerUsers are the database users of the server at url, as its monitor last read them.
	GetServerUsers(url string) map[string]*dbhelper.Grant
	// ServerHasReplicationIssue: the server at url has a replication issue (HasReplicationIssue,
	// which sets the server's state: an operation, never in the plain data).
	ServerHasReplicationIssue(url string) bool
	// GetElectedMasterDSN is the elected master's DSN (MyProxy connects with it), "" when none.
	GetElectedMasterDSN() string
	// GetProxyElectedMaster is the elected master only (no virtual master), nil when none.
	GetProxyElectedMaster() *Server
	// GetProxies are the cluster's proxies (ProxyJanitor routes to the others).
	GetProxies() []DatabaseProxy
}

// ClusterOperations: what a proxy asks the cluster to do.
type ClusterOperations interface {
	// OpenProxyConnection opens a connection to the cluster's database through a proxy listening
	// at host:port, with the cluster's credentials (TLS auto-detected).
	OpenProxyConnection(host string, port int) (*sqlx.DB, error)
	// RefreshProxyWorkingAgent sets the node the proxy's service runs on, as its orchestrator
	// tells (orchestrators.ErrOrchestratorNotSupported when it cannot).
	RefreshProxyWorkingAgent(prx *Proxy) error
	// IngestProxyNetCounters records the bytes the proxy's backends received and sent.
	IngestProxyNetCounters(name string, at time.Time, rx uint64, tx uint64)
	// SetProxyStandaloneAsStaging elects the staging server among the standalone servers
	// (SetStandaloneAsStaging), nil when none.
	SetProxyStandaloneAsStaging() *Server
	// SetServerProxyStatus records on the server at url what the proxy reports of it: its name
	// in the proxy and its status there (MaxScale, ProxySQL).
	SetServerProxyStatus(url string, name string, status string)
	// SetServerProxySQLHostgroup records the ProxySQL host group the server at url is in.
	SetServerProxySQLHostgroup(url string, hostgroup string)
	// DuplicateServerUserPassword creates on the server at url the user newUser with the
	// password of user@host (dbhelper.DuplicateUserPassword, ProxyJanitor's domain users).
	DuplicateServerUserPassword(url string, user string, host string, newUser string) (string, error)
	// NewProxyDatabaseServer is the monitor of a database server the proxy owns (its own server,
	// the external proxy's probe of its VIP), named in this cluster; domain is its DNS suffix.
	NewProxyDatabaseServer(url string, user string, pass string, domain string) (ServerHandle, error)
}

// ClusterProvisioning: the provisioning helpers a proxy's own provisioning code calls.
type ClusterProvisioning interface {
	// ProxyHostSuffix is the DNS suffix a proxy's short name gets (head: the parent cluster of a
	// child cluster, "" otherwise).
	ProxyHostSuffix(head string, prx DatabaseProxy) string
	// ProxyRunsOnMonitor: the proxy runs on the monitor's own host.
	ProxyRunsOnMonitor(prx DatabaseProxy) bool
	// OnPremiseConnectProxy opens the SSH connection to the proxy's host.
	OnPremiseConnectProxy(prx DatabaseProxy) (*sshclient.Client, error)
	// OnPremiseConnectProxyToProvision opens the SSH connection a provisioning installs it through.
	OnPremiseConnectProxyToProvision(prx DatabaseProxy) (*sshclient.Client, error)
	// OnPremiseProvisionBootsrapProxy runs the proxy's on-premise bootstrap over client.
	OnPremiseProvisionBootsrapProxy(prx DatabaseProxy, client *sshclient.Client) error
	// GetProxiesEnv, GetPod*Template, GetDockerDiskTemplate: the parts of an OpenSVC
	// collector-API service template the proxy's own template is made of.
	GetProxiesEnv(collector opensvc.Collector, servers string, agent opensvc.Host, prx DatabaseProxy) string
	GetPodNetTemplate(collector opensvc.Collector, pod string, i int) string
	GetPodDiskTemplate(collector opensvc.Collector, pod string, agent string) string
	GetDockerDiskTemplate(collector opensvc.Collector) string
	GetPodPackageTemplate(collector opensvc.Collector, pod string) string
	// GetDockerMinusRm: the collector-API templates end a container's run arguments with --rm.
	GetDockerMinusRm() bool
}

// Server is a database server as a proxy sees it: plain data the cluster builds from its
// monitor of the server, at each call. Only predicates without side effects are here; a server
// is compared by its URL.
type Server struct {
	Id        string
	URL       string
	Host      string
	Port      string
	IP        string // the resolved address, empty when unknown
	State     string // config.ConstState*
	PrevState string
	// IsMaster: the cluster's master (GetMaster, the virtual master included)
	IsMaster bool
	// IsLeader: in state Master, or the Galera virtual master
	IsLeader      bool
	IsSlave       bool
	IsRelay       bool
	IsSlaveOrSync bool
	IsStandAlone  bool
	IsIgnored     bool
	IsMaintenance bool
	// HasBrokenReplicationForRead: a replica that must not serve reads (late, in error, ignored)
	HasBrokenReplicationForRead bool
	// MxsServerName and MxsServerStatus: what the proxy reported of the server last
	MxsServerName   string
	MxsServerStatus string
}

// Is tells whether s is the server ref points to: a server is named by its URL (the proxies
// compared monitor pointers before the view); false when ref is nil.
func (s Server) Is(ref *Server) bool { return ref != nil && s.URL == ref.URL }

// RuntimeAPIAddr returns the address haproxy-mode=runtimeapi's write-path
// SetMaster calls (cluster/prx_haproxy.go) should drive this server's
// HAProxy Runtime API "leader" entry with.
//
// resolverBacked must come from ground truth -- HAProxy's own "show servers
// state" reporting a non-empty srv_fqdn for the specific backend/svname
// being addressed right now (built fresh every Refresh() pass into
// resolverBackedPool, cluster/prx_haproxy.go) -- not from reading
// cluster.Conf.HaproxyAPIBootstrapServers directly. That flag only decides
// what GetConfigProxyModule (cluster/prx_get.go) renders at this proxy's
// NEXT (re)provision; it can be toggled live at any time
// (SwitchHaproxyAPIBootstrapServers, the settings API) with no reprovision
// required to take effect on the flag itself, so a caller that trusted it
// directly here could tell this function to return an IP for an entry that
// (until reprovisioned) still has no "resolvers" clause to dispatch an
// "addr" update against, or an FQDN for one that no longer has "resolvers"
// attached at all -- either way, the wrong dispatch form for what's
// actually deployed. Reading fresh ground truth every call removes that
// drift window entirely: there is nothing captured to go stale.
//
// When resolverBacked is true, s.Host is returned unconditionally:
// HAProxy's Runtime API "set server ... addr" dispatches to the plain
// address form for a literal IP, which would bypass the "fqdn" form callers
// need for a resolver-backed FQDN entry (SetMaster/SetServerAddr in
// router/haproxy/runtime_api.go already make that IP-vs-FQDN dispatch
// decision from whatever host string they're given).
//
// When resolverBacked is false, s.IP is used when it's been resolved
// (kept current by refreshResolvedIP on reconnect, or by SetCredential's
// initial resolution at server setup), falling back to s.Host for the
// brief window before either has run once: such an entry's config-time line
// has no "resolvers" clause to fall back on, so HAProxy has no way to
// re-resolve an FQDN on its own for it.
func (s Server) RuntimeAPIAddr(resolverBacked bool) string {
	if resolverBacked {
		return s.Host
	}
	if s.IP != "" {
		return s.IP
	}
	return s.Host
}

// ServerHandle is a database server a proxy owns (the sharding proxy's own server, the external
// proxy's probe of its VIP): the cluster's monitor of it.
type ServerHandle interface {
	GetURL() string
	Ping(wg *sync.WaitGroup)
	Refresh() error
	GetVersion() *version.Version
	// GetVariableValue and GetStatusValue are a global variable and a status value as the
	// monitor last read them.
	GetVariableValue(name string) string
	GetStatusValue(name string) string
	GetHost() string
	GetPort() string
	// GetUser and GetPass are the server's login (never logged, F10).
	GetUser() string
	GetPass() string
	// GetConn is the monitor's connection to the server, nil before it connects.
	GetConn() *sqlx.DB
	// GetNewDBConn opens a new connection to the server.
	GetNewDBConn() (*sqlx.DB, error)
	Close()
	Shutdown() error
	IsRunning() bool
	CertificatesReload() error
	SetCredential(url string, user string, pass string)
	GetDatabaseConfig() error
	GetSchemas() ([]string, string, error)
	// GetUsersMap are the server's database users as its monitor last read them.
	GetUsersMap() map[string]*dbhelper.Grant
	SetSlapOSDatadir(dir string)
	// GetShardingCluster is the cluster the server belongs to, as the sharding proxy sees it.
	GetShardingCluster() ShardingCluster
}

// ShardingCluster is a cluster as the sharding proxy sees it: the view, and what its sharding
// operations do on the clusters of the sharding (their masters, their replicas, the SQL they
// run there). *cluster.Cluster implements it; only the sharding proxy asks it (a type
// assertion on its view, shardingCluster).
type ShardingCluster interface {
	Cluster
	// GetElectedMasterHandle, GetMasterHandle and GetSlaveHandles are the cluster's servers as
	// handles; a nil handle when there is none.
	GetElectedMasterHandle() ServerHandle
	GetMasterHandle() ServerHandle
	GetSlaveHandles() []ServerHandle
	// RunServerQueryWithLog runs query on server and logs it (RunQueryWithLog).
	RunServerQueryWithLog(server ServerHandle, query string) error
	// GetServerTableDLLNoFK is the definition of schema.table on server, foreign keys removed.
	GetServerTableDLLNoFK(schema string, table string, server ServerHandle) (string, error)
	// ShardProxyGetShardingClusters are the clusters of the sharding this cluster heads or is in.
	ShardProxyGetShardingClusters() map[string]ShardingCluster
	GetDomain() string
	GetDomainHeadCluster() string
	GetClusterName() string
	GetErrorList() map[string]string
	// GetClusterGComm is the Galera address of the cluster's servers (GetGComm of none).
	GetClusterGComm() string
	AddShardingQueryRules(schema string, table string) error
	AddShardingHostGroup(proxy DatabaseProxy) error
	ShardProxyEnginesBundle() []string
	// LocalhostProvisionServer and LocalhostUnprovisionServer provision a database server on the
	// monitor's host (the sharding proxy's own server).
	LocalhostProvisionServer(server ServerHandle) error
	LocalhostUnprovisionServer(server ServerHandle) error
}

// OwnServer holds the proxy's own database server; its JSON is the server's (null when none).
type OwnServer struct {
	Server ServerHandle
}

var newServerHandle func() ServerHandle

// SetServerHandleDecoder: the cluster gives the type its server monitors decode into, so the API's
// double marshal of a proxy (marshal, then unmarshal into a Proxy) keeps the server as it is.
func SetServerHandleDecoder(f func() ServerHandle) { newServerHandle = f }

func (o OwnServer) MarshalJSON() ([]byte, error) {
	if o.Server == nil {
		return []byte("null"), nil
	}
	return json.Marshal(o.Server)
}

func (o *OwnServer) UnmarshalJSON(data []byte) error {
	if string(data) == "null" || newServerHandle == nil {
		o.Server = nil
		return nil
	}
	s := newServerHandle()
	if err := json.Unmarshal(data, s); err != nil {
		return err
	}
	o.Server = s
	return nil
}
