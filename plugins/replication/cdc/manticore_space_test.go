// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"context"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/plugins/replication/wire"
)

// manticoreSpace runs SpaceForVersion of sales on an app of diskMB whose live index is a
// distributed table over two partitions of partMB each, beside another table of otherMB.
func manticoreSpace(t *testing.T, diskMB int, partMB, otherMB int64) string {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	m := &Manticore{db: sqlx.NewDb(db, "mysql")}
	m.Configure(wire.Config{TargetDiskMB: diskMB})
	if diskMB == 0 {
		return m.SpaceForVersion(context.Background(), "", "sales")
	}
	status := func(mb int64) *sqlmock.Rows {
		return sqlmock.NewRows([]string{"Variable_name", "Value"}).AddRow("table_type", "rt").AddRow("disk_bytes", strconv.FormatInt(mb<<20, 10))
	}
	mock.ExpectQuery(regexp.QuoteMeta("SHOW TABLES LIKE '%'")).WillReturnRows(sqlmock.NewRows([]string{"Table", "Type"}).
		AddRow("sales", "distributed").AddRow("sales_p1_vx", "rt").AddRow("sales_p2_vx", "rt").AddRow("other", "rt"))
	mock.ExpectQuery(regexp.QuoteMeta("DESC sales")).WillReturnRows(sqlmock.NewRows([]string{"Agent", "Type"}).
		AddRow("sales_p1_vx", "local").AddRow("sales_p2_vx", "local"))
	mock.MatchExpectationsInOrder(false)
	mock.ExpectQuery(regexp.QuoteMeta("SHOW TABLE sales_p1_vx STATUS")).WillReturnRows(status(partMB))
	mock.ExpectQuery(regexp.QuoteMeta("SHOW TABLE sales_p2_vx STATUS")).WillReturnRows(status(partMB))
	mock.ExpectQuery(regexp.QuoteMeta("SHOW TABLE other STATUS")).WillReturnRows(status(otherMB))
	why := m.SpaceForVersion(context.Background(), "", "sales")
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	return why
}

// A version of a Manticore index waits for room on its app: the app's disk less what its tables
// hold must take the live index's size and a tenth more (a 4 GB app filled by a 24M-row version,
// every part after refused by searchd's binlog, 08/12); an app's disk unknown never holds a build.
func TestManticoreSpaceForVersion(t *testing.T) {
	// 4 GB: 2 x 1500 MB live and 200 MB beside it, 896 MB free for the 3300 MB a version needs
	why := manticoreSpace(t, 4096, 1500, 200)
	if !strings.Contains(why, "needs 3300 MB free") || !strings.Contains(why, "896 MB free of its 4096 MB disk") {
		t.Fatalf("a full app: %q", why)
	}
	// 16 GB: room for the version
	if why := manticoreSpace(t, 16384, 1500, 200); why != "" {
		t.Fatalf("room on a 16 GB app: %q", why)
	}
	if why := manticoreSpace(t, 0, 0, 0); why != "" {
		t.Fatalf("the app's disk unknown: %q", why)
	}
}

// No live index yet (a first build): its size is unknown, the build goes on.
func TestManticoreSpaceNoLiveTable(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	m := &Manticore{db: sqlx.NewDb(db, "mysql")}
	m.Configure(wire.Config{TargetDiskMB: 4096})
	mock.ExpectQuery(regexp.QuoteMeta("SHOW TABLES LIKE '%'")).WillReturnRows(sqlmock.NewRows([]string{"Table", "Type"}).AddRow("other", "rt"))
	if why := m.SpaceForVersion(context.Background(), "", "sales"); why != "" {
		t.Fatalf("%q", why)
	}
}
