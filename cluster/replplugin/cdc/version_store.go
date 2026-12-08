// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"context"

	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/utils/dbhelper"
)

// VersionTables is a store target (StoreTarget: no SQL connection of the core reaches it) whose
// tables the core versions as a SQL target's (CDC_S3_STREAM.md, "The reseed of a reader", and
// "The init and the reload of an index"): every build of an index's table is a version, its own
// table <t>_<uuid> made by the destination (TableMaker, the -schema element naming it); a reload is
// built beside the live table from its own sub-stream while the live table keeps applying the live
// stream, caught up, then switched in, the version switched out dropped after its rollback window.
// The core keeps the whole lifecycle (versions.go); the destination brings the four table
// operations it runs on a SQL target through dbhelper. A store target without it builds in place.
type VersionTables interface {
	// TableExists says whether schema.table exists on the target
	TableExists(ctx context.Context, schema, table string) (bool, error)
	// TablesWithSuffix are the tables of schema whose name ends with suffix (a version's: _<uuid>)
	TablesWithSuffix(ctx context.Context, schema, suffix string) ([]string, error)
	// DropTable drops schema.table when it exists, and returns the statement it ran (F11)
	DropTable(ctx context.Context, schema, table string) (string, error)
	// RenameTables renames, in order, each From to its To in schema, as one switch: a reader sees
	// the tables before it or after it, never between (a switch: the front to <t>_<its uuid>, the
	// new version to the front); it returns the statements it ran (F11)
	RenameTables(ctx context.Context, schema string, renames []dbhelper.TableRename) (string, error)
	// SpaceForVersion: "" when the target has room for a second copy of schema.table, else the
	// reason the version waits (as spaceForVersion on a SQL target)
	SpaceForVersion(ctx context.Context, schema, table string) string
}

// storeTables is the destination's VersionTables when it is a store target, or a destination
// that makes its own tables over the MySQL protocol (TableMaker: Manticore, its versions a
// distributed table each), nil otherwise.
func (a *applier) storeTables() VersionTables {
	_, store := a.dest.(StoreTarget)
	_, maker := a.dest.(TableMaker)
	if !store && !maker {
		return nil
	}
	if vc, ok := a.dest.(interface{ VersionsTables() bool }); ok && !vc.VersionsTables() {
		return nil // a destination whose store keeps no versions (Valkey, Memcached)
	}
	vt, _ := a.dest.(VersionTables)
	return vt
}

// isPostgres: conn is a PostgreSQL connection (never for a store target's nil connection).
func isPostgres(conn *sqlx.Conn) bool { return conn != nil && dbhelper.IsPostgresConn(conn) }

// tableExists is dbhelper.TableExists on the target, or the store's.
func (a *applier) tableExists(ctx context.Context, conn *sqlx.Conn, schema, table string) (bool, string, error) {
	if vt := a.storeTables(); vt != nil {
		ok, err := vt.TableExists(ctx, schema, table)
		return ok, "", err
	}
	return dbhelper.TableExists(ctx, conn, schema, table)
}

// tablesWithSuffix is dbhelper.ListTablesWithSuffix on the target, or the store's.
func (a *applier) tablesWithSuffix(ctx context.Context, conn *sqlx.Conn, schema, suffix string) ([]string, string, error) {
	if vt := a.storeTables(); vt != nil {
		t, err := vt.TablesWithSuffix(ctx, schema, suffix)
		return t, "", err
	}
	return dbhelper.ListTablesWithSuffix(ctx, conn, schema, suffix)
}

// dropTableOn is dropTable on the target, or the store's.
func (a *applier) dropTableOn(ctx context.Context, conn *sqlx.Conn, schema, table string) (string, error) {
	if vt := a.storeTables(); vt != nil {
		return vt.DropTable(ctx, schema, table)
	}
	return dropTable(ctx, conn, schema, table)
}

// renameTables is dbhelper.RenameTables on the target, or the store's. then: statements run in the
// same transaction after the renames (PostgreSQL: the switched table's views recreated).
func (a *applier) renameTables(ctx context.Context, conn *sqlx.Conn, schema string, renames []dbhelper.TableRename, then ...string) (string, error) {
	// the switch's own deadline (replication-plugin-switch-timeout): a RENAME waits for the
	// readers' metadata locks, the statement is bounded by its context, never by a read timeout
	ctx, cancel := context.WithTimeout(ctx, a.cfg.SwitchTimeout())
	defer cancel()
	if vt := a.storeTables(); vt != nil {
		return vt.RenameTables(ctx, schema, renames)
	}
	return dbhelper.RenameTables(ctx, conn, schema, renames, then...)
}
