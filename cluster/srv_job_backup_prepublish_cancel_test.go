package cluster

// #2398: a request for an archived backup reserves the reseed task and is cancelled before it stores its job. The cancel
// releases its reservation, and a request for a local backup chosen by its ID reserves the same task name. The cancelled
// request then goes on: it must store nothing, run nothing, and leave the reservation of the new request alone. Real code
// throughout (ReseedFromBackupID, JobsCancelTasks, the dispatcher tick); the replica's SQL is mocked. The two tests differ
// in what the new request has done when the cancelled one resumes (it holds its reservation, or it has stored its job).

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type pubHold struct {
	arrived []chan struct{}
	release []chan struct{}
	hold    []bool
	n       int32
}

func (r *arFixture) holdAtArmed(hold ...bool) *pubHold {
	h := &pubHold{hold: hold}
	for range hold {
		h.arrived = append(h.arrived, make(chan struct{}))
		h.release = append(h.release, make(chan struct{}))
	}
	old := reseedArmedHook
	reseedArmedHook = func(s *ServerMonitor, task string) {
		if s != r.fx.replica || task != r.task {
			return
		}
		i := int(atomic.AddInt32(&h.n, 1)) - 1
		if i >= len(h.hold) {
			return
		}
		close(h.arrived[i])
		if h.hold[i] {
			select {
			case <-h.release[i]:
			case <-time.After(60 * time.Second):
			}
		}
	}
	r.t.Cleanup(func() { reseedArmedHook = old })
	return h
}

func (h *pubHold) await(t *testing.T, i int, what string) {
	t.Helper()
	select {
	case <-h.arrived[i]:
	case <-time.After(30 * time.Second):
		t.Fatalf("%s did not reach its reservation", what)
	}
}

type reqOut struct{ err error }

func (r *arFixture) reqAsync(id int64) <-chan reqOut {
	ch := make(chan reqOut, 1)
	go func() { ch <- reqOut{r.fx.cluster.ReseedFromBackupID(r.fx.replica, id)} }()
	return ch
}

func (r *arFixture) wait(ch <-chan reqOut, what string) error {
	r.t.Helper()
	select {
	case o := <-ch:
		return o.err
	case <-time.After(30 * time.Second):
		r.t.Fatalf("%s did not return", what)
	}
	return nil
}

func se(err error) string {
	if err == nil {
		return "success"
	}
	s := err.Error()
	if len(s) > 150 {
		s = s[:150]
	}
	return "ERR(" + s + ")"
}

func (r *arFixture) stagedDirs() int {
	seen := map[string]bool{}
	for _, d := range []string{filepath.Dir(r.local.Dest), r.fx.primary.GetMyBackupDirectory()} {
		ents, _ := os.ReadDir(d)
		for _, e := range ents {
			if strings.HasPrefix(e.Name(), ".archive-restore-stage-") {
				seen[filepath.Join(d, e.Name())] = true
			}
		}
	}
	return len(seen)
}

func (r *arFixture) snapshot(label string, start int) string {
	s := r.fx.replica
	line := label +
		": armed=" + s.IsReseeding + " publishing=" + boolStr(s.reseedIsPublishing()) +
		" entry=[" + r.entry() + "] stagedDirs=" + itoa64(int64(r.stagedDirs())) +
		" stmts=" + strings.Join(r.verbsFrom(start), ";")
	r.t.Log("pre-publish cancel: " + line)
	return line
}

func boolStr(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

// V2: B has reserved and is still preparing when A resumes.
func TestPrePublishCancel_ACancelledRequestStoresNothingWhileANewOneIsPreparing(t *testing.T) {
	r := arNew(t, false)
	h := r.holdAtArmed(true, true)
	aCh := r.reqAsync(100)
	h.await(t, 0, "A")
	r.snapshot("A held (reserved, not published)", 0)
	r.cancelEarlierRequest()
	r.snapshot("after the real cancel", 0)
	bCh := r.reqAsync(200)
	h.await(t, 1, "B")
	r.snapshot("B reserved, held before storing", 0)
	start := len(r.seen.all())
	r.logFrom = len(r.log())

	close(h.release[0]) // A resumes
	aErr := r.wait(aCh, "A")
	r.snapshot("A returned "+se(aErr), start)
	r.tick() // the dispatcher while B has not stored its job
	r.snapshot("tick after A returned", start)
	staged := strings.Contains(r.log()[r.logFrom:], "Using staged copy")
	t.Logf("pre-publish cancel: dispatcher used A's staged copy: %v", staged)
	if aErr == nil {
		t.Errorf("DEFECT: request A was cancelled before it stored its job and still returned success")
	}
	if n := r.stagedDirs(); n != 0 {
		t.Errorf("DEFECT: A was refused and %d staging directories are left", n)
	}
	if !r.fx.replica.HasReseedingState(r.task) {
		t.Errorf("DEFECT: B's reservation was released")
	}
	if staged {
		t.Errorf("DEFECT: the dispatcher ran A's staged copy under B's reservation")
	}

	close(h.release[1]) // B goes on
	bErr := r.wait(bCh, "B")
	r.snapshot("B returned "+se(bErr), start)
	armedAtReturn := r.fx.replica.HasReseedingState(r.task)
	r.tick()
	r.snapshot("tick after B returned", start)
	if bErr != nil {
		t.Errorf("DEFECT: request B was refused: %v", bErr)
	}
	if !armedAtReturn {
		t.Errorf("DEFECT: B returned and the replica is not armed for it")
	}
	if strings.Contains(r.log()[r.logFrom:], "Using staged copy") {
		t.Errorf("DEFECT: a staged copy was used")
	}
	if !strings.Contains(strings.Join(r.verbsFrom(start), ";"), "RESET SLAVE") {
		t.Errorf("DEFECT: B's job did not run at the tick")
	}
}

// V1: B has reserved and stored its job when A resumes.
func TestPrePublishCancel_ACancelledRequestLeavesTheReservationOfANewOneThatStored(t *testing.T) {
	r := arNew(t, false)
	h := r.holdAtArmed(true, false)
	aCh := r.reqAsync(100)
	h.await(t, 0, "A")
	r.cancelEarlierRequest()
	bErr := r.wait(r.reqAsync(200), "B")
	r.snapshot("B returned "+se(bErr)+" (A still held)", 0)
	start := len(r.seen.all())
	r.logFrom = len(r.log())
	bEntry := r.entry()

	close(h.release[0]) // A resumes
	aErr := r.wait(aCh, "A")
	r.snapshot("A returned "+se(aErr), start)
	if bErr != nil {
		t.Fatalf("setup: B refused: %v", bErr)
	}
	if aErr == nil {
		t.Errorf("DEFECT: request A was cancelled before it stored its job and still returned success")
	}
	if n := r.stagedDirs(); n != 0 {
		t.Errorf("DEFECT: A was refused and %d staging directories are left", n)
	}
	if !r.fx.replica.HasReseedingState(r.task) {
		t.Errorf("DEFECT: A's failure released the reservation of B, which returned success")
	}
	if r.entry() != bEntry {
		t.Errorf("DEFECT: B's entry changed: %s -> %s", bEntry, r.entry())
	}
	r.tick()
	r.snapshot("tick", start)
	if strings.Contains(r.log()[r.logFrom:], "Using staged copy") {
		t.Errorf("DEFECT: a staged copy was used under B's reservation")
	}
	if !strings.Contains(strings.Join(r.verbsFrom(start), ";"), "RESET SLAVE") {
		t.Errorf("DEFECT: B's job did not run at the tick")
	}
}

// Nobody reserved the task after the cancel: the cancelled request still stores nothing (an entry stored while the task is
// not armed would stay in progress, never dispatched, and refuse every later request for the task).
func TestPrePublishCancel_ACancelledRequestStoresNothingWhenNobodyReserved(t *testing.T) {
	r := arNew(t, false)
	h := r.holdAtArmed(true)
	aCh := r.reqAsync(100)
	h.await(t, 0, "A")
	r.cancelEarlierRequest()
	before := r.entry()
	close(h.release[0]) // A resumes
	aErr := r.wait(aCh, "A")
	r.snapshot("A returned "+se(aErr), 0)
	if aErr == nil {
		t.Errorf("DEFECT: request A was cancelled before it stored its job and still returned success")
	}
	if r.entry() != before {
		t.Errorf("DEFECT: the cancelled request stored an entry: %s -> %s", before, r.entry())
	}
	if r.fx.replica.HasReseedingState(r.task) {
		t.Errorf("DEFECT: the replica is armed with nobody to run")
	}
	if n := r.stagedDirs(); n != 0 {
		t.Errorf("DEFECT: %d staging directories left", n)
	}
	// a request made afterwards is accepted
	if err := r.wait(r.reqAsync(200), "B"); err != nil {
		t.Errorf("DEFECT: a later request was refused: %v", err)
	}
}

// ---- the boundary between the check of a request's reservation and the storing of its job
//
// A request checks that it still holds its reservation and stores its job in one step under reseedEntryMu
// (storeReseedEntryHeldBy). A user's cancel writes the task entry and releases the reservation under the same lock
// (cancelledByUser), so it is ordered either before the check or after the storing, never between. These tests pause
// request A between the check and the storing (reseedPublishHook), issue the real cancel, and record the order by
// barriers: the cancel says itself that it found the lock held (reseedCancelWaitHook, called just before it waits), or it
// completes.

type publishPause struct {
	arrived chan struct{}
	release chan struct{}
	n       int32
}

// pauseAtPublish holds the first request that reaches the storing of its job, after its reservation check passed.
func (r *arFixture) pauseAtPublish() *publishPause {
	p := &publishPause{arrived: make(chan struct{}), release: make(chan struct{})}
	old := reseedPublishHook
	reseedPublishHook = func(s *ServerMonitor, task string) {
		if s != r.fx.replica || task != r.task || atomic.AddInt32(&p.n, 1) != 1 {
			return
		}
		close(p.arrived)
		select {
		case <-p.release:
		case <-time.After(60 * time.Second):
		}
	}
	r.t.Cleanup(func() { reseedPublishHook = old })
	return p
}

// watchCancelWait: closed when a cancel of the replica found reseedEntryMu held and is about to wait for it.
func (r *arFixture) watchCancelWait() <-chan struct{} {
	ch := make(chan struct{})
	var once sync.Once
	old := reseedCancelWaitHook
	reseedCancelWaitHook = func(s *ServerMonitor) {
		if s == r.fx.replica {
			once.Do(func() { close(ch) })
		}
	}
	r.t.Cleanup(func() { reseedCancelWaitHook = old })
	return ch
}

// cancelAsync starts the real cancel (JobsCancelTasks, force, the call of the job-cancel route) in a goroutine; the replica
// has no connection for it, as in cancelEarlierRequest. The returned function puts the fixture back once the cancel and
// every request have ended.
func (r *arFixture) cancelAsync() (done <-chan error, restore func()) {
	fx := r.fx
	conn := fx.replica.Conn
	fx.replica.Conn = nil
	fx.cluster.Conf.MonitorScheduler = false
	ch := make(chan error, 1)
	go func() { ch <- fx.replica.JobsCancelTasks(true, r.task) }()
	return ch, func() {
		fx.cluster.Conf.MonitorScheduler = true
		fx.replica.Conn = conn
	}
}

func (r *arFixture) waitPaused(p *publishPause, what string) {
	r.t.Helper()
	select {
	case <-p.arrived:
	case <-time.After(30 * time.Second):
		r.t.Fatalf("%s did not reach the storing of its job", what)
	}
}

// ordered says which order the cancel took against the paused request: true when it found the entry lock held by the
// request and waits for it (the cancel is ordered after the storing), false when it completed while the request was paused.
func (r *arFixture) ordered(waiting <-chan struct{}, done <-chan error) (after bool, doneErr error, finished bool) {
	select {
	case <-waiting:
		return true, nil, false
	case err := <-done:
		return false, err, true
	}
}

// A is paused after its check and before the storing of its job; nobody else made a request. The cancel must wait for A
// (publication first) and then cancel the job A stored: no orphan entry, nothing runs.
func TestPrePublishCancel_TheBoundary_PublicationWinsWhenNobodyElseRequests(t *testing.T) {
	r := arNew(t, false)
	pause := r.pauseAtPublish()
	waiting := r.watchCancelWait()
	before := r.entry()
	aCh := r.reqAsync(100)
	r.waitPaused(pause, "A")
	r.snapshot("A paused after its check, before storing its job", 0)
	if !r.fx.replica.HasReseedingState(r.task) || r.entry() != before {
		t.Fatalf("setup: A should hold the reservation and have stored nothing: armed=%v entry=%s", r.fx.replica.HasReseedingState(r.task), r.entry())
	}
	cancelDone, restore := r.cancelAsync()
	after, cErr, finished := r.ordered(waiting, cancelDone)
	releasedWhilePaused := !r.fx.replica.HasReseedingState(r.task)
	r.snapshot("cancel issued: waits="+boolStr(after)+" completedWhilePaused="+boolStr(finished), 0)
	if !after || finished || releasedWhilePaused {
		t.Errorf("DEFECT: the cancel was not ordered after the storing of A's job (waits %v, completed %v, reservation released %v) while A was between its check and its storing", after, finished, releasedWhilePaused)
	}
	start := len(r.seen.all())
	r.logFrom = len(r.log())
	close(pause.release) // A goes on
	aErr := r.wait(aCh, "A")
	if !finished {
		cErr = <-cancelDone
	}
	restore()
	r.snapshot("A returned "+se(aErr)+", cancel returned "+se(cErr), start)
	if after && aErr != nil {
		t.Errorf("DEFECT: A, ordered before the cancel, was refused: %v", aErr)
	}
	r.tick()
	r.snapshot("tick", start)
	// whichever the order, what A left must not be an accepted job nobody owns, and nothing may run
	if e := r.entry(); strings.HasPrefix(e, "state=0,done=0") {
		t.Errorf("DEFECT: an accepted job is left behind by the cancelled request: %s", e)
	}
	if r.fx.replica.HasReseedingState(r.task) {
		t.Errorf("DEFECT: the replica is still armed after the cancel")
	}
	if len(r.verbsFrom(start)) != 0 || strings.Contains(r.log()[r.logFrom:], "Using staged copy") {
		t.Errorf("DEFECT: the cancelled request's job ran: %v", r.verbsFrom(start))
	}
	// the job A stored was cancelled before it ran: its staged copy stays until the next request finds it stale and unused
	// (otherStagedWork), as it always did for a cancelled job; it is not what this test is about
	t.Logf("pre-publish cancel: staging directories left by the cancelled, published job: %d", r.stagedDirs())
	// a request made afterwards is accepted and runs its own job
	if err := r.wait(r.reqAsync(200), "later request"); err != nil {
		t.Fatalf("DEFECT: a later request was refused: %v", err)
	}
	r.tick()
	if !strings.Contains(strings.Join(r.verbsFrom(start), ";"), "RESET SLAVE") {
		t.Errorf("DEFECT: the later request's job did not run")
	}
}

// Same boundary, and request B (a local backup chosen by its ID) asks for the same task while A is paused: B must not take
// A's reservation (it is refused), and B asked again after A and the cancel ended is accepted and runs its own job: A's
// staged copy never runs under B's reservation and B's entry is never overwritten.
func TestPrePublishCancel_TheBoundary_ASecondRequestForTheSameTask(t *testing.T) {
	r := arNew(t, false)
	pause := r.pauseAtPublish()
	waiting := r.watchCancelWait()
	h := r.holdAtArmed(false, true) // A passes; a request that reserves the task after A's cancel is held there
	aCh := r.reqAsync(100)
	r.waitPaused(pause, "A")
	cancelDone, restore := r.cancelAsync()
	after, cErr, finished := r.ordered(waiting, cancelDone)
	r.snapshot("cancel issued: waits="+boolStr(after)+" completedWhilePaused="+boolStr(finished), 0)
	if !after {
		t.Errorf("DEFECT: the cancel completed while A was between its check and its storing")
	}
	// B asks for the task while A is paused
	bCh := r.reqAsync(200)
	var bErr error
	bReserved := false
	select {
	case <-h.arrived[1]:
		bReserved = true
	case o := <-bCh:
		bErr = o.err
	}
	r.snapshot("B asked: reserved="+boolStr(bReserved)+" result="+se(bErr), 0)
	if !bReserved {
		close(h.release[1]) // B never reached the hold: the next request to reach it (B, asked again) passes at once
	}
	if bReserved {
		t.Errorf("DEFECT: B reserved the task while A was between its check and its storing")
	} else if bErr == nil {
		t.Errorf("DEFECT: B was accepted while A held the reservation")
	}
	start := len(r.seen.all())
	r.logFrom = len(r.log())
	close(pause.release) // A goes on
	aErr := r.wait(aCh, "A")
	if bReserved {
		close(h.release[1])
		bErr = r.wait(bCh, "B")
	}
	if !finished {
		cErr = <-cancelDone
	}
	restore()
	r.snapshot("A returned "+se(aErr)+", cancel returned "+se(cErr)+", B returned "+se(bErr), start)
	r.tick()
	r.snapshot("tick", start)
	if strings.Contains(r.log()[r.logFrom:], "Using staged copy") && bReserved {
		t.Errorf("DEFECT: the dispatcher ran A's staged copy under B's reservation")
	}
	if bReserved && bErr == nil && !r.fx.replica.HasReseedingState(r.task) && !strings.Contains(strings.Join(r.verbsFrom(start), ";"), "RESET SLAVE") {
		t.Errorf("DEFECT: B returned success and its job never ran: entry %s", r.entry())
	}
	// B asked again, once A and the cancel have ended: accepted, runs its own job
	if !bReserved {
		if err := r.wait(r.reqAsync(200), "B again"); err != nil {
			t.Fatalf("DEFECT: B, asked again, was refused: %v", err)
		}
		if got := r.entry(); got != "state=0,done=0,path=local-latest.sql.gz" {
			t.Errorf("DEFECT: B's entry is not its own: %s", got)
		}
		r.tick()
		r.snapshot("tick after B again", start)
		if !strings.Contains(strings.Join(r.verbsFrom(start), ";"), "RESET SLAVE") || strings.Contains(r.log()[r.logFrom:], "Using staged copy") {
			t.Errorf("DEFECT: B's own job did not run alone: %v", r.verbsFrom(start))
		}
	}
}
