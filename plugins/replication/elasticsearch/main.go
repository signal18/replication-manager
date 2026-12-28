// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// repl-mariadb-elasticsearch-cdc (binary also replplugin-elasticsearch) is the Elasticsearch
// destination of the CDC core (plugins/replication/cdc): an index of a denormalizing query written
// into an Elasticsearch app, one document per row (_id the index's document id, the row's columns
// its fields), kept by the _bulk API (CDC_CORE.md, "Elasticsearch destination").
package main

import "github.com/signal18/replication-manager/plugins/replication/cdc"

func main() { cdc.Main(cdc.NewElasticsearch()) }
