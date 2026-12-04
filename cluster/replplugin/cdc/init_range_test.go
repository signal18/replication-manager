// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"context"
	"regexp"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
)

// The index's init read by ranges of its driving table's key, inside the one snapshot: the
// range's upper key on the table's key, then the query restricted to the range, read whole
// before its rows go on (a wait for room in the transport never holds a half-read result set:
// the source aborted such a query at net_write_timeout, 04/12); the last range open above.
func TestIndexInitByRanges(t *testing.T) {
	_, conn, mock := mockConn(t)
	s := &selectSource{conn: conn, query: "SELECT o.id, o.v FROM shop.o", step: 2, drive: &sourceTable{schema: "shop", table: "o", pk: []string{"id"}, cols: []string{"id"}}}
	mock.ExpectQuery(regexp.QuoteMeta("SELECT `id` FROM `shop`.`o` ORDER BY `id` LIMIT 1 OFFSET 1")).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(2))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT * FROM (SELECT o.id, o.v FROM shop.o) AS d WHERE ((d.`id` <= ?))")).WithArgs(2).
		WillReturnRows(sqlmock.NewRows([]string{"id", "v"}).AddRow(1, "a").AddRow(2, "b"))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT `id` FROM `shop`.`o` WHERE ((`id` > ?)) ORDER BY `id` LIMIT 1 OFFSET 1")).WithArgs(2).WillReturnRows(sqlmock.NewRows([]string{"id"}))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT * FROM (SELECT o.id, o.v FROM shop.o) AS d WHERE ((d.`id` > ?))")).WithArgs(2).
		WillReturnRows(sqlmock.NewRows([]string{"id", "v"}).AddRow(3, "c"))
	var got []string
	if err := s.each(context.Background(), func(r []interface{}) error {
		got = append(got, string(r[0].([]byte))+string(r[1].([]byte)))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0] != "1a" || got[2] != "3c" {
		t.Fatal(got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
