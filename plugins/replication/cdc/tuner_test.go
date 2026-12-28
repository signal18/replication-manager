// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/plugins/replication/wire"
)

// The count in flight climbs while the rate rises, steps back when it stops, never leaves 1..max:
// with a side that saturates at 4, it settles around 4.
func TestTunerClimbs(t *testing.T) {
	tu := newTuner(2, 8)
	rate := func(n int) float64 { return float64(min(n, 4)) * 1000 }
	seen := map[int]int{}
	for i := 0; i < 40; i++ {
		tu.Observe(rate(tu.N()))
		seen[tu.N()]++
		if n := tu.N(); n < 1 || n > 8 {
			t.Fatal(n)
		}
	}
	if seen[4]+seen[5]+seen[3] < 30 {
		t.Fatalf("not settled around the saturation: %v", seen)
	}
	if newTuner(0, 0).N() != 1 || newTuner(3, 1).max != 3 {
		t.Fatal("bounds")
	}
}

// The publisher cuts no checkpoint past twice the count its reader takes in flight (the window
// applied and the next one ready); a version path its reader abandoned refuses any new one.
func TestInFlightBound(t *testing.T) {
	q := &diskQueue{dir: filepath.Join(t.TempDir(), "q"), maxPending: 1 << 30}
	if q.overInFlight() {
		t.Fatal("no mark: no bound")
	}
	for seq := int64(1); seq <= 4; seq++ {
		if _, err := publishTo(q, wire.Manifest{Seq: seq}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := q.SetInFlight(3); err != nil || q.overInFlight() {
		t.Fatal("4 waiting, 3 in flight (6 ahead): room", err)
	}
	q.SetInFlight(2)
	if !q.overInFlight() {
		t.Fatal("4 waiting, 2 in flight (4 ahead): full")
	}
	q.SetInFlight(10)
	if err := q.PutMark(VersionAbandonedMark, versionAbandoned{UUID: "u1", Reason: "a stop"}); err != nil {
		t.Fatal(err)
	}
	if _, err := q.Create(5); err == nil || !strings.Contains(err.Error(), "dropped version u1: a stop") {
		t.Fatalf("an abandoned path written: %v", err)
	}
}

// The target's pool holds every writer of a load window: the threads, or the parts in flight
// when more, and the apply's own sessions.
func TestTargetPoolSize(t *testing.T) {
	if n := targetPoolSize(wire.Config{Threads: 8}); n < 8+4 {
		t.Fatalf("threads 8: %d sessions", n)
	}
	if n := targetPoolSize(wire.Config{Threads: 2, ThreadsMax: 12}); n < 12+4 {
		t.Fatalf("12 in flight: %d sessions", n)
	}
}
