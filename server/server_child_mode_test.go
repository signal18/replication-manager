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
		{"an index of an engine whose plugin is not installed", ChildRequest{Mode: "index", Indexes: []config.ReplicationPluginIndex{{Name: "o", SQL: "SELECT 1", SlaveSchema: "d", SlaveTable: "o", TargetEngine: "DuckDB"}}}, "not found"},
		{"an unknown mode", ChildRequest{Mode: "rows"}, "table or index"},
		{"a MyISAM index", ChildRequest{Mode: "index", Indexes: []config.ReplicationPluginIndex{{Name: "o", SQL: "SELECT 1", SlaveSchema: "d", SlaveTable: "o", TargetEngine: "MyISAM"}}}, "target engine MyISAM"},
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

// The kinds of child come from the back end, one per replication plugin type (never a storage
// engine), labelled by the plugin's manifest, each enabled or disabled with its reason. Every MariaDB engine is an engine of the MariaDB kind (DuckDB and S3
// included, their enterprise plugins chosen behind the scenes), in the order the user sees.
func TestChildTypesListed(t *testing.T) {
	dir := t.TempDir()
	plugins := filepath.Join(dir, "plugins")
	os.MkdirAll(plugins, 0755)
	os.WriteFile(filepath.Join(plugins, "repl-mariadb-mariadb-cdc"), []byte("#!/bin/sh\n"), 0755)
	os.WriteFile(filepath.Join(plugins, "repl-mariadb-duckdb-cdc"), []byte("#!/bin/sh\n"), 0755)
	os.WriteFile(filepath.Join(plugins, "repl-mariadb-duckdb-cdc.manifest.json"), []byte(`{"name":"duckdb","tier":"enterprise"}`), 0644)
	parent := &cluster.Cluster{Name: "tpcc", Conf: &config.Config{WorkingDir: dir}}
	var values []string
	got := map[string]ChildType{}
	for _, c := range childTypesOf(parent) {
		got[c.Value] = c
		values = append(values, c.Label)
	}
	if strings.Join(values, ",") != "Native,MariaDB CDC,PostgreSQL CDC,ColumnStore native" {
		t.Fatalf("kinds %v", values)
	}
	for value, want := range map[string]struct {
		enabled bool
		reason  string
	}{
		cluster.ReplicationPluginMariaDBNative:     {true, ""},
		cluster.ReplicationPluginMariaDBMariaDBCDC: {true, ""},
		cluster.ReplicationPluginColumnStoreNative: {false, "plugin not installed on this instance"},
		// the PostgreSQL child: its plugin (either edition) not delivered on this instance
		cluster.ReplicationPluginMariaDBPostgreSQLCDC: {false, "plugin not installed on this instance"},
	} {
		c, ok := got[value]
		if !ok || c.Enabled != want.enabled || c.Reason != want.reason || c.Label == "" || c.Help == "" {
			t.Errorf("%s: %+v, want enabled %v reason %q", value, c, want.enabled, want.reason)
		}
	}
	for v := range got {
		if v != cluster.ReplicationPluginMariaDBNative && v != cluster.ReplicationPluginMariaDBMariaDBCDC && v != cluster.ReplicationPluginColumnStoreNative && v != cluster.ReplicationPluginMariaDBPostgreSQLCDC {
			t.Errorf("kind %q is not a replication plugin of a child", v)
		}
	}
	if !got[cluster.ReplicationPluginMariaDBNative].Staging || got[cluster.ReplicationPluginColumnStoreNative].Topology != config.TopoColumnstore {
		t.Error("the staging option of the native kind, the ColumnStore topology")
	}
	if !got[cluster.ReplicationPluginMariaDBMariaDBCDC].CDC || got[cluster.ReplicationPluginMariaDBNative].CDC || got[cluster.ReplicationPluginColumnStoreNative].CDC {
		t.Error("the CDC flag: the MariaDB kind only")
	}
	// the engines: the built-ins enabled before the plugins are read, the others with their reason
	var order []string
	engines := map[string]ChildEngine{}
	for _, e := range got[cluster.ReplicationPluginMariaDBMariaDBCDC].Engines {
		engines[e.Value] = e
		order = append(order, e.Value)
	}
	if strings.Join(order, ",") != "innodb,aria,tidesdb,rocksdb,columnstore,duckdb,s3,aria-packed" {
		t.Fatalf("engines %v", order)
	}
	for value, want := range map[string]struct {
		enabled bool
		reason  string
	}{
		"innodb":      {true, ""},
		"aria":        {true, ""},
		"tidesdb":     {false, "engine not loadable: the engines bundle is off (prov-db-docker-engines-bundle) or the image is not an official MariaDB one, and the parent's image does not carry it (ENGINES_BUNDLE.md)"},
		"rocksdb":     {false, "engine not loadable: the engines bundle is off (prov-db-docker-engines-bundle) or the image is not an official MariaDB one, and the parent's image does not carry it (ENGINES_BUNDLE.md)"},
		"columnstore": {false, "engine not loadable: the engines bundle is off (prov-db-docker-engines-bundle) or the image is not an official MariaDB one, and the parent's image does not carry it (ENGINES_BUNDLE.md)"},
		"duckdb":      {false, "requires the enterprise plan (repl-mariadb-duckdb-cdc)"},
		"s3":          {false, "plugin not installed on this instance (repl-mariadb-s3-cdc)"},
		// the S3 destination's per-partition path (aria_pack behind a Spider front): its plugin
		"aria-packed": {false, "plugin not installed on this instance (repl-mariadb-s3-cdc)"},
	} {
		if e := engines[value]; e.Enabled != want.enabled || e.Reason != want.reason {
			t.Errorf("engine %s: %+v, want enabled %v reason %q", value, e, want.enabled, want.reason)
		}
	}
	// the child's engines are its own tags': with the bundle on an official MariaDB image, RocksDB
	// and TidesDB are enabled whatever the parent loads, and the child gets each index engine's tag
	parent.Conf.ProvDbDockerEnginesBundle, parent.Conf.ProvDbImg = true, "mariadb:11.4"
	for _, e := range childEngines(parent) {
		if (e.Value == "rocksdb" || e.Value == "tidesdb" || e.Value == "columnstore") && !e.Enabled {
			t.Errorf("engine %s with the bundle: %+v", e.Value, e)
		}
	}
	tags := childEngineTags(parent.Conf, "mariadb:11.4", []config.ReplicationPluginIndex{{Name: "a", TargetEngine: "RocksDB"}, {Name: "b", TargetEngine: "InnoDB"}, {Name: "c", TargetEngine: "rocksdb"}, {Name: "d", TargetEngine: "DuckDB"}, {Name: "e", TargetEngine: "Columnstore"}})
	// a ColumnStore index: the mcs tag (the bundle's ColumnStore) and localinfile (its loads)
	// and analytic: a CDC index destination's own settings
	if strings.Join(tags, ",") != "myrocks,duckdb,mcs,localinfile,analytic" {
		t.Errorf("the child's engine tags: %v", tags)
	}
	if tags := childEngineTags(parent.Conf, "example.org/custom:1", []config.ReplicationPluginIndex{{Name: "a", TargetEngine: "RocksDB"}}); strings.Join(tags, ",") != "analytic" {
		t.Errorf("no bundle on a custom image: %v", tags)
	}
	for value, part := range map[string]bool{"innodb": true, "aria": true, "tidesdb": true, "rocksdb": true, "s3": true, "columnstore": false, "duckdb": false, "aria-packed": true} {
		if engines[value].Partitionable != part {
			t.Errorf("engine %s: partition option %v, want %v", value, engines[value].Partitionable, part)
		}
	}
}

// An index's engine on the MariaDB child: plain MyISAM refused, DuckDB without a partition option,
// DuckDB and S3 refused when their plugin is not granted, RocksDB's limits in the plan's notes.
func TestChildIndexEngine(t *testing.T) {
	parent := &cluster.Cluster{Name: "tpcc", Conf: &config.Config{WorkingDir: t.TempDir()}}
	idx := func(engine, part string) config.ReplicationPluginIndex {
		return config.ReplicationPluginIndex{Name: "o", SQL: "SELECT 1", SlaveSchema: "d", SlaveTable: "o", TargetEngine: engine, PartitionColumn: part}
	}
	for _, tc := range []struct {
		idx    config.ReplicationPluginIndex
		refuse string
	}{
		{idx("MyISAM", ""), "target engine MyISAM"},
		{idx("DuckDB", "ts"), "partitions itself"},
		{idx("Columnstore", "ts"), "partitions itself"},
		{idx("DuckDB", ""), "DuckDB"},
		{idx("S3", "ts"), "S3"},
	} {
		plan := ChildPlan{}
		if err := childIndexEngineOf(parent, &plan, tc.idx); err == nil || !strings.Contains(err.Error(), tc.refuse) {
			t.Errorf("%s: %v, want a refusal with %q", tc.idx.TargetEngine, err, tc.refuse)
		}
	}
	plan := ChildPlan{}
	for _, e := range []string{"", "InnoDB", "Aria", "TidesDB", "RocksDB"} {
		if err := childIndexEngineOf(parent, &plan, idx(e, "ts")); err != nil {
			t.Errorf("%s: %v", e, err)
		}
	}
	if !strings.Contains(strings.Join(plan.Notes, " "), "rocksdb_max_row_locks") {
		t.Errorf("RocksDB's limits not in the notes: %v", plan.Notes)
	}
	// ColumnStore: an engine of the MariaDB destination itself (no plugin behind the scenes, no plan)
	if err := childIndexEngineOf(parent, &plan, idx("Columnstore", "")); err != nil || !strings.Contains(strings.Join(plan.Notes, " "), "consolidated apply") {
		t.Errorf("ColumnStore: %v %v", err, plan.Notes)
	}
	if parent.IndexEngineDestination("S3") != cluster.ReplicationPluginMariaDBS3CDC || parent.IndexEngineDestination("duckdb") != cluster.ReplicationPluginMariaDBDuckDBCDC || parent.IndexEngineDestination("Aria") != "" || parent.IndexEngineDestination("Columnstore") != "" {
		t.Error("the engines' plugins behind the scenes")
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
	bck := &cluster.ServerMonitor{Id: "db1id", URL: "db1:3306"}
	parent.Conf.BackupLogicalType = config.ConstBackupLogicalTypeMysqldump
	writePlanRefusal(rec, parent, ChildPlan{Mode: "index"}, childBackupRefusal(parent, bck, errors.New("tpcc has no logical backup")))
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
	for _, want := range []string{cluster.ReplicationPluginMariaDBNative, cluster.ReplicationPluginMariaDBMariaDBCDC, cluster.ReplicationPluginColumnStoreNative} {
		if !kinds[want] {
			t.Errorf("kind %s missing from the refusal: %+v", want, got.ChildTypes)
		}
	}
	if got.Refusal != "tpcc has no logical backup" {
		t.Errorf("refusal %q", got.Refusal)
	}
	if got.Action == nil || got.Action.Kind != "logical-backup" || got.Action.ServerID != "db1id" || got.Action.Label == "" {
		t.Errorf("the refusal must offer the logical backup: %+v", got.Action)
	}
	if got.Plan == nil || got.Plan.Mode != "index" || got.Plan.ChildTypes != nil {
		t.Errorf("the refusal must carry the plan, its kinds once: %+v", got.Plan)
	}
}

// The plan pot refusal says where the quota is raised: the global settings, or /etc when it is
// set there.
func TestChildCapacityRefusalAction(t *testing.T) {
	repman := &ReplicationManager{Conf: &config.Config{ResourceManagerInfraQuotaPct: 50}}
	var r *childRefusal
	if !errors.As(repman.childCapacityRefusal(errors.New("no room")), &r) || r.action.Kind != "capacity" || r.action.Immutable || !strings.Contains(r.action.Help, "global settings") {
		t.Fatalf("mutable quota: %+v", r)
	}
	repman.Conf.ImmuableFlagMap = map[string]interface{}{"resource-manager-infra-quota-pct": 50.0}
	if !errors.As(repman.childCapacityRefusal(errors.New("no room")), &r) || !r.action.Immutable || !strings.Contains(r.action.Help, "/etc") {
		t.Fatalf("quota set in /etc: %+v", r)
	}
}
