// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package dbhelper

import (
	"context"
	"errors"
	"hash/crc64"
	"regexp"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/utils/version"
)

func TestAnalyzeTable(t *testing.T) {
	tests := []struct {
		name          string
		flavor        string
		versionStr    string
		table         string
		nobinlog      bool
		persistent    bool
		columns       string
		indexes       string
		expectedQuery string
		expectedErr   string
	}{
		{
			name:          "qualified table",
			flavor:        "MariaDB",
			versionStr:    "10.3.12-MariaDB",
			table:         "app.users",
			nobinlog:      false,
			persistent:    false,
			columns:       "",
			indexes:       "",
			expectedQuery: "ANALYZE TABLE `app`.`users`",
			expectedErr:   "",
		},
		{
			name:          "unqualified table",
			flavor:        "MariaDB",
			versionStr:    "10.5.2-MariaDB",
			table:         "metrics",
			nobinlog:      false,
			persistent:    false,
			columns:       "",
			indexes:       "",
			expectedQuery: "ANALYZE TABLE `metrics`",
			expectedErr:   "",
		},
		{
			name:          "persistent columns without indexes errors",
			flavor:        "MariaDB",
			versionStr:    "10.4.1-MariaDB",
			table:         "app.audit",
			nobinlog:      false,
			persistent:    true,
			columns:       "col1",
			indexes:       "",
			expectedQuery: "",
			expectedErr:   "persistent requires both columns and indexes",
		},
		{
			name:          "persistent indexes without columns errors",
			flavor:        "MariaDB",
			versionStr:    "10.4.1-MariaDB",
			table:         "app.audit",
			nobinlog:      false,
			persistent:    true,
			columns:       "",
			indexes:       "idx_audit",
			expectedQuery: "",
			expectedErr:   "persistent requires both columns and indexes",
		},
		{
			name:          "persistent columns and indexes",
			flavor:        "MariaDB",
			versionStr:    "10.4.1-MariaDB",
			table:         "app.audit",
			nobinlog:      false,
			persistent:    true,
			columns:       "col1,col2",
			indexes:       "idx_audit,idx_more",
			expectedQuery: "ANALYZE TABLE `app`.`audit` PERSISTENT FOR COLUMNS (`col1`,`col2`) INDEXES (`idx_audit`,`idx_more`)",
			expectedErr:   "",
		},
		{
			name:          "persistent all with local",
			flavor:        "MariaDB",
			versionStr:    "10.5.2-MariaDB",
			table:         "metrics",
			nobinlog:      true,
			persistent:    true,
			columns:       "ALL",
			indexes:       "",
			expectedQuery: "ANALYZE LOCAL TABLE `metrics` PERSISTENT FOR ALL",
			expectedErr:   "",
		},
		{
			name:          "persistent empty lists",
			flavor:        "MariaDB",
			versionStr:    "10.4.1-MariaDB",
			table:         "app.audit",
			nobinlog:      false,
			persistent:    true,
			columns:       "",
			indexes:       "",
			expectedQuery: "",
			expectedErr:   "persistent requires columns and indexes",
		},
		{
			name:          "persistent ignored on 10.4.0",
			flavor:        "MariaDB",
			versionStr:    "10.4.0-MariaDB",
			table:         "app.audit",
			nobinlog:      false,
			persistent:    true,
			columns:       "col1",
			indexes:       "idx_audit",
			expectedQuery: "ANALYZE TABLE `app`.`audit`",
			expectedErr:   "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ver, _ := version.NewVersionFromString(tt.flavor, tt.versionStr)
			if ver == nil {
				t.Fatalf("failed to build version from %q", tt.versionStr)
			}

			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatalf("failed to create sqlmock: %v", err)
			}
			defer db.Close()

			sqlxdb := sqlx.NewDb(db, "sqlmock")
			if tt.expectedErr == "" {
				mock.ExpectExec(regexp.QuoteMeta(tt.expectedQuery)).WillReturnResult(sqlmock.NewResult(0, 1))
			}

			query, err := AnalyzeTable(sqlxdb, ver, tt.table, tt.nobinlog, tt.persistent, tt.columns, tt.indexes)
			if tt.expectedErr != "" {
				if err == nil {
					t.Fatalf("expected error %q", tt.expectedErr)
				}
				if !strings.Contains(err.Error(), tt.expectedErr) {
					t.Fatalf("unexpected error: %v", err)
				}
			} else {
				if err != nil {
					t.Fatalf("AnalyzeTable returned error: %v", err)
				}
				if query != tt.expectedQuery {
					t.Fatalf("AnalyzeTable query = %q, want %q", query, tt.expectedQuery)
				}
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unmet sqlmock expectations: %v", err)
			}
		})
	}
}

func TestAnalyzeTableRejectsMultiDot(t *testing.T) {
	ver, _ := version.NewVersionFromString("MariaDB", "10.4.1-MariaDB")
	if ver == nil {
		t.Fatalf("failed to build version")
	}

	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer db.Close()

	sqlxdb := sqlx.NewDb(db, "sqlmock")
	_, err = AnalyzeTable(sqlxdb, ver, "a.b.c", false, false, "", "")
	if err == nil {
		t.Fatalf("expected error for multi-dot table name")
	}
	if !strings.Contains(err.Error(), "too many qualifiers") {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sqlmock expectations: %v", err)
	}
}

func TestAnalyzeTableRejectsInvalidTableName(t *testing.T) {
	ver, _ := version.NewVersionFromString("MariaDB", "10.4.1-MariaDB")
	if ver == nil {
		t.Fatalf("failed to build version")
	}

	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer db.Close()

	sqlxdb := sqlx.NewDb(db, "sqlmock")
	_, err = AnalyzeTable(sqlxdb, ver, "bad;name", false, false, "", "")
	if err == nil {
		t.Fatalf("expected error for invalid table name")
	}
	if !strings.Contains(err.Error(), "invalid table name") {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sqlmock expectations: %v", err)
	}
}

func TestGetTablesQueryAlignment(t *testing.T) {
	ver, _ := version.NewVersionFromString("MariaDB", "10.4.1-MariaDB")
	if ver == nil {
		t.Fatalf("failed to build version")
	}

	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer db.Close()

	sqlxdb := sqlx.NewDb(db, "sqlmock")

	schema := "testdb"
	table := "widgets"
	crcTable := crc64.MakeTable(0xC96C5795D7870F42)

	expectedTable := Table{
		TableSchema:    schema,
		TableName:      table,
		Engine:         "InnoDB",
		TableType:      "BASE TABLE",
		RowFormat:      "Dynamic",
		TableCollation: "utf8mb4_general_ci",
		CreateOptions:  "",
		TableComment:   "",
		AutoIncrement:  0,
		TableRows:      1,
		DataLength:     1024,
		IndexLength:    0,
		TableColumns: []Column{
			{
				Name:     "id",
				Type:     "int(11)",
				Nullable: false,
				Extra:    "",
			},
		},
		TableIndexes: []Index{
			{
				Name:   "PRIMARY",
				Unique: true,
				Type:   "BTREE",
				Columns: []IndexColumn{
					{Name: "id"},
				},
			},
		},
	}
	expectedTable.HashColumns(crcTable)
	expectedTable.HashIndexes(crcTable)
	expectedTable.HashTableCrc(crcTable)
	expectedCRC := expectedTable.TableCrc

	tablesSQL := tablesQueryAll(ver)
	// No ExpectExec for "SET SESSION information_schema_stats_expiry = 0":
	// that variable is MySQL-8.0-only, and applyInformationSchemaStatsExpiry
	// skips it entirely for MariaDB (the version built above), going
	// straight to the table Query below.
	// the tables listed from their definitions first (no Spider table: one read of every table)
	mock.ExpectQuery(regexp.QuoteMeta("SELECT table_schema, table_name, COALESCE(engine, ''), table_type")).
		WillReturnRows(sqlmock.NewRows([]string{"s", "t", "e", "ty"}).AddRow(schema, table, "InnoDB", "BASE TABLE"))
	mock.ExpectQuery(regexp.QuoteMeta(tablesSQL)).
		WillReturnRows(sqlmock.NewRows([]string{
			"table_schema",
			"table_name",
			"engine",
			"table_type",
			"row_format",
			"table_collation",
			"create_options",
			"table_comment",
			"auto_increment",
			"table_rows",
			"data_length",
			"index_length",
			"data_free",
			"avg_row_length",
		}).AddRow(schema, table, "InnoDB", "BASE TABLE", "Dynamic", "utf8mb4_general_ci", "", "", 0, 1, 1024, 0, 0, 0))

	columnsSQL := columnDefQueryAll(ver)
	mock.ExpectQuery(regexp.QuoteMeta(columnsSQL)).
		WillReturnRows(sqlmock.NewRows([]string{"table_schema", "table_name", "ordinal_position", "column_name", "column_type", "is_nullable", "column_default", "extra", "character_set_name", "collation_name"}).
			AddRow(schema, table, 1, "id", "INT(11)", "NO", nil, "", nil, nil))

	indexesSQL := indexDefQueryAll(ver)
	mock.ExpectQuery(regexp.QuoteMeta(indexesSQL)).
		WillReturnRows(sqlmock.NewRows([]string{"table_schema", "table_name", "index_name", "non_unique", "index_type", "seq_in_index", "column_name", "sub_part"}).
			AddRow(schema, table, "PRIMARY", 0, "BTREE", 1, "id", nil))

	mapTables, listTables, _, err := GetTables(sqlxdb, ver, true, true, 30)
	if err != nil {
		t.Fatalf("GetTables returned error: %v", err)
	}

	if len(mapTables) != 1 {
		t.Fatalf("expected 1 table in map, got %d", len(mapTables))
	}
	if len(listTables) != 1 {
		t.Fatalf("expected 1 table in list, got %d", len(listTables))
	}

	tableKey := schema + "." + table
	resultTable, ok := mapTables[tableKey]
	if !ok {
		t.Fatalf("expected table %s in map", tableKey)
	}
	if resultTable.TableCrc != expectedCRC {
		t.Fatalf("expected crc %d, got %d", expectedCRC, resultTable.TableCrc)
	}
	if resultTable.TableType != "BASE TABLE" {
		t.Fatalf("expected table type BASE TABLE, got %s", resultTable.TableType)
	}
	if resultTable.RowFormat != "Dynamic" {
		t.Fatalf("expected row format Dynamic, got %s", resultTable.RowFormat)
	}
	if resultTable.TableCollation != "utf8mb4_general_ci" {
		t.Fatalf("expected table collation utf8mb4_general_ci, got %s", resultTable.TableCollation)
	}
	if resultTable.CreateOptions != "" {
		t.Fatalf("expected empty create options, got %s", resultTable.CreateOptions)
	}
	if resultTable.TableComment != "" {
		t.Fatalf("expected empty table comment, got %s", resultTable.TableComment)
	}
	if resultTable.AutoIncrement != 0 {
		t.Fatalf("expected auto_increment 0, got %d", resultTable.AutoIncrement)
	}
	if len(resultTable.TableColumns) != 1 {
		t.Fatalf("expected 1 column, got %d", len(resultTable.TableColumns))
	}
	if resultTable.TableColumns[0].Name != "id" {
		t.Fatalf("expected column name id, got %s", resultTable.TableColumns[0].Name)
	}
	if resultTable.TableColumns[0].Type != "int(11)" {
		t.Fatalf("expected column type int(11), got %s", resultTable.TableColumns[0].Type)
	}
	if len(resultTable.TableIndexes) != 1 {
		t.Fatalf("expected 1 index, got %d", len(resultTable.TableIndexes))
	}
	if resultTable.TableIndexes[0].Name != "PRIMARY" {
		t.Fatalf("expected index name PRIMARY, got %s", resultTable.TableIndexes[0].Name)
	}
	if !resultTable.TableIndexes[0].Unique {
		t.Fatalf("expected PRIMARY index to be unique")
	}
	if resultTable.TableIndexes[0].Type != "BTREE" {
		t.Fatalf("expected index type BTREE, got %s", resultTable.TableIndexes[0].Type)
	}
	if len(resultTable.TableIndexes[0].Columns) != 1 {
		t.Fatalf("expected 1 index column, got %d", len(resultTable.TableIndexes[0].Columns))
	}
	if resultTable.TableIndexes[0].Columns[0].Name != "id" {
		t.Fatalf("expected index column name id, got %s", resultTable.TableIndexes[0].Columns[0].Name)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sqlmock expectations: %v", err)
	}
}

func TestAnalyzeTableRejectsInvalidPersistentColumns(t *testing.T) {
	ver, _ := version.NewVersionFromString("MariaDB", "10.4.1-MariaDB")
	if ver == nil {
		t.Fatalf("failed to build version")
	}

	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer db.Close()

	sqlxdb := sqlx.NewDb(db, "sqlmock")
	_, err = AnalyzeTable(sqlxdb, ver, "app.audit", false, true, "col1;DROP", "idx_audit")
	if err == nil {
		t.Fatalf("expected error for invalid column list")
	}
	if !strings.Contains(err.Error(), "invalid column") {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sqlmock expectations: %v", err)
	}
}

func TestAnalyzeTableRejectsInvalidPersistentIndexes(t *testing.T) {
	ver, _ := version.NewVersionFromString("MariaDB", "10.4.1-MariaDB")
	if ver == nil {
		t.Fatalf("failed to build version")
	}

	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer db.Close()

	sqlxdb := sqlx.NewDb(db, "sqlmock")
	_, err = AnalyzeTable(sqlxdb, ver, "app.audit", false, true, "col1", "idx;DROP")
	if err == nil {
		t.Fatalf("expected error for invalid index list")
	}
	if !strings.Contains(err.Error(), "invalid index") {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sqlmock expectations: %v", err)
	}
}

// GetUserAuthConn tests -- GetUserAuthConn is the restore-time-truth
// counterpart to GetUsers above (schema.go), so its tests live here too.

func userAuthRows(hash string) *sqlmock.Rows {
	return sqlmock.NewRows([]string{"password"}).AddRow(hash)
}

func TestGetUserAuthConnMySQLUsesAuthenticationString(t *testing.T) {
	conn, mock, closeFn := newPluginTestConn(t)
	defer closeFn()

	myver := &version.Version{Flavor: "MySQL", Major: 8, Minor: 0}
	const query = "SELECT authentication_string FROM mysql.user WHERE user = ? AND host = ? LIMIT 1"
	mock.ExpectQuery(regexp.QuoteMeta(query)).
		WithArgs("root", "localhost").
		WillReturnRows(userAuthRows("*HASH1"))

	hash, exists, err := GetUserAuthConn(context.Background(), conn, "root", "localhost", myver)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !exists {
		t.Fatal("expected exists=true")
	}
	if hash != "*HASH1" {
		t.Fatalf("expected hash *HASH1, got %q", hash)
	}
}

func TestGetUserAuthConnMariaDB104UsesPassword(t *testing.T) {
	conn, mock, closeFn := newPluginTestConn(t)
	defer closeFn()

	myver := &version.Version{Flavor: "MariaDB", Major: 10, Minor: 5}
	const query = "SELECT u.password FROM mysql.user u WHERE u.user = ? AND u.host = ? LIMIT 1"
	mock.ExpectQuery(regexp.QuoteMeta(query)).
		WithArgs("root", "localhost").
		WillReturnRows(userAuthRows("*HASH2"))

	hash, exists, err := GetUserAuthConn(context.Background(), conn, "root", "localhost", myver)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !exists {
		t.Fatal("expected exists=true")
	}
	if hash != "*HASH2" {
		t.Fatalf("expected hash *HASH2, got %q", hash)
	}
}

func TestGetUserAuthConnOldMariaDBUsesPlainPassword(t *testing.T) {
	conn, mock, closeFn := newPluginTestConn(t)
	defer closeFn()

	myver := &version.Version{Flavor: "MariaDB", Major: 10, Minor: 1}
	const query = "SELECT password FROM mysql.user WHERE user = ? AND host = ? LIMIT 1"
	mock.ExpectQuery(regexp.QuoteMeta(query)).
		WithArgs("app", "%").
		WillReturnRows(userAuthRows("*HASH3"))

	hash, exists, err := GetUserAuthConn(context.Background(), conn, "app", "%", myver)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !exists {
		t.Fatal("expected exists=true")
	}
	if hash != "*HASH3" {
		t.Fatalf("expected hash *HASH3, got %q", hash)
	}
}

func TestGetUserAuthConnOldMySQLUsesPlainPassword(t *testing.T) {
	conn, mock, closeFn := newPluginTestConn(t)
	defer closeFn()

	myver := &version.Version{Flavor: "MySQL", Major: 5, Minor: 6}
	const query = "SELECT password FROM mysql.user WHERE user = ? AND host = ? LIMIT 1"
	mock.ExpectQuery(regexp.QuoteMeta(query)).
		WithArgs("app", "%").
		WillReturnRows(userAuthRows("*HASH4"))

	hash, exists, err := GetUserAuthConn(context.Background(), conn, "app", "%", myver)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !exists {
		t.Fatal("expected exists=true")
	}
	if hash != "*HASH4" {
		t.Fatalf("expected hash *HASH4, got %q", hash)
	}
}

func TestGetUserAuthConnNotFound(t *testing.T) {
	conn, mock, closeFn := newPluginTestConn(t)
	defer closeFn()

	myver := &version.Version{Flavor: "MySQL", Major: 8, Minor: 0}
	const query = "SELECT authentication_string FROM mysql.user WHERE user = ? AND host = ? LIMIT 1"
	mock.ExpectQuery(regexp.QuoteMeta(query)).
		WithArgs("ghost", "localhost").
		WillReturnRows(sqlmock.NewRows([]string{"password"}))

	hash, exists, err := GetUserAuthConn(context.Background(), conn, "ghost", "localhost", myver)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if exists {
		t.Fatal("expected exists=false")
	}
	if hash != "" {
		t.Fatalf("expected empty hash, got %q", hash)
	}
}

func TestGetUserAuthConnPostgreSQLUnsupported(t *testing.T) {
	conn, _, closeFn := newPluginTestConn(t)
	defer closeFn()

	myver := &version.Version{Flavor: "PostgreSQL"}
	_, exists, err := GetUserAuthConn(context.Background(), conn, "root", "localhost", myver)
	if err == nil {
		t.Fatal("expected an error for PostgreSQL, got nil")
	}
	if exists {
		t.Fatal("expected exists=false on error")
	}
}

func TestGetUserAuthConnQueryErrorIsWrapped(t *testing.T) {
	conn, mock, closeFn := newPluginTestConn(t)
	defer closeFn()

	myver := &version.Version{Flavor: "MySQL", Major: 8, Minor: 0}
	const query = "SELECT authentication_string FROM mysql.user WHERE user = ? AND host = ? LIMIT 1"
	mock.ExpectQuery(regexp.QuoteMeta(query)).
		WithArgs("root", "localhost").
		WillReturnError(context.DeadlineExceeded)

	_, _, err := GetUserAuthConn(context.Background(), conn, "root", "localhost", myver)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected the wrapped error to unwrap to context.DeadlineExceeded, got: %v", err)
	}
}

// eventChecksumColumns are the columns of eventChecksumQuery.
var eventChecksumColumns = []string{"schema", "name", "definer", "status", "event_type", "execute_at", "interval_value", "interval_field",
	"starts", "ends", "on_completion", "sql_mode", "time_zone", "body_md5"}

func TestGetEventChecksums(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer db.Close()
	sqlxdb := sqlx.NewDb(db, "sqlmock")
	mariadb := &version.Version{Flavor: "MariaDB", Major: 10, Minor: 11}

	mock.ExpectQuery(regexp.QuoteMeta(eventChecksumQuery)).WithArgs("", "", "", 10000).WillReturnRows(sqlmock.NewRows(eventChecksumColumns).
		AddRow("app", "purge", "root@%", "ENABLED", "RECURRING", "", "1", "DAY", "2030-01-01 00:00:00", "", "PRESERVE", "STRICT_TRANS_TABLES", "SYSTEM", "3c2a8f0e6c0d5e0f1b2a3c4d5e6f7a8b").
		AddRow("app", "purge_copy", "root@%", "SLAVESIDE_DISABLED", "RECURRING", "", "1", "DAY", "2030-01-01 00:00:00", "", "PRESERVE", "STRICT_TRANS_TABLES", "SYSTEM", "3c2a8f0e6c0d5e0f1b2a3c4d5e6f7a8b").
		AddRow("app", "off", "app@%", "DISABLED", "ONE TIME", "2030-06-01 00:00:00", "", "", "", "", "NOT PRESERVE", "", "+00:00", "9e1f8c2b7a6d5e4f3a2b1c0d9e8f7a6b"))
	if !strings.Contains(eventChecksumQuery, "MD5(CONVERT(EVENT_DEFINITION USING utf8mb4))") || strings.Contains(strings.ReplaceAll(eventChecksumQuery, "MD5(CONVERT(EVENT_DEFINITION", ""), "EVENT_DEFINITION") {
		t.Fatalf("the body must only be read as its server-side MD5: %s", eventChecksumQuery)
	}
	events, _, err := GetEventChecksums(sqlxdb, mariadb, 5, 10000, 10000)
	if err != nil || len(events) != 3 {
		t.Fatalf("GetEventChecksums = %+v, %v", events, err)
	}
	if events[0].Db != "app" || events[0].Name != "purge" || events[0].Definer != "root@%" || events[0].Status != EventStatusActive || events[0].DefinitionCrc64 == 0 {
		t.Fatalf("first event = %+v", events[0])
	}
	// a replicated copy: its own replica-side disabled class, the same definition
	if events[1].Status != EventStatusReplicaSide || events[1].DefinitionCrc64 != events[0].DefinitionCrc64 {
		t.Fatalf("a replicated copy of the same event must compare equal: %+v vs %+v", events[1], events[0])
	}
	if events[2].Status != EventStatusDisabled || events[2].DefinitionCrc64 == events[0].DefinitionCrc64 {
		t.Fatalf("third event = %+v", events[2])
	}

	mock.ExpectQuery(regexp.QuoteMeta("FROM information_schema.EVENTS")).WithArgs("", "", "", 10000).WillReturnError(errors.New("access denied"))
	if events, _, err := GetEventChecksums(sqlxdb, mariadb, 5, 10000, 10000); err == nil || events != nil {
		t.Fatalf("a failed read must return the error and no list (never an empty one): %+v, %v", events, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sqlmock expectations: %v", err)
	}

	// PostgreSQL: unsupported, no query sent
	if _, _, err := GetEventChecksums(sqlxdb, &version.Version{Flavor: "PostgreSQL", Major: 16}, 5, 10000, 10000); !errors.Is(err, ErrEventsUnsupported) {
		t.Fatalf("PostgreSQL must be unsupported, got %v", err)
	}
}

func TestGetEventChecksumsPages(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer db.Close()
	sqlxdb := sqlx.NewDb(db, "sqlmock")
	mariadb := &version.Version{Flavor: "MariaDB", Major: 10, Minor: 11}

	// The second page starts strictly after app.b: every event is returned,
	// while no one database result set exceeds the page size.
	mock.ExpectQuery(regexp.QuoteMeta(eventChecksumQuery)).WithArgs("", "", "", 2).WillReturnRows(sqlmock.NewRows(eventChecksumColumns).
		AddRow("app", "a", "root@%", "ENABLED", "ONE TIME", "", "", "", "", "", "PRESERVE", "", "SYSTEM", "a").
		AddRow("app", "b", "root@%", "ENABLED", "ONE TIME", "", "", "", "", "", "PRESERVE", "", "SYSTEM", "b"))
	mock.ExpectQuery(regexp.QuoteMeta(eventChecksumQuery)).WithArgs("app", "app", "b", 2).WillReturnRows(sqlmock.NewRows(eventChecksumColumns).
		AddRow("app", "c", "root@%", "ENABLED", "ONE TIME", "", "", "", "", "", "PRESERVE", "", "SYSTEM", "c"))

	events, _, err := GetEventChecksums(sqlxdb, mariadb, 5, 2, 10000)
	if err != nil || len(events) != 3 || events[0].Name != "a" || events[1].Name != "b" || events[2].Name != "c" {
		t.Fatalf("GetEventChecksums pages = %+v, %v", events, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sqlmock expectations: %v", err)
	}
}

func TestGetEventChecksumsPageFailureReturnsNoList(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer db.Close()
	sqlxdb := sqlx.NewDb(db, "sqlmock")
	mariadb := &version.Version{Flavor: "MariaDB", Major: 10, Minor: 11}

	mock.ExpectQuery(regexp.QuoteMeta(eventChecksumQuery)).WithArgs("", "", "", 2).WillReturnRows(sqlmock.NewRows(eventChecksumColumns).
		AddRow("app", "a", "root@%", "ENABLED", "ONE TIME", "", "", "", "", "", "PRESERVE", "", "SYSTEM", "a").
		AddRow("app", "b", "root@%", "ENABLED", "ONE TIME", "", "", "", "", "", "PRESERVE", "", "SYSTEM", "b"))
	mock.ExpectQuery(regexp.QuoteMeta(eventChecksumQuery)).WithArgs("app", "app", "b", 2).WillReturnError(errors.New("page two unavailable"))

	if events, _, err := GetEventChecksums(sqlxdb, mariadb, 5, 2, 10000); err == nil || events != nil {
		t.Fatalf("a failed page must return no partial list, got %+v, %v", events, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sqlmock expectations: %v", err)
	}
}

func TestGetEventChecksumsLimitExceededReturnsNoList(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer db.Close()
	sqlxdb := sqlx.NewDb(db, "sqlmock")
	mariadb := &version.Version{Flavor: "MariaDB", Major: 10, Minor: 11}

	// The first query fills the two-event snapshot. The next one asks for only
	// one row so an exact-limit catalog succeeds while a larger one is rejected.
	mock.ExpectQuery(regexp.QuoteMeta(eventChecksumQuery)).WithArgs("", "", "", 2).WillReturnRows(sqlmock.NewRows(eventChecksumColumns).
		AddRow("app", "a", "root@%", "ENABLED", "ONE TIME", "", "", "", "", "", "PRESERVE", "", "SYSTEM", "a").
		AddRow("app", "b", "root@%", "ENABLED", "ONE TIME", "", "", "", "", "", "PRESERVE", "", "SYSTEM", "b"))
	mock.ExpectQuery(regexp.QuoteMeta(eventChecksumQuery)).WithArgs("app", "app", "b", 1).WillReturnRows(sqlmock.NewRows(eventChecksumColumns).
		AddRow("app", "c", "root@%", "ENABLED", "ONE TIME", "", "", "", "", "", "PRESERVE", "", "SYSTEM", "c"))

	if events, _, err := GetEventChecksums(sqlxdb, mariadb, 5, 2, 2); events != nil || !errors.Is(err, ErrEventChecksumLimitExceeded) {
		t.Fatalf("over-limit collection = %+v, %v; want no list and ErrEventChecksumLimitExceeded", events, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sqlmock expectations: %v", err)
	}
}

func TestGetEventChecksumsExactLimitSucceeds(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer db.Close()
	sqlxdb := sqlx.NewDb(db, "sqlmock")
	mariadb := &version.Version{Flavor: "MariaDB", Major: 10, Minor: 11}

	mock.ExpectQuery(regexp.QuoteMeta(eventChecksumQuery)).WithArgs("", "", "", 2).WillReturnRows(sqlmock.NewRows(eventChecksumColumns).
		AddRow("app", "a", "root@%", "ENABLED", "ONE TIME", "", "", "", "", "", "PRESERVE", "", "SYSTEM", "a").
		AddRow("app", "b", "root@%", "ENABLED", "ONE TIME", "", "", "", "", "", "PRESERVE", "", "SYSTEM", "b"))
	mock.ExpectQuery(regexp.QuoteMeta(eventChecksumQuery)).WithArgs("app", "app", "b", 1).WillReturnRows(sqlmock.NewRows(eventChecksumColumns))

	events, _, err := GetEventChecksums(sqlxdb, mariadb, 5, 2, 2)
	if err != nil || len(events) != 2 {
		t.Fatalf("exact-limit collection = %+v, %v", events, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sqlmock expectations: %v", err)
	}
}

func TestHashEventDefinition(t *testing.T) {
	base := EventDefinitionFields{EventType: "RECURRING", IntervalValue: "1", IntervalField: "HOUR", Starts: "2030-01-01 00:00:00",
		OnCompletion: "PRESERVE", SQLMode: "STRICT_TRANS_TABLES", TimeZone: "SYSTEM", BodyMD5: "3c2a8f0e6c0d5e0f1b2a3c4d5e6f7a8b"}
	h := HashEventDefinition(base)
	if same := base; HashEventDefinition(same) != h {
		t.Fatalf("the same fields must give the same hash")
	}
	for name, change := range map[string]func(*EventDefinitionFields){
		"body":          func(f *EventDefinitionFields) { f.BodyMD5 = "9e1f8c2b7a6d5e4f3a2b1c0d9e8f7a6b" },
		"interval":      func(f *EventDefinitionFields) { f.IntervalValue = "2" },
		"interval unit": func(f *EventDefinitionFields) { f.IntervalField = "DAY" },
		"starts":        func(f *EventDefinitionFields) { f.Starts = "2031-01-01 00:00:00" },
		"ends":          func(f *EventDefinitionFields) { f.Ends = "2031-01-01 00:00:00" },
		"on completion": func(f *EventDefinitionFields) { f.OnCompletion = "NOT PRESERVE" },
		"sql mode":      func(f *EventDefinitionFields) { f.SQLMode = "" },
		"time zone":     func(f *EventDefinitionFields) { f.TimeZone = "+00:00" },
		"type":          func(f *EventDefinitionFields) { f.EventType = "ONE TIME" },
		// the NUL separator keeps a value from moving between two fields
		"field shift": func(f *EventDefinitionFields) { f.IntervalValue, f.IntervalField = "1H", "OUR" },
	} {
		f := base
		change(&f)
		if HashEventDefinition(f) == h {
			t.Errorf("a change of %s must change the hash", name)
		}
	}
}

func TestEventStatusClass(t *testing.T) {
	for status, want := range map[string]string{
		"ENABLED": EventStatusActive, "SLAVESIDE_DISABLED": EventStatusReplicaSide, "REPLICA_SIDE_DISABLED": EventStatusReplicaSide,
		"enabled": EventStatusActive, "DISABLED": EventStatusDisabled, "": EventStatusUnknown, "WHATEVER": EventStatusUnknown,
	} {
		if got := EventStatusClass(status); got != want {
			t.Errorf("EventStatusClass(%q) = %q, want %q", status, got, want)
		}
	}
}
