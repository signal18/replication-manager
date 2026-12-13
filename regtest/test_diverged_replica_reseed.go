// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package regtest

import (
	"context"
	"fmt"
	"time"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
)

const divergedSchema = "diverged_replica"

// TestDivergedReplicaReseed reproduces #2556: a replica stopped on a duplicate key sat for two
// months with only "skip slave in election". A row is written on a replica alone (sql_log_bin=0),
// then the same key on the master: the replica's SQL thread stops on error 1062. Not armed
// (autorejoin-mysqldump off), the divergence must be a state, ERR00150, kept tick after tick; then
// armed (autorejoin, autorejoin-mysqldump and autorejoin-diverged-slave-reseed, off by default),
// the replica must be reseeded from the master once. PASS when ERR00150 was kept and the replica
// applies again with the master's rows. A replica still broken at the end is reseeded by the test,
// so the cluster is left replicating.
func (regtest *RegTest) TestDivergedReplicaReseed(cl *cluster.Cluster, conf string, test *cluster.Test) bool {
	saved := *cl.Conf
	defer func() {
		cl.Conf.Autorejoin = saved.Autorejoin
		cl.Conf.AutorejoinMysqldump = saved.AutorejoinMysqldump
		cl.Conf.AutorejoinDivergedSlaveReseed = saved.AutorejoinDivergedSlaveReseed
	}()
	logf := func(format string, args ...interface{}) {
		cl.LogModulePrintf(cl.Conf.Verbose, config.ConstLogModGeneral, "TEST", "diverged replica: "+format, args...)
	}
	fail := func(format string, args ...interface{}) bool {
		cl.LogModulePrintf(cl.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "diverged replica: "+format, args...)
		return false
	}
	master := cl.GetMaster()
	if master == nil || len(cl.GetSlaves()) == 0 {
		return fail("needs a master and a replica")
	}
	replica := cl.GetSlaves()[0]
	count := func(s *cluster.ServerMonitor) int {
		var n int
		if err := s.Conn.QueryRowx("SELECT COUNT(*) FROM " + divergedSchema + ".t").Scan(&n); err != nil {
			return -1
		}
		return n
	}
	sqlState := func() (string, string) {
		ss, err := replica.GetSlaveStatus(replica.ReplicationSourceName)
		if err != nil || ss == nil {
			return "", ""
		}
		return ss.SlaveSQLRunning.String, ss.LastSQLErrno.String
	}
	for _, q := range []string{"DROP DATABASE IF EXISTS " + divergedSchema, "CREATE DATABASE " + divergedSchema, "CREATE TABLE " + divergedSchema + ".t (id INT PRIMARY KEY)"} {
		if _, err := master.Conn.Exec(q); err != nil {
			return fail("%s on %s: %s", q, master.URL, err)
		}
	}
	// the table reaches the replica (a replica just reseeded by a previous test can still be loading)
	deadline := time.Now().Add(3 * time.Minute)
	for count(replica) < 0 {
		if time.Now().After(deadline) {
			return fail("%s.t did not reach %s in 3 minutes", divergedSchema, replica.URL)
		}
		time.Sleep(2 * time.Second)
	}

	// not armed while the divergence is made: the monitor must report it, not repair it yet
	cl.SetRejoin(false)
	cl.Conf.AutorejoinMysqldump = false

	// the divergence: a row on the replica alone, then the same key on the master
	session, err := replica.Conn.Connx(context.Background())
	if err != nil {
		return fail("session on %s: %s", replica.URL, err)
	}
	for _, q := range []string{"SET SESSION sql_log_bin=0", "INSERT INTO " + divergedSchema + ".t VALUES (7)"} {
		if _, err := session.ExecContext(context.Background(), q); err != nil {
			session.Close()
			return fail("%s on %s: %s", q, replica.URL, err)
		}
	}
	session.Close()
	for i := 1; i <= 10; i++ {
		if _, err := master.Conn.Exec(fmt.Sprintf("INSERT INTO %s.t VALUES (%d)", divergedSchema, i)); err != nil {
			return fail("insert on %s: %s", master.URL, err)
		}
	}
	deadline = time.Now().Add(time.Minute)
	for {
		if running, errno := sqlState(); running == "No" && errno == "1062" {
			logf("%s stopped on error 1062 (duplicate key 7)", replica.URL)
			break
		}
		if time.Now().After(deadline) {
			running, errno := sqlState()
			return fail("%s did not stop on the duplicate key (SQL running %q, error %q)", replica.URL, running, errno)
		}
		time.Sleep(time.Second)
	}

	// not armed (autorejoin off): the divergence must be a state, kept while the replica stays stopped
	stable := 0
	deadline = time.Now().Add(2 * time.Minute)
	for stable < 3 && time.Now().Before(deadline) {
		// a server-level state is kept under its code and the server's URL
		if cl.StateMachine.IsInState(state.BuildStateKey("ERR00150", replica.URL)) {
			stable++
		} else {
			stable = 0
		}
		time.Sleep(3 * time.Second)
	}
	stated := stable >= 3
	logf("not armed: ERR00150 open and kept for the divergence of %s: %v", replica.URL, stated)

	// armed: autorejoin, the direct dump from the master and the switch (off by default) reseed it
	// once
	repaired := false
	if stated {
		cl.SetRejoin(true)
		cl.Conf.AutorejoinMysqldump = true
		cl.Conf.AutorejoinDivergedSlaveReseed = true
		deadline = time.Now().Add(10 * time.Minute)
		for time.Now().Before(deadline) {
			if running, _ := sqlState(); running == "Yes" && count(replica) == count(master) {
				repaired = true
				break
			}
			time.Sleep(5 * time.Second)
		}
	}
	running, errno := sqlState()
	logf("after: %s SQL running %q error %q, rows %d (master %s: %d)", replica.URL, running, errno, count(replica), master.URL, count(master))

	if !repaired {
		// leave the cluster replicating
		cl.Conf.AutorejoinMysqldump = saved.AutorejoinMysqldump
		if err := replica.RejoinDirectDump(); err != nil {
			logf("reseed of %s by the test: %s", replica.URL, err)
		}
		deadline = time.Now().Add(10 * time.Minute)
		for time.Now().Before(deadline) {
			if r, _ := sqlState(); r == "Yes" {
				break
			}
			time.Sleep(5 * time.Second)
		}
		if !stated {
			return fail("FAIL: no divergence state (ERR00150) for %s stopped on a duplicate key", replica.URL)
		}
		return fail("FAIL: %s not repaired by its automatic reseed", replica.URL)
	}
	logf("PASS: the divergence of %s was a state and its reseed repaired it", replica.URL)
	return true
}
