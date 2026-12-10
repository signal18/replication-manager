// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package dbhelper

import (
	"context"
	"regexp"
	"strings"
	"testing"
	"time"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
)

// The objects of an index's destination: its table, its versions' objects, its partitions' tables,
// load tables, empty table and live view; never those of another destination whose name starts
// with the same head, never a PostgreSQL target's.
func TestListIndexObjects(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	conn, err := sqlx.NewDb(db, "mysql").Connx(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	u, v := "6a0249a52c7744a4bcef3329e783000a", "0123456789abcdef0123456789abcdef"
	rows := sqlmock.NewRows([]string{"n", "t", "e"})
	for _, r := range [][3]string{
		{"sales_ap", "BASE TABLE", "SPIDER"}, {"sales_ap_" + u, "BASE TABLE", "SPIDER"}, {"sales_ap_" + u + "_p20261101", "BASE TABLE", "Aria"},
		{"sales_ap_" + u + "_p20261101_g", "BASE TABLE", "Aria"}, {"sales_ap_" + u + "_empty", "BASE TABLE", "Aria"}, {"sales_ap_" + u + "_live", "VIEW", ""},
		{"sales_ap_live", "VIEW", ""}, {"sales_ap_p20261101_" + v, "BASE TABLE", "InnoDB"}, {"sales_ap_p00000000000025", "BASE TABLE", "Aria"},
		{"sales_ap_empty", "BASE TABLE", "InnoDB"}, {"sales_ap_by_day", "VIEW", ""}, {"sales_ap_x_" + v, "BASE TABLE", "InnoDB"},
	} {
		rows.AddRow(r[0], r[1], r[2])
	}
	mock.ExpectQuery(regexp.QuoteMeta("SELECT TABLE_NAME, TABLE_TYPE, IFNULL(ENGINE, '') FROM information_schema.TABLES")).WithArgs("dwh", "sales_ap", "sales_ap", "sales_ap").WillReturnRows(rows)
	objs, _, err := ListIndexObjects(context.Background(), conn, "dwh", "sales_ap")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, o := range objs {
		got = append(got, o.Name+"@"+o.Base)
	}
	want := []string{"sales_ap@sales_ap", "sales_ap_" + u + "@sales_ap_" + u, "sales_ap_" + u + "_p20261101@sales_ap_" + u, "sales_ap_" + u + "_p20261101_g@sales_ap_" + u,
		"sales_ap_" + u + "_empty@sales_ap_" + u, "sales_ap_" + u + "_live@sales_ap_" + u, "sales_ap_live@sales_ap", "sales_ap_p20261101_" + v + "@sales_ap",
		"sales_ap_p00000000000025@sales_ap", "sales_ap_empty@sales_ap"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("got  %v\nwant %v", got, want)
	}
	// dropped: the Spider fronts first, the views next, the other tables last, each after the DDL check
	for _, n := range []string{"sales_ap", "sales_ap_" + u} {
		mock.ExpectQuery("SELECT ID FROM information_schema.PROCESSLIST").WillReturnRows(sqlmock.NewRows([]string{"id"}))
		mock.ExpectExec(regexp.QuoteMeta("DROP TABLE IF EXISTS `dwh`.`" + n + "`")).WillReturnResult(sqlmock.NewResult(0, 0))
	}
	ran, err := DropIndexObjects(context.Background(), conn, "dwh", objs[:2], time.Second)
	if err != nil || len(ran) != 2 {
		t.Fatal(ran, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A fresh partition of an S3 destination: filled in Aria (S3's own format), moved to S3 last.
func TestRebuildIndexPartitionStatementsFreshS3(t *testing.T) {
	build, _, err := RebuildIndexPartitionStatements("a", "ol_p1", "ol_p1_g", "p1", "c", "ol_replace", "ol_delete", "ol_applied", "S3", nil, 4, 9, true, []string{"ol_w_id", "i_id"})
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(build, "\n")
	want := "ALTER TABLE `a`.`ol_p1_g` ENGINE=Aria TRANSACTIONAL=0 PAGE_CHECKSUM=0 ROW_FORMAT=PAGE\nINSERT INTO `a`.`ol_p1_g` (`ol_w_id`, `i_id`) SELECT `ol_w_id`, `i_id` FROM `c`.`ol_replace` PARTITION (`p1`)\nALTER TABLE `a`.`ol_p1_g` ENGINE=S3 COMPRESSION_ALGORITHM=zlib"
	if !strings.HasSuffix(got, want) || strings.Contains(got, "REPLACE INTO") {
		t.Fatalf("%s", got)
	}
}

// A delta's secondary indexes: listed by name with their columns in order (the kept ones left out),
// dropped in one ALTER, added back in one ALTER but those already there.
func TestSecondaryIndexes(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	conn, err := sqlx.NewDb(db, "mysql").Connx(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	stats := func() *sqlmock.Rows {
		return sqlmock.NewRows([]string{"n", "c", "u"}).AddRow("k2", "ol_w_id", 1).AddRow("k2", "ol_d_id", 1).AddRow("k2", "c_id", 1).AddRow("k3", "i_id", 1).AddRow("k_seq", "_cdc_seq", 1)
	}
	mock.ExpectQuery(regexp.QuoteMeta("SELECT INDEX_NAME, COLUMN_NAME, NON_UNIQUE FROM information_schema.STATISTICS")).WithArgs("c", "r").WillReturnRows(stats())
	idx, _, err := SecondaryIndexes(context.Background(), conn, "c", "r", "k_seq")
	if err != nil || len(idx) != 2 || strings.Join(idx[0].Columns, ",") != "ol_w_id,ol_d_id,c_id" || idx[1].Name != "k3" {
		t.Fatal(idx, err)
	}
	mock.ExpectExec(regexp.QuoteMeta("ALTER TABLE `c`.`r` DROP INDEX `k2`, DROP INDEX `k3`")).WillReturnResult(sqlmock.NewResult(0, 0))
	if q, err := DropSecondaryIndexes(context.Background(), conn, "c", "r", idx); err != nil {
		t.Fatal(q, err)
	}
	mock.ExpectQuery(regexp.QuoteMeta("SELECT INDEX_NAME, COLUMN_NAME, NON_UNIQUE FROM information_schema.STATISTICS")).WithArgs("c", "r").WillReturnRows(sqlmock.NewRows([]string{"n", "c", "u"}).AddRow("k3", "i_id", 1))
	mock.ExpectExec(regexp.QuoteMeta("ALTER TABLE `c`.`r` ADD INDEX `k2` (`ol_w_id`, `ol_d_id`, `c_id`)")).WillReturnResult(sqlmock.NewResult(0, 0))
	if q, err := AddSecondaryIndexes(context.Background(), conn, "c", "r", idx); err != nil {
		t.Fatal(q, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Every index of a table, PRIMARY included (the PK-only check of a denormalized index reads its
// source's); a PostgreSQL connection answers none (an early return, no query).
func TestTableIndexes(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	conn, err := sqlx.NewDb(db, "mysql").Connx(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectQuery(regexp.QuoteMeta("SELECT INDEX_NAME, COLUMN_NAME, NON_UNIQUE FROM information_schema.STATISTICS WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ? ORDER BY")).WithArgs("shop", "sales").
		WillReturnRows(sqlmock.NewRows([]string{"n", "c", "u"}).AddRow("PRIMARY", "id", 0).AddRow("k_cust", "customer_id", 1).AddRow("k_cust", "day", 1))
	idx, _, err := TableIndexes(context.Background(), conn, "shop", "sales")
	if err != nil || len(idx) != 2 || idx[0].Name != "PRIMARY" || !idx[0].Unique || strings.Join(idx[1].Columns, ",") != "customer_id,day" {
		t.Fatal(idx, err)
	}
	pg, err := sqlx.NewDb(db, "postgres").Connx(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if idx, _, err := TableIndexes(context.Background(), pg, "shop", "sales"); err != nil || idx != nil {
		t.Fatal(idx, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
