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

func mockConn(t *testing.T) (*sqlx.Conn, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	conn, err := sqlx.NewDb(db, "mysql").Connx(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return conn, mock
}

// The rows-to-put delta of an index-mode destination gets its order column and the index on it in
// one ALTER; its primary key stays the destination's (made LIKE it).
func TestCreateIndexDeltaTablesIndexesTheOrder(t *testing.T) {
	conn, mock := mockConn(t)
	for i := 0; i < 4; i++ {
		mock.ExpectExec("CREATE").WillReturnResult(sqlmock.NewResult(0, 0))
	}
	mock.ExpectQuery("information_schema.COLUMNS").WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow("ol_w_id"))
	mock.ExpectExec(regexp.QuoteMeta("ADD COLUMN `_cdc_seq` BIGINT NOT NULL DEFAULT 0, ADD KEY `k_seq` (`_cdc_seq`)")).WillReturnResult(sqlmock.NewResult(0, 0))
	if q, err := CreateIndexDeltaTables(context.Background(), conn, "dwh", "sales", "replication_manager_schema", "r", "d", "a", []ColumnDef{{Name: "ol_w_id", Type: "smallint(6)"}}); err != nil {
		t.Fatalf("%v (%s)", err, q)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A delta made before the order was indexed gets the index once (online on InnoDB); one that has
// it is left alone.
func TestEnsureDeltaSeqKey(t *testing.T) {
	conn, mock := mockConn(t)
	mock.ExpectQuery("information_schema.STATISTICS").WithArgs("replication_manager_schema", "r", "_cdc_seq").WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(0))
	mock.ExpectExec(regexp.QuoteMeta("ALTER TABLE `replication_manager_schema`.`r` ADD KEY `k_seq` (`_cdc_seq`)")).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery("information_schema.STATISTICS").WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(1))
	for i := 0; i < 2; i++ {
		if q, err := EnsureDeltaSeqKey(context.Background(), conn, "replication_manager_schema", "r"); err != nil {
			t.Fatalf("%v (%s)", err, q)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
