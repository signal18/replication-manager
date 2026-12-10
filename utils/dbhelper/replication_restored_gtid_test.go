package dbhelper

import (
	"context"
	"errors"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/utils/version"
)

// A server restored from a physical backup takes the backup's GTID as its whole state: MariaDB its
// binlog state (the Gtid_list of its first binlog, which a reader at that GTID needs once the server
// is promoted) then its replica position; MySQL GTID_PURGED; PostgreSQL nothing (T23).
func TestSetRestoredGTIDState(t *testing.T) {
	maria, _ := version.NewVersionFromString("MariaDB", "11.8.9-MariaDB")
	mysql, _ := version.NewVersionFromString("MySQL", "8.4.11")
	pg, _ := version.NewVersionFromString("PostgreSQL", "PostgreSQL 17.11")

	db, mock := freshMock(t)
	mock.ExpectExec(regexp.QuoteMeta("SET GLOBAL gtid_binlog_state = '0-1-1004338'")).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta("SET GLOBAL gtid_slave_pos = ?")).WithArgs("0-1-1004338").WillReturnResult(sqlmock.NewResult(0, 0))
	if qs, err := SetRestoredGTIDState(db, maria, "0-1-1004338", ""); err != nil || len(qs) != 2 {
		t.Fatalf("%v %v", qs, err)
	}
	mock.ExpectExec(regexp.QuoteMeta("SET @@GLOBAL.GTID_PURGED = 'a5ce0000-0000-4000-8000-00000000b005:1-2'")).WillReturnResult(sqlmock.NewResult(0, 0))
	if _, err := SetRestoredGTIDState(db, mysql, "a5ce0000-0000-4000-8000-00000000b005:1-2", "ignored"); err != nil {
		t.Fatal(err)
	}
	if _, err := SetRestoredGTIDState(db, pg, "x", ""); !errors.Is(err, ErrReplicaPositionPostgreSQL) {
		t.Fatal(err)
	}
	// the source's state recorded with the backup: a former master of the domain kept, the backup's
	// GTID last in its domain
	mock.ExpectExec(regexp.QuoteMeta("SET GLOBAL gtid_binlog_state = '1-11-64590,1-22-64604'")).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta("SET GLOBAL gtid_slave_pos = ?")).WithArgs("1-22-64604").WillReturnResult(sqlmock.NewResult(0, 0))
	if _, err := SetRestoredGTIDState(db, maria, "1-22-64604", "1-11-64590,1-22-64600"); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// The state recorded at a backup's start merged with the backup's own GTID (later): every pair of
// domain and server_id kept, the backup's GTID replacing its pair and last in its domain.
func TestMergeGTIDBinlogState(t *testing.T) {
	for _, c := range []struct{ recorded, last, want string }{
		{"", "0-1-10", "0-1-10"},
		{"0-1-5", "0-1-10", "0-1-10"},
		{"1-11-64590,1-22-64600", "1-22-64604", "1-11-64590,1-22-64604"},
		{"0-7-3,1-11-64590,1-22-64600", "0-7-9,1-22-64604", "1-11-64590,0-7-9,1-22-64604"},
		{" 0-1-5 , 2-3-4 ", "0-1-6", "2-3-4,0-1-6"},
	} {
		if got := MergeGTIDBinlogState(c.recorded, c.last); got != c.want {
			t.Errorf("Merge(%q, %q) = %q, want %q", c.recorded, c.last, got, c.want)
		}
	}
}

// The source's whole binlog state: MariaDB reads it, MySQL and PostgreSQL send nothing (T23).
func TestGetGTIDBinlogState(t *testing.T) {
	maria, _ := version.NewVersionFromString("MariaDB", "11.8.9-MariaDB")
	mysql, _ := version.NewVersionFromString("MySQL", "8.4.11")
	pg, _ := version.NewVersionFromString("PostgreSQL", "PostgreSQL 17.11")
	db, mock := freshMock(t)
	mock.ExpectQuery(regexp.QuoteMeta("SELECT @@GLOBAL.gtid_binlog_state")).WillReturnRows(sqlmock.NewRows([]string{"s"}).AddRow("1-11-64590,1-22-64604"))
	if s, _, err := GetGTIDBinlogState(db, maria); err != nil || s != "1-11-64590,1-22-64604" {
		t.Fatalf("%q %v", s, err)
	}
	for _, v := range []*version.Version{mysql, pg} {
		if s, q, err := GetGTIDBinlogState(db, v); s != "" || q != "" || err != nil {
			t.Fatalf("%q %q %v", s, q, err)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// DropTable on a PostgreSQL target quotes its way (a CDC work table dropped at an index's reload),
// MariaDB with backticks (T23).
func TestDropTableEngines(t *testing.T) {
	maria, _ := version.NewVersionFromString("MariaDB", "11.8.9-MariaDB")
	pg, _ := version.NewVersionFromString("PostgreSQL", "PostgreSQL 17.11")
	db, mock := freshMock(t)
	mock.ExpectExec(regexp.QuoteMeta(`DROP TABLE IF EXISTS "replication_manager_schema"."cdc_w"`)).WillReturnResult(sqlmock.NewResult(0, 0))
	if q, err := DropTable(context.Background(), db, pg, "replication_manager_schema", "cdc_w"); err != nil {
		t.Fatal(q, err)
	}
	mock.ExpectExec(regexp.QuoteMeta("DROP TABLE IF EXISTS `replication_manager_schema`.`cdc_w`")).WillReturnResult(sqlmock.NewResult(0, 0))
	if q, err := DropTable(context.Background(), db, maria, "replication_manager_schema", "cdc_w"); err != nil {
		t.Fatal(q, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// The partitions below a RANGE table's first one, split off it: MariaDB one REORGANIZE, the first
// keeping its bound; PostgreSQL detached, made again from MINVALUE, its rows put back (T23).
func TestSplitFirstRangePartition(t *testing.T) {
	first := RangePartition{Name: "p20261209", LessThan: "2026-12-10"}
	lower := []RangePartition{{Name: "p20261207", LessThan: "2026-12-08"}, {Name: "p20261208", LessThan: "2026-12-09"}}
	db, mock := freshMock(t)
	c, err := sqlx.NewDb(db.DB, "mysql").Connx(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectExec(regexp.QuoteMeta("ALTER TABLE `dwh`.`sales` REORGANIZE PARTITION `p20261209` INTO (PARTITION `p20261207` VALUES LESS THAN ('2026-12-08'), PARTITION `p20261208` VALUES LESS THAN ('2026-12-09'), PARTITION `p20261209` VALUES LESS THAN ('2026-12-10'))")).WillReturnResult(sqlmock.NewResult(0, 0))
	if q, err := SplitFirstRangePartition(context.Background(), c, "dwh", "sales", false, first, lower); err != nil {
		t.Fatal(q, err)
	}
	if _, err := SplitFirstRangePartition(context.Background(), c, "dwh", "sales", false, first, nil); err == nil {
		t.Fatal("nothing to split off")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	pdb, pmock := freshMock(t)
	pc, err := sqlx.NewDb(pdb.DB, "postgres").Connx(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	pmock.ExpectExec("BEGIN").WillReturnResult(sqlmock.NewResult(0, 0))
	for _, q := range []string{
		`ALTER TABLE "dwh"."sales" DETACH PARTITION "dwh"."sales_p20261209"`,
		`ALTER TABLE "dwh"."sales_p20261209" RENAME TO "sales_p20261209__split"`,
		`CREATE TABLE "dwh"."sales_p20261207" PARTITION OF "dwh"."sales" FOR VALUES FROM (MINVALUE) TO ('2026-12-08')`,
		`CREATE TABLE "dwh"."sales_p20261208" PARTITION OF "dwh"."sales" FOR VALUES FROM ('2026-12-08') TO ('2026-12-09')`,
		`CREATE TABLE "dwh"."sales_p20261209" PARTITION OF "dwh"."sales" FOR VALUES FROM ('2026-12-09') TO ('2026-12-10')`,
		`INSERT INTO "dwh"."sales" SELECT * FROM "dwh"."sales_p20261209__split"`,
		`DROP TABLE "dwh"."sales_p20261209__split"`,
		"COMMIT",
	} {
		pmock.ExpectExec(regexp.QuoteMeta(q)).WillReturnResult(sqlmock.NewResult(0, 0))
	}
	if q, err := SplitFirstRangePartition(context.Background(), pc, "dwh", "sales", false, first, lower); err != nil {
		t.Fatal(q, err)
	}
	if err := pmock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A PostgreSQL shared front view whose comment names its slices but reads a version switched out
// (a view binds to its tables, not to their names) is made again; one reading them is kept.
func TestSyncSharedFrontViewPostgresAfterSwitch(t *testing.T) {
	db, mock := freshMock(t)
	c, err := sqlx.NewDb(db.DB, "postgres").Connx(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	tables := []string{"orders2_s1", "orders2_s2"}
	comment := sharedFrontViewComment(tables)
	mock.ExpectQuery("SELECT c.relkind").WillReturnRows(sqlmock.NewRows([]string{"k", "c"}).AddRow("v", comment))
	mock.ExpectQuery("SELECT DISTINCT t.relname").WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow("orders2_s1_c7b8c3bdcb2e4a0297aa675178f36761").AddRow("orders2_s2"))
	mock.ExpectExec("BEGIN").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta(`DROP VIEW IF EXISTS "cdcver_pg"."orders2"`)).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta(`CREATE VIEW "cdcver_pg"."orders2" AS SELECT * FROM "cdcver_pg"."orders2_s1" UNION ALL SELECT * FROM "cdcver_pg"."orders2_s2"`)).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("COMMENT ON VIEW").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("COMMIT").WillReturnResult(sqlmock.NewResult(0, 0))
	if made, q, err := SyncSharedFrontViewPostgres(context.Background(), c, "cdcver_pg", "orders2", tables); err != nil || !made {
		t.Fatal(made, q, err)
	}
	mock.ExpectQuery("SELECT c.relkind").WillReturnRows(sqlmock.NewRows([]string{"k", "c"}).AddRow("v", comment))
	mock.ExpectQuery("SELECT DISTINCT t.relname").WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow("orders2_s1").AddRow("orders2_s2"))
	if made, q, err := SyncSharedFrontViewPostgres(context.Background(), c, "cdcver_pg", "orders2", tables); err != nil || made {
		t.Fatal(made, q, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
