// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"strings"
	"sync"
	"testing"
	"time"
)

// The publication gate of launchLogicalReseed is a look at the replica, and the job that is launched reads its
// task entry later, in another goroutine. A cancel of the reservation and a request for an archived backup that
// reserves the same task name can both come in between: the job then finds the replica armed for its task name,
// as it expects, and the entry it reads is the one of the earlier request. These tests pause the dispatcher
// between its look at the gate and the claim of the dispatch (reseedDispatchHook), do that cancel and that
// request (paused by reseedArmedHook, reserved and not yet published, or run to its end), and release the
// dispatcher. Real code throughout: the dispatcher, JobsCancelTasks, the request, the job; the replica's SQL is
// recorded.
//
// The barriers are channels: the order of the events is the one stated, not a timing.

// pauseDispatcherAfterTheGate starts the dispatcher (launchLogicalReseed, as a tick calls it) and returns
// when it has read the armed task and passed the gate. resume lets it go on; finished is closed when its
// call has returned.
func (r *arFixture) pauseDispatcherAfterTheGate() (resume func(), finished <-chan struct{}) {
	r.t.Helper()
	fx := r.fx
	passed, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var once sync.Once
	old := reseedDispatchHook
	reseedDispatchHook = func(s *ServerMonitor, task string) {
		if s != fx.replica || task != r.task {
			return
		}
		first := false
		once.Do(func() { first = true })
		if first {
			close(passed)
			<-release
		}
	}
	r.t.Cleanup(func() { reseedDispatchHook = old })
	go func() {
		defer close(done)
		fx.cluster.launchLogicalReseed(fx.replica)
	}()
	select {
	case <-passed:
	case <-time.After(30 * time.Second):
		r.t.Fatal("the dispatcher did not reach the gate")
	}
	var resumeOnce sync.Once
	return func() { resumeOnce.Do(func() { close(release) }) }, done
}

// cancelEarlierRequest cancels the reseed of the earlier request while its replica is up and the scheduler
// is off: JobsCancelTasks (the real function) ends the task entry (done, cancelled by user) and releases the
// armed state. The old reservation is gone and the entry is no longer waiting, so a request can publish its own.
func (r *arFixture) cancelEarlierRequest() {
	r.t.Helper()
	fx := r.fx
	// the replica has no connection for the call: JobsCancelTasks ends the entry and releases the armed state
	// before it reaches the jobs table, and returns at the missing connection (the mock refuses its SQL)
	conn := fx.replica.Conn
	fx.replica.Conn = nil
	fx.cluster.Conf.MonitorScheduler = false
	err := fx.replica.JobsCancelTasks(true, r.task)
	fx.cluster.Conf.MonitorScheduler = true
	fx.replica.Conn = conn
	if err != nil {
		r.t.Fatalf("cancel: %v", err)
	}
	if fx.replica.HasAnyReseedingState() {
		r.t.Fatal("the cancel left the replica armed")
	}
	if e := fx.replica.JobResults.Get(r.task); e == nil || e.Done != 1 {
		r.t.Fatalf("the cancel did not end the entry of the earlier request: %+v", e)
	}
}

func (r *arFixture) waitFinished(finished <-chan struct{}) {
	r.t.Helper()
	select {
	case <-finished:
	case <-time.After(30 * time.Second):
		r.t.Fatal("the dispatcher did not return")
	}
	r.fx.cluster.tickWG.Wait() // the job it launched, if any
}

// An older dispatcher passed the gate for the reservation of an earlier request (backup 200, a local one). The
// reservation is cancelled; a request for the archived backup 100 reserves the same task and has not stored its
// job. The dispatcher goes on: it must not read the entry of the earlier request, send a statement to the
// replica, or release the reservation of the request. The request then stores its job, and the next tick runs
// the staged copy of backup 100.
func TestDispatchBarrier_DispatcherPassedTheGate_CancelThenArchivedRequest_OldJobDoesNotRun(t *testing.T) {
	r := arNew(t, false)
	fx := r.fx
	if err := fx.cluster.ReseedFromBackupID(fx.replica, 200); err != nil {
		t.Fatalf("the earlier request for the local backup is refused: %v", err)
	}
	if e := r.entry(); !strings.HasPrefix(e, "state=0,done=0,path=") {
		t.Fatalf("the earlier request did not store its job: %s", e)
	}
	resume, finished := r.pauseDispatcherAfterTheGate()
	r.cancelEarlierRequest()
	oldEntry := r.jobResult()

	res := r.pausedRequest(func() {
		// the request holds the reservation and has not stored its job
		if !fx.replica.reseedIsPublishing() {
			t.Error("the request is not publishing at the barrier")
		}
		resume()
		r.waitFinished(finished)
	})
	r.record("older dispatcher after the gate, cancel, archived request paused", res)

	r.mustNotHaveDispatched(res) // no statement, no script, nothing chosen, the reservation held, the request consistent
	if res.JobPaused != oldEntry {
		t.Errorf("the dispatcher wrote on the entry while the request was preparing its job:\n before: %s\n after:  %s", oldEntry, res.JobPaused)
	}
	if strings.Contains(res.Log, "Using payload backup path") {
		t.Errorf("a job restored the path of the earlier request:\n%s", res.Log)
	}
	if res.ReqErr != "" || !strings.HasPrefix(res.After, "state=0,done=0,staged-id-100") {
		t.Fatalf("the request did not end with its own job stored: %+v", res)
	}

	// the dispatch that backed off is not lost: the next tick runs the job the request stored
	start := len(r.seen.all())
	r.tick()
	if len(r.verbsFrom(start)) == 0 || !strings.Contains(r.log(), "Using staged copy") {
		t.Errorf("the next tick did not run the staged copy of backup 100: statements=%v", r.verbsFrom(start))
	}
	if strings.Contains(r.log(), "Using payload backup path") {
		t.Errorf("a job restored the path of the earlier request")
	}
}

// The same interleaving, and the request stores its job before the dispatcher goes on. The dispatcher's job
// runs under the reservation that is armed when it reads its entry, and the entry is that reservation's own:
// the staged copy of backup 100, never backup 200 of the earlier request.
func TestDispatchBarrier_DispatcherPassedTheGate_RequestPublishedBeforeItGoesOn_RunsTheRequestsJob(t *testing.T) {
	r := arNew(t, false)
	fx := r.fx
	if err := fx.cluster.ReseedFromBackupID(fx.replica, 200); err != nil {
		t.Fatalf("the earlier request for the local backup is refused: %v", err)
	}
	resume, finished := r.pauseDispatcherAfterTheGate()
	r.cancelEarlierRequest()
	if err := fx.cluster.ReseedFromBackupID(fx.replica, 100); err != nil {
		t.Fatalf("the request for the archived backup is refused: %v", err)
	}
	if fx.replica.reseedIsPublishing() || !fx.replica.HasReseedingState(r.task) {
		t.Fatal("the request did not end armed and published")
	}
	start := len(r.seen.all())
	resume()
	r.waitFinished(finished)
	if !strings.Contains(r.log(), "Using staged copy") || strings.Contains(r.log(), "Using payload backup path") {
		t.Errorf("the job did not restore the staged copy of the request alone:\n%s", r.log())
	}
	if len(r.verbsFrom(start)) == 0 {
		t.Error("the job of the request sent no statement to the replica")
	}
}
