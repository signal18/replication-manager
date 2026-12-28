// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.
package cdc

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/plugins/replication/wire"
)

// streamPoll: how often an init's write pool looks for the next part while its writers are busy
const streamPoll = 200 * time.Millisecond

// streamIdle: how long an init's write pool with nothing in flight waits for the next part before
// it hands back to the apply round (a schema element, another index's checkpoint)
const streamIdle = 2 * time.Second

// streamPart is a part of an init taken by the write pool: read, prepared, being written.
type streamPart struct {
	cp   *readCheckpoint
	rows int64
	err  error
	done bool
}

// applyInitStream writes the parts of one init with a pool of replication-plugin-threads writers
// that spans the parts as they arrive (CDC_S3_STREAM.md, "The load speed of a build"): first, an
// init part read, is written at once, and every next part of the same init is read, prepared and
// handed to the pool as soon as the publisher has cut it, while the others write; a writer that
// ends takes the next job at once. A load window written whole before the next one was read left
// the writers idle between windows, and a window held only the parts queued when it started (1,
// 8, 8, 3 for 16 threads, 08/12). The position moves to the highest part with every earlier one
// written whole, saved as it moves; a part written after a failed one is applied again. The parts
// held are bounded by twice the threads and by the window's bytes (loadWindowBytes: the spool's
// room). It returns the checkpoint read after the init's parts that it did not apply (another
// element, the init-end), or nil.
func (a *applier) applyInitStream(ctx context.Context, db *sqlx.DB, first *readCheckpoint, done *wire.Applied, appliedPath string) (*readCheckpoint, error) {
	defer timeStage(stageWindow)()
	in := first.m.Init
	idx, ok := a.indexByID(in.Index)
	if !ok || done.Paused[in.Index] != "" || a.initSuperseded(in) {
		// an index no longer configured or paused, or its init superseded: its part skipped
		releaseSpool(first.files)
		done.Seq = first.seq
		if first.m.GTID != "" {
			done.GTID = first.m.GTID
		}
		if err := a.save(appliedPath, *done); err != nil {
			return nil, err
		}
		a.tr.Ack(first.seq)
		a.progressed(*done)
		return nil, nil
	}
	key := wire.InitKey(in.Index, in.Schema, in.Table)
	threads := threadsOf(a.cfg.Threads)
	deleteFirst := a.initPartDeletes(key)
	slots := make(chan struct{}, a.initWriters(idx, threads))
	unordered := !keyOrderedLoad(idx.TargetEngineName())
	turns := map[string]chan struct{}{}
	maxParts := 2 * threads
	capBytes := loadWindowBytes()
	ended := make(chan *streamPart, maxParts)
	var parts []*streamPart // in sequence order, from the first not committed
	var held int64
	var failed error
	partFailed := false // a part of this stream failed: the parts after it stay to delete first
	var next *readCheckpoint
	started := time.Now()
	var total int64

	launch := func(c *readCheckpoint) error {
		wire.MapManifestSchemas(&c.m, a.cfg.SchemaMap)
		c.m.Tables = intoTable(c.m.Tables, buildTable(done, c.m.Init.Schema, c.m.Init.Table))
		a.markInitTables(c.m.Tables)
		if c.m.SourceTime > 0 {
			a.mu.Lock()
			a.lastSourceTime = c.m.SourceTime
			a.mu.Unlock()
		}
		p := &streamPart{cp: c}
		parts = append(parts, p)
		held += filesBytes(c.files)
		// the parts that a previous attempt may have written delete their keys first, until a part
		// of this process is applied whole; the parts after them are new rows. After a failed part
		// of this process: every part it had handed to its writers (the queued ones went on
		// writing after the failure; written again without a delete, their rows were loaded
		// twice). After a process start: the first maxParts of the stream, what a stopped process
		// had launched at most past its position while the parts ended in order (a slow part
		// with many ended after it can reach further: not known after a restart)
		withDeletes := deleteFirst && (c.seq < first.seq+int64(maxParts) || c.seq <= a.initLaunchedTo(key))
		a.initLaunchedAt(key, c.seq)
		w, err := a.prepareInitPart(ctx, db, idx, c.m, c.files, withDeletes, building(done, c.m.Init.Schema, c.m.Init.Table))
		if err != nil {
			// as a part failed in its write: the parts after it delete their keys first, whatever
			// prepareInitPart may have done
			partFailed = true
			a.initPartFailed(key)
			p.err, p.done = err, true
			return err
		}
		if w == nil {
			p.done = true
			return nil
		}
		w.slots, w.unordered = slots, unordered
		a.orderTurns(w, turns)
		go func() {
			defer func() {
				if r := recover(); r != nil {
					p.err = fmt.Errorf("panic in the write: %v", r)
				}
				ended <- p
			}()
			p.rows, p.err = a.writeInitPart(ctx, db, idx, w, max(1, len(w.groups)))
		}()
		return nil
	}
	running := func() int {
		n := 0
		for _, p := range parts {
			if !p.done {
				n++
			}
		}
		return n
	}
	// commit moves the position over the parts written whole, in order
	commit := func() error {
		k := 0
		for k < len(parts) && parts[k].done && parts[k].err == nil {
			k++
		}
		if k == 0 {
			return nil
		}
		for _, p := range parts[:k] {
			done.Seq = p.cp.seq
			if p.cp.m.GTID != "" {
				done.GTID = p.cp.m.GTID
			}
			a.initRowsAdd(key, p.rows)
			total += p.rows
			held -= filesBytes(p.cp.files)
			releaseSpool(p.cp.files)
		}
		if !partFailed {
			// parts that ended whole after a failed one must not mark the init clean: the next
			// round applies the failed part and those after it again, keys deleted first
			a.initPartsApplied(key)
		}
		if err := a.save(appliedPath, *done); err != nil {
			return err
		}
		for _, p := range parts[:k] {
			a.tr.Ack(p.cp.seq)
		}
		a.progressed(*done)
		a.tellInFlight()
		parts = append([]*streamPart(nil), parts[k:]...)
		return nil
	}
	// take reads the next checkpoint when the publisher has cut it: a part of this init goes to the
	// pool, anything else is left for the apply round (next)
	lastSeq := first.seq
	take := func() (bool, error) {
		seq := lastSeq + 1
		if !slices.Contains(a.tr.Pending(lastSeq), seq) {
			return false, nil
		}
		if stale, err := a.tr.Stale(); err != nil || wire.InStaleRanges(stale, seq) {
			return false, err // a stale range: the apply round skips it
		}
		m, files, err := a.readCached(seq)
		if err != nil {
			return false, fmt.Errorf("checkpoint %d: %w", seq, err)
		}
		c := &readCheckpoint{seq: seq, m: m, files: files}
		if c.m.Init == nil || c.m.Init.Last || c.m.Init.Index != in.Index || c.m.Init.Schema != in.Schema || c.m.Init.Table != in.Table || !a.loadsConcurrently(c.m) {
			next = c
			return false, nil
		}
		lastSeq = seq
		return true, launch(c)
	}

	failed = launch(first)
	idleSince := time.Now()
	for failed == nil || running() > 0 {
		// hand jobs to the pool while it has room
		for failed == nil && next == nil && running() < maxParts && held < capBytes && (a.deadline.IsZero() || time.Now().Before(a.deadline)) && ctx.Err() == nil {
			took, err := take()
			if err != nil {
				failed = err
			}
			if !took {
				break
			}
			idleSince = time.Now()
		}
		if running() == 0 {
			if failed != nil || next != nil || time.Since(idleSince) > streamIdle || ctx.Err() != nil || (!a.deadline.IsZero() && time.Now().After(a.deadline)) {
				break
			}
		}
		select {
		case p := <-ended:
			p.done = true
			if p.err != nil && failed == nil {
				partFailed = true
				a.initPartFailed(key)
				failed = fmt.Errorf("checkpoint %d: %w", p.cp.seq, p.err)
			}
			if err := commit(); err != nil && failed == nil {
				failed = err
			}
		case <-time.After(streamPoll):
		case <-ctx.Done():
			if failed == nil {
				failed = ctx.Err()
			}
		}
	}
	if err := commit(); err != nil && failed == nil {
		failed = err
	}
	for _, p := range parts {
		releaseSpool(p.cp.files) // not applied whole: read again at the next round
	}
	if took := time.Since(started).Seconds(); took > 0 && total > 0 {
		a.inFlight().Observe(float64(total) / took)
	}
	return next, failed
}

// initWriters is the writers of an init's pool: the threads, at most the writer memory
// (InitWriterMemoryMB) over the destination's cost per writer of the index's engine; the status says
// so when it bounds them. Unbounded, 16 MyRocks bulk loads killed a 16 GB server twice (08/12).
func (a *applier) initWriters(idx wire.Index, threads int) int {
	c, ok := a.dest.(InitWriterCoster)
	if !ok || a.cfg.InitWriterMemoryMB <= 0 {
		return threads
	}
	cost := c.InitWriterMB(loadEngine(idx, !a.cfg.NoShadow))
	if cost <= 0 {
		return threads
	}
	n := max(1, a.cfg.InitWriterMemoryMB/cost)
	if n < threads {
		a.setVersionNote(fmt.Sprintf("init writers bounded to %d of %d: %d MB of writer memory (replication-plugin-init-writer-memory-mb) at %d MB per writer", n, threads, a.cfg.InitWriterMemoryMB, cost))
		return n
	}
	return threads
}
