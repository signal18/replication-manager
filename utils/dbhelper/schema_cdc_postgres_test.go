// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package dbhelper

import (
	"context"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
)

func TestPostgresColumnType(t *testing.T) {
	cases := map[string]string{
		"TINYINT(1)":          "smallint",
		"tinyint(3) unsigned": "smallint",
		"SMALLINT UNSIGNED":   "integer",
		"MEDIUMINT(9)":        "integer",
		"INT(11)":             "integer",
		"int(10) unsigned":    "bigint",
		"BIGINT(20)":          "bigint",
		"BIGINT UNSIGNED":     "numeric(20,0)",
		"DECIMAL(12,2)":       "numeric(12,2)",
		"decimal(5)":          "numeric(5,0)",
		"DECIMAL":             "numeric(10,0)",
		"FLOAT":               "real",
		"DOUBLE":              "double precision",
		"DATE":                "date",
		"DATETIME":            "timestamp without time zone",
		"DATETIME(6)":         "timestamp(6) without time zone",
		"TIMESTAMP(3)":        "timestamp(3) with time zone",
		"TIME":                "interval",
		"YEAR":                "smallint",
		"CHAR(2)":             "char(2)",
		"VARCHAR(24)":         "varchar(24)",
		"LONGTEXT":            "text",
		"ENUM('a','b')":       "text",
		"SET('x')":            "text",
		"VARBINARY(16)":       "bytea",
		"MEDIUMBLOB":          "bytea",
		"JSON":                "jsonb",
		"UUID":                "uuid",
		"INET6":               "inet",
	}
	for in, want := range cases {
		got, err := PostgresColumnType(in)
		if err != nil || got != want {
			t.Errorf("%s: got %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"BIT(1)", "GEOMETRY", "POINT", "VECTOR(3)", "INT; DROP"} {
		if got, err := PostgresColumnType(bad); err == nil {
			t.Errorf("%s: mapped to %q, want a refusal", bad, got)
		}
	}
}

func TestCreateTableFromColumnsIndexedPostgresSQL(t *testing.T) {
	q, err := CreateTableFromColumnsIndexedPostgresSQL("dwh", "sales", []ColumnDef{
		{Name: "ol_w_id", Type: "INT(11)"}, {Name: "ol_o_id", Type: "INT(11)"}, {Name: "i_id", Type: "INT(11)"},
		{Name: "amount", Type: "DECIMAL(6,2)", Nullable: true},
	}, []string{"ol_w_id", "ol_o_id"}, [][]string{{"ol_w_id"}, {"i_id"}})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		`CREATE SCHEMA IF NOT EXISTS "dwh"`,
		`CREATE TABLE "dwh"."sales" ("ol_w_id" integer NOT NULL, "ol_o_id" integer NOT NULL, "i_id" integer NOT NULL, "amount" numeric(6,2) NULL, PRIMARY KEY ("ol_w_id", "ol_o_id"))`,
		`CREATE INDEX ON "dwh"."sales" ("i_id")`,
	}
	if strings.Join(q, "\n") != strings.Join(want, "\n") {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(q, "\n"), strings.Join(want, "\n"))
	}
	if _, err := CreateTableFromColumnsIndexedPostgresSQL("dwh", "t", []ColumnDef{{Name: "b", Type: "BIT(1)"}}, []string{"b"}, nil); err == nil {
		t.Error("a BIT column was accepted")
	}
	if _, err := CreateTableFromColumnsIndexedPostgresSQL("dwh", strings.Repeat("x", 64), []ColumnDef{{Name: "a", Type: "INT"}}, []string{"a"}, nil); err == nil {
		t.Error("a 64-byte table name was accepted")
	}
}

func TestPartitionTableByRangePostgresSQL(t *testing.T) {
	q, err := PartitionTableByRangePostgresSQL("dwh", "sales", "ol_w_id", false, []RangePartition{{Name: "p00000000000000", LessThan: "25"}, {Name: "p00000000000025", LessThan: "50"}})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		`ALTER TABLE "dwh"."sales" RENAME TO "sales__unpartitioned"`,
		`CREATE TABLE "dwh"."sales" (LIKE "dwh"."sales__unpartitioned" INCLUDING DEFAULTS INCLUDING CONSTRAINTS INCLUDING INDEXES) PARTITION BY RANGE ("ol_w_id")`,
		`DROP TABLE "dwh"."sales__unpartitioned"`,
		`CREATE TABLE "dwh"."sales_p00000000000000" PARTITION OF "dwh"."sales" FOR VALUES FROM (MINVALUE) TO (25)`,
		`CREATE TABLE "dwh"."sales_p00000000000025" PARTITION OF "dwh"."sales" FOR VALUES FROM (25) TO (50)`,
	}
	if strings.Join(q, "\n") != strings.Join(want, "\n") {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(q, "\n"), strings.Join(want, "\n"))
	}
	q, err = PartitionTableByRangePostgresSQL("dwh", "ev", "ts", true, []RangePartition{{Name: "p20261201", LessThan: "2026-12-02"}})
	if err != nil || !strings.HasSuffix(q[len(q)-1], `FROM (MINVALUE) TO ('2026-12-02+00')`) {
		t.Errorf("timestamp bound: %v %v", q, err)
	}
}

// pgMock is a sqlx connection on a mock whose driver binds $1 (a PostgreSQL connection).
func pgMock(t *testing.T) (*sqlx.Conn, sqlmock.Sqlmock) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	if err != nil {
		t.Fatal(err)
	}
	conn, err := sqlx.NewDb(db, "pgx").Connx(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close(); db.Close() })
	return conn, mock
}

func TestCDCTargetFunctionsPostgresBranch(t *testing.T) {
	ctx := context.Background()
	conn, mock := pgMock(t)
	if !IsPostgresConn(conn) {
		t.Fatal("a pgx connection is not seen as PostgreSQL")
	}
	mock.ExpectQuery(pgPartitionsQuery).WithArgs("dwh", "sales").WillReturnRows(sqlmock.NewRows([]string{"relname", "bound"}).
		AddRow("sales_p00000000000025", "FOR VALUES FROM (25) TO (50)").
		AddRow("sales_p00000000000000", "FOR VALUES FROM (MINVALUE) TO (25)"))
	names, _, err := GetPartitionNames(ctx, conn, "dwh", "sales")
	if err != nil || strings.Join(names, ",") != "p00000000000000,p00000000000025" {
		t.Fatalf("partitions %v %v", names, err)
	}
	mock.ExpectQuery(pgPartitionsQuery).WithArgs("dwh", "sales").WillReturnRows(sqlmock.NewRows([]string{"relname", "bound"}).
		AddRow("sales_p00000000000025", "FOR VALUES FROM (25) TO (50)"))
	mock.ExpectExec("BEGIN").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(`CREATE TABLE "dwh"."sales_p00000000000050" PARTITION OF "dwh"."sales" FOR VALUES FROM (50) TO (75)`).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("COMMIT").WillReturnResult(sqlmock.NewResult(0, 0))
	if q, err := AddRangePartitions(ctx, conn, "dwh", "sales", false, []RangePartition{{Name: "p00000000000050", LessThan: "75"}}); err != nil {
		t.Fatalf("add: %v (%s)", err, q)
	}
	mock.ExpectExec("BEGIN").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(`DROP TABLE "dwh"."sales_p00000000000000"`).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("COMMIT").WillReturnResult(sqlmock.NewResult(0, 0))
	if _, err := DropPartitions(ctx, conn, "dwh", "sales", []string{"p00000000000000"}); err != nil {
		t.Fatal(err)
	}
	mock.ExpectQuery(pgDataTypeQuery).WithArgs("dwh", "sales", "ol_w_id").WillReturnRows(sqlmock.NewRows([]string{"t"}).AddRow("int"))
	if dt, _, err := GetColumnDataType(ctx, conn, "dwh", "sales", "ol_w_id"); err != nil || dt != "int" {
		t.Fatalf("data type %q %v", dt, err)
	}
	mock.ExpectQuery(pgColumnNamesQuery).WithArgs("dwh", "sales").WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow("ol_w_id").AddRow("amount"))
	if cols, _, err := GetColumnNamesConn(ctx, conn, "dwh", "sales"); err != nil || strings.Join(cols, ",") != "ol_w_id,amount" {
		t.Fatalf("columns %v %v", cols, err)
	}
	mock.ExpectExec(`CREATE SCHEMA IF NOT EXISTS "replication_manager_schema"`).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(`CREATE TABLE IF NOT EXISTS "replication_manager_schema"."cdc_position" (reader varchar(128) NOT NULL PRIMARY KEY, seq bigint NOT NULL, gtid text NOT NULL)`).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery(`SELECT seq, gtid FROM "replication_manager_schema"."cdc_position" WHERE reader = $1`).WithArgs("index-sales").WillReturnRows(sqlmock.NewRows([]string{"seq", "gtid"}).AddRow(7, "0-1-9"))
	if seq, gtid, _, err := CDCPosition(ctx, conn, "replication_manager_schema", "cdc_position", "index-sales"); err != nil || seq != 7 || gtid != "0-1-9" {
		t.Fatalf("position %d %q %v", seq, gtid, err)
	}
	mock.ExpectExec(`INSERT INTO "replication_manager_schema"."cdc_position" (reader, seq, gtid) VALUES ($1, $2, $3) ON CONFLICT (reader) DO UPDATE SET seq = EXCLUDED.seq, gtid = EXCLUDED.gtid`).WithArgs("index-sales", int64(8), "0-1-10").WillReturnResult(sqlmock.NewResult(0, 1))
	if _, err := SaveCDCPosition(ctx, conn, "replication_manager_schema", "cdc_position", "index-sales", 8, "0-1-10"); err != nil {
		t.Fatal(err)
	}
	mock.ExpectQuery(`SELECT 1 FROM "dwh"."sales" LIMIT 1`).WillReturnRows(sqlmock.NewRows([]string{"one"}))
	if has, _, err := TableHasRows(ctx, conn, "dwh", "sales"); err != nil || has {
		t.Fatalf("has rows %v %v", has, err)
	}
	mock.ExpectExec(`DROP TABLE "dwh"."sales"`).WillReturnResult(sqlmock.NewResult(0, 0))
	if _, err := DropTableConn(ctx, conn, "dwh", "sales"); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestCDCTargetFunctionsMariaDBBranch: a MySQL-protocol connection keeps the MariaDB statements.
func TestCDCTargetFunctionsMariaDBBranch(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	conn, err := sqlx.NewDb(db, "mysql").Connx(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if IsPostgresConn(conn) {
		t.Fatal("a mysql connection is seen as PostgreSQL")
	}
	mock.ExpectExec("ALTER TABLE `dwh`.`sales` PARTITION BY RANGE COLUMNS(`ol_w_id`) (PARTITION `p00000000000000` VALUES LESS THAN (25))").WillReturnResult(sqlmock.NewResult(0, 0))
	if _, err := PartitionTableByRange(context.Background(), conn, "dwh", "sales", "ol_w_id", false, []RangePartition{{Name: "p00000000000000", LessThan: "25"}}); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// The document id checks of the CDC core, both engines: the same statement quoted for each, the
// PostgreSQL columns read as text (its id is a NUMERIC(20,0)).
func TestDocIDCheckBothEngines(t *testing.T) {
	ctx := context.Background()
	conn, mock := pgMock(t)
	mock.ExpectQuery(`SELECT COUNT(*), COUNT(DISTINCT "replication_manager_doc_id") FROM "dwh"."sales"`).
		WillReturnRows(sqlmock.NewRows([]string{"c", "d"}).AddRow(3, 3))
	if r, d, _, err := DocIDCount(ctx, conn, "dwh", "sales", "replication_manager_doc_id"); err != nil || r != 3 || d != 3 {
		t.Errorf("PostgreSQL count: %d %d %v", r, d, err)
	}
	mock.ExpectQuery(`SELECT "replication_manager_doc_id"::text, "ol_w_id"::text FROM "dwh"."sales" WHERE "replication_manager_doc_id" IN (18446744073709551615,7)`).
		WillReturnRows(sqlmock.NewRows([]string{"id", "k"}).AddRow("18446744073709551615", "4"))
	if h, _, err := DocIDHolders(ctx, conn, "dwh", "sales", "replication_manager_doc_id", []string{"ol_w_id"}, []uint64{18446744073709551615, 7}); err != nil || len(h) != 1 || h[0][0] != "18446744073709551615" || h[0][1] != "4" {
		t.Errorf("PostgreSQL holders: %v %v", h, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}

	db, my, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mc, err := sqlx.NewDb(db, "mysql").Connx(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer mc.Close()
	my.ExpectQuery("SELECT COUNT(*), COUNT(DISTINCT `replication_manager_doc_id`) FROM `dwh`.`sales`").
		WillReturnRows(sqlmock.NewRows([]string{"c", "d"}).AddRow(3, 2))
	if r, d, _, err := DocIDCount(ctx, mc, "dwh", "sales", "replication_manager_doc_id"); err != nil || r != 3 || d != 2 {
		t.Errorf("MariaDB count: %d %d %v", r, d, err)
	}
	my.ExpectQuery("SELECT `replication_manager_doc_id`, `ol_w_id` FROM `dwh`.`sales` WHERE `replication_manager_doc_id` IN (CAST(7 AS UNSIGNED))").
		WillReturnRows(sqlmock.NewRows([]string{"id", "k"}).AddRow("7", "4"))
	if h, _, err := DocIDHolders(ctx, mc, "dwh", "sales", "replication_manager_doc_id", []string{"ol_w_id"}, []uint64{7}); err != nil || len(h) != 1 {
		t.Errorf("MariaDB holders: %v %v", h, err)
	}
	if err := my.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}
