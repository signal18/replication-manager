// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"context"
	"sync"
	"time"

	"github.com/signal18/replication-manager/plugins/replication/wire"
)

// buildTrack is what the status says of the versions being built (wire.BuildProgress), shared by
// the live applier and the appliers of its versions' paths (versionApplier), which apply a
// version's init in another applier: the rows of each init loaded (by InitKey, as initRows), the
// checkpoints of each version's path waiting (counted once per version turn, applyVersions: a
// stream's listing is never run by the status), the versions at their init's end (finishInit).
type buildTrack struct {
	mu        sync.Mutex
	rows      map[string]int64
	known     map[string]bool
	pending   map[string]int64
	finishing map[string]time.Time
	// parts: the partitions' jobs of a version's init end (packVersion), done and given
	partsDone, partsTotal map[string]int64
}

func newBuildTrack() *buildTrack {
	return &buildTrack{rows: map[string]int64{}, known: map[string]bool{}, pending: map[string]int64{}, finishing: map[string]time.Time{},
		partsDone: map[string]int64{}, partsTotal: map[string]int64{}}
}

// track is the applier's buildTrack, made on first use; a version's applier gets its live one's.
func (a *applier) track() *buildTrack {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.builds == nil {
		a.builds = newBuildTrack()
	}
	return a.builds
}

func (t *buildTrack) rowsFrom(key string) {
	t.mu.Lock()
	t.rows[key], t.known[key] = 0, true
	t.mu.Unlock()
}

func (t *buildTrack) rowsAdd(key string, n int64) {
	t.mu.Lock()
	t.rows[key] += n
	t.mu.Unlock()
}

func (t *buildTrack) setPending(uuid string, n int64) {
	t.mu.Lock()
	t.pending[uuid] = n
	t.mu.Unlock()
}

func (t *buildTrack) setFinishing(uuid string, on bool) {
	t.mu.Lock()
	if on {
		t.finishing[uuid] = time.Now()
	} else {
		delete(t.finishing, uuid)
	}
	t.mu.Unlock()
}

// partsGiven counts n partitions' jobs given for version uuid; partDone one of them ended.
func (t *buildTrack) partsGiven(uuid string, n int) {
	t.mu.Lock()
	t.partsTotal[uuid] += int64(n)
	t.mu.Unlock()
}

func (t *buildTrack) partDone(uuid string) {
	t.mu.Lock()
	t.partsDone[uuid]++
	t.mu.Unlock()
}

// partsAdd adds given pieces of work and done ones to version uuid's progress (PartitionWork.Parts).
func (t *buildTrack) partsAdd(uuid string, given, done int) {
	if uuid == "" {
		return
	}
	t.mu.Lock()
	t.partsTotal[uuid] += int64(given)
	t.partsDone[uuid] += int64(done)
	t.mu.Unlock()
}

// countParts wraps the jobs of a version's init end so each one ended is counted.
func (t *buildTrack) countParts(uuid string, jobs map[string]func(context.Context) error) map[string]func(context.Context) error {
	if uuid == "" {
		return jobs
	}
	t.partsGiven(uuid, len(jobs))
	out := make(map[string]func(context.Context) error, len(jobs))
	for k, f := range jobs {
		f := f
		out[k] = func(ctx context.Context) error {
			defer t.partDone(uuid)
			return f(ctx)
		}
	}
	return out
}

// progress is the status's line of each version being built of versions (the applier's copy),
// livePending the live stream's checkpoints waiting (a version built in the live stream); the
// entries of versions no longer building are forgotten (bounded by the versions, F4).
func (t *buildTrack) progress(versions []wire.IndexVersions, livePending int64) []wire.BuildProgress {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []wire.BuildProgress
	keepKeys, keepUUIDs := map[string]bool{}, map[string]bool{}
	for _, vs := range versions {
		b := vs.Building
		if b == nil {
			continue
		}
		key := wire.InitKey(b.Index, vs.Schema, vs.Table)
		keepKeys[key], keepUUIDs[b.UUID] = true, true
		p := wire.BuildProgress{Index: indexName(b.Index), Table: vs.Schema + "." + vs.Table, UUID: b.UUID, AppliedSeq: b.Seq,
			RowsLoaded: t.rows[key], RowsKnown: t.known[key], StartedAt: b.At, WaitingFor: b.Waiting}
		p.Waiting = t.pending[b.UUID]
		p.PartsDone, p.PartsTotal = t.partsDone[b.UUID], t.partsTotal[b.UUID]
		if vs.Current != nil {
			p.PreviousRows = vs.Current.Rows
		}
		if !p.RowsKnown && b.Seq == 0 {
			// nothing of its stream applied yet: no row loaded, known
			p.RowsKnown = true
		}
		if !b.Sub {
			p.Waiting = livePending
		}
		switch {
		case b.Waiting != "":
			p.Phase = wire.BuildWaiting
		case !t.finishing[b.UUID].IsZero():
			p.Phase = wire.BuildFinishing
			p.FinishingAt = t.finishing[b.UUID].UTC().Format(time.RFC3339)
		case b.InitDone:
			p.Phase = wire.BuildCatchingUp
		default:
			p.Phase = wire.BuildLoading
		}
		out = append(out, p)
	}
	for k := range t.rows {
		if !keepKeys[k] {
			delete(t.rows, k)
			delete(t.known, k)
		}
	}
	for _, m := range []map[string]int64{t.pending, t.partsDone, t.partsTotal} {
		for u := range m {
			if !keepUUIDs[u] {
				delete(m, u)
			}
		}
	}
	return out
}
