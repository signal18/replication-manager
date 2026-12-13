// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package dbhelper

import (
	"context"
	"fmt"
	"regexp"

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

// BackupStage runs BACKUP STAGE stage (START, BLOCK_DDL, BLOCK_COMMIT, END) on conn: the lock step
// that opens several consistent snapshots at one point of the binary log (an init read by several
// sessions), or the DDL block of a logical backup. The stages are the session's: every one on the
// same pinned session, ended by END or by the end of the session (#2553). MariaDB only (10.4.1 and
// later), its BACKUP privilege (RELOAD before 10.5): MySQL has no commit block of its kind,
// PostgreSQL shares one exported snapshot instead (ExportSnapshot): both an error.
func BackupStage(ctx context.Context, conn *sqlx.Conn, stage string) (string, error) {
	switch stage {
	case "START", "BLOCK_DDL", "BLOCK_COMMIT", "END":
	default:
		return "", fmt.Errorf("BACKUP STAGE %q: START, BLOCK_DDL, BLOCK_COMMIT or END", stage)
	}
	if IsPostgresConn(conn) {
		return "", fmt.Errorf("BACKUP STAGE: MariaDB's, a PostgreSQL source shares an exported snapshot")
	}
	query := "BACKUP STAGE " + stage
	_, err := conn.ExecContext(ctx, query)
	return query, err
}

// ExportSnapshot opens a REPEATABLE READ transaction on conn and exports its snapshot for other
// sessions (pg_export_snapshot): PostgreSQL's way to read one snapshot from several sessions,
// which StartSnapshotAt imports; valid while conn's transaction lasts. MariaDB and MySQL: none
// (BackupStage and a snapshot per session), an error.
func ExportSnapshot(ctx context.Context, conn *sqlx.Conn) (string, []string, error) {
	if !IsPostgresConn(conn) {
		return "", nil, fmt.Errorf("an exported snapshot is PostgreSQL's: MariaDB opens one per session under BACKUP STAGE BLOCK_COMMIT")
	}
	ran, err := StartConsistentSnapshot(ctx, conn)
	if err != nil {
		return "", ran, err
	}
	q := "SELECT pg_export_snapshot()"
	ran = append(ran, q)
	var id string
	err = conn.QueryRowContext(ctx, q).Scan(&id)
	return id, ran, err
}

var snapshotID = regexp.MustCompile(`^[0-9A-Fa-f-]+$`)

// StartSnapshotAt opens on conn a REPEATABLE READ transaction reading the snapshot id another
// session exported (SET TRANSACTION SNAPSHOT). PostgreSQL only; MariaDB and MySQL: an error.
func StartSnapshotAt(ctx context.Context, conn *sqlx.Conn, id string) ([]string, error) {
	if !IsPostgresConn(conn) {
		return nil, fmt.Errorf("an imported snapshot is PostgreSQL's")
	}
	if !snapshotID.MatchString(id) {
		return nil, fmt.Errorf("snapshot id %q: invalid", id)
	}
	stmts := []string{"BEGIN ISOLATION LEVEL REPEATABLE READ", "SET TRANSACTION SNAPSHOT '" + id + "'"}
	for i, q := range stmts {
		if _, err := conn.ExecContext(ctx, q); err != nil {
			return stmts[:i+1], err
		}
	}
	return stmts, nil
}
