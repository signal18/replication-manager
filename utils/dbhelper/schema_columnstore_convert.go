// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package dbhelper

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"io"
	"strings"

	"github.com/go-sql-driver/mysql"

	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/utils/version"
)

// Splitdump reload into a ColumnStore cluster (#2010): what the conversion of an InnoDB
// table reads of it on the target (its columns, checks, indexes, foreign keys, partitions,
// options) and the statements that put the generated ColumnStore table in its place.

// TableColumn is a column as information_schema.COLUMNS describes it.
type TableColumn struct {
	Name          string         `json:"name"`
	DataType      string         `json:"dataType"`   // int, varchar, enum...
	ColumnType    string         `json:"columnType"` // int(10) unsigned, enum('a','b')...
	Nullable      bool           `json:"nullable"`
	Default       sql.NullString `json:"-"`     // the literal SQL, 'quoted' for a string, NULL, or an expression()
	Extra         string         `json:"extra"` // auto_increment, on update ..., VIRTUAL GENERATED...
	Charset       sql.NullString `json:"-"`
	Collation     sql.NullString `json:"-"`
	MaxLength     sql.NullInt64  `json:"-"` // CHARACTER_MAXIMUM_LENGTH
	OctetLength   sql.NullInt64  `json:"-"` // CHARACTER_OCTET_LENGTH
	Precision     sql.NullInt64  `json:"-"` // NUMERIC_PRECISION (bit: its width)
	Scale         sql.NullInt64  `json:"-"`
	GenerationExp sql.NullString `json:"-"`
	Comment       string         `json:"comment"`
}

// GetTableColumns returns the columns of schema.table in their order.
func GetTableColumns(db *sqlx.DB, myver *version.Version, schema, table string) ([]TableColumn, string, error) {
	if myver != nil && myver.IsPostgreSQL() {
		return nil, "", ErrNoStorageEngine
	}
	query := "SELECT COLUMN_NAME, DATA_TYPE, COLUMN_TYPE, IS_NULLABLE = 'YES', COLUMN_DEFAULT, EXTRA, CHARACTER_SET_NAME, COLLATION_NAME, " +
		"CHARACTER_MAXIMUM_LENGTH, CHARACTER_OCTET_LENGTH, NUMERIC_PRECISION, NUMERIC_SCALE, GENERATION_EXPRESSION, COALESCE(COLUMN_COMMENT,'') " +
		"FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ? ORDER BY ORDINAL_POSITION"
	rows, err := db.Queryx(query, schema, table)
	if err != nil {
		return nil, query, err
	}
	defer rows.Close()
	var out []TableColumn
	for rows.Next() {
		var c TableColumn
		if err := rows.Scan(&c.Name, &c.DataType, &c.ColumnType, &c.Nullable, &c.Default, &c.Extra, &c.Charset, &c.Collation,
			&c.MaxLength, &c.OctetLength, &c.Precision, &c.Scale, &c.GenerationExp, &c.Comment); err != nil {
			return out, query, err
		}
		out = append(out, c)
	}
	return out, query, rows.Err()
}

// TableCheck is a CHECK constraint, of the table or of one column.
type TableCheck struct {
	Name   string `json:"name"`
	Clause string `json:"clause"`
}

// GetTableChecks returns the CHECK constraints of schema.table.
func GetTableChecks(db *sqlx.DB, myver *version.Version, schema, table string) ([]TableCheck, string, error) {
	if myver != nil && myver.IsPostgreSQL() {
		return nil, "", ErrNoStorageEngine
	}
	query := "SELECT CONSTRAINT_NAME, CHECK_CLAUSE FROM information_schema.CHECK_CONSTRAINTS WHERE CONSTRAINT_SCHEMA = ? AND TABLE_NAME = ? ORDER BY CONSTRAINT_NAME"
	rows, err := db.Queryx(query, schema, table)
	if err != nil {
		return nil, query, err
	}
	defer rows.Close()
	var out []TableCheck
	for rows.Next() {
		var c TableCheck
		if err := rows.Scan(&c.Name, &c.Clause); err != nil {
			return out, query, err
		}
		out = append(out, c)
	}
	return out, query, rows.Err()
}

// GetTableIndexNames returns the names of the indexes of schema.table, PRIMARY included.
func GetTableIndexNames(db *sqlx.DB, myver *version.Version, schema, table string) ([]string, string, error) {
	if myver != nil && myver.IsPostgreSQL() {
		return nil, "", ErrNoStorageEngine
	}
	query := "SELECT DISTINCT INDEX_NAME FROM information_schema.STATISTICS WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ? ORDER BY INDEX_NAME"
	var out []string
	err := db.Select(&out, query, schema, table)
	return out, query, err
}

// TableOptions is a table's engine, what the conversion keeps of its options, and whether it is partitioned.
type TableOptions struct {
	Engine      string
	Charset     string
	Collation   string
	Comment     string
	Partitioned bool
}

// GetTableOptions returns the engine, default charset, collation, comment and partitioning of schema.table.
func GetTableOptions(db *sqlx.DB, myver *version.Version, schema, table string) (TableOptions, string, error) {
	var o TableOptions
	if myver != nil && myver.IsPostgreSQL() {
		return o, "", ErrNoStorageEngine
	}
	query := "SELECT COALESCE(t.ENGINE,''), COALESCE(c.CHARACTER_SET_NAME,''), COALESCE(t.TABLE_COLLATION,''), COALESCE(t.TABLE_COMMENT,''), " +
		"EXISTS (SELECT 1 FROM information_schema.PARTITIONS p WHERE p.TABLE_SCHEMA = ? AND p.TABLE_NAME = ? AND p.PARTITION_NAME IS NOT NULL) " +
		"FROM information_schema.TABLES t LEFT JOIN information_schema.COLLATIONS c ON c.COLLATION_NAME = t.TABLE_COLLATION " +
		"WHERE t.TABLE_SCHEMA = ? AND t.TABLE_NAME = ?"
	// the partitions read with the schema and the name bound, never correlated to t: information_schema
	// then opens this table only, not every table of the schema (a Spider table's status can crash
	// MariaDB 12.3.4, GetTablesByEngine)
	err := db.QueryRowx(query, schema, table, schema, table).Scan(&o.Engine, &o.Charset, &o.Collation, &o.Comment, &o.Partitioned)
	return o, query, err
}

// CreateTableFromDDL runs a CREATE TABLE statement generated by replication-manager (the
// ColumnStore conversion builds it from quoted identifiers and the server's own column
// types and literals: no user input).
func CreateTableFromDDL(ctx context.Context, conn *sqlx.Conn, ddl string) (string, error) {
	if !strings.HasPrefix(ddl, "CREATE TABLE ") {
		return ddl, fmt.Errorf("not a CREATE TABLE statement")
	}
	_, err := conn.ExecContext(ctx, ddl)
	return ddl, err
}

// GetTableForeignKeyNames returns the foreign keys declared on schema.table.
func GetTableForeignKeyNames(db *sqlx.DB, myver *version.Version, schema, table string) ([]string, string, error) {
	if myver != nil && myver.IsPostgreSQL() {
		return nil, "", ErrNoStorageEngine
	}
	query := "SELECT CONSTRAINT_NAME FROM information_schema.REFERENTIAL_CONSTRAINTS WHERE CONSTRAINT_SCHEMA = ? AND TABLE_NAME = ? ORDER BY CONSTRAINT_NAME"
	var out []string
	err := db.Select(&out, query, schema, table)
	return out, query, err
}

// DropTableConn drops schema.table on a pinned connection (its session settings apply:
// FOREIGN_KEY_CHECKS=0 during a restore).
func DropTableConn(ctx context.Context, conn *sqlx.Conn, schema, table string) (string, error) {
	if IsPostgresConn(conn) {
		return pgSimpleTableStatement(ctx, conn, "DROP TABLE", schema, table)
	}
	quoted, err := QuoteMySQLTableIdentifier(schema + "." + table)
	if err != nil {
		return "", err
	}
	query := "DROP TABLE " + quoted
	_, err = conn.ExecContext(ctx, query)
	return query, err
}

// RenameTableConn renames schema.from to schema.to on a pinned connection.
func RenameTableConn(ctx context.Context, conn *sqlx.Conn, schema, from, to string) (string, error) {
	src, err := QuoteMySQLTableIdentifier(schema + "." + from)
	if err != nil {
		return "", err
	}
	dst, err := QuoteMySQLTableIdentifier(schema + "." + to)
	if err != nil {
		return "", err
	}
	query := "RENAME TABLE " + src + " TO " + dst
	_, err = conn.ExecContext(ctx, query)
	return query, err
}

// SetChannelReplicateIgnoreTable sets replicate_ignore_table of one replication channel
// (MariaDB multi-source: the per-connection filter of @@default_master_connection), on a
// pinned connection of db; the channel must be stopped. tables: schema.table, "" clears it.
func SetChannelReplicateIgnoreTable(ctx context.Context, db *sqlx.DB, myver *version.Version, channel string, tables []string) (string, error) {
	if myver != nil && !myver.IsMariaDB() {
		return "", fmt.Errorf("per-channel replicate_ignore_table needs MariaDB")
	}
	conn, err := db.Connx(ctx)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	q1 := "SET @@default_master_connection = " + QuoteMySQLString(channel)
	if _, err := conn.ExecContext(ctx, q1); err != nil {
		return q1, err
	}
	q2 := "SET GLOBAL replicate_ignore_table = " + QuoteMySQLString(strings.Join(tables, ","))
	_, err = conn.ExecContext(ctx, q2)
	return q1 + "; " + q2, err
}

// MergeIgnoreList appends add to a comma-separated replication filter list, once: an
// existing entry (whatever its case) is kept as it is, the order of the list too.
func MergeIgnoreList(current, add string) string {
	var out []string
	seen := false
	for _, e := range strings.Split(current, ",") {
		if e = strings.TrimSpace(e); e == "" {
			continue
		}
		if strings.EqualFold(e, add) {
			seen = true
		}
		out = append(out, e)
	}
	if !seen {
		out = append(out, add)
	}
	return strings.Join(out, ",")
}

// AddChannelReplicateWildIgnoreTable appends pattern to channel's replicate_wild_ignore_table
// (MariaDB multi-source: the channel's own filter, never another channel's), keeping the rules
// already there, once; it returns the list now set. MariaDB only: a PostgreSQL or MySQL server
// is refused with an error, as SetChannelReplicateIgnoreTable. The channel's replication must be
// stopped (a seed's).
func AddChannelReplicateWildIgnoreTable(ctx context.Context, db *sqlx.DB, myver *version.Version, channel, pattern string) (string, string, error) {
	if myver != nil && !myver.IsMariaDB() {
		return "", "", fmt.Errorf("per-channel replicate_wild_ignore_table needs MariaDB")
	}
	conn, err := db.Connx(ctx)
	if err != nil {
		return "", "", err
	}
	defer conn.Close()
	q1 := "SET @@default_master_connection = " + QuoteMySQLString(channel)
	if _, err := conn.ExecContext(ctx, q1); err != nil {
		return "", q1, err
	}
	var current string
	q2 := "SELECT @@GLOBAL.replicate_wild_ignore_table"
	if err := conn.QueryRowxContext(ctx, q2).Scan(&current); err != nil {
		return "", q1 + "; " + q2, err
	}
	merged := MergeIgnoreList(current, pattern)
	if merged == current {
		return merged, q1 + "; " + q2, nil
	}
	q3 := "SET GLOBAL replicate_wild_ignore_table = " + QuoteMySQLString(merged)
	_, err = conn.ExecContext(ctx, q3)
	return merged, q1 + "; " + q2 + "; " + q3, err
}

// DeleteRowsByKeyOrMax is the most keys one DELETE of DeleteRowsByKey names. Its WHERE is an OR
// of one conjunction per key, a tree as deep as the keys: DuckDB's optimizer recurses on it
// (ConstantOrNullSimplification), on the server's connection thread and its thread_stack (292 KB
// by default): an OR of 1000 keys overflowed that stack and killed the server without even its
// "got signal" trace (a test child 03/12, MariaDB 12.3.4 with ha_duckdb; 400 keys passed). The
// bound is the statement's, whatever the caller's batch: more keys are more statements.
const DeleteRowsByKeyOrMax = 100

// DeleteRowsByKey deletes the rows of schema.table whose key columns hold one of keys (a NULL key
// part matched with IS NULL): the deletes of a replication plugin's checkpoint (#2015). One
// statement per DeleteRowsByKeyOrMax keys, on conn (in its transaction when one is open); the
// query returned is the last one sent. MariaDB and MySQL only: a CDC destination is one of them
// (PostgreSQL has no CDC destination).
func DeleteRowsByKey(ctx context.Context, conn *sqlx.Conn, schema, table string, keyColumns []string, keys [][]interface{}) (string, error) {
	if len(keys) == 0 || len(keyColumns) == 0 {
		return "", nil
	}
	quoted, err := QuoteMySQLTableIdentifier(schema + "." + table)
	if err != nil {
		return "", err
	}
	var query string
	for start := 0; start < len(keys); start += DeleteRowsByKeyOrMax {
		end := min(start+DeleteRowsByKeyOrMax, len(keys))
		var ors []string
		var args []interface{}
		for _, k := range keys[start:end] {
			if len(k) != len(keyColumns) {
				return "", fmt.Errorf("a key of %d values for %d key columns", len(k), len(keyColumns))
			}
			parts := make([]string, len(keyColumns))
			for i, c := range keyColumns {
				if k[i] == nil {
					parts[i] = QuoteMySQLIdentifier(c) + " IS NULL"
					continue
				}
				parts[i] = QuoteMySQLIdentifier(c) + " = ?"
				args = append(args, k[i])
			}
			ors = append(ors, "("+strings.Join(parts, " AND ")+")")
		}
		query = "DELETE FROM " + quoted + " WHERE " + strings.Join(ors, " OR ")
		if _, err := conn.ExecContext(ctx, query, args...); err != nil {
			return query, err
		}
	}
	return query, nil
}

// LoadDataLocal loads rows in LOAD DATA's default format (tab-separated, \N for NULL,
// backslash escapes) into schema.table from memory, through the driver's reader handler:
// nothing is written on the server's disk. CHARACTER SET binary: the bytes are the
// source's, in the column's charset already.
func LoadDataLocal(ctx context.Context, conn *sqlx.Conn, schema, table, name string, data []byte) (string, error) {
	return LoadDataLocalPartition(ctx, conn, schema, table, "", name, data)
}

// LoadDataLocalPartition is LoadDataLocal into one partition of schema.table (INTO TABLE ...
// PARTITION (p): a row outside it is refused), the whole table when partition is "". MariaDB and
// MySQL (LOAD DATA LOCAL); PostgreSQL has no LOAD DATA: an error, nothing run.
func LoadDataLocalPartition(ctx context.Context, conn *sqlx.Conn, schema, table, partition, name string, data []byte) (string, error) {
	if IsPostgresConn(conn) {
		return "", fmt.Errorf("LOAD DATA into %s.%s: MariaDB's and MySQL's, not PostgreSQL's", schema, table)
	}
	quoted, err := QuoteMySQLTableIdentifier(schema + "." + table)
	if err != nil {
		return "", err
	}
	into := quoted
	if partition != "" {
		into += " PARTITION (" + QuoteMySQLIdentifier(partition) + ")"
	}
	mysql.RegisterReaderHandler(name, func() io.Reader { return bytes.NewReader(data) })
	defer mysql.DeregisterReaderHandler(name)
	query := "LOAD DATA LOCAL INFILE 'Reader::" + name + "' INTO TABLE " + into + " CHARACTER SET binary"
	_, err = conn.ExecContext(ctx, query)
	return query, err
}

// SetRocksdbLoadCommitRows sets the implicit commits of a MyRocks load on the session of conn:
// rows > 0, rocksdb_commit_in_the_middle on and a commit every rows rows (rocksdb_bulk_load_size),
// so the load never holds its whole transaction in one write batch; rows <= 0, both given back to
// the server's values (SET SESSION ... = DEFAULT: the global value, the session's own before).
// Session only, never the server's (SET GLOBAL). MariaDB and Percona with MyRocks; PostgreSQL has
// no MyRocks: an error, nothing sent.
func SetRocksdbLoadCommitRows(ctx context.Context, conn *sqlx.Conn, rows int) (string, error) {
	if IsPostgresConn(conn) {
		return "", fmt.Errorf("rocksdb_commit_in_the_middle: MyRocks's (MariaDB, Percona), not PostgreSQL's")
	}
	query := "SET SESSION rocksdb_commit_in_the_middle = DEFAULT, rocksdb_bulk_load_size = DEFAULT"
	if rows > 0 {
		query = fmt.Sprintf("SET SESSION rocksdb_commit_in_the_middle = 1, rocksdb_bulk_load_size = %d", rows)
	}
	_, err := conn.ExecContext(ctx, query)
	return query, err
}

// LoadDataLocalWithSeq is LoadDataLocal into an index-mode rows-to-put table (CreateIndexDeltaTables):
// the rows hold the columns cols, the order column SeqColumn is set to seq. MariaDB and MySQL (LOAD
// DATA LOCAL); a PostgreSQL target has no such table (the S3 destination is MariaDB's): an error.
func LoadDataLocalWithSeq(ctx context.Context, conn *sqlx.Conn, schema, table, name string, data []byte, cols []string, seq int64) (string, error) {
	if IsPostgresConn(conn) {
		return "", fmt.Errorf("LOAD DATA: MariaDB's")
	}
	quoted, err := QuoteMySQLTableIdentifier(schema + "." + table)
	if err != nil {
		return "", err
	}
	if len(cols) == 0 {
		return "", fmt.Errorf("%s.%s: no column to load", schema, table)
	}
	mysql.RegisterReaderHandler(name, func() io.Reader { return bytes.NewReader(data) })
	defer mysql.DeregisterReaderHandler(name)
	query := fmt.Sprintf("LOAD DATA LOCAL INFILE 'Reader::%s' INTO TABLE %s CHARACTER SET binary (%s) SET `%s` = %d", name, quoted, quoteColumns(cols), SeqColumn, seq)
	_, err = conn.ExecContext(ctx, query)
	return query, err
}

// SessionWarnings are the warnings and notes of the last statement run on conn (MariaDB and MySQL:
// SHOW WARNINGS, at most limit of them, "Level Code: Message"), so a LOAD DATA LOCAL that turned a
// value into another (a value the column refuses becomes its zero, a warning only) is seen. The
// statement run is returned (F11). PostgreSQL: none, an early return: its COPY and INSERT fail on a
// value the column refuses, they never convert it with a warning.
func SessionWarnings(ctx context.Context, conn *sqlx.Conn, limit int) ([]string, string, error) {
	if IsPostgresConn(conn) {
		return nil, "", nil
	}
	if limit <= 0 {
		limit = 1
	}
	query := fmt.Sprintf("SHOW WARNINGS LIMIT %d", limit)
	rows, err := conn.QueryContext(ctx, query)
	if err != nil {
		return nil, query, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var level, message string
		var code int64
		if err := rows.Scan(&level, &code, &message); err != nil {
			return out, query, err
		}
		out = append(out, fmt.Sprintf("%s %d: %s", level, code, message))
	}
	return out, query, rows.Err()
}

// deleteByKeyJoinMin: from this many keys, DeleteRowsByKeyJoin deletes through a join rather than an
// OR list (whose planning estimates every range on every index: seconds on an Aria table with a
// long key and secondary indexes, dev4-dwh 30/11).
const deleteByKeyJoinMin = 20

// deleteByKeyFallbackBatch: the keys of one OR list when DeleteRowsByKeyJoin has no temporary table
const deleteByKeyFallbackBatch = 500

// DeleteRowsByKeyJoin deletes the rows of schema.table whose key columns equal one of keys, like
// DeleteRowsByKey, through a join with a session temporary table of the keys (InnoDB, keyed on the
// key columns, their types copied from the table, in its schema, dropped at the end, filled by
// InsertKeys under the placeholder limit): one statement for any number of keys, the plan one
// lookup per key, with no per-range estimate, whatever the engine. Fewer than deleteByKeyJoinMin
// keys, or a temporary table the server refuses, go through DeleteRowsByKey. conn is one session:
// the temporary table is its own. MariaDB and MySQL only: a CDC destination is one of them
// (PostgreSQL has no CDC destination).
func DeleteRowsByKeyJoin(ctx context.Context, conn *sqlx.Conn, schema, table string, keyColumns []string, keys [][]interface{}) (string, error) {
	if len(keys) < deleteByKeyJoinMin || len(keyColumns) == 0 {
		return DeleteRowsByKey(ctx, conn, schema, table, keyColumns, keys)
	}
	quoted, err := QuoteMySQLTableIdentifier(schema + "." + table)
	if err != nil {
		return "", err
	}
	cols := quoteColumns(keyColumns)
	// in the table's schema: a session may have no default database
	tmp := QuoteMySQLIdentifier(schema) + ".`replication_manager_delete_keys`"
	// its own primary key: a hardened server refuses a table without one (innodb_force_primary_key,
	// error 1173), and a key part may be NULL (a LEFT JOIN's), which a primary key cannot hold
	create := "CREATE TEMPORARY TABLE " + tmp + " (`replication_manager_seq` BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY, KEY (" + cols + ")) ENGINE=InnoDB SELECT " + cols + " FROM " + quoted + " WHERE 1=0"
	if _, err := conn.ExecContext(ctx, create); err != nil {
		// no temporary table: explicit keys, deleteByKeyFallbackBatch at a time (one OR list of
		// every key took minutes per statement)
		var q string
		for start := 0; start < len(keys); start += deleteByKeyFallbackBatch {
			end := start + deleteByKeyFallbackBatch
			if end > len(keys) {
				end = len(keys)
			}
			if q, err = DeleteRowsByKey(ctx, conn, schema, table, keyColumns, keys[start:end]); err != nil {
				return q, err
			}
		}
		return q, nil
	}
	defer conn.ExecContext(context.Background(), "DROP TEMPORARY TABLE IF EXISTS "+tmp)
	if q, err := InsertKeys(ctx, conn, schema, "replication_manager_delete_keys", keyColumns, keys, false); err != nil {
		return q, err
	}
	return DeleteRowsJoinTable(ctx, conn, schema, table, schema, "replication_manager_delete_keys", keyColumns, true)
}

// DeleteRowsByKeyIn deletes, in one statement, the rows of schema.table whose key columns equal
// one of keys, as one IN list of tuples (`(c1, c2) IN ((?, ?), ...)`; a NULL key part never
// matches): the delete of an engine that deletes row by row through a join or an OR list but takes
// an IN list in one pass (DuckDB: 5000 keys in 0.4 s, where a join with a keys table ran for
// minutes). The caller keeps the list under the server's in_predicate_conversion_threshold, past
// which the IN list becomes a join again. MariaDB and MySQL only (a CDC destination).
func DeleteRowsByKeyIn(ctx context.Context, conn *sqlx.Conn, schema, table string, keyColumns []string, keys [][]interface{}) (string, error) {
	if len(keys) == 0 || len(keyColumns) == 0 {
		return "", nil
	}
	quoted, err := QuoteMySQLTableIdentifier(schema + "." + table)
	if err != nil {
		return "", err
	}
	where, args, err := keysIn(quoted, keyColumns, keys)
	if err != nil {
		return "", err
	}
	query := "DELETE FROM " + quoted + " WHERE " + where
	_, err = conn.ExecContext(ctx, query, args...)
	return query, err
}

// DeleteRowsJoinTable deletes, in one statement, the rows of schema.table whose cols equal a row of
// the keys table keysSchema.keysTable (the same column names): `DELETE t FROM t JOIN k ON t.c = k.c`,
// <=> when nullSafe (a NULL key part matching a NULL). The set-based delete of the CDC apply: a
// checkpoint's keys loaded once in a keyed table, never an IN list on the destination. MariaDB and
// MySQL only (a CDC destination; PostgreSQL has none).
func DeleteRowsJoinTable(ctx context.Context, conn *sqlx.Conn, schema, table, keysSchema, keysTable string, cols []string, nullSafe bool) (string, error) {
	if len(cols) == 0 {
		return "", fmt.Errorf("no key column for the delete of %s.%s", schema, table)
	}
	quoted, err := QuoteMySQLTableIdentifier(schema + "." + table)
	if err != nil {
		return "", err
	}
	keys, err := QuoteMySQLTableIdentifier(keysSchema + "." + keysTable)
	if err != nil {
		return "", err
	}
	op := " = "
	if nullSafe {
		op = " <=> "
	}
	on := make([]string, len(cols))
	for i, c := range cols {
		on[i] = quoted + "." + QuoteMySQLIdentifier(c) + op + "k." + QuoteMySQLIdentifier(c)
	}
	// the target named in full, not by an alias: an alias needs a default database (error 1046)
	query := "DELETE " + quoted + " FROM " + quoted + " JOIN " + keys + " AS k ON " + strings.Join(on, " AND ")
	_, err = conn.ExecContext(ctx, query)
	return query, err
}
