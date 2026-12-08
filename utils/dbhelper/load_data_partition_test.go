// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package dbhelper

import (
	"context"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
)

// A LOAD DATA into one partition names it (a row outside it refused by the server); "" the whole
// table, as LoadDataLocal; PostgreSQL has no LOAD DATA: an error, nothing run.
func TestLoadDataLocalPartition(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	conn, err := sqlx.NewDb(db, "sqlmock").Connx(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	mock.ExpectExec(regexp.QuoteMeta("INTO TABLE `dwh`.`sales_v` PARTITION (`p00000000000025`) CHARACTER SET binary")).WillReturnResult(sqlmock.NewResult(0, 2))
	mock.ExpectExec(regexp.QuoteMeta("INTO TABLE `dwh`.`sales_v` CHARACTER SET binary")).WillReturnResult(sqlmock.NewResult(0, 2))
	if q, err := LoadDataLocalPartition(context.Background(), conn, "dwh", "sales_v", "p00000000000025", "t1", []byte("1\t2\n")); err != nil {
		t.Fatal(q, err)
	}
	if q, err := LoadDataLocal(context.Background(), conn, "dwh", "sales_v", "t2", []byte("1\t2\n")); err != nil {
		t.Fatal(q, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	pconn, pmock := pgMock(t)
	if _, err := LoadDataLocalPartition(context.Background(), pconn, "dwh", "sales_v", "p1", "t3", nil); err == nil {
		t.Fatal("PostgreSQL: an error")
	}
	if err := pmock.ExpectationsWereMet(); err != nil {
		t.Fatal("nothing run on PostgreSQL", err)
	}
}
