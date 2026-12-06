// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package dbhelper

import (
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/utils/version"
)

var tableStatsCols = []string{"s", "t", "e", "ty", "rf", "co", "cr", "cm", "ai", "r", "d", "i", "f", "a"}

func listRows(rows ...[2]string) *sqlmock.Rows {
	r := sqlmock.NewRows([]string{"s", "t", "e", "ty"})
	for _, x := range rows {
		r.AddRow("dwh", x[0], x[1], "BASE TABLE")
	}
	return r
}

// The schema monitor never asks a Spider table its statistics: with one on the server, TABLES and
// STATISTICS are read per named non-Spider table, the Spider table kept as its definition lists it;
// without one, one read of every table, as before (a client's Spider sharding, or a CDC S3 front:
// the monitor must never crash the server it monitors, F2).
func TestSchemaScanNeverAsksSpider(t *testing.T) {
	raw, mock, _ := sqlmock.New(noSchemaScanAllowAll)
	db := sqlx.NewDb(raw, "mysql")
	ver := &version.Version{Flavor: "MariaDB", Major: 12, Minor: 3}
	mock.ExpectQuery(regexp.QuoteMeta("SELECT table_schema, table_name, COALESCE(engine, ''), table_type")).
		WillReturnRows(listRows([2]string{"orders", "InnoDB"}, [2]string{"sales", "SPIDER"}))
	mock.ExpectQuery(regexp.QuoteMeta("WHERE table_schema = ? AND table_name = ?")).WithArgs("dwh", "orders").
		WillReturnRows(sqlmock.NewRows(tableStatsCols).AddRow("dwh", "orders", "InnoDB", "BASE TABLE", "Dynamic", "c", "", "", 0, 10, 16384, 0, 0, 1638))
	tables, q, err := getAllTables(db, ver, defaultSchemaScanTimeout)
	if err != nil || len(tables) != 2 || tables[0].TableName != "orders" || tables[0].DataLength != 16384 || tables[1].TableName != "sales" || tables[1].Engine != "SPIDER" || tables[1].DataLength != 0 {
		t.Fatalf("tables %+v %v (%s)", tables, err, q)
	}
	tm := map[string]*Table{"dwh.orders": &tables[0], "dwh.sales": &tables[1]}
	mock.ExpectQuery(regexp.QuoteMeta("FROM information_schema.STATISTICS\n\t\tWHERE table_schema = ? AND table_name = ?")).WithArgs("dwh", "orders").
		WillReturnRows(sqlmock.NewRows([]string{"s", "t", "n", "nu", "ty", "q", "c", "p"}).AddRow("dwh", "orders", "PRIMARY", 0, "BTREE", 1, "id", nil))
	if _, err := loadAllIndexes(db, ver, tm, defaultSchemaScanTimeout); err != nil || len(tables[0].TableIndexes) != 1 || len(tables[1].TableIndexes) != 0 {
		t.Fatalf("indexes %+v %v", tables, err)
	}
	// the backup's size: the non-Spider tables, each named
	mock.ExpectQuery(regexp.QuoteMeta("SELECT table_schema, table_name, COALESCE(engine, ''), table_type")).
		WillReturnRows(listRows([2]string{"orders", "InnoDB"}, [2]string{"sales", "SPIDER"}))
	mock.ExpectQuery(regexp.QuoteMeta(tableSizeQ)).WithArgs("dwh", "orders").WillReturnRows(sqlmock.NewRows([]string{"b"}).AddRow(16384))
	if n, err := GetBackupSizeEstimation(db, ver); err != nil || n != 16384 {
		t.Fatalf("size %d %v", n, err)
	}
	// no Spider table: one read of every table, as before
	mock.ExpectQuery(regexp.QuoteMeta("SELECT table_schema, table_name, COALESCE(engine, ''), table_type")).
		WillReturnRows(listRows([2]string{"orders", "InnoDB"}))
	mock.ExpectQuery(regexp.QuoteMeta("AND table_schema NOT LIKE '#%' AND table_type = 'BASE TABLE'\n\t\tORDER BY")).
		WillReturnRows(sqlmock.NewRows(tableStatsCols).AddRow("dwh", "orders", "InnoDB", "BASE TABLE", "Dynamic", "c", "", "", 0, 10, 16384, 0, 0, 1638))
	if tables, _, err := getAllTables(db, ver, defaultSchemaScanTimeout); err != nil || len(tables) != 1 {
		t.Fatalf("tables %+v %v", tables, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// noSchemaScanAllowAll: the default regexp matcher (the schema-wide reads are allowed in this test
// when no Spider table is there).
var noSchemaScanAllowAll = sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp)
