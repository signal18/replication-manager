// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"

	"github.com/go-sql-driver/mysql"

	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/cluster/replplugin/wire"
	"github.com/signal18/replication-manager/utils/dbhelper"
)

// InnoDB is the destination of repl-mariadb-mariadb-cdc (its binary also replplugin-innodb)
// whose target_engine is InnoDB, and of the capture sources that write a MariaDB target: the
// tables stay InnoDB, partitioned when the index says so (each row goes to its partition by
// MariaDB's own routing, the partitions made ahead by the core); each checkpoint is
// applied in one transaction that also records its position on the target (Positioner), so a
// crash never applies a checkpoint twice nor loses one. A copy (the rules, an index in table mode)
// is applied with the binary log on: the target's replicas follow the tables by their replication.
// An index (index mode) is a stream, not replicated: its link writes out of the binary log
// (wire.Config.IndexStream, TargetDB), each server that keeps it does so through its own link.
type InnoDB struct{}

func (InnoDB) Name() string            { return "innodb" }
func (InnoDB) Refuse(TableDesc) string { return "" }

// Session: the rows the source accepted are written as they are under a strict sql_mode of the
// target (a zero date, a value LOAD DATA took with a warning); NO_AUTO_VALUE_ON_ZERO keeps an id 0
// as 0 in a table that has an AUTO_INCREMENT.
func (InnoDB) Session() []string {
	return []string{"SET SESSION sql_mode = 'NO_AUTO_VALUE_ON_ZERO,NO_ENGINE_SUBSTITUTION'"}
}

// RefuseEngine: the MariaDB destination writes the engines of the target that take row writes
// (InnoDB, Aria, TidesDB, RocksDB...; CheckEngine asks the target): the S3 engine takes none, its
// partitions are rebuilt by the enterprise plugin repl-mariadb-s3-cdc. DuckDB is applied by its
// apply provider, the enterprise DuckDB plugin (a session out of the binlog, binlog_format MIXED:
// the engine refuses row events), which replication-manager runs for a DuckDB index: this binary
// never writes one, never silently another engine. MyISAM is no destination engine (not crash
// safe; Aria is the non-transactional one).
func (InnoDB) RefuseEngine(engine string) string {
	switch {
	case strings.EqualFold(engine, "S3"):
		return "target_engine S3: S3 partitions need the enterprise plugin repl-mariadb-s3-cdc"
	case strings.EqualFold(engine, "DuckDB"):
		return "target_engine DuckDB: applied by the enterprise DuckDB plugin (repl-mariadb-duckdb-cdc), which replication-manager runs for a DuckDB index when it is installed and the plan grants it"
	case strings.EqualFold(engine, "MyISAM"):
		return "target_engine MyISAM: not a destination engine, Aria is the non-transactional one"
	}
	return ""
}

// CheckEngine is EngineChecker: the target supports engine (information_schema.ENGINES), and
// whether it is transactional. InnoDB, or no engine named, needs no question. ColumnStore counts
// as not transactional: its transactions are its own, not InnoDB's, so its checkpoints go through
// the InnoDB staging with their position, merged into the ColumnStore table (delete then load).
func (InnoDB) CheckEngine(ctx context.Context, conn *sqlx.Conn, engine string) (bool, string) {
	if engine == "" || strings.EqualFold(engine, "InnoDB") {
		return true, ""
	}
	ok, tx, q, err := dbhelper.EngineSupportConn(ctx, conn, nil, engine)
	if err != nil {
		return false, fmt.Sprintf("target_engine %s: %s (%s)", engine, err, q)
	}
	if !ok {
		return false, fmt.Sprintf("target_engine %s: engine not loaded on the target", engine)
	}
	return tx && EngineApplyOf(engine) == ApplyRow, ""
}

// EngineApply is how the MariaDB destination applies an engine of the target: the apply capability
// of the storage.
type EngineApply int

const (
	// ApplyRow: the events applied as they come (InnoDB, Aria, RocksDB, TidesDB)
	ApplyRow EngineApply = iota
	// ApplyConsolidated: an engine that cannot take row-level deletes and updates cheaply; the
	// index's InnoDB staging accumulates its checkpoints (with their position) over the merge
	// interval, then the merge deletes the changed keys and bulk-loads the rows (ColumnStore, DuckDB)
	ApplyConsolidated
	// ApplyConsolidatedByPartition: the same staging, the merge rebuilds the partition touched (or
	// the whole table) and swaps its own table in with RENAME TABLE (S3, the path of repl-mariadb-s3-cdc)
	ApplyConsolidatedByPartition
)

// engineApply: the engines that are not ApplyRow, lower case (one table, every engine of the
// MariaDB destination's indexes)
var engineApply = map[string]EngineApply{
	"columnstore": ApplyConsolidated,
	"duckdb":      ApplyConsolidated,
	"s3":          ApplyConsolidatedByPartition,
}

// EngineApplyOf is the apply of engine (ApplyRow for any engine not in engineApply, InnoDB and "").
func EngineApplyOf(engine string) EngineApply {
	return engineApply[strings.ToLower(strings.TrimSpace(engine))]
}

// IsColumnstoreEngine: engine is ColumnStore, whose table the MariaDB destination makes from the
// columns only (no key, ColumnStore's types: dbhelper.ReplaceWithColumnstoreTable).
func IsColumnstoreEngine(engine string) bool {
	return strings.EqualFold(engine, "Columnstore")
}

// LoadsInitConcurrently is ConcurrentInitLoader: the parts of an init into an InnoDB or a
// RocksDB table (row locks) are written at once; Aria, TidesDB and ColumnStore keep one part at a
// time.
func (InnoDB) LoadsInitConcurrently(engine string) bool {
	switch strings.ToLower(strings.TrimSpace(engine)) {
	case "", "innodb", "rocksdb":
		return true
	}
	return false
}

// AppliesSourceKeys is SourceKeyApplier: an index's micro checkpoint is applied set-based, by
// source key (applySourceKeyDeletes, the staging's source keys tables and their merge).
func (InnoDB) AppliesSourceKeys() bool { return true }

// Create: the table the target holds is already InnoDB.
func (InnoDB) Create(context.Context, *sqlx.Conn, TableDesc) error { return nil }

// Apply chooses by the engine of the table on the target (EngineApplyOf): a consolidated engine
// (ColumnStore) gets its keys deleted then its rows loaded (its bulk path; the child has the
// localinfile tag with it); a row engine (InnoDB, Aria, TidesDB, RocksDB, the staging) gets
// INSERTs, not LOAD DATA LOCAL: the target's local_infile may be off (hardening).
func (InnoDB) Apply(ctx context.Context, conn *sqlx.Conn, schema, table string, t wire.TableFiles, files map[string][]byte, name string, keys func([][]interface{}) error) (string, error) {
	engine, q, err := dbhelper.TableEngineConn(ctx, conn, nil, schema, table)
	if err != nil {
		return q, fmt.Errorf("the engine of %s.%s: %w", schema, table, err)
	}
	if why := (InnoDB{}).RefuseEngine(engine); why != "" {
		return "", fmt.Errorf("%s.%s: %s", schema, table, why)
	}
	if len(t.SourceKeys) > 0 {
		if q, err := applySourceKeyDeletes(ctx, conn, schema, table, t, files, EngineApplyOf(engine) == ApplyConsolidated); err != nil {
			return q, err
		}
		t.SourceKeys = nil // the engine read above: ApplySourceKeys' delete without a second read
	}
	if EngineApplyOf(engine) == ApplyConsolidated {
		return ApplyDeleteThenLoad(ctx, conn, schema, table, t, files, name, keys)
	}
	// a large part (an init's, a bulk change) into a row engine: one LOAD DATA LOCAL when the
	// target allows it, the INSERTs when it refuses (local_infile off: a hardened target)
	if t.InsertRows >= bulkLoadMinRows && t.Inserts != "" && !localInfileRefused.Load() {
		// the keys deleted through a join (one lookup each), the rows loaded with one LOAD DATA LOCAL
		if q, err := applyDeletes(ctx, conn, schema, table, t, files, keys, true); err != nil {
			return q, err
		}
		var loaded bool
		if rocksdbBulkLoad(engine, t.Fresh) {
			loaded, q, err = loadRocksdbBulkWith(ctx, conn, schema, table, name, files[t.Inserts], t.BulkSorted)
			if err != nil && t.BulkSorted && dbhelper.RocksDBBulkLoadRefusedOrder(err) {
				// MyRocks refused the order or an overlap: the caller loads it again unsorted on a
				// new session (this one may be discarded)
				err = fmt.Errorf("%w: %w", ErrBulkSortedRefused, err)
			}
		} else {
			loaded, q, err = LoadRowsLocal(ctx, conn, schema, table, name, files[t.Inserts])
		}
		if err != nil || loaded {
			return q, err
		}
		t.Deletes, t.DeleteRows = "", 0 // deleted already: the rows inserted
	}
	return ApplyDeleteThenInsert(ctx, conn, schema, table, t, files, keys)
}

// InitWriterMB is InitWriterCoster: a MyRocks bulk load session, unsorted, takes about 130 MB (160
// counted); sorted about 3 MB (measured, 08/12). InnoDB: no bound (its buffer pool
// is shared).
func (InnoDB) InitWriterMB(engine string) int {
	if strings.EqualFold(strings.TrimSpace(engine), "rocksdb") {
		// the unsorted bulk load's cost (its default and the sorted one's fallback): counted at the
		// sorted 16 MB, 16 writers killed the server (08/12)
		return 160
	}
	return 0
}

// rocksdbBulkLoad: a version's init part (t.Fresh: its rows new to the table, no delete pass) into
// a MyRocks table is loaded in MyRocks' bulk load mode (loadRocksdbBulk). In one transaction a 7.4M
// row part passed rocksdb_max_row_locks (1M by default): Error 1296 (a test host, 08/12). Never for
// another engine, nor for a live checkpoint (its transaction carries the position, its rows may
// replace existing ones).
func rocksdbBulkLoad(engine string, fresh bool) bool {
	return fresh && strings.EqualFold(strings.TrimSpace(engine), "rocksdb")
}

// loadRocksdbBulk is LoadRowsLocal in MyRocks' bulk load mode (MyRocks wiki, "Data Loading",
// https://github.com/facebook/mysql-5.6/wiki/Data-Loading): the session out of the binary log
// (an index is a stream), no unique checks, secondary keys and unsorted rows allowed, the rows
// written to SST files and ingested when the mode ends, where the load's error shows. One table
// per mode, never interleaved: each part's writer opens and closes it around its one LOAD DATA
// (the parts of a partition write one after the other, orderTurns). The table is a version's,
// its keys new. On an error the mode is ended, the session given back and the version fails (it is
// rebuilt); a session whose end or restore failed is discarded, never returned to the pool still
// in the mode.
// ErrBulkSortedRefused: MyRocks refused a sorted bulk load's rows (their order, an overlap); the
// part is applied again unsorted on a new session (writeInitPart).
var ErrBulkSortedRefused = errors.New("sorted bulk load refused")

// loadRocksdbBulkWith is one bulk load of rows, sorted or not.
func loadRocksdbBulkWith(ctx context.Context, conn *sqlx.Conn, schema, table, name string, rows []byte, sorted bool) (bool, string, error) {
	prev, run, err := dbhelper.RocksDBBulkLoadBeginWith(ctx, conn, sorted)
	if err != nil {
		discardConn(conn)
		return false, strings.Join(run, "; "), fmt.Errorf("MyRocks bulk load of %s.%s: %w", schema, table, err)
	}
	loaded, q, lerr := LoadRowsLocal(ctx, conn, schema, table, name, rows)
	// ended whatever the load did, even when its context ended: the session must leave the mode
	end, eerr := dbhelper.RocksDBBulkLoadEnd(context.WithoutCancel(ctx), conn, prev)
	if eerr != nil {
		discardConn(conn)
	}
	if lerr != nil {
		return loaded, q, lerr
	}
	if eerr != nil {
		return false, strings.Join(end, "; "), fmt.Errorf("MyRocks bulk load of %s.%s: %w", schema, table, eerr)
	}
	return loaded, q, nil
}

// discardConn marks a pooled connection bad: closed when released, never handed out again (a
// session whose state could not be given back).
func discardConn(conn *sqlx.Conn) {
	if conn != nil {
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
	}
}

// bulkLoadMinRows: from this many rows a row engine's part is loaded with LOAD DATA LOCAL (one
// statement) rather than multi-row INSERTs of insertRowsBatch rows: a 210M-row InnoDB init
// inserted 10000 rows/s.
const bulkLoadMinRows = 5000

// localInfileRefused: the target refused LOAD DATA LOCAL once; this process inserts from then on.
var localInfileRefused atomic.Bool

// LoadRowsLocal loads rows (LOAD DATA's text, from memory) into schema.table with one LOAD DATA
// LOCAL, unless the target refused it once (local_infile off: a hardened target): loaded false then,
// and the caller inserts them (the rule of the MariaDB destination's row engines, shared with the
// destinations of the plugins: a version's part straight into its partition's table, S3/packed Aria).
func LoadRowsLocal(ctx context.Context, conn *sqlx.Conn, schema, table, name string, rows []byte) (bool, string, error) {
	return LoadRowsLocalWith(schema, table, func() (string, error) { return dbhelper.LoadDataLocal(ctx, conn, schema, table, name, rows) })
}

// LoadRowsLocalWith is LoadRowsLocal for a LOAD DATA LOCAL of the caller's (load: a column list, a
// SET clause): the same refusal rule.
func LoadRowsLocalWith(schema, table string, load func() (string, error)) (bool, string, error) {
	if localInfileRefused.Load() {
		return false, "", nil
	}
	q, err := load()
	if err != nil && isLocalInfileRefused(err) {
		localInfileRefused.Store(true)
		return false, q, nil
	}
	if err != nil {
		return false, q, fmt.Errorf("load into %s.%s: %w", schema, table, err)
	}
	return true, q, nil
}

// isLocalInfileRefused: the server refuses LOAD DATA LOCAL (local_infile off: 1148 on MariaDB,
// 3948 on MySQL, 4166 its client-side form).
func isLocalInfileRefused(err error) bool {
	var me *mysql.MySQLError
	return errors.As(err, &me) && (me.Number == 1148 || me.Number == 3948 || me.Number == 4166)
}

func (InnoDB) Truncate(ctx context.Context, conn *sqlx.Conn, schema, table string) error {
	q, err := dbhelper.TruncateTable(ctx, conn, schema, table)
	if err != nil {
		return fmt.Errorf("%w (%s)", err, q)
	}
	return nil
}

func (InnoDB) Position(ctx context.Context, conn *sqlx.Conn, plugin string) (wire.Applied, error) {
	seq, gtid, q, err := dbhelper.CDCPosition(ctx, conn, wire.CDCSchema, wire.CDCPositionTable, plugin)
	if err != nil {
		return wire.Applied{}, fmt.Errorf("%w (%s)", err, q)
	}
	return wire.Applied{Seq: seq, GTID: gtid}, nil
}

func (InnoDB) SavePosition(ctx context.Context, conn *sqlx.Conn, plugin string, a wire.Applied) error {
	q, err := dbhelper.SaveCDCPosition(ctx, conn, wire.CDCSchema, wire.CDCPositionTable, plugin, a.Seq, a.GTID)
	if err != nil {
		return fmt.Errorf("%w (%s)", err, q)
	}
	return nil
}
