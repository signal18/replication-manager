// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package dbhelper

import (
	"strings"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
)

// PURGE BINARY LOGS TO takes a string literal. With a placeholder the driver prepares the statement on the server,
// which refused it with error 1064 on MariaDB 11.8.10 (PREPARE ... 'PURGE BINARY LOGS TO ?', prepare only).
func TestPurgeBinlogTo_SendsALiteralNotAPlaceholder(t *testing.T) {
	db, mock := mockDB(t, "mysql")
	mock.ExpectExec(`^PURGE BINARY LOGS TO 'binlog\.000007'$`).WithArgs().WillReturnResult(sqlmock.NewResult(0, 0))
	q, err := PurgeBinlogTo(db, "binlog.000007")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(q, "?") {
		t.Errorf("the statement holds a placeholder: %s", q)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// "db.binlog.000001" (a basename holding a dot) is refused as it was before this change: ValidateFilename is unchanged,
// the limit is stated here so a change of the pattern is a conscious one.
func TestPurgeBinlogTo_RefusesWhatCouldBreakTheLiteral(t *testing.T) {
	for _, name := range []string{"", "binlog.000007'; DROP DATABASE x; --", "bin'log.000001", "../binlog.000001", "binlog.0000a1", "a b.000001", "binlog.000001\n", " binlog.000001", "binlog.000001 ", "binlog.\u0660\u0661", "binlog.000001\x00", "binlog.000001\"", "binlog`.000001", "db.binlog.000001"} {
		db, mock := mockDB(t, "mysql")
		if _, err := PurgeBinlogTo(db, name); err == nil {
			t.Errorf("%q was accepted", name)
		}
		if err := mock.ExpectationsWereMet(); err != nil { // nothing was expected, nothing may be sent
			t.Errorf("%q: %v", name, err)
		}
	}
}
