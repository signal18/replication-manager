// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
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
		got, err := copyLostEvents(&buf, feed([]*replication.BinlogEvent{
			ev(replication.ROTATE_EVENT, 0, 0, "FAKE"),
			ev(replication.FORMAT_DESCRIPTION_EVENT, 1, 0, "FDE"),
			ev(replication.MARIADB_GTID_EVENT, 1, 120, "GTID"),
			ev(replication.WRITE_ROWS_EVENTv1, 1, 200, "ROWS"),
			ev(replication.ROTATE_EVENT, 1, 250, "ROT"),
			ev(replication.FORMAT_DESCRIPTION_EVENT, 1, 0, "NEXTFILE"),
		}, context.DeadlineExceeded), 0, 0)
		if err != nil || !got.Written || !got.FileEnded || got.LastPos != 250 {
			t.Fatalf("err %v got %+v", err, got)
		}
		want := string(replication.BinLogFileHeader) + "FDEGTIDROWSROT"
		if buf.String() != want {
			t.Fatalf("got %q want %q", buf.String(), want)
		}
	})
	t.Run("to the end of what the server sends", func(t *testing.T) {
		var buf bytes.Buffer
		got, err := copyLostEvents(&buf, feed([]*replication.BinlogEvent{
			ev(replication.FORMAT_DESCRIPTION_EVENT, 1, 0, "FDE"),
			ev(replication.QUERY_EVENT, 1, 300, "Q"),
		}, context.DeadlineExceeded), 0, 0)
		if err != nil || !got.Written || got.FileEnded || got.LastPos != 300 || buf.String() != string(replication.BinLogFileHeader)+"FDEQ" {
			t.Fatalf("err %v got %+v %q", err, got, buf.String())
		}
	})
	t.Run("to the next file the server moves to", func(t *testing.T) {
		// a file closed by a stop event (a restart) or cut by a crash has no rotate: the server
		// sends a fake rotate naming the next file, which is not part of the capture
		var buf bytes.Buffer
		got, err := copyLostEvents(&buf, feed([]*replication.BinlogEvent{
			ev(replication.ROTATE_EVENT, 0, 0, "FAKE"),
			ev(replication.FORMAT_DESCRIPTION_EVENT, 1, 0, "FDE"),
			ev(replication.MARIADB_GTID_EVENT, 1, 120, "GTID"),
			ev(replication.WRITE_ROWS_EVENTv1, 1, 200, "ROWS"),
			ev(replication.STOP_EVENT, 1, 230, "STOP"),
			ev(replication.ROTATE_EVENT, 0, 0, "NEXTFAKE"),
			ev(replication.FORMAT_DESCRIPTION_EVENT, 1, 0, "NEXTFDE"),
			ev(replication.QUERY_EVENT, 1, 300, "NEXTQ"),
		}, context.DeadlineExceeded), 0, 0)
		if err != nil || !got.Written || !got.FileEnded || got.LastPos != 230 {
			t.Fatalf("err %v got %+v", err, got)
		}
		if want := string(replication.BinLogFileHeader) + "FDEGTIDROWSSTOP"; buf.String() != want {
			t.Fatalf("got %q want %q", buf.String(), want)
		}
	})
	t.Run("to the end read before, on a server still written", func(t *testing.T) {
		// the events after the position read before the capture are not waited for, nor read
		var buf bytes.Buffer
		got, err := copyLostEvents(&buf, feed([]*replication.BinlogEvent{
			ev(replication.FORMAT_DESCRIPTION_EVENT, 1, 0, "FDE"),
			ev(replication.MARIADB_GTID_EVENT, 1, 420, "GTID"),
			ev(replication.WRITE_ROWS_EVENTv1, 1, 500, "ROWS"),
			ev(replication.MARIADB_GTID_EVENT, 1, 560, "LATER"),
		}, errors.New("the deadline must not be reached")), 371, 500)
		if err != nil || got.FileEnded || got.LastPos != 500 || buf.String() != string(replication.BinLogFileHeader)+"FDEGTIDROWS" {
			t.Fatalf("err %v got %+v %q", err, got, buf.String())
		}
		if lostEventsCaptureComplete("binlog.000016", 371, got, dbhelper.MasterStatus{File: "binlog.000016", Position: 500}) != nil {
			t.Fatal("read to the end read before: whole")
		}
	})
	t.Run("nothing after the failover position", func(t *testing.T) {
		got, err := copyLostEvents(&bytes.Buffer{}, feed([]*replication.BinlogEvent{
			ev(replication.ROTATE_EVENT, 0, 0, "FAKE"),
			ev(replication.FORMAT_DESCRIPTION_EVENT, 1, 0, "FDE"),
		}, errors.New("the deadline must not be reached")), 605, 605)
		if err != nil || !got.Written {
			t.Fatalf("stops after the format description: err %v got %+v", err, got)
		}
	})
	t.Run("an event before any format description is refused", func(t *testing.T) {
		if _, err := copyLostEvents(&bytes.Buffer{}, feed([]*replication.BinlogEvent{ev(replication.QUERY_EVENT, 1, 300, "Q")}, context.DeadlineExceeded), 0, 0); err == nil {
			t.Fatal("a capture without its format description is not a binary log")
		}
	})
	t.Run("a read error is returned", func(t *testing.T) {
		if _, err := copyLostEvents(&bytes.Buffer{}, feed(nil, errors.New("connection reset")), 0, 0); err == nil {
			t.Fatal("a read error must fail the capture")
		}
	})
}

// A capture is whole when it read its file to the closing rotate, or, ended on the idle deadline,
// when it reached the position the server had written in the file it writes; a read short of it
// (a stalled link) is not a capture (#2555 review).
func TestLostEventsCaptureComplete(t *testing.T) {
	end := dbhelper.MasterStatus{File: "binlog.000016", Position: 900}
	for name, c := range map[string]struct {
		file  string
		start uint32
		got   lostEventsCopy
		end   dbhelper.MasterStatus
		whole bool
	}{
		"to its end":                        {"binlog.000016", 371, lostEventsCopy{Written: true, LastPos: 900}, end, true},
		"nothing after the failover":        {"binlog.000016", 900, lostEventsCopy{Written: true}, end, true},
		"closed by its rotate":              {"binlog.000015", 605, lostEventsCopy{Written: true, LastPos: 1200, FileEnded: true}, end, true},
		"stalled before the end":            {"binlog.000016", 371, lostEventsCopy{Written: true, LastPos: 640}, end, false},
		"nothing read of what was written":  {"binlog.000016", 371, lostEventsCopy{Written: true}, end, false},
		"an older file without its rotate":  {"binlog.000015", 605, lostEventsCopy{Written: true, LastPos: 1200}, end, false},
		"past the end read before the read": {"binlog.000016", 371, lostEventsCopy{Written: true, LastPos: 950}, end, true},
	} {
		err := lostEventsCaptureComplete(c.file, c.start, c.got, c.end)
		if (err == nil) != c.whole {
			t.Errorf("%s: %v, want whole %t", name, err, c.whole)
		}
	}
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

// Only a stopped SQL thread on a divergence error is a divergence; its error text is masked
// (an account's password in a CREATE USER event) (#2556).
func TestDivergenceOfSlaveStatus(t *testing.T) {
	for _, c := range []struct {
		running, errno, text string
		want                 bool
	}{
		{"No", "1062", "Duplicate entry '7' for key 'PRIMARY'", true},
		{"No", " 1032 ", "Can't find record in 't'", true},
		{"No", "1396", "Operation CREATE USER failed for 'app'@'%'", true},
		{"Yes", "1062", "Duplicate entry", false},  // the SQL thread runs: skipped or repaired
		{"No", "1205", "Lock wait timeout", false}, // not a divergence
		{"No", "0", "", false},                     // stopped by hand
		{"", "1062", "Duplicate entry", false},     // no slave status
		{"Connecting", "1062", "Duplicate", false}, // only an SQL thread that stopped
	} {
		d := divergenceOfSlaveStatus(c.running, c.errno, c.text)
		if (d != nil) != c.want {
			t.Errorf("%q %q: divergence %v, want %t", c.running, c.errno, d, c.want)
			continue
		}
		if d != nil && d.Errno != strings.TrimSpace(c.errno) {
			t.Errorf("%q: errno %q", c.errno, d.Errno)
		}
	}
	d := divergenceOfSlaveStatus("No", "1396", "Error 'Operation CREATE USER failed' on query: CREATE USER 'app'@'%' IDENTIFIED BY 'S3cr3t-pw'")
	if d == nil || strings.Contains(d.Error, "S3cr3t-pw") {
		t.Fatalf("the error text keeps no password: %+v", d)
	}
}

// A replica reseeded automatically for a divergence is not reseeded again by itself when the
// divergence comes back: the episode goes on while the reseed hides the error (RESET SLAVE, no
// slave status), and the last automatic reseed outlives the episode; it is re-armed once the
// replica has replicated divergedReplicaReseedRearm without one (#2556 review).
func TestDivergedReplicaReseedNotLooping(t *testing.T) {
	ns := func(v string) sql.NullString { return sql.NullString{String: v, Valid: true} }
	started := make(chan string, 4)
	defer func(f func(*ServerMonitor) error) { startDivergedReplicaReseed = f }(startDivergedReplicaReseed)
	startDivergedReplicaReseed = func(s *ServerMonitor) error { started <- s.URL; return nil }
	waitStart := func(want bool) {
		t.Helper()
		select {
		case <-started:
			if !want {
				t.Fatal("a second automatic reseed started")
			}
		case <-time.After(300 * time.Millisecond):
			if want {
				t.Fatal("no automatic reseed started")
			}
		}
	}
	cl := &Cluster{Name: "t", StateMachine: new(state.StateMachine), Status: ConstMonitorActif,
		Conf: &config.Config{Autorejoin: true, AutorejoinMysqldump: true, AutorejoinDivergedSlaveReseed: true}}
	cl.StateMachine.Init()
	master := &ServerMonitor{URL: "db3:3306", Host: "db3", Port: "3306", ServerID: 3, State: stateMaster, ClusterGroup: cl}
	rep := &ServerMonitor{URL: "db1:3306", Host: "db1", Port: "3306", ServerID: 1, State: stateSlaveErr, IsSlave: true, ClusterGroup: cl}
	link := func(ioRunning, sqlRunning, errno string) ReplicationList {
		return nativeRows(dbhelper.SlaveStatus{ConnectionName: ns(""), MasterHost: ns("db3"), MasterPort: ns("3306"), MasterServerID: 3,
			SlaveIORunning: ns(ioRunning), SlaveSQLRunning: ns(sqlRunning), LastSQLErrno: ns(errno), LastSQLError: ns("Duplicate entry '7' for key 'PRIMARY'")})
	}
	reseeding := func(task string) {
		rep.reseedMutex.Lock()
		rep.IsReseeding = task
		rep.reseedMutex.Unlock()
	}
	tick := func() []state.State {
		cl.StateMachine.ClearState()
		cl.CheckDivergedReplicas()
		return cl.StateMachine.GetOpenStates()
	}
	cl.Servers = []*ServerMonitor{master, rep}
	cl.master = master

	// diverged: one automatic reseed
	rep.Replications = link("Yes", "No", "1062")
	tick()
	waitStart(true)
	first := rep.divergence.Load()
	if first == nil || first.ReseedAt.IsZero() || rep.divergenceLastReseed.Load() == nil {
		t.Fatalf("the reseed is recorded in the episode and outlives it: %+v %+v", first, rep.divergenceLastReseed.Load())
	}

	// the reseed runs and its RESET SLAVE leaves no slave status: the episode goes on
	reseeding("logicaldump")
	rep.Replications = nativeRows()
	if open := tick(); len(open) != 1 || !strings.Contains(open[0].ErrDesc, "running since") {
		t.Fatalf("ERR00150 says the reseed runs: %+v", open)
	}
	if d := rep.divergence.Load(); d == nil || !d.ReseedAt.Equal(first.ReseedAt) {
		t.Fatalf("the episode and its reseed are kept during the reseed: %+v", d)
	}

	// the reseed ends while a rejoin still hides the error: the episode and its state are kept
	// (never closed and reopened)
	reseeding("")
	rep.rejoinInProgress.Store(true)
	if open := tick(); len(open) != 1 || open[0].ErrKey != "ERR00150" || rep.divergence.Load() == nil {
		t.Fatalf("ERR00150 kept during a rejoin: %+v", open)
	}
	rep.rejoinInProgress.Store(false)

	// the error is cleared, the SQL thread is not started yet: the episode ends
	rep.Replications = link("Yes", "No", "0")
	tick()
	if rep.divergence.Load() != nil {
		t.Fatal("no error, no divergence")
	}

	// the same error back: a new episode, no second reseed, the state says why
	rep.Replications = link("Yes", "No", "1062")
	open := tick()
	waitStart(false)
	if d := rep.divergence.Load(); d == nil || !d.ReseedAt.IsZero() {
		t.Fatalf("a new episode, not reseeded: %+v", d)
	}
	if len(open) != 1 || !strings.Contains(open[0].ErrDesc, "not retried by itself") {
		t.Fatalf("ERR00150 says the reseed is not retried: %+v", open)
	}

	// replicating again, but not for divergedReplicaReseedArmed yet: still not re-armed
	rep.Replications = link("Yes", "Yes", "0")
	tick()
	last := rep.divergenceLastReseed.Load()
	if last == nil || last.HealthySince.IsZero() {
		t.Fatalf("replicating since this tick: %+v", last)
	}
	// replicating for longer than divergedReplicaReseedRearm: re-armed
	aged := *last
	aged.HealthySince = time.Now().Add(-divergedReplicaReseedRearm - time.Minute)
	rep.divergenceLastReseed.Store(&aged)
	tick()
	if rep.divergenceLastReseed.Load() != nil {
		t.Fatal("re-armed after replicating without divergence")
	}
	rep.Replications = link("Yes", "No", "1062")
	tick()
	waitStart(true)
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

// A capture that failed (DeltaCaptureError) is never archived, even when a file is left at the
// staging name (the client writes it itself and may die mid-stream): the file is removed, no
// archive directory is made, and the crash keeps "not captured" (#2555 review).
func TestSaveBinlogAfterFailedCapture(t *testing.T) {
	dir := t.TempDir()
	cl := &Cluster{Name: "t", StateMachine: new(state.StateMachine), Conf: &config.Config{WorkingDir: dir}}
	cl.StateMachine.Init()
	srv := &ServerMonitor{URL: "db2:3306", ServerID: 7, ClusterGroup: cl}
	crash := &Crash{URL: srv.URL, FailoverMasterLogFile: "binlog.000015", DeltaCaptureError: "mariadb-binlog: exit status 1; replication protocol read 2: connection reset"}
	staging := dir + "/t-server7-binlog.000015"
	if err := os.WriteFile(staging, []byte("a partial capture"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := srv.saveBinlog(crash); err == nil {
		t.Fatal("a failed capture is not archived")
	}
	if _, err := os.Stat(staging); !os.IsNotExist(err) {
		t.Fatalf("the partial file is removed: %v", err)
	}
	if crash.DeltaArchive != "" {
		t.Fatalf("no archive: %q", crash.DeltaArchive)
	}
	if entries, _ := os.ReadDir(dir + "/t"); len(entries) != 0 {
		t.Fatalf("no archive directory: %v", entries)
	}
}

// The recovery after a physical restore applies the decision taken when the reseed was requested,
// once: a managed channel the restored data lacks is not read as a new replica's (law T27, #2557
// review). Without a recorded decision, the server is read as it is.
func TestPhysicalRestoreLinkOnSource(t *testing.T) {
	cl := &Cluster{Name: "t", StateMachine: new(state.StateMachine), Conf: &config.Config{}}
	cl.StateMachine.Init()
	cl.master = &ServerMonitor{URL: "db1:3306", Host: "db1", Port: "3306", ClusterGroup: cl}
	rep := &ServerMonitor{URL: "db2:3306", ClusterGroup: cl} // no channel after the restore
	if ok, _ := rep.physicalRestoreLinkOnSource(); !ok {
		t.Fatal("no decision recorded: a replica without the channel is a new one")
	}
	rep.physicalReseedLink.Store(&reseedLinkDecision{OnSource: false, Why: "the link points to db9:3306, not to the primary db1:3306"})
	if ok, why := rep.physicalRestoreLinkOnSource(); ok || !strings.Contains(why, "db9") {
		t.Fatalf("the request-time decision is applied: %v %q", ok, why)
	}
	if rep.physicalReseedLink.Load() != nil {
		t.Fatal("read once")
	}
	// a decision lives as long as its reseed: armed or released, a reseed drops it, so an aborted
	// request never leaves it to another restore
	rep.physicalReseedLink.Store(&reseedLinkDecision{OnSource: true})
	if ok, _ := rep.TrySetInReseedBackup("reseedmariabackup"); !ok || rep.physicalReseedLink.Load() != nil {
		t.Fatal("a reseed armed drops the decision of an earlier one")
	}
	rep.physicalReseedLink.Store(&reseedLinkDecision{OnSource: false, Why: "elsewhere"})
	rep.SetInReseedBackup("")
	if rep.physicalReseedLink.Load() != nil {
		t.Fatal("a reseed released drops its decision")
	}
}
