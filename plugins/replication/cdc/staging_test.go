// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"strings"
	"testing"

	"github.com/signal18/replication-manager/plugins/replication/wire"
)

// The CDC's own tables: cdc_<index>_<schema>_<table>_<role>, the index in the name (one source
// table into two indexes gives two sets), under 64 characters with a checksum past them, distinct
// for two long names.
func TestCDCTableNames(t *testing.T) {
	if r, d := StagingNames("orders", "dwh_aria", "orders1"); r != "cdc_orders_dwh_aria_orders1_stage_rows" || d != "cdc_orders_dwh_aria_orders1_stage_keys" {
		t.Fatalf("%s %s", r, d)
	}
	a, _ := StagingNames("aria", "dwh", "orders1")
	b, _ := StagingNames("myisam", "dwh", "orders1")
	if a == b {
		t.Fatal("two indexes of one table share a staging table")
	}
	long := strings.Repeat("x", 60)
	r1, d1 := StagingNames("idx", long, long+"a")
	r2, _ := StagingNames("idx", long, long+"b")
	if len(r1) > 64 || len(d1) > 64 || r1 == r2 || !strings.HasPrefix(r1, wire.CDCTablePrefix) || !strings.HasSuffix(r1, "_stage_rows") || !strings.HasSuffix(d1, "_stage_keys") {
		t.Fatalf("long names: %s %s %s", r1, d1, r2)
	}
	for _, role := range []string{RoleReplace, RoleDelete, RoleApplied} {
		if n := TableName("idx", long, long, role); len(n) > 64 || !strings.HasSuffix(n, "_"+role) || !wire.IsCDCTable(wire.CDCSchema, n) {
			t.Errorf("role %s: %s", role, n)
		}
	}
}

// The index of a destination table, from the reader's configuration: a table-mode copy, an
// index-mode index; any other table is the default stream's, all.
func TestIndexOfDest(t *testing.T) {
	cfg := wire.Config{Indexes: []wire.Index{
		{Name: "aria", Mode: "table", Schema: "dwh_aria", Tables: []string{"app.orders"}},
		{Name: "myisam", Mode: "table", Schema: "dwh_myisam", Tables: []string{"app.orders"}},
		{Name: "sales", Schema: "dwh", Table: "sales", SQL: "SELECT 1"},
	}}
	copies, err := copyDests(cfg)
	if err != nil {
		t.Fatal(err)
	}
	setDestIndexes(cfg, copies)
	defer setDestIndexes(wire.Config{}, nil)
	for dest, want := range map[string]string{"dwh_aria.orders": "aria", "DWH_MYISAM.orders": "myisam", "dwh.sales": "sales", "app.other": wire.StreamAll} {
		s, tb, _ := strings.Cut(dest, ".")
		if got := IndexOfDest(s, tb); got != want {
			t.Errorf("%s: %s, want %s", dest, got, want)
		}
	}
}

// The staging comment carries the index and the table: the merge of a reader takes its own
// indexes' staging only.
func TestStagingComment(t *testing.T) {
	idx, tb, ok := parseStagingComment(stagingComment("aria", "dwh_aria", "orders"))
	if !ok || idx != "aria" || tb != "dwh_aria.orders" {
		t.Fatalf("%s %s %v", idx, tb, ok)
	}
	if _, _, ok := parseStagingComment("replication-manager staging of shop.orders"); ok {
		t.Fatal("a comment of another form is not a staging of an index")
	}
}

// The capture never takes the CDC's own tables, whatever the pattern.
func TestCaptureSkipsCDCTables(t *testing.T) {
	cfg := wire.Config{Rules: wire.RulesOf([]string{wire.CDCSchema + ".*"})}
	if cfg.Matches(wire.CDCSchema, "cdc_position") || cfg.Matches(wire.CDCSchema, "CDC_aria_dwh_t_stage_rows") {
		t.Fatal("a CDC table captured")
	}
	if !cfg.Matches(wire.CDCSchema, "stock1") || !cfg.Matches(wire.CDCSchema, "cdcx") {
		t.Fatal("a source table of that schema not captured")
	}
}
