// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package dbhelper

import (
	"context"

	"github.com/jmoiron/sqlx"
)

// StartConsistentSnapshot opens the one consistent snapshot an init reads its source in (CDC_S3_STREAM.md,
// "The init and the reload of an index"): REPEATABLE READ for this session only (never the
// server's setting), then the snapshot. A server whose default is READ COMMITTED ignored WITH
// CONSISTENT SNAPSHOT: every range of the init read the data as of its own statement (dev3, 04/12).
// MariaDB and MySQL: SET SESSION TRANSACTION ISOLATION LEVEL REPEATABLE READ, START TRANSACTION
// WITH CONSISTENT SNAPSHOT. PostgreSQL: BEGIN ISOLATION LEVEL REPEATABLE READ (its snapshot is
// taken at the first statement). It returns the statements run.
func StartConsistentSnapshot(ctx context.Context, conn *sqlx.Conn) ([]string, error) {
	stmts := []string{"SET SESSION TRANSACTION ISOLATION LEVEL REPEATABLE READ", "START TRANSACTION WITH CONSISTENT SNAPSHOT"}
	if IsPostgresConn(conn) {
		stmts = []string{"BEGIN ISOLATION LEVEL REPEATABLE READ"}
	}
	for i, q := range stmts {
		if _, err := conn.ExecContext(ctx, q); err != nil {
			return stmts[:i+1], err
		}
	}
	return stmts, nil
}
