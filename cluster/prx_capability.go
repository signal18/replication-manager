// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"github.com/signal18/replication-manager/opensvc"
	"github.com/signal18/replication-manager/router/proxysql"
)

// Proxy capabilities (#2688). DatabaseProxy is what every proxy does; what a proxy adds is a
// capability, asked by a type assertion on the capability (if r, ok := pri.(QueryRuleRouter); ok),
// never by the proxy's kind, as monitor.go asks a monitored object's. A proxy declares a
// capability by implementing it: a new proxy gets the behaviour with no change in the common code.

// QueryRuleRouter routes queries by rules: the cluster's rule inventory reads its rules, the
// sharding adds its routes to it. ProxySQL.
type QueryRuleRouter interface {
	// TrackedQueryRules are the query rules the proxy runs (MonitorQueryRules).
	TrackedQueryRules() []proxysql.QueryRule
	// AddShardHostGroup routes a sharding proxy's servers through this proxy (its sharding
	// host group).
	AddShardHostGroup(shard DatabaseProxy)
	// AddShardingQueryRules routes the queries of a sharded table to the sharding host group.
	AddShardingQueryRules(schema string, table string)
}

// TableSharder spreads a table over several servers. MariadbShardProxy.
type TableSharder interface {
	// AddShardTable declares a table found on several servers (a spider vtable).
	AddShardTable(schema string, table string, duplicates []*ServerMonitor)
	// SetUniversalTable federates a table to every master of the sharding (the API).
	SetUniversalTable(schema string, table string) error
	// ReshardTable spreads a table over clusters (the API).
	ReshardTable(schema string, table string, clusters map[string]*Cluster) error
	// MoveTable moves a table to another cluster of the sharding (the API).
	MoveTable(schema string, table string, destCluster *Cluster) error
}

// MonitorAccountHolder monitors the databases with an account of its own, whose password follows
// the cluster's monitoring password. ProxySQL.
type MonitorAccountHolder interface {
	RotateMonitoringPasswords(password string)
}

// AdminAccountHolder has its own admin account, set from the cluster's proxy credential.
// ProxySQL.
type AdminAccountHolder interface {
	// RotateAdminAndMonitorPasswords is the cluster's password rotation: the monitoring
	// password, the admin one, then the proxy's credential.
	RotateAdminAndMonitorPasswords(monitorPassword string, adminPassword string)
	// SetAdminCredential sets the admin credential (user:password) and restarts the proxy.
	SetAdminCredential(credential string)
}

// DatabaseUsersHolder is a database itself, with users of its own: a credential change reaches
// its users and its connection. MariadbShardProxy.
type DatabaseUsersHolder interface {
	// RotateDatabaseCredential sets the credential (user:password): its password, the proxy's
	// credential, its own connection, the users named as the proxy's.
	RotateDatabaseCredential(credential string)
}

// ProvisionedSettingsHolder keeps the settings its provisioned service was rendered with:
// recorded at the provisioning, forgotten at the unprovisioning. HAProxy.
type ProvisionedSettingsHolder interface {
	SnapshotProvisionedSettings()
	DropProvisionedSettings()
}

// ActiveBootstrapper writes nothing on a standby monitor: its bootstrap runs again when the
// monitor becomes Active (#2544). ProxySQL.
type ActiveBootstrapper interface {
	InitOnActivation()
}

// MonitorReleaser runs something in the background beside its monitor, stopped when the monitor
// is released. MyProxy.
type MonitorReleaser interface {
	ReleaseMonitor()
}

// ContainerProxy runs as a container and describes it (ProxyContainer); the orchestrator renders
// it the same way for every proxy (#2691). HAProxy, ProxySQL, MariadbShardProxy, and
// MaxScale and Sphinx (plugins/proxies).
type ContainerProxy interface {
	ProxyContainer() ProxyContainer
}

// EnginesBundleProxy is a database engine from the database's own official image, its engines
// fetched by a bundle container before it starts (ENGINES_BUNDLE.md). MariadbShardProxy.
type EnginesBundleProxy interface {
	// EnginesBundle are the engines to fetch, none when the bundle does not apply.
	EnginesBundle() []string
	// EnginesBundleImage is the service's variable holding the image the bundle runs in.
	EnginesBundleImage() string
}

// ScheduledTaskProxy runs a task of its service on a schedule. Sphinx (the reindex).
type ScheduledTaskProxy interface {
	ScheduledTask() ProxyTask
}

// ProxyPlacement is which agents a proxy's service is placed on when the orchestrator takes a
// whole service template (TemplatedProxy).
type ProxyPlacement int

const (
	// PlaceOnProxyAgents: the proxies' agents (prov-proxy-agents).
	PlaceOnProxyAgents ProxyPlacement = iota
	// PlaceOnDatabaseAgents: the databases' agents (prov-db-agents).
	PlaceOnDatabaseAgents
	// PlaceOnSphinxAgents: the Sphinx agents (prov-sphinx-agents).
	PlaceOnSphinxAgents
)

// ProxyTemplateProvisioning is how a TemplatedProxy is provisioned: its service, its placement,
// how its template lists the database servers, and two orderings of the definition push.
type ProxyTemplateProvisioning struct {
	ServiceName     string // the service the definition is pushed for
	Placement       ProxyPlacement
	ServerSeparator string // between the database servers its template lists
	// PlacementGatesDefinition: off its placement nothing at all is pushed, the definition
	// either (the sharding proxy); otherwise only the template waits for the placement.
	PlacementGatesDefinition bool
	// DefinitionWithTemplate: the definition is pushed with the template only, never alone
	// (Sphinx).
	DefinitionWithTemplate bool
}

// TemplatedProxy renders a whole service template of its own, for an orchestrator that takes one
// (the OpenSVC collector API, opensvc-use-collector-api; OpenSVC v2): the template is the proxy's
// code, unchanged (#2691). HAProxy, ProxySQL, MariadbShardProxy, and MaxScale and
// Sphinx (plugins/proxies).
type TemplatedProxy interface {
	TemplateProvisioning() ProxyTemplateProvisioning
	ServiceTemplate(collector opensvc.Collector, servers string, agent opensvc.Host) (string, error)
}

// SelfServingProxy can already be serving before its provisioning (a sharding proxy declared in
// several clusters): then it is not provisioned again. MariadbShardProxy.
type SelfServingProxy interface {
	AlreadyServing() bool
}

// HostProcessProxy runs as a process on the monitor's own host (the localhost orchestrator): it
// provisions, unprovisions, starts and stops that process itself (#2691). HAProxy,
// ProxySQL, MariadbShardProxy.
type HostProcessProxy interface {
	ProvisionProcess() error
	UnprovisionProcess() error
	StartProcess() error
	StopProcess() error
}

// HostInstalledProxy is installed over SSH by the on-premise path as a packaged service: its
// bootstrap, then the service the on-premise path provisions, starts and stops
// (prov_onpremise_prx.go). Whether it gets a VM of its own is OwnHostProxy. ProxySQL.
type HostInstalledProxy interface {
	DatabaseProxy
	// OnPremiseProvisionService installs it: its bootstrap, then what makes the service run on the
	// configuration the bootstrap wrote.
	OnPremiseProvisionService() error
	OnPremiseUnprovisionService()
	OnPremiseStartService() error
	OnPremiseStopService() error
}

// DatabaseServerProxy runs on a database server of its own, which the on-premise path provisions,
// starts and stops as a database (prov_onpremise_prx.go) before it bootstraps the sharding. The
// sharding proxy.
type DatabaseServerProxy interface {
	DatabaseProxy
	// DatabaseServer is the monitor of its database server.
	DatabaseServer() *ServerMonitor
	// BootstrapSharding creates its system tables and its links to the shards.
	BootstrapSharding() error
}

// ReadOnMasterPusher applies proxy-servers-read-on-master live, when the setting changes
// (PushMaxscaleReadOnMaster), never on the monitoring tick. MaxScale (master_accept_reads).
type ReadOnMasterPusher interface {
	PushMasterAcceptReads()
}

// FailoverFalsePositiveChecker tells whether the proxy still sees the master the failover is
// about to replace running: the failover is then a false positive (isMaxscaleSupectRunning,
// failover-falsepositive-maxscale). MaxScale.
type FailoverFalsePositiveChecker interface {
	// master is the cluster's master, read at each use (it may change during the check's wait)
	CheckFailoverFalsePositive(master func() *ServerMonitor) bool
}

// OwnHostProxy is installed on a host of its own (its own VM) on a backend that creates hosts:
// the proxies the on-premise path installs over SSH, whose bootstrap under
// static/configurator/onpremise writes the generated configuration. OwnHost says whether this
// proxy, as configured, gets that VM. ProxySQL, HAProxy.
type OwnHostProxy interface {
	OwnHost() bool
}

// compile-time: each proxy declares the capabilities it has (the proxies moved under
// plugins/proxies declare theirs in their own package)
var (
)
