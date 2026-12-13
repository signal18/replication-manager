// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package dbhelper

import (
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/signal18/replication-manager/utils/version"
)

// XA RECOVER on MariaDB/MySQL (each row named as XA COMMIT takes it, the count exact, the list
// bounded), pg_prepared_xacts on PostgreSQL (#2554).
func TestGetPreparedXATransactions(t *testing.T) {
	maria, _ := version.NewVersionFromString("MariaDB", "11.8.9-MariaDB")
	mysql, _ := version.NewVersionFromString("MySQL", "8.4.6")
	pg, _ := version.NewVersionFromString("PostgreSQL", "PostgreSQL 17.11")

	t.Run("MariaDB XA RECOVER", func(t *testing.T) {
		db, mock := freshMock(t)
		mock.ExpectQuery("^XA RECOVER$").WillReturnRows(sqlmock.NewRows([]string{"formatID", "gtrid_length", "bqual_length", "data"}).
			AddRow(int64(1), int64(5), int64(2), []byte("trx-1b1")).
			AddRow(int64(0), int64(2), int64(0), []byte{0x01, 0xff}))
		n, ids, _, err := GetPreparedXATransactions(db, maria, 5*time.Second)
		if err != nil || n != 2 || len(ids) != 2 {
			t.Fatalf("count %d ids %v err %v", n, ids, err)
		}
		if ids[0] != "'trx-1','b1',1" {
			t.Fatalf("printable identifier: %s", ids[0])
		}
		if ids[1] != "X'01FF','',0" {
			t.Fatalf("binary identifier: %s", ids[1])
		}
	})
	t.Run("none prepared", func(t *testing.T) {
		db, mock := freshMock(t)
		mock.ExpectQuery("^XA RECOVER$").WillReturnRows(sqlmock.NewRows([]string{"formatID", "gtrid_length", "bqual_length", "data"}))
		if n, ids, _, err := GetPreparedXATransactions(db, mysql, 5*time.Second); err != nil || n != 0 || len(ids) != 0 {
			t.Fatalf("count %d ids %v err %v", n, ids, err)
		}
	})
	t.Run("the list is bounded, the count is not", func(t *testing.T) {
		db, mock := freshMock(t)
		rows := sqlmock.NewRows([]string{"formatID", "gtrid_length", "bqual_length", "data"})
		for i := 0; i < PreparedXALimit+5; i++ {
			rows.AddRow(int64(1), int64(1), int64(0), []byte("x"))
		}
		mock.ExpectQuery("^XA RECOVER$").WillReturnRows(rows)
		if n, ids, _, err := GetPreparedXATransactions(db, maria, 5*time.Second); err != nil || n != PreparedXALimit+5 || len(ids) != PreparedXALimit {
			t.Fatalf("count %d ids %d err %v", n, len(ids), err)
		}
	})
	t.Run("a refusal is returned (MySQL 8 without XA_RECOVER_ADMIN)", func(t *testing.T) {
		db, mock := freshMock(t)
		mock.ExpectQuery("^XA RECOVER$").WillReturnError(errors.New("Error 1227: Access denied; you need (at least one of) the XA_RECOVER_ADMIN privilege(s)"))
		if _, _, _, err := GetPreparedXATransactions(db, mysql, 5*time.Second); err == nil {
			t.Fatal("a refused XA RECOVER must not read as no prepared transaction")
		}
	})
	t.Run("PostgreSQL pg_prepared_xacts", func(t *testing.T) {
		db, mock := freshMock(t)
		mock.ExpectQuery("FROM pg_prepared_xacts").WillReturnRows(sqlmock.NewRows([]string{"gid"}).AddRow("a'b"))
		n, ids, _, err := GetPreparedXATransactions(db, pg, 5*time.Second)
		if err != nil || n != 1 || len(ids) != 1 || ids[0] != "'a''b'" {
			t.Fatalf("count %d ids %v err %v", n, ids, err)
		}
	})
}
