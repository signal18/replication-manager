// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"context"
	"regexp"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/plugins/replication/wire"
)

func setBasedConn(t *testing.T) (*sqlx.Conn, sqlmock.Sqlmock) {
	t.Helper()
	raw, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { raw.Close() })
	conn, err := sqlx.NewDb(raw, "mysql").Connx(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return conn, mock
}

// The source keys tables of a staging: one per source table (its columns' checksum), all under one
// prefix the merge lists them by, a long name included; their column store copy apart from them.
func TestSourceKeysTableNames(t *testing.T) {
	a := SourceKeysTable("sales", "dwh", "sales", []string{"ol_w_id", "ol_d_id", "ol_o_id", "ol_number"})
	b := SourceKeysTable("sales", "dwh", "sales", []string{"i_id"})
	p := SourceKeysPrefix("sales", "dwh", "sales")
	if a == b || !strings.HasPrefix(a, p) || !strings.HasPrefix(b, p) || p != "cdc_sales_dwh_sales_skeys_" {
		t.Fatalf("%s %s %s", a, b, p)
	}
	long := strings.Repeat("x", 60)
	la := SourceKeysTable("idx", long, long, []string{"a"})
	if len(la) > 64 || !strings.HasPrefix(la, SourceKeysPrefix("idx", long, long)) || !wire.IsCDCTable(wire.CDCSchema, la) {
		t.Fatalf("long: %s / %s", la, SourceKeysPrefix("idx", long, long))
	}
	if strings.HasPrefix(destKeysTable("sales", "dwh", "sales", []string{"i_id"}), p) {
		t.Fatal("a column store copy listed as a source keys table")
	}
}

// A set-based index takes larger batches of keys (only the source's restricted query lists them);
// an explicit max_keys_per_batch wins.
func TestSetBasedBatchSize(t *testing.T) {
	if n := (&indexMeta{setBased: true}).maxKeys(); n != setBasedMaxKeysPerBatch {
		t.Fatalf("%d", n)
	}
	if n := (&indexMeta{}).maxKeys(); n != defaultMaxKeysPerBatch {
		t.Fatalf("%d", n)
	}
	if n := (&indexMeta{setBased: true, idx: wire.Index{MaxKeysPerBatch: 7}}).maxKeys(); n != 7 {
		t.Fatalf("%d", n)
	}
	if !(InnoDB{}).AppliesSourceKeys() {
		t.Fatal("the MariaDB destination applies by source key")
	}
}

// A row engine: each source table's changed keys deleted with one join on a keyed temporary table,
// never an IN list per batch, never a lookup of the rows touched.
func TestApplySourceKeyDeletesRowEngine(t *testing.T) {
	conn, mock := setBasedConn(t)
	var keys []byte
	for i := 0; i < 30; i++ {
		keys = wire.EncodeTSV(keys, []interface{}{[]byte{byte('0' + i%10)}})
	}
	tf := wire.TableFiles{Schema: "dwh", Table: "sales", SourceKeys: []wire.SourceKeyFile{{Table: "tpcc.item1", Columns: []string{"i_id"}, Keys: "k"}}}
	mock.ExpectExec(regexp.QuoteMeta("CREATE TEMPORARY TABLE `dwh`.`replication_manager_delete_keys` (`replication_manager_seq` BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY, KEY (`i_id`)) ENGINE=InnoDB SELECT `i_id` FROM `dwh`.`sales` WHERE 1=0")).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO `dwh`.`replication_manager_delete_keys` (`i_id`) VALUES (?),")).WillReturnResult(sqlmock.NewResult(0, 30))
	mock.ExpectExec(regexp.QuoteMeta("DELETE `dwh`.`sales` FROM `dwh`.`sales` JOIN `dwh`.`replication_manager_delete_keys` AS k ON `dwh`.`sales`.`i_id` <=> k.`i_id`")).WillReturnResult(sqlmock.NewResult(0, 300))
	mock.ExpectExec(regexp.QuoteMeta("DROP TEMPORARY TABLE IF EXISTS `dwh`.`replication_manager_delete_keys`")).WillReturnResult(sqlmock.NewResult(0, 0))
	if q, err := applySourceKeyDeletes(context.Background(), conn, "dwh", "sales", tf, map[string][]byte{"k": keys}, false); err != nil {
		t.Fatalf("%v (%s)", err, q)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// The merge of a set-based staging into a column store: the source keys copied into a table of its
// engine (made before the transaction), one join delete, the staged rows inserted, the staging and
// the keys purged.
func TestMergeSourceKeysColumnstore(t *testing.T) {
	conn, cm := setBasedConn(t)
	reader, rm := setBasedConn(t)
	cfg := wire.Config{Indexes: []wire.Index{{Name: "sales", Schema: "dwh", Table: "sales", SQL: "SELECT 1"}}}
	setDestIndexes(cfg, nil)
	defer setDestIndexes(wire.Config{}, nil)
	rows, keys := StagingNames("sales", "dwh", "sales")
	sk := SourceKeysTable("sales", "dwh", "sales", []string{"i_id"})
	dk := destKeysTable("sales", "dwh", "sales", []string{"i_id"})
	col := func(names ...string) *sqlmock.Rows {
		r := sqlmock.NewRows([]string{"c"})
		for _, n := range names {
			r.AddRow(n)
		}
		return r
	}
	rm.ExpectQuery("SELECT COLUMN_NAME").WithArgs(wire.CDCSchema, keys).WillReturnRows(col("ol_o_id", "i_id"))
	rm.ExpectQuery("IFNULL\\(ENGINE").WithArgs("dwh", "sales").WillReturnRows(col("Columnstore"))
	rm.ExpectQuery("TABLE_NAME LIKE").WillReturnRows(col(sk))
	rm.ExpectQuery("SELECT COLUMN_NAME").WithArgs(wire.CDCSchema, sk).WillReturnRows(col("i_id"))
	cm.ExpectExec(regexp.QuoteMeta("CREATE TABLE IF NOT EXISTS `replication_manager_schema`.`" + dk + "` ENGINE=Columnstore AS SELECT `i_id` FROM `dwh`.`sales` WHERE 1=0")).WillReturnResult(sqlmock.NewResult(0, 0))
	cm.ExpectExec("START TRANSACTION").WillReturnResult(sqlmock.NewResult(0, 0))
	rm.ExpectQuery(regexp.QuoteMeta("SELECT `ol_o_id`, `i_id` FROM `replication_manager_schema`.`" + keys + "`")).WillReturnRows(sqlmock.NewRows([]string{"ol_o_id", "i_id"}))
	cm.ExpectExec(regexp.QuoteMeta("DELETE FROM `replication_manager_schema`.`" + dk + "`")).WillReturnResult(sqlmock.NewResult(0, 0))
	cm.ExpectExec(regexp.QuoteMeta("INSERT INTO `replication_manager_schema`.`" + dk + "` (`i_id`) SELECT `i_id` FROM `replication_manager_schema`.`" + sk + "`")).WillReturnResult(sqlmock.NewResult(0, 2))
	cm.ExpectExec(regexp.QuoteMeta("DELETE `dwh`.`sales` FROM `dwh`.`sales` JOIN `replication_manager_schema`.`" + dk + "` AS k ON `dwh`.`sales`.`i_id` = k.`i_id`")).WillReturnResult(sqlmock.NewResult(0, 20))
	rm.ExpectQuery("SELECT a.COLUMN_NAME").WillReturnRows(col("ol_o_id", "i_id", "amount"))
	cm.ExpectExec(regexp.QuoteMeta("INSERT INTO `dwh`.`sales` (`ol_o_id`, `i_id`, `amount`) SELECT `ol_o_id`, `i_id`, `amount` FROM `replication_manager_schema`.`" + rows + "`")).WillReturnResult(sqlmock.NewResult(0, 20))
	cm.ExpectExec("COMMIT").WillReturnResult(sqlmock.NewResult(0, 0))
	cm.ExpectExec("START TRANSACTION").WillReturnResult(sqlmock.NewResult(0, 0))
	for _, tb := range []string{keys, rows, sk} {
		cm.ExpectExec(regexp.QuoteMeta("DELETE FROM `replication_manager_schema`.`" + tb + "`")).WillReturnResult(sqlmock.NewResult(0, 0))
	}
	cm.ExpectExec("COMMIT").WillReturnResult(sqlmock.NewResult(0, 0))
	if err := mergeTable(context.Background(), conn, reader, "dwh", "sales"); err != nil {
		t.Fatal(err)
	}
	for _, m := range []sqlmock.Sqlmock{cm, rm} {
		if err := m.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	}
}

// A column store deletes its staged keys by IN lists of consolidatedKeysBatch keys (DuckDB deletes
// row by row through a join, an IN list in one pass), each halved when the engine refuses its
// length; never one statement per key.
func TestDeleteKeysInBatches(t *testing.T) {
	conn, mock := setBasedConn(t)
	keys := make([][]interface{}, consolidatedKeysBatch+1)
	for i := range keys {
		keys[i] = []interface{}{int64(i)}
	}
	in := regexp.QuoteMeta("DELETE FROM `dwh`.`sales` WHERE (`dwh`.`sales`.`i_id`) IN ((?)")
	mock.ExpectExec(in).WillReturnResult(sqlmock.NewResult(0, consolidatedKeysBatch))
	mock.ExpectExec(in).WillReturnResult(sqlmock.NewResult(0, 1))
	if q, err := deleteKeysIn(context.Background(), conn, "dwh", "sales", []string{"i_id"}, keys); err != nil {
		t.Fatalf("%v (%s)", err, q)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A fixed-width RANGE of an integer column (partition_period 25): a small column takes it, the
// partitions are 0-24, 25-49..., planned like an id range.
func TestFixedWidthRangePartitioning(t *testing.T) {
	p, err := newPartitioning(wire.Index{Name: "sales", PartitionColumn: "ol_w_id", PartitionPeriod: "25"})
	if err != nil || p == nil || p.step != 25 || !p.integer() {
		t.Fatalf("%+v %v", p, err)
	}
	if why := p.takes("smallint"); why != "" {
		t.Fatalf("a smallint takes a width of 25: %s", why)
	}
	parts, err := p.plan(0, 700)
	if err != nil || len(parts) != 29 || parts[0].LessThan != "25" || parts[28].LessThan != "725" {
		t.Fatalf("%v %+v", err, parts)
	}
	if _, err := newPartitioning(wire.Index{Name: "s", PartitionColumn: "c", PartitionPeriod: "1000000"}); err == nil {
		t.Fatal("a width of a million or more is an id range (1M...)")
	}
	big, _ := newPartitioning(wire.Index{Name: "s", PartitionColumn: "c", PartitionPeriod: "10M"})
	if big.takes("smallint") == "" {
		t.Fatal("a smallint is too small for ranges of millions")
	}
}

// The merge into a DuckDB table deletes its staged keys by one IN list of tuples (never an OR
// list: as deep a recursion as its keys in DuckDB's optimizer, 1000 keys killed the server); a key
// with a NULL part, which an IN list never matches, by IS NULL.
func TestMergeDuckDBDeletesStagedKeysByTupleIn(t *testing.T) {
	conn, cm := setBasedConn(t)
	reader, rm := setBasedConn(t)
	cfg := wire.Config{Indexes: []wire.Index{{Name: "sales", Schema: "dwh", Table: "sales", SQL: "SELECT 1"}}}
	setDestIndexes(cfg, nil)
	defer setDestIndexes(wire.Config{}, nil)
	rows, keys := StagingNames("sales", "dwh", "sales")
	col := func(names ...string) *sqlmock.Rows {
		r := sqlmock.NewRows([]string{"c"})
		for _, n := range names {
			r.AddRow(n)
		}
		return r
	}
	rm.ExpectQuery("SELECT COLUMN_NAME").WithArgs(wire.CDCSchema, keys).WillReturnRows(col("ol_o_id", "i_id"))
	rm.ExpectQuery("IFNULL\\(ENGINE").WithArgs("dwh", "sales").WillReturnRows(col("DuckDB"))
	rm.ExpectQuery("TABLE_NAME LIKE").WillReturnRows(col())
	cm.ExpectExec("START TRANSACTION").WillReturnResult(sqlmock.NewResult(0, 0))
	rm.ExpectQuery(regexp.QuoteMeta("SELECT `ol_o_id`, `i_id` FROM `replication_manager_schema`.`" + keys + "`")).
		WillReturnRows(sqlmock.NewRows([]string{"ol_o_id", "i_id"}).AddRow(1, 10).AddRow(2, 20).AddRow(3, nil))
	cm.ExpectExec(regexp.QuoteMeta("DELETE FROM `dwh`.`sales` WHERE (`dwh`.`sales`.`ol_o_id`, `dwh`.`sales`.`i_id`) IN ((?, ?), (?, ?))")).WillReturnResult(sqlmock.NewResult(0, 2))
	cm.ExpectExec(regexp.QuoteMeta("DELETE FROM `dwh`.`sales` WHERE (`ol_o_id` = ? AND `i_id` IS NULL)")).WillReturnResult(sqlmock.NewResult(0, 1))
	rm.ExpectQuery("SELECT a.COLUMN_NAME").WillReturnRows(col("ol_o_id", "i_id", "amount"))
	cm.ExpectExec(regexp.QuoteMeta("INSERT INTO `dwh`.`sales` (`ol_o_id`, `i_id`, `amount`) SELECT")).WillReturnResult(sqlmock.NewResult(0, 3))
	cm.ExpectExec("COMMIT").WillReturnResult(sqlmock.NewResult(0, 0))
	cm.ExpectExec("START TRANSACTION").WillReturnResult(sqlmock.NewResult(0, 0))
	for _, tb := range []string{keys, rows} {
		cm.ExpectExec(regexp.QuoteMeta("DELETE FROM `replication_manager_schema`.`" + tb + "`")).WillReturnResult(sqlmock.NewResult(0, 0))
	}
	cm.ExpectExec("COMMIT").WillReturnResult(sqlmock.NewResult(0, 0))
	if err := mergeTable(context.Background(), conn, reader, "dwh", "sales"); err != nil {
		t.Fatal(err)
	}
	for _, m := range []sqlmock.Sqlmock{cm, rm} {
		if err := m.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	}
}
