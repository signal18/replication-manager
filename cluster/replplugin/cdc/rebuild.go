// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/utils/dbhelper"
)

// The shared rebuild path of the read-only destination engines (CDC_S3_STREAM.md, destination
// engines): a checkpoint lands in the InnoDB delta tables beside the destination
// (<t>_replace, <t>_delete, <t>_applied), its position in the same transaction; a rebuild then
// copies a partition into a writable work table <t>_w_<p>, applies its delta, packs it into the
// destination's engine (the Packer) and swaps it in with EXCHANGE PARTITION, the work table
// dropped and the delta emptied after the swap. A work table left by a crash is dropped and
// redone by the next rebuild (its first statement); the live partition is untouched until the
// swap. The public MariaDB destination registers no packer: the S3 packer is the enterprise
// plugin's (repl-mariadb-s3-cdc), packed MyISAM is designed (a job on the child's host).

const (
	// the delta tables' and the work table's names
	replaceSuffix = "_replace"
	deleteSuffix  = "_delete"
	workInfix     = "_w_"
	// rebuildDeadline: one partition's rebuild at most
	rebuildDeadline = 30 * time.Minute
	// countEvery: the partitions' deltas counted against the partition rows at most this often
	countEvery = time.Minute
)

// Packer packs a rebuilt work table into the destination's read-only engine.
type Packer interface {
	// PackEngine is the engine the work table is moved to before the swap (S3)
	PackEngine() string
}

// Rebuilder schedules and runs the rebuilds of a read-only destination's partitions.
type Rebuilder struct {
	Packer Packer
	// ArchiveInterval: every partition with a delta rebuilt this often; PartitionRows: earlier
	// for a partition whose delta reached this many rows; DeferOpen: the partition being written
	// keeps its delta until its range closes
	ArchiveInterval time.Duration
	PartitionRows   int64
	DeferOpen       bool
	// Sources: an index-mode destination's source keys (none: table mode); Describe: the
	// destination's columns and key
	Sources  func(ctx context.Context, conn *sqlx.Conn, schema, table string) ([]dbhelper.SourceKey, error)
	Describe func(ctx context.Context, conn *sqlx.Conn, schema, table string) ([]string, []string, error)

	mu       sync.Mutex
	archived map[string]time.Time // per destination table, its last rebuild round
	counted  map[string]time.Time // per destination table, its deltas last counted
}

// NewRebuilder is a Rebuilder with its bookkeeping.
func NewRebuilder(p Packer) *Rebuilder {
	return &Rebuilder{Packer: p, ArchiveInterval: time.Hour, PartitionRows: 100000, DeferOpen: true,
		archived: map[string]time.Time{}, counted: map[string]time.Time{}}
}

// ArchivedAt is when the partitions of schema.table ("schema.table") were last all rebuilt.
func (d *Rebuilder) ArchivedAt(table string) time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.archived[table]
}

// SetArchivedAt records when the partitions of schema.table were last all rebuilt (a restart's
// memory, and tests).
func (d *Rebuilder) SetArchivedAt(table string, at time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.archived[table] = at
}

// DeltaNames are the delta tables of a destination table: the rows to put, the keys deleted.
func DeltaNames(table string) (replace, del string) {
	return table + replaceSuffix, table + deleteSuffix
}

// AppliedName is the table of a destination's per-partition applied orders (index mode).
func AppliedName(table string) string { return table + "_applied" }

// Maintain rebuilds, when due, every partition of each destination that has a delta:
// at archive-interval since its last run, or earlier when a partition's delta reaches
// archive-partition-rows (counted once a minute at most). With archive-defer-open-partition (the
// default), a partition whose range is still open (the one being written) keeps its delta in the
// InnoDB delta tables until it closes.
func (d *Rebuilder) Maintain(ctx context.Context, w PartitionWork) error {
	conn, err := w.Session(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	var errs []string
	for _, t := range w.Tables {
		k := t.Schema + "." + t.Table
		d.mu.Lock()
		last, seen := d.archived[k]
		if !seen {
			d.archived[k] = w.Now // the first interval counted from the plugin's start
			last = w.Now
		}
		counted := d.counted[k]
		d.mu.Unlock()
		byTime := w.Now.Sub(last) >= d.ArchiveInterval
		byRows := w.Now.Sub(counted) >= countEvery
		if !byTime && !byRows {
			continue
		}
		if srcs, err := d.Sources(ctx, conn, t.Schema, t.Table); err != nil {
			errs = append(errs, fmt.Sprintf("%s: %s", k, err))
			continue
		} else if len(srcs) > 0 {
			if err := d.MaintainIndex(ctx, conn, w, t, srcs, byTime); err != nil {
				errs = append(errs, fmt.Sprintf("%s: %s", k, err))
			} else if byTime {
				d.mu.Lock()
				d.archived[k] = w.Now
				d.mu.Unlock()
			}
			d.mu.Lock()
			d.counted[k] = w.Now
			d.mu.Unlock()
			continue
		}
		parts, err := d.changedPartitions(ctx, conn, t, byTime)
		d.mu.Lock()
		d.counted[k] = w.Now
		d.mu.Unlock()
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %s", k, err))
			continue
		}
		if len(parts) == 0 {
			if byTime {
				d.mu.Lock()
				d.archived[k] = w.Now
				d.mu.Unlock()
			}
			continue
		}
		_, key, err := d.Describe(ctx, conn, t.Schema, t.Table)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %s", k, err))
			continue
		}
		jobs := map[string]func(context.Context) error{}
		for _, p := range parts {
			p := p
			jobs[p] = func(ctx context.Context) error { return d.rebuild(ctx, w, t, p, key) }
		}
		failed := w.Run(ctx, rebuildDeadline, jobs)
		for p, e := range failed {
			errs = append(errs, fmt.Sprintf("%s partition %s: %s (its packed data and its delta kept for the next run)", k, p, e))
		}
		if byTime && len(failed) == 0 {
			d.mu.Lock()
			d.archived[k] = w.Now
			d.mu.Unlock()
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return nil
}

// MaintainIndex is Maintain for an index-mode destination. upTo is the highest order
// of its delta (no checkpoint is written during the round). A partition is rebuilt when its rows to
// put are not empty, or when an entry ordered after its applied order reaches one of its rows; it
// applies the entries in (its applied order, upTo]. A partition no entry reaches is recorded as
// applied up to upTo without being touched. Once every partition applied an entry, it is removed.
// When due by rows only, the partitions whose rows to put reached archive-partition-rows.
func (d *Rebuilder) MaintainIndex(ctx context.Context, conn *sqlx.Conn, w PartitionWork, t PartitionedDest, srcs []dbhelper.SourceKey, all bool) error {
	r, del := DeltaNames(t.Table)
	applied := AppliedName(t.Table)
	upTo, q, err := dbhelper.IndexDeltaMaxSeq(ctx, conn, t.Schema, r, del)
	if err != nil {
		return fmt.Errorf("%w (%s)", err, q)
	}
	wms, q, err := dbhelper.PartitionAppliedSeqs(ctx, conn, t.Schema, applied)
	if err != nil {
		return fmt.Errorf("%w (%s)", err, q)
	}
	names, q, err := dbhelper.GetPartitionNames(ctx, conn, t.Schema, t.Table)
	if err != nil {
		return fmt.Errorf("%w (%s)", err, q)
	}
	// every partition's range, for the live view to find a row's partition
	for _, p := range names {
		if t.Range == nil {
			break
		}
		if lo, hi, ok := t.Range(p); ok {
			if q, err := dbhelper.SetPartitionRange(ctx, conn, t.Schema, applied, p, lo, hi); err != nil {
				return fmt.Errorf("%w (%s)", err, q)
			}
		}
	}
	jobs := map[string]func(context.Context) error{}
	for _, p := range names {
		if d.DeferOpen && !t.Closed(p) {
			continue
		}
		wm := wms[p]
		dirty := false
		if all {
			has, q, err := dbhelper.PartitionHasRows(ctx, conn, t.Schema, r, p)
			if err != nil {
				return fmt.Errorf("%w (%s)", err, q)
			}
			dirty = has
			for _, sk := range srcs {
				if dirty || wm >= upTo {
					break
				}
				q, err := dbhelper.IndexPartitionTouchedSQL(t.Schema, t.Table, p, del, sk, wm)
				if err != nil {
					return err
				}
				var one []int
				if err := conn.SelectContext(ctx, &one, q); err != nil {
					return fmt.Errorf("%w (%s)", err, q)
				}
				dirty = len(one) > 0
			}
		} else {
			n, q, err := dbhelper.CountPartitionRows(ctx, conn, t.Schema, r, p)
			if err != nil {
				return fmt.Errorf("%w (%s)", err, q)
			}
			dirty = n >= d.PartitionRows
		}
		if dirty {
			p, from := p, wm
			jobs[p] = func(ctx context.Context) error { return d.rebuildIndex(ctx, w, t, p, srcs, from, upTo) }
			continue
		}
		if all && wm < upTo {
			if q, err := dbhelper.SetPartitionApplied(ctx, conn, t.Schema, applied, p, upTo); err != nil {
				return fmt.Errorf("%w (%s)", err, q)
			}
			wms[p] = upTo
		}
	}
	failed := w.Run(ctx, rebuildDeadline, jobs)
	var errs []string
	for p, e := range failed {
		errs = append(errs, fmt.Sprintf("partition %s: %s (its packed data and its delta kept for the next run)", p, e))
	}
	for p := range jobs {
		if failed[p] == nil {
			wms[p] = upTo
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	// the entries every partition applied are removed (a deferred or never applied partition
	// keeps them)
	min := upTo
	for _, p := range names {
		if wms[p] < min {
			min = wms[p]
		}
	}
	if min > 0 {
		if q, err := dbhelper.PurgeSourceKeys(ctx, conn, t.Schema, del, min); err != nil {
			return fmt.Errorf("%w (%s)", err, q)
		}
	}
	return nil
}

// rebuildIndex rebuilds one partition of an index-mode destination
// (dbhelper.RebuildIndexPartitionStatements) on a session of its own.
func (d *Rebuilder) rebuildIndex(ctx context.Context, w PartitionWork, t PartitionedDest, partition string, srcs []dbhelper.SourceKey, from, upTo int64) error {
	r, del := DeltaNames(t.Table)
	work, err := WorkTable(t.Table, partition)
	if err != nil {
		return err
	}
	stmts, err := dbhelper.RebuildIndexPartitionStatements(t.Schema, t.Table, partition, r, del, AppliedName(t.Table), work, d.Packer.PackEngine(), srcs, from, upTo)
	if err != nil {
		return err
	}
	conn, err := w.Session(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	for _, q := range stmts {
		if _, err := conn.ExecContext(ctx, q); err != nil {
			conn.ExecContext(context.Background(), stmts[0])
			return fmt.Errorf("%w (%s)", err, q)
		}
	}
	return nil
}

// changedPartitions are the partitions of t with a delta: any of them when the interval is over
// (all), else those whose delta reached archive-partition-rows; the open ones left out when
// deferred.
func (d *Rebuilder) changedPartitions(ctx context.Context, conn *sqlx.Conn, t PartitionedDest, all bool) ([]string, error) {
	r, del := DeltaNames(t.Table)
	names, q, err := dbhelper.GetPartitionNames(ctx, conn, t.Schema, r)
	if err != nil {
		return nil, fmt.Errorf("%w (%s)", err, q)
	}
	var out []string
	for _, p := range names {
		if d.DeferOpen && !t.Closed(p) {
			continue
		}
		var rows int64
		for _, dt := range []string{r, del} {
			if all {
				has, q, err := dbhelper.PartitionHasRows(ctx, conn, t.Schema, dt, p)
				if err != nil {
					return nil, fmt.Errorf("%w (%s)", err, q)
				}
				if has {
					rows++
				}
				continue
			}
			n, q, err := dbhelper.CountPartitionRows(ctx, conn, t.Schema, dt, p)
			if err != nil {
				return nil, fmt.Errorf("%w (%s)", err, q)
			}
			rows += n
		}
		if (all && rows > 0) || (!all && rows >= d.PartitionRows) {
			out = append(out, p)
		}
	}
	return out, nil
}

// workTable is the work table of a partition: <t>_w_<p>, within MariaDB's 64 characters.
func WorkTable(table, partition string) (string, error) {
	n := table + workInfix + partition
	if len(n) > 64 {
		return "", fmt.Errorf("the work table %s is longer than 64 characters: shorten the destination table's name", n)
	}
	return n, nil
}

// rebuild rebuilds one partition from its delta (dbhelper.RebuildPartitionStatements) on a
// session of its own.
func (d *Rebuilder) rebuild(ctx context.Context, w PartitionWork, t PartitionedDest, partition string, key []string) error {
	r, del := DeltaNames(t.Table)
	work, err := WorkTable(t.Table, partition)
	if err != nil {
		return err
	}
	stmts, err := dbhelper.RebuildPartitionStatements(t.Schema, t.Table, partition, r, del, work, d.Packer.PackEngine(), key)
	if err != nil {
		return err
	}
	conn, err := w.Session(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	for _, q := range stmts {
		if _, err := conn.ExecContext(ctx, q); err != nil {
			// the work table dropped, the partition's packed data and its delta kept
			conn.ExecContext(context.Background(), stmts[0])
			return fmt.Errorf("%w (%s)", err, q)
		}
	}
	return nil
}
