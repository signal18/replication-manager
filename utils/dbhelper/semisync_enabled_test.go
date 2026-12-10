// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package dbhelper

import (
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/utils/version"
)

// The semi-sync switches per engine (T23): MariaDB the master/slave names, MySQL 8.0.26+ the
// source/replica names, PostgreSQL nothing sent, no error.
func TestSetSemiSyncEnabledEngines(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	x := sqlx.NewDb(db, "mysql")
	pg := &version.Version{Flavor: "PostgreSQL"}
	if q, err := SetSemiSyncMasterEnabled(x, pg, false); q != "" || err != nil {
		t.Fatalf("PostgreSQL master: %q %v", q, err)
	}
	if q, err := SetSemiSyncSlaveEnabled(x, pg, false); q != "" || err != nil {
		t.Fatalf("PostgreSQL slave: %q %v", q, err)
	}
	mock.ExpectExec("SET GLOBAL rpl_semi_sync_master_enabled=").WillReturnResult(sqlmock.NewResult(0, 0))
	if _, err := SetSemiSyncMasterEnabled(x, &version.Version{Flavor: "MariaDB"}, true); err != nil {
		t.Fatal(err)
	}
	my, _ := version.NewVersionFromString("MySQL", "8.4.3")
	mock.ExpectExec("SET GLOBAL rpl_semi_sync_source_enabled=").WillReturnResult(sqlmock.NewResult(0, 0))
	if _, err := SetSemiSyncMasterEnabled(x, my, true); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
