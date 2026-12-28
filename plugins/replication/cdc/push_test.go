// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/signal18/replication-manager/plugins/replication/wire"
)

// gatedQueue is a local queue whose checkpoint uploads end only when the test releases them, so
// they can end in any order; fail makes one fail.
type gatedQueue struct {
	*diskQueue
	mu    sync.Mutex
	gates map[int64]chan struct{}
	fail  map[int64]bool
}

func newGatedQueue(t *testing.T) *gatedQueue {
	return &gatedQueue{diskQueue: &diskQueue{dir: t.TempDir(), maxPending: 1 << 40}, gates: map[int64]chan struct{}{}, fail: map[int64]bool{}}
}

func (g *gatedQueue) gate(seq int64) chan struct{} {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.gates[seq] == nil {
		g.gates[seq] = make(chan struct{})
	}
	return g.gates[seq]
}

func (g *gatedQueue) release(seq int64) { close(g.gate(seq)) }

type gatedStream struct {
	CheckpointStream
	wait chan struct{}
	fail bool
}

func (s *gatedStream) Close() error {
	<-s.wait
	if s.fail {
		s.CheckpointStream.Abort()
		return errors.New("upload refused")
	}
	return s.CheckpointStream.Close()
}

func (g *gatedQueue) Create(seq int64) (CheckpointStream, error) {
	w, err := g.diskQueue.Create(seq)
	if err != nil {
		return nil, err
	}
	g.mu.Lock()
	f := g.fail[seq]
	g.mu.Unlock()
	return &gatedStream{CheckpointStream: w, wait: g.gate(seq), fail: f}, nil
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("%s: not reached", what)
}

func cp(seq int64) wire.Manifest { return wire.Manifest{Seq: seq, GTID: fmt.Sprintf("0-1-%d", seq)} }

// Uploads end in any order; the commits (the State, the local reader) run in sequence order, only
// up to the checkpoint with every earlier one uploaded, and the published mark says no more.
func TestPusherCommitsInOrder(t *testing.T) {
	g := newGatedQueue(t)
	p, err := newPusher(g, wire.Config{Threads: 4, ThreadsMax: 4}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if m, ok := publishedMark(g); !ok || m != 0 {
		t.Fatalf("the mark at the start: %d %v, want 0 written", m, ok)
	}
	var committed []int64
	for seq := int64(1); seq <= 4; seq++ {
		s := seq
		if err := p.Submit(cp(s), map[string][]byte{"x": []byte("y")}, func(int64) error { committed = append(committed, s); return nil }); err != nil {
			t.Fatal(err)
		}
	}
	// 3 and 4 end first: visible, nothing committed, the mark unmoved
	g.release(3)
	g.release(4)
	waitFor(t, "3 and 4 visible", func() bool { return slices.Equal(g.Pending(0), []int64{3, 4}) })
	if err := p.Collect(); err != nil {
		t.Fatal(err)
	}
	if len(committed) != 0 || p.Committed() != 0 {
		t.Fatalf("committed %v (%d) before 1 and 2 ended", committed, p.Committed())
	}
	// a reader at 0 does not start at 3: the stream's first ones are still uploading
	if run, missing := continuous(0, g.Pending(0), func() (int64, bool) { return publishedMark(g) }); run != nil || missing != 0 {
		t.Fatalf("a first reader: run %v missing %d, want it to wait", run, missing)
	}
	g.release(1)
	waitFor(t, "1 committed", func() bool { p.Collect(); return p.Committed() == 1 })
	if !slices.Equal(committed, []int64{1}) {
		t.Fatalf("committed %v, want [1]", committed)
	}
	g.release(2)
	if err := p.Drain(); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(committed, []int64{1, 2, 3, 4}) || p.Committed() != 4 || p.InFlight() != 0 {
		t.Fatalf("committed %v (%d, %d in flight), want 1..4", committed, p.Committed(), p.InFlight())
	}
	if m, ok := publishedMark(g); !ok || m != 4 {
		t.Fatalf("the mark after the drain: %d %v, want 4", m, ok)
	}
}

// At most N uploads at once: the next checkpoint waits for one to end.
func TestPusherBound(t *testing.T) {
	g := newGatedQueue(t)
	p, err := newPusher(g, wire.Config{Threads: 2, ThreadsMax: 2}, 0)
	if err != nil {
		t.Fatal(err)
	}
	for seq := int64(1); seq <= 2; seq++ {
		if err := p.Submit(cp(seq), nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	submitted := make(chan error, 1)
	go func() { submitted <- p.Submit(cp(3), nil, nil) }()
	select {
	case <-submitted:
		t.Fatal("a third upload started past N=2")
	case <-time.After(100 * time.Millisecond):
	}
	g.release(2)
	if err := <-submitted; err != nil {
		t.Fatal(err)
	}
	g.release(1)
	g.release(3)
	if err := p.Drain(); err != nil || p.Committed() != 3 {
		t.Fatalf("drain: %v, committed %d", err, p.Committed())
	}
}

// A failed upload stops the stream: the earlier ones committed, none after it, its error returned.
func TestPusherFailure(t *testing.T) {
	g := newGatedQueue(t)
	g.fail[2] = true
	p, err := newPusher(g, wire.Config{Threads: 3, ThreadsMax: 3}, 0)
	if err != nil {
		t.Fatal(err)
	}
	var committed []int64
	for seq := int64(1); seq <= 3; seq++ {
		s := seq
		if err := p.Submit(cp(s), nil, func(int64) error { committed = append(committed, s); return nil }); err != nil {
			t.Fatal(err)
		}
	}
	g.release(3)
	g.release(2)
	g.release(1)
	if err := p.Drain(); err == nil {
		t.Fatal("no error from a failed upload")
	}
	if !slices.Equal(committed, []int64{1}) || p.Committed() != 1 {
		t.Fatalf("committed %v (%d), want [1]", committed, p.Committed())
	}
	if err := p.Submit(cp(4), nil, nil); err == nil {
		t.Fatal("a stream whose upload failed took another checkpoint")
	}
}

// replication-plugin-threads-max 1: one upload at a time and no mark, the stream as before.
func TestPusherOffSwitch(t *testing.T) {
	g := newGatedQueue(t)
	p, err := newPusher(g, wire.Config{Threads: 4, ThreadsMax: 1}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if p.N() != 1 {
		t.Fatalf("N %d, want 1", p.N())
	}
	g.release(1)
	if err := p.Submit(cp(1), nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := p.Drain(); err != nil {
		t.Fatal(err)
	}
	if _, ok := publishedMark(g); ok {
		t.Fatal("a mark written with one upload at a time")
	}
}

// The reader with the published mark: a gap above it is in flight (it waits), at or below it is
// missing; without a mark, missing as before.
func TestContinuityPublishedMark(t *testing.T) {
	mark := func(m int64) func() (int64, bool) { return func() (int64, bool) { return m, true } }
	for _, tc := range []struct {
		what    string
		done    int64
		pending []int64
		mark    func() (int64, bool)
		run     []int64
		missing int64
	}{
		{"a gap above the mark: in flight, wait", 5, []int64{7, 8}, mark(5), nil, 0},
		{"a gap at the mark: missing", 5, []int64{7, 8}, mark(6), nil, 6},
		{"a gap below the mark: missing", 5, []int64{7, 8}, mark(9), nil, 6},
		{"no mark: missing as before", 5, []int64{7, 8}, func() (int64, bool) { return 0, false }, nil, 6},
		{"the next ones in order, a gap after them", 5, []int64{6, 8}, mark(5), []int64{6}, 0},
		{"a first reader, the first waiting one above the mark+1: wait", 0, []int64{3, 4}, mark(1), nil, 0},
		{"a first reader, the first waiting one at the mark+1: starts", 0, []int64{3, 4}, mark(2), []int64{3, 4}, 0},
		{"a first reader, older ones purged below the mark: starts", 0, []int64{30, 31}, mark(40), []int64{30, 31}, 0},
	} {
		run, missing := continuous(tc.done, tc.pending, tc.mark)
		if !slices.Equal(run, tc.run) || missing != tc.missing {
			t.Errorf("%s: run %v missing %d, want %v and %d", tc.what, run, missing, tc.run, tc.missing)
		}
	}
}

// At a publisher's start the checkpoints after the first gap above what is committed are deleted;
// a path with no mark (one upload at a time) keeps everything.
func TestDropAfterGap(t *testing.T) {
	q := &diskQueue{dir: t.TempDir(), maxPending: 1 << 40}
	for _, seq := range []int64{1, 2, 3, 5, 6} {
		if err := publish(q, wire.Manifest{Seq: seq}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if last, dropped, err := dropAfterGap(q, 0); err != nil || last != 0 || dropped != nil {
		t.Fatalf("no mark: last %d dropped %v err %v, want nothing touched", last, dropped, err)
	}
	if err := q.PutMark(wire.PublishedMark, wire.Published{Seq: 2}); err != nil {
		t.Fatal(err)
	}
	last, dropped, err := dropAfterGap(q, 1)
	if err != nil || last != 3 || !slices.Equal(dropped, []int64{5, 6}) {
		t.Fatalf("last %d dropped %v err %v, want 3 and [5 6]", last, dropped, err)
	}
	if got := q.Pending(0); !slices.Equal(got, []int64{1, 2, 3}) {
		t.Fatalf("left %v, want 1..3", got)
	}
	// the reader applied past the mark (4 acknowledged, gone): 5 follows it, kept
	q2 := &diskQueue{dir: t.TempDir(), maxPending: 1 << 40}
	for _, seq := range []int64{5, 6, 8} {
		if err := publish(q2, wire.Manifest{Seq: seq}, nil); err != nil {
			t.Fatal(err)
		}
	}
	q2.PutMark(wire.PublishedMark, wire.Published{Seq: 3})
	if last, dropped, err := dropAfterGap(q2, 4); err != nil || last != 6 || !slices.Equal(dropped, []int64{8}) {
		t.Fatalf("after the reader: last %d dropped %v err %v, want 6 and [8]", last, dropped, err)
	}
}

// The uploaded bytes/s moves N only over a window where the publisher waited for a free upload.
func TestPusherObserveOnlyWhenSaturated(t *testing.T) {
	p := &pusher{tune: newTuner(2, 8), winStart: time.Now().Add(-3 * time.Second), winBytes: 1 << 20}
	p.observe()
	if p.tune.N() != 2 {
		t.Fatalf("N %d moved by a window the source limited", p.tune.N())
	}
	p.winStart, p.winBytes, p.waited = time.Now().Add(-3*time.Second), 1<<20, true
	p.observe()
	if p.tune.N() != 3 {
		t.Fatalf("N %d, want 3 after a saturated window", p.tune.N())
	}
}

// roomQueue is a local queue with room for one checkpoint not applied: Create waits while one is
// there, as the transport's bound does.
type roomQueue struct {
	*diskQueue
	mu    sync.Mutex
	order []int64
}

func (r *roomQueue) Create(seq int64) (CheckpointStream, error) {
	for len(r.diskQueue.Pending(0)) >= 1 {
		time.Sleep(2 * time.Millisecond)
	}
	r.mu.Lock()
	r.order = append(r.order, seq)
	r.mu.Unlock()
	return r.diskQueue.Create(seq)
}

// The checkpoints are created in sequence order: a later one never takes the room an earlier one
// waits for (its reader, held at the gap, would never free it). A reader acknowledges what it can.
func TestPusherCreatesInOrder(t *testing.T) {
	r := &roomQueue{diskQueue: &diskQueue{dir: t.TempDir(), maxPending: 1 << 40}}
	p, err := newPusher(r, wire.Config{Threads: 4, ThreadsMax: 4}, 0)
	if err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		var done int64
		for {
			select {
			case <-stop:
				return
			default:
			}
			run, _ := continuous(done, r.Pending(done), func() (int64, bool) { return publishedMark(r) })
			for _, seq := range run {
				r.Ack(seq)
				done = seq
			}
			time.Sleep(time.Millisecond)
		}
	}()
	for seq := int64(1); seq <= 20; seq++ {
		if err := p.Submit(cp(seq), map[string][]byte{"x": []byte("y")}, nil); err != nil {
			t.Fatal(err)
		}
	}
	finished := make(chan error, 1)
	go func() { finished <- p.Drain() }()
	select {
	case err := <-finished:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the uploads deadlocked on the transport's room")
	}
	close(stop)
	<-readerDone
	r.mu.Lock()
	defer r.mu.Unlock()
	if !slices.IsSorted(r.order) || len(r.order) != 20 {
		t.Fatalf("created in the order %v", r.order)
	}
}
