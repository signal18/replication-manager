// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// Package builtin links the built-in proxy implementations into the binary: each subdirectory
// plugins/proxies/<name> registers its kind at init (proxies.RegisterKind). The server package
// imports it; the cluster package never does. Design:
// doc/implementation/plugins/proxies/PACKAGE_SPLIT.md.
package builtin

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
