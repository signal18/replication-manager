//go:build linux

package cluster

// The staged copy of an archived backup, when the job that was published for it is cancelled before it starts (#2398).
//
// A request for a backup kept only in its archive fetches the snapshot into a private staging directory, publishes its job
// (the task entry and its payload, which names the directory) and returns: from then on the directory is the job's, which
// removes it at every exit. A cancel that comes after the publication and before the dispatcher has started the job releases
// the reservation and marks the entry cancelled, so the dispatcher never starts the job and nobody removes the directory.
//
// What is real in these tests: the request (ReseedFromBackupID, its staging into the primary's backup directory), the
// dispatcher tick and the logical reseed job, the user's cancel (JobsCancelTasks) and the staging checks and removal. What is
// mocked or forced: the archive reader (a fake snapshot reader), the replica's database (sqlmock, no connection for the
// cancel), and the order, fixed by calling the steps one after the other, by a barrier in the dispatcher (reseedDispatchHook)
// and by the cancel's own hook. A forced order does not measure how often the window is hit.

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// scStageDirs are the staging work directories left in the primary's backup directory.
func scStageDirs(t *testing.T, r *arFixture) []string {
	t.Helper()
	entries, err := os.ReadDir(r.fx.dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), archiveStageWorkPrefix) {
			out = append(out, e.Name())
		}
	}
	return out
}

// scPublishA: request A for the archived backup 100 stages its copy and stores its job; nothing ran yet. It returns the
// name of A's staging directory.
func scPublishA(t *testing.T, r *arFixture) string {
	t.Helper()
	if err := r.fx.cluster.ReseedFromBackupID(r.fx.replica, 100); err != nil {
		t.Fatalf("request A refused: %v", err)
	}
	dirs := scStageDirs(t, r)
	if len(dirs) != 1 {
		t.Fatalf("after request A: %d staging directories %v, want 1", len(dirs), dirs)
	}
	if !r.fx.replica.HasReseedingState(r.task) || !strings.HasPrefix(r.entry(), "state=0,done=0,staged-id-100") {
		t.Fatalf("request A is not armed and published: armed=%v entry=%s", r.fx.replica.HasReseedingState(r.task), r.entry())
	}
	return dirs[0]
}

func scLine(t *testing.T, r *arFixture, label string) {
	t.Helper()
	armed, gen, pub := dgState(r.fx.replica)
	t.Logf("%-46s IsReseeding=%q reseedGen=%d publishing=%v | entry [%s] result=%q | staging %v", label, armed, gen, pub, r.entry(), r.entryResult(), scStageDirs(t, r))
}

// The reported gap: A published, cancelled before the dispatcher started its job. A's directory must be removed with
// the cancel, and a later request for the same source must be able to stage.
func TestStagedCopy_CancelledBeforeTheJobStarts_CopyRemoved_NextRequestStages(t *testing.T) {
	r := arNew(t, false)
	a := scPublishA(t, r)
	scLine(t, r, "1. A staged and published, no tick yet")

	r.cancelEarlierRequest()
	scLine(t, r, "2. A cancelled before the job started")

	// the tick after the cancel: nothing is armed, so the dispatcher starts nothing
	r.tick()
	scLine(t, r, "3. the next tick")
	if dirs := scStageDirs(t, r); len(dirs) != 0 {
		t.Errorf("A's staging directory %s is still there after the cancel and a tick: %v", a, dirs)
	}

	err := r.fx.cluster.ReseedFromBackupID(r.fx.replica, 100)
	t.Logf("4. request B for the same source after the cancel: error=%v", err)
	if err != nil {
		t.Errorf("request B was refused: %v", err)
	}
}

// Control 1: the same cancel, but the dispatcher had already read the armed task and passed its gate; the job starts, finds the
// replica not armed for it and ends, removing the copy named in its payload. The assertions detect a removed copy and a
// request B that can stage afterwards.
func TestStagedCopy_Control_CancelledAfterDispatch_JobRemovesCopy_NextRequestStages(t *testing.T) {
	r := arNew(t, false)
	a := scPublishA(t, r)
	atHook, proceed := make(chan struct{}), make(chan struct{})
	old := reseedDispatchHook
	reseedDispatchHook = func(s *ServerMonitor, task string) {
		if s == r.fx.replica {
			close(atHook)
			<-proceed
		}
	}
	t.Cleanup(func() { reseedDispatchHook = old })
	tickDone := make(chan struct{})
	go func() { defer close(tickDone); r.tick() }()
	dgWaitClosed(t, atHook, "the dispatcher did not reach its hook")
	scLine(t, r, "1. dispatcher passed its gate, job not claimed")
	r.cancelEarlierRequest()
	scLine(t, r, "2. A cancelled")
	close(proceed)
	dgWaitClosed(t, tickDone, "the tick")
	scLine(t, r, "3. the job ran and ended")
	if dirs := scStageDirs(t, r); len(dirs) != 0 {
		t.Errorf("A's staging directory %s is still there after the job ended: %v", a, dirs)
	}
	if err := r.fx.cluster.ReseedFromBackupID(r.fx.replica, 100); err != nil {
		t.Errorf("request B was refused: %v", err)
	}
}

// Control 2: nothing is cancelled; the job runs to its end and removes its copy; B stages afterwards.
func TestStagedCopy_Control_JobRunsToItsEnd_CopyRemoved_NextRequestStages(t *testing.T) {
	r := arNew(t, false)
	scPublishA(t, r)
	dgStubs(t, r)
	dgFakeDB(r)
	r.tick()
	scLine(t, r, "1. the job ran and ended")
	if dirs := scStageDirs(t, r); len(dirs) != 0 {
		t.Errorf("a staging directory is left after the job ended: %v", dirs)
	}
	if err := r.fx.cluster.ReseedFromBackupID(r.fx.replica, 100); err != nil {
		t.Errorf("request B was refused: %v", err)
	}
}

// scRemovals counts the "removed" lines of the staged copy in the cluster log.
func scRemovals(r *arFixture) int { return strings.Count(r.log(), "Removed the staged copy") }

// scCancel is cancelEarlierRequest without the t.Fatal, for a cancel run in a goroutine: the cancel the user's API call
// makes, on a replica with no connection (it returns after the release, before the jobs table). The caller sets the
// replica up with scNoConn before it starts the goroutine and puts it back after it joined it.
func scCancel(r *arFixture) error { return r.fx.replica.JobsCancelTasks(true, r.task) }

func scNoConn(r *arFixture) (restore func()) {
	conn := r.fx.replica.Conn
	r.fx.replica.Conn = nil
	r.fx.cluster.Conf.MonitorScheduler = false
	return func() {
		r.fx.cluster.Conf.MonitorScheduler = true
		r.fx.replica.Conn = conn
	}
}

func scMustHave(t *testing.T, r *arFixture, dir string, want bool, what string) {
	t.Helper()
	_, err := os.Lstat(filepath.Join(r.fx.dir, dir))
	if (err == nil) != want {
		t.Errorf("%s: directory %s present=%v, want %v", what, dir, err == nil, want)
	}
}

// Cancel and dispatch at the boundary, the cancel first: the dispatcher read the armed task and passed its gate and has not
// claimed the dispatch; the cancel releases the reservation and removes the copy at once, while the dispatcher is paused.
// The job the dispatcher then starts finds the replica not armed for it, refuses, and has nothing left to remove: the copy
// is removed once, by the cancel.
func TestStagedCopy_CancelWinsAtTheDispatchBoundary_CancelRemovesIt_JobFindsNothing(t *testing.T) {
	r := arNew(t, false)
	a := scPublishA(t, r)
	atHook, proceed := make(chan struct{}), make(chan struct{})
	old := reseedDispatchHook
	reseedDispatchHook = func(s *ServerMonitor, task string) {
		if s == r.fx.replica {
			close(atHook)
			<-proceed
		}
	}
	t.Cleanup(func() { reseedDispatchHook = old })
	tickDone := make(chan struct{})
	go func() { defer close(tickDone); r.tick() }()
	dgWaitClosed(t, atHook, "the dispatcher did not reach its hook")
	scLine(t, r, "1. dispatcher paused after its gate")

	r.cancelEarlierRequest()
	scLine(t, r, "2. cancel won: A released, dispatcher still paused")
	scMustHave(t, r, a, false, "the cancel removed A's copy before the dispatcher went on")
	if n := scRemovals(r); n != 1 {
		t.Errorf("removals logged before the job ran: %d, want 1 (the cancel's)", n)
	}

	close(proceed)
	dgWaitClosed(t, tickDone, "the tick")
	scLine(t, r, "3. the job started after the cancel and ended")
	if n := scRemovals(r); n != 1 {
		t.Errorf("removals logged in all: %d, want 1: the copy was removed by two sides", n)
	}
	if got := r.entryResult(); got != "cancelled by user" && !strings.Contains(got, "not in") {
		t.Logf("entry result after the job: %q", got)
	}
	if err := r.fx.cluster.ReseedFromBackupID(r.fx.replica, 100); err != nil {
		t.Errorf("request B was refused: %v", err)
	}
}

// Cancel and dispatch at the boundary, the job first: the job has started and read its payload (it owns the copy); the cancel
// comes then. It releases the reservation and leaves the copy alone. The job goes on, finds the replica no longer armed for
// it, refuses, and removes the copy when it ends: once, by the job.
func TestStagedCopy_JobWinsAtTheDispatchBoundary_CancelLeavesTheCopy_JobRemovesIt(t *testing.T) {
	r := arNew(t, false)
	a := scPublishA(t, r)
	owned, proceed := make(chan struct{}), make(chan struct{})
	old := reseedJobOwnedHook
	reseedJobOwnedHook = func(s *ServerMonitor, task string, gen uint64) {
		if s == r.fx.replica {
			close(owned)
			<-proceed
		}
	}
	t.Cleanup(func() { reseedJobOwnedHook = old })
	tickDone := make(chan struct{})
	go func() { defer close(tickDone); r.tick() }()
	dgWaitClosed(t, owned, "the job did not take ownership")
	scLine(t, r, "1. the job owns the copy (payload read), not running yet")

	r.cancelEarlierRequest()
	scLine(t, r, "2. cancel came after the job started: A released")
	scMustHave(t, r, a, true, "the cancel left the copy to the job that owns it")
	if n := scRemovals(r); n != 0 {
		t.Errorf("a removal was logged while the job still owns the copy: %d", n)
	}

	close(proceed)
	dgWaitClosed(t, tickDone, "the tick")
	scLine(t, r, "3. the job ended")
	scMustHave(t, r, a, false, "the job removed its copy when it ended")
	if n := scRemovals(r); n != 1 {
		t.Errorf("removals logged in all: %d, want 1 (the job's)", n)
	}
	if err := r.fx.cluster.ReseedFromBackupID(r.fx.replica, 100); err != nil {
		t.Errorf("request B was refused: %v", err)
	}
}

// The job is running (past its checks, held at its first statement of the restore) when the cancel comes: the cancel must not
// remove files the job may be reading. The job removes the copy when it stops using it.
func TestStagedCopy_CancelledWhileTheJobRuns_CopyKeptUntilTheJobEnds(t *testing.T) {
	r := arNew(t, false)
	a := scPublishA(t, r)
	dgStubs(t, r)
	dgFakeDB(r)
	started, release := r.holdJobAtItsFirstStatement()
	tickDone := make(chan struct{})
	go func() { defer close(tickDone); r.tick() }()
	dgWaitClosed(t, started, "the job did not reach its first statement")
	scLine(t, r, "1. the job runs, held at its first statement")

	r.cancelEarlierRequest()
	scLine(t, r, "2. cancelled while the job runs")
	scMustHave(t, r, a, true, "the cancel left the running job's copy")
	if n := scRemovals(r); n != 0 {
		t.Errorf("a removal was logged while the job runs: %d", n)
	}
	close(release)
	dgWaitClosed(t, tickDone, "the tick")
	scLine(t, r, "3. the job ended")
	scMustHave(t, r, a, false, "the job removed the copy when it ended")
	if n := scRemovals(r); n != 1 {
		t.Errorf("removals logged: %d, want 1", n)
	}
	if err := r.fx.cluster.ReseedFromBackupID(r.fx.replica, 100); err != nil {
		t.Errorf("request B was refused: %v", err)
	}
}

// A's cancel is paused after it released the reservation and before it removes the copy. Request B (the same task name, the
// same backup, the same source) stages and publishes meanwhile: it can do so only because A's directory went away by another
// route (here the stale-copy removal of a request, the copy being older than a day). When the cancel goes on, what it holds is
// A's exact directory: it removes nothing of B's, and neither B's entry nor B's reservation is touched.
func TestStagedCopy_DelayedCancelCleanupOfA_LeavesBsCopyEntryAndReservation(t *testing.T) {
	r := arNew(t, false)
	a := scPublishA(t, r)
	atCleanup, proceed := make(chan struct{}), make(chan struct{})
	old := reseedCancelCleanupHook
	reseedCancelCleanupHook = func(s *ServerMonitor, task string) {
		if s == r.fx.replica {
			close(atCleanup)
			<-proceed
		}
	}
	t.Cleanup(func() { reseedCancelCleanupHook = old })
	restore := scNoConn(r)
	cancelDone := make(chan error, 1)
	go func() { cancelDone <- scCancel(r) }()
	dgWaitClosed(t, atCleanup, "the cancel did not reach its cleanup")
	scLine(t, r, "1. A released by the cancel, its removal paused")
	scMustHave(t, r, a, true, "A's copy while its removal is paused")

	// B while A's copy is there: refused, nothing of it is touched
	err := r.fx.cluster.ReseedFromBackupID(r.fx.replica, 100)
	if !errors.Is(err, errArchiveStageBusy) {
		t.Errorf("request B while A's copy is there: %v, want a refusal as busy", err)
	}
	scMustHave(t, r, a, true, "A's copy after B was refused")

	// A's copy is older than a day: the next request removes it as a stale copy and stages its own
	work := filepath.Join(r.fx.dir, a)
	o, err := readArchiveStageOwner(work)
	if err != nil {
		t.Fatal(err)
	}
	o.Started = time.Now().Add(-25 * time.Hour)
	if err := writeArchiveStageOwner(work, *o); err != nil {
		t.Fatal(err)
	}
	if err := r.fx.cluster.ReseedFromBackupID(r.fx.replica, 100); err != nil {
		t.Fatalf("request B after A's copy went stale: %v", err)
	}
	entryB, stagedB := r.bStored()
	dirs := scStageDirs(t, r)
	if len(dirs) != 1 || dirs[0] == a || !strings.HasPrefix(stagedB, filepath.Join(r.fx.dir, dirs[0])) {
		t.Fatalf("after B: staging directories %v (A was %s), B's payload path %s", dirs, a, stagedB)
	}
	b := dirs[0]
	armedB, genB, _ := dgState(r.fx.replica)
	scLine(t, r, "2. B staged and published while A's cancel is paused")
	scMustHave(t, r, a, false, "A's copy after the stale removal")
	scMustHave(t, r, b, true, "B's copy")

	close(proceed)
	select {
	case err := <-cancelDone:
		if err != nil {
			t.Errorf("cancel: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the cancel did not return")
	}
	restore()
	scLine(t, r, "3. A's delayed cleanup ran")
	scMustHave(t, r, b, true, "B's copy after A's delayed cleanup")
	armedAfter, genAfter, _ := dgState(r.fx.replica)
	if armedAfter != armedB || genAfter != genB {
		t.Errorf("B's reservation changed: %q gen %d, was %q gen %d", armedAfter, genAfter, armedB, genB)
	}
	if got := r.entry(); got != entryB {
		t.Errorf("B's entry changed: %s, was %s", got, entryB)
	}
	if n := scRemovals(r); n != 1 {
		t.Errorf("removals logged: %d, want 1 (A's, by the stale removal; the delayed cleanup found nothing)", n)
	}
}

// What the cancel does when it can not establish or finish the removal: it removes nothing it can not identify, says so,
// and never reports a removal that did not happen. The reservation is released and the entry cancelled in every case.
func TestStagedCopy_CancelCanNotRemoveIt_LeavesItAndSaysSo(t *testing.T) {
	cases := []struct {
		name    string
		prepare func(t *testing.T, r *arFixture, work string)
		stays   bool
		logHas  string
	}{
		{"payload not readable", func(t *testing.T, r *arFixture, work string) {
			r.fx.replica.JobResults.Get(r.task).Payload = "{not json"
		}, true, ""},
		{"owner file of another backup", func(t *testing.T, r *arFixture, work string) {
			o, err := readArchiveStageOwner(work)
			if err != nil {
				t.Fatal(err)
			}
			o.BackupID = 999
			if err := writeArchiveStageOwner(work, *o); err != nil {
				t.Fatal(err)
			}
		}, true, "is not removed by the job"},
		{"no owner file", func(t *testing.T, r *arFixture, work string) {
			if err := os.Remove(filepath.Join(work, archiveStageOwnerFile)); err != nil {
				t.Fatal(err)
			}
		}, true, "is not removed by the job"},
		{"directory already gone", func(t *testing.T, r *arFixture, work string) {
			if err := os.RemoveAll(work); err != nil {
				t.Fatal(err)
			}
		}, false, ""},
		{"removal fails", func(t *testing.T, r *arFixture, work string) {
			if os.Geteuid() == 0 {
				t.Skip("root removes a directory whatever its mode")
			}
			sub := filepath.Join(work, "locked")
			if err := os.MkdirAll(sub, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(sub, "f"), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(sub, 0o500); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.Chmod(sub, 0o700) })
		}, true, "could not be removed"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := arNew(t, false)
			a := scPublishA(t, r)
			work := filepath.Join(r.fx.dir, a)
			c.prepare(t, r, work)
			r.cancelEarlierRequest()
			scLine(t, r, "after the cancel: "+c.name)
			if r.fx.replica.HasAnyReseedingState() {
				t.Errorf("the reservation was not released")
			}
			if got := r.entryResult(); got != "cancelled by user" {
				t.Errorf("entry result %q", got)
			}
			_, err := os.Lstat(work)
			if (err == nil) != c.stays {
				t.Errorf("directory present=%v, want %v", err == nil, c.stays)
			}
			if n := scRemovals(r); n != 0 {
				t.Errorf("a removal was reported (%d) though the copy was not removed by the cancel", n)
			}
			if c.logHas != "" && !strings.Contains(r.log(), c.logHas) {
				t.Errorf("the log does not say why (%q) in:\n%s", c.logHas, r.log())
			}
		})
	}
}

// Controls: a request for a local backup has no staged copy, whatever stage directory is lying in the backup directory; the
// cancel releases it and removes nothing. The states of cancelReleaseReseed (the unit of the decision) are those the
// ownership comment says.
func TestStagedCopy_Control_LocalBackupRequest_CancelRemovesNothing(t *testing.T) {
	r := arNew(t, false)
	decoy := filepath.Join(r.fx.dir, archiveStageWorkPrefix+"decoy")
	if err := os.MkdirAll(decoy, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := r.fx.cluster.ReseedFromBackupID(r.fx.replica, 200); err != nil {
		t.Fatalf("request for the local backup 200: %v", err)
	}
	r.cancelEarlierRequest()
	if r.fx.replica.HasAnyReseedingState() {
		t.Error("not released")
	}
	if _, err := os.Lstat(decoy); err != nil {
		t.Errorf("an unrelated staging directory was touched: %v", err)
	}
	if n := scRemovals(r); n != 0 {
		t.Errorf("removals logged: %d", n)
	}
}

func TestCancelReleaseReseed_Owners(t *testing.T) {
	r := arNew(t, false)
	s := r.fx.replica
	a := scPublishA(t, r)

	if got := s.cancelReleaseReseed("some-other-task"); got != nil || !s.HasReseedingState(r.task) {
		t.Fatalf("a cancel of another task released or returned something: %v armed=%v", got, s.HasReseedingState(r.task))
	}
	// the job has started: it owns the copy, the cancel releases and returns nothing
	_, _, ok := s.reseedJobPayload(r.task)
	if !ok {
		t.Fatal("the job did not read its payload")
	}
	if got := s.cancelReleaseReseed(r.task); got != nil {
		t.Errorf("the cancel took the copy of a job that started: %+v", got)
	}
	if s.HasAnyReseedingState() {
		t.Error("the cancel of a started job did not release")
	}
	scMustHave(t, r, a, true, "the started job's copy")
}

// A cancel that comes while the request is still publishing (it holds the reservation, its job is not stored) leaves the
// copy to the request: the entry the task holds then is an earlier request's, whose payload may name a directory that still
// validates as a staged copy. The cancel must not take it, and the request removes its own copy when its job is not stored.
func TestStagedCopy_CancelWhileTheRequestPublishes_CancelRemovesNothingOfAnEarlierEntry(t *testing.T) {
	r := arNew(t, false)
	// an earlier request A0: published, then cancelled (its copy removed). Its entry stays in the task results.
	a0 := scPublishA(t, r)
	a0Dir := filepath.Join(r.fx.dir, a0)
	owner, err := readArchiveStageOwner(a0Dir)
	if err != nil {
		t.Fatal(err)
	}
	r.cancelEarlierRequest()
	scMustHave(t, r, a0, false, "A0's copy after its cancel")
	if e := r.fx.replica.JobResults.Get(r.task); e == nil || e.Payload == "" {
		t.Fatal("A0's entry is gone")
	}

	// request B stages and is held after its reservation: the publishing gate is up, its job is not stored
	h := r.holdAtArmed(true)
	bDone := make(chan error, 1)
	go func() { bDone <- r.fx.cluster.ReseedFromBackupID(r.fx.replica, 100) }()
	h.await(t, 0, "request B")
	_, _, publishing := dgState(r.fx.replica)
	if !publishing {
		t.Fatal("request B holds its reservation and the publishing gate is not up")
	}
	// A0's directory is back, as a copy that validates (the owner file it had): only the entry names it
	if err := os.MkdirAll(a0Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeArchiveStageOwner(a0Dir, *owner); err != nil {
		t.Fatal(err)
	}
	scLine(t, r, "1. B holds its reservation, its job is not stored; A0's old entry names a valid copy")

	before := scRemovals(r) // A0's own, by its cancel
	r.cancelEarlierRequest()
	scLine(t, r, "2. cancel while B publishes")
	scMustHave(t, r, a0, true, "the cancel took the copy an earlier request's entry names")
	if n := scRemovals(r); n != before {
		t.Errorf("removals logged: %d after the cancel, %d before: the cancel removed a copy", n, before)
	}

	close(h.release[0])
	select {
	case err := <-bDone:
		t.Logf("3. request B after the cancel: error=%v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("request B did not return")
	}
	// B's own copy is removed by B (its job was not stored); A0's recreated directory is not B's and stays
	dirs := scStageDirs(t, r)
	if len(dirs) != 1 || dirs[0] != a0 {
		t.Errorf("after B: staging directories %v, want only the recreated %s", dirs, a0)
	}
}
