// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package dbhelper

import (
	"context"
	"errors"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
)

// MariaDB: the session's values read, the mode set in order (allow_unsorted before the mode on),
// ended and given back; a statement refused half way ends the mode and gives the session back at
// once. PostgreSQL: no such mode, an error and nothing run.
func TestRocksDBBulkLoadSession(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	conn, err := sqlx.NewDb(db, "mysql").Connx(ctx)
	if err != nil {
		t.Fatal(err)
	}
	restore := regexp.QuoteMeta("SET SESSION rocksdb_bulk_load_allow_unsorted = 0, rocksdb_bulk_load_allow_sk = 0, unique_checks = 1, sql_log_bin = 0")
	mock.ExpectQuery(regexp.QuoteMeta(RocksDBBulkLoadPrevious)).WillReturnRows(sqlmock.NewRows([]string{"a", "b", "c", "d"}).AddRow(0, 1, 0, 0))
	for _, q := range RocksDBBulkLoadBeginStatements {
		mock.ExpectExec(regexp.QuoteMeta(q)).WillReturnResult(sqlmock.NewResult(0, 0))
	}
	prev, run, err := RocksDBBulkLoadBegin(ctx, conn)
	if err != nil || len(run) != 6 || prev.UniqueChecks != 1 || prev.SqlLogBin != 0 {
		t.Fatalf("%+v %v %v", prev, run, err)
	}
	mock.ExpectExec(regexp.QuoteMeta(RocksDBBulkLoadEndStatement)).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(restore).WillReturnResult(sqlmock.NewResult(0, 0))
	if _, err := RocksDBBulkLoadEnd(ctx, conn, prev); err != nil {
		t.Fatal(err)
	}
	// refused half way (no privilege for sql_log_bin): the mode ended, the session given back
	mock.ExpectQuery(regexp.QuoteMeta(RocksDBBulkLoadPrevious)).WillReturnRows(sqlmock.NewRows([]string{"a", "b", "c", "d"}).AddRow(0, 1, 0, 0))
	mock.ExpectExec(regexp.QuoteMeta(RocksDBBulkLoadBeginStatements[0])).WillReturnError(errors.New("denied"))
	mock.ExpectExec(regexp.QuoteMeta(RocksDBBulkLoadEndStatement)).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(restore).WillReturnResult(sqlmock.NewResult(0, 0))
	if _, _, err := RocksDBBulkLoadBegin(ctx, conn); err == nil {
		t.Fatal("a refused statement is an error")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}

	pdb, pmock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer pdb.Close()
	pconn, err := sqlx.NewDb(pdb, "pgx").Connx(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, run, err := RocksDBBulkLoadBegin(ctx, pconn); err == nil || len(run) != 0 {
		t.Fatalf("PostgreSQL: %v %v", run, err)
	}
	if run, err := RocksDBBulkLoadEnd(ctx, pconn, RocksDBBulkSession{}); err != nil || len(run) != 0 {
		t.Fatalf("PostgreSQL end: %v %v", run, err)
	}
	if err := pmock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// The sorted bulk load sets allow_unsorted 0; MyRocks' refusals of an unsorted row or an overlap are
// recognized (its fallback reloads unsorted), any other error is not.
func TestRocksDBBulkLoadSorted(t *testing.T) {
	if RocksDBBulkLoadSortedBeginStatements[3] != "SET SESSION rocksdb_bulk_load_allow_unsorted = 0" || RocksDBBulkLoadBeginStatements[3] != "SET SESSION rocksdb_bulk_load_allow_unsorted = 1" {
		t.Fatal(RocksDBBulkLoadSortedBeginStatements, RocksDBBulkLoadBeginStatements)
	}
	for msg, refused := range map[string]bool{
		"Error 2014 (HY000): Rows must be inserted in primary key order during bulk load operation": true,
		"Error 2015: Rows inserted during bulk load must not overlap existing rows":                 true,
		"Error 1296: Got error 10 'Operation aborted' from ROCKSDB":                                false,
	} {
		if RocksDBBulkLoadRefusedOrder(errors.New(msg)) != refused {
			t.Errorf("%q: refused %v expected", msg, refused)
		}
	}
}
