// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/plugins/replication/wire"
)

const (
	uuidA = "0123456789abcdef0123456789abcdef"
	uuidB = "fedcba9876543210fedcba9876543210"
)

// A version's names keep the partition and the UUID whole, the table's name cut to 64 characters.
func TestVersionNames(t *testing.T) {
	if n := versionTableName("t", uuidA); n != "t_"+uuidA {
		t.Fatal(n)
	}
	if n := versionPartTableName("t", "p20261204", uuidA); n != "t_p20261204_"+uuidA {
		t.Fatal(n)
	}
	long := strings.Repeat("x", 60)
	n := versionPartTableName(long, "p00000010000000", uuidA)
	if len(n) != 63 || !strings.HasSuffix(n, "_p00000010000000_"+uuidA) {
		t.Fatal(n, len(n))
	}
	u := NewVersionUUID()
	if len(u) != 32 || strings.Trim(u, "0123456789abcdef") != "" || u == NewVersionUUID() {
		t.Fatal(u)
	}
}

// A build starts a version: a build a stop left is dropped by its UUID, a front made before
// versions adopted as the current version, the new version recorded with the publisher's UUID.
func TestStartVersion(t *testing.T) {
	_, conn, mock := mockConn(t)
	a := &applier{dest: InnoDB{}}
	done := &wire.Applied{Versions: map[string]*wire.IndexVersions{"dwh.t": {Schema: "dwh", Table: "t", Building: &wire.IndexVersion{UUID: uuidB, Table: "t_" + uuidB}}}}
	mock.ExpectQuery(regexp.QuoteMeta("RIGHT(TABLE_NAME")).WithArgs("dwh", "_"+uuidB, "_"+uuidB).WillReturnRows(sqlmock.NewRows([]string{"TABLE_NAME"}).AddRow("t_" + uuidB).AddRow("t_p1_" + uuidB))
	mock.ExpectQuery("information_schema.PROCESSLIST").WillReturnRows(sqlmock.NewRows([]string{"ID"})) // no DDL running on it
	mock.ExpectExec(regexp.QuoteMeta("DROP TABLE IF EXISTS `dwh`.`t_" + uuidB + "`")).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery("information_schema.PROCESSLIST").WillReturnRows(sqlmock.NewRows([]string{"ID"})) // no DDL running on it
	mock.ExpectExec(regexp.QuoteMeta("DROP TABLE IF EXISTS `dwh`.`t_p1_" + uuidB + "`")).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery("information_schema.TABLES").WithArgs("dwh", "t").WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(1))
	vt, err := a.startVersion(context.Background(), conn, wire.SchemaElement{Index: "i@1", Schema: "dwh", Table: "t", GTID: "0-1-9", Version: uuidA}, done)
	if err != nil || vt != "t_"+uuidA {
		t.Fatal(vt, err)
	}
	vs := done.Versions["dwh.t"]
	if vs.Building.UUID != uuidA || vs.Building.GTID != "0-1-9" || vs.Current == nil || vs.Current.Table != "t" || len(vs.Current.UUID) != 32 {
		t.Fatalf("%+v %+v", vs.Building, vs.Current)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// The init-end exchanges each partition's load table holding rows into the version, and drops
// every load table; an empty one (exchanged already by a run a stop cut) is never exchanged again.
func TestAssembleVersion(t *testing.T) {
	_, conn, mock := mockConn(t)
	a := &applier{dest: InnoDB{}}
	v := &wire.IndexVersion{UUID: uuidA, Table: "t_" + uuidA}
	mock.ExpectQuery(regexp.QuoteMeta("RIGHT(TABLE_NAME")).WillReturnRows(sqlmock.NewRows([]string{"TABLE_NAME"}).AddRow("t_" + uuidA).AddRow("t_p1_" + uuidA).AddRow("t_p2_" + uuidA))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT IFNULL(ENGINE, '') FROM information_schema.TABLES")).WillReturnRows(sqlmock.NewRows([]string{"e"}).AddRow("InnoDB")) // its engine first: never a Spider table's statistics
	mock.ExpectQuery("information_schema.PARTITIONS").WillReturnRows(sqlmock.NewRows([]string{"PARTITION_NAME"}).AddRow("p1").AddRow("p2").AddRow("p3"))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT 1 FROM `dwh`.`t_p1_" + uuidA + "` LIMIT 1")).WillReturnRows(sqlmock.NewRows([]string{"1"}).AddRow(1))
	mock.ExpectQuery(regexp.QuoteMeta("PARTITION (`p1`) LIMIT 1")).WillReturnRows(sqlmock.NewRows([]string{"1"}))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT IFNULL(ENGINE, '') FROM information_schema.TABLES")).WillReturnRows(sqlmock.NewRows([]string{"e"}).AddRow("InnoDB")) // its engine first: never a Spider table's statistics
	mock.ExpectQuery("information_schema.PARTITIONS").WillReturnRows(sqlmock.NewRows([]string{"PARTITION_NAME", "PARTITION_METHOD", "PARTITION_EXPRESSION", "PARTITION_DESCRIPTION"}).
		AddRow("p1", "RANGE COLUMNS", "`id`", "10").AddRow("p2", "RANGE COLUMNS", "`id`", "20").AddRow("p3", "RANGE COLUMNS", "`id`", "30"))
	mock.ExpectQuery(regexp.QuoteMeta("WHERE (`id`) >= 10 LIMIT 1)")).WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(0))
	// every load table looked at (at once on a target: here one session), then the exchanges one
	// after the other, then the drops
	mock.ExpectQuery(regexp.QuoteMeta("SELECT 1 FROM `dwh`.`t_p2_" + uuidA + "` LIMIT 1")).WillReturnRows(sqlmock.NewRows([]string{"1"}))
	mock.ExpectExec(regexp.QuoteMeta("ALTER TABLE `dwh`.`t_" + uuidA + "` EXCHANGE PARTITION `p1` WITH TABLE `dwh`.`t_p1_" + uuidA + "` WITHOUT VALIDATION")).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery("information_schema.PROCESSLIST").WillReturnRows(sqlmock.NewRows([]string{"ID"})) // no DDL running on it
	mock.ExpectExec(regexp.QuoteMeta("DROP TABLE IF EXISTS `dwh`.`t_p1_" + uuidA + "`")).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery("information_schema.PROCESSLIST").WillReturnRows(sqlmock.NewRows([]string{"ID"})) // no DDL running on it
	mock.ExpectExec(regexp.QuoteMeta("DROP TABLE IF EXISTS `dwh`.`t_p2_" + uuidA + "`")).WillReturnResult(sqlmock.NewResult(0, 0))
	if err := a.assembleVersion(context.Background(), nil, conn, "dwh", "t", v, wire.Index{}); err != nil {
		t.Fatal(err)
	}
	// a part applied again after its partition was attached: copied into it, never exchanged
	mock.ExpectQuery(regexp.QuoteMeta("RIGHT(TABLE_NAME")).WillReturnRows(sqlmock.NewRows([]string{"TABLE_NAME"}).AddRow("t_" + uuidA).AddRow("t_p1_" + uuidA))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT IFNULL(ENGINE, '') FROM information_schema.TABLES")).WillReturnRows(sqlmock.NewRows([]string{"e"}).AddRow("InnoDB")) // its engine first: never a Spider table's statistics
	mock.ExpectQuery("information_schema.PARTITIONS").WillReturnRows(sqlmock.NewRows([]string{"PARTITION_NAME"}).AddRow("p1"))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT 1 FROM `dwh`.`t_p1_" + uuidA + "` LIMIT 1")).WillReturnRows(sqlmock.NewRows([]string{"1"}).AddRow(1))
	mock.ExpectQuery(regexp.QuoteMeta("PARTITION (`p1`) LIMIT 1")).WillReturnRows(sqlmock.NewRows([]string{"1"}).AddRow(1))
	mock.ExpectExec(regexp.QuoteMeta("REPLACE INTO `dwh`.`t_" + uuidA + "` SELECT * FROM `dwh`.`t_p1_" + uuidA + "`")).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery("information_schema.PROCESSLIST").WillReturnRows(sqlmock.NewRows([]string{"ID"})) // no DDL running on it
	mock.ExpectExec(regexp.QuoteMeta("DROP TABLE IF EXISTS `dwh`.`t_p1_" + uuidA + "`")).WillReturnResult(sqlmock.NewResult(0, 0))
	if err := a.assembleVersion(context.Background(), nil, conn, "dwh", "t", v, wire.Index{}); err != nil {
		t.Fatal(err)
	}
	// switched already: the version's table gone, nothing to assemble
	mock.ExpectQuery(regexp.QuoteMeta("RIGHT(TABLE_NAME")).WillReturnRows(sqlmock.NewRows([]string{"TABLE_NAME"}))
	if err := a.assembleVersion(context.Background(), nil, conn, "dwh", "t", v, wire.Index{}); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A load table is rebuilt in primary-key order only when its engine, read on the server, keeps its
// rows in that order (InnoDB), and only with replication-plugin-load-pk-rebuild on (pk_rebuild; by
// default the assembly rebuilds nothing, TestAssembleVersion).
func TestRebuildInKeyOrder(t *testing.T) {
	_, conn, mock := mockConn(t)
	a := &applier{dest: InnoDB{}, cfg: wire.Config{PkRebuild: true}}
	engine := regexp.QuoteMeta("SELECT IFNULL(ENGINE, '') FROM information_schema.TABLES")
	mock.ExpectQuery(engine).WithArgs("dwh", "t_p1_u").WillReturnRows(sqlmock.NewRows([]string{"e"}).AddRow("InnoDB"))
	mock.ExpectExec(regexp.QuoteMeta("ALTER TABLE `dwh`.`t_p1_u` FORCE")).WillReturnResult(sqlmock.NewResult(0, 0))
	for _, e := range []string{"Aria", "ROCKSDB", "S3", "MyISAM", "Columnstore"} {
		mock.ExpectQuery(engine).WithArgs("dwh", "t_p1_u").WillReturnRows(sqlmock.NewRows([]string{"e"}).AddRow(e))
	}
	for i := 0; i < 6; i++ {
		if err := a.rebuildInKeyOrder(context.Background(), conn, "dwh", "t_p1_u"); err != nil {
			t.Fatal(err)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	if !rebuiltInKeyOrder("innodb") || rebuiltInKeyOrder("Aria") || rebuiltInKeyOrder("") {
		t.Fatal("only InnoDB is rebuilt")
	}
	// on: the assembly rebuilds an InnoDB load table before its range check and its exchange
	v := &wire.IndexVersion{UUID: uuidA, Table: "t_" + uuidA}
	mock.ExpectQuery(regexp.QuoteMeta("RIGHT(TABLE_NAME")).WillReturnRows(sqlmock.NewRows([]string{"TABLE_NAME"}).AddRow("t_" + uuidA).AddRow("t_p1_" + uuidA))
	mock.ExpectQuery(engine).WillReturnRows(sqlmock.NewRows([]string{"e"}).AddRow("InnoDB"))
	mock.ExpectQuery("information_schema.PARTITIONS").WillReturnRows(sqlmock.NewRows([]string{"PARTITION_NAME"}).AddRow("p1"))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT 1 FROM `dwh`.`t_p1_" + uuidA + "` LIMIT 1")).WillReturnRows(sqlmock.NewRows([]string{"1"}).AddRow(1))
	mock.ExpectQuery(regexp.QuoteMeta("PARTITION (`p1`) LIMIT 1")).WillReturnRows(sqlmock.NewRows([]string{"1"}))
	mock.ExpectQuery(engine).WithArgs("dwh", "t_p1_"+uuidA).WillReturnRows(sqlmock.NewRows([]string{"e"}).AddRow("InnoDB"))
	mock.ExpectExec(regexp.QuoteMeta("ALTER TABLE `dwh`.`t_p1_" + uuidA + "` FORCE")).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery(engine).WillReturnRows(sqlmock.NewRows([]string{"e"}).AddRow("InnoDB"))
	mock.ExpectQuery("information_schema.PARTITIONS").WillReturnRows(sqlmock.NewRows([]string{"PARTITION_NAME", "PARTITION_METHOD", "PARTITION_EXPRESSION", "PARTITION_DESCRIPTION"}).AddRow("p1", "RANGE COLUMNS", "`id`", "10"))
	mock.ExpectQuery(regexp.QuoteMeta("WHERE (`id`) >= 10 LIMIT 1)")).WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(0))
	mock.ExpectExec(regexp.QuoteMeta("EXCHANGE PARTITION `p1` WITH TABLE `dwh`.`t_p1_" + uuidA + "` WITHOUT VALIDATION")).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery("information_schema.PROCESSLIST").WillReturnRows(sqlmock.NewRows([]string{"ID"})) // no DDL running on it
	mock.ExpectExec(regexp.QuoteMeta("DROP TABLE IF EXISTS `dwh`.`t_p1_" + uuidA + "`")).WillReturnResult(sqlmock.NewResult(0, 0))
	if err := a.assembleVersion(context.Background(), nil, conn, "dwh", "t", v, wire.Index{}); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// One writer at a time per load table, in the order of the parts: a part's writer of a table
// waits for the previous part's writer of the same table; another table, or the off-switch, waits
// for nothing.
func TestOrderTurns(t *testing.T) {
	a := &applier{}
	last := map[string]chan struct{}{}
	w1 := &initWrite{groups: map[string]*partRows{"p1": {}, "p2": {}}, targets: map[string]string{"p1": "t_p1_u", "p2": "t_p2_u"}}
	w2 := &initWrite{groups: map[string]*partRows{"p1": {}, "p3": {}}, targets: map[string]string{"p1": "t_p1_u", "p3": "t_p3_u"}}
	a.orderTurns(w1, last)
	a.orderTurns(w2, last)
	if w1.after["p1"] != nil || w1.after["p2"] != nil || w2.after["p3"] != nil {
		t.Fatal("a first writer of a table waits for nothing")
	}
	if w2.after["p1"] == nil || w2.after["p1"] != (<-chan struct{})(w1.turn["p1"]) {
		t.Fatal("the second part's writer of p1 waits for the first's")
	}
	off := &applier{cfg: wire.Config{NoPkOrder: true}}
	w3 := &initWrite{groups: map[string]*partRows{"p1": {}}, targets: map[string]string{"p1": "t_p1_u"}}
	off.orderTurns(w3, last)
	if w3.after != nil || w3.turn != nil {
		t.Fatal("off: no turn")
	}
}

// A destination keeping its version's objects (no load table: the S3 delta) gets the same turn
// per partition of its table: the second part's writer of p1 waits for the first's; a table not
// partitioned, or a slice of rows (#n), waits for nothing.
func TestOrderTurnsWithoutLoadTables(t *testing.T) {
	a := &applier{}
	last := map[string]chan struct{}{}
	tf := wire.TableFiles{Schema: "dwh", Table: "s3_v"}
	w1 := &initWrite{t: tf, partitioned: true, groups: map[string]*partRows{"p1": {}, "p2": {}}}
	w2 := &initWrite{t: tf, partitioned: true, groups: map[string]*partRows{"p1": {}}}
	a.orderTurns(w1, last)
	a.orderTurns(w2, last)
	if w1.after["p1"] != nil || w2.after["p1"] != (<-chan struct{})(w1.turn["p1"]) {
		t.Fatal("the second part's writer of p1 of the delta waits for the first's")
	}
	w3 := &initWrite{t: tf, groups: map[string]*partRows{"": {}}}
	w4 := &initWrite{t: tf, partitioned: true, groups: map[string]*partRows{"#0": {}, "#1": {}}}
	a.orderTurns(w3, last)
	a.orderTurns(w4, last)
	if w3.turn != nil || w4.turn != nil {
		t.Fatal("no partition: no turn")
	}
}

// A drop never races a DDL on its table: a rebuild still running there (left by a cut process) is
// killed and waited for first; none, the drop goes at once.
func TestDropTableStopsDDL(t *testing.T) {
	_, conn, mock := mockConn(t)
	pl := "information_schema.PROCESSLIST"
	mock.ExpectQuery(pl).WithArgs("`dwh`.`t_p1_u`").WillReturnRows(sqlmock.NewRows([]string{"ID"}).AddRow(41))
	mock.ExpectExec(regexp.QuoteMeta("KILL QUERY 41")).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery(pl).WillReturnRows(sqlmock.NewRows([]string{"ID"})) // ended
	mock.ExpectExec(regexp.QuoteMeta("DROP TABLE IF EXISTS `dwh`.`t_p1_u`")).WillReturnResult(sqlmock.NewResult(0, 0))
	if _, err := dropTable(context.Background(), conn, "dwh", "t_p1_u"); err != nil {
		t.Fatal(err)
	}
	// one that never ends: no drop, an error naming it
	old := ddlStopWait
	ddlStopWait = 0
	defer func() { ddlStopWait = old }()
	mock.ExpectQuery(pl).WillReturnRows(sqlmock.NewRows([]string{"ID"}).AddRow(42))
	mock.ExpectExec(regexp.QuoteMeta("KILL QUERY 42")).WillReturnResult(sqlmock.NewResult(0, 0))
	if _, err := dropTable(context.Background(), conn, "dwh", "t_p1_u"); err == nil || !strings.Contains(err.Error(), "still runs") {
		t.Fatalf("a DDL still running: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// The switch is one RENAME: the front to the current version's own name, the new version to the
// front; the old one kept for a rollback, dropped once a live checkpoint after the switch applied.
// A stop after the RENAME, before the position: the switch found done and only recorded.
func TestSwitchVersion(t *testing.T) {
	db, conn, mock := mockConn(t)
	a := &applier{dest: InnoDB{}}
	vs := &wire.IndexVersions{Schema: "dwh", Table: "t", Current: &wire.IndexVersion{UUID: uuidB, Table: "t"}, Building: &wire.IndexVersion{UUID: uuidA, Table: "t_" + uuidA}}
	mock.ExpectQuery("information_schema.TABLES").WithArgs("dwh", "t_"+uuidA).WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(1))
	mock.ExpectExec(regexp.QuoteMeta("RENAME TABLE `dwh`.`t` TO `dwh`.`t_" + uuidB + "`, `dwh`.`t_" + uuidA + "` TO `dwh`.`t`")).WillReturnResult(sqlmock.NewResult(0, 0))
	if err := a.switchVersion(context.Background(), conn, vs, 7); err != nil {
		t.Fatal(err)
	}
	if vs.Building != nil || vs.Current.UUID != uuidA || vs.Current.Table != "t" || vs.Old != "t_"+uuidB || vs.OldAfterSeq != 7 {
		t.Fatalf("%+v", vs)
	}
	done := &wire.Applied{Seq: 7, Versions: map[string]*wire.IndexVersions{"dwh.t": vs}}
	if dropped, err := a.dropOldVersions(context.Background(), db, done); err != nil || dropped {
		t.Fatal("kept until a checkpoint after the switch", dropped, err)
	}
	done.Seq = 8
	mock.ExpectExec("SET SESSION sql_mode").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery("information_schema.PROCESSLIST").WillReturnRows(sqlmock.NewRows([]string{"ID"})) // no DDL running on it
	mock.ExpectExec(regexp.QuoteMeta("DROP TABLE IF EXISTS `dwh`.`t_" + uuidB + "`")).WillReturnResult(sqlmock.NewResult(0, 0))
	if dropped, err := a.dropOldVersions(context.Background(), db, done); err != nil || !dropped || vs.Old != "" {
		t.Fatal(dropped, err, vs.Old)
	}
	// a stop after the RENAME: the version's table gone, the previous one under its own name
	vs = &wire.IndexVersions{Schema: "dwh", Table: "t", Current: &wire.IndexVersion{UUID: uuidB, Table: "t"}, Building: &wire.IndexVersion{UUID: uuidA, Table: "t_" + uuidA}}
	mock.ExpectQuery("information_schema.TABLES").WithArgs("dwh", "t_"+uuidA).WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(0))
	mock.ExpectQuery("information_schema.TABLES").WithArgs("dwh", "t_"+uuidB).WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(1))
	if err := a.switchVersion(context.Background(), conn, vs, 9); err != nil || vs.Current.UUID != uuidA || vs.Old != "t_"+uuidB {
		t.Fatalf("%v %+v", err, vs)
	}
	// the first version: no front to move
	vs = &wire.IndexVersions{Schema: "dwh", Table: "t", Building: &wire.IndexVersion{UUID: uuidA, Table: "t_" + uuidA}}
	mock.ExpectQuery("information_schema.TABLES").WithArgs("dwh", "t_"+uuidA).WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(1))
	mock.ExpectExec(regexp.QuoteMeta("RENAME TABLE `dwh`.`t_" + uuidA + "` TO `dwh`.`t`")).WillReturnResult(sqlmock.NewResult(0, 0))
	if err := a.switchVersion(context.Background(), conn, vs, 3); err != nil || vs.Old != "" || vs.Current.UUID != uuidA {
		t.Fatalf("%v %+v", err, vs)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Versions are off for a destination making its own tables, a staging, and when switched off.
func TestVersioned(t *testing.T) {
	_, conn, _ := mockConn(t)
	a := &applier{dest: InnoDB{}}
	if !a.versioned(conn, wire.Index{}) {
		t.Fatal("InnoDB: versions")
	}
	if a.versioned(conn, wire.Index{TargetEngine: "ColumnStore"}) {
		t.Fatal("ColumnStore: in place")
	}
	a.cfg.ColumnstoreVersions = true
	if !a.versioned(conn, wire.Index{TargetEngine: "ColumnStore"}) {
		t.Fatal("ColumnStore with replication-plugin-columnstore-versions: versions")
	}
	a.cfg.ColumnstoreVersions = false
	a.staged = true
	if !a.versioned(conn, wire.Index{}) {
		t.Fatal("a staging: versions too (its staging dropped at the switch)")
	}
	a.staged, a.cfg.NoShadow = false, true
	if a.versioned(conn, wire.Index{}) {
		t.Fatal("switched off")
	}
	// the DuckDB plugin is a plain Destination (its Create converts the version's table): versions,
	// built beside the live stream
	d := &applier{dest: plainDest{}}
	if !d.versioned(conn, wire.Index{TargetEngine: "DuckDB"}) {
		t.Fatal("DuckDB: versions")
	}
	c := &capture{root: &diskQueue{dir: t.TempDir()}}
	c.state.GTID = "0-1-5"
	if !c.versionBuildsBeside(d, []*initJob{{elem: wire.SchemaElement{Index: "x"}}}) {
		t.Fatal("DuckDB builds beside the live stream")
	}
}

// A version's table made by this process: its init's parts carry no delete pass from the first one;
// a failed part brings it back, and a process that did not make the table deletes on its first part.
func TestVersionTableMadeFresh(t *testing.T) {
	a := &applier{}
	e := wire.SchemaElement{Index: "i1", Schema: "dwh", Table: "t"}
	key := wire.InitKey("i1", "dwh", "t")
	if !a.initPartDeletes(key) {
		t.Fatal("a process that did not make the version's table deletes on its first part")
	}
	a.versionTableMade(e)
	if a.initPartDeletes(key) {
		t.Fatal("a version's table made here: its first parts are Fresh")
	}
	a.initPartFailed(key)
	if !a.initPartDeletes(key) {
		t.Fatal("after a failed part the next ones delete their keys")
	}
}

// plainDest is a destination of a plugin's own (the DuckDB plugin's shape): no table maker, no
// schema creator, no store.
type plainDest struct{ InnoDB }

// A stop between a version's RENAME and its position: at the start the version is recorded
// switched (its table gone, the one it replaced under its own name) and its path made the live
// stream, its publisher told; a version still on the target is left to its build.
func TestRecoverSwitches(t *testing.T) {
	db, _, mock := mockConn(t)
	dir := t.TempDir()
	root := &diskQueue{dir: dir}
	a := &applier{dest: InnoDB{}, tr: root, root: root, cfg: wire.Config{Indexes: []wire.Index{{Name: "i", Schema: "dwh", Table: "t"}}}}
	vs := &wire.IndexVersions{Schema: "dwh", Table: "t", Current: &wire.IndexVersion{UUID: uuidB, Table: "t"},
		Building: &wire.IndexVersion{UUID: uuidA, Table: "t_" + uuidA, Sub: true, InitDone: true, Seq: 7, Applied: "0-1-20", Index: "i@1", GTID: "0-1-3"}}
	done := &wire.Applied{Seq: 5, Versions: map[string]*wire.IndexVersions{"dwh.t": vs}}
	n := func(v int) *sqlmock.Rows { return sqlmock.NewRows([]string{"n"}).AddRow(v) }
	mock.ExpectExec("SET SESSION sql_mode").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery("information_schema.TABLES").WithArgs("dwh", "t_"+uuidA).WillReturnRows(n(0))
	mock.ExpectQuery("information_schema.TABLES").WithArgs("dwh", "t_"+uuidB).WillReturnRows(n(1))
	mock.ExpectQuery("information_schema.TABLES").WithArgs("dwh", "t_"+uuidA).WillReturnRows(n(0))
	mock.ExpectQuery("information_schema.TABLES").WithArgs("dwh", "t_"+uuidB).WillReturnRows(n(1))
	// the switch commits the reader's position in the new path first (positionOfStream)
	mock.ExpectExec("SET SESSION sql_mode").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("REPLACE INTO").WithArgs(sqlmock.AnyArg(), int64(7), "0-1-20").WillReturnResult(sqlmock.NewResult(0, 1))
	applied := filepath.Join(dir, "a.applied.json")
	changed, err := a.recoverSwitches(context.Background(), db, done, applied)
	if err != nil || !changed || vs.Building != nil || vs.Current.UUID != uuidA || vs.Old != "t_"+uuidB {
		t.Fatalf("%v %v %+v", changed, err, vs)
	}
	if done.Stream != uuidA || done.Seq != 7 || done.GTID != "0-1-20" || done.Inits[wire.InitKey("i@1", "dwh", "t")] != "0-1-3" {
		t.Fatalf("the reader moved to the version's path: %+v", done)
	}
	var sw versionSwitched
	sub, _ := versionSub(root, uuidA)
	if found, err := sub.(SubStreamer).Mark(VersionSwitchedMark, &sw); err != nil || !found || sw.GTID != "0-1-20" || sw.Seq != 7 {
		t.Fatal("its publisher told", found, err, sw)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// On PostgreSQL a version's table leaves its partitions' names and its partitioning's room in 63,
// and the switch renames the partitions' tables with their table, the old ones first.
func TestPostgresVersionSwitch(t *testing.T) {
	long := strings.Repeat("o", 40)
	if n := versionTableNameFor(long, uuidA, true); len(n)+16 > 63 || !strings.HasSuffix(n, "_"+uuidA) {
		t.Fatal(n, len(n))
	}
	if versionTableNameFor("orders", uuidA, true) != "orders_"+uuidA {
		t.Fatal("a short name is kept")
	}
	raw, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	conn, err := sqlx.NewDb(raw, "postgres").Connx(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	parts := func(rel ...string) *sqlmock.Rows {
		r := sqlmock.NewRows([]string{"relname", "bound"})
		for _, n := range rel {
			r.AddRow(n, "FOR VALUES FROM ('2026-12-01') TO ('2026-12-02')")
		}
		return r
	}
	mock.ExpectQuery("pg_inherits").WithArgs("dwh", "t").WillReturnRows(parts("t_p1"))
	mock.ExpectQuery("pg_inherits").WithArgs("dwh", "t_"+uuidA).WillReturnRows(parts("t_" + uuidA + "_p1"))
	vs := &wire.IndexVersions{Schema: "dwh", Table: "t", Current: &wire.IndexVersion{UUID: uuidB, Table: "t"}, Building: &wire.IndexVersion{UUID: uuidA, Table: "t_" + uuidA}}
	r, err := pgSwitchRenames(context.Background(), conn, vs, "t_"+uuidB)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"t_p1>t_" + uuidB + "_p1", "t>t_" + uuidB, "t_" + uuidA + "_p1>t_p1", "t_" + uuidA + ">t"}
	if len(r) != len(want) {
		t.Fatal(r)
	}
	for i, w := range want {
		if r[i].From+">"+r[i].To != w {
			t.Fatalf("%d: %v, want %s", i, r[i], w)
		}
	}
}

// A version's own table resolves to its index (IndexOfDest), from the state's versions or from
// a version started since; a table of no version stays the whole pattern's.
func TestIndexOfVersionTable(t *testing.T) {
	u1, u2 := "0123456789abcdef0123456789abcdef", "fedcba9876543210fedcba9876543210"
	setVersionIndexes(map[string]*wire.IndexVersions{"a.ev": {Schema: "a", Table: "ev", Current: &wire.IndexVersion{UUID: u1, Index: "orders@x"}}})
	if got := IndexOfDest("a", "ev_"+u1); got != "orders" {
		t.Fatal(got)
	}
	addVersionIndex(u2, "orders@y")
	if got := IndexOfDest("a", "ev_"+u2); got != "orders" {
		t.Fatal(got)
	}
	if got := IndexOfDest("a", "ev_other"); got != wire.StreamAll {
		t.Fatal(got)
	}
}

// A VersionKeeper's version leaves its partitions' tables room in 64.
func TestKeeperVersionTableName(t *testing.T) {
	n := versionTableNameMax(strings.Repeat("x", 60), uuidA, keeperVersionTableMax)
	if len(n+"_p00000010000000_g") > 64 || !strings.HasSuffix(n, "_"+uuidA) {
		t.Fatal(n, len(n))
	}
}

// keeperDest: a destination that makes its own tables and keeps its versions' objects (S3).
type keeperDest struct{ Destination }

func (keeperDest) CreateFromSchema(context.Context, *sqlx.Conn, wire.SchemaElement) error {
	return nil
}
func (keeperDest) SetVersionBase(func(string, string) string) {}
func (keeperDest) DropVersion(context.Context, *sqlx.Conn, string, string, string) error {
	return nil
}
func (keeperDest) Switched(context.Context, *sqlx.Conn, string, string, string) error { return nil }

// A destination that makes its own tables builds in the live stream, unless it keeps its
// versions' objects (a VersionKeeper: S3), which builds beside like the core's tables.
func TestKeeperBuildsBeside(t *testing.T) {
	c := &capture{root: &diskQueue{dir: t.TempDir()}}
	c.state.GTID = "0-1-5"
	jobs := []*initJob{{elem: wire.SchemaElement{Index: "x"}}}
	if c.versionBuildsBeside(&applier{dest: struct {
		Destination
		SchemaCreator
	}{}}, jobs) {
		t.Fatal("a SchemaCreator builds in the stream")
	}
	if !c.versionBuildsBeside(&applier{dest: keeperDest{}}, jobs) {
		t.Fatal("a VersionKeeper builds beside")
	}
}

// A reader's start finds versions building, interrupted by its stop: never resumed (CDC_S3_STREAM.md,
// "The load speed of a build", 2). Each is dropped, its index marked reload required with the
// reason; one built beside the live stream gets the abandon mark (its publisher's next write
// refused), one built in the live stream pauses its index until a new version of it starts.
func TestDropInterruptedVersions(t *testing.T) {
	db, _, mock := mockConn(t)
	root := &diskQueue{dir: filepath.Join(t.TempDir(), "q"), maxPending: 1 << 30}
	sub, err := versionSub(root, uuidA)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := publishTo(sub, wire.Manifest{Seq: 1}, nil); err != nil { // a part of its build, waiting
		t.Fatal(err)
	}
	a := &applier{dest: InnoDB{}, tr: root, root: root}
	done := &wire.Applied{Versions: map[string]*wire.IndexVersions{
		"dwh.a": {Schema: "dwh", Table: "a", Building: &wire.IndexVersion{UUID: uuidA, Table: "a_" + uuidA, Index: "ia@1", Sub: true, Seq: 7}},
		"dwh.b": {Schema: "dwh", Table: "b", Current: &wire.IndexVersion{UUID: "00000000000000000000000000000c0c", Table: "b"}, Building: &wire.IndexVersion{UUID: uuidB, Table: "b_" + uuidB, Index: "ib@1", Seq: 3}},
	}}
	for _, u := range []string{uuidA, uuidB} {
		mock.ExpectExec("SET SESSION sql_mode").WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectQuery(regexp.QuoteMeta("RIGHT(TABLE_NAME")).WithArgs("dwh", "_"+u, "_"+u).WillReturnRows(sqlmock.NewRows([]string{"TABLE_NAME"}).AddRow("x_p1_" + u))
		mock.ExpectQuery("information_schema.PROCESSLIST").WillReturnRows(sqlmock.NewRows([]string{"ID"})) // no DDL running on it
		mock.ExpectExec(regexp.QuoteMeta("DROP TABLE IF EXISTS `dwh`.`x_p1_" + u + "`")).WillReturnResult(sqlmock.NewResult(0, 0))
	}
	applied := filepath.Join(t.TempDir(), "i.applied.json")
	if err := a.dropInterruptedVersions(context.Background(), db, done, applied); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	if done.Versions["dwh.a"].Building != nil || done.Versions["dwh.b"].Building != nil || done.Versions["dwh.b"].Current == nil {
		t.Fatal("the interrupted versions kept", done.Versions)
	}
	if !strings.Contains(done.ReloadRequired["ia"], "interrupted by a stop of its reader") || done.ReloadRequired["ib"] == "" {
		t.Fatalf("reload required: %v", done.ReloadRequired)
	}
	if done.Paused["ia@1"] != "" || !strings.HasPrefix(done.Paused["ib@1"], reloadRequiredPause) {
		t.Fatalf("paused: %v", done.Paused)
	}
	if why := abandonedReason(sub); !strings.Contains(why, "dropped version "+uuidA) {
		t.Fatalf("the beside version's publisher not told: %q", why)
	}
	if _, err := sub.Create(2); err == nil {
		t.Fatal("an abandoned version's path written again")
	}
	if got, err := readApplied(applied); err != nil || got.ReloadRequired["ib"] == "" {
		t.Fatalf("not recorded: %+v %v", got, err)
	}
	// a new version of the table: the reload it required is under way, its pause ended
	conn, err := db.Connx(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	mock.ExpectQuery("information_schema.TABLES").WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(1))
	a.cfg.Indexes = nil
	if err := a.applyVersionElement(context.Background(), db, wire.VersionElement{Op: wire.VersionStart, UUID: uuidA, Index: "ib@1", Schema: "dwh", Table: "b"}, done); err == nil {
		// no index configured: nothing changes; the pause and the state stay
		if done.ReloadRequired["ib"] == "" {
			t.Fatal("a version element of an index not configured cleared its state")
		}
	}
}

// keeperDrops records the versions a VersionKeeper is asked to drop.
type keeperDrops struct {
	InnoDB
	fronts []string
	index  string
}

func (*keeperDrops) SetVersionBase(func(schema, table string) string) {}
func (k *keeperDrops) DropVersion(_ context.Context, _ *sqlx.Conn, schema, front, base string) error {
	k.fronts = append(k.fronts, schema+"."+front)
	k.index = IndexOfDest(schema, front)
	return nil
}
func (*keeperDrops) Switched(context.Context, *sqlx.Conn, string, string, string) error { return nil }

// An aborted version of a destination that keeps its own objects (S3, packed Aria) has them
// dropped even when its front was never made (its delta tables are named by a checksum of its
// base, never found by the version's suffix: they leaked, 28 GB on a test child), the version's
// index told so the objects' names are its own.
func TestDropVersionTablesKeeperObjects(t *testing.T) {
	_, conn, mock := mockConn(t)
	k := &keeperDrops{}
	a := &applier{dest: k, parts: map[string]*partitionedTable{}}
	uuid := uuidA
	mock.ExpectQuery(regexp.QuoteMeta("SELECT TABLE_NAME FROM information_schema.TABLES")).WillReturnRows(sqlmock.NewRows([]string{"t"}))
	v := &wire.IndexVersion{UUID: uuid, Index: "sales_ap@5b21b160", Table: "sales_ap_" + uuid}
	if err := a.dropVersionTables(context.Background(), conn, "dwh", v); err != nil {
		t.Fatal(err)
	}
	if len(k.fronts) != 1 || k.fronts[0] != "dwh.sales_ap_"+uuid || k.index != "sales_ap" {
		t.Fatalf("%v index %q", k.fronts, k.index)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// The room for a version when the target's SQL does not tell: replication-manager's report beside
// the TOML (fresh) gives it; none or stale, a large table's second copy waits with the reason, a
// small one is built.
func TestTargetSpaceFallback(t *testing.T) {
	dir := t.TempDir()
	a := &applier{path: filepath.Join(dir, "index-x.toml")}
	if _, ok := a.targetSpace(); ok {
		t.Fatal("no report: unknown")
	}
	write := func(ts wire.TargetSpace) {
		b, _ := json.Marshal(ts)
		if err := os.WriteFile(filepath.Join(dir, wire.TargetSpaceFile), b, 0640); err != nil {
			t.Fatal(err)
		}
	}
	write(wire.TargetSpace{FreeBytes: 5 << 30, From: "jobs script", At: time.Now().Unix()})
	if f, ok := a.targetSpace(); !ok || f != 5<<30 {
		t.Fatal(f, ok)
	}
	write(wire.TargetSpace{FreeBytes: 5 << 30, At: time.Now().Add(-time.Hour).Unix()})
	if _, ok := a.targetSpace(); ok {
		t.Fatal("a stale report used")
	}
}

// A first build (in the live stream, no version before it) whose switch a stop cut between its
// RENAME and its position: its table gone, the front there, it is recorded switched at the start,
// never dropped as interrupted (a packed Aria test child dropped the tables its front read, 04/12).
func TestRecoverFirstBuildSwitch(t *testing.T) {
	db, _, mock := mockConn(t)
	dir := t.TempDir()
	root := &diskQueue{dir: dir}
	a := &applier{dest: InnoDB{}, tr: root, root: root, cfg: wire.Config{Indexes: []wire.Index{{Name: "i", Schema: "dwh", Table: "t"}}}}
	vs := &wire.IndexVersions{Schema: "dwh", Table: "t", Building: &wire.IndexVersion{UUID: uuidA, Table: "t_" + uuidA, Index: "i@1", GTID: "0-1-3"}}
	done := &wire.Applied{Seq: 5, Versions: map[string]*wire.IndexVersions{"dwh.t": vs}}
	n := func(v int) *sqlmock.Rows { return sqlmock.NewRows([]string{"n"}).AddRow(v) }
	mock.ExpectExec("SET SESSION sql_mode").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery("information_schema.TABLES").WithArgs("dwh", "t_"+uuidA).WillReturnRows(n(0))
	mock.ExpectQuery("information_schema.TABLES").WithArgs("dwh", "t").WillReturnRows(n(1))
	mock.ExpectQuery("information_schema.TABLES").WithArgs("dwh", "t_"+uuidA).WillReturnRows(n(0))
	applied := filepath.Join(dir, "a.applied.json")
	changed, err := a.recoverSwitches(context.Background(), db, done, applied)
	if err != nil || !changed || vs.Building != nil || vs.Current == nil || vs.Current.UUID != uuidA {
		t.Fatalf("%v %v %+v", changed, err, vs)
	}
	if done.Stream != "" {
		t.Fatalf("a first build in the live stream keeps the stream: %+v", done)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// After a version switched in, the reader reads the version's path, numbered from its own start:
// the destination's position committed in the previous stream (a larger sequence, nothing applied
// since the switch) is never taken at a restart; one of the path (a kill between the rows and
// applied.json) still is (08/12: seq 595 taken in a path that published 23, its next build never
// read).
func TestPositionOfStreamAfterSwitch(t *testing.T) {
	root := &diskQueue{dir: t.TempDir(), maxPending: 1 << 40}
	a := &applier{tr: root}
	sub, err := a.streamAt("1d79ed80a8624c3980f4dd6599c216e3")
	if err != nil {
		t.Fatal(err)
	}
	if err := sub.(SubStreamer).PutMark(wire.PublishedMark, wire.Published{Seq: 23}); err != nil {
		t.Fatal(err)
	}
	done := wire.Applied{Stream: "1d79ed80a8624c3980f4dd6599c216e3", Seq: 22}
	if a.positionOfStream(done, wire.Applied{Seq: 595}) {
		t.Fatal("the previous stream's position (595) taken in a path that published 23")
	}
	if !a.positionOfStream(done, wire.Applied{Seq: 23}) {
		t.Fatal("a position of the path (23) refused")
	}
	if !a.positionOfStream(wire.Applied{Seq: 10}, wire.Applied{Seq: 595}) {
		t.Fatal("the root stream: the committed position is the reader's")
	}
}

// A reader left past everything its path published (the stale position taken before the fix) goes
// back to its switch at its start, so the path's checkpoints are read again.
func TestAdoptStreamBackToSwitch(t *testing.T) {
	dir := t.TempDir()
	root := &diskQueue{dir: dir, maxPending: 1 << 40}
	a := &applier{tr: root}
	sub, _ := a.streamAt(uuidA)
	sub.(SubStreamer).PutMark(wire.PublishedMark, wire.Published{Seq: 23})
	sub.(SubStreamer).PutMark(VersionSwitchedMark, versionSwitched{UUID: uuidA, GTID: "0-1-9", Seq: 22})
	done := &wire.Applied{Stream: uuidA, Seq: 595, GTID: "0-1-9"}
	if err := a.adoptStream(done, filepath.Join(dir, "a.applied.json")); err != nil {
		t.Fatal(err)
	}
	if done.Seq != 22 || done.GTID != "0-1-9" {
		t.Fatalf("back to the switch: %+v", done)
	}
	done.Seq = 23
	a.adoptStream(done, filepath.Join(dir, "a.applied.json"))
	if done.Seq != 23 {
		t.Fatal("a position of the path kept", done.Seq)
	}
}

// A column store gains nothing from rows written in key order: its parts take no turn, every
// writer at once; a row store keeps one writer per table in order.
func TestKeyOrderedLoad(t *testing.T) {
	for engine, ordered := range map[string]bool{"": true, "InnoDB": true, "RocksDB": true, "Aria": true, "S3": true, "DuckDB": false, "Columnstore": false} {
		if keyOrderedLoad(engine) != ordered {
			t.Errorf("%q: key ordered %v expected", engine, ordered)
		}
	}
	a := &applier{}
	last := map[string]chan struct{}{}
	w1 := &initWrite{unordered: true, groups: map[string]*partRows{"p1": {}}, targets: map[string]string{"p1": "t_p1_u"}}
	w2 := &initWrite{unordered: true, groups: map[string]*partRows{"p1": {}}, targets: map[string]string{"p1": "t_p1_u"}}
	a.orderTurns(w1, last)
	a.orderTurns(w2, last)
	if w2.after != nil || w2.turn != nil {
		t.Fatal("a column store's part waits for no turn")
	}
}

// A reload request marks its indexes rebuilding (a version expected beside the live stream); when
// the capture builds them in place instead (a fresh feed, a destination without versions), they
// leave Rebuilding first, so the reader applies their live-stream parts: left marked, every part
// was taken for a superseded init and skipped, the table left empty (08/12).
func TestInitsInPlaceClearRebuilding(t *testing.T) {
	dir := t.TempDir()
	c := &capture{statePath: filepath.Join(dir, "p.state.json"), state: wire.State{Rebuilding: []string{"sales|dwh.sales", "other|dwh.o"}}}
	c.noteBesides()
	if !c.versionBuiltBeside("sales@aaaa|dwh.sales") {
		t.Fatal("marked rebuilding: superseded")
	}
	if err := c.initsInPlace([]*initJob{{key: "sales@bbbb|dwh.sales"}}); err != nil {
		t.Fatal(err)
	}
	if c.versionBuiltBeside("sales@bbbb|dwh.sales") || !c.versionBuiltBeside("other@1|dwh.o") {
		t.Fatalf("in place: its parts applied, the other index kept: %v", c.state.Rebuilding)
	}
	st, err := wire.ReadState(c.statePath)
	if err != nil || len(st.Rebuilding) != 1 || st.Rebuilding[0] != "other|dwh.o" {
		t.Fatalf("saved %+v %v", st.Rebuilding, err)
	}
}
