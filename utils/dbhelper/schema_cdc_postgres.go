// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package dbhelper

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/jmoiron/sqlx"
)

// The PostgreSQL side of the CDC core's target statements (T23): a CDC destination may be a
// PostgreSQL server (repl-mariadb-postgresql-cdc, CDC_POSTGRESQL_DESTINATION.md). The core
// calls the same functions on a target connection whatever its engine; each of them answers
// for PostgreSQL here, chosen by the connection's driver (its placeholders: $1 for PostgreSQL).
// The tables are made from the MariaDB types the CDC's -schema element carries, mapped one to
// one (PostgresColumnType); the partitions are PostgreSQL's declarative RANGE partitions, one
// table per partition named <table>_<partition>, so the core's partition names (p<YYYYMMDD>,
// p<14 digits>) keep their meaning.

// Rebinder is a connection that rebinds placeholders: *sqlx.Conn, *sqlx.DB, *sqlx.Tx.
type Rebinder interface {
	Rebind(string) string
}

// IsPostgresConn says whether conn is a PostgreSQL connection (its driver binds $1, not ?).
func IsPostgresConn(conn Rebinder) bool {
	return conn != nil && conn.Rebind("?") == "$1"
}

// pgTable is "schema"."table" quoted the PostgreSQL way; a name PostgreSQL would truncate (more
// than 63 bytes) is refused, never cut.
func pgTable(schema, table string) (string, error) {
	for _, n := range []string{schema, table} {
		if n == "" || len(n) > 63 || strings.ContainsRune(n, 0) {
			return "", fmt.Errorf("invalid PostgreSQL identifier %q (1 to 63 bytes)", n)
		}
	}
	return QuotePostgresIdentifier(schema) + "." + QuotePostgresIdentifier(table), nil
}

func pgColumns(cols []string) string {
	q := make([]string, len(cols))
	for i, c := range cols {
		q[i] = QuotePostgresIdentifier(c)
	}
	return strings.Join(q, ", ")
}

var mariadbTypeRe = regexp.MustCompile(`^([a-z][a-z0-9 ]*?)\s*(\(\s*([0-9]+)\s*(,\s*([0-9]+)\s*)?\))?((\s+[a-z]+)*)$`)

// PostgresColumnType maps a MariaDB column type (as the CDC's -schema element carries it: "INT(11)
// UNSIGNED", "DECIMAL(12,2)", "DATETIME(6)", "ENUM('a','b')") to the one PostgreSQL type that
// holds every value of it, or refuses it with the reason. Never a narrower type: an unsigned
// integer takes the next wider one, TINYINT(1) is a smallint (MariaDB stores 0..255 in it), a
// TIME an interval (MariaDB's TIME spans +-838 hours). A value the PostgreSQL type refuses (a zero
// date, a NUL byte, invalid JSON) stops the apply with its error, never converted silently.
func PostgresColumnType(t string) (string, error) {
	lt := strings.ToLower(strings.TrimSpace(t))
	if strings.HasPrefix(lt, "enum(") || strings.HasPrefix(lt, "set(") {
		return "text", nil
	}
	m := mariadbTypeRe.FindStringSubmatch(lt)
	if m == nil {
		return "", fmt.Errorf("type %q: no PostgreSQL equivalent", t)
	}
	base, n, s := strings.TrimSpace(m[1]), m[3], m[5]
	unsigned := strings.Contains(m[6], "unsigned")
	frac := func(pg string) string {
		if n != "" {
			return pg + "(" + n + ")"
		}
		return pg
	}
	switch base {
	case "tinyint", "bool", "boolean", "year":
		return "smallint", nil
	case "smallint":
		if unsigned {
			return "integer", nil
		}
		return "smallint", nil
	case "mediumint":
		return "integer", nil
	case "int", "integer":
		if unsigned {
			return "bigint", nil
		}
		return "integer", nil
	case "bigint":
		if unsigned {
			return "numeric(20,0)", nil
		}
		return "bigint", nil
	case "decimal", "numeric", "dec", "fixed":
		if n == "" {
			return "numeric(10,0)", nil
		}
		if s == "" {
			s = "0"
		}
		return "numeric(" + n + "," + s + ")", nil
	case "float":
		return "real", nil
	case "double", "double precision", "real":
		return "double precision", nil
	case "date":
		return "date", nil
	case "datetime":
		return frac("timestamp") + " without time zone", nil
	case "timestamp":
		return frac("timestamp") + " with time zone", nil
	case "time":
		return "interval", nil
	case "char":
		if n == "" {
			n = "1"
		}
		return "char(" + n + ")", nil
	case "varchar":
		if n == "" {
			return "text", nil
		}
		return "varchar(" + n + ")", nil
	case "tinytext", "text", "mediumtext", "longtext":
		return "text", nil
	case "binary", "varbinary", "tinyblob", "blob", "mediumblob", "longblob":
		return "bytea", nil
	case "json":
		return "jsonb", nil
	case "uuid":
		return "uuid", nil
	case "inet4", "inet6":
		return "inet", nil
	}
	return "", fmt.Errorf("type %q: no PostgreSQL equivalent (bit, spatial and vector types are refused)", t)
}

// CreateTableFromColumnsIndexedPostgresSQL is the PostgreSQL CREATE of CreateTableFromColumnsIndexed:
// the schema when missing, the table with the mapped types and its primary key, then one index on
// each of indexes (one served by the primary key skipped).
func CreateTableFromColumnsIndexedPostgresSQL(schema, table string, cols []ColumnDef, key []string, indexes [][]string) ([]string, error) {
	quoted, err := pgTable(schema, table)
	if err != nil {
		return nil, err
	}
	if len(cols) == 0 {
		return nil, fmt.Errorf("no column for %s.%s", schema, table)
	}
	if len(key) == 0 {
		return nil, fmt.Errorf("no primary key for %s.%s", schema, table)
	}
	parts := make([]string, 0, len(cols)+1)
	for _, c := range cols {
		pt, err := PostgresColumnType(c.Type)
		if err != nil {
			return nil, fmt.Errorf("column %s: %w", c.Name, err)
		}
		null := " NOT NULL"
		if c.Nullable {
			null = " NULL"
		}
		parts = append(parts, QuotePostgresIdentifier(c.Name)+" "+pt+null)
	}
	parts = append(parts, "PRIMARY KEY ("+pgColumns(key)+")")
	out := []string{
		"CREATE SCHEMA IF NOT EXISTS " + QuotePostgresIdentifier(schema),
		"CREATE TABLE " + quoted + " (" + strings.Join(parts, ", ") + ")",
	}
	for _, ix := range indexes {
		if len(ix) == 0 || IsKeyPrefix(ix, key) {
			continue
		}
		out = append(out, "CREATE INDEX ON "+quoted+" ("+pgColumns(ix)+")")
	}
	return out, nil
}

func createTableFromColumnsIndexedPostgres(ctx context.Context, conn execConn, schema, table string, cols []ColumnDef, key []string, indexes [][]string) (string, error) {
	queries, err := CreateTableFromColumnsIndexedPostgresSQL(schema, table, cols, key, indexes)
	if err != nil {
		return "", err
	}
	for _, q := range queries {
		if _, err := conn.ExecContext(ctx, q); err != nil {
			return q, err
		}
	}
	return strings.Join(queries, "; "), nil
}

// execConn is what the PostgreSQL branches run on (a *sqlx.Conn).
type execConn interface {
	ExecContext(ctx context.Context, query string, args ...interface{}) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...interface{}) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...interface{}) *sql.Row
}

func pgStrings(ctx context.Context, conn execConn, query string, args ...interface{}) ([]string, error) {
	rows, err := conn.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

const pgColumnNamesQuery = "SELECT column_name::text FROM information_schema.columns WHERE table_schema = $1 AND table_name = $2 ORDER BY ordinal_position"

// pgDataTypeQuery: a column's type in the words the CDC core checks a partition column by
// (date, datetime, timestamp, int, bigint, smallint), others as information_schema says them.
const pgDataTypeQuery = "SELECT CASE data_type WHEN 'timestamp without time zone' THEN 'datetime' WHEN 'timestamp with time zone' THEN 'timestamp' WHEN 'integer' THEN 'int' ELSE data_type END::text FROM information_schema.columns WHERE table_schema = $1 AND table_name = $2 AND column_name = $3"

// pgPartitionsQuery: the partitions of a partitioned table, their table name and bound.
const pgPartitionsQuery = "SELECT c.relname::text, pg_get_expr(c.relpartbound, c.oid) FROM pg_inherits i JOIN pg_class c ON c.oid = i.inhrelid JOIN pg_class p ON p.oid = i.inhparent JOIN pg_namespace n ON n.oid = p.relnamespace WHERE n.nspname = $1 AND p.relname = $2"

type pgPartition struct {
	name, upper string // the core's name (p...), the TO bound as PostgreSQL prints it
}

var pgUpperBound = regexp.MustCompile(`TO \((.*)\)$`)

// pgPartitions lists the partitions of schema.table in the order of their names (the core's
// names sort as their ranges do).
func pgPartitions(ctx context.Context, conn execConn, schema, table string) ([]pgPartition, error) {
	rows, err := conn.QueryContext(ctx, pgPartitionsQuery, schema, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []pgPartition
	for rows.Next() {
		var rel, bound string
		if err := rows.Scan(&rel, &bound); err != nil {
			return nil, err
		}
		p := pgPartition{name: strings.TrimPrefix(rel, table+"_")}
		if m := pgUpperBound.FindStringSubmatch(bound); m != nil {
			p.upper = m[1]
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out, nil
}

// pgPartitionBound is a partition bound the PostgreSQL way: an integer as it is, a date or a
// datetime quoted, in UTC on a timestamp with time zone (unixTimestamp: the MariaDB TIMESTAMP).
func pgPartitionBound(unixTimestamp bool, v string) (string, error) {
	switch {
	case partitionInteger.MatchString(v):
		return v, nil
	case partitionLiteral.MatchString(v):
		if unixTimestamp {
			return "'" + v + "+00'", nil
		}
		return "'" + v + "'", nil
	}
	return "", fmt.Errorf("partition bound %q: invalid", v)
}

// pgPartitionSQL creates the partition name of schema.table from lower (a bound as PostgreSQL
// takes it, or MINVALUE) to its LessThan.
func pgPartitionSQL(schema, table, lower string, unixTimestamp bool, p RangePartition) (string, error) {
	if !partitionName.MatchString(p.Name) {
		return "", fmt.Errorf("partition %q: invalid name", p.Name)
	}
	parent, err := pgTable(schema, table)
	if err != nil {
		return "", err
	}
	child, err := pgTable(schema, table+"_"+p.Name)
	if err != nil {
		return "", err
	}
	upper, err := pgPartitionBound(unixTimestamp, p.LessThan)
	if err != nil {
		return "", err
	}
	return "CREATE TABLE " + child + " PARTITION OF " + parent + " FOR VALUES FROM (" + lower + ") TO (" + upper + ")", nil
}

// PartitionTableByRange partitions the new, still empty schema.table by RANGE on column with
// parts (the first one takes every lower value). MariaDB and MySQL: ALTER TABLE ... PARTITION BY
// RANGE COLUMNS (or RANGE (UNIX_TIMESTAMP()) on a TIMESTAMP). PostgreSQL cannot partition an
// existing table: in one transaction the empty table is renamed, made again partitioned with its
// columns, defaults, constraints and indexes (LIKE ... INCLUDING), dropped, and each partition
// created as a table of its own (<table>_<partition>).
func PartitionTableByRange(ctx context.Context, conn RebindExecConn, schema, table, column string, unixTimestamp bool, parts []RangePartition) (string, error) {
	if !IsPostgresConn(conn) {
		clause, err := RangePartitionClause(column, unixTimestamp, parts)
		if err != nil {
			return "", err
		}
		quoted, err := QuoteMySQLTableIdentifier(schema + "." + table)
		if err != nil {
			return "", err
		}
		query := "ALTER TABLE " + quoted + " " + clause
		_, err = conn.ExecContext(ctx, query)
		return query, err
	}
	queries, err := PartitionTableByRangePostgresSQL(schema, table, column, unixTimestamp, parts)
	if err != nil {
		return "", err
	}
	return runPostgresTx(ctx, conn, queries)
}

// PartitionTableByRangePostgresSQL is the PostgreSQL statements of PartitionTableByRange.
func PartitionTableByRangePostgresSQL(schema, table, column string, unixTimestamp bool, parts []RangePartition) ([]string, error) {
	if len(parts) == 0 {
		return nil, fmt.Errorf("no partition")
	}
	quoted, err := pgTable(schema, table)
	if err != nil {
		return nil, err
	}
	old := table + "__unpartitioned"
	oldQuoted, err := pgTable(schema, old)
	if err != nil {
		return nil, err
	}
	out := []string{
		"ALTER TABLE " + quoted + " RENAME TO " + QuotePostgresIdentifier(old),
		"CREATE TABLE " + quoted + " (LIKE " + oldQuoted + " INCLUDING DEFAULTS INCLUDING CONSTRAINTS INCLUDING INDEXES) PARTITION BY RANGE (" + QuotePostgresIdentifier(column) + ")",
		"DROP TABLE " + oldQuoted,
	}
	lower := "MINVALUE"
	for _, p := range parts {
		q, err := pgPartitionSQL(schema, table, lower, unixTimestamp, p)
		if err != nil {
			return nil, err
		}
		out = append(out, q)
		if lower, err = pgPartitionBound(unixTimestamp, p.LessThan); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// RebindQueryExecer is a pool (*sqlx.DB) or a single session (*sqlx.Conn, or a type embedding
// it: a cluster's NoBinlogConn), what the CDC's statements of replication-manager on a target run
// on (DeleteCDCPosition, DropTablesWithPrefix): a session out of the binlog when the index is.
type RebindQueryExecer interface {
	Rebinder
	sqlx.QueryerContext
	sqlx.ExecerContext
}

// RebindExecConn is a connection the CDC's target functions run on (a *sqlx.Conn).
type RebindExecConn interface {
	Rebinder
	execConn
}

// runPostgresTx runs queries in one transaction, rolled back on the first error; the statements
// run are returned (F11).
func runPostgresTx(ctx context.Context, conn execConn, queries []string) (string, error) {
	if _, err := conn.ExecContext(ctx, "BEGIN"); err != nil {
		return "BEGIN", err
	}
	for _, q := range queries {
		if _, err := conn.ExecContext(ctx, q); err != nil {
			conn.ExecContext(context.Background(), "ROLLBACK")
			return q, err
		}
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return "COMMIT", err
	}
	return strings.Join(queries, "; "), nil
}

// addRangePartitionsPostgres adds parts after the last partition of schema.table, each from the
// previous one's upper bound.
func addRangePartitionsPostgres(ctx context.Context, conn execConn, schema, table string, unixTimestamp bool, parts []RangePartition) (string, error) {
	if len(parts) == 0 {
		return "", fmt.Errorf("no partition")
	}
	existing, err := pgPartitions(ctx, conn, schema, table)
	if err != nil {
		return pgPartitionsQuery, err
	}
	lower := "MINVALUE"
	if len(existing) > 0 && existing[len(existing)-1].upper != "" {
		lower = existing[len(existing)-1].upper
	}
	var queries []string
	for _, p := range parts {
		q, err := pgPartitionSQL(schema, table, lower, unixTimestamp, p)
		if err != nil {
			return "", err
		}
		queries = append(queries, q)
		if lower, err = pgPartitionBound(unixTimestamp, p.LessThan); err != nil {
			return "", err
		}
	}
	return runPostgresTx(ctx, conn, queries)
}

func dropPartitionsPostgres(ctx context.Context, conn execConn, schema, table string, names []string) (string, error) {
	if len(names) == 0 {
		return "", fmt.Errorf("no partition to drop")
	}
	var queries []string
	for _, n := range names {
		if !partitionName.MatchString(n) {
			return "", fmt.Errorf("partition %q: invalid", n)
		}
		child, err := pgTable(schema, table+"_"+n)
		if err != nil {
			return "", err
		}
		queries = append(queries, "DROP TABLE "+child)
	}
	return runPostgresTx(ctx, conn, queries)
}

func getPartitionNamesPostgres(ctx context.Context, conn execConn, schema, table string) ([]string, string, error) {
	parts, err := pgPartitions(ctx, conn, schema, table)
	if err != nil {
		return nil, pgPartitionsQuery, err
	}
	out := make([]string, len(parts))
	for i, p := range parts {
		out[i] = p.name
	}
	return out, pgPartitionsQuery, nil
}

func getColumnDataTypePostgres(ctx context.Context, conn execConn, schema, table, column string) (string, string, error) {
	out, err := pgStrings(ctx, conn, pgDataTypeQuery, schema, table, column)
	if err != nil || len(out) == 0 {
		return "", pgDataTypeQuery, err
	}
	return strings.ToLower(out[0]), pgDataTypeQuery, nil
}

func tableHasRowsPostgres(ctx context.Context, conn execConn, schema, table string) (bool, string, error) {
	quoted, err := pgTable(schema, table)
	if err != nil {
		return false, "", err
	}
	query := "SELECT 1 FROM " + quoted + " LIMIT 1"
	var one int
	err = conn.QueryRowContext(ctx, query).Scan(&one)
	if err == sql.ErrNoRows {
		return false, query, nil
	}
	return err == nil, query, err
}

// pgSimpleTableStatement runs "<verb> schema.table" (DROP TABLE, TRUNCATE TABLE, DELETE FROM).
func pgSimpleTableStatement(ctx context.Context, conn execConn, verb, schema, table string) (string, error) {
	quoted, err := pgTable(schema, table)
	if err != nil {
		return "", err
	}
	query := verb + " " + quoted
	_, err = conn.ExecContext(ctx, query)
	return query, err
}

func cdcPositionPostgres(ctx context.Context, conn execConn, schema, table, reader string) (int64, string, string, error) {
	quoted, err := pgTable(schema, table)
	if err != nil {
		return 0, "", "", err
	}
	for _, q := range []string{
		"CREATE SCHEMA IF NOT EXISTS " + QuotePostgresIdentifier(schema),
		"CREATE TABLE IF NOT EXISTS " + quoted + " (reader varchar(128) NOT NULL PRIMARY KEY, seq bigint NOT NULL, gtid text NOT NULL)",
	} {
		if _, err := conn.ExecContext(ctx, q); err != nil {
			return 0, "", q, err
		}
	}
	query := "SELECT seq, gtid FROM " + quoted + " WHERE reader = $1"
	var seq int64
	var gtid string
	err = conn.QueryRowContext(ctx, query, reader).Scan(&seq, &gtid)
	if err == sql.ErrNoRows {
		return 0, "", query, nil
	}
	return seq, gtid, query, err
}

func saveCDCPositionPostgres(ctx context.Context, conn execConn, schema, table, reader string, seq int64, gtid string) (string, error) {
	quoted, err := pgTable(schema, table)
	if err != nil {
		return "", err
	}
	query := "INSERT INTO " + quoted + " (reader, seq, gtid) VALUES ($1, $2, $3) ON CONFLICT (reader) DO UPDATE SET seq = EXCLUDED.seq, gtid = EXCLUDED.gtid"
	_, err = conn.ExecContext(ctx, query, reader, seq, gtid)
	return query, err
}

// PostgresColumnTypes are the PostgreSQL types of schema.table's columns in their order
// (information_schema's data_type: integer, bytea, timestamp with time zone...): what a
// PostgreSQL destination encodes each value of a row for.
func PostgresColumnTypes(ctx context.Context, conn RebindExecConn, schema, table string) ([]string, []string, string, error) {
	const query = "SELECT column_name::text, data_type::text FROM information_schema.columns WHERE table_schema = $1 AND table_name = $2 ORDER BY ordinal_position"
	rows, err := conn.QueryContext(ctx, query, schema, table)
	if err != nil {
		return nil, nil, query, err
	}
	defer rows.Close()
	var names, types []string
	for rows.Next() {
		var n, t string
		if err := rows.Scan(&n, &t); err != nil {
			return nil, nil, query, err
		}
		names, types = append(names, n), append(types, t)
	}
	return names, types, query, rows.Err()
}

// PostgresAnalyzeTable is ANALYZE "schema"."table" (a partitioned table: its partitions and the
// parent's own statistics).
func PostgresAnalyzeTable(ctx context.Context, conn execConn, schema, table string) (string, error) {
	return pgSimpleTableStatement(ctx, conn, "ANALYZE", schema, table)
}
