// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.
package cdc

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/cluster/replplugin/wire"
)

// poolDest counts the writes running at once.
type poolDest struct {
	running, peak atomic.Int32
	mu            sync.Mutex
	order         []string
}

func (d *poolDest) Name() string                                        { return "pool" }
func (d *poolDest) Refuse(TableDesc) string                             { return "" }
func (d *poolDest) Create(context.Context, *sqlx.Conn, TableDesc) error { return nil }
func (d *poolDest) Session() []string                                   { return nil }
func (d *poolDest) OpenStore(wire.Config, string) error                 { return nil }
func (d *poolDest) Apply(ctx context.Context, _ *sqlx.Conn, _, table string, _ wire.TableFiles, _ map[string][]byte, name string, _ func([][]interface{}) error) (string, error) {
	n := d.running.Add(1)
	for p := d.peak.Load(); n > p && !d.peak.CompareAndSwap(p, n); p = d.peak.Load() {
	}
	time.Sleep(20 * time.Millisecond)
	d.mu.Lock()
	d.order = append(d.order, table+"/"+name)
	d.mu.Unlock()
	d.running.Add(-1)
	return "", nil
}

// The writers of a load window are one pool: all its parts' jobs at once up to the slots, whatever
// the parts' count (threads/len(window) each held 16 threads to 3-5 writers, 08/12); a job waiting
// for its turn on a key-ordered table holds no slot, and the turn order is kept.
func TestWindowWriterPool(t *testing.T) {
	d := &poolDest{}
	a := &applier{dest: d}
	slots := make(chan struct{}, 4)
	mk := func(parts ...string) *initWrite {
		w := &initWrite{groups: map[string]*partRows{}, targets: map[string]string{}, slots: slots}
		for _, p := range parts {
			w.groups[p], w.targets[p] = &partRows{n: 1}, "t_"+p
		}
		return w
	}
	// three parts: p1 in all of them (its turns in order), p2..p7 once each
	ws := []*initWrite{mk("p1", "p2", "p3"), mk("p1", "p4", "p5"), mk("p1", "p6", "p7")}
	last := map[string]chan struct{}{}
	for _, w := range ws {
		a.orderTurns(w, last)
	}
	var wg sync.WaitGroup
	for _, w := range ws {
		wg.Add(1)
		go func(w *initWrite) {
			defer wg.Done()
			if _, err := a.writeInitPart(context.Background(), nil, wire.Index{Name: "i"}, w, len(w.groups)); err != nil {
				t.Error(err)
			}
		}(w)
	}
	wg.Wait()
	if p := d.peak.Load(); p != 4 {
		t.Fatalf("peak %d writers, want the 4 slots of the window", p)
	}
	var p1 []int
	for i, o := range d.order {
		if len(o) >= 4 && o[:4] == "t_p1" {
			p1 = append(p1, i)
		}
	}
	if len(p1) != 3 {
		t.Fatalf("p1 written %d times", len(p1))
	}
}

// The pool's writers: the threads, at most the writer memory over the engine's cost per writer.
func TestInitWriters(t *testing.T) {
	idx := wire.Index{Name: "i", TargetEngine: "RocksDB"}
	a := &applier{dest: InnoDB{}, cfg: wire.Config{InitWriterMemoryMB: 1280}}
	if n := a.initWriters(idx, 16); n != 8 {
		t.Fatalf("1280 MB at 160 MB per MyRocks writer: %d, want 8", n)
	}
	a.cfg.InitWriterMemoryMB = 4096
	if n := a.initWriters(idx, 16); n != 16 {
		t.Fatalf("room for 25: the threads, got %d", n)
	}
	if n := a.initWriters(wire.Index{Name: "i"}, 16); n != 16 {
		t.Fatal("InnoDB: no cost, no bound", n)
	}
	a.cfg.InitWriterMemoryMB = 0
	if n := a.initWriters(idx, 16); n != 16 {
		t.Fatal("no budget: the threads", n)
	}
}

// sortedDest refuses a sorted bulk load, takes the same rows unsorted.
type sortedDest struct {
	poolDest
	sorted, unsorted atomic.Int32
}

func (d *sortedDest) Apply(ctx context.Context, c *sqlx.Conn, s, table string, t wire.TableFiles, f map[string][]byte, name string, k func([][]interface{}) error) (string, error) {
	if t.BulkSorted {
		d.sorted.Add(1)
		return "", fmt.Errorf("%w: Error 2014: Rows must be inserted in primary key order during bulk load operation", ErrBulkSortedRefused)
	}
	d.unsorted.Add(1)
	return "", nil
}

// MyRocks refusing a sorted part: the part is applied again unsorted, on a new session.
func TestSortedBulkLoadRefusedFallsBack(t *testing.T) {
	d := &sortedDest{}
	a := &applier{dest: d, cfg: wire.Config{RocksdbSortedBulkLoad: true}}
	w := &initWrite{groups: map[string]*partRows{"p1": {n: 1}}, targets: map[string]string{"p1": "t_p1"}}
	if _, err := a.writeInitPart(context.Background(), nil, wire.Index{Name: "i"}, w, 1); err != nil {
		t.Fatal(err)
	}
	if d.sorted.Load() != 1 || d.unsorted.Load() != 1 {
		t.Fatalf("sorted %d unsorted %d, want 1 then 1", d.sorted.Load(), d.unsorted.Load())
	}
}
