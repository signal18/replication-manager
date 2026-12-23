// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/config"
)

// One process per index (CDC_CORE.md "One process per index"): each index its own TOML
// (index-<name>.toml), its own reader (server id), position, State, init and merge interval, its
// destination's plugin; the child's own TOML keeps its rules only; an index removed leaves its
// TOML disabled, then purged; the others are untouched.
func TestAnalyticIndexDestinations(t *testing.T) {
	cl := &Cluster{Name: "dwh", Conf: &config.Config{WorkingDir: t.TempDir(), ReplicationPluginDestination: "innodb", ReplicationPluginMergeInterval: 60}}
	main := cl.analyticPluginPath()
	base := wire.Config{Plugin: CanonicalReplicationPluginName("innodb"), Enabled: true, SourceCluster: "tpcc",
		Source: wire.Endpoint{Host: "db1.tpcc", Port: 3306}, Target: wire.Endpoint{Host: "db1.dwh", Port: 3306},
		Rules: []wire.Rule{{Schema: "app", Tables: []string{"orders"}}}, StartGTID: "0-1-10", ServerID: 7}
	if err := writeReplPluginConfig(main, base); err != nil {
		t.Fatal(err)
	}
	hourly, live := 3600, 0
	idx := func(name, dest string, merge *int) config.ReplicationPluginIndex {
		return config.ReplicationPluginIndex{Name: name, Mode: "table", Tables: []string{"app." + name}, SlaveSchema: "dwh_" + name, Destination: dest, MergeInterval: merge}
	}
	for _, e := range []config.ReplicationPluginIndex{idx("a", "", &live), idx("b", "duckdb", &hourly), idx("c", "duckdb", nil), idx("d", "s3", nil)} {
		if err := cl.Conf.PutReplicationPluginIndex(e); err != nil {
			t.Fatal(err)
		}
	}
	if err := cl.writeReplPluginIndexes(); err != nil {
		t.Fatal(err)
	}
	if err := cl.Conf.PutReplicationPluginIndex(idx("all", "", nil)); err == nil {
		t.Fatal("the index name all is reserved for the whole published pattern")
	}
	tooLong := 86401
	if err := cl.Conf.PutReplicationPluginIndex(idx("e", "", &tooLong)); err == nil {
		t.Fatal("a merge interval over 86400 is refused")
	}
	read := func(path string) wire.Config {
		t.Helper()
		var c wire.Config
		if _, err := toml.DecodeFile(path, &c); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		return c
	}
	if m := read(main); len(m.Indexes) != 0 || len(m.Rules) != 1 || !m.Enabled {
		t.Fatalf("the child's own plugin keeps its rules only: %+v", m)
	}
	ids := map[uint32]bool{}
	for _, c := range []struct {
		name, plugin string
		mergeMs      int
	}{{"a", "innodb", 0}, {"b", "duckdb", 3600000}, {"c", "duckdb", 60000}, {"d", "s3", 60000}} {
		path := cl.analyticIndexPath(c.name)
		if filepath.Base(path) != replPluginIndexDestPrefix+c.name+".toml" {
			t.Fatalf("index %s's TOML %s", c.name, path)
		}
		got := read(path)
		if len(got.Indexes) != 1 || got.Indexes[0].Name != c.name || !got.Enabled || got.Plugin != CanonicalReplicationPluginName(c.plugin) ||
			got.MergeIntervalMs != c.mergeMs || len(got.Rules) != 0 || got.StartGTID != "" || got.Source != base.Source || got.Target != base.Target {
			t.Fatalf("index %s's TOML: %+v", c.name, got)
		}
		if ids[got.ServerID] || got.ServerID == base.ServerID {
			t.Fatalf("index %s shares a reader id: %d", c.name, got.ServerID)
		}
		ids[got.ServerID] = true
		if _, err := os.Stat(wire.StatePath(path)); err != nil {
			t.Fatalf("index %s's state, a done restore (its init by SELECT): %v", c.name, err)
		}
	}
	if paths := cl.analyticPluginPaths(); len(paths) != 5 || paths[0] != main {
		t.Fatalf("the child's plugin TOMLs: %v", paths)
	}
	cl.Conf.DeleteReplicationPluginIndex("d")
	if err := cl.writeReplPluginIndexes(); err != nil {
		t.Fatal(err)
	}
	if c := read(cl.analyticIndexPath("d")); c.Enabled || len(c.Indexes) != 0 {
		t.Fatalf("a removed index's TOML: %+v", c)
	}
	if c := read(cl.analyticIndexPath("b")); !c.Enabled || len(c.Indexes) != 1 {
		t.Fatalf("another index after a removal: %+v", c)
	}
	// the TOML a removal switched off (or an older release's removal left) is purged at the next
	// write: TOML, State, applied, merged and checkpoints gone, so the name added again starts
	// from its own init (#2479); the others untouched
	dpath := cl.analyticIndexPath("d")
	for _, f := range []string{wire.AppliedPath(dpath), wire.MergedPath(dpath)} {
		if err := os.WriteFile(f, []byte("{}"), 0640); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(wire.CheckpointDir(dpath), 0750); err != nil {
		t.Fatal(err)
	}
	if err := cl.writeReplPluginIndexes(); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{dpath, wire.StatePath(dpath), wire.AppliedPath(dpath), wire.MergedPath(dpath), wire.CheckpointDir(dpath)} {
		if _, err := os.Stat(f); !os.IsNotExist(err) {
			t.Fatalf("%s left after the removal: %v", f, err)
		}
	}
	if paths := cl.analyticPluginPaths(); len(paths) != 4 {
		t.Fatalf("the child's plugin TOMLs after the purge: %v", paths)
	}
	if c := read(cl.analyticIndexPath("b")); !c.Enabled || len(c.Indexes) != 1 {
		t.Fatalf("another index after a purge: %+v", c)
	}
}

// An index follows its source cluster's master (followReplPluginSource rewrites its TOML after a
// switchover); an index put afterwards leaves that source and that TOML as they are: the child's own
// TOML, off in index mode, still names the old master, and copying it moved every index back to
// the old master and restarted every index plugin.
func TestAnalyticIndexKeepsFollowedSource(t *testing.T) {
	cl := &Cluster{Name: "search", Conf: &config.Config{WorkingDir: t.TempDir(), ReplicationPluginDestination: ReplicationPluginMariaDBMariaDBCDC}}
	main := cl.analyticPluginPath()
	if err := writeReplPluginConfig(main, wire.Config{Plugin: ReplicationPluginMariaDBMariaDBCDC, Enabled: false, SourceCluster: "tpcc",
		Source: wire.Endpoint{Host: "db1.tpcc", Port: 3306}, Target: wire.Endpoint{Host: "db1.search", Port: 3306}}); err != nil {
		t.Fatal(err)
	}
	put := func(name string) {
		t.Helper()
		if err := cl.Conf.PutReplicationPluginIndex(config.ReplicationPluginIndex{Name: name, SQL: "SELECT id FROM app." + name, SlaveSchema: "app", SlaveTable: name}); err != nil {
			t.Fatal(err)
		}
		if err := cl.writeReplPluginIndexes(); err != nil {
			t.Fatal(err)
		}
	}
	read := func(path string) wire.Config {
		t.Helper()
		var c wire.Config
		if _, err := toml.DecodeFile(path, &c); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		return c
	}
	put("products")
	path := cl.analyticIndexPath("products")
	// the switchover: the supervisor moves the index to the new master
	moved := read(path)
	moved.Source.Host, moved.Source.Port = "db2.tpcc", 3307
	if err := writeReplPluginConfig(path, moved); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(path)
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	put("categories")
	if c := read(path); c.Source.Host != "db2.tpcc" || c.Source.Port != 3307 {
		t.Fatalf("an index put moved the index back to the old master: %+v", c.Source)
	}
	after, _ := os.ReadFile(path)
	if info, err := os.Stat(path); err != nil || !info.ModTime().Equal(old) || string(after) != string(before) {
		t.Fatalf("an index put rewrote another index's TOML (its plugin restarts): %v %v", err, info.ModTime())
	}
	// a new index starts from the child's TOML; the supervisor follows it before it ever runs
	if c := read(cl.analyticIndexPath("categories")); c.Source.Host != "db1.tpcc" {
		t.Fatalf("a new index's source: %+v", c.Source)
	}
}

// The whole-table feed of an index-mode child, off by design, is no link: only its indexes are.
func TestIndexModeChildHidesItsWholeTableFeed(t *testing.T) {
	cl := &Cluster{Name: "dwh", Conf: &config.Config{WorkingDir: t.TempDir(), ReplicationPluginDestination: ReplicationPluginMariaDBMariaDBCDC}}
	if err := writeReplPluginConfig(cl.analyticPluginPath(), wire.Config{Plugin: ReplicationPluginMariaDBMariaDBCDC, Enabled: false, SourceCluster: "tpcc"}); err != nil {
		t.Fatal(err)
	}
	if err := cl.Conf.PutReplicationPluginIndex(config.ReplicationPluginIndex{Name: "sales", SQL: "SELECT 1", SlaveSchema: "dwh", SlaveTable: "sales"}); err != nil {
		t.Fatal(err)
	}
	if err := cl.writeReplPluginIndexes(); err != nil {
		t.Fatal(err)
	}
	paths, _ := cl.cdcFeedConfigs()
	if len(paths) != 1 || paths[0] != cl.analyticIndexPath("sales") {
		t.Fatalf("links of an index-mode child: %v", paths)
	}
}

// A TOML written again with the same content keeps its time: the supervisor restarts a plugin
// whose TOML's time changes.
func TestWriteReplPluginTOMLUnchangedKeepsTime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index-a.toml")
	cfg := wire.Config{Plugin: "innodb", Enabled: true}
	if err := writeReplPluginTOML(path, cfg, "# h\n"); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	if err := writeReplPluginTOML(path, cfg, "# h\n"); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(path); !st.ModTime().Equal(old) {
		t.Fatalf("an unchanged TOML was rewritten: %v", st.ModTime())
	}
	cfg.Enabled = false
	if err := writeReplPluginTOML(path, cfg, "# h\n"); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(path); st.ModTime().Equal(old) {
		t.Fatal("a changed TOML was not written")
	}
}

// An index's TOML takes the settings as they are now (max_pending_mb, the writer memory), not the main TOML's copy of a former value.
func TestAnalyticIndexTakesCurrentSettings(t *testing.T) {
	cl := &Cluster{Name: "dwh", Conf: &config.Config{WorkingDir: t.TempDir(), ReplicationPluginDestination: "innodb", ReplicationPluginThreads: 16, ProvMem: "16384", ReplicationPluginColumnstoreVersions: true}}
	// the main TOML of a child started before columnstore_versions existed: none written (false)
	base := wire.Config{Plugin: CanonicalReplicationPluginName("innodb"), Enabled: true, SourceCluster: "tpcc", MaxPendingMB: 1024,
		Source: wire.Endpoint{Host: "db1.tpcc", Port: 3306}, Target: wire.Endpoint{Host: "db1.dwh", Port: 3306}, ServerID: 7}
	if err := writeReplPluginConfig(cl.analyticPluginPath(), base); err != nil {
		t.Fatal(err)
	}
	if err := cl.Conf.PutReplicationPluginIndex(config.ReplicationPluginIndex{Name: "r", Mode: "table", Tables: []string{"app.r"}, SlaveSchema: "dwh_r"}); err != nil {
		t.Fatal(err)
	}
	if err := cl.writeReplPluginIndexes(); err != nil {
		t.Fatal(err)
	}
	var c wire.Config
	if _, err := toml.DecodeFile(cl.analyticIndexPath("r"), &c); err != nil {
		t.Fatal(err)
	}
	if c.MaxPendingMB != 8192 || c.InitWriterMemoryMB != 2048 {
		t.Fatalf("max_pending_mb %d init_writer_memory_mb %d", c.MaxPendingMB, c.InitWriterMemoryMB)
	}
	if !c.ColumnstoreVersions {
		t.Fatal("columnstore_versions not taken from replication-plugin-columnstore-versions: a ColumnStore reload would build in place")
	}
}

// A MyRocks index's parts are at most rocksdbPartMB (one transaction under the row lock default);
// every other engine keeps replication-plugin-restore-batch-gb.
func TestIndexPartMB(t *testing.T) {
	rocks := config.ReplicationPluginIndex{Name: "r", TargetEngine: "RocksDB"}
	for in, want := range map[int]int{0: 100, 1024: 100, 64: 64} {
		if got := indexPartMB(rocks, in); got != want {
			t.Errorf("MyRocks, setting %d: %d, want %d", in, got, want)
		}
	}
	if got := indexPartMB(config.ReplicationPluginIndex{Name: "d", TargetEngine: "DuckDB"}, 1024); got != 1024 {
		t.Errorf("DuckDB keeps the setting: %d", got)
	}
}
