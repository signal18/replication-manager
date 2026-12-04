// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// This file contains table, schema, user, and event management functions.
// It provides utilities for creating/dropping tables, managing users and grants,
// configuring Group Replication, and handling database schema operations.

package dbhelper

import (
	"context"
	"crypto/sha1"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc64"
	"log"
	"sort"
	"strings"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"

	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/utils/version"
)

// Schema and table management functions

// columnRow represents a row from information_schema.COLUMNS
type columnRow struct {
	TableSchema      string
	TableName        string
	OrdinalPosition  int
	ColumnName       string
	ColumnType       string
	IsNullable       string
	ColumnDefault    sql.NullString
	Extra            string
	CharacterSetName sql.NullString
	CollationName    sql.NullString
}

// indexRow represents a row from information_schema.STATISTICS
type indexRow struct {
	TableSchema string
	TableName   string
	IndexName   string
	NonUnique   int
	IndexType   string
	SeqInIndex  int
	ColumnName  string
	SubPart     sql.NullInt64
}

type schemaExecutor interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryxContext(ctx context.Context, query string, args ...any) (*sqlx.Rows, error)
}

// Short timeout to avoid long metadata lock waits during scans.
const defaultSchemaScanTimeout = 5 * time.Second

// Event checksum pages and snapshots have independent hard bounds:
// GetEventChecksums follows pages until it reaches the end or detects that the
// complete catalog exceeds the snapshot maximum.
const (
	DefaultEventChecksumPageSize  = 1000
	MaxEventChecksumPageSize      = 10000
	DefaultEventChecksumMaxEvents = 10000
	MaxEventChecksumMaxEvents     = 10000
)

// SetEventStatus enables (status 1) or disables on the replicas (status 3) a database event:
// DISABLE ON SLAVE, DISABLE ON REPLICA on MySQL/Percona from 8.2 (8.0 knows only the SLAVE
// form, 8.4 takes both and deprecates it). The definer's user and host are quoted, not restricted: a host is
// often '%' or an address. PostgreSQL has no events: ev always comes from GetEventStatus,
// which reads none there, so the version only chooses the keyword.
func SetEventStatus(db *sqlx.DB, ev Event, status int64, myver *version.Version) (string, error) {
	definer := strings.Split(ev.Definer, "@")
	if len(definer) != 2 || definer[0] == "" || definer[1] == "" {
		return "", errors.New("Incorrect definer format")
	}
	if err := ValidateIdentifier(ev.Db); err != nil {
		return "", fmt.Errorf("invalid database name: %w", err)
	}
	if err := ValidateIdentifier(ev.Name); err != nil {
		return "", fmt.Errorf("invalid event name: %w", err)
	}

	stmt := fmt.Sprintf("ALTER /*replication-manager*/ DEFINER=%s@%s EVENT %s.%s",
		QuoteMySQLIdentifier(definer[0]),
		QuoteMySQLIdentifier(definer[1]),
		QuoteMySQLIdentifier(ev.Db),
		QuoteMySQLIdentifier(ev.Name))

	switch {
	case status != 3:
		stmt += " ENABLE"
	case myver != nil && myver.IsMySQLOrPercona() && myver.GreaterEqual("8.2.0"):
		stmt += " DISABLE ON REPLICA"
	default:
		stmt += " DISABLE ON SLAVE"
	}

	_, err := db.Exec(stmt)
	return stmt, err
}

// GetTableChecksumResult retrieves table checksum results
func GetTableChecksumResult(db *sqlx.DB) (map[uint64]Chunk, string, error) {
	vars := make(map[uint64]Chunk)
	query := "SELECT /*replication-manager*/ chunkId , chunkRangeCondition, chunkChecksum FROM replication_manager_schema.table_checksum"
	rows, err := db.Queryx(query)
	if err != nil {
		return vars, query, err
	}
	defer rows.Close()
	for rows.Next() {
		var v Chunk
		err = rows.Scan(&v.ChunkId, &v.ChunkRangeCondition, &v.ChunkCheckSum)
		if err != nil {
			return vars, query, err
		}
		vars[v.ChunkId] = v
	}
	return vars, query, nil
}

// GetTables retrieves all tables from all schemas (excluding system schemas)
// timeout is specified in seconds. If <= 0, defaultSchemaScanTimeout is used.
func GetTables(db *sqlx.DB, myver *version.Version, getColumns, getIndexes bool, timeoutSeconds int) (map[string]*Table, []Table, string, error) {
	var logBuilder strings.Builder

	crc64Table := crc64.MakeTable(0xC96C5795D7870F42)

	// Convert timeout from seconds to time.Duration, fallback to default if invalid
	timeout := defaultSchemaScanTimeout
	if timeoutSeconds > 0 {
		timeout = time.Duration(timeoutSeconds) * time.Second
	}

	connCtx, connCancel := scanContext(timeout)
	conn, err := db.Connx(connCtx)
	connCancel()
	if err != nil {
		return nil, nil, logBuilder.String(), err
	}
	defer conn.Close()

	// Disable information_schema stats expiry to reduce stale size data.
	appendLog(&logBuilder, applyInformationSchemaStatsExpiry(conn, myver, timeout))

	// Bulk information_schema scans reduce round trips and metadata lock pressure.
	tables, qlog, err := getAllTables(conn, myver, timeout)
	appendLog(&logBuilder, qlog)
	if err != nil {
		return nil, nil, logBuilder.String(), err
	}

	tablemap := make(map[string]*Table, len(tables))
	for i := range tables {
		t := &tables[i]
		key := t.TableSchema + "." + t.TableName
		tablemap[key] = t
	}

	qlog, err = loadAllColumns(conn, myver, tablemap, timeout)
	appendLog(&logBuilder, qlog)
	if err != nil {
		return tablemap, tables, logBuilder.String(), err
	}

	qlog, err = loadAllIndexes(conn, myver, tablemap, timeout)
	appendLog(&logBuilder, qlog)
	if err != nil {
		return tablemap, tables, logBuilder.String(), err
	}

	for i := range tables {
		t := &tables[i]
		t.HashColumns(crc64Table)
		t.HashIndexes(crc64Table)
		t.HashTableCrc(crc64Table)
	}

	// ── Graph links ──────────────────────────────────────────────────────
	// Runs after hashing so TableIndexMap is fully built on every table.
	// loadFKLinks issues one SQL query; loadColumnMatchLinks works in-memory from the loaded tablemap.

	qlog, err = loadFKLinks(conn, myver, tablemap, timeout)
	appendLog(&logBuilder, qlog)
	if err != nil {
		// Non-fatal: log and continue; graph edges will be absent.
		logBuilder.WriteString(fmt.Sprintf(" -- loadFKLinks error: %v", err))
	}
	qlog, err = loadColumnMatchLinks(conn, myver, tablemap, timeout)
	appendLog(&logBuilder, qlog)
	if err != nil {
		logBuilder.WriteString(fmt.Sprintf(" -- loadColumnMatchLinks error: %v", err))
	}
	computeSizeWeights(tables)
	// ── end graph links

	if !getColumns {
		for i := range tables {
			t := &tables[i]
			t.TableColumns = nil
			t.TableColumnMap = nil
			t.TableColumnsCrc64 = 0
		}
	}

	if !getIndexes {
		for i := range tables {
			t := &tables[i]
			t.TableIndexes = nil
			t.TableIndexMap = nil
			t.TableIndexesCrc64 = 0
		}
	}

	return tablemap, tables, logBuilder.String(), nil
}

func appendLog(builder *strings.Builder, query string) {
	if query == "" {
		return
	}
	if builder.Len() > 0 {
		builder.WriteByte('\n')
	}
	builder.WriteString(query)
}

func scanContext(timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout <= 0 {
		return context.Background(), func() {}
	}
	return context.WithTimeout(context.Background(), timeout)
}

func applyInformationSchemaStatsExpiry(ext schemaExecutor, myver *version.Version, timeout time.Duration) string {
	if myver.IsPostgreSQL() {
		return ""
	}
	if myver.IsMariaDB() {
		return ""
	}

	query := "SET SESSION information_schema_stats_expiry = 0"
	ctx, cancel := scanContext(timeout)
	defer cancel()
	if _, err := ext.ExecContext(ctx, query); err != nil {
		log.Printf("schema scan: %s failed: %v", query, err)
		return fmt.Sprintf("%s -- failed: %v", query, err)
	}
	return query
}

func getAllTables(ext schemaExecutor, myver *version.Version, timeout time.Duration) ([]Table, string, error) {
	query := tablesQueryAll(myver)
	reads := []schemaRead{{query: query}}
	var spiders []Table
	if !myver.IsPostgreSQL() {
		// a Spider table is never asked its statistics (schema_spider_safe.go): the tables listed
		// from their definitions first; with a Spider table on the server, the statistics read per
		// named non-Spider table, the Spider tables kept with what their definition says
		list, q, err := listTablesByDefinition(ext, timeout)
		if err != nil {
			return nil, q, errors.New("could not get table list: " + err.Error())
		}
		if r, sp := statsReadsAvoidingSpider(list, tablesQueryOne()); r != nil {
			reads, spiders = r, sp
			query = q + "; " + tablesQueryOne() + " (per table, " + fmt.Sprint(len(r)) + " tables, " + fmt.Sprint(len(sp)) + " Spider tables not asked)"
		}
	}
	var tables []Table
	for _, rd := range reads {
		ctx, cancel := scanContext(timeout)
		rows, err := ext.QueryxContext(ctx, rd.query, rd.args...)
		if err != nil {
			cancel()
			return nil, query, errors.New("could not get table list: " + err.Error())
		}
		for rows.Next() {
			var t Table
			if err := rows.Scan(
				&t.TableSchema,
				&t.TableName,
				&t.Engine,
				&t.TableType,
				&t.RowFormat,
				&t.TableCollation,
				&t.CreateOptions,
				&t.TableComment,
				&t.AutoIncrement,
				&t.TableRows,
				&t.DataLength,
				&t.IndexLength,
				&t.DataFree,
				&t.AvgRowLength,
			); err != nil {
				rows.Close()
				cancel()
				return nil, query, err
			}
			tables = append(tables, t)
		}
		err = rows.Err()
		rows.Close()
		cancel()
		if err != nil {
			return nil, query, fmt.Errorf("error iterating table rows: %w", err)
		}
	}
	tables = append(tables, spiders...)
	sort.SliceStable(tables, func(i, j int) bool {
		if tables[i].TableSchema != tables[j].TableSchema {
			return tables[i].TableSchema < tables[j].TableSchema
		}
		return tables[i].TableName < tables[j].TableName
	})
	return tables, query, nil
}

// schemaRead is one information_schema read of the schema scan, with its arguments.
type schemaRead struct {
	query string
	args  []any
}

// listTablesByDefinition lists the base tables of the user schemas with what their definition
// says only (schema, name, engine, type: information_schema opens no table for these).
func listTablesByDefinition(ext schemaExecutor, timeout time.Duration) ([]Table, string, error) {
	query := `SELECT table_schema, table_name, COALESCE(engine, ''), table_type
		FROM information_schema.TABLES
		WHERE table_schema NOT IN ('information_schema','mysql','performance_schema','sys')
		AND table_schema NOT LIKE '#%' AND table_type = 'BASE TABLE'`
	ctx, cancel := scanContext(timeout)
	defer cancel()
	rows, err := ext.QueryxContext(ctx, query)
	if err != nil {
		return nil, query, err
	}
	defer rows.Close()
	var out []Table
	for rows.Next() {
		var t Table
		if err := rows.Scan(&t.TableSchema, &t.TableName, &t.Engine, &t.TableType); err != nil {
			return nil, query, err
		}
		out = append(out, t)
	}
	return out, query, rows.Err()
}

// statsReadsAvoidingSpider: nil when no table of list is Spider (one read of every table's
// statistics opens none); else one read of oneQuery (its schema and name bound) per non-Spider
// table, and the Spider tables as listed (never asked their statistics: their rows and sizes are
// their backing tables', listed apart).
func statsReadsAvoidingSpider(list []Table, oneQuery string) ([]schemaRead, []Table) {
	var spiders []Table
	for _, t := range list {
		if isSpiderEngine(t.Engine) {
			spiders = append(spiders, t)
		}
	}
	if len(spiders) == 0 {
		return nil, nil
	}
	reads := []schemaRead{}
	for _, t := range list {
		if !isSpiderEngine(t.Engine) {
			reads = append(reads, schemaRead{query: oneQuery, args: []any{t.TableSchema, t.TableName}})
		}
	}
	return reads, spiders
}

// tablesQueryOne is tablesQueryAll's MariaDB/MySQL read for one named table.
func tablesQueryOne() string {
	return tablesColumnsMySQL + ` WHERE table_schema = ? AND table_name = ?`
}

const tablesColumnsMySQL = `SELECT table_schema, table_name, engine, table_type,
		COALESCE(row_format, ''), COALESCE(table_collation, ''), COALESCE(create_options, ''),
		COALESCE(table_comment, ''), COALESCE(auto_increment, 0),
		table_rows, data_length, index_length,
		COALESCE(data_free, 0), COALESCE(avg_row_length, 0)
		FROM information_schema.TABLES`

func tablesQueryAll(myver *version.Version) string {
	if myver.IsPostgreSQL() {
		// pg_class statistics: the planner's row estimate and the on-disk sizes (heap + toast
		// for the data, every index for the indexes); every user schema of the database
		return `SELECT n.nspname AS table_schema, c.relname AS table_name, 'heap' AS engine, 'BASE TABLE' AS table_type,
			'' AS row_format, '' AS table_collation, '' AS create_options,
			COALESCE(obj_description(c.oid, 'pg_class'), '') AS table_comment,
			0::bigint AS auto_increment, GREATEST(c.reltuples, 0)::bigint AS table_rows,
			pg_table_size(c.oid)::bigint AS data_length, pg_indexes_size(c.oid)::bigint AS index_length,
			0::bigint AS data_free,
			CASE WHEN c.reltuples > 0 THEN (pg_table_size(c.oid) / c.reltuples)::bigint ELSE 0 END AS avg_row_length
			FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE c.relkind IN ('r', 'p') AND n.nspname NOT IN ('pg_catalog', 'information_schema')
			AND n.nspname NOT LIKE 'pg_toast%' AND n.nspname NOT LIKE 'pg_temp%'
			ORDER BY n.nspname, c.relname`
	}
	return tablesColumnsMySQL + `
		WHERE table_schema NOT IN ('information_schema','mysql','performance_schema','sys')
		AND table_schema NOT LIKE '#%' AND table_type = 'BASE TABLE'
		ORDER BY table_schema, table_name`
}

func loadAllColumns(ext schemaExecutor, myver *version.Version, tablemap map[string]*Table, timeout time.Duration) (string, error) {
	query := columnDefQueryAll(myver)
	if query == "" {
		return "", nil
	}

	ctx, cancel := scanContext(timeout)
	defer cancel()

	rows, err := ext.QueryxContext(ctx, query)
	if err != nil {
		return query, err
	}
	defer rows.Close()

	for rows.Next() {
		var r columnRow
		if err := rows.Scan(
			&r.TableSchema,
			&r.TableName,
			&r.OrdinalPosition,
			&r.ColumnName,
			&r.ColumnType,
			&r.IsNullable,
			&r.ColumnDefault,
			&r.Extra,
			&r.CharacterSetName,
			&r.CollationName,
		); err != nil {
			return query, err
		}

		key := r.TableSchema + "." + r.TableName
		t, ok := tablemap[key]
		if !ok {
			continue
		}

		col := Column{
			Name:     r.ColumnName,
			Type:     strings.ToLower(r.ColumnType),
			Nullable: r.IsNullable == "YES",
			Extra:    normalizeExtraStr(r.Extra),
		}

		if r.ColumnDefault.Valid {
			col.Default = normalizeDefaultStr(r.ColumnDefault.String)
		}

		if r.CharacterSetName.Valid {
			col.Charset = &r.CharacterSetName.String
		}
		if r.CollationName.Valid {
			col.Collation = &r.CollationName.String
		}

		t.TableColumns = append(t.TableColumns, col)
	}
	if err := rows.Err(); err != nil {
		return query, fmt.Errorf("error iterating column rows: %w", err)
	}

	return query, nil
}

func columnDefQueryAll(myver *version.Version) string {
	if myver.IsPostgreSQL() {
		return `SELECT table_schema, table_name, ordinal_position, column_name, udt_name AS column_type,
			is_nullable, column_default, '' AS extra, '' AS character_set_name, '' AS collation_name
			FROM information_schema.columns WHERE table_schema = 'public'
			ORDER BY table_schema, table_name, ordinal_position`
	}
	return `SELECT table_schema, table_name, ordinal_position, column_name, column_type,
		is_nullable, column_default, extra, character_set_name, collation_name
		FROM information_schema.COLUMNS
		WHERE table_schema NOT IN ('information_schema','mysql','performance_schema','sys')
		AND table_schema NOT LIKE '#%'
		ORDER BY table_schema, table_name, ordinal_position`
}

func loadAllIndexes(ext schemaExecutor, myver *version.Version, tablemap map[string]*Table, timeout time.Duration) (string, error) {
	query := indexDefQueryAll(myver)
	if query == "" {
		return "", nil
	}
	// STATISTICS asks each table its statistics (cardinality): with a Spider table on the server,
	// read per named non-Spider table, the Spider tables' indexes not read (schema_spider_safe.go)
	list := make([]Table, 0, len(tablemap))
	for _, t := range tablemap {
		list = append(list, *t)
	}
	sort.Slice(list, func(i, j int) bool {
		return list[i].TableSchema+"."+list[i].TableName < list[j].TableSchema+"."+list[j].TableName
	})
	reads := []schemaRead{{query: query}}
	if r, sp := statsReadsAvoidingSpider(list, indexDefQueryOne); r != nil {
		reads = r
		query = indexDefQueryOne + " (per table, " + fmt.Sprint(len(r)) + " tables, " + fmt.Sprint(len(sp)) + " Spider tables not asked)"
	}

	// Per-table index name map avoids O(n^2) scans when assembling indexes.
	indexPositions := make(map[string]map[string]int)

	for _, rd := range reads {
		if err := loadIndexRows(ext, rd, tablemap, indexPositions, timeout); err != nil {
			return query, err
		}
	}
	return query, nil
}

// indexDefQueryOne is indexDefQueryAll for one named table.
const indexDefQueryOne = `SELECT table_schema, table_name, index_name, non_unique, index_type, seq_in_index,
		column_name, sub_part
		FROM information_schema.STATISTICS
		WHERE table_schema = ? AND table_name = ?
		ORDER BY index_name, seq_in_index`

// loadIndexRows reads one STATISTICS read into the tables' indexes.
func loadIndexRows(ext schemaExecutor, rd schemaRead, tablemap map[string]*Table, indexPositions map[string]map[string]int, timeout time.Duration) error {
	ctx, cancel := scanContext(timeout)
	defer cancel()

	rows, err := ext.QueryxContext(ctx, rd.query, rd.args...)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		var r indexRow
		if err := rows.Scan(
			&r.TableSchema,
			&r.TableName,
			&r.IndexName,
			&r.NonUnique,
			&r.IndexType,
			&r.SeqInIndex,
			&r.ColumnName,
			&r.SubPart,
		); err != nil {
			return err
		}

		key := r.TableSchema + "." + r.TableName
		t, ok := tablemap[key]
		if !ok {
			continue
		}

		idxMap, ok := indexPositions[key]
		if !ok {
			idxMap = make(map[string]int)
			indexPositions[key] = idxMap
		}

		idxPos, ok := idxMap[r.IndexName]
		if !ok {
			t.TableIndexes = append(t.TableIndexes, Index{
				Name:   r.IndexName,
				Unique: r.NonUnique == 0,
				Type:   strings.ToUpper(r.IndexType),
			})
			idxPos = len(t.TableIndexes) - 1
			idxMap[r.IndexName] = idxPos
		}

		idx := &t.TableIndexes[idxPos]
		col := IndexColumn{Name: r.ColumnName}
		if r.SubPart.Valid {
			p := uint16(r.SubPart.Int64)
			col.Prefix = &p
		}
		idx.Columns = append(idx.Columns, col)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("error iterating index rows: %w", err)
	}

	return nil
}

func indexDefQueryAll(myver *version.Version) string {
	if myver.IsPostgreSQL() {
		return ""
	}
	return `SELECT table_schema, table_name, index_name, non_unique, index_type, seq_in_index,
		column_name, sub_part
		FROM information_schema.STATISTICS
		WHERE table_schema NOT IN ('information_schema','mysql','performance_schema','sys')
		AND table_schema NOT LIKE '#%'
		ORDER BY table_schema, table_name, index_name, seq_in_index`
}

func ddlQuery(myver *version.Version, schema, table string) string {
	if myver.IsPostgreSQL() {
		return ""
	}
	return fmt.Sprintf("SHOW CREATE TABLE `%s`.`%s`", schema, table)
}

// LoadDDLForDiff returns the raw DDL for optional debug/diff paths.
func LoadDDLForDiff(ctx context.Context, db *sqlx.DB, myver *version.Version, schema, table string) (string, string, error) {
	query := ddlQuery(myver, schema, table)
	if query == "" {
		return "", "", nil
	}

	var tbl string
	var ddl string
	if err := db.QueryRowxContext(ctx, query).Scan(&tbl, &ddl); err != nil {
		return "", query, err
	}

	return ddl, query, nil
}

func normalizeDefaultStr(def string) *string {
	def = strings.TrimSpace(def)
	if strings.EqualFold(def, "NULL") {
		return nil
	}
	return &def
}

func normalizeExtraStr(e string) string {
	return strings.ToLower(strings.TrimSpace(e))
}

// AnalyzeTable performs table analysis
// postgresAnalyzeQuery builds ANALYZE "schema"."table" from a schema.table name, each
// part quoted as a PostgreSQL identifier.
func postgresAnalyzeQuery(table string) (string, error) {
	parts := strings.Split(table, ".")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", fmt.Errorf("invalid table name %q, schema.table expected", table)
	}
	for _, part := range parts {
		if strings.ContainsAny(part, "\x00") {
			return "", fmt.Errorf("invalid table name %q", table)
		}
	}
	quote := func(id string) string { return `"` + strings.ReplaceAll(id, `"`, `""`) + `"` }
	return "ANALYZE " + quote(parts[0]) + "." + quote(parts[1]), nil
}

func AnalyzeTable(db *sqlx.DB, myver *version.Version, table string, nobinlog, persistent bool, columns string, indexes string) (string, error) {
	if myver.IsPostgreSQL() {
		// ANALYZE schema.table: statistics for the planner, no lock that blocks reads or writes
		query, err := postgresAnalyzeQuery(table)
		if err != nil {
			return "", err
		}
		_, err = db.Exec(query)
		return query, err
	}
	quotedTable, err := QuoteMySQLTableIdentifier(table)
	if err != nil {
		return "", err
	}

	query := "ANALYZE "
	if nobinlog {
		query += "LOCAL "
	}
	query += "TABLE " + quotedTable

	if myver.Greater("10.4.0") && myver.IsMariaDB() && persistent {
		columnsTrimmed := strings.TrimSpace(columns)
		indexesTrimmed := strings.TrimSpace(indexes)
		if strings.EqualFold(columnsTrimmed, "ALL") {
			query += " PERSISTENT FOR ALL"
		} else {
			// MariaDB 10.4+ requires both COLUMNS and INDEXES for named PERSISTENT FOR.
			if columnsTrimmed == "" && indexesTrimmed == "" {
				return "", errors.New("persistent requires columns and indexes")
			}
			if columnsTrimmed == "" || indexesTrimmed == "" {
				return "", errors.New("persistent requires both columns and indexes")
			}
			if err := validateIdentifierList(columnsTrimmed, true, "column"); err != nil {
				return "", err
			}
			if err := validateIdentifierList(indexesTrimmed, false, "index"); err != nil {
				return "", err
			}
			quotedColumns, err := quoteIdentifierList(columnsTrimmed)
			if err != nil {
				return "", err
			}
			quotedIndexes, err := quoteIdentifierList(indexesTrimmed)
			if err != nil {
				return "", err
			}
			query += " PERSISTENT FOR COLUMNS (" + quotedColumns + ") INDEXES (" + quotedIndexes + ")"
		}
	}

	_, err = db.Exec(query)
	if err != nil {
		log.Println("ERROR: Could not analyze table", err)
	}
	return query, err
}

// SetUserPassword changes a user's password
func SetUserPassword(db *sqlx.DB, myver *version.Version, user_host string, user_name string, new_password string) (string, error) {
	// Validate user and host before using
	if err := ValidateIdentifier(user_name); err != nil {
		return "", fmt.Errorf("invalid username: %w", err)
	}

	// ALTER USER takes no bound parameter on MariaDB/MySQL (Error 1064 near '?', #1871):
	// the password is a quoted literal; the returned query masks it for the SQL log.
	// On MariaDB the hash is sent, never the password (#2024, execAccountStatement).
	prefix := fmt.Sprintf("ALTER USER %s@%s", QuoteMySQLIdentifier(user_name), QuoteMySQLIdentifier(user_host))
	logged := prefix + " IDENTIFIED BY '*****'"
	return logged, execAccountStatement(db, myver, prefix, new_password)
}

// passwordHashNative: the mysql_native_password hash of a password, the form MariaDB
// stores and takes in IDENTIFIED BY PASSWORD ('*' + upper hex SHA1(SHA1(password)))
func passwordHashNative(password string) string {
	first := sha1.Sum([]byte(password))
	second := sha1.Sum(first[:])
	return "*" + strings.ToUpper(hex.EncodeToString(second[:]))
}

// errOptionPreventsStatement: MariaDB refuses IDENTIFIED BY PASSWORD 'hash' when
// strict_password_validation is on with a password validation plugin loaded (1290)
func errOptionPreventsStatement(err error) bool {
	var me *mysqldriver.MySQLError
	return errors.As(err, &me) && me.Number == 1290
}

// execAccountStatement runs CREATE USER / ALTER USER prefix with the password (#2024):
// MariaDB writes an account statement verbatim to the binary log, so it gets the hash
// (IDENTIFIED BY PASSWORD '*...') and the password never reaches a binlog, a relay log,
// a backup or a replica's error; a server whose strict password validation refuses a
// hash (1290) gets the password, as before. MySQL and Percona rewrite password
// statements in their binary log themselves (IDENTIFIED WITH plugin AS 'hash'): they
// get the password, their default authentication plugin decides the hash.
func execAccountStatement(db *sqlx.DB, myver *version.Version, prefix, password string) error {
	return execAccountStatementContext(context.Background(), db, myver, prefix, password)
}

// execAccountStatementContext is execAccountStatement on any executor: a pool, or the one
// connection a session setting (sql_log_bin) applies to.
func execAccountStatementContext(ctx context.Context, ex sqlx.ExecerContext, myver *version.Version, prefix, password string) error {
	clear := prefix + " IDENTIFIED BY " + QuoteMySQLString(password)
	if myver == nil || !myver.IsMariaDB() {
		_, err := ex.ExecContext(ctx, clear)
		return err
	}
	_, err := ex.ExecContext(ctx, prefix+" IDENTIFIED BY PASSWORD "+QuoteMySQLString(passwordHashNative(password)))
	if errOptionPreventsStatement(err) {
		_, err = ex.ExecContext(ctx, clear)
	}
	return err
}

// CreateReplicationUser creates the replication account on one server, without writing it to
// the server's binary log (#2360). Every node gets its own copy, so any of them can become the
// primary after a failover, and the account is no transaction that replicates (no errant GTID
// on a replica). conn must be a connection of its own: the session setting applies to it.
//
//   - MariaDB, MySQL, Percona: SET SESSION sql_log_bin=0, CREATE USER IF NOT EXISTS (MariaDB
//     10.1.3+, MySQL 5.7+), GRANT REPLICATION SLAVE ON *.* (the alias of REPLICATION REPLICA
//     on MariaDB 10.5+ and MySQL 8.0.22+), then sql_log_bin back to 1. An existing account
//     keeps its password and gets the grant if it lacked it.
//   - PostgreSQL: CREATE ROLE ... WITH REPLICATION LOGIN PASSWORD when the role does not exist,
//     ALTER ROLE ... WITH REPLICATION when it does (its password unchanged). There is no binary
//     log, and host is not used: pg_hba stays with the provisioning.
//
// The returned statements are the LOGGED ones: the password is masked.
func CreateReplicationUser(ctx context.Context, conn *sqlx.Conn, myver *version.Version, host, user, password string) (string, error) {
	if err := ValidateIdentifier(user); err != nil {
		return "", fmt.Errorf("invalid username: %w", err)
	}
	if myver != nil && myver.IsPostgreSQL() {
		var exists bool
		query := "SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = $1)"
		if err := conn.QueryRowxContext(ctx, query, user).Scan(&exists); err != nil {
			return query, err
		}
		if exists {
			query = "ALTER ROLE " + QuotePostgresIdentifier(user) + " WITH REPLICATION"
			_, err := conn.ExecContext(ctx, query)
			return query, err
		}
		query = "CREATE ROLE " + QuotePostgresIdentifier(user) + " WITH REPLICATION LOGIN PASSWORD "
		_, err := conn.ExecContext(ctx, query+QuotePostgresLiteral(password))
		return query + "'*****'", err
	}
	if err := validateDBHost(host); err != nil {
		return "", fmt.Errorf("invalid host: %w", err)
	}
	logs := "SET SESSION sql_log_bin=0"
	if _, err := conn.ExecContext(ctx, logs); err != nil {
		return logs, err
	}
	// back to logging for whoever uses the connection next; a failure here is the caller's
	// to see (it closes the connection)
	defer conn.ExecContext(context.Background(), "SET SESSION sql_log_bin=1")
	account := QuoteMySQLIdentifier(user) + "@" + QuoteMySQLIdentifier(host)
	prefix := "CREATE USER IF NOT EXISTS " + account
	logs += "; " + prefix + " IDENTIFIED BY '*****'"
	if err := execAccountStatementContext(ctx, conn, myver, prefix, password); err != nil {
		return logs, err
	}
	grant := "GRANT REPLICATION SLAVE ON *.* TO " + account
	logs += "; " + grant
	_, err := conn.ExecContext(ctx, grant)
	return logs, err
}

// validateDBHost validates a MySQL host string.
// MySQL hosts may contain letters, digits, dots, hyphens, colons (IPv6), and '%'.
// Backtick and NUL are disallowed to prevent identifier injection.
func validateDBHost(host string) error {
	if host == "" {
		return fmt.Errorf("host cannot be empty")
	}
	for _, c := range host {
		if c == '`' || c == 0 {
			return fmt.Errorf("invalid host: contains disallowed character")
		}
	}
	return nil
}

// LockDBUser locks a database account so it cannot be used to log in.
// Uses ALTER USER ... ACCOUNT LOCK (MariaDB 10.4+ / MySQL 5.7.6+).
func LockDBUser(db *sqlx.DB, user, host string) (string, error) {
	if err := ValidateIdentifier(user); err != nil {
		return "", fmt.Errorf("invalid username: %w", err)
	}
	if err := validateDBHost(host); err != nil {
		return "", fmt.Errorf("invalid host: %w", err)
	}
	query := fmt.Sprintf("ALTER USER %s@%s ACCOUNT LOCK",
		QuoteMySQLIdentifier(user),
		QuoteMySQLIdentifier(host))
	_, err := db.Exec(query)
	return query, err
}

// DropDBUser removes a database account.
// Uses DROP USER IF EXISTS to be idempotent.
// user may be empty string (anonymous accounts have user=”).
func DropDBUser(db *sqlx.DB, user, host string) (string, error) {
	if user != "" {
		if err := ValidateIdentifier(user); err != nil {
			return "", fmt.Errorf("invalid username: %w", err)
		}
	}
	if err := validateDBHost(host); err != nil {
		return "", fmt.Errorf("invalid host: %w", err)
	}
	query := fmt.Sprintf("DROP USER IF EXISTS %s@%s",
		QuoteMySQLIdentifier(user),
		QuoteMySQLIdentifier(host))
	_, err := db.Exec(query)
	return query, err
}

// RenameUserPassword renames a user
func RenameUserPassword(db *sqlx.DB, myver *version.Version, user_host string, old_user_name string, new_password string, new_user_name string) (string, error) {
	// Validate usernames
	if err := ValidateIdentifier(old_user_name); err != nil {
		return "", fmt.Errorf("invalid old username: %w", err)
	}
	if err := ValidateIdentifier(new_user_name); err != nil {
		return "", fmt.Errorf("invalid new username: %w", err)
	}

	query := fmt.Sprintf("RENAME USER %s@%s TO %s@%s",
		QuoteMySQLIdentifier(old_user_name),
		QuoteMySQLIdentifier(user_host),
		QuoteMySQLIdentifier(new_user_name),
		QuoteMySQLIdentifier(user_host))

	_, err := db.Exec(query)
	if err != nil {
		return query, err
	}
	return query, nil
}

// SetUserGrants grants privileges to a user
func SetUserGrants(ctx context.Context, conn *sqlx.Conn, myver *version.Version, user_host string, user_name string, grants ...string) (string, error) {
	// Validate user and host
	if err := ValidateIdentifier(user_name); err != nil {
		return "", fmt.Errorf("invalid username: %w", err)
	}

	var query string
	for _, grant := range grants {
		// GRANT syntax doesn't support parameterization, but we validate identifiers
		query = fmt.Sprintf("GRANT %s TO %s@%s",
			grant, // Grant strings are controlled by application
			QuoteMySQLIdentifier(user_name),
			QuoteMySQLIdentifier(user_host))

		_, err := conn.ExecContext(ctx, query)
		if err != nil {
			return query, err
		}
	}
	return query, nil
}

// Additional functions extracted from backup - some contain SQL injection risks marked with TODO

// GetUsers retrieves all users from the database.
// The Plugin field is populated on MySQL 5.7.6+ and all MariaDB versions.
// It is left empty for PostgreSQL and pre-5.7.6 MySQL.
func GetUsers(db *sqlx.DB, myver *version.Version) (map[string]*Grant, string, error) {
	vars := make(map[string]*Grant)
	// account_locked column availability:
	//   MySQL/Percona  >= 5.7.6   (introduced with ALTER USER ... ACCOUNT LOCK)
	//   MariaDB        >= 10.4.2  (introduced in MDEV-7397)
	//   Older versions / PostgreSQL: use literal 'N' as placeholder
	query := "SELECT user, host, password, CONV(LEFT(MD5(concat(user,host)), 16), 16, 10), '' as plugin, 'N' as account_locked FROM mysql.user where host<>'localhost'"
	if myver.IsPostgreSQL() {
		query = "SELECT usename as user, '%' as host, 'unknow' as password, 0, '' as plugin, 'N' as account_locked FROM pg_catalog.pg_user"
	} else if myver.IsMySQLOrPercona() && myver.GreaterEqual("5.7.6") {
		query = "SELECT user, host, authentication_string as password, CONV(LEFT(MD5(concat(user,host)), 16), 16, 10), IFNULL(plugin,'') as plugin, IFNULL(account_locked,'N') as account_locked FROM mysql.user"
	} else if myver.IsMariaDB() && myver.GreaterEqual("10.4.2") {
		// MariaDB 10.4+: account_locked is stored as JSON boolean in mysql.global_priv.
		// JSON_EXTRACT returns the string "true" for JSON boolean true. We must use
		// = 'true' for the comparison — IF(JSON_EXTRACT(...)) treats "true" as numeric
		// 0 in MariaDB's implicit cast, making every account appear unlocked.
		query = "SELECT u.user, u.host, u.password, CONV(LEFT(MD5(concat(u.user,u.host)), 16), 16, 10), IFNULL(u.plugin,'') as plugin, IF(JSON_EXTRACT(g.priv, '$.account_locked') = 'true', 'Y', 'N') as account_locked FROM mysql.user u LEFT JOIN mysql.global_priv g ON u.user = g.user AND u.host = g.host"
	} else if myver.IsMariaDB() {
		// MariaDB < 10.4.2: no account_locked column — plugin column exists from 5.2+
		query = "SELECT user, host, password, CONV(LEFT(MD5(concat(user,host)), 16), 16, 10), IFNULL(plugin,'') as plugin, 'N' as account_locked FROM mysql.user"
	}

	rows, err := db.Queryx(query)
	if err != nil && myver.IsMariaDB() && myver.GreaterEqual("10.4.2") {
		// Fallback: global_priv or JSON_VALUE not available (very old 10.4 build).
		// Use the view column; if that also fails, fall back to literal 'N'.
		query = "SELECT user, host, password, CONV(LEFT(MD5(concat(user,host)), 16), 16, 10), IFNULL(plugin,'') as plugin, IFNULL(account_locked,'N') as account_locked FROM mysql.user"
		rows, err = db.Queryx(query)
		if err != nil {
			query = "SELECT user, host, password, CONV(LEFT(MD5(concat(user,host)), 16), 16, 10), IFNULL(plugin,'') as plugin, 'N' as account_locked FROM mysql.user"
			rows, err = db.Queryx(query)
		}
	}
	if err != nil {
		return nil, query, errors.New("Could not get DB user list")
	}
	defer rows.Close()
	for rows.Next() {
		var g Grant
		var accountLocked string
		err = rows.Scan(&g.User, &g.Host, &g.Password, &g.Hash, &g.Plugin, &accountLocked)
		if err != nil {
			return vars, query, err
		}
		g.AccountLocked = strings.EqualFold(accountLocked, "Y")
		vars["'"+g.User+"'@'"+g.Host+"'"] = &g
	}
	return vars, query, nil
}

// GetUserAuthConn is the restore-time-truth counterpart to GetUsers above:
// pinned *sqlx.Conn, single-account lookup, used by execSplitdumpSingle
// (cluster/srv_job_backup.go) to decide whether a password-setting statement
// in a mysql.system-all replay is redundant. Mirrors the
// GetPluginStatusConn/GetPlugins relationship (plugins.go).
//
// exists=false, err=nil means no matching row -- an expected, non-error
// outcome the caller must branch on (mirrors GetPluginStatusConn's
// PluginAbsent case), since the account may simply not have been created yet
// at the point in the replay this is called.
//
// The per-flavor/version query text is copied from GetUsers, narrowed to one
// account via a parameterized WHERE clause instead of selecting every row --
// deliberately not a new query shape, since GetUsers' branches are already
// exercised against the supported version/flavor matrix.
func GetUserAuthConn(ctx context.Context, conn *sqlx.Conn, user, host string, myver *version.Version) (hash string, exists bool, err error) {
	query := "SELECT password FROM mysql.user WHERE user = ? AND host = ? LIMIT 1"
	if myver.IsPostgreSQL() {
		return "", false, fmt.Errorf("GetUserAuthConn is not supported for PostgreSQL")
	} else if myver.IsMySQLOrPercona() && myver.GreaterEqual("5.7.6") {
		query = "SELECT authentication_string FROM mysql.user WHERE user = ? AND host = ? LIMIT 1"
	} else if myver.IsMariaDB() && myver.GreaterEqual("10.4.2") {
		query = "SELECT u.password FROM mysql.user u WHERE u.user = ? AND u.host = ? LIMIT 1"
	}

	rows, err := conn.QueryxContext(ctx, query, user, host)
	if err != nil {
		return "", false, fmt.Errorf("could not look up user %s@%s: %w", user, host, err)
	}
	defer rows.Close()

	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return "", false, fmt.Errorf("error iterating user lookup result: %w", err)
		}
		return "", false, nil
	}
	if err := rows.Scan(&hash); err != nil {
		return "", false, fmt.Errorf("could not scan user lookup result: %w", err)
	}
	if err := rows.Err(); err != nil {
		return "", false, fmt.Errorf("error iterating user lookup result: %w", err)
	}
	return hash, true, nil
}

// GetProxySQLUsers retrieves users from the ProxySQL users table
// (mysql_users or pgsql_users)
func GetProxySQLUsers(db *sqlx.DB, table string) (map[string]Grant, string, error) {
	vars := make(map[string]Grant)
	query := "SELECT username, password FROM " + table
	rows, err := db.Queryx(query)
	if err != nil {
		return nil, query, errors.New("Could not get proxySQL user list")
	}
	defer rows.Close()
	for rows.Next() {
		var g Grant
		err = rows.Scan(&g.User, &g.Password)
		if err != nil {
			return vars, query, err
		}
		vars[g.User+":"+g.Password] = g
	}
	return vars, query, nil
}

// GetEventScheduler returns the event scheduler's state: ON, OFF or DISABLED (off since
// the server started, it can not be switched). PostgreSQL: ErrEventsUnsupported.
func GetEventScheduler(db *sqlx.DB, myver *version.Version) (string, string, error) {
	if myver != nil && myver.IsPostgreSQL() {
		return "", "", ErrEventsUnsupported
	}
	query := "SELECT /*replication-manager*/ @@GLOBAL.event_scheduler"
	var state string
	err := db.QueryRowx(query).Scan(&state)
	return strings.ToUpper(state), query, err
}

// GetEventStatus retrieves event status
func GetEventStatus(db *sqlx.DB, version *version.Version) ([]Event, string, error) {
	db.MapperFunc(strings.Title)
	udb := db.Unsafe()
	ss := []Event{}

	query := "SELECT /*replication-manager*/ db as Db, name as Name, definer as Definer, status+0 AS Status FROM mysql.event"
	if version.IsMySQLOrPercona() && version.Major >= 8 {
		query = "SELECT /*replication-manager*/ EVENT_SCHEMA as Db, EVENT_NAME as Name, definer as Definer, status+0 AS Status FROM information_schema.EVENTS"
	}
	err := udb.Select(&ss, query)
	if err != nil {
		return nil, query, errors.New("Could not get event status")
	}
	return ss, query, err
}

// ErrEventsUnsupported is returned by GetEventChecksums for an engine without
// MySQL/MariaDB EVENT objects (PostgreSQL).
var ErrEventsUnsupported = errors.New("scheduled database events are not supported by this engine")

// ErrEventChecksumLimitExceeded is returned when a server has more scheduled
// events than the bounded snapshot may retain. Callers must treat it as an
// unavailable collection, never compare the partial result.
var ErrEventChecksumLimitExceeded = errors.New("scheduled database event limit exceeded")

// eventChecksumQuery reads, per event, what GetEventChecksums compares: the
// identity, the definer, the status and the fields of the definition
// (HashEventDefinition), in a stable order. The body never leaves the server:
// only its MD5, of its utf8mb4 bytes so MariaDB and MySQL hash the same text
// alike.
const eventChecksumQuery = "SELECT /*replication-manager*/ EVENT_SCHEMA, EVENT_NAME, COALESCE(DEFINER, ''), COALESCE(STATUS, '')," +
	" COALESCE(EVENT_TYPE, ''), COALESCE(CAST(EXECUTE_AT AS CHAR), ''), COALESCE(CAST(INTERVAL_VALUE AS CHAR), ''), COALESCE(INTERVAL_FIELD, '')," +
	" COALESCE(CAST(STARTS AS CHAR), ''), COALESCE(CAST(ENDS AS CHAR), ''), COALESCE(ON_COMPLETION, ''), COALESCE(SQL_MODE, ''), COALESCE(TIME_ZONE, '')," +
	" COALESCE(MD5(CONVERT(EVENT_DEFINITION USING utf8mb4)), '') FROM information_schema.EVENTS" +
	" WHERE EVENT_SCHEMA > ? OR (EVENT_SCHEMA = ? AND EVENT_NAME > ?) ORDER BY EVENT_SCHEMA, EVENT_NAME LIMIT ?"

// EventDefinitionFields are the fields of an event that make its definition,
// as information_schema.EVENTS reports them: what HashEventDefinition hashes.
// Status, definer, originator (server_id), created / last altered / last
// executed times, comment and character set columns are not part of it.
type EventDefinitionFields struct {
	EventType     string
	ExecuteAt     string
	IntervalValue string
	IntervalField string
	Starts        string
	Ends          string
	OnCompletion  string
	SQLMode       string
	TimeZone      string
	BodyMD5       string // MD5 of EVENT_DEFINITION, computed by the server
}

// HashEventDefinition returns the CRC64 (ECMA, as GetTables) of the fields, in
// the order of EventDefinitionFields, separated by a NUL byte. The body enters
// as its MD5 and is not normalized (the server keeps the body as it was
// written, and a dump reloads it as is).
func HashEventDefinition(f EventDefinitionFields) uint64 {
	var b strings.Builder
	for _, v := range []string{f.EventType, f.ExecuteAt, f.IntervalValue, f.IntervalField, f.Starts, f.Ends, f.OnCompletion, f.SQLMode, f.TimeZone, f.BodyMD5} {
		b.WriteString(v)
		b.WriteByte(0)
	}
	return crc64.Checksum([]byte(b.String()), crc64.MakeTable(crc64.ECMA))
}

// EventStatusClass maps the status information_schema.EVENTS reports to a
// class for the comparison between servers: ENABLED is "active", DISABLED is
// "disabled", and the replica-side disabled status (MariaDB:
// SLAVESIDE_DISABLED, MySQL 8.4: REPLICA_SIDE_DISABLED) is
// "replica-side-disabled": a replica gives it to every replicated event,
// whatever its status on the master, so it says nothing about that status.
// Anything else is "unknown".
func EventStatusClass(status string) string {
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "ENABLED":
		return EventStatusActive
	case "SLAVESIDE_DISABLED", "REPLICA_SIDE_DISABLED":
		return EventStatusReplicaSide
	case "DISABLED":
		return EventStatusDisabled
	default:
		return EventStatusUnknown
	}
}

// GetEventChecksums returns the events of the server, ordered by schema and
// name, each with its status class and the CRC64 of its definition, for the
// schema drift detection. The server returns the MD5 of each body, never the
// body. It reads information_schema.EVENTS, which lists the events of
// the schemas where the user has the EVENT privilege. pageSize bounds each SQL
// result page (defaultEventChecksumPageSize when 0 or less; capped at
// MaxEventChecksumPageSize). maxEvents bounds the complete in-memory and
// persisted snapshot (defaultEventChecksumMaxEvents when 0 or less; capped at
// MaxEventChecksumMaxEvents). A server with more events is unavailable: no
// partial list is returned or compared. The one timeout context covers the
// whole page loop. PostgreSQL has no EVENT objects: ErrEventsUnsupported,
// without a query.
func GetEventChecksums(db *sqlx.DB, myver *version.Version, timeoutSeconds, pageSize, maxEvents int) ([]EventChecksum, string, error) {
	if myver != nil && myver.IsPostgreSQL() {
		return nil, "", ErrEventsUnsupported
	}
	if pageSize <= 0 {
		pageSize = DefaultEventChecksumPageSize
	} else if pageSize > MaxEventChecksumPageSize {
		pageSize = MaxEventChecksumPageSize
	}
	if maxEvents <= 0 {
		maxEvents = DefaultEventChecksumMaxEvents
	} else if maxEvents > MaxEventChecksumMaxEvents {
		maxEvents = MaxEventChecksumMaxEvents
	}
	timeout := defaultSchemaScanTimeout
	if timeoutSeconds > 0 {
		timeout = time.Duration(timeoutSeconds) * time.Second
	}
	ctx, cancel := scanContext(timeout)
	defer cancel()
	events := make([]EventChecksum, 0, min(pageSize, maxEvents))
	lastSchema, lastName := "", ""
	for {
		limit := min(pageSize, maxEvents-len(events))
		if limit == 0 {
			// The snapshot is full. Read one more ordered row to distinguish an
			// exact-limit catalog from an over-limit one without collecting it.
			limit = 1
		}
		rows, err := db.QueryContext(ctx, eventChecksumQuery, lastSchema, lastSchema, lastName, limit)
		if err != nil {
			return nil, eventChecksumQuery, err
		}
		count := 0
		for rows.Next() {
			var ev EventChecksum
			var status string
			var f EventDefinitionFields
			if err := rows.Scan(&ev.Db, &ev.Name, &ev.Definer, &status, &f.EventType, &f.ExecuteAt, &f.IntervalValue, &f.IntervalField,
				&f.Starts, &f.Ends, &f.OnCompletion, &f.SQLMode, &f.TimeZone, &f.BodyMD5); err != nil {
				rows.Close()
				return nil, eventChecksumQuery, err
			}
			if len(events) == maxEvents {
				rows.Close()
				return nil, eventChecksumQuery, fmt.Errorf("%w: maximum %d events", ErrEventChecksumLimitExceeded, maxEvents)
			}
			ev.Status = EventStatusClass(status)
			ev.DefinitionCrc64 = HashEventDefinition(f)
			events = append(events, ev)
			lastSchema, lastName = ev.Db, ev.Name
			count++
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, eventChecksumQuery, err
		}
		if err := rows.Close(); err != nil {
			return nil, eventChecksumQuery, err
		}
		if count < limit {
			break
		}
	}
	return events, eventChecksumQuery, nil
}

// IsGroupReplicationMaster checks if server is a group replication master
func IsGroupReplicationMaster(db *sqlx.DB, myver *version.Version, host string) (bool, error) {
	var value bool
	query := "SELECT 1 FROM performance_schema.replication_group_members WHERE MEMBER_STATE='ONLINE' AND MEMBER_ROLE='PRIMARY' AND MEMBER_HOST=?"
	err := db.QueryRowx(query, host).Scan(&value)
	if err == sql.ErrNoRows {
		return false, nil
	}
	return value, err
}

// IsGroupReplicationSlave checks if server is a group replication slave
func IsGroupReplicationSlave(db *sqlx.DB, myver *version.Version, host string) (bool, error) {
	var value bool
	query := "SELECT 1 FROM performance_schema.replication_group_members WHERE MEMBER_STATE='ONLINE' AND MEMBER_ROLE='SECONDARY' AND MEMBER_HOST=?"
	err := db.QueryRowx(query, host).Scan(&value)
	if err == sql.ErrNoRows {
		return false, nil
	}
	return value, err
}

// SetGroupReplicationAllowlist sets the hosts allowed to connect to the group, while
// group replication is stopped: group_replication_ip_allowlist from MySQL 8.0.22,
// group_replication_ip_whitelist before. An empty list changes nothing. MySQL 8.4 dropped
// the whitelist name from the configuration (ignored as unknown), which left the allowlist
// AUTOMATIC, and MySQL 8.4.11 aborts the PRIMARY when a member joins then (#2164). MySQL
// and Percona only: MariaDB and PostgreSQL have no group replication, an explicit error.
func SetGroupReplicationAllowlist(db *sqlx.DB, myver *version.Version, allowlist string) (string, error) {
	if myver.IsPostgreSQL() || myver.IsMariaDB() {
		return "", errors.New("group replication is a MySQL/Percona feature")
	}
	if allowlist == "" {
		return "", nil
	}
	name := "group_replication_ip_allowlist"
	if !myver.GreaterEqual("8.0.22") {
		name = "group_replication_ip_whitelist"
	}
	cmd := "SET GLOBAL " + name + " = " + QuoteMySQLString(allowlist)
	_, err := db.Exec(cmd)
	return cmd, err
}

// BootstrapGroupReplication bootstraps group replication
func BootstrapGroupReplication(db *sqlx.DB, myver *version.Version) (string, error) {
	cmd := "SET GLOBAL group_replication_bootstrap_group = ON"
	_, err := db.Exec(cmd)
	if err != nil {
		return cmd, err
	}
	cmd2, err := StartGroupReplication(db, myver)
	if err != nil {
		return cmd + ";" + cmd2, err
	}
	cmd3 := "SET GLOBAL group_replication_bootstrap_group = OFF"
	_, err = db.Exec(cmd3)
	return cmd + ";" + cmd2 + ";" + cmd3, err
}

// GetSpiderShardUrl gets spider shard URLs
func GetSpiderShardUrl(db *sqlx.DB) (string, error) {
	var value string
	query := "SELECT COALESCE(GROUP_CONCAT(DISTINCT CONCAT(COALESCE(st.host,s.host),':',COALESCE(st.port,s.port))),'') as value FROM mysql.spider_tables st LEFT JOIN mysql.servers s ON st.server=s.server_name"
	err := db.QueryRowx(query).Scan(&value)
	return value, err
}

// GetSpiderMonitor gets spider monitor URLs
func GetSpiderMonitor(db *sqlx.DB) (string, error) {
	var value string
	query := "SELECT COALESCE(GROUP_CONCAT(DISTINCT CONCAT(COALESCE(st.host,s.host),':',COALESCE(st.port,s.port))),'') as value FROM mysql.spider_link_mon_servers st LEFT JOIN mysql.servers s ON st.server=s.server_name"
	err := db.QueryRowx(query).Scan(&value)
	return value, err
}

// DuplicateUserPassword duplicates user password to new user
// TODO: Grant text manipulation still has risks - consider alternative approach
func DuplicateUserPassword(db *sqlx.DB, myver *version.Version, old_user_name string, user_host string, new_user_name string) (string, error) {
	// Validate identifiers
	if err := ValidateIdentifier(old_user_name); err != nil {
		return "", fmt.Errorf("invalid old username: %w", err)
	}
	if err := ValidateIdentifier(user_host); err != nil {
		return "", fmt.Errorf("invalid host: %w", err)
	}
	if err := ValidateIdentifier(new_user_name); err != nil {
		return "", fmt.Errorf("invalid new username: %w", err)
	}

	query := fmt.Sprintf("SHOW GRANTS FOR %s@%s",
		QuoteMySQLIdentifier(old_user_name),
		QuoteMySQLIdentifier(user_host))
	rows, err := db.Queryx(query)
	if err != nil {
		return query, errors.New("Could not get grants for user")
	}
	defer rows.Close()

	for rows.Next() {
		var grant string
		err = rows.Scan(&grant)
		if err != nil {
			return query, err
		}
		querygrant := strings.Replace(grant, old_user_name, new_user_name, 1)
		query += ";" + querygrant
		_, err = db.Exec(querygrant)
		if err != nil {
			return query, err
		}
	}
	return query, nil
}

// StartGroupReplication starts group replication
func StartGroupReplication(db *sqlx.DB, myver *version.Version) (string, error) {
	cmd := "START GROUP_REPLICATION"
	_, err := db.Exec(cmd)
	return cmd, err
}
func GetSchemas(db *sqlx.DB) ([]string, string, error) {
	sch := []string{}
	query := "SELECT SCHEMA_NAME FROM information_schema.SCHEMATA WHERE  SCHEMA_NAME NOT IN('information_schema','mysql','performance_schema','sys') AND SCHEMA_NAME NOT LIKE '#%' "
	err := db.Select(&sch, query)
	if err != nil {
		return nil, query, errors.New("Could not get table list")
	}
	return sch, query, nil
}

// InvalidNameSchemaPrefix is the prefix under which MariaDB and MySQL 5.x list a folder of the
// datadir whose name is not a database name (.system, lost+found) and that ignore_db_dirs does
// not hide. Selecting such a database fails with error 1102 ("Incorrect database name").
const InvalidNameSchemaPrefix = "#mysql50#"

// GetAllDatabasesDumpSchemas returns the databases mysqldump --all-databases selects (every
// listed database but information_schema, performance_schema and sys), split into those it can
// select and those listed under InvalidNameSchemaPrefix, on which --all-databases aborts the whole
// dump. PostgreSQL has no mysqldump and no such names: it returns nothing.
func GetAllDatabasesDumpSchemas(db *sqlx.DB, myver *version.Version) (schemas []string, invalid []string, query string, err error) {
	if myver != nil && myver.IsPostgreSQL() {
		return nil, nil, "", nil
	}
	query = "SELECT SCHEMA_NAME FROM information_schema.SCHEMATA WHERE SCHEMA_NAME NOT IN ('information_schema','performance_schema','sys') ORDER BY SCHEMA_NAME"
	names := []string{}
	if err = db.Select(&names, query); err != nil {
		return nil, nil, query, err
	}
	for _, name := range names {
		if strings.HasPrefix(name, InvalidNameSchemaPrefix) {
			invalid = append(invalid, name)
		} else {
			schemas = append(schemas, name)
		}
	}
	return schemas, invalid, query, nil
}

func GetSchemasMap(db *sqlx.DB) (map[string]string, string, error) {
	query := "SELECT SCHEMA_NAME FROM information_schema.SCHEMATA WHERE  SCHEMA_NAME NOT IN('information_schema','mysql','performance_schema')"
	schemas := make(map[string]string)
	rows, err := db.Queryx(query)
	if err != nil {
		return nil, query, errors.New("Could not get schema list")
	}
	defer rows.Close()
	for rows.Next() {
		var schema string
		err = rows.Scan(&schema)
		if err != nil {
			return schemas, query, err
		}
		schemas[schema] = schema
	}
	return schemas, query, nil
}

func FetchLogsToBufferTable(conn *sqlx.Conn, version *version.Version, table string, timeStampString string, timeout time.Duration) error {
	desttablename := table + "_" + timeStampString
	copytablename := table + "_buffer"
	query := "USE replication_manager_schema"

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	if _, err := conn.ExecContext(ctx, query); err != nil {
		cancel()
		return fmt.Errorf("Unable to set database as replication_manager_schema: %s", err.Error())
	}
	cancel()

	if version.IsMariaDB() {
		query = "SET SESSION sql_log_bin=0"
	} else {
		query = "SET sql_log_bin = OFF"
	}
	ctx, cancel = context.WithTimeout(context.Background(), timeout)
	if _, err := conn.ExecContext(ctx, query); err != nil {
		cancel()
		return fmt.Errorf("Unable to set sql_log_bin session to 0: %s", err.Error())
	}
	cancel()

	query = "DROP TABLE IF EXISTS `replication_manager_schema`." + copytablename
	ctx, cancel = context.WithTimeout(context.Background(), timeout)
	if _, err := conn.ExecContext(ctx, query); err != nil {
		cancel()
		return fmt.Errorf("Unable to create drop replication_manager_schema.%s: %s", copytablename, err.Error())
	}
	cancel()

	query = "CREATE TABLE IF NOT EXISTS `replication_manager_schema`." + copytablename + " LIKE `mysql`." + table
	ctx, cancel = context.WithTimeout(context.Background(), timeout)
	if _, err := conn.ExecContext(ctx, query); err != nil {
		cancel()
		return fmt.Errorf("Unable to create table replication_manager_schema.%s: %s", copytablename, err.Error())
	}
	cancel()

	query = "CREATE TABLE IF NOT EXISTS `replication_manager_schema`." + desttablename + " LIKE `mysql`." + table
	ctx, cancel = context.WithTimeout(context.Background(), timeout)
	if _, err := conn.ExecContext(ctx, query); err != nil {
		cancel()
		return fmt.Errorf("Unable to create table replication_manager_schema.%s: %s", desttablename, err.Error())
	}
	cancel()

	query = "TRUNCATE TABLE `replication_manager_schema`." + copytablename
	ctx, cancel = context.WithTimeout(context.Background(), timeout)
	if _, err := conn.ExecContext(ctx, query); err != nil {
		cancel()
		return fmt.Errorf("Unable to truncate table replication_manager_schema.%s: %s", copytablename, err.Error())
	}
	cancel()

	query = "INSERT INTO `replication_manager_schema`." + copytablename + " SELECT * FROM `mysql`." + table
	ctx, cancel = context.WithTimeout(context.Background(), timeout)
	if _, err := conn.ExecContext(ctx, query); err != nil {
		cancel()
		return fmt.Errorf("Unable to create table replication_manager_schema.%s: %s", desttablename, err.Error())
	}
	cancel()

	return nil
}

func TruncateLogsTable(conn *sqlx.Conn, version *version.Version, table string, timeout time.Duration) error {
	query := "USE mysql"

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	if _, err := conn.ExecContext(ctx, query); err != nil {
		cancel()
		return fmt.Errorf("Unable to set database as replication_manager_schema: %s", err.Error())
	}
	cancel()

	if version.IsMariaDB() {
		query = "SET SESSION sql_log_bin=0"
	} else {
		query = "SET sql_log_bin = OFF"
	}
	ctx, cancel = context.WithTimeout(context.Background(), timeout)
	if _, err := conn.ExecContext(ctx, query); err != nil {
		cancel()
		return fmt.Errorf("Unable to set sql_log_bin session to 0: %s", err.Error())
	}
	cancel()

	query = "TRUNCATE TABLE `mysql`." + table
	ctx, cancel = context.WithTimeout(context.Background(), timeout)
	if _, err := conn.ExecContext(ctx, query); err != nil {
		cancel()
		return fmt.Errorf("Unable to truncate table mysql.%s: %s", table, err.Error())
	}
	cancel()

	return nil
}

func MoveLogsToDailyTable(conn *sqlx.Conn, version *version.Version, table string, timeStampString string, timeout time.Duration) error {
	desttablename := table + "_" + timeStampString
	copytablename := table + "_buffer"

	query := "USE replication_manager_schema"
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	if _, err := conn.ExecContext(ctx, query); err != nil {
		cancel()
		return fmt.Errorf("Unable to set database as replication_manager_schema: %s", err.Error())
	}
	cancel()

	if version.IsMariaDB() {
		query = "SET SESSION sql_log_bin=0"
	} else {
		query = "SET sql_log_bin = OFF"
	}
	ctx, cancel = context.WithTimeout(context.Background(), timeout)
	if _, err := conn.ExecContext(ctx, query); err != nil {
		cancel()
		return fmt.Errorf("Unable to set sql_log_bin session to 0: %s", err.Error())
	}
	cancel()

	query = "CREATE TABLE IF NOT EXISTS `replication_manager_schema`." + desttablename + " LIKE `mysql`." + table
	ctx, cancel = context.WithTimeout(context.Background(), timeout)
	if _, err := conn.ExecContext(ctx, query); err != nil {
		cancel()
		return fmt.Errorf("Unable to create table replication_manager_schema.%s: %s", desttablename, err.Error())
	}
	cancel()

	query = "CREATE TABLE IF NOT EXISTS `replication_manager_schema`." + copytablename + " LIKE `mysql`." + table
	ctx, cancel = context.WithTimeout(context.Background(), timeout)
	if _, err := conn.ExecContext(ctx, query); err != nil {
		cancel()
		return fmt.Errorf("Unable to create table replication_manager_schema.%s: %s", copytablename, err.Error())
	}
	cancel()

	query = "INSERT INTO `replication_manager_schema`." + desttablename + " SELECT * FROM `replication_manager_schema`." + copytablename
	ctx, cancel = context.WithTimeout(context.Background(), timeout)
	if _, err := conn.ExecContext(ctx, query); err != nil {
		cancel()
		return fmt.Errorf("Unable to set sql_log_bin session to 0: %s", err.Error())
	}
	cancel()

	query = "DROP TABLE IF EXISTS `replication_manager_schema`." + copytablename
	ctx, cancel = context.WithTimeout(context.Background(), timeout)
	if _, err := conn.ExecContext(ctx, query); err != nil {
		cancel()
		return fmt.Errorf("Unable to set sql_log_bin session to 0: %s", err.Error())
	}
	cancel()
	return nil
}

// GetBackupSizeEstimation is the data and index size of every table of the server. A Spider table
// is never asked its statistics (schema_spider_safe.go): with one on the server the sizes are read
// per named non-Spider table (a Spider table holds no data of its own: its backing tables do).
func GetBackupSizeEstimation(db *sqlx.DB, version *version.Version) (uint64, error) {
	var size uint64
	query := "SELECT SUM(data_length + index_length) AS total_size FROM information_schema.tables"
	if version.IsPostgreSQL() {
		return size, fmt.Errorf("ERROR: Backup estimation not available on PostgeSQL")
	}
	all, _, err := listTablesByDefinition(db, defaultSchemaScanTimeout)
	if err != nil {
		return size, errors.New("Could not get size: " + err.Error())
	}
	one := "SELECT COALESCE(DATA_LENGTH,0)+COALESCE(INDEX_LENGTH,0) FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?"
	if reads, _ := statsReadsAvoidingSpider(all, one); reads != nil {
		for _, rd := range reads {
			var n uint64
			if err := db.Get(&n, rd.query, rd.args...); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return size, errors.New("Could not get size: " + err.Error())
			}
			size += n
		}
		return size, nil
	}

	err = db.Get(&size, query)
	if err != nil {
		return size, errors.New("Could not get size: " + err.Error())
	}

	return size, nil
}

// SetEventScheduler enables or disables the event scheduler
func SetEventScheduler(db *sqlx.DB, state bool, myver *version.Version) (string, error) {
	var err error
	stmt := ""
	if state {
		stmt = "SET GLOBAL event_scheduler=1"
	} else {
		stmt = "SET GLOBAL event_scheduler=0"
	}
	_, err = db.Exec(stmt)
	return stmt, err
}

// SetGroupReplicationPrimary makes the server it is called on the group replication
// PRIMARY (group_replication_set_as_primary with its own server_uuid), and returns the
// statement and MySQL's error when the group refuses. MySQL and Percona only: PostgreSQL
// and MariaDB have no group replication, an explicit error.
func SetGroupReplicationPrimary(db *sqlx.DB, myver *version.Version) (string, error) {
	if myver.IsPostgreSQL() || myver.IsMariaDB() {
		return "", errors.New("group replication is a MySQL/Percona feature")
	}
	query := "SELECT group_replication_set_as_primary(@@server_uuid)"
	var value string
	if err := db.QueryRowx(query).Scan(&value); err != nil {
		return query, err
	}
	return query + ": " + value, nil
}

// CreateUser creates a new database user
// TODO: Contains SQL injection risks - needs refactoring to use CREATE USER with parameters
func CreateUser(db *sqlx.DB, myver *version.Version, user_host string, user_name string, new_password string) (string, error) {
	// Validate identifiers
	if err := ValidateIdentifier(user_name); err != nil {
		return "", fmt.Errorf("invalid username: %w", err)
	}
	if err := validateDBHost(user_host); err != nil { // hosts take '%' and ':' (IPv6), unlike identifiers (#1870)
		return "", fmt.Errorf("invalid host: %w", err)
	}

	// CREATE USER takes no bound parameter on MariaDB/MySQL (Error 1064 near '?', #1871):
	// the password is a quoted literal; the returned query masks it for the SQL log.
	// IF NOT EXISTS: the statement replicates, and a replica that already holds the
	// account (an app re-added, a replica reseeded after the first creation) stopped its
	// SQL thread on "Operation CREATE USER failed" (curepipe db1, forgejo1, 2026-10-08).
	// MariaDB 10.1.3+ and MySQL 5.7+ accept it.
	// On MariaDB the hash is sent, never the password (#2024, execAccountStatement).
	prefix := fmt.Sprintf("CREATE USER IF NOT EXISTS %s@%s", QuoteMySQLIdentifier(user_name), QuoteMySQLIdentifier(user_host))
	logged := prefix + " IDENTIFIED BY '*****'"
	return logged, execAccountStatement(db, myver, prefix, new_password)
}

// RevokeUserGrants revokes all privileges from a user
// TODO: Contains SQL injection risks - needs refactoring
func RevokeUserGrants(ctx context.Context, conn *sqlx.Conn, myver *version.Version, user_host string, user_name string) (string, error) {
	// Validate identifiers
	if err := ValidateIdentifier(user_name); err != nil {
		return "", fmt.Errorf("invalid username: %w", err)
	}
	if err := ValidateIdentifier(user_host); err != nil {
		return "", fmt.Errorf("invalid host: %w", err)
	}

	query := fmt.Sprintf("REVOKE ALL PRIVILEGES, GRANT OPTION ON *.* FROM %s@%s",
		QuoteMySQLIdentifier(user_name),
		QuoteMySQLIdentifier(user_host))

	_, err := conn.ExecContext(ctx, query)
	return query, err
}

// SetUserGrantsWithGrantOption grants privileges to a user with grant option
// TODO: Contains SQL injection risks - grant text cannot be safely parameterized
func SetUserGrantsWithGrantOption(ctx context.Context, conn *sqlx.Conn, myver *version.Version, user_host string, user_name string, grants ...string) (string, error) {
	// Validate identifiers
	if err := ValidateIdentifier(user_name); err != nil {
		return "", fmt.Errorf("invalid username: %w", err)
	}
	if err := ValidateIdentifier(user_host); err != nil {
		return "", fmt.Errorf("invalid host: %w", err)
	}

	var query string
	for _, grant := range grants {
		// Note: Grant privileges cannot be parameterized, but user/host are quoted
		query = fmt.Sprintf("GRANT %s TO %s@%s WITH GRANT OPTION",
			grant,
			QuoteMySQLIdentifier(user_name),
			QuoteMySQLIdentifier(user_host))

		_, err := conn.ExecContext(ctx, query)
		if err != nil {
			return query, err
		}
	}
	return query, nil
}

type MaxPKValue struct {
	Type string
	Max  string
}

func CheckPrimaryKeyMaxValues(conn *sqlx.DB, schema, table string, pks []string) (map[string]MaxPKValue, error) {
	results := make(map[string]MaxPKValue)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	maxPKquery := "SELECT "
	maxPKValues := make([]interface{}, 0)
	for _, p := range pks {
		maxPKquery = maxPKquery + "MAX(" + p + ") as '" + p + "',"
		maxPKValues = append(maxPKValues, new(interface{}))
	}
	maxPKquery = strings.TrimSuffix(maxPKquery, ",") + " FROM " + schema + "." + table
	err := conn.QueryRowxContext(ctx, maxPKquery).Scan(maxPKValues...)
	if err != nil {
		return nil, err
	}

	for i, v := range maxPKValues {
		// v is pointer to the value, so we need to dereference it
		val := *(v.(*interface{}))
		p := pks[i]

		var maxValue MaxPKValue
		maxValue.Max = fmt.Sprintf("%v", v)
		switch val.(type) {
		case int64, uint64:
			maxValue.Type = "int"
		case string:
			maxValue.Type = "string"
		default:
			return nil, fmt.Errorf("unsupported primary key type for column %s", p)
		}
		results[p] = maxValue
	}

	return results, nil
}

func CreateChunkTable(conn *sqlx.DB, schema, table string, pks []string, chunkSize int) (string, error) {
	pkQuery := []string{}

	query := "CREATE TEMPORARY TABLE replication_manager_schema.table_chunk ENGINE=MYISAM " +
		"SELECT FLOOR((@rows:=@rows+1/" + fmt.Sprintf("%d", chunkSize) + ")) as chunkId, "

	if len(pks) == 0 {
		return "", fmt.Errorf("table %s.%s has no primary key, cannot create chunk table", schema, table)
	} else if len(pks) == 1 {
		// Single PK can be used directly without needing to check max values or apply padding
		pkQuery = append(pkQuery, pks[0])
	} else {
		MaxPKValue, err := CheckPrimaryKeyMaxValues(conn, schema, table, pks)
		if err != nil {
			return "", fmt.Errorf("error checking primary key max values: %w", err)
		}

		for p, maxVal := range MaxPKValue {
			switch maxVal.Type {
			case "int", "uint":
				pkQuery = append(pkQuery, fmt.Sprintf("lpad(%s,%d)", p, len(maxVal.Max)))
			case "string":
				pkQuery = append(pkQuery, p)
			}
		}
	}

	query = query +
		"MIN(CONCAT_WS('/*;*/'," + strings.Join(pkQuery, ",") + ")) as chunkMinKey, MAX(CONCAT_WS('/*;*/'," + strings.Join(pkQuery, ",") + ")) as chunkMaxKey from " + schema + "." + table + " , (SELECT @rows:=0 FROM DUAL) A group by chunkId"

	_, err := conn.Exec(query)
	if err != nil {
		return query, fmt.Errorf("error creating chunk table: %w", err)
	}

	_, err = conn.Exec(`ALTER TABLE replication_manager_schema.table_chunk ADD PRIMARY KEY (chunkId)`)

	return query, err
}

type fkLinkRow struct {
	ChildSchema    string
	ChildTable     string
	ParentSchema   string
	ParentTable    string
	ChildCols      string // comma-separated, GROUP_CONCAT ordered by ORDINAL_POSITION
	ParentCols     string
	ConstraintName string
	FKColCount     int
	ChildPKCols    int
	ChildFKCount   int
	ChildExtraCols int
}

// fkLinksQuery returns the SQL that fetches every explicit FK in one round-trip.
// Mirrors the schema exclusion list used by tablesQueryAll().
const fkLinksQueryMySQL = `
SELECT
    fk.TABLE_SCHEMA,
    fk.TABLE_NAME,
    fk.REFERENCED_TABLE_SCHEMA,
    fk.REFERENCED_TABLE_NAME,
    GROUP_CONCAT(fk.COLUMN_NAME
                 ORDER BY fk.ORDINAL_POSITION SEPARATOR ',') AS child_cols,
    GROUP_CONCAT(fk.REFERENCED_COLUMN_NAME
                 ORDER BY fk.ORDINAL_POSITION SEPARATOR ',') AS parent_cols,
    fk.CONSTRAINT_NAME,
    COUNT(fk.COLUMN_NAME) AS fk_col_count,

    /* child PK column count */
    (SELECT COUNT(*)
     FROM information_schema.KEY_COLUMN_USAGE kc2
     JOIN information_schema.TABLE_CONSTRAINTS tc2
       ON  tc2.CONSTRAINT_NAME = kc2.CONSTRAINT_NAME
       AND tc2.TABLE_SCHEMA    = kc2.TABLE_SCHEMA
       AND tc2.TABLE_NAME      = kc2.TABLE_NAME
     WHERE tc2.CONSTRAINT_TYPE = 'PRIMARY KEY'
       AND kc2.TABLE_SCHEMA    = fk.TABLE_SCHEMA
       AND kc2.TABLE_NAME      = fk.TABLE_NAME
    ) AS child_pk_cols,

    /* total FK constraints on child (N-N junction detection) */
    (SELECT COUNT(DISTINCT fk2.CONSTRAINT_NAME)
     FROM information_schema.KEY_COLUMN_USAGE fk2
     JOIN information_schema.TABLE_CONSTRAINTS tc3
       ON  tc3.CONSTRAINT_NAME = fk2.CONSTRAINT_NAME
       AND tc3.TABLE_SCHEMA    = fk2.TABLE_SCHEMA
       AND tc3.TABLE_NAME      = fk2.TABLE_NAME
     WHERE tc3.CONSTRAINT_TYPE       = 'FOREIGN KEY'
       AND fk2.REFERENCED_TABLE_NAME IS NOT NULL
       AND fk2.TABLE_SCHEMA          = fk.TABLE_SCHEMA
       AND fk2.TABLE_NAME            = fk.TABLE_NAME
    ) AS child_fk_count,

    /* non-PK, non-FK payload columns (0 → pure junction table) */
    (SELECT COUNT(c.COLUMN_NAME)
     FROM information_schema.COLUMNS c
     WHERE c.TABLE_SCHEMA = fk.TABLE_SCHEMA
       AND c.TABLE_NAME   = fk.TABLE_NAME
       AND c.COLUMN_NAME NOT IN (
           SELECT kc3.COLUMN_NAME
           FROM   information_schema.KEY_COLUMN_USAGE kc3
           JOIN   information_schema.TABLE_CONSTRAINTS tc4
             ON   tc4.CONSTRAINT_NAME = kc3.CONSTRAINT_NAME
             AND  tc4.TABLE_SCHEMA    = kc3.TABLE_SCHEMA
             AND  tc4.TABLE_NAME      = kc3.TABLE_NAME
           WHERE  tc4.CONSTRAINT_TYPE IN ('PRIMARY KEY','FOREIGN KEY')
             AND  kc3.TABLE_SCHEMA = fk.TABLE_SCHEMA
             AND  kc3.TABLE_NAME   = fk.TABLE_NAME
       )
    ) AS child_extra_cols

FROM information_schema.KEY_COLUMN_USAGE  fk
JOIN information_schema.TABLE_CONSTRAINTS tc
  ON  tc.CONSTRAINT_NAME = fk.CONSTRAINT_NAME
  AND tc.TABLE_SCHEMA    = fk.TABLE_SCHEMA
  AND tc.TABLE_NAME      = fk.TABLE_NAME
WHERE tc.CONSTRAINT_TYPE          = 'FOREIGN KEY'
  AND fk.REFERENCED_TABLE_NAME   IS NOT NULL
  AND fk.TABLE_SCHEMA NOT IN ('information_schema','mysql','performance_schema','sys')
  AND fk.TABLE_SCHEMA NOT LIKE '#%'
GROUP BY
    fk.TABLE_SCHEMA, fk.TABLE_NAME,
    fk.REFERENCED_TABLE_SCHEMA, fk.REFERENCED_TABLE_NAME,
    fk.CONSTRAINT_NAME
ORDER BY fk.TABLE_SCHEMA, fk.TABLE_NAME, fk.CONSTRAINT_NAME
`

// loadFKLinks queries information_schema for explicit FK constraints and
// attaches TableLink entries to both sides of every FK pair found in tablemap.
// Tables outside tablemap (different schema, filtered out) are skipped silently.
// Returns the query string for the log builder, matching the existing convention.
func loadFKLinks(ext schemaExecutor, myver *version.Version, tablemap map[string]*Table, timeout time.Duration) (string, error) {
	if myver.IsPostgreSQL() {
		return "", nil // PostgreSQL FK discovery is a separate concern
	}

	query := fkLinksQueryMySQL
	ctx, cancel := scanContext(timeout)
	defer cancel()

	rows, err := ext.QueryxContext(ctx, query)
	if err != nil {
		return query, fmt.Errorf("loadFKLinks: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var r fkLinkRow
		if err := rows.Scan(
			&r.ChildSchema, &r.ChildTable,
			&r.ParentSchema, &r.ParentTable,
			&r.ChildCols, &r.ParentCols,
			&r.ConstraintName,
			&r.FKColCount, &r.ChildPKCols, &r.ChildFKCount, &r.ChildExtraCols,
		); err != nil {
			return query, fmt.Errorf("loadFKLinks scan: %w", err)
		}

		card := fkCardinality(r.FKColCount, r.ChildPKCols, r.ChildFKCount, r.ChildExtraCols)
		childCols := splitCSV(r.ChildCols)
		parentCols := splitCSV(r.ParentCols)

		childKey := r.ChildSchema + "." + r.ChildTable
		parentKey := r.ParentSchema + "." + r.ParentTable

		// Attach to child table: this table references the parent.
		if child, ok := tablemap[childKey]; ok {
			child.TableParents = append(child.TableParents, TableLink{
				LinkedSchema:  r.ParentSchema,
				LinkedTable:   r.ParentTable,
				LocalColumns:  childCols,
				RemoteColumns: parentCols,
				RelationName:  r.ConstraintName,
				Source:        RelationForeignKey,
				Cardinality:   card,
			})
		}

		// Attach to parent table: it is referenced by the child.
		if parent, ok := tablemap[parentKey]; ok {
			parent.TableChildren = append(parent.TableChildren, TableLink{
				LinkedSchema:  r.ChildSchema,
				LinkedTable:   r.ChildTable,
				LocalColumns:  parentCols,
				RemoteColumns: childCols,
				RelationName:  r.ConstraintName,
				Source:        RelationForeignKey,
				Cardinality:   card,
			})
		}
	}
	return query, rows.Err()
}

// colMatchLinksQuery detects implicit FK-like relationships from shared PRIMARY
// KEY column names — zero application-side filtering needed.
//
// Rules enforced in SQL:
//  1. The shared columns form the complete PRIMARY KEY of the parent table.
//  2. The same columns appear at the same ordinal positions as the leading
//     prefix of the child table's PRIMARY KEY (parent PK ⊆ child PK prefix).
//  3. No explicit FOREIGN KEY already exists between the pair.
//
// Result columns: child_schema, child_table, parent_schema, parent_table,
//
//	shared_cols (csv), child_pk_cols (int), child_fk_count (int), child_extra_cols (int)
//
// loadColumnMatchLinks detects implicit FK-like relationships from the
// already-loaded tablemap — zero additional SQL queries.
//
// A link is emitted when ALL of the following hold:
//  1. Two different tables in the same schema share at least one PK column name.
//  2. The shared column(s) form the complete PRIMARY KEY of the parent.
//  3. The parent PK is a strict prefix of the child PK (child PK is wider).
//     Equal-width PKs mean shards of the same logical table — skipped.
//  4. No explicit FK already exists between the pair.
func loadColumnMatchLinks(_ schemaExecutor, _ *version.Version, tablemap map[string]*Table, _ time.Duration) (string, error) {
	type tableKey struct{ schema, table string }

	// ── Pass 1: PK-prefix structural match ───────────────────────────────────
	// A link is emitted when the parent's full PRIMARY KEY appears as a strict
	// leading prefix of the child's PRIMARY KEY (column names and ordinal
	// positions must match exactly). Equal-width PKs = shards, skipped.

	type pkEntry struct {
		tk      tableKey
		pkWidth int
		pkCols  []string
	}
	pkIndex := make(map[string][]pkEntry) // schema\x00col\x00pos → tables

	for _, t := range tablemap {
		var pkCols []string
		for _, idx := range t.TableIndexes {
			if idx.Name == "PRIMARY" {
				pkCols = make([]string, len(idx.Columns))
				for i, c := range idx.Columns {
					pkCols[i] = c.Name
				}
				break
			}
		}
		if len(pkCols) == 0 {
			continue
		}
		tk := tableKey{t.TableSchema, t.TableName}
		for pos, col := range pkCols {
			k := t.TableSchema + "\x00" + col + "\x00" + string(rune(pos))
			pkIndex[k] = append(pkIndex[k], pkEntry{tk, len(pkCols), pkCols})
		}
	}

	// linkedPairs tracks all emitted links (both passes) to prevent duplicates.
	linkedPairs := make(map[string]bool)

	for _, child := range tablemap {
		var childPK []string
		for _, idx := range child.TableIndexes {
			if idx.Name == "PRIMARY" {
				childPK = make([]string, len(idx.Columns))
				for i, c := range idx.Columns {
					childPK[i] = c.Name
				}
				break
			}
		}
		if len(childPK) == 0 {
			continue
		}

		explicitParents := make(map[string]bool, len(child.TableParents))
		for _, lk := range child.TableParents {
			explicitParents[lk.LinkedSchema+"."+lk.LinkedTable] = true
		}

		indexedCols := make(map[string]bool)
		for _, idx := range child.TableIndexes {
			for _, c := range idx.Columns {
				indexedCols[c.Name] = true
			}
		}
		extraCols := 0
		for _, c := range child.TableColumns {
			if !indexedCols[c.Name] {
				extraCols++
			}
		}
		childFKCount := len(child.TableParents)

		for pos, col := range childPK {
			k := child.TableSchema + "\x00" + col + "\x00" + string(rune(pos))
			for _, pe := range pkIndex[k] {
				if pe.tk.table == child.TableName {
					continue
				}
				parentKey := pe.tk.schema + "." + pe.tk.table
				pairKey := child.TableSchema + "\x00" + child.TableName + "\x00" + parentKey
				if explicitParents[parentKey] || linkedPairs[pairKey] {
					continue
				}
				if pe.pkWidth >= len(childPK) {
					continue // same-width PK = shard
				}
				if !isPKPrefix(pe.pkCols, childPK) {
					continue
				}
				parent, ok := tablemap[parentKey]
				if !ok {
					continue
				}
				card := fkCardinality(pe.pkWidth, len(childPK), childFKCount, extraCols)
				relName := "implicit_pk_" + child.TableName + "_" + parent.TableName
				child.TableParents = append(child.TableParents, TableLink{
					LinkedSchema:  parent.TableSchema,
					LinkedTable:   parent.TableName,
					LocalColumns:  pe.pkCols,
					RemoteColumns: pe.pkCols,
					RelationName:  relName,
					Source:        RelationColumnNameMatch,
					Cardinality:   card,
				})
				parent.TableChildren = append(parent.TableChildren, TableLink{
					LinkedSchema:  child.TableSchema,
					LinkedTable:   child.TableName,
					LocalColumns:  pe.pkCols,
					RemoteColumns: pe.pkCols,
					RelationName:  relName,
					Source:        RelationColumnNameMatch,
					Cardinality:   card,
				})
				linkedPairs[pairKey] = true
				childFKCount++
			}
		}
	}

	// ── Pass 2: table-name-in-column-name inference ───────────────────────────
	// A column named {table}, {table}_id, id_{table}, {table}_fk, fk_{table}
	// — where {table} is the name of another table in the same schema — is
	// treated as an implicit FK to that table's PRIMARY KEY.
	// Also handles naive plurals: clients_id → client.
	//
	// Patterns (c = column name lowercased, t = parent table name):
	//   c == t                 exact:   client     → client
	//   c == t + "_id"                  client_id  → client
	//   c == "id_" + t                  id_client  → client
	//   c == t + "_fk"                  client_fk  → client
	//   c == "fk_" + t                  fk_client  → client
	//   above with t = singular(table)  clients_id → client  (strip trailing s)

	type parentMeta struct {
		table  string
		schema string
		pkCols []string
	}
	nameIndex := make(map[string]parentMeta) // schema\x00normalizedName → meta

	for _, t := range tablemap {
		var pkCols []string
		for _, idx := range t.TableIndexes {
			if idx.Name == "PRIMARY" {
				pkCols = make([]string, len(idx.Columns))
				for i, c := range idx.Columns {
					pkCols[i] = c.Name
				}
				break
			}
		}
		if len(pkCols) == 0 {
			continue
		}
		base := strings.ToLower(t.TableName)
		pm := parentMeta{t.TableName, t.TableSchema, pkCols}
		nameIndex[t.TableSchema+"\x00"+base] = pm
		if strings.HasSuffix(base, "s") {
			sing := strings.TrimSuffix(base, "s")
			if _, exists := nameIndex[t.TableSchema+"\x00"+sing]; !exists {
				nameIndex[t.TableSchema+"\x00"+sing] = pm
			}
		}
	}

	columnRefersTo := func(schema, col string) (parentMeta, bool) {
		c := strings.ToLower(col)
		for _, cand := range []string{
			strings.TrimSuffix(strings.TrimSuffix(c, "_id"), "_fk"),
			strings.TrimPrefix(strings.TrimPrefix(c, "id_"), "fk_"),
			c,
		} {
			cand = strings.Trim(cand, "_")
			if cand == "" {
				continue
			}
			if pm, ok := nameIndex[schema+"\x00"+cand]; ok {
				return pm, true
			}
		}
		return parentMeta{}, false
	}

	for _, child := range tablemap {
		explicitParents := make(map[string]bool, len(child.TableParents))
		for _, lk := range child.TableParents {
			explicitParents[lk.LinkedSchema+"."+lk.LinkedTable] = true
		}

		indexedCols := make(map[string]bool)
		for _, idx := range child.TableIndexes {
			for _, c := range idx.Columns {
				indexedCols[c.Name] = true
			}
		}
		extraCols := 0
		for _, c := range child.TableColumns {
			if !indexedCols[c.Name] {
				extraCols++
			}
		}
		childFKCount := len(child.TableParents)

		var childPKCols int
		for _, idx := range child.TableIndexes {
			if idx.Name == "PRIMARY" {
				childPKCols = len(idx.Columns)
				break
			}
		}

		for _, col := range child.TableColumns {
			pm, ok := columnRefersTo(child.TableSchema, col.Name)
			if !ok {
				continue
			}
			if pm.table == child.TableName {
				continue
			}
			parentKey := pm.schema + "." + pm.table
			pairKey := child.TableSchema + "\x00" + child.TableName + "\x00" + parentKey
			if explicitParents[parentKey] || linkedPairs[pairKey] {
				continue
			}
			parent, ok := tablemap[parentKey]
			if !ok {
				continue
			}
			card := fkCardinality(len(pm.pkCols), childPKCols, childFKCount, extraCols)
			relName := "implicit_col_" + child.TableName + "_" + parent.TableName
			child.TableParents = append(child.TableParents, TableLink{
				LinkedSchema:  parent.TableSchema,
				LinkedTable:   parent.TableName,
				LocalColumns:  []string{col.Name},
				RemoteColumns: pm.pkCols,
				RelationName:  relName,
				Source:        RelationColumnNameMatch,
				Cardinality:   card,
			})
			parent.TableChildren = append(parent.TableChildren, TableLink{
				LinkedSchema:  child.TableSchema,
				LinkedTable:   child.TableName,
				LocalColumns:  pm.pkCols,
				RemoteColumns: []string{col.Name},
				RelationName:  relName,
				Source:        RelationColumnNameMatch,
				Cardinality:   card,
			})
			linkedPairs[pairKey] = true
			childFKCount++
		}
	}

	return "", nil
}

func computeSizeWeights(tables []Table) {
	schemaTotal := make(map[string]int64, 4)
	for i := range tables {
		schemaTotal[tables[i].TableSchema] += tables[i].DataLength + tables[i].IndexLength
	}
	for i := range tables {
		total := schemaTotal[tables[i].TableSchema]
		if total > 0 {
			tables[i].SizeWeightPct = float64(tables[i].DataLength+tables[i].IndexLength) /
				float64(total) * 100.0
		}
	}
}

// ── Small private utilities ───────────────────────────────────────────────────

// fkCardinality applies the three-rule heuristic.
//
//	N-N : child has ≥2 FK constraints AND zero payload columns (junction table)
//	1-1 : every FK column is also part of the child's own PK
//	1-N : default
func fkCardinality(fkCols, childPKCols, childFKCount, childExtraCols int) Cardinality {
	if childFKCount >= 2 && childExtraCols == 0 {
		return CardinalityManyToMany
	}
	if fkCols > 0 && fkCols == childPKCols {
		return CardinalityOneToOne
	}
	return CardinalityOneToMany
}

// splitCSV splits a GROUP_CONCAT comma-separated list into a trimmed slice.
func splitCSV(s string) []string {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	return parts
}

// primaryKeyColsFor returns the ordered column names of the PRIMARY KEY of t,
// or nil if t has no primary key.
func primaryKeyColsFor(t *Table) []string {
	for _, idx := range t.TableIndexes {
		if idx.Name == "PRIMARY" {
			out := make([]string, len(idx.Columns))
			for i, c := range idx.Columns {
				out[i] = c.Name
			}
			return out
		}
	}
	return nil
}

// isPKPrefix returns true when parentPK is a prefix of (or equal to) childPK.
// Both slices must be in key-column order.
//
// Examples:
//
//	parent={id}        child={id}           → true  (exact match, 1-1)
//	parent={id}        child={id,type_id}   → true  (parent PK is leading part)
//	parent={id,ver}    child={id,ver,seq}   → true  (multi-col prefix)
//	parent={id}        child={other,id}     → false (id not at position 0)
//	parent={a,b}       child={a,c}          → false (b not at position 1 of child)
//	parent={id}        child={}             → false (child has no PK)
func isPKPrefix(parentPK, childPK []string) bool {
	if len(parentPK) == 0 || len(childPK) == 0 {
		return false
	}
	if len(parentPK) > len(childPK) {
		return false // parent PK has more cols than child PK — can't be a prefix
	}
	for i, col := range parentPK {
		if childPK[i] != col {
			return false
		}
	}
	return true
}

// parentIndexColsFor is retained for backward compatibility with any callers
// outside loadColumnMatchLinks. Prefer primaryKeyColsFor for new code.
func parentIndexColsFor(t *Table, colName string) []string {
	for _, idx := range t.TableIndexes {
		if !idx.Unique {
			continue
		}
		for _, c := range idx.Columns {
			if c.Name == colName {
				out := make([]string, len(idx.Columns))
				for i, ic := range idx.Columns {
					out[i] = ic.Name
				}
				return out
			}
		}
	}
	return nil
}

// ── PFS workload join-link discovery ─────────────────────────────────────────

// LoadPFSJoinLinks analyses the EXPLAIN plans captured in the last PFS snapshot
// and injects TableLink entries (Source = RelationWorkloadQuery) for every join
// pair it detects.
//
// How join pairs are detected:
//
//	EXPLAIN returns one row per table access, in driving order.
//	When a row's Ref column contains "schema.table.column" it means that row
//	was joined against a previously-driven table.  We pair the current table
//	with the referenced table to form one directed join edge.
//
// Weight formula:
//
//	raw(A,B) += execCount(digest) × rows_estimate(explain_row)
//	JoinWeightPct = raw(A,B) / Σ raw × 100
//
// execCounts maps digest → Exec_count from the live PFSQueriesMap so that
// high-frequency queries dominate the weight.
//
// If a link between the two tables already exists (FK or column-match),
// JoinWeightPct is merged onto it rather than creating a duplicate edge.
// New workload-only edges are created when no prior link exists.
// PFSQueryPlan is the subset of a cached EXPLAIN record that LoadPFSJoinLinks
// needs.  It is defined here in dbhelper so the function has no dependency on
// the cluster package (which itself imports dbhelper — avoiding a cycle).
// cluster.ApplyPFSJoinLinksToSchema converts []cluster.PFSExplainRecord into
// []PFSQueryPlan before calling this function.
type PFSQueryPlan struct {
	Digest     string    // PFS digest hash — key into execCounts
	SchemaName string    // default schema for unqualified table names
	Plan       []Explain // EXPLAIN rows in driving order
}

func LoadPFSJoinLinks(
	records []PFSQueryPlan,
	execCounts map[string]int64,
	tablemap map[string]*Table,
) {
	type pairKey struct{ a, b string } // always a ≤ b lexicographically

	raw := make(map[pairKey]float64)

	for _, rec := range records {
		if len(rec.Plan) < 2 {
			continue // single-table access — nothing to join
		}
		execCount := execCounts[rec.Digest] // 0 → weight 0, still safe
		schema := rec.SchemaName

		// Build a driving-order list of (resolvedKey, rowEstimate) from the plan.
		type planRow struct {
			key  string // "schema.table"
			rows int64
		}
		driven := make([]planRow, 0, len(rec.Plan))
		for _, ep := range rec.Plan {
			tbl := ep.Table.String
			if tbl == "" || strings.HasPrefix(tbl, "<") {
				// Skip derived tables, subquery materialisations, UNION results.
				continue
			}
			key := schema + "." + tbl
			var rowEst int64
			if ep.Rows.Valid && ep.Rows.String != "" {
				fmt.Sscanf(ep.Rows.String, "%d", &rowEst)
			}
			driven = append(driven, planRow{key, rowEst})
		}

		// For each non-driving row, check whether its Ref column points back to
		// a previously-seen table.  Ref format produced by MySQL/MariaDB:
		//   "db.table.column"   — join to a specific column of a prior table
		//   "const"             — constant comparison, not a join
		//   "func"              — expression, not a join
		//   ""                  — full scan / no reference
		for i := 1; i < len(driven); i++ {
			ep := rec.Plan[i]
			ref := ep.Ref.String
			if ref == "" || ref == "const" || ref == "func" {
				continue
			}

			// Ref may be a comma-separated list when a composite key is used.
			// Each component has the same "db.tbl.col" structure — we only need
			// the table part, so take the first component.
			firstRef := strings.SplitN(ref, ",", 2)[0]
			parts := strings.Split(strings.TrimSpace(firstRef), ".")
			if len(parts) < 2 {
				continue // cannot resolve to a schema.table pair
			}
			refKey := parts[0] + "." + parts[1]

			// Confirm both sides exist in tablemap before accumulating weight.
			if _, ok := tablemap[refKey]; !ok {
				continue
			}
			if _, ok := tablemap[driven[i].key]; !ok {
				continue
			}
			if refKey == driven[i].key {
				continue // self-join — skip
			}

			pk := pairKey{refKey, driven[i].key}
			if pk.b < pk.a {
				pk.a, pk.b = pk.b, pk.a
			}

			// Weight: number of executions × rows touched on this join side.
			raw[pk] += float64(execCount) * float64(driven[i].rows)
		}
	}

	if len(raw) == 0 {
		return
	}

	// Normalise raw weights to a percentage of the total join workload.
	total := 0.0
	for _, w := range raw {
		total += w
	}
	if total == 0 {
		return
	}
	for pair, w := range raw {
		attachJoinWeight(tablemap, pair.a, pair.b, w/total*100.0)
	}
}

// attachJoinWeight sets JoinWeightPct on the TableLink edge between keyA and
// keyB (both in "schema.table" form).
//
// Priority:
//  1. Enrich an existing TableParents edge on tA pointing to tB, and mirror it
//     on tB.TableChildren.
//  2. Enrich an existing TableChildren edge on tA pointing to tB, and mirror it
//     on tB.TableParents.
//  3. Create brand-new RelationWorkloadQuery edges on both sides when no prior
//     link exists (pure workload-discovered relationship).
//
// The function is intentionally idempotent: calling it twice with the same pair
// overwrites the previous pct rather than doubling it.
func attachJoinWeight(tablemap map[string]*Table, keyA, keyB string, pct float64) {
	partsA := strings.SplitN(keyA, ".", 2)
	partsB := strings.SplitN(keyB, ".", 2)
	if len(partsA) < 2 || len(partsB) < 2 {
		return
	}
	schemaA, tableA := partsA[0], partsA[1]
	schemaB, tableB := partsB[0], partsB[1]

	tA, okA := tablemap[keyA]
	tB, okB := tablemap[keyB]
	if !okA || !okB {
		return
	}

	// ── 1. tA.TableParents → tB ──────────────────────────────────────────────
	for i := range tA.TableParents {
		lk := &tA.TableParents[i]
		if lk.LinkedSchema == schemaB && lk.LinkedTable == tableB {
			lk.JoinWeightPct = pct
			// Mirror on tB.TableChildren.
			for j := range tB.TableChildren {
				mlk := &tB.TableChildren[j]
				if mlk.LinkedSchema == schemaA && mlk.LinkedTable == tableA {
					mlk.JoinWeightPct = pct
					break
				}
			}
			return
		}
	}

	// ── 2. tA.TableChildren → tB ─────────────────────────────────────────────
	for i := range tA.TableChildren {
		lk := &tA.TableChildren[i]
		if lk.LinkedSchema == schemaB && lk.LinkedTable == tableB {
			lk.JoinWeightPct = pct
			// Mirror on tB.TableParents.
			for j := range tB.TableParents {
				mlk := &tB.TableParents[j]
				if mlk.LinkedSchema == schemaA && mlk.LinkedTable == tableA {
					mlk.JoinWeightPct = pct
					break
				}
			}
			return
		}
	}

	// ── 3. No prior link — create workload-only edges ─────────────────────────
	relName := "workload_" + tableA + "_" + tableB
	tA.TableChildren = append(tA.TableChildren, TableLink{
		LinkedSchema:  schemaB,
		LinkedTable:   tableB,
		RelationName:  relName,
		Source:        RelationWorkloadQuery,
		Cardinality:   CardinalityOneToMany, // conservative default
		JoinWeightPct: pct,
	})
	tB.TableParents = append(tB.TableParents, TableLink{
		LinkedSchema:  schemaA,
		LinkedTable:   tableA,
		RelationName:  relName,
		Source:        RelationWorkloadQuery,
		Cardinality:   CardinalityOneToMany,
		JoinWeightPct: pct,
	})
}

// CreateDatabaseIfNotExists creates a schema for an application (#1870); the
// identifier is validated then quoted, the statement is returned for the SQL log.
func CreateDatabaseIfNotExists(db ContextExecer, schema string) (string, error) {
	if err := ValidateIdentifier(schema); err != nil {
		return "", fmt.Errorf("invalid schema name: %w", err)
	}
	query := "CREATE DATABASE IF NOT EXISTS " + QuoteMySQLIdentifier(schema)
	_, err := db.ExecContext(context.Background(), query)
	return query, err
}

// GaleraSSTPrivileges are the global privileges mariabackup/xtrabackup needs on the
// donor of a Galera SST: BINLOG MONITOR replaced REPLICATION CLIENT in MariaDB 10.5.
func GaleraSSTPrivileges(myver *version.Version) string {
	if myver.IsMariaDB() && myver.GreaterEqual("10.5") {
		return "RELOAD, PROCESS, LOCK TABLES, BINLOG MONITOR"
	}
	return "RELOAD, PROCESS, LOCK TABLES, REPLICATION CLIENT"
}

// CreateSocketAuthUser creates user@localhost authenticated by the OS user of the
// connecting process (MariaDB unix_socket, MySQL auth_socket), so no password exists
// to leak, and grants it privileges on *.* (#1960). IF NOT EXISTS: the statement
// replicates (Galera TOI) and an existing account is kept as it is.
func CreateSocketAuthUser(db *sqlx.DB, myver *version.Version, user_name string, privileges string) (string, error) {
	if err := ValidateIdentifier(user_name); err != nil {
		return "", fmt.Errorf("invalid username: %w", err)
	}
	via := "VIA unix_socket"
	if !myver.IsMariaDB() {
		via = "WITH auth_socket"
	}
	account := QuoteMySQLIdentifier(user_name) + "@'localhost'"
	query := "CREATE USER IF NOT EXISTS " + account + " IDENTIFIED " + via
	if _, err := db.Exec(query); err != nil {
		return query, err
	}
	grant := "GRANT " + privileges + " ON *.* TO " + account
	_, err := db.Exec(grant)
	return query + ";" + grant, err
}

// GaleraSSTAccountInitSQL is the datadir-init SQL of the Galera SST account on MariaDB
// (#1960): run by the image entrypoint from /docker-entrypoint-initdb.d when the datadir
// is created, before Galera starts, so the bootstrap node, the donor of the first SSTs,
// holds the account from its first second and the joiners receive it with the copy.
// REPLICATION CLIENT is the alias MariaDB 10.5+ keeps for BINLOG MONITOR: one file for
// every version, the monitor's CheckGaleraSSTAccount stays the safety net.
func GaleraSSTAccountInitSQL(user_name string) (string, error) {
	if err := ValidateIdentifier(user_name); err != nil {
		return "", fmt.Errorf("invalid username: %w", err)
	}
	account := QuoteMySQLIdentifier(user_name) + "@'localhost'"
	return "CREATE USER IF NOT EXISTS " + account + " IDENTIFIED VIA unix_socket;\n" +
		"GRANT RELOAD, PROCESS, LOCK TABLES, REPLICATION CLIENT ON *.* TO " + account + ";\n", nil
}

// IsCachingSha2Hash tells whether an authentication string is a caching_sha2_password hash (MySQL
// 8.0+, the only plugin from 8.4): "$A$" and a 3-digit rounds count. ProxySQL cannot use such a
// hash, neither to check a client's login nor to log in to the backend for it (#2360).
func IsCachingSha2Hash(authString string) bool {
	return len(authString) > 7 && strings.HasPrefix(authString, "$A$") && authString[6] == '$'
}
