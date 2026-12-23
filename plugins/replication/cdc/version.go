// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/utils/dbhelper"
)

// The versions of an index (CDC_S3_STREAM.md, "The build and the reload of an index: versions").
// Every build of a destination table (its first init, a reload, a reseed) is a new version: its
// own table <t>_<uuid>, beside the one clients read, never an emptied live table. A partitioned
// version is loaded one table per destination partition (<t>_<p>_<uuid>: a writer per table, no
// lock between them), the tables then exchanged into the version's partitioned table at the
// init-end (EXCHANGE PARTITION into the version, never into the live table). The switch is one
// RENAME TABLE: the front <t> becomes the new version, the previous one <t>_<its uuid>, kept until
// the next live checkpoint is applied (a rollback is the same RENAME), then dropped.
//
// A destination that makes its own tables without keeping versions (SchemaCreator without
// VersionKeeper, TableMaker without VersionTables) builds in place, as before versions; the S3
// plugin (VersionKeeper), ClickHouse and Manticore (VersionTables), the DuckDB plugin (a plain
// destination: its Create converts the version's table) and a staging version; ColumnStore with
// replication-plugin-columnstore-versions; replication-plugin-reload-shadow false (no_shadow)
// switches versions off.

// NewVersionUUID is a version's identity: a random UUID as 32 hex digits, no dashes.
func NewVersionUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand does not fail on the platforms the plugin runs on; a time-based id then
		b = [16]byte{}
		copy(b[:], fmt.Sprintf("%016x", time.Now().UnixNano()))
	}
	b[6] = b[6]&0x0f | 0x40 // version 4
	b[8] = b[8]&0x3f | 0x80 // RFC 4122 variant
	return hex.EncodeToString(b[:])
}

// versionName is <table>[_<partition>]_<uuid> within MariaDB's 64 characters: the table's name
// is cut, never the partition nor the UUID (a version's tables are found by their UUID).
func versionName(table, partition, uuid string) string {
	tail := "_" + uuid
	if partition != "" {
		tail = "_" + partition + tail
	}
	if len(table)+len(tail) > 63 {
		table = table[:max(1, 63-len(tail))] // 63: PostgreSQL's identifiers, MariaDB's 64
	}
	return table + tail
}

// versionTableName is the table of a version of table: <table>_<uuid>.
func versionTableName(table, uuid string) string { return versionName(table, "", uuid) }

// pgVersionTableMax: on PostgreSQL a version's table names its partitions' tables
// <table>_<uuid>_<partition> (the longest partition name, p + 14 digits) and its partitioning
// goes through <table>_<uuid>__unpartitioned: its own name is cut to leave them room in 63.
const pgVersionTableMax = 63 - 1 - 15

// keeperVersionTableMax: a VersionKeeper's version names its objects after its base: a
// partition's tables <base>_<partition> and <base>_<partition>_g (NextPartTable; the longest
// partition name, p + 14 digits) fit in MariaDB's 64.
const keeperVersionTableMax = 64 - 3 - 15

// versionTableNameFor is versionTableName on the target's kind: shorter on PostgreSQL.
func versionTableNameFor(table, uuid string, pg bool) string {
	return versionTableNameMax(table, uuid, map[bool]int{true: pgVersionTableMax}[pg])
}

// versionTableNameMax is versionTableName in limit characters at most (0: 63), its name part cut.
func versionTableNameMax(table, uuid string, limit int) string {
	if limit > 0 && len(table)+33 > limit {
		table = table[:max(1, limit-33)]
	}
	return versionTableName(table, uuid)
}

// versionTable is the table of a version of table on this destination: shorter on PostgreSQL,
// and for a VersionKeeper, whose objects are named after it.
func (a *applier) versionTable(table, uuid string, pg bool) string {
	switch {
	case a.keeper() != nil:
		return versionTableNameMax(table, uuid, keeperVersionTableMax)
	case pg:
		return versionTableNameMax(table, uuid, pgVersionTableMax)
	}
	return versionTableName(table, uuid)
}

// dropTable drops schema.table when it exists, on either kind of target.
func dropTable(ctx context.Context, conn *sqlx.Conn, schema, table string) (string, error) {
	if dbhelper.IsPostgresConn(conn) {
		if has, q, err := dbhelper.TableExists(ctx, conn, schema, table); err != nil || !has {
			return q, err
		}
		return dbhelper.DropTableConn(ctx, conn, schema, table)
	}
	// never a DROP while a DDL on the table runs (a rebuild a cut process left on the server):
	// the server aborted on dict_sys.latch when a DROP raced one (04/12)
	if ran, err := dbhelper.StopDDLOnTable(ctx, conn, schema, table, ddlStopWait); err != nil {
		return strings.Join(ran, "; "), fmt.Errorf("before dropping %s.%s: %w", schema, table, err)
	}
	return dbhelper.DropTable(ctx, conn, nil, schema, table)
}

// ddlStopWait: how long a drop waits for the DDL statements it killed on its table to end
var ddlStopWait = 2 * time.Minute

// versionPartTableName is the table partition p of a version of table is loaded into.
func versionPartTableName(table, partition, uuid string) string {
	return versionName(table, partition, uuid)
}

// versioned says whether the builds of idx's destination make versions: a SQL target whose tables
// the core makes and switches itself, versions not switched off.
func (a *applier) versioned(conn *sqlx.Conn, idx wire.Index) bool {
	if a.cfg.NoShadow {
		return false
	}
	if a.storeTables() != nil {
		return true // a store target that versions its tables through the core (VersionTables)
	}
	if conn == nil {
		return false
	}
	if _, ok := a.dest.(SchemaCreator); ok && a.keeper() == nil {
		return false // a destination making its own tables builds in place unless it keeps versions
	}
	if _, ok := a.dest.(TableMaker); ok {
		return false
	}
	return !IsColumnstoreEngine(idx.TargetEngineName()) || a.cfg.ColumnstoreVersions
}

// building is the version of schema.table being built, nil when none.
func building(done *wire.Applied, schema, table string) *wire.IndexVersion {
	if vs := done.Versions[wire.VersionKey(schema, table)]; vs != nil {
		return vs.Building
	}
	return nil
}

// buildTable is the table an init of schema.table loads: its building version's, else the table.
func buildTable(done *wire.Applied, schema, table string) string {
	if v := building(done, schema, table); v != nil {
		return v.Table
	}
	return table
}

// intoTable is an init part's tables written into table ("" or the same: as they are).
func intoTable(tables []wire.TableFiles, table string) []wire.TableFiles {
	if table == "" || len(tables) == 0 || tables[0].Table == table {
		return tables
	}
	out := append([]wire.TableFiles(nil), tables...)
	for i := range out {
		out[i].Table = table
	}
	return out
}

// startVersion opens the build of a new version of e's table: the tables of a build left by a
// stop or a failure dropped (found by their UUID: never another version's), a front of before
// versions (no current version) adopted as the current one, the new version recorded. It returns
// the version's table, which the -schema element then makes.
func (a *applier) startVersion(ctx context.Context, conn *sqlx.Conn, e wire.SchemaElement, done *wire.Applied) (string, error) {
	k := wire.VersionKey(e.Schema, e.Table)
	if done.Versions == nil {
		done.Versions = map[string]*wire.IndexVersions{}
	}
	vs := done.Versions[k]
	if vs == nil {
		vs = &wire.IndexVersions{Schema: e.Schema, Table: e.Table}
		done.Versions[k] = vs
	}
	var sub *wire.IndexVersion
	if b := vs.Building; b != nil {
		if err := a.dropVersionTables(ctx, conn, e.Schema, b); err != nil {
			return "", err
		}
		if b.Sub && strings.EqualFold(b.UUID, e.Version) {
			sub = b // the -schema element of a version's sub-stream (applied again: made again)
		}
		vs.Building = nil
	}
	if vs.Current == nil {
		// a front made before versions (or by hand): adopted, renamed by the switch as any other
		if ok, q, err := a.tableExists(ctx, conn, e.Schema, e.Table); err != nil {
			return "", fmt.Errorf("%w (%s)", err, q)
		} else if ok {
			vs.Current = &wire.IndexVersion{UUID: NewVersionUUID(), At: time.Now().UTC().Format(time.RFC3339), Table: e.Table}
		}
	}
	pg := isPostgres(conn)
	uuid := strings.ToLower(e.Version)
	if len(uuid) != 32 || strings.Trim(uuid, "0123456789abcdef") != "" || (vs.Current != nil && vs.Current.UUID == uuid) {
		uuid = NewVersionUUID() // a publisher before versions, or a UUID that is not one
	}
	vs.Building = &wire.IndexVersion{UUID: uuid, GTID: e.GTID, At: time.Now().UTC().Format(time.RFC3339), Table: a.versionTable(e.Table, uuid, pg), Index: e.Index}
	delete(done.ReloadRequired, indexName(e.Index)) // built again: the reload it required is under way
	a.recordDDL(done, e.Index)                      // made with the target's DDL tags now
	addVersionIndex(uuid, e.Index)
	if sub != nil {
		vs.Building.Sub, vs.Building.Seq, vs.Building.Applied, vs.Building.At = true, sub.Seq, sub.Applied, sub.At
	}
	return vs.Building.Table, nil
}

// dropVersionTables drops every table of schema whose name ends with _<uuid>: a version's; a
// VersionKeeper destination drops its own objects of the version first (its delta tables in the
// CDC schema, named by a checksum of the version's base, never by its suffix: an aborted S3 or
// packed Aria version left its delta tables behind, 28 GB on a test child, 04/12), its front
// made or not, the version's index told so the objects' names are its own.
func (a *applier) dropVersionTables(ctx context.Context, conn *sqlx.Conn, schema string, v *wire.IndexVersion) error {
	if v == nil || v.UUID == "" {
		return nil
	}
	uuid := v.UUID
	if v.Table != "" {
		cpimports.abortTable(schema, v.Table) // its load, if one is open, broken: cpimport rolls it back
	}
	if v.Index != "" {
		addVersionIndex(uuid, v.Index) // the version's objects are named after its index (IndexOfDest)
	}
	tables, q, err := a.tablesWithSuffix(ctx, conn, schema, "_"+uuid)
	if err != nil {
		return fmt.Errorf("the tables of version %s: %w (%s)", uuid, err, q)
	}
	if k := a.keeper(); k != nil {
		// the version's own objects (deltas, partitions' tables) under its base, before its front
		fronts := []string{}
		for _, t := range tables {
			if strings.HasSuffix(t, "_"+uuid) {
				fronts = append(fronts, t)
			}
		}
		if v.Table != "" && !slices.Contains(fronts, v.Table) {
			fronts = append(fronts, v.Table) // its front never made (aborted early): its deltas still
		}
		for _, t := range fronts {
			if err := k.DropVersion(ctx, conn, schema, t, t); err != nil {
				return fmt.Errorf("version %s: %w", uuid, err)
			}
		}
	}
	for _, t := range tables {
		q, err := a.dropTableOn(ctx, conn, schema, t)
		if err != nil {
			return fmt.Errorf("version %s: %w (%s)", uuid, err, q)
		}
		a.ranOnTarget(q, 0)
		delete(a.parts, strings.ToLower(schema+"."+t))
	}
	return nil
}

// partLoadTables makes, before an init part is written, the table each of its partition groups
// is loaded into (<t>_<p>_<uuid>, LIKE the version's table without its partitioning), and returns
// group -> table. One session, one at a time: the writers then only insert.
func (a *applier) partLoadTables(ctx context.Context, db *sqlx.DB, idx wire.Index, schema string, v *wire.IndexVersion, base string, groups map[string]*partRows) (map[string]string, error) {
	out := map[string]string{}
	var conn *sqlx.Conn
	defer func() {
		if conn != nil {
			closeConn(conn)
		}
	}()
	for name := range groups {
		if name == "" || strings.HasPrefix(name, "#") {
			continue // the version's table itself: not partitioned
		}
		t := versionPartTableName(base, name, v.UUID)
		k := strings.ToLower(schema + "." + t)
		if !a.loadTables[k] {
			if conn == nil {
				c, err := a.session(ctx, db)
				if err != nil {
					return nil, err
				}
				conn = c
			}
			if q, err := dbhelper.CreatePartitionLoadTable(ctx, conn, schema, t, v.Table); err != nil {
				return nil, fmt.Errorf("the load table of partition %s: %w (%s)", name, err, q)
			}
			// loaded in the index's shadow-reload-engine, moved to the target engine before its
			// exchange (assembleVersion)
			if load, target := loadEngine(idx, true), idx.TargetEngineName(); !strings.EqualFold(load, target) && load != "" && !dbhelper.IsPostgresConn(conn) {
				if q, err := dbhelper.ConvertTableEngineConn(ctx, conn, nil, schema, t, load, nil); err != nil {
					return nil, fmt.Errorf("the load table of partition %s to %s: %w (%s)", name, load, err, q)
				}
			}
			if a.loadTables == nil {
				a.loadTables = map[string]bool{}
			}
			a.loadTables[k] = true
		}
		out[name] = t
	}
	return out, nil
}

// assembleVersion exchanges each partition's load table into the version's table, then drops it.
// A load table left empty (a partition with no row, or exchanged already by a run a stop cut) is
// only dropped: exchanging it again would put the empty table back in place of the rows.
// The work of each load table that does not touch the version's table (its rows looked at, its
// engine, its rows' range checked) runs on threads sessions at once (db; nil: conn alone, one at a
// time), the exchanges one after the other (each takes the version table's metadata lock), the
// drops of the load tables at once again: the init-end of 60 partitions took a minute (04/12).
func (a *applier) assembleVersion(ctx context.Context, db *sqlx.DB, conn *sqlx.Conn, schema, base string, v *wire.IndexVersion, idx wire.Index) error {
	tables, q, err := dbhelper.ListTablesWithSuffix(ctx, conn, schema, "_"+v.UUID)
	if err != nil {
		return fmt.Errorf("%w (%s)", err, q)
	}
	if !slices.Contains(tables, v.Table) {
		return nil // switched already (a stop after the RENAME): nothing to assemble
	}
	parts, q, err := dbhelper.GetPartitionNames(ctx, conn, schema, v.Table)
	if err != nil {
		return fmt.Errorf("%w (%s)", err, q)
	}
	type loadTable struct {
		p, lt         string
		has, attached bool
		checked       bool // its rows inside the partition's range (an exchange without validation)
	}
	var lts []*loadTable
	for _, p := range parts {
		if lt := versionPartTableName(base, p, v.UUID); slices.Contains(tables, lt) {
			lts = append(lts, &loadTable{p: p, lt: lt})
		}
	}
	// at once, each on its own session: what a load table needs before its exchange
	prepare := func(ctx context.Context, c *sqlx.Conn, l *loadTable) error {
		var q string
		var err error
		if l.has, q, err = dbhelper.TableHasRows(ctx, c, schema, l.lt); err != nil {
			return fmt.Errorf("%w (%s)", err, q)
		}
		if !l.has {
			return nil
		}
		// rows of a part applied again after its partition was attached (a stop or a failure at
		// the init-end): copied into the partition, never exchanged with it (the partition would go
		// to the load table)
		if l.attached, q, err = dbhelper.PartitionHasRows(ctx, c, schema, v.Table, l.p); err != nil {
			return fmt.Errorf("%w (%s)", err, q)
		}
		// a load table in the index's shadow-reload-engine: to the target engine first, a
		// partition at a time (one table of the target engine for the exchange, a small copy)
		if load, target := loadEngine(idx, true), idx.TargetEngineName(); !strings.EqualFold(load, target) && load != "" && !dbhelper.IsPostgresConn(c) {
			if target == "" {
				target = "InnoDB"
			}
			if cur, q, err := dbhelper.TableEngineConn(ctx, c, nil, schema, l.lt); err != nil {
				return fmt.Errorf("%w (%s)", err, q)
			} else if !strings.EqualFold(cur, target) {
				q, err := dbhelper.ConvertTableEngineConn(ctx, c, nil, schema, l.lt, target, nil)
				if err != nil {
					return fmt.Errorf("the table of partition %s to %s: %w (%s)", l.p, target, err, q)
				}
				a.ranOnTarget(q, 0)
			}
		}
		if !l.attached && !dbhelper.IsPostgresConn(c) && a.cfg.PkRebuild {
			// the optional rebuild (replication-plugin-load-pk-rebuild): the table rewritten in
			// primary-key order before the exchange
			if err := a.rebuildInKeyOrder(ctx, c, schema, l.lt); err != nil {
				return fmt.Errorf("partition %s: %w", l.p, err)
			}
		}
		if !l.attached && !dbhelper.IsPostgresConn(c) {
			// the server checks nothing in an exchange without validation: a row out of the
			// partition's range would be pruned away from every query; checked here, at once
			if q, err := dbhelper.CheckPartitionRange(ctx, c, schema, v.Table, l.p, l.lt); err != nil {
				return fmt.Errorf("%w (%s)", err, q)
			}
			l.checked = true
		}
		return nil
	}
	// a rebuild of a 1.6 GB table took over 10 minutes with 16 at once on a test host's disks:
	// with it, no deadline per table (an ALTER cut by one keeps running on the server)
	prepDeadline := a.cfg.DDLTimeout(initPartDeadline)
	if a.cfg.PkRebuild && a.cfg.DDLTimeoutMs <= 0 {
		prepDeadline = 0
	}
	if err := onSessions(ctx, a, db, conn, prepDeadline, lts, func(l *loadTable) string { return l.lt }, func(ctx context.Context, c *sqlx.Conn, l *loadTable) error {
		return prepare(ctx, c, l)
	}); err != nil {
		return err
	}
	// one after the other: each exchange takes the version table's exclusive metadata lock
	done := timeStage(stageExchange)
	for _, l := range lts {
		switch {
		case l.has && l.attached:
			q, err := dbhelper.CopyRowsInto(ctx, conn, schema, v.Table, l.lt)
			if err != nil {
				done()
				return fmt.Errorf("partition %s of %s.%s: %w (%s)", l.p, schema, v.Table, err, q)
			}
			a.ranOnTarget(q, 0)
		case l.has:
			var q string
			var err error
			if l.checked {
				q, err = dbhelper.ExchangePartitionChecked(ctx, conn, schema, v.Table, l.p, l.lt)
			} else {
				q, err = dbhelper.ExchangePartition(ctx, conn, schema, v.Table, l.p, l.lt, false)
			}
			if err != nil && isSyntaxError(err) {
				// a server before WITHOUT VALIDATION (MariaDB 11.4): the rows checked by the server
				q, err = dbhelper.ExchangePartition(ctx, conn, schema, v.Table, l.p, l.lt, true)
			}
			if err != nil {
				done()
				return fmt.Errorf("partition %s into %s.%s: %w (%s)", l.p, schema, v.Table, err, q)
			}
			a.ranOnTarget(q, 0)
		}
	}
	done()
	// the load tables dropped at once (empty, or holding what the exchange left: nothing)
	return onSessions(ctx, a, db, conn, initPartDeadline, lts, func(l *loadTable) string { return l.lt }, func(ctx context.Context, c *sqlx.Conn, l *loadTable) error {
		if q, err := dropTable(ctx, c, schema, l.lt); err != nil {
			return fmt.Errorf("%w (%s)", err, q)
		}
		a.mu.Lock()
		delete(a.loadTables, strings.ToLower(schema+"."+l.lt))
		a.mu.Unlock()
		return nil
	})
}

// rebuildInKeyOrder rebuilds a version's load table in primary-key order when its engine stores
// its rows in that order (InnoDB: its clustered index; a cold scan of a partition loaded by
// several sessions read every page alone, 16.2 s, 2.85 s once rebuilt, a test host 04/12). The
// optional path (replication-plugin-load-pk-rebuild): one writer per load table (writeInitPart)
// keeps the pages contiguous without this second write. Not rebuilt: RocksDB (an LSM tree, its files sorted by key, merged by
// its compaction whatever the load order), Aria, MyISAM, S3 (a heap file scanned in file order,
// its key a separate index: a full scan gains nothing from a copy), ColumnStore, DuckDB (columnar).
// The engine is read on the server (F5), never assumed from the index's settings.
func (a *applier) rebuildInKeyOrder(ctx context.Context, c *sqlx.Conn, schema, table string) error {
	eng, q, err := dbhelper.TableEngineConn(ctx, c, nil, schema, table)
	if err != nil {
		return fmt.Errorf("%w (%s)", err, q)
	}
	if !rebuiltInKeyOrder(eng) {
		return nil
	}
	done := timeStage(stagePkOrder)
	q, err = dbhelper.RebuildTableInKeyOrder(ctx, c, schema, table)
	done()
	if err != nil {
		return fmt.Errorf("the rebuild in primary-key order of %s.%s: %w (%s)", schema, table, err, q)
	}
	a.ranOnTarget(q, 0)
	return nil
}

// rebuiltInKeyOrder: the engines whose rows a concurrent load leaves out of key order on disk and
// whose scan reads them in that order (rebuildInKeyOrder).
func rebuiltInKeyOrder(engine string) bool {
	return strings.EqualFold(engine, "InnoDB")
}

// onSessions runs fn for each item, on threads sessions of db at once (each its own, its errors
// all said, each under deadline: 0 none), or on conn one at a time when db is nil.
func onSessions[T any](ctx context.Context, a *applier, db *sqlx.DB, conn *sqlx.Conn, deadline time.Duration, items []T, name func(T) string, fn func(context.Context, *sqlx.Conn, T) error) error {
	if db == nil {
		for _, it := range items {
			if err := fn(ctx, conn, it); err != nil {
				return err
			}
		}
		return nil
	}
	jobs := map[string]func(context.Context) error{}
	for _, it := range items {
		it := it
		jobs[name(it)] = func(ctx context.Context) error {
			c, err := a.session(ctx, db)
			if err != nil {
				return err
			}
			defer closeConn(c)
			return fn(ctx, c, it)
		}
	}
	return partitionErrors(runPartitions(ctx, a.cfg.Threads, deadline, jobs))
}

// isSyntaxError: MariaDB's error 1064 (a statement the server does not parse).
func isSyntaxError(err error) bool {
	return err != nil && strings.Contains(err.Error(), "1064")
}

// switchVersion switches one destination table to its building version (switchVersions).
func (a *applier) switchVersion(ctx context.Context, conn *sqlx.Conn, vs *wire.IndexVersions, seq int64) error {
	return a.switchVersions(ctx, conn, []*wire.IndexVersions{vs}, seq)
}

// switchVersions makes the building versions of vss the ones clients read, by one RENAME TABLE per
// schema (every table of a version at once): each front (its current version) to <t>_<its uuid>,
// each new version's table to <t>. A building version whose table is gone and whose predecessor is
// under its own name was switched by a run a stop cut before its position was recorded: only
// recorded now. seq: the checkpoint of the switch; the old versions are dropped once a live
// checkpoint after it is applied (dropOldVersions).
func (a *applier) switchVersions(ctx context.Context, conn *sqlx.Conn, vss []*wire.IndexVersions, seq int64) error {
	renames := map[string][]dbhelper.TableRename{}
	var schemas []string
	pg := isPostgres(conn)
	for _, vs := range vss {
		v := vs.Building
		if v == nil {
			continue
		}
		has, q, err := a.tableExists(ctx, conn, vs.Schema, v.Table)
		if err != nil {
			return fmt.Errorf("%w (%s)", err, q)
		}
		old := ""
		if vs.Current != nil {
			old = a.versionTable(vs.Table, vs.Current.UUID, pg)
		}
		if !has {
			if vs.Current != nil {
				if gone, q, err := a.tableExists(ctx, conn, vs.Schema, old); err != nil {
					return fmt.Errorf("%w (%s)", err, q)
				} else if !gone {
					return fmt.Errorf("version %s of %s.%s: its table %s is missing and the front was not switched: the index is built again at its next reload", v.UUID, vs.Schema, vs.Table, v.Table)
				}
			}
			continue
		}
		if _, ok := renames[vs.Schema]; !ok {
			schemas = append(schemas, vs.Schema)
		}
		if pg {
			// PostgreSQL's partitions are tables of their own, named after their table
			// (<table>_<partition>): renamed with it, the old ones first, in the one transaction
			r, err := pgSwitchRenames(ctx, conn, vs, old)
			if err != nil {
				return err
			}
			renames[vs.Schema] = append(renames[vs.Schema], r...)
			continue
		}
		if vs.Current != nil {
			renames[vs.Schema] = append(renames[vs.Schema], dbhelper.TableRename{From: vs.Table, To: old})
		}
		renames[vs.Schema] = append(renames[vs.Schema], dbhelper.TableRename{From: v.Table, To: vs.Table})
	}
	for _, schema := range schemas {
		q, err := a.renameTables(ctx, conn, schema, renames[schema])
		if err != nil {
			return fmt.Errorf("the switch of %s to its new version: %w (%s)", schema, err, q)
		}
		a.ranOnTarget(q, 0)
	}
	for _, vs := range vss {
		v := vs.Building
		if v == nil {
			continue
		}
		old := ""
		if vs.Current != nil {
			old = a.versionTable(vs.Table, vs.Current.UUID, pg)
		}
		for _, t := range []string{vs.Table, v.Table, old} {
			delete(a.parts, strings.ToLower(vs.Schema+"."+t))
		}
		k := a.keeper()
		if old != "" {
			if vs.Old != "" && vs.Old != old {
				// a version switched out before and not dropped yet: two rollbacks are never kept
				if err := a.dropOld(ctx, conn, vs); err != nil {
					return err
				}
			}
			vs.Old, vs.OldAfterSeq, vs.OldBase = old, seq, ""
			vs.OldDropAt = time.Now().Add(versionRollbackWindow).UTC().Format(time.RFC3339)
			if k != nil {
				addVersionIndex(vs.Current.UUID, v.Index) // the version switched out: same index
				vs.OldBase = vs.Table                     // a version before versions kept its objects under the front's name
				if vs.Current.Base != "" {
					vs.OldBase = vs.Current.Base
				}
			}
		}
		if k != nil {
			v.Base = v.Table // its objects keep its name: only its front is renamed
		}
		v.Table = vs.Table
		vs.Current, vs.Building = v, nil
		if k != nil {
			// the front is switched already (the RENAME ran): a failure of the destination's own
			// follow-up (its live view, a shared front's repoint) is reported, never a failed
			// checkpoint, whose retry would write the version's parts again into the switched front
			// under the previous base's names (a packed Aria test child, 04/12)
			if err := k.Switched(ctx, conn, vs.Schema, vs.Table, v.Base); err != nil {
				fmt.Fprintf(os.Stderr, "version %s of %s.%s switched in, its destination's follow-up failed (made again at the next switch or start): %v\n", v.UUID, vs.Schema, vs.Table, err)
			}
		}
	}
	a.mu.Lock()
	for _, vs := range vss {
		if vs.Current != nil && vs.Current.Base != "" {
			if a.bases == nil {
				a.bases = map[string]string{}
			}
			a.bases[wire.VersionKey(vs.Schema, vs.Table)] = vs.Current.Base
		}
	}
	a.mu.Unlock()
	return nil
}

// dropOld drops the version vs switched out: its front, and with a VersionKeeper its objects.
func (a *applier) dropOld(ctx context.Context, conn *sqlx.Conn, vs *wire.IndexVersions) error {
	if k := a.keeper(); k != nil && vs.OldBase != "" {
		if err := k.DropVersion(ctx, conn, vs.Schema, vs.Old, vs.OldBase); err != nil {
			return fmt.Errorf("the version %s.%s switched out: %w", vs.Schema, vs.Old, err)
		}
	}
	q, err := a.dropTableOn(ctx, conn, vs.Schema, vs.Old)
	if err != nil {
		return fmt.Errorf("the version %s.%s switched out: %w (%s)", vs.Schema, vs.Old, err, q)
	}
	a.ranOnTarget(q, 0)
	return nil
}

// versionRollbackWindow: the longest a version switched out is kept as the rollback (the same
// RENAME) after its switch, a live checkpoint applied or not
const versionRollbackWindow = 2 * time.Minute

// dropOldVersions drops the versions switched out once a live checkpoint after their switch is
// applied, or once their rollback window is over (OldDropAt: an idle source sends no checkpoint,
// and a 41 GB version stayed beside the new one): until then a failure right after the switch can
// switch back by the same RENAME.
func (a *applier) dropOldVersions(ctx context.Context, db *sqlx.DB, done *wire.Applied) (bool, error) {
	changed := false
	now := time.Now()
	for _, vs := range done.Versions {
		if vs.Old == "" {
			continue
		}
		due := done.Seq > vs.OldAfterSeq
		if at, err := time.Parse(time.RFC3339, vs.OldDropAt); err == nil && !now.Before(at) {
			due = true
		} else if err != nil && vs.OldDropAt != "" {
			due = true // unreadable: never kept for ever
		}
		if vs.OldDropAt == "" && !due {
			// switched out before the window existed: given one now
			vs.OldDropAt, changed = now.Add(versionRollbackWindow).UTC().Format(time.RFC3339), true
		}
		if !due {
			continue
		}
		conn, err := a.session(ctx, db)
		if err != nil {
			return changed, err
		}
		err = a.dropOld(ctx, conn, vs)
		closeConn(conn)
		if err != nil {
			return changed, err
		}
		vs.Old, vs.OldAfterSeq, vs.OldBase, vs.OldDropAt = "", 0, "", ""
		changed = true
	}
	return changed, nil
}

// versionTurn bounds what one turn of a version's sub-stream applies before the live apply runs
// again: the live version keeps receiving the stream during a build.
const versionTurn = 10 * time.Second

// versionHold bounds how long the live apply holds for a version that reached the end of its path
// to catch up with the live position before its switch.
const versionHold = 30 * time.Second

// applyVersionElement takes a version element of the live stream: a start opens the build of a
// version from its sub-stream (a build of the same table in progress is dropped, its sub-stream
// is its publisher's), an abort drops it with the reason.
func (a *applier) applyVersionElement(ctx context.Context, db *sqlx.DB, e wire.VersionElement, done *wire.Applied) error {
	idx, ok := a.indexByID(e.Index)
	if !ok {
		return nil // an index no longer configured
	}
	conn, err := a.session(ctx, db)
	if err != nil {
		return err
	}
	defer closeConn(conn)
	k := wire.VersionKey(e.Schema, e.Table)
	if done.Versions == nil {
		done.Versions = map[string]*wire.IndexVersions{}
	}
	vs := done.Versions[k]
	if vs == nil {
		vs = &wire.IndexVersions{Schema: e.Schema, Table: e.Table}
		done.Versions[k] = vs
	}
	switch e.Op {
	case wire.VersionStart:
		if !a.versioned(conn, idx) {
			return fmt.Errorf("index %s: a version built beside the live stream, which this destination does not take (versions off, or not a target whose tables the core makes: a SQL target or a store with VersionTables): reload the index", idx.Name)
		}
		if b := vs.Building; b != nil {
			if err := a.dropVersionTables(ctx, conn, e.Schema, b); err != nil {
				return fmt.Errorf("index %s: %w", idx.Name, err)
			}
			delete(a.versionAppliers, b.UUID)
		}
		if vs.Current == nil {
			if has, q, err := a.tableExists(ctx, conn, e.Schema, e.Table); err != nil {
				return fmt.Errorf("%w (%s)", err, q)
			} else if has {
				vs.Current = &wire.IndexVersion{UUID: NewVersionUUID(), At: time.Now().UTC().Format(time.RFC3339), Table: e.Table}
			}
		}
		delete(done.ReloadRequired, indexName(e.Index)) // built again: the reload it required is under way
		if g, ok := done.Gaps[indexName(e.Index)]; ok && g.Replaced != "" {
			delete(done.Gaps, indexName(e.Index)) // a gap replaced before: a new version, a new story
		}
		a.recordDDL(done, e.Index) // made with the target's DDL tags now
		if strings.HasPrefix(done.Paused[e.Index], reloadRequiredPause) {
			delete(done.Paused, e.Index)
		}
		vs.Building = &wire.IndexVersion{UUID: strings.ToLower(e.UUID), Index: e.Index, Sub: true, At: time.Now().UTC().Format(time.RFC3339), Table: a.versionTable(e.Table, strings.ToLower(e.UUID), isPostgres(conn))}
		addVersionIndex(strings.ToLower(e.UUID), e.Index)
		// a second copy beside the live one: room for it on the target, else the build waits
		vs.Building.Waiting = a.spaceForVersion(ctx, db, conn, e.Schema, e.Table)
	case wire.VersionAbort:
		if b := vs.Building; b != nil && strings.EqualFold(b.UUID, e.UUID) {
			if err := a.dropVersionTables(ctx, conn, e.Schema, b); err != nil {
				return fmt.Errorf("index %s: %w", idx.Name, err)
			}
			delete(a.versionAppliers, b.UUID)
			vs.Building = nil
		}
		a.setVersionNote(fmt.Sprintf("version %s of %s.%s aborted by its publisher: %s; built again", e.UUID, e.Schema, e.Table, e.Reason))
	}
	return nil
}

// setVersionNote is the last thing a version's build said that the status shows (an abort).
func (a *applier) setVersionNote(s string) {
	a.mu.Lock()
	a.versionNote = s
	a.mu.Unlock()
}

// applyVersions gives each version built beside the live stream its turn: the checkpoints of its
// own path applied to its tables (versionApplier) for at most versionTurn, its position kept in
// the live position's versions. A version whose init is done (every table of it) and whose
// applied GTID covers the live position is switched in: the live apply stands still between its
// rounds (one goroutine), its tables swapped in by one RENAME, and the reader moves to the
// version's path, the live stream from then on (moveStream); the switch is written into that path
// for its publisher, which stops the old cursor and deletes the old path.
func (a *applier) applyVersions(ctx context.Context, db *sqlx.DB, done *wire.Applied, appliedPath string) error {
	waiting := ""
	defer func() { a.setVersionWaiting(waiting) }()
	for _, uuid := range buildingUUIDs(done) {
		if why := a.versionRoom(ctx, db, done, uuid); why != "" {
			waiting = fmt.Sprintf("version %s: %s", uuid, why)
			continue
		}
		sub, err := a.streamAt(uuid)
		if err != nil {
			return err
		}
		va := a.versionAppliers[uuid]
		if va == nil {
			va = a.versionApplier(sub, uuid, func(v wire.Applied) error {
				for _, vs := range versionsOf(done, uuid) {
					vs.Building.Seq, vs.Building.Applied = v.Seq, v.GTID
				}
				return writeApplied(appliedPath, *done)
			})
			if a.versionAppliers == nil {
				a.versionAppliers = map[string]*applier{}
			}
			a.versionAppliers[uuid] = va
		}
		va.deadline = time.Now().Add(versionTurn)
		vdone := versionDone(done, uuid)
		failed, stop := va.applyPending(ctx, db, &vdone, "", nil, false)
		if stop {
			return ctx.Err()
		}
		for _, vs := range versionsOf(done, uuid) {
			if why := vdone.Paused[vs.Building.Index]; why != "" {
				// its init short of the source's rows: the version dropped, the live one untouched
				if err := a.abandonVersion(ctx, db, uuid, done, why); err != nil {
					return err
				}
				if err := writeApplied(appliedPath, *done); err != nil {
					return err
				}
				failed = nil
				break
			}
		}
		var vf *versionFailedError
		if errors.As(failed, &vf) {
			// a failure no retry from the position can mend (a cpimport load that broke): the
			// version dropped, built again from scratch
			for _, vs := range versionsOf(done, uuid) {
				if err := a.rebuildVersion(ctx, db, done, vs, fmt.Sprintf("version %s of %s.%s: %s", uuid, vs.Schema, vs.Table, vf.why)); err != nil {
					return err
				}
			}
			if err := writeApplied(appliedPath, *done); err != nil {
				return err
			}
			continue
		}
		if failed != nil {
			return fmt.Errorf("version %s: %w", uuid, failed)
		}
		vss := versionsOf(done, uuid)
		if len(vss) == 0 {
			continue
		}
		a.track().setPending(uuid, int64(len(sub.Pending(vss[0].Building.Seq))))
		ready := true
		for _, vs := range vss {
			ready = ready && vs.Building.InitDone
		}
		b := vss[0].Building
		if !ready {
			continue
		}
		if caught, err := gtidContains(b.Applied, done.GTID); err != nil || !caught {
			// the version applied everything its path holds and still lags the live position (the
			// two cursors cut their checkpoints apart): the live apply holds a moment, at most
			// versionHold, so the version reaches it, instead of chasing it checkpoint after checkpoint
			if err == nil && len(sub.Pending(b.Seq)) == 0 && a.holdLiveUntil.IsZero() {
				a.holdLiveUntil = time.Now().Add(versionHold)
			}
			continue
		}
		a.holdLiveUntil = time.Time{}
		conn, err := a.session(ctx, db)
		if err != nil {
			return err
		}
		seq, gtid := b.Seq, b.Applied
		err = a.switchVersions(ctx, conn, vss, seq)
		if err == nil {
			err = a.dropStagedOf(ctx, db, conn, vss)
		}
		closeConn(conn)
		if err != nil {
			return err
		}
		if err := a.moveStream(ctx, db, done, uuid, seq, gtid, appliedPath); err != nil {
			return err
		}
	}
	return nil
}

// buildingUUIDs are the versions being built beside the live stream, in order.
func buildingUUIDs(done *wire.Applied) []string {
	var out []string
	for _, vs := range done.Versions {
		if b := vs.Building; b != nil && b.Sub && !slices.Contains(out, b.UUID) {
			out = append(out, b.UUID)
		}
	}
	slices.Sort(out)
	return out
}

// versionsOf are the destination tables whose building version is uuid.
func versionsOf(done *wire.Applied, uuid string) []*wire.IndexVersions {
	var out []*wire.IndexVersions
	for _, k := range slices.Sorted(maps.Keys(done.Versions)) {
		if vs := done.Versions[k]; vs.Building != nil && vs.Building.UUID == uuid {
			out = append(out, vs)
		}
	}
	return out
}

// streamAt is the stream of version uuid (its path under the stream's root), the root itself for
// "" (a stream published before versions).
func (a *applier) streamAt(uuid string) (Transport, error) {
	if a.root == nil {
		a.root = a.tr
	}
	if uuid == "" {
		return a.root, nil
	}
	return versionSub(a.root, uuid)
}

// moveStream makes the path of version uuid the live stream of this reader, at its position (seq,
// gtid: what the version applied there), the version's inits the live ones, and tells its
// publisher (the switched mark in that path).
func (a *applier) moveStream(ctx context.Context, db *sqlx.DB, done *wire.Applied, uuid string, seq int64, gtid, appliedPath string) error {
	tr, err := a.streamAt(uuid)
	if err != nil {
		return err
	}
	for _, vs := range done.Versions {
		c := vs.Current
		if c == nil || c.UUID != uuid {
			continue
		}
		suffix := "|" + vs.Schema + "." + vs.Table
		for k := range done.Inits {
			if strings.HasSuffix(k, suffix) {
				delete(done.Inits, k) // the previous index id's: its version is switched out
			}
		}
		if done.Inits == nil {
			done.Inits = map[string]string{}
		}
		done.Inits[wire.InitKey(c.Index, vs.Schema, vs.Table)] = c.GTID
		// the definition switched out (a changed index) no longer computed for this table
		done.Indexes = slices.DeleteFunc(done.Indexes, func(id string) bool {
			if id == c.Index {
				return false
			}
			for _, m := range a.indexes {
				if indexID(m.idx) == id {
					return strings.EqualFold(m.idx.Schema, vs.Schema) && strings.EqualFold(m.idx.Table, vs.Table)
				}
			}
			return false
		})
		if idx, ok := a.indexByID(c.Index); ok && !idx.TableMode() && !slices.Contains(done.Indexes, c.Index) {
			done.Indexes = append(done.Indexes, c.Index)
		}
	}
	// a gap of the live stream this version replaces: replaced by reload, the reader starts from
	// the version's position (its GTID), the gap's checkpoint never applied (WARN0388)
	for name, g := range done.Gaps {
		if strings.EqualFold(g.UUID, uuid) && g.Replaced == "" {
			g.Replaced, g.GTID = time.Now().UTC().Format(time.RFC3339), gtid
			done.Gaps[name] = g
			a.setVersionNote(fmt.Sprintf("index %s: checkpoint %d of its stream was gone, replaced by reload: version %s switched in, the reader starts from its GTID %s", name, g.Seq, uuid, gtid))
		}
	}
	done.Stream, done.Seq, done.GTID = uuid, seq, gtid
	delete(a.versionAppliers, uuid)
	// the destination's committed position follows the stream first: left at the previous stream's
	// sequence, a restart before the next live checkpoint took it for the newer one and skipped the
	// new path (positionOfStream); a stop between the two leaves applied.json on the previous stream,
	// whose position is then the larger one, never adopted
	if err := a.commitPosition(ctx, db, *done); err != nil {
		return fmt.Errorf("version %s switched in, its position not committed: %w", uuid, err)
	}
	if err := writeApplied(appliedPath, *done); err != nil {
		return err
	}
	a.mu.Lock()
	a.tr, a.firstTimes = tr, nil
	a.mu.Unlock()
	if ss, ok := tr.(SubStreamer); ok {
		if err := ss.PutMark(VersionSwitchedMark, versionSwitched{UUID: uuid, GTID: gtid, Seq: seq, At: time.Now().UTC().Format(time.RFC3339)}); err != nil {
			return fmt.Errorf("version %s switched in, its publisher not told: %w", uuid, err)
		}
	}
	return nil
}

// abandonVersion drops the building version uuid (every table of it) with the reason, the live
// version untouched.
func (a *applier) abandonVersion(ctx context.Context, db *sqlx.DB, uuid string, done *wire.Applied, why string) error {
	for _, vs := range versionsOf(done, uuid) {
		conn, err := a.session(ctx, db)
		if err != nil {
			return err
		}
		v := vs.Building
		if v == nil || !strings.EqualFold(v.UUID, uuid) {
			v = &wire.IndexVersion{UUID: uuid}
		}
		err = a.dropVersionTables(ctx, conn, vs.Schema, v)
		closeConn(conn)
		if err != nil {
			return err
		}
		vs.Building = nil
	}
	delete(a.versionAppliers, uuid)
	a.setVersionNote(fmt.Sprintf("version %s dropped: %s", uuid, why))
	return nil
}

// dropInterruptedVersions, at the reader's start (after recoverSwitches): every version still
// building was interrupted by the stop of this reader. A build is never resumed (CDC_S3_STREAM.md,
// "The load speed of a build", 2: like a backup a crash cut): the version is dropped, its index
// marked reload required with the reason (a tracked state, until a new version of its table
// starts), and built again from scratch: a version built beside the live stream gets the abandon
// mark in its path (its publisher's next write there is refused, the build aborted and started
// again); a version built in the live stream pauses its index until its init is published again
// (its -schema element clears the pause).
func (a *applier) dropInterruptedVersions(ctx context.Context, db *sqlx.DB, done *wire.Applied, appliedPath string) error {
	changed := false
	for _, k := range slices.Sorted(maps.Keys(done.Versions)) {
		vs := done.Versions[k]
		b := vs.Building
		if b == nil {
			continue
		}
		why := fmt.Sprintf("version %s of %s.%s interrupted by a stop of its reader (applied to checkpoint %d): dropped, built again from scratch", b.UUID, vs.Schema, vs.Table, b.Seq)
		if err := a.rebuildVersion(ctx, db, done, vs, why); err != nil {
			return err
		}
		changed = true
	}
	if !changed {
		return nil
	}
	return writeApplied(appliedPath, *done)
}

// rebuildVersion drops the building version of vs and has it built again from scratch, why its
// reason: its index marked reload required (a tracked state, until a new version of its table
// starts); a version built beside the live stream gets the abandon mark in its path (its
// publisher's next write there is refused, the build aborted and started again), a version built
// in the live stream pauses its index until its init is published again.
func (a *applier) rebuildVersion(ctx context.Context, db *sqlx.DB, done *wire.Applied, vs *wire.IndexVersions, why string) error {
	b := vs.Building
	if b == nil {
		return nil
	}
	conn, err := a.session(ctx, db)
	if err != nil {
		return err
	}
	err = a.dropVersionTables(ctx, conn, vs.Schema, b)
	closeConn(conn)
	if err != nil {
		return err
	}
	name := indexName(b.Index)
	if done.ReloadRequired == nil {
		done.ReloadRequired = map[string]string{}
	}
	done.ReloadRequired[name] = why
	if b.Sub {
		if sub, err := a.streamAt(b.UUID); err == nil && (len(sub.Pending(0)) > 0 || hasMark(sub, wire.PublishedMark)) {
			if ss, ok := sub.(SubStreamer); ok {
				if err := ss.PutMark(VersionAbandonedMark, versionAbandoned{UUID: b.UUID, Reason: why, At: time.Now().UTC().Format(time.RFC3339)}); err != nil {
					return fmt.Errorf("version %s dropped, its publisher not told: %w", b.UUID, err)
				}
			}
		}
	} else if b.Index != "" {
		// built in the live stream: its next parts skipped until its init is published again
		if done.Paused == nil {
			done.Paused = map[string]string{}
		}
		done.Paused[b.Index] = reloadRequiredPause + why
	}
	delete(a.versionAppliers, b.UUID)
	vs.Building = nil
	a.setVersionNote(why)
	return nil
}

// reloadRequiredPause begins the pause of an index whose version built in the live stream was
// dropped (dropInterruptedVersions): a new version of it, whatever its path, ends it.
const reloadRequiredPause = "reload required: "

// hasMark: tr holds the mark name.
func hasMark(tr Transport, name string) bool {
	ss, ok := tr.(SubStreamer)
	if !ok {
		return false
	}
	var v json.RawMessage
	found, err := ss.Mark(name, &v)
	return err == nil && found
}

// versionDone is the position a version's applier starts its turn from: its path's, the inits of
// its tables whose init is done (the catch-up deltas are routed by them), the live versions
// shared (the applier of the version records its build in them).
func versionDone(done *wire.Applied, uuid string) wire.Applied {
	v := wire.Applied{Versions: done.Versions, Stream: uuid}
	for _, vs := range versionsOf(done, uuid) {
		b := vs.Building
		v.Seq, v.GTID = b.Seq, b.Applied
		if b.InitDone {
			if v.Inits == nil {
				v.Inits = map[string]string{}
			}
			v.Inits[wire.InitKey(b.Index, vs.Schema, vs.Table)] = b.GTID
			if !slices.Contains(v.Indexes, b.Index) {
				v.Indexes = append(v.Indexes, b.Index)
			}
		}
	}
	return v
}

// versionApplier is the applier of a version's path: the live applier's destination,
// configuration and source, its own transport, no position in the destination (the live one's),
// its turn bounded.
func (a *applier) versionApplier(sub Transport, uuid string, save func(wire.Applied) error) *applier {
	if a.parts == nil {
		a.parts = map[string]*partitionedTable{}
	}
	if a.loadTables == nil {
		a.loadTables = map[string]bool{}
	}
	return &applier{dest: a.dest, cfg: a.cfg, path: a.path, tr: sub, root: a.root, src: a.src, indexes: a.indexes, copies: a.copies,
		parts: a.parts, loadTables: a.loadTables, versionUUID: uuid, noPosition: true, saveFn: save, deadline: time.Now().Add(versionTurn), inflight: a.inFlight(),
		builds: a.track()}
}

// versionTables: the tables of a delta; for the applier of a version's path, the tables of that
// version only, each written into its version's table.
func (a *applier) versionTables(m wire.Manifest, done *wire.Applied) []wire.TableFiles {
	out := make([]wire.TableFiles, 0, len(m.Tables))
	for _, t := range m.Tables {
		// rows the publisher computed for an index: only those of an index this applier holds,
		// its init done and not paused (the live definition's or a version's new one)
		if t.Index != "" && (!slices.Contains(done.Indexes, t.Index) || done.Paused[t.Index] != "") {
			continue
		}
		if a.versionUUID == "" {
			out = append(out, t)
			continue
		}
		if b := building(done, t.Schema, t.Table); b != nil && b.UUID == a.versionUUID {
			t.Table = b.Table
			out = append(out, t)
		}
	}
	return out
}

// versionsList is a copy of the versions, in the order of their tables: what the status shows.
func versionsList(m map[string]*wire.IndexVersions) []wire.IndexVersions {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	out := make([]wire.IndexVersions, 0, len(keys))
	for _, k := range keys {
		vs := *m[k]
		for _, p := range []**wire.IndexVersion{&vs.Current, &vs.Building} {
			if *p != nil {
				c := **p
				*p = &c
			}
		}
		out = append(out, vs)
	}
	return out
}

// recoverSwitches: a version whose switch a stop cut between its RENAME and the position that
// records it (its tables gone, the versions they replaced under their own names) is recorded
// switched and its path made the live stream; found at a start, before any checkpoint is applied.
func (a *applier) recoverSwitches(ctx context.Context, db *sqlx.DB, done *wire.Applied, appliedPath string) (bool, error) {
	changed := false
	// every building version, a first build in the live stream included (buildingUUIDs: beside it)
	var uuids []string
	for _, vs := range done.Versions {
		if b := vs.Building; b != nil && !slices.Contains(uuids, b.UUID) {
			uuids = append(uuids, b.UUID)
		}
	}
	slices.Sort(uuids)
	for _, uuid := range uuids {
		vss := versionsOf(done, uuid)
		cut := true
		conn, err := a.session(ctx, db)
		if err != nil {
			return changed, err
		}
		for _, vs := range vss {
			// a version built beside the live stream is switched once caught up (InitDone); one
			// built in the live stream (a first build) at its init-end, in the same checkpoint
			if vs.Building.Sub && !vs.Building.InitDone {
				cut = false
				break
			}
			has, q, err := a.tableExists(ctx, conn, vs.Schema, vs.Building.Table)
			if err == nil && !has {
				if vs.Current != nil {
					// the version it replaced is under its own name
					has, q, err = a.tableExists(ctx, conn, vs.Schema, a.versionTable(vs.Table, vs.Current.UUID, isPostgres(conn)))
				} else {
					// a first build: the front holds its table (renamed into place)
					has, q, err = a.tableExists(ctx, conn, vs.Schema, vs.Table)
				}
				has = !has
			}
			if err != nil {
				closeConn(conn)
				return changed, fmt.Errorf("version %s of %s.%s: %w (%s)", uuid, vs.Schema, vs.Table, err, q)
			}
			cut = cut && !has
		}
		if !cut || len(vss) == 0 {
			closeConn(conn)
			continue
		}
		seq, gtid, sub := vss[0].Building.Seq, vss[0].Building.Applied, vss[0].Building.Sub
		err = a.switchVersions(ctx, conn, vss, seq)
		closeConn(conn)
		if err != nil {
			return changed, err
		}
		if sub {
			if err := a.moveStream(ctx, db, done, uuid, seq, gtid, appliedPath); err != nil {
				return changed, err
			}
		} else if err := writeApplied(appliedPath, *done); err != nil {
			return changed, err // built in the live stream: the stream stays where it is
		}
		changed = true
	}
	return changed, nil
}

// adoptRecordedSwitch: the publisher's live stream (its StreamCurrentMark) is the path of a version
// this reader switched in (the version's switched mark, written by moveStream once the switch ran on
// the target), and done does not record that switch (a stop between the switch and applied.json, or
// a position read back from the destination that predates it). Seen on a test host (07/12): the
// ClickHouse EXCHANGE ran, the mark was written, the restarted reader still had the version as
// building, dropped it as "interrupted" and marked it abandoned, while its publisher wrote into the
// version's path; every checkpoint after was refused and the version "built again from scratch"
// forever. The switch is the target's truth: the reader takes the version as current (a building
// one promoted, or the current entry of its index moved to it), reads its path from the switch's
// position (the checkpoints after it applied again: row images), clears the index's reload-required
// note and removes an abandon mark its earlier run wrote there. It returns whether it changed done.
func (a *applier) adoptRecordedSwitch(done *wire.Applied, appliedPath string) (bool, error) {
	if a.root == nil {
		a.root = a.tr
	}
	ss, ok := a.root.(SubStreamer)
	if !ok {
		return false, nil
	}
	var cur wire.StreamCurrent
	if found, err := ss.Mark(wire.StreamCurrentMark, &cur); err != nil || !found || cur.UUID == "" || cur.UUID == done.Stream {
		return false, err
	}
	sub, err := versionSub(a.root, cur.UUID)
	if err != nil {
		return false, err
	}
	vss, ok := sub.(SubStreamer)
	if !ok {
		return false, nil
	}
	var sw versionSwitched
	if found, err := vss.Mark(VersionSwitchedMark, &sw); err != nil || !found || sw.UUID != cur.UUID {
		return false, err
	}
	adopted := 0
	for _, k := range slices.Sorted(maps.Keys(done.Versions)) {
		vs := done.Versions[k]
		switch {
		case vs.Building != nil && vs.Building.UUID == cur.UUID:
			v := vs.Building
			if a.keeper() != nil && v.Base == "" {
				v.Base = v.Table // its objects keep its name: only its front is renamed
			}
			v.Table, v.GTID = vs.Table, sw.GTID
			vs.Current, vs.Building = v, nil
		case vs.Current != nil && vs.Current.UUID != cur.UUID && vs.Building == nil:
			if _, mine := a.indexByID(vs.Current.Index); !mine {
				continue
			}
			c := *vs.Current
			c.UUID, c.GTID = cur.UUID, sw.GTID
			vs.Current = &c
		default:
			continue
		}
		adopted++
		if vs.Current != nil {
			delete(done.ReloadRequired, indexName(vs.Current.Index))
		}
	}
	if adopted == 0 {
		return false, nil
	}
	if err := vss.RemoveMark(VersionAbandonedMark); err != nil {
		return false, err
	}
	a.setVersionNote(fmt.Sprintf("version %s switched in before a stop (its switched mark at checkpoint %d), not recorded: adopted, its path read from the switch", cur.UUID, sw.Seq))
	done.Stream, done.Seq, done.GTID = cur.UUID, sw.Seq, sw.GTID
	return true, writeApplied(appliedPath, *done)
}

// adoptStream points the live stream at the path of the version this reader reads (done.Stream);
// a reader with no position yet takes the publisher's current version (StreamCurrentMark at the
// stream's root), a stream without that mark is read at its root (published before versions).
func (a *applier) adoptStream(done *wire.Applied, appliedPath string) error {
	if a.root == nil {
		a.root = a.tr
	}
	if done.Stream == "" && done.Seq == 0 {
		if ss, ok := a.root.(SubStreamer); ok {
			var cur wire.StreamCurrent
			if found, err := ss.Mark(wire.StreamCurrentMark, &cur); err != nil {
				return err
			} else if found && cur.UUID != "" {
				done.Stream = cur.UUID
				if err := writeApplied(appliedPath, *done); err != nil {
					return err
				}
			}
		}
	}
	tr, err := a.streamAt(done.Stream)
	if err != nil {
		return err
	}
	// a position past everything the path published: the previous stream's, taken at a restart
	// before the switch committed its own (positionOfStream); every checkpoint of the path was
	// skipped. Back to where the switch left the reader (its switched mark), the checkpoints after
	// it applied again (row images: applied twice, the same rows).
	if ss, ok := tr.(SubStreamer); ok && done.Stream != "" {
		var sw versionSwitched
		published, known := publishedMark(tr)
		if found, err := ss.Mark(VersionSwitchedMark, &sw); err == nil && found && known && done.Seq > published && sw.Seq <= published {
			a.setVersionNote(fmt.Sprintf("position %d past the %d of stream %s: back to its switch (%d)", done.Seq, published, done.Stream, sw.Seq))
			done.Seq, done.GTID = sw.Seq, sw.GTID
			if err := writeApplied(appliedPath, *done); err != nil {
				return err
			}
		}
	}
	a.mu.Lock()
	a.tr = tr
	a.mu.Unlock()
	return nil
}

// spaceForVersion: the target's room for a second copy of schema.table (a new version beside the
// live one): "" when it has it, or when it cannot tell (no live table yet, the datadir's free
// space unknown); else the reason the build waits.
func (a *applier) spaceForVersion(ctx context.Context, db *sqlx.DB, conn *sqlx.Conn, schema, table string) string {
	if vt := a.storeTables(); vt != nil {
		return vt.SpaceForVersion(ctx, schema, table)
	}
	tables, _, err := dbhelper.GetTablesByEngine(db, nil, "", schema, table)
	if err != nil {
		return ""
	}
	var size int64
	for _, t := range tables {
		size += t.Bytes
	}
	if size == 0 {
		return ""
	}
	free, known, _, err := dbhelper.DatadirFreeBytes(ctx, conn)
	if err != nil || !known {
		// the target's SQL does not tell (no DISKS plugin): what replication-manager knows of the
		// datadir (the database jobs' report), written beside this TOML
		free, known = a.targetSpace()
	}
	need := size + size/10
	if !known {
		if size < unknownSpaceLimit {
			return ""
		}
		// a large table doubled with no idea of the room: never built blind (a test child's
		// datadir filled up and its server crashed, 04/12)
		return fmt.Sprintf("the free space of its target is unknown (no information_schema.DISKS, no recent report of the database jobs) and a second copy of %s.%s needs %d MB: load the DISKS plugin or run the database jobs", schema, table, need>>20)
	}
	if free < need {
		return fmt.Sprintf("its target needs %d MB free for a second copy of %s.%s, %d MB free", need>>20, schema, table, free>>20)
	}
	return ""
}

// versionRoom checks again, each turn, the versions of uuid that wait for free space; "" when
// none waits any more.
func (a *applier) versionRoom(ctx context.Context, db *sqlx.DB, done *wire.Applied, uuid string) string {
	why := ""
	for _, vs := range versionsOf(done, uuid) {
		if vs.Building.Waiting == "" {
			continue
		}
		conn, err := a.session(ctx, db)
		if err != nil {
			return vs.Building.Waiting
		}
		vs.Building.Waiting = a.spaceForVersion(ctx, db, conn, vs.Schema, vs.Table)
		closeConn(conn)
		if vs.Building.Waiting != "" {
			why = vs.Building.Waiting
		}
	}
	return why
}

// setVersionWaiting records what a version's build waits for, for the status ("" none).
func (a *applier) setVersionWaiting(s string) {
	a.mu.Lock()
	a.versionWaiting = s
	a.mu.Unlock()
}

// dropStagedOf: a staged destination (a merge interval, a non-transactional engine) drops what its
// staging holds for the tables switched to a new version: the version holds every change staged.
func (a *applier) dropStagedOf(ctx context.Context, db *sqlx.DB, conn *sqlx.Conn, vss []*wire.IndexVersions) error {
	if !a.staged {
		return nil
	}
	reader, err := a.session(ctx, db)
	if err != nil {
		return err
	}
	defer closeConn(reader)
	for _, vs := range vss {
		if err := dropStaged(ctx, conn, reader, vs.Schema, vs.Table); err != nil {
			return fmt.Errorf("the staging of %s.%s, switched to a new version: %w", vs.Schema, vs.Table, err)
		}
	}
	return nil
}

// pgSwitchRenames are the renames of a switch on PostgreSQL: the front's partitions to the old
// version's names (<old>_<partition>) and the front to old, then the new version's partitions to the
// front's names (<table>_<partition>) and the new version to the front, in this order (no name taken
// twice in the transaction).
func pgSwitchRenames(ctx context.Context, conn *sqlx.Conn, vs *wire.IndexVersions, old string) ([]dbhelper.TableRename, error) {
	var out []dbhelper.TableRename
	v := vs.Building
	if vs.Current != nil {
		parts, q, err := dbhelper.GetPartitionNames(ctx, conn, vs.Schema, vs.Table)
		if err != nil {
			return nil, fmt.Errorf("%w (%s)", err, q)
		}
		for _, p := range parts {
			out = append(out, dbhelper.TableRename{From: vs.Table + "_" + p, To: old + "_" + p})
		}
		out = append(out, dbhelper.TableRename{From: vs.Table, To: old})
	}
	parts, q, err := dbhelper.GetPartitionNames(ctx, conn, vs.Schema, v.Table)
	if err != nil {
		return nil, fmt.Errorf("%w (%s)", err, q)
	}
	for _, p := range parts {
		out = append(out, dbhelper.TableRename{From: v.Table + "_" + p, To: vs.Table + "_" + p})
	}
	return append(out, dbhelper.TableRename{From: v.Table, To: vs.Table}), nil
}

// VersionKeeper is a destination whose versions keep their objects under their own physical base
// for their whole life (S3: an S3 table is never renamed): the switch renames its fronts only.
// The core gives it each table's base (SetVersionBase) and has it drop a version's objects.
type VersionKeeper interface {
	// SetVersionBase gives the destination the physical base of a table (schema, the table its
	// rows are written to): the current version's base for a front, the name itself otherwise
	SetVersionBase(base func(schema, table string) string)
	// DropVersion drops the objects of the version whose front is schema.front and whose base is
	// base, its front excepted (the core's, dropped after): its deltas, its partitions' tables,
	// its views
	DropVersion(ctx context.Context, conn *sqlx.Conn, schema, front, base string) error
	// Switched: the front schema.table reads the version of base from now on (its live view made
	// again over that version's delta)
	Switched(ctx context.Context, conn *sqlx.Conn, schema, table, base string) error
}

// keeper is the destination as a VersionKeeper, nil when it is not one.
func (a *applier) keeper() VersionKeeper {
	k, _ := a.dest.(VersionKeeper)
	return k
}

// baseOf is the physical base of schema.table: its current version's base when its destination
// keeps one, the name itself otherwise (a version's own table, a table before versions).
func (a *applier) baseOf(schema, table string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if b := a.bases[wire.VersionKey(schema, table)]; b != "" {
		return b
	}
	return table
}

// setBases records the physical bases of the current versions (the resolver's map).
func (a *applier) setBases(done *wire.Applied) {
	m := map[string]string{}
	for k, vs := range done.Versions {
		if vs.Current != nil && vs.Current.Base != "" {
			m[k] = vs.Current.Base
		}
	}
	a.mu.Lock()
	a.bases = m
	a.mu.Unlock()
	setVersionIndexes(done.Versions)
}

// unknownSpaceLimit: the size of a table whose second copy is built even when the free space of
// its target is unknown
const unknownSpaceLimit = 1 << 30

// targetSpaceMaxAge: the oldest report of replication-manager's TargetSpaceFile still used
const targetSpaceMaxAge = 15 * time.Minute

// targetSpace is the free space of the target's datadir replication-manager wrote beside this
// process's TOML (wire.TargetSpaceFile), known false when there is none or it is stale.
func (a *applier) targetSpace() (int64, bool) {
	if a.path == "" {
		return 0, false
	}
	b, err := os.ReadFile(filepath.Join(filepath.Dir(a.path), wire.TargetSpaceFile))
	if err != nil {
		return 0, false
	}
	var ts wire.TargetSpace
	if json.Unmarshal(b, &ts) != nil || time.Since(time.Unix(ts.At, 0)) > targetSpaceMaxAge || ts.FreeBytes < 0 {
		return 0, false
	}
	return ts.FreeBytes, true
}

// commitPosition records done as the position committed in the destination, where the reader commits
// it with the rows (a StoreTransactor, or a Positioner): nothing for a destination without one.
func (a *applier) commitPosition(ctx context.Context, db *sqlx.DB, done wire.Applied) error {
	if tx, ok := a.dest.(StoreTransactor); ok {
		if err := tx.BeginCheckpoint(ctx); err != nil {
			return err
		}
		if err := tx.CommitCheckpoint(ctx, done); err != nil {
			tx.AbortCheckpoint()
			return err
		}
		return nil
	}
	p, ok := a.positioner()
	if !ok || db == nil {
		return nil
	}
	conn, err := a.session(ctx, db)
	if err != nil {
		return err
	}
	defer closeConn(conn)
	return p.SavePosition(ctx, conn, a.plugin(), done)
}

// replaceGapByVersion: the live stream misses checkpoint missing (MissingCheckpointError: the
// reader never jumps a gap). A version of the index loaded beside the live one replaces the whole
// stream at its switch, which is what a reload is for (Stéphane, 09/12): the checkpoints after the
// gap are read for their version elements only (a start opens the build, as when applied), and
// when every index of this reader has a version building beside, the gap is recorded (done.Gaps,
// WARN0388) and covered: the live version waits, the versions apply, and the switch moves the
// reader to the version's path from its GTID (moveStream). A reader with a table copy, or an index
// with no version announced after the gap, keeps the error (a reload of the index starts one).
// Seen on a test child (09/12): a ClickHouse index's stream lost a checkpoint in a loop of its
// switch; its reload built a version the reader never saw, being stopped before its announce.
func (a *applier) replaceGapByVersion(ctx context.Context, db *sqlx.DB, done *wire.Applied, appliedPath string, missing int64) (bool, error) {
	if a.versionUUID != "" || len(a.copies) > 0 {
		return false, nil // a version's own path, or a table copy: no version replaces it
	}
	if a.gapScanned == nil {
		a.gapScanned = map[int64]bool{}
	}
	for _, seq := range a.tr.Pending(done.Seq) {
		if seq <= missing || a.gapScanned[seq] {
			continue
		}
		m, files, err := a.readCached(seq)
		if err != nil {
			return false, fmt.Errorf("checkpoint %d after the gap at %d: %w", seq, missing, err)
		}
		releaseSpool(files)
		a.gapScanned[seq] = true
		if m.Version != nil {
			if err := a.applyVersionElement(ctx, db, *m.Version, done); err != nil {
				return false, fmt.Errorf("checkpoint %d after the gap at %d: %w", seq, missing, err)
			}
		}
	}
	gaps := map[string]wire.StreamGap{}
	for _, idx := range a.cfg.Indexes {
		if idx.TableMode() {
			return false, nil
		}
		id, uuid := indexID(idx), ""
		for _, vs := range done.Versions {
			if b := vs.Building; b != nil && b.Sub && b.Index == id {
				uuid = b.UUID
			}
		}
		if uuid == "" {
			return false, nil
		}
		gaps[idx.Name] = wire.StreamGap{Seq: missing, UUID: uuid}
	}
	if len(gaps) == 0 {
		return false, nil
	}
	changed := false
	for name, g := range gaps {
		if cur, ok := done.Gaps[name]; !ok || cur != g {
			if done.Gaps == nil {
				done.Gaps = map[string]wire.StreamGap{}
			}
			done.Gaps[name] = g
			changed = true
		}
	}
	if changed {
		return true, writeApplied(appliedPath, *done)
	}
	return true, nil
}

// streamGapNotes are the gaps of the status (Status.StreamGaps): waiting for their version, or
// replaced by reload within wire.StreamGapHold.
func streamGapNotes(gaps map[string]wire.StreamGap, now time.Time) map[string]string {
	var out map[string]string
	for name, g := range gaps {
		var note string
		if g.Replaced == "" {
			note = fmt.Sprintf("checkpoint %d of its stream is gone: version %s, loaded beside, replaces the stream at its switch (replaced by reload)", g.Seq, g.UUID)
		} else if at, err := time.Parse(time.RFC3339, g.Replaced); err == nil && now.Sub(at) <= wire.StreamGapHold {
			note = fmt.Sprintf("checkpoint %d of its stream was gone: replaced by reload, version %s switched in at %s, the reader started from its GTID %s", g.Seq, g.UUID, g.Replaced, g.GTID)
		} else {
			continue
		}
		if out == nil {
			out = map[string]string{}
		}
		out[name] = note
	}
	return out
}
