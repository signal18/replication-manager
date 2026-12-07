// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/cluster/replplugin/wire"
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

// The RT tables' rt_mem_limit follows the app's memory: one table 1/32 of it, several a quarter
// of it over them, between 128 MB and 2 GB; a set value wins; unknown memory keeps Manticore's
// default (no option).
func TestManticoreRTMemLimit(t *testing.T) {
	for _, tc := range []struct{ mem, shards, set, want int }{{0, 1, 0, 0}, {1024, 1, 0, 128}, {49152, 1, 0, 1536}, {262144, 1, 0, 2048},
		{16384, 16, 0, 256}, {16384, 64, 0, 128}, {262144, 16, 0, 2048}, {16384, 16, 1024, 1024}, {0, 16, 512, 512}} {
		if got := manticoreRTMemLimitMB(tc.mem, tc.shards, tc.set); got != tc.want {
			t.Errorf("%d MB, %d tables, set %d: %d, want %d", tc.mem, tc.shards, tc.set, got, tc.want)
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
	m.setLayout("sales", 1)
	m.SetCollisionReport(func(c []string) { reported = append(reported, c...) })
	cols := []manticoreColumn{{name: "k", typ: "bigint"}, {name: "v", typ: "string attribute indexed"}}

	m.setFresh("sales", true)
	conn, mock := manticoreMockConn(t)
	// no SELECT id ... lookup: the REPLACE only
	mock.ExpectExec(regexp.QuoteMeta("REPLACE INTO sales (id,k,v) VALUES (11,1,'a'),(12,2,'b')")).WillReturnResult(sqlmock.NewResult(0, 2))
	if q, err := m.replace(ctx, conn, "sales", 1, cols, []int{0}, [][][]byte{{[]byte("1"), []byte("a"), []byte("11")}, {[]byte("2"), []byte("b"), []byte("12")}}); err != nil {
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

// A table made for an init (one real-time table) holds its merges (optimize_cutoff very high)
// until InitFinished; what was there is dropped first.
func TestManticoreMakeTableHoldsMerges(t *testing.T) {
	m := &Manticore{}
	m.Configure(wire.Config{ManticoreShards: 1})
	conn, mock := manticoreMockConn(t)
	mock.ExpectQuery(regexp.QuoteMeta("SHOW TABLES LIKE 'sales_s%'")).WillReturnRows(sqlmock.NewRows([]string{"Table", "Type"}))
	mock.ExpectExec(regexp.QuoteMeta("DROP TABLE IF EXISTS sales")).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta("CREATE TABLE sales (k bigint) engine='columnar'")).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta("ALTER TABLE sales optimize_cutoff='100000'")).WillReturnResult(sqlmock.NewResult(0, 0))
	e := wire.SchemaElement{Mode: wire.IndexModeIndex, Table: "sales", Columns: []wire.Column{{Name: "k", Type: "bigint"}, {Name: wire.DocIDColumn, Type: "bigint unsigned"}}}
	if err := m.MakeTable(context.Background(), conn, e); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// By default an index's table is several real-time tables (the threads) under a distributed
// table of its name: the previous layout dropped (a single table, or other shards), each shard
// made with its share of the app's memory and its merges held, then the distributed table.
func TestManticoreMakeTableSharded(t *testing.T) {
	m := &Manticore{}
	m.Configure(wire.Config{Threads: 3, TargetMemoryMB: 16384})
	conn, mock := manticoreMockConn(t)
	// a previous layout of 2 shards
	mock.ExpectQuery(regexp.QuoteMeta("SHOW TABLES LIKE 'sales_s%'")).WillReturnRows(sqlmock.NewRows([]string{"Table", "Type"}).AddRow("sales_s0", "rt").AddRow("sales_s1", "rt").AddRow("sales_summary", "rt"))
	for _, d := range []string{"sales", "sales_s0", "sales_s1"} {
		mock.ExpectExec(regexp.QuoteMeta("DROP TABLE IF EXISTS " + d)).WillReturnResult(sqlmock.NewResult(0, 0))
	}
	for i := 0; i < 3; i++ {
		s := fmt.Sprintf("sales_s%d", i)
		mock.ExpectExec(regexp.QuoteMeta("CREATE TABLE " + s + " (k bigint) engine='columnar' rt_mem_limit='1365M'")).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectExec(regexp.QuoteMeta("ALTER TABLE " + s + " optimize_cutoff='100000'")).WillReturnResult(sqlmock.NewResult(0, 0))
	}
	mock.ExpectExec(regexp.QuoteMeta("CREATE TABLE sales type='distributed' local='sales_s0' local='sales_s1' local='sales_s2'")).WillReturnResult(sqlmock.NewResult(0, 0))
	e := wire.SchemaElement{Mode: wire.IndexModeIndex, Table: "sales", Columns: []wire.Column{{Name: "k", Type: "bigint"}, {Name: wire.DocIDColumn, Type: "bigint unsigned"}}}
	if err := m.MakeTable(context.Background(), conn, e); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	if n, _ := m.layoutOf(context.Background(), conn, "sales"); n != 3 {
		t.Fatalf("layout %d", n)
	}
}

// Under a sharded layout, each row goes to its document id's table (id % n), one REPLACE per
// table; a key's deletes reach every table; the init's end gives each table its merges back and
// counts through the distributed table.
func TestManticoreShardedWrites(t *testing.T) {
	ctx := context.Background()
	m := &Manticore{cols: map[string][]manticoreColumn{"sales": {{name: "k", typ: "bigint"}, {name: "v", typ: "string attribute indexed"}}}}
	m.setLayout("sales", 2)
	m.setFresh("sales", true)
	conn, mock := manticoreMockConn(t)
	mock.ExpectExec(regexp.QuoteMeta("REPLACE INTO sales_s0 (id,k,v) VALUES (12,2,'b'),(14,4,'d')")).WillReturnResult(sqlmock.NewResult(0, 2))
	mock.ExpectExec(regexp.QuoteMeta("REPLACE INTO sales_s1 (id,k,v) VALUES (11,1,'a')")).WillReturnResult(sqlmock.NewResult(0, 1))
	tf := wire.TableFiles{Table: "sales", KeyColumns: []string{"k"}, Inserts: "i"}
	if q, err := m.Apply(ctx, conn, "", "sales", tf, map[string][]byte{"i": []byte("1\ta\t11\n2\tb\t12\n4\td\t14\n")}, "", nil); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	m.setFresh("sales", false)
	conn2, mock2 := manticoreMockConn(t)
	mock2.ExpectQuery(regexp.QuoteMeta("SELECT id FROM sales LIMIT 1")).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(11))
	mock2.ExpectExec(regexp.QuoteMeta("DELETE FROM sales_s0 WHERE k IN (1)")).WillReturnResult(sqlmock.NewResult(0, 0))
	mock2.ExpectExec(regexp.QuoteMeta("DELETE FROM sales_s1 WHERE k IN (1)")).WillReturnResult(sqlmock.NewResult(0, 1))
	if q, err := m.Apply(ctx, conn2, "", "sales", wire.TableFiles{Table: "sales", KeyColumns: []string{"k"}, Deletes: "d"}, map[string][]byte{"d": []byte("1\n")}, "", nil); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	if err := mock2.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	m.setFresh("sales", true)
	conn3, mock3 := manticoreMockConn(t)
	for _, s := range []string{"sales_s0", "sales_s1"} {
		mock3.ExpectExec(regexp.QuoteMeta("ALTER TABLE " + s + " optimize_cutoff='32'")).WillReturnResult(sqlmock.NewResult(0, 0))
		mock3.ExpectExec(regexp.QuoteMeta("OPTIMIZE TABLE " + s + " OPTION cutoff=32")).WillReturnResult(sqlmock.NewResult(0, 0))
	}
	mock3.ExpectQuery(regexp.QuoteMeta("SELECT COUNT(*) FROM sales")).WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(3))
	if err := m.InitFinished(ctx, conn3, "sales", 3, true); err != nil {
		t.Fatal(err)
	}
	if err := mock3.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	if manticoreShardOf(14, 2) != 0 || manticoreShardOf(11, 2) != 1 {
		t.Fatal("routing")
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
	m.setLayout("sales", 1)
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
	mock2.ExpectQuery(regexp.QuoteMeta("SELECT id FROM sales LIMIT 1")).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(11))
	mock2.ExpectExec(regexp.QuoteMeta("DELETE FROM sales WHERE k IN (1)")).WillReturnResult(sqlmock.NewResult(0, 1))
	if q, err := m.Apply(ctx, conn2, "", "sales", wire.TableFiles{Table: "sales", KeyColumns: []string{"k"}, Deletes: "d"}, map[string][]byte{"d": []byte("1\n")}, "", nil); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	if err := mock2.ExpectationsWereMet(); err != nil {
		t.Fatalf("a checkpoint's deleted keys after the init: %v", err)
	}
}
