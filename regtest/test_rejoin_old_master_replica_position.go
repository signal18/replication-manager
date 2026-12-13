// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package regtest

import (
	"fmt"
	"sync"
	"time"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
)

const replicaPositionSchema = "rejoin_replica_position"

// TestRejoinOldMasterReplicaPosition reproduces #2554: an old master whose replica position
// (gtid_slave_pos) dates from before it became master must not be re-slaved on it. A replica X
// is made master by a switchover (its gtid_slave_pos stays the old master's last GTID), writes
// 100 rows as master (its own transactions, in gtid_binlog_pos only), fails over away, comes
// back with autorejoin off and is rejoined by the operator with ignore-delta-force: RESET MASTER,
// then re-slave. On the old replica position the new master sends X its own 100 rows again; X
// applies them a second time and stops on a duplicate key. PASS when X replicates from the new
// master with its SQL thread running, no SQL error, and holds the 100 rows and the 10 the new
// master wrote after the failover. MariaDB with GTID, master-slave, two servers or more; every
// observed position is logged (F5).
func (regtest *RegTest) TestRejoinOldMasterReplicaPosition(cl *cluster.Cluster, conf string, test *cluster.Test) bool {
	saved := *cl.Conf
	defer func() {
		cl.Conf.Autorejoin = saved.Autorejoin
		cl.Conf.Interactive = saved.Interactive
		cl.Conf.FailSync = saved.FailSync
		cl.Conf.RplChecks = saved.RplChecks
		cl.SetPrefMaster(saved.PrefMaster)
	}()
	logf := func(format string, args ...interface{}) {
		cl.LogModulePrintf(cl.Conf.Verbose, config.ConstLogModGeneral, "TEST", "rejoin replica position: "+format, args...)
	}
	fail := func(format string, args ...interface{}) bool {
		cl.LogModulePrintf(cl.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "rejoin replica position: "+format, args...)
		return false
	}
	count := func(s *cluster.ServerMonitor) int {
		var n int
		if err := s.Conn.QueryRowx("SELECT COUNT(*) FROM " + replicaPositionSchema + ".t").Scan(&n); err != nil {
			return -1
		}
		return n
	}
	positions := func(s *cluster.ServerMonitor) string {
		var binlogPos, slavePos, currentPos string
		var serverID int64
		if err := s.Conn.QueryRowx("SELECT @@gtid_binlog_pos, @@gtid_slave_pos, @@gtid_current_pos, @@server_id").Scan(&binlogPos, &slavePos, &currentPos, &serverID); err != nil {
			return "positions not read: " + err.Error()
		}
		return fmt.Sprintf("server_id %d, gtid_binlog_pos %q, gtid_slave_pos %q, gtid_current_pos %q", serverID, binlogPos, slavePos, currentPos)
	}

	master := cl.GetMaster()
	if master == nil || len(cl.GetSlaves()) == 0 {
		return fail("needs a master and a replica")
	}
	if !master.IsMariaDB() {
		logf("MariaDB only (gtid_slave_pos), skipped on %s", master.URL)
		return true
	}
	cl.ResetCrashes()
	for _, q := range []string{"DROP DATABASE IF EXISTS " + replicaPositionSchema, "CREATE DATABASE " + replicaPositionSchema, "CREATE TABLE " + replicaPositionSchema + ".t (id INT PRIMARY KEY)"} {
		if _, err := master.Conn.Exec(q); err != nil {
			return fail("%s on %s: %s", q, master.URL, err)
		}
	}
	time.Sleep(5 * time.Second) // the table reaches the replicas

	// 1. a replica becomes master: its replica position stays the old master's
	x := cl.GetSlaves()[0]
	xURL := x.URL
	cl.SetFailSync(false)
	cl.SetInteractive(false)
	cl.SetRplChecks(false)
	cl.SetPrefMaster(xURL)
	cl.SwitchoverWaitTest()
	if m := cl.GetMaster(); m == nil || m.URL != xURL {
		return fail("switchover to %s did not happen (master %v)", xURL, m)
	}
	logf("switchover: %s is master, %s", xURL, positions(x))

	// 2. X writes as master: its own transactions, replicated to the others
	for i := 1; i <= 100; i++ {
		if _, err := x.Conn.Exec(fmt.Sprintf("INSERT INTO %s.t VALUES (%d)", replicaPositionSchema, i)); err != nil {
			return fail("insert on %s: %s", xURL, err)
		}
	}
	time.Sleep(5 * time.Second)
	logf("100 rows written on %s: %s", xURL, positions(x))

	// 3. failover away from X, autorejoin off: nothing positions X by itself
	cl.SetPrefMaster("")
	cl.SetRejoin(false)
	cl.ResetCrashes()
	wg := new(sync.WaitGroup)
	wg.Add(1)
	go cl.WaitFailover(wg)
	cl.StopDatabaseService(x)
	wg.Wait()
	n := cl.GetMaster()
	if n == nil || n.URL == xURL {
		return fail("no failover away from %s", xURL)
	}
	logf("failover: %s is the new master with %d rows", n.URL, count(n))

	// 4. the new master writes; X comes back
	for i := 1001; i <= 1010; i++ {
		if _, err := n.Conn.Exec(fmt.Sprintf("INSERT INTO %s.t VALUES (%d)", replicaPositionSchema, i)); err != nil {
			return fail("insert on %s: %s", n.URL, err)
		}
	}
	cl.StartDatabaseService(x)
	// an orchestrator service start can take minutes (its DNS name comes back with it)
	deadline := time.Now().Add(10 * time.Minute)
	for x.IsDown() {
		if time.Now().After(deadline) {
			return fail("%s did not come back", xURL)
		}
		time.Sleep(2 * time.Second)
	}
	time.Sleep(5 * time.Second)

	// 5. the precondition, read on X itself: MariaDB's gtid_current_pos differs from its
	// gtid_slave_pos where X's own transactions are past what it replicated
	var slavePos, currentPos string
	if err := x.Conn.QueryRowx("SELECT @@gtid_slave_pos, @@gtid_current_pos").Scan(&slavePos, &currentPos); err != nil {
		return fail("positions of %s not read: %s", xURL, err)
	}
	logf("%s back: %s", xURL, positions(x))
	if slavePos == currentPos {
		return fail("the scenario did not build an old master whose replica position is behind its own writes (gtid_slave_pos = gtid_current_pos = %q)", slavePos)
	}

	// 6. the operator rejoin that resets the binary log, then re-slaves
	requested := time.Now().Unix()
	if !cl.RearmRejoin(xURL, cluster.RejoinMethodIgnoreForce) {
		return fail("no crash of %s to rejoin", xURL)
	}
	deadline = time.Now().Add(3 * time.Minute)
	for {
		if cr := cl.GetLatestCrashForServer(xURL); cr != nil && cr.RejoinResult != "" && cr.RejoinResultTs >= requested {
			logf("rejoin of %s ended: %s", xURL, cr.RejoinResult)
			break
		}
		if time.Now().After(deadline) {
			return fail("the rejoin of %s did not end in 3 minutes", xURL)
		}
		time.Sleep(2 * time.Second)
	}
	time.Sleep(15 * time.Second)

	// 7. X replicates the new master without applying its own transactions again
	onX, onN := count(x), count(n)
	ss, err := x.GetSlaveStatus(x.ReplicationSourceName)
	if err != nil || ss == nil {
		return fail("%s has no replication after the rejoin: %v; %s", xURL, err, positions(x))
	}
	logf("after the rejoin: %s IO %s SQL %s, last SQL error %s %q, rows %d (new master %s: %d); %s", xURL, ss.SlaveIORunning.String, ss.SlaveSQLRunning.String, ss.LastSQLErrno.String, ss.LastSQLError.String, onX, n.URL, onN, positions(x))
	if ss.SlaveSQLRunning.String != "Yes" || (ss.LastSQLErrno.String != "" && ss.LastSQLErrno.String != "0") {
		return fail("FAIL: %s stopped applying (error %s): it was re-slaved on its old replica position and applied its own transactions again", xURL, ss.LastSQLErrno.String)
	}
	if onX != 110 || onN != 110 {
		return fail("FAIL: rows %d on %s, %d on %s, 110 expected on both", onX, xURL, onN, n.URL)
	}
	logf("PASS: %s replicates %s from its own last transaction", xURL, n.URL)
	return true
}
