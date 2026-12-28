// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package pgdest

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/plugins/replication/cdc"
	"github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/utils/dbhelper"
)

// TestPostgreSQLDestinationOnARealServer runs the destination's statements on a real PostgreSQL
// (REPMAN_TEST_POSTGRES_DSN, a postgres:// URL; skipped without it): the table made from MariaDB
// types, partitioned by a fixed-width range, partitions added, a checkpoint applied twice (its keys
// deleted, its rows copied) in a transaction with its position, a delete by source key, the
// partitions dropped, the CDC tables dropped by prefix.
func TestPostgreSQLDestinationOnARealServer(t *testing.T) {
	dsn := os.Getenv("REPMAN_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("REPMAN_TEST_POSTGRES_DSN not set")
	}
	ctx := context.Background()
	db, err := sqlx.Open(cdc.PostgresDriver, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	conn, err := db.Connx(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var d PostgreSQL
	for _, q := range append(d.Session(), "DROP SCHEMA IF EXISTS itest CASCADE", "DROP SCHEMA IF EXISTS "+wire.CDCSchema+" CASCADE") {
		if _, err := conn.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	cols := []dbhelper.ColumnDef{
		{Name: "w_id", Type: "SMALLINT"}, {Name: "o_id", Type: "INT(11)"}, {Name: "i_id", Type: "INT(11)"},
		{Name: "amount", Type: "DECIMAL(6,2)", Nullable: true}, {Name: "entry", Type: "DATETIME", Nullable: true},
		{Name: "name", Type: "VARCHAR(24)", Nullable: true}, {Name: "payload", Type: "BLOB", Nullable: true},
		{Name: "flag", Type: "TINYINT(1)", Nullable: true}, {Name: "doc", Type: "JSON", Nullable: true},
	}
	if q, err := dbhelper.CreateTableFromColumnsIndexed(ctx, conn, "itest", "sales", cols, []string{"w_id", "o_id"}, [][]string{{"i_id"}}); err != nil {
		t.Fatalf("create: %v (%s)", err, q)
	}
	if dt, _, err := dbhelper.GetColumnDataType(ctx, conn, "itest", "sales", "w_id"); err != nil || dt != "smallint" {
		t.Fatalf("data type %q %v", dt, err)
	}
	if q, err := dbhelper.PartitionTableByRange(ctx, conn, "itest", "sales", "w_id", false, []dbhelper.RangePartition{{Name: "p00000000000000", LessThan: "25"}, {Name: "p00000000000025", LessThan: "50"}}); err != nil {
		t.Fatalf("partition: %v (%s)", err, q)
	}
	if q, err := dbhelper.AddRangePartitions(ctx, conn, "itest", "sales", false, []dbhelper.RangePartition{{Name: "p00000000000050", LessThan: "75"}}); err != nil {
		t.Fatalf("add partition: %v (%s)", err, q)
	}
	names, _, err := dbhelper.GetPartitionNames(ctx, conn, "itest", "sales")
	if err != nil || strings.Join(names, ",") != "p00000000000000,p00000000000025,p00000000000050" {
		t.Fatalf("partitions %v %v", names, err)
	}
	if _, err := (PostgreSQL{}).Position(ctx, conn, "itest"); err != nil {
		t.Fatalf("position table: %v", err)
	}
	var rows []byte
	for _, r := range [][]interface{}{
		{"1", "1", "10", "1.50", "2026-12-02 10:00:00", "a\tb", []byte{0, 1, 2}, "1", `{"k": 1}`},
		{"30", "2", "11", nil, nil, nil, nil, nil, nil},
		{"60", "3", "10", "3.25", "2026-12-02 11:00:00", "c", []byte{}, "0", "[]"},
	} {
		rows = append(wire.EncodeTSV(rows, r), '\n')
	}
	keys := []byte("1\t1\n30\t2\n60\t3\n")
	tf := wire.TableFiles{Schema: "itest", Table: "sales", KeyColumns: []string{"w_id", "o_id"}, Deletes: "d", Inserts: "i"}
	files := map[string][]byte{"d": keys, "i": rows}
	for round := 0; round < 2; round++ { // applied twice: the same table
		if _, err := conn.ExecContext(ctx, "START TRANSACTION"); err != nil {
			t.Fatal(err)
		}
		if q, err := d.Apply(ctx, conn, "itest", "sales", tf, files, "x", nil); err != nil {
			t.Fatalf("apply %d: %v (%s)", round, err, q)
		}
		if err := d.SavePosition(ctx, conn, "itest", wire.Applied{Seq: int64(7 + round), GTID: "0-1-9"}); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	var text string
	if err := conn.QueryRowContext(ctx, "SELECT count(*), string_agg(concat_ws('|', w_id, o_id, amount, entry, name, encode(payload, 'hex'), flag, doc), ';' ORDER BY w_id) FROM itest.sales").Scan(&n, &text); err != nil || n != 3 {
		t.Fatalf("rows %d %v", n, err)
	}
	if want := "1|1|1.50|2026-12-02 10:00:00|a\tb|000102|1|{\"k\": 1};30|2;60|3|3.25|2026-12-02 11:00:00|c||0|[]"; text != want {
		t.Fatalf("rows\n%q\nwant\n%q", text, want)
	}
	if pos, err := d.Position(ctx, conn, "itest"); err != nil || pos.Seq != 8 {
		t.Fatalf("position %+v %v", pos, err)
	}
	// a delete by source key: the rows of item 10
	if q, err := PostgresDeleteKeys(ctx, conn, "itest", "sales", []string{"i_id"}, []byte("10\n")); err != nil {
		t.Fatalf("delete by source key: %v (%s)", err, q)
	}
	if err := conn.QueryRowContext(ctx, "SELECT count(*) FROM itest.sales").Scan(&n); err != nil || n != 1 {
		t.Fatalf("after the source-key delete: %d %v", n, err)
	}
	// a zero date is refused with its column, nothing written
	bad := append(wire.EncodeTSV(nil, []interface{}{"2", "9", "1", nil, "0000-00-00 00:00:00", nil, nil, nil, nil}), '\n')
	if _, err := d.Apply(ctx, conn, "itest", "sales", wire.TableFiles{Inserts: "i"}, map[string][]byte{"i": bad}, "x", nil); err == nil || !strings.Contains(err.Error(), "entry") {
		t.Fatalf("zero date: %v", err)
	}
	if q, err := dbhelper.DropPartitions(ctx, conn, "itest", "sales", []string{"p00000000000000"}); err != nil {
		t.Fatalf("drop partition: %v (%s)", err, q)
	}
	if ran, err := dbhelper.DropTablesWithPrefix(ctx, db, nil, wire.CDCSchema, "cdc_"); err != nil || len(ran) != 1 {
		t.Fatalf("drop by prefix %v %v", ran, err)
	}
	conn.ExecContext(ctx, "DROP SCHEMA IF EXISTS itest CASCADE")
}
