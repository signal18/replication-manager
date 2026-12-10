// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
)

const redisInfoMaster = `# Server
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

func findingKeys(st *AppProductStatus) map[string]AppProductFinding {
	out := map[string]AppProductFinding{}
	for _, f := range st.Findings {
		out[f.Key] = f
	}
	return out
}

func TestRedisStatusMaster(t *testing.T) {
	st := redisStatusFromInfo(parseRedisInfo(redisInfoMaster), nil)
	if st.Flavor != "valkey" || st.Version != "8.0.1" {
		t.Fatalf("flavor/version: %s %s", st.Flavor, st.Version)
	}
	if st.Role != MonitorRolePrimary || len(st.Links) != 1 || st.Links[0].OffsetLag != 100 || st.Links[0].LagSeconds != 1 {
		t.Fatalf("role and links: %s %+v", st.Role, st.Links)
	}
	if st.Values["hit_ratio"] != "90.0" || st.Values["keys"] != "7" || st.Values["ops_per_sec"] != "42" || st.Values["replication_offset_lag"] != "100" {
		t.Fatalf("values: %v", st.Values)
	}
	f := findingKeys(st)
	if _, ok := f[ErrAppProductNoMaxMemory]; !ok || len(f) != 1 {
		t.Fatalf("maxmemory 0 must open APPERR017 only: %+v", st.Findings)
	}
}

func TestRedisStatusReplicaDownAndPersistence(t *testing.T) {
	info := parseRedisInfo(`redis_version:7.2.4
role:slave
master_host:10.0.0.1
master_port:6379
master_link_status:down
used_memory:950
maxmemory:1000
maxmemory_policy:allkeys-lru
evicted_keys:10
rejected_connections:3
rdb_last_bgsave_status:err
rdb_changes_since_last_save:12
`)
	prev := &AppProductStatus{Counters: map[string]int64{"evicted_keys": 4, "rejected_connections": 1}}
	st := redisStatusFromInfo(info, prev)
	if st.Flavor != "redis" || st.Role != MonitorRoleReplica || len(st.Links) != 1 || st.Links[0].Status != "down" {
		t.Fatalf("replica: %+v", st)
	}
	f := findingKeys(st)
	for _, k := range []string{ErrAppProductReplication, ErrAppProductPersistence, ErrAppProductMemory, ErrAppProductConnections} {
		if _, ok := f[k]; !ok {
			t.Fatalf("missing %s in %+v", k, st.Findings)
		}
	}
	if f[ErrAppProductPersistence].Severity != "ERROR" || !strings.Contains(f[ErrAppProductMemory].Text, "6 keys evicted") {
		t.Fatalf("findings: %+v", st.Findings)
	}
	// no previous check: the counters give no delta, an LRU cache full is normal
	st = redisStatusFromInfo(info, nil)
	if _, ok := findingKeys(st)[ErrAppProductMemory]; ok {
		t.Fatalf("first check must not open APPERR016 on an eviction policy")
	}
}

func TestRedisAOFFailing(t *testing.T) {
	st := redisStatusFromInfo(parseRedisInfo("redis_version:7\nrole:master\nmaxmemory:10\nused_memory:1\naof_enabled:1\naof_last_write_status:err\naof_last_bgrewrite_status:ok\nrdb_last_bgsave_status:ok\n"), nil)
	if f := findingKeys(st); f[ErrAppProductPersistence].Severity != "ERROR" || st.Role != MonitorRoleStandalone {
		t.Fatalf("AOF write err must open APPERR014: %+v", st)
	}
}

func TestMemcachedStatus(t *testing.T) {
	s, err := readMemcachedStats(bufio.NewReader(strings.NewReader("STAT version 1.6.32\r\nSTAT uptime 100\r\nSTAT bytes 95\r\nSTAT limit_maxbytes 100\r\nSTAT evictions 7\r\nSTAT curr_connections 2\r\nSTAT max_connections 4096\r\nSTAT get_hits 3\r\nSTAT get_misses 1\r\nSTAT cmd_get 4\r\nSTAT cmd_set 6\r\nSTAT rejected_connections 0\r\nSTAT listen_disabled_num 0\r\nEND\r\n")))
	if err != nil {
		t.Fatal(err)
	}
	st := memcachedStatusFromStats(s, nil)
	if st.Version != "1.6.32" || st.Values["hit_ratio"] != "75.0" || st.Values["memory_pct"] != "95.0" || len(st.Findings) != 0 {
		t.Fatalf("first check: %+v", st)
	}
	st.CheckedAt = time.Now()
	s["evictions"], s["uptime"], s["cmd_get"] = "9", "110", "104"
	st2 := memcachedStatusFromStats(s, st)
	if _, ok := findingKeys(st2)[ErrAppProductMemory]; !ok || st2.Values["ops_per_sec"] != "10" {
		t.Fatalf("evictions while full must open APPERR016, ops/s from the delta: %+v", st2)
	}
}

// fakeRedis answers AUTH with the given password and INFO with info.
func fakeRedis(t *testing.T, password, info string) (host, port string) {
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

func TestRedisCheckOverTheWire(t *testing.T) {
	info := strings.ReplaceAll(redisInfoMaster, "\n", "\r\n")
	host, port := fakeRedis(t, "s3cr3t-pass", info)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	st, err := redisProductMonitor{}.Check(ctx, AppProductTarget{Host: host, Port: port, Password: "s3cr3t-pass"})
	if err != nil || st.Version != "8.0.1" {
		t.Fatalf("check: %v %+v", err, st)
	}
	_, err = redisProductMonitor{}.Check(ctx, AppProductTarget{Host: host, Port: port, Password: "wrong-pass-value"})
	if err == nil || strings.Contains(err.Error(), "wrong-pass-value") || !strings.Contains(err.Error(), "authentication refused") {
		t.Fatalf("a wrong password: %v", err)
	}
	_, err = redisProductMonitor{}.Check(ctx, AppProductTarget{Host: host, Port: port})
	if err == nil || !strings.Contains(err.Error(), "requires a password") {
		t.Fatalf("no password: %v", err)
	}
}

func TestProbeProductStatesAndDomains(t *testing.T) {
	host, port := fakeRedis(t, "", strings.ReplaceAll(redisInfoMaster, "\n", "\r\n"))
	cl := &Cluster{Conf: &config.Config{Timeout: 1, MonitorAppProduct: true}}
	app := &App{Id: "ap1", Name: "cache", Host: host, Port: port, ClusterGroup: cl, Mutex: &sync.Mutex{},
		AppConfig: &config.AppConfig{AppHost: host, AppPort: port, AppMonitorMode: "redis"}}
	key, err := app.probeNoRoute(time.Second)
	if key != ErrAppProductCheck || err != nil {
		t.Fatalf("probe: %s %v", key, err)
	}
	if app.Role() != MonitorRolePrimary || app.GetVersion() == nil || app.StatusValues()["connected_clients"] != "3" || app.Kind() != MonitorKindApp {
		t.Fatalf("monitor answers: %s %v %v", app.Role(), app.GetVersion(), app.StatusValues())
	}
	// flap guard (T5): a finding is a state after appErrFailureThreshold consecutive checks, a
	// refresh between two checks counting nothing
	for i := 0; i < appErrFailureThreshold; i++ {
		if i > 0 {
			time.Sleep(2 * time.Millisecond)
			if _, err := app.probeNoRoute(time.Second); err != nil {
				t.Fatal(err)
			}
		}
		for j := 0; j < 2; j++ {
			if ha := app.recordProductFindings(app.GetProductStatus()); ha {
				t.Fatalf("APPERR017 is a config finding, not HA")
			}
		}
		if _, ok := app.ErrState[ErrAppProductNoMaxMemory]; ok != (i == appErrFailureThreshold-1) {
			t.Fatalf("check %d: APPERR017 recorded %v (state after %d checks only)", i+1, ok, appErrFailureThreshold)
		}
	}
	if _, ok := app.ErrState[ErrAppProductNoMaxMemory]; !ok {
		t.Fatalf("APPERR017 not recorded: %v", app.ErrState)
	}
	if appProductStateDomain(ErrAppProductNoMaxMemory) != AppProductDomainConfig || appProductStateDomain(ErrAppProductMemory) != AppProductDomainWorkload || appProductStateDomain(ErrAppProductPersistence) != AppProductDomainHA {
		t.Fatalf("domains")
	}
	// the product stopped: the check fails (the app's failure), the findings close
	app.setProductStatus(&AppProductStatus{Error: "connection refused"})
	app.recordProductFindings(app.GetProductStatus())
	if _, ok := app.ErrState[ErrAppProductNoMaxMemory]; ok {
		t.Fatalf("findings must close when the product is not read")
	}
	// off switch (T14): the cluster turns product monitoring off, the port probe comes back
	cl.Conf.MonitorAppProduct = false
	if key, _ := app.probeNoRoute(time.Second); key != ErrAppTCPConnectFailed {
		t.Fatalf("monitor-app-product off must fall back to the port probe, got %s", key)
	}
}

func TestSetAppMonitorModeProduct(t *testing.T) {
	names := AppProductMonitorNames()
	for _, want := range []string{"elasticsearch", "kafka", "manticore", "memcached", "rabbitmq", "redis"} {
		if !slices.Contains(names, want) {
			t.Fatalf("registry: %v, %s missing", names, want)
		}
	}
	if _, ok := appProductMonitorByName(" Redis "); !ok {
		t.Fatalf("lookup must ignore case and spaces")
	}
}

// A product that does not answer is the app's failure: APPERR013 recorded once debounced, closed
// when it answers again (the state the HA view shows).
func TestProductCheckFailureRecordsAPPERR013(t *testing.T) {
	cl := &Cluster{Conf: &config.Config{Timeout: 1, MonitorAppProduct: true, AppErrorDebounceThreshold: 1}}
	app := &App{Id: "ap1", Name: "cache", Host: "127.0.0.1", Port: "1", ClusterGroup: cl, Mutex: &sync.Mutex{},
		AppErrConsecutiveMap: map[string]int{}, ErrState: map[string]state.State{},
		AppConfig: &config.AppConfig{AppHost: "127.0.0.1", AppPort: "1", AppMonitorMode: "memcached", Deployment: &config.Deployment{}}}
	if got := app.GetMonitoringStatus(); got != stateFailed {
		t.Fatalf("a closed port: want %s, got %s", stateFailed, got)
	}
	st, ok := app.ErrState[ErrAppProductCheck]
	if !ok || !strings.Contains(st.ErrDesc, "memcached check of 127.0.0.1:1 failed") {
		t.Fatalf("APPERR013 not recorded: %v", app.ErrState)
	}
	// a full app-host name is called as is, a short one on the app's cluster address
	app.Host = "cache.c1.svc.cloud18"
	if h := app.productHost(); h != "127.0.0.1" {
		t.Fatalf("full app-host: want 127.0.0.1, got %s", h)
	}
	app.AppConfig.AppHost = "cache"
	if h := app.productHost(); h != "cache.c1.svc.cloud18" {
		t.Fatalf("short app-host: want the cluster address, got %s", h)
	}
}

// A monitor-only app has no service definition: hashing it never refuses it (APPERR012), which
// failed a monitor-only app on an OpenSVC cluster.
func TestRefreshAppTemplateMD5MonitorOnly(t *testing.T) {
	cl := &Cluster{Conf: &config.Config{ProvOrchestrator: config.ConstOrchestratorOpenSVC}}
	app := &App{Id: "ap1", Name: "cache", ClusterGroup: cl, Mutex: &sync.Mutex{}, AppConfig: &config.AppConfig{AppHost: "127.0.0.1", AppPort: "6379", AppMonitorOnly: true}}
	if err := cl.RefreshAppTemplateMD5(app); err != nil || app.getServiceDefinitionError() != "" {
		t.Fatalf("monitor-only: %v %q", err, app.getServiceDefinitionError())
	}
}

// Every product-monitored app is a MASTER in its own right, Memcached included, listed with the
// servers; several Memcached masters in one cluster are normal. Its Replicator capability holds
// the replication-plugin links targeting it (none yet): a Redis replica's own status stays
// product information, never a replication row. Never a failover candidate.
func TestProductAppsAreMasters(t *testing.T) {
	cl := &Cluster{Name: "c1", Conf: &config.Config{MonitorAppProduct: true}}
	mk := func(name, mode, port string) *App {
		return &App{Id: "ap-" + name, Name: name, Host: name + ".c1.svc.cloud18", Port: port, State: stateAppRunning, ClusterGroup: cl, Mutex: &sync.Mutex{},
			AppConfig: &config.AppConfig{AppHost: name, AppPort: port, AppMonitorMode: mode}}
	}
	vk, replica, mc1, mc2, plain := mk("valkey1", "redis", "6379"), mk("valkey9", "redis", "6379"), mk("memcache1", "memcached", "11211"), mk("memcache2", "memcached", "11211"), mk("web", "", "80")
	cl.Apps = []*App{vk, replica, mc1, mc2, plain}
	vk.MonitorStatus = redisStatusFromInfo(parseRedisInfo("valkey_version:8.1.0\nrole:master\nmaster_repl_offset:1000\nmaxmemory:10\n"), nil)
	// a Redis replica wired by hand outside repman: product information only
	replica.MonitorStatus = redisStatusFromInfo(parseRedisInfo("valkey_version:8.1.0\nrole:slave\nmaster_host:valkey1.c1.svc.cloud18\nmaster_port:6379\nmaster_link_status:up\nmaxmemory:10\n"), nil)
	mc1.MonitorStatus = &AppProductStatus{Product: "memcached", Flavor: "memcached", Version: "1.6.45", Role: MonitorRoleStandalone}
	mc2.MonitorStatus = &AppProductStatus{Product: "memcached", Flavor: "memcached", Version: "1.6.45", Role: MonitorRoleStandalone}

	for _, a := range []*App{vk, replica, mc1, mc2} {
		r, ok := ReplicatorOf(a)
		if !ok || len(r.ReplicationLinks()) != 0 || a.Role() != MonitorRolePrimary || isFailoverCandidate(a) {
			t.Fatalf("%s: replicator %v links %d role %s", a.Name, ok, len(r.ReplicationLinks()), a.Role())
		}
	}
	if _, ok := ReplicatorOf(plain); ok {
		t.Fatalf("an app without a product monitor has no Replicator capability")
	}
	if len(replica.MonitorStatus.Links) != 1 {
		t.Fatalf("the Redis replica status stays in the product status: %+v", replica.MonitorStatus.Links)
	}
	cl.refreshMonitoredApps()
	if len(cl.MonitoredApps) != 4 {
		t.Fatalf("monitored apps: %d, want the 4 product apps", len(cl.MonitoredApps))
	}
	for _, r := range cl.MonitoredApps {
		if r.State != stateMaster || r.IsSlave || len(r.Replications) != 0 {
			t.Fatalf("%s: state %s isSlave %v links %d", r.Name, r.State, r.IsSlave, len(r.Replications))
		}
	}
	mc2.State = stateFailed
	cl.refreshMonitoredApps()
	for _, r := range cl.MonitoredApps {
		if r.Name == "memcache2" && r.State != stateFailed {
			t.Fatalf("a failed app shows Failed, got %s", r.State)
		}
	}
	b, err := json.Marshal(cl.MonitoredApps)
	if err != nil || !strings.Contains(string(b), `"kind":"monitor_app"`) || !strings.Contains(string(b), `"replications":[]`) {
		t.Fatalf("json: %v %s", err, b)
	}
}

// A busy app (a load) whose product check times out while the product answered a few checks ago
// is a warning with the probe's error (APPERR022), never Failed; past the grace, or never read, its
// failure counts as before (APPERR013, Failed).
func TestBusyProductAppIsNotFailedByASlowCheck(t *testing.T) {
	// a busy product: it accepts the connection and does not answer in time (a refused port is an app
	// that is gone, never a slow check: TestAppProductGone)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			defer c.Close()
		}
	}()
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	cl := &Cluster{Conf: &config.Config{Timeout: 1, MonitorAppProduct: true, AppErrorDebounceThreshold: 1}}
	app := &App{Id: "ap1", Name: "search", Host: "127.0.0.1", Port: port, ClusterGroup: cl, Mutex: &sync.Mutex{},
		AppErrConsecutiveMap: map[string]int{}, ErrState: map[string]state.State{},
		AppConfig: &config.AppConfig{AppHost: "127.0.0.1", AppPort: port, AppMonitorMode: "memcached", Deployment: &config.Deployment{}}}
	app.setProductStatus(&AppProductStatus{Product: "memcached", CheckedAt: time.Now(), LastOK: time.Now().Add(-2 * time.Second)})
	if got := app.GetMonitoringStatus(); got != stateAppWarning {
		t.Fatalf("a busy app: want %s, got %s", stateAppWarning, got)
	}
	slow, ok := app.ErrState[ErrAppCheckSlow]
	if !ok || slow.ErrType != "WARN" || !strings.Contains(slow.ErrDesc, "memcached check of 127.0.0.1:"+port+" failed") {
		t.Fatalf("APPERR022 with the probe's error not recorded: %v", app.ErrState)
	}
	if _, failed := app.ErrState[ErrAppProductCheck]; failed {
		t.Fatalf("a slow check of a busy app is not APPERR013: %v", app.ErrState)
	}
	// the failed check carried the last answer over: still busy at the next tick
	if st := app.GetProductStatus(); st.Error == "" || st.LastOK.IsZero() {
		t.Fatalf("the failed check must keep LastOK: %+v", st)
	}
	// the product last answered past the grace: down, Failed with the probe's error
	app.setProductStatus(&AppProductStatus{Product: "memcached", LastOK: time.Now().Add(-time.Duration(appProductGraceChecks+1) * appCheckInterval(app.AppConfig))})
	if got := app.GetMonitoringStatus(); got != stateFailed {
		t.Fatalf("past the grace: want %s, got %s", stateFailed, got)
	}
	if _, ok := app.ErrState[ErrAppCheckSlow]; ok {
		t.Fatalf("APPERR022 must close once the app fails: %v", app.ErrState)
	}
	if why := app.stateReason(); !strings.Contains(why, "memcached check of 127.0.0.1:"+port+" failed") {
		t.Fatalf("the alert's reason: %q", why)
	}
}

// A check that outlives its tick on a busy app is a slow check (APPERR022), not a failed
// observation; on an app whose product has not answered it counts, with its reason recorded.
func TestCheckLateOnABusyApp(t *testing.T) {
	cl := &Cluster{Conf: &config.Config{Timeout: 1, MonitorAppProduct: true, MaxFail: 3}}
	app := &App{Id: "ap1", Name: "search", Host: "127.0.0.1", ClusterGroup: cl, Mutex: &sync.Mutex{}, State: stateAppRunning,
		ErrState: map[string]state.State{}, AppConfig: &config.AppConfig{AppHost: "127.0.0.1", AppPort: "1", AppMonitorMode: "memcached"}}
	app.setProductStatus(&AppProductStatus{Product: "memcached", LastOK: time.Now()})
	app.CheckLate(40 * time.Second)
	if app.GetFailCount() != 0 || app.GetState() != stateAppRunning {
		t.Fatalf("busy: fail count %d state %s", app.GetFailCount(), app.GetState())
	}
	if st, ok := app.ErrState[ErrAppCheckSlow]; !ok || !strings.Contains(st.ErrDesc, "still running after 40s") {
		t.Fatalf("APPERR022: %v", app.ErrState)
	}
	app.setProductStatus(&AppProductStatus{Product: "memcached", Error: "i/o timeout"})
	app.CheckLate(40 * time.Second)
	if app.GetFailCount() != 1 || app.GetState() != stateSuspect {
		t.Fatalf("never answered: fail count %d state %s", app.GetFailCount(), app.GetState())
	}
	if st, ok := app.ErrState[ErrAppProductCheck]; !ok || !strings.Contains(st.ErrDesc, "still running after 40s") {
		t.Fatalf("APPERR013 with the reason: %v", app.ErrState)
	}
}

func TestNoRouteAppState(t *testing.T) {
	for _, c := range []struct {
		keys []string
		ha   bool
		want string
	}{
		{nil, false, stateAppRunning},
		{nil, true, stateAppWarning},
		{[]string{ErrAppCertificate}, false, stateAppWarning},
		{[]string{ErrAppCheckSlow}, false, stateAppWarning},
		{[]string{ErrAppCheckSlow, ErrAppCertificate}, false, stateAppWarning},
		{[]string{ErrAppCheckSlow, ErrAppLiveResize}, false, stateAppWarning},
		{[]string{ErrAppTemplateDrift, ErrAppConfigFileConflict}, false, stateAppRunning},
		{[]string{ErrAppServiceDefinition, ErrAppGatewayConflict, ErrAppDbProvision}, false, stateAppWarning},
		{[]string{ErrAppTCPConnectFailed, ErrAppTemplateDrift}, false, stateFailed},
		{[]string{ErrAppProductCheck}, true, stateFailed},
	} {
		m := map[string]state.State{}
		for _, k := range c.keys {
			m[k] = state.State{ErrKey: k}
		}
		if got := noRouteAppState(m, c.ha); got != c.want {
			t.Errorf("%v ha=%v: %s, want %s", c.keys, c.ha, got, c.want)
		}
	}
}

// A product that is gone (no DNS name, a refused port) is a failure, never a slow check: only a
// timeout of a product that answered recently is "busy".
func TestAppProductGone(t *testing.T) {
	for msg, gone := range map[string]bool{
		"redis check of valkey1.x:6379 failed: dial tcp: lookup valkey1.x on [::1]:53: no such host": true,
		"dial tcp 10.0.0.1:11211: connect: connection refused":                                       true,
		"dial tcp 10.0.0.1:9200: i/o timeout":                                                        false,
		"context deadline exceeded":                                                                  false,
	} {
		if appProductGone(errors.New(msg)) != gone {
			t.Errorf("%q: gone %v expected", msg, gone)
		}
	}
	if appProductGone(nil) {
		t.Error("nil is not gone")
	}
}
