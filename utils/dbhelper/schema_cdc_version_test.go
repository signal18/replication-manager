// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package dbhelper

import (
	"context"
	"regexp"
	"testing"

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
	mock.ExpectQuery("information_schema.PARTITIONS").WillReturnRows(sqlmock.NewRows([]string{"PARTITION_NAME"}).AddRow("p1"))
	mock.ExpectExec(regexp.QuoteMeta("ALTER TABLE `dwh`.`t_p1_u` REMOVE PARTITIONING")).WillReturnResult(sqlmock.NewResult(0, 0))
	if _, err := CreatePartitionLoadTable(ctx, conn, "dwh", "t_p1_u", "t_u"); err != nil {
		t.Fatal(err)
	}
	mock.ExpectExec(regexp.QuoteMeta("ALTER TABLE `dwh`.`t_u` EXCHANGE PARTITION `p1` WITH TABLE `dwh`.`t_p1_u` WITHOUT VALIDATION")).WillReturnResult(sqlmock.NewResult(0, 0))
	if _, err := ExchangePartition(ctx, conn, "dwh", "t_u", "p1", "t_p1_u", false); err != nil {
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
