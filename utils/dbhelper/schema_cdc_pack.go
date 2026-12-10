// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package dbhelper

import (
	"context"
	"fmt"
	"strings"

	"github.com/jmoiron/sqlx"
)

// The pack requests of packed Aria (CDC_S3_STREAM.md, "Packed Aria, per partition"): aria_pack and
// aria_chk work on closed table files, next to the datadir, where neither the CDC plugin nor
// replication-manager runs. The plugin records a request per table to pack in
// <cdc schema>.cdc_pack_requests on the target; replication-manager, seeing one pending, dispatches
// the database jobs task ariapack; the dbjobs script packs every pending table and records each
// request's end (done or failed, with the commands' output). The table is the state the plugin
// waits on (F7). MariaDB only (Aria): every function returns an error for a PostgreSQL connection.

// PackRequestsTable is the table of the pack requests, in the CDC's schema.
const PackRequestsTable = "cdc_pack_requests"

// Pack request states.
const (
	PackPending = "pending"
	PackDone    = "done"
	PackFailed  = "failed"
)

func packTable(cdcSchema string, conn Rebinder) (string, error) {
	if IsPostgresConn(conn) {
		return "", fmt.Errorf("packed Aria: a MariaDB engine, not on PostgreSQL")
	}
	return quotedTable(cdcSchema, PackRequestsTable)
}

// EnsurePackRequests makes the pack requests' table when missing.
func EnsurePackRequests(ctx context.Context, conn *sqlx.Conn, cdcSchema string) (string, error) {
	t, err := packTable(cdcSchema, conn)
	if err != nil {
		return "", err
	}
	q := "CREATE TABLE IF NOT EXISTS " + t + " (id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY, table_schema VARCHAR(64) NOT NULL, table_name VARCHAR(64) NOT NULL, state VARCHAR(16) NOT NULL DEFAULT 'pending', result TEXT, requested_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP, ended_at DATETIME NULL, KEY (state)) ENGINE=InnoDB"
	_, err = conn.ExecContext(ctx, q)
	return q, err
}

// AddPackRequests records a pending request for each of tables of schema and returns their ids. The
// names are checked (letters, digits, _): the dbjobs script builds file paths from them.
func AddPackRequests(ctx context.Context, conn *sqlx.Conn, cdcSchema, schema string, tables []string) ([]int64, string, error) {
	t, err := packTable(cdcSchema, conn)
	if err != nil {
		return nil, "", err
	}
	q := "INSERT INTO " + t + " (table_schema, table_name, state) VALUES (?, ?, 'pending')"
	var ids []int64
	for _, n := range append([]string{schema}, tables...) {
		if !partitionName.MatchString(n) {
			return nil, "", fmt.Errorf("%q: a table packed by aria_pack is named with letters, digits and _ only", n)
		}
	}
	for _, n := range tables {
		r, err := conn.ExecContext(ctx, q, schema, n)
		if err != nil {
			return ids, q, err
		}
		id, err := r.LastInsertId()
		if err != nil {
			return ids, q, err
		}
		ids = append(ids, id)
	}
	return ids, q, nil
}

// PackRequestState is the state of a pack request and its result (the commands' output).
type PackRequestState struct {
	State, Result string
}

// GetPackRequests are the states of the requests ids.
func GetPackRequests(ctx context.Context, conn *sqlx.Conn, cdcSchema string, ids []int64) (map[int64]PackRequestState, string, error) {
	t, err := packTable(cdcSchema, conn)
	if err != nil {
		return nil, "", err
	}
	out := map[int64]PackRequestState{}
	if len(ids) == 0 {
		return out, "", nil
	}
	in := make([]string, len(ids))
	args := make([]interface{}, len(ids))
	for i, id := range ids {
		in[i], args[i] = "?", id
	}
	q := "SELECT id, state, COALESCE(result, '') FROM " + t + " WHERE id IN (" + strings.Join(in, ", ") + ")"
	rows, err := conn.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, q, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var s PackRequestState
		if err := rows.Scan(&id, &s.State, &s.Result); err != nil {
			return nil, q, err
		}
		out[id] = s
	}
	return out, q, rows.Err()
}

// CountPendingPackRequests is the count of pending pack requests on db's server, 0 when the table
// does not exist (no packed Aria index there).
func CountPendingPackRequests(ctx context.Context, db *sqlx.DB, cdcSchema string) (int, string, error) {
	if IsPostgresConn(db) {
		return 0, "", nil
	}
	q := "SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?"
	var n int
	if err := db.QueryRowxContext(ctx, q, cdcSchema, PackRequestsTable).Scan(&n); err != nil || n == 0 {
		return 0, q, err
	}
	t, err := quotedTable(cdcSchema, PackRequestsTable)
	if err != nil {
		return 0, "", err
	}
	q = "SELECT COUNT(*) FROM " + t + " WHERE state = 'pending'"
	err = db.QueryRowxContext(ctx, q).Scan(&n)
	return n, q, err
}

// FailPackRequests marks the requests ids failed with why (the plugin gave up waiting): a late pack
// of a table no one waits for any more changes nothing (the table is dropped by its round).
func FailPackRequests(ctx context.Context, conn *sqlx.Conn, cdcSchema string, ids []int64, why string) (string, error) {
	t, err := packTable(cdcSchema, conn)
	if err != nil {
		return "", err
	}
	q := "UPDATE " + t + " SET state = 'failed', result = ?, ended_at = NOW() WHERE id = ? AND state = 'pending'"
	for _, id := range ids {
		if _, err := conn.ExecContext(ctx, q, why, id); err != nil {
			return q, err
		}
	}
	return q, nil
}

// FlushNamedTables closes schema's tables (FLUSH TABLES t1, t2...: no lock held after it), so their
// files can be packed, or read again once packed.
func FlushNamedTables(ctx context.Context, conn *sqlx.Conn, schema string, tables []string) (string, error) {
	if IsPostgresConn(conn) {
		return "", fmt.Errorf("FLUSH TABLES: MariaDB's")
	}
	if len(tables) == 0 {
		return "", nil
	}
	q := make([]string, len(tables))
	for i, t := range tables {
		qt, err := quotedTable(schema, t)
		if err != nil {
			return "", err
		}
		q[i] = qt
	}
	s := "FLUSH TABLES " + strings.Join(q, ", ")
	_, err := conn.ExecContext(ctx, s)
	return s, err
}

// TableRowFormat is the row format of schema.table (information_schema.TABLES, the table named:
// never a Spider table, whose statistics this would ask), "" when there is no such table.
func TableRowFormat(ctx context.Context, conn *sqlx.Conn, schema, table string) (string, string, error) {
	if IsPostgresConn(conn) {
		return "", "", fmt.Errorf("ROW_FORMAT: MariaDB's")
	}
	if spider, q, err := IsSpiderTable(ctx, conn, schema, table); err != nil || spider {
		if spider {
			err = fmt.Errorf("%s.%s is a Spider table: no row format", schema, table)
		}
		return "", q, err
	}
	q := "SELECT IFNULL(ROW_FORMAT, '') FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?"
	var f string
	err := conn.QueryRowContext(ctx, q, schema, table).Scan(&f)
	if err != nil && strings.Contains(err.Error(), "no rows") {
		return "", q, nil
	}
	return f, q, err
}
