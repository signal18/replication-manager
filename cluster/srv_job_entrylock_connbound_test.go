//go:build linux

package cluster

// The wait for a database connection under the entry lock (reseedEntryMu) of a server (#2398).
//
// In the jobs table mode ("sql", not PostgreSQL) two operations take a connection of the server while they hold reseedEntryMu:
// the publication of a request's task entry (storeReseedEntryHeldBy: the creation of the jobs table, then the insert: two
// acquisitions) and the close of a job's jobs-table row at its end (whileOwningReservation, closeLogicalReseedJobRow: one).
// Obtaining a connection has no context of its own (the driver's dial timeout, then its read timeout, an hour by default, for
// each read of the handshake): a server that accepts the connection and stalls the handshake held the lock of the server's
// cancels and publications for that long. Both waits are bounded by a connWaitBudget of reseedEntryConnWait
// (db-servers-connect-timeout) for the operation: it counts the time spent obtaining connections, not the statements.
//
// What is simulated: the stall, and the jobs table. The pool of the replica is given a fake database/sql driver. Its connector
// can wait, on the Nth connection it is asked for, until the context of the acquisition ends (a dial or a handshake that never
// answers), or delay every connection; the driver can delay every statement. Its jobs table is a small model of what the code
// under test reads and writes (an INSERT adds a row, a DELETE by id removes it, the cancel's UPDATE and WithdrawJobTask's UPDATE
// change the rows their WHERE clause names, the SELECT of jobInsertTask returns the task's last row): the number of rows an
// UPDATE affects is the number the model's rows give, never a constant. It is not MariaDB: it does not parse SQL, it recognises
// the statements of these code paths by their text, so what it shows is how replication-manager reacts to those predicates, not
// that a real server accepts the statements. The normal path of the jobs table mode runs on a server in the named regtest
// testReseedSQLJobsMode (publication, cancel, close of the row). No test reproduces a real connection or handshake stall.
//
// What is real: ReseedFromBackupID, storeReseedEntryHeldBy, whileOwningReservation, closeLogicalReseedJobRow, JobsCancelTasks, the
// reservations and their generations, the staged copy of an archived backup and its removal, the locks. A complete job (a
// restore) is not run: the end of a job is the pair of calls the dispatcher makes (cluster.go, launchLogicalReseed) on a
// reservation the test made.
//
// Ordering. A goroutine of a scenario is started by e.async and joined, with a bound, by the cleanup of the test before the hooks
// are put back; the stall of the connector is ended by the same cleanup, so a failing test does not leave a goroutine waiting.
// Where the order of two steps matters it is established by a channel or by the state of a lock (a cancel waiting for
// reseedEntryMu is told by reseedCancelWaitHook), not by a sleep. The only timing assertions are the ones about the bound itself
// (a stall must end at about reseedEntryConnWait: a window below it and one above it, wide enough for a loaded machine) and the
// one of SlowStatements, whose property is that statements take longer than the budget.

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
)

// ---- a recording fake database/sql driver with a model of the jobs table

type ebRow struct {
	id          int64
	task        string
	done, state int64
	result      string
	payload     string
}

type ebDriver struct {
	mu     sync.Mutex
	stmts  []string
	rows   []ebRow
	nextID int64
	delay  atomic.Int64 // nanoseconds every statement takes, but the sql_log_bin one of a new connection

	// the sql_log_bin=0 statement of a new connection, controlled apart from the others
	binlogDelay   atomic.Int64 // nanoseconds it takes (the context ends it)
	binlogCount   atomic.Int32 // how many were run
	binlogStallAt atomic.Int32 // the nth waits until its context ends, or the test lets it go
	binlogStalled chan struct{}
	binlogOnce    sync.Once
	binlogCtxErr  atomic.Value // the error the stalled one ended with
	release       chan struct{}

	opened, closed atomic.Int32 // driver connections opened and closed
	closeSig       chan struct{}
}

// armBinlogStall makes the sql_log_bin statement that comes skip+1 statements from now wait for its context.
func (d *ebDriver) armBinlogStall(skip int) {
	d.binlogStallAt.Store(d.binlogCount.Load() + int32(skip) + 1)
}

func (d *ebDriver) add(q string) {
	d.mu.Lock()
	d.stmts = append(d.stmts, strings.TrimSpace(q))
	d.mu.Unlock()
}

// count is the number of recorded statements that contain every one of the fragments.
func (d *ebDriver) count(frags ...string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	n := 0
	for _, s := range d.stmts {
		if ebHasAll(s, frags) {
			n++
		}
	}
	return n
}

// first is the position of the first recorded statement that contains every one of the fragments, -1 when there is none.
func (d *ebDriver) first(frags ...string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	for i, s := range d.stmts {
		if ebHasAll(s, frags) {
			return i
		}
	}
	return -1
}

func ebHasAll(s string, frags []string) bool {
	for _, f := range frags {
		if !strings.Contains(s, f) {
			return false
		}
	}
	return true
}

// row is the last row (highest id) of the task in the model.
func (d *ebDriver) row(task string) (ebRow, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	var best ebRow
	found := false
	for _, r := range d.rows {
		if r.task == task && (!found || r.id > best.id) {
			best, found = r, true
		}
	}
	return best, found
}

// seedOpenRow adds an open row (done 0, state 0) of the task: what an earlier job left open.
func (d *ebDriver) seedOpenRow(task string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.nextID++
	d.rows = append(d.rows, ebRow{id: d.nextID, task: task})
}

func (d *ebDriver) setState(task string, state int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for i := range d.rows {
		if d.rows[i].task == task {
			d.rows[i].state = state
		}
	}
}

func ebInt(v driver.Value) int64 {
	switch x := v.(type) {
	case int64:
		return x
	case int:
		return int64(x)
	}
	return 0
}

func ebStr(v driver.Value) string {
	switch x := v.(type) {
	case string:
		return x
	case []byte:
		return string(x)
	}
	return ""
}

type ebResult struct{ id, n int64 }

func (r ebResult) LastInsertId() (int64, error) { return r.id, nil }
func (r ebResult) RowsAffected() (int64, error) { return r.n, nil }

func (d *ebDriver) wait(ctx context.Context, t time.Duration) error {
	if t <= 0 {
		return nil
	}
	select {
	case <-time.After(t):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (d *ebDriver) pause(ctx context.Context, q string) error {
	if !strings.Contains(q, "sql_log_bin") {
		return d.wait(ctx, time.Duration(d.delay.Load()))
	}
	n := d.binlogCount.Add(1)
	if at := d.binlogStallAt.Load(); at != 0 && n == at {
		d.binlogOnce.Do(func() { close(d.binlogStalled) })
		select {
		case <-d.release:
		case <-ctx.Done():
			d.binlogCtxErr.Store(ctx.Err())
			return ctx.Err()
		case <-time.After(20 * time.Second): // a test that does not end the stall is not left hanging
			return errors.New("test: the stall was not ended within 20 s")
		}
	}
	return d.wait(ctx, time.Duration(d.binlogDelay.Load()))
}

var ebDeleteID = regexp.MustCompile(`WHERE ID = (\d+)`)

func (d *ebDriver) exec(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	if err := d.pause(ctx, q); err != nil {
		return nil, err
	}
	d.add(q)
	d.mu.Lock()
	defer d.mu.Unlock()
	switch {
	case strings.Contains(q, "INSERT INTO replication_manager_schema.jobs"):
		id := ebInt(args[0].Value)
		if id == 0 {
			d.nextID++
			id = d.nextID
		} else if id > d.nextID {
			d.nextID = id
		}
		r := ebRow{id: id, task: ebStr(args[1].Value)}
		if len(args) > 4 {
			r.payload = ebStr(args[4].Value)
		}
		d.rows = append(d.rows, r)
		return ebResult{id: id, n: 1}, nil
	case strings.Contains(q, "DELETE FROM replication_manager_schema.jobs WHERE ID = "):
		var id int64
		if m := ebDeleteID.FindStringSubmatch(q); m != nil {
			for _, c := range m[1] {
				id = id*10 + int64(c-'0')
			}
		}
		var kept []ebRow
		var n int64
		for _, r := range d.rows {
			if r.id == id {
				n++
				continue
			}
			kept = append(kept, r)
		}
		d.rows = kept
		return ebResult{n: n}, nil
	case strings.Contains(q, "SET done=1, state=5, result='cancelled by user' WHERE done=0 AND state=0 and task in"):
		return ebResult{n: d.cancel(args, func(r *ebRow) bool { return r.done == 0 && r.state == 0 })}, nil
	case strings.Contains(q, "SET done=1, state=5, result='cancelled by user' WHERE task in"):
		return ebResult{n: d.cancel(args, func(*ebRow) bool { return true })}, nil
	case strings.Contains(q, "SET done=1, state=?, result=?, end=NOW() WHERE task=? AND done=0 AND state=0"):
		// dbhelper.WithdrawJobTask: arguments state, result, task
		state, result, task := ebInt(args[0].Value), ebStr(args[1].Value), ebStr(args[2].Value)
		var n int64
		for i := range d.rows {
			if r := &d.rows[i]; r.task == task && r.done == 0 && r.state == 0 {
				r.done, r.state, r.result = 1, state, result
				n++
			}
		}
		return ebResult{n: n}, nil
	}
	return ebResult{n: 1}, nil // LOCK TABLES, UNLOCK TABLES, SET SESSION, CREATE ...: nothing modelled
}

// cancel applies the cancel of the tasks in args (the values of the IN list) to the rows that match.
func (d *ebDriver) cancel(args []driver.NamedValue, match func(*ebRow) bool) int64 {
	var n int64
	for _, a := range args {
		task := ebStr(a.Value)
		for i := range d.rows {
			if r := &d.rows[i]; r.task == task && match(r) {
				r.done, r.state, r.result = 1, 5, "cancelled by user"
				n++
			}
		}
	}
	return n
}

var ebTaskOfSelect = regexp.MustCompile(`WHERE task = '([^']*)'`)

func (d *ebDriver) query(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	if err := d.pause(ctx, q); err != nil {
		return nil, err
	}
	d.add(q)
	switch {
	case strings.Contains(q, "SELECT id, task, done, state FROM replication_manager_schema.jobs"):
		cols := []string{"id", "task", "done", "state"}
		if m := ebTaskOfSelect.FindStringSubmatch(q); m != nil {
			if r, ok := d.row(m[1]); ok {
				return &ebRows{cols: cols, data: [][]driver.Value{{r.id, r.task, r.done, r.state}}}, nil
			}
		}
		return &ebRows{cols: cols}, nil
	case strings.Contains(q, "SELECT COUNT"):
		return &ebRows{cols: []string{"c"}, data: [][]driver.Value{{int64(1)}}}, nil // the schema, the table and its columns exist
	}
	return &ebRows{}, nil
}

type ebRows struct {
	cols []string
	data [][]driver.Value
	i    int
}

func (r *ebRows) Columns() []string { return r.cols }
func (r *ebRows) Close() error      { return nil }
func (r *ebRows) Next(dest []driver.Value) error {
	if r.i >= len(r.data) {
		return io.EOF
	}
	copy(dest, r.data[r.i])
	r.i++
	return nil
}

type ebConn struct{ d *ebDriver }

func (ebConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("fake driver: no prepare") }
func (c ebConn) Close() error {
	c.d.closed.Add(1)
	select {
	case c.d.closeSig <- struct{}{}:
	default:
	}
	return nil
}
func (ebConn) Begin() (driver.Tx, error) { return nil, errors.New("fake driver: no transaction") }
func (c ebConn) ExecContext(ctx context.Context, q string, a []driver.NamedValue) (driver.Result, error) {
	return c.d.exec(ctx, q, a)
}
func (c ebConn) QueryContext(ctx context.Context, q string, a []driver.NamedValue) (driver.Rows, error) {
	return c.d.query(ctx, q, a)
}

// ebConnector hands out the fake connection. armStall(k) makes the connection that comes k+1 connections from now wait until the
// context of its acquisition ends (a dial or a handshake that never answers), or until the test lets it go.
type ebConnector struct {
	d         *ebDriver
	connects  atomic.Int32
	stallAt   atomic.Int32
	stalled   chan struct{} // closed when a connection began to stall
	stalledMu sync.Once
	release   chan struct{}
	releaseMu sync.Once
	ctxErr    atomic.Value // the error the stalled connection returned
	connDelay atomic.Int64 // nanoseconds every connection takes (the context ends the wait)
	delayNext atomic.Int64 // nanoseconds the next connection only takes
}

func newEbConnector() *ebConnector {
	rel := make(chan struct{})
	d := &ebDriver{release: rel, binlogStalled: make(chan struct{}), closeSig: make(chan struct{}, 256)}
	return &ebConnector{d: d, stalled: make(chan struct{}), release: rel}
}

func (c *ebConnector) letGo() { c.releaseMu.Do(func() { close(c.release) }) }

func (c *ebConnector) armStall(skip int) { c.stallAt.Store(c.connects.Load() + int32(skip) + 1) }

func (c *ebConnector) Connect(ctx context.Context) (driver.Conn, error) {
	n := c.connects.Add(1)
	t := time.Duration(c.connDelay.Load())
	if once := time.Duration(c.delayNext.Swap(0)); once > 0 {
		t = once
	}
	if t > 0 {
		select {
		case <-time.After(t):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if at := c.stallAt.Load(); at != 0 && n == at {
		c.stalledMu.Do(func() { close(c.stalled) })
		select {
		case <-c.release:
		case <-ctx.Done():
			c.ctxErr.Store(ctx.Err())
			return nil, ctx.Err()
		case <-time.After(20 * time.Second): // a test that does not end the stall is not left hanging
			return nil, errors.New("test: the stall was not ended within 20 s")
		}
	}
	c.d.opened.Add(1)
	return ebConn{c.d}, nil
}
func (c *ebConnector) Driver() driver.Driver { return ebDrv{c.d} }

type ebDrv struct{ d *ebDriver }

func (p ebDrv) Open(string) (driver.Conn, error) { return ebConn{p.d}, nil }

// ---- the scenario

type ebRun struct {
	t        *testing.T
	r        *arFixture
	s        *ServerMonitor
	c        *ebConnector
	wait     time.Duration
	wg       sync.WaitGroup
	restores []func()

	// binlog: the stall of the scenario is in the sql_log_bin=0 statement of the connection, after the connection took
	// binlogConnTime to be obtained, instead of in the connection itself
	binlog bool
}

// binlogConnTime is what a connection takes before its sql_log_bin statement stalls, in the scenarios of that stage: more than half
// of the budget of one second and less than its JobTimeout, so that the budget ends the statement before its own timeout would.
const binlogConnTime = 600 * time.Millisecond

// arm starts the stall of the scenario, from a seam under the entry lock: in the connection (skip: how many pass first) or, in
// the binlog stage, in the sql_log_bin statement of the next connection.
func (e *ebRun) arm(skip int) {
	if e.binlog {
		e.c.delayNext.Store(int64(binlogConnTime)) // the connection of the operation only: a cancel that follows is not slowed
		e.c.d.armBinlogStall(skip)
		return
	}
	e.c.armStall(skip)
}

// waitStalled waits until the operation under the entry lock is inside the stall.
func (e *ebRun) waitStalled(what string) {
	e.t.Helper()
	ch := e.c.stalled
	if e.binlog {
		ch = e.c.d.binlogStalled
	}
	ebRecv(e.t, ch, 5*time.Second, what)
}

// upper is the latest an operation stalled in the scenario may end, after its stall began: the bound and a second for the
// connection stage; in the binlog stage the bound and 400 ms, because the property is that the budget ends the statement at
// about the bound where its own JobTimeout (one second after the 600 ms of the connection) would end it at 1.6 s.
func (e *ebRun) upper() time.Duration {
	if e.binlog {
		return e.wait + 400*time.Millisecond
	}
	return e.wait + time.Second
}

// deadlineSeen: the stalled connection or statement ended with the deadline of the budget.
func (e *ebRun) deadlineSeen() bool {
	for _, v := range []any{e.c.ctxErr.Load(), e.c.d.binlogCtxErr.Load()} {
		if err, _ := v.(error); errors.Is(err, context.DeadlineExceeded) {
			return true
		}
	}
	return false
}

// poolEmpty waits, bounded, until the pool of the replica holds no connection, in use or idle (the pool keeps none idle: noIdle):
// every connection an operation opened, prepared or not, was closed. Returns the pool's last count.
func (e *ebRun) poolEmpty() bool {
	e.t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		if st := e.s.Conn.Stats(); st.OpenConnections == 0 {
			return true
		}
		select {
		case <-e.c.d.closeSig:
		case <-deadline:
			st := e.s.Conn.Stats()
			e.t.Errorf("the pool still holds connections: open %d, in use %d, idle %d", st.OpenConnections, st.InUse, st.Idle)
			return false
		}
	}
}

// ebNew: the archive fixture of the other tests (backup 100 only in its archive, 200 local), a jobs mode, a connector the test
// can stall, a bound of one second (db-servers-connect-timeout = 1).
//
// The one cleanup of the test, in this order: the stall is ended, the goroutines of the scenario are joined (bounded: a
// goroutine that does not end is reported), then the package-level hooks the test set are put back.
func ebNew(t *testing.T, mode string) *ebRun {
	t.Helper()
	r := arNew(t, false)
	cl := r.fx.cluster
	cl.Conf.SchedulerJobsMode = mode
	cl.Conf.MonitorScheduler = true
	cl.Conf.Timeout = 1
	c := newEbConnector()
	r.fx.replica.Conn = sqlx.NewDb(sql.OpenDB(c), "mysql")
	e := &ebRun{t: t, r: r, s: r.fx.replica, c: c, wait: r.fx.replica.reseedEntryConnWait()}
	t.Cleanup(func() {
		c.letGo()
		joined := make(chan struct{})
		go func() { e.wg.Wait(); close(joined) }()
		select {
		case <-joined:
		case <-time.After(20 * time.Second):
			t.Errorf("a goroutine of the scenario did not end")
		}
		for i := len(e.restores) - 1; i >= 0; i-- {
			e.restores[i]()
		}
	})
	return e
}

// ebHook sets a package-level test seam for the test and puts the old value back after the goroutines are joined.
func ebHook[T any](e *ebRun, p *T, v T) {
	old := *p
	e.restores = append(e.restores, func() { *p = old })
	*p = v
}

// async runs f in a goroutine the cleanup of the test joins.
func (e *ebRun) async(f func()) {
	e.wg.Add(1)
	go func() { defer e.wg.Done(); f() }()
}

// noIdle: the pool keeps no idle connection, every acquisition opens one (as a server whose connections are all in use or
// were closed would make it).
func (e *ebRun) noIdle() { e.s.Conn.SetMaxIdleConns(0) }

// ebRecv waits for ch to deliver, for at most d.
func ebRecv[T any](t *testing.T, ch <-chan T, d time.Duration, what string) (T, bool) {
	t.Helper()
	select {
	case v := <-ch:
		return v, true
	case <-time.After(d):
		var zero T
		t.Errorf("%s: no answer within %s", what, d)
		return zero, false
	}
}

func lockIsFree(m *sync.Mutex) bool {
	if m.TryLock() {
		m.Unlock()
		return true
	}
	return false
}

func ebStageDirs(t *testing.T, dir string) []string {
	t.Helper()
	m, err := filepath.Glob(filepath.Join(dir, archiveStageWorkPrefix+"*"))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// ebCancel starts a cancel of the task and returns once it waits for the entry lock (it has opened its own connection before:
// that is the order of the cancel). The channel delivers its result.
func (e *ebRun) ebCancel(force bool, task string) <-chan error {
	e.t.Helper()
	waiting := make(chan struct{}, 8)
	ebHook(e, &reseedCancelWaitHook, func(*ServerMonitor) { waiting <- struct{}{} })
	done := make(chan error, 1)
	e.async(func() { done <- e.s.JobsCancelTasks(force, task) })
	if _, ok := ebRecv(e.t, waiting, 5*time.Second, "the cancel did not reach the entry lock"); !ok {
		e.t.FailNow()
	}
	return done
}

// ebCancelNow is a cancel run to its end, when the entry lock is free.
func (e *ebRun) ebCancelNow(force bool, task string) error {
	e.t.Helper()
	ch := make(chan error, 1)
	e.async(func() { ch <- e.s.JobsCancelTasks(force, task) })
	err, _ := ebRecv(e.t, ch, 10*time.Second, "the cancel")
	return err
}

// stallAtPublication arms the stall of the (skip+1)th connection from now, once, from the seam of the publication: the stall
// starts only once the entry lock is held. The channel tells the seam was reached, with the time.
func (e *ebRun) stallAtPublication(skip int) <-chan time.Time {
	at := make(chan time.Time, 1)
	var once atomic.Bool
	ebHook(e, &reseedPublishHook, func(*ServerMonitor, string) {
		if once.CompareAndSwap(false, true) {
			e.arm(skip)
			at <- time.Now()
		}
	})
	return at
}

// stallAtEndOfJob is stallAtPublication for the guarded write of a job's end.
func (e *ebRun) stallAtEndOfJob(skip int) <-chan time.Time {
	at := make(chan time.Time, 1)
	var once atomic.Bool
	ebHook(e, &reseedEntryWriteHook, func(*ServerMonitor, string, string) {
		if once.CompareAndSwap(false, true) {
			e.arm(skip)
			at <- time.Now()
		}
	})
	return at
}

// publicationTimedOut checks what a publication that waited out its bound looks like: the error, the time, and that nothing
// was stored. t0 is the time the seam armed the stall.
func (e *ebRun) publicationTimedOut(err error, t0 time.Time, task string) {
	t := e.t
	t.Helper()
	if err == nil {
		t.Errorf("the publication succeeded although its connection never came")
	} else if !strings.Contains(err.Error(), "can't connect") {
		t.Errorf("the publication failed, but not on its connection: %v", err)
	}
	// the stalled connection ends with the deadline of the budget. Window: not before 80% of the bound, not after the bound
	// and a second (scheduling, the statements of the cancel that ran meanwhile)
	if el := time.Since(t0); el < e.wait*8/10 || el > e.upper() {
		t.Errorf("the publication ended after %s, expected about the bound %s (at most %s)", el, e.wait, e.upper())
	}
	if !e.deadlineSeen() {
		t.Errorf("the stalled connection or statement did not end with the deadline of the budget")
	}
	if n := e.c.d.count("INSERT INTO replication_manager_schema.jobs"); n != 0 {
		t.Errorf("%d INSERT(s) into the jobs table by a publication that never had its connection", n)
	}
	if en := e.s.JobResults.Get(task); en != nil {
		t.Errorf("a task entry exists after the failed publication: %+v", en)
	}
}

// ---- A. the budget: what it counts, what it bounds

// The first acquisition of the publication (the creation of the table) stalls: the publication ends at about the bound, not at
// twice the bound: the budget is spent when the second acquisition (the insert) begins, which fails at once.
func TestEntryConnBudget_FirstAcquisitionStalled_PublicationEndsAtTheBound(t *testing.T) {
	e := ebNew(t, "sql")
	s, task := e.s, e.r.task
	at := e.stallAtPublication(0)
	done := make(chan error, 1)
	e.async(func() { done <- e.r.fx.cluster.ReseedFromBackupID(s, 100) }) // 100 is kept only in the archive: a staged copy
	t0, ok := ebRecv(t, at, 10*time.Second, "the publication did not reach its lock-held point")
	if !ok {
		return
	}
	ebRecv(t, e.c.stalled, 5*time.Second, "the publication did not reach its connection")
	if lockIsFree(&s.reseedEntryMu) {
		t.Fatalf("the entry lock is not held while the publication waits for its connection: not the scenario tested")
	}
	err, _ := ebRecv(t, done, e.wait+5*time.Second, "the request")
	e.publicationTimedOut(err, t0, task)
	if !lockIsFree(&s.reseedEntryMu) {
		t.Errorf("the entry lock is still held after the request returned")
	}
	if got := ebStageDirs(t, e.r.fx.dir); len(got) != 0 {
		t.Errorf("staged copy left after the failed publication: %v", got)
	}
}

// The second acquisition (the insert) stalls, the first (the table) was instant: the second gets what is left of the budget and
// ends at about the bound, the publication stores nothing. Without an idle connection in the pool each acquisition opens one.
func TestEntryConnBudget_SecondAcquisitionStalled_BoundedInAll(t *testing.T) {
	e := ebNew(t, "sql")
	e.noIdle()
	s, task := e.s, e.r.task
	at := e.stallAtPublication(1) // the connection of the table creation passes, the one of the insert stalls
	done := make(chan error, 1)
	e.async(func() { done <- e.r.fx.cluster.ReseedFromBackupID(s, 200) })
	t0, ok := ebRecv(t, at, 10*time.Second, "the publication did not reach its lock-held point")
	if !ok {
		return
	}
	ebRecv(t, e.c.stalled, 5*time.Second, "the insert did not reach its connection")
	if n := e.c.connects.Load(); n < 2 {
		t.Errorf("only %d connection(s) were asked for: the stall was not on the second acquisition", n)
	}
	err, _ := ebRecv(t, done, e.wait+5*time.Second, "the request")
	e.publicationTimedOut(err, t0, task)
	if armed, _, _ := dgState(s); armed != "" {
		t.Errorf("the request left the replica armed with %q", armed)
	}
}

// What the statements between the two acquisitions take is not taken off the budget: here the four statements of the table
// preparation take 400 ms each, 1.6 s against a budget of one second, and the connector is healthy. With one deadline taken
// when the publication began (the first candidate), the insert's acquisition found the deadline gone and the publication failed
// although its connection was free. The time is the property: a statement must take longer than the budget.
func TestEntryConnBudget_SlowStatementsDoNotConsumeTheConnectionBudget(t *testing.T) {
	e := ebNew(t, "sql")
	s, task := e.s, e.r.task
	e.c.d.delay.Store(int64(400 * time.Millisecond))
	start := time.Now()
	if err := e.r.fx.cluster.ReseedFromBackupID(s, 200); err != nil {
		t.Fatalf("the request, whose connections came at once: %v", err)
	}
	if el := time.Since(start); el <= e.wait {
		t.Fatalf("the publication took %s, not more than the budget %s: the statements were not slow enough to test the property", el, e.wait)
	}
	if n := e.c.d.count("INSERT INTO replication_manager_schema.jobs"); n != 1 {
		t.Errorf("%d INSERT(s) into the jobs table, expected 1", n)
	}
	if r, ok := e.c.d.row(task); !ok || r.done != 0 || r.state != 0 {
		t.Errorf("the open row of the task is missing in the model: %+v %v", r, ok)
	}
}

// The budget, by itself: an acquisition takes off what it took; a spent budget fails without a connection attempt; nil is no bound.
func TestConnWaitBudget_Accounting(t *testing.T) {
	e := ebNew(t, "sql")
	e.noIdle()
	s := e.s
	e.c.connDelay.Store(int64(300 * time.Millisecond))
	b := &connWaitBudget{left: time.Second}
	conn, err := b.get(s, s.Conn)
	if err != nil {
		t.Fatalf("an acquisition inside the budget: %v", err)
	}
	conn.Close()
	if b.left > 800*time.Millisecond || b.left < 300*time.Millisecond {
		t.Errorf("after a connection that took 300 ms, %s of 1s are left", b.left)
	}
	before := e.c.connects.Load()
	spent := &connWaitBudget{}
	if _, err := spent.get(s, s.Conn); err == nil || !strings.Contains(err.Error(), "context deadline exceeded") {
		t.Errorf("a spent budget: %v, expected the deadline error", err)
	}
	if after := e.c.connects.Load(); after != before {
		t.Errorf("a spent budget still asked for a connection")
	}
	var none *connWaitBudget
	conn, err = none.get(s, s.Conn)
	if err != nil {
		t.Fatalf("a nil budget: %v", err)
	}
	conn.Close()
}

// ---- the preparation of one connection: GetConnNoBinlogCtx and the budget, with the three durations told apart

// newPrepRun is a replica whose pool keeps no idle connection, for the tests of the preparation by itself.
func newPrepRun(t *testing.T) *ebRun {
	e := ebNew(t, "sql")
	e.noIdle()
	return e
}

// A connection obtained at 600 ms of a budget of one second, then a sql_log_bin statement that never answers: the preparation ends
// when the remaining budget ends, at about one second, not at 600 ms plus the statement's own JobTimeout (1.6 s). It returns no
// connection, the budget is spent, the connection is closed, and nothing is left in the pool. 350 ms of tolerance on the end
// time: it has to tell 1.0 s from 1.6 s on a loaded machine.
func TestConnPrep_SessionStatementStalledNearTheBudgetEnd_EndsAtTheBudget(t *testing.T) {
	e := newPrepRun(t)
	s := e.s
	e.c.connDelay.Store(int64(binlogConnTime))
	e.c.d.armBinlogStall(0)
	b := &connWaitBudget{left: time.Second}
	start := time.Now()
	conn, err := b.get(s, s.Conn)
	el := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "Error disabling binlog") {
		t.Fatalf("the preparation: %v, expected the failure of the sql_log_bin statement", err)
	}
	if conn != nil {
		t.Errorf("a connection was returned by a preparation that failed")
		conn.Close()
	}
	if el < 900*time.Millisecond || el > 1350*time.Millisecond {
		t.Errorf("the preparation took %s, expected about the budget (1 s): the statement ended by its own JobTimeout would make it 1.6 s", el)
	}
	if got, _ := e.c.d.binlogCtxErr.Load().(error); !errors.Is(got, context.DeadlineExceeded) {
		t.Errorf("the statement ended with %v, expected the deadline", got)
	}
	if b.left != 0 {
		t.Errorf("%s left of a budget the statement spent", b.left)
	}
	if o, c := e.c.d.opened.Load(), e.c.d.closed.Load(); o != 1 || !e.poolEmpty() || e.c.d.closed.Load() != o {
		t.Errorf("connections opened %d, closed %d: the connection of the failed preparation was not discarded", o, c)
	}
}

// A JobTimeout shorter than the remaining budget ends the statement first: the earlier deadline wins, and the unspent budget stays.
func TestConnPrep_JobTimeoutEarlierThanTheBudget_StillApplies(t *testing.T) {
	e := newPrepRun(t)
	s := e.s
	ebHook(e, &JobTimeout, 300*time.Millisecond)
	e.c.d.armBinlogStall(0)
	b := &connWaitBudget{left: 3 * time.Second}
	start := time.Now()
	conn, err := b.get(s, s.Conn)
	el := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "Error disabling binlog") || conn != nil {
		t.Fatalf("the preparation: %v (connection %v), expected the failure of the sql_log_bin statement", err, conn)
	}
	if el < 250*time.Millisecond || el > 900*time.Millisecond {
		t.Errorf("the preparation took %s, expected the JobTimeout (300 ms), not the budget (3 s)", el)
	}
	if b.left < 2*time.Second || b.left > 2800*time.Millisecond {
		t.Errorf("%s left of a budget of 3 s after a statement that took 300 ms", b.left)
	}
	if !e.poolEmpty() {
		t.Errorf("the connection of the failed preparation was not discarded")
	}
}

// The normal path: a connection and its statement take 400 ms, the budget is one second. The second preparation uses what is left;
// a third does not fit and fails without opening a connection, having been given the little that is left.
func TestConnPrep_NormalPath_SecondPreparationUsesTheRemainingBudget(t *testing.T) {
	e := newPrepRun(t)
	s := e.s
	e.c.connDelay.Store(int64(300 * time.Millisecond))
	e.c.d.binlogDelay.Store(int64(100 * time.Millisecond))
	b := &connWaitBudget{left: time.Second}
	for i := 1; i <= 2; i++ {
		conn, err := b.get(s, s.Conn)
		if err != nil {
			t.Fatalf("preparation %d, inside the budget: %v", i, err)
		}
		conn.Close()
	}
	if b.left <= 0 || b.left > 300*time.Millisecond {
		t.Errorf("%s left after two preparations of 400 ms in a budget of one second, expected about 200 ms", b.left)
	}
	opened := e.c.d.opened.Load()
	if conn, err := b.get(s, s.Conn); err == nil {
		conn.Close()
		t.Errorf("a third preparation of 400 ms fitted in the 200 ms that were left")
	}
	if opened != 2 || !e.poolEmpty() {
		t.Errorf("connections opened %d, expected 2 before the third", opened)
	}
}

// The statements between two preparations do not use the budget: three statements of 400 ms (1.2 s) on the first connection,
// then the second preparation succeeds and the budget is what the two preparations took, not what the statements took.
func TestConnPrep_InterveningStatementsDoNotConsumeTheBudget(t *testing.T) {
	e := newPrepRun(t)
	s := e.s
	b := &connWaitBudget{left: time.Second}
	conn, err := b.get(s, s.Conn)
	if err != nil {
		t.Fatalf("the first preparation: %v", err)
	}
	e.c.d.delay.Store(int64(400 * time.Millisecond))
	for i := 0; i < 3; i++ {
		if _, err := s.ConnExecQueryWithTimeout(conn.Conn, JobTimeout, "/* intervening */ SELECT 1"); err != nil {
			t.Fatalf("statement %d: %v", i, err)
		}
	}
	conn.Close()
	if b.left < 900*time.Millisecond {
		t.Errorf("%s left of one second after 1.2 s of statements and an instant preparation: the statements were charged", b.left)
	}
	conn, err = b.get(s, s.Conn)
	if err != nil {
		t.Fatalf("the second preparation, after the slow statements: %v", err)
	}
	conn.Close()
}

// The wrapper the other callers use passes no deadline: a connection that takes longer than any budget still comes, and a
// sql_log_bin statement that never answers ends at its own JobTimeout (one second), as on the head. The new parent context
// changes nothing for them.
func TestConnPrep_UnboundedWrapper_KeepsItsSemantics(t *testing.T) {
	e := newPrepRun(t)
	s := e.s
	e.c.connDelay.Store(int64(1500 * time.Millisecond)) // longer than the one-second budget of the fixture and than JobTimeout
	start := time.Now()
	conn, err := s.GetConnNoBinlog(s.Conn)
	if err != nil {
		t.Fatalf("GetConnNoBinlog with a slow connection: %v", err)
	}
	conn.Close()
	if el := time.Since(start); el < 1400*time.Millisecond {
		t.Errorf("the connection came after %s: it was cut short", el)
	}
	e.c.connDelay.Store(0)
	e.c.d.armBinlogStall(0)
	start = time.Now()
	conn, err = s.GetConnNoBinlog(s.Conn)
	el := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "Error disabling binlog") || conn != nil {
		t.Fatalf("GetConnNoBinlog with a stalled statement: %v (connection %v)", err, conn)
	}
	if el < 900*time.Millisecond || el > 1500*time.Millisecond {
		t.Errorf("the statement ended after %s, expected its JobTimeout (1 s)", el)
	}
	if !e.poolEmpty() {
		t.Errorf("the connection of the failed preparation was not discarded")
	}
	// the context variant given a context without a deadline is the same function
	e.c.d.armBinlogStall(0)
	start = time.Now()
	if conn, err = s.GetConnNoBinlogCtx(context.Background(), s.Conn); err == nil || conn != nil {
		t.Fatalf("GetConnNoBinlogCtx(Background) with a stalled statement: %v (connection %v)", err, conn)
	}
	if el := time.Since(start); el < 900*time.Millisecond || el > 1500*time.Millisecond {
		t.Errorf("the statement ended after %s, expected its JobTimeout (1 s)", el)
	}
}

// ---- the normal paths and the controls

func TestEntryConnBudget_NormalPath_PublishesAndCloses(t *testing.T) {
	e := ebNew(t, "sql")
	s, task := e.s, e.r.task
	gen := e.publishedJob()
	if s.JobResults.Get(task) == nil {
		t.Fatalf("no task entry after the publication")
	}
	if !s.whileOwningReservation(gen, task, "jobs row", func() { s.closeLogicalReseedJobRow(task, nil) }) {
		t.Errorf("the end of the job did not run on its own reservation")
	}
	if r, _ := e.c.d.row(task); r.done != 1 {
		t.Errorf("the jobs row was not closed in the model: %+v", r)
	}
	if !lockIsFree(&s.reseedEntryMu) {
		t.Errorf("the entry lock is held after the normal path")
	}
}

// A connection that comes inside the bound, while a cancel waits for the lock: the publication stores its entry, the cancel that
// waited runs after it and finds the row the publication inserted. No sleep: the connection is let go once the cancel waits.
func TestEntryConnBudget_StallEndsInsideTheBound_PublicationStoresAndTheCancelFollows(t *testing.T) {
	e := ebNew(t, "sql")
	s, task := e.s, e.r.task
	at := e.stallAtPublication(0)
	reqDone := make(chan error, 1)
	e.async(func() { reqDone <- e.r.fx.cluster.ReseedFromBackupID(s, 200) })
	if _, ok := ebRecv(t, at, 10*time.Second, "the publication did not reach its lock-held point"); !ok {
		return
	}
	ebRecv(t, e.c.stalled, 5*time.Second, "the publication did not reach its connection")
	cancelDone := e.ebCancel(false, task) // returns once the cancel waits behind the publication
	e.c.letGo()
	if err, ok := ebRecv(t, reqDone, e.wait+5*time.Second, "the request"); ok && err != nil {
		t.Errorf("the request, whose connection came inside the bound: %v", err)
	}
	ebRecv(t, cancelDone, 5*time.Second, "the cancel")
	ins := e.c.d.first("INSERT INTO replication_manager_schema.jobs")
	upd := e.c.d.first("SET done=1, state=5, result='cancelled by user'")
	if ins < 0 || upd < 0 || upd < ins {
		t.Errorf("the cancel did not run after the publication stored its job: INSERT at %d, the cancel's UPDATE at %d", ins, upd)
	}
	// the cancel's UPDATE changes the row the publication inserted, in the model
	if r, _ := e.c.d.row(task); r.done != 1 || r.state != 5 {
		t.Errorf("the row of the publication was not cancelled in the model: %+v", r)
	}
	if armed, _, _ := dgState(s); armed != "" {
		t.Errorf("the cancel, ordered after the publication, left the reservation armed (%q)", armed)
	}
}

// Control: the API jobs mode takes no connection under the lock, with or without the fix.
func TestEntryConnBudget_APIJobsMode_Control_NoConnectionUnderTheLock(t *testing.T) {
	e := ebNew(t, "api")
	s := e.s
	e.c.armStall(0) // would stall the first connection: none is made
	if err := e.r.fx.cluster.ReseedFromBackupID(s, 200); err != nil {
		t.Fatalf("the request in API jobs mode: %v", err)
	}
	_, gen, _ := dgState(s)
	s.whileOwningReservation(gen, e.r.task, "jobs row", func() { s.closeLogicalReseedJobRow(e.r.task, nil) })
	select {
	case <-e.c.stalled:
		t.Errorf("a connection was opened under the entry lock in API jobs mode")
	default:
	}
	if n := e.c.connects.Load(); n != 0 {
		t.Errorf("%d connection(s) opened in API jobs mode", n)
	}
	if !lockIsFree(&s.reseedEntryMu) {
		t.Errorf("the entry lock is held")
	}
}

// ---- B. the end of a job whose connection stalls: the row stays open, and what recovers it

// publishedJob makes the state of a request whose job is published and not started: the reservation, the task entry and the open
// row (the real request, a local backup), and returns the generation of the reservation.
func (e *ebRun) publishedJob() uint64 {
	e.t.Helper()
	if err := e.r.fx.cluster.ReseedFromBackupID(e.s, 200); err != nil {
		e.t.Fatalf("the request: %v", err)
	}
	armed, gen, publishing := dgState(e.s)
	if armed != e.r.task || publishing {
		e.t.Fatalf("after the publication the replica is armed with %q (publishing %v)", armed, publishing)
	}
	if r, ok := e.c.d.row(e.r.task); !ok || r.done != 0 || r.state != 0 {
		e.t.Fatalf("the open row of the job is missing in the model: %+v %v", r, ok)
	}
	return gen
}

// endOfJobStalled runs the close of the row of the job of generation gen under its reservation, as the dispatcher does, with its
// connection stalled. The channel tells when the close returned; cancel, when given, is started while the close waits.
func (e *ebRun) endOfJobStalled(gen uint64, cancel func() <-chan error) (closeReturned <-chan bool, t0 time.Time, cancelDone <-chan error) {
	e.t.Helper()
	at := e.stallAtEndOfJob(0)
	ret := make(chan bool, 1)
	e.async(func() {
		ret <- e.s.whileOwningReservation(gen, e.r.task, "jobs row", func() { e.s.closeLogicalReseedJobRow(e.r.task, nil) })
	})
	t0, ok := ebRecv(e.t, at, 10*time.Second, "the end of the job did not reach its lock-held point")
	if !ok {
		e.t.FailNow()
	}
	e.waitStalled("the end of the job did not reach its stall")
	if lockIsFree(&e.s.reseedEntryMu) {
		e.t.Fatalf("the entry lock is not held while the end of the job waits for its connection")
	}
	if cancel != nil {
		cancelDone = cancel()
	}
	return ret, t0, cancelDone
}

func (e *ebRun) endOfJobBounded(ret <-chan bool, t0 time.Time) {
	e.t.Helper()
	ran, _ := ebRecv(e.t, ret, e.wait+5*time.Second, "the end of the job")
	if !ran {
		e.t.Errorf("the close did not run although its reservation was current")
	}
	if el := time.Since(t0); el < e.wait*8/10 || el > e.upper() {
		e.t.Errorf("the end of the job ended after %s, expected about the bound %s (at most %s)", el, e.wait, e.upper())
	}
	if !e.deadlineSeen() {
		e.t.Errorf("the stalled connection or statement did not end with the deadline of the budget")
	}
	if n := e.c.d.count("SET done=1, state=?, result=?, end=NOW() WHERE task=? AND done=0 AND state=0"); n != 0 {
		e.t.Errorf("the close reached the jobs table (%d statement(s)) although its connection never came", n)
	}
}

// What the timeout leaves, and what clears it (the documentation says only this). No cancel: the close timed out, the job
// released its reservation as its restore function does; the row stays open in the model; the next request is refused on it;
// the cancel that is not forced closes it while the row is in state 0; a row in a later state needs the forced cancel (the one
// the API takes with a task name).
func TestEntryConnBudget_EndOfJobTimeout_RowStaysOpen_NextRequestRefused_CancelPredicates(t *testing.T) {
	e := ebNew(t, "sql")
	s, task := e.s, e.r.task
	gen := e.publishedJob()
	ret, t0, _ := e.endOfJobStalled(gen, nil)
	e.endOfJobBounded(ret, t0)
	if !lockIsFree(&s.reseedEntryMu) {
		t.Errorf("the entry lock is held after the end of the job returned")
	}
	if !s.releaseReseedOf(gen) { // the restore function of the job, after the close
		t.Fatalf("the job's reservation was not current at its release")
	}
	if r, _ := e.c.d.row(task); r.done != 0 || r.state != 0 {
		t.Fatalf("the row is not open after the timed out close: %+v", r)
	}
	// the next request: reserves, publishes, and is refused on the open row; its own reservation is released
	err := e.r.fx.cluster.ReseedFromBackupID(s, 200)
	if err == nil || !strings.Contains(err.Error(), "still open in the jobs table") {
		t.Fatalf("the next request after a close that timed out: %v, expected the refusal on the open row", err)
	}
	if armed, _, _ := dgState(s); armed != "" {
		t.Errorf("the refused request left the replica armed with %q", armed)
	}
	// a cancel that is not forced: the predicate done=0 AND state=0 holds for the row of state 0
	if err := e.ebCancelNow(false, task); err != nil {
		t.Fatalf("the cancel: %v", err)
	}
	if r, _ := e.c.d.row(task); r.done != 1 || r.state != 5 {
		t.Errorf("the cancel did not close a row of state 0 in the model: %+v", r)
	}
	// a row in a later state (the model: state 1) is not matched by the cancel that is not forced, and is by the forced one
	if err := e.r.fx.cluster.ReseedFromBackupID(s, 200); err != nil {
		t.Fatalf("the request after the cancel closed the row: %v", err)
	}
	e.c.d.setState(task, 1)
	if err := e.ebCancelNow(false, task); err != nil {
		t.Fatalf("the cancel (not forced): %v", err)
	}
	if r, _ := e.c.d.row(task); r.done != 0 || r.state != 1 {
		t.Errorf("the cancel that is not forced changed a row of state 1: %+v", r)
	}
	if err := e.ebCancelNow(true, task); err != nil {
		t.Fatalf("the cancel (forced): %v", err)
	}
	if r, _ := e.c.d.row(task); r.done != 1 || r.state != 5 {
		t.Errorf("the forced cancel did not close the row of state 1 in the model: %+v", r)
	}
}

// The end of a job times out while a cancel waits, then a newer request publishes; the old job's late attempts change nothing.
func TestEntryConnBudget_EndOfJobTimeout_CancelAndNewerOwner_OldJobCannotTouchIt(t *testing.T) {
	endOfJobTimeoutNewerOwner(t, false)
}

// The same, with the stall in the sql_log_bin=0 statement of the close's connection, 600 ms after the connection was obtained.
func TestEntryConnBudget_EndOfJobStalledInSessionStatement_CancelAndNewerOwner_OldJobCannotTouchIt(t *testing.T) {
	endOfJobTimeoutNewerOwner(t, true)
}

func endOfJobTimeoutNewerOwner(t *testing.T, binlog bool) {
	e := ebNew(t, "sql")
	e.binlog = binlog
	e.noIdle()
	s, task := e.s, e.r.task
	gen1 := e.publishedJob()
	ret, t0, cancelDone := e.endOfJobStalled(gen1, func() <-chan error { return e.ebCancel(false, task) })
	e.endOfJobBounded(ret, t0)
	if err, ok := ebRecv(t, cancelDone, 5*time.Second, "the cancel"); ok && err != nil {
		t.Errorf("the cancel: %v", err)
	}
	// the cancel ran after the timed out close: it closes the row the close could not reach, and releases the reservation of the
	// job (still gen1's)
	if r, _ := e.c.d.row(task); r.done != 1 || r.state != 5 {
		t.Errorf("the cancel did not close the row in the model: %+v", r)
	}
	if armed, _, _ := dgState(s); armed != "" {
		t.Errorf("the cancel did not release the reservation of the job: armed %q", armed)
	}
	// the newer owner publishes: the row of the first job is replaced by its own open row
	e.c.connDelay.Store(0)
	gen2 := e.publishedJob()
	if gen2 == gen1 {
		t.Fatalf("the new request did not get a new reservation")
	}
	if n := e.c.d.count("INSERT INTO replication_manager_schema.jobs"); n != 2 {
		t.Errorf("%d INSERT(s), expected the one of each owner", n)
	}
	stmts := e.c.d.count("replication_manager_schema.jobs")
	// the old job's late attempts, all of them the ones its own code makes
	late := false
	if s.whileOwningReservation(gen1, task, "jobs row", func() { late = true; s.closeLogicalReseedJobRow(task, nil) }) || late {
		t.Errorf("the old job's close ran under the newer owner")
	}
	if s.releaseReseedOf(gen1) {
		t.Errorf("the old job released the newer owner's reservation")
	}
	s.endReseedPublishingOf(gen1)
	if after := e.c.d.count("replication_manager_schema.jobs"); after != stmts {
		t.Errorf("a statement on the jobs table ran for the old job after the newer owner's publication (%d -> %d)", stmts, after)
	}
	armed, gen, publishing := dgState(s)
	if armed != task || gen != gen2 || publishing {
		t.Errorf("the newer owner's reservation changed: armed %q gen %d (was %d) publishing %v", armed, gen, gen2, publishing)
	}
	if r, ok := e.c.d.row(task); !ok || r.done != 0 || r.state != 0 {
		t.Errorf("the newer owner's row was touched: %+v %v", r, ok)
	}
	if s.JobResults.Get(task) == nil {
		t.Errorf("the newer owner's task entry is gone")
	}
	// control: the newer owner's own close does reach its row
	if !s.whileOwningReservation(gen2, task, "jobs row", func() { s.closeLogicalReseedJobRow(task, nil) }) {
		t.Errorf("the newer owner's close did not run")
	}
	if r, _ := e.c.d.row(task); r.done != 1 {
		t.Errorf("the newer owner's close did not close its row in the model: %+v", r)
	}
	e.poolEmpty() // no connection of the timed out close, prepared or not, is left in the pool
}

// ---- C. the publication that times out: the request's cleanup, a cancel, a later reservation

// stagedWorkOfEntry is the directory the staged copy of the entry of the task names, "" when the entry carries none.
func (e *ebRun) stagedWorkOfEntry(task string) string {
	en := e.s.JobResults.Get(task)
	if en == nil || en.Payload == "" {
		return ""
	}
	p, err := parseJobPayload(en.Payload)
	if err != nil {
		return ""
	}
	if st := stagedSelectionFromPayload(p); st != nil {
		return st.Work
	}
	return ""
}

// A request for an archived backup whose publication times out, with a cancel waiting behind it. The two that follow the timeout,
// the request's own cleanup and the cancel, run concurrently and the test does not pick their order: whichever runs first the end
// state is the same, and a request after it owns what it makes. (The order that puts a newer owner's reservation between them
// cannot be made without a seam in the request's tail; the next test makes it with the calls the tail makes.)
func TestEntryConnBudget_PublicationTimeout_RealRequest_CancelRace_ThenNewOwner(t *testing.T) {
	publicationTimeoutRealRequest(t, false)
}

// The same, with the stall in the sql_log_bin=0 statement of the publication's first connection, 600 ms after it was obtained.
func TestEntryConnBudget_PublicationStalledInSessionStatement_RealRequest_CancelRace_ThenNewOwner(t *testing.T) {
	publicationTimeoutRealRequest(t, true)
}

func publicationTimeoutRealRequest(t *testing.T, binlog bool) {
	e := ebNew(t, "sql")
	e.binlog = binlog
	e.noIdle()
	s, task, base := e.s, e.r.task, e.r.fx.dir
	at := e.stallAtPublication(0)
	reqDone := make(chan error, 1)
	e.async(func() { reqDone <- e.r.fx.cluster.ReseedFromBackupID(s, 100) })
	t0, ok := ebRecv(t, at, 10*time.Second, "the publication did not reach its lock-held point")
	if !ok {
		return
	}
	e.waitStalled("the publication did not reach its stall")
	if got := ebStageDirs(t, base); len(got) != 1 {
		t.Fatalf("expected the request's staged copy while it publishes, found %v", got)
	}
	cancelDone := e.ebCancel(false, task) // opens its own connection (not stalled), then waits behind the publication
	err, _ := ebRecv(t, reqDone, e.wait+5*time.Second, "the request")
	e.publicationTimedOut(err, t0, task)
	ebRecv(t, cancelDone, 5*time.Second, "the cancel")
	if armed, _, publishing := dgState(s); armed != "" || publishing {
		t.Errorf("after the request and the cancel: armed %q publishing %v", armed, publishing)
	}
	if got := ebStageDirs(t, base); len(got) != 0 {
		t.Errorf("staged copy left after the request and the cancel: %v", got)
	}
	if !lockIsFree(&s.reseedEntryMu) {
		t.Errorf("the entry lock is held")
	}
	// a request after both owns everything it makes: reservation, entry, copy, row (the stall was armed once: it is spent)
	e.c.connDelay.Store(0)
	if err := e.r.fx.cluster.ReseedFromBackupID(s, 100); err != nil {
		t.Fatalf("the request after the timeout: %v", err)
	}
	armed, gen2, publishing := dgState(s)
	work := e.stagedWorkOfEntry(task)
	if armed != task || publishing || work == "" {
		t.Fatalf("the later request's state: armed %q publishing %v staged %q", armed, publishing, work)
	}
	if got := ebStageDirs(t, base); len(got) != 1 || got[0] != work {
		t.Errorf("staged directories %v, expected only the later request's %s", got, work)
	}
	if n := e.c.d.count("INSERT INTO replication_manager_schema.jobs"); n != 1 {
		t.Errorf("%d INSERT(s) into the jobs table, expected the one of the later request", n)
	}
	// its cancel, with the model's predicates: closes its row, releases its reservation, removes its copy
	if err := e.ebCancelNow(false, task); err != nil {
		t.Fatalf("the cancel of the later request: %v", err)
	}
	if r, _ := e.c.d.row(task); r.done != 1 || r.state != 5 {
		t.Errorf("the row of the later request was not cancelled in the model: %+v", r)
	}
	if armed, gen, _ := dgState(s); armed != "" || gen != gen2 {
		t.Errorf("after the cancel: armed %q gen %d", armed, gen)
	}
	if _, err := os.Lstat(work); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the staged copy of the later request is still there after its cancel: %v", err)
	}
	e.poolEmpty() // no connection of the timed out publication, prepared or not, is left in the pool
}

// The late tail of an old request. A request R1 (its reservation gen1, its staged copy S1) publishes, its connection stalls, a
// cancel waits behind it, the budget ends, the publication returns its error. R1's tail (release of its reservation, end of its
// publishing mark, removal of S1: in that order, S1 last) is then run by the test, after newer owners exist, with the calls the
// request's code makes: it is not possible to hold the request's own goroutine between its error and its tail without a seam.
//
// What the one-staging-directory rule allows: while S1 is on disk no other staged copy can be made, so a newer owner that has a
// staged copy exists only after R1's cleanup; the late calls before S1's removal are tested against a newer owner without a copy
// (R2, a local backup), the late cleanup against one with a copy (R3).
//
// The SQL cancel releases a reservation only when its UPDATE affected a row (JobsCancelTasks): a cancel behind a publication that
// stored nothing finds no row and leaves the reservation to the request's own tail (the previous test). Here an earlier job's row is
// open in the table (what a close that timed out leaves), so the cancel affects it and releases R1's reservation before R1's tail.
//
//	step                                         reservation  entry / row of the task        staged copy
//	1 R1 reserves, publishes (stall); an earlier
//	  job's row is open                          gen1 (R1)    none / R0's open row           S1 (R1)
//	2 budget ends, the cancel runs (closes R0's  none         none / R0's row cancelled      S1 (R1's tail pending)
//	  row, releases gen1)
//	3 a request for the archived backup          refused: one staging directory at a time
//	4 R2 (local) is held inside its publication  gen2 (R2)    R2 storing its entry           S1
//	5 R1's late release, mark, store, cleanup    gen2 (R2)    unchanged; the late store waits for the entry lock    S1 removed
//	6 R2 ends its publication                    gen2 (R2)    R2's open row; late store refused (superseded)    none
//	7 R2 cancelled; R3 (archived) is held inside gen3 (R3)    R3 storing its entry           S3 (R3)
//	  its publication; late marks of gen1, gen2
//	8 R3 ends; R1's cleanup again, R2's job's    gen3 (R3)    R3's open row                  S3 intact
//	  end; R3 cancelled                          none         R3's row cancelled             S3 removed by R3's cancel
func TestEntryConnBudget_LateOldRequest_CannotTouchNewerOwners(t *testing.T) {
	e := ebNew(t, "sql")
	s, task, base := e.s, e.r.task, e.r.fx.dir

	// 1. R1: the calls the request makes, with a staged copy S1 the test makes the way the staging does (under base, with the
	// prefix, registered in use)
	e.c.d.seedOpenRow(task) // an earlier job's row, still open
	ok, _, gen1 := s.trySetInReseedBackupGen(task, true)
	if !ok {
		t.Fatal("R1 could not reserve")
	}
	s1, err := os.MkdirTemp(base, archiveStageWorkPrefix)
	if err != nil {
		t.Fatal(err)
	}
	archiveStagesInUse.Store(filepath.Clean(s1), stagePurposeReseed)
	t.Cleanup(func() { archiveStagesInUse.Delete(filepath.Clean(s1)); os.RemoveAll(s1) })
	payload1 := `{"backup_path":"` + s1 + `"}`
	at := e.stallAtPublication(0)
	pubDone := make(chan error, 1)
	e.async(func() {
		_, err := s.storeReseedEntryHeldBy(gen1, task, "3306", "repman", payload1)
		pubDone <- err
	})
	t0, got := ebRecv(t, at, 10*time.Second, "R1's publication did not reach its lock-held point")
	if !got {
		return
	}
	ebRecv(t, e.c.stalled, 5*time.Second, "R1's publication did not reach its connection")
	cancelDone := e.ebCancel(false, task)

	// 2. the budget ends; R1's publication returns its error, the cancel runs
	perr, _ := ebRecv(t, pubDone, e.wait+5*time.Second, "R1's publication")
	e.publicationTimedOut(perr, t0, task)
	ebRecv(t, cancelDone, 5*time.Second, "the cancel")
	if armed, _, publishing := dgState(s); armed != "" || publishing {
		t.Errorf("step 2: armed %q publishing %v", armed, publishing)
	}
	if r, _ := e.c.d.row(task); r.done != 1 || r.state != 5 {
		t.Errorf("step 2: the cancel did not close the earlier job's row in the model: %+v", r)
	}
	if _, err := os.Lstat(s1); err != nil {
		t.Errorf("step 2: the cancel removed the copy of a request that was still publishing: %v", err)
	}

	// 3. the boundary: no second staging directory while S1 is there
	if err := e.r.fx.cluster.ReseedFromBackupID(s, 100); err == nil || !strings.Contains(err.Error(), errArchiveStageBusy.Error()) {
		t.Errorf("step 3: a request for the archived backup beside S1: %v, expected %q", err, errArchiveStageBusy)
	}
	if armed, _, _ := dgState(s); armed != "" {
		t.Errorf("step 3: the refused request left the replica armed with %q", armed)
	}
	if _, err := os.Lstat(s1); err != nil {
		t.Errorf("step 3: the refused request removed S1, which is not its own: %v", err)
	}

	// 4. R2 (a local backup: no staged copy of its own) is held inside its publication, entry lock held
	held, resume := make(chan struct{}, 1), make(chan struct{})
	var resumeOnce sync.Once
	releaseHold := func() { resumeOnce.Do(func() { close(resume) }) }
	t.Cleanup(releaseHold) // runs before the join of ebNew's cleanup: a test that fails before step 6 does not leave R2 held
	ebHook(e, &reseedPublishHook, func(*ServerMonitor, string) { held <- struct{}{}; <-resume })
	r2Done := make(chan error, 1)
	e.async(func() { r2Done <- e.r.fx.cluster.ReseedFromBackupID(s, 200) })
	if _, ok := ebRecv(t, held, 10*time.Second, "R2 did not reach its publication"); !ok {
		return
	}
	armed, gen2, _ := dgState(s)
	if armed != task || gen2 == gen1 {
		t.Fatalf("step 4: armed %q gen %d (R1 had %d)", armed, gen2, gen1)
	}

	// 5. R1's late attempts. The store needs the entry lock R2 holds: it waits, and is refused when R2 is done.
	lateStore := make(chan error, 1)
	e.async(func() {
		_, err := s.storeReseedEntryHeldBy(gen1, task, "3306", "repman", payload1)
		lateStore <- err
	})
	if s.releaseReseedOf(gen1) {
		t.Errorf("step 5: R1's release took R2's reservation")
	}
	s.endReseedPublishingOf(gen1)
	removeArchiveStageWork(base, s1) // R1's cleanup of its own copy, last as in the request's tail
	if armed, gen, _ := dgState(s); armed != task || gen != gen2 {
		t.Errorf("step 5: R2's reservation changed: armed %q gen %d (R2's %d)", armed, gen, gen2)
	}
	if _, err := os.Lstat(s1); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("step 5: R1's cleanup did not remove S1: %v", err)
	}
	select {
	case err := <-lateStore:
		t.Errorf("step 5: R1's late publication did not wait for the entry lock R2 holds (returned %v)", err)
	default:
	}

	// 6. R2 ends; R1's late store, now free to run, is refused without a connection or an INSERT of its own
	releaseHold()
	if err, ok := ebRecv(t, r2Done, e.wait+5*time.Second, "R2"); ok && err != nil {
		t.Fatalf("step 6: R2: %v", err)
	}
	if err, ok := ebRecv(t, lateStore, 5*time.Second, "R1's late publication"); ok && !errors.Is(err, errReseedRequestSuperseded) {
		t.Errorf("step 6: R1's late publication returned %v, expected %v", err, errReseedRequestSuperseded)
	}
	if n := e.c.d.count("INSERT INTO replication_manager_schema.jobs"); n != 1 {
		t.Errorf("step 6: %d INSERT(s), expected only R2's", n)
	}
	if r, ok := e.c.d.row(task); !ok || r.done != 0 || r.state != 0 || strings.Contains(r.payload, s1) {
		t.Errorf("step 6: R2's row is not its own open row: %+v %v", r, ok)
	}
	if armed, gen, _ := dgState(s); armed != task || gen != gen2 {
		t.Errorf("step 6: armed %q gen %d", armed, gen)
	}

	// 7. R2 is cancelled; R3 (the archived backup, possible now: no copy is there) stages S3 and is held in its publication
	if err := e.ebCancelNow(false, task); err != nil {
		t.Fatalf("step 7: the cancel of R2: %v", err)
	}
	held3, resume3 := make(chan struct{}, 1), make(chan struct{})
	var resume3Once sync.Once
	releaseHold3 := func() { resume3Once.Do(func() { close(resume3) }) }
	t.Cleanup(releaseHold3)
	ebHook(e, &reseedPublishHook, func(*ServerMonitor, string) { held3 <- struct{}{}; <-resume3 })
	r3Done := make(chan error, 1)
	e.async(func() { r3Done <- e.r.fx.cluster.ReseedFromBackupID(s, 100) })
	if _, ok := ebRecv(t, held3, 10*time.Second, "R3 did not reach its publication"); !ok {
		return
	}
	armed, gen3, publishing := dgState(s)
	if armed != task || gen3 == gen2 || gen3 == gen1 || !publishing {
		t.Fatalf("step 7: armed %q gen %d (R1 %d, R2 %d) publishing %v", armed, gen3, gen1, gen2, publishing)
	}
	// the publishing mark of R3 is not ended by the marks of the older generations
	s.endReseedPublishingOf(gen1)
	s.endReseedPublishingOf(gen2)
	if _, _, publishing := dgState(s); !publishing {
		t.Errorf("step 7: an older generation ended R3's publishing mark")
	}

	// 8. R3 ends; R1's cleanup late again, the end of R2's job: S3 and R3's state stay
	releaseHold3()
	if err, ok := ebRecv(t, r3Done, e.wait+5*time.Second, "R3"); ok && err != nil {
		t.Fatalf("step 8: R3: %v", err)
	}
	s3 := e.stagedWorkOfEntry(task)
	if s3 == "" || s3 == s1 {
		t.Fatalf("step 8: R3's staged copy %q (S1 was %q)", s3, s1)
	}
	removeArchiveStageWork(base, s1)
	s.releaseReseedOf(gen1)
	s.releaseReseedOf(gen2)
	if s.whileOwningReservation(gen2, task, "jobs row", func() { s.closeLogicalReseedJobRow(task, nil) }) {
		t.Errorf("step 8: R2's job closed a row under R3")
	}
	if _, err := os.Lstat(s3); err != nil {
		t.Errorf("step 8: R3's staged copy is gone: %v", err)
	}
	if armed, gen, publishing := dgState(s); armed != task || gen != gen3 || publishing {
		t.Errorf("step 8: R3's reservation changed: armed %q gen %d publishing %v", armed, gen, publishing)
	}
	if r, ok := e.c.d.row(task); !ok || r.done != 0 || r.state != 0 {
		t.Errorf("step 8: R3's row was touched: %+v %v", r, ok)
	}
	// R3's own cancel removes its copy: the copy is removed by its owner and by nobody else
	if err := e.ebCancelNow(false, task); err != nil {
		t.Fatalf("step 8: the cancel of R3: %v", err)
	}
	if _, err := os.Lstat(s3); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("step 8: R3's copy is still there after its cancel: %v", err)
	}
}
