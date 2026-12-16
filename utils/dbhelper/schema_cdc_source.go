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

// The destination table of a CDC feed whose source is not a MariaDB server
// (doc/implementation/cluster/CDC_SOURCES.md): the capture source describes each source table
// as MariaDB columns (its type mapping), and the table is made from that list on the MariaDB
// target. MariaDB and MySQL only (T23): it writes a MariaDB target; a PostgreSQL server is never
// a destination of the CDC core.

// ColumnDef is one column of a destination table: its name and its full MariaDB type, as the
// capture source mapped it (e.g. "DECIMAL(12,2)", "DATETIME(6)", "JSON"), NULL allowed or not.
type ColumnDef struct {
	Name     string
	Type     string
	Nullable bool
	// Charset, Collation: a text column's, "" the table's (utf8mb4, binary no-pad)
	Charset, Collation string
}

// CreateTableFromColumns creates schema.table on conn, InnoDB, utf8mb4 with the binary
// no-pad collation (a source's text keys compare byte by byte and keep their trailing
// spaces: two keys of the source never collide on the target), its primary key the columns of
// key; the schema created when missing. It never drops a table: an existing table of the same
// name is the caller's to check (CDC feeds empty a table of the same columns, refuse another).
func CreateTableFromColumns(ctx context.Context, conn *sqlx.Conn, schema, table string, cols []ColumnDef, key []string) (string, error) {
	return CreateTableFromColumnsIndexed(ctx, conn, schema, table, cols, key, nil)
}

// CreateTableFromColumnsSQL is the CREATE TABLE statement of CreateTableFromColumns.
// columnTypeWord is a MariaDB column type made of words and an optional (n) or (p,s):
// BIGINT, DECIMAL(65,30), VARCHAR(49), TINYINT(1), DOUBLE PRECISION, INT UNSIGNED.
var columnTypeWord = regexp.MustCompile(`^[A-Za-z]+( [A-Za-z]+)*(\([0-9]+( *, *[0-9]+)?\))?( [A-Za-z]+)*$`)

// charsetName is a character set or collation name.
var charsetName = regexp.MustCompile(`^[A-Za-z0-9_]{1,64}$`)

// columnTypeList is ENUM or SET with its labels, each quoted with ” and \ escaped.
var columnTypeList = regexp.MustCompile(`^(?i:ENUM|SET)\('(?:[^'\\]|''|\\.)*'(?:,'(?:[^'\\]|''|\\.)*')*\)$`)

// validColumnType is the allowlist of the column types a CREATE takes from a source's
// catalogue: a type word, or an ENUM/SET; never a comment, a statement or a stray parenthesis.
func validColumnType(t string) bool {
	return columnTypeWord.MatchString(t) || columnTypeList.MatchString(t)
}

func CreateTableFromColumnsSQL(schema, table string, cols []ColumnDef, key []string) (string, error) {
	return CreateTableFromColumnsIndexedSQL(schema, table, cols, key, nil)
}

// CreateTableFromColumnsIndexedSQL is CreateTableFromColumnsSQL with a secondary index on each
// of indexes (one served by the primary key skipped).
func CreateTableFromColumnsIndexedSQL(schema, table string, cols []ColumnDef, key []string, indexes [][]string) (string, error) {
	quoted, err := QuoteMySQLTableIdentifier(schema + "." + table)
	if err != nil {
		return "", err
	}
	if len(cols) == 0 {
		return "", fmt.Errorf("no column for %s.%s", schema, table)
	}
	if len(key) == 0 {
		return "", fmt.Errorf("no primary key for %s.%s", schema, table)
	}
	parts := make([]string, 0, len(cols)+1)
	for _, c := range cols {
		def, err := columnDefSQL(c)
		if err != nil {
			return "", err
		}
		parts = append(parts, def)
	}
	parts = append(parts, "PRIMARY KEY ("+quoteColumns(key)+")")
	for i, ix := range indexes {
		if len(ix) == 0 || IsKeyPrefix(ix, key) {
			continue
		}
		parts = append(parts, fmt.Sprintf("INDEX `k%d` (%s)", i, quoteColumns(ix)))
	}
	return "CREATE TABLE " + quoted + " (" + strings.Join(parts, ", ") + ") ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_nopad_bin", nil
}

// columnDefSQL is a column's definition: `name` TYPE [CHARACTER SET cs] [COLLATE co] NULL|NOT NULL,
// its type and names checked against the allowlists.
func columnDefSQL(c ColumnDef) (string, error) {
	if !validColumnType(c.Type) {
		return "", fmt.Errorf("column %s: invalid type %q", c.Name, c.Type)
	}
	null := " NOT NULL"
	if c.Nullable {
		null = " NULL"
	}
	cs := ""
	for _, n := range []struct{ kw, v string }{{" CHARACTER SET ", c.Charset}, {" COLLATE ", c.Collation}} {
		if n.v == "" {
			continue
		}
		if !charsetName.MatchString(n.v) {
			return "", fmt.Errorf("column %s: invalid charset or collation %q", c.Name, n.v)
		}
		cs += n.kw + n.v
	}
	return QuoteMySQLIdentifier(c.Name) + " " + c.Type + cs + null, nil
}

// The changes AlterTableColumn makes (a capture source's DDL, CDC_SOURCES.md "Schema changes").
const (
	AlterColumnAdd    = "add"
	AlterColumnDrop   = "drop"
	AlterColumnRename = "rename"
	AlterColumnModify = "modify"
)

// ColumnAlter is one change of a column of a destination table: Def the column added or its new
// definition (Def.Name the column), NewName a rename's, Default the value the rows already in
// the table take for an added column (nil: NULL, or the type's implicit value when NOT NULL).
type ColumnAlter struct {
	Op      string
	Def     ColumnDef
	NewName string
	Default *string
}

// AlterTableColumnSQL is the ALTER TABLE of one change of schema.table, given the table's columns
// now (existing): "" when the change is already made (a DDL applied again after a restart: an
// added column there, a dropped or renamed one gone). MariaDB and MySQL only (T23): it writes a
// MariaDB target; a PostgreSQL server is never a destination of a capture source's DDL.
func AlterTableColumnSQL(schema, table string, existing []string, a ColumnAlter) (string, error) {
	quoted, err := QuoteMySQLTableIdentifier(schema + "." + table)
	if err != nil {
		return "", err
	}
	has := func(n string) bool {
		for _, e := range existing {
			if strings.EqualFold(e, n) {
				return true
			}
		}
		return false
	}
	name := a.Def.Name
	switch a.Op {
	case AlterColumnAdd:
		if has(name) {
			return "", nil
		}
		def, err := columnDefSQL(a.Def)
		if err != nil {
			return "", err
		}
		if a.Default != nil {
			if strings.ContainsRune(*a.Default, 0) {
				return "", fmt.Errorf("column %s: a default holding a NUL byte", name)
			}
			def += " DEFAULT " + QuoteMySQLString(*a.Default)
		}
		return "ALTER TABLE " + quoted + " ADD COLUMN " + def, nil
	case AlterColumnDrop:
		if !has(name) {
			return "", nil
		}
		return "ALTER TABLE " + quoted + " DROP COLUMN " + QuoteMySQLIdentifier(name), nil
	case AlterColumnRename:
		if a.NewName == "" {
			return "", fmt.Errorf("column %s: a rename without its new name", name)
		}
		if !has(name) && has(a.NewName) {
			return "", nil
		}
		if !has(name) {
			return "", fmt.Errorf("column %s: not on %s.%s, cannot be renamed to %s", name, schema, table, a.NewName)
		}
		return "ALTER TABLE " + quoted + " RENAME COLUMN " + QuoteMySQLIdentifier(name) + " TO " + QuoteMySQLIdentifier(a.NewName), nil
	case AlterColumnModify:
		if !has(name) {
			return "", fmt.Errorf("column %s: not on %s.%s", name, schema, table)
		}
		// the same definition again is a no-op on the rows: applied twice, the same table
		def, err := columnDefSQL(a.Def)
		if err != nil {
			return "", err
		}
		return "ALTER TABLE " + quoted + " MODIFY COLUMN " + def, nil
	}
	return "", fmt.Errorf("column %s: unknown change %q", name, a.Op)
}

// AlterTableColumns makes the changes of schema.table on conn, one statement each, every one
// checked against the table's columns at that moment (AlterTableColumnSQL): applied twice, the
// same table. The statements run are returned (F11).
func AlterTableColumns(ctx context.Context, conn *sqlx.Conn, schema, table string, changes []ColumnAlter) ([]string, error) {
	var ran []string
	for _, a := range changes {
		existing, q, err := GetColumnNamesConn(ctx, conn, schema, table)
		if err != nil {
			return ran, fmt.Errorf("%s: %w", q, err)
		}
		if len(existing) == 0 {
			return ran, fmt.Errorf("%s.%s does not exist on the target", schema, table)
		}
		stmt, err := AlterTableColumnSQL(schema, table, existing, a)
		if err != nil {
			return ran, err
		}
		if stmt == "" {
			continue
		}
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			return ran, fmt.Errorf("%s: %w", stmt, err)
		}
		ran = append(ran, stmt)
	}
	return ran, nil
}
