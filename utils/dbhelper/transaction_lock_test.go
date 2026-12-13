// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package dbhelper

import (
	"context"
	"errors"
	"regexp"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/utils/version"
)

// mockDriverConn is one session pinned out of a sqlmock pool of the given driver ("mysql", "postgres").
func mockDriverConn(t *testing.T, driver string) (*sqlx.Conn, sqlmock.Sqlmock) {
	t.Helper()
	db, mock := mockDB(t, driver)
	conn, err := db.Connx(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn, mock
}

func exact(q string) string { return "^" + regexp.QuoteMeta(q) + "$" }

func TestSetSessionLockWaitTimeout(t *testing.T) {
	ctx := context.Background()
	conn, mock := mockDriverConn(t, "mysql")
	mock.ExpectExec(exact("SET SESSION lock_wait_timeout = 7")).WillReturnResult(sqlmock.NewResult(0, 0))
	if q, err := SetSessionLockWaitTimeout(ctx, conn, 7); err != nil || q != "SET SESSION lock_wait_timeout = 7" {
		t.Fatalf("MariaDB/MySQL: %q %v", q, err)
	}
	if q, err := SetSessionLockWaitTimeout(ctx, conn, 0); err != nil || q != "" {
		t.Fatalf("no wait: %q %v", q, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}

	pg, pgmock := mockDriverConn(t, "postgres")
	pgmock.ExpectExec(exact("SET lock_timeout = '7s'")).WillReturnResult(sqlmock.NewResult(0, 0))
	if q, err := SetSessionLockWaitTimeout(ctx, pg, 7); err != nil || q != "SET lock_timeout = '7s'" {
		t.Fatalf("PostgreSQL: %q %v", q, err)
	}
	if err := pgmock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// The lock statements run on the session they are given: the read lock and its release on the same one.
func TestLockStatementsOnTheirSession(t *testing.T) {
	ctx := context.Background()
	conn, mock := mockDriverConn(t, "mysql")
	for _, q := range []string{"FLUSH NO_WRITE_TO_BINLOG TABLES WITH READ LOCK", "FLUSH TABLES", "FLUSH NO_WRITE_TO_BINLOG TABLES", "UNLOCK TABLES"} {
		mock.ExpectExec(exact(q)).WillReturnResult(sqlmock.NewResult(0, 0))
	}
	for _, f := range []func(context.Context, *sqlx.Conn) (string, error){FlushTablesWithReadLock, FlushTables, FlushTablesNoLog, UnlockTablesConn} {
		if q, err := f(ctx, conn); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// PostgreSQL has no FLUSH TABLES nor global read lock: an error, no SQL sent; nothing to unlock (T23).
func TestLockStatementsOnPostgreSQL(t *testing.T) {
	ctx := context.Background()
	conn, mock := mockDriverConn(t, "postgres")
	for _, f := range []func(context.Context, *sqlx.Conn) (string, error){FlushTablesWithReadLock, FlushTables, FlushTablesNoLog} {
		if q, err := f(ctx, conn); !errors.Is(err, errNoFlushTablesPostgreSQL) {
			t.Fatalf("%s on PostgreSQL: %v", q, err)
		}
	}
	if q, err := UnlockTablesConn(ctx, conn); err != nil || q != "" {
		t.Fatalf("UNLOCK TABLES on PostgreSQL: %q %v", q, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A lock statement that waits ends with its context (#2553: a FLUSH TABLES waited 17 minutes).
func TestLockStatementsEndWithTheirContext(t *testing.T) {
	conn, mock := mockDriverConn(t, "mysql")
	mock.ExpectExec(exact("FLUSH NO_WRITE_TO_BINLOG TABLES WITH READ LOCK")).WillDelayFor(5 * time.Second).WillReturnResult(sqlmock.NewResult(0, 0))
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := FlushTablesWithReadLock(ctx, conn); err == nil {
		t.Fatal("a read lock that waited past its deadline answered no error")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("waited %s", elapsed)
	}
}

func TestSetReadOnlyWithinItsContext(t *testing.T) {
	db, mock := mockDB(t, "mysql")
	mock.ExpectExec(exact("SET GLOBAL read_only=0")).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(exact("SET GLOBAL super_read_only=1")).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(exact("SET GLOBAL read_only=1")).WillDelayFor(5 * time.Second).WillReturnResult(sqlmock.NewResult(0, 0))
	if q, err := SetReadOnly(context.Background(), db, false); err != nil || q != "SET GLOBAL read_only=0" {
		t.Fatalf("read_only off: %q %v", q, err)
	}
	if q, err := SetSuperReadOnly(context.Background(), db, true); err != nil || q != "SET GLOBAL super_read_only=1" {
		t.Fatalf("super_read_only on: %q %v", q, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := SetReadOnly(ctx, db, true); err == nil {
		t.Fatal("read_only on past its deadline answered no error")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("waited %s", elapsed)
	}
}

// PostgreSQL: SetReadOnly sets its read-only default; there is no super_read_only.
func TestSetReadOnlyOnPostgreSQL(t *testing.T) {
	db, mock := mockDB(t, "postgres")
	for _, q := range []string{"SET default_transaction_read_only = off", "ALTER SYSTEM SET default_transaction_read_only = on", "SELECT pg_reload_conf()", "RESET default_transaction_read_only"} {
		mock.ExpectExec(exact(q)).WillReturnResult(sqlmock.NewResult(0, 0))
	}
	if _, err := SetReadOnly(context.Background(), db, true); err != nil {
		t.Fatal(err)
	}
	if _, err := SetSuperReadOnly(context.Background(), db, true); err == nil {
		t.Fatal("super_read_only on PostgreSQL answered no error")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestFlushBinaryLogs(t *testing.T) {
	mariadb := &version.Version{Flavor: "MariaDB", Major: 10, Minor: 11}
	postgres := &version.Version{Flavor: "PostgreSQL", Major: 16}
	db, mock := mockDB(t, "mysql")
	mock.ExpectExec(exact("FLUSH BINARY LOGS")).WillReturnResult(sqlmock.NewResult(0, 0))
	if _, err := FlushBinaryLogs(context.Background(), db, mariadb); err != nil {
		t.Fatal(err)
	}
	// on the session that holds a read lock
	conn, cmock := mockDriverConn(t, "mysql")
	cmock.ExpectExec(exact("FLUSH BINARY LOGS")).WillReturnResult(sqlmock.NewResult(0, 0))
	if _, err := FlushBinaryLogs(context.Background(), conn, mariadb); err != nil {
		t.Fatal(err)
	}
	pg, pgmock := mockDB(t, "postgres")
	pgmock.ExpectExec(exact("SELECT pg_switch_wal()")).WillReturnResult(sqlmock.NewResult(0, 0))
	if q, err := FlushBinaryLogs(context.Background(), pg, postgres); err != nil || q != "SELECT pg_switch_wal()" {
		t.Fatalf("PostgreSQL: %q %v", q, err)
	}
	for _, m := range []sqlmock.Sqlmock{mock, cmock, pgmock} {
		if err := m.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	}
}

// A discarded session is closed, never given back to the pool.
func TestDiscardConn(t *testing.T) {
	db, mock := mockDB(t, "mysql")
	conn, err := db.Connx(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectClose()
	if err := DiscardConn(conn); err != nil {
		t.Fatal(err)
	}
	if err := DiscardConn(conn); err != nil {
		t.Fatalf("second discard: %v", err)
	}
	if err := DiscardConn(nil); err != nil {
		t.Fatalf("nil: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("the session was not closed: %v", err)
	}
	if st := db.Stats(); st.Idle != 0 || st.OpenConnections != 0 {
		t.Fatalf("pool after discard: %d idle, %d open", st.Idle, st.OpenConnections)
	}
}

// InjectLongTrx runs its transaction on one session and discards it.
func TestInjectLongTrx(t *testing.T) {
	db, mock := mockDB(t, "mysql")
	for _, q := range []string{
		"CREATE DATABASE IF NOT EXISTS replication_manager_schema",
		"DROP TABLE IF EXISTS replication_manager_schema.bench",
		"CREATE TABLE IF NOT EXISTS replication_manager_schema.bench(id bigint unsigned primary key auto_increment, val bigint unsigned)",
		"INSERT INTO replication_manager_schema.bench(val) VALUES(1)",
	} {
		mock.ExpectExec(exact(q)).WillReturnResult(sqlmock.NewResult(0, 0))
	}
	mock.ExpectQuery(exact("SELECT val FROM replication_manager_schema.bench")).WillReturnRows(sqlmock.NewRows([]string{"val"}).AddRow(1))
	mock.ExpectQuery(exact("SELECT val FROM replication_manager_schema.bench")).WillReturnRows(sqlmock.NewRows([]string{"val"}).AddRow(1))
	for _, q := range []string{"START TRANSACTION", "INSERT INTO replication_manager_schema.bench(val) VALUES(1)", "SELECT SLEEP(3)", "COMMIT"} {
		mock.ExpectExec(exact(q)).WillReturnResult(sqlmock.NewResult(0, 0))
	}
	mock.ExpectClose()
	if err := InjectLongTrx(db, 3); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	if st := db.Stats(); st.MaxOpenConnections != 0 || st.Idle != 0 {
		t.Fatalf("pool after InjectLongTrx: %+v", st)
	}
}
