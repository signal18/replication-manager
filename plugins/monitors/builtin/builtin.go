// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// Package builtin links the built-in product monitors into the binary: each subdirectory
// plugins/monitors/<product> registers its monitor at init (monitors.Register). The server package
// imports it; the cluster package never does (its tests do).
package builtin

import (
	// the built-in product monitors, registered at init
	_ "github.com/signal18/replication-manager/plugins/monitors/clickhouse"
	_ "github.com/signal18/replication-manager/plugins/monitors/elasticsearch"
	_ "github.com/signal18/replication-manager/plugins/monitors/kafka"
	_ "github.com/signal18/replication-manager/plugins/monitors/manticore"
	_ "github.com/signal18/replication-manager/plugins/monitors/memcached"
	_ "github.com/signal18/replication-manager/plugins/monitors/php"
	_ "github.com/signal18/replication-manager/plugins/monitors/rabbitmq"
	_ "github.com/signal18/replication-manager/plugins/monitors/redis"
	_ "github.com/signal18/replication-manager/plugins/monitors/rustfs"
)
