// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/signal18/replication-manager/cluster/replplugin/wire"
	"github.com/signal18/replication-manager/config"
)

// One child holds indexes of several destinations side by side: each destination is a TOML, a
// process and a position of its own (CDC_S3_STREAM.md); an index without a destination goes
// through the child's own plugin; a destination left without an index is disabled, its position
// kept.
func TestAnalyticIndexDestinations(t *testing.T) {
	cl := &Cluster{Name: "dwh", Conf: &config.Config{WorkingDir: t.TempDir(), ReplicationPluginDestination: "innodb"}}
	main := cl.analyticPluginPath()
	base := wire.Config{Plugin: CanonicalReplicationPluginName("innodb"), Enabled: true, SourceCluster: "tpcc",
		Source: wire.Endpoint{Host: "db1.tpcc", Port: 3306}, Target: wire.Endpoint{Host: "db1.dwh", Port: 3306},
		Rules: []wire.Rule{{Schema: "app", Tables: []string{"orders"}}}, StartGTID: "0-1-10", ServerID: 7}
	if err := writeReplPluginConfig(main, base); err != nil {
		t.Fatal(err)
	}
	idx := func(name, dest string) config.ReplicationPluginIndex {
		return config.ReplicationPluginIndex{Name: name, Mode: "table", Tables: []string{"app." + name}, SlaveSchema: "dwh_" + name, Destination: dest}
	}
	for _, e := range []config.ReplicationPluginIndex{idx("a", ""), idx("b", "duckdb"), idx("c", "duckdb"), idx("d", "s3")} {
		if err := cl.Conf.PutReplicationPluginIndex(e); err != nil {
			t.Fatal(err)
		}
	}
	if err := cl.writeReplPluginIndexes(); err != nil {
		t.Fatal(err)
	}
	if err := cl.Conf.PutReplicationPluginIndex(idx("all", "")); err == nil {
		t.Fatal("the index name all is reserved for the whole published pattern")
	}
	read := func(path string) wire.Config {
		t.Helper()
		var c wire.Config
		if _, err := toml.DecodeFile(path, &c); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		return c
	}
	names := func(c wire.Config) []string {
		var out []string
		for _, i := range c.Indexes {
			out = append(out, i.Name)
		}
		return out
	}
	if m := read(main); len(m.Indexes) != 1 || m.Indexes[0].Name != "a" || len(m.Rules) != 1 {
		t.Fatalf("the child's own plugin: indexes %v rules %v, want a and its seed's rule", names(m), m.Rules)
	}
	duck := cl.analyticIndexPath(CanonicalReplicationPluginName("duckdb"))
	if filepath.Base(duck) != replPluginIndexDestPrefix+CanonicalReplicationPluginName("duckdb")+".toml" {
		t.Fatalf("duckdb's TOML %s", duck)
	}
	d := read(duck)
	if got := names(d); len(got) != 2 || got[0] != "b" || got[1] != "c" || !d.Enabled || d.Plugin != CanonicalReplicationPluginName("duckdb") ||
		len(d.Rules) != 0 || d.StartGTID != "" || d.ServerID == base.ServerID || d.Source != base.Source || d.Target != base.Target {
		t.Fatalf("duckdb's TOML: %+v", d)
	}
	if _, err := os.Stat(wire.StatePath(duck)); err != nil {
		t.Fatalf("duckdb's state, a done restore (its indexes init by SELECT): %v", err)
	}
	s3 := cl.analyticIndexPath(CanonicalReplicationPluginName("s3"))
	if got := names(read(s3)); len(got) != 1 || got[0] != "d" {
		t.Fatalf("s3's TOML: %v", got)
	}
	if paths := cl.analyticPluginPaths(); len(paths) != 3 || paths[0] != main {
		t.Fatalf("the child's plugin TOMLs: %v", paths)
	}
	// the S3 index removed: its destination is disabled, its TOML and position kept
	cl.Conf.DeleteReplicationPluginIndex("d")
	if err := cl.writeReplPluginIndexes(); err != nil {
		t.Fatal(err)
	}
	if c := read(s3); c.Enabled || len(c.Indexes) != 0 {
		t.Fatalf("a destination without an index: %+v", c)
	}
	if c := read(duck); !c.Enabled || len(c.Indexes) != 2 {
		t.Fatalf("duckdb's TOML after another destination's change: %+v", c)
	}
}
