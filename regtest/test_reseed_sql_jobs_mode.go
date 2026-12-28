// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package regtest

import (
	"bufio"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/backupmgr"
)

// testReseedSQLJobsMode (#2398, PR #2704): the normal path of a logical reseed requested for a backup chosen by its ID when the
// jobs table is the scheduler's source of truth (scheduler-jobs-mode sql). The other named reseed tests run in API jobs mode, where the
// request takes no connection of the replica and writes no row: nothing there exercises the publication into the jobs table, the cancel's
// UPDATE of a row or the close of the row at the end of the job.
//
// What it asserts, on the replica's own replication_manager_schema.jobs (read with SQL, not from the task entry):
//
//	P1  the request is published: one open row of the task (done 0, state 0), the replica armed for the task, the task entry stored.
//	C1  the forced cancel (the one of the job-cancel route, by task name): the row is done=1, state=5, result 'cancelled by user'; the
//	    reservation is released.
//	C2  control: a cancel that is not forced, with no open row: the row is unchanged (its UPDATE matched nothing), the replica is not armed.
//	C3  a second request, then the cancel that is not forced (the form of the reseed-cancel route's predicate, done=0 AND state=0): same row
//	    and reservation outcome as C1.
//	E1  a request that runs to its end, with the monitor running: the replica holds the primary's rows, no row of the task is left open,
//	    the latest row is done=1 with the state the task entry ended with.
//
// P1, C1 and C3 are made deterministic by pausing the monitor (monitoring-pause) between the request and the cancel: the tick is what
// launches the job of a published request, so a paused monitor does not start it. The pause is lifted before E1, and in every end of the
// run. Nothing simulates a stalled connection: this is the normal path only; the bound on the wait for a connection is covered by the Go tests.
//
// Preconditions, refused before anything is changed (SKIP or SETUP_INVALID): a declared disposable cluster (eidSkip: MariaDB, master-slave,
// one primary and one replica, mysqldump), no super-read-only (the jobs table could not be written on the replica), a monitoring ticker
// between 1 and 10 s, nobody reseeding, no open row of the task in the replica's jobs table, no schema named reseedtest on either member, a
// primary whose backup folder holds nothing of mysqldump (the product has one artifact path per tool: the run's backup would replace the last
// one and retire its record, and the run cannot tell whose that is, so it refuses and lists it; no consent file or flag exists, see
// reseed_primary_backups.go), and a dump that does not hold replication_manager_schema (a restore would then replace the jobs table and the closing of the row could not be
// told from its replacement; the backup is taken before the jobs mode is switched, so that the run's own ticks cannot put the schema in it).
//
// Settings changed in memory and put back by the run, checked by reading them again: scheduler-jobs-mode, monitoring-scheduler,
// monitoring-pause, and the ones the logical reseed tests share (saveConf). The run creates the schema reseedtest on the primary.
//
// The end of the run never cancels by task name: after a failed attempt, that name need not identify the run's request. It drops the
// schema and removes the attributed local backup only when no request lacks terminal evidence (the successful end of E1 covers its
// own and earlier requests), and three observations show no restore (flags, job records and the replica's processlist). C1/C3's
// cancellations close a row and clear a reservation, but do not prove a restore stopped. Without terminal evidence the fixture stays.
//
// Evidence: log lines named TEST reseed sql jobs mode (EVIDENCE <key> <json> for the rows of the jobs table at each step, RESULT <json>).
// Named-only, not in ALL. Not run by its author: it needs a run on a suitable disposable cluster.
// Run by name: /api/clusters/<cluster>/tests/actions/run/testReseedSQLJobsMode
func (regtest *RegTest) TestReseedSQLJobsMode(cl *cluster.Cluster, conf string, test *cluster.Test) bool {
	if why := sjmSkip(cl); why != "" {
		test.SkipReason = why
		return false
	}
	e := eidNewEdgeRun(cl)
	if e == nil {
		test.SkipReason = "needs a primary and a replica"
		return false
	}
	e.name = "reseed sql jobs mode"
	r := &sjmRun{edgeRun: e, started: time.Now(), task: "reseed" + config.ConstBackupLogicalTypeMysqldump, evidence: map[string]any{}}
	defer r.report()
	return r.run()
}

// sjmSkip is why the test does not apply to the cluster, before anything is looked at on a server.
func sjmSkip(cl *cluster.Cluster) string {
	if why := eidSkip(cl, config.ConstBackupLogicalTypeMysqldump); why != "" {
		return why
	}
	switch {
	case cl.Conf.SuperReadOnly:
		return "super-read-only is on: replication-manager does not write its jobs table on a replica then"
	case cl.Conf.MonitorPause:
		return "the monitor is paused already: the run could not tell its own pause from the operator's"
	case cl.Conf.MonitoringTicker < 1 || cl.Conf.MonitoringTicker > 10:
		return fmt.Sprintf("monitoring-ticker %d s: the run waits two ticks for a paused monitor to be idle, 1 to 10 s are accepted", cl.Conf.MonitoringTicker)
	}
	return ""
}

type sjmRun struct {
	*edgeRun
	started  time.Time
	task     string
	stage    string // PREFLIGHT until the run changed something, EXECUTED after
	setup    []string
	cleanup  []string
	evidence map[string]any

	schema  bool           // the run created the schema reseedtest
	clean   bool           // the primary's backup folder was seen empty of mysqldump before the run's backup (eidRefuseOccupied)
	own     map[int64]bool // the catalogue records of the run's own backup job, attributed to it
	pending string         // the last request with no terminal evidence yet, "" when none: the fixture and the backup stay while set
	paused  bool
}

func (r *sjmRun) note(key string, v any) {
	r.evidence[key] = v
	b, _ := json.Marshal(v)
	r.logf("TEST", "EVIDENCE %s %s", key, b)
}

func (r *sjmRun) invalid(format string, args ...any) bool {
	msg := fmt.Sprintf(format, args...)
	r.setup = append(r.setup, msg)
	r.logf(config.LvlErr, "SETUP_INVALID: %s", msg)
	return false
}

func sjmClass(setup, failures, cleanup []string) string {
	switch {
	case len(setup) > 0:
		return "SETUP_INVALID"
	case len(failures) > 0:
		return "ASSERTION_FAILED"
	case len(cleanup) > 0:
		return "CLEANUP_FAILED"
	}
	return "PASS"
}

func (r *sjmRun) report() {
	out, _ := json.Marshal(map[string]any{
		"class": sjmClass(r.setup, r.failures, r.cleanup), "stage": r.stage, "setup": r.setup, "assertions": r.failures, "cleanup": r.cleanup,
		"seconds": int(time.Since(r.started).Seconds()),
	})
	r.logf("TEST", "RESULT %s", out)
}

// ---- the jobs table, read with SQL

type sjmRow struct {
	ID, Done, State int64
	Result          string
}

// sjmRows converts the rows of "SELECT id, done, state, result" as eidRows returns them.
func sjmRows(rows []map[string]string) []sjmRow {
	var out []sjmRow
	for _, m := range rows {
		var x sjmRow
		fmt.Sscan(m["id"], &x.ID)
		fmt.Sscan(m["done"], &x.Done)
		fmt.Sscan(m["state"], &x.State)
		x.Result = m["result"]
		out = append(out, x)
	}
	return out
}

func sjmOpen(rows []sjmRow) int {
	n := 0
	for _, x := range rows {
		if x.Done == 0 {
			n++
		}
	}
	return n
}

// jobRows reads the rows of the task on the replica, oldest first; none when the table does not exist (error 1146).
func (r *sjmRun) jobRows(step string) ([]sjmRow, error) {
	rows, err := eidRows(r.r, "SELECT id, task, done, state, COALESCE(result,'') AS result FROM replication_manager_schema.jobs WHERE task='"+r.task+"' ORDER BY id")
	if err != nil {
		if strings.Contains(err.Error(), "1146") {
			r.note(step+"_jobs_rows", []sjmRow{})
			return nil, nil
		}
		return nil, err
	}
	out := sjmRows(rows)
	r.note(step+"_jobs_rows", out)
	return out, nil
}

func (r *sjmRun) armedFor() (bool, string) { return r.r.GetReseedingState() }

// dumpHoldsJobsSchema: the logical backup at dest names replication_manager_schema.
func sjmDumpHoldsJobsSchema(dest string) (bool, error) {
	f, err := os.Open(dest)
	if err != nil {
		return false, err
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return false, err
	}
	defer zr.Close()
	return sjmReaderHoldsJobsSchema(bufio.NewReaderSize(zr, 1<<20))
}

func sjmReaderHoldsJobsSchema(rd *bufio.Reader) (bool, error) {
	sc := bufio.NewScanner(rd)
	sc.Buffer(make([]byte, 0, 64*1024), 64<<20)
	for sc.Scan() {
		if strings.Contains(sc.Text(), "replication_manager_schema") {
			return true, nil
		}
	}
	return false, sc.Err()
}

// ---- the run

func (r *sjmRun) run() (ok bool) {
	cl := r.cl
	r.stage = "PREFLIGHT"
	savedMode, savedScheduler, savedPause := cl.Conf.SchedulerJobsMode, cl.Conf.MonitorScheduler, cl.Conf.MonitorPause
	restoreShared := saveConf(cl)
	r.note("settings_before", map[string]any{"scheduler_jobs_mode": savedMode, "monitor_scheduler": savedScheduler, "monitor_pause": savedPause,
		"monitoring_ticker": cl.Conf.MonitoringTicker, "primary": r.m.URL, "replica": r.r.URL})
	defer func() {
		r.endOfRun()
		restoreShared()
		cl.Conf.SchedulerJobsMode, cl.Conf.MonitorScheduler, cl.Conf.MonitorPause = savedMode, savedScheduler, savedPause
		if cl.Conf.SchedulerJobsMode != savedMode || cl.Conf.MonitorScheduler != savedScheduler || cl.Conf.MonitorPause != savedPause {
			r.cleanup = append(r.cleanup, "the settings were not put back")
		}
		if len(r.cleanup) > 0 {
			ok = false // CLEANUP_FAILED is not a pass
		}
	}()

	if !r.preflight() {
		return false
	}
	r.stage = "EXECUTED"
	cl.Conf.SchedulerJobsExecRemote = ""
	cl.Conf.ParseJobsExecOverrides()

	r.createFixture()
	if len(r.failures) > 0 {
		return r.result()
	}
	// the backup is taken before the jobs mode is switched: a tick in the SQL mode creates the jobs schema on every server, and a dump
	// that held it would replace the replica's jobs table at the restore
	// the folder is read once more before the backup: something that appeared since the preflight is not the run's
	if !r.requireEmptyFolder() {
		return false
	}
	meta, made := r.backupOwned("S1 local backup")
	if !made {
		return r.result()
	}
	if len(r.setup) > 0 {
		return false
	}
	if holds, err := sjmDumpHoldsJobsSchema(meta.Dest); err != nil {
		r.invalid("the dump %s could not be read: %v", meta.Dest, err)
		return false
	} else if holds {
		r.invalid("the dump %s holds replication_manager_schema: a restore would replace the jobs table", meta.Dest)
		return false
	}
	if !r.more() {
		return r.result()
	}
	cl.Conf.SchedulerJobsMode, cl.Conf.MonitorScheduler = "sql", true

	r.pause()
	r.publishAndCancel("C1", meta.Id, true)
	if len(r.failures) == 0 {
		r.noMatchControl("C2")
	}
	if len(r.failures) == 0 {
		r.publishAndCancel("C3", meta.Id, false)
	}
	r.unpause()
	if len(r.failures) == 0 {
		r.normalJob("E1", meta.Id)
	}
	return sjmClass(r.setup, r.failures, r.cleanup) == "PASS" && r.result()
}

func (r *sjmRun) preflight() bool {
	if r.r.IsDown() || r.m.IsDown() {
		return r.invalid("the primary or the replica is down")
	}
	if busy, task := r.armedFor(); busy {
		return r.invalid("the replica is reseeding (%s)", task)
	}
	for _, s := range []*cluster.ServerMonitor{r.m, r.r} {
		if n, err := eidRealFixtureOps.count(s); err != nil || n != 0 {
			return r.invalid("the schema reseedtest exists on %s or could not be read (%d, %v): it is not this run's to replace", s.URL, n, err)
		}
	}
	rows, err := r.jobRows("preflight")
	if err != nil {
		return r.invalid("the jobs table of the replica could not be read: %v", err)
	}
	if sjmOpen(rows) != 0 {
		return r.invalid("the replica's jobs table holds an open row of %s: whose it is cannot be told, and the run cancels", r.task)
	}
	return r.requireEmptyFolder()
}

// requireEmptyFolder is the rule of reseed_primary_backups.go for the backup the run takes: it replaces nothing. A folder that holds
// anything of mysqldump, or a live record of it, is refused and listed; no consent file or flag takes its place.
func (r *sjmRun) requireEmptyFolder() bool {
	r.clean = false
	inv, err := eidReplacementInventory(r.m.GetMyBackupDirectory(), config.ConstBackupLogicalTypeMysqldump, r.m.URL, r.cl.GetBackups(), eidEntryFacts)
	if err != nil {
		return r.invalid("the backup folder of the primary cannot be read: %s", err)
	}
	r.note("replacement_inventory", inv)
	if err := eidRefuseOccupied(inv, r.m.GetMyBackupDirectoryPath(), config.ConstBackupLogicalTypeMysqldump); err != nil {
		return r.invalid("%s", err)
	}
	r.clean = true
	return true
}

// backupOwned takes the run's backup of the primary and claims its record only when it is the job's own: the id is not one the catalogue
// held before, and it is the only new logical record of the primary (the rule of eidAttribute).
func (r *sjmRun) backupOwned(name string) (*backupMeta, bool) {
	before := map[int64]bool{}
	for id := range r.cl.GetBackups() {
		before[id] = true
	}
	meta, ok := r.backup(name, false)
	if !ok {
		return nil, false
	}
	var fresh []int64
	for id, m := range r.cl.GetBackups() {
		if !before[id] && m.Source == r.m.URL && m.BackupMethod == backupmgr.BackupMethodLogical && m.Completed && !m.Discovered {
			fresh = append(fresh, id)
		}
	}
	if before[meta.Id] || len(fresh) != 1 || fresh[0] != meta.Id {
		r.invalid("%s: the backup read back is record %d, the catalogue gained %v: the new records are not all the run's, none is claimed", name, meta.Id, fresh)
		return meta, true // the backup exists and its file is read below, but it is not claimed: nothing of it is removed
	}
	if r.own == nil {
		r.own = map[int64]bool{}
	}
	r.own[meta.Id] = true
	return meta, true
}

// pause stops the monitor's tick and waits two ticks, so that a tick that began before is over: the tick is what launches the job.
func (r *sjmRun) pause() {
	r.cl.Conf.MonitorPause = true
	r.paused = true
	time.Sleep(2 * time.Duration(r.cl.Conf.MonitoringTicker) * time.Second)
}

func (r *sjmRun) unpause() {
	r.cl.Conf.MonitorPause = false
	r.paused = false
}

// createFixture creates the run's schema as the explicit-ID test does: it is the run's only when its own CREATE DATABASE succeeded.
func (r *sjmRun) createFixture() {
	created, err := eidSeedFixture(func(q string) error { return eidExec(r.m, q) })
	r.schema = created
	if err != nil {
		r.check("seed", false, err.Error())
	}
}

// publishAndCancel: one request published and not started, then its cancel, forced or not.
func (r *sjmRun) publishAndCancel(name string, id int64, force bool) {
	if busy, task := r.armedFor(); busy {
		r.check(name+" start", false, "the replica is armed for "+task)
		return
	}
	// the values of the requested record, read before the request: empty when the catalogue does not hold it
	wantPath, wantTool := "", ""
	if m := r.cl.GetBackups()[id]; m != nil {
		wantPath, wantTool = m.Dest, m.BackupTool
	}
	r.pending = name
	if err := r.cl.ReseedFromBackupID(r.r, id); err != nil {
		r.check(name+" request", false, err.Error())
		return
	}
	rows, err := r.jobRows(name + "_published")
	busy, task := r.armedFor()
	entry := r.r.JobResults.Get(r.task)
	rowOK := r.check(name+" published row", err == nil && len(rows) >= 1 && sjmOpen(rows) == 1 && rows[len(rows)-1].Done == 0 && rows[len(rows)-1].State == 0,
		fmt.Sprintf("rows %+v err %v: expected one open row (done 0, state 0)", rows, err))
	armedOK := r.check(name+" reservation", busy && task == r.task, fmt.Sprintf("armed %v for %q", busy, task))
	entryMatches, entryWhy := sjmLocalEntry(entry, id, wantPath, wantTool)
	entryOK := r.check(name+" task entry", entryMatches, entryWhy)
	if !rowOK || !armedOK || !entryOK {
		return
	}
	published := rows[len(rows)-1]
	if err := r.r.JobsCancelTasks(force, r.task); err != nil {
		r.check(name+" cancel", false, err.Error())
		return
	}
	after, err := r.jobRows(name + "_cancelled")
	busy, task = r.armedFor()
	last := sjmRow{}
	if len(after) > 0 {
		last = after[len(after)-1]
	}
	r.check(name+" row cancelled", err == nil && last.ID == published.ID && last.Done == 1 && last.State == 5 && last.Result == "cancelled by user",
		fmt.Sprintf("published %+v, after %+v (err %v): expected the same row, done 1, state 5, 'cancelled by user'", published, last, err))
	r.check(name+" reservation released", !busy, fmt.Sprintf("armed for %q", task))
}

// sjmLocalEntry: whether the task entry of a local explicit-ID request carries the path and the tool of the requested record id, and
// why. The local payload names the backup by backup_path and backup_type; it holds no selected_backup_id. A missing entry, a payload
// that cannot be read and a record without both values are refused.
func sjmLocalEntry(entry *config.Task, id int64, wantPath, wantTool string) (bool, string) {
	want := fmt.Sprintf("want backup_path %q backup_type %q of backup %d", wantPath, wantTool, id)
	if entry == nil {
		return false, "no task entry, " + want
	}
	keys := eidPayloadKeys(entry.Payload)
	if len(keys) == 0 {
		return false, "the payload cannot be read or names no backup, " + want
	}
	path, tool := keys["backup_path"], keys["backup_type"]
	return wantPath != "" && wantTool != "" && path == wantPath && tool == wantTool,
		fmt.Sprintf("backup_path %q backup_type %q, %s", path, tool, want)
}

// noMatchControl: the cancel that is not forced, with no open row: its UPDATE matches nothing, the row stays as the cancel left it.
func (r *sjmRun) noMatchControl(name string) {
	before, err := r.jobRows(name + "_before")
	if busy, task := r.armedFor(); err != nil || len(before) == 0 || sjmOpen(before) != 0 || busy {
		r.check(name+" start", false, fmt.Sprintf("rows %+v err %v armed %v for %q", before, err, busy, task))
		return
	}
	if err := r.r.JobsCancelTasks(false, r.task); err != nil {
		r.check(name+" cancel", false, err.Error())
		return
	}
	after, err := r.jobRows(name + "_after")
	busy, task := r.armedFor()
	r.check(name+" nothing matched", err == nil && fmt.Sprint(before) == fmt.Sprint(after) && !busy,
		fmt.Sprintf("before %+v after %+v armed %v for %q (err %v): the cancel that is not forced must leave a closed row alone", before, after, busy, task, err))
}

// normalJob: a request that runs to its end with the monitor running.
func (r *sjmRun) normalJob(name string, id int64) {
	r.pending = name
	if err := r.reseedWith(config.ConstBackupLogicalTypeMysqldump, func() error { return r.cl.ReseedFromBackupID(r.r, id) }); err != nil {
		r.check(name+" job", false, err.Error())
		return
	}
	// the job's own end. It also ends the earlier requests of the run: the product dispatches one logical reseed of a server at a
	// time, so this job could not run while one of theirs still did
	r.pending = ""
	if !r.checkReplica(name+" replica", r.r.HasGTIDReplication()) {
		return
	}
	rows, err := r.jobRows(name + "_ended")
	entry := r.r.JobResults.Get(r.task)
	last := sjmRow{}
	if len(rows) > 0 {
		last = rows[len(rows)-1]
	}
	if err == nil && len(rows) == 0 {
		r.check(name+" row closed", false, "no row of the task and no jobs table after the restore: the close cannot be observed (not a verdict on it); the restore replaced the replica's schemas")
		return
	}
	r.check(name+" row closed", err == nil && len(rows) > 0 && sjmOpen(rows) == 0 && last.Done == 1 && entry != nil && last.State == int64(entry.State),
		fmt.Sprintf("rows %+v entry %+v (err %v): expected no open row and the last row done with the entry's state", rows, entry, err))
	busy, task := r.armedFor()
	r.check(name+" reservation released", !busy, fmt.Sprintf("armed for %q", task))
}

// endOfRun never mutates a reservation: the test has no way to cancel by request identity after an inconclusive attempt.
// The owned schema and backup stay when a restore is not shown to be over.
func (r *sjmRun) endOfRun() {
	if !r.schema && len(r.own) == 0 && r.pending == "" {
		return // a preflight refusal, or a failed creation that claimed nothing
	}
	if why := r.restoreShownEnded(); why != "" {
		r.cleanup = append(r.cleanup, "the schema reseedtest and the run's backup were kept, as evidence: "+why)
		r.note("cleanup_kept", why)
		return
	}
	if r.schema {
		r.dropOwnSchema(r.waitCaughtUp(), eidRealFixtureOps)
	}
	r.removeOwnBackup()
}

// dropOwnSchema drops the run's schema and reports, with the explicit-ID test's step and report, anything not shown gone from
// both members. lag is why the replica is not caught up, "" when it is.
func (r *sjmRun) dropOwnSchema(lag string, ops eidFixtureOps) {
	end := (&eidRun{edgeRun: r.edgeRun}).dropFixture(true, "", lag, ops)
	cleanup, topology := eidFixtureLeftover(end, r.m.URL, r.r.URL)
	r.cleanup = append(append(r.cleanup, cleanup...), topology...)
}

// restoreShownEnded is "" when every request of the run has terminal evidence and no restore is shown on any member three looks in a row,
// else why. The looks supplement that evidence, they do not replace it. Each look is the two the
// repository already has: the flags and the job records of every member (restoreActiveIn) and the replica's sessions for a statement of a
// restore (restoreInFlight, as the reseed coverage tests use it to establish the end of a job). A failed run that never started a restore, or
// a restore that ended, passes; a restore that is still running, a request still armed, a member or a processlist that cannot be read does not.
func (r *sjmRun) restoreShownEnded() string {
	if r.pending != "" {
		return "the request " + r.pending + " has no terminal evidence that its restore ended or never started (a cancelled row, idle flags and processlist samples are not one)"
	}
	return sjmShownEnded(func() string {
		if active, unreadable := restoreActiveIn(r.cl); active != "" || unreadable != "" {
			return active + unreadable
		}
		live, err := (&reseedCoverageRun{}).restoreInFlight(r.r)
		switch {
		case err != nil:
			return "the processlist of " + r.r.URL + " cannot be read: " + err.Error()
		case len(live) > 0:
			return fmt.Sprintf("%d session(s) running a restore statement on %s", len(live), r.r.URL)
		}
		return ""
	}, 3, 2*time.Minute, time.Second)
}

// sjmShownEnded repeats look until it answers "" need times in a row, for window at most; a dirty answer starts the count again. The answer is
// "" when it did, else the last reason (or that it was never clear often enough).
func sjmShownEnded(look func() string, need int, window, step time.Duration) string {
	clear, last := 0, ""
	for start := time.Now(); ; time.Sleep(step) {
		if last = look(); last == "" {
			clear++
		} else {
			clear = 0
		}
		if clear >= need {
			return ""
		}
		if time.Since(start) >= window {
			break
		}
	}
	if last == "" {
		last = fmt.Sprintf("not clear %d times in a row within %s", need, window)
	}
	return "a restore is not shown to have ended: " + last
}

// removeOwnBackup removes the backup the run took (eidRemoveOwned: its record and the artifact it names, nothing else), when the run
// started from an empty folder. endOfRun calls it only once restoreShownEnded is clear; while a backup runs, the artifact is kept.
func (r *sjmRun) removeOwnBackup() {
	if len(r.own) == 0 {
		return
	}
	if r.cl.IsInBackup() {
		r.cleanup = append(r.cleanup, "the run's own backup was kept: a backup of the cluster is running and could be the run's")
		return
	}
	res := eidRemoveOwned(r.clean, r.own, r.m.URL, eidOwnedOps{
		catalogue: r.cl.GetBackups,
		inventory: func() ([]eidReplaced, error) {
			return eidReplacementInventory(r.m.GetMyBackupDirectory(), config.ConstBackupLogicalTypeMysqldump, r.m.URL, r.cl.GetBackups(), eidEntryFacts)
		},
		remove: func(id int64) error {
			_, err := r.cl.DeleteBackupByID(id)
			return err
		},
		busy: func(err error) bool {
			return errors.Is(err, cluster.ErrBackupVerificationRunning) || errors.Is(err, cluster.ErrBackupInProgress) || errors.Is(err, cluster.ErrBackupDiscoveryRunning)
		},
		wait: time.Minute, step: 2 * time.Second,
	})
	r.note("own_backups_removed", res)
	r.cleanup = append(r.cleanup, eidOwnedCleanup(res)...)
}
