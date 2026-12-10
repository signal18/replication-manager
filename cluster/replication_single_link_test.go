package cluster

import (
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/version"
	"github.com/sirupsen/logrus"
)

// A replication link of the interface is ONE channel, the managed default channel ("") included
// (#2453): the verbs of a link act on that channel and no other, so an independent channel of the
// server is never stopped, reset or removed by them. Only the explicit all-channel requests
// (every channel stopped one by one, the bootstrap's wipe) act on every channel. These tests
// check the statements sent to a mock that matches their text exactly; they do not prove the
// server accepts them.

// singleLinkServer is a server of the given version whose managed channel is channel, on a mock
// matching the statements exactly. No database is contacted.
func singleLinkServer(t *testing.T, ver *version.Version, channel string) (*ServerMonitor, sqlmock.Sqlmock) {
	t.Helper()
	c, server := newStagingTestServer(t)
	c.SqlErrorLog, c.SqlGeneralLog = logrus.New(), logrus.New()
	c.Conf.MasterConn = channel
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	server.Conn = sqlx.NewDb(db, "sqlmock")
	server.DBVersion = ver
	return server, mock
}

var singleLinkVersions = []struct {
	v    *version.Version
	verb string
	wait string
}{
	{&version.Version{Flavor: "MySQL", Major: 8, Minor: 4, Release: 5}, "REPLICA", "SOURCE_POS_WAIT"},
	{&version.Version{Flavor: "MySQL", Major: 8, Minor: 0, Release: 35}, "SLAVE", "SOURCE_POS_WAIT"},
	{&version.Version{Flavor: "Percona", Major: 8, Minor: 4, Release: 0}, "REPLICA", "SOURCE_POS_WAIT"},
	{&version.Version{Flavor: "Percona", Major: 8, Minor: 0, Release: 35}, "SLAVE", "SOURCE_POS_WAIT"},
}

// Every verb of the managed link names its channel, "" or a name: Stop, Start, the thread
// verbs, ResetPositions, Remove, Promote (stop, then remove that link, nothing else), the
// status read, the wait and ChangeSource.
func TestSingleLinkVerbsActOnTheManagedChannelOnly(t *testing.T) {
	for _, sv := range singleLinkVersions {
		for _, channel := range []string{"", "managed"} {
			clause := " FOR CHANNEL '" + channel + "'"
			label := sv.v.Flavor + " " + sv.v.ToString() + ` managed channel "` + channel + `"`
			server, mock := singleLinkServer(t, sv.v, channel)
			link := server.ReplicationLink()

			steps := []struct {
				name string
				want []string
				run  func() error
			}{
				{"Stop", []string{"STOP " + sv.verb + clause}, func() error { _, err := link.Stop(LinkByTest); return err }},
				{"Start", []string{"START " + sv.verb + clause}, func() error { _, err := link.Start(LinkByTest); return err }},
				{"StopCopyEvents", []string{"STOP " + sv.verb + " IO_THREAD" + clause}, func() error { _, err := link.StopCopyEvents(LinkByTest); return err }},
				{"StartCopyEvents", []string{"START " + sv.verb + " IO_THREAD" + clause}, func() error { _, err := link.StartCopyEvents(LinkByTest); return err }},
				{"StopApplyEvents", []string{"STOP " + sv.verb + " SQL_THREAD" + clause}, func() error { _, err := link.StopApplyEvents(LinkByTest); return err }},
				{"StartApplyEvents", []string{"START " + sv.verb + " SQL_THREAD" + clause}, func() error { _, err := link.StartApplyEvents(LinkByTest); return err }},
				{"ResetPositions", []string{"RESET " + sv.verb + clause}, func() error { _, err := link.ResetPositions(LinkByTest); return err }},
				{"Remove", []string{"RESET " + sv.verb + " ALL" + clause}, func() error { _, err := link.Remove(LinkByTest); return err }},
				// the promotion ends the managed link: its stop, then its removal, no other channel
				{"Promote", []string{"STOP " + sv.verb + clause, "RESET " + sv.verb + " ALL" + clause}, func() error { _, err := link.Promote(LinkByTest); return err }},
			}
			for _, step := range steps {
				for _, stmt := range step.want {
					mock.ExpectExec(stmt).WillReturnResult(sqlmock.NewResult(0, 0))
				}
				if err := step.run(); err != nil {
					t.Errorf("%s %s: %v", label, step.name, err)
				}
				if err := mock.ExpectationsWereMet(); err != nil {
					t.Errorf("%s %s: %v", label, step.name, err)
				}
			}

			// the wait of the channel: its name is the fourth argument, "" included
			mock.ExpectQuery("SELECT "+sv.wait+"(?, ?, ?, ?)").WithArgs("binlog.000003", "1234", 10, channel).
				WillReturnRows(sqlmock.NewRows([]string{"r"}).AddRow(0))
			if _, err := link.WaitCaughtUp(Position{File: "binlog.000003", Pos: "1234"}, 10*time.Second); err != nil {
				t.Errorf("%s WaitCaughtUp: %v", label, err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Errorf("%s WaitCaughtUp: %v", label, err)
			}

			// the status of the channel: asked for by name, never the first row of every channel
			mock.ExpectQuery("SHOW " + sv.verb + " STATUS" + clause).WillReturnRows(sqlmock.NewRows([]string{"Channel_Name"}).AddRow(channel))
			ss, _, err := link.Status()
			if err != nil || ss.ConnectionName.String != channel {
				t.Errorf("%s Status: channel %q, %v", label, ss.ConnectionName.String, err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Errorf("%s Status: %v", label, err)
			}
		}
	}
}

// A managed default channel the server does not have is no row, an explicit missing-channel
// result: not the first channel the server lists (an independent named channel).
func TestSingleLinkStatusOfAMissingDefaultChannel(t *testing.T) {
	for _, sv := range singleLinkVersions {
		server, mock := singleLinkServer(t, sv.v, "")
		mock.ExpectQuery("SHOW " + sv.verb + " STATUS FOR CHANNEL ''").WillReturnRows(sqlmock.NewRows([]string{"Channel_Name"}))
		if _, _, err := server.ReplicationLink().Status(); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("%s %s: want sql.ErrNoRows, got %v", sv.v.Flavor, sv.v.ToString(), err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Error(err)
		}
	}
}

// ChangeSource targets the channel its options name, the default one included: the managed link's
// own name for the failover, switchover and rejoin callers (GetChangeMasterBaseOptForSlave sets
// opt.Channel to the managed channel), another channel when the caller says so.
func TestSingleLinkChangeSourceTargetsItsChannel(t *testing.T) {
	var sent string
	capture := sqlmock.QueryMatcherFunc(func(_, actual string) error { sent = actual; return nil })
	for _, sv := range singleLinkVersions {
		for _, channel := range []string{"", "managed"} {
			server, _ := singleLinkServer(t, sv.v, channel)
			db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(capture))
			if err != nil {
				t.Fatal(err)
			}
			server.Conn = sqlx.NewDb(db, "sqlmock")
			mock.ExpectExec("CHANGE").WillReturnResult(sqlmock.NewResult(0, 0))

			opt := dbhelper.ChangeMasterOpt{Host: "n1", Port: "3306", User: "repl", Password: "pw", Retry: "10", Heartbeat: "1", Mode: "MASTER_AUTO_POSITION", Channel: channel}
			link := server.ReplicationLink()
			if opt.Channel != link.Name() {
				t.Fatalf("the options name channel %q, the link %q", opt.Channel, link.Name())
			}
			_, err = link.ChangeSource(SourceOf(opt), opt, LinkByTest)
			db.Close()
			if err != nil {
				t.Fatalf("%s %s: %v", sv.v.Flavor, sv.v.ToString(), err)
			}
			if want := " FOR CHANNEL '" + channel + "'"; !strings.HasSuffix(sent, want) {
				t.Errorf("%s %s channel %q: want the statement to end with %q, sent %q", sv.v.Flavor, sv.v.ToString(), channel, want, sent)
			}
		}
	}
}

// The requests that mean every channel keep meaning it. StopAllSlaves stops each channel of the
// monitor's last status, the default one by its empty name, the others by theirs;
// StopAllExtraSourceSlaves only the others; the bootstrap's wipe of every channel (the default
// channel listed first) sends STOP and RESET ALL with no channel at all.
func TestAllChannelRequestsStayAllChannel(t *testing.T) {
	for _, sv := range singleLinkVersions {
		label := sv.v.Flavor + " " + sv.v.ToString()
		rows := func(server *ServerMonitor) {
			server.Replications = server.replicationsOfRows(
				dbhelper.SlaveStatus{ConnectionName: sql.NullString{String: "", Valid: true}},
				dbhelper.SlaveStatus{ConnectionName: sql.NullString{String: "ext", Valid: true}},
			)
		}

		server, mock := singleLinkServer(t, sv.v, "")
		rows(server)
		mock.ExpectExec("STOP " + sv.verb + " FOR CHANNEL ''").WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectExec("STOP " + sv.verb + " FOR CHANNEL 'ext'").WillReturnResult(sqlmock.NewResult(0, 0))
		if _, err := server.StopAllSlaves(LinkByTest); err != nil {
			t.Errorf("%s StopAllSlaves: %v", label, err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Errorf("%s StopAllSlaves: %v", label, err)
		}

		server, mock = singleLinkServer(t, sv.v, "")
		rows(server)
		mock.ExpectExec("STOP " + sv.verb + " FOR CHANNEL 'ext'").WillReturnResult(sqlmock.NewResult(0, 0))
		if _, err := server.StopAllExtraSourceSlaves(LinkByTest); err != nil {
			t.Errorf("%s StopAllExtraSourceSlaves: %v", label, err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Errorf("%s StopAllExtraSourceSlaves: %v", label, err)
		}

		// the bootstrap's wipe of every channel: STOP and RESET ALL with no channel at all,
		// whichever channel SHOW lists first, and the record of the stops dropped
		for name, listed := range map[string][]string{"default first": {"", "ext"}, "named first": {"ext", ""}} {
			server, mock = singleLinkServer(t, sv.v, "")
			rows(server)
			server.recordLinkChange("", linkOpStop, LinkByTest)
			server.recordLinkChange("ext", linkOpStop, LinkByTest)
			shown := sqlmock.NewRows([]string{"Channel_Name"})
			for _, ch := range listed {
				shown.AddRow(ch)
			}
			mock.ExpectQuery("SHOW " + sv.verb + " STATUS").WillReturnRows(shown)
			mock.ExpectExec("STOP " + sv.verb).WillReturnResult(sqlmock.NewResult(0, 0))
			mock.ExpectExec("RESET " + sv.verb + " ALL").WillReturnResult(sqlmock.NewResult(0, 0))
			if _, err := server.removeEveryChannel(LinkByTest); err != nil {
				t.Errorf("%s removeEveryChannel (%s): %v", label, name, err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Errorf("%s removeEveryChannel (%s): %v", label, name, err)
			}
			if n := len(server.linkChanges); n != 0 {
				t.Errorf("%s removeEveryChannel (%s): %d link change records left for removed channels", label, name, n)
			}
		}

		// the bootstrap's stop of every channel: one STOP with no channel, recorded on each
		// channel of the monitor's last status
		server, mock = singleLinkServer(t, sv.v, "")
		rows(server)
		mock.ExpectExec("STOP " + sv.verb).WillReturnResult(sqlmock.NewResult(0, 0))
		if _, err := server.stopEveryChannel(LinkByTest); err != nil {
			t.Errorf("%s stopEveryChannel: %v", label, err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Errorf("%s stopEveryChannel: %v", label, err)
		}
		if n := len(server.linkChanges); n != 2 {
			t.Errorf("%s stopEveryChannel: %d link changes recorded, want 2 (\"\" and ext)", label, n)
		}
	}
}

// Control: MariaDB keeps its statements (no FOR CHANNEL; the promotion needs no stop there).
func TestSingleLinkMariaDBKeepsItsStatements(t *testing.T) {
	mariadb := &version.Version{Flavor: "MariaDB", Major: 11, Minor: 4, Release: 2}
	for channel, names := range map[string][3]string{
		"":        {"STOP SLAVE", "START SLAVE", "RESET SLAVE ALL"},
		"managed": {"STOP SLAVE 'managed'", "START SLAVE 'managed'", "RESET SLAVE 'managed' ALL"},
	} {
		server, mock := singleLinkServer(t, mariadb, channel)
		link := server.ReplicationLink()
		mock.ExpectExec(names[0]).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectExec(names[1]).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectExec(names[2]).WillReturnResult(sqlmock.NewResult(0, 0))
		if _, err := link.Stop(LinkByTest); err != nil {
			t.Errorf("MariaDB %q Stop: %v", channel, err)
		}
		if _, err := link.Start(LinkByTest); err != nil {
			t.Errorf("MariaDB %q Start: %v", channel, err)
		}
		if _, err := link.Promote(LinkByTest); err != nil {
			t.Errorf("MariaDB %q Promote: %v", channel, err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Errorf("MariaDB %q: %v", channel, err)
		}
	}
}
