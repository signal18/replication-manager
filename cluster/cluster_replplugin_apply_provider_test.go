// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/config"
)

// A DuckDB index of the MariaDB destination (CDC_CORE.md "Engine apply providers"): its link is
// repl-mariadb-mariadb-cdc with the engine DuckDB, its process the enterprise DuckDB plugin's
// binary. An analytic child whose index TOMLs were written before (plugin and destination
// repl-mariadb-duckdb-cdc, one TOML per index, its position keyed by the TOML's name) keeps them
// as they are: not rewritten (their time unchanged, so the supervisor restarts nothing), the old
// names read as aliases.
func TestDuckDBIndexOfAnOlderChildKeepsItsTOML(t *testing.T) {
	// the settings in force are the ones that older TOML was rendered with (the TOMLs render every
	// setting from the configuration, applyReplPluginSettings): only the names are under test
	cl := &Cluster{Name: "dwh", Conf: &config.Config{WorkingDir: t.TempDir(), ReplicationPluginDestination: ReplicationPluginMariaDBMariaDBCDC,
		ReplicationPluginThreads: 2, ReplicationPluginReloadShadow: true, ReplicationPluginLoadPkOrder: true, ReplicationPluginInitLanes: true,
		ReplicationPluginIndexPkOnly: true, ReplicationPluginManticorePerPartition: true}}
	base := wire.Config{Plugin: ReplicationPluginMariaDBMariaDBCDC, Destination: ReplicationPluginMariaDBMariaDBCDC, Enabled: true, Mode: "csv",
		SourceCluster: "tpcc", Source: wire.Endpoint{Host: "db1.tpcc", Port: 3306, User: "root"}, Target: wire.Endpoint{Host: "db1.dwh", Port: 3306, User: "root"},
		BatchTimeoutMs: 10000, MaxPendingMB: 1024, BatchMB: 64, Threads: 2, ServerID: 7}
	if err := writeReplPluginConfig(cl.analyticPluginPath(), base); err != nil {
		t.Fatal(err)
	}
	// the cluster's indexes as such a child holds them: by engine, and one routed by its
	// destination's short name, as a TOML written before the engines held it
	for _, e := range []config.ReplicationPluginIndex{
		{Name: "sales_innodb", SQL: "SELECT 1", SlaveSchema: "dwh", SlaveTable: "sales_innodb", TargetEngine: "InnoDB"},
		{Name: "sales_duckdb", SQL: "SELECT 1", SlaveSchema: "dwh", SlaveTable: "sales_duckdb", TargetEngine: "DuckDB"},
		{Name: "stock_duckdb", SQL: "SELECT 2", SlaveSchema: "dwh", SlaveTable: "stock_duckdb", TargetEngine: "DuckDB"},
		{Name: "legacy", SQL: "SELECT 3", SlaveSchema: "dwh", SlaveTable: "legacy", Destination: "duckdb"},
	} {
		if err := cl.Conf.PutReplicationPluginIndex(e); err != nil {
			t.Fatal(err)
		}
	}
	// stored before the document id existed: no doc-id (nil), as a running child's config holds them
	for i := range cl.Conf.ReplicationPluginIndexes {
		cl.Conf.ReplicationPluginIndexes[i].DocID = nil
	}
	// index-sales_duckdb.toml as the child wrote it before, by hand here (the shape of a running
	// child's file): plugin and destination repl-mariadb-duckdb-cdc. Its merge interval is the
	// column stores' default and maximum (60 s, 3600 s): a DuckDB index never merges at 0, so a file
	// with 0 is rewritten, which is right; the test is about the plugin and destination names.
	var gen int64
	for _, e := range cl.Conf.ReplicationPluginIndexList() {
		if e.Name == "sales_duckdb" {
			gen = e.Generation
		}
	}
	path := cl.analyticIndexPath("sales_duckdb")
	older := fmt.Sprintf(`# replication-manager: written at the seed of the child (#2015, CDC_CORE.md); its tables are in its state once the restore is done
plugin = "repl-mariadb-duckdb-cdc"
enabled = true
mode = "csv"
server_id = %d
batch_size = 0
batch_timeout_ms = 10000
start_gtid = ""
max_pending_mb = 1024
batch_mb = 64
restore_batch_timeout_ms = 0
restore_batch_mb = 0
source_channel = ""
destination = "repl-mariadb-duckdb-cdc"
source_cluster = "tpcc"
merge_interval_ms = 60000
merge_interval_max_ms = 3600000
source_kind = ""
threads = 2
role = ""
transport = ""

[source]
  host = "db1.tpcc"
  port = 3306
  user = "root"
  database = ""

[target]
  host = "db1.dwh"
  port = 3306
  user = "root"
  database = ""

[[index]]
  name = "sales_duckdb"
  sql = "SELECT 1"
  generation = %d
  slave_schema = "dwh"
  slave_table = "sales_duckdb"
  max_keys_per_batch = 0
  mode = ""
  init = ""
  backup_dir = ""
  range_step = 0
  partition_column = ""
  partition_period = ""
  partitions_ahead = 0
  partition_purge_after_days = 0
  target_engine = "DuckDB"
  engine = ""

[s3]
  endpoint = ""
  region = ""
  bucket = ""
  prefix = ""
  ensure_bucket = false
`, columnstorePluginServerID("dwh/index-sales_duckdb"), gen)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(older), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := wire.WriteState(wire.StatePath(path), wire.State{GTID: "0-1-20552", RestoreDone: true, Seq: 389}); err != nil {
		t.Fatal(err)
	}
	then := time.Now().Add(-time.Hour)
	if err := os.Chtimes(path, then, then); err != nil {
		t.Fatal(err)
	}

	if err := cl.writeReplPluginIndexes(); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); string(b) != older {
		t.Fatalf("the older DuckDB index TOML was rewritten:\n%s", b)
	}
	if st, _ := os.Stat(path); !st.ModTime().Equal(then) {
		t.Fatalf("the older DuckDB index TOML was written again (%v): its plugin would restart", st.ModTime())
	}
	if st, err := wire.ReadState(wire.StatePath(path)); err != nil || st.GTID != "0-1-20552" || st.Seq != 389 {
		t.Fatalf("its position: %+v %v", st, err)
	}

	// the process of each index: the DuckDB plugin's binary for the DuckDB ones and the legacy one
	for name, want := range map[string]string{"sales_innodb": ReplicationPluginMariaDBMariaDBCDC, "sales_duckdb": ReplicationPluginMariaDBDuckDBCDC,
		"stock_duckdb": ReplicationPluginMariaDBDuckDBCDC, "legacy": ReplicationPluginMariaDBDuckDBCDC} {
		c := readTOMLForTest(t, cl.analyticIndexPath(name))
		if c.Plugin != want || c.Destination != want || !c.Enabled {
			t.Errorf("index %s: plugin %s destination %s enabled %v, want %s", name, c.Plugin, c.Destination, c.Enabled, want)
		}
	}

	// the DuckDB binary as delivered before: its old name, its manifest without applyProvider
	writeFakeBinary(t, cl, "replplugin-duckdb", "exit 0", `{"name":"duckdb","kind":"replication-plugin","tier":"enterprise","tags":["duckdb","localinfile"],"flavor":"MariaDB","singleServer":true}`)

	// the links: every index a link of the MariaDB destination, the DuckDB ones with their engine
	// and their apply provider, the provider's tier kept (the binary run is the enterprise one)
	links := map[string]map[string]any{}
	for _, r := range cl.CDCReplications() {
		b, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		var j map[string]any
		json.Unmarshal(b, &j)
		links[r.Name()] = j
		if r.Name() == "cdc:index-sales_duckdb" && r.Plugin().Tier != config.ConstArchiveTierEnterprise {
			t.Errorf("the DuckDB index's link lost its provider's tier: %+v", r.Plugin())
		}
	}
	for name, want := range map[string][2]string{
		"cdc:index-sales_innodb": {"", ""},
		"cdc:index-sales_duckdb": {"DuckDB", ReplicationPluginMariaDBDuckDBCDC},
		"cdc:index-stock_duckdb": {"DuckDB", ReplicationPluginMariaDBDuckDBCDC},
		"cdc:index-legacy":       {"duckdb", ReplicationPluginMariaDBDuckDBCDC},
	} {
		j := links[name]
		if j == nil || j["plugin"] != ReplicationPluginMariaDBMariaDBCDC || j["pluginLabel"] != "MariaDB CDC" || jsonString(j["engine"]) != want[0] || jsonString(j["applyPlugin"]) != want[1] {
			t.Errorf("link %s: %v, want plugin %s engine %q apply %q", name, j, ReplicationPluginMariaDBMariaDBCDC, want[0], want[1])
		}
	}
	// and through a JSON round trip (the API clients)
	var back ReplicationList
	b, _ := json.Marshal(cl.CDCReplications())
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	b2, _ := json.Marshal(back)
	if !strings.Contains(string(b2), `"applyPlugin":"repl-mariadb-duckdb-cdc"`) || !strings.Contains(string(b2), `"engine":"DuckDB"`) {
		t.Errorf("the engine and the apply provider lost in a round trip: %s", b2)
	}

	// the indexes as the GUI shows them
	for _, s := range cl.ReplicationPluginIndexStatus() {
		wantApply := ReplicationPluginMariaDBDuckDBCDC
		if s.Name == "sales_innodb" {
			wantApply = ""
		}
		if s.Plugin != ReplicationPluginMariaDBMariaDBCDC || s.ApplyPlugin != wantApply {
			t.Errorf("index %s: plugin %s apply %s", s.Name, s.Plugin, s.ApplyPlugin)
		}
	}

	// a TOML of the DuckDB plugin's short name (written before the repl-* names): the same link
	short := readTOMLForTest(t, path)
	short.Plugin, short.Destination = "duckdb", "duckdb"
	m, engine, apply := cl.cdcLinkManifest(short)
	if m.Name != ReplicationPluginMariaDBMariaDBCDC || engine != "DuckDB" || apply != ReplicationPluginMariaDBDuckDBCDC {
		t.Errorf("the short name's link: %s %s %s", m.Name, engine, apply)
	}
}

// The standalone DuckDB child (replication-plugin-destination = repl-mariadb-duckdb-cdc, table
// mode, no index) stays a link of the DuckDB plugin.
func TestDuckDBChildInTableModeStaysItsPlugin(t *testing.T) {
	cl := &Cluster{Name: "olap", Conf: &config.Config{WorkingDir: t.TempDir(), ReplicationPluginDestination: ReplicationPluginMariaDBDuckDBCDC}}
	cfg := wire.Config{Plugin: "duckdb", Destination: "duckdb", Enabled: true, Rules: []wire.Rule{{Schema: "shop", Tables: []string{"*"}}}}
	m, engine, apply := cl.cdcLinkManifest(cfg)
	if m.Name != ReplicationPluginMariaDBDuckDBCDC || m.Label != "DuckDB" || engine != "" || apply != "" {
		t.Errorf("the DuckDB child's link: %s %s %s %s", m.Name, m.Label, engine, apply)
	}
}

// The engine -> apply provider mapping is read from the manifests: a binary whose manifest
// declares applyProvider is the writer of that engine of the MariaDB destination; the DuckDB plugin
// is known by name (its binaries delivered before their manifest said so), installed or not (then
// refused with its reason, never written by another apply); S3 keeps its own plugin; the engines of
// the MariaDB destination itself have none.
func TestIndexEngineApplyProviderFromManifest(t *testing.T) {
	cl := &Cluster{Name: "dwh", Conf: &config.Config{WorkingDir: t.TempDir()}}
	for engine, want := range map[string]string{"DuckDB": ReplicationPluginMariaDBDuckDBCDC, "duckdb": ReplicationPluginMariaDBDuckDBCDC, "S3": ReplicationPluginMariaDBS3CDC,
		"": "", "InnoDB": "", "Aria": "", "Columnstore": "", "RocksDB": "", "foo": ""} {
		if got := cl.IndexEngineDestination(engine); got != want {
			t.Errorf("engine %q: %q, want %q", engine, got, want)
		}
	}
	writeFakeBinary(t, cl, "repl-mariadb-foo-cdc", "exit 0", `{"name":"repl-mariadb-foo-cdc","tier":"enterprise","applyProvider":{"plugin":"innodb","engines":["Foo"]}}`)
	// a log plugin's manifest in the same directory is no replication plugin
	writeFakeBinary(t, cl, "plugin-snapshot", "exit 0", `{"name":"snapshot","applyProvider":{"plugin":"repl-mariadb-mariadb-cdc","engines":["bar"]}}`)
	if got := cl.IndexEngineDestination("FOO"); got != "repl-mariadb-foo-cdc" {
		t.Errorf("the provider its manifest declares: %q", got)
	}
	if got := cl.IndexEngineDestination("bar"); got != "" {
		t.Errorf("a log plugin's manifest: %q", got)
	}
	m, engine, apply := cl.cdcLinkManifest(wire.Config{Plugin: "repl-mariadb-foo-cdc", Indexes: []wire.Index{{Name: "f", TargetEngine: "foo"}}})
	if m.Name != ReplicationPluginMariaDBMariaDBCDC || engine != "foo" || apply != "repl-mariadb-foo-cdc" || m.Tier != config.ConstArchiveTierEnterprise {
		t.Errorf("the provider's link: %+v %s %s", m, engine, apply)
	}
	// the delivered DuckDB binary, its manifest of before (no applyProvider): still the provider
	writeFakeBinary(t, cl, "replplugin-duckdb", "exit 0", `{"name":"duckdb","tier":"enterprise","tags":["duckdb","localinfile"]}`)
	if got := cl.IndexEngineDestination("DuckDB"); got != ReplicationPluginMariaDBDuckDBCDC {
		t.Errorf("the DuckDB binary of before: %q", got)
	}
}

func jsonString(v any) string {
	s, _ := v.(string)
	return s
}

func readTOMLForTest(t *testing.T, path string) wire.Config {
	t.Helper()
	var c wire.Config
	if _, err := toml.DecodeFile(path, &c); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return c
}

// A link stopped on purpose (enabled = false, its index kept) stays stopped when the indexes are
// written again: another index added must not restart it (T27; dm-dwh 03/12, a stopped DuckDB
// index re-enabled by the rewrite crashed its server again).
func TestStoppedIndexLinkStaysStoppedOnRewrite(t *testing.T) {
	cl := &Cluster{Name: "dwh", Conf: &config.Config{WorkingDir: t.TempDir(), ReplicationPluginDestination: ReplicationPluginMariaDBMariaDBCDC}}
	base := wire.Config{Plugin: ReplicationPluginMariaDBMariaDBCDC, Destination: ReplicationPluginMariaDBMariaDBCDC, Enabled: true, Mode: "csv",
		SourceCluster: "tpcc", Source: wire.Endpoint{Host: "db1.tpcc", Port: 3306, User: "root"}, Target: wire.Endpoint{Host: "db1.dwh", Port: 3306, User: "root"},
		BatchTimeoutMs: 10000, MaxPendingMB: 1024, BatchMB: 64, Threads: 2, ServerID: 7}
	if err := writeReplPluginConfig(cl.analyticPluginPath(), base); err != nil {
		t.Fatal(err)
	}
	put := func(name string) {
		if err := cl.Conf.PutReplicationPluginIndex(config.ReplicationPluginIndex{Name: name, SQL: "SELECT 1", SlaveSchema: "dwh", SlaveTable: name, TargetEngine: "InnoDB"}); err != nil {
			t.Fatal(err)
		}
		if err := cl.writeReplPluginIndexes(); err != nil {
			t.Fatal(err)
		}
	}
	put("sales_a")
	path := cl.analyticIndexPath("sales_a")
	if err := rewriteReplPluginConfigs([]string{path}, func(c *wire.Config) { c.Enabled = false }); err != nil {
		t.Fatal(err)
	}
	put("sales_b")
	var c wire.Config
	if _, err := toml.DecodeFile(path, &c); err != nil {
		t.Fatal(err)
	}
	if c.Enabled || len(c.Indexes) != 1 {
		t.Fatalf("the stopped index after a rewrite: enabled %v, %d indexes", c.Enabled, len(c.Indexes))
	}
	var b wire.Config
	if _, err := toml.DecodeFile(cl.analyticIndexPath("sales_b"), &b); err != nil || !b.Enabled {
		t.Fatalf("the new index: enabled %v %v", b.Enabled, err)
	}
}
