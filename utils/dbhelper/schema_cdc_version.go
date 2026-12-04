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

// The versions of a CDC index (CDC_S3_STREAM.md, "The build and the reload of an index:
// versions"): each build loads one table per destination partition (<t>_<p>_<uuid>), attaches
// them into the version's partitioned table (<t>_<uuid>), and switches it in for the clients by
// one RENAME TABLE. Every function answers for MariaDB/MySQL and PostgreSQL (T23): PostgreSQL's
// DDL is transactional, so a statement list run in one transaction is its atomic form.

// CreatePartitionLoadTable creates schema.table with the columns, keys and engine of schema.like
// and without its partitioning: the table one partition of a version is loaded into, ready to be
// exchanged with it. Nothing when it exists. MariaDB: CREATE TABLE LIKE, then REMOVE PARTITIONING
// when like is partitioned; PostgreSQL: CREATE TABLE (LIKE ... INCLUDING ALL), a plain table even
// when like is partitioned.
func CreatePartitionLoadTable(ctx context.Context, conn *sqlx.Conn, schema, table, like string) (string, error) {
	if IsPostgresConn(conn) {
		t, err := pgTable(schema, table)
		if err != nil {
			return "", err
		}
		l, err := pgTable(schema, like)
		if err != nil {
			return "", err
		}
		query := "CREATE TABLE IF NOT EXISTS " + t + " (LIKE " + l + " INCLUDING ALL)"
		_, err = conn.ExecContext(ctx, query)
		return query, err
	}
	t, err := quotedTable(schema, table)
	if err != nil {
		return "", err
	}
	l, err := quotedTable(schema, like)
	if err != nil {
		return "", err
	}
	query := "CREATE TABLE IF NOT EXISTS " + t + " LIKE " + l
	if _, err := conn.ExecContext(ctx, query); err != nil {
		return query, err
	}
	parts, q, err := GetPartitionNames(ctx, conn, schema, table)
	if err != nil {
		return query + "; " + q, err
	}
	if len(parts) == 0 {
		return query, nil
	}
	q = "ALTER TABLE " + t + " REMOVE PARTITIONING"
	_, err = conn.ExecContext(ctx, q)
	return query + "; " + q, err
}

// ExchangePartition attaches schema.with in place of the partition partition of schema.table,
// which then holds the partition's former rows, in one statement (the partition is never
// missing). validate false skips the server's check that every row of with belongs to the
// partition (MariaDB 11.4 and later, WITHOUT VALIDATION): the caller routed every row itself.
// PostgreSQL: in one transaction, the partition's table (<table>_<partition>) detached, the two
// tables' names swapped, the new one attached with the old one's bounds.
func ExchangePartition(ctx context.Context, conn *sqlx.Conn, schema, table, partition, with string, validate bool) (string, error) {
	if IsPostgresConn(conn) {
		return exchangePartitionPostgres(ctx, conn, schema, table, partition, with)
	}
	t, err := quotedTable(schema, table)
	if err != nil {
		return "", err
	}
	w, err := quotedTable(schema, with)
	if err != nil {
		return "", err
	}
	query := "ALTER TABLE " + t + " EXCHANGE PARTITION " + QuoteMySQLIdentifier(partition) + " WITH TABLE " + w
	if !validate {
		query += " WITHOUT VALIDATION"
	}
	_, err = conn.ExecContext(ctx, query)
	return query, err
}

func exchangePartitionPostgres(ctx context.Context, conn *sqlx.Conn, schema, table, partition, with string) (string, error) {
	partTable, err := PartitionTableName(table, partition)
	if err != nil {
		return "", err
	}
	t, err := pgTable(schema, table)
	if err != nil {
		return "", err
	}
	p, err := pgTable(schema, partTable)
	if err != nil {
		return "", err
	}
	w, err := pgTable(schema, with)
	if err != nil {
		return "", err
	}
	tmp := partTable + "_x"
	if len(tmp) > 63 {
		tmp = partTable[:63-2] + "_x"
	}
	pt, err := pgTable(schema, tmp)
	if err != nil {
		return "", err
	}
	q := "SELECT pg_get_expr(c.relpartbound, c.oid) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = $1 AND c.relname = $2"
	var bound string
	if err := conn.QueryRowxContext(ctx, q, schema, partTable).Scan(&bound); err != nil {
		return q, err
	}
	stmts := []string{
		"ALTER TABLE " + t + " DETACH PARTITION " + p,
		"ALTER TABLE " + p + " RENAME TO " + QuotePostgresIdentifier(tmp),
		"ALTER TABLE " + w + " RENAME TO " + QuotePostgresIdentifier(partTable),
		"ALTER TABLE " + pt + " RENAME TO " + QuotePostgresIdentifier(with),
		"ALTER TABLE " + t + " ATTACH PARTITION " + p + " " + bound,
	}
	return runInTransaction(ctx, conn, stmts)
}

// runInTransaction runs stmts in one transaction on conn (PostgreSQL: DDL included), rolled back
// at the first error.
func runInTransaction(ctx context.Context, conn *sqlx.Conn, stmts []string) (string, error) {
	query := strings.Join(stmts, "; ")
	if _, err := conn.ExecContext(ctx, "BEGIN"); err != nil {
		return "BEGIN", err
	}
	for _, s := range stmts {
		if _, err := conn.ExecContext(ctx, s); err != nil {
			conn.ExecContext(context.Background(), "ROLLBACK")
			return query, err
		}
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return query, err
	}
	return query, nil
}

// TableRename is one rename of RenameTables: From to To in the same schema.
type TableRename struct{ From, To string }

// RenameTables renames the tables of schema in one atomic statement: a query never finds one of
// them missing nor sees a part of the renames (MariaDB: one RENAME TABLE a TO b, c TO d;
// PostgreSQL: the ALTER TABLE ... RENAME TO in one transaction).
func RenameTables(ctx context.Context, conn *sqlx.Conn, schema string, renames []TableRename) (string, error) {
	if len(renames) == 0 {
		return "", nil
	}
	if IsPostgresConn(conn) {
		stmts := make([]string, 0, len(renames))
		for _, r := range renames {
			f, err := pgTable(schema, r.From)
			if err != nil {
				return "", err
			}
			if _, err := pgTable(schema, r.To); err != nil {
				return "", err
			}
			stmts = append(stmts, "ALTER TABLE "+f+" RENAME TO "+QuotePostgresIdentifier(r.To))
		}
		return runInTransaction(ctx, conn, stmts)
	}
	parts := make([]string, 0, len(renames))
	for _, r := range renames {
		f, err := quotedTable(schema, r.From)
		if err != nil {
			return "", err
		}
		t, err := quotedTable(schema, r.To)
		if err != nil {
			return "", err
		}
		parts = append(parts, f+" TO "+t)
	}
	query := "RENAME TABLE " + strings.Join(parts, ", ")
	_, err := conn.ExecContext(ctx, query)
	return query, err
}

// ListTablesWithSuffix lists the tables of schema whose name ends with suffix, an exact string
// (no pattern): the tables of one index version, found by its UUID.
func ListTablesWithSuffix(ctx context.Context, conn *sqlx.Conn, schema, suffix string) ([]string, string, error) {
	if suffix == "" {
		return nil, "", fmt.Errorf("an empty suffix lists every table")
	}
	query := "SELECT TABLE_NAME FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND RIGHT(TABLE_NAME, CHAR_LENGTH(?)) = ? ORDER BY TABLE_NAME"
	if IsPostgresConn(conn) {
		query = "SELECT table_name FROM information_schema.tables WHERE table_schema = $1 AND right(table_name, char_length($2)) = $2 ORDER BY table_name"
		var out []string
		err := conn.SelectContext(ctx, &out, query, schema, suffix)
		return out, query, err
	}
	var out []string
	err := conn.SelectContext(ctx, &out, query, schema, suffix, suffix)
	return out, query, err
}

// TableExists says whether schema.table exists (a table or a view).
func TableExists(ctx context.Context, conn *sqlx.Conn, schema, table string) (bool, string, error) {
	query := "SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?"
	if IsPostgresConn(conn) {
		query = "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = $1 AND table_name = $2"
	}
	var n int
	err := conn.QueryRowxContext(ctx, query, schema, table).Scan(&n)
	return n > 0, query, err
}
