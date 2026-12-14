// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package regtest

import (
	"bytes"
	"context"
	"fmt"
	"runtime/pprof"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/dbhelper"
)

// readLockRounds is the number of round trips of the master (a switchover away and one back).
const readLockRounds = 5

// readLockChurn is the number of goroutines per server opening short sessions of their own (connect, a
// 30 ms statement, quit), as health checks, exporters and web requests do: sessions that end between the
// processlist read of a switchover's KillThreads and its KILL.
const readLockChurn = 2

// readLockChurnMark starts the statement of those short sessions: the general log check leaves them out.
const readLockChurnMark = "/* regtest read lock churn */"

// TestSwitchoverReadLockReleased (#2553): a switchover freezes the old master with FLUSH TABLES WITH READ
// LOCK and releases it with UNLOCK TABLES once the new master serves, both through the server's pool. The
// read lock is the session's, so the design keeps the switchover alone on that pool between the two: the
// freeze kills every other session, and the monitoring refreshes no server while the cluster is in
// failover. The refresh the switchover runs itself on the old master between the two started, since
// edeec5b66 (2024-07, first in 2.3.37), the binary log check in a goroutine on the same pool: SHOW BINARY
// LOGS ran beside the switchover at every switchover, and now and then took the session holding the lock,
// so that UNLOCK TABLES ran on another session and the lock stayed on an idle session of the pool unless the
// KillThreads before it happened to kill that session (a lab pair: the next switchover promoting that
// server back waited behind the lock, 17 minutes, inside the monitoring tick).
//
// The test turns the general log on, into its table, on every server (restored after), keeps short
// sessions coming and going on every server (readLockChurn), moves the master away and back
// readLockRounds times, and checks on the old master of each switchover:
//   - FLUSH TABLES WITH READ LOCK and UNLOCK TABLES ran on one session;
//   - between them, replication-manager ran no statement on another session of that server (its user and
//     host are the ones of the session holding the lock; the short sessions of the test are left out);
//   - after the switchover the old master holds no read lock: a row written on the new master is applied on
//     it within 30 s. Otherwise its replication and its sessions are logged, replication-manager's idle
//     sessions killed (the cluster stays usable) and the test fails.
//
// Two switchovers are two monitoring ticks apart: the freeze reads the read-only state of the server it
// demotes from the monitor's last refresh, so a switchover back within the same tick does not set it
// read-only (a separate fault, not this test's).
//
// A switchover that runs nothing else on the old master's pool between the read lock and its release
// passes every round.
func (regtest *RegTest) TestSwitchoverReadLockReleased(cl *cluster.Cluster, conf string, test *cluster.Test) bool {
	logf := func(level, format string, args ...interface{}) {
		cl.LogModulePrintf(cl.Conf.Verbose, config.ConstLogModGeneral, level, "testSwitchoverReadLockReleased: "+format, args...)
	}
	skip := func(format string, args ...interface{}) bool {
		test.SkipReason = fmt.Sprintf(format, args...)
		return false
	}
	if cl.Conf.Arbitration && !cl.IsActive() {
		return skip("arbitrated cluster: this replication-manager is the standby, run the test on the active")
	}
	if cl.IsInFailover() || cl.GetMaster() == nil || len(cl.GetSlaves()) == 0 {
		return skip("a master and a replica, out of failover, are needed")
	}
	cl.SetRplChecks(false)
	cl.SetRplMaxDelay(0)
	if err := cl.DisableSemisync(); err != nil {
		logf(config.LvlErr, "%s", err)
		return false
	}
	savedPref := cl.GetPreferedMasterList()
	defer cl.SetPrefMaster(savedPref)
	home := cl.GetMaster()
	logf("TEST", "master %s, %d round trips, the general log of every server read after each switchover, %d goroutines opening short sessions on each", home.URL, readLockRounds, readLockChurn)

	restoreLog, err := readLockGeneralLogOn(cl)
	if err != nil {
		logf(config.LvlErr, "%s", err)
		return false
	}
	defer restoreLog()
	// the probe table dropped last, once the short sessions stopped (deferred calls run last registered first)
	defer readLockProbeCleanup(cl)
	stopChurn := readLockChurnStart(cl)
	defer stopChurn()

	waitTrx := time.Duration(cl.Conf.SwitchWaitTrx) * time.Second
	if waitTrx <= 0 {
		waitTrx = 10 * time.Second
	}
	// the FLUSH TABLES before the freeze and the read lock (switchover-wait-trx each), the route change
	// wait, the rest of a switchover
	bound := 2*(waitTrx+2*time.Second) + time.Duration(cl.Conf.SwitchSlaveWaitRouteChange)*time.Second + 90*time.Second

	failed := false
	for round := 1; round <= 2*readLockRounds; round++ {
		old := cl.GetMaster()
		if old == nil {
			logf(config.LvlErr, "round %d: no master", round)
			return false
		}
		back := round%2 == 0
		if back {
			cl.SetPrefMaster(home.URL)
		} else {
			cl.SetPrefMaster(savedPref)
		}
		if err := readLockGeneralLogTruncate(old); err != nil {
			logf(config.LvlErr, "round %d: %s", round, err)
			return false
		}
		start := time.Now()
		if !readLockSwitchover(cl, bound) {
			logf(config.LvlErr, "round %d: the switchover from %s did not end within %s: the monitoring tick is blocked", round, old.URL, bound)
			readLockStallEvidence(cl, logf)
			stopChurn()
			readLockFreeIdleSessions(cl, logf)
			if !readLockWait(2*time.Minute, func() bool { return !cl.IsInFailover() }) {
				logf(config.LvlErr, "round %d: still blocked after the idle sessions were killed", round)
			}
			return false
		}
		m := cl.GetMaster()
		if m == nil || m.URL == old.URL {
			logf(config.LvlErr, "round %d: the switchover did not move the master from %s", round, old.URL)
			return false
		}
		if back && m.URL != home.URL {
			logf(config.LvlErr, "round %d: the preferred master %s was not promoted back (master %s)", round, home.URL, m.URL)
			return false
		}
		lock, unlock, others, err := readLockSessionsOfSwitchover(old)
		if err != nil {
			logf(config.LvlErr, "round %d: switchover %s -> %s: %s", round, old.URL, m.URL, err)
			failed = true
		} else {
			logf("TEST", "round %d: switchover %s -> %s in %s: FLUSH TABLES WITH READ LOCK on session %d, UNLOCK TABLES on session %d, %d statement(s) of replication-manager on other sessions of %s between them", round, old.URL, m.URL, time.Since(start).Round(time.Second), lock, unlock, len(others), old.URL)
			if unlock != lock {
				logf(config.LvlErr, "round %d: UNLOCK TABLES ran on session %d of %s, not on session %d that holds the read lock", round, unlock, old.URL, lock)
				failed = true
			}
			if len(others) > 0 {
				logf(config.LvlErr, "round %d: while the switchover held the read lock of %s, replication-manager ran on other sessions of that server: %s", round, old.URL, strings.Join(others, ", "))
				failed = true
			}
		}
		if err := readLockProbe(cl, m, old, 30*time.Second); err != nil {
			logf(config.LvlErr, "round %d: a row written on %s is not applied on the old master %s: %s; its replication: %s -- with its replication running, a read lock is left on it", round, m.URL, old.URL, err, readLockReplication(cl, old))
			readLockSessions(cl, old, logf)
			stopChurn()
			readLockFreeIdleSessions(cl, logf)
			return false
		}
		// the next switchover waits for two monitoring ticks: the freeze reads the read-only state of
		// the server it demotes from the last refresh of the monitor
		from := cl.StateMachine.GetHeartbeats()
		readLockWait(30*time.Second, func() bool { return cl.StateMachine.GetHeartbeats() >= from+2 })
	}
	if failed {
		return false
	}
	// the monitor sees the new topology a tick or two after the last switchover
	return readLockWait(30*time.Second, cl.CheckSlavesRunning)
}

// readLockSwitchover requests a switchover and waits for its end, at most bound: false when the switchover
// still runs (the monitoring tick that runs it is blocked).
func readLockSwitchover(cl *cluster.Cluster, bound time.Duration) bool {
	done := make(chan struct{})
	go func() {
		// the request waits for the tick to take it, and the wait for its end gives up after
		// monitoring-wait-retry ticks: the failover state tells whether it still runs
		cl.SwitchoverWaitTest()
		close(done)
	}()
	deadline := time.Now().Add(bound)
	for time.Now().Before(deadline) {
		select {
		case <-done:
			if !cl.IsInFailover() {
				return true
			}
		default:
		}
		time.Sleep(500 * time.Millisecond)
	}
	return false
}

func readLockWait(d time.Duration, ok func() bool) bool {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if ok() {
			return true
		}
		time.Sleep(500 * time.Millisecond)
	}
	return ok()
}

// readLockGeneralLogOn turns the general log on, into its table (mysql.general_log), on every server of the
// cluster, and returns what puts each server back as it was (general_log, log_output) and empties the table.
func readLockGeneralLogOn(cl *cluster.Cluster) (func(), error) {
	type saved struct {
		s      *cluster.ServerMonitor
		on     int
		output string
	}
	var done []saved
	restore := func() {
		for _, v := range done {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			v.s.Conn.ExecContext(ctx, "SET GLOBAL general_log = "+strconv.Itoa(v.on))
			v.s.Conn.ExecContext(ctx, "SET GLOBAL log_output = '"+v.output+"'")
			cancel()
			readLockGeneralLogTruncate(v.s)
		}
	}
	for _, s := range cl.GetServers() {
		if s.Conn == nil {
			restore()
			return nil, fmt.Errorf("no connection to %s", s.URL)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		var on int
		var output string
		err := s.Conn.QueryRowxContext(ctx, "SELECT @@global.general_log, @@global.log_output").Scan(&on, &output)
		if err == nil {
			next := output
			if !strings.Contains(strings.ToUpper(output), "TABLE") {
				next = "TABLE"
				if output != "" && !strings.EqualFold(output, "NONE") {
					next = output + ",TABLE"
				}
			}
			_, err = s.Conn.ExecContext(ctx, "SET GLOBAL log_output = '"+next+"'")
			if err == nil {
				done = append(done, saved{s: s, on: on, output: output})
				_, err = s.Conn.ExecContext(ctx, "SET GLOBAL general_log = 1")
			}
		}
		cancel()
		if err != nil {
			restore()
			return nil, fmt.Errorf("general log of %s: %w", s.URL, err)
		}
	}
	return restore, nil
}

// readLockGeneralLogTruncate empties the general log table of s before a switchover: what is read after it
// is the switchover's. TRUNCATE TABLE of a log table is written to the binary log: it runs with sql_log_bin
// off on a session of its own, closed after (never one of replication-manager's pool), else a replica
// would get a transaction of its own (an errant GTID).
func readLockGeneralLogTruncate(s *cluster.ServerMonitor) error {
	db, err := sqlx.Open("mysql", s.DSN)
	if err != nil {
		return fmt.Errorf("general log of %s: %w", s.URL, err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, q := range []string{"SET SESSION sql_log_bin = 0", "TRUNCATE TABLE mysql.general_log"} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			return fmt.Errorf("general log of %s: %s: %w", s.URL, q, err)
		}
	}
	return nil
}

// readLockLogRow is a row of mysql.general_log.
type readLockLogRow struct {
	Thread   int64  `db:"thread_id"`
	UserHost string `db:"user_host"`
	Command  string `db:"command_type"`
	Argument string `db:"argument"`
}

// readLockSessionsOfSwitchover reads the general log of the old master of a switchover (emptied before it):
// the session that ran the last FLUSH TABLES WITH READ LOCK, the session that ran the UNLOCK TABLES after it,
// and the statements replication-manager ran between them on other sessions of that server (its user and
// host are the ones of the session holding the lock; the short sessions of the test are left out).
func readLockSessionsOfSwitchover(old *cluster.ServerMonitor) (lock, unlock int64, others []string, err error) {
	if old.Conn == nil {
		return 0, 0, nil, fmt.Errorf("no connection to %s", old.URL)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var rows []readLockLogRow
	// the CSV table gives its rows in the order they were logged
	err = old.Conn.SelectContext(ctx, &rows, "SELECT thread_id, user_host, command_type, CAST(argument AS CHAR(512)) AS argument FROM mysql.general_log")
	if err != nil {
		return 0, 0, nil, fmt.Errorf("general log of %s: %w", old.URL, err)
	}
	statement := func(r readLockLogRow) bool { return r.Command == "Query" || r.Command == "Execute" }
	li := -1
	for i, r := range rows {
		if statement(r) && strings.Contains(strings.ToUpper(r.Argument), "WITH READ LOCK") {
			li = i
		}
	}
	if li < 0 {
		return 0, 0, nil, fmt.Errorf("no FLUSH TABLES WITH READ LOCK in the general log of %s", old.URL)
	}
	lock = rows[li].Thread
	for i := li + 1; i < len(rows); i++ {
		r := rows[i]
		if !statement(r) || r.UserHost != rows[li].UserHost {
			continue
		}
		if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(r.Argument)), "UNLOCK TABLES") {
			return lock, r.Thread, others, nil
		}
		if r.Thread != lock && !strings.HasPrefix(r.Argument, readLockChurnMark) {
			arg := r.Argument
			if len(arg) > 60 {
				arg = arg[:60]
			}
			others = append(others, fmt.Sprintf("%q on session %d", arg, r.Thread))
		}
	}
	return lock, 0, others, fmt.Errorf("no UNLOCK TABLES after the read lock of session %d in the general log of %s", lock, old.URL)
}

// readLockChurnStart keeps readLockChurn goroutines per server opening short sessions of their own until the
// returned stop (idempotent).
func readLockChurnStart(cl *cluster.Cluster) func() {
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	for _, s := range cl.GetServers() {
		for i := 0; i < readLockChurn; i++ {
			wg.Add(1)
			go func(dsn string) {
				defer wg.Done()
				for ctx.Err() == nil {
					db, err := sqlx.Open("mysql", dsn)
					if err == nil {
						qctx, qcancel := context.WithTimeout(ctx, 5*time.Second)
						db.ExecContext(qctx, readLockChurnMark+" DO SLEEP(0.03)")
						qcancel()
						db.Close()
					}
					time.Sleep(10 * time.Millisecond)
				}
			}(s.DSN)
		}
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			cancel()
			wg.Wait()
		})
	}
}

// readLockProbe writes a row on master and waits until old applies it: a read lock left on old blocks its
// replication (every commit of the server waits for it).
func readLockProbe(cl *cluster.Cluster, master, old *cluster.ServerMonitor, wait time.Duration) error {
	if master.Conn == nil || old.Conn == nil {
		return fmt.Errorf("no connection to %s or %s", master.URL, old.URL)
	}
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	for _, q := range []string{
		"CREATE DATABASE IF NOT EXISTS replication_manager_schema",
		"CREATE TABLE IF NOT EXISTS replication_manager_schema.regtest_read_lock(id int primary key, v bigint)",
	} {
		if _, err := master.Conn.ExecContext(ctx, q); err != nil {
			return fmt.Errorf("%s on %s: %w", q, master.URL, err)
		}
	}
	v := time.Now().UnixNano()
	if _, err := master.Conn.ExecContext(ctx, "REPLACE INTO replication_manager_schema.regtest_read_lock(id, v) VALUES (1, ?)", v); err != nil {
		return fmt.Errorf("write on %s: %w", master.URL, err)
	}
	var got int64
	for ctx.Err() == nil {
		err := old.Conn.QueryRowxContext(ctx, "SELECT v FROM replication_manager_schema.regtest_read_lock WHERE id = 1").Scan(&got)
		if err == nil && got == v {
			return nil
		}
		time.Sleep(500 * time.Millisecond)
	}
	return fmt.Errorf("not applied within %s (last value read %d)", wait, got)
}

// readLockReplication is the managed channel of s as the server reports it: its threads and last errors.
func readLockReplication(cl *cluster.Cluster, s *cluster.ServerMonitor) string {
	if s.Conn == nil || s.DBVersion == nil {
		return "no connection"
	}
	ss, _, err := dbhelper.GetMSlaveStatus(s.Conn, cl.Conf.MasterConn, s.DBVersion)
	if err != nil {
		return err.Error()
	}
	return fmt.Sprintf("IO %s, SQL %s, state %q, IO error %q, SQL error %q", ss.SlaveIORunning.String, ss.SlaveSQLRunning.String, ss.SlaveSQLRunningState.String, ss.LastIOError.String, ss.LastSQLError.String)
}

func readLockProbeCleanup(cl *cluster.Cluster) {
	if m := cl.GetMaster(); m != nil && m.Conn != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		m.Conn.ExecContext(ctx, "DROP TABLE IF EXISTS replication_manager_schema.regtest_read_lock")
	}
}

// readLockStallEvidence logs the goroutines of the switchover (MasterFailover: their wait, for how long,
// and where) and the sessions of every server.
func readLockStallEvidence(cl *cluster.Cluster, logf func(level, format string, args ...interface{})) {
	var buf bytes.Buffer
	if p := pprof.Lookup("goroutine"); p != nil {
		p.WriteTo(&buf, 2)
	}
	n := 0
	for _, g := range strings.Split(buf.String(), "\n\n") {
		if !strings.Contains(g, "MasterFailover") {
			continue
		}
		n++
		lines := strings.Split(strings.TrimSpace(g), "\n")
		if len(lines) > 24 {
			lines = lines[:24]
		}
		logf(config.LvlErr, "goroutine of the switchover: %s", strings.Join(lines, " | "))
	}
	if n == 0 {
		logf(config.LvlErr, "no goroutine in MasterFailover")
	}
	for _, s := range cl.GetServers() {
		readLockSessions(cl, s, logf)
	}
}

// readLockSessions logs the sessions of s that matter: replication-manager's (an idle one can hold the
// lock), and every one waiting for a lock.
func readLockSessions(cl *cluster.Cluster, s *cluster.ServerMonitor, logf func(level, format string, args ...interface{})) {
	if s.Conn == nil || s.DBVersion == nil {
		return
	}
	pl, _, err := dbhelper.GetProcesslist(s.Conn, s.DBVersion)
	if err != nil {
		logf(config.LvlErr, "sessions of %s: %s", s.URL, err)
		return
	}
	user := cl.GetDbUser()
	for _, p := range pl {
		st := p.State.String
		if p.User != user && !strings.Contains(strings.ToLower(st), "lock") {
			continue
		}
		if p.User == user && p.Command == "Sleep" && p.Time.Float64 < 5 && !strings.Contains(strings.ToLower(st), "lock") {
			continue // a session of the pool between two statements
		}
		info := p.Info.String
		if len(info) > 80 {
			info = info[:80]
		}
		logf(config.LvlErr, "session of %s: id %d user %s command %s time %.0fs state %q info %q", s.URL, p.Id, p.User, p.Command, p.Time.Float64, st, info)
	}
}

// readLockFreeIdleSessions kills the idle sessions of replication-manager on every server: the one left
// with the read lock is one of them once nothing else uses the pool; the others are sessions of its pool,
// opened again when needed.
func readLockFreeIdleSessions(cl *cluster.Cluster, logf func(level, format string, args ...interface{})) {
	user := cl.GetDbUser()
	for _, s := range cl.GetServers() {
		if s.Conn == nil || s.DBVersion == nil {
			continue
		}
		pl, _, err := dbhelper.GetProcesslist(s.Conn, s.DBVersion)
		if err != nil {
			continue
		}
		for _, p := range pl {
			if p.User == user && p.Command == "Sleep" {
				_, err := dbhelper.KillThread(s.Conn, strconv.FormatUint(p.Id, 10), s.DBVersion)
				logf("TEST", "killed idle session %d of %s (idle %.0fs): %v", p.Id, s.URL, p.Time.Float64, err)
			}
		}
	}
}
