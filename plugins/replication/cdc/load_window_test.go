// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/plugins/replication/wire"
)

// windowDest is a store destination that records its init writes: how many ran at once, the
// rows written per checkpoint, the writes that deleted their keys first; failOnce fails the
// first write of a checkpoint once.
type windowDest struct {
	mu                  sync.Mutex
	running, maxRunning int
	rows                map[int64]int64
	deletes             map[int64]int
	writes              map[int64]int
	rewriteNoDelete     map[int64]bool          // a part written again without deleting its keys first: rows loaded twice
	delay               map[int64]time.Duration // a part's write takes this long instead of 30 ms
	failOnce            map[int64]bool
	concurrent          bool
}

func (*windowDest) Name() string                                                    { return "window" }
func (*windowDest) Refuse(TableDesc) string                                         { return "" }
func (*windowDest) Create(context.Context, *sqlx.Conn, TableDesc) error             { return nil }
func (*windowDest) Session() []string                                               { return nil }
func (*windowDest) OpenStore(wire.Config, string) error                             { return nil }
func (*windowDest) MakeTable(context.Context, *sqlx.Conn, wire.SchemaElement) error { return nil }
func (d *windowDest) LoadsInitConcurrently(string) bool                             { return d.concurrent }

func (d *windowDest) Apply(_ context.Context, _ *sqlx.Conn, _, _ string, t wire.TableFiles, files map[string][]byte, name string, _ func([][]interface{}) error) (string, error) {
	var seq int64
	fmt.Sscanf(strings.Split(name, "-")[2], "%d", &seq)
	d.mu.Lock()
	d.running++
	d.maxRunning = max(d.maxRunning, d.running)
	fail := d.failOnce[seq]
	delete(d.failOnce, seq)
	wait := 30 * time.Millisecond
	if w, ok := d.delay[seq]; ok {
		wait = w
	}
	d.mu.Unlock()
	time.Sleep(wait)
	d.mu.Lock()
	defer d.mu.Unlock()
	d.running--
	if fail {
		return "", errors.New("write refused")
	}
	if d.writes[seq] > 0 && t.Deletes == "" {
		d.rewriteNoDelete[seq] = true
	}
	d.writes[seq]++
	if t.Deletes != "" {
		d.deletes[seq]++
	}
	d.rows[seq] += int64(bytes.Count(files[t.Inserts], []byte{'\n'}))
	return "", nil
}

// windowStream publishes an init into a local queue: its -schema element at from, then parts of
// rows each, the last one with last rows and the source's count rowsRead (0: the right one).
func windowStream(t *testing.T, q Transport, idx wire.Index, from int64, parts, rows, last int, rowsRead int64) int64 {
	t.Helper()
	id := indexID(idx)
	seq := from
	if err := publish(q, wire.Manifest{Seq: seq, GTID: "0-1-1", Schema: &wire.SchemaElement{Index: id, Mode: wire.IndexModeTable, Schema: "s", Table: "t"}}, nil); err != nil {
		t.Fatal(err)
	}
	part := func(n int, isLast bool) {
		seq++
		var b []byte
		for i := 0; i < n; i++ {
			b = append(b, fmt.Sprintf("%d-%d\n", seq, i)...)
		}
		m := wire.Manifest{Seq: seq, GTID: "0-1-1", Init: &wire.InitPart{Index: id, Schema: "s", Table: "t", Part: int(seq - from), Last: isLast, GTID: "0-1-1"}}
		if isLast {
			m.Init.Rows = rowsRead
			if rowsRead == 0 {
				m.Init.Rows = int64(parts*rows + last)
			}
		}
		files := map[string][]byte{}
		if n > 0 {
			m.Tables = []wire.TableFiles{{Schema: "s", Table: "t", KeyColumns: []string{"k"}, Deletes: "d", Inserts: "i", DeleteRows: int64(n), InsertRows: int64(n)}}
			files["d"], files["i"] = b, b
		}
		if err := publish(q, m, files); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < parts; i++ {
		part(rows, false)
	}
	part(last, true)
	return seq
}

func newWindowApplier(t *testing.T, threads int) (*applier, *windowDest, wire.Index) {
	idx := wire.Index{Name: "logs", Mode: wire.IndexModeTable, Schema: "s", Table: "t"}
	d := &windowDest{rows: map[int64]int64{}, deletes: map[int64]int{}, writes: map[int64]int{}, rewriteNoDelete: map[int64]bool{}, delay: map[int64]time.Duration{}, failOnce: map[int64]bool{}, concurrent: true}
	dir := t.TempDir()
	a := &applier{dest: d, cfg: wire.Config{Threads: threads, Indexes: []wire.Index{idx}}, path: filepath.Join(dir, "p.toml"), tr: &diskQueue{dir: filepath.Join(dir, "q"), maxPending: mbBytes(0)}}
	return a, d, idx
}

func sumRows(m map[int64]int64) (n int64) {
	for _, v := range m {
		n += v
	}
	return n
}

// The load mode: the parts of an init applied replication-plugin-threads at once, the first
// window with its keys deleted, the next ones insert only; the init-end after every part, its
// rows checked against the source's; the position the last checkpoint.
func TestLoadWindowAppliesPartsAtOnce(t *testing.T) {
	a, d, idx := newWindowApplier(t, 4)
	last := windowStream(t, a.tr, idx, 1, 16, 10, 5, 0)
	var done wire.Applied
	if err, stop := a.applyPending(context.Background(), nil, &done, wire.AppliedPath(a.path), nil, false); err != nil || stop {
		t.Fatal(err, stop)
	}
	if done.Seq != last || done.Paused[indexID(idx)] != "" {
		t.Fatalf("applied to %d of %d, paused %v", done.Seq, last, done.Paused)
	}
	if _, ok := done.Inits[wire.InitKey(indexID(idx), "s", "t")]; !ok {
		t.Fatalf("the init-end not recorded: %+v", done)
	}
	if d.maxRunning < 2 || d.maxRunning > 4 {
		t.Fatalf("%d parts written at once, want 2 to 4", d.maxRunning)
	}
	if sumRows(d.rows) != 165 {
		t.Fatalf("%d rows written", sumRows(d.rows))
	}
	// the parts a previous attempt may have written: twice the threads (the parts it had launched)
	for seq := int64(2); seq <= 9; seq++ {
		if d.deletes[seq] != 1 {
			t.Fatalf("the first window deletes its keys (a part of a stopped process may be there): %v", d.deletes)
		}
	}
	for seq := int64(10); seq <= last; seq++ {
		if d.deletes[seq] != 0 {
			t.Fatalf("checkpoint %d after a whole window deleted its keys: %v", seq, d.deletes)
		}
	}
	if p := a.tr.Pending(0); len(p) != 0 {
		t.Fatalf("checkpoints left %v", p)
	}
}

// One thread, or a destination that does not load concurrently (a table-lock engine): one part
// at a time, in order.
func TestLoadWindowOffKeepsOrder(t *testing.T) {
	for _, threads := range []int{1, 4} {
		a, d, idx := newWindowApplier(t, threads)
		d.concurrent = threads == 1
		windowStream(t, a.tr, idx, 1, 4, 10, 0, 0)
		var done wire.Applied
		if err, _ := a.applyPending(context.Background(), nil, &done, wire.AppliedPath(a.path), nil, false); err != nil {
			t.Fatal(err)
		}
		if d.maxRunning != 1 || sumRows(d.rows) != 40 || done.Seq != 6 {
			t.Fatalf("threads %d: %d at once, %d rows, at %d", threads, d.maxRunning, sumRows(d.rows), done.Seq)
		}
	}
}

// A part of a window that fails: the position stops before it, the parts after it are applied
// again at the next round with their keys deleted first, every row counted once.
func TestLoadWindowFailure(t *testing.T) {
	a, d, idx := newWindowApplier(t, 4)
	last := windowStream(t, a.tr, idx, 1, 8, 10, 0, 0)
	d.failOnce[4] = true
	var done wire.Applied
	err, _ := a.applyPending(context.Background(), nil, &done, wire.AppliedPath(a.path), nil, false)
	if err == nil || done.Seq != 3 {
		t.Fatalf("err %v, applied to %d, want 3", err, done.Seq)
	}
	if err, _ := a.applyPending(context.Background(), nil, &done, wire.AppliedPath(a.path), nil, false); err != nil {
		t.Fatal(err)
	}
	if done.Seq != last || done.Paused[indexID(idx)] != "" {
		t.Fatalf("applied to %d, paused %v", done.Seq, done.Paused)
	}
	// the parts after the failing 4 may have been written in the first round (launched beside it,
	// or queued and written after it failed): written once or twice, never twice without a delete
	// (rows loaded twice); 4 and the parts the next round applies again delete their keys first
	if d.deletes[4] != 1 || len(d.rewriteNoDelete) > 0 {
		t.Fatalf("the parts applied again delete their keys first: deletes %v, writes %v, written again without a delete %v", d.deletes, d.writes, d.rewriteNoDelete)
	}
}

// The order the CI once hit, made certain: part 4 fails at once while 2 and 3 are still writing,
// and the parts after 4 go on. 2 and 3 committing after the failure must not mark the init clean:
// the next round writes 4 and the parts after it again, each after deleting its keys.
func TestLoadWindowFailureBeforeEarlierPartsEnd(t *testing.T) {
	a, d, idx := newWindowApplier(t, 4)
	last := windowStream(t, a.tr, idx, 1, 8, 10, 0, 0)
	d.failOnce[4] = true
	d.delay[2], d.delay[3], d.delay[4] = 200*time.Millisecond, 200*time.Millisecond, 0
	var done wire.Applied
	if err, _ := a.applyPending(context.Background(), nil, &done, wire.AppliedPath(a.path), nil, false); err == nil || done.Seq != 3 {
		t.Fatalf("err %v, applied to %d, want 3", err, done.Seq)
	}
	if err, _ := a.applyPending(context.Background(), nil, &done, wire.AppliedPath(a.path), nil, false); err != nil {
		t.Fatal(err)
	}
	if done.Seq != last {
		t.Fatalf("applied to %d, want %d", done.Seq, last)
	}
	if len(d.rewriteNoDelete) > 0 || d.deletes[4] != 1 {
		t.Fatalf("rows loaded twice: written again without a delete %v (deletes %v, writes %v)", d.rewriteNoDelete, d.deletes, d.writes)
	}
}

// The init-end's count: a part lost on the way (fewer rows than the source read) pauses the index
// with the reason, never reported done.
func TestInitEndCountMismatchPauses(t *testing.T) {
	a, _, idx := newWindowApplier(t, 4)
	windowStream(t, a.tr, idx, 1, 3, 10, 5, 999)
	var done wire.Applied
	if err, _ := a.applyPending(context.Background(), nil, &done, wire.AppliedPath(a.path), nil, false); err != nil {
		t.Fatal(err)
	}
	if why := done.Paused[indexID(idx)]; !strings.Contains(why, "999 rows read on the source, 35 written") {
		t.Fatalf("paused %q", why)
	}
	if _, ok := done.Inits[wire.InitKey(indexID(idx), "s", "t")]; ok {
		t.Fatal("an init short of rows recorded done")
	}
}

// An init interrupted by a stop of its publisher: its checkpoints are marked stale at the restart
// and skipped by the reader, never applied; the init published again is applied.
func TestInterruptedInitSkipped(t *testing.T) {
	a, d, idx := newWindowApplier(t, 4)
	dir := t.TempDir()
	statePath := filepath.Join(dir, "p.state.json")
	// the first life: the init-start at 1, two parts, stopped
	windowStream(t, a.tr, idx, 1, 2, 10, 0, 0)
	a.tr.Ack(4) // its last part never published
	state := wire.State{RestoreDone: true, Seq: 3, InitFrom: 1}
	if err := markInterruptedInit(a.tr, &state, statePath, 3); err != nil {
		t.Fatal(err)
	}
	if st, err := wire.ReadState(statePath); err != nil || st.InitFrom != 0 || state.InitFrom != 0 {
		t.Fatalf("the State keeps the interrupted init %+v %v", st, err)
	}
	// the second life: the init published again after them
	last := windowStream(t, a.tr, idx, 4, 3, 10, 5, 0)
	var done wire.Applied
	if err, _ := a.applyPending(context.Background(), nil, &done, wire.AppliedPath(a.path), nil, false); err != nil {
		t.Fatal(err)
	}
	if done.Seq != last || done.Paused[indexID(idx)] != "" {
		t.Fatalf("applied to %d of %d, paused %v", done.Seq, last, done.Paused)
	}
	if d.rows[2] != 0 || d.rows[3] != 0 || sumRows(d.rows) != 35 {
		t.Fatalf("stale parts applied: %v", d.rows)
	}
	// no init in progress: nothing marked
	q := &diskQueue{dir: t.TempDir()}
	if err := markInterruptedInit(q, &wire.State{}, statePath, 9); err != nil {
		t.Fatal(err)
	}
	if r, err := q.Stale(); err != nil || len(r) != 0 {
		t.Fatal(r, err)
	}
}

// The stale marker keeps its newest ranges only (T18).
func TestStaleRangesBounded(t *testing.T) {
	q := &diskQueue{dir: t.TempDir()}
	for i := int64(1); i <= wire.MaxStaleRanges+3; i++ {
		if err := q.MarkStale(wire.SeqRange{From: i * 10, To: i*10 + 5}); err != nil {
			t.Fatal(err)
		}
	}
	r, err := q.Stale()
	if err != nil || len(r) != wire.MaxStaleRanges || r[0].From != 40 {
		t.Fatal(r, err)
	}
	if !wire.InStaleRanges(r, 45) || wire.InStaleRanges(r, 46) || wire.InStaleRanges(r, 15) {
		t.Fatal("ranges", r)
	}
	if p := q.Pending(0); len(p) != 0 || q.PendingBytes() != 0 {
		t.Fatal("the marker is no checkpoint", p)
	}
}
