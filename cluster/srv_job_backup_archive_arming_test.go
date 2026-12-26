// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/signal18/replication-manager/utils/backupmgr"
	"github.com/signal18/replication-manager/utils/s18log"
	"github.com/signal18/replication-manager/utils/state"
)

// A request for an archived backup by id reserves the replica's reseed task (TrySetInReseedBackup) before
// it stores the payload of its job (JobInsertTaskWithPayload). These tests pause the request between the
// two with the seam reseedArmedHook, run the monitor's dispatch while it is paused, release it and read
// what happened.
//
// What the seam forces: the pause itself, at that point. What it does not prove: that a monitor tick is
// ever scheduled there. The tests say, for each scenario, how its previous state came about:
//   - natural: the state the code itself leaves (a job that ended);
//   - orphan: the state the code leaves when a reseed is cancelled while its server is down
//     (JobsCancelTasks, the real function, called on a down replica);
//   - forced: the dispatcher is called although nothing opened its trigger. Synthetic: it shows what the
//     dispatcher would do, not that anything calls it.
//
// The dispatch is the monitor's: the server's JobsCheckRunning (which opens WARN0075 for a task entry
// that is not done) and then the loop of StateProcessing over the open states (launchLogicalReseed).

const arLocalName = "local-latest.sql.gz"

type arFixture struct {
	t             *testing.T
	fx            *stageFixture
	local         *backupmgr.BackupMetadata
	seen          *seenStatements
	log           func() string
	task          string
	ran           string // the probe of a backup-load-script ("" none)
	sawWarn       bool   // WARN0075 was open at the paused tick
	logFrom       int    // the log is read from here (the pause)
	resultFrom    string // the result text of the task entry when the window began
	scriptAtPause bool   // install the probe script while the request is paused: a reload in the interval
}

func arLog(cl *Cluster) func() string {
	tl := s18log.NewTermLog(1024)
	cl.tlog = &tl
	cl.Conf.Verbose = true
	return func() string {
		tl.L.Lock()
		defer tl.L.Unlock()
		return strings.Join(tl.Buffer, "\n")
	}
}

// arNew: backup 100 kept only in snapshot snapOld of the archive (the one the request asks for), another
// archived backup (999), and a later local backup (200) of the primary. API jobs mode.
func arNew(t *testing.T, script bool) *arFixture {
	t.Helper()
	fx := newStageFixture(t)
	fx.cluster.Conf.SuperReadOnly = false
	a := fx.addArchived(100, "mysqldump", "mysqldump.sql.gz", "snapOld", fx.singleDump(dumpText(stageFile, stagePos, stageGtid, true)), stageFile, stagePos, stageGtid)
	gateDecoy(fx)
	local := addLogicalBackup(t, fx.primary, 200, a.cat.EndTime.AddDate(0, 0, 1), "0-1-690")
	moved := filepath.Join(fx.dir, arLocalName)
	if err := os.Rename(local.Dest, moved); err != nil {
		t.Fatal(err)
	}
	local.Dest = moved
	// the state machines StateProcessing reads besides the cluster's own
	for _, sm := range []**state.StateMachine{&fx.cluster.SecurityStateMachine, &fx.cluster.WorkloadStateMachine, &fx.cluster.SchemaStateMachine, &fx.cluster.ConfigStateMachine} {
		if *sm == nil {
			*sm = &state.StateMachine{}
			(*sm).Init()
		}
	}
	fx.cluster.Conf.SchedulerJobsMode = "api"
	fx.cluster.Conf.MonitorScheduler = true
	seen, _ := recordStatements(t, fx.cluster, fx.replica)
	r := &arFixture{t: t, fx: fx, local: local, seen: seen, log: arLog(fx.cluster), task: "reseedmysqldump"}
	r.scriptAtPause = script // a backup-load-script appears once the request has passed its own check (see pausedRequest)
	return r
}

// tick is one monitor tick as far as the reseed is concerned: the server's job check opens the warnings of
// the tasks that wait, StateProcessing's loop launches the logical reseed of every open WARN0075, the
// state machine rolls over.
func (r *arFixture) tick() {
	r.t.Helper()
	cl := r.fx.cluster
	if err := r.fx.replica.JobsCheckRunning(); err != nil {
		r.t.Fatal(err)
	}
	for _, s := range cl.StateMachine.GetOpenStates() {
		if s.ErrKey == "WARN0075" {
			if srv := cl.GetServerFromURL(s.ServerUrl); srv != nil {
				cl.launchLogicalReseed(srv)
			}
		}
	}
	cl.tickWG.Wait()
	cl.StateMachine.ClearState()
}

func (r *arFixture) warn0075() bool {
	for _, s := range r.fx.cluster.StateMachine.GetOpenStates() {
		if s.ErrKey == "WARN0075" {
			return true
		}
	}
	return false
}

func (r *arFixture) verbsFrom(start int) []string {
	var out []string
	for _, q := range r.seen.all()[start:] {
		f := strings.Fields(q)
		if len(f) > 2 {
			f = f[:2]
		}
		out = append(out, strings.Join(f, " "))
	}
	return out
}

func (r *arFixture) scriptRan() bool {
	if r.ran == "" {
		return false
	}
	_, err := os.Stat(r.ran)
	return err == nil
}

// entry describes the task entry the dispatcher reads: none, or its state and what its payload selects.
func (r *arFixture) entry() string {
	e := r.fx.replica.JobResults.Get(r.task)
	if e == nil {
		return "no-entry"
	}
	kind := "empty-payload"
	if e.Payload != "" {
		m := map[string]string{}
		if json.Unmarshal([]byte(e.Payload), &m) != nil {
			kind = "unreadable-payload"
		} else if m[reseedStagedBackupID] != "" {
			kind = "staged-id-" + m[reseedStagedBackupID]
		} else if p := m["backup_path"]; p != "" {
			kind = "path=" + filepath.Base(p)
		} else {
			kind = "payload-without-path"
		}
	}
	return "state=" + itoa64(int64(e.State)) + ",done=" + itoa64(int64(e.Done)) + "," + kind
}

func itoa64(n int64) string { b, _ := json.Marshal(n); return string(b) }

// prior state builders

// priorLocalRequestCancelledWhileDown: a request for the local backup 200 armed its (unstaged) job and the
// reseed was cancelled while the replica was down. JobsCancelTasks releases the armed state of a down
// replica and leaves the task entry as it was: not done, waiting.
func (r *arFixture) priorLocalRequestCancelledWhileDown() {
	r.t.Helper()
	fx := r.fx
	if err := fx.cluster.ReseedFromBackupID(fx.replica, 200); err != nil {
		r.t.Fatalf("the earlier request for the local backup is refused: %v", err)
	}
	if !fx.replica.HasReseedingState(r.task) {
		r.t.Fatal("the earlier request did not arm the job")
	}
	state := fx.replica.State
	fx.replica.State = stateFailed // the replica is down
	if err := fx.replica.JobsCancelTasks(true, r.task); err != nil {
		r.t.Fatalf("cancel: %v", err)
	}
	fx.replica.State = state
	if fx.replica.HasAnyReseedingState() {
		r.t.Fatal("the cancel left the replica armed")
	}
	if e := fx.replica.JobResults.Get(r.task); e == nil || e.Done != 0 || e.State != JobStateAvailable {
		r.t.Fatalf("the entry is not left waiting by the cancel: %+v", e)
	}
}

// priorJobEnded: a request for the local backup 200 and its job, run to its end (the restore fails at the
// mocked connection, as in the other tests): the entry is done, the replica is released.
func (r *arFixture) priorJobEnded() {
	r.t.Helper()
	fx := r.fx
	if err := fx.cluster.ReseedFromBackupID(fx.replica, 200); err != nil {
		r.t.Fatalf("the earlier request for the local backup is refused: %v", err)
	}
	r.tick()
	if e := fx.replica.JobResults.Get(r.task); e == nil || e.Done != 1 {
		r.t.Fatalf("the earlier job did not end: %+v", e)
	}
	if fx.replica.HasAnyReseedingState() {
		r.t.Fatal("the replica is still armed after the earlier job")
	}
}

type arResult struct {
	Paused            string   // what the dispatcher could read while the request was paused
	WarnWhilePaused   bool     // WARN0075 open when the paused tick ran
	VerbsWhilePaused  []string // statements sent to the replica while the request was paused
	ScriptWhilePaused bool
	JobPaused         string // the entry the dispatcher left while the request was paused: state, done and the start of its result
	ChosePaused       string // the backup the paused job restored: "-" none, staged-copy, script, payload-path:<file>
	ArmedAfterPause   bool   // armed after the paused tick, request still paused
	ReqErr            string
	After             string // the entry after the request returned
	ArmedAfter        bool
	StageDirs         int
	Fetched           int
	Log               string
}

// pausedRequest runs the request for backup 100, pauses it at the seam, runs mid, releases it.
func (r *arFixture) pausedRequest(mid func()) arResult {
	r.t.Helper()
	fx := r.fx
	started, release := make(chan struct{}), make(chan struct{})
	old := reseedArmedHook
	reseedArmedHook = func(s *ServerMonitor, task string) {
		if s == fx.replica && task == r.task {
			close(started)
			<-release
		}
	}
	r.t.Cleanup(func() { reseedArmedHook = old })
	fetches0 := len(fx.archive.restored)
	r.seen, _ = recordStatements(r.t, fx.cluster, fx.replica) // a recorder of its own: an earlier job used up the first one's expectations
	done := make(chan error, 1)
	go func() { done <- fx.cluster.ReseedFromBackupID(fx.replica, 100) }()
	select {
	case <-started:
	case err := <-done:
		r.t.Fatalf("the request ended before the seam: %v", err)
	case <-time.After(30 * time.Second):
		r.t.Fatal("the request did not reach the seam")
	}
	if !fx.replica.HasReseedingState(r.task) {
		r.t.Fatal("at the seam the task is not reserved")
	}
	var res arResult
	r.logFrom = len(r.log())
	r.resultFrom = r.entryResult()
	start := len(r.seen.all())
	res.Paused = r.entry()
	if r.scriptAtPause {
		// the request refuses a staged backup when a script is set (checked before the reservation): a script
		// that appears after that check, as a configuration reload would, is set here
		r.ran = loadScriptProbe(r.t, fx.cluster)
	}
	mid()
	res.WarnWhilePaused = r.sawWarn
	res.VerbsWhilePaused = r.verbsFrom(start)
	res.ScriptWhilePaused = r.scriptRan()
	res.ChosePaused = r.chosen()
	res.JobPaused = r.jobResult()
	res.ArmedAfterPause = fx.replica.HasAnyReseedingState()
	close(release)
	select {
	case err := <-done:
		if err != nil {
			res.ReqErr = err.Error()
		}
	case <-time.After(30 * time.Second):
		r.t.Fatal("the released request did not return")
	}
	res.After = r.entry()
	res.ArmedAfter = fx.replica.HasAnyReseedingState()
	res.StageDirs = len(stagedWorkDirs(r.t, fx.dir))
	res.Fetched = len(fx.archive.restored) - fetches0
	res.Log = r.log()
	return res
}

func (r *arFixture) entryResult() string {
	if e := r.fx.replica.JobResults.Get(r.task); e != nil {
		return e.Result
	}
	return ""
}

// jobResult: state, done and the start of the result of the task entry (paths shortened to their base name).
func (r *arFixture) jobResult() string {
	e := r.fx.replica.JobResults.Get(r.task)
	if e == nil {
		return "no-entry"
	}
	res := e.Result
	for _, f := range strings.Fields(res) {
		if strings.HasPrefix(f, "/") {
			res = strings.ReplaceAll(res, f, filepath.Base(f))
		}
	}
	if len(res) > 90 {
		res = res[:90]
	}
	return "state=" + itoa64(int64(e.State)) + ",done=" + itoa64(int64(e.Done)) + ",result=" + strings.TrimSpace(res)
}

// chosen reads which backup a job took from the log: the staged copy, the payload's path, the script, or none.
func (r *arFixture) chosen() string {
	l := r.log()
	if r.logFrom <= len(l) {
		l = l[r.logFrom:]
	}
	if i := strings.Index(l, "Using payload backup path "); i >= 0 {
		return "payload-path:" + filepath.Base(strings.Fields(l[i+len("Using payload backup path "):])[0])
	}
	if e := r.fx.replica.JobResults.Get(r.task); e != nil {
		// a job that refuses the artifact it was given before it logs it still names it in its result
		if i := strings.Index(e.Result, "restore artifact "); i >= 0 && e.Result != r.resultFrom {
			if f := strings.Fields(e.Result[i+len("restore artifact "):]); len(f) > 0 {
				return "artifact:" + filepath.Base(f[0])
			}
		}
	}
	switch {
	case strings.Contains(l, "Using staged copy"):
		return "staged-copy"
	case r.scriptRan():
		return "script"
	}
	return "-"
}

func (r *arFixture) record(label string, res arResult) {
	r.t.Helper()
	r.t.Logf("SCENARIO %-58s script=%-5v | paused: entry=[%s] warn0075=%-5v statements=%v scriptRan=%-5v chose=%s job=[%s] armed=%-5v | released: request=%q entry=[%s] armed=%-5v stagingDirs=%d fetched=%d",
		label, r.ran != "", res.Paused, res.WarnWhilePaused, res.VerbsWhilePaused, res.ScriptWhilePaused, res.ChosePaused, res.JobPaused, res.ArmedAfterPause, strings.TrimSpace(res.ReqErr), res.After, res.ArmedAfter, res.StageDirs, res.Fetched)
}

// ---- the tests

// control: nothing in between. The request is released at once, the next tick dispatches the job it armed
// and the job restores the staged copy of backup 100.
func TestArming_ControlNoDispatchInTheInterval(t *testing.T) {
	r := arNew(t, false)
	res := r.pausedRequest(func() {})
	r.record("control: no tick while paused", res)
	if res.ReqErr != "" || !res.ArmedAfter || !strings.HasPrefix(res.After, "state=0,done=0,staged-id-100") {
		t.Fatalf("the request did not arm its job: %+v", res)
	}
	start := len(r.seen.all())
	r.tick()
	if len(r.verbsFrom(start)) == 0 || !strings.Contains(r.log(), "Using staged copy") {
		t.Errorf("the job did not restore the staged copy: %v", r.verbsFrom(start))
	}
}

// natural: the previous job ended (done). Its entry is not waiting, so the job check opens no WARN0075 and
// nothing is dispatched while the request is paused.
func TestArming_PreviousJobEnded_NothingIsDispatchedWhilePaused(t *testing.T) {
	for _, script := range []bool{false, true} {
		r := arNew(t, script)
		r.priorJobEnded()
		res := r.pausedRequest(func() { r.sawWarn = r.tickReports() })
		r.record("natural: previous job ended, real tick while paused", res)
		r.mustNotHaveDispatched(res)
		if res.ReqErr != "" || !res.ArmedAfter || !strings.HasPrefix(res.After, "state=0,done=0,staged-id-100") {
			t.Errorf("the request did not arm its job after the release: %+v", res)
		}
	}
}

// natural: no previous entry at all.
func TestArming_NoPreviousEntry_NothingIsDispatchedWhilePaused(t *testing.T) {
	r := arNew(t, true)
	res := r.pausedRequest(func() { r.sawWarn = r.tickReports() })
	r.record("natural: no previous entry, real tick while paused", res)
	r.mustNotHaveDispatched(res)
}

// orphan: an earlier request was cancelled while its replica was down: the entry stays waiting, the replica
// is released. While the next request is paused (task reserved, payload not yet stored), the job check
// opens WARN0075 from that entry and the dispatcher launches the job on the entry's old payload.
func TestArming_OrphanEntryFromACancelWhileDown_NothingIsDispatchedWhilePaused(t *testing.T) {
	for _, script := range []bool{false, true} {
		r := arNew(t, script)
		r.priorLocalRequestCancelledWhileDown()
		res := r.pausedRequest(func() { r.sawWarn = r.tickReports() })
		r.record("orphan: earlier request cancelled while down, real tick while paused", res)
		r.mustNotHaveDispatched(res)
	}
}

// forced (synthetic): the dispatcher is called while the request is paused although no trigger opened it.
func TestArming_ForcedDispatch_NothingIsDispatchedWhilePaused(t *testing.T) {
	cases := []struct {
		name  string
		prior func(r *arFixture)
	}{
		{"forced dispatch, no previous entry", func(r *arFixture) {}},
		{"forced dispatch, previous job ended", func(r *arFixture) { r.priorJobEnded() }},
		{"forced dispatch, orphan entry", func(r *arFixture) { r.priorLocalRequestCancelledWhileDown() }},
	}
	for _, c := range cases {
		for _, script := range []bool{false, true} {
			r := arNew(t, script)
			c.prior(r)
			res := r.pausedRequest(func() {
				r.fx.cluster.launchLogicalReseed(r.fx.replica)
				r.fx.cluster.tickWG.Wait()
			})
			r.record("SYNTHETIC "+c.name, res)
			r.mustNotHaveDispatched(res)
		}
	}
}

func (r *arFixture) tickReports() bool {
	r.t.Helper()
	cl := r.fx.cluster
	if err := r.fx.replica.JobsCheckRunning(); err != nil {
		r.t.Fatal(err)
	}
	warn := r.warn0075()
	cl.StateProcessing() // the monitor's own: it launches the logical reseed of every open WARN0075
	cl.tickWG.Wait()
	cl.StateMachine.ClearState()
	return warn
}

// mustNotHaveDispatched: while the request prepares its job, no job ran on the replica and the reservation held.
func (r *arFixture) mustNotHaveDispatched(res arResult) {
	r.t.Helper()
	if len(res.VerbsWhilePaused) != 0 || res.ScriptWhilePaused || res.ChosePaused != "-" {
		r.t.Errorf("a job ran while the request was preparing its own: statements=%v script=%v chose=%s", res.VerbsWhilePaused, res.ScriptWhilePaused, res.ChosePaused)
	}
	if !res.ArmedAfterPause {
		r.t.Error("the replica's reservation was released by a job while the request was preparing")
	}
	r.mustBeConsistent(res)
}

// mustBeConsistent: the request ends either with its own job armed (success: the entry selects backup 100,
// the replica is armed) or refused and released (an error, the replica not armed, no staged copy left). A
// success while the replica is not armed, or an armed replica after an error, is the inconsistency.
func (r *arFixture) mustBeConsistent(res arResult) {
	r.t.Helper()
	switch {
	case res.ReqErr == "" && (!res.ArmedAfter || !strings.HasPrefix(res.After, "state=0,done=0,staged-id-100")):
		r.t.Errorf("the request reports success but its job is not armed: entry=[%s] armed=%v stagingDirs=%d", res.After, res.ArmedAfter, res.StageDirs)
	case res.ReqErr != "" && (res.ArmedAfter || res.StageDirs != 0):
		r.t.Errorf("the request refused (%q) but left the replica armed=%v or a staged copy (%d)", res.ReqErr, res.ArmedAfter, res.StageDirs)
	}
}

// ---- the publication gate (the correction): its lifecycle

func TestPublicationGate_Flag(t *testing.T) {
	r := arNew(t, false)
	s := r.fx.replica
	if ok, _ := s.TrySetInReseedBackup(r.task); !ok || s.reseedIsPublishing() {
		t.Fatal("the plain reservation must not set the gate")
	}
	s.SetInReseedBackup("")
	if ok, _ := s.TrySetInReseedBackupPublishing(r.task); !ok || !s.reseedIsPublishing() {
		t.Fatal("the publishing reservation must set the gate with the reservation")
	}
	if ok, _ := s.TrySetInReseedBackupPublishing(r.task); ok {
		t.Fatal("a second reservation must be refused")
	}
	if !s.reseedIsPublishing() {
		t.Fatal("a refused reservation must leave the gate of the first one")
	}
	s.endReseedPublishing()
	if s.reseedIsPublishing() || !s.HasReseedingState(r.task) {
		t.Fatal("the end of the publication releases the gate, not the reservation")
	}
	s.SetInReseedBackup("")
	s.TrySetInReseedBackupPublishing(r.task)
	s.SetInReseedBackup("") // a cancel, a failed job
	if s.reseedIsPublishing() {
		t.Fatal("releasing the reservation must release the gate")
	}
	s.TrySetInReseedBackupPublishing(r.task)
	s.SetInReseedBackup("reseedmydumper") // armed for another task
	if s.reseedIsPublishing() {
		t.Fatal("another arming must not inherit the gate")
	}
}

// a second request that loses the reservation neither opens the gate of the first nor stops it.
func TestPublicationGate_ARefusedSecondRequestLeavesTheFirstGate(t *testing.T) {
	r := arNew(t, false)
	res := r.pausedRequest(func() {
		err := r.fx.cluster.ReseedFromBackupID(r.fx.replica, 100)
		if err == nil {
			t.Error("a second request must be refused while the first one prepares its job")
		}
		if !r.fx.replica.reseedIsPublishing() {
			t.Error("the refused second request ended the gate of the first one")
		}
		r.fx.cluster.launchLogicalReseed(r.fx.replica) // synthetic
		r.fx.cluster.tickWG.Wait()
	})
	r.record("a second request meets the first one's gate", res)
	r.mustNotHaveDispatched(res)
}

// the request fails after the reservation (the entry is in progress): the gate does not outlive it.
func TestPublicationGate_AFailedRequestReleasesTheGate(t *testing.T) {
	r := arNew(t, false)
	r.priorLocalRequestCancelledWhileDown()
	res := r.pausedRequest(func() {})
	if res.ReqErr == "" {
		t.Fatalf("the orphan entry must refuse the request: %+v", res)
	}
	if r.fx.replica.reseedIsPublishing() || r.fx.replica.HasAnyReseedingState() {
		t.Fatal("a failed request left the gate or the reservation")
	}
}

// the job of the published request is dispatched at the next tick (the gate delays, it does not drop).
func TestPublicationGate_TheNextTickDispatchesThePublishedJob(t *testing.T) {
	r := arNew(t, false)
	res := r.pausedRequest(func() { r.sawWarn = r.tickReports() }) // a tick inside the window: deferred or no trigger
	r.mustNotHaveDispatched(res)
	if res.ReqErr != "" {
		t.Fatalf("request: %q", res.ReqErr)
	}
	start := len(r.seen.all())
	r.logFrom = len(r.log())
	r.tick()
	if len(r.verbsFrom(start)) == 0 || r.chosen() != "staged-copy" {
		t.Errorf("the published job was not dispatched on the staged copy: statements=%v chose=%s", r.verbsFrom(start), r.chosen())
	}
}

// ---- SQL jobs mode, as far as the fixture allows: the dispatcher reads the task cache only, so the interval is
// exercised with the cache (an entry left by an API-mode request, the jobs mode switched to sql) and a WARN0075
// set by hand (JobsCheckRunning reads the jobs table there, not mocked). What is NOT exercised: the table, the
// request's own SQL insert (it fails at the mocked connection after the release: not a result), JobsUpdateEntries.
func TestArming_SQLModeCacheOnly_Synthetic(t *testing.T) {
	r := arNew(t, false)
	r.priorLocalRequestCancelledWhileDown()
	r.fx.cluster.Conf.SchedulerJobsMode = "sql"
	res := r.pausedRequest(func() {
		r.fx.cluster.SetState("WARN0075", state.State{ErrType: "WARNING", ErrDesc: "synthetic: the SQL job check is not mocked", ErrFrom: "JOB", ServerUrl: r.fx.replica.URL})
		r.fx.cluster.StateProcessing()
		r.fx.cluster.tickWG.Wait()
		r.fx.cluster.StateMachine.ClearState()
	})
	r.record("SQL-cache-only SYNTHETIC trigger: orphan entry, WARN0075 set by hand", res)
	if len(res.VerbsWhilePaused) != 0 || res.ScriptWhilePaused || res.ChosePaused != "-" {
		t.Errorf("a job ran while the request was preparing its own: statements=%v script=%v chose=%s", res.VerbsWhilePaused, res.ScriptWhilePaused, res.ChosePaused)
	}
	t.Logf("SQL mode after the release (not a result: the table is not mocked): request=%q", res.ReqErr)
}
