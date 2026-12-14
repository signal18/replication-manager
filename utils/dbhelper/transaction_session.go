// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// This file holds what the lock helpers of one session need on 3.1 (#2553): on develop they live with
// the CDC helpers (schema_cdc_postgres.go), which 3.1 does not have.

package dbhelper

import (
	"github.com/jmoiron/sqlx"
)

// Rebinder is a connection that rebinds placeholders: *sqlx.Conn, *sqlx.DB, *sqlx.Tx.
type Rebinder interface {
	Rebind(string) string
}

// IsPostgresConn says whether conn is a PostgreSQL connection (its driver binds $1, not ?).
func IsPostgresConn(conn Rebinder) bool {
	return conn != nil && conn.Rebind("?") == "$1"
}

// RebindQueryExecer is a pool (*sqlx.DB) or a single session (*sqlx.Conn): what a statement that may have
// to run on one session runs on (KillThreads on the session holding a switchover's read lock).
type RebindQueryExecer interface {
	Rebinder
	sqlx.QueryerContext
	sqlx.ExecerContext
}
