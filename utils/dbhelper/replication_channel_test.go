package dbhelper

import (
	"database/sql"
	sqldriver "database/sql/driver"
	"errors"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/utils/version"
)

// The link of a channel is ONE channel, the default one ("") included (#2453): on MySQL/Percona
// a statement without FOR CHANNEL acts on EVERY channel, so the single-link helpers always name
// theirs and only the explicit all-channel wipe (ResetAllSlaves) does not. These tests check the
// text of the statements sent to a mock that matches them EXACTLY; the server's acceptance of
// FOR CHANNEL '' is not proved by them.

// exactMock is a mock matching the statement text exactly: sqlmock's default matcher is an
// unanchored regular expression, under which "STOP REPLICA" also matches the same statement
// with a FOR CHANNEL clause.
func exactMock(t *testing.T) (*sqlx.DB, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return sqlx.NewDb(db, "sqlmock"), mock
}

// channelCase is a MySQL/Percona version and what its dispatch says: the verb (REPLICA from 8.4,
// SLAVE before), whether the default channel is named (FOR CHANNEL exists from 5.7.6), the
// position-wait function (SOURCE_POS_WAIT from 8.0.26).
type channelCase struct {
	v        *version.Version
	verb     string
	nameDef  bool
	waitFunc string
}

var channelCases = []channelCase{
	{&version.Version{Flavor: "MySQL", Major: 8, Minor: 4, Release: 5}, "REPLICA", true, "SOURCE_POS_WAIT"},
	{&version.Version{Flavor: "MySQL", Major: 8, Minor: 0, Release: 35}, "SLAVE", true, "SOURCE_POS_WAIT"},
	{&version.Version{Flavor: "MySQL", Major: 8, Minor: 0, Release: 20}, "SLAVE", true, "MASTER_POS_WAIT"},
	{&version.Version{Flavor: "MySQL", Major: 5, Minor: 7, Release: 44}, "SLAVE", true, "MASTER_POS_WAIT"},
	{&version.Version{Flavor: "Percona", Major: 8, Minor: 4, Release: 0}, "REPLICA", true, "SOURCE_POS_WAIT"},
	{&version.Version{Flavor: "Percona", Major: 8, Minor: 0, Release: 35}, "SLAVE", true, "SOURCE_POS_WAIT"},
	// before 5.7.6 there are no channels: the one link is the default one, no clause
	{&version.Version{Flavor: "MySQL", Major: 5, Minor: 6, Release: 51}, "SLAVE", false, "MASTER_POS_WAIT"},
}

// clause is the FOR CHANNEL clause the statements of channel carry on that version.
func (c channelCase) clause(channel string) string {
	if channel == "" && !c.nameDef {
		return ""
	}
	return " FOR CHANNEL '" + channel + "'"
}

func (c channelCase) label(channel string) string {
	return c.v.Flavor + " " + c.v.ToString() + " channel " + `"` + channel + `"`
}

// Stop, start, the thread variants, ResetPositions (RESET) and Remove (RESET ALL) act on the
// channel asked for and no other, the default channel ("") included: never a statement without
// FOR CHANNEL (every channel) on a server that has channels.
func TestMySQLSingleLinkStatementsNameTheChannel(t *testing.T) {
	ops := []struct {
		name string
		run  func(*sqlx.DB, string, *version.Version) (string, error)
		stmt func(verb string) string // the statement without its channel clause
	}{
		{"StopSlave", StopSlave, func(v string) string { return "STOP " + v }},
		{"StartSlave", StartSlave, func(v string) string { return "START " + v }},
		{"StopSlaveIOThread", StopSlaveIOThread, func(v string) string { return "STOP " + v + " IO_THREAD" }},
		{"StopSlaveSQLThread", StopSlaveSQLThread, func(v string) string { return "STOP " + v + " SQL_THREAD" }},
		{"StartSlaveIOThread", StartSlaveIOThread, func(v string) string { return "START " + v + " IO_THREAD" }},
		{"StartSlaveSQLThread", StartSlaveSQLThread, func(v string) string { return "START " + v + " SQL_THREAD" }},
		{"ResetSlave (positions, ResetPositions)", func(db *sqlx.DB, ch string, v *version.Version) (string, error) {
			return ResetSlave(db, false, ch, v)
		}, func(v string) string { return "RESET " + v }},
		{"ResetSlave ALL (Remove)", func(db *sqlx.DB, ch string, v *version.Version) (string, error) {
			return ResetSlave(db, true, ch, v)
		}, func(v string) string { return "RESET " + v + " ALL" }},
	}
	for _, c := range channelCases {
		for _, channel := range []string{"", "managed"} {
			for _, op := range ops {
				want := op.stmt(c.verb) + c.clause(channel)
				db, mock := exactMock(t)
				mock.ExpectExec(want).WillReturnResult(sqlmock.NewResult(0, 0))
				got, err := op.run(db, channel, c.v)
				if err != nil || got != want {
					t.Errorf("%s %s: got %q, %v; want %q", op.name, c.label(channel), got, err, want)
				}
				if err := mock.ExpectationsWereMet(); err != nil {
					t.Errorf("%s %s: %v", op.name, c.label(channel), err)
				}
				if c.nameDef && !strings.Contains(got, " FOR CHANNEL '"+channel+"'") {
					t.Errorf("%s %s: %q does not name its channel", op.name, c.label(channel), got)
				}
			}
		}
	}
}

// The status of the default channel is read with the empty channel name and a named channel's
// with its name, on 8.0 and 8.4 alike (8.4 sent no clause for a named channel: its first row, any channel,
// came back).
func TestMySQLStatusReadsOneChannel(t *testing.T) {
	for _, c := range channelCases {
		for _, channel := range []string{"", "managed"} {
			want := "SHOW " + c.verb + " STATUS" + c.clause(channel)
			db, mock := exactMock(t)
			mock.ExpectQuery(want).WillReturnRows(sqlmock.NewRows([]string{"Channel_Name"}).AddRow(channel))
			ss, query, err := GetSlaveStatus(db, channel, c.v)
			if err != nil || query != want {
				t.Errorf("%s: query %q, %v; want %q", c.label(channel), query, err, want)
			}
			if got := ss.ConnectionName.String; got != channel {
				t.Errorf("%s: status of channel %q", c.label(channel), got)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Errorf("%s: %v", c.label(channel), err)
			}
		}
	}
}

// A default channel the server does not have is no row (sql.ErrNoRows): the status read does not
// answer with another channel's row. A named channel the server does not have is the server's
// error, kept.
func TestMySQLStatusOfAMissingChannel(t *testing.T) {
	for _, c := range channelCases {
		db, mock := exactMock(t)
		mock.ExpectQuery("SHOW " + c.verb + " STATUS" + c.clause("")).WillReturnRows(sqlmock.NewRows([]string{"Channel_Name"}))
		if _, _, err := GetSlaveStatus(db, "", c.v); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("%s: missing default channel: want sql.ErrNoRows, got %v", c.label(""), err)
		}

		db, mock = exactMock(t)
		serverErr := errors.New("Error 3074: Slave channel 'managed' does not exist.")
		mock.ExpectQuery("SHOW " + c.verb + " STATUS" + c.clause("managed")).WillReturnError(serverErr)
		if _, _, err := GetSlaveStatus(db, "managed", c.v); !errors.Is(err, serverErr) {
			t.Errorf("%s: missing named channel: want the server's error, got %v", c.label("managed"), err)
		}
	}
}

// CHANGE REPLICATION SOURCE / CHANGE MASTER names the channel it points, the default one included
// (a server with several channels refuses it without one, 3079).
func TestMySQLChangeMasterNamesTheChannel(t *testing.T) {
	var got string
	capture := sqlmock.QueryMatcherFunc(func(_, actual string) error { got = actual; return nil })
	for _, c := range channelCases {
		for _, channel := range []string{"", "managed"} {
			db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(capture))
			if err != nil {
				t.Fatal(err)
			}
			mock.ExpectExec("CHANGE").WillReturnResult(sqlmock.NewResult(0, 0))
			opt := ChangeMasterOpt{Host: "db1", Port: "3306", User: "repl", Password: "pw", Retry: "10", Heartbeat: "1", Mode: "SLAVE_POS", Channel: channel}
			cm, err := ChangeMaster(sqlx.NewDb(db, "sqlmock"), opt, c.v)
			db.Close()
			if err != nil {
				t.Fatalf("%s: %v", c.label(channel), err)
			}
			// the statement returned has the password masked, the one sent has it
			if cm != strings.ReplaceAll(got, "'pw'", "'XXX'") {
				t.Errorf("%s: returned %q, sent %q", c.label(channel), cm, got)
			}
			if want := c.clause(channel); want == "" {
				if strings.Contains(got, "FOR CHANNEL") {
					t.Errorf("%s: no channel before 5.7.6: %q", c.label(channel), got)
				}
			} else if !strings.HasSuffix(got, want) {
				t.Errorf("%s: want the statement to end with %q, got %q", c.label(channel), want, got)
			}
			if !strings.HasPrefix(got, "CHANGE REPLICATION SOURCE TO") && !strings.HasPrefix(got, "CHANGE  MASTER TO") {
				t.Errorf("%s: %q", c.label(channel), got)
			}
		}
	}
}

// The wait for a position names the channel as its fourth argument, the default one ("") included:
// the 3-argument form is refused by a server with several channels (3079).
func TestMySQLPositionWaitNamesTheChannel(t *testing.T) {
	for _, c := range channelCases {
		for _, channel := range []string{"", "managed"} {
			query := "SELECT " + c.waitFunc + "(?, ?, ?, ?)"
			args := []sqldriver.Value{"binlog.000003", "1234", 10, channel}
			if c.clause(channel) == "" {
				query = "SELECT " + c.waitFunc + "(?, ?, ?)"
				args = args[:3]
			}

			db, mock := exactMock(t)
			mock.ExpectQuery(query).WithArgs(args...).WillReturnRows(sqlmock.NewRows([]string{"r"}).AddRow(0))
			if reached, _, err := MasterPosWaitReached(db, c.v, "binlog.000003", "1234", 10, channel); err != nil || !reached {
				t.Errorf("MasterPosWaitReached %s: %v, %v", c.label(channel), reached, err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Errorf("MasterPosWaitReached %s: %v", c.label(channel), err)
			}

			db, mock = exactMock(t)
			mock.ExpectExec(query).WithArgs(args...).WillReturnResult(sqlmock.NewResult(0, 0))
			if _, err := MasterPosWait(db, c.v, "binlog.000003", "1234", 10, channel); err != nil {
				t.Errorf("MasterPosWait %s: %v", c.label(channel), err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Errorf("MasterPosWait %s: %v", c.label(channel), err)
			}
		}
	}
}

// ResetAllSlaves is the explicit all-channel wipe: on MySQL/Percona it sends STOP and RESET ALL
// WITHOUT FOR CHANNEL (every channel), the statements the single-link helpers no longer send for
// "", and the outcome does not depend on which channel SHOW lists first. The SHOW (every channel
// listed) only tells whether there is a channel to wipe: none is sql.ErrNoRows and no statement.
func TestMySQLResetAllSlavesStaysAllChannel(t *testing.T) {
	orders := []struct {
		name     string
		channels []string
	}{
		{"default listed first", []string{"", "ext"}},
		{"named listed first", []string{"ext", ""}},
		{"several named, none default", []string{"ext", "other"}},
		{"the default channel only", []string{""}},
		{"one named channel only", []string{"ext"}},
	}
	for _, c := range channelCases {
		for _, order := range orders {
			label := c.v.Flavor + " " + c.v.ToString() + ", " + order.name
			db, mock := exactMock(t)
			rows := sqlmock.NewRows([]string{"Channel_Name"})
			for _, ch := range order.channels {
				rows.AddRow(ch)
			}
			mock.ExpectQuery("SHOW " + c.verb + " STATUS").WillReturnRows(rows)
			mock.ExpectExec("STOP " + c.verb).WillReturnResult(sqlmock.NewResult(0, 0))
			mock.ExpectExec("RESET " + c.verb + " ALL").WillReturnResult(sqlmock.NewResult(0, 0))
			logs, err := ResetAllSlaves(db, c.v)
			if err != nil {
				t.Errorf("%s: %v", label, err)
			}
			if strings.Contains(logs, "FOR CHANNEL") {
				t.Errorf("%s: the all-channel wipe names a channel: %q", label, logs)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Errorf("%s: %v", label, err)
			}
		}

		// no channel at all: the missing-channel result, no STOP or RESET sent
		db, mock := exactMock(t)
		mock.ExpectQuery("SHOW " + c.verb + " STATUS").WillReturnRows(sqlmock.NewRows([]string{"Channel_Name"}))
		logs, err := ResetAllSlaves(db, c.v)
		if !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("%s, no channel: want sql.ErrNoRows, got %v", c.v.ToString(), err)
		}
		if strings.Contains(logs, "STOP") || strings.Contains(logs, "RESET") {
			t.Errorf("%s, no channel: a statement was sent: %q", c.v.ToString(), logs)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Errorf("%s, no channel: %v", c.v.ToString(), err)
		}

		// a failed read is returned, nothing is sent
		db, mock = exactMock(t)
		readErr := errors.New("read refused")
		mock.ExpectQuery("SHOW " + c.verb + " STATUS").WillReturnError(readErr)
		if logs, err := ResetAllSlaves(db, c.v); !errors.Is(err, readErr) || strings.Contains(logs, "RESET") {
			t.Errorf("%s, failed read: %q, %v", c.v.ToString(), logs, err)
		}

		// the two requests differ: one link "" names its channel, the wipe does not
		if single, all := ResetSlaveStatement(true, "", c.v), allChannelsResetStatement(c.v); c.nameDef && single == all {
			t.Errorf("%s: the single-link RESET ALL of \"\" and the all-channel one are both %q", c.v.ToString(), single)
		}
	}
}

// StopAllSlaves is the explicit stop of every channel: STOP ALL SLAVES on MariaDB, and on
// MySQL/Percona (which have no such statement) STOP without FOR CHANNEL.
func TestStopAllSlavesStopsEveryChannel(t *testing.T) {
	for _, c := range channelCases {
		db, mock := exactMock(t)
		want := "STOP " + c.verb
		mock.ExpectExec(want).WillReturnResult(sqlmock.NewResult(0, 0))
		if got, err := StopAllSlaves(db, c.v); err != nil || got != want {
			t.Errorf("%s: got %q, %v; want %q", c.v.ToString(), got, err, want)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Errorf("%s: %v", c.v.ToString(), err)
		}
	}
	db, mock := exactMock(t)
	mock.ExpectExec("STOP ALL SLAVES").WillReturnResult(sqlmock.NewResult(0, 0))
	if got, err := StopAllSlaves(db, &version.Version{Flavor: "MariaDB", Major: 11, Minor: 4, Release: 2}); err != nil || got != "STOP ALL SLAVES" {
		t.Errorf("MariaDB: got %q, %v", got, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

// A single-link request for the default channel is never the all-channel statement, on any
// version that has channels.
func TestMySQLDefaultChannelIsNotEveryChannel(t *testing.T) {
	for _, c := range channelCases {
		if !c.nameDef {
			continue
		}
		for name, got := range map[string]string{
			"RESET":     ResetSlaveStatement(false, "", c.v),
			"RESET ALL": ResetSlaveStatement(true, "", c.v),
		} {
			for _, every := range []string{allChannelsStopStatement(c.v), allChannelsResetStatement(c.v), "RESET " + c.verb} {
				if got == every {
					t.Errorf("%s %s: %q is an all-channel statement", c.label(""), name, got)
				}
			}
		}
	}
}

// Controls: MariaDB (a connection name before the verb's object, none for the default
// connection) and PostgreSQL (subscriptions) keep their statements; they have no FOR CHANNEL.
func TestChannelControlsMariaDBAndPostgreSQL(t *testing.T) {
	mariadb := &version.Version{Flavor: "MariaDB", Major: 11, Minor: 4, Release: 2}
	pg := &version.Version{Flavor: "PostgreSQL", Major: 16, Minor: 4}

	for _, tc := range []struct {
		name string
		run  func(*sqlx.DB) (string, error)
		want string
	}{
		{"stop default", func(db *sqlx.DB) (string, error) { return StopSlave(db, "", mariadb) }, "STOP SLAVE"},
		{"stop named", func(db *sqlx.DB) (string, error) { return StopSlave(db, "managed", mariadb) }, "STOP SLAVE 'managed'"},
		{"start default", func(db *sqlx.DB) (string, error) { return StartSlave(db, "", mariadb) }, "START SLAVE"},
		{"start named", func(db *sqlx.DB) (string, error) { return StartSlave(db, "managed", mariadb) }, "START SLAVE 'managed'"},
		{"io thread default", func(db *sqlx.DB) (string, error) { return StopSlaveIOThread(db, "", mariadb) }, "STOP SLAVE IO_THREAD"},
		{"sql thread named", func(db *sqlx.DB) (string, error) { return StartSlaveSQLThread(db, "managed", mariadb) }, "START SLAVE 'managed' SQL_THREAD"},
		{"reset default", func(db *sqlx.DB) (string, error) { return ResetSlave(db, false, "", mariadb) }, "RESET SLAVE"},
		{"reset all default", func(db *sqlx.DB) (string, error) { return ResetSlave(db, true, "", mariadb) }, "RESET SLAVE ALL"},
		{"reset all named", func(db *sqlx.DB) (string, error) { return ResetSlave(db, true, "managed", mariadb) }, "RESET SLAVE 'managed' ALL"},
	} {
		db, mock := exactMock(t)
		mock.ExpectExec(tc.want).WillReturnResult(sqlmock.NewResult(0, 0))
		if got, err := tc.run(db); err != nil || got != tc.want {
			t.Errorf("MariaDB %s: got %q, %v; want %q", tc.name, got, err, tc.want)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Errorf("MariaDB %s: %v", tc.name, err)
		}
	}

	// the status of the default connection and of a named one
	for channel, want := range map[string]string{"": "SHOW SLAVE STATUS", "managed": "SHOW SLAVE 'managed' STATUS"} {
		db, mock := exactMock(t)
		mock.ExpectQuery(want).WillReturnRows(sqlmock.NewRows([]string{"Connection_name"}).AddRow(channel))
		if _, query, err := GetSlaveStatus(db, channel, mariadb); err != nil || query != want {
			t.Errorf("MariaDB status of %q: query %q, %v; want %q", channel, query, err, want)
		}
	}

	// MariaDB's wait keeps its forms: 3 arguments for the default connection, 4 for a named one
	db, mock := exactMock(t)
	mock.ExpectQuery("SELECT MASTER_POS_WAIT(?, ?, ?)").WithArgs("f", "1", 5).WillReturnRows(sqlmock.NewRows([]string{"r"}).AddRow(0))
	if _, _, err := MasterPosWaitReached(db, mariadb, "f", "1", 5, ""); err != nil {
		t.Errorf("MariaDB wait: %v", err)
	}

	// MariaDB's ResetAllSlaves wipes every connection of SHOW ALL SLAVES STATUS
	db, mock = exactMock(t)
	mock.ExpectQuery("SHOW ALL SLAVES STATUS").WillReturnRows(sqlmock.NewRows([]string{"Connection_name"}).AddRow("c1").AddRow("c2"))
	for _, name := range []string{"c1", "c2"} {
		mock.ExpectExec("SET @@default_master_connection='" + name + "'").WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectExec("RESET SLAVE '" + name + "' ALL").WillReturnResult(sqlmock.NewResult(0, 0))
	}
	if _, err := ResetAllSlaves(db, mariadb); err != nil {
		t.Errorf("MariaDB ResetAllSlaves: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("MariaDB ResetAllSlaves: %v", err)
	}

	// PostgreSQL: the subscription is dropped by name, "alltables" for the default one; no
	// separate thread to start
	for channel, want := range map[string]string{"": "DROP SUBSCRIPTION alltables", "managed": "DROP SUBSCRIPTION managed"} {
		if got := ResetSlaveStatement(true, channel, pg); got != want {
			t.Errorf("PostgreSQL reset of %q: %q, want %q", channel, got, want)
		}
	}
	if _, err := startSlaveThreadStatement("IO_THREAD", "", pg); !errors.Is(err, ErrNoReplicationThread) {
		t.Errorf("PostgreSQL thread: %v", err)
	}
}
