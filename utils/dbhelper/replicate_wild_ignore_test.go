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

// cdcRule is the CDC tables' wild ignore rule, its _ escaped
const cdcRule = `replication_manager_schema.cdc\_%`

// A channel's filter list grows by the new pattern once, the client's own rules kept in order.
func TestMergeIgnoreList(t *testing.T) {
	for _, tc := range []struct{ current, want string }{
		{"", cdcRule},
		{"app.tmp%", "app.tmp%," + cdcRule},
		{"app.tmp%, " + cdcRule, "app.tmp%," + cdcRule},
		{"REPLICATION_MANAGER_SCHEMA.CDC\\_%", "REPLICATION_MANAGER_SCHEMA.CDC\\_%"},
	} {
		if got := MergeIgnoreList(tc.current, cdcRule); got != tc.want {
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
	mock.ExpectExec(regexp.QuoteMeta("SET GLOBAL replicate_wild_ignore_table = 'app.tmp%,replication_manager_schema.cdc\\\\_%'")).WillReturnResult(sqlmock.NewResult(0, 0))
	got, _, err := AddChannelReplicateWildIgnoreTable(context.Background(), sqlx.NewDb(db, "sqlmock"), maria, "parent", cdcRule)
	if err != nil || got != "app.tmp%,"+cdcRule {
		t.Fatalf("%q %v", got, err)
	}
	// already there: nothing set again
	mock.ExpectExec(regexp.QuoteMeta("SET @@default_master_connection = ''")).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT @@GLOBAL.replicate_wild_ignore_table")).WillReturnRows(sqlmock.NewRows([]string{"v"}).AddRow(cdcRule))
	if got, _, err := AddChannelReplicateWildIgnoreTable(context.Background(), sqlx.NewDb(db, "sqlmock"), maria, "", cdcRule); err != nil || got != cdcRule {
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
