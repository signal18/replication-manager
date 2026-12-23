// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import "github.com/signal18/replication-manager/plugins/proxies"

// Proxy capabilities (#2688): the capability interfaces are plugins/proxies' (capability.go); the
// common code names them through these aliases. A capability is asked by a type assertion on the
// capability (if r, ok := pri.(QueryRuleRouter); ok), never by the proxy's kind.
type (
	QueryRuleRouter           = proxies.QueryRuleRouter
	MonitorAccountHolder      = proxies.MonitorAccountHolder
	AdminAccountHolder        = proxies.AdminAccountHolder
	DatabaseUsersHolder       = proxies.DatabaseUsersHolder
	ProvisionedSettingsHolder = proxies.ProvisionedSettingsHolder
	ActiveBootstrapper        = proxies.ActiveBootstrapper
	MonitorReleaser           = proxies.MonitorReleaser
	ContainerProxy            = proxies.ContainerProxy
	EnginesBundleProxy        = proxies.EnginesBundleProxy
	ScheduledTaskProxy        = proxies.ScheduledTaskProxy
	ProxyPlacement            = proxies.ProxyPlacement
	ProxyTemplateProvisioning = proxies.ProxyTemplateProvisioning
	TemplatedProxy            = proxies.TemplatedProxy
	SelfServingProxy          = proxies.SelfServingProxy
	HostProcessProxy          = proxies.HostProcessProxy
	HostInstalledProxy        = proxies.HostInstalledProxy
	ReadOnMasterPusher        = proxies.ReadOnMasterPusher
	OwnHostProxy              = proxies.OwnHostProxy
)

const (
	PlaceOnProxyAgents    = proxies.PlaceOnProxyAgents
	PlaceOnDatabaseAgents = proxies.PlaceOnDatabaseAgents
	PlaceOnSphinxAgents   = proxies.PlaceOnSphinxAgents
)

// The capabilities that still name the cluster's own types; they move to plugins/proxies when
// their proxies are converted to the cluster view (PACKAGE_SPLIT.md).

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

// FailoverFalsePositiveChecker tells whether the proxy still sees the master the failover is
// about to replace running: the failover is then a false positive (isMaxscaleSupectRunning,
// failover-falsepositive-maxscale). MaxScale.
type FailoverFalsePositiveChecker interface {
	// master is the cluster's master, read at each use (it may change during the check's wait)
	CheckFailoverFalsePositive(master func() *ServerMonitor) bool
}
