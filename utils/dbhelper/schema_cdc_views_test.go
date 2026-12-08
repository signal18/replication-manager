// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package dbhelper

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
)

// A version's front views: found through pg_depend on PostgreSQL, none on MariaDB (its views
// follow the name, no query); a view's table repointed as a whole identifier only (T23).
func TestDependentViewsAndRepoint(t *testing.T) {
	ctx := context.Background()
	my, mymock := versionConn(t, "mysql")
	if v, q, err := DependentViews(ctx, my, "dwh", "t"); v != nil || q != "" || err != nil {
		t.Fatal("MariaDB: none, no query", v, q, err)
	}
	if objs, q, err := BlockingObjects(ctx, my, "dwh", "t"); objs != nil || q != "" || err != nil {
		t.Fatal("MariaDB: none, no query", objs, q, err)
	}
	if _, err := RenameTables(ctx, my, "dwh", []TableRename{{From: "a", To: "b"}}, "CREATE OR REPLACE VIEW x AS SELECT 1"); err == nil {
		t.Fatal("MariaDB: statements after a RENAME refused")
	}
	if err := mymock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}

	pg, mock := versionConn(t, "postgres")
	old := "sales_pg_2f51879a7b1349319947297417297fda"
	def := " SELECT " + old + ".ol_w_id, count(*) AS count\n   FROM dwh." + old + "\n  JOIN dwh.sales_pg_cube_x x ON true\n  GROUP BY " + old + ".ol_w_id;"
	mock.ExpectQuery("pg_rewrite").WithArgs("dwh", old).WillReturnRows(sqlmock.NewRows([]string{"schema", "name", "definition"}).AddRow("dwh", "sales_pg_cube_wh", def))
	mock.ExpectExec("BEGIN").WillReturnResult(sqlmock.NewResult(0, 0))
	want := `CREATE OR REPLACE VIEW "dwh"."sales_pg_cube_wh" AS SELECT "sales_pg".ol_w_id, count(*) AS count
   FROM "dwh"."sales_pg"
  JOIN dwh.sales_pg_cube_x x ON true
  GROUP BY "sales_pg".ol_w_id`
	mock.ExpectExec(regexp.QuoteMeta(want)).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("COMMIT").WillReturnResult(sqlmock.NewResult(0, 0))
	if _, err := RepointViews(ctx, pg, "dwh", old, "sales_pg"); err != nil {
		t.Fatal(err)
	}
	// the switch: the front's views read before the renames, made again in their transaction as they are
	st, err := ViewRepointStatements([]DependentView{{Schema: "dwh", Name: "v", Definition: " SELECT t.a\n   FROM dwh.t;"}}, "dwh", "t", "t")
	if err != nil || len(st) != 1 || st[0] != `CREATE OR REPLACE VIEW "dwh"."v" AS SELECT t.a`+"\n   FROM dwh.t" {
		t.Fatal(st, err)
	}
	mock.ExpectExec("BEGIN").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta(`ALTER TABLE "dwh"."t" RENAME TO "t_old"`)).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta(`ALTER TABLE "dwh"."t_new" RENAME TO "t"`)).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta(st[0])).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("COMMIT").WillReturnResult(sqlmock.NewResult(0, 0))
	if _, err := RenameTables(ctx, pg, "dwh", []TableRename{{From: "t", To: "t_old"}, {From: "t_new", To: "t"}}, st...); err != nil {
		t.Fatal(err)
	}
	// a view that cannot be made again: the whole switch rolled back, nothing renamed
	mock.ExpectExec("BEGIN").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("ALTER TABLE").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("CREATE OR REPLACE VIEW").WillReturnError(errors.New("cannot change name of view column"))
	mock.ExpectExec("ROLLBACK").WillReturnResult(sqlmock.NewResult(0, 0))
	if _, err := RenameTables(ctx, pg, "dwh", []TableRename{{From: "t", To: "t_old"}}, st...); err == nil {
		t.Fatal("a failed view fails the switch")
	}
	mock.ExpectQuery("pg_describe_object").WithArgs("dwh", old).WillReturnRows(sqlmock.NewRows([]string{"object"}).AddRow("rule _RETURN on view dwh.mine"))
	if objs, _, err := BlockingObjects(ctx, pg, "dwh", old); err != nil || len(objs) != 1 || !strings.Contains(objs[0], "dwh.mine") {
		t.Fatal(objs, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	// never part of a longer identifier
	if got := repointIdentifier(`SELECT x FROM dwh.t_p1, t_x, "t", t`, "dwh", "t", "n"); got != `SELECT x FROM dwh.t_p1, t_x, "n", "n"` {
		t.Fatal(got)
	}
}
