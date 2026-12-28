// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"testing"
	"time"

	"github.com/signal18/replication-manager/plugins/replication/wire"
)

// The progress of a version being built: the percent of its phase (rows loaded against the rows
// expected, then partitions done), its rate and its ETA.
func TestIndexBuildOf(t *testing.T) {
	now, _ := time.Parse(time.RFC3339, "2026-12-07T14:10:00Z")
	st := &wire.Status{
		Inits:  []wire.InitProgress{{Index: "ix", Rows: 600, Estimate: 1000, StartedAt: "2026-12-07T14:00:00Z"}},
		Builds: []wire.BuildProgress{{Index: "ix", UUID: "u", Phase: wire.BuildLoading, RowsLoaded: 300, RowsKnown: true, AppliedSeq: 4, Waiting: 2}},
	}
	b := indexBuildOf("ix", st, now)
	if b.Phase != IndexBuildReading || b.Percent != 30 || b.RowsExpected != 1000 || b.RowsPerSecond != 0 || b.CheckpointsWaiting != 2 {
		t.Fatalf("reading: %+v", b)
	}
	st.Builds[0].RowsLoaded = 6000
	st.Inits[0].Rows, st.Inits[0].Estimate, st.Inits[0].DoneAt = 12000, 10000, "2026-12-07T14:05:00Z"
	b = indexBuildOf("ix", st, now)
	// 6,000 rows in 600 s: 10 rows/s; 12,000 read: 50%, 600 s left
	if b.Phase != wire.BuildLoading || b.Percent != 50 || b.RowsExpected != 12000 || b.RowsPerSecond != 10 || b.ETASeconds != 600 {
		t.Fatalf("loading: %+v", b)
	}
	st.Builds[0].Phase, st.Builds[0].PartsDone, st.Builds[0].PartsTotal, st.Builds[0].FinishingAt = wire.BuildFinishing, 10, 40, "2026-12-07T14:08:00Z"
	b = indexBuildOf("ix", st, now)
	// 10 partitions in 120 s: 30 left, 360 s
	if b.Percent != 25 || b.ETASeconds != 360 {
		t.Fatalf("finishing: %+v", b)
	}
	st.Builds[0].Phase = wire.BuildCatchingUp
	if b = indexBuildOf("ix", st, now); b.Percent != 100 {
		t.Fatalf("catching up: %+v", b)
	}
	st.Builds[0].RowsKnown, st.Builds[0].Phase = false, wire.BuildLoading
	if b = indexBuildOf("ix", st, now); b.Percent != -1 || b.ETASeconds != 0 {
		t.Fatalf("rows unknown: %+v", b)
	}
	// no estimate from the source read: the rows of the version it replaces
	st2 := &wire.Status{
		Inits:  []wire.InitProgress{{Index: "ix", Rows: 111100000, StartedAt: "2026-12-07T14:00:00Z"}},
		Builds: []wire.BuildProgress{{Index: "ix", UUID: "u", Phase: wire.BuildLoading, RowsLoaded: 107128334, RowsKnown: true, PreviousRows: 214256667}},
	}
	if b = indexBuildOf("ix", st2, now); b.Phase != IndexBuildReading || b.RowsExpected != 214256667 || b.Percent != 50 {
		t.Fatalf("previous rows: %+v", b)
	}
	st2.Inits[0].Estimate = 200000000 // the source read's estimate comes first
	if b = indexBuildOf("ix", st2, now); b.RowsExpected != 200000000 {
		t.Fatalf("estimate first: %+v", b)
	}
	if indexBuildOf("other", st, now) != nil || indexBuildOf("ix", nil, now) != nil {
		t.Fatal("no build")
	}
}
