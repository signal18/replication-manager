// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/config"
)

// The maximum merge period of an index (CDC_CORE.md "Self-tuning merge period"): its own, else the
// child's, 3600 s when none, a day at most, never below its merge interval.
func TestIndexMergeIntervalMax(t *testing.T) {
	cl := &Cluster{Name: "dwh", Conf: &config.Config{WorkingDir: t.TempDir()}}
	ten, hour, twoDays := 10, 3600, 172800
	for _, c := range []struct {
		what   string
		child  int
		merge  *int
		own    *int
		engine string
		want   int
	}{
		{"nothing set: the default", 0, nil, nil, "DuckDB", wire.MergeIntervalMaxDefault},
		{"the child's", 600, nil, nil, "DuckDB", 600},
		{"its own over the child's", 600, nil, &ten, "Columnstore", ConsolidatedMergeIntervalDefault},
		{"below its merge interval: the merge interval (off)", 0, &hour, &ten, "DuckDB", hour},
		{"over a day: a day", 0, nil, &twoDays, "S3", wire.MergeIntervalMaxCap},
		{"equal to the merge interval: off", 0, &hour, &hour, "DuckDB", hour},
	} {
		cl.Conf.ReplicationPluginMergeIntervalMax = c.child
		if got := cl.indexMergeIntervalMax(config.ReplicationPluginIndex{Name: "i", TargetEngine: c.engine, MergeInterval: c.merge, MergeIntervalMax: c.own}); got != c.want {
			t.Errorf("%s: %d, want %d", c.what, got, c.want)
		}
	}
	bad := -1
	if err := config.ValidateReplicationPluginIndex(config.ReplicationPluginIndex{Name: "i", SQL: "SELECT 1", SlaveTable: "t", MergeIntervalMax: &bad}); err == nil {
		t.Error("a negative merge-interval-max is refused")
	}
	if err := config.ValidateReplicationPluginIndex(config.ReplicationPluginIndex{Name: "i", SQL: "SELECT 1", SlaveTable: "t", MergeIntervalMax: &twoDays}); err == nil {
		t.Error("a merge-interval-max over 86400 is refused")
	}
}

// The child's intervals rewrite the index TOMLs from the indexes: each keeps its own merge
// interval and maximum, a column store its 60 s when the child's merge interval is 0.
func TestSetReplicationPluginIntervalsKeepsIndexes(t *testing.T) {
	cl := &Cluster{Name: "dwh", Conf: &config.Config{WorkingDir: t.TempDir(), ReplicationPluginDestination: "innodb", ReplicationPluginMergeInterval: 60}}
	base := wire.Config{Plugin: CanonicalReplicationPluginName("innodb"), Enabled: true, SourceCluster: "tpcc",
		Source: wire.Endpoint{Host: "db1.tpcc", Port: 3306}, Target: wire.Endpoint{Host: "db1.dwh", Port: 3306},
		Rules: []wire.Rule{{Schema: "app", Tables: []string{"orders"}}}, ServerID: 7}
	if err := writeReplPluginConfig(cl.analyticPluginPath(), base); err != nil {
		t.Fatal(err)
	}
	hourly, twoHours := 3600, 7200
	for _, e := range []config.ReplicationPluginIndex{
		{Name: "b", Mode: "table", Tables: []string{"app.b"}, SlaveSchema: "dwh_b", TargetEngine: "DuckDB", MergeInterval: &hourly},
		{Name: "c", Mode: "table", Tables: []string{"app.c"}, SlaveSchema: "dwh_c", TargetEngine: "DuckDB", MergeIntervalMax: &twoHours},
	} {
		if err := cl.Conf.PutReplicationPluginIndex(e); err != nil {
			t.Fatal(err)
		}
	}
	if err := cl.SetReplicationPluginIntervals(10, 0, 1800); err != nil {
		t.Fatal(err)
	}
	read := func(path string) wire.Config {
		t.Helper()
		var c wire.Config
		if _, err := toml.DecodeFile(path, &c); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		return c
	}
	if m := read(cl.analyticPluginPath()); m.MergeIntervalMs != 0 || m.MergeIntervalMaxMs != 1800000 {
		t.Fatalf("the child's TOML: %+v", m)
	}
	for _, c := range []struct {
		name       string
		merge, max int
	}{{"b", 3600000, 3600000}, {"c", ConsolidatedMergeIntervalDefault * 1000, 7200000}} {
		got := read(cl.analyticIndexPath(c.name))
		if got.MergeIntervalMs != c.merge || got.MergeIntervalMaxMs != c.max || got.BatchTimeoutMs != 10000 {
			t.Errorf("index %s: merge %d max %d checkpoint %d, want %d %d 10000", c.name, got.MergeIntervalMs, got.MergeIntervalMaxMs, got.BatchTimeoutMs, c.merge, c.max)
		}
	}
	if err := cl.SetReplicationPluginIntervals(10, 0, 86401); err == nil {
		t.Error("a maximum over a day is refused")
	}
}

// The index list shows the self-tuning: its bounds without a feed, the period, the durations and
// the verdict its process publishes.
func TestIndexStatusMergePeriod(t *testing.T) {
	cl := &Cluster{Name: "dwh", Conf: &config.Config{WorkingDir: t.TempDir(), ReplicationPluginDestination: ReplicationPluginMariaDBMariaDBCDC, ReplicationPluginMergeIntervalMax: 900,
		ReplicationPluginIndexes: []config.ReplicationPluginIndex{
			{Name: "live", SQL: "SELECT 1", SlaveSchema: "dwh", SlaveTable: "live", TargetEngine: "InnoDB"},
			{Name: "col", SQL: "SELECT 1", SlaveSchema: "dwh", SlaveTable: "col", TargetEngine: "DuckDB"},
		}}}
	got := cl.ReplicationPluginIndexStatus()
	if got[0].MergeEvery != 0 || got[0].MergeEveryMax != 0 || got[1].MergeEvery != ConsolidatedMergeIntervalDefault || got[1].MergeEveryMax != 900 {
		t.Fatalf("the bounds: %+v / %+v", got[0], got[1])
	}
	s := indexStateOf("col", &wire.Status{MergeTookMs: 400000, MergeAvgMs: 500000, MergePeriodMs: 900000, MergeBehind: true})
	if s.LastMergeTookMs != 400000 || s.MergeAvgMs != 500000 || s.MergePeriodMs != 900000 || !s.MergeBehind {
		t.Fatalf("from the status: %+v", s)
	}
}
