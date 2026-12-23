// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// repl-mariadb-rabbitmq-cdc (binary also replplugin-rabbitmq) is the RabbitMQ destination of the
// CDC core (plugins/replication/cdc): each row change of an index published to an exchange, routing
// key the slave table or the document id, persistent, one AMQP transaction per checkpoint with its
// position (CDC_CORE.md, "RabbitMQ destination").
package main

import "github.com/signal18/replication-manager/plugins/replication/cdc"

func main() { cdc.Main(cdc.NewRabbitMQ()) }
