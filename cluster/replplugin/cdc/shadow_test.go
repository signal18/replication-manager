// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"context"
	"regexp"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/signal18/replication-manager/cluster/replplugin/wire"
)

// A reload's checkpoints go to the shadow: the init's parts and the delta of the table being
// reloaded, the other tables as they are.
func TestShadowRouting(t *testing.T) {
	done := &wire.Applied{Shadows: map[string]string{wire.InitKey("i@1", "dwh", "t"): "t_reseed"}}
	a := &applier{}
	in := []wire.TableFiles{{Schema: "dwh", Table: "t"}, {Schema: "dwh", Table: "u"}}
	out := a.toShadows(in, done)
	if out[0].Table != "t_reseed" || out[1].Table != "u" || in[0].Table != "t" {
		t.Fatalf("%+v (the checkpoint's own tables untouched: %+v)", out, in)
	}
	if p := intoShadow(in[:1], "t_reseed"); p[0].Table != "t_reseed" || in[0].Table != "t" {
		t.Fatal(p, in)
	}
	if p := intoShadow(in, ""); p[0].Table != "t" {
		t.Fatal(p)
	}
	if ShadowTableName("t") != "t_reseed" || shadowOldName("t") != "t_reseed_old" {
		t.Fatal("names")
	}
}

// The swap once caught up: one RENAME TABLE (the live table never missing), the old table dropped,
// the shadow forgotten; a shadow whose init is not done stays. At a process's start (goneOnly), a
// shadow still on the target is kept, one already swapped (a stop between the RENAME and the
// position) only has its old table dropped.
func TestSwapShadows(t *testing.T) {
	db, _, mock := mockConn(t)
	k1, k2 := wire.InitKey("i@1", "dwh", "t"), wire.InitKey("j@1", "dwh", "u")
	done := &wire.Applied{Inits: map[string]string{k1: "0-1-5"}, Shadows: map[string]string{k1: "t_reseed", k2: "u_reseed"}}
	a := &applier{dest: InnoDB{}}
	mock.ExpectExec("SET SESSION sql_mode").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery("information_schema.COLUMNS").WithArgs("dwh", "t_reseed").WillReturnRows(sqlmock.NewRows([]string{"COLUMN_NAME"}).AddRow("id"))
	mock.ExpectExec(regexp.QuoteMeta("RENAME TABLE `dwh`.`t` TO `dwh`.`t_reseed_old`, `dwh`.`t_reseed` TO `dwh`.`t`")).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta("DROP TABLE IF EXISTS `dwh`.`t_reseed_old`")).WillReturnResult(sqlmock.NewResult(0, 0))
	swapped, err := a.swapShadows(context.Background(), db, done, false)
	if err != nil || !swapped {
		t.Fatal(swapped, err)
	}
	if _, ok := done.Shadows[k1]; ok || done.Shadows[k2] != "u_reseed" {
		t.Fatalf("shadows %v", done.Shadows)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	// goneOnly: the shadow still there is kept; the one gone has its old table dropped
	done = &wire.Applied{Inits: map[string]string{k1: "0-1-5", k2: "0-1-5"}, Shadows: map[string]string{k1: "t_reseed"}}
	mock.ExpectExec("SET SESSION sql_mode").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery("information_schema.COLUMNS").WithArgs("dwh", "t_reseed").WillReturnRows(sqlmock.NewRows([]string{"COLUMN_NAME"}).AddRow("id"))
	if swapped, err := a.swapShadows(context.Background(), db, done, true); err != nil || swapped || done.Shadows[k1] == "" {
		t.Fatal(swapped, err, done.Shadows)
	}
	mock.ExpectExec("SET SESSION sql_mode").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery("information_schema.COLUMNS").WithArgs("dwh", "t_reseed").WillReturnRows(sqlmock.NewRows([]string{"COLUMN_NAME"}))
	mock.ExpectExec(regexp.QuoteMeta("DROP TABLE IF EXISTS `dwh`.`t_reseed_old`")).WillReturnResult(sqlmock.NewResult(0, 0))
	if swapped, err := a.swapShadows(context.Background(), db, done, true); err != nil || !swapped || len(done.Shadows) != 0 {
		t.Fatal(swapped, err, done.Shadows)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A reload loads a shadow only into a live table holding rows; never with the switch off, never
// for a table-mode destination of other columns (refused, never replaced).
func TestUseShadow(t *testing.T) {
	db, conn, mock := mockConn(t)
	e := wire.SchemaElement{Index: "i@1", Mode: wire.IndexModeTable, Schema: "dwh", Table: "t", Columns: []wire.Column{{Name: "id"}, {Name: "v"}}}
	a := &applier{dest: InnoDB{}}
	cols := func(names ...string) *sqlmock.Rows {
		r := sqlmock.NewRows([]string{"COLUMN_NAME"})
		for _, n := range names {
			r.AddRow(n)
		}
		return r
	}
	mock.ExpectQuery("information_schema.COLUMNS").WillReturnRows(cols("id", "v"))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT 1 FROM `dwh`.`t` LIMIT 1")).WillReturnRows(sqlmock.NewRows([]string{"1"}).AddRow(1))
	if ok, err := a.useShadow(context.Background(), conn, db, e); err != nil || !ok {
		t.Fatal("a live table with rows: a shadow", ok, err)
	}
	mock.ExpectQuery("information_schema.COLUMNS").WillReturnRows(cols())
	if ok, err := a.useShadow(context.Background(), conn, db, e); err != nil || ok {
		t.Fatal("no live table: none", ok, err)
	}
	mock.ExpectQuery("information_schema.COLUMNS").WillReturnRows(cols("id", "w"))
	if ok, err := a.useShadow(context.Background(), conn, db, e); err != nil || ok {
		t.Fatal("a table-mode table of other columns: none", ok, err)
	}
	a.cfg.NoShadow = true
	if ok, err := a.useShadow(context.Background(), conn, db, e); err != nil || ok {
		t.Fatal("switched off", ok, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
