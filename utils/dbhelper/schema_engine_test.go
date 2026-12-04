// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package dbhelper

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/utils/version"
)

// #1999: the ALTER names the quoted table and a checked engine; PostgreSQL is refused.
func TestAlterTableEngine(t *testing.T) {
	raw, mock, _ := sqlmock.New()
	db := sqlx.NewDb(raw, "mysql")
	ver := &version.Version{Flavor: "MariaDB", Major: 11, Minor: 8}
	mock.ExpectExec(regexp.QuoteMeta("ALTER TABLE `shop`.`orders` ENGINE=Aria")).WillReturnResult(sqlmock.NewResult(0, 0))
	if q, err := AlterTableEngine(db, ver, "shop", "orders", "Aria"); err != nil || q != "ALTER TABLE `shop`.`orders` ENGINE=Aria" {
		t.Fatalf("got %q, %v", q, err)
	}
	if _, err := AlterTableEngine(db, ver, "shop", "orders", "Aria; DROP TABLE x"); err == nil {
		t.Fatal("an engine name with SQL in it must be refused")
	}
	if _, err := AlterTableEngine(db, &version.Version{Flavor: "PostgreSQL", Major: 17}, "s", "t", "Aria"); !errors.Is(err, ErrNoStorageEngine) {
		t.Fatalf("PostgreSQL must be refused, got %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

const (
	engineFrmQ = "SELECT IFNULL(ENGINE, '') FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?"
	tableSizeQ = "SELECT COALESCE(DATA_LENGTH,0)+COALESCE(INDEX_LENGTH,0) FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?"
)

// expectSize: one table's engine from its definition, then its size, both with its schema and name bound
func expectSize(mock sqlmock.Sqlmock, schema, table, engine string, bytes int64) {
	mock.ExpectQuery(regexp.QuoteMeta(engineFrmQ)).WithArgs(schema, table).WillReturnRows(sqlmock.NewRows([]string{"e"}).AddRow(engine))
	mock.ExpectQuery(regexp.QuoteMeta(tableSizeQ)).WithArgs(schema, table).WillReturnRows(sqlmock.NewRows([]string{"b"}).AddRow(bytes))
}

func TestGetTablesByEngineFilters(t *testing.T) {
	raw, mock, _ := sqlmock.New()
	db := sqlx.NewDb(raw, "mysql")
	ver := &version.Version{Flavor: "MariaDB", Major: 11, Minor: 8}
	mock.ExpectQuery(`UPPER\(t.ENGINE\) = UPPER\(\?\) AND t.TABLE_SCHEMA = \? ORDER BY`).WithArgs("InnoDB", "shop").
		WillReturnRows(sqlmock.NewRows([]string{"s", "t", "e"}).AddRow("shop", "carts", "InnoDB").AddRow("shop", "orders", "InnoDB"))
	expectSize(mock, "shop", "carts", "InnoDB", 0)
	expectSize(mock, "shop", "orders", "InnoDB", 16384)
	mock.ExpectQuery(regexp.QuoteMeta("SELECT FOR_NAME, REF_NAME FROM information_schema.INNODB_SYS_FOREIGN")).
		WillReturnRows(sqlmock.NewRows([]string{"f", "r"}).AddRow("shop/orders", "shop/customers"))
	got, _, err := GetTablesByEngine(db, ver, "InnoDB", "shop", "")
	if err != nil || len(got) != 2 || got[0].ForeignKey || !got[1].ForeignKey || got[1].Bytes != 16384 {
		t.Fatalf("got %+v, %v", got, err)
	}
	// #2015: replication_manager_schema excluded, unless it is the schema asked
	mock.ExpectQuery(`'performance_schema','replication_manager_schema'\) AND UPPER`).WithArgs("Columnstore").
		WillReturnRows(sqlmock.NewRows([]string{"s", "t", "e"}))
	if _, _, err := GetTablesByEngine(db, ver, "Columnstore", "", ""); err != nil {
		t.Fatal(err)
	}
	mock.ExpectQuery(`'performance_schema'\) AND UPPER\(t.ENGINE\) = UPPER\(\?\) AND t.TABLE_SCHEMA = \?`).WithArgs("Columnstore", "replication_manager_schema").
		WillReturnRows(sqlmock.NewRows([]string{"s", "t", "e"}).AddRow("replication_manager_schema", "sbtest1", "Columnstore"))
	expectSize(mock, "replication_manager_schema", "sbtest1", "Columnstore", 0)
	// the dictionary unreadable (no PROCESS): the keys each table declares, the table named
	mock.ExpectQuery("INNODB_SYS_FOREIGN").WillReturnError(errors.New("denied"))
	mock.ExpectQuery("INNODB_FOREIGN").WillReturnError(errors.New("unknown table"))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COUNT(*) FROM information_schema.REFERENTIAL_CONSTRAINTS WHERE CONSTRAINT_SCHEMA = ? AND TABLE_NAME = ?")).WithArgs("replication_manager_schema", "sbtest1").
		WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(1))
	if got, _, err := GetTablesByEngine(db, ver, "Columnstore", "replication_manager_schema", ""); err != nil || len(got) != 1 || !got[0].ForeignKey {
		t.Fatalf("got %+v, %v", got, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// noSchemaScan refuses a query that reads statistics over a schema: a correlated subquery, or a
// read of sizes, partitions or constraints without TABLE_NAME bound.
var noSchemaScan = sqlmock.QueryMatcherOption(sqlmock.QueryMatcherFunc(func(expected, actual string) error {
	if regexp.MustCompile(`(?i)EXISTS|= t\.TABLE`).MatchString(actual) {
		return errors.New("a correlated subquery over information_schema: " + actual)
	}
	if regexp.MustCompile(`DATA_LENGTH|REFERENTIAL_CONSTRAINTS|PARTITIONS|STATISTICS`).MatchString(actual) && !strings.Contains(actual, "TABLE_NAME = ?") {
		return errors.New("statistics read over a schema: " + actual)
	}
	if !regexp.MustCompile(expected).MatchString(actual) {
		return errors.New("not " + expected + ": " + actual)
	}
	return nil
}))

// A schema holding Spider fronts (a CDC S3 index): information_schema never asks a Spider table
// its statistics. The list reads definitions only; each size is read with the table's schema and
// name bound, a Spider front's from the tables its partitions read; no correlated subquery (04/12:
// a reload crashed MariaDB 12.3.4 in ha_spider::info through a correlated EXISTS over
// REFERENTIAL_CONSTRAINTS that opened the front).
func TestGetTablesByEngineNeverOpensSpider(t *testing.T) {
	raw, mock, _ := sqlmock.New(noSchemaScan)
	db := sqlx.NewDb(raw, "mysql")
	ver := &version.Version{Flavor: "MariaDB", Major: 12, Minor: 3}
	mock.ExpectQuery(`SELECT t.TABLE_SCHEMA, t.TABLE_NAME, COALESCE\(t.ENGINE,''\) FROM information_schema.TABLES t .* AND t.TABLE_SCHEMA = \? AND t.TABLE_NAME = \?`).WithArgs("dwh", "sales_inno_b4").
		WillReturnRows(sqlmock.NewRows([]string{"s", "t", "e"}).AddRow("dwh", "sales_inno_b4", "InnoDB"))
	expectSize(mock, "dwh", "sales_inno_b4", "InnoDB", 1<<20)
	mock.ExpectQuery("INNODB_SYS_FOREIGN").WillReturnRows(sqlmock.NewRows([]string{"f", "r"}).AddRow("dwh/sales@002dlines", "dwh/sales_inno_b4"))
	got, _, err := GetTablesByEngine(db, ver, "", "dwh", "sales_inno_b4")
	if err != nil || len(got) != 1 || got[0].Bytes != 1<<20 || !got[0].ForeignKey {
		t.Fatalf("got %+v, %v", got, err)
	}
	// the whole schema: the Spider front's size is its partitions' tables'
	mock.ExpectQuery(`AND t.TABLE_SCHEMA = \? ORDER BY`).WithArgs("dwh").
		WillReturnRows(sqlmock.NewRows([]string{"s", "t", "e"}).AddRow("dwh", "sales_s3_b4", "SPIDER").AddRow("dwh", "sales_s3_b4_p1", "S3").AddRow("dwh", "sales_s3_b4_p2_g", "S3"))
	mock.ExpectQuery(regexp.QuoteMeta(engineFrmQ)).WithArgs("dwh", "sales_s3_b4").WillReturnRows(sqlmock.NewRows([]string{"e"}).AddRow("SPIDER"))
	mock.ExpectQuery(regexp.QuoteMeta("SHOW CREATE TABLE `dwh`.`sales_s3_b4`")).WillReturnRows(sqlmock.NewRows([]string{"Table", "Create Table"}).AddRow("sales_s3_b4", spiderFrontDDL))
	expectSize(mock, "dwh", "sales_s3_b4_p1", "S3", 4096)
	expectSize(mock, "dwh", "sales_s3_b4_p2_g", "S3", 1024)
	expectSize(mock, "dwh", "sales_s3_b4_p1", "S3", 4096)
	expectSize(mock, "dwh", "sales_s3_b4_p2_g", "S3", 1024)
	mock.ExpectQuery("INNODB_SYS_FOREIGN").WillReturnError(errors.New("denied"))
	mock.ExpectQuery("INNODB_FOREIGN").WillReturnError(errors.New("denied"))
	for _, tb := range []string{"sales_s3_b4_p1", "sales_s3_b4_p2_g"} {
		mock.ExpectQuery(regexp.QuoteMeta("SELECT COUNT(*) FROM information_schema.REFERENTIAL_CONSTRAINTS WHERE CONSTRAINT_SCHEMA = ? AND TABLE_NAME = ?")).WithArgs("dwh", tb).
			WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(0))
	}
	got, _, err = GetTablesByEngine(db, ver, "", "dwh", "")
	if err != nil || len(got) != 3 || got[0].Bytes != 5120 || got[1].Bytes != 4096 {
		t.Fatalf("got %+v, %v", got, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := GetTablesByEngine(db, &version.Version{Flavor: "PostgreSQL", Major: 17}, "", "dwh", ""); !errors.Is(err, ErrNoStorageEngine) {
		t.Fatalf("PostgreSQL: %v", err)
	}
}

// a Spider front as MariaDB 12.3 shows it
const spiderFrontDDL = "CREATE TABLE `sales_s3_b4` (\n  `id` int(11) NOT NULL,\n  `ts` datetime NOT NULL,\n  PRIMARY KEY (`id`,`ts`)\n) ENGINE=SPIDER DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_uca1400_ai_ci COMMENT='wrapper \"mysql\", srv \"cdc_s1\", table \"sales_s3_b4_empty\"'\n PARTITION BY RANGE (unix_timestamp(`ts`))\n(PARTITION `p1` VALUES LESS THAN (1764547200) COMMENT = 'table \"sales_s3_b4_p1\", srv \"cdc_s1\"' ENGINE = SPIDER,\n PARTITION `p2` VALUES LESS THAN MAXVALUE COMMENT = 'table \"sales_s3_b4_p2_g\", srv \"cdc_s1\"' ENGINE = SPIDER)"

func TestParseSpiderDefinition(t *testing.T) {
	d := parseSpiderDefinition(strings.ReplaceAll(spiderFrontDDL, `\n`, "\n"))
	if d.Method != "RANGE" || d.Expression != "unix_timestamp(`ts`)" || d.Table != "sales_s3_b4_empty" || len(d.Parts) != 2 {
		t.Fatalf("got %+v", d)
	}
	if d.Parts[0].Name != "p1" || d.Parts[0].LessThan != "1764547200" || d.Parts[1].LessThan != "MAXVALUE" || !strings.Contains(d.Parts[1].Comment, `table "sales_s3_b4_p2_g"`) {
		t.Fatalf("parts %+v", d.Parts)
	}
	if got := d.spiderBackingTables(); len(got) != 2 || got[0] != "sales_s3_b4_p1" || got[1] != "sales_s3_b4_p2_g" {
		t.Fatalf("backing %v", got)
	}
}

func TestDictTableName(t *testing.T) {
	if got := dictTableName("dwh/sales@002dlines"); got != "dwh/sales-lines" {
		t.Fatalf("got %q", got)
	}
}

// the S3 engine of a target: its support then its bucket and host; PostgreSQL refused.
func TestGetS3EngineBackend(t *testing.T) {
	raw, mock, _ := sqlmock.New()
	db := sqlx.NewDb(raw, "mysql")
	ver := &version.Version{Flavor: "MariaDB", Major: 11, Minor: 8}
	mock.ExpectQuery(regexp.QuoteMeta("SELECT SUPPORT FROM information_schema.ENGINES")).WithArgs("S3").
		WillReturnRows(sqlmock.NewRows([]string{"SUPPORT"}).AddRow("YES"))
	mock.ExpectQuery(regexp.QuoteMeta("SHOW GLOBAL VARIABLES WHERE Variable_name IN ('s3_bucket','s3_host_name','s3_access_key')")).
		WillReturnRows(sqlmock.NewRows([]string{"Variable_name", "Value"}).AddRow("s3_bucket", "cdc").AddRow("s3_host_name", "s3.example.com").AddRow("s3_access_key", "*****"))
	b, _, err := GetS3EngineBackend(db, ver)
	if err != nil || !b.Loaded() || b.Bucket != "cdc" || b.HostName != "s3.example.com" || !b.AccessKey || b.Unconfigured() {
		t.Fatalf("got %+v, %v", b, err)
	}
	// no engine: no row in ENGINES, no variable
	mock.ExpectQuery(regexp.QuoteMeta("SELECT SUPPORT FROM information_schema.ENGINES")).WithArgs("S3").
		WillReturnRows(sqlmock.NewRows([]string{"SUPPORT"}))
	mock.ExpectQuery(regexp.QuoteMeta("SHOW GLOBAL VARIABLES")).WillReturnRows(sqlmock.NewRows([]string{"Variable_name", "Value"}))
	if b, _, err := GetS3EngineBackend(db, ver); err != nil || b.Loaded() || b.Bucket != "" {
		t.Fatalf("got %+v, %v", b, err)
	}
	if !(S3EngineBackend{Support: "YES", Bucket: "MariaDB", HostName: "s3.amazonaws.com"}).Unconfigured() {
		t.Fatal("MariaDB's defaults with no key are an unconfigured backend")
	}
	if _, _, err := GetS3EngineBackend(db, &version.Version{Flavor: "PostgreSQL", Major: 17}); !errors.Is(err, ErrNoStorageEngine) {
		t.Fatalf("PostgreSQL must be refused, got %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// GetTableOptions reads the table's partitions with its schema and name bound, never correlated to
// information_schema.TABLES (which would open every table of the schema, Spider fronts included).
func TestGetTableOptionsPartitionsBound(t *testing.T) {
	raw, mock, _ := sqlmock.New()
	db := sqlx.NewDb(raw, "mysql")
	mock.ExpectQuery(regexp.QuoteMeta("p.TABLE_SCHEMA = ? AND p.TABLE_NAME = ?")).WithArgs("dwh", "t", "dwh", "t").
		WillReturnRows(sqlmock.NewRows([]string{"e", "cs", "co", "cm", "p"}).AddRow("InnoDB", "utf8mb4", "utf8mb4_general_ci", "", true))
	o, _, err := GetTableOptions(db, &version.Version{Flavor: "MariaDB", Major: 12, Minor: 3}, "dwh", "t")
	if err != nil || !o.Partitioned || o.Engine != "InnoDB" {
		t.Fatalf("got %+v, %v", o, err)
	}
}

// The partitions of a Spider front come from its definition, never from information_schema.PARTITIONS
// (which asks each partition its statistics); another table's from PARTITIONS as before.
func TestSpiderPartitionsFromDefinition(t *testing.T) {
	ctx := context.Background()
	raw, mock, _ := sqlmock.New(noSchemaScan)
	db := sqlx.NewDb(raw, "mysql")
	conn, err := db.Connx(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	show := func() {
		mock.ExpectQuery(regexp.QuoteMeta("SHOW CREATE TABLE `dwh`.`sales_s3_b4`")).WillReturnRows(sqlmock.NewRows([]string{"Table", "Create Table"}).AddRow("sales_s3_b4", spiderFrontDDL))
	}
	spider := func() {
		mock.ExpectQuery(regexp.QuoteMeta(engineFrmQ)).WithArgs("dwh", "sales_s3_b4").WillReturnRows(sqlmock.NewRows([]string{"e"}).AddRow("SPIDER"))
	}
	show()
	m, _, err := FrontPartitionTables(ctx, conn, "dwh", "sales_s3_b4")
	if err != nil || m["p1"] != "sales_s3_b4_p1" || m["p2"] != "sales_s3_b4_p2_g" {
		t.Fatalf("front tables %v %v", m, err)
	}
	spider()
	show()
	l, _, err := GetRangeLayout(ctx, conn, "dwh", "sales_s3_b4")
	if err != nil || l.Method != "RANGE" || l.Expression != "unix_timestamp(`ts`)" || len(l.Parts) != 2 || l.Parts[1].LessThan != "MAXVALUE" {
		t.Fatalf("layout %+v %v", l, err)
	}
	spider()
	show()
	if names, _, err := GetPartitionNames(ctx, conn, "dwh", "sales_s3_b4"); err != nil || strings.Join(names, ",") != "p1,p2" {
		t.Fatalf("names %v %v", names, err)
	}
	// an InnoDB table: PARTITIONS, its schema and name bound
	mock.ExpectQuery(regexp.QuoteMeta(engineFrmQ)).WithArgs("dwh", "t").WillReturnRows(sqlmock.NewRows([]string{"e"}).AddRow("InnoDB"))
	mock.ExpectQuery(regexp.QuoteMeta("FROM information_schema.PARTITIONS WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?")).WithArgs("dwh", "t").WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow("p0"))
	if names, _, err := GetPartitionNames(ctx, conn, "dwh", "t"); err != nil || len(names) != 1 {
		t.Fatalf("names %v %v", names, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
