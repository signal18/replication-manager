// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"context"
	"database/sql/driver"
	"regexp"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/utils/dbhelper"
)

const pkSalesSQL = "SELECT s.id, s.customer_id, s.amount, c.name FROM shop.sales s JOIN shop.customers c ON c.id = s.customer_id"

func pkSalesFields() []field {
	return []field{
		{name: "id", schema: "shop", orgTable: "sales", orgName: "id"},
		{name: "customer_id", schema: "shop", orgTable: "sales", orgName: "customer_id"},
		{name: "amount", schema: "shop", orgTable: "sales", orgName: "amount"},
		{name: "name", schema: "shop", orgTable: "customers", orgName: "name"},
	}
}

// salesMeta: sales (the leading table) joined to customers on its foreign key, the source's
// indexes of sales as given, PK-only on.
func salesMeta(t *testing.T, sqlText string, fields []field, salesIndexes []dbhelper.SecondaryIndex) *indexMeta {
	t.Helper()
	savedPK, savedIx := primaryKeyOf, sourceIndexesOf
	t.Cleanup(func() { primaryKeyOf, sourceIndexesOf = savedPK, savedIx })
	primaryKeyOf = func(_ context.Context, _ *sqlx.DB, _, table string) ([]string, error) {
		return map[string][]string{"sales": {"id"}, "customers": {"id"}}[table], nil
	}
	sourceIndexesOf = func(_ context.Context, _ *sqlx.DB, _, table string) ([]dbhelper.SecondaryIndex, error) {
		if table != "sales" {
			t.Fatalf("the indexes of %s read: only the leading table's are needed", table)
		}
		return salesIndexes, nil
	}
	m, err := indexFromFields(context.Background(), nil, wire.Index{Name: "s", SQL: sqlText, Schema: "dn", Table: "s"}, fields)
	if err != nil {
		t.Fatal(err)
	}
	m.planPkOnly(context.Background(), nil, true)
	return m
}

var withFKIndex = []dbhelper.SecondaryIndex{{Name: "PRIMARY", Columns: []string{"id"}}, {Name: "k_cust", Columns: []string{"customer_id", "day"}}}

// Accepted: the key of the index is the fact's, the customer's held by its foreign key; the
// target is made with its primary key only, a customer's keys resolved through sales.customer_id.
func TestPkOnlyPlanAccepted(t *testing.T) {
	m := salesMeta(t, pkSalesSQL, pkSalesFields(), withFKIndex)
	if !m.pkOnly || m.pkOnlyRefused != "" {
		t.Fatalf("refused: %s", m.pkOnlyRefused)
	}
	if strings.Join(m.key, ",") != "id,customer_id" || strings.Join(m.factKey, ",") != "id,customer_id" || strings.Join(m.dimFK[1], ",") != "customer_id" {
		t.Fatalf("key %v factKey %v dimFK %v", m.key, m.factKey, m.dimFK)
	}
	if m.lookups() != nil {
		t.Fatalf("lookups %v: a PK-only target has none", m.lookups())
	}
	// the customer's id returned under its own name: still held by sales.customer_id
	f := append(pkSalesFields(), field{name: "cid", schema: "shop", orgTable: "customers", orgName: "id"})
	m = salesMeta(t, pkSalesSQL+" AND 1=1", f, withFKIndex)
	if !m.pkOnly || strings.Join(m.factKey, ",") != "id,customer_id" {
		t.Fatalf("%v %v %s", m.pkOnly, m.factKey, m.pkOnlyRefused)
	}
}

// Refused, the reason stated and the lookup keys kept: no index of the source starts with the
// foreign key (each customer change would scan sales), or the dimension is outer-joined.
func TestPkOnlyPlanRefused(t *testing.T) {
	m := salesMeta(t, pkSalesSQL, pkSalesFields(), []dbhelper.SecondaryIndex{{Name: "PRIMARY", Columns: []string{"id"}}, {Name: "k_day", Columns: []string{"day", "customer_id"}}})
	if m.pkOnly || !strings.Contains(m.pkOnlyRefused, "no index of shop.sales starting with (customer_id)") {
		t.Fatalf("pkOnly %v: %s", m.pkOnly, m.pkOnlyRefused)
	}
	if len(m.lookups()) != 2 {
		t.Fatalf("lookups %v", m.lookups())
	}
	if r := pkOnlyRefusals([]*indexMeta{m}); r["s"] == "" {
		t.Fatalf("status %v", r)
	}
	left := strings.Replace(pkSalesSQL, "JOIN", "LEFT JOIN", 1)
	f := append(pkSalesFields(), field{name: "cid", schema: "shop", orgTable: "customers", orgName: "id"})
	m = salesMeta(t, left, f, withFKIndex)
	if m.pkOnly || !strings.Contains(m.pkOnlyRefused, "outer join") {
		t.Fatalf("pkOnly %v: %s", m.pkOnly, m.pkOnlyRefused)
	}
	// off: nothing planned, nothing refused
	m.planPkOnly(context.Background(), nil, false)
	if m.pkOnly || m.pkOnlyRefused != "" || len(m.lookups()) != 2 {
		t.Fatalf("off: %v %q", m.pkOnly, m.pkOnlyRefused)
	}
}

func sourceMock(t *testing.T) (*sqlx.DB, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return sqlx.NewDb(db, "mysql"), mock
}

// A customer renamed (5) and one deleted (7): the index keys of every sale referencing them, read
// on the source from sales alone (the deleted customer's sales found too), are deleted by primary
// key; the query restricted to the customers gives the rows to write. No read of the target.
func TestUnpackOnSourceDimension(t *testing.T) {
	m := salesMeta(t, pkSalesSQL, pkSalesFields(), withFKIndex)
	src, smock := sourceMock(t)
	man := wire.Manifest{Seq: 3, Packs: []wire.PackTable{{Schema: "shop", Table: "customers", KeyColumns: []string{"id"}, Replace: "r", Delete: "d"}}}
	files := map[string][]byte{"r": []byte("5\n"), "d": []byte("7\n")}
	smock.ExpectBegin()
	smock.ExpectQuery(regexp.QuoteMeta("SELECT `id`, `customer_id` FROM `shop`.`sales` AS t WHERE (t.`customer_id`) IN ((?), (?))")).
		WithArgs([]byte("5"), []byte("7")).
		WillReturnRows(sqlmock.NewRows([]string{"id", "customer_id"}).AddRow("1", "5").AddRow("2", "5").AddRow("3", "7"))
	smock.ExpectQuery(regexp.QuoteMeta("SELECT * FROM (" + pkSalesSQL + ") AS d WHERE (d.`customer_id`) IN ((?), (?))")).
		WillReturnRows(sqlmock.NewRows([]string{"id", "customer_id", "amount", "name"}).AddRow("1", "5", "10", "new").AddRow("2", "5", "20", "new"))
	smock.ExpectRollback()
	tables, out, err := unpackOnSource(context.Background(), src, nil, false, m, man, files)
	if err != nil {
		t.Fatal(err)
	}
	if len(tables) != 1 || len(tables[0].SourceKeys) != 0 || tables[0].DeleteRows != 3 || tables[0].InsertRows != 2 || tables[0].Seq != 3 {
		t.Fatalf("%+v", tables)
	}
	if got := string(out[tables[0].Deletes]); got != "1\t5\n2\t5\n3\t7\n" {
		t.Fatalf("deletes %q", got)
	}
	if got := string(out[tables[0].Inserts]); got != "1\t5\t10\tnew\n2\t5\t20\tnew\n" {
		t.Fatalf("inserts %q", got)
	}
	if err := smock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A sale changed: its key goes as a source key (deleted on the target's primary key prefix, its
// old customer unknown to the source); nothing is resolved on the source for it. For a
// destination that takes no source keys, its rows are looked up on that prefix of the target.
func TestUnpackOnSourceLeadingTable(t *testing.T) {
	m := salesMeta(t, pkSalesSQL, pkSalesFields(), withFKIndex)
	src, smock := sourceMock(t)
	man := wire.Manifest{Seq: 4, Packs: []wire.PackTable{{Schema: "shop", Table: "sales", KeyColumns: []string{"id"}, Replace: "r"}}}
	files := map[string][]byte{"r": []byte("9\n")}
	restricted := regexp.QuoteMeta("SELECT * FROM (" + pkSalesSQL + ") AS d WHERE (d.`id`) IN ((?))")
	smock.ExpectBegin()
	smock.ExpectQuery(restricted).WillReturnRows(sqlmock.NewRows([]string{"id", "customer_id", "amount", "name"}).AddRow("9", "6", "1", "x"))
	smock.ExpectRollback()
	tables, out, err := unpackOnSource(context.Background(), src, nil, false, m, man, files)
	if err != nil {
		t.Fatal(err)
	}
	if len(tables) != 1 || len(tables[0].SourceKeys) != 1 || tables[0].Deletes != "" || string(out[tables[0].SourceKeys[0].Keys]) != "9\n" || tables[0].SourceKeys[0].Table != "shop.sales" {
		t.Fatalf("%+v", tables)
	}
	// a destination without source keys: the target looked up on its primary key prefix
	tdb, tmock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer tdb.Close()
	tconn, err := sqlx.NewDb(tdb, "mysql").Connx(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer tconn.Close()
	tmock.ExpectQuery(regexp.QuoteMeta("SELECT `id`, `customer_id` FROM `dn`.`s` AS t WHERE (t.`id`) IN ((?))")).
		WillReturnRows(sqlmock.NewRows([]string{"id", "customer_id"}).AddRow("9", "5"))
	smock.ExpectBegin()
	smock.ExpectQuery(restricted).WillReturnRows(sqlmock.NewRows([]string{"id", "customer_id", "amount", "name"}).AddRow("9", "6", "1", "x"))
	smock.ExpectRollback()
	tables, out, err = unpackOnSource(context.Background(), src, tconn, false, m, man, files)
	if err != nil {
		t.Fatal(err)
	}
	if len(tables[0].SourceKeys) != 0 || string(out[tables[0].Deletes]) != "9\t5\n" {
		t.Fatalf("%+v %q", tables, out[tables[0].Deletes])
	}
	for _, mk := range []sqlmock.Sqlmock{smock, tmock} {
		if err := mk.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	}
}

// A hot dimension: its changed keys split by max_keys_per_batch, one snapshot and one delete query
// per batch, never one unbounded list.
func TestUnpackOnSourceHotDimensionBatches(t *testing.T) {
	m := salesMeta(t, pkSalesSQL, pkSalesFields(), withFKIndex)
	m.idx.MaxKeysPerBatch = 2
	src, smock := sourceMock(t)
	man := wire.Manifest{Seq: 5, Packs: []wire.PackTable{{Schema: "shop", Table: "customers", KeyColumns: []string{"id"}, Replace: "r"}}}
	files := map[string][]byte{"r": []byte("1\n2\n3\n4\n5\n")}
	for _, n := range []int{2, 2, 1} {
		in := strings.TrimSuffix(strings.Repeat("(?), ", n), ", ")
		smock.ExpectBegin()
		smock.ExpectQuery(regexp.QuoteMeta("SELECT `id`, `customer_id` FROM `shop`.`sales` AS t WHERE (t.`customer_id`) IN (" + in + ")")).
			WillReturnRows(sqlmock.NewRows([]string{"id", "customer_id"}).AddRow("10", "1"))
		smock.ExpectQuery(regexp.QuoteMeta("SELECT * FROM (" + pkSalesSQL + ") AS d WHERE (d.`customer_id`) IN (" + in + ")")).
			WillReturnRows(sqlmock.NewRows([]string{"id", "customer_id", "amount", "name"}))
		smock.ExpectRollback()
	}
	tables, _, err := unpackOnSource(context.Background(), src, nil, false, m, man, files)
	if err != nil {
		t.Fatal(err)
	}
	if len(tables) != 3 {
		t.Fatalf("%d micro checkpoints, want 3", len(tables))
	}
	if err := smock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// The order on the target: the deletes by key first, then the rows written (a row deleted and
// written again stays, with its new values).
func TestUnpackOnSourceDeletesBeforeRows(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	conn, err := sqlx.NewDb(db, "mysql").Connx(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	tf := wire.TableFiles{Schema: "dn", Table: "s", KeyColumns: []string{"id", "customer_id"}, Deletes: "d", DeleteRows: 2, Inserts: "i", InsertRows: 1}
	files := map[string][]byte{"d": []byte("1\t5\n3\t7\n"), "i": []byte("1\t5\t10\tnew\n")}
	ok := sqlmock.NewResult(0, 1)
	mock.ExpectExec(regexp.QuoteMeta("DELETE FROM `dn`.`s`")).WillReturnResult(sqlmock.NewResult(0, 2))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO `dn`.`s`")).WithArgs(anyArgs(4)...).WillReturnResult(ok)
	if q, err := ApplyDeleteThenInsert(context.Background(), conn, "dn", "s", tf, files, nil); err != nil {
		t.Fatal(q, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func anyArgs(n int) []driver.Value {
	out := make([]driver.Value, n)
	for i := range out {
		out[i] = sqlmock.AnyArg()
	}
	return out
}
