// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package dbhelper

import (
	"context"
	sqldriver "database/sql/driver"
	"errors"
	"slices"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/utils/gtid"
	"github.com/signal18/replication-manager/utils/version"
)

func TestFirstBinlogGTIDs(t *testing.T) {
	const file = "bin-log.000001"
	const stmt = "SHOW BINLOG EVENTS IN 'bin-log.000001' LIMIT 10"
	readErr := errors.New("binlog unavailable")
	rows := func() *sqlmock.Rows {
		return sqlmock.NewRows([]string{"Log_name", "Pos", "Event_type", "Server_id", "End_log_pos", "Info"})
	}
	first := gtid.Gtid{DomainID: 0, ServerID: 7, SeqNo: 4}
	second := gtid.Gtid{DomainID: 2, ServerID: 8, SeqNo: 3}
	for _, tc := range []struct {
		name string
		rows *sqlmock.Rows
		want gtid.List
		bad  bool
	}{
		{"first per domain", rows().AddRow(file, 4, "Format_desc", 7, 32, nil).
			AddRow(file, 32, "Gtid", 7, 56, "GTID 0-7-4 START ALTER").
			AddRow(file, 56, "Gtid", 7, 80, "BEGIN GTID 0-7-9 cid=23").
			AddRow(file, 80, "Gtid", 8, 104, "XA START X'31',X'',1 GTID 2-8-3"), gtid.List{first, second}, false},
		{"begin first", rows().AddRow(file, 32, "Gtid", 7, 56, "BEGIN GTID 0-7-4 cid=23"), gtid.List{first}, false},
		{"no GTID event", rows().AddRow(file, 4, "Query", 7, 32, "SELECT 'GTID 0-7-4'"), nil, false},
		{"malformed event is not skipped", rows().AddRow(file, 32, "Gtid", 7, 56, "BEGIN GTID 0-7-x").
			AddRow(file, 56, "Gtid", 7, 80, "GTID 0-7-9"), nil, true},
		{"numeric overflow", rows().AddRow(file, 32, "Gtid", 7, 56, "GTID 0-4294967296-4"), nil, true},
		{"iteration error discards partial evidence", rows().AddRow(file, 32, "Gtid", 7, 56, "GTID 0-7-4").
			AddRow(file, 56, "Gtid", 8, 80, "GTID 2-8-3").RowError(1, readErr), nil, true},
		{"query error", nil, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()
			q := mock.ExpectQuery(stmt).WithArgs([]sqldriver.Value{}...)
			if tc.rows == nil {
				q.WillReturnError(readErr)
			} else {
				q.WillReturnRows(tc.rows).RowsWillBeClosed()
			}
			got, query, err := FirstBinlogGTIDs(context.Background(), sqlx.NewDb(d, "mysql"), gtidTestVersion("MariaDB", 11, 8, 10), file, 10)
			if query != stmt || (err != nil) != tc.bad || !slices.Equal(got, tc.want) {
				t.Fatalf("got %v, %q, %v; want %v, %q, error=%v", got, query, err, tc.want, stmt, tc.bad)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestFirstBinlogGTIDsRejectsBeforeQuery(t *testing.T) {
	maria := gtidTestVersion("MariaDB", 10, 11, 20)
	for _, tc := range []struct {
		name        string
		ver         *version.Version
		file        string
		limit       int
		unsupported bool
	}{
		{"MySQL", gtidTestVersion("MySQL", 8, 4, 13), "bin.000001", 10, true},
		{"Percona", gtidTestVersion("Percona", 8, 4, 13), "bin.000001", 10, true},
		{"PostgreSQL", gtidTestVersion("PostgreSQL", 17, 0, 0), "bin.000001", 10, true},
		{"nil version", nil, "bin.000001", 10, true},
		{"invalid filename", maria, "bin.000001'", 10, false},
		{"zero limit", maria, "bin.000001", 0, false},
		{"over limit", maria, "bin.000001", 61, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A nil connection makes an unintended query fail the test, not return a mock error.
			got, query, err := FirstBinlogGTIDs(context.Background(), nil, tc.ver, tc.file, tc.limit)
			if got != nil || query != "" || err == nil || errors.Is(err, ErrGtidRetentionNotMySQL) != tc.unsupported {
				t.Fatalf("got %v, %q, %v; want no query and an error (unsupported=%v)", got, query, err, tc.unsupported)
			}
		})
	}
}
