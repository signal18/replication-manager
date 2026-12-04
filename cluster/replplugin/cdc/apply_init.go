// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/cluster/replplugin/wire"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/version"
)

// The apply of the elements of the stream that are not the delta (CDC_CORE.md "The stream"):
// the -schema element makes or empties a destination table, the init's parts load it (by
// partition, on the pool), its last part records the init's GTID; a DDL element goes to the
// destination, or pauses the indexes it touches. All of it comes through the transport: the
// apply knows the source only by what the elements carry, and its own configuration (which
// index, where its tables go, how its destination is partitioned).

// initPartDeadline bounds the apply of one partition of an init part.
const initPartDeadline = 10 * time.Minute

// DDLMapper is a destination that maps a source DDL on a table of an index to its own DDL on
// the destination table; without it, the index is paused with the DDL as the reason.
type DDLMapper interface {
	MapDDL(ctx context.Context, conn *sqlx.Conn, ddl wire.DDLElement, schema, table string) error
}

// indexByID is the index of the apply's config of id; false when the config no longer has it.
func (a *applier) indexByID(id string) (wire.Index, bool) {
	for _, idx := range a.cfg.Indexes {
		if indexID(idx) == id {
			return idx, true
		}
	}
	return wire.Index{}, false
}

// copiesOf are the table-mode destinations of a source table (several indexes may copy it).
func (a *applier) copiesOf(schema, table string) []copyDest {
	var out []copyDest
	for _, d := range a.copies {
		if strings.EqualFold(d.srcSchema, schema) && strings.EqualFold(d.srcTable, table) {
			out = append(out, d)
		}
	}
	return out
}

// partitioned is the partitioned destination table schema.table of idx, nil when idx is not
// partitioned; read on the target once, then kept.
func (a *applier) partitioned(ctx context.Context, conn *sqlx.Conn, idx wire.Index, schema, table string) (*partitionedTable, error) {
	p, err := newPartitioning(idx)
	if err != nil || p == nil {
		return nil, err
	}
	k := strings.ToLower(schema + "." + table)
	if pt, ok := a.parts[k]; ok {
		return pt, nil
	}
	cols, q, err := dbhelper.GetColumnNamesConn(ctx, conn, schema, table)
	if err != nil {
		return nil, fmt.Errorf("%w (%s)", err, q)
	}
	pos := slices.IndexFunc(cols, func(c string) bool { return strings.EqualFold(c, p.column) })
	if pos < 0 {
		return nil, fmt.Errorf("%s.%s has no column %s to partition by", schema, table, p.column)
	}
	pt, err := openPartitioned(ctx, conn, p, schema, table, pos)
	if err != nil {
		return nil, err
	}
	if l, ok := a.dest.(PartitionListener); ok {
		pt.listener = l
	}
	if a.parts == nil {
		a.parts = map[string]*partitionedTable{}
	}
	a.parts[k] = pt
	return pt, nil
}

// applySchema makes the destination table of a -schema element, or empties it: a table of
// the same columns is emptied; a denormalized table of other columns (its query changed) is
// dropped and made again; a table-mode destination of other columns is refused, never
// dropped. The init it starts is no longer done.
func (a *applier) applySchema(ctx context.Context, db *sqlx.DB, e wire.SchemaElement, done *wire.Applied) error {
	idx, ok := a.indexByID(e.Index)
	if !ok {
		return nil // an index no longer configured: its stream is skipped
	}
	conn, err := a.session(ctx, db)
	if err != nil {
		return err
	}
	defer closeConn(conn)
	if why := a.refuseEngine(idx); why != "" {
		return fmt.Errorf("index %s: %s", idx.Name, why)
	}
	if r, ok := a.dest.(ModeRefuser); ok {
		if why := r.RefuseMode(e.Mode); why != "" {
			return fmt.Errorf("index %s: %s", idx.Name, why)
		}
	}
	if o, ok := a.dest.(ColumnOrderer); ok && e.Mode != wire.IndexModeTable {
		o.SetColumnOrder(e.Table, schemaColumnOrder(e))
	}
	if tm, ok := a.dest.(TableMaker); ok {
		// a target that is not MariaDB (Manticore): the destination makes or empties its table
		if err := tm.MakeTable(ctx, conn, e); err != nil {
			return fmt.Errorf("index %s: the destination %s: %w", idx.Name, e.Table, err)
		}
		return a.schemaApplied(e, done)
	}
	if why := refuseTarget(a.dest, db); why != "" {
		return fmt.Errorf("index %s: %s", idx.Name, why)
	}
	if ck := engineChecker(a.dest); ck != nil {
		if _, why := ck.CheckEngine(ctx, conn, idx.TargetEngineName()); why != "" {
			return fmt.Errorf("index %s: %s", idx.Name, why)
		}
	}
	// a reload into a table that holds rows: the init loads its shadow, the live table keeps
	// serving until the swap (swapShadows); the table made the same way under the shadow's name
	table := e.Table
	key := wire.InitKey(e.Index, e.Schema, e.Table)
	shadow, err := a.useShadow(ctx, conn, db, e)
	if err != nil {
		return fmt.Errorf("index %s: %w", idx.Name, err)
	}
	if !dbhelper.IsPostgresConn(conn) {
		// a shadow an earlier load left (interrupted, failed, or its index paused): dropped, the
		// live table untouched
		if q, err := dbhelper.DropTable(ctx, conn, nil, e.Schema, ShadowTableName(e.Table)); err != nil {
			return fmt.Errorf("index %s: a shadow %s.%s left by an earlier load: %w (%s)", idx.Name, e.Schema, ShadowTableName(e.Table), err, q)
		}
	}
	if shadow {
		table = ShadowTableName(e.Table)
	}
	cols := make([]dbhelper.ColumnDef, len(e.Columns))
	names := make([]string, len(e.Columns))
	for i, c := range e.Columns {
		cols[i] = dbhelper.ColumnDef{Name: c.Name, Type: c.Type, Nullable: c.Nullable, Charset: c.Charset, Collation: c.Collation}
		names[i] = c.Name
	}
	p, err := newPartitioning(idx)
	if err != nil {
		return err
	}
	q, err := emptyOrMake(ctx, db, conn, a.dest, e.Schema, table, names, func(existing []string) (string, error) {
		if len(existing) > 0 {
			if e.Mode == wire.IndexModeTable {
				return "", fmt.Errorf("%s.%s exists on the target with other columns (%s): it is never dropped, rename or drop it", e.Schema, table, strings.Join(existing, ","))
			}
			if q, err := dbhelper.DropTableConn(ctx, conn, e.Schema, table); err != nil {
				return q, err
			}
		}
		q, err := dbhelper.CreateTableFromColumnsIndexed(ctx, conn, e.Schema, table, cols, e.Key, e.Indexes)
		if err != nil || p == nil {
			return q, err
		}
		pq, err := partitionTable(ctx, conn, p, e.Schema, table, e.PartitionFrom)
		return q + "; " + pq, err
	})
	if err != nil {
		return fmt.Errorf("index %s: the destination %s.%s: %w (%s)", idx.Name, e.Schema, table, err, q)
	}
	if p != nil {
		// an existing table of the same columns kept (emptied) without its partitioning: a
		// stop between its CREATE and its partitioning, or made by hand; empty, it is
		// partitioned now
		names, q, err := dbhelper.GetPartitionNames(ctx, conn, e.Schema, table)
		if err != nil {
			return fmt.Errorf("index %s: the partitions of %s.%s: %w (%s)", idx.Name, e.Schema, table, err, q)
		}
		if len(names) == 0 {
			if q, err := partitionTable(ctx, conn, p, e.Schema, table, e.PartitionFrom); err != nil {
				return fmt.Errorf("index %s: partitioning %s.%s: %w (%s)", idx.Name, e.Schema, table, err, q)
			}
		}
	}
	// the index's own engine (another than the target's default InnoDB); a ColumnStore table is
	// made again from the columns only (ColumnStore takes no key and fewer types): an ALTER of the
	// InnoDB table with its key is refused
	if engineChecker(a.dest) != nil {
		if engine := idx.TargetEngineName(); IsColumnstoreEngine(engine) {
			if cur, q, err := dbhelper.TableEngineConn(ctx, conn, nil, e.Schema, table); err != nil {
				return fmt.Errorf("index %s: the engine of %s.%s: %w (%s)", idx.Name, e.Schema, table, err, q)
			} else if !IsColumnstoreEngine(cur) {
				if _, queries, _, err := dbhelper.ReplaceWithColumnstoreTable(ctx, db, conn, nil, e.Schema, table); err != nil {
					return fmt.Errorf("index %s: %s.%s to ColumnStore: %w (%s)", idx.Name, e.Schema, table, err, strings.Join(queries, "; "))
				}
			}
		} else if engine != "" && !strings.EqualFold(engine, "InnoDB") {
			if q, err := dbhelper.ConvertTableEngineConn(ctx, conn, nil, e.Schema, table, engine, nil); err != nil {
				return fmt.Errorf("index %s: %s.%s to %s: %w (%s)", idx.Name, e.Schema, table, engine, err, q)
			}
		}
	}
	if sc, ok := a.dest.(SchemaCreator); ok {
		if err := sc.CreateFromSchema(ctx, conn, e); err != nil {
			return fmt.Errorf("index %s: the destination's tables of %s.%s: %w", idx.Name, e.Schema, e.Table, err)
		}
	}
	if err := a.schemaApplied(e, done); err != nil {
		return err
	}
	if shadow {
		if done.Shadows == nil {
			done.Shadows = map[string]string{}
		}
		done.Shadows[key] = table
	}
	return nil
}

// ShadowTableName is the table a reload loads beside the live table schema.table, swapped in
// when it has caught up (CDC_S3_STREAM.md, "The reseed of a reader").
func ShadowTableName(table string) string { return table + "_reseed" }

// shadowOldName is the live table's name once swapped out, dropped right after.
func shadowOldName(table string) string { return table + "_reseed_old" }

// useShadow says whether the init of e loads a shadow: the live table exists, holds rows (a
// reload: it keeps serving them), and the destination is one the core makes and swaps itself (a
// MariaDB target, no staging, no ColumnStore conversion, no destination that makes its own
// tables); a table-mode destination only when the live table has the same columns (never
// replaced by another table). Off with replication-plugin-reload-shadow = false (no_shadow): the
// init empties the live table, as before.
func (a *applier) useShadow(ctx context.Context, conn *sqlx.Conn, db *sqlx.DB, e wire.SchemaElement) (bool, error) {
	if a.cfg.NoShadow || a.staged || conn == nil || db == nil || dbhelper.IsPostgresConn(conn) {
		return false, nil
	}
	if _, ok := a.dest.(SchemaCreator); ok {
		return false, nil
	}
	if idx, ok := a.indexByID(e.Index); ok && IsColumnstoreEngine(idx.TargetEngineName()) {
		return false, nil
	}
	existing, q, err := dbhelper.GetColumnNamesConn(ctx, conn, e.Schema, e.Table)
	if err != nil {
		return false, fmt.Errorf("the columns of %s.%s: %w (%s)", e.Schema, e.Table, err, q)
	}
	if len(existing) == 0 {
		return false, nil
	}
	if e.Mode == wire.IndexModeTable {
		names := make([]string, len(e.Columns))
		for i, c := range e.Columns {
			names[i] = c.Name
		}
		if strings.Join(existing, ",") != strings.Join(names, ",") {
			return false, nil // refused by the table's check, never replaced
		}
	}
	has, q, err := dbhelper.TableHasRows(ctx, conn, e.Schema, e.Table)
	if err != nil {
		return false, fmt.Errorf("%s.%s: %w (%s)", e.Schema, e.Table, err, q)
	}
	return has, nil
}

// intoShadow is an init part's tables written into the shadow sh ("" none: as they are).
func intoShadow(tables []wire.TableFiles, sh string) []wire.TableFiles {
	if sh == "" || len(tables) == 0 {
		return tables
	}
	out := append([]wire.TableFiles(nil), tables...)
	for i := range out {
		out[i].Table = sh
	}
	return out
}

// toShadows points the tables of a delta checkpoint whose destination is being reloaded at
// its shadow: the changes after the init's snapshot are caught up into it, in order, before the
// swap.
func (a *applier) toShadows(tables []wire.TableFiles, done *wire.Applied) []wire.TableFiles {
	if len(done.Shadows) == 0 {
		return tables
	}
	out := make([]wire.TableFiles, len(tables))
	for i, t := range tables {
		out[i] = t
		for key, sh := range done.Shadows {
			if strings.HasSuffix(key, "|"+t.Schema+"."+t.Table) {
				out[i].Table = sh
				break
			}
		}
	}
	return out
}

// swapShadows swaps in the shadows whose init is done, once the apply has caught up (a round
// applied every checkpoint it found waiting): RENAME TABLE live TO old, shadow TO live in one
// statement (dbhelper.SwapTables: a query never finds the table missing), then the old table
// dropped. A shadow no longer on the target (a stop after the RENAME, before the position
// recorded it) was swapped already: only its old table is dropped. goneOnly: only those (at a
// process's start, before any checkpoint is routed to a shadow that is not there).
func (a *applier) swapShadows(ctx context.Context, db *sqlx.DB, done *wire.Applied, goneOnly bool) (bool, error) {
	swapped := false
	for key, sh := range done.Shadows {
		if _, ok := done.Inits[key]; !ok {
			continue // its init not done yet
		}
		_, st, ok := strings.Cut(key, "|")
		if !ok {
			continue
		}
		schema, table, _ := strings.Cut(st, ".")
		conn, err := a.session(ctx, db)
		if err != nil {
			return swapped, err
		}
		cols, q, err := dbhelper.GetColumnNamesConn(ctx, conn, schema, sh)
		if err == nil && len(cols) > 0 {
			if goneOnly {
				closeConn(conn)
				continue
			}
			if q, err = dbhelper.SwapTables(ctx, conn, nil, schema, table, sh, shadowOldName(table)); err == nil {
				a.ranOnTarget(q, 0)
			}
		}
		if err == nil {
			q, err = dbhelper.DropTable(ctx, conn, nil, schema, shadowOldName(table))
		}
		closeConn(conn)
		if err != nil {
			return swapped, fmt.Errorf("the swap of %s.%s with its reloaded copy %s: %w (%s)", schema, table, sh, err, q)
		}
		delete(a.parts, strings.ToLower(schema+"."+table))
		delete(a.parts, strings.ToLower(schema+"."+sh))
		delete(done.Shadows, key)
		swapped = true
	}
	return swapped, nil
}

// schemaColumnOrder: the columns of e's rows in order, its document id excluded.
func schemaColumnOrder(e wire.SchemaElement) []string {
	out := make([]string, 0, len(e.Columns))
	for _, c := range e.Columns {
		if c.Name != wire.DocIDColumn {
			out = append(out, c.Name)
		}
	}
	return out
}

// schemaApplied: the table of e is made or emptied, its index starts its init again.
func (a *applier) schemaApplied(e wire.SchemaElement, done *wire.Applied) error {
	delete(a.parts, strings.ToLower(e.Schema+"."+e.Table))
	key := wire.InitKey(e.Index, e.Schema, e.Table)
	delete(done.Shadows, key)
	a.initRowsFrom(key) // the init-start: its rows counted from now on
	a.initPartFailed(key)
	delete(done.Inits, key)
	delete(done.Paused, e.Index)
	done.Indexes = slices.DeleteFunc(done.Indexes, func(id string) bool { return id == e.Index })
	return nil
}

// TableMaker is a destination whose target is not a MariaDB server (Manticore): it makes the table
// of a -schema element its own way, or empties it when it exists with the same columns, and the
// core then runs none of its MariaDB statements on the target (no information_schema, no
// partitioning, no engine conversion).
type TableMaker interface {
	MakeTable(ctx context.Context, conn *sqlx.Conn, e wire.SchemaElement) error
}

// ColumnOrderer is a destination that does not keep the columns of a table in the order of the
// index's rows (Manticore lists its full-text fields first): the core tells it, at start and at
// each -schema element, the columns of each index's rows in order (the document id excluded).
type ColumnOrderer interface {
	SetColumnOrder(table string, columns []string)
}

// ColumnScaler is a destination told, at the plugin's start, the scale of each DECIMAL column of
// an index (the source's description): Manticore writes them as exact integers of value *
// 10^scale.
type ColumnScaler interface {
	SetColumnScales(table string, scales map[string]int)
}

// CollisionReporter is a destination that finds document id collisions itself, before it writes
// (Manticore: a REPLACE of another key would overwrite the document): the core gives it the
// function that records them for the status (WARN0376).
type CollisionReporter interface {
	SetCollisionReport(func([]string))
}

// refuseEngine: this destination takes the index's target_engine, or says why not.
func (a *applier) refuseEngine(idx wire.Index) string {
	if r, ok := a.dest.(EngineRefuser); ok {
		return r.RefuseEngine(idx.TargetEngineName())
	}
	return ""
}

// SourceKeyDeleter is a destination whose rows may be held where the core cannot look them up
// (S3: its delta): an index's micro checkpoint then carries, instead of the destination keys to
// delete, the changed source keys (TableFiles.SourceKeys) and the rows re-queried after the
// change with the checkpoint's order (TableFiles.Seq): the destination deletes the rows those keys
// reach that are older, the re-queried ones survive.
type SourceKeyDeleter interface {
	DeletesBySourceKey() bool
}

// SourceKeyApplier is a destination that applies an index's micro checkpoint by source key on its
// target, set-based (the MariaDB destination): the changed keys of each source table in a keyed
// table, the rows they reach deleted with one join, the rows re-queried from the source inserted.
// No lookup of the rows touched on the target, no IN list of keys sent to it: a column store
// refused a long one (error 1178), and a lookup per batch read the destination again and again.
type SourceKeyApplier interface {
	AppliesSourceKeys() bool
}

// SchemaCreator is a destination told of each -schema element once its table is made or
// emptied (S3: its delta tables, whose layout depends on the index's mode and source keys).
type SchemaCreator interface {
	CreateFromSchema(ctx context.Context, conn *sqlx.Conn, e wire.SchemaElement) error
}

// engineChecker is the destination's EngineChecker, nil for a destination that makes its own
// tables (SchemaCreator: the S3 partitions, which embed the InnoDB destination for its position)
// and so decides their engine itself.
func engineChecker(dest Destination) EngineChecker {
	if _, own := dest.(SchemaCreator); own {
		return nil
	}
	ck, _ := dest.(EngineChecker)
	return ck
}

// EngineChecker is a destination that asks the target whether it supports an index's engine:
// transactional (the checkpoint applied with its position in one transaction) or not (the
// checkpoint goes through the InnoDB staging, its position committed there: applier.staged),
// or why not ("" when supported).
type EngineChecker interface {
	CheckEngine(ctx context.Context, conn *sqlx.Conn, engine string) (transactional bool, why string)
}

// ModeRefuser is a destination that says which mode of an index it applies (wire.IndexModeTable,
// wire.IndexModeIndex; "" it does): an edition of a plugin built without the index mode (the
// public edition of repl-mariadb-postgresql-cdc) refuses an index of that mode with the reason.
type ModeRefuser interface {
	RefuseMode(mode string) string
}

// EngineRefuser is a destination that says which target_engine of an index it takes ("" it
// does).
type EngineRefuser interface {
	RefuseEngine(engine string) string
}

// applyInitPart loads one part of an init: its rows split by partition, each partition's rows on
// a worker of the pool; the last part (the init-end) records the init's GTID. The parts of an
// init carry disjoint keys into a table its schema element emptied (emptyOrMake), so they are
// inserted without a delete; only the parts a process applies before it has applied one whole
// (its first part or load window, initPartDeletes) and the parts after a failed one delete their
// keys first: the parts in flight when a process stopped or a write failed may be there, half
// or whole. A delete per part made an init quadratic on an engine without an index (DuckDB: each
// delete a scan of the growing table, dev4-dwh 30/11).
func (a *applier) applyInitPart(ctx context.Context, db *sqlx.DB, m wire.Manifest, files map[string][]byte, done *wire.Applied) error {
	in := m.Init
	idx, ok := a.indexByID(in.Index)
	if !ok || done.Paused[in.Index] != "" {
		return nil
	}
	key := wire.InitKey(in.Index, in.Schema, in.Table)
	m.Tables = intoShadow(m.Tables, done.Shadows[key])
	w, err := a.prepareInitPart(ctx, db, idx, m, files, a.initPartDeletes(key))
	if err != nil {
		return err
	}
	if w != nil {
		n, err := a.writeInitPart(ctx, db, idx, w, a.cfg.Threads)
		if err != nil {
			a.initPartFailed(key)
			return err
		}
		a.initRowsAdd(key, n)
		a.initPartsApplied(key)
	}
	if in.Last {
		return a.finishInit(ctx, db, idx, m, done)
	}
	return nil
}

// ConcurrentInitLoader is a destination that says, per engine of an index's table, whether the
// parts of one init may be written at once, each on its own session: a row-lock engine (InnoDB,
// RocksDB, PostgreSQL), whose concurrent inserts of disjoint keys into one table do not wait on
// each other. A table-lock engine (Aria, MyISAM, the S3 work tables) answers false: its parts
// keep their one-at-a-time order (a temporary table per writer, merged, is the later step).
type ConcurrentInitLoader interface {
	LoadsInitConcurrently(engine string) bool
}

// loadWindow is the load mode of an init (between its init-start, the -schema element, and its
// init-end, the last part): cp, an init part that is not the last, and the parts of the same init
// after it in rest, up to replication-plugin-threads checkpoints, to apply at once
// (applyInitWindow). The checkpoint read past the window (another element, the init-end, a part
// of another init) is left in next, applied after the window in order. One checkpoint (cp
// alone) when the destination does not load concurrently, a thread only, or cp is not such a part.
func (a *applier) loadWindow(cp *readCheckpoint, rest []int64, next **readCheckpoint) []*readCheckpoint {
	window := []*readCheckpoint{cp}
	n := threadsOf(a.cfg.Threads)
	if n < 2 || !a.loadsConcurrently(cp.m) {
		return window
	}
	in := cp.m.Init
	for _, seq := range rest {
		if len(window) >= n {
			break
		}
		m, files, err := readSeq(a.tr, seq)
		if err != nil {
			break // read again, and its error said, when its turn comes
		}
		c := &readCheckpoint{seq: seq, m: m, files: files}
		if m.Init == nil || m.Init.Last || m.Init.Index != in.Index || m.Init.Schema != in.Schema || m.Init.Table != in.Table || !a.loadsConcurrently(m) {
			*next = c
			break
		}
		window = append(window, c)
	}
	return window
}

// loadsConcurrently: m is an init part with rows, not the last, of an index the destination
// writes concurrently (ConcurrentInitLoader) on a target of SQL.
func (a *applier) loadsConcurrently(m wire.Manifest) bool {
	if m.Init == nil || m.Init.Last || len(m.Tables) == 0 {
		return false
	}
	l, ok := a.dest.(ConcurrentInitLoader)
	if !ok {
		return false
	}
	idx, ok := a.indexByID(m.Init.Index)
	return ok && l.LoadsInitConcurrently(idx.TargetEngineName())
}

// applyInitWindow applies the init parts of a load window at once: prepared one at a time (the
// partitions they need made ahead), then written concurrently, the threads shared between them.
// It returns how many of the window's first parts are applied whole, in order: the position
// moves to the last of them; a part applied after a failed one is applied again, its keys
// deleted first (initPartFailed).
func (a *applier) applyInitWindow(ctx context.Context, db *sqlx.DB, window []*readCheckpoint, done *wire.Applied) (int, error) {
	in := window[0].m.Init
	idx, ok := a.indexByID(in.Index)
	if !ok || done.Paused[in.Index] != "" {
		return len(window), nil // an index no longer configured or paused: its parts skipped
	}
	key := wire.InitKey(in.Index, in.Schema, in.Table)
	withDeletes := a.initPartDeletes(key)
	sh := done.Shadows[key]
	writes := make([]*initWrite, len(window))
	for i, c := range window {
		wire.MapManifestSchemas(&c.m, a.cfg.SchemaMap)
		c.m.Tables = intoShadow(c.m.Tables, sh)
		if c.m.SourceTime > 0 {
			a.mu.Lock()
			a.lastSourceTime = c.m.SourceTime
			a.mu.Unlock()
		}
		w, err := a.prepareInitPart(ctx, db, idx, c.m, c.files, withDeletes)
		if err != nil {
			return 0, fmt.Errorf("checkpoint %d: %w", c.seq, err) // nothing written yet
		}
		writes[i] = w
	}
	threads := max(1, threadsOf(a.cfg.Threads)/len(window))
	errs := make([]error, len(window))
	rows := make([]int64, len(window))
	var wg sync.WaitGroup
	for i, w := range writes {
		if w == nil {
			continue
		}
		wg.Add(1)
		go func(i int, w *initWrite) {
			defer wg.Done()
			defer func() {
				if p := recover(); p != nil {
					errs[i] = fmt.Errorf("panic in the write: %v", p)
				}
			}()
			rows[i], errs[i] = a.writeInitPart(ctx, db, idx, w, threads)
		}(i, w)
	}
	wg.Wait()
	// the rows counted of the parts applied in order only: those after a failed one are
	// applied again, and counted then
	for i, err := range errs {
		if err != nil {
			a.initPartFailed(key)
			return i, fmt.Errorf("checkpoint %d: %w", window[i].seq, err)
		}
		a.initRowsAdd(key, rows[i])
	}
	a.initPartsApplied(key)
	return len(window), nil
}

// initWrite is an init part ready to be written: its rows split by partition (or by thread).
type initWrite struct {
	m           wire.Manifest
	t           wire.TableFiles
	groups      map[string]*partRows
	withDeletes bool
}

// prepareInitPart makes the partitions an init part's rows need and splits its rows by
// partition; nil when the part holds no rows (an empty last part). It runs on the target's
// metadata (partitions made ahead), so the parts of a load window are prepared one at a time,
// then written at once (applyInitWindow).
func (a *applier) prepareInitPart(ctx context.Context, db *sqlx.DB, idx wire.Index, m wire.Manifest, files map[string][]byte, withDeletes bool) (*initWrite, error) {
	if len(m.Tables) == 0 {
		return nil, nil
	}
	in := m.Init
	t := m.Tables[0]
	conn, err := a.session(ctx, db)
	if err != nil {
		return nil, err
	}
	pt, err := a.partitioned(ctx, conn, idx, t.Schema, t.Table)
	if err == nil && pt != nil {
		var q string
		top, ok := pt.latest(files[t.Inserts])
		if q, err = pt.ensure(ctx, conn, time.Now().UTC(), top, ok); err != nil {
			err = fmt.Errorf("%w (%s)", err, q)
		}
	}
	closeConn(conn)
	if err != nil {
		return nil, fmt.Errorf("index %s: %w", idx.Name, err)
	}
	if withDeletes {
		// a table still empty holds none of the part's keys: no delete (on a column store
		// the first part's 500000 keys were 2500 DELETEs of 200 keys on an empty table)
		if c, err := a.session(ctx, db); err == nil && c != nil {
			if has, _, err := dbhelper.TableHasRows(ctx, c, t.Schema, t.Table); err == nil && !has {
				withDeletes = false
			}
			closeConn(c)
		}
	}
	groups, skipped := splitByPartition(files[t.Inserts], files[t.Deletes], pt, time.Now().UTC())
	if pt == nil {
		// a table not partitioned: one group, one worker, unless the destination's writes
		// of an init's rows are independent (InitRowsSplitter): the part's rows then split
		// into one slice per thread, applied in parallel (an init's keys are distinct)
		if sp, ok := a.dest.(InitRowsSplitter); ok && sp.SplitsInitRows() {
			if g := groups[""]; g != nil {
				groups = splitRows(g, threadsOf(a.cfg.Threads))
			}
		}
	}
	a.countPurgeSkipped(skipped)
	a.initSkippedAdd(wire.InitKey(in.Index, in.Schema, in.Table), skipped)
	return &initWrite{m: m, t: t, groups: groups, withDeletes: withDeletes}, nil
}

// writeInitPart writes a prepared init part, each group on its own session, threads at once,
// and returns its rows, written whole.
func (a *applier) writeInitPart(ctx context.Context, db *sqlx.DB, idx wire.Index, w *initWrite, threads int) (int64, error) {
	in, t := w.m.Init, w.t
	jobs := map[string]func(context.Context) error{}
	for name, g := range w.groups {
		g := g
		jobs[name] = func(ctx context.Context) error {
			c, err := a.session(ctx, db)
			if err != nil {
				return err
			}
			defer closeConn(c)
			tf := wire.TableFiles{Schema: t.Schema, Table: t.Table, KeyColumns: t.KeyColumns, Deletes: "d", Inserts: "i", DeleteRows: g.n, InsertRows: g.n}
			if !w.withDeletes {
				tf.Deletes, tf.DeleteRows = "", 0
			}
			q, err := a.dest.Apply(ctx, c, t.Schema, t.Table, tf, map[string][]byte{"d": g.keys, "i": g.rows}, fmt.Sprintf("replplugin-%d-%d-%s", os.Getpid(), w.m.Seq, name), nil)
			if err != nil {
				return fmt.Errorf("%w (%s)", err, q)
			}
			return nil
		}
	}
	if err := partitionErrors(runPartitions(ctx, threads, initPartDeadline, jobs)); err != nil {
		return 0, fmt.Errorf("index %s: init part %d of %s.%s: %w", idx.Name, in.Part, t.Schema, t.Table, err)
	}
	var n int64
	for _, g := range w.groups {
		n += g.n
	}
	return n, nil
}

// finishInit is the init-end (the last part, applied after every other part of the init): the
// rows checked against the source's, the destination told, its statistics measured, the init
// recorded done with its GTID, and the position saved in the destination.
func (a *applier) finishInit(ctx context.Context, db *sqlx.DB, idx wire.Index, m wire.Manifest, done *wire.Applied) error {
	in := m.Init
	key := wire.InitKey(in.Index, in.Schema, in.Table)
	loaded := in.Table // the table the init loaded: its shadow on a reload
	if sh := done.Shadows[key]; sh != "" {
		loaded = sh
	}
	if in.Rows > 0 {
		// every row read on the source went through the stream: a checkpoint of the init lost or
		// skipped would leave the index short, silently. Known only when this process made the
		// table (a restart in the middle of the init cannot tell its rows): then the index is
		// paused with the reason, its next reload loads it again
		if written, skipped, known := a.initRowsSoFar(key); known && written+skipped != in.Rows {
			if done.Paused == nil {
				done.Paused = map[string]string{}
			}
			done.Paused[in.Index] = fmt.Sprintf("init of %s.%s: %d rows read on the source, %d written (%d older than the purge horizon): reload the index", in.Schema, in.Table, in.Rows, written, skipped)
			return nil
		}
	}
	if in.Last {
		if f, ok := a.dest.(InitFinisher); ok {
			// the rows of the whole init, known only when this process made its table: a
			// process restarted in the middle of an init cannot tell them
			rows, known := a.initRowsTotal(wire.InitKey(in.Index, in.Schema, in.Table))
			c, err := a.session(ctx, db)
			if err != nil {
				return err
			}
			err = f.InitFinished(ctx, c, in.Table, rows, known)
			closeConn(c)
			if err != nil {
				return fmt.Errorf("index %s: %w", idx.Name, err)
			}
		}
	}
	if in.Last {
		// the table was filled from empty part by part: its index statistics are the engine's
		// guesses (Aria: a few rows per value), which send the apply's and the user's queries to
		// the wrong index (dev4-dwh 30/11: an Aria key delete scanning a warehouse). Measured once
		// filled; an engine without ANALYZE answers an error, ignored: the init is done either way.
		if len(m.Tables) > 0 || in.Part > 0 {
			if db != nil { // a store target (StoreTarget) has no SQL statistics
				flavor := "MariaDB"
				if dbhelper.IsPostgresConn(db) {
					flavor = "PostgreSQL"
				}
				dbhelper.AnalyzeTable(db, &version.Version{Flavor: flavor}, in.Schema+"."+loaded, false, false, "", "")
			}
			if !idx.DocIDOn() {
				// no document id: nothing to count
			} else if c, err := a.session(ctx, db); err == nil {
				err = a.checkDocIDCount(ctx, c, idx, in.Schema, loaded)
				closeConn(c)
				if err != nil {
					return fmt.Errorf("index %s: %w", idx.Name, err)
				}
			}
		}
		if done.Inits == nil {
			done.Inits = map[string]string{}
		}
		done.Inits[wire.InitKey(in.Index, in.Schema, in.Table)] = in.GTID
		if !idx.TableMode() && !slices.Contains(done.Indexes, in.Index) {
			done.Indexes = append(done.Indexes, in.Index)
		}
		// the init's end is a position like a checkpoint's: recorded in the destination once its
		// rows are committed (each partition's part commits on its own, so after them, before
		// <name>.applied.json), so a restart or a failover of the destination before the first
		// checkpoint resumes from the snapshot's position, never from an empty one
		if p, ok := a.positioner(); ok {
			gtid := m.GTID
			if gtid == "" {
				gtid = in.GTID
			}
			conn, err := a.session(ctx, db)
			if err != nil {
				return err
			}
			err = p.SavePosition(ctx, conn, a.plugin(), wire.Applied{Seq: m.Seq, GTID: gtid})
			closeConn(conn)
			if err != nil {
				return fmt.Errorf("index %s: the position at the end of the init, in the destination: %w", idx.Name, err)
			}
		}
	}
	return nil
}

// initRowsFrom starts the count of an init's rows: its table was made (or emptied) by this process.
func (a *applier) initRowsFrom(key string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.initRows == nil {
		a.initRows, a.initSkipped = map[string]int64{}, map[string]int64{}
	}
	a.initRows[key], a.initSkipped[key] = 0, 0
}

// initRowsAdd counts the rows of an init part once applied whole (a part retried counts once).
func (a *applier) initRowsAdd(key string, n int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, ok := a.initRows[key]; ok {
		a.initRows[key] += n
	}
}

// initSkippedAdd counts the rows of an init part left out, older than the purge horizon. A part
// whose write fails and is retried counts them again: the count check at the init's end then
// finds more rows than the source's and pauses the index, never misses a lost part.
func (a *applier) initSkippedAdd(key string, n int64) {
	if n == 0 {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, ok := a.initSkipped[key]; ok {
		a.initSkipped[key] += n
	}
}

// initRowsSoFar is the rows of the init written and left out (purge horizon) since this process
// made its table, false when it did not (a restart in the middle of the init).
func (a *applier) initRowsSoFar(key string) (written, skipped int64, known bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	written, known = a.initRows[key]
	return written, a.initSkipped[key], known
}

// initRowsTotal is the rows of the init applied since its table was made, false when this
// process did not make it (a restart in the middle of the init): then nobody can tell them.
func (a *applier) initRowsTotal(key string) (int64, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	n, ok := a.initRows[key]
	delete(a.initRows, key)
	delete(a.initSkipped, key)
	return n, ok
}

// initPartDeletes says whether the next parts of the init table key delete their keys first:
// until this process applied a part (or a load window) of it whole, and again after a part failed.
func (a *applier) initPartDeletes(key string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return !a.initClean[key]
}

// initPartsApplied: a part, or a whole load window, of the init table key is applied; the parts
// after it are inserted without a delete.
func (a *applier) initPartsApplied(key string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.initClean == nil {
		a.initClean = map[string]bool{}
	}
	a.initClean[key] = true
}

// initPartFailed: a part of the init table key failed, perhaps half written; the parts applied
// again delete their keys first.
func (a *applier) initPartFailed(key string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.initClean, key)
}

// partRows is the rows of one partition of a part, and their keys.
type partRows struct {
	rows, keys []byte
	n          int64
}

// splitByPartition splits a part's rows and keys (line i of one is line i of the other) by
// the partition of each row; one group "" when the table is not partitioned. A row older than the
// purge horizon is left out and counted: it would land in the first partition.
func splitByPartition(rows, keys []byte, pt *partitionedTable, now time.Time) (map[string]*partRows, int64) {
	out := map[string]*partRows{}
	if pt == nil {
		if len(rows) > 0 {
			out[""] = &partRows{rows: rows, keys: keys, n: int64(bytes.Count(rows, []byte{'\n'}))}
		}
		return out, 0
	}
	var skipped int64
	for len(rows) > 0 {
		var r, k []byte
		r, rows = cutLine(rows)
		k, keys = cutLine(keys)
		fields := wire.DecodeTSV(r)
		var v interface{}
		if pt.pos < len(fields) && fields[pt.pos] != nil {
			v = fields[pt.pos]
		}
		if pt.p.purged(v, now) {
			skipped++
			continue
		}
		name := pt.p.route(v, pt.first)
		g, ok := out[name]
		if !ok {
			g = &partRows{}
			out[name] = g
		}
		g.rows = append(append(g.rows, r...), '\n')
		g.keys = append(append(g.keys, k...), '\n')
		g.n++
	}
	return out, skipped
}

// splitRows splits a group's rows and their keys (line i of one is line i of the other) into
// at most n slices of consecutive lines, as even as the lines allow, named "#1".."#n".
func splitRows(g *partRows, n int) map[string]*partRows {
	out := map[string]*partRows{}
	if g == nil || g.n == 0 {
		return out
	}
	if n <= 1 || g.n < int64(n) {
		out["#1"] = g
		return out
	}
	per := (g.n + int64(n) - 1) / int64(n)
	rows, keys := g.rows, g.keys
	for i := 1; len(rows) > 0; i++ {
		s := &partRows{}
		rs, ks := len(rows), len(keys)
		for s.n < per && len(rows) > 0 {
			_, rows = cutLine(rows)
			if len(keys) > 0 {
				_, keys = cutLine(keys)
			}
			s.n++
		}
		s.rows = g.rows[len(g.rows)-rs : len(g.rows)-len(rows)]
		if len(g.keys) > 0 {
			s.keys = g.keys[len(g.keys)-ks : len(g.keys)-len(keys)]
		}
		out[fmt.Sprintf("#%d", i)] = s
	}
	return out
}

// withoutPurged is rows (a TSV file) without the rows older than the purge horizon, and their
// count.
func withoutPurged(rows []byte, pt *partitionedTable, now time.Time) ([]byte, int64) {
	if pt == nil {
		return rows, 0
	}
	if _, on := pt.p.keptFrom(now); !on {
		return rows, 0
	}
	var out []byte
	var skipped int64
	for len(rows) > 0 {
		var r []byte
		r, rows = cutLine(rows)
		if len(r) == 0 {
			continue
		}
		fields := wire.DecodeTSV(r)
		var v interface{}
		if pt.pos < len(fields) && fields[pt.pos] != nil {
			v = fields[pt.pos]
		}
		if pt.p.purged(v, now) {
			skipped++
			continue
		}
		out = append(append(out, r...), '\n')
	}
	return out, skipped
}

// countPurgeSkipped counts rows left out past the purge horizon.
func (a *applier) countPurgeSkipped(n int64) {
	if n == 0 {
		return
	}
	a.mu.Lock()
	a.purgeSkipped += n
	a.mu.Unlock()
}

// ranOnTarget records a statement the apply ran on the target that removed data (F11): the
// status carries it, replication-manager logs it.
func (a *applier) ranOnTarget(q string, dropped int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.dropped += int64(dropped)
	a.targetTotal++
	a.targetStmts = append(a.targetStmts, q)
	if over := len(a.targetStmts) - wire.MaxSourceStatements; over > 0 {
		a.targetStmts = append([]string(nil), a.targetStmts[over:]...)
	}
}

func cutLine(b []byte) ([]byte, []byte) {
	if i := bytes.IndexByte(b, '\n'); i >= 0 {
		return b[:i], b[i+1:]
	}
	return b, nil
}

// applyDDL hands a DDL element to the destination for each index it touches; an index whose
// destination cannot map it is paused with the DDL as the reason (F7: a state, never a guess).
func (a *applier) applyDDL(ctx context.Context, db *sqlx.DB, e wire.DDLElement, done *wire.Applied) error {
	touched := func(schema, table string) bool {
		return slices.ContainsFunc(e.Tables, func(t string) bool { return strings.EqualFold(t, schema+"."+table) })
	}
	pause := func(id, name, schema, table string, why error) {
		if done.Paused == nil {
			done.Paused = map[string]string{}
		}
		reason := fmt.Sprintf("index %s paused: the DDL %q on the source is not mapped to %s.%s", name, truncate(e.Statement, 200), schema, table)
		if why != nil {
			reason += ": " + why.Error()
		}
		done.Paused[id] = reason + "; rebuild the index"
	}
	apply := func(id, name, schema, table string) {
		if done.Paused[id] != "" {
			return
		}
		mapper, ok := a.dest.(DDLMapper)
		if !ok {
			pause(id, name, schema, table, nil)
			return
		}
		conn, err := a.session(ctx, db)
		if err == nil {
			err = mapper.MapDDL(ctx, conn, e, schema, table)
			closeConn(conn)
		}
		if err != nil {
			pause(id, name, schema, table, err)
		}
		delete(a.parts, strings.ToLower(schema+"."+table))
	}
	for _, d := range a.copies {
		if touched(d.srcSchema, d.srcTable) {
			apply(d.id, d.idx.Name, d.destSchema, d.destTable)
		}
	}
	for _, m := range a.indexes {
		for _, t := range m.tables {
			if touched(t.schema, t.table) {
				apply(indexID(m.idx), m.idx.Name, m.idx.Schema, m.idx.Table)
				break
			}
		}
	}
	return nil
}

// routeDelta turns the delta tables of a checkpoint into the destination's: a table-mode
// source table goes to its destination once its init is done and when the checkpoint is past
// the init's GTID (the rows of a checkpoint within it are in the init already); a table of the
// rules stays as it is.
func (a *applier) routeDelta(m wire.Manifest, done *wire.Applied) []wire.TableFiles {
	var out []wire.TableFiles
	for _, t := range m.Tables {
		copies := a.copiesOf(t.Schema, t.Table)
		if len(copies) == 0 || a.cfg.Matches(t.Schema, t.Table) {
			out = append(out, t)
		}
		for _, d := range copies {
			if done.Paused[d.id] != "" {
				continue
			}
			g, inited := done.Inits[d.initKey()]
			if !inited {
				continue // the init to come holds these rows
			}
			if within, err := coversKnownDomains(g, m.GTID); err == nil && within && m.GTID != "" {
				continue
			}
			c := t
			c.Schema, c.Table = d.destSchema, d.destTable
			out = append(out, c)
		}
	}
	return out
}

// ensureDeltaPartitions adds, before the checkpoint's transaction (a DDL commits), the
// partitions its rows need on every partitioned destination it writes, and leaves out the rows
// older than a destination's purge horizon (a late row never undoes a purge); it returns the
// tables to apply.
func (a *applier) ensureDeltaPartitions(ctx context.Context, conn *sqlx.Conn, tables []wire.TableFiles, files map[string][]byte) ([]wire.TableFiles, error) {
	now := time.Now().UTC()
	out := make([]wire.TableFiles, 0, len(tables))
	for _, t := range tables {
		idx, ok := a.indexOfDest(t.Schema, t.Table)
		if !ok {
			out = append(out, t)
			continue
		}
		pt, err := a.partitioned(ctx, conn, idx, t.Schema, t.Table)
		if err != nil {
			return nil, fmt.Errorf("index %s: %w", idx.Name, err)
		}
		if pt == nil {
			out = append(out, t)
			continue
		}
		if t.Inserts != "" {
			if rows, skipped := withoutPurged(files[t.Inserts], pt, now); skipped > 0 {
				// a file of its own: another destination of the same rows has its own horizon
				name := t.Inserts + "@" + t.Schema + "." + t.Table
				files[name], t.Inserts, t.InsertRows = rows, name, t.InsertRows-skipped
				a.countPurgeSkipped(skipped)
				if len(rows) == 0 {
					t.Inserts = ""
				}
			}
		}
		top, ok := pt.latest(files[t.Inserts])
		if q, err := pt.ensure(ctx, conn, now, top, ok); err != nil {
			return nil, fmt.Errorf("index %s: %w (%s)", idx.Name, err, q)
		}
		out = append(out, t)
	}
	return out, nil
}

// indexOfDest is the index whose destination schema.table is.
func (a *applier) indexOfDest(schema, table string) (wire.Index, bool) {
	for _, d := range a.copies {
		if strings.EqualFold(d.destSchema, schema) && strings.EqualFold(d.destTable, table) {
			return d.idx, true
		}
	}
	for _, idx := range a.cfg.Indexes {
		if !idx.TableMode() && strings.EqualFold(idx.Schema, schema) && strings.EqualFold(idx.Table, table) {
			return idx, true
		}
	}
	return wire.Index{}, false
}

// maintainPartitions keeps the partitions of every partitioned destination whose init is
// done up to the horizon (partitions_ahead periods after the current one), and drops those past
// its purge (partition_purge_after_days): never during an init (a destination whose init is not
// applied is not maintained), never the last one nor the one being written.
func (a *applier) maintainPartitions(ctx context.Context, db *sqlx.DB, done *wire.Applied) error {
	type dest struct {
		idx           wire.Index
		schema, table string
	}
	var dests []dest
	for _, d := range a.copies {
		if _, ok := done.Inits[d.initKey()]; ok && d.idx.PartitionColumn != "" {
			dests = append(dests, dest{d.idx, d.destSchema, d.destTable})
		}
	}
	for _, idx := range a.cfg.Indexes {
		if !idx.TableMode() && idx.PartitionColumn != "" && slices.Contains(done.Indexes, indexID(idx)) {
			dests = append(dests, dest{idx, idx.Schema, idx.Table})
		}
	}
	if len(dests) == 0 {
		return nil
	}
	conn, err := a.session(ctx, db)
	if err != nil {
		return err
	}
	defer closeConn(conn)
	var errs []string
	for _, d := range dests {
		pt, err := a.partitioned(ctx, conn, d.idx, d.schema, d.table)
		if err == nil && pt != nil {
			now := time.Now().UTC()
			var q string
			if q, err = pt.ensure(ctx, conn, now, 0, false); err != nil {
				err = fmt.Errorf("%w (%s)", err, q)
			} else if q, dropped, perr := pt.purge(ctx, conn, now); perr != nil {
				err = fmt.Errorf("the purge: %w (%s)", perr, q)
			} else if len(dropped) > 0 {
				a.ranOnTarget(q, len(dropped))
			}
		}
		if err != nil {
			errs = append(errs, fmt.Sprintf("index %s: the partitions ahead of %s.%s: %s", d.idx.Name, d.schema, d.table, err))
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return nil
}

// maintainDestination hands the partitioned destinations whose init is done to a
// PartitionMaintainer destination (S3: the delta applied by exchange).
func (a *applier) maintainDestination(ctx context.Context, db *sqlx.DB, done *wire.Applied) error {
	m, ok := a.dest.(PartitionMaintainer)
	if !ok {
		return nil
	}
	conn, err := a.session(ctx, db)
	if err != nil {
		return err
	}
	defer closeConn(conn)
	now := time.Now().UTC()
	w := PartitionWork{Now: now,
		Session: func(ctx context.Context) (*sqlx.Conn, error) { return a.session(ctx, db) },
		Run: func(ctx context.Context, deadline time.Duration, jobs map[string]func(context.Context) error) map[string]error {
			return runPartitions(ctx, rebuildThreadsOf(a.cfg.RebuildThreads), deadline, jobs)
		}}
	add := func(idx wire.Index, schema, table string) error {
		pt, err := a.partitioned(ctx, conn, idx, schema, table)
		if err != nil || pt == nil {
			return err
		}
		w.Tables = append(w.Tables, PartitionedDest{Index: idx, Schema: schema, Table: table, Closed: pt.closed(now), Range: pt.ranges()})
		return nil
	}
	for _, d := range a.copies {
		if _, inited := done.Inits[d.initKey()]; inited && d.idx.PartitionColumn != "" && done.Paused[d.id] == "" {
			if err := add(d.idx, d.destSchema, d.destTable); err != nil {
				return err
			}
		}
	}
	for _, idx := range a.cfg.Indexes {
		id := indexID(idx)
		if !idx.TableMode() && idx.PartitionColumn != "" && slices.Contains(done.Indexes, id) && done.Paused[id] == "" {
			if err := add(idx, idx.Schema, idx.Table); err != nil {
				return err
			}
		}
	}
	if len(w.Tables) == 0 {
		return nil
	}
	return m.MaintainPartitions(ctx, w)
}

// pausedError says the paused indexes, in order; nil when none.
func pausedError(done wire.Applied) error {
	if len(done.Paused) == 0 {
		return nil
	}
	ids := make([]string, 0, len(done.Paused))
	for id := range done.Paused {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var out []string
	for _, id := range ids {
		out = append(out, done.Paused[id])
	}
	return fmt.Errorf("%s", strings.Join(out, "; "))
}
