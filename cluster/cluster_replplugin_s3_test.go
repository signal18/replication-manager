// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"bufio"
	"bytes"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/signal18/replication-manager/cluster/replplugin/wire"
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
	if got, err := ReplicationStreamPath("d.s.z", "dev3-tpcc", "repl-mariadb-mariadb-cdc"); err != nil || got != "publishers/repl-mariadb-mariadb-cdc/d.s.z/dev3-tpcc" {
		t.Errorf("path %q %v", got, err)
	}
	if _, err := ReplicationStreamPath("", "c", "p"); err == nil {
		t.Error("a path without the source URI")
	}
	if _, err := ReplicationStreamPath("d.s.z", "../x", "p"); err == nil {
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
	keys := func() (wire.S3Credentials, error) { n++; return wire.S3Credentials{AccessKey: "a", SecretKey: "s", SessionToken: "t"}, nil }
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

func (w *lockedWriter) Write(p []byte) (int, error) { w.mu.Lock(); defer w.mu.Unlock(); return w.b.Write(p) }

// The apply end of a stream shows the stream's origin as its source, as a channel shows its master.
func TestStreamOriginAsSource(t *testing.T) {
	for p, want := range map[string]string{
		"2/publishers/repl-mariadb-mariadb-cdc/a.b.c/dev3-tpcc": "a.b.c/dev3-tpcc",
		"publishers/repl-mariadb-mariadb-cdc/a.b.c/c1":          "a.b.c/c1",
		"other/prefix":                                          "",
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
