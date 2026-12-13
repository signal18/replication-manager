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

const captureSchema = "rejoin_capture"

// TestRejoinCaptureWithoutClient reproduces #2555: when the client that captures the old master's
// lost events at rejoin fails (a client older than the server refuses it), the lost events must
// still be captured, or the failure must stay visible. The capture client is made to fail
// (backup-mysqlbinlog-path set to a program that exits 1, as the refused client did); the replicas
// stop receiving, 20 rows are written on the master, the master fails over and comes back with
// autorejoin and autorejoin-backup-binlog. PASS when its crash has the 20 transactions captured
// and analysed. The old master is then reseeded from the new master
// (logical-dump) so the cluster is left replicating. MariaDB only (the lost-events analysis reads
// MariaDB GTID events).
func (regtest *RegTest) TestRejoinCaptureWithoutClient(cl *cluster.Cluster, conf string, test *cluster.Test) bool {
	saved := *cl.Conf
	defer func() {
		cl.Conf.BackupMysqlbinlogPath = saved.BackupMysqlbinlogPath
		cl.Conf.Autorejoin = saved.Autorejoin
		cl.Conf.AutorejoinBackupBinlog = saved.AutorejoinBackupBinlog
		cl.Conf.AutorejoinFlashback = saved.AutorejoinFlashback
		cl.Conf.AutorejoinMysqldump = saved.AutorejoinMysqldump
		cl.Conf.AutorejoinLogicalBackup = saved.AutorejoinLogicalBackup
		cl.Conf.AutorejoinPhysicalBackup = saved.AutorejoinPhysicalBackup
		cl.Conf.Interactive = saved.Interactive
		cl.Conf.FailSync = saved.FailSync
		cl.Conf.RplChecks = saved.RplChecks
	}()
	logf := func(format string, args ...interface{}) {
		cl.LogModulePrintf(cl.Conf.Verbose, config.ConstLogModGeneral, "TEST", "rejoin capture: "+format, args...)
	}
	fail := func(format string, args ...interface{}) bool {
		cl.LogModulePrintf(cl.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "rejoin capture: "+format, args...)
		return false
	}
	master := cl.GetMaster()
	if master == nil || len(cl.GetSlaves()) == 0 {
		return fail("needs a master and a replica")
	}
	if !master.IsMariaDB() {
		logf("MariaDB only, skipped on %s", master.URL)
		return true
	}
	oldURL := master.URL
	cl.ResetCrashes()
	for _, q := range []string{"DROP DATABASE IF EXISTS " + captureSchema, "CREATE DATABASE " + captureSchema, "CREATE TABLE " + captureSchema + ".t (id INT PRIMARY KEY)"} {
		if _, err := master.Conn.Exec(q); err != nil {
			return fail("%s on %s: %s", q, oldURL, err)
		}
	}
	time.Sleep(5 * time.Second)
	for _, sl := range cl.GetSlaves() {
		if _, err := sl.ReplicationLink().StopCopyEvents(cluster.LinkByTest); err != nil {
			return fail("STOP SLAVE IO_THREAD on %s: %s", sl.URL, err)
		}
	}
	for i := 1; i <= 20; i++ {
		if _, err := master.Conn.Exec(fmt.Sprintf("INSERT INTO %s.t VALUES (%d)", captureSchema, i)); err != nil {
			return fail("insert on %s: %s", oldURL, err)
		}
	}
	logf("20 rows written on %s with the replicas' IO threads stopped: its lost events", oldURL)

	// the capture client fails as a client older than the server did (exit 1)
	cl.Conf.BackupMysqlbinlogPath = "/bin/false"
	cl.SetFailSync(false)
	cl.SetInteractive(false)
	cl.SetRplChecks(false)
	cl.SetRejoin(true)
	cl.SetRejoinBackupBinlog(true)
	cl.SetRejoinFlashback(false)
	cl.Conf.AutorejoinMysqldump, cl.Conf.AutorejoinLogicalBackup, cl.Conf.AutorejoinPhysicalBackup = false, false, false
	wg := new(sync.WaitGroup)
	wg.Add(1)
	go cl.WaitFailover(wg)
	cl.StopDatabaseService(master)
	wg.Wait()
	newMaster := cl.GetMaster()
	if newMaster == nil || newMaster.URL == oldURL {
		return fail("no failover away from %s", oldURL)
	}
	for _, sl := range cl.GetSlaves() {
		sl.ReplicationLink().Start(cluster.LinkByTest)
	}
	logf("failover: %s is the new master", newMaster.URL)
	requested := time.Now().Unix()
	cl.StartDatabaseService(master)
	var crash *cluster.Crash
	// an orchestrator service start can take minutes, the rejoin runs once it is back
	deadline := time.Now().Add(10 * time.Minute)
	for {
		if cr := cl.GetLatestCrashForServer(oldURL); cr != nil && cr.RejoinResult != "" && cr.RejoinResultTs >= requested {
			crash = cr
			break
		}
		if time.Now().After(deadline) {
			return fail("the rejoin of %s did not end in 10 minutes", oldURL)
		}
		time.Sleep(2 * time.Second)
	}
	logf("rejoin of %s ended %s: analysed %v, %d transactions, %d row events, archive %q", oldURL, crash.RejoinResult, crash.DeltaAnalyzed, crash.DeltaTransactions, crash.DeltaRowEvents, crash.DeltaArchive)
	captured := crash.DeltaAnalyzed && crash.DeltaTransactions >= 20

	// leave the cluster replicating: the old master, diverged by its 20 rows, is reseeded from the new master
	cl.Conf.BackupMysqlbinlogPath = saved.BackupMysqlbinlogPath
	if cl.RearmRejoin(oldURL, cluster.RejoinMethodLogicalDump) {
		deadline = time.Now().Add(10 * time.Minute)
		for time.Now().Before(deadline) {
			if !cl.HasAllDbUp() || !cl.CheckSlavesRunning() {
				time.Sleep(5 * time.Second)
				continue
			}
			break
		}
		logf("old master %s reseeded from %s: replicas running %v", oldURL, newMaster.URL, cl.CheckSlavesRunning())
	}
	if !captured {
		return fail("FAIL: the lost events of %s were not captured when the client failed (analysed %v, %d transactions)", oldURL, crash.DeltaAnalyzed, crash.DeltaTransactions)
	}
	logf("PASS: the 20 lost transactions of %s captured without the client", oldURL)
	return true
}
