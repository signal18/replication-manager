// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"context"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/plugins/replication/wire"
)

// mergeApplier is an applier whose merge takes took and counts how many run at once.
func mergeApplier(t *testing.T, path string, minMs, maxMs int, took time.Duration, running, peak *int32) *applier {
	t.Helper()
	a := &applier{path: path, cfg: wire.Config{MergeIntervalMs: minMs, MergeIntervalMaxMs: maxMs}, tr: &diskQueue{dir: t.TempDir()}}
	a.mergeFn = func(ctx context.Context, db *sqlx.DB) error {
		n := atomic.AddInt32(running, 1)
		for {
			p := atomic.LoadInt32(peak)
			if n <= p || atomic.CompareAndSwapInt32(peak, p, n) {
				break
			}
		}
		time.Sleep(took)
		atomic.AddInt32(running, -1)
		return nil
	}
	return a
}

// A slow merge lengthens the period to twice its average duration, scheduled from the end of the
// merge; the average survives a restart of the plugin (the merged file); clamped at the maximum,
// the status says the merges cannot keep up.
func TestMergeSelfTuning(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index-i.toml")
	var running, peak int32
	a := mergeApplier(t, path, 10, 1000, 60*time.Millisecond, &running, &peak)
	ctx := context.Background()
	// the first call starts the count; the interval (10 ms) passes, the merge runs
	if err := a.mergeWhenDue(ctx, nil, wire.Applied{Seq: 1}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(15 * time.Millisecond)
	start := time.Now()
	if err := a.mergeWhenDue(ctx, nil, wire.Applied{Seq: 1}); err != nil {
		t.Fatal(err)
	}
	m, err := readMerged(wire.MergedPath(path))
	if err != nil || m == nil || m.Seq != 1 || m.TookMs < 60 || m.AvgMs != m.TookMs {
		t.Fatalf("the first merge: %+v %v", m, err)
	}
	if m.At.Before(start.Add(60 * time.Millisecond)) {
		t.Fatalf("the merge's time is its end: %s, started %s", m.At, start)
	}
	var st wire.Status
	a.fill(&st)
	if st.MergePeriodMs != 2*m.AvgMs || st.MergeAvgMs != m.AvgMs || st.MergeBehind || st.MergeIntervalMaxMs != 1000 {
		t.Fatalf("slow merges: twice their average: %+v", st)
	}
	if next, _ := time.Parse(time.RFC3339, st.NextMergeAt); next.Unix() != m.At.Add(time.Duration(st.MergePeriodMs)*time.Millisecond).Unix() {
		t.Fatalf("the next merge from the end of the last: %s, ended %s", st.NextMergeAt, m.At)
	}
	// 15 ms later the merge interval passed, the self-tuned period (>= 120 ms) did not
	time.Sleep(15 * time.Millisecond)
	if err := a.mergeWhenDue(ctx, nil, wire.Applied{Seq: 2}); err != nil {
		t.Fatal(err)
	}
	if m2, _ := readMerged(wire.MergedPath(path)); m2.Seq != 1 {
		t.Fatalf("merged before its self-tuned period: %+v", m2)
	}

	// a restart: a new process reads the average back
	b := mergeApplier(t, path, 10, 1000, 0, &running, &peak)
	if err := b.mergeWhenDue(ctx, nil, wire.Applied{Seq: 2}); err != nil {
		t.Fatal(err)
	}
	var st2 wire.Status
	b.fill(&st2)
	if st2.MergeAvgMs != m.AvgMs || st2.MergePeriodMs != 2*m.AvgMs {
		t.Fatalf("the average lost at a restart: %+v, was %+v", st2, m)
	}

	// a maximum of 50 ms: clamped, behind
	c := mergeApplier(t, path, 10, 50, 0, &running, &peak)
	c.last = m
	var st3 wire.Status
	c.fill(&st3)
	if st3.MergePeriodMs != 50 || !st3.MergeBehind {
		t.Fatalf("clamped at the maximum: %+v", st3)
	}
	// the off-switch: the maximum equal to the minimum
	d := mergeApplier(t, path, 10, 10, 0, &running, &peak)
	d.last = m
	var st4 wire.Status
	d.fill(&st4)
	if st4.MergePeriodMs != 10 || st4.MergeBehind {
		t.Fatalf("off: the merge interval: %+v", st4)
	}
}

// Two rounds asking for a merge at once never run two merges at once.
func TestMergeNeverOverlaps(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index-i.toml")
	var running, peak int32
	a := mergeApplier(t, path, 1, 1, 50*time.Millisecond, &running, &peak)
	if err := writeMerged(wire.MergedPath(path), merged{At: time.Now().Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = a.mergeWhenDue(context.Background(), nil, wire.Applied{Seq: 5})
		}()
	}
	wg.Wait()
	if peak != 1 {
		t.Fatalf("%d merges ran at once", peak)
	}
}
