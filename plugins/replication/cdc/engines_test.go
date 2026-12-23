// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/plugins/replication/wire"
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

// A version's init part (Fresh) into a MyRocks table commits every rocksdbCommitRows rows, set on
// its session before its LOAD DATA and given back after, also when the load fails; a session whose
// restore fails is dropped from the pool, the load's outcome kept. An InnoDB or Aria part, a part
// with a delete pass or a live checkpoint (not Fresh), and rocksdbCommitRows 0 set nothing. With
// commits in the middle a MyRocks writer costs rocksdbCommitWriterMB, else rocksdbWriterMB.
func TestRocksdbVersionLoadSession(t *testing.T) {
	errFake := errors.New("fake")
	defer func(n int64) { rocksdbCommitRows.Store(n) }(rocksdbCommitRows.Load())
	rocksdbCommitRows.Store(10000)
	engineQ := regexp.QuoteMeta("SELECT IFNULL(ENGINE, '') FROM information_schema.TABLES")
	set := regexp.QuoteMeta("SET SESSION rocksdb_commit_in_the_middle = 1, rocksdb_bulk_load_size = 10000")
	reset := regexp.QuoteMeta("SET SESSION rocksdb_commit_in_the_middle = DEFAULT, rocksdb_bulk_load_size = DEFAULT")
	load := regexp.QuoteMeta("LOAD DATA LOCAL INFILE")
	part := func(fresh bool) wire.TableFiles {
		return wire.TableFiles{Schema: "dwh", Table: "sales_v", KeyColumns: []string{"id"}, Inserts: "i", InsertRows: bulkLoadMinRows, Fresh: fresh, Partition: "p1"}
	}
	cases := []struct {
		name, engine string
		fresh        bool
		loadErr      error
		resetErr     error
		session      bool // the session set and given back
		wantErr      bool
		dropped      bool
	}{
		{"rocksdb version part", "ROCKSDB", true, nil, nil, true, false, false},
		{"rocksdb version part, load failed", "ROCKSDB", true, errFake, nil, true, true, false},
		{"rocksdb version part, restore failed", "ROCKSDB", true, nil, errFake, true, false, true},
		{"rocksdb live or delete pass", "ROCKSDB", false, nil, nil, false, false, false},
		{"innodb version part", "InnoDB", true, nil, nil, false, false, false},
		{"aria version part", "Aria", true, nil, nil, false, false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			conn, err := sqlx.NewDb(db, "sqlmock").Connx(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			mock.ExpectQuery(engineQ).WithArgs("dwh", "sales_v").WillReturnRows(sqlmock.NewRows([]string{"e"}).AddRow(c.engine))
			if c.session {
				mock.ExpectExec(set).WillReturnResult(sqlmock.NewResult(0, 0))
			}
			if c.loadErr != nil {
				mock.ExpectExec(load).WillReturnError(c.loadErr)
			} else {
				mock.ExpectExec(load).WillReturnResult(sqlmock.NewResult(0, int64(bulkLoadMinRows)))
			}
			if c.session {
				if c.resetErr != nil {
					mock.ExpectExec(reset).WillReturnError(c.resetErr)
				} else {
					mock.ExpectExec(reset).WillReturnResult(sqlmock.NewResult(0, 0))
				}
			}
			q, err := (InnoDB{}).Apply(context.Background(), conn, "dwh", "sales_v", part(c.fresh), map[string][]byte{"i": []byte("1\n")}, "t", nil)
			if (err != nil) != c.wantErr {
				t.Fatalf("error %v (%s), want error %v", err, q, c.wantErr)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
			_, err = conn.ExecContext(context.Background(), "SELECT 1")
			if dropped := errors.Is(err, sql.ErrConnDone); dropped != c.dropped {
				t.Fatalf("session dropped %v, want %v (%v)", dropped, c.dropped, err)
			}
		})
	}
	if mb := (InnoDB{}).InitWriterMB("RocksDB"); mb != rocksdbCommitWriterMB {
		t.Fatalf("commits in the middle: %d MB per writer", mb)
	}
	rocksdbCommitRows.Store(0)
	if mb := (InnoDB{}).InitWriterMB("RocksDB"); mb != rocksdbWriterMB {
		t.Fatalf("one transaction per part: %d MB per writer", mb)
	}
	if n := rocksdbLoadCommitRows("RocksDB", true); n != 0 {
		t.Fatalf("off: %d rows per commit", n)
	}
}
