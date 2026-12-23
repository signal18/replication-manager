// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"bufio"
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/config"
)

func TestReplStreamIndexes(t *testing.T) {
	dict := []string{"tpcc.warehouse1", "tpcc.item1", "other.t", "TPCC.stock1"}
	got := replStreamIndexes("tpcc.*, other.t, tpcc.item1", dict)
	var names []string
	for _, i := range got {
		if i.Mode != "table" || len(i.Tables) != 1 || i.Init != "select" || i.Schema+"."+i.Tables[0][len(i.Schema)+1:] != i.Tables[0] {
			t.Fatalf("index %+v", i)
		}
		names = append(names, i.Name)
	}
	want := []string{"tpcc.item1", "tpcc.warehouse1", "other.t"} // TPCC is another schema
	if len(names) != len(want) {
		t.Fatalf("indexes %v, want %v", names, want)
	}
	for i := range want {
		if names[i] != want[i] {
			t.Fatalf("indexes %v, want %v", names, want)
		}
	}
	if len(replStreamIndexes("nothing.*", dict)) != 0 {
		t.Fatal("a schema with no table gave indexes")
	}
}

func TestReplStreamSettingChecks(t *testing.T) {
	for p, ok := range map[string]bool{"": true, "dev-a": true, "a.b_c": true, "..": false, "a/b": false, "a b": false} {
		if (CheckReplicationStreamName(p) == nil) != ok {
			t.Errorf("name %q", p)
		}
	}
	if got, err := ReplicationStreamPath("d.s.z", "dev3-tpcc", "repl-mariadb-mariadb-cdc", "all"); err != nil || got != "publishers/repl-mariadb-mariadb-cdc/d.s.z/dev3-tpcc/all" {
		t.Errorf("path %q %v", got, err)
	}
	if _, err := ReplicationStreamPath("d.s.z", "c", "p", ""); err == nil {
		t.Fatal("a stream path without its index")
	}
	if got, _ := ReplicationStreamPath("d.s.z", "c", "p", "orders"); got != "publishers/p/d.s.z/c/orders" {
		t.Fatalf("an index stream's path %q", got)
	}
	if _, err := ReplicationStreamPath("", "c", "p", "all"); err == nil {
		t.Error("a path without the source URI")
	}
	if _, err := ReplicationStreamPath("d.s.z", "../x", "p", "all"); err == nil {
		t.Error("a path out of its folder")
	}
	for v, ok := range map[string]bool{"tpcc.*": true, "a.b, c.d": true, "": true, "a": false, "*.t": false, "a.b.c": false} {
		if (CheckReplicationTablePatterns(v) == nil) != ok {
			t.Errorf("tables %q", v)
		}
	}
}

// The keys go to the running plugin's stdin as frames, never anywhere else.
func TestRenewReplStreamKeys(t *testing.T) {
	old := replStreamKeysRenew
	replStreamKeysRenew = 10 * time.Millisecond
	defer func() { replStreamKeysRenew = old }()
	var mu sync.Mutex
	var buf bytes.Buffer
	done := make(chan struct{})
	n := 0
	keys := func() (wire.S3Credentials, error) {
		n++
		return wire.S3Credentials{AccessKey: "a", SecretKey: "s", SessionToken: "t"}, nil
	}
	go renewReplStreamKeys(&lockedWriter{&mu, &buf}, func() func() { return func() {} }, keys, done, func(err error) { t.Error(err) })
	time.Sleep(60 * time.Millisecond)
	close(done)
	mu.Lock()
	defer mu.Unlock()
	in, payload, err := wire.ReadInput(bufio.NewReader(bytes.NewReader(buf.Bytes())))
	var c wire.S3Credentials
	if err != nil || in.Type != wire.InputS3Credentials || json.Unmarshal(payload, &c) != nil || c.SessionToken != "t" {
		t.Fatalf("frame %+v %v", in, err)
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	b  *bytes.Buffer
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

// The apply end of a stream shows the stream's origin as its source, as a channel shows its master.
func TestStreamOriginAsSource(t *testing.T) {
	for p, want := range map[string]string{
		"2/publishers/repl-mariadb-mariadb-cdc/a.b.c/dev3-tpcc": "a.b.c/dev3-tpcc",
		"publishers/repl-mariadb-mariadb-cdc/a.b.c/c1":          "a.b.c/c1",
		"publishers/repl-mariadb-mariadb-cdc/a.b.c/c1/orders":   "a.b.c/c1",
		"other/prefix": "",
	} {
		if got := streamOrigin(p); got != want {
			t.Errorf("%s: %q", p, got)
		}
	}
	feed := wire.Config{Role: wire.RoleApply, Transport: wire.TransportS3, S3: wire.S3Stream{Prefix: "2/publishers/p/u.v.w/src"}}
	if cdcSourceOf(feed) != "u.v.w/src" || cdcSourcePortOf(feed) != "" {
		t.Fatalf("feed source %q", cdcSourceOf(feed))
	}
	local := wire.Config{Source: wire.Endpoint{Host: "db1", Port: 3306}}
	if cdcSourceOf(local) != "db1" || cdcSourcePortOf(local) != "3306" {
		t.Fatal("a local feed's source changed")
	}
}

type nopWriteCloser struct{ *bytes.Buffer }

func (nopWriteCloser) Close() error { return nil }

// The stream's cap reaches the running publisher on its stdin, once per value and per process:
// never a restart, never the same frame every tick (CDC_S3_STREAM.md, the bounded stream).
func TestPushReplStreamCap(t *testing.T) {
	cluster := &Cluster{Name: "src", Conf: &config.Config{}, replPlugins: map[string]*replPluginRunner{}}
	var buf bytes.Buffer
	r := &replPluginRunner{stdin: nopWriteCloser{&buf}, gen: 1}
	cluster.replPlugins["publish.toml"] = r
	frames := func() int { return strings.Count(buf.String(), `"type":"`+wire.InputStreamCap+`"`) }
	c := wire.StreamCap{MaxBytes: 30 << 30, MaxAgeSeconds: 7 * 86400}
	cluster.pushReplStreamCap("publish.toml", c)
	cluster.pushReplStreamCap("publish.toml", c)
	if frames() != 1 {
		t.Fatalf("the same cap sent %d times, want once", frames())
	}
	r.gen = 2 // the publisher restarted: it needs the cap again
	cluster.pushReplStreamCap("publish.toml", c)
	c.MaxBytes = 20 << 30
	cluster.pushReplStreamCap("publish.toml", c)
	if frames() != 3 {
		t.Fatalf("a restart and a new value: %d frames, want 3", frames())
	}
	if !strings.Contains(buf.String(), `"maxBytes":21474836480`) {
		t.Errorf("the new cap is not in the frame: %s", buf.String())
	}
	cluster.pushReplStreamCap("absent.toml", c) // no publisher running: nothing, no panic
	if replStreamCapOf(nil) != (wire.StreamCap{}) {
		t.Error("no master: no cap")
	}
}

// The indexes and their streams (CDC_S3_STREAM.md): the destination reads its indexes (table mode,
// and index mode: its publisher unpacks it), or all when it names none; the publisher captures all for its table pattern and each
// index a subscriber declares, with that index's tables only; each stream end has its TOML.
func TestReplicationIndexStreams(t *testing.T) {
	dst := &Cluster{Name: "dwh", Conf: &config.Config{WorkingDir: t.TempDir()}}
	if names, _ := dst.replFeedIndexes(); len(names) != 1 || names[0] != config.ReplicationStreamAll {
		t.Fatalf("no index named: %v, want all", names)
	}
	for _, e := range []config.ReplicationPluginIndex{
		{Name: "orders", Mode: "table", Tables: []string{"app.orders"}, SlaveSchema: "dwh_innodb"},
		{Name: "stock", Mode: "table", Tables: []string{"app.stock"}, SlaveSchema: "dwh_duckdb", Destination: "duckdb"},
		{Name: "report", SQL: "SELECT o.id FROM app.orders o", SlaveSchema: "dwh_innodb", SlaveTable: "report"}, // index mode: unpacked by its publisher
	} {
		if err := dst.Conf.PutReplicationPluginIndex(e); err != nil {
			t.Fatal(err)
		}
	}
	names, defs := dst.replFeedIndexes()
	if len(names) != 3 || names[0] != "orders" || names[1] != "report" || names[2] != "stock" || defs["orders"].Schema != "dwh_innodb" || defs["orders"].Tables[0] != "app.orders" ||
		defs["report"].SQL == "" || defs["report"].TableMode() || defs["report"].Table != "report" {
		t.Fatalf("the destination's streams: %v %+v", names, defs)
	}
	if p := dst.replStreamTOML("feed", "orders"); filepath.Base(p) != "feed-orders.toml" {
		t.Fatalf("an index feed's TOML %s", p)
	}
	if p := dst.replStreamTOML("feed", config.ReplicationStreamAll); p != dst.replFeedPath() {
		t.Fatalf("all's feed TOML %s", p)
	}

	src := &Cluster{Name: "tpcc", Conf: &config.Config{ReplicationPluginPublishTables: "app.*"}}
	subs := []wire.S3Subscriber{
		{Cluster: "dwh", URI: "u", Stream: "orders", Index: defs["orders"]},
		{Cluster: "dwh", URI: "u", Stream: "stock", Index: defs["stock"]},
		{Cluster: "other", URI: "v", Stream: "orders", Index: &wire.Index{Name: "orders", Mode: "table", Tables: []string{"app.x"}}}, // the first one's definition wins
		{Cluster: "idx", URI: "w", Stream: "q", Index: &wire.Index{Name: "q", SQL: "SELECT 1"}},                                      // index mode: unpacked here
		{Cluster: "bad", URI: "w", Stream: "e", Index: &wire.Index{Name: "e"}},                                                       // no query, no table: refused
		{Cluster: "old", URI: "z", Stream: "all"},
	}
	pub, pdefs := src.replPublishIndexes(subs)
	if len(pub) != 4 || pub[0] != "all" || pub[1] != "orders" || pub[2] != "q" || pub[3] != "stock" {
		t.Fatalf("the published streams: %v", pub)
	}
	if pdefs["orders"].Tables[0] != "app.orders" || pdefs["orders"].Init != "select" || pdefs["all"] != nil {
		t.Fatalf("a declared index: %+v", pdefs["orders"])
	}
	src.Conf.ReplicationPluginPublishTables = ""
	if pub, _ := src.replPublishIndexes(subs[:1]); len(pub) != 1 || pub[0] != "orders" {
		t.Fatalf("no table pattern: %v, want the declared index only", pub)
	}
}
