// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package regtest

import (
	"bytes"
	"context"
	"fmt"
	"runtime/pprof"
	"sort"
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

// readLockPoolNoise is the number of sessions that keep replication-manager's own pool of each server
// busy during the test, as the GUI, the API and the collectors keep it busy in production.
const readLockPoolNoise = 4

// readLockChurn is the number of goroutines per server that keep opening short sessions of their own
// (connect, a short statement, disconnect), as a standby monitor, the proxies' checks and the clients do:
// sessions that end between the processlist read of the switchover's KillThreads and its KILL.
const readLockChurn = 2

// TestSwitchoverReadLockReleased (#2553): a switchover freezes the old master with FLUSH TABLES WITH READ
// LOCK and releases it with UNLOCK TABLES once the new master serves. Both ran through the server's pool of
// connections: the read lock is the session's, and when the pool gave UNLOCK TABLES another session, the
// lock stayed on an idle session of the pool. Nothing written passed on the old master any more (its
// replication included), and the next switchover that promoted it back waited behind that lock (its FLUSH
// TABLES, "Waiting for backup lock") inside the monitoring tick: 17 minutes in a lab, nothing logged for
// the cluster, until the idle session was killed.
//
// The test keeps replication-manager's own pool of every server busy (readLockPoolNoise sessions running
// short statements), keeps short sessions coming and going on every server (readLockChurn), and moves the
// master away and back readLockRounds times. After each switchover:
//   - the switchover ended within its bound (switchover-wait-trx for each of its lock statements, the route
//     change wait, a margin): otherwise the monitoring tick is blocked. The goroutines of the switchover
//     (their wait and stack) and the sessions of every server (the idle session left with the lock, the
//     statement waiting behind it) are logged, replication-manager's idle sessions are killed to free the
//     tick, and the test fails;
//   - the old master holds no read lock: a row written on the new master is applied on it within 30 s.
//     Otherwise its sessions are logged; the test goes on to the switchover that promotes it back (the
//     stall above), and fails.
//
// A build that takes and releases the lock on one session of its own passes every round.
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
	logf("TEST", "master %s, %d round trips, %d busy sessions on the pool of each server, %d goroutines opening short sessions on each", home.URL, readLockRounds, readLockPoolNoise, readLockChurn)

	// the probe table dropped last, once the load stopped (deferred calls run last registered first)
	defer readLockProbeCleanup(cl)
	noise := readLockPoolNoiseStart(cl)
	stopNoise := noise.stop
	reported := false
	defer func() {
		// a failed run logs its load too: it tells what the pool went through
		stopNoise()
		if !reported {
			noise.report(logf)
		}
	}()

	waitTrx := time.Duration(cl.Conf.SwitchWaitTrx) * time.Second
	if waitTrx <= 0 {
		waitTrx = 10 * time.Second
	}
	// phase-1 FLUSH, the read lock, the binary log rotation, the new master's FLUSH: each at most
	// switchover-wait-trx and a margin; the route change wait; the rest of a switchover
	bound := 4*(waitTrx+2*time.Second) + time.Duration(cl.Conf.SwitchSlaveWaitRouteChange)*time.Second + 90*time.Second

	staleOn := ""
	for round := 1; round <= 2*readLockRounds; round++ {
		old := cl.GetMaster()
		if old == nil {
			logf(config.LvlErr, "round %d: no master", round)
			return false
		}
		back := round%2 == 0
		if back {
			// promote the server of the previous round's old master back: the path of the stall
			cl.SetPrefMaster(home.URL)
		} else {
			cl.SetPrefMaster(savedPref)
		}
		start := time.Now()
		if !readLockSwitchover(cl, bound) {
			logf(config.LvlErr, "round %d: the switchover from %s did not end within %s: the monitoring tick is blocked", round, old.URL, bound)
			readLockStallEvidence(cl, logf)
			// the pool idle, the session left with the lock is one of its idle sessions
			stopNoise()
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
		logf("TEST", "round %d: switchover %s -> %s in %s", round, old.URL, m.URL, time.Since(start).Round(time.Second))
		if back && m.URL != home.URL {
			logf(config.LvlErr, "round %d: the preferred master %s was not promoted back (master %s)", round, home.URL, m.URL)
			return false
		}
		if err := readLockProbe(cl, m, old, 30*time.Second); err != nil {
			logf(config.LvlErr, "round %d: a row written on %s is not applied on the old master %s: %s -- a read lock is left on it", round, m.URL, old.URL, err)
			readLockSessions(cl, old, logf)
			if staleOn != "" {
				return false
			}
			// the next switchover promotes it back: the stall of #2553
			staleOn = old.URL
			continue
		}
		if staleOn != "" {
			logf(config.LvlErr, "round %d: a read lock was left on %s in an earlier round", round, staleOn)
			return false
		}
	}
	if staleOn != "" {
		logf(config.LvlErr, "a read lock was left on %s", staleOn)
		return false
	}
	// a run whose pool noise or short sessions did nothing proves nothing about the pool (review of #2575)
	stopNoise()
	reported = true
	if !noise.report(logf) {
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

// readLockNoise is the load of readLockPoolNoiseStart: its stop, and what it did on each server.
type readLockNoise struct {
	stop   func()
	mu     sync.Mutex
	counts map[string]*[4]int // per server: pool statements run, failed; short sessions run, failed
}

func (n *readLockNoise) count(url string, i int) {
	n.mu.Lock()
	defer n.mu.Unlock()
	c := n.counts[url]
	if c == nil {
		c = new([4]int)
		n.counts[url] = c
	}
	c[i]++
}

// report logs what the load did on each server, and is false when the pool noise or the short sessions ran
// nothing on a server: a lock left there would go unprobed, the run does not exercise the pool the bug
// lived in.
func (n *readLockNoise) report(logf func(level, format string, args ...interface{})) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	urls := make([]string, 0, len(n.counts))
	for url := range n.counts {
		urls = append(urls, url)
	}
	sort.Strings(urls)
	ok := len(urls) > 0
	for _, url := range urls {
		c := n.counts[url]
		logf("TEST", "load on %s: %d statements on the pool (%d failed), %d short sessions (%d failed)", url, c[0], c[1], c[2], c[3])
		if c[0] == 0 || c[2] == 0 {
			logf(config.LvlErr, "the load did nothing on %s (%d statements on its pool, %d short sessions): the run proves nothing there", url, c[0], c[2])
			ok = false
		}
	}
	if len(urls) == 0 {
		logf(config.LvlErr, "the load did nothing: the run proves nothing")
	}
	return ok
}

// readLockPoolNoiseStart keeps readLockPoolNoise sessions of replication-manager's pool of each server busy
// with short statements, and readLockChurn goroutines per server opening short sessions of their own, until
// stop; what they ran is counted per server (report). The switchover kills some of them now and then: the
// next one opens another.
func readLockPoolNoiseStart(cl *cluster.Cluster) *readLockNoise {
	n := &readLockNoise{counts: map[string]*[4]int{}}
	for _, s := range cl.GetServers() {
		n.counts[s.URL] = new([4]int) // a server whose load never counted anything is reported, and fails
	}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	for _, s := range cl.GetServers() {
		for i := 0; i < readLockChurn; i++ {
			wg.Add(1)
			go func(url, dsn string) {
				defer wg.Done()
				for ctx.Err() == nil {
					db, err := sqlx.Open("mysql", dsn)
					if err == nil {
						qctx, qcancel := context.WithTimeout(ctx, 5*time.Second)
						_, err = db.ExecContext(qctx, "DO SLEEP(0.03)")
						qcancel()
						db.Close()
					}
					if ctx.Err() == nil {
						if err == nil {
							n.count(url, 2)
						} else {
							n.count(url, 3)
						}
					}
					time.Sleep(10 * time.Millisecond)
				}
			}(s.URL, s.DSN)
		}
		for i := 0; i < readLockPoolNoise; i++ {
			wg.Add(1)
			go func(s *cluster.ServerMonitor) {
				defer wg.Done()
				for ctx.Err() == nil {
					db := s.Conn
					if db == nil {
						time.Sleep(200 * time.Millisecond)
						continue
					}
					qctx, qcancel := context.WithTimeout(ctx, 5*time.Second)
					_, err := db.ExecContext(qctx, "DO SLEEP(0.02)")
					qcancel()
					if ctx.Err() == nil {
						if err == nil {
							n.count(s.URL, 0)
						} else {
							n.count(s.URL, 1)
							time.Sleep(10 * time.Millisecond) // a server that refuses at once is not hammered
						}
					}
				}
			}(s)
		}
	}
	var once sync.Once
	n.stop = func() {
		once.Do(func() {
			cancel()
			wg.Wait()
		})
	}
	return n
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
