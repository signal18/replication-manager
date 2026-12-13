// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// This file holds what the lock helpers of one session need on 3.1 (#2553): on develop they live with
// the CDC helpers (schema_cdc_postgres.go, schema_cdc_snapshot.go), which 3.1 does not have.

package dbhelper

import (
	"context"
	"database/sql"
	"fmt"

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

// execConn is a pool or one session: *sqlx.DB, *sqlx.Conn.
type execConn interface {
	ExecContext(ctx context.Context, query string, args ...interface{}) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...interface{}) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...interface{}) *sql.Row
}

// BackupStage runs BACKUP STAGE stage (START, BLOCK_DDL, BLOCK_COMMIT, END) on conn: the DDL block of
// a logical backup. The stages are the session's: every one on the same pinned session, ended by END or
// by the end of the session (#2553). MariaDB only (10.4.1 and later), its BACKUP privilege (RELOAD
// before 10.5): MySQL and PostgreSQL have no backup stage, an error on PostgreSQL.
func BackupStage(ctx context.Context, conn *sqlx.Conn, stage string) (string, error) {
	switch stage {
	case "START", "BLOCK_DDL", "BLOCK_COMMIT", "END":
	default:
		return "", fmt.Errorf("BACKUP STAGE %q: START, BLOCK_DDL, BLOCK_COMMIT or END", stage)
	}
	if IsPostgresConn(conn) {
		return "", fmt.Errorf("BACKUP STAGE: MariaDB's, PostgreSQL has none")
	}
	query := "BACKUP STAGE " + stage
	_, err := conn.ExecContext(ctx, query)
	return query, err
}
