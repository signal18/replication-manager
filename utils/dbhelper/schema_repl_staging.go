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
var SessionNoBinlogMixed = []string{"SET SESSION sql_log_bin = 0", "SET SESSION binlog_format = 'MIXED'"}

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
	query += "ENGINE=" + engine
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
	keys := QuoteMySQLIdentifier(stageSchema) + "." + QuoteMySQLIdentifier(keysTable)
	cols := quoteColumns(keyColumns)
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
		"CREATE TABLE IF NOT EXISTS " + keys + " (PRIMARY KEY (" + cols + ")) ENGINE=InnoDB SELECT " + cols + " FROM " + src + " WHERE 0",
		}
		for _, q := range queries {
			if _, err := conn.ExecContext(ctx, q); err != nil {
				return q, err
			}
		}
	}
	// The rows table's lookup by key: every staged checkpoint deletes its keys from it by a join
	// on the key columns. LIKE copies no key from a destination that has none (ColumnStore makes
	// its table from the columns only), and without one each delete reads the whole rows table:
	// the staging slows down as it fills, a large checkpoint never ends. Checked on an existing
	// staging too (made before this key existed).
	var leading int
	if err := conn.GetContext(ctx, &leading, "SELECT COUNT(*) FROM information_schema.STATISTICS WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ? AND SEQ_IN_INDEX = 1 AND COLUMN_NAME = ?", stageSchema, rowsTable, keyColumns[0]); err != nil {
		return strings.Join(queries, "; "), err
	}
	if leading == 0 {
		q := "ALTER TABLE " + rows + " ADD KEY " + QuoteMySQLIdentifier(stagingRowsKey) + " (" + cols + ")"
		var me *mysql.MySQLError
		if _, err := conn.ExecContext(ctx, q); err != nil && !(errors.As(err, &me) && me.Number == 1071) {
			// 1071: a key longer than the engine allows, the staging works without it (slower)
			return q, err
		}
		queries = append(queries, q)
	}
	return strings.Join(queries, "; "), nil
}

// stagingRowsKey: the key CreateStagingTables adds on the key columns of a rows table.
const stagingRowsKey = "replication_manager_key"

// InsertIgnoreKeys adds keys to the keys table schema.table (its key columns, their primary
// key), the ones it holds already left: the staged deletes.
func InsertIgnoreKeys(ctx context.Context, conn *sqlx.Conn, schema, table string, keyColumns []string, keys [][]interface{}) (string, error) {
	if len(keys) == 0 || len(keyColumns) == 0 {
		return "", nil
	}
	quoted, err := QuoteMySQLTableIdentifier(schema + "." + table)
	if err != nil {
		return "", err
	}
	row := "(" + strings.TrimSuffix(strings.Repeat("?,", len(keyColumns)), ",") + ")"
	tuples := make([]string, len(keys))
	var args []interface{}
	for i, k := range keys {
		if len(k) != len(keyColumns) {
			return "", fmt.Errorf("a key of %d values for %d key columns", len(k), len(keyColumns))
		}
		tuples[i] = row
		args = append(args, k...)
	}
	query := "INSERT IGNORE INTO " + quoted + " (" + quoteColumns(keyColumns) + ") VALUES " + strings.Join(tuples, ",")
	_, err = conn.ExecContext(ctx, query, args...)
	return query, err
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

// DropTablesWithPrefix drops every table of schema whose name starts with prefix (the CDC's own
// tables of a target, at a fresh seed), and returns the statements run. The prefix is matched
// literally (its _ and % escaped). PostgreSQL: ErrNoStorageEngine, nothing is sent (no CDC target).
func DropTablesWithPrefix(ctx context.Context, conn sqlx.ExtContext, myver *version.Version, schema, prefix string) ([]string, error) {
	if myver != nil && myver.IsPostgreSQL() {
		return nil, ErrNoStorageEngine
	}
	like := strings.NewReplacer(`\`, `\\`, `_`, `\_`, `%`, `\%`).Replace(prefix) + "%"
	var names []string
	query := "SELECT TABLE_NAME FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_NAME LIKE ?"
	if err := sqlx.SelectContext(ctx, conn, &names, query, schema, like); err != nil {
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
