// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// repl-mariadb-valkey-cdc (binary also replplugin-valkey) is the Valkey/Redis destination of the
// CDC core (cluster/replplugin/cdc): an index of a denormalizing query written into a Valkey app
// as one key per row (<slave_table>:<document id>, the row as JSON), kept by SET/UNLINK
// (CDC_CORE.md, "Valkey and Memcached destinations"). Public and free.
package main

import "github.com/signal18/replication-manager/cluster/replplugin/cdc"

func main() { cdc.Main(cdc.NewValkey()) }
