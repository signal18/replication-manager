// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// repl-mariadb-memcached-cdc (binary also replplugin-memcached) is the Memcached destination of
// the CDC core (plugins/replication/cdc): an index of a denormalizing query written into one
// Memcached app or several masters, one key per row placed by consistent hashing (ketama)
// (CDC_CORE.md, "Valkey and Memcached destinations"). Public and free.
package main

import "github.com/signal18/replication-manager/plugins/replication/cdc"

func main() { cdc.Main(cdc.NewMemcached()) }
