// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package dbhelper

import (
	"errors"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/utils/version"
)

// #1999: the ALTER names the quoted table and a checked engine; PostgreSQL is refused.
func TestAlterTableEngine(t *testing.T) {
	raw, mock, _ := sqlmock.New()
	db := sqlx.NewDb(raw, "mysql")
	ver := &version.Version{Flavor: "MariaDB", Major: 11, Minor: 8}
	mock.ExpectExec(regexp.QuoteMeta("ALTER TABLE `shop`.`orders` ENGINE=Aria")).WillReturnResult(sqlmock.NewResult(0, 0))
	if q, err := AlterTableEngine(db, ver, "shop", "orders", "Aria"); err != nil || q != "ALTER TABLE `shop`.`orders` ENGINE=Aria" {
		t.Fatalf("got %q, %v", q, err)
	}
	if _, err := AlterTableEngine(db, ver, "shop", "orders", "Aria; DROP TABLE x"); err == nil {
		t.Fatal("an engine name with SQL in it must be refused")
	}
	if _, err := AlterTableEngine(db, &version.Version{Flavor: "PostgreSQL", Major: 17}, "s", "t", "Aria"); !errors.Is(err, ErrNoStorageEngine) {
		t.Fatalf("PostgreSQL must be refused, got %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestGetTablesByEngineFilters(t *testing.T) {
	raw, mock, _ := sqlmock.New()
	db := sqlx.NewDb(raw, "mysql")
	ver := &version.Version{Flavor: "MariaDB", Major: 11, Minor: 8}
	mock.ExpectQuery(`UPPER\(t.ENGINE\) = UPPER\(\?\) AND t.TABLE_SCHEMA = \? ORDER BY`).WithArgs("InnoDB", "shop").
		WillReturnRows(sqlmock.NewRows([]string{"s", "t", "e", "b", "fk"}).AddRow("shop", "orders", "InnoDB", 16384, true).AddRow("shop", "carts", "InnoDB", 0, false))
	got, _, err := GetTablesByEngine(db, ver, "InnoDB", "shop", "")
	if err != nil || len(got) != 2 || !got[0].ForeignKey || got[1].ForeignKey || got[0].Bytes != 16384 {
		t.Fatalf("got %+v, %v", got, err)
	}
	// #2015: replication_manager_schema excluded, unless it is the schema asked
	mock.ExpectQuery(`'performance_schema','replication_manager_schema'\) AND UPPER`).WithArgs("Columnstore").
		WillReturnRows(sqlmock.NewRows([]string{"s", "t", "e", "b", "fk"}))
	if _, _, err := GetTablesByEngine(db, ver, "Columnstore", "", ""); err != nil {
		t.Fatal(err)
	}
	mock.ExpectQuery(`'performance_schema'\) AND UPPER\(t.ENGINE\) = UPPER\(\?\) AND t.TABLE_SCHEMA = \?`).WithArgs("Columnstore", "replication_manager_schema").
		WillReturnRows(sqlmock.NewRows([]string{"s", "t", "e", "b", "fk"}).AddRow("replication_manager_schema", "sbtest1", "Columnstore", 0, false))
	if got, _, err := GetTablesByEngine(db, ver, "Columnstore", "replication_manager_schema", ""); err != nil || len(got) != 1 {
		t.Fatalf("got %+v, %v", got, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// the S3 engine of a target: its support then its bucket and host; PostgreSQL refused.
func TestGetS3EngineBackend(t *testing.T) {
	raw, mock, _ := sqlmock.New()
	db := sqlx.NewDb(raw, "mysql")
	ver := &version.Version{Flavor: "MariaDB", Major: 11, Minor: 8}
	mock.ExpectQuery(regexp.QuoteMeta("SELECT SUPPORT FROM information_schema.ENGINES")).WithArgs("S3").
		WillReturnRows(sqlmock.NewRows([]string{"SUPPORT"}).AddRow("YES"))
	mock.ExpectQuery(regexp.QuoteMeta("SHOW GLOBAL VARIABLES WHERE Variable_name IN ('s3_bucket','s3_host_name','s3_access_key')")).
		WillReturnRows(sqlmock.NewRows([]string{"Variable_name", "Value"}).AddRow("s3_bucket", "cdc").AddRow("s3_host_name", "s3.example.com").AddRow("s3_access_key", "*****"))
	b, _, err := GetS3EngineBackend(db, ver)
	if err != nil || !b.Loaded() || b.Bucket != "cdc" || b.HostName != "s3.example.com" || !b.AccessKey || b.Unconfigured() {
		t.Fatalf("got %+v, %v", b, err)
	}
	// no engine: no row in ENGINES, no variable
	mock.ExpectQuery(regexp.QuoteMeta("SELECT SUPPORT FROM information_schema.ENGINES")).WithArgs("S3").
		WillReturnRows(sqlmock.NewRows([]string{"SUPPORT"}))
	mock.ExpectQuery(regexp.QuoteMeta("SHOW GLOBAL VARIABLES")).WillReturnRows(sqlmock.NewRows([]string{"Variable_name", "Value"}))
	if b, _, err := GetS3EngineBackend(db, ver); err != nil || b.Loaded() || b.Bucket != "" {
		t.Fatalf("got %+v, %v", b, err)
	}
	if !(S3EngineBackend{Support: "YES", Bucket: "MariaDB", HostName: "s3.amazonaws.com"}).Unconfigured() {
		t.Fatal("MariaDB's defaults with no key are an unconfigured backend")
	}
	if _, _, err := GetS3EngineBackend(db, &version.Version{Flavor: "PostgreSQL", Major: 17}); !errors.Is(err, ErrNoStorageEngine) {
		t.Fatalf("PostgreSQL must be refused, got %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
