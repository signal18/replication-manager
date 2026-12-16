// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"context"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/cluster/replplugin/wire"
)

// A capture source's DDL that it does not carry (Reason) pauses only the table of the rules it
// touches, under the destination's name; the delta of that table is no longer applied, the
// others go on; the pause survives prunePaused (it is not an index).
func TestDDLReasonPausesOnlyItsTable(t *testing.T) {
	cfg := wire.Config{Rules: []wire.Rule{{Schema: "app", Tables: []string{"*"}}}, SchemaMap: map[string]string{"app": "app_copy"}}
	a := &applier{dest: InnoDB{}, cfg: cfg}
	var done wire.Applied
	e := wire.DDLElement{Statement: "ALTER TABLE t1 ALTER COLUMN v TYPE varchar(10)", Tables: []string{"app.t1"}, Reason: "a narrowing type change"}
	if err := a.applyDDL(context.Background(), nil, e, &done); err != nil {
		t.Fatal(err)
	}
	why := done.Paused[tablePauseID("app_copy", "t1")]
	if !strings.Contains(why, "table app.t1 paused") || !strings.Contains(why, "a narrowing type change") || !strings.Contains(why, "rejoin") {
		t.Fatalf("pause reason: %q", why)
	}
	if a.prunePaused(&done) || len(done.Paused) != 1 {
		t.Fatalf("the table's pause was pruned: %v", done.Paused)
	}
	m := wire.Manifest{Tables: []wire.TableFiles{{Schema: "app_copy", Table: "t1"}, {Schema: "app_copy", Table: "t2"}}}
	out := a.routeDelta(m, &done)
	if len(out) != 1 || out[0].Table != "t2" {
		t.Fatalf("delta routed: %+v", out)
	}
}

// A MariaDB source's DDL (a statement only) on a table of the rules keeps its old behaviour:
// nothing paused (WARN0341 is the capture's).
func TestDDLStatementOnlyLeavesRuleTables(t *testing.T) {
	a := &applier{dest: InnoDB{}, cfg: wire.Config{Rules: []wire.Rule{{Schema: "app"}}}}
	var done wire.Applied
	if err := a.applyDDL(context.Background(), nil, wire.DDLElement{Statement: "ALTER TABLE app.t1 ADD c INT", Tables: []string{"app.t1"}}, &done); err != nil {
		t.Fatal(err)
	}
	if len(done.Paused) != 0 {
		t.Fatalf("paused: %v", done.Paused)
	}
}

// ddlFor keeps the changes of one source table.
func TestDDLForKeepsTheTablesChanges(t *testing.T) {
	e := wire.DDLElement{Tables: []string{"app.a", "app.b"}, Changes: []wire.ColumnChange{{Op: wire.ColumnDrop, Table: "app.a", Column: "x"}, {Op: wire.ColumnDrop, Table: "app.b", Column: "y"}}}
	got := ddlFor(e, "app", "b")
	if len(got.Changes) != 1 || got.Changes[0].Column != "y" || len(e.Changes) != 2 {
		t.Fatalf("ddlFor: %+v", got.Changes)
	}
}
