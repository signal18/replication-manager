// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package proxies

import (
	"encoding/json"
	"hash/crc64"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/cluster/configurator"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/graphite"
	"github.com/signal18/replication-manager/plugins/orchestrators"
	"github.com/signal18/replication-manager/utils/state"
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
}

// ClusterLog: the cluster's log, states and metrics.
type ClusterLog interface {
	LogModulePrintf(forcingLog bool, module int, level string, format string, args ...interface{}) int
	// SetState opens a state, unless monitoring-ignore-errors names it.
	SetState(key string, s state.State)
	// GetStateMachine: AddState (unfiltered), CopyOldStateFromUnknowServer.
	GetStateMachine() *state.StateMachine
	AddMetrics(metrics []graphite.Metric)
}

// ClusterStatus: what a proxy reads of the cluster's state.
type ClusterStatus interface {
	// HaveDBTLS: the databases are reached over TLS (a certificate, or auto-detected).
	HaveDBTLS() bool
}

// ClusterCredentials: the cluster's credentials a proxy uses, never logged (F10).
type ClusterCredentials interface {
	GetDbUser() string
	GetDbPass() string
	// GetAPIUserPassword is the password of the API user, false when there is no such user.
	GetAPIUserPassword(user string) (string, bool)
	// GetBootstrapDRURLs are the DR monitors' URLs a proxy's SSH environment gives its scripts.
	GetBootstrapDRURLs() string
}

// ClusterServers: the database servers, as plain data built at each call, never cached.
type ClusterServers interface {
	// GetProxyServers are the cluster's servers, in order, empty slots skipped.
	GetProxyServers() []Server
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

// RuntimeAPIAddr is the address the HAProxy Runtime API sets for the server: its host when the
// line is resolver-backed, else its resolved IP when known.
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
