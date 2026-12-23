// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"fmt"
	"sync"
	"time"

	"github.com/signal18/replication-manager/cluster/configurator"
	"github.com/signal18/replication-manager/plugins/monitors"

	"github.com/signal18/replication-manager/utils/state"
	"github.com/signal18/replication-manager/utils/version"
)

// The monitor plugin (MONITOR_PLUGIN.md): one interface for everything repman monitors. A
// monitored object answers Monitor; what its family adds is a capability, asked by a type
// assertion (if r, ok := m.(Replicator); ok), never by the kind's name.
//
// monitor_rdbms is ServerMonitor: one monitor plugin for MariaDB, MySQL and PostgreSQL together,
// their differences in dbhelper's engine branches (T1, T23). Its files stay srv*.go until the 3.1
// backports stop (then renamed monitor_rdbms_*.go, its fields moved onto MonitorBase).

// The kinds of monitored object.
const (
	MonitorKindRDBMS = "monitor_rdbms"
	MonitorKindCDC   = "monitor_cdc"
	// MonitorKindApp (monitor_app.go): an app, its check by its product monitor plugin
)

// Monitor is what every monitored object answers.
type Monitor interface {
	Kind() string
	GetId() string
	GetName() string
	GetHost() string
	GetPort() string
	GetURL() string
	GetState() string
	GetPrevState() string
	IsDown() bool
	IsRunning() bool
	// Check is the per-tick check
	Check(wg *sync.WaitGroup)
	GetVersion() *version.Version
	// Role: primary, replica, standalone, or "" for a kind without one
	Role() string
	// StatusValues and VariableValues: its status and variables as key/values
	StatusValues() map[string]string
	// StatusSummary: its product's own status in one word (GREEN, YELLOW, LOADING, READONLY, OK...)
	// and its level (MonitorStatusOK, MonitorStatusWarn, MonitorStatusError), derived from chosen keys
	// of StatusValues; "" for a monitor whose state already says it (a database server, a link)
	StatusSummary() (string, string)
	VariableValues() map[string]string
	GetServiceName() string
	GetAgent() string
	// ProvisionSections: its service sections for the orchestrator
	ProvisionSections() map[string]map[string]string
	// Row: its row in the servers table of cluster c (monitor_row.go), as seen from c
	Row(c *Cluster) MonitorRow
	// ConfiguratorType: the configurator type (moduleset) the monitor declares, "" none
	// (cluster/configurator/module.go). Many to one: a MariaDB and a MySQL monitor both declare
	// "db" (one moduleset, its version filters), a PostgreSQL monitor "postgres"
	ConfiguratorType() string
}

// The levels of a monitor's status summary (StatusSummary).
const (
	MonitorStatusOK    = monitors.StatusOK
	MonitorStatusWarn  = monitors.StatusWarn
	MonitorStatusError = monitors.StatusError
)

// The roles of a monitored object.
const (
	MonitorRolePrimary    = monitors.RolePrimary
	MonitorRoleReplica    = monitors.RoleReplica
	MonitorRoleStandalone = monitors.RoleStandalone
)

// Replicator: the object's replication links, in the replication interface (replication.go).
type Replicator interface {
	ReplicationLinks() ReplicationList
}

// ReplicatorOf: m's replication capability. A kind answers Replicator at compile time and may
// decide per object at run time with CanReplicate: an app replicates only when its product
// monitor plugin declares it (Redis/Valkey yes, Memcached no). Callers ask this, never the bare
// type assertion.
func ReplicatorOf(m Monitor) (Replicator, bool) {
	r, ok := m.(Replicator)
	if !ok {
		return nil, false
	}
	if c, ok := m.(interface{ CanReplicate() bool }); ok && !c.CanReplicate() {
		return nil, false
	}
	return r, true
}

// Failover: the object may be elected and promoted.
type Failover interface {
	IsFailoverCandidate() bool
}

// isFailoverCandidate: the monitored object's monitor plugin declares the failover capability and
// says it may be elected (the election's own rules apply after it). A kind without the capability
// is never elected.
func isFailoverCandidate(m Monitor) bool {
	f, ok := m.(Failover)
	return ok && f.IsFailoverCandidate()
}

// Backup: the backup methods the object takes.
type Backup interface {
	BackupMethods() []string
}

// The capabilities of monitor_rdbms: Monitor, Replicator, Failover, Backup.
var (
	_ Monitor    = (*ServerMonitor)(nil)
	_ Replicator = (*ServerMonitor)(nil)
	_ Failover   = (*ServerMonitor)(nil)
	_ Backup     = (*ServerMonitor)(nil)
)

func (server *ServerMonitor) Kind() string { return MonitorKindRDBMS }

// ConfiguratorType: a MariaDB or MySQL server declares "db" (the mariadb moduleset serves both,
// its version filters telling them apart), a PostgreSQL server "postgres".
func (server *ServerMonitor) ConfiguratorType() string {
	if server.IsPostgreSQLHost() {
		return configurator.TypePostgres
	}
	return configurator.TypeDB
}

func (server *ServerMonitor) GetId() string { return server.Id }

func (server *ServerMonitor) GetName() string { return server.Name }

func (server *ServerMonitor) GetHost() string { return server.Host }

func (server *ServerMonitor) GetPort() string { return server.Port }

func (server *ServerMonitor) GetURL() string { return server.URL }

func (server *ServerMonitor) GetState() string { return server.State }

func (server *ServerMonitor) GetPrevState() string { return server.PrevState }

func (server *ServerMonitor) GetServiceName() string { return server.ServiceName }

func (server *ServerMonitor) GetAgent() string { return server.Agent }

// Check is the per-tick check of monitor_rdbms: its Ping (the connection, then the Refresh).
func (server *ServerMonitor) Check(wg *sync.WaitGroup) { server.Ping(wg) }

// The phases of a server's check, for CheckLate.
const (
	serverPhaseIdle int32 = iota
	serverPhaseConnect
	serverPhaseCollect
)

// CheckLate: the server's check is still running after its deadline. It is not waited for and
// counts no failure: a failure is a connect that fails (bounded by db-servers-connect-timeout, it
// counts itself), never a slow collection, which on a busy master would otherwise end in a false
// failover. WARN0377 (HA view, this server) says so, set at every tick while the check runs.
func (server *ServerMonitor) CheckLate(running time.Duration) {
	cluster := server.ClusterGroup
	if cluster == nil {
		return
	}
	phase := "connecting"
	if server.monitorPhase.Load() == serverPhaseCollect {
		phase = "collecting"
	}
	cluster.SetState("WARN0377", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0377"], server.URL, phase, running.Round(time.Second)), ErrFrom: "MON", ServerUrl: server.URL})
}

// Role: the master is the primary, a replica (or a synced Galera node) a replica, any other a
// standalone; read from the server's own predicates, nothing decided here.
func (server *ServerMonitor) Role() string {
	switch {
	case server.IsMaster():
		return MonitorRolePrimary
	case server.IsSlaveOrSync():
		return MonitorRoleReplica
	}
	return MonitorRoleStandalone
}

// StatusSummary: none, a database server's state is its status (the servers' words).
func (server *ServerMonitor) StatusSummary() (string, string) { return "", "" }

// StatusValues is the server's last status as key/values (a copy).
func (server *ServerMonitor) StatusValues() map[string]string {
	if server.Status == nil {
		return map[string]string{}
	}
	return server.Status.ToNewMap()
}

// VariableValues is the server's last variables as key/values (a copy).
func (server *ServerMonitor) VariableValues() map[string]string {
	if server.Variables == nil {
		return map[string]string{}
	}
	return server.Variables.ToNewMap()
}

// ProvisionSections is the server's OpenSVC service sections (GenerateDBTemplateMap).
func (server *ServerMonitor) ProvisionSections() map[string]map[string]string {
	return server.GenerateDBTemplateMap()
}

// ReplicationLinks is every replication writing into the server: its native channels, then its CDC
// feeds (server.Replications, filled by its Refresh).
func (server *ServerMonitor) ReplicationLinks() ReplicationList { return server.Replications }

// IsFailoverCandidate: a database server may be elected; the election's own rules (ignored,
// preferred, delay, its links) stay the election's (cluster_fail.go).
func (server *ServerMonitor) IsFailoverCandidate() bool { return true }

// BackupMethods: the logical and the physical backups of a database server.
func (server *ServerMonitor) BackupMethods() []string { return []string{"logical", "physical"} }
