// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/cluster/replplugin/wire"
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
// A destination whose tables the core does not make and swap itself (a store, Manticore, a
// staging, ColumnStore, the S3 and DuckDB plugins: SchemaCreator) builds in place, as before
// versions; replication-plugin-reload-shadow false (no_shadow) switches versions off.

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
	if len(table)+len(tail) > 64 {
		table = table[:max(1, 64-len(tail))]
	}
	return table + tail
}

// versionTableName is the table of a version of table: <table>_<uuid>.
func versionTableName(table, uuid string) string { return versionName(table, "", uuid) }

// versionPartTableName is the table partition p of a version of table is loaded into.
func versionPartTableName(table, partition, uuid string) string {
	return versionName(table, partition, uuid)
}

// versioned says whether the builds of idx's destination make versions: a SQL target whose tables
// the core makes and switches itself, versions not switched off.
func (a *applier) versioned(conn *sqlx.Conn, idx wire.Index) bool {
	if a.cfg.NoShadow || a.staged || conn == nil || dbhelper.IsPostgresConn(conn) {
		return false
	}
	if _, ok := a.dest.(SchemaCreator); ok {
		return false
	}
	if _, ok := a.dest.(TableMaker); ok {
		return false
	}
	return !IsColumnstoreEngine(idx.TargetEngineName())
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
	if vs.Building != nil {
		if err := a.dropVersionTables(ctx, conn, e.Schema, vs.Building.UUID); err != nil {
			return "", err
		}
		vs.Building = nil
	}
	if vs.Current == nil {
		// a front made before versions (or by hand): adopted, renamed by the switch as any other
		if ok, q, err := dbhelper.TableExists(ctx, conn, e.Schema, e.Table); err != nil {
			return "", fmt.Errorf("%w (%s)", err, q)
		} else if ok {
			vs.Current = &wire.IndexVersion{UUID: NewVersionUUID(), At: time.Now().UTC().Format(time.RFC3339), Table: e.Table}
		}
	}
	uuid := strings.ToLower(e.Version)
	if len(uuid) != 32 || strings.Trim(uuid, "0123456789abcdef") != "" || (vs.Current != nil && vs.Current.UUID == uuid) {
		uuid = NewVersionUUID() // a publisher before versions, or a UUID that is not one
	}
	vs.Building = &wire.IndexVersion{UUID: uuid, GTID: e.GTID, At: time.Now().UTC().Format(time.RFC3339), Table: versionTableName(e.Table, uuid), Index: e.Index}
	return vs.Building.Table, nil
}

// dropVersionTables drops every table of schema whose name ends with _<uuid>: a version's.
func (a *applier) dropVersionTables(ctx context.Context, conn *sqlx.Conn, schema, uuid string) error {
	if uuid == "" {
		return nil
	}
	tables, q, err := dbhelper.ListTablesWithSuffix(ctx, conn, schema, "_"+uuid)
	if err != nil {
		return fmt.Errorf("the tables of version %s: %w (%s)", uuid, err, q)
	}
	for _, t := range tables {
		q, err := dbhelper.DropTable(ctx, conn, nil, schema, t)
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
func (a *applier) partLoadTables(ctx context.Context, db *sqlx.DB, schema string, v *wire.IndexVersion, base string, groups map[string]*partRows) (map[string]string, error) {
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
func (a *applier) assembleVersion(ctx context.Context, conn *sqlx.Conn, schema, base string, v *wire.IndexVersion) error {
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
	for _, p := range parts {
		lt := versionPartTableName(base, p, v.UUID)
		if !slices.Contains(tables, lt) {
			continue
		}
		has, q, err := dbhelper.TableHasRows(ctx, conn, schema, lt)
		if err != nil {
			return fmt.Errorf("%w (%s)", err, q)
		}
		if has {
			q, err := dbhelper.ExchangePartition(ctx, conn, schema, v.Table, p, lt, false)
			if err != nil && isSyntaxError(err) {
				// a server before WITHOUT VALIDATION (MariaDB 11.4): the rows checked by the server
				q, err = dbhelper.ExchangePartition(ctx, conn, schema, v.Table, p, lt, true)
			}
			if err != nil {
				return fmt.Errorf("partition %s into %s.%s: %w (%s)", p, schema, v.Table, err, q)
			}
			a.ranOnTarget(q, 0)
		}
		if q, err := dbhelper.DropTable(ctx, conn, nil, schema, lt); err != nil {
			return fmt.Errorf("%w (%s)", err, q)
		}
		delete(a.loadTables, strings.ToLower(schema+"."+lt))
	}
	return nil
}

// isSyntaxError: MariaDB's error 1064 (a statement the server does not parse).
func isSyntaxError(err error) bool {
	return err != nil && strings.Contains(err.Error(), "1064")
}

// switchVersion makes the building version the one clients read, by one RENAME TABLE: the front
// (the current version) to <t>_<its uuid>, the new version's table to <t>. A building version whose
// table is gone and whose predecessor is under its own name was switched by a run a stop cut
// before its position was recorded: only recorded now. seq: the checkpoint of the switch; the old
// version is dropped once a live checkpoint after it is applied (dropOldVersions).
func (a *applier) switchVersion(ctx context.Context, conn *sqlx.Conn, vs *wire.IndexVersions, seq int64) error {
	v := vs.Building
	if v == nil {
		return nil
	}
	has, q, err := dbhelper.TableExists(ctx, conn, vs.Schema, v.Table)
	if err != nil {
		return fmt.Errorf("%w (%s)", err, q)
	}
	old := ""
	if vs.Current != nil {
		old = versionTableName(vs.Table, vs.Current.UUID)
	}
	if has {
		var renames []dbhelper.TableRename
		if vs.Current != nil {
			renames = append(renames, dbhelper.TableRename{From: vs.Table, To: old})
		}
		renames = append(renames, dbhelper.TableRename{From: v.Table, To: vs.Table})
		q, err := dbhelper.RenameTables(ctx, conn, vs.Schema, renames)
		if err != nil {
			return fmt.Errorf("the switch of %s.%s to version %s: %w (%s)", vs.Schema, vs.Table, v.UUID, err, q)
		}
		a.ranOnTarget(q, 0)
	} else if vs.Current != nil {
		if gone, q, err := dbhelper.TableExists(ctx, conn, vs.Schema, old); err != nil {
			return fmt.Errorf("%w (%s)", err, q)
		} else if !gone {
			return fmt.Errorf("version %s of %s.%s: its table %s is missing and the front was not switched: the index is built again at its next reload", v.UUID, vs.Schema, vs.Table, v.Table)
		}
	}
	for _, t := range []string{vs.Table, v.Table, old} {
		delete(a.parts, strings.ToLower(vs.Schema+"."+t))
	}
	if old != "" {
		if vs.Old != "" && vs.Old != old {
			// a version switched out before and not dropped yet: two rollbacks are never kept
			if q, err := dbhelper.DropTable(ctx, conn, nil, vs.Schema, vs.Old); err != nil {
				return fmt.Errorf("%w (%s)", err, q)
			}
		}
		vs.Old, vs.OldAfterSeq = old, seq
	}
	v.Table = vs.Table
	vs.Current, vs.Building = v, nil
	return nil
}

// dropOldVersions drops the versions switched out once a live checkpoint after their switch is
// applied: until then a failure right after the switch can switch back by the same RENAME.
func (a *applier) dropOldVersions(ctx context.Context, db *sqlx.DB, done *wire.Applied) (bool, error) {
	changed := false
	for _, vs := range done.Versions {
		if vs.Old == "" || done.Seq <= vs.OldAfterSeq {
			continue
		}
		conn, err := a.session(ctx, db)
		if err != nil {
			return changed, err
		}
		q, err := dbhelper.DropTable(ctx, conn, nil, vs.Schema, vs.Old)
		closeConn(conn)
		if err != nil {
			return changed, fmt.Errorf("the version %s.%s switched out: %w (%s)", vs.Schema, vs.Old, err, q)
		}
		a.ranOnTarget(q, 0)
		vs.Old, vs.OldAfterSeq = "", 0
		changed = true
	}
	return changed, nil
}
