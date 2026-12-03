// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// repl-mariadb-kafka-cdc (binary also replplugin-kafka) is the Kafka destination of the CDC core
// (cluster/replplugin/cdc): an index written as messages on a topic, key the document id, value the
// row (json, msgpack or avro), a tombstone on a delete, one producer transaction per checkpoint with
// its position (CDC_CORE.md, "Kafka destination").
package main

import "github.com/signal18/replication-manager/cluster/replplugin/cdc"

func main() { cdc.Main(cdc.NewKafka()) }
