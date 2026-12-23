// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// Package monitortest holds what the tests of the product monitors share: the status goldens
// (recorded on develop before the monitors moved to plugins/monitors, #2702), a whole check of a
// monitor, and the fake servers the checks talk to. Imported by tests only.
package monitortest

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/signal18/replication-manager/plugins/monitors"
)

// UpdateGolden: -update-monitor-golden rewrites the goldens (only when recording them).
var UpdateGolden = flag.Bool("update-monitor-golden", false, "rewrite the app product monitor goldens (only when recording them)")

// PrevAt: the fixed time of a previous check, so a status reading its deltas is reproducible.
var PrevAt = time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

// GoldenStatus is a product status with every field it carries, the ones its JSON hides included
// (Counters, Status, StatusLevel): the golden records what the monitor returned, whole.
type GoldenStatus struct {
	Kind        string             `json:"kind"`
	Product     string             `json:"product"`
	Flavor      string             `json:"flavor"`
	Version     string             `json:"version"`
	Role        string             `json:"role"`
	Values      map[string]string  `json:"values"`
	Counters    map[string]int64   `json:"counters"`
	Links       []monitors.Link    `json:"links"`
	Findings    []monitors.Finding `json:"findings"`
	Error       string             `json:"error"`
	Status      string             `json:"status"`
	StatusLevel string             `json:"statusLevel"`
}

// ToGolden: the golden form of a status.
func ToGolden(st *monitors.Status) GoldenStatus {
	return GoldenStatus{Kind: st.Kind, Product: st.Product, Flavor: st.Flavor, Version: st.Version, Role: st.Role, Values: st.Values, Counters: st.Counters,
		Links: st.Links, Findings: st.Findings, Error: st.Error, Status: st.Status, StatusLevel: st.StatusLevel}
}

// ToStatus: the status a golden recorded.
func (g GoldenStatus) ToStatus() *monitors.Status {
	return &monitors.Status{Kind: g.Kind, Product: g.Product, Flavor: g.Flavor, Version: g.Version, Role: g.Role, Values: g.Values, Counters: g.Counters,
		Links: g.Links, Findings: g.Findings, Error: g.Error, Status: g.Status, StatusLevel: g.StatusLevel}
}

// WithChecks: a status a monitor's Refresh built, with the findings of its Checks (prev the
// previous status), its observation dropped: what a whole check returns.
func WithChecks(m monitors.Monitor, st, prev *monitors.Status) *monitors.Status {
	st.Findings = m.Checks(st, prev)
	st.Observed = nil
	return st
}

// CompareStatuses compares (or records) the status golden of a product, in its package's testdata.
func CompareStatuses(t *testing.T, scenarios map[string]*monitors.Status) {
	t.Helper()
	g := map[string]GoldenStatus{}
	for name, st := range scenarios {
		g[name] = ToGolden(st)
	}
	Compare(t, filepath.Join("testdata", "status.golden.json"), g)
}

// Compare writes (when recording) or compares the JSON of v with the file at path.
func Compare(t *testing.T, path string, v interface{}) {
	t.Helper()
	got, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	if *UpdateGolden {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%s: %v (record it with -update-monitor-golden)", path, err)
	}
	if string(want) != string(got) {
		t.Fatalf("%s differs from the golden:\n--- got\n%s", path, got)
	}
}

// Check runs a whole check of a monitor against a target (a 5 s deadline).
func Check(t *testing.T, m monitors.Monitor, target monitors.Target) *monitors.Status {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	target.Timeout = 5 * time.Second
	st, err := monitors.Check(ctx, m, target)
	if err != nil {
		t.Fatalf("%s check: %v", m.Product(), err)
	}
	return st
}

// HTTP serves a body per path (the query left out), 404 for any other.
func HTTP(t *testing.T, bodies map[string]string) (host, port string) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, ok := bodies[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(b))
	}))
	t.Cleanup(srv.Close)
	host, port, _ = net.SplitHostPort(srv.Listener.Addr().String())
	return host, port
}

// Memcached answers "stats" with stats.
func Memcached(t *testing.T, stats string) (host, port string) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				if l, err := bufio.NewReader(c).ReadString('\n'); err == nil && strings.TrimSpace(l) == "stats" {
					c.Write([]byte(stats))
				}
			}(c)
		}
	}()
	host, port, _ = net.SplitHostPort(ln.Addr().String())
	return host, port
}

// RedisInfoMaster: the INFO of a Valkey master with a replica.
const RedisInfoMaster = `# Server
redis_version:7.2.4
valkey_version:8.0.1
uptime_in_seconds:120
# Clients
connected_clients:3
blocked_clients:0
# Memory
used_memory:1048576
maxmemory:0
maxmemory_policy:noeviction
# Persistence
rdb_changes_since_last_save:4
rdb_last_save_time:1764600000
rdb_last_bgsave_status:ok
aof_enabled:1
aof_last_write_status:ok
aof_last_bgrewrite_status:ok
# Stats
instantaneous_ops_per_sec:42
rejected_connections:0
evicted_keys:0
keyspace_hits:90
keyspace_misses:10
# Replication
role:master
connected_slaves:1
slave0:ip=10.0.0.2,port=6379,state=online,offset=900,lag=1
master_repl_offset:1000
# Keyspace
db0:keys=5,expires=0,avg_ttl=0
db1:keys=2,expires=0,avg_ttl=0
`

// Redis answers AUTH with the given password and INFO with info.
func Redis(t *testing.T, password, info string) (host, port string) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				r := bufio.NewReader(c)
				authed := password == ""
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					if !strings.HasPrefix(line, "*") {
						continue
					}
					var args []string
					n := 0
					for _, ch := range strings.TrimSpace(line[1:]) {
						n = n*10 + int(ch-'0')
					}
					for i := 0; i < n; i++ {
						r.ReadString('\n')
						a, _ := r.ReadString('\n')
						args = append(args, strings.TrimRight(a, "\r\n"))
					}
					switch strings.ToUpper(args[0]) {
					case "AUTH":
						if args[len(args)-1] == password {
							authed = true
							c.Write([]byte("+OK\r\n"))
						} else {
							c.Write([]byte("-WRONGPASS invalid username-password pair or user is disabled.\r\n"))
						}
					case "INFO":
						if !authed {
							c.Write([]byte("-NOAUTH Authentication required.\r\n"))
							continue
						}
						c.Write([]byte("$" + strconv.Itoa(len(info)) + "\r\n" + info + "\r\n"))
					}
				}
			}(c)
		}
	}()
	h, p, _ := net.SplitHostPort(ln.Addr().String())
	return h, p
}
