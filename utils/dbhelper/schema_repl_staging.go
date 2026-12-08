// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package dbhelper

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/go-sql-driver/mysql"
	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/utils/version"
)

// The statements of the CDC core's destinations and of its InnoDB staging (CDC_CORE.md): a
// destination table made from the source's table, the staging tables of a carried table (its
// rows to put, its keys to delete), and the merge of the staging into the destination.
// MariaDB only: a PostgreSQL server has no storage engine to choose (ErrNoStorageEngine).

// SessionNoBinlogMixed is what the apply session of a destination written out of the binlog
// runs first: an engine without row-level update or delete takes an UPDATE or DELETE
// statement whole only when the session's binlog format is not ROW (even with sql_log_bin=0,
// it then fails with error 1031); the copy is not binlogged.
var SessionNoBinlogMixed = []string{SessionNoBinlog, "SET SESSION binlog_format = 'MIXED'"}

// ConvertTableEngineConn moves schema.table to engine on conn, dropping the AUTO_INCREMENT of
// autoInc (an engine that refuses the attribute, error 1164: the values come from the source): one
// ALTER TABLE ... MODIFY ..., ENGINE=..., a copy of the table. autoInc nil: the engine only.
// PostgreSQL: ErrNoStorageEngine.
func ConvertTableEngineConn(ctx context.Context, conn *sqlx.Conn, myver *version.Version, schema, table, engine string, autoInc *TableColumn) (string, error) {
	if myver != nil && myver.IsPostgreSQL() {
		return "", ErrNoStorageEngine
	}
	if !engineNameRe.MatchString(engine) {
		return "", fmt.Errorf("invalid engine name %q", engine)
	}
	quoted, err := QuoteMySQLTableIdentifier(schema + "." + table)
	if err != nil {
		return "", err
	}
	query := "ALTER TABLE " + quoted + " "
	if autoInc != nil {
		def := QuoteMySQLIdentifier(autoInc.Name) + " " + autoInc.ColumnType
		if !autoInc.Nullable {
			def += " NOT NULL"
		}
		query += "MODIFY " + def + ", "
	}
	query += EngineClause(engine)
	_, err = conn.ExecContext(ctx, query)
	return query, err
}

// EngineSupportConn is what information_schema.ENGINES says of engine on conn: supported (YES or
// DEFAULT), transactional (TRANSACTIONS YES), and false, false when the server does not know it.
// PostgreSQL has no storage engine: ErrNoStorageEngine.
func EngineSupportConn(ctx context.Context, conn *sqlx.Conn, myver *version.Version, engine string) (bool, bool, string, error) {
	if myver != nil && myver.IsPostgreSQL() {
		return false, false, "", ErrNoStorageEngine
	}
	query := "SELECT SUPPORT, IFNULL(TRANSACTIONS, 'NO') FROM information_schema.ENGINES WHERE UPPER(ENGINE) = UPPER(?)"
	var support, tx string
	err := conn.QueryRowxContext(ctx, query, engine).Scan(&support, &tx)
	if err == sql.ErrNoRows {
		return false, false, query, nil
	}
	if err != nil {
		return false, false, query, err
	}
	s := strings.ToUpper(support)
	return s == "YES" || s == "DEFAULT", strings.EqualFold(tx, "YES"), query, nil
}

// CreateStagingTables creates, when missing, the staging of srcSchema.srcTable in
// stageSchema: rowsTable, the rows to put (its structure, InnoDB) and keysTable, the keys to
// delete (the key columns, their primary key). PostgreSQL: ErrNoStorageEngine.
func CreateStagingTables(ctx context.Context, conn *sqlx.Conn, myver *version.Version, stageSchema, rowsTable, keysTable, srcSchema, srcTable, comment string, keyColumns []string) (string, error) {
	if myver != nil && myver.IsPostgreSQL() {
		return "", ErrNoStorageEngine
	}
	if len(keyColumns) == 0 {
		return "", fmt.Errorf("no key column for the staging of %s.%s", srcSchema, srcTable)
	}
	src, err := QuoteMySQLTableIdentifier(srcSchema + "." + srcTable)
	if err != nil {
		return "", err
	}
	rows := QuoteMySQLIdentifier(stageSchema) + "." + QuoteMySQLIdentifier(rowsTable)
	var exists int
	if err := conn.GetContext(ctx, &exists, "SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_NAME IN (?, ?)", stageSchema, rowsTable, keysTable); err != nil {
		return "", err
	}
	var queries []string
	if exists != 2 {
		queries = []string{
			"CREATE DATABASE IF NOT EXISTS " + QuoteMySQLIdentifier(stageSchema),
			// LIKE copies the destination's engine: the staging is InnoDB, transactional
			"CREATE TABLE IF NOT EXISTS " + rows + " LIKE " + src,
			"ALTER TABLE " + rows + " ENGINE=InnoDB COMMENT=" + QuoteMySQLString(comment),
		}
		for _, q := range queries {
			if _, err := conn.ExecContext(ctx, q); err != nil {
				return q, err
			}
		}
		q, err := CreateKeysTable(ctx, conn, stageSchema, keysTable, srcSchema, srcTable, keyColumns)
		if err != nil {
			return q, err
		}
		queries = append(queries, q)
	}
	// The rows table's lookup by key: every staged checkpoint deletes its keys from it by a join
	// on the key columns. LIKE copies no key from a destination that has none (ColumnStore makes
	// its table from the columns only), and without one each delete reads the whole rows table:
	// the staging slows down as it fills, a large checkpoint never ends. Checked on an existing
	// staging too (made before this key existed).
	if q, err := EnsureLeadingKey(ctx, conn, stageSchema, rowsTable, stagingRowsKey, keyColumns); err != nil {
		return q, err
	} else if q != "" {
		queries = append(queries, q)
	}
	return strings.Join(queries, "; "), nil
}

// stagingRowsKey: the key CreateStagingTables adds on the key columns of a rows table.
const stagingRowsKey = "replication_manager_key"

// InsertIgnoreKeys adds keys to the keys table schema.table (its key columns, their primary
// key), the ones it holds already left: the staged deletes. Any number of keys (InsertKeys).
func InsertIgnoreKeys(ctx context.Context, conn *sqlx.Conn, schema, table string, keyColumns []string, keys [][]interface{}) (string, error) {
	return InsertKeys(ctx, conn, schema, table, keyColumns, keys, true)
}

// insertKeysArgsMax: the placeholders of one INSERT of InsertKeys, under MariaDB's 65535.
const insertKeysArgsMax = 60000

// InsertKeys inserts keys (their keyColumns, in that order) into schema.table, INSERT IGNORE when
// ignore, in as few multi-row statements as the placeholder limit allows: a keys table of the CDC
// apply filled in bulk. MariaDB and MySQL only (a CDC destination; PostgreSQL has none).
func InsertKeys(ctx context.Context, conn *sqlx.Conn, schema, table string, keyColumns []string, keys [][]interface{}, ignore bool) (string, error) {
	if len(keys) == 0 || len(keyColumns) == 0 {
		return "", nil
	}
	quoted, err := QuoteMySQLTableIdentifier(schema + "." + table)
	if err != nil {
		return "", err
	}
	verb := "INSERT INTO "
	if ignore {
		verb = "INSERT IGNORE INTO "
	}
	row := "(" + strings.TrimSuffix(strings.Repeat("?,", len(keyColumns)), ",") + ")"
	per := insertKeysArgsMax / len(keyColumns)
	if per < 1 {
		per = 1
	}
	var query string
	for start := 0; start < len(keys); start += per {
		end := start + per
		if end > len(keys) {
			end = len(keys)
		}
		tuples := make([]string, 0, end-start)
		args := make([]interface{}, 0, (end-start)*len(keyColumns))
		for _, k := range keys[start:end] {
			if len(k) != len(keyColumns) {
				return "", fmt.Errorf("a key of %d values for %d key columns", len(k), len(keyColumns))
			}
			tuples = append(tuples, row)
			args = append(args, k...)
		}
		query = verb + quoted + " (" + quoteColumns(keyColumns) + ") VALUES " + strings.Join(tuples, ",")
		if _, err := conn.ExecContext(ctx, query, args...); err != nil {
			return query, err
		}
	}
	return query, nil
}

// CreateKeysTable creates, when missing, the keys table stageSchema.keysTable: cols of
// srcSchema.srcTable, their types, as its primary key, InnoDB (the staged keys of a CDC apply).
// MariaDB and MySQL only (PostgreSQL: ErrNoStorageEngine, from the callers' version check).
func CreateKeysTable(ctx context.Context, conn *sqlx.Conn, stageSchema, keysTable, srcSchema, srcTable string, cols []string) (string, error) {
	if len(cols) == 0 {
		return "", fmt.Errorf("no key column for the keys table %s", keysTable)
	}
	src, err := QuoteMySQLTableIdentifier(srcSchema + "." + srcTable)
	if err != nil {
		return "", err
	}
	list := quoteColumns(cols)
	query := "CREATE TABLE IF NOT EXISTS " + QuoteMySQLIdentifier(stageSchema) + "." + QuoteMySQLIdentifier(keysTable) + " (PRIMARY KEY (" + list + ")) ENGINE=InnoDB SELECT " + list + " FROM " + src + " WHERE 0"
	_, err = conn.ExecContext(ctx, query)
	return query, err
}

// EnsureLeadingKey adds the key name on cols to schema.table when no index of the table starts
// with cols[0]: the lookup of a CDC work table by those columns (a table made LIKE a ColumnStore
// one has no key). A key too long for the engine (1071) is left out: the table works without it,
// slower. MariaDB and MySQL only (PostgreSQL has no CDC work table).
func EnsureLeadingKey(ctx context.Context, conn *sqlx.Conn, schema, table, name string, cols []string) (string, error) {
	if len(cols) == 0 {
		return "", nil
	}
	var leading int
	q := "SELECT COUNT(*) FROM information_schema.STATISTICS WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ? AND SEQ_IN_INDEX = 1 AND COLUMN_NAME = ?"
	if err := conn.GetContext(ctx, &leading, q, schema, table, cols[0]); err != nil {
		return q, err
	}
	if leading > 0 {
		return "", nil
	}
	quoted, err := QuoteMySQLTableIdentifier(schema + "." + table)
	if err != nil {
		return "", err
	}
	q = "ALTER TABLE " + quoted + " ADD KEY " + QuoteMySQLIdentifier(name) + " (" + quoteColumns(cols) + ")"
	var me *mysql.MySQLError
	if _, err := conn.ExecContext(ctx, q); err != nil && !(errors.As(err, &me) && me.Number == 1071) {
		return q, err
	}
	return q, nil
}

// InsertSelectAll copies every row of srcSchema.srcTable into dstSchema.dstTable (the same
// columns in the same order): the merge of the staged rows.
func InsertSelectAll(ctx context.Context, conn *sqlx.Conn, dstSchema, dstTable, srcSchema, srcTable string) (string, error) {
	dst, err := QuoteMySQLTableIdentifier(dstSchema + "." + dstTable)
	if err != nil {
		return "", err
	}
	src, err := QuoteMySQLTableIdentifier(srcSchema + "." + srcTable)
	if err != nil {
		return "", err
	}
	query := "INSERT INTO " + dst + " SELECT * FROM " + src
	_, err = conn.ExecContext(ctx, query)
	return query, err
}

// DeleteAllRows empties schema.table in the transaction of conn (not TRUNCATE: a DDL commits).
func DeleteAllRows(ctx context.Context, conn *sqlx.Conn, schema, table string) (string, error) {
	if IsPostgresConn(conn) {
		return pgSimpleTableStatement(ctx, conn, "DELETE FROM", schema, table)
	}
	quoted, err := QuoteMySQLTableIdentifier(schema + "." + table)
	if err != nil {
		return "", err
	}
	query := "DELETE FROM " + quoted
	_, err = conn.ExecContext(ctx, query)
	return query, err
}

// ForEachKeyBatch reads the key columns of schema.table on conn and calls fn with each batch
// of at most batch keys: the staged deletes, never all in memory.
func ForEachKeyBatch(ctx context.Context, conn *sqlx.Conn, schema, table string, keyColumns []string, batch int, fn func([][]interface{}) error) (string, error) {
	quoted, err := QuoteMySQLTableIdentifier(schema + "." + table)
	if err != nil {
		return "", err
	}
	query := "SELECT " + quoteColumns(keyColumns) + " FROM " + quoted
	rows, err := conn.QueryxContext(ctx, query)
	if err != nil {
		return query, err
	}
	defer rows.Close()
	var keys [][]interface{}
	for rows.Next() {
		v, err := rows.SliceScan()
		if err != nil {
			return query, err
		}
		keys = append(keys, v)
		if len(keys) >= batch {
			if err := fn(keys); err != nil {
				return query, err
			}
			keys = nil
		}
	}
	if err := rows.Err(); err != nil {
		return query, err
	}
	if len(keys) > 0 {
		return query, fn(keys)
	}
	return query, nil
}

func quoteColumns(cols []string) string {
	q := make([]string, len(cols))
	for i, c := range cols {
		q[i] = QuoteMySQLIdentifier(c)
	}
	return strings.Join(q, ", ")
}

// InsertSelectColumns copies the columns cols of every row of srcSchema.srcTable into the
// same columns of dstSchema.dstTable: the merge of the staged rows, by name, so a destination
// changed after a DDL keeps merging.
func InsertSelectColumns(ctx context.Context, conn *sqlx.Conn, dstSchema, dstTable, srcSchema, srcTable string, cols []string) (string, error) {
	if len(cols) == 0 {
		return "", fmt.Errorf("no common column between %s.%s and %s.%s", dstSchema, dstTable, srcSchema, srcTable)
	}
	dst, err := QuoteMySQLTableIdentifier(dstSchema + "." + dstTable)
	if err != nil {
		return "", err
	}
	src, err := QuoteMySQLTableIdentifier(srcSchema + "." + srcTable)
	if err != nil {
		return "", err
	}
	list := quoteColumns(cols)
	query := "INSERT INTO " + dst + " (" + list + ") SELECT " + list + " FROM " + src
	_, err = conn.ExecContext(ctx, query)
	return query, err
}

// GetColumnNamesConn lists the columns of schema.table in their order.
func GetColumnNamesConn(ctx context.Context, conn *sqlx.Conn, schema, table string) ([]string, string, error) {
	if IsPostgresConn(conn) {
		cols, err := pgStrings(ctx, conn, pgColumnNamesQuery, schema, table)
		return cols, pgColumnNamesQuery, err
	}
	query := "SELECT COLUMN_NAME FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ? ORDER BY ORDINAL_POSITION"
	var cols []string
	err := conn.SelectContext(ctx, &cols, query, schema, table)
	return cols, query, err
}

// GetCommonColumnNames lists the columns of schemaA.tableA that schemaB.tableB has too, in
// tableA's order.
func GetCommonColumnNames(ctx context.Context, conn *sqlx.Conn, schemaA, tableA, schemaB, tableB string) ([]string, string, error) {
	query := "SELECT a.COLUMN_NAME FROM information_schema.COLUMNS a JOIN information_schema.COLUMNS b ON b.TABLE_SCHEMA = ? AND b.TABLE_NAME = ? AND b.COLUMN_NAME = a.COLUMN_NAME WHERE a.TABLE_SCHEMA = ? AND a.TABLE_NAME = ? ORDER BY a.ORDINAL_POSITION"
	var cols []string
	err := conn.SelectContext(ctx, &cols, query, schemaB, tableB, schemaA, tableA)
	return cols, query, err
}

// GetTableCommentsBySuffix lists the comments of the tables of schema whose name ends with
// suffix (taken literally).
func GetTableCommentsBySuffix(ctx context.Context, conn *sqlx.Conn, schema, suffix string) ([]string, string, error) {
	query := "SELECT TABLE_COMMENT FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND RIGHT(TABLE_NAME, CHAR_LENGTH(?)) = ?"
	var out []string
	err := conn.SelectContext(ctx, &out, query, schema, suffix, suffix)
	return out, query, err
}

// ListTablesWithPrefix lists the tables of schema whose name starts with prefix, matched literally
// (its _ and % escaped), in name order. MariaDB and MySQL (information_schema.TABLES); a CDC work
// table never lives on PostgreSQL.
func ListTablesWithPrefix(ctx context.Context, conn sqlx.QueryerContext, schema, prefix string) ([]string, string, error) {
	like := strings.NewReplacer(`\`, `\\`, `_`, `\_`, `%`, `\%`).Replace(prefix) + "%"
	var names []string
	query := "SELECT TABLE_NAME FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_NAME LIKE ? ORDER BY TABLE_NAME"
	err := sqlx.SelectContext(ctx, conn, &names, query, schema, like)
	return names, query, err
}

// CreateEngineKeysTable creates, when missing, schema.keysTable in engine: cols of
// srcSchema.srcTable with their types, no key (a column store has none). The keys of a merge copied
// next to a column store destination, so that its delete joins two tables of its own engine (a
// ColumnStore join with another engine's table needs its cross-engine credentials). MariaDB only:
// a CDC destination with a column store engine.
func CreateEngineKeysTable(ctx context.Context, conn *sqlx.Conn, schema, keysTable, srcSchema, srcTable, engine string, cols []string) (string, error) {
	if len(cols) == 0 {
		return "", fmt.Errorf("no key column for the keys table %s", keysTable)
	}
	if !engineNameRe.MatchString(engine) {
		return "", fmt.Errorf("invalid engine name %q", engine)
	}
	src, err := QuoteMySQLTableIdentifier(srcSchema + "." + srcTable)
	if err != nil {
		return "", err
	}
	query := "CREATE TABLE IF NOT EXISTS " + QuoteMySQLIdentifier(schema) + "." + QuoteMySQLIdentifier(keysTable) + " " + EngineClause(engine) + " AS SELECT " + quoteColumns(cols) + " FROM " + src + " WHERE 1=0"
	_, err = conn.ExecContext(ctx, query)
	return query, err
}

// DropTablesWithPrefix drops every table of schema whose name starts with prefix (the CDC's own
// tables of a target, at a fresh seed), and returns the statements run. The prefix is matched
// literally (its _ and % escaped). PostgreSQL (a CDC destination: repl-mariadb-postgresql-cdc):
// the tables of the schema of that name in the server's database, none when it does not exist.
func DropTablesWithPrefix(ctx context.Context, conn RebindQueryExecer, myver *version.Version, schema, prefix string) ([]string, error) {
	if (myver != nil && myver.IsPostgreSQL()) || IsPostgresConn(conn) {
		like := strings.NewReplacer(`\`, `\\`, `_`, `\_`, `%`, `\%`).Replace(prefix) + "%"
		query := "SELECT table_name::text FROM information_schema.tables WHERE table_schema = $1 AND table_name LIKE $2 ORDER BY table_name"
		var names []string
		if err := sqlx.SelectContext(ctx, conn, &names, query, schema, like); err != nil {
			return []string{query}, err
		}
		var done []string
		for _, n := range names {
			q, err := pgTable(schema, n)
			if err != nil {
				return done, err
			}
			q = "DROP TABLE IF EXISTS " + q
			done = append(done, q)
			if _, err := conn.ExecContext(ctx, q); err != nil {
				return done, err
			}
		}
		return done, nil
	}
	names, query, err := ListTablesWithPrefix(ctx, conn, schema, prefix)
	if err != nil {
		return []string{query}, err
	}
	var done []string
	for _, n := range names {
		q := "DROP TABLE IF EXISTS " + QuoteMySQLIdentifier(schema) + "." + QuoteMySQLIdentifier(n)
		done = append(done, q)
		if _, err := conn.ExecContext(ctx, q); err != nil {
			return done, err
		}
	}
	return done, nil
}

// TableHasRows says whether schema.table holds at least one row (SELECT 1 ... LIMIT 1, no count):
// the first part of a CDC init skips deleting its keys from a table it knows is empty. PostgreSQL: the
// same statement, quoted its way (a PostgreSQL CDC destination).
func TableHasRows(ctx context.Context, conn *sqlx.Conn, schema, table string) (bool, string, error) {
	if IsPostgresConn(conn) {
		return tableHasRowsPostgres(ctx, conn, schema, table)
	}
	quoted, err := QuoteMySQLTableIdentifier(schema + "." + table)
	if err != nil {
		return false, "", err
	}
	query := "SELECT 1 FROM " + quoted + " LIMIT 1"
	var one int
	err = conn.QueryRowxContext(ctx, query).Scan(&one)
	if err == sql.ErrNoRows {
		return false, query, nil
	}
	return err == nil, query, err
}

// SecondaryIndex is one secondary index of a table: its name, its columns in order, unique or not.
type SecondaryIndex struct {
	Name    string
	Columns []string
	Unique  bool
}

// SecondaryIndexes are the secondary indexes of schema.table (PRIMARY left out), but those named
// in keep. MariaDB and MySQL only (information_schema.STATISTICS): a PostgreSQL table answers none
// (an early return), the S3 destination's delta it serves being MariaDB's.
func SecondaryIndexes(ctx context.Context, conn *sqlx.Conn, schema, table string, keep ...string) ([]SecondaryIndex, string, error) {
	all, q, err := TableIndexes(ctx, conn, schema, table)
	if err != nil {
		return nil, q, err
	}
	var out []SecondaryIndex
	for _, i := range all {
		if i.Name != "PRIMARY" && !slices.Contains(keep, i.Name) {
			out = append(out, i)
		}
	}
	return out, q, nil
}

// IndexQueryer is a connection TableIndexes reads with: *sqlx.DB, *sqlx.Conn or *sqlx.Tx.
type IndexQueryer interface {
	sqlx.QueryerContext
	Rebinder
}

// TableIndexes are every index of schema.table, PRIMARY included, each with its columns in order.
// MariaDB and MySQL only (information_schema.STATISTICS): a PostgreSQL server answers none (an
// early return): its callers are the S3 destination's MariaDB delta and the CDC core's MariaDB
// source (the PK-only check of a denormalized index), which reads none as "no index".
func TableIndexes(ctx context.Context, db IndexQueryer, schema, table string) ([]SecondaryIndex, string, error) {
	if IsPostgresConn(db) {
		return nil, "", nil
	}
	q := "SELECT INDEX_NAME, COLUMN_NAME, NON_UNIQUE FROM information_schema.STATISTICS WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ? ORDER BY INDEX_NAME, SEQ_IN_INDEX"
	rows, err := db.QueryxContext(ctx, q, schema, table)
	if err != nil {
		return nil, q, err
	}
	defer rows.Close()
	var out []SecondaryIndex
	for rows.Next() {
		var name, col string
		var nonUnique int
		if err := rows.Scan(&name, &col, &nonUnique); err != nil {
			return nil, q, err
		}
		if n := len(out); n > 0 && out[n-1].Name == name {
			out[n-1].Columns = append(out[n-1].Columns, col)
			continue
		}
		out = append(out, SecondaryIndex{Name: name, Columns: []string{col}, Unique: nonUnique == 0})
	}
	return out, q, rows.Err()
}

// DropSecondaryIndexes drops idx from schema.table in one ALTER TABLE (nothing when none).
func DropSecondaryIndexes(ctx context.Context, conn *sqlx.Conn, schema, table string, idx []SecondaryIndex) (string, error) {
	return alterIndexes(ctx, conn, schema, table, idx, true)
}

// AddSecondaryIndexes adds idx to schema.table in one ALTER TABLE (nothing when none), those it
// holds already left out.
func AddSecondaryIndexes(ctx context.Context, conn *sqlx.Conn, schema, table string, idx []SecondaryIndex) (string, error) {
	have, q, err := SecondaryIndexes(ctx, conn, schema, table)
	if err != nil {
		return q, err
	}
	var missing []SecondaryIndex
	for _, i := range idx {
		if !slices.ContainsFunc(have, func(h SecondaryIndex) bool { return h.Name == i.Name }) {
			missing = append(missing, i)
		}
	}
	return alterIndexes(ctx, conn, schema, table, missing, false)
}

func alterIndexes(ctx context.Context, conn *sqlx.Conn, schema, table string, idx []SecondaryIndex, drop bool) (string, error) {
	if len(idx) == 0 {
		return "", nil
	}
	quoted, err := QuoteMySQLTableIdentifier(schema + "." + table)
	if err != nil {
		return "", err
	}
	var parts []string
	for _, i := range idx {
		if drop {
			parts = append(parts, "DROP INDEX "+QuoteMySQLIdentifier(i.Name))
			continue
		}
		kind := "ADD INDEX "
		if i.Unique {
			kind = "ADD UNIQUE INDEX "
		}
		parts = append(parts, kind+QuoteMySQLIdentifier(i.Name)+" ("+quoteColumns(i.Columns)+")")
	}
	q := "ALTER TABLE " + quoted + " " + strings.Join(parts, ", ")
	_, err = conn.ExecContext(ctx, q)
	return q, err
}
