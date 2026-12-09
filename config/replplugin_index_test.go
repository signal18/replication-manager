// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package config

import (
	"strings"
	"testing"

	"github.com/pelletier/go-toml"
)

// The index list: put, replace by name, one denormalized table per index, rendered for the
// saved config and read back.
func TestReplicationPluginIndexes(t *testing.T) {
	conf := &Config{}
	ol := ReplicationPluginIndex{Name: "order-lines", SQL: "SELECT ol.ol_o_id FROM tpcc.order_line ol;", SlaveSchema: "dn", SlaveTable: "ol"}
	if err := conf.PutReplicationPluginIndex(ol); err != nil {
		t.Fatal(err)
	}
	ol.MaxKeysPerBatch = 500
	if err := conf.PutReplicationPluginIndex(ol); err != nil || len(conf.ReplicationPluginIndexes) != 1 || conf.ReplicationPluginIndexes[0].MaxKeysPerBatch != 500 {
		t.Fatalf("replace: %v %+v", err, conf.ReplicationPluginIndexes)
	}
	if err := conf.PutReplicationPluginIndex(ReplicationPluginIndex{Name: "other", SQL: "SELECT 1", SlaveSchema: "dn", SlaveTable: "OL"}); err == nil {
		t.Fatal("two indexes cannot fill one table")
	}
	for _, bad := range []ReplicationPluginIndex{
		{Name: "Bad Name", SQL: "SELECT 1", SlaveSchema: "a", SlaveTable: "b"},
		{Name: "x", SQL: "DELETE FROM t", SlaveSchema: "a", SlaveTable: "b"},
		{Name: "x", SQL: "SELECT 1", SlaveSchema: "a.b", SlaveTable: "b"},
	} {
		if err := conf.PutReplicationPluginIndex(bad); err == nil {
			t.Fatalf("%+v must be refused", bad)
		}
	}
	out, err := conf.ReplicationPluginIndexesToml("saved-c1")
	if err != nil || !strings.Contains(out, "[[saved-c1.replication-plugin-index]]") || strings.Contains(out, ";") {
		t.Fatalf("%v\n%s", err, out)
	}
	tree, err := toml.Load(out)
	if err != nil {
		t.Fatal(err)
	}
	var back struct {
		C struct {
			Indexes []ReplicationPluginIndex `toml:"replication-plugin-index"`
		} `toml:"saved-c1"`
	}
	if err := tree.Unmarshal(&back); err != nil || len(back.C.Indexes) != 1 || back.C.Indexes[0].SlaveTable != "ol" || back.C.Indexes[0].MaxKeysPerBatch != 500 {
		t.Fatalf("%v %+v", err, back)
	}
	if !conf.DeleteReplicationPluginIndex("order-lines") || conf.DeleteReplicationPluginIndex("order-lines") {
		t.Fatal("delete")
	}
}

// The table mode: tables copied into another schema, partitioned, from a SELECT or a backup;
// rendered for the saved config and read back whole.
func TestReplicationPluginIndexTableMode(t *testing.T) {
	conf := &Config{}
	logs := ReplicationPluginIndex{Name: "logs", Mode: "table", Tables: []string{"logs.access", "logs.audit"}, SlaveSchema: "logs_p", Init: "backup",
		PartitionColumn: "created_at", PartitionPeriod: "day", PartitionsAhead: 5, RangeStep: 20000, TargetEngine: "InnoDB"}
	if err := conf.PutReplicationPluginIndex(logs); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []ReplicationPluginIndex{
		{Name: "x", Mode: "table", SlaveSchema: "p"},
		{Name: "x", Mode: "table", Tables: []string{"logs.access"}, SlaveSchema: "logs"},
		{Name: "x", Mode: "table", Tables: []string{"access"}, SlaveSchema: "p"},
		{Name: "x", Mode: "table", Tables: []string{"a.t"}, SlaveSchema: "p", SQL: "SELECT 1"},
		{Name: "x", Mode: "table", Tables: []string{"a.t"}, SlaveSchema: "p", Init: "dump"},
		{Name: "x", Mode: "table", Tables: []string{"a.t"}, SlaveSchema: "p", PartitionColumn: "ts"},
		{Name: "x", Mode: "table", Tables: []string{"a.t"}, SlaveSchema: "p", PartitionColumn: "ts", PartitionPeriod: "decade"},
		{Name: "x", SQL: "SELECT 1", SlaveSchema: "p", SlaveTable: "t", Init: "backup"},
		{Name: "x", Mode: "copy", Tables: []string{"a.t"}, SlaveSchema: "p"},
	} {
		if err := conf.PutReplicationPluginIndex(bad); err == nil {
			t.Fatalf("%+v must be refused", bad)
		}
	}
	out, err := conf.ReplicationPluginIndexesToml("saved-c1")
	if err != nil {
		t.Fatal(err)
	}
	tree, err := toml.Load(out)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	var back struct {
		C struct {
			Indexes []ReplicationPluginIndex `toml:"replication-plugin-index"`
		} `toml:"saved-c1"`
	}
	if err := tree.Unmarshal(&back); err != nil || len(back.C.Indexes) != 1 {
		t.Fatalf("%v %+v", err, back)
	}
	b := back.C.Indexes[0]
	if !b.TableMode() || strings.Join(b.Tables, ",") != "logs.access,logs.audit" || b.Init != "backup" || b.PartitionColumn != "created_at" || b.PartitionPeriod != "day" || b.PartitionsAhead != 5 || b.RangeStep != 20000 || b.TargetEngine != "InnoDB" {
		t.Fatalf("%+v\n%s", b, out)
	}
}

// The partition periods: a time period, or one of six id ranges; the purge on a time period only.
func TestReplicationPluginIndexPartitionPeriods(t *testing.T) {
	base := ReplicationPluginIndex{Name: "x", Mode: "table", Tables: []string{"a.t"}, SlaveSchema: "p", PartitionColumn: "c"}
	for _, ok := range []string{"day", "week", "month", "year", "1M", "2M", "5m", "10M", "20M", "50M", "25", "1", "999999"} {
		i := base
		i.PartitionPeriod = ok
		if err := ValidateReplicationPluginIndex(i); err != nil {
			t.Fatalf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{"decade", "3M", "100M", "0M", "M", "1G", "0", "-5", "1000000"} {
		i := base
		i.PartitionPeriod = bad
		if err := ValidateReplicationPluginIndex(i); err == nil {
			t.Fatalf("%s must be refused", bad)
		}
	}
	i := base
	i.PartitionPeriod, i.PartitionPurgeAfterDays = "month", 400
	if err := ValidateReplicationPluginIndex(i); err != nil {
		t.Fatal(err)
	}
	i.PartitionPeriod = "10M"
	if err := ValidateReplicationPluginIndex(i); err == nil {
		t.Fatal("a purge on an id range must be refused")
	}
	i.PartitionPeriod, i.PartitionPurgeAfterDays = "day", -1
	if err := ValidateReplicationPluginIndex(i); err == nil {
		t.Fatal("a negative purge must be refused")
	}
}

// The generation (part of the index's id in its plugin) and the merge interval survive the saved
// config: lost at a restart, the id changed and the apply forgot the init its capture had done.
func TestReplicationPluginIndexTomlKeepsGenerationAndMerge(t *testing.T) {
	conf := &Config{}
	sixty := 60
	if err := conf.PutReplicationPluginIndex(ReplicationPluginIndex{Name: "sales", SQL: "SELECT 1", SlaveSchema: "dwh", SlaveTable: "sales", MergeInterval: &sixty, PartitionColumn: "w", PartitionPeriod: "25", Slice: 3}); err != nil {
		t.Fatal(err)
	}
	gen := conf.ReplicationPluginIndexes[0].Generation
	out, err := conf.ReplicationPluginIndexesToml("saved-c1")
	if err != nil {
		t.Fatal(err)
	}
	tree, err := toml.Load(out)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	var back struct {
		C struct {
			Indexes []ReplicationPluginIndex `toml:"replication-plugin-index"`
		} `toml:"saved-c1"`
	}
	if err := tree.Unmarshal(&back); err != nil || len(back.C.Indexes) != 1 {
		t.Fatalf("%v %+v", err, back)
	}
	b := back.C.Indexes[0]
	if gen == 0 || b.Generation != gen || b.MergeInterval == nil || *b.MergeInterval != 60 || b.PartitionPeriod != "25" || b.Slice != 3 {
		t.Fatalf("generation %d -> %d, merge %v, period %q\n%s", gen, b.Generation, b.MergeInterval, b.PartitionPeriod, out)
	}
}

// sort-key: column names on a column store, kept in the saved TOML; refused on a row store, an
// app, with a shadow engine, or malformed.
func TestReplicationPluginIndexSortKey(t *testing.T) {
	base := ReplicationPluginIndex{Name: "sales", SQL: "SELECT 1", SlaveSchema: "dwh", SlaveTable: "sales", TargetEngine: "columnstore", SortKey: "i_id"}
	for _, ok := range []ReplicationPluginIndex{base, {Name: "s", SQL: "SELECT 1", SlaveSchema: "dwh", SlaveTable: "s", TargetEngine: "DuckDB", SortKey: "w_id, i_id"}} {
		if err := ValidateReplicationPluginIndex(ok); err != nil {
			t.Fatalf("%+v: %v", ok, err)
		}
	}
	bad := func(f func(*ReplicationPluginIndex), why string) {
		i := base
		f(&i)
		if err := ValidateReplicationPluginIndex(i); err == nil || !strings.Contains(err.Error(), why) {
			t.Fatalf("%+v: %v, want %q", i, err, why)
		}
	}
	bad(func(i *ReplicationPluginIndex) { i.TargetEngine = "InnoDB" }, "primary-key order")
	bad(func(i *ReplicationPluginIndex) { i.TargetEngine = "" }, "give the index's target-engine")
	bad(func(i *ReplicationPluginIndex) { i.TargetEngine = "clickhouse"; i.TargetApp = "ch1" }, "ORDER BY")
	bad(func(i *ReplicationPluginIndex) { i.ShadowReloadEngine = "InnoDB" }, "shadow-reload-engine")
	bad(func(i *ReplicationPluginIndex) { i.SortKey = "i_id, i_id" }, "twice")
	bad(func(i *ReplicationPluginIndex) { i.SortKey = "i_id DESC; drop" }, "column names")
	bad(func(i *ReplicationPluginIndex) { i.SortKey = "a,b,c,d,e,f,g,h,i" }, "at most 8")
	conf := &Config{}
	if err := conf.PutReplicationPluginIndex(base); err != nil {
		t.Fatal(err)
	}
	out, err := conf.ReplicationPluginIndexesToml("saved-c1")
	if err != nil || !strings.Contains(out, `sort-key = "i_id"`) {
		t.Fatalf("%v\n%s", err, out)
	}
}

// Without slices, one index per destination table: an index-mode or a table-mode index into a table
// another one fills is refused (several indexes into one table each take a slice).
func TestOneIndexPerDestinationTable(t *testing.T) {
	c := &Config{}
	if err := c.PutReplicationPluginIndex(ReplicationPluginIndex{Name: "a", Mode: "table", Tables: []string{"app.orders"}, SlaveSchema: "dwh"}); err != nil {
		t.Fatal(err)
	}
	if err := c.PutReplicationPluginIndex(ReplicationPluginIndex{Name: "b", SQL: "SELECT o.id FROM app.orders o", SlaveSchema: "dwh", SlaveTable: "orders"}); err == nil {
		t.Fatal("an index into a table a copy fills must be refused")
	}
	if err := c.PutReplicationPluginIndex(ReplicationPluginIndex{Name: "c", Mode: "table", Tables: []string{"app.items"}, SlaveSchema: "dwh"}); err != nil {
		t.Fatal("another table:", err)
	}
	if err := c.PutReplicationPluginIndex(ReplicationPluginIndex{Name: "a", Mode: "table", Tables: []string{"app.orders"}, SlaveSchema: "dwh"}); err != nil {
		t.Fatal("the same index replaced:", err)
	}
}

// Several indexes into one table: each with its own slice, an index of a query starting with a
// plain SELECT; a missing slice, a slice another index holds, a table copy with a slice refused,
// each saying why. The slice's column goes first in the query, the index fills <table>_s<slice>.
func TestSlicedIndexes(t *testing.T) {
	c := &Config{}
	a := ReplicationPluginIndex{Name: "a", SQL: "SELECT o.id, o.ts FROM app.orders o", SlaveSchema: "dwh", SlaveTable: "orders", Slice: 1}
	if err := c.PutReplicationPluginIndex(a); err != nil {
		t.Fatal(err)
	}
	b := ReplicationPluginIndex{Name: "b", SQL: "  select o.id, o.ts FROM app2.orders o", SlaveSchema: "dwh", SlaveTable: "orders"}
	if err := c.PutReplicationPluginIndex(b); err == nil || !strings.Contains(err.Error(), "each take a slice") {
		t.Fatalf("no slice: %v", err)
	}
	b.Slice = 1
	if err := c.PutReplicationPluginIndex(b); err == nil || !strings.Contains(err.Error(), "is index a's") {
		t.Fatalf("a slice taken: %v", err)
	}
	b.Slice = 2
	if err := c.PutReplicationPluginIndex(b); err != nil || len(c.ReplicationPluginIndexes) != 2 {
		t.Fatalf("two slices: %v", err)
	}
	if b.SliceTable() != "orders_s2" || a.SliceTable() != "orders_s1" || (ReplicationPluginIndex{SlaveTable: "t"}).SliceTable() != "t" {
		t.Fatal("slice tables")
	}
	if q, err := SliceQuery(b.SQL, 2); err != nil || q != "SELECT 2 AS cdc_source, o.id, o.ts FROM app2.orders o" {
		t.Fatal(q, err)
	}
	for _, bad := range []ReplicationPluginIndex{
		{Name: "d", SQL: "SELECT DISTINCT o.id FROM app.orders o", SlaveSchema: "dwh", SlaveTable: "orders", Slice: 3},
		{Name: "e", SQL: "WITH x AS (SELECT 1) SELECT * FROM x", SlaveSchema: "dwh", SlaveTable: "orders", Slice: 4},
		{Name: "f", Mode: "table", Tables: []string{"app.items"}, SlaveSchema: "dwh", Slice: 5},
		{Name: "g", SQL: "SELECT o.id FROM app.orders o", SlaveSchema: "dwh", SlaveTable: "orders", Slice: 70000},
	} {
		if err := c.PutReplicationPluginIndex(bad); err == nil {
			t.Fatalf("%s accepted", bad.Name)
		}
	}
}

// An index's parallel views kept in the saved config (an inline array in the index's own table)
// and read back whole; one that cannot be merged from partitions refused at the put.
func TestReplicationPluginIndexViewsSaved(t *testing.T) {
	conf := &Config{}
	views := []ReplicationPluginIndexView{
		{Name: "by_day", Group: []string{"DATE(entry_d) AS dy"}, Measures: []string{"COUNT(*) AS cnt", `SUM(IF(note = "a\"b", 1, 0)) AS n`}, Where: "w_id <= 5"},
		{Name: "total", Measures: []string{"SUM(amount) AS amt"}},
	}
	if err := conf.PutReplicationPluginIndex(ReplicationPluginIndex{Name: "sales", SQL: "SELECT id, entry_d, amount FROM s.t", SlaveSchema: "dwh", SlaveTable: "sales", Views: views}); err != nil {
		t.Fatal(err)
	}
	out, err := conf.ReplicationPluginIndexesToml("saved-c1")
	if err != nil {
		t.Fatal(err)
	}
	tree, err := toml.Load(out)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	var back struct {
		C struct {
			Indexes []ReplicationPluginIndex `toml:"replication-plugin-index"`
		} `toml:"saved-c1"`
	}
	if err := tree.Unmarshal(&back); err != nil || len(back.C.Indexes) != 1 {
		t.Fatalf("%v %+v", err, back)
	}
	got := back.C.Indexes[0].Views
	if len(got) != 2 || got[0].Measures[1] != views[0].Measures[1] || got[0].Where != "w_id <= 5" || got[0].Group[0] != "DATE(entry_d) AS dy" || len(got[1].Group) != 0 {
		t.Fatalf("%+v\n%s", got, out)
	}
	bad := ReplicationPluginIndex{Name: "x", SQL: "SELECT 1", SlaveSchema: "dwh", SlaveTable: "x", Views: []ReplicationPluginIndexView{{Name: "v", Measures: []string{"COUNT(DISTINCT a) AS n"}}}}
	if err := conf.PutReplicationPluginIndex(bad); err == nil {
		t.Fatal("a DISTINCT measure accepted")
	}
	clash := ReplicationPluginIndex{Name: "y", SQL: "SELECT 1", SlaveSchema: "dwh", SlaveTable: "y", Views: []ReplicationPluginIndexView{{Name: "total", Measures: []string{"COUNT(*) AS n"}}}}
	if err := conf.PutReplicationPluginIndex(clash); err == nil {
		t.Fatal("a view name another index of the schema holds accepted")
	}
}

// max_pending_mb: the setting when set, else room for two load windows of the threads' parts.
func TestReplicationPluginMaxPendingMBOf(t *testing.T) {
	c := &Config{ReplicationPluginThreads: 16}
	if c.ReplicationPluginMaxPendingMBOf() != 8192 {
		t.Fatal("16 threads: 8192 MB", c.ReplicationPluginMaxPendingMBOf())
	}
	c.ReplicationPluginThreads = 1
	if c.ReplicationPluginMaxPendingMBOf() != 1024 {
		t.Fatal("never under 1024")
	}
	c.ReplicationPluginMaxPendingMB = 300
	if c.ReplicationPluginMaxPendingMBOf() != 300 {
		t.Fatal("the setting wins")
	}
}

// init_writer_memory_mb: the setting, else an eighth of the database's memory.
func TestReplicationPluginInitWriterMemoryMBOf(t *testing.T) {
	c := &Config{ProvMem: "16384"}
	if c.ReplicationPluginInitWriterMemoryMBOf() != 2048 {
		t.Fatal(c.ReplicationPluginInitWriterMemoryMBOf())
	}
	c.ReplicationPluginInitWriterMemoryMB = 500
	if c.ReplicationPluginInitWriterMemoryMBOf() != 500 {
		t.Fatal("the setting wins")
	}
}
