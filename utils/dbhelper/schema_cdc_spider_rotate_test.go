// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package dbhelper

import (
	"context"
	"regexp"
	"strings"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
)

// A deliberate rotation of a Spider link key: the fronts reading through it locked, the account and
// the server made again with a new password (never shown), then those fronts flushed, in that order;
// a front reading through another key is left alone; a missing key rotates nothing.
func TestRotateSpiderLink(t *testing.T) {
	raw, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	conn, err := sqlx.NewDb(raw, "mysql").Connx(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	k1 := SpiderLinkKeyName("dwh", 1)
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COUNT(*) FROM mysql.servers WHERE Server_name = ?")).WithArgs(k1).WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(1))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT TABLE_NAME FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND ENGINE = 'SPIDER'")).WithArgs("dwh").WillReturnRows(sqlmock.NewRows([]string{"t"}).AddRow("sales").AddRow("other"))
	mock.ExpectQuery(regexp.QuoteMeta("SHOW CREATE TABLE `dwh`.`sales`")).WillReturnRows(sqlmock.NewRows([]string{"t", "d"}).AddRow("sales", "CREATE TABLE `sales` (\n `id` int\n) ENGINE=SPIDER COMMENT='wrapper \"mysql\", srv \""+k1+"\"'"))
	mock.ExpectQuery(regexp.QuoteMeta("SHOW CREATE TABLE `dwh`.`other`")).WillReturnRows(sqlmock.NewRows([]string{"t", "d"}).AddRow("other", "CREATE TABLE `other` (\n `id` int\n) ENGINE=SPIDER COMMENT='wrapper \"mysql\", srv \""+k1+"_k10\"'"))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COALESCE(GET_LOCK(?, ?), 0)")).WithArgs("cdc_front:dwh.sales", 10).WillReturnRows(sqlmock.NewRows([]string{"g"}).AddRow(1))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT @@socket")).WillReturnRows(sqlmock.NewRows([]string{"s"}).AddRow("/run/mysqld/mysqld.sock"))
	mock.ExpectExec(regexp.QuoteMeta("CREATE OR REPLACE USER '" + k1 + "'@'localhost' IDENTIFIED BY '")).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta("GRANT SELECT ON `dwh`.* TO '" + k1 + "'@'localhost'")).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta("CREATE OR REPLACE SERVER " + k1 + " ")).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta("FLUSH TABLES `dwh`.`sales`")).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta("DO RELEASE_LOCK(?)")).WithArgs("cdc_front:dwh.sales").WillReturnResult(sqlmock.NewResult(0, 0))
	ran, err := RotateSpiderLink(context.Background(), conn, "dwh", 1, 10)
	if err != nil {
		t.Fatal(err)
	}
	all := strings.Join(ran, "; ")
	if !strings.Contains(all, "<redacted>") || !strings.HasSuffix(all, "FLUSH TABLES `dwh`.`sales`") || strings.Contains(all, "other") {
		t.Fatal(all)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COUNT(*) FROM mysql.servers WHERE Server_name = ?")).WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(0))
	if ran, err := RotateSpiderLink(context.Background(), conn, "dwh", 2, 10); err != nil || len(ran) != 0 {
		t.Fatal(ran, err)
	}
}
