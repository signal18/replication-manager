// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package dbhelper

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"strings"

	"github.com/jmoiron/sqlx"
)

// Spider tables and information_schema (04/12): asking a Spider table its status (handler::info,
// which information_schema calls for TABLES' statistics, PARTITIONS and STATISTICS) can crash
// MariaDB 12.3.4 (SIGSEGV in spider_db_set_names_internal <- spider_get_sts <- ha_spider::info). So:
//   - a table's engine is read first, from its definition only (TABLES' TABLE_SCHEMA, TABLE_NAME,
//     ENGINE: no handler opened), with an equality on its schema and name;
//   - statistics (DATA_LENGTH, INDEX_LENGTH, TABLE_ROWS, PARTITIONS, STATISTICS) are read only on a
//     named table that is not Spider, with an equality on its schema and name, never over a schema;
//   - a Spider table's partitions are read from its definition (SHOW CREATE TABLE), its size from
//     the tables it reads (their own statistics, each named).
// MariaDB and MySQL; PostgreSQL has no Spider (the callers answer for it before).

// rowQueryer is a *sqlx.DB or a *sqlx.Conn.
type rowQueryer interface {
	QueryRowxContext(ctx context.Context, query string, args ...any) *sqlx.Row
}

// tableEngineFrm is the engine of schema.table read from its definition only, "" when there is
// no such table.
func tableEngineFrm(ctx context.Context, q rowQueryer, schema, table string) (string, string, error) {
	query := "SELECT IFNULL(ENGINE, '') FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?"
	var engine string
	err := q.QueryRowxContext(ctx, query, schema, table).Scan(&engine)
	if errors.Is(err, sql.ErrNoRows) {
		return "", query, nil
	}
	return engine, query, err
}

// IsSpiderTable says schema.table is a Spider table, from its definition only (no handler opened).
func IsSpiderTable(ctx context.Context, q rowQueryer, schema, table string) (bool, string, error) {
	e, query, err := tableEngineFrm(ctx, q, schema, table)
	return isSpiderEngine(e), query, err
}

// SpiderDefinition is what a Spider table's definition says (SHOW CREATE TABLE): its partitioning
// (as information_schema.PARTITIONS would give it: method, expression, each partition's name, its
// LESS THAN as written, its comment) and the table its own COMMENT reads.
type SpiderDefinition struct {
	Method, Expression string
	Parts              []SpiderPartition
	Table              string // the table of the table's COMMENT ("" none)
}

// SpiderPartition is one partition of a Spider table's definition.
type SpiderPartition struct {
	Name, LessThan, Comment string
}

var (
	createPartitionBy = regexp.MustCompile(`(?s)\n\s*PARTITION BY (RANGE\s+COLUMNS|RANGE|LIST\s+COLUMNS|LIST|HASH|LINEAR HASH|KEY|LINEAR KEY)\s*\((.*?)\)\s*\n?\s*\(PARTITION `)
	createPartition   = regexp.MustCompile("(?s)PARTITION `((?:[^`]|``)+)` VALUES LESS THAN (MAXVALUE|\\((.*?)\\))(?: COMMENT = '((?:[^'\\\\]|\\\\.|'')*)')?")
	createComment     = regexp.MustCompile(`(?s)\) ENGINE=\S+.*? COMMENT='((?:[^'\\]|\\.|'')*)'`)
)

// GetSpiderDefinition reads schema.table's definition (SHOW CREATE TABLE) and parses its
// partitioning and its comment.
func GetSpiderDefinition(ctx context.Context, q rowQueryer, schema, table string) (SpiderDefinition, string, error) {
	qt, err := QuoteMySQLTableIdentifier(schema + "." + table)
	if err != nil {
		return SpiderDefinition{}, "", err
	}
	query := "SHOW CREATE TABLE " + qt
	var name, ddl string
	if err := q.QueryRowxContext(ctx, query).Scan(&name, &ddl); err != nil {
		return SpiderDefinition{}, query, err
	}
	return parseSpiderDefinition(ddl), query, nil
}

// parseSpiderDefinition parses a SHOW CREATE TABLE text (MariaDB's layout).
func parseSpiderDefinition(ddl string) SpiderDefinition {
	var d SpiderDefinition
	head := ddl
	if m := createPartitionBy.FindStringSubmatchIndex(ddl); m != nil {
		// MariaDB writes RANGE  COLUMNS with two spaces
		d.Method, d.Expression = strings.Join(strings.Fields(ddl[m[2]:m[3]]), " "), strings.TrimSpace(ddl[m[4]:m[5]])
		head = ddl[:m[0]]
		for _, p := range createPartition.FindAllStringSubmatch(ddl[m[1]-len("PARTITION `"):], -1) {
			sp := SpiderPartition{Name: strings.ReplaceAll(p[1], "``", "`"), LessThan: p[2], Comment: unquoteCreateString(p[4])}
			if p[2] != "MAXVALUE" {
				sp.LessThan = p[3]
			}
			d.Parts = append(d.Parts, sp)
		}
	}
	if m := createComment.FindStringSubmatch(head); m != nil {
		if t := frontTableRe.FindStringSubmatch(unquoteCreateString(m[1])); t != nil {
			d.Table = t[1]
		}
	}
	return d
}

// unquoteCreateString undoes SHOW CREATE TABLE's quoting of a string literal (” and \').
func unquoteCreateString(s string) string {
	return strings.NewReplacer("''", "'", `\'`, "'", `\\`, `\`).Replace(s)
}

// spiderBackingTables are the tables a Spider table reads: its partitions' comments' tables, else
// its own comment's.
func (d SpiderDefinition) spiderBackingTables() []string {
	var out []string
	seen := map[string]bool{}
	for _, p := range d.Parts {
		if m := frontTableRe.FindStringSubmatch(p.Comment); m != nil && !seen[m[1]] {
			seen[m[1]] = true
			out = append(out, m[1])
		}
	}
	if len(out) == 0 && d.Table != "" {
		out = append(out, d.Table)
	}
	return out
}

// tableBytes is DATA_LENGTH + INDEX_LENGTH of schema.table, read with its schema and name bound;
// a Spider table's is the sum of the tables it reads in the same schema (never a Spider table's
// own statistics). 0 when there is no such table.
func tableBytes(ctx context.Context, q rowQueryer, schema, table string, depth int) (int64, []string, error) {
	engine, query, err := tableEngineFrm(ctx, q, schema, table)
	ran := []string{query}
	if err != nil || engine == "" {
		return 0, ran, err
	}
	if !isSpiderEngine(engine) {
		query = "SELECT COALESCE(DATA_LENGTH,0)+COALESCE(INDEX_LENGTH,0) FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?"
		ran = append(ran, query)
		var n int64
		err := q.QueryRowxContext(ctx, query, schema, table).Scan(&n)
		if errors.Is(err, sql.ErrNoRows) {
			return 0, ran, nil
		}
		return n, ran, err
	}
	if depth > 0 {
		return 0, ran, nil // a Spider table over a Spider table: not followed further
	}
	d, query, err := GetSpiderDefinition(ctx, q, schema, table)
	ran = append(ran, query)
	if err != nil {
		return 0, ran, err
	}
	var total int64
	for _, t := range d.spiderBackingTables() {
		if t == table {
			continue
		}
		n, r, err := tableBytes(ctx, q, schema, t, depth+1)
		ran = append(ran, r...)
		if err != nil {
			return total, ran, err
		}
		total += n
	}
	return total, ran, nil
}

// spiderDefinitionIf reads schema.table's definition when it is a Spider table (its engine read
// from its definition first): ok false for any other table, read then through information_schema.
func spiderDefinitionIf(ctx context.Context, q rowQueryer, schema, table string) (SpiderDefinition, bool, string, error) {
	spider, query, err := IsSpiderTable(ctx, q, schema, table)
	if err != nil || !spider {
		return SpiderDefinition{}, false, query, err
	}
	d, query, err := GetSpiderDefinition(ctx, q, schema, table)
	return d, true, query, err
}

// spiderPrimaryKey is the primary key of schema.table read from its definition when it is a Spider
// table (ok true): information_schema.KEY_COLUMN_USAGE opens a Spider table's handler, which
// connects to the tables it reads (a front whose link was refused crashed MariaDB 11.8.9 on dev3,
// 04/12, SIGSEGV with no trace, after "Unable to connect to foreign data source" on this query).
func spiderPrimaryKey(ctx context.Context, q rowQueryer, schema, table string) ([]string, string, bool, error) {
	spider, query, err := IsSpiderTable(ctx, q, schema, table)
	if err != nil || !spider {
		return nil, query, false, err
	}
	ddl, query, err := GetTableDefinition(ctx, q, schema, table)
	if err != nil {
		return nil, query, true, err
	}
	return PrimaryKeyOfDefinition(ddl), query, true, nil
}
