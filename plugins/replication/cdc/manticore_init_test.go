// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"context"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/utils/dbhelper"
)

func manticoreMockConn(t *testing.T) (*sqlx.Conn, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	conn, err := sqlx.NewDb(db, "mysql").Connx(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return conn, mock
}

// The RT tables' rt_mem_limit follows the app's memory: one table 1/32 of it, one per partition a
// quarter of it over the partitions, between 128 MB and 2 GB; a set value wins; unknown memory
// keeps Manticore's default (no option).
func TestManticoreRTMemLimit(t *testing.T) {
	for _, tc := range []struct {
		mem, n, threads int
		partitioned     bool
		set, want       int
	}{{0, 1, 16, false, 0, 0}, {1024, 1, 16, false, 0, 128}, {49152, 1, 16, false, 0, 1536}, {262144, 1, 16, false, 0, 2048},
		{16384, 29, 16, true, 0, 128}, {65536, 29, 16, true, 0, 282}, {16384, 2, 16, true, 0, 128}, {65536, 2, 16, true, 0, 512},
		{16384, 25, 16, true, 1024, 1024}, {0, 25, 16, true, 512, 512}} {
		if got := manticoreRTMemLimitMB(tc.mem, tc.n, tc.threads, tc.partitioned, tc.set); got != tc.want {
			t.Errorf("%+v: %d", tc, got)
		}
	}
	if got := withRTMemLimit("CREATE TABLE t (a bigint) engine='columnar'", 1536); !strings.HasSuffix(got, " rt_mem_limit='1536M'") {
		t.Errorf("DDL %s", got)
	}
	if got := withRTMemLimit("CREATE TABLE t (a bigint)", 0); got != "CREATE TABLE t (a bigint)" {
		t.Errorf("no memory: %s", got)
	}
}

// An init into the table the process made writes without the id lookup; its end checks one
// document per row: equal passes and the lookups come back, fewer is a collision, an error and a
// report, never silent.
func TestManticoreInitWithoutLookupChecksTheCount(t *testing.T) {
	ctx := context.Background()
	var reported []string
	m := &Manticore{}
	m.setLayout("sales", &manticoreLayout{kind: "rt"})
	m.SetCollisionReport(func(c []string) { reported = append(reported, c...) })
	cols := []manticoreColumn{{name: "k", typ: "bigint"}, {name: "v", typ: "string attribute indexed"}}

	m.setFresh("sales", true)
	conn, mock := manticoreMockConn(t)
	// no SELECT id ... lookup: the REPLACE only
	mock.ExpectExec(regexp.QuoteMeta("REPLACE INTO sales (id,k,v) VALUES (11,1,'a'),(12,2,'b')")).WillReturnResult(sqlmock.NewResult(0, 2))
	if q, err := m.replace(ctx, conn, "sales", &manticoreLayout{kind: "rt"}, cols, []int{0}, [][][]byte{{[]byte("1"), []byte("a"), []byte("11")}, {[]byte("2"), []byte("b"), []byte("12")}}); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	mock.ExpectExec(regexp.QuoteMeta("ALTER TABLE sales optimize_cutoff='32'")).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta("OPTIMIZE TABLE sales OPTION cutoff=32")).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COUNT(*) FROM sales")).WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(2))
	if err := m.InitFinished(ctx, conn, "sales", 2, true); err != nil || len(reported) != 0 {
		t.Fatalf("an init that holds its rows: %v %v", err, reported)
	}
	if m.isFresh("sales") {
		t.Fatal("the lookups must come back after the init")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}

	m.setFresh("sales", true)
	conn2, mock2 := manticoreMockConn(t)
	mock2.ExpectExec("ALTER TABLE sales").WillReturnResult(sqlmock.NewResult(0, 0))
	mock2.ExpectExec("OPTIMIZE TABLE sales").WillReturnResult(sqlmock.NewResult(0, 0))
	mock2.ExpectQuery(regexp.QuoteMeta("SELECT COUNT(*) FROM sales")).WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(9))
	err := m.InitFinished(ctx, conn2, "sales", 10, true)
	if err == nil || !strings.Contains(err.Error(), "collision") || len(reported) != 1 {
		t.Fatalf("a collision during an init must fail and be reported: %v %v", err, reported)
	}

	// a process restarted during the init cannot tell its rows: no check here
	m.setFresh("sales", true)
	conn3, mock3 := manticoreMockConn(t)
	mock3.ExpectExec("ALTER TABLE sales").WillReturnResult(sqlmock.NewResult(0, 0))
	mock3.ExpectExec("OPTIMIZE TABLE sales").WillReturnResult(sqlmock.NewResult(0, 0))
	if err := m.InitFinished(ctx, conn3, "sales", 0, false); err != nil {
		t.Fatalf("unknown rows: %v", err)
	}
	if err := mock3.ExpectationsWereMet(); err != nil {
		t.Fatalf("the merges are given back even when the rows are unknown: %v", err)
	}
}

func noRows() *sqlmock.Rows { return sqlmock.NewRows([]string{"Table", "Type"}) }

// A version of a partitioned index (25 warehouses each) is its own distributed table over its
// own real-time tables, beside the live index: its init drops only its own leftovers, makes
// nothing until its rows come; each partition's table is made with its first rows (merges held),
// the version's distributed table defined over them in one statement (CREATE, then ALTER as
// partitions come), each table's RAM chunk its share; each row goes to its partition's table;
// the init's end gives the merges back and counts through the distributed table.
func TestManticoreVersionPerPartition(t *testing.T) {
	ctx := context.Background()
	m := &Manticore{}
	m.Configure(wire.Config{TargetMemoryMB: 16384})
	v := "sales_0123456789abcdef0123456789abcdef"
	e := wire.SchemaElement{Mode: wire.IndexModeIndex, Table: v, PartitionColumn: "w", PartitionPeriod: "25",
		Columns: []wire.Column{{Name: "w", Type: "int"}, {Name: "v", Type: "varchar(10)"}, {Name: wire.DocIDColumn, Type: "bigint unsigned"}}}
	conn, mock := manticoreMockConn(t)
	// the live index (distributed over its tables) is never touched; a leftover of this version is
	mock.ExpectQuery(regexp.QuoteMeta("SHOW TABLES LIKE '%'")).WillReturnRows(noRows().
		AddRow("sales", "distributed").AddRow("sales_p00000000000000_vabc", "rt").AddRow(v+"_p00000000000025", "rt"))
	mock.ExpectQuery(regexp.QuoteMeta("DESC sales")).WillReturnRows(sqlmock.NewRows([]string{"Agent", "Type"}).AddRow("sales_p00000000000000_vabc", "local"))
	mock.ExpectExec(regexp.QuoteMeta("DROP TABLE IF EXISTS " + v + "_p00000000000025")).WillReturnResult(sqlmock.NewResult(0, 0))
	if err := m.MakeTable(ctx, conn, e); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("made: %v", err)
	}

	conn2, mock2 := manticoreMockConn(t)
	for _, p := range []string{v + "_p00000000000000", v + "_p00000000000025"} {
		mock2.ExpectExec(regexp.QuoteMeta("CREATE TABLE IF NOT EXISTS " + p + " (w bigint, v string attribute indexed) engine='columnar' rt_mem_limit='1024M'")).WillReturnResult(sqlmock.NewResult(0, 0))
		mock2.ExpectExec(regexp.QuoteMeta("ALTER TABLE " + p + " optimize_cutoff='100000'")).WillReturnResult(sqlmock.NewResult(0, 0))
	}
	mock2.ExpectExec(regexp.QuoteMeta("CREATE TABLE " + v + " type='distributed' local='" + v + "_p00000000000000' local='" + v + "_p00000000000025'")).WillReturnResult(sqlmock.NewResult(0, 0))
	for _, p := range []string{v + "_p00000000000000", v + "_p00000000000025"} {
		mock2.ExpectExec(regexp.QuoteMeta("ALTER TABLE " + p + " rt_mem_limit='1024M'")).WillReturnResult(sqlmock.NewResult(0, 0))
	}
	mock2.ExpectExec(regexp.QuoteMeta("REPLACE INTO " + v + "_p00000000000000 (id,w,v) VALUES (11,1,'a'),(13,2,'c')")).WillReturnResult(sqlmock.NewResult(0, 2))
	mock2.ExpectExec(regexp.QuoteMeta("REPLACE INTO " + v + "_p00000000000025 (id,w,v) VALUES (12,30,'b')")).WillReturnResult(sqlmock.NewResult(0, 1))
	tf := wire.TableFiles{Table: v, KeyColumns: []string{"w"}, Inserts: "i"}
	if q, err := m.Apply(ctx, conn2, "", v, tf, map[string][]byte{"i": []byte("1\ta\t11\n30\tb\t12\n2\tc\t13\n")}, "", nil); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	if err := mock2.ExpectationsWereMet(); err != nil {
		t.Fatalf("written: %v", err)
	}

	// a new partition later: its table, then the distributed table redefined in one ALTER
	conn3, mock3 := manticoreMockConn(t)
	p50 := v + "_p00000000000050"
	mock3.ExpectExec(regexp.QuoteMeta("CREATE TABLE IF NOT EXISTS " + p50)).WillReturnResult(sqlmock.NewResult(0, 0))
	mock3.ExpectExec(regexp.QuoteMeta("ALTER TABLE " + p50 + " optimize_cutoff='100000'")).WillReturnResult(sqlmock.NewResult(0, 0))
	mock3.ExpectExec(regexp.QuoteMeta("ALTER TABLE " + v + " local='" + v + "_p00000000000000' local='" + v + "_p00000000000025' local='" + p50 + "'")).WillReturnResult(sqlmock.NewResult(0, 0))
	mock3.ExpectExec("ALTER TABLE .* rt_mem_limit").WillReturnResult(sqlmock.NewResult(0, 0))
	mock3.ExpectExec("ALTER TABLE .* rt_mem_limit").WillReturnResult(sqlmock.NewResult(0, 0))
	mock3.ExpectExec("ALTER TABLE .* rt_mem_limit").WillReturnResult(sqlmock.NewResult(0, 0))
	mock3.ExpectExec(regexp.QuoteMeta("REPLACE INTO " + p50)).WillReturnResult(sqlmock.NewResult(0, 1))
	if q, err := m.Apply(ctx, conn3, "", v, tf, map[string][]byte{"i": []byte("60\td\t14\n")}, "", nil); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	if err := mock3.ExpectationsWereMet(); err != nil {
		t.Fatalf("new partition: %v", err)
	}

	conn4, mock4 := manticoreMockConn(t)
	for _, p := range []string{v + "_p00000000000000", v + "_p00000000000025", p50} {
		mock4.ExpectExec(regexp.QuoteMeta("ALTER TABLE " + p + " optimize_cutoff='32'")).WillReturnResult(sqlmock.NewResult(0, 0))
		mock4.ExpectExec(regexp.QuoteMeta("OPTIMIZE TABLE " + p + " OPTION cutoff=32")).WillReturnResult(sqlmock.NewResult(0, 0))
	}
	mock4.ExpectQuery(regexp.QuoteMeta("SELECT COUNT(*) FROM " + v)).WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(4))
	if err := m.InitFinished(ctx, conn4, v, 4, true); err != nil {
		t.Fatal(err)
	}
	if err := mock4.ExpectationsWereMet(); err != nil {
		t.Fatalf("finished: %v", err)
	}

	// the live index after a restart: its layout read back (DESC), a key's deletes on each table
	m2 := &Manticore{}
	m2.Configure(wire.Config{Indexes: []wire.Index{{Name: "i", Table: "sales", PartitionColumn: "w", PartitionPeriod: "25"}}})
	m2.cols = map[string][]manticoreColumn{"sales": {{name: "w", typ: "bigint"}, {name: "v", typ: "string"}}}
	conn5, mock5 := manticoreMockConn(t)
	mock5.ExpectQuery(regexp.QuoteMeta("SHOW TABLES LIKE 'sales%'")).WillReturnRows(noRows().AddRow("sales", "distributed").AddRow("sales_p00000000000000_vabc", "rt"))
	mock5.ExpectQuery(regexp.QuoteMeta("DESC sales")).WillReturnRows(sqlmock.NewRows([]string{"Agent", "Type"}).
		AddRow("sales_0123456789abcdef0123456789abcdef_p00000000000025", "local").AddRow("sales_p00000000000000_vabc", "local"))
	for _, pt := range []string{"sales_0123456789abcdef0123456789abcdef_p00000000000025", "sales_p00000000000000_vabc"} {
		mock5.ExpectQuery(regexp.QuoteMeta("SHOW CREATE TABLE " + pt)).WillReturnRows(sqlmock.NewRows([]string{"Table", "Create Table"}).AddRow(pt, "CREATE TABLE "+pt+" (w bigint) rt_mem_limit='134217728'"))
	}
	mock5.ExpectQuery(regexp.QuoteMeta("SELECT id FROM sales LIMIT 1")).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(11))
	mock5.ExpectExec(regexp.QuoteMeta("DELETE FROM sales_0123456789abcdef0123456789abcdef_p00000000000025 WHERE w IN (1)")).WillReturnResult(sqlmock.NewResult(0, 0))
	mock5.ExpectExec(regexp.QuoteMeta("DELETE FROM sales_p00000000000000_vabc WHERE w IN (1)")).WillReturnResult(sqlmock.NewResult(0, 1))
	if q, err := m2.Apply(ctx, conn5, "", "sales", wire.TableFiles{Table: "sales", KeyColumns: []string{"w"}, Deletes: "d"}, map[string][]byte{"d": []byte("1\n")}, "", nil); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	if err := mock5.ExpectationsWereMet(); err != nil {
		t.Fatalf("live: %v", err)
	}
	l, _ := m2.layoutOf(ctx, conn5, "sales")
	if l.locals["p00000000000000"] != "sales_p00000000000000_vabc" || l.locals["p00000000000025"] == "" {
		t.Fatalf("layout %v", l.locals)
	}
}

// The switch (RenameTables, the core's: the front to <t>_<old>, the version to the front): the
// front redefined over the version's tables in one ALTER (never missing, never empty), the old
// tables kept under <t>_<old>, the version's distributed name dropped; DropTable of <t>_<old>
// drops its tables, never one the front lists.
func TestManticoreSwitchAndDrop(t *testing.T) {
	ctx := context.Background()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	m := &Manticore{db: sqlx.NewDb(db, "mysql")}
	old, v := "sales_11111111111111111111111111111111", "sales_0123456789abcdef0123456789abcdef"
	mock.ExpectQuery(regexp.QuoteMeta("SHOW TABLES LIKE '%'")).WillReturnRows(noRows().AddRow("sales", "distributed").AddRow(v, "distributed").AddRow("sales_p0_va", "rt").AddRow(v+"_p0", "rt"))
	mock.ExpectQuery(regexp.QuoteMeta("DESC sales")).WillReturnRows(sqlmock.NewRows([]string{"Agent", "Type"}).AddRow("sales_p0_va", "local"))
	mock.ExpectQuery(regexp.QuoteMeta("DESC " + v)).WillReturnRows(sqlmock.NewRows([]string{"Agent", "Type"}).AddRow(v+"_p0", "local"))
	mock.ExpectExec(regexp.QuoteMeta("CREATE TABLE " + old + " type='distributed' local='sales_p0_va'")).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta("ALTER TABLE sales local='" + v + "_p0'")).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta("DROP TABLE IF EXISTS " + v)).WillReturnResult(sqlmock.NewResult(0, 0))
	if q, err := m.RenameTables(ctx, "dwh", []dbhelper.TableRename{{From: "sales", To: old}, {From: v, To: "sales"}}); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("switch: %v", err)
	}
	// the version switched out dropped later: its distributed table and its own tables only
	mock.ExpectQuery(regexp.QuoteMeta("SHOW TABLES LIKE '%'")).WillReturnRows(noRows().AddRow("sales", "distributed").AddRow(old, "distributed").AddRow("sales_p0_va", "rt").AddRow(v+"_p0", "rt"))
	mock.ExpectQuery("DESC ").WillReturnRows(sqlmock.NewRows([]string{"Agent", "Type"}).AddRow(v+"_p0", "local"))
	mock.ExpectQuery("DESC ").WillReturnRows(sqlmock.NewRows([]string{"Agent", "Type"}).AddRow("sales_p0_va", "local"))
	mock.ExpectExec("DROP TABLE IF EXISTS ").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("DROP TABLE IF EXISTS ").WillReturnResult(sqlmock.NewResult(0, 0))
	q, err := m.DropTable(ctx, "dwh", old)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	if !strings.Contains(q, "DROP TABLE IF EXISTS "+old) || !strings.Contains(q, "DROP TABLE IF EXISTS sales_p0_va") || strings.Contains(q, v+"_p0") {
		t.Fatalf("dropped: %s", q)
	}
	// a front from before the versions (a plain real-time table): replaced by the version's
	mock.ExpectQuery(regexp.QuoteMeta("SHOW TABLES LIKE '%'")).WillReturnRows(noRows().AddRow("sales", "rt").AddRow(v, "distributed").AddRow(v+"_p0", "rt"))
	mock.ExpectQuery(regexp.QuoteMeta("DESC " + v)).WillReturnRows(sqlmock.NewRows([]string{"Agent", "Type"}).AddRow(v+"_p0", "local"))
	mock.ExpectExec(regexp.QuoteMeta("DROP TABLE IF EXISTS sales")).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta("CREATE TABLE sales type='distributed' local='" + v + "_p0'")).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta("DROP TABLE IF EXISTS " + v)).WillReturnResult(sqlmock.NewResult(0, 0))
	if q, err := m.RenameTables(ctx, "dwh", []dbhelper.TableRename{{From: "sales", To: old}, {From: v, To: "sales"}}); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("from a plain table: %v", err)
	}
	if manticorePartOf("sales", "sales_0123456789abcdef0123456789abcdef_p00000000000025") != "p00000000000025" || manticorePartOf("sales", "sales_p00000000000000_vk3j2") != "p00000000000000" || manticorePartOf("sales", "sales_all") != "all" {
		t.Fatal("partition of a table")
	}
}

// Off (ManticoreSingleTable) or without a partitioning, the index is one real-time table "all"
// under its distributed table.
func TestManticoreSingleTable(t *testing.T) {
	ctx := context.Background()
	m := &Manticore{}
	m.Configure(wire.Config{ManticoreSingleTable: true})
	e := wire.SchemaElement{Mode: wire.IndexModeIndex, Table: "sales", PartitionColumn: "w", PartitionPeriod: "25", Columns: []wire.Column{{Name: "w", Type: "int"}, {Name: wire.DocIDColumn, Type: "bigint unsigned"}}}
	conn, mock := manticoreMockConn(t)
	mock.ExpectQuery(regexp.QuoteMeta("SHOW TABLES LIKE '%'")).WillReturnRows(noRows())
	if err := m.MakeTable(ctx, conn, e); err != nil {
		t.Fatal(err)
	}
	mock.ExpectExec(regexp.QuoteMeta("CREATE TABLE IF NOT EXISTS sales_all_v")).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("ALTER TABLE sales_all_v.* optimize_cutoff='100000'").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("CREATE TABLE sales type='distributed' local='sales_all_v").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("REPLACE INTO sales_all_v").WillReturnResult(sqlmock.NewResult(0, 2))
	if q, err := m.Apply(ctx, conn, "", "sales", wire.TableFiles{Table: "sales", KeyColumns: []string{"w"}, Inserts: "i"}, map[string][]byte{"i": []byte("1\t11\n30\t12\n")}, "", nil); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A DECIMAL is written exact, as an integer of value * 10^scale (Manticore's float is 32 bits):
// to the cent, whatever the sign or the digits given.
func TestManticoreDecimalExact(t *testing.T) {
	for in, want := range map[string]string{"12.34": "1234", "12.3": "1230", "-0.05": "-5", "0.00": "0", "7": "700", "9999.99": "999999", "": "0"} {
		if got := manticoreScaled([]byte(in), 2); got != want {
			t.Errorf("%q: %s, want %s", in, got, want)
		}
	}
	if got := manticoreScaled(nil, 2); got != "0" {
		t.Errorf("NULL: %s", got)
	}
	if sc, ok := manticoreScale("decimal(6,2)"); !ok || sc != 2 {
		t.Errorf("decimal(6,2): %d %v", sc, ok)
	}
	if _, ok := manticoreScale("double"); ok {
		t.Error("a double is not a decimal")
	}
	if manticoreType("decimal(6,2)") != "bigint" || manticoreType("double") != "float" {
		t.Error("types")
	}
	c := manticoreColumn{name: "ol_amount", typ: "bigint", scale: 2}
	if got := manticoreColLiteral([]byte("4.07"), c); got != "407" {
		t.Errorf("column literal %s", got)
	}
	// 1,000,000 amounts of 0.01: the scaled sum is exact, the 32-bit float one is not
	var f float32
	var n int64
	for i := 0; i < 1000000; i++ {
		f += 0.01
		v, _ := strconv.ParseInt(manticoreScaled([]byte("0.01"), 2), 10, 64)
		n += v
	}
	if n != 1000000 || float64(f) == 10000 {
		t.Fatalf("scaled sum %d (want 1000000), float sum %f", n, f)
	}
}

// During its init (a table this process made), an init part's keys are not deleted: each row is a
// REPLACE by its document id, so a part applied first or again replaces its own rows; after the
// init, a checkpoint's deleted keys are deleted.
func TestManticoreInitPartNoKeyDeletes(t *testing.T) {
	ctx := context.Background()
	m := &Manticore{cols: map[string][]manticoreColumn{"sales": {{name: "k", typ: "bigint"}, {name: "v", typ: "string attribute indexed"}}}}
	m.setLayout("sales", &manticoreLayout{kind: "rt"})
	m.setFresh("sales", true)
	conn, mock := manticoreMockConn(t)
	mock.ExpectQuery(regexp.QuoteMeta("SELECT id FROM sales LIMIT 1")).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(11))
	mock.ExpectExec(regexp.QuoteMeta("REPLACE INTO sales (id,k,v) VALUES (11,1,'a')")).WillReturnResult(sqlmock.NewResult(0, 1))
	tf := wire.TableFiles{Table: "sales", KeyColumns: []string{"k"}, Deletes: "d", Inserts: "i"}
	if q, err := m.Apply(ctx, conn, "", "sales", tf, map[string][]byte{"d": []byte("1\n"), "i": []byte("1\ta\t11\n")}, "", nil); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("an init part's keys deleted on a fresh table: %v", err)
	}
	m.setFresh("sales", false)
	conn2, mock2 := manticoreMockConn(t)
	mock2.ExpectQuery(regexp.QuoteMeta("SHOW CREATE TABLE sales")).WillReturnRows(sqlmock.NewRows([]string{"Table", "Create Table"}).AddRow("sales", "CREATE TABLE sales (k bigint) optimize_cutoff='32'"))
	mock2.ExpectQuery(regexp.QuoteMeta("SELECT id FROM sales LIMIT 1")).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(11))
	mock2.ExpectExec(regexp.QuoteMeta("DELETE FROM sales WHERE k IN (1)")).WillReturnResult(sqlmock.NewResult(0, 1))
	if q, err := m.Apply(ctx, conn2, "", "sales", wire.TableFiles{Table: "sales", KeyColumns: []string{"k"}, Deletes: "d"}, map[string][]byte{"d": []byte("1\n")}, "", nil); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	if err := mock2.ExpectationsWereMet(); err != nil {
		t.Fatalf("a checkpoint's deleted keys after the init: %v", err)
	}
}

// A cut init's settings are given back at the first write outside an init, read from the tables
// (a restart after a crash finds them): held merges back to the cutoff with one OPTIMIZE, a RAM
// chunk above its share lowered; once per process, never for a table in its init.
func TestManticoreRestoresCutInitSettings(t *testing.T) {
	ctx := context.Background()
	m := &Manticore{}
	m.Configure(wire.Config{TargetMemoryMB: 16384, Threads: 16})
	l := &manticoreLayout{kind: "distributed", locals: map[string]string{"p00000000000000": "sales_p00000000000000_va", "p00000000000025": "sales_p00000000000025_va"}}
	conn, mock := manticoreMockConn(t)
	mock.ExpectQuery(regexp.QuoteMeta("SHOW CREATE TABLE sales_p00000000000000_va")).WillReturnRows(sqlmock.NewRows([]string{"Table", "Create Table"}).
		AddRow("sales_p00000000000000_va", "CREATE TABLE sales_p00000000000000_va (w bigint) engine='columnar' rt_mem_limit='2147483648' optimize_cutoff='100000'"))
	mock.ExpectExec(regexp.QuoteMeta("ALTER TABLE sales_p00000000000000_va optimize_cutoff='32'")).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta("OPTIMIZE TABLE sales_p00000000000000_va OPTION cutoff=32")).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta("ALTER TABLE sales_p00000000000000_va rt_mem_limit='128M'")).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery(regexp.QuoteMeta("SHOW CREATE TABLE sales_p00000000000025_va")).WillReturnRows(sqlmock.NewRows([]string{"Table", "Create Table"}).
		AddRow("sales_p00000000000025_va", "CREATE TABLE sales_p00000000000025_va (w bigint) engine='columnar' rt_mem_limit='134217728' optimize_cutoff='32'"))
	if q, err := m.restoreLoadSettings(ctx, conn, "sales", l); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	// once per process; never while the table is in its init
	if q, err := m.restoreLoadSettings(ctx, conn, "sales", l); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	m.setFresh("other", true)
	if q, err := m.restoreLoadSettings(ctx, conn, "other", l); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
