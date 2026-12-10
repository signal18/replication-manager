// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package dbhelper

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/jmoiron/sqlx"
)

// The reads of a CDC init by SELECT (CDC_CORE.md "Init"): a table read range by range on its
// primary key, and the earliest value of a partition column, both inside the consistent
// snapshot the caller opened on conn. Read only: nothing is written on the source (F1).
// MariaDB and MySQL only (T23): the CDC core reads a MariaDB source; a PostgreSQL source is
// another capture of the core (CDC_SOURCES.md), with its own initial load.

// SelectTableRange reads up to limit rows of schema.table (columns cols, in order) whose key
// columns come after the key after (none: from the start), in key order: one range of a
// keyset scan. The condition is written out (a > ? OR (a = ? AND b > ?)), which every
// server reads as a range of the primary key.
func SelectTableRange(ctx context.Context, conn *sqlx.Conn, schema, table string, cols, key []string, after []interface{}, limit int) (*sql.Rows, string, error) {
	quoted, err := QuoteMySQLTableIdentifier(schema + "." + table)
	if err != nil {
		return nil, "", err
	}
	if len(key) == 0 || limit <= 0 {
		return nil, "", fmt.Errorf("a range of %s.%s needs its key and a limit", schema, table)
	}
	query := "SELECT " + quoteColumns(cols) + " FROM " + quoted
	var args []interface{}
	if len(after) > 0 {
		if len(after) != len(key) {
			return nil, "", fmt.Errorf("a key of %d values for %d columns", len(after), len(key))
		}
		var ors []string
		for i := range key {
			var ands []string
			for j := 0; j < i; j++ {
				ands = append(ands, QuoteMySQLIdentifier(key[j])+" = ?")
				args = append(args, after[j])
			}
			ands = append(ands, QuoteMySQLIdentifier(key[i])+" > ?")
			args = append(args, after[i])
			ors = append(ors, "("+strings.Join(ands, " AND ")+")")
		}
		query += " WHERE " + strings.Join(ors, " OR ")
	}
	query += fmt.Sprintf(" ORDER BY %s LIMIT %d", quoteColumns(key), limit)
	rows, err := conn.QueryContext(ctx, query, args...)
	return rows, query, err
}

// keysetCondition is the condition "the key columns cols (alias-qualified when alias is set) come
// after the key after", written out (a > ? OR (a = ? AND b > ?)), which a server reads as a
// range of the key; op ">" after, "<=" up to (a < ? OR (a = ? AND b <= ?)).
func keysetCondition(alias string, cols []string, key []interface{}, op string) (string, []interface{}, error) {
	if len(key) != len(cols) || len(cols) == 0 {
		return "", nil, fmt.Errorf("a key of %d values for %d columns", len(key), len(cols))
	}
	strict, last := ">", ">"
	if op == "<=" {
		strict, last = "<", "<="
	}
	col := func(c string) string {
		if alias == "" {
			return QuoteMySQLIdentifier(c)
		}
		return alias + "." + QuoteMySQLIdentifier(c)
	}
	var ors []string
	var args []interface{}
	for i := range cols {
		var ands []string
		for j := 0; j < i; j++ {
			ands = append(ands, col(cols[j])+" = ?")
			args = append(args, key[j])
		}
		o := strict
		if i == len(cols)-1 {
			o = last
		}
		ands = append(ands, col(cols[i])+" "+o+" ?")
		args = append(args, key[i])
		ors = append(ors, "("+strings.Join(ands, " AND ")+")")
	}
	return "(" + strings.Join(ors, " OR ") + ")", args, nil
}

// SelectRangeUpperKey is the key of schema.table's row that closes a range of limit rows after
// the key after (none: from the start), in key order; nil when fewer rows remain (the range is
// the last one, open above). Read on an index of the key only, inside the caller's snapshot.
// MariaDB and MySQL only (see above).
func SelectRangeUpperKey(ctx context.Context, conn *sqlx.Conn, schema, table string, key []string, after []interface{}, limit int) ([]interface{}, string, error) {
	return SelectRangeUpperKeyWithin(ctx, conn, schema, table, key, after, limit, nil)
}

// KeyLead bounds the leading column of a key, both ends included: one lane of an init's read
// (the leading column's values From to To), read in key order apart from the other lanes.
type KeyLead struct {
	From, To int64
}

// leadCondition is "<col> BETWEEN ? AND ?" for lead (alias the column's table, "" none); "" for nil.
func leadCondition(alias, col string, lead *KeyLead) (string, []interface{}) {
	if lead == nil {
		return "", nil
	}
	c := QuoteMySQLIdentifier(col)
	if alias != "" {
		c = alias + "." + c
	}
	return c + " BETWEEN ? AND ?", []interface{}{lead.From, lead.To}
}

// SelectRangeUpperKeyWithin is SelectRangeUpperKey inside a lane: only the keys whose leading
// column is within lead (nil: every key). MariaDB and MySQL only, as SelectRangeUpperKey: a
// PostgreSQL source's initial load is its capture's own (an early error).
func SelectRangeUpperKeyWithin(ctx context.Context, conn *sqlx.Conn, schema, table string, key []string, after []interface{}, limit int, lead *KeyLead) ([]interface{}, string, error) {
	if IsPostgresConn(conn) {
		return nil, "", fmt.Errorf("a CDC init range of a PostgreSQL source is not read here: its capture has its own initial load")
	}
	quoted, err := QuoteMySQLTableIdentifier(schema + "." + table)
	if err != nil {
		return nil, "", err
	}
	if len(key) == 0 || limit <= 0 {
		return nil, "", fmt.Errorf("a range of %s.%s needs its key and a limit", schema, table)
	}
	query := "SELECT " + quoteColumns(key) + " FROM " + quoted
	var args []interface{}
	var conds []string
	if len(after) > 0 {
		where, a, err := keysetCondition("", key, after, ">")
		if err != nil {
			return nil, "", err
		}
		conds, args = append(conds, where), a
	}
	if c, a := leadCondition("", key[0], lead); c != "" {
		conds, args = append(conds, c), append(args, a...)
	}
	if len(conds) > 0 {
		query += " WHERE " + strings.Join(conds, " AND ")
	}
	query += fmt.Sprintf(" ORDER BY %s LIMIT 1 OFFSET %d", quoteColumns(key), limit-1)
	row, err := conn.QueryxContext(ctx, query, args...)
	if err != nil {
		return nil, query, err
	}
	defer row.Close()
	if !row.Next() {
		return nil, query, row.Err()
	}
	v, err := row.SliceScan()
	return v, query, err
}

// RangeQuery is the denormalizing query sql restricted to the rows whose driving table's key,
// held by the result columns cols, is after the key after (none: from the start) and up to the
// key upTo (none: no upper bound): `SELECT * FROM (sql) AS d WHERE <after> AND <up to>`. The
// condition is on the driving table's primary key, which MariaDB pushes into the derived table
// (as RestrictedQuery's): each range reads its own rows of the join, never the whole of it.
// With cols, the rows come ordered by them (ORDER BY d.<cols>): the order of the join is the
// plan's (a query driven from a small joined table returned its rows in that table's order), and
// the CDC loads each destination partition in the order its rows come, its pages contiguous only
// when that is the key's (a sort of one range, nothing when the plan reads the key's order).
func RangeQuery(sql string, cols []string, after, upTo []interface{}) (string, []interface{}, error) {
	return RangeQueryWithin(sql, cols, after, upTo, nil)
}

// RangeQueryWithin is RangeQuery inside a lane: only the rows whose driving key's leading column
// (cols[0]) is within lead (nil: no lane). A pure statement, every engine's (the PostgreSQL
// source's initial load is its capture's own: never sent there).
func RangeQueryWithin(sql string, cols []string, after, upTo []interface{}, lead *KeyLead) (string, []interface{}, error) {
	var conds []string
	var args []interface{}
	if lead != nil {
		if len(cols) == 0 {
			return "", nil, fmt.Errorf("a lane of the key needs its columns")
		}
		c, a := leadCondition("d", cols[0], lead)
		conds, args = append(conds, c), append(args, a...)
	}
	if len(after) > 0 {
		c, a, err := keysetCondition("d", cols, after, ">")
		if err != nil {
			return "", nil, err
		}
		conds, args = append(conds, c), append(args, a...)
	}
	if len(upTo) > 0 {
		c, a, err := keysetCondition("d", cols, upTo, "<=")
		if err != nil {
			return "", nil, err
		}
		conds, args = append(conds, c), append(args, a...)
	}
	q := "SELECT * FROM (" + sql + ") AS d"
	if len(conds) > 0 {
		q += " WHERE " + strings.Join(conds, " AND ")
	}
	if len(cols) > 0 {
		order := make([]string, len(cols))
		for i, c := range cols {
			order[i] = "d." + QuoteMySQLIdentifier(c)
		}
		q += " ORDER BY " + strings.Join(order, ", ")
	}
	return q, args, nil
}

// SelectMinOfTable is the smallest value of column in schema.table, as text; "" when there is
// none. Every identifier is quoted here.
func SelectMinOfTable(ctx context.Context, conn *sqlx.Conn, schema, table, column string) (string, string, error) {
	quoted, err := QuoteMySQLTableIdentifier(schema + "." + table)
	if err != nil {
		return "", "", err
	}
	return selectMin(ctx, conn, quoted, column)
}

// SelectMinOfQuery is the smallest value of column among the rows of the SELECT query, as text;
// "" when there is none. query is an index's denormalizing query, the operator's own SELECT
// (validated as one when stored, run as is by the index's init and unpack): it is never built
// from any other text.
func SelectMinOfQuery(ctx context.Context, conn *sqlx.Conn, query, column string) (string, string, error) {
	return selectMin(ctx, conn, "("+query+") AS d", column)
}

func selectMin(ctx context.Context, conn *sqlx.Conn, from, column string) (string, string, error) {
	query := "SELECT MIN(" + QuoteMySQLIdentifier(column) + ") FROM " + from
	var v sql.NullString
	err := conn.QueryRowContext(ctx, query).Scan(&v)
	return v.String, query, err
}

// SelectGTIDCurrentPos is the server's @@gtid_current_pos (MariaDB).
func SelectGTIDCurrentPos(ctx context.Context, conn *sqlx.Conn) (string, string, error) {
	query := "SELECT @@gtid_current_pos"
	var v sql.NullString
	err := conn.QueryRowContext(ctx, query).Scan(&v)
	return v.String, query, err
}

// InsertRows inserts rows into schema.table, each a value per column in the table's order
// (nil a NULL), in one statement: a CDC destination that does not take LOAD DATA LOCAL (the
// target's local_infile off, as replication-manager's hardening sets it).
func InsertRows(ctx context.Context, conn *sqlx.Conn, schema, table string, rows [][]interface{}) (string, error) {
	return insertRows(ctx, conn, "INSERT", schema, table, rows)
}

func insertRows(ctx context.Context, conn *sqlx.Conn, verb, schema, table string, rows [][]interface{}) (string, error) {
	if len(rows) == 0 {
		return "", nil
	}
	quoted, err := QuoteMySQLTableIdentifier(schema + "." + table)
	if err != nil {
		return "", err
	}
	n := len(rows[0])
	if n == 0 {
		return "", fmt.Errorf("a row of no value for %s.%s", schema, table)
	}
	tuple := "(" + strings.TrimSuffix(strings.Repeat("?,", n), ",") + ")"
	tuples := make([]string, len(rows))
	args := make([]interface{}, 0, len(rows)*n)
	for i, r := range rows {
		if len(r) != n {
			return "", fmt.Errorf("rows of %d and %d values for %s.%s", n, len(r), schema, table)
		}
		tuples[i] = tuple
		args = append(args, r...)
	}
	query := verb + " INTO " + quoted + " VALUES " + strings.Join(tuples, ",")
	_, err = conn.ExecContext(ctx, query, args...)
	return query, err
}

// EstimateTableRows is the server's estimate of the rows of schema.table (the table statistics,
// information_schema.TABLES.TABLE_ROWS, never a COUNT), 0 when it has none: the denominator of an
// init's progress. The CDC capture reads a MariaDB or MySQL source only; PostgreSQL's estimate
// (pg_class.reltuples) is not read here: its CDC source has no init by select.
func EstimateTableRows(ctx context.Context, db *sqlx.DB, schema, table string) (int64, string, error) {
	query := "SELECT COALESCE(TABLE_ROWS, 0) FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?"
	var n int64
	err := db.QueryRowxContext(ctx, query, schema, table).Scan(&n)
	if err == sql.ErrNoRows {
		return 0, query, nil
	}
	return n, query, err
}

// IntegerKeySpan is the smallest and largest value of the integer column col of schema.table (its
// primary key's only column: MIN and MAX read on its index, no scan); ok false when col is not an
// integer column or the table is empty. The ranges of an init are then cut by arithmetic on the key,
// never walked twice (a LIMIT 1 OFFSET probe walked each range's keys before the range read them).
// PostgreSQL: its capture's own initial load reads it (SelectRangeUpperKey's rule), an error.
func IntegerKeySpan(ctx context.Context, conn *sqlx.Conn, schema, table, col string) (lo, hi int64, ok bool, query string, err error) {
	if IsPostgresConn(conn) {
		return 0, 0, false, "", fmt.Errorf("a CDC init range of a PostgreSQL source is not read here: its capture has its own initial load")
	}
	query = "SELECT DATA_TYPE FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ? AND COLUMN_NAME = ?"
	var typ string
	if err = conn.QueryRowContext(ctx, query, schema, table, col).Scan(&typ); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, 0, false, query, nil
		}
		return 0, 0, false, query, err
	}
	switch strings.ToLower(typ) {
	case "tinyint", "smallint", "mediumint", "int", "integer", "bigint":
	default:
		return 0, 0, false, query, nil
	}
	quoted, err := QuoteMySQLTableIdentifier(schema + "." + table)
	if err != nil {
		return 0, 0, false, "", err
	}
	c := QuoteMySQLIdentifier(col)
	query = "SELECT MIN(" + c + "), MAX(" + c + ") FROM " + quoted
	var mn, mx sql.NullInt64
	if err = conn.QueryRowContext(ctx, query).Scan(&mn, &mx); err != nil || !mn.Valid || !mx.Valid {
		return 0, 0, false, query, err
	}
	return mn.Int64, mx.Int64, true, query, nil
}

// TableSelect is the SELECT of cols of schema.table, every identifier quoted: the query an init's
// ranges restrict (RangeQuery) when it copies a table.
func TableSelect(schema, table string, cols []string) (string, error) {
	quoted, err := QuoteMySQLTableIdentifier(schema + "." + table)
	if err != nil {
		return "", err
	}
	if len(cols) == 0 {
		return "", fmt.Errorf("%s.%s: no column", schema, table)
	}
	return "SELECT " + quoteColumns(cols) + " FROM " + quoted, nil
}
