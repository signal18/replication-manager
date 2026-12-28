// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// repl-mariadb-manticore-cdc (binary also replplugin-manticore) is the Manticore destination of
// the CDC core (plugins/replication/cdc): an index of a denormalizing query written into a
// Manticore real-time table over its MySQL protocol, its document id the index's
// replication_manager_doc_id (CDC_CORE.md, "Sphinx and Manticore"). Public and free.
package main

import "github.com/signal18/replication-manager/plugins/replication/cdc"

func main() { cdc.Main(&cdc.Manticore{}) }
