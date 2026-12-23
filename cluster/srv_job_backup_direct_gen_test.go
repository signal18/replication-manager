//go:build linux

package cluster

// A logical reseed job that was cancelled, and a state armed by name afterwards (#2398).
//
// A reservation made by TrySetInReseedBackup* takes a new generation; a job releases and writes only while its generation
// is the current one. A state armed by SetInReseedBackup(name) (the direct rejoin, the staging reseed of a parent
// cluster, PostgreSQL) used to leave the generation as it was, so a cancelled job A that was still unwinding saw its
// generation current and released, or wrote the failure mark over, the state of the newer owner B.
//
// What is real in the scenario tests: A's request (ReseedFromBackupID), the dispatcher tick and the logical reseed job,
// the cancel (JobsCancelTasks), B (RejoinDirectDump and JobRejoinMysqldumpFromSource) and every release and write of A.
// What is mocked or forced: the replica's database (a sqlmock held at a channel barrier for A, a recording fake
// database/sql driver for everything after it); mysqldump and the mysql client are shell stubs, and the dump stub blocks
// on a named pipe until the test lets it end. The order is forced by channels and named pipes, never by a sleep. No real
// restore happens: a stub client that exits 0 is not a restore.

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/config"
)

// ---- a recording fake database/sql driver: every statement succeeds and returns no row

type dgDriver struct {
	mu    sync.Mutex
	stmts []string
}

func (d *dgDriver) add(q string) {
	d.mu.Lock()
	d.stmts = append(d.stmts, strings.TrimSpace(q))
	d.mu.Unlock()
}

type dgConnector struct{ d *dgDriver }

func (c dgConnector) Connect(context.Context) (driver.Conn, error) { return dgConn{c.d}, nil }
func (c dgConnector) Driver() driver.Driver                        { return dgDrv{c.d} }

type dgDrv struct{ d *dgDriver }

func (p dgDrv) Open(string) (driver.Conn, error) { return dgConn{p.d}, nil }

type dgConn struct{ d *dgDriver }

func (dgConn) Prepare(string) (driver.Stmt, error) { return nil, fmt.Errorf("fake driver: no prepare") }
func (dgConn) Close() error                        { return nil }
func (dgConn) Begin() (driver.Tx, error)           { return nil, fmt.Errorf("fake driver: no transaction") }
func (c dgConn) ExecContext(_ context.Context, q string, _ []driver.NamedValue) (driver.Result, error) {
	c.d.add(q)
	return driver.RowsAffected(0), nil
}
func (c dgConn) QueryContext(_ context.Context, q string, _ []driver.NamedValue) (driver.Rows, error) {
	c.d.add(q)
	return dgNoRows{}, nil
}

type dgNoRows struct{}

func (dgNoRows) Columns() []string         { return nil }
func (dgNoRows) Close() error              { return nil }
func (dgNoRows) Next([]driver.Value) error { return io.EOF }

// ---- helpers

// dgState is the replica's armed state, generation and publication mark, read under reseedMutex.
func dgState(s *ServerMonitor) (armed string, gen uint64, publishing bool) {
	s.reseedMutex.Lock()
	defer s.reseedMutex.Unlock()
	return s.IsReseeding, s.reseedGen, s.reseedPublishing
}

// dgLine records the state of the scenario at one step: the armed state and generation, the task entry of A, and the
// entry of the direct job when it exists. The entries are read only at steps where no job goroutine of the scenario is
// writing them (A held at a barrier or ended, B blocked on its stub or ended).
func dgLine(r *arFixture, label string) string {
	armed, gen, pub := dgState(r.fx.replica)
	direct := "no-entry"
	if e := r.fx.replica.JobResults.Get("direct"); e != nil {
		direct = fmt.Sprintf("state=%d,done=%d", e.State, e.Done)
	}
	return fmt.Sprintf("%-40s IsReseeding=%q reseedGen=%d publishing=%v | A's task entry [%s] result=%q | direct entry [%s]", label, armed, gen, pub, r.entry(), r.entryResult(), direct)
}

// dgStubs writes the mysqldump and mysql client stubs, and sets them as the cluster's. The dump stub tells the test it
// started (named pipe "started"), then waits for the test (named pipe "go") and prints one line. The client reads and
// discards. They stand for the commands: nothing is restored.
func dgStubs(t *testing.T, r *arFixture) (started, goPipe string) {
	t.Helper()
	dir := t.TempDir()
	started, goPipe = filepath.Join(dir, "started"), filepath.Join(dir, "go")
	for _, p := range []string{started, goPipe} {
		if err := syscall.Mkfifo(p, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	dump, client := filepath.Join(dir, "mysqldump-stub"), filepath.Join(dir, "mysql-stub")
	script := "#!/bin/sh\necho started > " + started + "\nread x < " + goPipe + "\necho '-- Dump completed'\nexit 0\n"
	if err := os.WriteFile(dump, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(client, []byte("#!/bin/sh\ncat > /dev/null\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	r.fx.cluster.Conf.BackupMysqldumpPath, r.fx.cluster.Conf.BackupMysqlclientPath = dump, client
	t.Cleanup(func() { // never leave a stub blocked: O_RDWR does not block on a pipe
		if f, err := os.OpenFile(goPipe, os.O_RDWR, 0); err == nil {
			f.Write([]byte("x\n"))
			f.Close()
		}
	})
	return
}

func dgWaitStarted(t *testing.T, path string) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		if f, err := os.OpenFile(path, os.O_RDONLY, 0); err == nil {
			f.Read(make([]byte, 16))
			f.Close()
		}
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the dump stub of B did not report")
	}
}

func dgWaitClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(30 * time.Second):
		t.Fatalf("%s: timed out", what)
	}
}

// dgFakeDB gives the replica the recording fake database: what A and B reach after the barrier.
func dgFakeDB(r *arFixture) *dgDriver {
	d := &dgDriver{}
	r.fx.replica.Conn = sqlx.NewDb(sql.OpenDB(dgConnector{d}), "mysql")
	return d
}

// dgRunA starts archive-only request A (backup 100), holds its job at its first statement and returns the barrier and
// the channel closed when the dispatcher's tick (A's job) has returned.
func dgRunA(t *testing.T, r *arFixture) (release chan struct{}, tickDone <-chan struct{}) {
	t.Helper()
	if err := r.fx.cluster.ReseedFromBackupID(r.fx.replica, 100); err != nil {
		t.Fatalf("request A refused: %v", err)
	}
	started, rel := r.holdJobAtItsFirstStatement()
	td := make(chan struct{})
	go func() { defer close(td); r.tick() }()
	select {
	case <-started:
	case <-time.After(30 * time.Second):
		t.Fatal("job A did not reach its first statement")
	}
	return rel, td
}

// dgArmB: a real direct rejoin B on the replica; it returns once B's dump stub runs (B is mid-stream).
func dgArmB(t *testing.T, r *arFixture) (goPipe string) {
	t.Helper()
	fx, srv := r.fx, r.fx.replica
	started, gp := dgStubs(t, r)
	// what the fixture's servers lack for the dump options of a real source (maps the monitor fills in production)
	for _, m := range []*ServerMonitor{fx.primary, srv} {
		if m.Variables == nil {
			m.Variables = config.NewStringsMap()
		}
		if m.Status == nil {
			m.Status = config.NewStringsMap()
		}
		if m.PrevStatus == nil {
			m.PrevStatus = config.NewStringsMap()
		}
	}
	if err := srv.RejoinDirectDump(); err != nil {
		t.Fatalf("B (RejoinDirectDump) refused: %v", err)
	}
	dgWaitStarted(t, started)
	return gp
}

// dgEndB lets B's dump stub end and waits until B has released its own state. The wait is a read of the armed state
// under reseedMutex, which B's deferred release takes last: what B wrote before it is visible to the test after it.
func dgEndB(t *testing.T, r *arFixture, goPipe string) {
	t.Helper()
	f, err := os.OpenFile(goPipe, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.Write([]byte("x\n"))
	f.Close()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if armed, _, _ := dgState(r.fx.replica); armed == "" {
			return
		}
		time.Sleep(10 * time.Millisecond) // waiting for B's end only; the order of the scenario was fixed by the barriers
	}
	t.Fatal("B did not end")
}

// ---- the scenarios

// A runs and is cancelled while it is held inside its first statement; B (a direct rejoin) arms the replica; A goes on
// and ends. A must neither release B's state nor write over what is B's.
func TestDirectRejoinAfterCancelledArchiveJob_RunningJobEnds_DirectStateKept(t *testing.T) {
	r := arNew(t, false)
	srv := r.fx.replica
	rel, tickDone := dgRunA(t, r)
	_, G, _ := dgState(srv)
	t.Logf("%s", dgLine(r, "1. A running, held at its first statement"))
	if armed, _, _ := dgState(srv); armed != r.task {
		t.Fatalf("A is not armed for %s", r.task)
	}

	r.cancelEarlierRequest()
	t.Logf("%s", dgLine(r, "2. A cancelled, still unwinding"))
	if armed, gen, _ := dgState(srv); armed != "" || gen != G {
		t.Fatalf("after the cancel: armed=%q gen=%d (G=%d)", armed, gen, G)
	}

	drv := dgFakeDB(r)
	goPipe := dgArmB(t, r)
	armedB, genB, _ := dgState(srv)
	t.Logf("%s", dgLine(r, "3. B armed \"direct\", its dump stub runs"))
	t.Logf("   generation: G=%d before B, %d with B armed", G, genB)
	if armedB != "direct" {
		t.Fatalf("B did not arm the direct state: %q", armedB)
	}
	if genB == G {
		t.Errorf("a state armed by name did not take a new generation: still %d", genB)
	}
	entryBefore := r.entry() + "|" + r.entryResult()

	close(rel) // A goes on and ends: its real release and write paths run
	dgWaitClosed(t, tickDone, "A's tick")
	armedAfter, genAfter, _ := dgState(srv)
	t.Logf("%s", dgLine(r, "4. A ended, B's dump stub still blocked"))
	t.Logf("   A's log: %v", r.endLines())
	if armedAfter != "direct" {
		t.Errorf("A's end cleared B's direct state: IsReseeding=%q (generation %d), B's dump stub is still running", armedAfter, genAfter)
	}
	if after := r.entry() + "|" + r.entryResult(); after != entryBefore {
		t.Errorf("A wrote the task entry after B armed the replica: before [%s] after [%s]", entryBefore, after)
	}

	dgEndB(t, r, goPipe)
	if e := srv.JobResults.Get("direct"); e == nil || e.Done != 1 || e.State != 3 {
		t.Errorf("B did not end on its own path: %+v", e)
	}
	t.Logf("%s", dgLine(r, "5. B ended on its own path"))
	t.Logf("   statements sent to the fake database after the barrier: %d", len(drv.stmts))
}

// The dispatcher read A's armed task and passed the gate, A is cancelled, B arms "direct", the dispatcher goes on: it
// starts A's job, which finds the replica not armed for its task and ends with an error. That end must neither release
// B's state nor leave a failure mark that B's rejoin would read as its own.
func TestDirectRejoinAfterCancelledArchiveJob_DispatcherPassedTheGate_DirectStateKept(t *testing.T) {
	r := arNew(t, false)
	srv := r.fx.replica
	if err := r.fx.cluster.ReseedFromBackupID(srv, 100); err != nil {
		t.Fatalf("request A refused: %v", err)
	}
	_, G, _ := dgState(srv)
	t.Logf("%s", dgLine(r, "1. A published, armed"))

	atHook, proceed := make(chan struct{}), make(chan struct{})
	old := reseedDispatchHook
	reseedDispatchHook = func(s *ServerMonitor, task string) {
		if s == srv {
			close(atHook)
			<-proceed
		}
	}
	t.Cleanup(func() { reseedDispatchHook = old })
	tickDone := make(chan struct{})
	go func() { defer close(tickDone); r.tick() }()
	dgWaitClosed(t, atHook, "the dispatcher did not reach the hook")
	t.Logf("%s", dgLine(r, "2. dispatcher paused after reading A's task"))

	r.cancelEarlierRequest()
	t.Logf("%s", dgLine(r, "3. A cancelled, dispatcher still paused"))

	dgFakeDB(r)
	goPipe := dgArmB(t, r)
	armedB, genB, _ := dgState(srv)
	t.Logf("%s", dgLine(r, "4. B armed \"direct\", its dump stub runs"))
	t.Logf("   generation: G=%d before B, %d with B armed", G, genB)
	if armedB != "direct" {
		t.Fatalf("B not armed direct: %q", armedB)
	}

	close(proceed)
	dgWaitClosed(t, tickDone, "dispatcher tick")
	armedAfter, _, _ := dgState(srv)
	t.Logf("%s", dgLine(r, "5. dispatcher and A's job ended, B's stub blocked"))
	t.Logf("   A's log: %v", r.endLines())
	if armedAfter != "direct" {
		t.Errorf("A's end cleared B's direct state: IsReseeding=%q, B's dump stub is still running", armedAfter)
	}
	if v := srv.reseedLastError.Load(); v != nil {
		t.Errorf("A left a reseed failure mark that B's rejoin would read (ReseedFailedSince): %v", v)
	}
	if r.entryResult() != "cancelled by user" {
		t.Errorf("A rewrote its cancelled task entry: %q", r.entryResult())
	}

	dgEndB(t, r, goPipe)
	t.Logf("%s", dgLine(r, "6. B ended on its own path"))
}

// control: A is cancelled and ends, nobody arms the replica: the same end path releases, as before
func TestDirectRejoinAfterCancelledArchiveJob_Control_NoNewerState_AReleasesItself(t *testing.T) {
	r := arNew(t, false)
	srv := r.fx.replica
	dgStubs(t, r)
	rel, tickDone := dgRunA(t, r)
	_, G, _ := dgState(srv)
	t.Logf("%s", dgLine(r, "1. A running, held"))
	r.cancelEarlierRequest()
	t.Logf("%s", dgLine(r, "2. A cancelled, still unwinding"))
	dgFakeDB(r)
	close(rel)
	dgWaitClosed(t, tickDone, "A's tick")
	armed, gen, _ := dgState(srv)
	t.Logf("%s", dgLine(r, "3. A ended"))
	if armed != "" || gen != G {
		t.Errorf("control: armed=%q generation=%d (G=%d)", armed, gen, G)
	}
}

// control: the job of the current reservation, never cancelled, ends and releases its own reservation
func TestDirectRejoinAfterCancelledArchiveJob_Control_CurrentJobReleasesItself(t *testing.T) {
	r := arNew(t, false)
	srv := r.fx.replica
	dgStubs(t, r)
	rel, tickDone := dgRunA(t, r)
	_, G, _ := dgState(srv)
	t.Logf("%s", dgLine(r, "1. A running, held"))
	dgFakeDB(r)
	close(rel)
	dgWaitClosed(t, tickDone, "A's tick")
	armed, gen, _ := dgState(srv)
	t.Logf("%s", dgLine(r, "2. A ended"))
	if armed != "" || gen != G {
		t.Errorf("the job of the current reservation did not release it: armed=%q generation=%d (G=%d)", armed, gen, G)
	}
	if e := srv.JobResults.Get(r.task); e == nil || e.Done != 1 || e.State != 3 {
		t.Errorf("the job of the current reservation did not end its entry: %+v", e)
	}
}

// ---- the arming by name: the unit of the correction (not the direct-rejoin workflow)

func TestSetInReseedBackup_ArmingByNameTakesANewGeneration_ReleaseOfAnOlderOneLeavesIt(t *testing.T) {
	r := arNew(t, false)
	s := r.fx.replica
	line := func(label string) {
		armed, gen, _ := dgState(s)
		t.Logf("%-52s IsReseeding=%q reseedGen=%d", label, armed, gen)
	}
	ok, _, G := s.trySetInReseedBackupGen("reseedmysqldump", false)
	if !ok {
		t.Fatal("A could not reserve")
	}
	line("A reserved (generation G)")
	s.SetInReseedBackup("") // the cancel's release
	_, g1, _ := dgState(s)
	if g1 != G {
		t.Errorf("a release changed the generation: %d (G=%d)", g1, G)
	}
	for _, name := range []string{"direct", "reseedmysqldump"} { // the direct rejoin, and the staging reseed of a parent (the same task name as A's)
		s.SetInReseedBackup(name)
		line("armed by name: " + name)
		if _, gen, _ := dgState(s); gen == G {
			t.Errorf("%s: a state armed by name kept the generation %d", name, gen)
		}
		if s.reseedCurrent(G) || s.reseedHeldBy(name, G) {
			t.Errorf("%s: A's generation is still current", name)
		}
		if s.releaseReseedOf(G) {
			t.Errorf("%s: releaseReseedOf(G) released a state armed after A", name)
		}
		s.releaseReseedForJob(withReseedGen(context.Background(), G))
		if armed, _, _ := dgState(s); armed != name {
			t.Errorf("%s: releaseReseedForJob(G) cleared it: %q", name, armed)
		}
		var wrote bool
		if s.whileOwningReservation(G, name, "unit", func() { wrote = true }) || wrote {
			t.Errorf("%s: A's guarded write ran against a newer owner", name)
		}
		s.SetInReseedBackup("")
	}
	// arming the task that is already armed (a re-arm) is not a new owner
	s.SetInReseedBackup("direct")
	_, g2, _ := dgState(s)
	s.SetInReseedBackup("direct")
	if _, g2b, _ := dgState(s); g2b != g2 {
		t.Errorf("a re-arm of the same state took a new generation: %d then %d", g2, g2b)
	}
	s.SetInReseedBackup("")
	// a reservation still takes a new generation, and its own release works
	_, gBefore, _ := dgState(s)
	ok, _, G2 := s.trySetInReseedBackupGen("reseedmysqldump", false)
	if !ok || G2 != gBefore+1 {
		t.Fatalf("a reservation after the above: ok=%v generation %d (before %d)", ok, G2, gBefore)
	}
	if !s.releaseReseedOf(G2) {
		t.Error("the current reservation could not release itself")
	}
	line("the current reservation released itself")
}

// endLines: the lines of the cluster log that tell how A's job ended
func (r *arFixture) endLines() []string {
	var out []string
	for _, l := range strings.Split(r.log(), "\n") {
		if strings.Contains(l, "Fail of processing logical reseed") || strings.Contains(l, "ended after its reservation") ||
			strings.Contains(l, "refused before the restore") || strings.Contains(l, "Removed the staged copy") {
			if len(l) > 230 {
				l = l[:230]
			}
			out = append(out, l)
		}
	}
	return out
}
