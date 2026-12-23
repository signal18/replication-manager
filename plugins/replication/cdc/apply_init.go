// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/plugins/replication/wire"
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
// partitioned; read on the target once, then kept. Nil for a store target (StoreTarget: no SQL
// partition to read, add or drop on it): a store that takes a partitioned index (ClickHouse, its
// PARTITION BY made from the schema element) partitions its table itself; the publisher still
// splits each part's rows by partition (TableFiles.Partition), and the init's parts are spread
// over the threads (InitRowsSplitter).
func (a *applier) partitioned(ctx context.Context, conn *sqlx.Conn, idx wire.Index, schema, table string) (*partitionedTable, error) {
	if _, store := a.dest.(StoreTarget); store {
		return nil, nil
	}
	if o, ok := a.dest.(PartitionOwner); ok && o.PartitionsItsTables() {
		return nil, nil
	}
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
		// a target that is not MariaDB (Manticore): the destination makes or empties its table;
		// a store that versions its tables (VersionTables: ClickHouse) makes the version's table,
		// the live one serving until the switch, as on a SQL target below
		made := e
		if a.storeTables() != nil && a.versioned(conn, idx) {
			if why := a.spaceForVersion(ctx, db, conn, e.Schema, e.Table); why != "" {
				a.setVersionWaiting(fmt.Sprintf("index %s: %s", idx.Name, why))
				return fmt.Errorf("index %s: a new version waits for free space: %s", idx.Name, why)
			}
			a.setVersionWaiting("")
			vt, err := a.startVersion(ctx, conn, e, done)
			if err != nil {
				return fmt.Errorf("index %s: %w", idx.Name, err)
			}
			made.Table = vt
		}
		if err := tm.MakeTable(ctx, conn, made); err != nil {
			return fmt.Errorf("index %s: the destination %s: %w", idx.Name, made.Table, err)
		}
		// its table made now with the target's DDL tags (a tag changed later marks it reload
		// required, checkDDLTags): recorded when the table is made, not when its init ends (a
		// restart between the two takes the new tags)
		a.recordDDL(done, e.Index)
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
	// every build makes a new version beside the front (versions.go): the front keeps serving,
	// the version's table is made the same way under its own name, switched in at the init-end
	table := e.Table
	if a.versioned(conn, idx) {
		if e.Mode == wire.IndexModeTable {
			// a table-mode front of other columns is refused, never replaced
			if existing, q, err := dbhelper.GetColumnNamesConn(ctx, conn, e.Schema, e.Table); err != nil {
				return fmt.Errorf("index %s: the columns of %s.%s: %w (%s)", idx.Name, e.Schema, e.Table, err, q)
			} else if len(existing) > 0 && strings.Join(existing, ",") != strings.Join(schemaColumnNames(e), ",") {
				return fmt.Errorf("index %s: %s.%s exists on the target with other columns (%s): it is never dropped, rename or drop it", idx.Name, e.Schema, e.Table, strings.Join(existing, ","))
			}
		}
		if why := a.spaceForVersion(ctx, db, conn, e.Schema, e.Table); why != "" {
			a.setVersionWaiting(fmt.Sprintf("index %s: %s", idx.Name, why))
			return fmt.Errorf("index %s: a new version waits for free space: %s", idx.Name, why)
		}
		a.setVersionWaiting("")
		vt, err := a.startVersion(ctx, conn, e, done)
		if err != nil {
			return fmt.Errorf("index %s: %w", idx.Name, err)
		}
		table = vt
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
		} else if engine = loadEngine(idx, table != e.Table && p == nil); engine != "" && !strings.EqualFold(engine, "InnoDB") {
			if q, err := dbhelper.ConvertTableEngineConn(ctx, conn, nil, e.Schema, table, engine, nil); err != nil {
				return fmt.Errorf("index %s: %s.%s to %s: %w (%s)", idx.Name, e.Schema, table, engine, err, q)
			}
		}
	}
	if sc, ok := a.dest.(SchemaCreator); ok {
		// a version's objects are made under its own table's name (a VersionKeeper)
		e := e
		e.Table = table
		if err := sc.CreateFromSchema(ctx, conn, e); err != nil {
			return fmt.Errorf("index %s: the destination's tables of %s.%s: %w", idx.Name, e.Schema, e.Table, err)
		}
	}
	if table != e.Table {
		a.versionTableMade(e)
	}
	return a.schemaApplied(e, done)
}

// versionTableMade: the table of a version of e was made just now by this process, so none of its
// init's keys can be in it: its parts are Fresh from the first one, no delete pass (a window of
// concurrent first parts each deleted its keys: on DuckDB a scan of the table per DELETE, 5,000
// rows/s, 08/12). A part that fails makes the next ones delete again (initPartFailed); a process
// started after the version's -schema element deletes on its first part, as before.
func (a *applier) versionTableMade(e wire.SchemaElement) {
	a.initPartsApplied(wire.InitKey(e.Index, e.Schema, e.Table))
}

// loadEngine is the engine a table of idx is loaded in: a version's (versioned: its partitions'
// load tables, or its table when not partitioned) in the index's shadow-reload-engine when set,
// moved to the target engine once loaded (a partition's table before its exchange, the table of a
// version not partitioned at its init-end: toTargetEngine); else the target engine.
func loadEngine(idx wire.Index, versioned bool) string {
	if versioned && strings.TrimSpace(idx.ShadowReloadEngine) != "" {
		return idx.ShadowReloadEngine
	}
	return idx.TargetEngineName()
}

// toTargetEngine moves a version loaded in its shadow-reload-engine to the index's target engine,
// once assembled, before its catch-up and its switch; nothing when it was loaded in it.
func (a *applier) toTargetEngine(ctx context.Context, conn *sqlx.Conn, idx wire.Index, schema string, v *wire.IndexVersion) error {
	load, target := loadEngine(idx, true), idx.TargetEngineName()
	if target == "" {
		target = "InnoDB"
	}
	if strings.EqualFold(load, target) || strings.TrimSpace(idx.ShadowReloadEngine) == "" {
		return nil
	}
	if p, _ := newPartitioning(idx); p != nil {
		return nil // each partition's table moved before its exchange (assembleVersion)
	}
	if dbhelper.IsPostgresConn(conn) {
		return nil // no storage engine
	}
	if has, q, err := dbhelper.TableExists(ctx, conn, schema, v.Table); err != nil {
		return fmt.Errorf("%w (%s)", err, q)
	} else if !has {
		return nil // switched already
	}
	q, err := dbhelper.ConvertTableEngineConn(ctx, conn, nil, schema, v.Table, target, nil)
	if err != nil {
		return fmt.Errorf("version %s of %s to %s: %w (%s)", v.UUID, schema, target, err, q)
	}
	a.ranOnTarget(q, 0)
	return nil
}

// schemaColumnNames: the names of e's columns, in order.
func schemaColumnNames(e wire.SchemaElement) []string {
	names := make([]string, len(e.Columns))
	for i, c := range e.Columns {
		names[i] = c.Name
	}
	return names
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
	a.initRowsFrom(key) // the init-start: its rows counted from now on
	if building(done, e.Schema, e.Table) != nil {
		// a version: its tables made by this process (a version a stop interrupted is dropped,
		// never resumed: dropInterruptedVersions), its parts plain inserts with no delete pass
		a.initPartsApplied(key)
	} else {
		a.initPartFailed(key) // in place: the parts of a process's first window delete their keys first
	}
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
	m.Tables = intoTable(m.Tables, buildTable(done, in.Schema, in.Table))
	a.markInitTables(m.Tables)
	if v := building(done, in.Schema, in.Table); a.cpimportFor(idx, v, key) {
		// a ColumnStore version loaded by cpimport on the database node (cpimport.go)
		n, err := a.cpimportPart(ctx, in.Schema, v, m, files)
		switch {
		case err == nil:
			a.initRowsAdd(key, n)
			if in.Last {
				return a.finishInit(ctx, db, idx, m, done)
			}
			return nil
		case !errors.Is(err, errCpimportFallback):
			return err
		}
		// the load did not start, nothing streamed: this part and the next ones with LOAD DATA
	} else if v != nil && cpimports.busy(in.Schema, v.Table) {
		return fmt.Errorf("index %s: a cpimport load of %s.%s is open: never two loaders on one ColumnStore table", idx.Name, in.Schema, v.Table)
	}
	w, err := a.prepareInitPart(ctx, db, idx, m, files, a.initPartDeletes(key), building(done, in.Schema, in.Table))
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
		if err := a.finishInit(ctx, db, idx, m, done); err != nil {
			if w != nil {
				// the part is applied again: its rows counted once, its keys deleted first
				a.initRowsAdd(key, -w.rows())
				a.initPartFailed(key)
			}
			return err
		}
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

// loadWindowBytesMax: the most bytes of parts a load window holds when they are held in memory (no
// spool: tests, a capture without a directory)
const loadWindowBytesMax = 4 << 30

// loadWindowSpoolDefault: the most bytes a spooled load window holds when spool_max_mb is not set
// (half the 64 GB default of replication-plugin-spool-max-gb)
const loadWindowSpoolDefault = 32 << 30

// loadWindowBytes is the most bytes of parts a load window holds. A window is sized by its count
// (replication-plugin-threads parts, one writer each); the bytes are a disk-safety bound only (F3).
// The parts of a build are spooled (spool.go: mapped files, the page cache, never the heap): the
// window and the one read ahead take at most half the spool's bound each (spool_max_mb, default
// 64 GB: 16 parts of a gigabyte) and half the free space above the spool's filesystem reserve. A
// window held to 4 GB made parts of a gigabyte a window of four, three or four LOAD sessions where 16
// were in flight (08/12). Without a spool the parts are in memory: loadWindowBytesMax.
func loadWindowBytes() int64 {
	if spoolDir == "" {
		return loadWindowBytesMax
	}
	// spool_max_mb bounds the spool of a source read by one session; without it (0: read by ranges)
	// the reader's parts are still spooled, bounded here by the filesystem's room, at most
	// loadWindowSpoolDefault (a TOML without spool_max_mb held the window to 4 GB, 08/12)
	capBytes := int64(loadWindowSpoolDefault)
	if spoolMaxBytes() > 0 {
		capBytes = spoolMaxBytes() / 2
	}
	if free, size, err := spoolFree(spoolDir); err == nil {
		room := (free - max(spoolReserveMin, size/100*spoolReservePct)) / 2
		capBytes = min(capBytes, max(room, loadWindowBytesMax))
	}
	return max(capBytes, loadWindowBytesMax)
}

// filesBytes is the bytes of a checkpoint's files.
func filesBytes(files map[string][]byte) int64 {
	var n int64
	for _, b := range files {
		n += int64(len(b))
	}
	return n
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
	return ok && l.LoadsInitConcurrently(loadEngine(idx, !a.cfg.NoShadow))
}

// initWrite is an init part ready to be written: its rows split by partition (or by thread).
type initWrite struct {
	m           wire.Manifest
	t           wire.TableFiles
	groups      map[string]*partRows
	withDeletes bool
	// targets: per partition group, the table it is written into (a version's load table), its
	// own table when absent
	targets map[string]string
	// after and turn: per partition group written into a load table one writer at a time, in
	// the order of the parts (replication-plugin-load-pk-order): the turn of the previous part of
	// the window that writes the same table (closed once it wrote it; nil none), and this part's,
	// closed once it wrote it (orderTurns)
	after map[string]<-chan struct{}
	turn  map[string]chan struct{}
	// fresh: a version's part with no delete pass, its rows new to the table (TableFiles.Fresh);
	// partitioned: its groups are the destination's partitions (TableFiles.Partition)
	fresh, partitioned bool
	// slots: the window's writers, shared by its parts (applyInitStream), taken once a job's turn
	// has come; nil: the part's own threads. unordered: the destination's engine gains nothing from
	// rows written in key order (keyOrderedLoad): no turn, every writer at once
	slots     chan struct{}
	unordered bool
}

// keyOrderedLoad: the engine keeps its rows in pages ordered by the clustered key (InnoDB, RocksDB,
// Aria, the S3 delta packed from Aria), where one writer at a time per table, in the source's order,
// lands the rows on contiguous pages (orderTurns). A column store (DuckDB, ColumnStore) gains nothing
// from it: its writers all write the one table at once (16 writers into one DuckDB table, 1.12M rows/s,
// 08/12; the turn held them to one per table).
func keyOrderedLoad(engine string) bool {
	switch strings.ToLower(strings.TrimSpace(engine)) {
	case "duckdb", "columnstore":
		return false
	}
	return true
}

// orderTurns gives each load table group of w its turn after the previous part of the window
// that writes the same table (last: load table -> the turn of its latest writer, the parts taken
// in their order): the rows of a partition are appended part after part, in the source's order,
// one writer at a time, so its pages land contiguous. Nothing with replication-plugin-load-pk-order
// off.
func (a *applier) orderTurns(w *initWrite, last map[string]chan struct{}) {
	if a.cfg.NoPkOrder || w == nil || w.unordered {
		return
	}
	for name := range w.groups {
		lt := w.targets[name]
		if lt == "" && w.partitioned && name != "" && !strings.HasPrefix(name, "#") {
			// no load table (a destination keeping its version's objects: the S3 delta): the
			// partition of the table, one writer at a time too, so its pages land contiguous and
			// the pack's read of it gets read-ahead (written by several parts at once, a delta
			// partition was read one page per I/O: 74k rows/s for 4 publishers, a test host 07/12)
			lt = w.t.Schema + "." + w.t.Table + "#" + name
		}
		if lt == "" {
			continue
		}
		if w.after == nil {
			w.after, w.turn = map[string]<-chan struct{}{}, map[string]chan struct{}{}
		}
		if prev := last[lt]; prev != nil {
			w.after[name] = prev
		}
		t := make(chan struct{})
		w.turn[name], last[lt] = t, t
	}
}

// rows is the rows of a prepared part, every group counted.
func (w *initWrite) rows() int64 {
	var n int64
	for _, g := range w.groups {
		n += g.n
	}
	return n
}

// prepareInitPart makes the partitions an init part's rows need and splits its rows by
// partition; nil when the part holds no rows (an empty last part). It runs on the target's
// metadata (partitions made ahead), so the parts of a load window are prepared one at a time,
// then written at once (applyInitStream).
func (a *applier) prepareInitPart(ctx context.Context, db *sqlx.DB, idx wire.Index, m wire.Manifest, files map[string][]byte, withDeletes bool, v *wire.IndexVersion) (*initWrite, error) {
	defer timeStage(stagePrepare)()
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
		top, ok := int64(0), false
		low, lowOK := int64(0), false
		for _, tf := range m.Tables {
			tt, tok := pt.p.startOf(tf.Partition)
			if tok && (!lowOK || tt < low) {
				low, lowOK = tt, true
			}
			if !tok {
				// a file the publisher did not split: its rows read for their latest value (a part
				// it split names its partition: a gigabyte decoded row by row took 27 s, 04/12)
				tt, tok = pt.latest(files[tf.Inserts])
			}
			if tok && (!ok || tt > top) {
				top, ok = tt, true
			}
		}
		if kept, on := pt.p.keptFrom(time.Now().UTC()); on && lowOK && low < kept {
			low = kept // the rows past the purge horizon are never written (initGroups)
		}
		// the partitions below the first one the part's rows go to: an init whose earliest value
		// was not read before its rows (the table made from the current period)
		if lowOK {
			if q, err = pt.ensureBelow(ctx, conn, low); err != nil {
				err = fmt.Errorf("%w (%s)", err, q)
			}
		}
		if err == nil {
			if q, err = pt.ensure(ctx, conn, time.Now().UTC(), top, ok); err != nil {
				err = fmt.Errorf("%w (%s)", err, q)
			}
		}
	}
	closeConn(conn)
	if err != nil {
		return nil, fmt.Errorf("index %s: %w", idx.Name, err)
	}
	if withDeletes && v == nil {
		// a table still empty holds none of the part's keys (a version's partitions are loaded
		// into tables of their own: its table stays empty until the init-end): no delete (on a column store
		// the first part's 500000 keys were 2500 DELETEs of 200 keys on an empty table)
		if c, err := a.session(ctx, db); err == nil && c != nil {
			if has, _, err := dbhelper.TableHasRows(ctx, c, t.Schema, t.Table); err == nil && !has {
				withDeletes = false
			}
			closeConn(c)
		}
	}
	groups, skipped := initGroups(m.Tables, files, pt, time.Now().UTC())
	if pt == nil {
		// a table not partitioned: one group, one worker, unless the destination's writes
		// of an init's rows are independent (InitRowsSplitter), or the part loads a version of a
		// column store (keyOrderedLoad: no page order to keep, its writers all write the one table
		// at once; one writer per part held a DuckDB version to as many writers as parts queued,
		// 08/12): the part's rows then split into one slice per thread, applied in parallel (an
		// init's keys are distinct)
		sp, ok := a.dest.(InitRowsSplitter)
		if (ok && sp.SplitsInitRows()) || (v != nil && a.loadsConcurrently(m) && !keyOrderedLoad(idx.TargetEngineName())) {
			if g := groups[""]; g != nil {
				groups = splitRows(g, threadsOf(a.cfg.Threads))
			}
		}
	}
	var targets map[string]string
	if v != nil && pt != nil && a.keeper() == nil && !a.versionInPartitions(idx) {
		// a version: each partition into a table of its own, exchanged in at the init-end (a
		// VersionKeeper loads its version's own objects through Apply)
		if targets, err = a.partLoadTables(ctx, db, idx, t.Schema, v, in.Table, groups); err != nil {
			return nil, fmt.Errorf("index %s: %w", idx.Name, err)
		}
	}
	if targets != nil && a.loadsConcurrently(m) && (a.cfg.NoPkOrder || !keyOrderedLoad(idx.TargetEngineName())) {
		// a partition's rows of a large part in slices loaded at once into its load table (a row-lock
		// engine: disjoint keys, no wait on each other): a gigabyte in one partition was one LOAD
		// DATA, one target core, for 75 s (04/12). Only with replication-plugin-load-pk-order off:
		// several writers into one InnoDB table interleave their pages, and a cold scan of it
		// read every page alone (no read-ahead); by default a load table has one writer at a time
		// (writeInitPart), the parallelism is the partitions'. A column store's version (DuckDB,
		// ColumnStore: keyOrderedLoad) is sliced always: no page order to keep
		groups, targets = sliceGroups(groups, targets, threadsOf(a.cfg.Threads))
	}
	a.countPurgeSkipped(skipped)
	a.initSkippedAdd(wire.InitKey(in.Index, in.Schema, in.Table), skipped)
	return &initWrite{m: m, t: t, groups: groups, withDeletes: withDeletes, targets: targets, fresh: v != nil && !withDeletes, partitioned: pt != nil}, nil
}

// writeInitPart writes a prepared init part, each group on its own session, threads at once,
// and returns its rows, written whole.
func (a *applier) writeInitPart(ctx context.Context, db *sqlx.DB, idx wire.Index, w *initWrite, threads int) (int64, error) {
	defer timeStage(stageWrite)()
	in, t := w.m.Init, w.t
	jobs := map[string]func(context.Context) error{}
	for name, g := range w.groups {
		g := g
		jobs[name] = func(ctx context.Context) error {
			if t := w.turn[name]; t != nil {
				defer close(t) // the next part's writer of this table goes on, whatever happens here
			}
			if prev := w.after[name]; prev != nil {
				// the previous part's rows of this partition first: one writer at a time, in order
				select {
				case <-prev:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			if w.slots != nil {
				// a writer of the window's pool, taken once the turn has come
				select {
				case w.slots <- struct{}{}:
				case <-ctx.Done():
					return ctx.Err()
				}
				defer func() { <-w.slots }()
			}
			// the write's deadline from its turn on, never counting the wait for it
			ctx, cancel := context.WithTimeout(ctx, initPartDeadline)
			defer cancel()
			c, err := a.session(ctx, db)
			if err != nil {
				return err
			}
			defer closeConn(c)
			table := t.Table
			if lt := w.targets[name]; lt != "" {
				table = lt
			}
			tf := wire.TableFiles{Schema: t.Schema, Table: table, KeyColumns: t.KeyColumns, Deletes: "d", Inserts: "i", DeleteRows: g.n, InsertRows: g.n, Fresh: w.fresh}
			if w.partitioned && w.targets[name] == "" && !strings.HasPrefix(name, "#") {
				// the partition every row goes to: a destination keeping its version's objects loads a
				// fresh part straight into that partition's table (repl-mariadb-s3-cdc, packed Aria)
				tf.Partition = name
			}
			keys := g.keys
			if !w.withDeletes {
				tf.Deletes, tf.DeleteRows = "", 0
			} else if len(keys) == 0 {
				// an init part carries its rows only: the keys of its delete pass taken from them
				if keys, err = keysOfRows(g.rows, t.KeyPositions); err != nil {
					return fmt.Errorf("init part %d of %s.%s: %w", in.Part, t.Schema, t.Table, err)
				}
			}
			q, err := a.dest.Apply(ctx, c, t.Schema, table, tf, map[string][]byte{"d": keys, "i": g.rows}, fmt.Sprintf("replplugin-%d-%d-%s", os.Getpid(), w.m.Seq, name), nil)
			if err != nil {
				return fmt.Errorf("%w (%s)", err, q)
			}
			return nil
		}
	}
	if err := partitionErrors(runPartitions(ctx, threads, 0, jobs)); err != nil { // each job its own deadline
		return 0, fmt.Errorf("index %s: init part %d of %s.%s: %w", idx.Name, in.Part, t.Schema, t.Table, err)
	}
	var n int64
	for _, g := range w.groups {
		n += g.n
	}
	initRowsWritten.Add(n)
	return n, nil
}

// initRowsWritten: the init rows this process wrote (a bench's measure)
var initRowsWritten atomic.Int64

// finishInit is the init-end (the last part, applied after every other part of the init): the
// rows checked against the source's, the destination told, its statistics measured, the init
// recorded done with its GTID, and the position saved in the destination.
func (a *applier) finishInit(ctx context.Context, db *sqlx.DB, idx wire.Index, m wire.Manifest, done *wire.Applied) error {
	in := m.Init
	key := wire.InitKey(in.Index, in.Schema, in.Table)
	loaded := buildTable(done, in.Schema, in.Table) // the table the init loaded: its version's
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
	v := building(done, in.Schema, in.Table)
	if v != nil {
		// the status says the version is at its init's end (its count, assembly, pack)
		a.track().setFinishing(v.UUID, true)
		defer a.track().setFinishing(v.UUID, false)
		// its rows, kept with the version: the next build's expected rows (its progress)
		if in.Last {
			if in.Rows > 0 {
				v.Rows = in.Rows
			} else if written, _, known := a.initRowsSoFar(key); known {
				v.Rows = written
			}
		}
	}
	if vt := a.storeTables(); v != nil && vt != nil {
		// a store's version (VersionTables): its table is the one loaded, nothing to assemble; gone,
		// a stop after its switch left the front holding it
		if has, err := vt.TableExists(ctx, in.Schema, v.Table); err != nil {
			return fmt.Errorf("index %s: version %s of %s.%s: %w", idx.Name, v.UUID, in.Schema, in.Table, err)
		} else if !has {
			loaded = in.Table
		}
	} else if v != nil && a.keeper() == nil {
		// a version: its partitions' tables exchanged into its table; a stop after the switch
		// left the front holding it already (switchVersion records it)
		conn, err := a.session(ctx, db)
		if err != nil {
			return err
		}
		assemble := timeStage(stageInitEnd)
		err = a.assembleVersion(ctx, db, conn, in.Schema, in.Table, v, idx)
		assemble()
		if err == nil {
			err = a.toTargetEngine(ctx, conn, idx, in.Schema, v)
		}
		if err == nil && a.cfg.PkRebuild && !dbhelper.IsPostgresConn(conn) {
			// a version not partitioned was loaded into its table itself, by several sessions:
			// rebuilt in primary-key order as each partition's table is (assembleVersion)
			if p, _ := newPartitioning(idx); p == nil {
				var has bool
				var q string
				if has, q, err = dbhelper.TableExists(ctx, conn, in.Schema, v.Table); err != nil {
					err = fmt.Errorf("%w (%s)", err, q)
				} else if has {
					err = a.rebuildInKeyOrder(ctx, conn, in.Schema, v.Table)
				}
			}
		}
		if err == nil {
			var has bool
			var q string
			if has, q, err = dbhelper.TableExists(ctx, conn, in.Schema, v.Table); err != nil {
				err = fmt.Errorf("%w (%s)", err, q)
			} else if !has {
				loaded = in.Table
			}
		}
		closeConn(conn)
		if err != nil {
			return fmt.Errorf("index %s: version %s of %s.%s: %w", idx.Name, v.UUID, in.Schema, in.Table, err)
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
			// the table the init loaded: its version's when it builds one
			err = f.InitFinished(ctx, c, loaded, rows, known)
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
				analyze := timeStage(stageAnalyze)
				dbhelper.AnalyzeTable(db, &version.Version{Flavor: flavor}, in.Schema+"."+loaded, false, false, "", "")
				analyze()
			}
			if idx.DocIDOn() {
				// counted after the switch, in the background (a count of 24M rows held the switch
				// 45 s): a collision is reported (WARN0376), never a reason to hold the index
				docIDCheckDue(idx)
			}
		}
		if v != nil {
			// packed before it is read (a VersionPacker: packed Aria)
			if err := a.packVersion(ctx, db, idx, in.Schema, loaded, v.UUID); err != nil {
				return fmt.Errorf("index %s: the pack of version %s: %w", idx.Name, v.UUID, err)
			}
		}
		if v != nil && v.Sub {
			// a version loaded beside the live stream: caught up from its snapshot by the deltas
			// that follow in its sub-stream, switched in once it reaches the live position
			v.InitDone = true
		} else if v != nil {
			// the version loaded, counted and measured: the clients switched to it at once
			conn, err := a.session(ctx, db)
			if err != nil {
				return err
			}
			vs := done.Versions[wire.VersionKey(in.Schema, in.Table)]
			err = a.switchVersion(ctx, conn, vs, m.Seq)
			if err == nil {
				err = a.dropStagedOf(ctx, db, conn, []*wire.IndexVersions{vs})
			}
			closeConn(conn)
			if err != nil {
				return fmt.Errorf("index %s: %w", idx.Name, err)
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
	a.track().rowsFrom(key)
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.initRows == nil {
		a.initRows, a.initSkipped = map[string]int64{}, map[string]int64{}
	}
	a.initRows[key], a.initSkipped[key] = 0, 0
}

// initRowsAdd counts the rows of an init part once applied whole (a part retried counts once).
func (a *applier) initRowsAdd(key string, n int64) {
	a.track().rowsAdd(key, n)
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
	// the init is over: its replay state goes with it (one entry per init table otherwise kept
	// for the life of the process)
	delete(a.initClean, key)
	delete(a.initLaunched, key)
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

// initLaunchedTo is the furthest part of the init table key this process handed to its writers.
func (a *applier) initLaunchedTo(key string) int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.initLaunched[key]
}

// initLaunchedAt records a part of the init table key handed to the writers.
func (a *applier) initLaunchedAt(key string, seq int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.initLaunched == nil {
		a.initLaunched = map[string]int64{}
	}
	a.initLaunched[key] = max(a.initLaunched[key], seq)
}

// initPartFailed: a part of the init table key failed, perhaps half written; the parts applied
// again delete their keys first.
func (a *applier) initPartFailed(key string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.initClean, key)
}

// keysOfRows is the keys of rows (TSV lines), one line each: the fields at pos (the key columns'
// places in a row, TableFiles.KeyPositions).
func keysOfRows(rows []byte, pos []int) ([]byte, error) {
	if len(pos) == 0 {
		return nil, fmt.Errorf("its keys to delete first, and no key positions in its manifest")
	}
	out := make([]byte, 0, len(rows)/4)
	k := make([]interface{}, len(pos))
	for len(rows) > 0 {
		var r []byte
		r, rows = cutLine(rows)
		fields := wire.DecodeTSV(r)
		for i, p := range pos {
			if p < 0 || p >= len(fields) {
				return nil, fmt.Errorf("a row of %d values holds no key at %d", len(fields), p)
			}
			k[i] = nil
			if fields[p] != nil {
				k[i] = fields[p]
			}
		}
		out = wire.EncodeTSV(out, k)
	}
	return out, nil
}

// initSliceBytes: the least rows' bytes of one slice of a partition's rows loaded at once
const initSliceBytes = 64 << 20

// sliceGroups splits each partition group of more than initSliceBytes into slices of consecutive
// rows (at most threads), each written into the group's table (targets): the slices of a partition
// are named <partition>#<n>.
func sliceGroups(groups map[string]*partRows, targets map[string]string, threads int) (map[string]*partRows, map[string]string) {
	out, outT := map[string]*partRows{}, map[string]string{}
	for name, g := range groups {
		n := min(threads, len(g.rows)/initSliceBytes)
		if n < 2 || strings.Contains(name, "#") {
			out[name], outT[name] = g, targets[name]
			continue
		}
		for sn, s := range splitRows(g, n) {
			out[name+sn], outT[name+sn] = s, targets[name]
		}
	}
	return out, outT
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
	withKeys := len(keys) > 0 // an init part carries its rows only (no keys)
	for len(rows) > 0 {
		var r, k []byte
		r, rows = cutLine(rows)
		if withKeys {
			k, keys = cutLine(keys)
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
		name := pt.p.route(v, pt.first)
		g, ok := out[name]
		if !ok {
			g = &partRows{}
			out[name] = g
		}
		g.rows = append(append(g.rows, r...), '\n')
		if withKeys {
			g.keys = append(append(g.keys, k...), '\n')
		}
		g.n++
	}
	return out, skipped
}

// initGroups are an init part's rows by destination partition: the publisher's files as they are,
// one per partition (TableFiles.Partition), the rows past the purge horizon left out (counted); a
// part from a publisher before it, one file, split here (splitByPartition).
func initGroups(tables []wire.TableFiles, files map[string][]byte, pt *partitionedTable, now time.Time) (map[string]*partRows, int64) {
	if len(tables) == 1 && tables[0].Partition == "" {
		return splitByPartition(files[tables[0].Inserts], files[tables[0].Deletes], pt, now)
	}
	out := map[string]*partRows{}
	var skipped int64
	for _, t := range tables {
		rows, keys := files[t.Inserts], files[t.Deletes]
		if len(rows) == 0 {
			continue
		}
		if pt != nil {
			if _, on := pt.p.keptFrom(now); on {
				// the purge horizon: each row looked at (a row older is never written)
				g, n := splitByPartition(rows, keys, pt, now)
				skipped += n
				for name, r := range g {
					out[name] = mergeRows(out[name], r)
				}
				continue
			}
		}
		out[t.Partition] = mergeRows(out[t.Partition], &partRows{rows: rows, keys: keys, n: int64(bytes.Count(rows, []byte{'\n'}))})
	}
	return out, skipped
}

// mergeRows is a's rows and keys followed by b's (a nil: b).
func mergeRows(a, b *partRows) *partRows {
	if a == nil {
		return b
	}
	return &partRows{rows: append(append([]byte(nil), a.rows...), b.rows...), keys: append(append([]byte(nil), a.keys...), b.keys...), n: a.n + b.n}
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

// applyDDL hands a DDL element to the destination for each index, copy and table of the rules it
// touches; one the destination cannot map, or whose change the source does not carry
// (e.Reason), is paused with the DDL as the reason (F7: a state, never a guess): ddlNotCarried.
// ddlNotCarried returns nil today (pause the table, go on); failed and its guards are the path of
// the other policy, "stop the whole feed", when it returns the error.
func (a *applier) applyDDL(ctx context.Context, db *sqlx.DB, e wire.DDLElement, done *wire.Applied) error {
	touched := func(schema, table string) bool {
		return slices.ContainsFunc(e.Tables, func(t string) bool { return strings.EqualFold(t, schema+"."+table) })
	}
	var failed error
	apply := func(id, name, schema, table string, srcSchema, srcTable string) {
		if done.Paused[id] != "" || failed != nil {
			return
		}
		if e.Reason != "" {
			failed = a.ddlNotCarried(done, id, name, e, schema, table, errors.New(e.Reason))
			return
		}
		mapper, ok := a.dest.(DDLMapper)
		if !ok {
			failed = a.ddlNotCarried(done, id, name, e, schema, table, nil)
			return
		}
		conn, err := a.session(ctx, db)
		if err == nil {
			err = mapper.MapDDL(ctx, conn, ddlFor(e, srcSchema, srcTable), schema, table)
			closeConn(conn)
		}
		if err != nil {
			failed = a.ddlNotCarried(done, id, name, e, schema, table, err)
		}
		delete(a.parts, strings.ToLower(schema+"."+table))
	}
	for _, d := range a.copies {
		if touched(d.srcSchema, d.srcTable) {
			apply(d.id, d.idx.Name, d.destSchema, d.destTable, d.srcSchema, d.srcTable)
		}
	}
	for _, m := range a.indexes {
		for _, t := range m.tables {
			if touched(t.schema, t.table) {
				if len(e.Changes) > 0 && done.Paused[indexID(m.idx)] == "" && failed == nil {
					// a column change of a source table is not one of the index's own table (its
					// query's columns): the index is built again
					failed = a.ddlNotCarried(done, indexID(m.idx), m.idx.Name, e, m.idx.Schema, m.idx.Table, errors.New("a column change of a source table of a denormalizing index"))
					break
				}
				apply(indexID(m.idx), m.idx.Name, m.idx.Schema, m.idx.Table, t.schema, t.table)
				break
			}
		}
	}
	// the tables of the rules, written as they are (a capture source's tables): only a DDL the
	// source describes (Changes or Reason); a MariaDB source's statement alone keeps WARN0341
	if len(e.Changes) > 0 || e.Reason != "" {
		for _, t := range e.Tables {
			schema, table, ok := strings.Cut(t, ".")
			if !ok || !a.cfg.Matches(schema, table) || len(a.copiesOf(schema, table)) > 0 {
				continue
			}
			dest := schema
			if d, ok := a.cfg.SchemaMap[schema]; ok && d != "" {
				dest = d
			}
			// the pause is kept under the destination's name, the one the delta's tables carry
			apply(tablePauseID(dest, table), schema+"."+table, dest, table, schema, table)
		}
	}
	return failed
}

// ddlFor is e with only the changes of the source table schema.table (a DDL element may change
// several tables, each mapped onto its own destination table).
func ddlFor(e wire.DDLElement, schema, table string) wire.DDLElement {
	if len(e.Changes) == 0 {
		return e
	}
	out := e
	out.Changes = nil
	for _, c := range e.Changes {
		if strings.EqualFold(c.Table, schema+"."+table) {
			out.Changes = append(out.Changes, c)
		}
	}
	return out
}

// tablePausePrefix: the pause of a table of the rules (a capture source's table) in Applied.Paused,
// beside the indexes' ids; cleared by a rejoin (a new initial load starts a new Applied).
const tablePausePrefix = "table:"

func tablePauseID(schema, table string) string {
	return tablePausePrefix + strings.ToLower(schema+"."+table)
}

func isTablePause(id string) bool { return strings.HasPrefix(id, tablePausePrefix) }

// ddlNotCarried is the one decision taken when a source DDL cannot be carried to a destination
// table: that table (its index, its copy) is paused, its later changes no longer applied, the
// reason with the statement shown (WARN0243 through the apply error) until a rebuild or a rejoin;
// the other tables go on. To stop the whole feed instead, return the error here (the apply then
// stops before the element, retried, the reason in its state).
func (a *applier) ddlNotCarried(done *wire.Applied, id, name string, e wire.DDLElement, schema, table string, why error) error {
	if done.Paused == nil {
		done.Paused = map[string]string{}
	}
	what, remedy := "index "+name, "; rebuild the index"
	if isTablePause(id) {
		what, remedy = "table "+name, "; rejoin the feed (a new initial load)"
	}
	reason := fmt.Sprintf("%s paused: the DDL %q on the source is not mapped to %s.%s", what, truncate(e.Statement, 200), schema, table)
	if why != nil {
		reason += ": " + why.Error()
	}
	done.Paused[id] = reason + remedy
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
		if (len(copies) == 0 || a.cfg.Matches(t.Schema, t.Table)) && done.Paused[tablePauseID(t.Schema, t.Table)] == "" {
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

// packVersion hands the version table schema.table of idx to a VersionPacker destination (its
// closed partitions rebuilt and packed before the version is read); nothing for another one.
func (a *applier) packVersion(ctx context.Context, db *sqlx.DB, idx wire.Index, schema, table, uuid string) error {
	p, ok := a.dest.(VersionPacker)
	if !ok || db == nil || idx.PartitionColumn == "" {
		return nil
	}
	conn, err := a.session(ctx, db)
	if err != nil {
		return err
	}
	defer closeConn(conn)
	pt, err := a.partitioned(ctx, conn, idx, schema, table)
	if err != nil || pt == nil {
		return err
	}
	now := time.Now().UTC()
	w := PartitionWork{Now: now,
		Session: func(ctx context.Context) (*sqlx.Conn, error) { return a.session(ctx, db) },
		Run: func(ctx context.Context, deadline time.Duration, jobs map[string]func(context.Context) error) map[string]error {
			// each partition packed or published counted for the build's progress (the status)
			return runPartitions(ctx, versionPackThreads(a.cfg), a.cfg.DDLTimeout(deadline), a.track().countParts(uuid, jobs))
		},
		Parts:  func(given, done int) { a.track().partsAdd(uuid, given, done) },
		Tables: []PartitionedDest{{Index: idx, Schema: schema, Table: table, Base: a.baseOf(schema, table), Closed: pt.closed(now), Range: pt.ranges()}}}
	return p.PackVersion(ctx, w)
}

// versionPackThreads is the partitions of a version packed (or published to S3) at once at its
// init-end: the build's replication-plugin-threads (nobody reads the version yet; the live index's
// rebuilds keep replication-plugin-rebuild-threads), never fewer than the rebuilds'. Each partition
// is written by one session into a table of its own and converted on it: the conversions of a
// version's own next tables run at once (Rebuilder.exec), the repoints one at a time.
func versionPackThreads(cfg wire.Config) int {
	if cfg.PackThreads > 0 {
		return min(cfg.PackThreads, maxThreads) // replication-plugin-pack-threads
	}
	return max(rebuildThreadsOf(cfg.RebuildThreads), threadsOf(cfg.Threads))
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
			return runPartitions(ctx, rebuildThreadsOf(a.cfg.RebuildThreads), a.cfg.DDLTimeout(deadline), jobs)
		}}
	add := func(idx wire.Index, schema, table string) error {
		pt, err := a.partitioned(ctx, conn, idx, schema, table)
		if err != nil || pt == nil {
			return err
		}
		w.Tables = append(w.Tables, PartitionedDest{Index: idx, Schema: schema, Table: table, Base: a.baseOf(schema, table), Closed: pt.closed(now), Range: pt.ranges()})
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

// InitTableMarker is a destination told, from the core's tracked state, that a table is being
// loaded by its init (an init part of it is applied): Manticore then writes it without the id
// lookups and the key deletes of its parts, a REPLACE by document id replacing a row of the part
// applied again. A process restarted in the middle of an init knew it no longer (the mark lived in
// its memory): every part deleted its keys one by one past its deadline, and the init never ended
// (a test host, 07/12).
type InitTableMarker interface {
	MarkInitTable(table string)
}

// markInitTables tells the destination the tables of an init part (InitTableMarker).
func (a *applier) markInitTables(tables []wire.TableFiles) {
	mk, ok := a.dest.(InitTableMarker)
	if !ok {
		return
	}
	for _, t := range tables {
		mk.MarkInitTable(t.Table)
	}
}

// initSuperseded: an init part of the live stream whose init the capture builds again as a
// version beside it (a reload while an in-place init was pending: a stop cut it): the version
// rebuilds every row, so the old init's parts are skipped, never applied into the live table (its
// key deletes, one by one, were past the part's deadline: the live apply never got to the
// version's switch, a test host 07/12). A version's own applier never skips.
func (a *applier) initSuperseded(in *wire.InitPart) bool {
	if in == nil || a.versionUUID != "" || a.superseded == nil {
		return false
	}
	return a.superseded(wire.InitKey(in.Index, in.Schema, in.Table))
}

// versionInPartitions: the destination loads a version of idx straight into its table's partitions
// (VersionPartitionLoader), no load table.
func (a *applier) versionInPartitions(idx wire.Index) bool {
	l, ok := a.dest.(VersionPartitionLoader)
	return ok && l.LoadsVersionInPartitions(loadEngine(idx, !a.cfg.NoShadow))
}
