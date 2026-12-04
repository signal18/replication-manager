// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package dbhelper

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/utils/version"
)

func stagingConn(t *testing.T) (*sqlx.Conn, sqlmock.Sqlmock) {
	raw, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	conn, err := sqlx.NewDb(raw, "mysql").Connx(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return conn, mock
}

var (
	mariadb118 = &version.Version{Flavor: "MariaDB", Major: 11, Minor: 8}
	postgres17 = &version.Version{Flavor: "PostgreSQL", Major: 17}
)

// CDC_CORE.md: the AUTO_INCREMENT column modified without the attribute in the same
// ALTER as the engine; the engine name checked; PostgreSQL refused.
func TestConvertTableEngineConn(t *testing.T) {
	conn, mock := stagingConn(t)
	ctx := context.Background()
	col := &TableColumn{Name: "id", ColumnType: "bigint(20)", Nullable: false}
	mock.ExpectExec(regexp.QuoteMeta("ALTER TABLE `shop`.`orders` MODIFY `id` bigint(20) NOT NULL, ENGINE=Columnstore")).WillReturnResult(sqlmock.NewResult(0, 0))
	if _, err := ConvertTableEngineConn(ctx, conn, mariadb118, "shop", "orders", "Columnstore", col); err != nil {
		t.Fatal(err)
	}
	mock.ExpectExec(regexp.QuoteMeta("ALTER TABLE `shop`.`carts` ENGINE=Columnstore")).WillReturnResult(sqlmock.NewResult(0, 0))
	if _, err := ConvertTableEngineConn(ctx, conn, mariadb118, "shop", "carts", "Columnstore", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := ConvertTableEngineConn(ctx, conn, mariadb118, "shop", "carts", "Columnstore; DROP TABLE x", nil); err == nil {
		t.Fatal("an engine name with SQL in it must be refused")
	}
	if _, err := ConvertTableEngineConn(ctx, conn, postgres17, "s", "t", "Columnstore", nil); !errors.Is(err, ErrNoStorageEngine) {
		t.Fatalf("PostgreSQL must be refused, got %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// The staging of a table: its rows table LIKE the table then InnoDB, its keys table the key
// columns as primary key; nothing when both exist; PostgreSQL refused.
func TestCreateStagingTables(t *testing.T) {
	conn, mock := stagingConn(t)
	ctx := context.Background()
	mock.ExpectQuery("SELECT COUNT").WithArgs("stg", "shop__orders__r", "shop__orders__d").WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(0))
	mock.ExpectExec(regexp.QuoteMeta("CREATE DATABASE IF NOT EXISTS `stg`")).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta("CREATE TABLE IF NOT EXISTS `stg`.`shop__orders__r` LIKE `shop`.`orders`")).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta("ALTER TABLE `stg`.`shop__orders__r` ENGINE=InnoDB")).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta("CREATE TABLE IF NOT EXISTS `stg`.`shop__orders__d` (PRIMARY KEY (`id`, `k`)) ENGINE=InnoDB SELECT `id`, `k` FROM `shop`.`orders` WHERE 0")).WillReturnResult(sqlmock.NewResult(0, 0))
	// a destination without a key (ColumnStore): the rows table gets one on the key columns
	mock.ExpectQuery("STATISTICS").WithArgs("stg", "shop__orders__r", "id").WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(0))
	mock.ExpectExec(regexp.QuoteMeta("ALTER TABLE `stg`.`shop__orders__r` ADD KEY `replication_manager_key` (`id`, `k`)")).WillReturnResult(sqlmock.NewResult(0, 0))
	if _, err := CreateStagingTables(ctx, conn, mariadb118, "stg", "shop__orders__r", "shop__orders__d", "shop", "orders", "replication-manager CDC staging of index i: shop.orders", []string{"id", "k"}); err != nil {
		t.Fatal(err)
	}
	mock.ExpectQuery("SELECT COUNT").WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(2))
	mock.ExpectQuery("STATISTICS").WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(1))
	if q, err := CreateStagingTables(ctx, conn, mariadb118, "stg", "shop__orders__r", "shop__orders__d", "shop", "orders", "c", []string{"id"}); err != nil || q != "" {
		t.Fatalf("existing staging: got %q, %v", q, err)
	}
	// an existing staging made without the key (before it existed) gets it
	mock.ExpectQuery("SELECT COUNT").WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(2))
	mock.ExpectQuery("STATISTICS").WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(0))
	mock.ExpectExec(regexp.QuoteMeta("ALTER TABLE `stg`.`shop__orders__r` ADD KEY `replication_manager_key` (`id`)")).WillReturnResult(sqlmock.NewResult(0, 0))
	if _, err := CreateStagingTables(ctx, conn, mariadb118, "stg", "shop__orders__r", "shop__orders__d", "shop", "orders", "c", []string{"id"}); err != nil {
		t.Fatal(err)
	}
	if _, err := CreateStagingTables(ctx, conn, mariadb118, "stg", "r", "d", "shop", "orders", "c", nil); err == nil {
		t.Fatal("no key column must be refused")
	}
	if _, err := CreateStagingTables(ctx, conn, postgres17, "stg", "r", "d", "shop", "orders", "c", []string{"id"}); !errors.Is(err, ErrNoStorageEngine) {
		t.Fatalf("PostgreSQL must be refused, got %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestInsertIgnoreKeysAndBatches(t *testing.T) {
	conn, mock := stagingConn(t)
	ctx := context.Background()
	mock.ExpectExec(regexp.QuoteMeta("INSERT IGNORE INTO `stg`.`d` (`id`) VALUES (?),(?)")).WithArgs(1, 2).WillReturnResult(sqlmock.NewResult(0, 2))
	if _, err := InsertIgnoreKeys(ctx, conn, "stg", "d", []string{"id"}, [][]interface{}{{1}, {2}}); err != nil {
		t.Fatal(err)
	}
	if _, err := InsertIgnoreKeys(ctx, conn, "stg", "d", []string{"id"}, [][]interface{}{{1, 2}}); err == nil {
		t.Fatal("a key of the wrong width must be refused")
	}
	// the keys read in batches: 5 keys, batches of 2
	rows := sqlmock.NewRows([]string{"id"})
	for i := 1; i <= 5; i++ {
		rows.AddRow(i)
	}
	mock.ExpectQuery(regexp.QuoteMeta("SELECT `id` FROM `stg`.`d`")).WillReturnRows(rows)
	var sizes []int
	if _, err := ForEachKeyBatch(ctx, conn, "stg", "d", []string{"id"}, 2, func(b [][]interface{}) error { sizes = append(sizes, len(b)); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(sizes) != 3 || sizes[0] != 2 || sizes[2] != 1 {
		t.Fatalf("batches %v", sizes)
	}
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO `shop`.`orders` SELECT * FROM `stg`.`r`")).WillReturnResult(sqlmock.NewResult(0, 3))
	if _, err := InsertSelectAll(ctx, conn, "shop", "orders", "stg", "r"); err != nil {
		t.Fatal(err)
	}
	mock.ExpectExec(regexp.QuoteMeta("DELETE FROM `stg`.`r`")).WillReturnResult(sqlmock.NewResult(0, 3))
	if _, err := DeleteAllRows(ctx, conn, "stg", "r"); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// The staged keys of a composite key with a string part and a NULL part delete by exact
// value (IS NULL for the NULL), and the merge inserts the columns both tables have, by name.
func TestKeyBatchesAndColumnMerge(t *testing.T) {
	conn, mock := stagingConn(t)
	ctx := context.Background()
	mock.ExpectExec(regexp.QuoteMeta("DELETE FROM `shop`.`lines` WHERE (`order_ref` = ? AND `line` = ?) OR (`order_ref` = ? AND `line` IS NULL)")).
		WithArgs([]byte("ÉtÉ-1"), int64(2), []byte("abc")).WillReturnResult(sqlmock.NewResult(0, 2))
	if _, err := DeleteRowsByKey(ctx, conn, "shop", "lines", []string{"order_ref", "line"}, [][]interface{}{{[]byte("ÉtÉ-1"), int64(2)}, {[]byte("abc"), nil}}); err != nil {
		t.Fatal(err)
	}
	mock.ExpectQuery("SELECT a.COLUMN_NAME FROM information_schema.COLUMNS a JOIN").WithArgs("shop", "lines", "stg", "shop__lines__r").
		WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow("order_ref").AddRow("line"))
	cols, _, err := GetCommonColumnNames(ctx, conn, "stg", "shop__lines__r", "shop", "lines")
	if err != nil || len(cols) != 2 {
		t.Fatalf("common columns %v, %v", cols, err)
	}
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO `shop`.`lines` (`order_ref`, `line`) SELECT `order_ref`, `line` FROM `stg`.`shop__lines__r`")).WillReturnResult(sqlmock.NewResult(0, 5))
	if _, err := InsertSelectColumns(ctx, conn, "shop", "lines", "stg", "shop__lines__r", cols); err != nil {
		t.Fatal(err)
	}
	if _, err := InsertSelectColumns(ctx, conn, "shop", "lines", "stg", "shop__lines__r", nil); err == nil {
		t.Fatal("no common column must be refused")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// The CDC's position: one row per reader in its table (made when missing), saved in the caller's
// transaction; a reader with no row starts at 0.
func TestCDCPosition(t *testing.T) {
	conn, mock := stagingConn(t)
	ctx := context.Background()
	mock.ExpectExec(regexp.QuoteMeta("CREATE DATABASE IF NOT EXISTS `replication_manager_schema`")).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta("CREATE TABLE IF NOT EXISTS `replication_manager_schema`.`cdc_position` (`reader` VARCHAR(128) NOT NULL PRIMARY KEY")).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT `seq`, `gtid` FROM `replication_manager_schema`.`cdc_position` WHERE `reader` = ?")).WithArgs("feed-aria").WillReturnRows(sqlmock.NewRows([]string{"seq", "gtid"}).AddRow(12, "0-1-12"))
	seq, gtid, _, err := CDCPosition(ctx, conn, "replication_manager_schema", "cdc_position", "feed-aria")
	if err != nil || seq != 12 || gtid != "0-1-12" {
		t.Fatalf("%d %s %v", seq, gtid, err)
	}
	mock.ExpectExec(regexp.QuoteMeta("REPLACE INTO `replication_manager_schema`.`cdc_position` (`reader`, `seq`, `gtid`) VALUES (?, ?, ?)")).WithArgs("feed-myindex", int64(3), "0-1-3").WillReturnResult(sqlmock.NewResult(0, 1))
	if _, err := SaveCDCPosition(ctx, conn, "replication_manager_schema", "cdc_position", "feed-myindex", 3, "0-1-3"); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A fresh seed drops the CDC's own tables only: the prefix matched literally (cdc\_%), the other
// tables of the schema kept; on PostgreSQL the same in its catalog.
func TestDropTablesWithPrefix(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	x := sqlx.NewDb(db, "sqlmock")
	mock.ExpectQuery(regexp.QuoteMeta("SELECT TABLE_NAME FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_NAME LIKE ?")).WithArgs("replication_manager_schema", `cdc\_%`).WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow("cdc_position").AddRow("cdc_aria_dwh_t_stage_rows"))
	mock.ExpectExec(regexp.QuoteMeta("DROP TABLE IF EXISTS `replication_manager_schema`.`cdc_position`")).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta("DROP TABLE IF EXISTS `replication_manager_schema`.`cdc_aria_dwh_t_stage_rows`")).WillReturnResult(sqlmock.NewResult(0, 0))
	done, err := DropTablesWithPrefix(context.Background(), x, mariadb118, "replication_manager_schema", "cdc_")
	if err != nil || len(done) != 2 {
		t.Fatalf("%v %v", done, err)
	}
	// PostgreSQL (a CDC destination): its catalog, its quoting
	mock.ExpectQuery(regexp.QuoteMeta("SELECT table_name::text FROM information_schema.tables WHERE table_schema = $1 AND table_name LIKE $2")).WithArgs("replication_manager_schema", `cdc\_%`).WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow("cdc_position"))
	mock.ExpectExec(regexp.QuoteMeta(`DROP TABLE IF EXISTS "replication_manager_schema"."cdc_position"`)).WillReturnResult(sqlmock.NewResult(0, 0))
	if done, err := DropTablesWithPrefix(context.Background(), x, postgres17, "replication_manager_schema", "cdc_"); err != nil || len(done) != 1 {
		t.Fatalf("PostgreSQL: %v %v", done, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A reset drops the reader's row only, nothing when the position table is not there.
func TestDeleteCDCPosition(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	x := sqlx.NewDb(db, "sqlmock")
	exists := regexp.QuoteMeta("SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?")
	mock.ExpectQuery(exists).WithArgs("replication_manager_schema", "cdc_position").WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(0))
	if _, err := DeleteCDCPosition(context.Background(), x, "replication_manager_schema", "cdc_position", "feed"); err != nil {
		t.Fatal(err)
	}
	mock.ExpectQuery(exists).WithArgs("replication_manager_schema", "cdc_position").WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(1))
	mock.ExpectExec(regexp.QuoteMeta("DELETE FROM `replication_manager_schema`.`cdc_position` WHERE `reader` = ?")).WithArgs("feed-orders").WillReturnResult(sqlmock.NewResult(0, 1))
	if _, err := DeleteCDCPosition(context.Background(), x, "replication_manager_schema", "cdc_position", "feed-orders"); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A large key batch deletes through a join with a session temporary table of its keys (one
// eq_ref per key, whatever the statistics), named in the table's schema, dropped at the end; a
// small one keeps the OR list.
func TestDeleteRowsByKeyJoin(t *testing.T) {
	conn, mock := stagingConn(t)
	ctx := context.Background()
	keys := make([][]interface{}, deleteByKeyJoinMin)
	for i := range keys {
		keys[i] = []interface{}{int64(i), int64(1)}
	}
	mock.ExpectExec(regexp.QuoteMeta("CREATE TEMPORARY TABLE `dwh`.`replication_manager_delete_keys` (`replication_manager_seq` BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY, KEY (`a`, `b`)) ENGINE=InnoDB SELECT `a`, `b` FROM `dwh`.`sales` WHERE 1=0")).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO `dwh`.`replication_manager_delete_keys` (`a`, `b`) VALUES (?,?),(?,?)")).WillReturnResult(sqlmock.NewResult(0, int64(len(keys))))
	mock.ExpectExec(regexp.QuoteMeta("DELETE `dwh`.`sales` FROM `dwh`.`sales` JOIN `dwh`.`replication_manager_delete_keys` AS k ON `dwh`.`sales`.`a` <=> k.`a` AND `dwh`.`sales`.`b` <=> k.`b`")).WillReturnResult(sqlmock.NewResult(0, 3))
	mock.ExpectExec(regexp.QuoteMeta("DROP TEMPORARY TABLE IF EXISTS `dwh`.`replication_manager_delete_keys`")).WillReturnResult(sqlmock.NewResult(0, 0))
	if _, err := DeleteRowsByKeyJoin(ctx, conn, "dwh", "sales", []string{"a", "b"}, keys); err != nil {
		t.Fatal(err)
	}
	mock.ExpectExec(regexp.QuoteMeta("DELETE FROM `dwh`.`sales` WHERE (`a` = ? AND `b` = ?)")).WillReturnResult(sqlmock.NewResult(0, 1))
	if _, err := DeleteRowsByKeyJoin(ctx, conn, "dwh", "sales", []string{"a", "b"}, keys[:1]); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Keys go in as few INSERTs as the placeholder limit allows, never one per key.
func TestInsertKeysChunks(t *testing.T) {
	conn, mock := stagingConn(t)
	ctx := context.Background()
	n := insertKeysArgsMax/2 + 1 // two columns: one key past one statement
	keys := make([][]interface{}, n)
	for i := range keys {
		keys[i] = []interface{}{int64(i), int64(1)}
	}
	mock.ExpectExec(regexp.QuoteMeta("INSERT IGNORE INTO `stg`.`k` (`a`, `b`) VALUES (?,?),")).WillReturnResult(sqlmock.NewResult(0, int64(n-1)))
	mock.ExpectExec(regexp.QuoteMeta("INSERT IGNORE INTO `stg`.`k` (`a`, `b`) VALUES (?,?)")).WillReturnResult(sqlmock.NewResult(0, 1))
	if _, err := InsertIgnoreKeys(ctx, conn, "stg", "k", []string{"a", "b"}, keys); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// The set-based delete: one join on the keys table, = for source keys, <=> when NULLs match.
func TestDeleteRowsJoinTable(t *testing.T) {
	conn, mock := stagingConn(t)
	ctx := context.Background()
	mock.ExpectExec(regexp.QuoteMeta("DELETE `dwh`.`sales` FROM `dwh`.`sales` JOIN `stg`.`sk` AS k ON `dwh`.`sales`.`ol_w_id` = k.`ol_w_id` AND `dwh`.`sales`.`ol_o_id` = k.`ol_o_id`")).WillReturnResult(sqlmock.NewResult(0, 2))
	if _, err := DeleteRowsJoinTable(ctx, conn, "dwh", "sales", "stg", "sk", []string{"ol_w_id", "ol_o_id"}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := DeleteRowsJoinTable(ctx, conn, "dwh", "sales", "stg", "sk", nil, false); err == nil {
		t.Fatal("no column must be refused")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}


// TableHasRows: one row read at most, an empty table is no error.
func TestTableHasRows(t *testing.T) {
	conn, mock := stagingConn(t)
	ctx := context.Background()
	mock.ExpectQuery(regexp.QuoteMeta("SELECT 1 FROM `dwh`.`sales` LIMIT 1")).WillReturnRows(sqlmock.NewRows([]string{"1"}))
	if has, _, err := TableHasRows(ctx, conn, "dwh", "sales"); err != nil || has {
		t.Fatalf("empty: %v %v", has, err)
	}
	mock.ExpectQuery(regexp.QuoteMeta("SELECT 1 FROM `dwh`.`sales` LIMIT 1")).WillReturnRows(sqlmock.NewRows([]string{"1"}).AddRow(1))
	if has, _, err := TableHasRows(ctx, conn, "dwh", "sales"); err != nil || !has {
		t.Fatalf("filled: %v %v", has, err)
	}
}

// An OR list of keys is a tree as deep as its keys in DuckDB's optimizer: 1000 keys in one DELETE
// overflowed the server's connection thread stack and killed MariaDB (12.3.4, ha_duckdb). Whatever
// the caller's batch, one statement names DeleteRowsByKeyOrMax keys at most.
func TestDeleteRowsByKeyBoundsItsOrList(t *testing.T) {
	var ors []int
	raw, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherFunc(func(expected, actual string) error {
		if !strings.HasPrefix(actual, "DELETE FROM `dwh`.`sales` WHERE ") {
			return fmt.Errorf("unexpected %q", actual)
		}
		ors = append(ors, strings.Count(actual, " OR ")+1)
		return nil
	})))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	conn, err := sqlx.NewDb(raw, "mysql").Connx(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	n := 2*DeleteRowsByKeyOrMax + 50
	keys := make([][]interface{}, n)
	for i := range keys {
		keys[i] = []interface{}{int64(i), int64(i % 7)}
	}
	for i := 0; i < 3; i++ {
		mock.ExpectExec("DELETE").WillReturnResult(sqlmock.NewResult(0, 1))
	}
	if q, err := DeleteRowsByKey(context.Background(), conn, "dwh", "sales", []string{"a", "b"}, keys); err != nil {
		t.Fatalf("%v (%s)", err, q)
	}
	if len(ors) != 3 || ors[0] != DeleteRowsByKeyOrMax || ors[1] != DeleteRowsByKeyOrMax || ors[2] != 50 {
		t.Fatalf("keys per statement %v, want %d, %d, 50", ors, DeleteRowsByKeyOrMax, DeleteRowsByKeyOrMax)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
