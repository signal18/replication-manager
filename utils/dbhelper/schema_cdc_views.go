// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package dbhelper

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/jmoiron/sqlx"
)

// DependentView is a view that reads a table: its schema, its name and its definition (the SELECT
// pg_get_viewdef prints).
type DependentView struct {
	Schema     string `db:"schema"`
	Name       string `db:"name"`
	Definition string `db:"definition"`
}

// pgDependentViewsQ: the plain views whose rewrite rule depends on the table $1.$2 (pg_depend
// through pg_rewrite: the table itself, never a match on names), each with its definition.
const pgDependentViewsQ = `SELECT DISTINCT vn.nspname AS schema, v.relname AS name, pg_get_viewdef(v.oid) AS definition
FROM pg_depend d
JOIN pg_rewrite r ON r.oid = d.objid
JOIN pg_class v ON v.oid = r.ev_class
JOIN pg_namespace vn ON vn.oid = v.relnamespace
JOIN pg_class t ON t.oid = d.refobjid
JOIN pg_namespace tn ON tn.oid = t.relnamespace
WHERE d.classid = 'pg_rewrite'::regclass AND d.refclassid = 'pg_class'::regclass
  AND tn.nspname = $1 AND t.relname = $2 AND v.oid <> t.oid AND v.relkind = 'v'
ORDER BY 1, 2`

// DependentViews lists the views that read schema.table, with their definitions.
// PostgreSQL: a view is bound to the table itself (its oid), so after a RENAME it reads the renamed
// table: found through pg_depend and pg_rewrite. MariaDB and MySQL resolve a view's tables by name
// at each query: nothing follows a renamed table, none is returned (nil, no query).
func DependentViews(ctx context.Context, conn *sqlx.Conn, schema, table string) ([]DependentView, string, error) {
	if !IsPostgresConn(conn) {
		return nil, "", nil
	}
	var out []DependentView
	err := conn.SelectContext(ctx, &out, pgDependentViewsQ, schema, table)
	return out, pgDependentViewsQ, err
}

// ViewRepointStatements are the statements that make each view read schema.to where it read
// schema.from: CREATE OR REPLACE VIEW with its definition, the identifier from replaced by to (a
// whole identifier, quoted or not, alone or after its schema). from == to: the definitions as they
// are (read before a rename that gives the name to another table). PostgreSQL only: a MariaDB or
// MySQL view follows the name (DependentViews returns none).
func ViewRepointStatements(views []DependentView, schema, from, to string) ([]string, error) {
	var out []string
	for _, v := range views {
		name, err := pgTable(v.Schema, v.Name)
		if err != nil {
			return nil, err
		}
		def := strings.TrimRight(strings.TrimSpace(v.Definition), ";")
		if from != to {
			def = repointIdentifier(def, schema, from, to)
		}
		out = append(out, "CREATE OR REPLACE VIEW "+name+" AS "+def)
	}
	return out, nil
}

// repointIdentifier replaces the table identifier from by to in a view definition: "from", from,
// schema.from, "schema"."from"; never a part of a longer identifier.
func repointIdentifier(def, schema, from, to string) string {
	q := regexp.QuoteMeta
	re := regexp.MustCompile(`((?:"` + q(schema) + `"|\b` + q(schema) + `)\.)?(?:"` + q(from) + `"|\b` + q(from) + `\b)`)
	var b strings.Builder
	last := 0
	for _, m := range re.FindAllStringSubmatchIndex(def, -1) {
		b.WriteString(def[last:m[0]])
		if m[2] >= 0 { // schema-qualified
			b.WriteString(QuotePostgresIdentifier(schema) + ".")
		}
		b.WriteString(QuotePostgresIdentifier(to))
		last = m[1]
	}
	b.WriteString(def[last:])
	return b.String()
}

// RepointViews makes the views that read schema.from read schema.to, in one transaction: before
// from is dropped (a version switched out whose views stayed on it). PostgreSQL only; MariaDB and
// MySQL views follow names: nothing to do.
func RepointViews(ctx context.Context, conn *sqlx.Conn, schema, from, to string) (string, error) {
	views, q, err := DependentViews(ctx, conn, schema, from)
	if err != nil || len(views) == 0 {
		return q, err
	}
	stmts, err := ViewRepointStatements(views, schema, from, to)
	if err != nil {
		return "", err
	}
	return runInTransaction(ctx, conn, stmts)
}

// pgDependentObjectsQ: the objects that depend on the table $1.$2 the way that blocks its DROP
// (pg_depend normal dependencies), described by pg_describe_object; the table's own pieces (its
// row type, its indexes, its partitions, its own rules: automatic or internal dependencies) are not
// counted.
const pgDependentObjectsQ = `SELECT DISTINCT pg_describe_object(d.classid, d.objid, d.objsubid) AS object
FROM pg_depend d
JOIN pg_class t ON t.oid = d.refobjid
JOIN pg_namespace tn ON tn.oid = t.relnamespace
LEFT JOIN pg_rewrite r ON d.classid = 'pg_rewrite'::regclass AND r.oid = d.objid
WHERE d.refclassid = 'pg_class'::regclass AND d.deptype = 'n'
  AND tn.nspname = $1 AND t.relname = $2
  AND (r.oid IS NULL OR r.ev_class <> t.oid)
ORDER BY 1`

// BlockingObjects names the objects that keep a DROP TABLE of schema.table from running without
// CASCADE (a view, a foreign key of another table...), for the state that says what to remove.
// PostgreSQL only: a MariaDB or MySQL DROP TABLE is not blocked by a view, none is returned.
func BlockingObjects(ctx context.Context, conn *sqlx.Conn, schema, table string) ([]string, string, error) {
	if !IsPostgresConn(conn) {
		return nil, "", nil
	}
	var out []string
	err := conn.SelectContext(ctx, &out, pgDependentObjectsQ, schema, table)
	if err != nil {
		return nil, pgDependentObjectsQ, fmt.Errorf("the objects depending on %s.%s: %w", schema, table, err)
	}
	return out, pgDependentObjectsQ, nil
}
