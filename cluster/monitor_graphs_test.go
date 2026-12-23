// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/signal18/replication-manager/config"
)

// Every product monitor declares its graphs, bounded (F4), each key once, a key fit for a graphite
// segment, and the lines of one chart in one unit and one kind (counter or level).
func TestProductMonitorGraphsDeclared(t *testing.T) {
	for _, name := range AppProductMonitorNames() {
		m, _ := appProductMonitorByName(name)
		g := m.Graphs()
		if len(g) == 0 || len(g) > maxMonitorGraphs {
			t.Fatalf("%s: %d graphs, want 1..%d", name, len(g), maxMonitorGraphs)
		}
		keys, units, counters := map[string]bool{}, map[string]string{}, map[string]bool{}
		for _, v := range g {
			if v.Key == "" || strings.ContainsAny(v.Key, ".*{}[], ") || keys[v.Key] {
				t.Fatalf("%s: key %q empty, not a graphite segment or twice", name, v.Key)
			}
			keys[v.Key] = true
			if v.Label == "" || v.Chart == "" || v.Unit == "" {
				t.Fatalf("%s: %q has no label, chart or unit", name, v.Key)
			}
			if u, ok := units[v.Chart]; ok && u != v.Unit {
				t.Fatalf("%s: chart %q mixes %s and %s", name, v.Chart, u, v.Unit)
			}
			units[v.Chart] = v.Unit
			// a chart draws rates or levels, never both (its title and axis say which)
			if c, ok := counters[v.Chart]; ok && c != v.Counter {
				t.Fatalf("%s: chart %q mixes counters and levels", name, v.Chart)
			}
			counters[v.Chart] = v.Counter
			if v.Aggregate != "" && v.Aggregate != "sum" && v.Aggregate != "max" {
				t.Fatalf("%s: %q aggregate %q", name, v.Key, v.Aggregate)
			}
		}
	}
}

// The declared keys are keys the product's status really has (a typo would graph nothing): read
// from each plugin's own status builder on a full answer.
func TestProductMonitorGraphsKeysExist(t *testing.T) {
	prev := &AppProductStatus{CheckedAt: time.Now(), Counters: map[string]int64{"uptime": 90, "queries": 500, "cmds": 10}}
	statuses := map[string]*AppProductStatus{
		"clickhouse": clickhouseStatusFrom(map[string]string{"version": "26.8", "uptime": "10", "memory_used": "100", "memory_limit": "1000", "merges": "1", "queries": "2",
			"parts": "3", "rows": "4", "bytes": "5", "max_parts": "3", "readonly_replicas": "0", "replication_queue": "0"}),
		"memcached": memcachedStatusFromStats(map[string]string{"version": "1.6", "uptime": "100", "curr_items": "1", "curr_connections": "2", "evictions": "0",
			"get_hits": "5", "get_misses": "1", "bytes": "10", "limit_maxbytes": "100", "cmd_get": "20", "cmd_set": "10"}, prev),
		"redis": redisStatusFromInfo(map[string]string{"redis_version": "8.0", "used_memory": "10", "maxmemory": "100", "instantaneous_ops_per_sec": "3",
			"keyspace_hits": "5", "keyspace_misses": "1", "evicted_keys": "0", "expired_keys": "0", "connected_clients": "1", "blocked_clients": "0",
			"role": "master", "connected_slaves": "1", "master_repl_offset": "100", "slave0": "ip=10.0.0.2,port=6379,state=online,offset=90,lag=0", "db0": "keys=4,expires=0"}, nil),
		"manticore": manticoreStatusFrom(map[string]string{"version": "13", "uptime": "100", "connections": "7", "queries": "1000"}, 1, []string{"s"},
			map[string]map[string]string{"s": {"indexed_documents": "1", "disk_bytes": "2", "ram_bytes": "3"}}, prev),
		"elasticsearch": elasticsearchStatusFrom(esRoot{}, esHealth{Status: "green", NumberOfNodes: 1, NumberOfDataNodes: 1, ActiveShards: 1},
			[]esCatIndex{{Index: "i", Health: "green", Docs: "10", Store: "100"}}),
		"rustfs": rustfsStatusFrom(rustfsReady{Ready: true, Status: "ok", Version: "1"}),
	}
	for name, st := range statuses {
		m, ok := appProductMonitorByName(name)
		if !ok {
			t.Fatalf("%s not registered", name)
		}
		for _, g := range m.Graphs() {
			if _, ok := graphValue(st.Values[g.Key]); !ok {
				t.Errorf("%s: declared key %q not a number in its status (%q)", name, g.Key, st.Values[g.Key])
			}
		}
	}
}

// The series of a check: the declared keys only, a true/false as 1/0, a word never; a per-table
// key the status carries is never a series (F4); a counter as its rate since the previous check,
// nothing the first time or after a restart.
func TestProductGraphMetrics(t *testing.T) {
	graphs := []MonitorGraph{{Key: "used_memory"}, {Key: "ready"}, {Key: "health"}, {Key: "absent"}, {Key: "queries", Counter: true}}
	at := time.Unix(1000, 0)
	st := &AppProductStatus{CheckedAt: at, Values: map[string]string{"used_memory": "123", "ready": "true", "health": "green", "table_x_documents": "9", "queries": "700"}}
	series := func(prev *AppProductStatus) map[string]string {
		got := map[string]string{}
		for _, m := range productGraphMetrics("app.c1.valkey1", graphs, prev, st) {
			got[m.Name] = m.Value
		}
		return got
	}
	got := series(nil)
	want := map[string]string{"app.c1.valkey1.used_memory": "123", "app.c1.valkey1.ready": "1"}
	if len(got) != len(want) {
		t.Fatalf("first check: got %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("%s = %q, want %q (%v)", k, got[k], v, got)
		}
	}
	prev := &AppProductStatus{CheckedAt: at.Add(-50 * time.Second), Values: map[string]string{"queries": "200"}}
	if got := series(prev); got["app.c1.valkey1.queries"] != "10.000" {
		t.Fatalf("rate: %v", got)
	}
	prev.Values["queries"] = "900" // restarted: no rate
	if got := series(prev); got["app.c1.valkey1.queries"] != "" {
		t.Fatalf("after a restart: %v", got)
	}
	if got := series(&AppProductStatus{CheckedAt: at.Add(-time.Minute), Error: "refused"}); got["app.c1.valkey1.queries"] != "" {
		t.Fatalf("after a failed check: %v", got)
	}
	if v, ok := graphValue("false"); !ok || v != "0" {
		t.Fatalf("false -> %q %v", v, ok)
	}
}

// An app's check queues its declared values under app.<cluster>.<app>, and its API view hands the
// page the same path and declaration; nothing without graphite.
func TestAppProductMetricsSent(t *testing.T) {
	cl := &Cluster{Name: "dm-dwh", Conf: &config.Config{GraphiteMetrics: true, GraphiteEmbedded: true, MonitorAppProduct: true}}
	cl.ClusterGraphite = &ClusterGraphite{cl: cl}
	app := &App{Name: "valkey.1", Mutex: &sync.Mutex{}, ClusterGroup: cl, AppConfig: &config.AppConfig{AppMonitorMode: "redis", Deployment: &config.Deployment{}}}
	m, _ := appProductMonitorByName("redis")
	st := &AppProductStatus{CheckedAt: time.Now(), Values: map[string]string{"used_memory": "10", "maxmemory_policy": "allkeys-lru", "keys": "3"}}
	app.sendProductMetrics(m, nil, st)
	names := map[string]bool{}
	for _, x := range cl.ClusterGraphite.metrics {
		names[x.Name] = true
	}
	if len(names) != 2 || !names["app.dm-dwh.valkey-1.used_memory"] || !names["app.dm-dwh.valkey-1.keys"] {
		t.Fatalf("queued %v", names)
	}
	g := app.GraphsOf()
	if g == nil || g.Path != "app.dm-dwh.valkey-1" || len(g.Metrics) != len(m.Graphs()) || !g.Rates {
		t.Fatalf("graphs %+v", g)
	}
	if v := app.GetAppAPIView(); v.Graphs == nil || v.Graphs.Path != g.Path || v.ConfiguratorType != "valkey" {
		t.Fatalf("API view graphs %+v", v.Graphs)
	}
	cl.Conf.GraphiteMetrics = false
	cl.ClusterGraphite.metrics = nil
	app.sendProductMetrics(m, nil, st)
	if len(cl.ClusterGraphite.metrics) != 0 {
		t.Fatal("sent with graphite off")
	}
	// without a product monitor (port mode): nothing to draw
	app.AppConfig.AppMonitorMode = "port"
	if app.GraphsOf() != nil {
		t.Fatal("graphs without a product monitor")
	}
}

// A proxy's graphs are its FetchStats series, one per backend under proxy.<type><id>.
func TestProxyGraphs(t *testing.T) {
	p := &Proxy{Type: "proxysql", Id: "px42"}
	g := p.GraphsOf()
	if g.Path != "proxy.proxysqlpx42.*" || len(g.Metrics) != 4 || g.Rates {
		t.Fatalf("%+v", g)
	}
}

// The one graphite cleaner: a backend, a host, a unit name each become one path segment; a proxy's
// backends are walked writers then readers, each with its side (FetchStats and the network units).
func TestGraphiteTokenAndProxyBackends(t *testing.T) {
	for in, want := range map[string]string{"172.18.0.2:3306": "172-18-0-2-3306", "db1.dm-dwh.svc.rs1": "db1-dm-dwh-svc-rs1", "a b/c(d)`?": "a_b_c-d-"} {
		if got := GraphiteToken(in); got != want {
			t.Errorf("GraphiteToken(%q) = %q, want %q", in, got, want)
		}
	}
	p := &Proxy{BackendsWrite: []Backend{{PrxName: "w1"}}, BackendsRead: []Backend{{PrxName: "r1"}, {PrxName: "r2"}}}
	b := p.SidedBackends()
	if len(b) != 3 || b[0].Side != "rw" || b[0].PrxName != "w1" || b[1].Side != "ro" || b[2].PrxName != "r2" {
		t.Fatalf("%+v", b)
	}
}
