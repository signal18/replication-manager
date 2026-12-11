// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package config

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
)

// A map refilled while another goroutine reads it never shows a key missing: the monitor of a
// source server refills its variables every tick while the CDC supervisor of a child cluster reads
// them, and the old empty-then-refill made it read log_bin as absent (a false ERR00130 that stopped
// the child's plugins). Fails with the old FromNormalStringMap, passes with the in-place refill.
func TestFromNormalStringMapConcurrentReaderNeverSeesMissingKey(t *testing.T) {
	vars := map[string]string{"LOG_BIN": "ON", "BINLOG_FORMAT": "ROW"}
	for i := 0; i < 600; i++ { // a MariaDB server has about 600 variables
		vars[fmt.Sprintf("VAR_%03d", i)] = "x"
	}
	m := FromNormalStringMap(nil, vars)

	var stop atomic.Bool
	var missing atomic.Int64
	var wg sync.WaitGroup
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				if m.Get("LOG_BIN") != "ON" || m.Get("BINLOG_FORMAT") != "ROW" {
					missing.Add(1)
				}
			}
		}()
	}
	for i := 0; i < 2000; i++ {
		FromNormalStringMap(m, vars)
	}
	stop.Store(true)
	wg.Wait()
	if n := missing.Load(); n != 0 {
		t.Fatalf("a reader saw LOG_BIN or BINLOG_FORMAT missing %d times during refills", n)
	}
}

// The refill keeps the exact content: a changed value is the new one, a vanished key is gone.
func TestFromNormalStringMapRefillExactContent(t *testing.T) {
	m := FromNormalStringMap(nil, map[string]string{"A": "1", "B": "2", "C": "3"})
	FromNormalStringMap(m, map[string]string{"A": "1", "B": "20", "D": "4"})
	got := m.ToNewMap()
	want := map[string]string{"A": "1", "B": "20", "D": "4"}
	if len(got) != len(want) {
		t.Fatalf("content %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("content %v, want %v", got, want)
		}
	}
	src := FromNormalStringMap(nil, map[string]string{"X": "9"})
	if got := FromStringSyncMap(m, src).ToNewMap(); len(got) != 1 || got["X"] != "9" {
		t.Fatalf("sync refill: %v", got)
	}
	if got := FromStringSyncMap(m, nil).ToNewMap(); len(got) != 0 {
		t.Fatalf("refill from nil: %v", got)
	}
	u := FromNormalUIntsMap(nil, map[string]uint{"A": 1, "B": 2})
	if got := FromUIntSyncMap(u, FromNormalUIntsMap(nil, map[string]uint{"B": 3})).ToNewMap(); len(got) != 1 || got["B"] != 3 {
		t.Fatalf("uint refill: %v", got)
	}
}
