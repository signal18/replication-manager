// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// Package proxies is the family of the proxy implementations: each subdirectory
// plugins/proxies/<name> is one implementation of the proxy interface, cluster.DatabaseProxy
// (cluster/prx.go), and of the capability interfaces it has (cluster/prx_capability.go).
//
// An implementation imports the cluster package and registers its kind at init
// (cluster.RegisterProxyKind); the cluster package never imports it, so the compiler refuses
// the common code any use of its concrete type. This package links the built-in
// implementations into the binary: the server package imports it.
//
// The interface itself stays in the cluster package while its methods take the cluster's own
// types (*cluster.Cluster, *cluster.ServerMonitor); it moves here when they no longer do, and
// the implementations then stop importing the cluster package, as the orchestrator backends
// under plugins/orchestrators. Design: doc/implementation/plugins/proxies/PACKAGE_SPLIT.md.
package proxies

import (
	// the built-in proxy implementations, registered at init
	_ "github.com/signal18/replication-manager/plugins/proxies/consul"
	_ "github.com/signal18/replication-manager/plugins/proxies/external"
	_ "github.com/signal18/replication-manager/plugins/proxies/haproxy"
	_ "github.com/signal18/replication-manager/plugins/proxies/janitor"
	_ "github.com/signal18/replication-manager/plugins/proxies/maxscale"
	_ "github.com/signal18/replication-manager/plugins/proxies/myproxy"
	_ "github.com/signal18/replication-manager/plugins/proxies/proxysql"
	_ "github.com/signal18/replication-manager/plugins/proxies/shardproxy"
	_ "github.com/signal18/replication-manager/plugins/proxies/sphinx"
)
