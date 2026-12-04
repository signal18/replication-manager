// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package dbhelper

import (
	"context"
	"regexp"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
)

// The init's snapshot: REPEATABLE READ for the session, then the snapshot (MariaDB, MySQL); a
// PostgreSQL source opens a REPEATABLE READ transaction.
func TestStartConsistentSnapshot(t *testing.T) {
	for _, c := range []struct {
		driver string
		want   []string
	}{
		{"mysql", []string{"SET SESSION TRANSACTION ISOLATION LEVEL REPEATABLE READ", "START TRANSACTION WITH CONSISTENT SNAPSHOT"}},
		{"postgres", []string{"BEGIN ISOLATION LEVEL REPEATABLE READ"}},
	} {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		for _, q := range c.want {
			mock.ExpectExec(regexp.QuoteMeta(q)).WillReturnResult(sqlmock.NewResult(0, 0))
		}
		conn, err := sqlx.NewDb(db, c.driver).Connx(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		ran, err := StartConsistentSnapshot(context.Background(), conn)
		if err != nil || len(ran) != len(c.want) {
			t.Fatal(c.driver, ran, err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(c.driver, err)
		}
		conn.Close()
		db.Close()
	}
}
