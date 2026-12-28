// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// repl-mariadb-postgresql-cdc (binary of this build: replplugin-postgres), public edition: the
// PostgreSQL destination of the CDC core (plugins/replication/cdc, cdc/pgdest), a MariaDB
// source's tables copied as they are (table mode) into tables of a PostgreSQL server, partitioned
// by RANGE when the index says so, each checkpoint applied in one PostgreSQL transaction with its
// position. The index mode (an index's denormalizing query applied set-based into partitioned
// tables) is the enterprise edition of the same plugin, built with the enterprise build tag and
// signed; this edition refuses an index with that reason. CDC_POSTGRESQL_DESTINATION.md.
package main

import (
	"github.com/signal18/replication-manager/plugins/replication/cdc"
	"github.com/signal18/replication-manager/plugins/replication/cdc/pgdest"
)

func main() { cdc.Main(pgdest.PostgreSQL{}) }
