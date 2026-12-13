// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/go-mysql-org/go-mysql/replication"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/state"
)

// The replica position of an old master is behind its own transactions when its binary log ends,
// in a domain, on a transaction of its own server_id past its gtid_slave_pos there (#2554): the
// case of a server that was a replica, became master by a switchover and wrote. A replica whose
// binary log holds only its source's GTIDs (log_slave_updates) is not.
func TestOwnWritesPastReplicaPosition(t *testing.T) {
	const own = 101
	for _, c := range []struct {
		name       string
		binlog     string
		slave      string
		wantFound  bool
		wantSeq    uint64
		wantDomain uint64
	}{
		{"old master that wrote after it replicated", "2-101-1600", "2-102-1500", true, 1500, 2},
		{"same, with spaces and two domains", "0-102-40, 2-101-1600", "0-102-40,2-102-1500", true, 1500, 2},
		{"a domain the replica position does not hold", "3-101-5", "2-102-10", true, 0, 3},
		{"a replica: its binary log has its source's GTIDs", "2-102-1500", "2-102-1500", false, 0, 0},
		{"its own writes are in the replica position (demoted)", "2-101-1600", "2-101-1600", false, 0, 0},
		{"its replica position is past its binary log", "2-101-100", "2-102-200", false, 0, 0},
		{"empty binary log (after RESET MASTER)", "", "2-102-1500", false, 0, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			g, seq, found := ownWritesPastReplicaPosition(c.binlog, c.slave, own)
			if found != c.wantFound || (found && (seq != c.wantSeq || g.DomainID != c.wantDomain || g.ServerID != own)) {
				t.Fatalf("found %v gtid %+v replica seq %d", found, g, seq)
			}
		})
	}
}

// The capture read with the replication protocol writes what mariadb-binlog --raw writes: the
// binary log header, the format description, the events, and stops at the rotate ending the file
// (kept) or at the end of what the server sends (the deadline); the fake rotate is left out (#2555).
func TestCopyLostEvents(t *testing.T) {
	ev := func(typ replication.EventType, ts, logPos uint32, raw string) *replication.BinlogEvent {
		return &replication.BinlogEvent{Header: &replication.EventHeader{EventType: typ, Timestamp: ts, LogPos: logPos}, RawData: []byte(raw)}
	}
	feed := func(events []*replication.BinlogEvent, end error) func() (*replication.BinlogEvent, error) {
		i := 0
		return func() (*replication.BinlogEvent, error) {
			if i < len(events) {
				i++
				return events[i-1], nil
			}
			return nil, end
		}
	}
	t.Run("to the rotate that ends the file", func(t *testing.T) {
		var buf bytes.Buffer
		written := false
		err := copyLostEvents(&buf, feed([]*replication.BinlogEvent{
			ev(replication.ROTATE_EVENT, 0, 0, "FAKE"),
			ev(replication.FORMAT_DESCRIPTION_EVENT, 1, 0, "FDE"),
			ev(replication.MARIADB_GTID_EVENT, 1, 120, "GTID"),
			ev(replication.WRITE_ROWS_EVENTv1, 1, 200, "ROWS"),
			ev(replication.ROTATE_EVENT, 1, 250, "ROT"),
			ev(replication.FORMAT_DESCRIPTION_EVENT, 1, 0, "NEXTFILE"),
		}, context.DeadlineExceeded), &written)
		if err != nil || !written {
			t.Fatalf("err %v written %v", err, written)
		}
		want := string(replication.BinLogFileHeader) + "FDEGTIDROWSROT"
		if buf.String() != want {
			t.Fatalf("got %q want %q", buf.String(), want)
		}
	})
	t.Run("to the end of what the server sends", func(t *testing.T) {
		var buf bytes.Buffer
		written := false
		err := copyLostEvents(&buf, feed([]*replication.BinlogEvent{
			ev(replication.FORMAT_DESCRIPTION_EVENT, 1, 0, "FDE"),
			ev(replication.QUERY_EVENT, 1, 300, "Q"),
		}, context.DeadlineExceeded), &written)
		if err != nil || !written || buf.String() != string(replication.BinLogFileHeader)+"FDEQ" {
			t.Fatalf("err %v written %v got %q", err, written, buf.String())
		}
	})
	t.Run("an event before any format description is refused", func(t *testing.T) {
		written := false
		if err := copyLostEvents(&bytes.Buffer{}, feed([]*replication.BinlogEvent{ev(replication.QUERY_EVENT, 1, 300, "Q")}, context.DeadlineExceeded), &written); err == nil {
			t.Fatal("a capture without its format description is not a binary log")
		}
	})
	t.Run("a read error is returned", func(t *testing.T) {
		written := false
		if err := copyLostEvents(&bytes.Buffer{}, feed(nil, errors.New("connection reset")), &written); err == nil {
			t.Fatal("a read error must fail the capture")
		}
	})
}

// A capture that failed every way stays in the crash and keeps WARN0182 open every tick until a
// capture of that crash succeeds; the newest crash of the server decides (#2555).
func TestAssertLostEventsCaptureStates(t *testing.T) {
	cl := &Cluster{Name: "t", StateMachine: new(state.StateMachine), Conf: &config.Config{}}
	cl.StateMachine.Init()
	old := &ServerMonitor{URL: "db2:3306", Host: "db2", Port: "3306", ServerID: 2, State: stateSlave, ClusterGroup: cl}
	cl.Servers = []*ServerMonitor{old}
	cr := &Crash{URL: old.URL, ElectedMasterURL: "db3:3306", UnixTimestamp: 100, RejoinResult: RejoinResultSuccess, DeltaCaptureError: "exit status 1: ERROR: Could not find server version"}
	cl.FailoverHistory = []*Crash{cr}

	for tick := 0; tick < 3; tick++ {
		cl.StateMachine.ClearState()
		cl.assertLostEventsCaptureStates()
		open := cl.StateMachine.GetOpenStates()
		if len(open) != 1 || open[0].ErrKey != "WARN0182" || open[0].ServerUrl != old.URL || !strings.Contains(open[0].ErrDesc, "Could not find server version") {
			t.Fatalf("tick %d: WARN0182 not kept with its reason: %+v", tick, open)
		}
	}
	cr.lostEventsCaptured()
	cl.StateMachine.ClearState()
	cl.assertLostEventsCaptureStates()
	if open := cl.StateMachine.GetOpenStates(); len(open) != 0 {
		t.Fatalf("a successful capture must close WARN0182: %+v", open)
	}
}

// A replica stopped on a divergence error is a divergence: ERR00150 every tick while it lasts,
// one episode from the first tick, closed once the replica applies again; the reseed waits for
// the operator's arming (#2556).
func TestCheckDivergedReplicas(t *testing.T) {
	ns := func(v string) sql.NullString { return sql.NullString{String: v, Valid: true} }
	cl := &Cluster{Name: "t", StateMachine: new(state.StateMachine), Conf: &config.Config{}}
	cl.StateMachine.Init()
	master := &ServerMonitor{URL: "db3:3306", Host: "db3", Port: "3306", ServerID: 3, State: stateMaster, ClusterGroup: cl}
	rep := &ServerMonitor{URL: "db1:3306", Host: "db1", Port: "3306", ServerID: 1, State: stateSlaveErr, IsSlave: true, ClusterGroup: cl}
	link := func(sqlRunning, errno, errText string) ReplicationList {
		return nativeRows(dbhelper.SlaveStatus{ConnectionName: ns(""), MasterHost: ns("db3"), MasterPort: ns("3306"), MasterServerID: 3,
			SlaveIORunning: ns("Yes"), SlaveSQLRunning: ns(sqlRunning), LastSQLErrno: ns(errno), LastSQLError: ns(errText)})
	}
	rep.Replications = link("No", "1062", "Could not execute Write_rows_v1 event on table app.t; Duplicate entry '7' for key 'PRIMARY'")
	cl.Servers = []*ServerMonitor{master, rep}
	cl.master = master

	cl.CheckDivergedReplicas()
	d := rep.divergence.Load()
	if d == nil || d.Errno != "1062" || !d.ReseedAt.IsZero() {
		t.Fatalf("episode: %+v", d)
	}
	since := d.Since
	open := cl.StateMachine.GetOpenStates()
	if len(open) != 1 || open[0].ErrKey != "ERR00150" || open[0].ErrType != config.LvlErr || !strings.Contains(open[0].ErrDesc, "reseed it") {
		t.Fatalf("ERR00150 with the action to take: %+v", open)
	}
	time.Sleep(10 * time.Millisecond)
	cl.StateMachine.ClearState()
	cl.CheckDivergedReplicas()
	if d := rep.divergence.Load(); d == nil || !d.Since.Equal(since) {
		t.Fatalf("one episode across ticks: %+v", d)
	}

	// a replica stopped on another error is not a divergence; one that applies again closes it
	rep.Replications = link("No", "1205", "Lock wait timeout exceeded")
	cl.StateMachine.ClearState()
	cl.CheckDivergedReplicas()
	if rep.divergence.Load() != nil || len(cl.StateMachine.GetOpenStates()) != 0 {
		t.Fatalf("a lock wait is not a divergence: %+v", cl.StateMachine.GetOpenStates())
	}
	rep.Replications = link("Yes", "0", "")
	cl.StateMachine.ClearState()
	cl.CheckDivergedReplicas()
	if rep.divergence.Load() != nil || len(cl.StateMachine.GetOpenStates()) != 0 {
		t.Fatalf("a replica applying is not diverged: %+v", cl.StateMachine.GetOpenStates())
	}
}

// The automatic reseed of a diverged replica needs the operator's arming: autorejoin, a rejoin
// reseed method and autorejoin-diverged-slave-reseed, on an active monitor with its master up,
// a replica in no maintenance, reseed or rejoin (#2556).
func TestDivergedReplicaReseedArmed(t *testing.T) {
	cl := &Cluster{Name: "t", StateMachine: new(state.StateMachine), Conf: &config.Config{Autorejoin: true, AutorejoinMysqldump: true, AutorejoinDivergedSlaveReseed: true}, Status: ConstMonitorActif}
	cl.StateMachine.Init()
	master := &ServerMonitor{URL: "db3:3306", State: stateMaster, ClusterGroup: cl}
	rep := &ServerMonitor{URL: "db1:3306", State: stateSlaveErr, ClusterGroup: cl}
	if !cl.divergedReplicaReseedArmed(rep, master) || cl.rejoinReseedMethod() != "autorejoin-mysqldump" {
		t.Fatal("armed: autorejoin, autorejoin-mysqldump and the switch on an active monitor")
	}
	for name, change := range map[string]func(){
		"switch off":          func() { cl.Conf.AutorejoinDivergedSlaveReseed = false },
		"autorejoin off":      func() { cl.Conf.Autorejoin = false },
		"no reseed method":    func() { cl.Conf.AutorejoinMysqldump = false },
		"standby monitor":     func() { cl.Status = ConstMonitorStandby },
		"split brain":         func() { cl.IsSplitBrain = true },
		"master down":         func() { master.State = stateFailed },
		"replica maintenance": func() { rep.IsMaintenance = true },
		"rejoin running":      func() { rep.rejoinInProgress.Store(true) },
	} {
		cl.Conf = &config.Config{Autorejoin: true, AutorejoinMysqldump: true, AutorejoinDivergedSlaveReseed: true}
		cl.Status, cl.IsSplitBrain, master.State, rep.IsMaintenance = ConstMonitorActif, false, stateMaster, false
		rep.rejoinInProgress.Store(false)
		change()
		if cl.divergedReplicaReseedArmed(rep, master) {
			t.Errorf("%s: must not reseed", name)
		}
	}
}

// What a check of a server's prepared XA transactions found is WARN0400 every tick until a check
// finds none (#2554).
func TestCheckPreparedXAState(t *testing.T) {
	cl := &Cluster{Name: "t", StateMachine: new(state.StateMachine), Conf: &config.Config{}}
	cl.StateMachine.Init()
	srv := &ServerMonitor{URL: "db2:3306", State: stateSlave, ClusterGroup: cl}
	cl.Servers = []*ServerMonitor{srv}
	cl.CheckPreparedXA()
	if len(cl.StateMachine.GetOpenStates()) != 0 {
		t.Fatal("no prepared transaction found, no state")
	}
	srv.preparedXA.Store(&preparedXAFound{Count: 1, IDs: []string{"'hb','',1"}, CheckedAt: time.Now()})
	srv.preparedXAAttempt.Store(time.Now().UnixNano())
	for tick := 0; tick < 2; tick++ {
		cl.StateMachine.ClearState()
		cl.CheckPreparedXA()
		if open := cl.StateMachine.GetOpenStates(); len(open) != 1 || open[0].ErrKey != "WARN0400" || !strings.Contains(open[0].ErrDesc, "'hb','',1") {
			t.Fatalf("tick %d: %+v", tick, open)
		}
	}
	srv.preparedXA.Store(nil)
	cl.StateMachine.ClearState()
	cl.CheckPreparedXA()
	if len(cl.StateMachine.GetOpenStates()) != 0 {
		t.Fatal("none left, the state closes")
	}
}
