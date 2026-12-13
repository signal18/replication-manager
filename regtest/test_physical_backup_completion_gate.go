// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package regtest

import (
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	clusterpkg "github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/backupmgr"
	"github.com/signal18/replication-manager/utils/dbhelper"
)

const completionGateSchema = "regtest_bckgate"

// TestPhysicalBackupCompletionGate: a physical backup (mariabackup, xtrabackup) is completed
// only once its job reached its finished state, i.e. the jobs script found "completed OK!" in
// the tool's output, never from the end of its stream on the receiver alone, and it is archived
// only once completed. Three backups of the master, an archive attached:
//
//   - normal: completed once its job reported done, then archived;
//   - the tool's database session killed while it streams: the stream ends cleanly but the job
//     ends without "completed OK!": never completed, never archived;
//   - no sender: the receiver's wait for its sender expires (its accept deadline) before the job
//     connects, the file stays empty: never completed, never archived.
//
// During each run the run's own metadata is sampled every millisecond: completed while its job
// has not reported a finished state fails the test (the receiver completed it alone).
//
// Needs a jobs container next to each database and a physical backup tool matching the servers.
// Run it by name: /api/clusters/<cluster>/tests/actions/run/testPhysicalBackupCompletionGate
func (regtest *RegTest) TestPhysicalBackupCompletionGate(cl *clusterpkg.Cluster, conf string, test *clusterpkg.Test) bool {
	fail := func(format string, args ...interface{}) bool {
		cl.LogModulePrintf(cl.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "testPhysicalBackupCompletionGate: "+format, args...)
		return false
	}
	step := func(format string, args ...interface{}) {
		cl.LogModulePrintf(cl.Conf.Verbose, config.ConstLogModGeneral, "TEST", "testPhysicalBackupCompletionGate: "+format, args...)
	}

	master := cl.GetMaster()
	if master == nil || master.Conn == nil {
		return fail("no master with a connection")
	}
	if master.IsPostgreSQLHost() {
		test.SkipReason = "PostgreSQL has no mariabackup/xtrabackup job"
		return false
	}
	tool := config.ConstBackupPhysicalTypeXtrabackup
	if master.IsMariaDB() {
		tool = config.ConstBackupPhysicalTypeMariaBackup
	}
	originalPhysical := cl.Conf.BackupPhysicalType
	cl.SetBackupPhysicalType(tool)
	defer cl.SetBackupPhysicalType(originalPhysical)

	// The cluster's attached archive, restic or a plugin's; with none, a restic archive set up for
	// the test and switched off after it.
	attached := cl.Conf.AttachedArchive()
	if attached == "" && (!cl.Conf.BackupRestic || cl.ResticManager == nil) {
		originalRestic := cl.Conf.BackupRestic
		if err := cl.SetBackupRestic(true); err != nil {
			return fail("enable restic: %s", err)
		}
		defer func() {
			if !originalRestic {
				cl.SetBackupRestic(false)
			}
		}()
		if cl.Conf.BackupResticPassword == "" {
			cl.Conf.BackupResticPassword = "test"
		}
		if err := cl.StartResticManager(); err != nil {
			return fail("StartResticManager: %s", err)
		}
		if err := cl.ResticInitRepo(false); err != nil && !strings.Contains(err.Error(), "already exists") {
			return fail("ResticInitRepo: %s", err)
		}
		attached = cl.Conf.AttachedArchive()
	}
	step("master %s, tool %s, archive %q, jobs mode %q", master.URL, tool, attached, cl.Conf.SchedulerJobsMode)

	mdb, err := master.GetNewDBConn()
	if err != nil {
		return fail("cannot open a connection to the master: %s", err)
	}
	defer mdb.Close()

	// What the backup streams: enough data for the tool to still be copying when its session
	// is killed.
	step("fixture: about 140 MB on the master")
	if err := dbhelper.ExecStatements(mdb,
		"DROP DATABASE IF EXISTS "+completionGateSchema,
		"CREATE DATABASE "+completionGateSchema,
		"CREATE TABLE "+completionGateSchema+".t (id INT AUTO_INCREMENT PRIMARY KEY, p CHAR(255) NOT NULL) ENGINE=InnoDB",
		"INSERT INTO "+completionGateSchema+".t (p) VALUES (REPEAT('x', 255))",
	); err != nil {
		return fail("fixture: %s", err)
	}
	defer func() {
		if err := dbhelper.ExecStatements(mdb, "DROP DATABASE IF EXISTS "+completionGateSchema); err != nil {
			step("cleanup failed: %s", err)
		}
	}()
	// doubled up to 2^19 rows, at most 65536 rows a statement (a session's memory may be capped)
	for i := 0; i < 23; i++ {
		if err := dbhelper.ExecStatements(mdb, "INSERT INTO "+completionGateSchema+".t (p) SELECT p FROM "+completionGateSchema+".t LIMIT 65536"); err != nil {
			return fail("fixture rows: %s", err)
		}
	}

	jobState := func() (state, done int) {
		if t := master.JobResults.Get(tool); t != nil {
			return t.State, t.Done
		}
		return -1, 0
	}
	// jobsRow reads the last row of the task in the jobs table (SQL jobs mode), where the jobs
	// script writes its end before replication-manager reads it.
	jobsRow := func(column string) (int, bool) {
		if cl.Conf.SchedulerJobsMode == "api" {
			return 0, false
		}
		var v int
		if err := master.Conn.Get(&v, "SELECT "+column+" FROM replication_manager_schema.jobs WHERE task=? ORDER BY id DESC LIMIT 1", tool); err != nil {
			return 0, false
		}
		return v, true
	}
	// jobFinished: the job of the run reported its finished state, "completed OK!" found.
	jobFinished := func() bool {
		if s, _ := jobState(); s == clusterpkg.JobStateFinished || s == clusterpkg.JobStateSuccess {
			return true
		}
		s, ok := jobsRow("state")
		return ok && (s == clusterpkg.JobStateFinished || s == clusterpkg.JobStateSuccess)
	}
	jobEnded := func() bool {
		s, d := jobState()
		return d == 1 && s >= clusterpkg.JobStateFinished
	}
	archivedRun := func(run *backupmgr.BackupMetadata) bool {
		return run.ResticSnapshotID != "" || (attached != "" && run.ArchiveSnapshot(attached) != "")
	}

	// watch samples the run until stopped: completed while the job has not reported its finished
	// state is the violation; the physical archive starting is recorded.
	type watchResult struct {
		early          string
		archiveStarted bool
	}
	watch := func(run *backupmgr.BackupMetadata) func() watchResult {
		stop := make(chan struct{})
		var res watchResult
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if cl.InResticPhysicalBackup {
					res.archiveStarted = true
				}
				// Completed read first, the job's state after: a job state set before Completed is
				// seen with it.
				if res.early == "" && run.Completed && !jobFinished() {
					s, d := jobState()
					res.early = fmt.Sprintf("completed while its job had not reported a finished state (job state %d, done %d)", s, d)
				}
				time.Sleep(time.Millisecond)
			}
		}()
		return func() watchResult { close(stop); wg.Wait(); return res }
	}

	// start launches a physical backup of the master and returns this run's own metadata.
	start := func(label string) (*backupmgr.BackupMetadata, bool) {
		if !physReseedWait(15*time.Minute, func() bool { return !cl.IsInBackup() }) {
			return nil, fail("%s: a backup still runs on the cluster after 15 minutes", label)
		}
		prev := master.LastBackupMeta.Physical
		if err := master.JobBackupPhysical(); err != nil {
			return nil, fail("%s: JobBackupPhysical: %s", label, err)
		}
		run := master.LastBackupMeta.Physical
		if run == nil || run == prev || run.BackupTool != tool {
			return nil, fail("%s: no new %s backup was started", label, tool)
		}
		step("%s: backup %d started to %s", label, run.Id, run.Dest)
		return run, true
	}
	size := func(path string) int64 {
		if st, err := os.Stat(path); err == nil {
			return st.Size()
		}
		return 0
	}
	// over waits for the run's job to report its end and for the end of its receiver.
	over := func(label string, timeout time.Duration) bool {
		if !physReseedWait(timeout, func() bool { return jobEnded() && !cl.InPhysicalBackup }) {
			s, d := jobState()
			return fail("%s: the run did not end within %s (job state %d, done %d, in physical backup %v)", label, timeout, s, d, cl.InPhysicalBackup)
		}
		return true
	}
	// neverCompleted checks a run that must leave no backup: not completed, not archived, after
	// a grace period in which an archive would have started.
	neverCompleted := func(label string, run *backupmgr.BackupMetadata, w func() watchResult) bool {
		time.Sleep(30 * time.Second)
		res := w()
		if res.early != "" {
			return fail("%s: %s", label, res.early)
		}
		if run.Completed {
			s, _ := jobState()
			return fail("%s: the backup is completed although its job ended in state %d, without \"completed OK!\"", label, s)
		}
		if res.archiveStarted || archivedRun(run) {
			return fail("%s: the backup was archived although it is not completed (snapshot %q)", label, run.ResticSnapshotID)
		}
		if m := cl.BackupMetaMap.Get(run.Id); m != nil && m.Completed {
			return fail("%s: the catalogue lists backup %d as completed", label, run.Id)
		}
		step("%s: PASS: backup %d not completed, not archived", label, run.Id)
		return true
	}

	// 1. normal: completed after the job's done, then archived.
	label := "normal backup"
	run, ok := start(label)
	if !ok {
		return false
	}
	w := watch(run)
	if !over(label, 30*time.Minute) {
		w()
		return false
	}
	if !physReseedWait(15*time.Minute, func() bool { return run.Completed && archivedRun(run) }) {
		w()
		s, _ := jobState()
		return fail("%s: not completed and archived within 15 minutes (completed %v, job state %d, snapshot %q)", label, run.Completed, s, run.ResticSnapshotID)
	}
	if res := w(); res.early != "" {
		return fail("%s: %s", label, res.early)
	}
	step("%s: PASS: backup %d completed after its job's done and archived", label, run.Id)
	if !physReseedWait(15*time.Minute, func() bool { return !cl.IsInBackup() }) {
		return fail("%s: its archive still runs after 15 minutes", label)
	}

	// 2. the tool's session killed while it streams: the job ends without "completed OK!".
	label = "job without completed OK"
	run, ok = start(label)
	if !ok {
		return false
	}
	w = watch(run)
	if !physReseedWait(10*time.Minute, func() bool { return size(run.Dest) > 1<<20 || jobEnded() }) {
		w()
		return fail("%s: nothing streamed to %s within 10 minutes", label, run.Dest)
	}
	if jobEnded() {
		w()
		return fail("%s: the job ended before its session could be killed: the fixture is too small to prove anything", label)
	}
	ownHost := ""
	if err := mdb.QueryRow("SELECT SUBSTRING_INDEX(USER(), '@', -1)").Scan(&ownHost); err != nil {
		w()
		return fail("%s: cannot read replication-manager's own host: %s", label, err)
	}
	local := map[string]bool{"localhost": true, "127.0.0.1": true, "::1": true}
	if ips, err := net.LookupHost(master.Host); err == nil {
		for _, ip := range ips {
			local[ip] = true
		}
	}
	local[ownHost] = false
	killed := 0
	// Killed until the job ends: a tool that reconnects has each new session killed too, its
	// final backup stages fail, it never prints "completed OK!".
	physReseedKill := time.Now().Add(15 * time.Minute)
	for !jobEnded() && time.Now().Before(physReseedKill) {
		pl, _, err := dbhelper.GetProcesslist(master.Conn, master.DBVersion)
		if err == nil {
			for _, p := range pl {
				host := p.Host
				if h, _, err := net.SplitHostPort(host); err == nil {
					host = h
				}
				if !local[host] || p.User == "system user" || p.User == "event_scheduler" || strings.HasPrefix(p.Command, "Binlog Dump") || p.Command == "Daemon" || p.Command == "Killed" {
					continue
				}
				// not this test's own query, nor the jobs script's (its jobs table, its end)
				if info := strings.ToUpper(p.Info.String); p.Info.Valid && (strings.Contains(info, "PROCESSLIST") || strings.Contains(info, "REPLICATION_MANAGER_SCHEMA") || strings.Contains(info, "SQL_LOG_BIN")) {
					continue
				}
				if _, err := dbhelper.KillThread(master.Conn, strconv.FormatUint(p.Id, 10), master.DBVersion); err == nil {
					killed++
				}
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	step("%s: %d sessions of the tool killed; streamed %d bytes", label, killed, size(run.Dest))
	if killed == 0 {
		w()
		return fail("%s: no session of the backup tool found on %s", label, master.URL)
	}
	if !over(label, 15*time.Minute) {
		w()
		return false
	}
	if s, _ := jobState(); s != clusterpkg.JobStateErrorExec {
		w()
		return fail("%s: the job ended in state %d, not in error: its session was not the tool's", label, s)
	}
	if !neverCompleted(label, run, w) {
		return false
	}

	// 3. no sender: the receiver's wait for its sender expires, the file stays empty.
	label = "no sender"
	run, ok = start(label)
	if !ok {
		return false
	}
	w = watch(run)
	port := ""
	if cl.Conf.SchedulerJobsMode == "api" {
		port, _ = master.PhysicalBackupReceiverPort(tool)
	} else if p, ok := jobsRow("port"); ok {
		port = strconv.Itoa(p)
	}
	if port == "" || port == "0" {
		w()
		return fail("%s: no receiver port for the run", label)
	}
	cl.SSTExpireReceiver(port)
	step("%s: the receiver on port %s stopped waiting for its sender", label, port)
	// A minute for the job: in API mode the jobs script finds no receiver to stream to, runs no
	// tool and reports nothing; in SQL mode its tool cannot connect and the job ends in error.
	physReseedWait(time.Minute, func() bool { return jobEnded() })
	if size(run.Dest) > 0 {
		w()
		return fail("%s: the sender connected before the receiver expired (%d bytes): rerun", label, size(run.Dest))
	}
	if !jobEnded() {
		// The run is closed the way the job that could not stream would end it: an error.
		step("%s: no job report after a minute, the run is closed as its job would: error", label)
		master.DelWaitMariabackupCookie()
		master.DelWaitXtrabackupCookie()
		master.JobsUpdateState(tool, "error: no receiver for the stream", clusterpkg.JobStateErrorExec, 1)
	}
	if !over(label, 5*time.Minute) {
		w()
		return false
	}
	if !neverCompleted(label, run, w) {
		return false
	}
	return true
}
