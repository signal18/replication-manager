package cluster

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/go-sql-driver/mysql"
	"github.com/jmoiron/sqlx"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/s18log"
	"github.com/signal18/replication-manager/utils/state"
)

// warn0252Open reports whether this tick opened WARN0252 (IsInState reads the previous tick).
func warn0252Open(c *Cluster) bool {
	for _, st := range c.StateMachine.GetOpenStates() {
		if st.ErrKey == "WARN0252" {
			return true
		}
	}
	return false
}

func reseedLinkFixture() (*Cluster, *ServerMonitor) {
	c := &Cluster{Name: "belair", Conf: &config.Config{MasterConn: "belair"}, Log: s18log.NewHttpLog(10)}
	c.StateMachine = new(state.StateMachine)
	c.StateMachine.Init()
	c.master = &ServerMonitor{Host: "db2.belair", IP: "10.0.0.2", Port: "3306", URL: "db2.belair:3306"}
	sv := &ServerMonitor{URL: "db1.child:3306", ClusterGroup: c, ReplicationSourceName: "belair"}
	return c, sv
}

func channel(name, host, io, sqlRunning string) dbhelper.SlaveStatus {
	return dbhelper.SlaveStatus{
		ConnectionName:  sql.NullString{String: name, Valid: true},
		MasterHost:      sql.NullString{String: host, Valid: true},
		MasterPort:      sql.NullString{String: "3306", Valid: true},
		SlaveIORunning:  sql.NullString{String: io, Valid: true},
		SlaveSQLRunning: sql.NullString{String: sqlRunning, Valid: true},
	}
}

// A restore positions a link pointing to the primary (or a new replica's missing link),
// never one pointing elsewhere: moving it is the rejoin's job (law T27, #2093).
func TestReseedLinkPointsToPrimary(t *testing.T) {
	_, sv := reseedLinkFixture()
	if ok, why := sv.reseedLinkPointsToPrimary(); !ok {
		t.Fatalf("no channel yet (a new replica): may be positioned, got %q", why)
	}
	sv.Replications = sv.replicationsOfRows([]dbhelper.SlaveStatus{channel("belair", "db2.belair", "No", "No")}...)
	if ok, _ := sv.reseedLinkPointsToPrimary(); !ok {
		t.Fatal("a link to the primary by host is positioned")
	}
	sv.Replications = sv.replicationsOfRows([]dbhelper.SlaveStatus{channel("belair", "10.0.0.2", "No", "No")}...)
	if ok, _ := sv.reseedLinkPointsToPrimary(); !ok {
		t.Fatal("a link to the primary by IP is positioned")
	}
	sv.Replications = sv.replicationsOfRows([]dbhelper.SlaveStatus{channel("belair", "external.client", "No", "No")}...)
	if ok, why := sv.reseedLinkPointsToPrimary(); ok || why == "" {
		t.Fatal("a link to another source is never moved by a restore")
	}
	sv.Replications = sv.replicationsOfRows([]dbhelper.SlaveStatus{channel("other", "external.client", "Yes", "Yes")}...)
	if ok, _ := sv.reseedLinkPointsToPrimary(); !ok {
		t.Fatal("only the managed channel decides; another channel is not positioned anyway")
	}
}

// The channels a reseed stopped keep WARN0252 open, tick after tick, until each runs
// again, whoever starts it.
func TestReseedStoppedLinksState(t *testing.T) {
	c, sv := reseedLinkFixture()
	sv.Replications = sv.replicationsOfRows([]dbhelper.SlaveStatus{channel("belair", "db2.belair", "No", "No"), channel("crm", "db1.crm", "No", "No")}...)
	sv.markReseedStoppedLinks(sv.replicationChannels(), "restore of /backup")

	sv.checkLinkChanges()
	if !warn0252Open(c) {
		t.Fatal("WARN0252 while the stopped channels do not run")
	}

	c.StateMachine.ClearState()
	sv.Replications = sv.replicationsOfRows([]dbhelper.SlaveStatus{channel("belair", "db2.belair", "Yes", "Yes"), channel("crm", "db1.crm", "No", "No")}...)
	sv.checkLinkChanges()
	if got := sv.reseedStoppedLinkList(); len(got) != 1 || got[0] != "crm" {
		t.Fatalf("the running channel leaves the list: %v", got)
	}
	if !warn0252Open(c) {
		t.Fatal("WARN0252 stays while one stopped channel does not run")
	}

	c.StateMachine.ClearState()
	sv.Replications = sv.replicationsOfRows([]dbhelper.SlaveStatus{channel("belair", "db2.belair", "Yes", "Yes"), channel("crm", "db1.crm", "Yes", "Yes")}...)
	sv.checkLinkChanges()
	if len(sv.reseedStoppedLinkList()) != 0 || warn0252Open(c) {
		t.Fatal("every stopped channel runs again: WARN0252 closes")
	}
}

// A channel gone from the replica's status (removed by the operator) leaves the list
// while the server answers: WARN0252 never stays open forever (F3/F4). A server that does
// not answer keeps the list.
func TestReseedStoppedLinkRemovedChannel(t *testing.T) {
	c, sv := reseedLinkFixture()
	sv.markReseedStoppedLinks([]string{"belair", "crm"}, "restore of /backup")
	sv.Replications = sv.replicationsOfRows([]dbhelper.SlaveStatus{channel("belair", "db2.belair", "No", "No")}...)

	sv.checkLinkChanges()
	if got := sv.reseedStoppedLinkList(); len(got) != 2 {
		t.Fatalf("a server that does not answer keeps the list: %v", got)
	}

	c.StateMachine.ClearState()
	sv.Conn = &sqlx.DB{}
	sv.checkLinkChanges()
	if got := sv.reseedStoppedLinkList(); len(got) != 1 || got[0] != "belair" {
		t.Fatalf("the removed channel leaves the list, the stopped one stays: %v", got)
	}
	if !warn0252Open(c) {
		t.Fatal("WARN0252 stays for the channel still stopped")
	}
}

// Within two ticks of a recording a running status may predate the STOP: the channel stays
// and WARN0252 opens. Records and checks from two goroutines never lose an update.
func TestReseedStoppedLinksGraceAndConcurrency(t *testing.T) {
	c, sv := reseedLinkFixture()
	c.Conf.MonitoringTicker = 2
	sv.Replications = sv.replicationsOfRows([]dbhelper.SlaveStatus{channel("belair", "db2.belair", "Yes", "Yes")}...)
	sv.markReseedStoppedLinks([]string{"belair"}, "restore of /backup")
	sv.checkLinkChanges()
	if got := sv.reseedStoppedLinkList(); len(got) != 1 || !warn0252Open(c) {
		t.Fatalf("a running status read before the stop does not clear a fresh record: %v", got)
	}

	c.Conf.MonitoringTicker = 0
	done := make(chan struct{})
	go func() {
		for i := 0; i < 500; i++ {
			sv.markReseedStoppedLinks([]string{"belair"}, "restore")
		}
		close(done)
	}()
	for i := 0; i < 500; i++ {
		sv.checkLinkChanges()
	}
	<-done
}

// A reseed of a server with no replication channel (a standalone, the staging server the refresh
// reloads) gets 1617 from its STOP / RESET SLAVE: nothing to stop, not logged as a failure.
func TestNoReplicationChannel(t *testing.T) {
	no := &mysql.MySQLError{Number: 1617, Message: "There is no master connection 'staging'"}
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{no, true},
		{fmt.Errorf("stop slave: %w", no), true},
		{&mysql.MySQLError{Number: 1045}, false},
		{errors.New("invalid connection"), false},
		{nil, false},
	} {
		if got := noReplicationChannel(tc.err); got != tc.want {
			t.Fatalf("%v: %v, want %v", tc.err, got, tc.want)
		}
	}
}

// The links of a physical reseed (law T27, #2557): every channel stopped and recorded as the
// reseed's (WARN0252), the managed one positioned on the primary only when it points to it or
// does not exist yet; a link pointing to another source is never moved, WARN0252 says why. The
// old path pointed it at the primary whatever its source ("repointed by reseed", WARN0352).
func TestStopLinksForPhysicalRestore(t *testing.T) {
	for _, tc := range []struct {
		name     string
		rows     []dbhelper.SlaveStatus
		stop     bool
		position bool
		why      string
	}{
		{"a link to another source", []dbhelper.SlaveStatus{channel("", "external.source", "Yes", "Yes")}, true, false, "points to external.source:3306"},
		{"a link to the primary", []dbhelper.SlaveStatus{channel("", "primary", "Yes", "Yes")}, true, true, ""},
		{"no link yet", nil, false, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newReseedPositioningEnv(t, "MariaDB", 10, 11)
			defer env.closeDB()
			env.server.ReplicationSourceName = env.cl.Conf.MasterConn
			env.server.Replications = env.server.replicationsOfRows(tc.rows...)
			if tc.stop {
				env.mock.ExpectExec("STOP (SLAVE|REPLICA)").WillReturnResult(sqlmock.NewResult(0, 0))
			}
			if tc.position {
				env.mock.ExpectExec("CHANGE MASTER").WillReturnResult(sqlmock.NewResult(0, 0))
			}

			if _, err := env.server.stopLinksForPhysicalRestore("/backups/mariabackup.xbtream.gz"); err != nil {
				t.Fatalf("stop the links: %v (statements %q)", err, env.seen.all())
			}
			if got := env.seen.has(`STOP (SLAVE|REPLICA)`); got != tc.stop {
				t.Errorf("stop sent = %v, want %v: %q", got, tc.stop, env.seen.all())
			}
			if got := env.seen.has(`CHANGE (MASTER|REPLICATION SOURCE)`); got != tc.position {
				t.Errorf("positioning sent = %v, want %v: %q", got, tc.position, env.seen.all())
			}
			for _, forbidden := range []string{`RESET (SLAVE|REPLICA)`, `START (SLAVE|REPLICA)`} {
				if env.seen.has(forbidden) {
					t.Errorf("%s sent before the restore: %q", forbidden, env.seen.all())
				}
			}
			changes := env.server.linkChangeList()
			if len(changes) != 1 || changes[0].key != "WARN0252" || changes[0].channel != env.cl.Conf.MasterConn || !strings.Contains(changes[0].reason, "restore of /backups/mariabackup.xbtream.gz") {
				t.Fatalf("the managed channel must be recorded as stopped by the reseed (WARN0252), never repointed (WARN0352): %+v", changes)
			}
			if tc.why != "" && !strings.Contains(changes[0].reason, tc.why) {
				t.Errorf("WARN0252 must say why the link is not positioned (%q): %q", tc.why, changes[0].reason)
			}
		})
	}
}

// After the restore the recovery starts the managed channel on the primary only: a link to
// another source stays stopped, neither positioned nor started, and the warning says so.
func TestRecoverPhysicalRestoreLeavesForeignLinkStopped(t *testing.T) {
	for _, tc := range []struct {
		name  string
		host  string
		start bool
	}{
		{"a link to another source", "external.source", false},
		{"a link to the primary", "primary", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newReseedPositioningEnv(t, "MariaDB", 10, 11)
			defer env.closeDB()
			env.server.ReplicationSourceName = env.cl.Conf.MasterConn
			env.server.Replications = env.server.replicationsOfRows(channel("", tc.host, "No", "No"))
			if tc.start {
				env.mock.ExpectExec("START (SLAVE|REPLICA)").WillReturnResult(sqlmock.NewResult(0, 0))
			}
			warning, err := env.server.RecoverPhysicalRestore(nil)
			if err != nil {
				t.Fatalf("recovery: %v (statements %q)", err, env.seen.all())
			}
			if got := env.seen.has(`START (SLAVE|REPLICA)`); got != tc.start {
				t.Errorf("start sent = %v, want %v: %q", got, tc.start, env.seen.all())
			}
			if env.seen.has(`CHANGE (MASTER|REPLICATION SOURCE)`) {
				t.Errorf("a restore moves no link: %q", env.seen.all())
			}
			if !tc.start && (!strings.Contains(warning, "a restore moves no link") || !strings.Contains(warning, "external.source")) {
				t.Errorf("the warning must say the link is left stopped and why: %q", warning)
			}
		})
	}
}
