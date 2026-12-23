// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import "github.com/signal18/replication-manager/plugins/proxies"

// Proxy capabilities (#2688): the capability interfaces are plugins/proxies' (capability.go); the
// common code names them through these aliases. A capability is asked by a type assertion on the
// capability (if r, ok := pri.(QueryRuleRouter); ok), never by the proxy's kind.
type (
	QueryRuleRouter              = proxies.QueryRuleRouter
	MonitorAccountHolder         = proxies.MonitorAccountHolder
	AdminAccountHolder           = proxies.AdminAccountHolder
	DatabaseUsersHolder          = proxies.DatabaseUsersHolder
	ProvisionedSettingsHolder    = proxies.ProvisionedSettingsHolder
	ActiveBootstrapper           = proxies.ActiveBootstrapper
	MonitorReleaser              = proxies.MonitorReleaser
	ContainerProxy               = proxies.ContainerProxy
	EnginesBundleProxy           = proxies.EnginesBundleProxy
	ScheduledTaskProxy           = proxies.ScheduledTaskProxy
	ProxyPlacement               = proxies.ProxyPlacement
	ProxyTemplateProvisioning    = proxies.ProxyTemplateProvisioning
	TemplatedProxy               = proxies.TemplatedProxy
	SelfServingProxy             = proxies.SelfServingProxy
	HostProcessProxy             = proxies.HostProcessProxy
	HostInstalledProxy           = proxies.HostInstalledProxy
	ReadOnMasterPusher           = proxies.ReadOnMasterPusher
	OwnHostProxy                 = proxies.OwnHostProxy
	FailoverFalsePositiveChecker = proxies.FailoverFalsePositiveChecker
	TableSharder                 = proxies.TableSharder
	DatabaseServerProxy          = proxies.DatabaseServerProxy
)

const (
	PlaceOnProxyAgents    = proxies.PlaceOnProxyAgents
	PlaceOnDatabaseAgents = proxies.PlaceOnDatabaseAgents
	PlaceOnSphinxAgents   = proxies.PlaceOnSphinxAgents
)
