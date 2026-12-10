// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package dbhelper

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"hash/fnv"
	"regexp"
	"strings"

	"github.com/jmoiron/sqlx"
)

// A read-only destination held one table per partition (the S3 destination, CDC_S3_STREAM.md
// "One table per partition"): each partition of the destination schema.table is its own plain
// table <table>_<partition> (PartitionTableName, the name a PostgreSQL target gives its
// partitions too), rebuilt beside it and swapped in with RENAME TABLE; the destination itself is
// the front, a Spider table of the same RANGE partitioning whose every partition reads its table
// on the same server. MariaDB 12.3's S3 engine crashed the server whenever a partitioned S3 table
// was opened while one of its partitions was exchanged or moved to S3 (SIGSEGV in
// ha_s3::discover_check_version, a test child 03-04/12): no partitioned S3 table any more, no
// EXCHANGE PARTITION. The Spider front prunes partitions as the partitioned table did.
//
// MariaDB only (Spider, the S3 engine): a PostgreSQL target never reaches these functions (its
// partitions are tables of their own already, attached to the partitioned table); each one
// returns an error for a PostgreSQL connection rather than send it MariaDB SQL (T23).

var (
	// a PARTITION_EXPRESSION of a RANGE partitioning the CDC made: a column, or
	// unix_timestamp(`column`)
	rangeExpression = regexp.MustCompile("^(`[A-Za-z0-9_$]{1,64}`|unix_timestamp\\(`[A-Za-z0-9_$]{1,64}`\\))$")
	// a PARTITION_DESCRIPTION: an integer, a quoted date or datetime, MAXVALUE
	rangeDescription = regexp.MustCompile(`^(-?[0-9]{1,20}|'[0-9]{4}-[0-9]{2}-[0-9]{2}( [0-9]{2}:[0-9]{2}:[0-9]{2})?'|MAXVALUE)$`)
)

// PartitionTableName is the table holding the partition of table: <table>_<partition>, within
// MariaDB's 64 characters.
func PartitionTableName(table, partition string) (string, error) {
	n := table + "_" + partition
	if len(n) > 64 || !partitionName.MatchString(partition) {
		return "", fmt.Errorf("the table %s of partition %s: invalid or longer than 64 characters: shorten the destination table's name", n, partition)
	}
	return n, nil
}

// EmptyTableName is the empty table a partition of the front reads before it has a table of its
// own (SpiderFrontStatements): <table>_empty.
func EmptyTableName(table string) (string, error) {
	n := table + "_empty"
	if len(n) > 64 {
		return "", fmt.Errorf("the table %s is longer than 64 characters: shorten the destination table's name", n)
	}
	return n, nil
}

// RangeLayout is a table's RANGE partitioning as information_schema.PARTITIONS gives it: its
// method (RANGE, RANGE COLUMNS), its expression and its partitions, LessThan being the
// PARTITION_DESCRIPTION as written in the DDL.
type RangeLayout struct {
	Method, Expression string
	Parts              []RangePartition
}

// GetRangeLayout reads the RANGE partitioning of schema.table; an empty layout when it is not
// partitioned. A partitioning the CDC does not make (another method, an expression of its own) is
// refused.
func GetRangeLayout(ctx context.Context, conn *sqlx.Conn, schema, table string) (RangeLayout, string, error) {
	if IsPostgresConn(conn) {
		return RangeLayout{}, "", fmt.Errorf("a PostgreSQL target has no Spider front")
	}
	// a Spider table's partitions from its definition: information_schema.PARTITIONS asks each
	// partition its statistics (schema_spider_safe.go)
	if d, ok, q, err := spiderDefinitionIf(ctx, conn, schema, table); err != nil || ok {
		if err != nil {
			return RangeLayout{}, q, err
		}
		l := RangeLayout{Method: d.Method, Expression: d.Expression}
		for _, p := range d.Parts {
			l.Parts = append(l.Parts, RangePartition{Name: p.Name, LessThan: p.LessThan})
		}
		return l, q, l.check()
	}
	query := "SELECT PARTITION_METHOD, PARTITION_EXPRESSION, PARTITION_NAME, PARTITION_DESCRIPTION FROM information_schema.PARTITIONS WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ? AND PARTITION_NAME IS NOT NULL ORDER BY PARTITION_ORDINAL_POSITION"
	rows, err := conn.QueryxContext(ctx, query, schema, table)
	if err != nil {
		return RangeLayout{}, query, err
	}
	defer rows.Close()
	var l RangeLayout
	for rows.Next() {
		var method, expr, name, desc string
		if err := rows.Scan(&method, &expr, &name, &desc); err != nil {
			return RangeLayout{}, query, err
		}
		l.Method, l.Expression = method, expr
		l.Parts = append(l.Parts, RangePartition{Name: name, LessThan: desc})
	}
	if err := rows.Err(); err != nil {
		return RangeLayout{}, query, err
	}
	return l, query, l.check()
}

func (l RangeLayout) check() error {
	if len(l.Parts) == 0 {
		return nil
	}
	if l.Method != "RANGE" && l.Method != "RANGE COLUMNS" {
		return fmt.Errorf("partitioned by %s: only RANGE is taken", l.Method)
	}
	if !rangeExpression.MatchString(l.Expression) {
		return fmt.Errorf("partition expression %q: not one the CDC makes", l.Expression)
	}
	for _, p := range l.Parts {
		if !partitionName.MatchString(p.Name) || !rangeDescription.MatchString(p.LessThan) {
			return fmt.Errorf("partition %q less than %q: invalid", p.Name, p.LessThan)
		}
	}
	return nil
}

// spiderLinkName is the Spider server and the local account of a schema's front: one per schema
// (the server's DATABASE), named by a checksum of it.
func spiderLinkName(schema string) string {
	h := fnv.New32a()
	h.Write([]byte(schema))
	return fmt.Sprintf("repman_spider_%08x", h.Sum32())
}

// SpiderLinkName is the Spider server of the front tables of schema (EnsureSpiderLink).
func SpiderLinkName(schema string) string { return spiderLinkName(schema) }

// EnsureSpiderLink makes the link of the Spider fronts of schema to the tables of the same server:
// a local account (@localhost, through the server's socket) that may only read schema, with a
// password drawn here and never returned nor logged, and the Spider server of that name
// (CREATE OR REPLACE SERVER, its password in mysql.servers on the target only). Run again, a link
// whose server and account exist is kept as it is (a new password would break the Spider tables
// opened through it); a missing one is made with a new password. The returned statement is redacted (F10).
//
// Why a password: Spider's client cannot sign in with unix_socket (a socket-only account of the
// server's OS user is refused, 12.3.4), so the account is a password one, bound to localhost.
func EnsureSpiderLink(ctx context.Context, conn *sqlx.Conn, schema string) (string, error) {
	return ensureSpiderLinkNamed(ctx, conn, schema, spiderLinkName(schema))
}

// ensureSpiderLinkNamed is EnsureSpiderLink with the account and server named n (a connection key
// of its own: EnsureSpiderLinkKeys).
func ensureSpiderLinkNamed(ctx context.Context, conn *sqlx.Conn, schema, n string) (string, error) {
	if IsPostgresConn(conn) {
		return "", fmt.Errorf("a PostgreSQL target has no Spider front")
	}
	if !partitionName.MatchString(schema) {
		return "", fmt.Errorf("schema %q: invalid", schema)
	}
	// a link that exists (its server and its account) is kept: drawing its password again breaks
	// every Spider table opened through it until it is opened again ("Access denied", then
	// "Unable to connect to foreign data source" on the fronts sharing the key, dev3 04/12)
	var servers, accounts int
	q := "SELECT (SELECT COUNT(*) FROM mysql.servers WHERE Server_name = ?), (SELECT COUNT(*) FROM mysql.user WHERE User = ? AND Host = 'localhost')"
	if err := conn.QueryRowContext(ctx, q, n, n).Scan(&servers, &accounts); err != nil {
		return q, err
	}
	if servers > 0 && accounts > 0 {
		return "", nil
	}
	var socket string
	if err := conn.QueryRowContext(ctx, "SELECT @@socket").Scan(&socket); err != nil {
		return "SELECT @@socket", err
	}
	if strings.ContainsAny(socket, "'\\") || socket == "" {
		return "SELECT @@socket", fmt.Errorf("the server's socket %q cannot be used", socket)
	}
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	pw := hex.EncodeToString(b)
	stmts, redacted := spiderLinkStatementsNamed(schema, n, socket, pw)
	for i, q := range stmts {
		if _, err := conn.ExecContext(ctx, q); err != nil {
			return redacted[i], err
		}
	}
	return strings.Join(redacted, "; "), nil
}

// spiderLinkStatements are EnsureSpiderLink's statements, and the same with the password masked.
func spiderLinkStatements(schema, socket, pw string) ([]string, []string) {
	return spiderLinkStatementsNamed(schema, spiderLinkName(schema), socket, pw)
}

// spiderLinkStatementsNamed are the statements of the link n (its account and its server).
func spiderLinkStatementsNamed(schema, n, socket, pw string) ([]string, []string) {
	account := "'" + n + "'@'localhost'"
	stmts := []string{
		"CREATE OR REPLACE USER " + account + " IDENTIFIED BY '%s'",
		"GRANT SELECT ON " + QuoteMySQLIdentifier(schema) + ".* TO " + account,
		"CREATE OR REPLACE SERVER " + n + " FOREIGN DATA WRAPPER mysql OPTIONS (HOST 'localhost', SOCKET '" + socket + "', USER '" + n + "', PASSWORD '%s', DATABASE '" + schema + "')",
	}
	out, redacted := make([]string, len(stmts)), make([]string, len(stmts))
	for i, q := range stmts {
		if strings.Contains(q, "%s") {
			out[i], redacted[i] = fmt.Sprintf(q, pw), fmt.Sprintf(q, "<redacted>")
			continue
		}
		out[i], redacted[i] = q, q
	}
	return out, redacted
}

// PartitionTableStatements make the empty table part of one partition, beside the destination in
// schema, under its own name (never a RENAME: an S3 table's copies its objects): made from the
// rows-to-put delta deltaSchema.replace (LIKE it: the destination's columns and keys), its
// partitioning removed, dropCols dropped (the index mode's order column), moved to engine. A stop
// before the last statement leaves part in another engine: the caller makes it again (its first
// statement drops it).
func PartitionTableStatements(schema, part, deltaSchema, replace, engine string, dropCols []string) ([]string, error) {
	w, err := quotedTable(schema, part)
	if err != nil {
		return nil, err
	}
	r, err := quotedTable(deltaSchema, replace)
	if err != nil {
		return nil, err
	}
	if !partitionName.MatchString(engine) {
		return nil, fmt.Errorf("engine %q: invalid", engine)
	}
	out := []string{
		"DROP TABLE IF EXISTS " + w,
		"CREATE TABLE " + w + " LIKE " + r,
		"ALTER TABLE " + w + " REMOVE PARTITIONING",
	}
	if len(dropCols) > 0 {
		drops := make([]string, len(dropCols))
		for i, c := range dropCols {
			drops[i] = "DROP COLUMN " + QuoteMySQLIdentifier(c)
		}
		out = append(out, "ALTER TABLE "+w+" "+strings.Join(drops, ", "))
	}
	return append(out, "ALTER TABLE "+w+" "+EngineClause(engine)), nil
}

// SpiderFrontStatements replace the front schema.table with a Spider table of layout whose every
// partition reads its table (PartitionTableName) through the server link (EnsureSpiderLink): made
// as next from the rows-to-put delta deltaSchema.replace (an empty InnoDB table of the
// destination's columns and keys), dropCols dropped, moved to Spider with the layout, then
// swapped with the front by RENAME TABLE and the previous front (old) dropped (swap false: no
// front yet, next renamed to it). Dropping a Spider
// table never touches the tables it reads. A partition the core adds later without a comment
// reads the empty table <table>_empty (EmptyTableName, made like a partition's table): a new
// partition holds nothing packed yet, so it reads empty until the front is made again; without a
// table of its own Spider would read the front itself, and a table that does not exist makes the
// whole front fail ("Remote table ... is not found", 12.3.4). Metadata only: no row is copied
// (the work table is empty).
func SpiderFrontStatements(schema, table, next, old, deltaSchema, replace, server string, layout RangeLayout, dropCols []string, swap bool) ([]string, error) {
	return SpiderFrontStatementsOf(schema, table, table, nil, next, old, deltaSchema, replace, server, layout, dropCols, swap)
}

// SpiderFrontStatementsOf is SpiderFrontStatements over the tables of base (a version's physical
// base, its partitions' tables <base>_<p> and its empty table <base>_empty), a partition reading
// the table tables names for it when set (the current generation of its S3 table).
func SpiderFrontStatementsOf(schema, table, base string, tables map[string]string, next, old, deltaSchema, replace, server string, layout RangeLayout, dropCols []string, swap bool) ([]string, error) {
	if base == "" {
		base = table
	}
	t, err := quotedTable(schema, table)
	if err != nil {
		return nil, err
	}
	n, err := quotedTable(schema, next)
	if err != nil {
		return nil, err
	}
	o, err := quotedTable(schema, old)
	if err != nil {
		return nil, err
	}
	r, err := quotedTable(deltaSchema, replace)
	if err != nil {
		return nil, err
	}
	if !partitionName.MatchString(server) {
		return nil, fmt.Errorf("server %q: invalid", server)
	}
	if len(layout.Parts) == 0 {
		return nil, fmt.Errorf("%s: no partition for the front", replace)
	}
	if err := layout.check(); err != nil {
		return nil, err
	}
	parts := make([]string, len(layout.Parts))
	for i, p := range layout.Parts {
		pt := tables[p.Name]
		if pt == "" {
			if pt, err = PartitionTableName(base, p.Name); err != nil {
				return nil, err
			}
		}
		parts[i] = "PARTITION " + QuoteMySQLIdentifier(p.Name) + " VALUES LESS THAN (" + p.LessThan + ") COMMENT='table \"" + pt + "\"'"
	}
	out := []string{
		"DROP TABLE IF EXISTS " + n,
		"DROP TABLE IF EXISTS " + o,
		"CREATE TABLE " + n + " LIKE " + r,
	}
	if len(dropCols) > 0 {
		drops := make([]string, len(dropCols))
		for i, c := range dropCols {
			drops[i] = "DROP COLUMN " + QuoteMySQLIdentifier(c)
		}
		out = append(out, "ALTER TABLE "+n+" "+strings.Join(drops, ", "))
	}
	empty, err := EmptyTableName(base)
	if err != nil {
		return nil, err
	}
	out = append(out, "ALTER TABLE "+n+" ENGINE=SPIDER COMMENT='wrapper \"mysql\", srv \""+server+"\", table \""+empty+"\"' PARTITION BY "+layout.Method+" ("+layout.Expression+") ("+strings.Join(parts, ", ")+")")
	if !swap {
		return append(out, "RENAME TABLE "+n+" TO "+t), nil
	}
	return append(out,
		"RENAME TABLE "+t+" TO "+o+", "+n+" TO "+t,
		"DROP TABLE "+o,
	), nil
}

// FrontPartitionTables is the table each partition of the Spider front schema.table reads (its
// COMMENT's table), by partition: where a partition's current S3 table is found. Read from the
// front's definition (SHOW CREATE TABLE), never from information_schema.PARTITIONS, which asks a
// Spider partition its statistics (schema_spider_safe.go).
func FrontPartitionTables(ctx context.Context, conn *sqlx.Conn, schema, table string) (map[string]string, string, error) {
	d, query, err := GetSpiderDefinition(ctx, conn, schema, table)
	if err != nil {
		return nil, query, err
	}
	out := map[string]string{}
	for _, p := range d.Parts {
		if m := frontTableRe.FindStringSubmatch(p.Comment); m != nil {
			out[p.Name] = m[1]
		}
	}
	return out, query, nil
}

var frontTableRe = regexp.MustCompile(`table "([^"]+)"`)

// SetGlobalVariable sets the global variable name to value on conn (BuildSafeSetGlobal: the name
// validated, the value bound). PostgreSQL: none of MariaDB's variables, an error.
func SetGlobalVariable(ctx context.Context, conn *sqlx.Conn, name, value string) (string, error) {
	if IsPostgresConn(conn) {
		return "", fmt.Errorf("%s: a MariaDB variable, not on PostgreSQL", name)
	}
	query, err := BuildSafeSetGlobal(name, value)
	if err != nil {
		return "", err
	}
	_, err = conn.ExecContext(ctx, query, value)
	return query, err
}
