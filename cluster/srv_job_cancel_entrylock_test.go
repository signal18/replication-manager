//go:build linux

package cluster

// The entry lock of a server (reseedEntryMu) and the wait of a cancel for a database connection (#2398).
//
// The cancel of a running server (the jobs-table branch of JobsCancelTasks) takes reseedEntryMu to order its release of the
// reservations against the publication of a request's job, then opens its connection (GetConnNoBinlog) and updates the jobs
// table. The connection is opened with a context that has no deadline (db.Connx(context.Background())): how long it takes
// depends on the server (the dial, then the handshake). What is asked here is whether the lock is held during that wait, and who
// then waits behind it: the publication of a request's job on the same server (a local request in API jobs mode needs no database
// at all) and the end-of-job writes of a job.
//
// What is simulated: the connection wait. The replica's pool is given a connector that blocks its first Connect until the test
// opens the gate (bounded by a timeout of its own, so a failed test never hangs) and then hands out the recording fake. A real
// server that stalls the handshake is not reproduced, and neither is any real duration: the test shows what is held, and what
// waits for it, during a wait of any length. What is real: JobsCancelTasks, ReseedFromBackupID and the locks.

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
)

// elGate is a connector that blocks Connect until open() (or its own timeout, or the context) and then connects the fake.
type elGate struct {
	inner   dgConnector
	entered chan struct{}
	gate    chan struct{}
	once    sync.Once
	opened  sync.Once
}

func newElGate() *elGate {
	return &elGate{inner: dgConnector{&dgDriver{}}, entered: make(chan struct{}), gate: make(chan struct{})}
}

func (g *elGate) open() { g.opened.Do(func() { close(g.gate) }) }

func (g *elGate) Connect(ctx context.Context) (driver.Conn, error) {
	g.once.Do(func() { close(g.entered) })
	select {
	case <-g.gate:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(30 * time.Second):
		return nil, errors.New("test gate: not opened within 30 s")
	}
	return g.inner.Connect(ctx)
}

func (g *elGate) Driver() driver.Driver { return g.inner.Driver() }

// While a cancel waits for its connection, the entry lock of the server is free: a request for a job on the same server publishes
// its job at once, and a second cancel is not held up by the first one's wait.
func TestCancelConnectionWait_DoesNotHoldTheEntryLock(t *testing.T) {
	r := arNew(t, false)
	s := r.fx.replica
	g := newElGate()
	t.Cleanup(g.open)
	s.Conn = sqlx.NewDb(sql.OpenDB(g), "mysql")

	cancelDone := make(chan error, 1)
	go func() { cancelDone <- s.JobsCancelTasks(false, "reseedmariabackup") }() // a task nobody armed
	dgWaitClosed(t, g.entered, "the cancel did not reach its connection")

	// the lock, as seen while the cancel waits for the connection
	if !s.reseedEntryMu.TryLock() {
		t.Errorf("the entry lock is held while the cancel waits for its connection")
	} else {
		s.reseedEntryMu.Unlock()
	}

	// a request for a job on the same server (a local backup: nothing is read from the database in API jobs mode)
	reqDone := make(chan error, 1)
	go func() { reqDone <- r.fx.cluster.ReseedFromBackupID(s, 200) }()
	select {
	case err := <-reqDone:
		if err != nil {
			t.Errorf("the request for the local backup: %v", err)
		}
		if !s.HasReseedingState(r.task) {
			t.Errorf("the request returned without arming its job")
		}
	case <-time.After(3 * time.Second):
		t.Errorf("the publication of a request's job waits behind the connection wait of a cancel of another task")
	}

	// a second cancel: it must not wait for the first one's connection either
	waited := make(chan struct{}, 1)
	old := reseedCancelWaitHook
	reseedCancelWaitHook = func(*ServerMonitor) { waited <- struct{}{} }
	t.Cleanup(func() { reseedCancelWaitHook = old })
	second := make(chan error, 1)
	go func() { second <- s.JobsCancelTasks(false, "reseedxtrabackup") }()
	select {
	case <-waited:
		t.Errorf("a second cancel waits for the entry lock held by the first one's connection wait")
	case <-time.After(1500 * time.Millisecond): // it is at its own connection (the pool dials a second one, behind the same gate)
	}

	g.open()
	for name, ch := range map[string]chan error{"first cancel": cancelDone, "second cancel": second} {
		select {
		case <-ch: // the result is the fake database's: not what is asked here
		case <-time.After(15 * time.Second):
			t.Errorf("the %s did not return after the gate was opened", name)
		}
	}
}
