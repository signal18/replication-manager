// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package dbhelper

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/utils/version"
)

// Splitdump reload into a ColumnStore cluster (#2010): ColumnStore refuses most InnoDB DDL
// (any key, ENUM, SET, BIT, YEAR, BINARY, UUID, INET, generated columns, expression
// defaults, partitions, VARCHAR over 8000 bytes) and nothing in ColumnStore or MariaDB
// converts it. In the schema phase, once a table's dump CREATE TABLE ran as written, its
// ColumnStore DDL is generated from the target's information_schema, so no SQL parser:
// keys, foreign keys, partitions and table options disappear by construction. Safe rules,
// from the schema only (no data read): the integers widen because ColumnStore reserves two
// values of each type (TINYINT -128 and -127, TINYINT UNSIGNED 254 and 255, ... measured on
// dev3); NOT NULL goes from the string columns: a row INSERT keeps '', but ColumnStore's bulk
// load (INSERT ... SELECT, LOAD DATA, cpimport) reads it as NULL and fails a NOT NULL column.

// ColumnstoreStagingSuffix: the ColumnStore table created next to the InnoDB one, renamed
// into its place once created, so a failed CREATE leaves the InnoDB table to load into
const ColumnstoreStagingSuffix = "__mcs"

// columnstoreMaxStringBytes: ColumnStore's CHAR, VARCHAR and VARBINARY limit, in bytes
const columnstoreMaxStringBytes = 8000

var (
	numericLiteralRe     = regexp.MustCompile(`^-?[0-9]+(\.[0-9]+)?([eE][-+]?[0-9]+)?$`)
	columnstoreCommentRe = regexp.MustCompile(`(?i)\b(autoincrement|compression)\b`)
	jsonValidCheckRe     = regexp.MustCompile("^json_valid\\(`([^`]+)`\\)$")
	checkFunctionCallRe  = regexp.MustCompile(`[A-Za-z0-9_]\s*\(`)
)

// ColumnstoreConversion is the DDL of a table converted to ColumnStore and what it changed.
type ColumnstoreConversion struct {
	DDL     string
	Changes []string
}

// columnstoreStringTypes: the columns ColumnStore stores ” of as NULL
var columnstoreStringTypes = map[string]bool{
	"char": true, "varchar": true, "tinytext": true, "text": true, "mediumtext": true, "longtext": true,
	"tinyblob": true, "blob": true, "mediumblob": true, "longblob": true,
	"enum": true, "set": true, "binary": true, "varbinary": true, "uuid": true, "inet4": true, "inet6": true,
}

// columnstoreColumnType maps one column type to ColumnStore, with what it changed; an error
// when ColumnStore cannot hold it at all.
func columnstoreColumnType(c TableColumn) (string, []string, error) {
	typ := strings.ToLower(c.DataType)
	colType := strings.ToLower(c.ColumnType)
	unsigned := strings.Contains(colType, "unsigned")
	var notes []string
	if strings.Contains(colType, "zerofill") {
		colType = strings.TrimSpace(strings.ReplaceAll(colType, "zerofill", ""))
		notes = append(notes, "ZEROFILL removed")
	}
	withUnsigned := func(t string) string {
		if unsigned {
			return t + " unsigned"
		}
		return t
	}
	widen := func(t string) (string, []string, error) {
		notes = append(notes, fmt.Sprintf("%s widened to %s (ColumnStore reserves the 2 extreme values of each integer type)", c.ColumnType, t))
		return t, notes, nil
	}
	charset := ""
	if c.Charset.Valid && c.Charset.String != "" {
		charset = " CHARACTER SET " + c.Charset.String
		if c.Collation.Valid && c.Collation.String != "" {
			charset += " COLLATE " + c.Collation.String
		}
	}
	textFor := func(octets int64) string {
		switch {
		case octets <= 65535:
			return "text"
		case octets <= 16777215:
			return "mediumtext"
		}
		return "longtext"
	}
	switch typ {
	case "tinyint":
		return widen(withUnsigned("smallint"))
	case "smallint":
		return widen(withUnsigned("mediumint"))
	case "mediumint":
		return colType, notes, nil
	case "int", "integer":
		return widen(withUnsigned("bigint"))
	case "bigint":
		if unsigned {
			return widen("decimal(20,0) unsigned")
		}
		return widen("decimal(19,0)")
	case "decimal", "numeric":
		if c.Precision.Valid && c.Precision.Int64 > 38 {
			return "", nil, fmt.Errorf("%s: DECIMAL over 38 digits", c.ColumnType)
		}
		return colType, notes, nil
	case "float", "double", "real":
		return colType, notes, nil
	case "bit":
		t := "bigint unsigned"
		if c.Precision.Valid && c.Precision.Int64 >= 64 {
			t = "decimal(20,0) unsigned"
		}
		notes = append(notes, c.ColumnType+" becomes "+t)
		return t, notes, nil
	case "year":
		notes = append(notes, "YEAR becomes smallint")
		return "smallint", notes, nil
	case "char", "varchar":
		if c.OctetLength.Valid && c.OctetLength.Int64 > columnstoreMaxStringBytes {
			t := textFor(c.OctetLength.Int64)
			notes = append(notes, fmt.Sprintf("%s (%d bytes, over ColumnStore's %d) becomes %s", c.ColumnType, c.OctetLength.Int64, columnstoreMaxStringBytes, t))
			return t + charset, notes, nil
		}
		return colType + charset, notes, nil
	case "tinytext", "text", "mediumtext", "longtext":
		return typ + charset, notes, nil
	case "tinyblob", "blob", "mediumblob", "longblob":
		return typ, notes, nil
	case "enum", "set":
		n := int64(1)
		if c.MaxLength.Valid && c.MaxLength.Int64 > 0 {
			n = c.MaxLength.Int64
		}
		t := "varchar(" + strconv.FormatInt(n, 10) + ")"
		if c.OctetLength.Valid && c.OctetLength.Int64 > columnstoreMaxStringBytes {
			t = textFor(c.OctetLength.Int64)
		}
		notes = append(notes, strings.ToUpper(typ)+" becomes "+t)
		return t + charset, notes, nil
	case "binary", "varbinary":
		notes = append(notes, c.ColumnType+" becomes blob")
		return "blob", notes, nil
	case "uuid":
		notes = append(notes, "UUID becomes char(36)")
		return "char(36)", notes, nil
	case "inet6":
		notes = append(notes, "INET6 becomes varchar(39)")
		return "varchar(39)", notes, nil
	case "inet4":
		notes = append(notes, "INET4 becomes varchar(15)")
		return "varchar(15)", notes, nil
	case "date", "time", "datetime", "timestamp":
		return colType, notes, nil
	case "geometry", "point", "linestring", "polygon", "multipoint", "multilinestring", "multipolygon", "geometrycollection":
		return "", nil, fmt.Errorf("%s: ColumnStore has no spatial type", c.ColumnType)
	}
	return "", nil, fmt.Errorf("%s: type unknown to the ColumnStore conversion", c.ColumnType)
}

// columnstoreColumnDefinition is one column of the generated DDL; json: the column's only
// check is json_valid(column), the JSON type ColumnStore accepts and MariaDB checks.
func columnstoreColumnDefinition(c TableColumn, json bool) (string, []string, error) {
	typ, notes, err := columnstoreColumnType(c)
	if err != nil {
		return "", nil, err
	}
	if json && strings.EqualFold(c.DataType, "longtext") {
		typ = "json"
	}
	def := QuoteMySQLIdentifier(c.Name) + " " + typ
	extra := strings.ToLower(c.Extra)
	if strings.Contains(extra, "generated") {
		notes = append(notes, "generated column becomes a plain column holding its value")
	}
	if strings.Contains(extra, "auto_increment") {
		notes = append(notes, "AUTO_INCREMENT removed")
	}
	if !c.Nullable {
		if columnstoreStringTypes[strings.ToLower(c.DataType)] {
			notes = append(notes, "NOT NULL removed (ColumnStore's bulk load reads '' as NULL)")
		} else {
			def += " NOT NULL"
		}
	}
	if d := strings.TrimSpace(c.Default.String); c.Default.Valid && d != "" && !strings.EqualFold(d, "NULL") && !strings.Contains(extra, "generated") {
		if strings.HasPrefix(d, "'") || numericLiteralRe.MatchString(d) {
			def += " DEFAULT " + d
		} else {
			notes = append(notes, "DEFAULT "+d+" removed (ColumnStore takes literal defaults only)")
		}
	}
	if strings.Contains(extra, "on update") {
		notes = append(notes, "ON UPDATE removed")
	}
	if cm := c.Comment; cm != "" {
		if columnstoreCommentRe.MatchString(cm) {
			notes = append(notes, "comment removed (ColumnStore reads autoincrement/compression in it)")
		} else {
			def += " COMMENT " + QuoteMySQLString(cm)
		}
	}
	for i, n := range notes {
		notes[i] = c.Name + ": " + n
	}
	return def, notes, nil
}

// ColumnstoreTableDDL builds the ColumnStore CREATE TABLE of schema.name from the columns,
// checks and options of a table; indexes and foreignKeys are only reported as removed. An
// error when a column cannot be held: the table then stays as it is.
func ColumnstoreTableDDL(schema, name string, cols []TableColumn, checks []TableCheck, opts TableOptions, indexes, foreignKeys []string) (ColumnstoreConversion, error) {
	var conv ColumnstoreConversion
	if len(cols) == 0 {
		return conv, fmt.Errorf("no column")
	}
	table, err := QuoteMySQLTableIdentifier(schema + "." + name)
	if err != nil {
		return conv, err
	}
	// ColumnStore refuses a CHECK calling a function (json_valid(), length(): dev3); a JSON
	// column's json_valid check becomes its JSON type, any other such check goes
	jsonCols := map[string]bool{}
	var kept []TableCheck
	for _, ck := range checks {
		clause := strings.TrimSpace(ck.Clause)
		if m := jsonValidCheckRe.FindStringSubmatch(clause); m != nil {
			jsonCols[m[1]] = true
			continue
		}
		if checkFunctionCallRe.MatchString(clause) {
			conv.Changes = append(conv.Changes, "CHECK "+ck.Name+" ("+clause+") removed: ColumnStore refuses a function call in a CHECK")
			continue
		}
		kept = append(kept, ck)
	}
	var lines []string
	for _, c := range cols {
		def, notes, err := columnstoreColumnDefinition(c, jsonCols[c.Name])
		if err != nil {
			return conv, fmt.Errorf("column %s: %w", c.Name, err)
		}
		lines = append(lines, "  "+def)
		conv.Changes = append(conv.Changes, notes...)
	}
	for _, ck := range kept {
		lines = append(lines, "  CONSTRAINT "+QuoteMySQLIdentifier(ck.Name)+" CHECK ("+ck.Clause+")")
	}
	if len(indexes) > 0 {
		conv.Changes = append(conv.Changes, "indexes removed: "+strings.Join(indexes, ", "))
	}
	if len(foreignKeys) > 0 {
		conv.Changes = append(conv.Changes, "foreign keys removed: "+strings.Join(foreignKeys, ", "))
	}
	if opts.Partitioned {
		conv.Changes = append(conv.Changes, "partitioning removed")
	}
	ddl := "CREATE TABLE " + table + " (\n" + strings.Join(lines, ",\n") + "\n) ENGINE=Columnstore"
	if opts.Charset != "" {
		ddl += " DEFAULT CHARSET=" + opts.Charset
		if opts.Collation != "" {
			ddl += " COLLATE=" + opts.Collation
		}
	}
	if opts.Comment != "" {
		if columnstoreCommentRe.MatchString(opts.Comment) {
			conv.Changes = append(conv.Changes, "table comment removed (ColumnStore reads autoincrement/compression in it)")
		} else {
			ddl += " COMMENT=" + QuoteMySQLString(opts.Comment)
		}
	}
	conv.DDL = ddl
	return conv, nil
}

// ReplaceWithColumnstoreTable puts a ColumnStore table in the place of schema.table, read on db
// and changed on conn (its columns, checks, indexes, foreign keys and options from
// information_schema, ColumnstoreTableDDL): the ColumnStore table created as
// table__mcs, then schema.table dropped and table__mcs renamed into its place. It returns what the
// conversion changed and the statements it ran; dropped tells whether schema.table was dropped
// (an error before it leaves the table as it was, an error after it leaves no table of that name).
// Shared by the splitdump reload into a ColumnStore cluster and the CDC index whose engine is
// ColumnStore. PostgreSQL has no ColumnStore: ErrNoStorageEngine.
func ReplaceWithColumnstoreTable(ctx context.Context, db *sqlx.DB, conn *sqlx.Conn, myver *version.Version, schema, table string) (conv ColumnstoreConversion, queries []string, dropped bool, err error) {
	if myver != nil && myver.IsPostgreSQL() {
		return conv, nil, false, ErrNoStorageEngine
	}
	opts, _, err := GetTableOptions(db, myver, schema, table)
	if err != nil {
		return conv, nil, false, err
	}
	cols, _, err := GetTableColumns(db, myver, schema, table)
	if err != nil {
		return conv, nil, false, err
	}
	checks, _, err := GetTableChecks(db, myver, schema, table)
	if err != nil {
		return conv, nil, false, err
	}
	indexes, _, err := GetTableIndexNames(db, myver, schema, table)
	if err != nil {
		return conv, nil, false, err
	}
	fks, _, err := GetTableForeignKeyNames(db, myver, schema, table)
	if err != nil {
		return conv, nil, false, err
	}
	if len(table)+len(ColumnstoreStagingSuffix) > 64 {
		return conv, nil, false, fmt.Errorf("the name leaves no room for the suffix %s", ColumnstoreStagingSuffix)
	}
	staging := table + ColumnstoreStagingSuffix
	if conv, err = ColumnstoreTableDDL(schema, staging, cols, checks, opts, indexes, fks); err != nil {
		return conv, nil, false, err
	}
	q, err := CreateTableFromDDL(ctx, conn, conv.DDL)
	queries = append(queries, q)
	if err != nil {
		if q, derr := DropTableConn(ctx, conn, schema, staging); derr == nil {
			queries = append(queries, q)
		}
		return conv, queries, false, err
	}
	q, err = DropTableConn(ctx, conn, schema, table)
	queries = append(queries, q)
	if err != nil {
		q, _ := DropTableConn(ctx, conn, schema, staging)
		return conv, append(queries, q), false, err
	}
	q, err = RenameTableConn(ctx, conn, schema, staging, table)
	queries = append(queries, q)
	if err != nil {
		return conv, queries, true, fmt.Errorf("%s.%s is dropped and %s.%s could not take its name: %w", schema, table, schema, staging, err)
	}
	return conv, queries, true, nil
}

// TableEngineConn is the storage engine of schema.table on conn (information_schema.TABLES), ""
// when there is no such table. The MariaDB CDC destination picks its apply by it (a ColumnStore
// table is deleted then loaded, the others written by rows). PostgreSQL has no storage engine:
// ErrNoStorageEngine.
func TableEngineConn(ctx context.Context, conn *sqlx.Conn, myver *version.Version, schema, table string) (string, string, error) {
	if myver != nil && myver.IsPostgreSQL() {
		return "", "", ErrNoStorageEngine
	}
	query := "SELECT IFNULL(ENGINE, '') FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?"
	var engine string
	err := conn.QueryRowxContext(ctx, query, schema, table).Scan(&engine)
	if err == sql.ErrNoRows {
		return "", query, nil
	}
	return engine, query, err
}
