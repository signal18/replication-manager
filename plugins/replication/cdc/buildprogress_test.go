// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"context"
	"testing"

	"github.com/signal18/replication-manager/plugins/replication/wire"
)

// The status says each version being built: its phase, its rows loaded, its checkpoints waiting,
// its partitions done at its end; a version no longer building is forgotten.
func TestBuildProgress(t *testing.T) {
	tr := newBuildTrack()
	key := wire.InitKey("ix@1", "dwh", "t")
	tr.rowsFrom(key)
	tr.rowsAdd(key, 500)
	tr.setPending(uuidA, 3)
	vs := []wire.IndexVersions{{Schema: "dwh", Table: "t", Building: &wire.IndexVersion{UUID: uuidA, Index: "ix@1", Sub: true, Seq: 7, At: "2026-12-07T14:00:00Z"}}}
	p := tr.progress(vs, 9)
	if len(p) != 1 || p[0].Phase != wire.BuildLoading || p[0].Index != "ix" || p[0].RowsLoaded != 500 || !p[0].RowsKnown || p[0].Waiting != 3 || p[0].AppliedSeq != 7 || p[0].Table != "dwh.t" {
		t.Fatalf("%+v", p)
	}
	// its end: the partitions' jobs counted as they end
	tr.setFinishing(uuidA, true)
	jobs := tr.countParts(uuidA, map[string]func(context.Context) error{"p0": func(context.Context) error { return nil }, "p1": func(context.Context) error { return nil }})
	jobs["p0"](context.Background())
	if p = tr.progress(vs, 0); p[0].Phase != wire.BuildFinishing || p[0].PartsDone != 1 || p[0].PartsTotal != 2 || p[0].FinishingAt == "" {
		t.Fatalf("%+v", p)
	}
	tr.setFinishing(uuidA, false)
	vs[0].Building.InitDone = true
	if p = tr.progress(vs, 0); p[0].Phase != wire.BuildCatchingUp {
		t.Fatalf("%+v", p)
	}
	// built in the live stream: the live stream's checkpoints waiting; waiting for room
	vs[0].Building.Sub, vs[0].Building.Waiting = false, "no room"
	if p = tr.progress(vs, 9); p[0].Waiting != 9 || p[0].Phase != wire.BuildWaiting || p[0].WaitingFor != "no room" {
		t.Fatalf("%+v", p)
	}
	// switched: forgotten
	if p = tr.progress([]wire.IndexVersions{{Schema: "dwh", Table: "t"}}, 0); len(p) != 0 || len(tr.rows) != 0 || len(tr.pending) != 0 || len(tr.partsTotal) != 0 {
		t.Fatalf("%+v %v", p, tr)
	}
}

// A reload's progress knows the rows of the version it replaces, and that nothing is loaded before
// its stream's first checkpoint is applied.
func TestBuildProgressPreviousRows(t *testing.T) {
	tr := newBuildTrack()
	vs := []wire.IndexVersions{{Schema: "dwh", Table: "t", Current: &wire.IndexVersion{UUID: uuidB, Rows: 214256667},
		Building: &wire.IndexVersion{UUID: uuidA, Index: "ix@1", Sub: true}}}
	p := tr.progress(vs, 0)
	if p[0].PreviousRows != 214256667 || !p[0].RowsKnown || p[0].RowsLoaded != 0 {
		t.Fatalf("%+v", p)
	}
	vs[0].Building.Seq = 3 // applied, its count lost (a restart): unknown
	if p = tr.progress(vs, 0); p[0].RowsKnown {
		t.Fatalf("%+v", p)
	}
}

// A version's applier counts into its live applier's progress.
func TestBuildProgressShared(t *testing.T) {
	a := &applier{}
	va := a.versionApplier(nil, uuidA, nil)
	va.initRowsFrom("k")
	va.initRowsAdd("k", 42)
	if a.track() != va.builds || a.track().rows["k"] != 42 {
		t.Fatal("not shared")
	}
}
