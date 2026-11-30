// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
)

// The analytic child's mode: table mode needs its tables; index mode needs named indexes, each
// a SELECT with its destination table, the name all reserved, no name twice.
func TestChildModeValidation(t *testing.T) {
	parent := &cluster.Cluster{Name: "tpcc", Conf: &config.Config{WorkingDir: t.TempDir()}}
	idx := func(name, sql string) config.ReplicationPluginIndex {
		return config.ReplicationPluginIndex{Name: name, SQL: sql, SlaveSchema: "dwh", SlaveTable: name}
	}
	for _, tc := range []struct {
		what   string
		req    ChildRequest
		refuse string
	}{
		{"table mode without tables", ChildRequest{Mode: "table", Confirm: true}, "needs tables"},
		{"the default mode is the table mode", ChildRequest{Confirm: true}, "needs tables"},
		{"index mode without an index", ChildRequest{Mode: "index", Confirm: true}, "at least one named index"},
		{"an index without SQL", ChildRequest{Mode: "index", Indexes: []config.ReplicationPluginIndex{idx("orders", "")}}, "query is empty"},
		{"the reserved name all", ChildRequest{Mode: "index", Indexes: []config.ReplicationPluginIndex{idx("all", "SELECT 1")}}, "reserved"},
		{"an index named twice", ChildRequest{Mode: "index", Indexes: []config.ReplicationPluginIndex{idx("o", "SELECT 1"), idx("o", "SELECT 2")}}, "named twice"},
		{"an index of a destination not installed", ChildRequest{Mode: "index", Indexes: []config.ReplicationPluginIndex{{Name: "o", SQL: "SELECT 1", SlaveSchema: "d", SlaveTable: "o", Destination: "duckdb"}}}, "not found"},
		{"an unknown mode", ChildRequest{Mode: "rows"}, "table or index"},
		{"an S3 index outside the S3 destination", ChildRequest{Mode: "index", Indexes: []config.ReplicationPluginIndex{{Name: "o", SQL: "SELECT 1", SlaveSchema: "d", SlaveTable: "o", TargetEngine: "S3"}}}, "S3 partitions destination"},
	} {
		plan := ChildPlan{}
		err := childModeOf(parent, &plan, tc.req)
		if err == nil || !strings.Contains(err.Error(), tc.refuse) {
			t.Errorf("%s: %v, want a refusal with %q", tc.what, err, tc.refuse)
		}
	}
	plan := ChildPlan{Tables: "app.*"}
	if err := childModeOf(parent, &plan, ChildRequest{}); err != nil || plan.Mode != "table" {
		t.Fatalf("table mode: %v %+v", err, plan)
	}
	plan = ChildPlan{Tables: "app.*"}
	err := childModeOf(parent, &plan, ChildRequest{Mode: "index", Indexes: []config.ReplicationPluginIndex{idx("orders", "SELECT o.id FROM app.orders o;"), idx("stock", "SELECT s.id FROM app.stock s")}})
	if err != nil || plan.Mode != "index" || plan.Tables != "" || strings.Join(plan.IndexNames, ",") != "orders,stock" || plan.Indexes[0].SQL != "SELECT o.id FROM app.orders o" {
		t.Fatalf("index mode: %v %+v", err, plan)
	}
}

// The kinds of child come from the back end: a destination whose plugin is not on the instance,
// or that the plan does not grant, stays listed, disabled, with its reason.
func TestChildTypesListed(t *testing.T) {
	dir := t.TempDir()
	plugins := filepath.Join(dir, "plugins")
	os.MkdirAll(plugins, 0755)
	os.WriteFile(filepath.Join(plugins, "repl-mariadb-mariadb-cdc"), []byte("#!/bin/sh\n"), 0755)
	os.WriteFile(filepath.Join(plugins, "repl-mariadb-duckdb-cdc"), []byte("#!/bin/sh\n"), 0755)
	os.WriteFile(filepath.Join(plugins, "repl-mariadb-duckdb-cdc.manifest.json"), []byte(`{"name":"duckdb","tier":"enterprise"}`), 0644)
	parent := &cluster.Cluster{Name: "tpcc", Conf: &config.Config{WorkingDir: dir}}
	got := map[string]ChildType{}
	for _, c := range childTypesOf(parent) {
		got[c.Value] = c
	}
	for value, want := range map[string]struct {
		enabled bool
		reason  string
	}{
		"native":      {true, ""},
		"innodb":      {true, ""},
		"duckdb":      {false, "requires the enterprise plan"},
		"s3":          {false, "plugin not installed on this instance"},
		"columnstore": {false, "plugin not installed on this instance"},
	} {
		c, ok := got[value]
		if !ok || c.Enabled != want.enabled || c.Reason != want.reason || c.Label == "" || c.Help == "" {
			t.Errorf("%s: %+v, want enabled %v reason %q", value, c, want.enabled, want.reason)
		}
	}
	if !got["s3"].CDC || got["native"].CDC || got["columnstore"].CDC {
		t.Error("the CDC flag: the destinations only")
	}
	// the MariaDB destination's engines: the writable ones enabled (built-ins before the plugins
	// are read), TidesDB with its reason, the read-only ones listed with theirs
	engines := map[string]ChildEngine{}
	for _, e := range got["innodb"].Engines {
		engines[e.Value] = e
	}
	for value, enabled := range map[string]bool{"innodb": true, "innodb-compressed": true, "innodb-partitions": true, "aria": true, "myisam": true, "tidesdb": false, "s3": false, "myisam-packed": false} {
		e, ok := engines[value]
		if !ok || e.Enabled != enabled || (!enabled && e.Reason == "") {
			t.Errorf("engine %s: %+v, want enabled %v", value, e, enabled)
		}
	}
	if !engines["innodb-compressed"].PageCompressed || !engines["innodb-partitions"].Partitioned || engines["aria"].TargetEngine != "Aria" {
		t.Error("the engines' index keys")
	}
}

// The New Child Cluster opens with an empty plan request: it is planned, never refused for the
// form it has not filled yet, and a plan refused for the parent (no logical backup) still
// answers every kind of child.
func TestChildEmptyPlanListsKinds(t *testing.T) {
	parent := &cluster.Cluster{Name: "tpcc", Conf: &config.Config{WorkingDir: t.TempDir()}}
	for _, req := range []ChildRequest{{}, {Mode: "table"}, {Mode: "index"}} {
		plan := ChildPlan{}
		if err := childModeOf(parent, &plan, req); err != nil || len(plan.Notes) == 0 {
			t.Errorf("empty %q plan: %v %+v, want planned with a note", req.Mode, err, plan)
		}
	}
	rec := httptest.NewRecorder()
	writePlanRefusal(rec, parent, ChildPlan{}, errors.New("tpcc has no logical backup"))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("status %d type %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	var got ChildPlanRefusal
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	kinds := map[string]bool{}
	for _, k := range got.ChildTypes {
		kinds[k.Value] = true
	}
	for _, want := range []string{"native", "innodb", "duckdb", "s3", "columnstore"} {
		if !kinds[want] {
			t.Errorf("kind %s missing from the refusal: %+v", want, got.ChildTypes)
		}
	}
	if got.Refusal != "tpcc has no logical backup" {
		t.Errorf("refusal %q", got.Refusal)
	}
}
