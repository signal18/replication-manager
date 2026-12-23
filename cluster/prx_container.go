// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import "github.com/signal18/replication-manager/plugins/orchestrators"

// How a proxy runs as a container (ContainerProxy, ScheduledTaskProxy) is plugins/orchestrators'
// ProxyContainer, ProxyBind and ProxyTask (proxy_container.go): one definition, which the proxies
// of plugins/proxies describe and the backends render (#2691). The common code names them
// through these aliases.
type (
	ProxyContainer = orchestrators.ProxyContainer
	ProxyBindRoot  = orchestrators.ProxyBindRoot
	ProxyBind      = orchestrators.ProxyBind
	ProxyTask      = orchestrators.ProxyTask
)

const (
	BindHost    = orchestrators.BindHost
	BindService = orchestrators.BindService
	BindPod     = orchestrators.BindPod
	BindName    = orchestrators.BindName
)

// orchestratorProxyContainer is the container as the backends read it: the same type.
func orchestratorProxyContainer(c ProxyContainer) orchestrators.ProxyContainer { return c }

// orchestratorProxyTask is the task as the backends read it: the same type.
func orchestratorProxyTask(t ProxyTask) orchestrators.ProxyTask { return t }
