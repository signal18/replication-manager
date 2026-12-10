// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package dbhelper

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
)

func versionConn(t *testing.T, driver string) (*sqlx.Conn, sqlmock.Sqlmock) {
	raw, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { raw.Close() })
	conn, err := sqlx.NewDb(raw, driver).Connx(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn, mock
}

// The statements of an index version, MariaDB and PostgreSQL (T23).
func TestVersionStatementsMariaDB(t *testing.T) {
	ctx := context.Background()
	conn, mock := versionConn(t, "mysql")
	mock.ExpectExec(regexp.QuoteMeta("CREATE TABLE IF NOT EXISTS `dwh`.`t_p1_u` LIKE `dwh`.`t_u`")).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery(regexp.QuoteMeta(engineFrmQ)).WillReturnRows(sqlmock.NewRows([]string{"e"}).AddRow("InnoDB"))
	mock.ExpectQuery("information_schema.PARTITIONS").WillReturnRows(sqlmock.NewRows([]string{"PARTITION_NAME"}).AddRow("p1"))
	mock.ExpectExec(regexp.QuoteMeta("ALTER TABLE `dwh`.`t_p1_u` REMOVE PARTITIONING")).WillReturnResult(sqlmock.NewResult(0, 0))
	if _, err := CreatePartitionLoadTable(ctx, conn, "dwh", "t_p1_u", "t_u"); err != nil {
		t.Fatal(err)
	}
	parts := func() *sqlmock.Rows {
		return sqlmock.NewRows([]string{"PARTITION_NAME", "PARTITION_METHOD", "PARTITION_EXPRESSION", "PARTITION_DESCRIPTION"}).
			AddRow("p0", "RANGE COLUMNS", "`ts`", "'2026-12-01'").AddRow("p1", "RANGE COLUMNS", "`ts`", "'2026-12-02'").AddRow("p2", "RANGE COLUMNS", "`ts`", "MAXVALUE")
	}
	mock.ExpectQuery(regexp.QuoteMeta(engineFrmQ)).WillReturnRows(sqlmock.NewRows([]string{"e"}).AddRow("InnoDB"))
	mock.ExpectQuery("information_schema.PARTITIONS").WithArgs("dwh", "t_u").WillReturnRows(parts())
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COUNT(*) FROM (SELECT 1 FROM `dwh`.`t_p1_u` WHERE (`ts`) IS NULL OR (`ts`) < '2026-12-01' OR (`ts`) >= '2026-12-02' LIMIT 1) x")).WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(0))
	mock.ExpectExec(regexp.QuoteMeta("ALTER TABLE `dwh`.`t_u` EXCHANGE PARTITION `p1` WITH TABLE `dwh`.`t_p1_u` WITHOUT VALIDATION")).WillReturnResult(sqlmock.NewResult(0, 0))
	if _, err := ExchangePartition(ctx, conn, "dwh", "t_u", "p1", "t_p1_u", false); err != nil {
		t.Fatal(err)
	}
	// a row outside the range: refused, nothing exchanged
	mock.ExpectQuery(regexp.QuoteMeta(engineFrmQ)).WillReturnRows(sqlmock.NewRows([]string{"e"}).AddRow("InnoDB"))
	mock.ExpectQuery("information_schema.PARTITIONS").WithArgs("dwh", "t_u").WillReturnRows(parts())
	mock.ExpectQuery(regexp.QuoteMeta("WHERE (`ts`) IS NULL OR (`ts`) < '2026-12-02' LIMIT 1)")).WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(1))
	if _, err := ExchangePartition(ctx, conn, "dwh", "t_u", "p2", "t_p2_u", false); err == nil || !strings.Contains(err.Error(), "outside partition p2") {
		t.Fatal("a misplaced row must be refused", err)
	}
	// the first partition takes every lower value and NULL: its upper bound only
	mock.ExpectQuery(regexp.QuoteMeta(engineFrmQ)).WillReturnRows(sqlmock.NewRows([]string{"e"}).AddRow("InnoDB"))
	mock.ExpectQuery("information_schema.PARTITIONS").WithArgs("dwh", "t_u").WillReturnRows(parts())
	mock.ExpectQuery(regexp.QuoteMeta("WHERE (`ts`) >= '2026-12-01' LIMIT 1)")).WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(0))
	if _, err := CheckPartitionRange(ctx, conn, "dwh", "t_u", "p0", "t_p0_u"); err != nil {
		t.Fatal(err)
	}
	// with validation: the server checks, no check of ours
	mock.ExpectExec(regexp.QuoteMeta("ALTER TABLE `dwh`.`t_u` EXCHANGE PARTITION `p1` WITH TABLE `dwh`.`t_p1_u`")).WillReturnResult(sqlmock.NewResult(0, 0))
	if _, err := ExchangePartition(ctx, conn, "dwh", "t_u", "p1", "t_p1_u", true); err != nil {
		t.Fatal(err)
	}
	mock.ExpectExec(regexp.QuoteMeta("RENAME TABLE `dwh`.`t` TO `dwh`.`t_o`, `dwh`.`t_u` TO `dwh`.`t`")).WillReturnResult(sqlmock.NewResult(0, 0))
	if _, err := RenameTables(ctx, conn, "dwh", []TableRename{{"t", "t_o"}, {"t_u", "t"}}); err != nil {
		t.Fatal(err)
	}
	mock.ExpectQuery(regexp.QuoteMeta("RIGHT(TABLE_NAME, CHAR_LENGTH(?)) = ?")).WithArgs("dwh", "_u", "_u").WillReturnRows(sqlmock.NewRows([]string{"TABLE_NAME"}).AddRow("t_u"))
	if l, _, err := ListTablesWithSuffix(ctx, conn, "dwh", "_u"); err != nil || len(l) != 1 {
		t.Fatal(l, err)
	}
	if _, _, err := ListTablesWithSuffix(ctx, conn, "dwh", ""); err == nil {
		t.Fatal("an empty suffix must be refused")
	}
	mock.ExpectQuery("information_schema.TABLES").WithArgs("dwh", "t").WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(1))
	if ok, _, err := TableExists(ctx, conn, "dwh", "t"); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestVersionStatementsPostgreSQL(t *testing.T) {
	ctx := context.Background()
	conn, mock := versionConn(t, "postgres")
	mock.ExpectExec(regexp.QuoteMeta(`CREATE TABLE IF NOT EXISTS "dwh"."t_p1_u" (LIKE "dwh"."t_u" INCLUDING ALL)`)).WillReturnResult(sqlmock.NewResult(0, 0))
	if _, err := CreatePartitionLoadTable(ctx, conn, "dwh", "t_p1_u", "t_u"); err != nil {
		t.Fatal(err)
	}
	mock.ExpectQuery("pg_get_expr").WithArgs("dwh", "t_u_p1").WillReturnRows(sqlmock.NewRows([]string{"b"}).AddRow("FOR VALUES FROM (1) TO (2)"))
	mock.ExpectExec("BEGIN").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta(`ALTER TABLE "dwh"."t_u" DETACH PARTITION "dwh"."t_u_p1"`)).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta(`ALTER TABLE "dwh"."t_u_p1" RENAME TO "t_u_p1_x"`)).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta(`ALTER TABLE "dwh"."t_p1_u" RENAME TO "t_u_p1"`)).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta(`ALTER TABLE "dwh"."t_u_p1_x" RENAME TO "t_p1_u"`)).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta(`ALTER TABLE "dwh"."t_u" ATTACH PARTITION "dwh"."t_u_p1" FOR VALUES FROM (1) TO (2)`)).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("COMMIT").WillReturnResult(sqlmock.NewResult(0, 0))
	if _, err := ExchangePartition(ctx, conn, "dwh", "t_u", "p1", "t_p1_u", false); err != nil {
		t.Fatal(err)
	}
	mock.ExpectExec("BEGIN").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta(`ALTER TABLE "dwh"."t" RENAME TO "t_o"`)).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta(`ALTER TABLE "dwh"."t_u" RENAME TO "t"`)).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("COMMIT").WillReturnResult(sqlmock.NewResult(0, 0))
	if _, err := RenameTables(ctx, conn, "dwh", []TableRename{{"t", "t_o"}, {"t_u", "t"}}); err != nil {
		t.Fatal(err)
	}
	mock.ExpectQuery(regexp.QuoteMeta("right(table_name, char_length($2)) = $2")).WithArgs("dwh", "_u").WillReturnRows(sqlmock.NewRows([]string{"table_name"}).AddRow("t_u"))
	if l, _, err := ListTablesWithSuffix(ctx, conn, "dwh", "_u"); err != nil || len(l) != 1 {
		t.Fatal(l, err)
	}
	mock.ExpectQuery(regexp.QuoteMeta("table_schema = $1 AND table_name = $2")).WithArgs("dwh", "t").WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(0))
	if ok, _, err := TableExists(ctx, conn, "dwh", "t"); err != nil || ok {
		t.Fatal(ok, err)
	}
	// a failed statement rolls the transaction back
	mock.ExpectExec("BEGIN").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("RENAME").WillReturnError(context.Canceled)
	mock.ExpectExec("ROLLBACK").WillReturnResult(sqlmock.NewResult(0, 0))
	if _, err := RenameTables(ctx, conn, "dwh", []TableRename{{"t", "t_o"}}); err == nil {
		t.Fatal("the error must be returned")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// The document ids are cast to the column's type on MariaDB (a list mixing ids above 2^63 with
// lower ones scanned the whole index), plain on PostgreSQL.
func TestDocIDHoldersCast(t *testing.T) {
	ctx := context.Background()
	conn, mock := versionConn(t, "mysql")
	mock.ExpectQuery(regexp.QuoteMeta("WHERE `replication_manager_doc_id` IN (CAST(16854095731783890744 AS UNSIGNED),CAST(5 AS UNSIGNED))")).WillReturnRows(sqlmock.NewRows([]string{"d", "id"}))
	if _, q, err := DocIDHolders(ctx, conn, "dwh", "t", "replication_manager_doc_id", []string{"id"}, []uint64{16854095731783890744, 5}); err != nil {
		t.Fatal(q, err)
	}
	pconn, pmock := versionConn(t, "postgres")
	pmock.ExpectQuery(regexp.QuoteMeta(`IN (16854095731783890744,5)`)).WillReturnRows(sqlmock.NewRows([]string{"d", "id"}))
	if _, q, err := DocIDHolders(ctx, pconn, "dwh", "t", "replication_manager_doc_id", []string{"id"}, []uint64{16854095731783890744, 5}); err != nil {
		t.Fatal(q, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Every table moved to S3 is compressed (zlib), none switches it off; other engines unchanged.
func TestEngineClauseS3Compression(t *testing.T) {
	defer SetS3Compression("")
	if c := EngineClause("InnoDB"); c != "ENGINE=InnoDB" {
		t.Fatal(c)
	}
	if c := EngineClause("S3"); c != "ENGINE=S3 COMPRESSION_ALGORITHM=zlib" {
		t.Fatal(c)
	}
	SetS3Compression("none")
	if c := EngineClause("s3"); c != "ENGINE=s3 COMPRESSION_ALGORITHM=none" {
		t.Fatal(c)
	}
	SetS3Compression("bogus")
	if S3Compression() != "zlib" {
		t.Fatal(S3Compression())
	}
	stmts, _, err := RebuildPartitionStatements("dwh", "t_p1", "t_p1_g", "p1", "rms", "t_replace", "t_delete", "S3", []string{"id"})
	if err != nil || !strings.Contains(strings.Join(stmts, ";"), "ENGINE=S3 COMPRESSION_ALGORITHM=zlib") {
		t.Fatal(stmts, err)
	}
}

// The datadir's free space: the longest mount it is under; unknown without the disks plugin, and
// on PostgreSQL.
func TestDatadirFreeBytes(t *testing.T) {
	ctx := context.Background()
	conn, mock := versionConn(t, "mysql")
	mock.ExpectQuery(regexp.QuoteMeta("SELECT @@datadir")).WillReturnRows(sqlmock.NewRows([]string{"d"}).AddRow("/var/lib/mysql/"))
	mock.ExpectQuery("information_schema.DISKS").WillReturnRows(sqlmock.NewRows([]string{"Path", "Available"}).AddRow("/", 10).AddRow("/var/lib/mysql", 2048).AddRow("/var/lib/mysql/.system/tmp", 5))
	if free, ok, _, err := DatadirFreeBytes(ctx, conn); err != nil || !ok || free != 2048*1024 {
		t.Fatal(free, ok, err)
	}
	mock.ExpectQuery(regexp.QuoteMeta("SELECT @@datadir")).WillReturnRows(sqlmock.NewRows([]string{"d"}).AddRow("/var/lib/mysql/"))
	mock.ExpectQuery("information_schema.DISKS").WillReturnError(errors.New("Error 1109: Unknown table 'DISKS' in information_schema"))
	if _, ok, _, err := DatadirFreeBytes(ctx, conn); err != nil || ok {
		t.Fatal(ok, err)
	}
	pconn, _ := versionConn(t, "postgres")
	if _, ok, _, err := DatadirFreeBytes(ctx, pconn); err != nil || ok {
		t.Fatal(ok, err)
	}
}

// A partition's rows and the copy of a load table into an attached partition, both engines.
func TestPartitionRowsAndCopy(t *testing.T) {
	ctx := context.Background()
	conn, mock := versionConn(t, "mysql")
	mock.ExpectQuery(regexp.QuoteMeta("SELECT 1 FROM `dwh`.`t_u` PARTITION (`p1`) LIMIT 1")).WillReturnRows(sqlmock.NewRows([]string{"1"}).AddRow(1))
	if has, _, err := PartitionHasRows(ctx, conn, "dwh", "t_u", "p1"); err != nil || !has {
		t.Fatal(has, err)
	}
	mock.ExpectQuery(regexp.QuoteMeta("PARTITION (`p2`)")).WillReturnRows(sqlmock.NewRows([]string{"1"}))
	if has, _, err := PartitionHasRows(ctx, conn, "dwh", "t_u", "p2"); err != nil || has {
		t.Fatal(has, err)
	}
	mock.ExpectExec(regexp.QuoteMeta("REPLACE INTO `dwh`.`t_u` SELECT * FROM `dwh`.`t_p1_u`")).WillReturnResult(sqlmock.NewResult(0, 3))
	if _, err := CopyRowsInto(ctx, conn, "dwh", "t_u", "t_p1_u"); err != nil {
		t.Fatal(err)
	}
	pconn, pmock := versionConn(t, "postgres")
	pmock.ExpectQuery(regexp.QuoteMeta(`"dwh"."t_u_p1"`)).WillReturnRows(sqlmock.NewRows([]string{"1"}).AddRow(1))
	if has, _, err := PartitionHasRows(ctx, pconn, "dwh", "t_u", "p1"); err != nil || !has {
		t.Fatal(has, err)
	}
	pmock.ExpectExec(regexp.QuoteMeta(`INSERT INTO "dwh"."t_u" SELECT * FROM "dwh"."t_p1_u" ON CONFLICT DO NOTHING`)).WillReturnResult(sqlmock.NewResult(0, 3))
	if _, err := CopyRowsInto(ctx, pconn, "dwh", "t_u", "t_p1_u"); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A version's front reads the tables of its base, a partition the table given for it (its
// current generation); the switch renames the front only.
func TestSpiderFrontStatementsOf(t *testing.T) {
	layout := RangeLayout{Method: "RANGE COLUMNS", Expression: "`id`", Parts: []RangePartition{{Name: "p0", LessThan: "100"}, {Name: "p1", LessThan: "200"}}}
	got, err := SpiderFrontStatementsOf("a", "ev", "ev_u1", map[string]string{"p1": "ev_u1_p1_g2"}, "ev_fnew", "ev_fold", "rms", "cdc_x_replace", "srv_a", layout, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	all := strings.Join(got, "\n")
	for _, want := range []string{"table \"ev_u1_empty\"", "COMMENT='table \"ev_u1_p0\"'", "COMMENT='table \"ev_u1_p1_g2\"'", "RENAME TABLE `a`.`ev` TO `a`.`ev_fold`, `a`.`ev_fnew` TO `a`.`ev`"} {
		if !strings.Contains(all, want) {
			t.Fatalf("missing %s in\n%s", want, all)
		}
	}
}

// A load table rebuilt in primary-key order: ALTER TABLE ... FORCE on MariaDB; nothing on
// PostgreSQL, whose heap is read in file order whatever its key order (T23).
func TestRebuildTableInKeyOrder(t *testing.T) {
	conn, mock := versionConn(t, "mysql")
	mock.ExpectExec(regexp.QuoteMeta("ALTER TABLE `dwh`.`t_p1_u` FORCE")).WillReturnResult(sqlmock.NewResult(0, 0))
	if q, err := RebuildTableInKeyOrder(context.Background(), conn, "dwh", "t_p1_u"); err != nil || q != "ALTER TABLE `dwh`.`t_p1_u` FORCE" {
		t.Fatalf("MariaDB: %q %v", q, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	pg, pmock := versionConn(t, "postgres")
	if q, err := RebuildTableInKeyOrder(context.Background(), pg, "dwh", "t_p1_u"); err != nil || q != "" {
		t.Fatalf("PostgreSQL: %q %v", q, err)
	}
	if err := pmock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A range of an index's init: its driving key's bounds pushed into the derived table, its rows
// ordered by that key (the load's order is the key's whatever the join's plan).
func TestRangeQueryOrdered(t *testing.T) {
	q, args, err := RangeQuery("SELECT s.id, c.name FROM s JOIN c ON c.id = s.c", []string{"id"}, []interface{}{10}, []interface{}{20})
	if err != nil {
		t.Fatal(err)
	}
	if want := "SELECT * FROM (SELECT s.id, c.name FROM s JOIN c ON c.id = s.c) AS d WHERE ((d.`id` > ?)) AND ((d.`id` <= ?)) ORDER BY d.`id`"; q != want || len(args) != 2 {
		t.Fatalf("%s %v", q, args)
	}
	if q, _, _ := RangeQuery("SELECT 1", nil, nil, nil); q != "SELECT * FROM (SELECT 1) AS d" {
		t.Fatalf("no key, no order: %s", q)
	}
}

// No DDL left on a table before its drop: MariaDB reads the processlist (the table quoted, the
// DDL verbs), PostgreSQL does nothing (T23).
func TestStopDDLOnTable(t *testing.T) {
	conn, mock := versionConn(t, "mysql")
	mock.ExpectQuery(regexp.QuoteMeta("LOCATE(?, INFO) > 0 AND INFO REGEXP '^[[:space:]]*(ALTER|OPTIMIZE")).WithArgs("`dwh`.`t_p1_u`").WillReturnRows(sqlmock.NewRows([]string{"ID"}))
	if ran, err := StopDDLOnTable(context.Background(), conn, "dwh", "t_p1_u", time.Second); err != nil || len(ran) != 0 {
		t.Fatalf("%v %v", ran, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	pg, pmock := versionConn(t, "postgres")
	if ran, err := StopDDLOnTable(context.Background(), pg, "dwh", "t_p1_u", time.Second); err != nil || ran != nil {
		t.Fatalf("PostgreSQL: %v %v", ran, err)
	}
	if err := pmock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
