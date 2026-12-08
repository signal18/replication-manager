// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/cluster/replplugin/wire"
	"github.com/signal18/replication-manager/utils/dbhelper"
)

// The MariaDB destination writes any engine the target supports: InnoDB with no question, the
// others asked to the target (supported, transactional); S3 is the enterprise plugin's.
func TestInnoDBDestinationEngines(t *testing.T) {
	if why := (InnoDB{}).RefuseEngine("S3"); !strings.Contains(why, "repl-mariadb-s3-cdc") {
		t.Fatalf("S3: %q", why)
	}
	if why := (InnoDB{}).RefuseEngine("MyISAM"); why == "" {
		t.Fatal("MyISAM is no destination engine")
	}
	// DuckDB: its apply is the enterprise DuckDB plugin's (out of the binlog, MIXED), never this one's
	if why := (InnoDB{}).RefuseEngine("DuckDB"); !strings.Contains(why, "repl-mariadb-duckdb-cdc") {
		t.Fatalf("DuckDB: %q", why)
	}
	for _, e := range []string{"", "InnoDB", "Aria", "TidesDB", "RocksDB"} {
		if why := (InnoDB{}).RefuseEngine(e); why != "" {
			t.Errorf("%s refused: %s", e, why)
		}
	}
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	conn, err := sqlx.NewDb(db, "sqlmock").Connx(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	q := regexp.QuoteMeta("SELECT SUPPORT, IFNULL(TRANSACTIONS, 'NO') FROM information_schema.ENGINES WHERE UPPER(ENGINE) = UPPER(?)")
	mock.ExpectQuery(q).WithArgs("Aria").WillReturnRows(sqlmock.NewRows([]string{"s", "t"}).AddRow("YES", "NO"))
	mock.ExpectQuery(q).WithArgs("TidesDB").WillReturnRows(sqlmock.NewRows([]string{"s", "t"}).AddRow("YES", "YES"))
	mock.ExpectQuery(q).WithArgs("TokuDB").WillReturnRows(sqlmock.NewRows([]string{"s", "t"}))
	if tx, why := (InnoDB{}).CheckEngine(context.Background(), conn, "InnoDB"); !tx || why != "" {
		t.Fatalf("InnoDB: %v %q", tx, why)
	}
	if tx, why := (InnoDB{}).CheckEngine(context.Background(), conn, "Aria"); tx || why != "" {
		t.Fatalf("Aria, supported and not transactional: %v %q", tx, why)
	}
	if tx, why := (InnoDB{}).CheckEngine(context.Background(), conn, "TidesDB"); !tx || why != "" {
		t.Fatalf("TidesDB, transactional: %v %q", tx, why)
	}
	if _, why := (InnoDB{}).CheckEngine(context.Background(), conn, "TokuDB"); !strings.Contains(why, "not loaded on the target") {
		t.Fatalf("an engine the target does not have: %q", why)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Through the staging, the checkpoint and its position commit in one InnoDB transaction; the
// position of a staged reader is the staging's, whatever the destination.
func TestStagingCommitsThePosition(t *testing.T) {
	a := &applier{dest: duckLike{}, staged: true}
	if p, ok := a.positioner(); !ok || p == nil {
		t.Fatal("a staged reader's position is the staging's")
	}
	a.staged = false
	if _, ok := a.positioner(); ok {
		t.Fatal("a direct apply into a destination without a position has none")
	}

	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	conn, err := sqlx.NewDb(db, "sqlmock").Connx(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectExec("START TRANSACTION").WillReturnResult(sqlmock.NewResult(0, 0))
	// one row per reader in cdc_position, in the staging's transaction
	mock.ExpectExec(regexp.QuoteMeta("REPLACE INTO `replication_manager_schema`.`cdc_position` (`reader`, `seq`, `gtid`)")).WithArgs("feed-aria", int64(7), "0-1-7").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("COMMIT").WillReturnResult(sqlmock.NewResult(0, 0))
	m := wire.Manifest{Seq: 7, GTID: "0-1-7"}
	err = stage(context.Background(), conn, duckLike{}, m, nil, nil, func(c *sqlx.Conn) error {
		return InnoDB{}.SavePosition(context.Background(), c, "feed-aria", wire.Applied{Seq: m.Seq, GTID: m.GTID})
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// duckLike is a destination without a position of its own (DuckDB, Aria through the staging).
type duckLike struct{}

func (duckLike) Name() string                                        { return "ducklike" }
func (duckLike) Refuse(TableDesc) string                             { return "" }
func (duckLike) Create(context.Context, *sqlx.Conn, TableDesc) error { return nil }
func (duckLike) Session() []string                                   { return nil }
func (duckLike) Apply(context.Context, *sqlx.Conn, string, string, wire.TableFiles, map[string][]byte, string, func([][]interface{}) error) (string, error) {
	return "", nil
}

// A destination that makes its own tables (the S3 partitions embed the InnoDB destination for
// its position) decides their engine: no engine check, no conversion, no forced staging.
func TestOwnTablesDecideTheirEngine(t *testing.T) {
	if engineChecker(InnoDB{}) == nil {
		t.Fatal("the MariaDB destination checks its engines")
	}
	if engineChecker(ownTables{}) != nil {
		t.Fatal("a destination that makes its own tables is not engine-checked")
	}
}

type ownTables struct{ InnoDB }

func (ownTables) CreateFromSchema(context.Context, *sqlx.Conn, wire.SchemaElement) error { return nil }

// The apply of each engine of the MariaDB destination, one table: row for the engines that take
// the events as they come, consolidated for ColumnStore and DuckDB, consolidated by partition for
// S3. ColumnStore is supported and never transactional for the apply (its checkpoints go through
// the InnoDB staging); its table is deleted then loaded, an InnoDB table written by INSERTs.
func TestInnoDBDestinationColumnstore(t *testing.T) {
	for e, want := range map[string]EngineApply{"": ApplyRow, "InnoDB": ApplyRow, "Aria": ApplyRow, "RocksDB": ApplyRow, "TidesDB": ApplyRow,
		"Columnstore": ApplyConsolidated, "columnstore": ApplyConsolidated, "DuckDB": ApplyConsolidated, "S3": ApplyConsolidatedByPartition} {
		if got := EngineApplyOf(e); got != want {
			t.Errorf("%q: %v, want %v", e, got, want)
		}
	}
	if why := (InnoDB{}).RefuseEngine("Columnstore"); why != "" {
		t.Fatalf("ColumnStore refused: %s", why)
	}
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	conn, err := sqlx.NewDb(db, "sqlmock").Connx(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	q := regexp.QuoteMeta("SELECT SUPPORT, IFNULL(TRANSACTIONS, 'NO') FROM information_schema.ENGINES WHERE UPPER(ENGINE) = UPPER(?)")
	mock.ExpectQuery(q).WithArgs("Columnstore").WillReturnRows(sqlmock.NewRows([]string{"s", "t"}).AddRow("YES", "YES"))
	if tx, why := (InnoDB{}).CheckEngine(context.Background(), conn, "Columnstore"); tx || why != "" {
		t.Fatalf("ColumnStore: supported, through the staging: %v %q", tx, why)
	}
	// the apply asks the table's engine: ColumnStore, its keys deleted (explicit keys, no join),
	// then LOAD DATA LOCAL
	eq := regexp.QuoteMeta("SELECT IFNULL(ENGINE, '') FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?")
	mock.ExpectQuery(eq).WithArgs("d", "o").WillReturnRows(sqlmock.NewRows([]string{"e"}).AddRow("Columnstore"))
	mock.ExpectExec("LOAD DATA LOCAL INFILE 'Reader::n' INTO TABLE `d`.`o`").WillReturnResult(sqlmock.NewResult(0, 1))
	tf := wire.TableFiles{Schema: "d", Table: "o", KeyColumns: []string{"id"}, Inserts: "i", InsertRows: 1}
	if q, err := (InnoDB{}).Apply(context.Background(), conn, "d", "o", tf, map[string][]byte{"i": []byte("1\tx\n")}, "n", nil); err != nil {
		t.Fatalf("ColumnStore apply: %v (%s)", err, q)
	}
	// an InnoDB table: INSERTs
	mock.ExpectQuery(eq).WithArgs("d", "p").WillReturnRows(sqlmock.NewRows([]string{"e"}).AddRow("InnoDB"))
	mock.ExpectExec("INSERT INTO `d`.`p`").WillReturnResult(sqlmock.NewResult(0, 1))
	tf.Table = "p"
	if q, err := (InnoDB{}).Apply(context.Background(), conn, "d", "p", tf, map[string][]byte{"i": []byte("1\tx\n")}, "n", nil); err != nil {
		t.Fatalf("InnoDB apply: %v (%s)", err, q)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// The end of an init is a position: the last part of an index's init records the snapshot's
// position in a Positioner destination, so a restart or a failover of the destination before
// the first checkpoint resumes from it (an empty position table after a 212M-row init, 02/12).
func TestInitEndRecordsThePosition(t *testing.T) {
	idx := wire.Index{Name: "sales", SQL: "SELECT 1", Schema: "dwh", Table: "sales"}
	a := &applier{dest: InnoDB{}, path: "/tmp/index-sales.toml", cfg: wire.Config{Indexes: []wire.Index{idx}}}
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	sdb := sqlx.NewDb(db, "sqlmock")
	mock.ExpectExec(regexp.QuoteMeta("SET SESSION sql_mode")).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta("REPLACE INTO `replication_manager_schema`.`cdc_position` (`reader`, `seq`, `gtid`)")).WithArgs("index-sales", int64(3), "0-1-42").WillReturnResult(sqlmock.NewResult(0, 1))
	m := wire.Manifest{Seq: 3, Init: &wire.InitPart{Index: indexID(idx), Schema: "dwh", Table: "sales", Last: true, GTID: "0-1-42"}}
	done := &wire.Applied{}
	if err := a.applyInitPart(context.Background(), sdb, m, nil, done); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	if done.Inits[wire.InitKey(indexID(idx), "dwh", "sales")] != "0-1-42" {
		t.Fatalf("the init is not recorded done: %v", done.Inits)
	}
}

// A version's init part into a MyRocks table is loaded in MyRocks' bulk load mode, the session
// given back after; an InnoDB or Aria table, and a live checkpoint into MyRocks, load as before. A
// failed ingestion (the mode's end) fails the part, the session given back all the same.
func TestRocksdbBulkLoad(t *testing.T) {
	for _, c := range []struct {
		engine string
		fresh  bool
		want   bool
	}{{"RocksDB", true, true}, {"ROCKSDB", true, true}, {"RocksDB", false, false}, {"InnoDB", true, false}, {"Aria", true, false}, {"", true, false}} {
		if got := rocksdbBulkLoad(c.engine, c.fresh); got != c.want {
			t.Errorf("%+v: %v", c, got)
		}
	}
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	conn, err := sqlx.NewDb(db, "sqlmock").Connx(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	eq := regexp.QuoteMeta("SELECT IFNULL(ENGINE, '') FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?")
	rows := []byte(strings.Repeat("1\tx\n", bulkLoadMinRows))
	files := map[string][]byte{"i": rows}
	prev := regexp.QuoteMeta(dbhelper.RocksDBBulkLoadPrevious)
	begin := func() {
		mock.ExpectQuery(prev).WillReturnRows(sqlmock.NewRows([]string{"a", "b", "c", "d"}).AddRow(1, 1, 0, 0))
		for _, q := range dbhelper.RocksDBBulkLoadSortedBeginStatements {
			mock.ExpectExec(regexp.QuoteMeta(q)).WillReturnResult(sqlmock.NewResult(0, 0))
		}
	}
	restore := regexp.QuoteMeta("SET SESSION rocksdb_bulk_load_allow_unsorted = 0, rocksdb_bulk_load_allow_sk = 0, unique_checks = 1, sql_log_bin = 1")
	tf := wire.TableFiles{Schema: "d", Table: "v1", KeyColumns: []string{"id"}, Inserts: "i", InsertRows: bulkLoadMinRows, Fresh: true}

	// a fresh part into MyRocks: the mode around its one LOAD DATA, the session given back
	mock.ExpectQuery(eq).WithArgs("d", "v1").WillReturnRows(sqlmock.NewRows([]string{"e"}).AddRow("ROCKSDB"))
	begin()
	mock.ExpectExec("LOAD DATA LOCAL INFILE 'Reader::n' INTO TABLE `d`.`v1`").WillReturnResult(sqlmock.NewResult(0, int64(bulkLoadMinRows)))
	mock.ExpectExec(regexp.QuoteMeta(dbhelper.RocksDBBulkLoadEndStatement)).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(restore).WillReturnResult(sqlmock.NewResult(0, 0))
	if q, err := (InnoDB{}).Apply(context.Background(), conn, "d", "v1", tf, files, "n", nil); err != nil {
		t.Fatalf("MyRocks fresh part: %v (%s)", err, q)
	}
	// a live checkpoint into MyRocks, a fresh part into InnoDB: LOAD DATA alone
	for _, c := range []struct {
		engine string
		fresh  bool
	}{{"ROCKSDB", false}, {"InnoDB", true}, {"Aria", true}} {
		mock.ExpectQuery(eq).WithArgs("d", "v1").WillReturnRows(sqlmock.NewRows([]string{"e"}).AddRow(c.engine))
		mock.ExpectExec("LOAD DATA LOCAL INFILE 'Reader::n' INTO TABLE `d`.`v1`").WillReturnResult(sqlmock.NewResult(0, int64(bulkLoadMinRows)))
		tf.Fresh = c.fresh
		if q, err := (InnoDB{}).Apply(context.Background(), conn, "d", "v1", tf, files, "n", nil); err != nil {
			t.Fatalf("%+v: %v (%s)", c, err, q)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	// the ingestion fails: the part fails, the session is given back all the same
	tf.Fresh = true
	mock.ExpectQuery(eq).WithArgs("d", "v1").WillReturnRows(sqlmock.NewRows([]string{"e"}).AddRow("ROCKSDB"))
	begin()
	mock.ExpectExec("LOAD DATA LOCAL INFILE 'Reader::n' INTO TABLE `d`.`v1`").WillReturnResult(sqlmock.NewResult(0, int64(bulkLoadMinRows)))
	mock.ExpectExec(regexp.QuoteMeta(dbhelper.RocksDBBulkLoadEndStatement)).WillReturnError(errors.New("ingest failed"))
	mock.ExpectExec(restore).WillReturnResult(sqlmock.NewResult(0, 0))
	if _, err := (InnoDB{}).Apply(context.Background(), conn, "d", "v1", tf, files, "n", nil); err == nil || !strings.Contains(err.Error(), "ingest failed") {
		t.Fatalf("the ingestion's error: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
