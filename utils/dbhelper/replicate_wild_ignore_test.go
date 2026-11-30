// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package dbhelper

import (
	"context"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/utils/version"
)

// A channel's filter list grows by the new pattern once, the client's own rules kept in order.
func TestMergeIgnoreList(t *testing.T) {
	for _, tc := range []struct{ current, want string }{
		{"", "replication_manager_staging.%"},
		{"app.tmp%", "app.tmp%,replication_manager_staging.%"},
		{"app.tmp%, replication_manager_staging.%", "app.tmp%,replication_manager_staging.%"},
		{"REPLICATION_MANAGER_STAGING.%", "REPLICATION_MANAGER_STAGING.%"},
	} {
		if got := MergeIgnoreList(tc.current, "replication_manager_staging.%"); got != tc.want {
			t.Errorf("%q: %q, want %q", tc.current, got, tc.want)
		}
	}
}

// The pattern goes on the channel's own filter (default_master_connection), appended to what is
// there, once; MySQL and PostgreSQL are refused (MariaDB's per-channel filters).
func TestAddChannelReplicateWildIgnoreTable(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	maria, _ := version.NewVersion("MariaDB", 13, 0, 2)
	mock.ExpectExec(regexp.QuoteMeta("SET @@default_master_connection = 'parent'")).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT @@GLOBAL.replicate_wild_ignore_table")).WillReturnRows(sqlmock.NewRows([]string{"v"}).AddRow("app.tmp%"))
	mock.ExpectExec(regexp.QuoteMeta("SET GLOBAL replicate_wild_ignore_table = 'app.tmp%,replication_manager_staging.%'")).WillReturnResult(sqlmock.NewResult(0, 0))
	got, _, err := AddChannelReplicateWildIgnoreTable(context.Background(), sqlx.NewDb(db, "sqlmock"), maria, "parent", "replication_manager_staging.%")
	if err != nil || got != "app.tmp%,replication_manager_staging.%" {
		t.Fatalf("%q %v", got, err)
	}
	// already there: nothing set again
	mock.ExpectExec(regexp.QuoteMeta("SET @@default_master_connection = ''")).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT @@GLOBAL.replicate_wild_ignore_table")).WillReturnRows(sqlmock.NewRows([]string{"v"}).AddRow("replication_manager_staging.%"))
	if got, _, err := AddChannelReplicateWildIgnoreTable(context.Background(), sqlx.NewDb(db, "sqlmock"), maria, "", "replication_manager_staging.%"); err != nil || got != "replication_manager_staging.%" {
		t.Fatalf("idempotent: %q %v", got, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	for _, v := range []*version.Version{{Flavor: "MySQL", Major: 8, Minor: 4}, {Flavor: "PostgreSQL", Major: 16}} {
		if _, _, err := AddChannelReplicateWildIgnoreTable(context.Background(), sqlx.NewDb(db, "sqlmock"), v, "parent", "x.%"); err == nil {
			t.Errorf("%s: per-channel filters are MariaDB's", v.Flavor)
		}
	}
}
