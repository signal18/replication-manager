package dbhelper

import (
	"errors"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/signal18/replication-manager/utils/version"
)

// A server restored from a physical backup takes the backup's GTID as its whole state: MariaDB its
// binlog state (the Gtid_list of its first binlog, which a reader at that GTID needs once the server
// is promoted) then its replica position; MySQL GTID_PURGED; PostgreSQL nothing (T23).
func TestSetRestoredGTIDState(t *testing.T) {
	maria, _ := version.NewVersionFromString("MariaDB", "11.8.9-MariaDB")
	mysql, _ := version.NewVersionFromString("MySQL", "8.4.11")
	pg, _ := version.NewVersionFromString("PostgreSQL", "PostgreSQL 17.11")

	db, mock := freshMock(t)
	mock.ExpectExec(regexp.QuoteMeta("SET GLOBAL gtid_binlog_state = '0-1-1004338'")).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta("SET GLOBAL gtid_slave_pos = ?")).WithArgs("0-1-1004338").WillReturnResult(sqlmock.NewResult(0, 0))
	if qs, err := SetRestoredGTIDState(db, maria, "0-1-1004338"); err != nil || len(qs) != 2 {
		t.Fatalf("%v %v", qs, err)
	}
	mock.ExpectExec(regexp.QuoteMeta("SET @@GLOBAL.GTID_PURGED = 'a5ce0000-0000-4000-8000-00000000b005:1-2'")).WillReturnResult(sqlmock.NewResult(0, 0))
	if _, err := SetRestoredGTIDState(db, mysql, "a5ce0000-0000-4000-8000-00000000b005:1-2"); err != nil {
		t.Fatal(err)
	}
	if _, err := SetRestoredGTIDState(db, pg, "x"); !errors.Is(err, ErrReplicaPositionPostgreSQL) {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
