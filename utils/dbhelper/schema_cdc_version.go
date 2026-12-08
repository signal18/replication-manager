// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package dbhelper

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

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
		// the server checks nothing then: a row out of the partition's range would be pruned away
		// from every query, and no count would see it; checked here first, refused with the reason
		if q, err := CheckPartitionRange(ctx, conn, schema, table, partition, with); err != nil {
			return q, err
		}
		query += " WITHOUT VALIDATION"
	}
	_, err = conn.ExecContext(ctx, query)
	return query, err
}

// ExchangePartitionChecked exchanges partition of schema.table with schema.with WITHOUT VALIDATION,
// its rows' range checked before by the caller (CheckPartitionRange, run at once for several
// partitions: each exchange takes the table's exclusive metadata lock, its check does not need it).
// PostgreSQL: ExchangePartition's own (ATTACH checks the bounds).
func ExchangePartitionChecked(ctx context.Context, conn *sqlx.Conn, schema, table, partition, with string) (string, error) {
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
	query := "ALTER TABLE " + t + " EXCHANGE PARTITION " + QuoteMySQLIdentifier(partition) + " WITH TABLE " + w + " WITHOUT VALIDATION"
	_, err = conn.ExecContext(ctx, query)
	return query, err
}

// CheckPartitionRange checks that every row of schema.with belongs to the RANGE partition
// partition of schema.table: its expression at or above the previous partition's bound (the
// first partition takes every lower value and NULL) and below its own (MAXVALUE: no bound). An
// error names the partition, its range and the table holding a row outside it. The bounds and
// the expression are the server's own (information_schema.PARTITIONS). PostgreSQL: nothing to
// check, its ATTACH PARTITION checks the rows against the bounds itself.
func CheckPartitionRange(ctx context.Context, conn *sqlx.Conn, schema, table, partition, with string) (string, error) {
	if IsPostgresConn(conn) {
		return "", nil
	}
	w, err := quotedTable(schema, with)
	if err != nil {
		return "", err
	}
	q := "SELECT PARTITION_NAME, PARTITION_METHOD, PARTITION_EXPRESSION, PARTITION_DESCRIPTION FROM information_schema.PARTITIONS WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ? ORDER BY PARTITION_ORDINAL_POSITION"
	type part struct {
		Name, Method, Expr, Desc string
	}
	var parts []part
	// a Spider table's partitions from its definition (schema_spider_safe.go)
	d, spider, dq, err := spiderDefinitionIf(ctx, conn, schema, table)
	if err != nil {
		return dq, err
	}
	if spider {
		q = dq
		for _, p := range d.Parts {
			parts = append(parts, part{Name: p.Name, Method: d.Method, Expr: d.Expression, Desc: p.LessThan})
		}
	}
	rows, err := conn.QueryxContext(ctx, q, schema, table)
	if spider {
		rows, err = nil, nil
	}
	if err != nil {
		return q, err
	}
	for rows != nil && rows.Next() {
		var p part
		var name, method, expr, desc *string
		if err := rows.Scan(&name, &method, &expr, &desc); err != nil {
			rows.Close()
			return q, err
		}
		for dst, src := range map[*string]*string{&p.Name: name, &p.Method: method, &p.Expr: expr, &p.Desc: desc} {
			if src != nil {
				*dst = *src
			}
		}
		parts = append(parts, p)
	}
	if rows != nil {
		rows.Close()
		if err := rows.Err(); err != nil {
			return q, err
		}
	}
	at := -1
	for i, p := range parts {
		if p.Name == partition {
			at = i
		}
	}
	if at < 0 {
		return q, fmt.Errorf("%s.%s has no partition %s", schema, table, partition)
	}
	p := parts[at]
	if !strings.HasPrefix(strings.ToUpper(p.Method), "RANGE") || p.Expr == "" {
		return q, fmt.Errorf("partition %s of %s.%s: a RANGE partition is checked, not %s", partition, schema, table, p.Method)
	}
	expr := p.Expr
	if strings.Contains(strings.ToUpper(p.Method), "COLUMNS") && strings.Contains(expr, ",") {
		return q, fmt.Errorf("partition %s of %s.%s: a RANGE COLUMNS of several columns is not checked", partition, schema, table)
	}
	var out []string
	lower := ""
	if at > 0 {
		lower = parts[at-1].Desc
		out = append(out, "("+expr+") IS NULL", "("+expr+") < "+lower)
	}
	if !strings.EqualFold(p.Desc, "MAXVALUE") {
		out = append(out, "("+expr+") >= "+p.Desc)
	}
	if len(out) == 0 {
		return q, nil // the only partition, unbounded: every row belongs to it
	}
	query := "SELECT COUNT(*) FROM (SELECT 1 FROM " + w + " WHERE " + strings.Join(out, " OR ") + " LIMIT 1) x"
	var n int
	if err := conn.QueryRowxContext(ctx, query).Scan(&n); err != nil {
		return query, err
	}
	if n > 0 {
		lo := lower
		if lo == "" {
			lo = "-inf"
		}
		return query, fmt.Errorf("%s.%s holds a row outside partition %s of %s.%s (%s from %s to %s): never exchanged in", schema, with, partition, schema, table, expr, lo, p.Desc)
	}
	return query, nil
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
// PostgreSQL: the ALTER TABLE ... RENAME TO in one transaction). then: PostgreSQL statements run in
// the same transaction after the renames (ViewRepointStatements: the views of a switched table
// recreated on the table now under its name); MariaDB and MySQL take none (their views follow
// names), refused when given.
func RenameTables(ctx context.Context, conn *sqlx.Conn, schema string, renames []TableRename, then ...string) (string, error) {
	if len(renames) == 0 {
		return "", nil
	}
	if len(then) > 0 && !IsPostgresConn(conn) {
		return "", fmt.Errorf("statements after a RENAME TABLE are PostgreSQL's only (a MariaDB view follows the name)")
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
		return runInTransaction(ctx, conn, append(stmts, then...))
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

// DatadirFreeBytes is the free space of the filesystem holding the server's datadir, from
// information_schema.DISKS (the disks plugin: the longest mount path the datadir is under, its
// Available in KiB); known false when the server cannot tell (the plugin not loaded). PostgreSQL:
// known false, its SQL tells no free space of its data directory (T23).
func DatadirFreeBytes(ctx context.Context, conn *sqlx.Conn) (int64, bool, string, error) {
	if IsPostgresConn(conn) {
		return 0, false, "", nil
	}
	var datadir string
	q := "SELECT @@datadir"
	if err := conn.QueryRowxContext(ctx, q).Scan(&datadir); err != nil {
		return 0, false, q, err
	}
	q = "SELECT Path, Available FROM information_schema.DISKS"
	rows, err := conn.QueryxContext(ctx, q)
	if err != nil {
		if strings.Contains(err.Error(), "1109") || strings.Contains(err.Error(), "Unknown table") {
			return 0, false, q, nil
		}
		return 0, false, q, err
	}
	defer rows.Close()
	best, free := -1, int64(0)
	for rows.Next() {
		var path string
		var avail int64
		if err := rows.Scan(&path, &avail); err != nil {
			return 0, false, q, err
		}
		p := strings.TrimSuffix(path, "/") + "/"
		if strings.HasPrefix(strings.TrimSuffix(datadir, "/")+"/", p) && len(p) > best {
			best, free = len(p), avail*1024
		}
	}
	return free, best >= 0, q, rows.Err()
}

// CopyRowsInto writes every row of schema.from into schema.into, a row of the same key replaced
// (MariaDB: REPLACE INTO ... SELECT; PostgreSQL: INSERT ... ON CONFLICT DO NOTHING, the rows being
// the same): the rows of a load table put again into a partition already attached.
func CopyRowsInto(ctx context.Context, conn *sqlx.Conn, schema, into, from string) (string, error) {
	if IsPostgresConn(conn) {
		i, err := pgTable(schema, into)
		if err != nil {
			return "", err
		}
		f, err := pgTable(schema, from)
		if err != nil {
			return "", err
		}
		query := "INSERT INTO " + i + " SELECT * FROM " + f + " ON CONFLICT DO NOTHING"
		_, err = conn.ExecContext(ctx, query)
		return query, err
	}
	i, err := quotedTable(schema, into)
	if err != nil {
		return "", err
	}
	f, err := quotedTable(schema, from)
	if err != nil {
		return "", err
	}
	query := "REPLACE INTO " + i + " SELECT * FROM " + f
	_, err = conn.ExecContext(ctx, query)
	return query, err
}

// RebuildTableInKeyOrder rebuilds schema.table so its rows are stored in primary-key order: an
// InnoDB table loaded by several sessions at once has its clustered index's pages out of key
// order, and a cold scan reads them one at a time, without read-ahead (a test host 04/12: a
// partition of 7.4M rows scanned in 16.2 s, 2.85 s once rebuilt). MariaDB/MySQL: ALTER TABLE ...
// FORCE (an online rebuild, its clustered index built sorted). PostgreSQL: nothing (a heap table,
// read in file order whatever its key order; CLUSTER would take an exclusive lock and a full copy
// for no scan gain), the empty statement and no error.
func RebuildTableInKeyOrder(ctx context.Context, conn *sqlx.Conn, schema, table string) (string, error) {
	if IsPostgresConn(conn) {
		return "", nil
	}
	t, err := quotedTable(schema, table)
	if err != nil {
		return "", err
	}
	query := "ALTER TABLE " + t + " FORCE"
	_, err = conn.ExecContext(ctx, query)
	return query, err
}

// ddlOnTableQuery finds the other sessions running a DDL statement on one table (its quoted
// schema.table in the statement, one of the DDL verbs leading it).
const ddlOnTableQuery = "SELECT ID FROM information_schema.PROCESSLIST WHERE ID <> CONNECTION_ID() AND COMMAND = 'Query' AND INFO IS NOT NULL AND LOCATE(?, INFO) > 0 AND INFO REGEXP '^[[:space:]]*(ALTER|OPTIMIZE|TRUNCATE|CREATE([[:space:]]+UNIQUE)?[[:space:]]+INDEX|DROP[[:space:]]+INDEX)[[:space:]]'"

// StopDDLOnTable makes sure no other session runs a DDL statement on schema.table before the
// caller drops it: each one found (an ALTER TABLE ... FORCE a cut process left running on the
// server, an OPTIMIZE) is killed (KILL QUERY: an in-place rebuild rolls back, dropping its copy),
// then the processlist is read again until none is left or wait has passed (an error then). A DROP
// racing a running rebuild under redo pressure held dict_sys.latch past
// innodb_fatal_semaphore_wait_threshold and the server aborted (MariaDB 12.3.4, 04/12).
// PostgreSQL: nothing (its DDL takes the table's lock in a transaction: a DROP waits for it, no
// server-wide latch), the empty statement. Returns the statements run.
func StopDDLOnTable(ctx context.Context, conn *sqlx.Conn, schema, table string, wait time.Duration) ([]string, error) {
	if IsPostgresConn(conn) {
		return nil, nil
	}
	t, err := quotedTable(schema, table)
	if err != nil {
		return nil, err
	}
	var ran []string
	deadline := time.Now().Add(wait)
	killed := map[int64]bool{}
	for {
		var ids []int64
		if err := conn.SelectContext(ctx, &ids, ddlOnTableQuery, t); err != nil {
			return append(ran, ddlOnTableQuery), err
		}
		if len(ids) == 0 {
			return ran, nil
		}
		for _, id := range ids {
			if killed[id] {
				continue
			}
			q := fmt.Sprintf("KILL QUERY %d", id)
			if _, err := conn.ExecContext(ctx, q); err != nil && !strings.Contains(err.Error(), "1094") { // 1094: the thread ended meanwhile
				return append(ran, q), err
			}
			killed[id] = true
			ran = append(ran, q)
		}
		if time.Now().After(deadline) {
			return ran, fmt.Errorf("%s: a DDL statement still runs on it (sessions %v) after %s", t, ids, wait)
		}
		select {
		case <-ctx.Done():
			return ran, ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// indexObjectRe: the name of an object an index's destination <t> made beside it, after "<t>_": a
// version's table and its objects (<uuid>, <uuid>_<p>, <uuid>_<p>_g, <uuid>_empty, <uuid>_live), a
// version's load table (<p>_<uuid>), a partition's table of the per-partition destination (<p>,
// <p>_g: p and 8 or 14 digits), its empty table and its live view. Never another destination whose
// name starts with <t>_ (sales and sales_ap side by side: sales_ap_<uuid> is not sales').
var indexObjectRe = regexp.MustCompile(`^(?:([0-9a-f]{32})(?:_.*)?|p[0-9]{8,14}(?:_g)?(?:_[0-9a-f]{32})?|empty|live)$`)

// IndexObject is one table or view of an index's destination: Base, the version it belongs to
// (<t>_<uuid>), or the destination table itself.
type IndexObject struct {
	Name, Type, Engine, Base string
}

// ListIndexObjects lists the destination table schema.table of a CDC index and every object made
// beside it (indexObjectRe): its versions' tables, partitions' tables, load tables, empty tables
// and live views. MariaDB only: a PostgreSQL target's index objects are not listed here (an early
// return, none), its versions are plain tables its destination drops itself.
func ListIndexObjects(ctx context.Context, conn *sqlx.Conn, schema, table string) ([]IndexObject, string, error) {
	if IsPostgresConn(conn) {
		return nil, "", nil
	}
	// the definition only (TABLE_TYPE, ENGINE): no statistics, never a Spider table opened
	query := "SELECT TABLE_NAME, TABLE_TYPE, IFNULL(ENGINE, '') FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND (TABLE_NAME = ? OR LEFT(TABLE_NAME, CHAR_LENGTH(?) + 1) = CONCAT(?, '_')) ORDER BY TABLE_NAME"
	rows, err := conn.QueryxContext(ctx, query, schema, table, table, table)
	if err != nil {
		return nil, query, err
	}
	defer rows.Close()
	var out []IndexObject
	for rows.Next() {
		var o IndexObject
		if err := rows.Scan(&o.Name, &o.Type, &o.Engine); err != nil {
			return nil, query, err
		}
		o.Base = table
		if o.Name != table {
			m := indexObjectRe.FindStringSubmatch(o.Name[len(table)+1:])
			if m == nil {
				continue // another table sharing the name's head
			}
			if m[1] != "" {
				o.Base = table + "_" + m[1]
			}
		}
		out = append(out, o)
	}
	return out, query, rows.Err()
}

// DropIndexObjects drops the objects of ListIndexObjects in order: the Spider tables first (a
// front never left reading dropped tables), then the views, then the other tables, each after any
// DDL still running on it is stopped (StopDDLOnTable, wait). Returns the statements run.
func DropIndexObjects(ctx context.Context, conn *sqlx.Conn, schema string, objs []IndexObject, wait time.Duration) ([]string, error) {
	rank := func(o IndexObject) int {
		switch {
		case strings.EqualFold(o.Engine, "SPIDER"):
			return 0
		case strings.EqualFold(o.Type, "VIEW"):
			return 1
		}
		return 2
	}
	sorted := append([]IndexObject(nil), objs...)
	sort.SliceStable(sorted, func(i, j int) bool { return rank(sorted[i]) < rank(sorted[j]) })
	var ran []string
	for _, o := range sorted {
		t, err := quotedTable(schema, o.Name)
		if err != nil {
			return ran, err
		}
		q := "DROP VIEW IF EXISTS " + t
		if rank(o) != 1 {
			stopped, err := StopDDLOnTable(ctx, conn, schema, o.Name, wait)
			ran = append(ran, stopped...)
			if err != nil {
				return ran, err
			}
			q = "DROP TABLE IF EXISTS " + t
		}
		ran = append(ran, q)
		if _, err := conn.ExecContext(ctx, q); err != nil {
			return ran, err
		}
	}
	return ran, nil
}
