// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/utils/dbhelper"
)

// The shared rebuild path of the read-only destination engines (CDC_S3_STREAM.md, destination
// engines): a checkpoint lands in the InnoDB delta tables of its index, in the CDC's schema
// (cdc_<index>_<schema>_<table>_replace, _delete, _applied: DeltaNames), its position in the same
// transaction. Each partition of the destination is a plain table of its own, <t>_<p>
// (PartTable, dbhelper.PartitionTableName), and the destination <t> the front over them (the S3
// packer's: a Spider table of the same partitioning, each partition reading its table by the
// COMMENT). A rebuild never renames a packed table (an S3 table's RENAME copies its objects): it
// writes the partition's next table (NextPartTable: <t>_<p> and <t>_<p>_g in turn) from the table
// the front reads, applies the delta, packs it under its own name (the Packer), has the packer
// point the front's partition at it (Repoint: the front made again, metadata only, one RENAME of
// the front), then drops the table it replaced and empties the delta. No EXCHANGE PARTITION and no
// partitioned table of the packed engine: MariaDB 12.3's S3 engine crashed the server whenever a
// partitioned S3 table was opened during an exchange (ha_s3::discover_check_version, 03-04/12). A
// next table left by a crash is dropped by the next rebuild (its first statement); the table the
// front reads is untouched until the repoint. The public MariaDB destination registers no packer: the S3 packer is the enterprise
// plugin's (repl-mariadb-s3-cdc), packed Aria is designed (whole tables only: a job on the child's host).

const (
	// rebuildDeadline: one partition's rebuild at most
	rebuildDeadline = 30 * time.Minute
	// countEvery: the partitions' deltas counted against the partition rows at most this often
	countEvery = time.Minute
)

// Packer packs a rebuilt partition into the destination's read-only engine and points the
// destination's front at it.
type Packer interface {
	// PackEngine is the engine a partition's next table is moved to before the front reads it (S3)
	PackEngine() string
	// Repoint makes the front schema.table read partition from the table next (one at a time:
	// the Rebuilder serializes them, each one reads the front's other partitions afresh)
	Repoint(ctx context.Context, conn *sqlx.Conn, schema, table, partition, next string) error
}

// Sealer, optional on a Packer, seals the next tables a rebuild round built before any of them is
// read (packed Aria: aria_pack on their closed files, by the database jobs): called once per round
// with every table the round built, after their build and before their repoint, so a round of N
// partitions waits for one pack, not N (CDC_S3_STREAM.md, "Packed Aria, per partition"). An error
// fails every partition of the round: their next tables dropped, the front unchanged, the delta kept.
type Sealer interface {
	// Seals: the destination seals its rebuilds (false: each partition repointed once built)
	Seals() bool
	Seal(ctx context.Context, conn *sqlx.Conn, schema string, tables []string) error
}

// builtPart is a partition whose next table a sealed round built: what its repoint needs.
type builtPart struct {
	partition, next string
	drop            string   // the statement that drops next (the build's first)
	after           []string // run after the repoint
}

// sealRound collects the partitions a round built when the Packer is a Sealer (nil otherwise: each
// partition repointed as soon as it is built).
type sealRound struct {
	mu    sync.Mutex
	built []builtPart
}

func (d *Rebuilder) newRound() *sealRound {
	if s, ok := d.Packer.(Sealer); ok && s.Seals() {
		return &sealRound{}
	}
	return nil
}

// finishRound seals the partitions round built, then repoints each and runs its after statements,
// one at a time; the failed ones by partition.
func (d *Rebuilder) finishRound(ctx context.Context, w PartitionWork, t PartitionedDest, round *sealRound) map[string]error {
	failed := map[string]error{}
	if round == nil || len(round.built) == 0 {
		return failed
	}
	conn, err := rebuildSession(ctx, w, t.Schema)
	if err == nil {
		defer conn.Close()
		tables := make([]string, len(round.built))
		for i, b := range round.built {
			tables[i] = b.next
		}
		err = d.Packer.(Sealer).Seal(ctx, conn, t.Schema, tables)
	}
	if err != nil {
		for _, b := range round.built {
			if conn != nil {
				d.exec(context.Background(), conn, b.drop)
			}
			failed[b.partition] = fmt.Errorf("the seal of its next table %s: %w", b.next, err)
		}
		return failed
	}
	for _, b := range round.built {
		if err := d.repointAfter(ctx, conn, t, b); err != nil {
			failed[b.partition] = err
		}
	}
	return failed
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
	seqKeyed map[string]bool      // per destination table, its delta's order index checked
	// ddlMu: one engine DDL at a time across the partition jobs (the pack, the repoint, a drop of a
	// table that may be packed, the copy out of a packed table: engineDDL). MariaDB 12.3's S3
	// engine crashed the server (SIGSEGV in ha_s3::discover_check_version) when the partitioned S3
	// table of the former layout was opened during an exchange (a test child 03-04/12); the
	// statements that open a packed table stay one at a time as a margin. The deltas applied to the
	// work tables still run in parallel.
	ddlMu sync.Mutex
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

// DeltaNames are the delta tables of the destination schema.table of index, in wire.CDCSchema:
// the rows to put, the keys deleted (TableName, roles replace and delete).
func DeltaNames(index, schema, table string) (replace, del string) {
	return TableName(index, schema, table, RoleReplace), TableName(index, schema, table, RoleDelete)
}

// AppliedName is the table of a destination's per-partition applied orders (index mode), in
// wire.CDCSchema.
func AppliedName(index, schema, table string) string {
	return TableName(index, schema, table, RoleApplied)
}

// deltaOf is the delta tables of a partitioned destination, by its index.
func deltaOf(t PartitionedDest) (replace, del, applied string) {
	index := t.Index.Name
	if index == "" {
		index = IndexOfDest(t.Schema, t.Table)
	}
	r, d := DeltaNames(index, t.Schema, t.BaseName())
	return r, d, AppliedName(index, t.Schema, t.BaseName())
}

// Maintain rebuilds, when due, every partition of each destination that has a delta:
// at archive-interval since its last run, or earlier when a partition's delta reaches
// archive-partition-rows (counted once a minute at most). With archive-defer-open-partition (the
// default), a partition whose range is still open (the one being written) keeps its delta in the
// InnoDB delta tables until it closes.
func (d *Rebuilder) Maintain(ctx context.Context, w PartitionWork) error {
	return d.maintain(ctx, w, false)
}

// PackAll rebuilds now every closed partition of w's tables that has a delta, whatever the
// interval (a version packed before it is read: VersionPacker).
func (d *Rebuilder) PackAll(ctx context.Context, w PartitionWork) error {
	return d.maintain(ctx, w, true)
}

func (d *Rebuilder) maintain(ctx context.Context, w PartitionWork, force bool) error {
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
		byTime := force || w.Now.Sub(last) >= d.ArchiveInterval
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
		reads, q, err := dbhelper.FrontPartitionTables(ctx, conn, t.Schema, t.Table)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %s (%s)", k, err, q))
			continue
		}
		jobs := map[string]func(context.Context) error{}
		round := d.newRound()
		for _, p := range parts {
			p, read := p, reads[p]
			jobs[p] = func(ctx context.Context) error { return d.rebuild(ctx, w, t, p, read, key, round) }
		}
		failed := w.Run(ctx, rebuildDeadline, jobs)
		if failed == nil {
			failed = map[string]error{}
		}
		maps.Copy(failed, d.finishRound(ctx, w, t, round))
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
	r, del, applied := deltaOf(t)
	// a delta made before its order was indexed gets the index once per process (online): the
	// MAX below reads it, a full scan of the delta otherwise
	k := t.Schema + "." + t.Table
	d.mu.Lock()
	keyed := d.seqKeyed[k]
	d.mu.Unlock()
	if !keyed {
		if q, err := dbhelper.EnsureDeltaSeqKey(ctx, conn, wire.CDCSchema, r); err != nil {
			return fmt.Errorf("%w (%s)", err, q)
		}
		d.mu.Lock()
		if d.seqKeyed == nil {
			d.seqKeyed = map[string]bool{}
		}
		d.seqKeyed[k] = true
		d.mu.Unlock()
	}
	upTo, q, err := dbhelper.IndexDeltaMaxSeq(ctx, conn, wire.CDCSchema, r, del)
	if err != nil {
		return fmt.Errorf("%w (%s)", err, q)
	}
	wms, q, err := dbhelper.PartitionAppliedSeqs(ctx, conn, wire.CDCSchema, applied)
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
			if q, err := dbhelper.SetPartitionRange(ctx, conn, wire.CDCSchema, applied, p, lo, hi); err != nil {
				return fmt.Errorf("%w (%s)", err, q)
			}
		}
	}
	reads, q, err := dbhelper.FrontPartitionTables(ctx, conn, t.Schema, t.Table)
	if err != nil {
		return fmt.Errorf("%w (%s)", err, q)
	}
	jobs := map[string]func(context.Context) error{}
	round := d.newRound()
	for _, p := range names {
		if d.DeferOpen && !t.Closed(p) {
			continue
		}
		wm := wms[p]
		dirty := false
		if all {
			has, q, err := dbhelper.PartitionHasRows(ctx, conn, wire.CDCSchema, r, p)
			if err != nil {
				return fmt.Errorf("%w (%s)", err, q)
			}
			dirty = has
			for _, sk := range srcs {
				if dirty || wm >= upTo {
					break
				}
				part, err := currentPartTable(t, reads, p)
				if err != nil {
					return err
				}
				q, err := dbhelper.IndexPartitionTouchedSQL(t.Schema, part, wire.CDCSchema, del, sk, wm)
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
			n, q, err := dbhelper.CountPartitionRows(ctx, conn, wire.CDCSchema, r, p)
			if err != nil {
				return fmt.Errorf("%w (%s)", err, q)
			}
			dirty = n >= d.PartitionRows
		}
		if dirty {
			p, from, cur := p, wm, reads[p]
			jobs[p] = func(ctx context.Context) error { return d.rebuildIndex(ctx, w, t, p, cur, srcs, from, upTo, round) }
			continue
		}
		if all && wm < upTo {
			if q, err := dbhelper.SetPartitionApplied(ctx, conn, wire.CDCSchema, applied, p, upTo); err != nil {
				return fmt.Errorf("%w (%s)", err, q)
			}
			wms[p] = upTo
		}
	}
	failed := w.Run(ctx, rebuildDeadline, jobs)
	if failed == nil {
		failed = map[string]error{}
	}
	maps.Copy(failed, d.finishRound(ctx, w, t, round))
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
		if q, err := dbhelper.PurgeSourceKeys(ctx, conn, wire.CDCSchema, del, min); err != nil {
			return fmt.Errorf("%w (%s)", err, q)
		}
	}
	return nil
}

// rebuildIndex rebuilds one partition of an index-mode destination
// (dbhelper.RebuildIndexPartitionStatements) on a session of its own; read is the table the front
// read it from at the round's start ("" for its base's).
func (d *Rebuilder) rebuildIndex(ctx context.Context, w PartitionWork, t PartitionedDest, partition, read string, srcs []dbhelper.SourceKey, from, upTo int64, round *sealRound) error {
	r, del, applied := deltaOf(t)
	cur, next, err := partGeneration(t, partition, read)
	if err != nil {
		return err
	}
	fresh, cols, err := d.freshPartition(ctx, w, t, cur, del, from, upTo)
	if err != nil {
		return err
	}
	build, after, err := dbhelper.RebuildIndexPartitionStatements(t.Schema, cur, next, partition, wire.CDCSchema, r, del, applied, d.Packer.PackEngine(), srcs, from, upTo, fresh, cols)
	if err != nil {
		return err
	}
	return d.runRebuild(ctx, w, t, partition, next, build, after, round)
}

// freshPartition: the rebuild of a partition of an index-mode destination is its rows to put alone
// (a version's first pack: its partition's table empty, no change entry in (from, upTo]), and the
// pack engine is packed Aria or S3: next is then made empty in Aria (an S3 table takes no row: it is
// moved to S3 once filled) and filled by one INSERT (CDC_S3_STREAM.md, "The load speed of a
// build", 16). cols: the destination's columns.
func (d *Rebuilder) freshPartition(ctx context.Context, w PartitionWork, t PartitionedDest, cur, del string, from, upTo int64) (bool, []string, error) {
	if pe := d.Packer.PackEngine(); (!strings.EqualFold(pe, dbhelper.EngineAriaPacked) && !strings.EqualFold(pe, "S3")) || d.Describe == nil {
		return false, nil, nil
	}
	conn, err := w.Session(ctx)
	if err != nil {
		return false, nil, err
	}
	defer conn.Close()
	fresh, q, err := dbhelper.IndexPartitionFresh(ctx, conn, t.Schema, cur, wire.CDCSchema, del, from, upTo)
	if err != nil {
		return false, nil, fmt.Errorf("%w (%s)", err, q)
	}
	if !fresh {
		return false, nil, nil
	}
	cols, _, err := d.Describe(ctx, conn, t.Schema, t.Table)
	if err != nil {
		return false, nil, err
	}
	return true, cols, nil
}

// runRebuild runs a partition's rebuild on a session of its own: build (its next table made and
// packed), the front pointed at next (Packer.Repoint, one at a time), after (the table it replaced
// dropped, the delta emptied). A failure in build drops next (the front still reads the table it
// read, the delta kept); a failure after the repoint leaves the rest to the next run.
func (d *Rebuilder) runRebuild(ctx context.Context, w PartitionWork, t PartitionedDest, partition, next string, build, after []string, round *sealRound) error {
	conn, err := rebuildSession(ctx, w, t.Schema)
	if err != nil {
		return err
	}
	defer conn.Close()
	own := "`" + t.Schema + "`.`" + next + "`"
	for _, q := range build {
		if _, err := d.execBuild(ctx, conn, q, own); err != nil {
			d.exec(context.Background(), conn, build[0])
			return fmt.Errorf("%w (%s)", err, q)
		}
	}
	b := builtPart{partition: partition, next: next, drop: build[0], after: after}
	if round != nil {
		// sealed with the round's other partitions, then repointed (finishRound)
		round.mu.Lock()
		round.built = append(round.built, b)
		round.mu.Unlock()
		return nil
	}
	return d.repointAfter(ctx, conn, t, b)
}

// repointAfter points the front's partition at its next table (Packer.Repoint, one at a time),
// then runs its after statements (the table it replaced dropped, the delta emptied). A failed
// repoint drops next (the front still reads the table it read, the delta kept).
func (d *Rebuilder) repointAfter(ctx context.Context, conn *sqlx.Conn, t PartitionedDest, b builtPart) error {
	d.ddlMu.Lock()
	err := d.Packer.Repoint(ctx, conn, t.Schema, t.Table, b.partition, b.next)
	d.ddlMu.Unlock()
	if err != nil {
		d.exec(context.Background(), conn, b.drop)
		return fmt.Errorf("the front's partition %s to %s: %w", b.partition, b.next, err)
	}
	for _, q := range b.after {
		if _, err := d.exec(ctx, conn, q); err != nil {
			return fmt.Errorf("%w (%s)", err, q)
		}
	}
	return nil
}

// changedPartitions are the partitions of t with a delta: any of them when the interval is over
// (all), else those whose delta reached archive-partition-rows; the open ones left out when
// deferred.
func (d *Rebuilder) changedPartitions(ctx context.Context, conn *sqlx.Conn, t PartitionedDest, all bool) ([]string, error) {
	r, del, _ := deltaOf(t)
	names, q, err := dbhelper.GetPartitionNames(ctx, conn, wire.CDCSchema, r)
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
				has, q, err := dbhelper.PartitionHasRows(ctx, conn, wire.CDCSchema, dt, p)
				if err != nil {
					return nil, fmt.Errorf("%w (%s)", err, q)
				}
				if has {
					rows++
				}
				continue
			}
			n, q, err := dbhelper.CountPartitionRows(ctx, conn, wire.CDCSchema, dt, p)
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

// PartTable is the table holding a partition of the destination table: <t>_<p>
// (dbhelper.PartitionTableName).
func PartTable(table, partition string) (string, error) {
	return dbhelper.PartitionTableName(table, partition)
}

// genSuffix: the second name a partition's table takes in turn (NextPartTable)
const genSuffix = "_g"

// NextPartTable is the table a partition's rebuild writes, beside the one the front reads (cur):
// <t>_<p> and <t>_<p>_g in turn, within MariaDB's 64 characters.
func NextPartTable(table, partition, cur string) (string, error) {
	part, err := PartTable(table, partition)
	if err != nil {
		return "", err
	}
	if cur != part {
		return part, nil
	}
	n := part + genSuffix
	if len(n) > 64 {
		return "", fmt.Errorf("the table %s is longer than 64 characters: shorten the destination table's name", n)
	}
	return n, nil
}

// currentPartTable is the table the front reads partition p from (reads: the front's), its
// base's <t>_<p> when the front names none.
func currentPartTable(t PartitionedDest, reads map[string]string, p string) (string, error) {
	if r := reads[p]; r != "" {
		return r, nil
	}
	return PartTable(t.BaseName(), p)
}

// partGeneration is the table a partition is read from (read, or its base's) and the one its
// rebuild writes.
func partGeneration(t PartitionedDest, partition, read string) (cur, next string, err error) {
	if cur, err = currentPartTable(t, map[string]string{partition: read}, partition); err != nil {
		return
	}
	next, err = NextPartTable(t.BaseName(), partition, cur)
	return
}

// rebuild rebuilds one partition from its delta (dbhelper.RebuildPartitionStatements); read is
// the table the front read it from at the round's start ("" for its base's).
func (d *Rebuilder) rebuild(ctx context.Context, w PartitionWork, t PartitionedDest, partition, read string, key []string, round *sealRound) error {
	r, del, _ := deltaOf(t)
	cur, next, err := partGeneration(t, partition, read)
	if err != nil {
		return err
	}
	build, after, err := dbhelper.RebuildPartitionStatements(t.Schema, cur, next, partition, wire.CDCSchema, r, del, d.Packer.PackEngine(), key)
	if err != nil {
		return err
	}
	return d.runRebuild(ctx, w, t, partition, next, build, after, round)
}

// rebuildSession is a session of w for a rebuild of a table of schema, with schema as its default
// database: MariaDB 12.3 refuses a multi-table DELETE by alias ("DELETE w FROM db.t AS w JOIN
// ...", the delta applied to the work table) with error 1046 "No database selected" in a session
// without one, however qualified its tables are.
func rebuildSession(ctx context.Context, w PartitionWork, schema string) (*sqlx.Conn, error) {
	conn, err := w.Session(ctx)
	if err != nil {
		return nil, err
	}
	q := "USE " + dbhelper.QuoteMySQLIdentifier(schema)
	if _, err := conn.ExecContext(ctx, q); err != nil {
		conn.Close()
		return nil, fmt.Errorf("%w (%s)", err, q)
	}
	return conn, nil
}

// engineDDL: a rebuild statement that changes a table's engine, renames or drops a table (a
// partition's table that may be packed), or copies a partition's packed table into its next table
// ("INSERT INTO <next> SELECT ... FROM <t>_<p>", the only INSERT that reads no delta):
// run one at a time (Rebuilder.ddlMu). The partitioned S3 table of the former layout crashed
// MariaDB 12.3 when opened during an exchange (ha_s3::discover_check_version, 03-04/12); the
// statements that open a packed table stay serialized as a margin.
func engineDDL(q string) bool {
	u := strings.ToUpper(q)
	return strings.Contains(u, " ENGINE=") || strings.HasPrefix(u, "RENAME TABLE") || strings.HasPrefix(u, "DROP TABLE") ||
		(strings.HasPrefix(u, "INSERT INTO") && !strings.Contains(u, "`"+strings.ToUpper(wire.CDCSchema)+"`."))
}

// ownDDL: q drops or alters only own, the next table a rebuild builds (quoted schema.table): no
// session reads it until its repoint, so its engine conversions (to Aria, to S3) run at once on the
// partitions' sessions instead of one at a time (a version's 29 partitions were published one after
// the other, 98 min on the large test host, 07/12). Its copy out of a packed table stays serialized.
func ownDDL(q, own string) bool {
	u, o := strings.ToUpper(q), strings.ToUpper(own)
	return strings.HasPrefix(u, "ALTER TABLE "+o+" ") || u == "DROP TABLE IF EXISTS "+o
}

// execBuild is exec for a statement of a rebuild's build, own its next table (ownDDL).
func (d *Rebuilder) execBuild(ctx context.Context, conn *sqlx.Conn, q, own string) (sql.Result, error) {
	if ownDDL(q, own) {
		return conn.ExecContext(ctx, q)
	}
	return d.exec(ctx, conn, q)
}

// exec runs a rebuild statement on conn, an engine DDL under ddlMu.
func (d *Rebuilder) exec(ctx context.Context, conn *sqlx.Conn, q string) (sql.Result, error) {
	if engineDDL(q) {
		d.ddlMu.Lock()
		defer d.ddlMu.Unlock()
	}
	return conn.ExecContext(ctx, q)
}
