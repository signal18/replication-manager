// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
)

// The goldens of the app product monitors, recorded on develop before they move to
// plugins/monitors/<product> (one package per product): what each product check returns for a
// fixed input (its parsing, its values, its counters, its findings, its own status word), what each
// monitor declares (product, configurator type, graphs, tags, application), and the states the
// cluster opens from each status. Every commit of the move keeps them byte-identical; the status
// goldens live where the products go, so the moved tests read the same files.
// -update-monitor-golden rewrites them (only when recording).
var updateMonitorGolden = flag.Bool("update-monitor-golden", false, "rewrite the app product monitor goldens (only when recording them)")

// monitorGoldenProducts: the products whose status goldens are recorded, in file order.
var monitorGoldenProducts = []string{"clickhouse", "elasticsearch", "kafka", "manticore", "memcached", "php", "rabbitmq", "redis", "rustfs"}

// goldenProductStatus is a product status with every field it carries, the ones its JSON hides
// included (Counters, Status, StatusLevel): the golden records what the plugin returned, whole.
type goldenProductStatus struct {
	Kind        string              `json:"kind"`
	Product     string              `json:"product"`
	Flavor      string              `json:"flavor"`
	Version     string              `json:"version"`
	Role        string              `json:"role"`
	Values      map[string]string   `json:"values"`
	Counters    map[string]int64    `json:"counters"`
	Links       []AppProductLink    `json:"links"`
	Findings    []AppProductFinding `json:"findings"`
	Error       string              `json:"error"`
	Status      string              `json:"status"`
	StatusLevel string              `json:"statusLevel"`
}

func toGoldenStatus(st *AppProductStatus) goldenProductStatus {
	return goldenProductStatus{Kind: st.Kind, Product: st.Product, Flavor: st.Flavor, Version: st.Version, Role: st.Role, Values: st.Values, Counters: st.Counters,
		Links: st.Links, Findings: st.Findings, Error: st.Error, Status: st.Status, StatusLevel: st.StatusLevel}
}

func (g goldenProductStatus) status() *AppProductStatus {
	return &AppProductStatus{Kind: g.Kind, Product: g.Product, Flavor: g.Flavor, Version: g.Version, Role: g.Role, Values: g.Values, Counters: g.Counters,
		Links: g.Links, Findings: g.Findings, Error: g.Error, Status: g.Status, StatusLevel: g.StatusLevel}
}

// monitorStatusGoldenPath: the status golden of a product, in its future package's testdata.
func monitorStatusGoldenPath(product string) string {
	return filepath.Join("..", "plugins", "monitors", product, "testdata", "status.golden.json")
}

// compareMonitorGolden writes (when recording) or compares the JSON of v with the file at path.
func compareMonitorGolden(t *testing.T, path string, v interface{}) {
	t.Helper()
	got, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	if *updateMonitorGolden {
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

// goldenHTTP serves a body per path (the query left out), 404 for any other.
func goldenHTTP(t *testing.T, bodies map[string]string) (host, port string) {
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

// goldenMemcached answers "stats" with stats.
func goldenMemcached(t *testing.T, stats string) (host, port string) {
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

func goldenCheck(t *testing.T, product string, target AppProductTarget) *AppProductStatus {
	t.Helper()
	m, ok := appProductMonitorByName(product)
	if !ok {
		t.Fatalf("%s is not registered", product)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	target.Timeout = 5 * time.Second
	st, err := m.Check(ctx, target)
	if err != nil {
		t.Fatalf("%s check: %v", product, err)
	}
	return st
}

// goldenPrevAt: the fixed time of a previous check, so a status reading its deltas is reproducible.
var goldenPrevAt = time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

// monitorGoldenStatuses: per product, its scenarios (name -> status as the plugin returned it).
func monitorGoldenStatuses(t *testing.T) map[string]map[string]*AppProductStatus {
	out := map[string]map[string]*AppProductStatus{}
	add := func(product, scenario string, st *AppProductStatus) {
		if out[product] == nil {
			out[product] = map[string]*AppProductStatus{}
		}
		out[product][scenario] = st
	}

	// clickhouse: the read-only and healthy rows, and a whole check over HTTP
	add("clickhouse", "readonly", clickhouseStatusFrom(map[string]string{"version": "26.8.57.3", "readonly_replicas": "2", "replication_queue": "5"}))
	add("clickhouse", "healthy", clickhouseStatusFrom(map[string]string{"version": "26.8.57.3", "readonly_replicas": "0", "uptime": "100", "memory_used": "10", "maxmemory": "1000"}))
	ch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ping" {
			w.Write([]byte("Ok.\n"))
			return
		}
		q := r.URL.Query().Get("query")
		switch {
		case strings.Contains(q, "version()"):
			w.Write([]byte("version\tuptime\tmemory_used\tmerges\tqueries\n26.8.57.3\t100\t950\t2\t3\n"))
		case strings.Contains(q, "uniqExact"):
			w.Write([]byte("parts\trows\tbytes\ttables\n40\t1000000\t2048\t3\n"))
		case strings.Contains(q, "max_parts"):
			w.Write([]byte("max_parts_table\tmax_parts_partition\tmax_parts\nsales.orders\t202612\t3100\n"))
		case strings.Contains(q, "server_settings"):
			w.Write([]byte("memory_limit\n1000\n"))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(ch.Close)
	chHost, chPort, _ := net.SplitHostPort(ch.Listener.Addr().String())
	add("clickhouse", "check", goldenCheck(t, "clickhouse", AppProductTarget{Host: chHost, Port: chPort}))

	// elasticsearch: green with more indices than kept, yellow, red, and a whole check
	var idx []esCatIndex
	for i := 0; i < 20; i++ {
		idx = append(idx, esCatIndex{Index: fmt.Sprintf("i%02d", i), Health: "green", Docs: fmt.Sprint(i * 10), Store: "100"})
	}
	idx = append(idx, esCatIndex{Index: ".security-7", Docs: "999999", Store: "5"})
	root := esRoot{ClusterName: "c"}
	root.Version.Number = "8.17.4"
	add("elasticsearch", "green", elasticsearchStatusFrom(root, esHealth{Status: "green", NumberOfNodes: 1, NumberOfDataNodes: 1, ActiveShards: 20, ActiveShardsPercent: 100}, idx))
	add("elasticsearch", "yellow", elasticsearchStatusFrom(root, esHealth{Status: "yellow", UnassignedShards: 2}, nil))
	add("elasticsearch", "red", elasticsearchStatusFrom(root, esHealth{Status: "red"}, nil))
	esHost, esPort := goldenHTTP(t, map[string]string{
		"/":                `{"cluster_name":"c","version":{"number":"8.17.4"}}`,
		"/_cluster/health": `{"status":"yellow","number_of_nodes":1,"number_of_data_nodes":1,"active_shards":3,"unassigned_shards":1,"active_shards_percent_as_number":75.0}`,
		"/_cat/indices":    `[{"index":"orders","health":"yellow","docs.count":"12","store.size":"2048"},{"index":".kibana","health":"green","docs.count":"3","store.size":"10"}]`,
	})
	add("elasticsearch", "check", goldenCheck(t, "elasticsearch", AppProductTarget{Host: esHost, Port: esPort}))

	// kafka: an under-replicated partition, then an offline one
	id := "abc"
	topics := func(offline int) map[string]*kafkaTopicInfo {
		return map[string]*kafkaTopicInfo{
			"__consumer_offsets": {name: "__consumer_offsets", partitions: 50, internal: true},
			"orders":             {name: "orders", partitions: 3, endOffsets: 120, offline: offline},
			"lines":              {name: "lines", partitions: 1, endOffsets: 7, underReplicated: 1},
		}
	}
	add("kafka", "under_replicated", kafkaStatusFrom(1, 1, &id, "3.9", topics(0), []string{"lines", "orders"}))
	add("kafka", "offline", kafkaStatusFrom(3, 2, &id, "", topics(1), nil))
	add("kafka", "empty", kafkaStatusFrom(1, 1, nil, "4.0", map[string]*kafkaTopicInfo{}, nil))

	// manticore: the rate from a previous check, and a first check
	ms := map[string]string{"version": "13.2.3 bd8f8a5c@25100822", "uptime": "100", "connections": "7", "queries": "1000"}
	per := map[string]map[string]string{"sales": {"indexed_documents": "211985593", "disk_bytes": "1000", "ram_bytes": "10"}}
	add("manticore", "with_prev", manticoreStatusFrom(ms, 1, []string{"sales"}, per, &AppProductStatus{CheckedAt: goldenPrevAt, Counters: map[string]int64{"uptime": 90, "queries": 500}}))
	add("manticore", "first", manticoreStatusFrom(ms, 3, []string{"sales"}, per, nil))

	// memcached: a first check, then evictions while full, and a whole check
	stats := "STAT version 1.6.32\r\nSTAT uptime 100\r\nSTAT bytes 95\r\nSTAT limit_maxbytes 100\r\nSTAT evictions 7\r\nSTAT curr_connections 2\r\nSTAT max_connections 4096\r\nSTAT get_hits 3\r\nSTAT get_misses 1\r\nSTAT cmd_get 4\r\nSTAT cmd_set 6\r\nSTAT rejected_connections 0\r\nSTAT listen_disabled_num 0\r\nEND\r\n"
	s, err := readMemcachedStats(bufio.NewReader(strings.NewReader(stats)))
	if err != nil {
		t.Fatal(err)
	}
	first := memcachedStatusFromStats(s, nil)
	add("memcached", "first", first)
	prev := *first
	prev.CheckedAt = goldenPrevAt
	s2 := map[string]string{}
	for k, v := range s {
		s2[k] = v
	}
	s2["evictions"], s2["uptime"], s2["cmd_get"], s2["rejected_connections"] = "9", "110", "104", "2"
	add("memcached", "evicting", memcachedStatusFromStats(s2, &prev))
	mcHost, mcPort := goldenMemcached(t, stats)
	add("memcached", "check", goldenCheck(t, "memcached", AppProductTarget{Host: mcHost, Port: mcPort}))

	// php: the pool status with a previous check, a status not served
	add("php", "pool", phpStatusFrom(&phpFPMStatus{Pool: "www", ProcessManager: "dynamic", StartSince: 100, AcceptedConn: 600, ListenQueue: 1, MaxListenQueue: 3, ListenQueueLen: 128, IdleProcesses: 0, ActiveProcesses: 8, TotalProcesses: 8, MaxActiveProcesses: 8, MaxChildrenReached: 3, SlowRequests: 2},
		"", &AppProductStatus{CheckedAt: goldenPrevAt, Counters: map[string]int64{"uptime": 90, "accepted": 100, "max_children_reached": 1}}))
	add("php", "no_status", phpStatusFrom(nil, "connection refused", nil))

	// rabbitmq: more queues than kept, a disk alarm, and a whole check
	var ov rmqOverview
	ov.RabbitMQVersion, ov.ClusterName = "4.1.4", "rabbit@a"
	ov.QueueTotals.Messages, ov.QueueTotals.MessagesReady, ov.QueueTotals.MessagesUnacked = 42, 40, 2
	ov.ObjectTotals.Connections, ov.ObjectTotals.Queues = 3, 40
	ov.MessageStats.PublishDetails.Rate, ov.MessageStats.DeliverGetDetails.Rate = 1.5, 2.25
	var qs []rmqQueue
	for i := 0; i < 40; i++ {
		qs = append(qs, rmqQueue{Name: fmt.Sprintf("q%02d", i), Vhost: "/", Messages: int64(i), Consumers: 1, State: "running"})
	}
	add("rabbitmq", "queues", rabbitmqStatusFrom(ov, []rmqNode{{Name: "rabbit@a", Running: true, MemUsed: 50, MemLimit: 100, DiskFree: 1 << 30, FDUsed: 10, FDTotal: 1024}}, qs))
	add("rabbitmq", "disk_alarm", rabbitmqStatusFrom(ov, []rmqNode{{Name: "rabbit@a", Running: true, DiskFreeAlarm: true}}, nil))
	add("rabbitmq", "node_down", rabbitmqStatusFrom(ov, []rmqNode{{Name: "rabbit@a", Running: true, MemAlarm: true, MemUsed: 95, MemLimit: 100}, {Name: "rabbit@b", Running: false}}, nil))
	rmqHost, rmqPort := goldenHTTP(t, map[string]string{
		"/api/overview": `{"rabbitmq_version":"4.1.4","cluster_name":"rabbit@a","object_totals":{"connections":1,"channels":1,"exchanges":7,"queues":2,"consumers":1},"queue_totals":{"messages":5,"messages_ready":4,"messages_unacknowledged":1}}`,
		"/api/nodes":    `[{"name":"rabbit@a","running":true,"mem_used":50,"mem_limit":100,"disk_free":1000,"fd_used":5,"fd_total":100}]`,
		"/api/queues":   `{"items":[{"name":"orders","vhost":"/","messages":5,"messages_ready":4,"messages_unacknowledged":1,"consumers":1,"state":"running"}]}`,
	})
	add("rabbitmq", "check", goldenCheck(t, "rabbitmq", AppProductTarget{Host: rmqHost, Port: rmqPort}))

	// redis: a master with a replica, a replica down with persistence failing (with and without a
	// previous check), the AOF failing, a Valkey loading, and a whole check over RESP
	add("redis", "master", redisStatusFromInfo(parseRedisInfo(redisInfoMaster), nil))
	replica := parseRedisInfo("redis_version:7.2.4\nrole:slave\nmaster_host:10.0.0.1\nmaster_port:6379\nmaster_link_status:down\nused_memory:950\nmaxmemory:1000\nmaxmemory_policy:allkeys-lru\nevicted_keys:10\nrejected_connections:3\nrdb_last_bgsave_status:err\nrdb_changes_since_last_save:12\n")
	add("redis", "replica_down_prev", redisStatusFromInfo(replica, &AppProductStatus{Counters: map[string]int64{"evicted_keys": 4, "rejected_connections": 1}}))
	add("redis", "replica_down_first", redisStatusFromInfo(replica, nil))
	add("redis", "aof_failing", redisStatusFromInfo(parseRedisInfo("redis_version:7\nrole:master\nmaxmemory:10\nused_memory:1\naof_enabled:1\naof_last_write_status:err\naof_last_bgrewrite_status:ok\nrdb_last_bgsave_status:ok\n"), nil))
	add("redis", "valkey_loading", redisStatusFromInfo(map[string]string{"valkey_version": "8.1.12", "role": "master", "loading": "1", "loading_loaded_perc": "42.0", "maxmemory": "1000"}, nil))
	rHost, rPort := fakeRedis(t, "s3cr3t-pass", strings.ReplaceAll(redisInfoMaster, "\n", "\r\n"))
	add("redis", "check", goldenCheck(t, "redis", AppProductTarget{Host: rHost, Port: rPort, Password: "s3cr3t-pass"}))

	// rustfs: ready, degraded, no write quorum, and a whole check
	var r rustfsReady
	r.Ready, r.Status, r.Version = true, "ok", "1.0.7"
	r.Details.Storage.Ready, r.Details.Storage.ReadQuorum, r.Details.Storage.WriteQuorum, r.Details.Storage.Status = true, true, true, "connected"
	add("rustfs", "ready", rustfsStatusFrom(r))
	r.Details.Storage.MissingDrives = []string{"/data1"}
	r.DegradedReasons = []string{"drive /data1 missing"}
	add("rustfs", "degraded", rustfsStatusFrom(r))
	r.Details.Storage.WriteQuorum, r.Ready = false, false
	add("rustfs", "no_write_quorum", rustfsStatusFrom(r))
	rfHost, rfPort := goldenHTTP(t, map[string]string{
		"/health/ready": `{"ready":true,"status":"ok","version":"1.0.7","details":{"storage":{"ready":true,"status":"connected","readQuorum":true,"writeQuorum":true,"unavailableDrives":["/data2"]}}}`,
	})
	add("rustfs", "check", goldenCheck(t, "rustfs", AppProductTarget{Host: rfHost, Port: rfPort}))

	// graphs_full: a full answer of each product whose graphs are declared, every graphed key in it
	gprev := &AppProductStatus{CheckedAt: goldenPrevAt, Counters: map[string]int64{"uptime": 90, "queries": 500, "cmds": 10}}
	add("clickhouse", "graphs_full", clickhouseStatusFrom(map[string]string{"version": "26.8", "uptime": "10", "memory_used": "100", "memory_limit": "1000", "merges": "1", "queries": "2",
		"parts": "3", "rows": "4", "bytes": "5", "max_parts": "3", "readonly_replicas": "0", "replication_queue": "0"}))
	add("memcached", "graphs_full", memcachedStatusFromStats(map[string]string{"version": "1.6", "uptime": "100", "curr_items": "1", "curr_connections": "2", "evictions": "0",
		"get_hits": "5", "get_misses": "1", "bytes": "10", "limit_maxbytes": "100", "cmd_get": "20", "cmd_set": "10"}, gprev))
	add("redis", "graphs_full", redisStatusFromInfo(map[string]string{"redis_version": "8.0", "used_memory": "10", "maxmemory": "100", "instantaneous_ops_per_sec": "3",
		"keyspace_hits": "5", "keyspace_misses": "1", "evicted_keys": "0", "expired_keys": "0", "connected_clients": "1", "blocked_clients": "0",
		"role": "master", "connected_slaves": "1", "master_repl_offset": "100", "slave0": "ip=10.0.0.2,port=6379,state=online,offset=90,lag=0", "db0": "keys=4,expires=0"}, nil))
	add("manticore", "graphs_full", manticoreStatusFrom(map[string]string{"version": "13", "uptime": "100", "connections": "7", "queries": "1000"}, 1, []string{"s"},
		map[string]map[string]string{"s": {"indexed_documents": "1", "disk_bytes": "2", "ram_bytes": "3"}}, gprev))
	add("elasticsearch", "graphs_full", elasticsearchStatusFrom(esRoot{}, esHealth{Status: "green", NumberOfNodes: 1, NumberOfDataNodes: 1, ActiveShards: 1},
		[]esCatIndex{{Index: "i", Health: "green", Docs: "10", Store: "100"}}))
	add("rustfs", "graphs_full", rustfsStatusFrom(rustfsReady{Ready: true, Status: "ok", Version: "1"}))
	return out
}

// TestAppProductMonitorStatusGolden: what each product check returns, per scenario.
func TestAppProductMonitorStatusGolden(t *testing.T) {
	all := monitorGoldenStatuses(t)
	for _, p := range monitorGoldenProducts {
		g := map[string]goldenProductStatus{}
		for name, st := range all[p] {
			g[name] = toGoldenStatus(st)
		}
		compareMonitorGolden(t, monitorStatusGoldenPath(p), g)
	}
}

// goldenMonitorDeclaration is what a product monitor declares.
type goldenMonitorDeclaration struct {
	Product          string         `json:"product"`
	ConfiguratorType string         `json:"configuratorType"`
	Graphs           []MonitorGraph `json:"graphs"`
	ConfiguratorTags []string       `json:"configuratorTags"`
	IsApplication    bool           `json:"isApplication"`
}

// TestAppProductMonitorDeclarationsGolden: the registered products and what each declares.
func TestAppProductMonitorDeclarationsGolden(t *testing.T) {
	out := map[string]interface{}{"names": AppProductMonitorNames()}
	decl := map[string]goldenMonitorDeclaration{}
	for _, n := range AppProductMonitorNames() {
		m, _ := appProductMonitorByName(n)
		d := goldenMonitorDeclaration{Product: m.Product(), ConfiguratorType: m.ConfiguratorType(), Graphs: m.Graphs()}
		if tg, ok := m.(AppProductMonitorTags); ok {
			d.ConfiguratorTags = tg.ConfiguratorTags()
		}
		if a, ok := m.(AppProductMonitorApplication); ok {
			d.IsApplication = a.IsApplication()
		}
		decl[n] = d
	}
	out["monitors"] = decl
	compareMonitorGolden(t, filepath.Join("..", "plugins", "monitors", "testdata", "declarations.golden.json"), out)
}

// goldenAppStates is what the cluster makes of one product status: its one-word status, its
// summary, and the states its findings open (debounce of one check), with their domain.
type goldenAppStates struct {
	Status      string                    `json:"status"`
	StatusLevel string                    `json:"statusLevel"`
	ValueStatus string                    `json:"valueStatus"`
	HA          bool                      `json:"ha"`
	States      map[string]goldenAppState `json:"states"`
}

type goldenAppState struct {
	ErrType string `json:"errType"`
	ErrFrom string `json:"errFrom"`
	ErrDesc string `json:"errDesc"`
	Domain  string `json:"domain"`
}

// TestAppProductMonitorStatesGolden: the states the cluster opens from each recorded status (read
// back from the status goldens, so this test does not depend on the products' code).
func TestAppProductMonitorStatesGolden(t *testing.T) {
	if *updateMonitorGolden {
		// the statuses first: this test reads them
		TestAppProductMonitorStatusGolden(t)
	}
	out := map[string]map[string]goldenAppStates{}
	for _, p := range monitorGoldenProducts {
		b, err := os.ReadFile(monitorStatusGoldenPath(p))
		if err != nil {
			t.Fatal(err)
		}
		var scenarios map[string]goldenProductStatus
		if err := json.Unmarshal(b, &scenarios); err != nil {
			t.Fatal(err)
		}
		names := make([]string, 0, len(scenarios))
		for n := range scenarios {
			names = append(names, n)
		}
		sort.Strings(names)
		out[p] = map[string]goldenAppStates{}
		for _, n := range names {
			st := scenarios[n].status()
			st.CheckedAt = goldenPrevAt
			appStatusWord(st)
			cl := &Cluster{Conf: &config.Config{MonitorAppProduct: true, AppErrorDebounceThreshold: 1}}
			app := &App{Id: "ap1", Name: "app1", Host: "app1.host", Port: "1", ClusterGroup: cl, Mutex: &sync.Mutex{},
				AppErrConsecutiveMap: map[string]int{}, ErrState: map[string]state.State{},
				AppConfig: &config.AppConfig{AppMonitorMode: p, Deployment: &config.Deployment{}}}
			app.MonitorStatus = st
			g := goldenAppStates{Status: st.Status, StatusLevel: st.StatusLevel, ValueStatus: st.Values["status"], States: map[string]goldenAppState{}}
			g.HA = app.recordProductFindings(st)
			for k, s := range app.ErrState {
				g.States[k] = goldenAppState{ErrType: s.ErrType, ErrFrom: s.ErrFrom, ErrDesc: s.ErrDesc, Domain: appProductStateDomain(k)}
			}
			if w, l := app.StatusSummary(); w != g.Status || l != g.StatusLevel {
				t.Fatalf("%s/%s: summary %q %q, status %q %q", p, n, w, l, g.Status, g.StatusLevel)
			}
			out[p][n] = g
		}
	}
	compareMonitorGolden(t, filepath.Join("testdata", "monitor_app_states.golden.json"), out)
}
