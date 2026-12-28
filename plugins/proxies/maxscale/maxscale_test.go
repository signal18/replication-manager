package maxscale

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"

	rmcluster "github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/proxies"
	"github.com/signal18/replication-manager/utils/state"
)

// newTestCluster is the cluster package's test cluster (prov_k8s_test.go): a name and an empty
// configuration.
func newTestCluster(name string) *rmcluster.Cluster {
	return &rmcluster.Cluster{Name: name, Conf: &config.Config{}}
}

func newTestMaxscaleProxyProxy(cluster *rmcluster.Cluster) *MaxscaleProxy {
	prx := &MaxscaleProxy{}
	prx.ClusterGroup = cluster
	prx.Host = "maxscale1.example.com"
	prx.Port = "6603"
	prx.User = "admin"
	prx.Pass = "mariadb"
	return prx
}

func TestNewMaxscaleClient_UsesRestPortAndProtocolByDefault(t *testing.T) {
	cluster := newTestCluster("k8stest")
	cluster.Conf.MxsRestApi = true
	cluster.Conf.MxsRestPort = 8989
	prx := newTestMaxscaleProxyProxy(cluster)

	m := prx.newMaxscaleClient()
	if !m.UseRest {
		t.Fatalf("expected UseRest true by default")
	}
	if m.Port != "8989" {
		t.Fatalf("expected port 8989, got %s", m.Port)
	}
}

func TestNewMaxscaleClient_UsesMaxAdminPortWhenRestDisabled(t *testing.T) {
	cluster := newTestCluster("k8stest")
	cluster.Conf.MxsRestApi = false
	cluster.Conf.MxsRestPort = 8989
	prx := newTestMaxscaleProxyProxy(cluster)

	m := prx.newMaxscaleClient()
	if m.UseRest {
		t.Fatalf("expected UseRest false when maxscale-rest-api is disabled")
	}
	if m.Port != prx.Port {
		t.Fatalf("expected port %s (proxy.Port), got %s", prx.Port, m.Port)
	}
}

// --- Init(): must not fight a running MaxScale monitor over server state ---

// newTestMaxscaleInitCluster wires a cluster+proxy pair pointed at a REST
// mock and a one-master-one-slave topology, the minimum Init() needs to run
// past its early-return guards.
func newTestMaxscaleInitCluster(t *testing.T, name string, srv *httptest.Server) (*rmcluster.Cluster, *MaxscaleProxy) {
	t.Helper()
	host, portStr, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatalf("could not split httptest server address: %s", err)
	}
	restPort, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("could not parse httptest server port: %s", err)
	}

	cluster := newTestCluster(name)
	cluster.StateMachine = new(state.StateMachine)
	cluster.StateMachine.Init()
	cluster.Conf.MxsOn = true
	cluster.Conf.MxsRestApi = true
	cluster.Conf.MxsRestPort = restPort
	cluster.Conf.MxsDisableMonitor = false

	prx := &MaxscaleProxy{}
	prx.ClusterGroup = cluster
	prx.Host = host
	prx.Port = "6603"
	prx.User = "admin"
	prx.Pass = "mariadb"

	master := &rmcluster.ServerMonitor{Id: "master", Host: "master", Port: "3306", URL: "master:3306", ClusterGroup: cluster, MxsServerName: "server1"}
	slave := &rmcluster.ServerMonitor{Id: "slave", Host: "slave", Port: "3306", URL: "slave:3306", ClusterGroup: cluster, MxsServerName: "server2", State: rmcluster.StateSlave}
	cluster.SetMasterForTesting(master)
	cluster.Servers = []*rmcluster.ServerMonitor{master, slave}

	return cluster, prx
}

// Regression: Init() used to unconditionally push master/running/slave
// states via SetServer/ClearServer regardless of whether MaxScale's own
// monitor was actively watching these servers. Live-verified against a real
// MaxScale 2.4.10: the REST API refuses that with 403 ("The server is
// monitored, so only the maintenance status can be set/cleared manually"),
// and it also unconditionally fired ERR00017 ("Unable to fetch MaxScale
// monitoring information") even though a monitor WAS found -- just not
// disabled, which is the normal, healthy default. Confirms the fixed Init()
// makes no manual server-state PUT calls when a monitor is running and
// maxscale-disable-monitor is off.
func TestMaxscaleInit_MonitorRunningAndNotDisabled_SkipsManualServerPushes(t *testing.T) {
	var putCalls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/v1/servers":
			w.Write([]byte(`{"data":[]}`))
		case r.Method == "GET" && r.URL.Path == "/v1/monitors":
			w.Write([]byte(`{"data":[{"id":"MySQL-Monitor","type":"monitors","attributes":{"state":"Running"}}]}`))
		case r.Method == "PUT":
			putCalls++
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte(`{"errors":[{"detail":"The server is monitored, so only the maintenance status can be set/cleared manually."}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cluster, prx := newTestMaxscaleInitCluster(t, "mxs-init-monitor-on", srv)
	prx.Init()

	if putCalls != 0 {
		t.Fatalf("expected no manual server-state PUT calls while a monitor is running and not disabled, got %d", putCalls)
	}
	if cluster.StateMachine.IsInState("ERR00017") {
		t.Fatalf("expected ERR00017 not to fire when a monitor was actually found (just left running)")
	}
}

// Preserves the pre-existing behavior for the genuine ERR00017 case: no
// monitor found at all means MaxScale has nothing else driving its routing,
// so repman's manual server-state pushes remain the only thing keeping it
// correct.
func TestMaxscaleInit_NoMonitorFound_StillDrivesServerStateManually(t *testing.T) {
	var putCalls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/v1/servers":
			w.Write([]byte(`{"data":[]}`))
		case r.Method == "GET" && r.URL.Path == "/v1/monitors":
			w.Write([]byte(`{"data":[]}`))
		case r.Method == "PUT":
			putCalls++
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	_, prx := newTestMaxscaleInitCluster(t, "mxs-init-no-monitor", srv)
	prx.Init()

	if putCalls == 0 {
		t.Fatalf("expected repman to still drive server state manually when no MaxScale monitor is found")
	}
}

// --- MaxscaleUsesMaxinfo: the maxinfo HTTP plugin doesn't exist in pinloki-mode MaxScale ---

func TestMaxscaleUsesMaxinfo_FalseWhenMethodIsMaxadmin(t *testing.T) {
	cluster := newTestCluster("k8stest")
	cluster.StateMachine = new(state.StateMachine)
	cluster.StateMachine.Init()
	cluster.Conf.MxsGetInfoMethod = "maxadmin"
	cluster.Conf.MxsMode = "legacy"
	prx := newTestMaxscaleProxyProxy(cluster)

	if prx.MaxscaleUsesMaxinfo() {
		t.Fatalf("expected false when maxscale-get-info-method is not maxinfo")
	}
}

func TestMaxscaleUsesMaxinfo_TrueForLegacyWithMaxinfoRequested(t *testing.T) {
	cluster := newTestCluster("k8stest")
	cluster.StateMachine = new(state.StateMachine)
	cluster.StateMachine.Init()
	cluster.Conf.MxsGetInfoMethod = "maxinfo"
	cluster.Conf.MxsMode = "legacy"
	prx := newTestMaxscaleProxyProxy(cluster)

	if !prx.MaxscaleUsesMaxinfo() {
		t.Fatalf("expected true: legacy MaxScale still ships the maxinfo plugin")
	}
	if cluster.StateMachine.IsInState("WARN0211") {
		t.Fatalf("expected no WARN0211 when maxinfo is actually usable")
	}
}

// Regression: maxscale-get-info-method=maxinfo used to be honored
// unconditionally, regardless of MaxScale version. Pinloki (2.5+) dropped the
// maxinfo plugin along with cli/debugcli, so GetMaxInfoServers/
// GetMaxInfoMonitors would dial a port nothing listens on, every monitoring
// tick, with no indication why. Confirms the fallback fires and raises
// WARN0211 instead.
func TestMaxscaleUsesMaxinfo_FalseAndWarnsForPinlokiWithMaxinfoRequested(t *testing.T) {
	cluster := newTestCluster("k8stest")
	cluster.StateMachine = new(state.StateMachine)
	cluster.StateMachine.Init()
	cluster.Conf.MxsGetInfoMethod = "maxinfo"
	cluster.Conf.MxsMode = "pinloki"
	prx := newTestMaxscaleProxyProxy(cluster)

	if prx.MaxscaleUsesMaxinfo() {
		t.Fatalf("expected false: pinloki MaxScale has no maxinfo plugin")
	}
	if !cluster.StateMachine.IsInState("WARN0211") {
		t.Fatalf("expected WARN0211 to be raised for the maxinfo+pinloki combination")
	}
}

// --- Refresh: BackendsWrite must reflect the actual write group, not every configured candidate ---

// Regression: Write-Connection-Router (readconnroute + router_options=master)
// lists every server as a configured candidate -- required so a post-failover
// master is already known to the router -- but only the server MaxScale
// currently reports as Master ever receives a write connection. Refresh()
// used to push every server into proxy.BackendsWrite unconditionally, which
// the dashboard renders as the proxy's "write group" -- live-verified this
// showed both slaves alongside the master under the WRITE group in the GUI,
// which is misleading (and was flagged as such: "why the write group of
// maxscale has all serves?"). Confirms Refresh() now filters BackendsWrite to
// only the server(s) MaxScale itself reports as Master.
func TestMaxscaleRefresh_BackendsWrite_OnlyIncludesReportedMaster(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/v1/servers":
			w.Write([]byte(`{"data":[
				{"id":"server1","type":"servers","attributes":{"state":"Master, Running","parameters":{"address":"db1","port":3306},"statistics":{"connections":1}}},
				{"id":"server2","type":"servers","attributes":{"state":"Slave, Running","parameters":{"address":"db2","port":3306},"statistics":{"connections":0}}},
				{"id":"server3","type":"servers","attributes":{"state":"Slave, Running","parameters":{"address":"db3","port":3306},"statistics":{"connections":0}}}
			]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cluster, prx := newTestMaxscaleInitCluster(t, "mxs-refresh-write-group", srv)
	db1 := &rmcluster.ServerMonitor{Id: "db1", Host: "db1", Port: "3306", URL: "db1:3306", ClusterGroup: cluster, State: rmcluster.StateMaster}
	db2 := &rmcluster.ServerMonitor{Id: "db2", Host: "db2", Port: "3306", URL: "db2:3306", ClusterGroup: cluster, State: rmcluster.StateSlave}
	db3 := &rmcluster.ServerMonitor{Id: "db3", Host: "db3", Port: "3306", URL: "db3:3306", ClusterGroup: cluster, State: rmcluster.StateSlave}
	cluster.SetMasterForTesting(db1)
	cluster.Servers = []*rmcluster.ServerMonitor{db1, db2, db3}

	if err := prx.Refresh(); err != nil {
		t.Fatalf("Refresh() returned an error: %s", err)
	}

	if len(prx.BackendsWrite) != 1 {
		t.Fatalf("expected exactly 1 backend in the write group (the reported Master), got %d: %+v", len(prx.BackendsWrite), prx.BackendsWrite)
	}
	if prx.BackendsWrite[0].Host != "db1" {
		t.Fatalf("expected the write group's only member to be the Master (db1), got %s", prx.BackendsWrite[0].Host)
	}
}

// Regression: Read-Write-Connection-Router (readwritesplit, master_accept_reads=0
// in the moduleset -- master excluded from normal read distribution, matching
// the write group's master-only exclusivity and the ProxySQL/HAProxy
// convention of disjoint writer/reader groups). Confirms Refresh() populates
// BackendsRead with only the Slave-role servers, excluding both the master
// and any down/unreachable server.
func TestMaxscaleRefresh_BackendsRead_ExcludesMasterAndDownServers(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/v1/servers":
			w.Write([]byte(`{"data":[
				{"id":"server1","type":"servers","attributes":{"state":"Master, Running","parameters":{"address":"db1","port":3306},"statistics":{"connections":1}}},
				{"id":"server2","type":"servers","attributes":{"state":"Slave, Running","parameters":{"address":"db2","port":3306},"statistics":{"connections":0}}},
				{"id":"server3","type":"servers","attributes":{"state":"Down","parameters":{"address":"db3","port":3306},"statistics":{"connections":0}}}
			]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cluster, prx := newTestMaxscaleInitCluster(t, "mxs-refresh-read-group", srv)
	db1 := &rmcluster.ServerMonitor{Id: "db1", Host: "db1", Port: "3306", URL: "db1:3306", ClusterGroup: cluster, State: rmcluster.StateMaster}
	db2 := &rmcluster.ServerMonitor{Id: "db2", Host: "db2", Port: "3306", URL: "db2:3306", ClusterGroup: cluster, State: rmcluster.StateSlave}
	db3 := &rmcluster.ServerMonitor{Id: "db3", Host: "db3", Port: "3306", URL: "db3:3306", ClusterGroup: cluster, State: rmcluster.StateFailed}
	cluster.SetMasterForTesting(db1)
	cluster.Servers = []*rmcluster.ServerMonitor{db1, db2, db3}

	if err := prx.Refresh(); err != nil {
		t.Fatalf("Refresh() returned an error: %s", err)
	}

	if len(prx.BackendsRead) != 1 {
		t.Fatalf("expected exactly 1 backend in the read group (the Slave), got %d: %+v", len(prx.BackendsRead), prx.BackendsRead)
	}
	if prx.BackendsRead[0].Host != "db2" {
		t.Fatalf("expected the read group's only member to be the Slave (db2), got %s", prx.BackendsRead[0].Host)
	}
}

// Regression: the read group must follow the same cross-proxy
// proxy-servers-read-on-master policy ProxySQL/HAProxy already honor
// (cluster.ShouldServeReadsFromMaster()), not a MaxScale-only hardcoded
// rule. Confirms that with the policy enabled, the master is included in
// BackendsRead alongside the slave.
func TestMaxscaleRefresh_BackendsRead_IncludesMasterWhenReadOnMasterPolicyEnabled(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/v1/servers":
			w.Write([]byte(`{"data":[
				{"id":"server1","type":"servers","attributes":{"state":"Master, Running","parameters":{"address":"db1","port":3306},"statistics":{"connections":1}}},
				{"id":"server2","type":"servers","attributes":{"state":"Slave, Running","parameters":{"address":"db2","port":3306},"statistics":{"connections":0}}}
			]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cluster, prx := newTestMaxscaleInitCluster(t, "mxs-refresh-read-group-policy", srv)
	cluster.Conf.PRXServersReadOnMaster = true
	cluster.Configurator.ClusterConfig.PRXServersReadOnMaster = true
	db1 := &rmcluster.ServerMonitor{Id: "db1", Host: "db1", Port: "3306", URL: "db1:3306", ClusterGroup: cluster, State: rmcluster.StateMaster}
	db2 := &rmcluster.ServerMonitor{Id: "db2", Host: "db2", Port: "3306", URL: "db2:3306", ClusterGroup: cluster, State: rmcluster.StateSlave}
	cluster.SetMasterForTesting(db1)
	cluster.Servers = []*rmcluster.ServerMonitor{db1, db2}

	if err := prx.Refresh(); err != nil {
		t.Fatalf("Refresh() returned an error: %s", err)
	}

	if len(prx.BackendsRead) != 2 {
		t.Fatalf("expected 2 backends in the read group (master included, per proxy-servers-read-on-master), got %d: %+v", len(prx.BackendsRead), prx.BackendsRead)
	}
}

// Regression: master_accept_reads is documented "Dynamic: Yes" and
// live-verified (PATCH /v1/services/:name -> 204, effective immediately, no
// pod restart). This must NOT be pushed from Refresh(), which runs every
// monitoring tick -- that would PATCH MaxScale needlessly forever, even when
// nothing changed ("flooding"). Instead PushMasterAcceptReads() is called
// only from the proxy-servers-read-on-master setting/switch handlers, which
// only fire when the setting actually changes. Confirms PushMasterAcceptReads
// sends the PATCH with the expected boolean body, and that a plain Refresh()
// call does NOT trigger any PATCH.
func TestMaxscalePushMasterAcceptReads_PatchesReadWriteRouterOnly(t *testing.T) {
	var patchCount int
	var gotPatchPath string
	var gotPatchBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/v1/servers":
			w.Write([]byte(`{"data":[]}`))
		case r.Method == "PATCH" && strings.HasPrefix(r.URL.Path, "/v1/services/"):
			patchCount++
			gotPatchPath = r.URL.Path
			json.NewDecoder(r.Body).Decode(&gotPatchBody)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cluster, prx := newTestMaxscaleInitCluster(t, "mxs-push-read-on-master", srv)
	cluster.Conf.PRXServersReadOnMaster = true
	cluster.Configurator.ClusterConfig.PRXServersReadOnMaster = true
	cluster.Servers = nil

	if err := prx.Refresh(); err != nil {
		t.Fatalf("Refresh() returned an error: %s", err)
	}
	if patchCount != 0 {
		t.Fatalf("expected Refresh() alone to never PATCH master_accept_reads (would flood every monitoring tick), got %d PATCH calls", patchCount)
	}

	prx.PushMasterAcceptReads()

	if patchCount != 1 {
		t.Fatalf("expected exactly 1 PATCH from PushMasterAcceptReads(), got %d", patchCount)
	}
	if gotPatchPath != "/v1/services/Read-Write-Connection-Router" {
		t.Fatalf("expected a PATCH to /v1/services/Read-Write-Connection-Router, got %q", gotPatchPath)
	}
	data, _ := gotPatchBody["data"].(map[string]any)
	attrs, _ := data["attributes"].(map[string]any)
	params, _ := attrs["parameters"].(map[string]any)
	if params["master_accept_reads"] != true {
		t.Fatalf("expected master_accept_reads: true in the PATCH body, got %+v", gotPatchBody)
	}
}

// --- SetMaintenance: pushing server maintenance state to MaxScale ---

// Regression: the guards in SetMaintenance() were inverted (`if GetMaster()
// != nil { return }` / `if cluster.Conf.MxsOn { return }`), so the function
// only ever did anything when there was NO master and MaxScale was OFF --
// the opposite of normal operation. Since SetProxyServerMaintenance() calls
// SetMaintenance() unconditionally on every proxy with no compensating
// check, this meant MaxScale silently never received maintenance state at
// all under normal conditions. (The GetMaster() nil check was later dropped
// entirely -- see TestMaxscaleSetMaintenance_StillPushesStateWhenNoMaster.)
func TestMaxscaleSetMaintenance_PutsMaintenanceStateWhenOnAndMasterExists(t *testing.T) {
	var gotMethod, gotPath, gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/v1/servers":
			w.Write([]byte(`{"data":[]}`))
		case r.Method == "PUT":
			gotMethod = r.Method
			gotPath = r.URL.Path
			gotQuery = r.URL.RawQuery
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cluster, prx := newTestMaxscaleInitCluster(t, "mxs-set-maintenance-on", srv)
	slave := cluster.Servers[1]
	slave.IsMaintenance = true

	prx.SetMaintenance(rmcluster.ProxyServerOf(slave))

	if gotMethod != "PUT" || gotPath != "/v1/servers/server2/set" || gotQuery != "state=maintenance" {
		t.Fatalf("expected PUT /v1/servers/server2/set?state=maintenance, got method=%q path=%q query=%q", gotMethod, gotPath, gotQuery)
	}
}

func TestMaxscaleSetMaintenance_ClearsMaintenanceStateWhenOnAndMasterExists(t *testing.T) {
	var gotMethod, gotPath, gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/v1/servers":
			w.Write([]byte(`{"data":[]}`))
		case r.Method == "PUT":
			gotMethod = r.Method
			gotPath = r.URL.Path
			gotQuery = r.URL.RawQuery
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cluster, prx := newTestMaxscaleInitCluster(t, "mxs-clear-maintenance-on", srv)
	slave := cluster.Servers[1]
	slave.IsMaintenance = false

	prx.SetMaintenance(rmcluster.ProxyServerOf(slave))

	if gotMethod != "PUT" || gotPath != "/v1/servers/server2/clear" || gotQuery != "state=maintenance" {
		t.Fatalf("expected PUT /v1/servers/server2/clear?state=maintenance, got method=%q path=%q query=%q", gotMethod, gotPath, gotQuery)
	}
}

func TestMaxscaleSetMaintenance_NoOpWhenMaxscaleDisabled(t *testing.T) {
	var putCalls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "PUT" {
			putCalls++
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	cluster, prx := newTestMaxscaleInitCluster(t, "mxs-set-maintenance-off", srv)
	cluster.Conf.MxsOn = false
	slave := cluster.Servers[1]
	slave.IsMaintenance = true

	prx.SetMaintenance(rmcluster.ProxyServerOf(slave))

	if putCalls != 0 {
		t.Fatalf("expected no MaxScale call when maxscale-on is false, got %d PUT calls", putCalls)
	}
}

// SetMaintenance must still push maintenance state with no elected master --
// quarantining a broken replica is exactly the kind of thing an operator
// needs during a failover/all-down window, and neither HaproxyProxy nor
// ProxySQLProxy require a master for this either (see the comment on
// SetMaintenance).
func TestMaxscaleSetMaintenance_StillPushesStateWhenNoMaster(t *testing.T) {
	var putCalls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/v1/servers":
			w.Write([]byte(`{"data":[]}`))
		case r.Method == "PUT":
			putCalls++
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cluster, prx := newTestMaxscaleInitCluster(t, "mxs-set-maintenance-no-master", srv)
	cluster.SetMasterForTesting(nil)
	slave := cluster.Servers[1]
	slave.IsMaintenance = true

	prx.SetMaintenance(rmcluster.ProxyServerOf(slave))

	if putCalls != 1 {
		t.Fatalf("expected SetMaintenance to still push state with no elected master, got %d PUT calls", putCalls)
	}
}

// --- Moduleset: master_accept_reads and server_id must stay dynamic in every maxscale.cnf variant ---

// Regression: master_accept_reads was hardcoded per-variant (=1 legacy,
// =true pinloki) and server_id was hardcoded to 999 in every variant --
// both fixed to reference %%ENV:...%% placeholders resolved by
// GetConfigMaxscaleReadOnMaster()/GetBaseEnv() at config-generation time.
// This reads the real moduleset file (not a copy) and checks every one of
// the 6 maxscale.cnf template variants (proxy_cnf_maxscale x3 legacy
// monitor modules, proxy_cnf_maxscale_pinloki x3) so a future hand-edit or
// bad collector export reverting one variant back to a hardcoded literal
// fails this test instead of silently shipping.
func TestModulesetMaxscaleTemplates_UseDynamicReadOnMasterAndServerID(t *testing.T) {
	data, err := os.ReadFile("../../../share/opensvc/moduleset_mariadb.svc.mrm.proxy.json")
	if err != nil {
		t.Fatalf("failed to read moduleset_mariadb.svc.mrm.proxy.json: %v", err)
	}

	var doc struct {
		Rulesets []struct {
			Variables []struct {
				VarName  string `json:"var_name"`
				VarValue string `json:"var_value"`
			} `json:"variables"`
		} `json:"rulesets"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatalf("failed to parse moduleset_mariadb.svc.mrm.proxy.json: %v", err)
	}

	const readOnMasterPlaceholder = "master_accept_reads=%%ENV:SVC_CONF_ENV_MAXSCALE_READ_ON_MASTER%%"
	const serverIDPlaceholder = "server_id=%%ENV:SVC_CONF_ENV_SERVER_ID%%"

	found := 0
	for _, rs := range doc.Rulesets {
		for _, v := range rs.Variables {
			if v.VarName != "proxy_cnf_maxscale" && v.VarName != "proxy_cnf_maxscale_pinloki" {
				continue
			}
			var value struct {
				Fmt string `json:"fmt"`
			}
			if err := json.Unmarshal([]byte(v.VarValue), &value); err != nil {
				t.Fatalf("failed to parse var_value for %q: %v", v.VarName, err)
			}
			found++

			if !strings.Contains(value.Fmt, readOnMasterPlaceholder) {
				t.Errorf("%s variant #%d: missing %q -- master_accept_reads may be hardcoded again", v.VarName, found, readOnMasterPlaceholder)
			}
			if !strings.Contains(value.Fmt, serverIDPlaceholder) {
				t.Errorf("%s variant #%d: missing %q -- server_id may be hardcoded again", v.VarName, found, serverIDPlaceholder)
			}
			if strings.Contains(value.Fmt, "server_id=999") {
				t.Errorf("%s variant #%d: still contains the hardcoded server_id=999 collision bug", v.VarName, found)
			}
		}
	}
	if found != 6 {
		t.Fatalf("expected 6 maxscale.cnf template variants (3 legacy monitor modules + 3 pinloki), found %d", found)
	}
}

// Regression: the failover false-positive check (the cluster's isMaxscaleSupectRunning,
// CheckFailoverFalsePositive since the move) used to build its own
// maxscale.MaxScale{Host: cluster.Conf.MxsHost, ...} literal, always
// defaulting to UseRest=false (MaxAdmin) regardless of maxscale-rest-api, and
// dialing the raw configured MxsHost instead of the proxy's resolved host
// (broken on Kubernetes, where the proxy's Host carries the Service DNS
// suffix). This proves the fixed path reaches the *MaxscaleProxy's own REST
// endpoint via newMaxscaleClient(), not cluster.Conf.MxsHost -- a plain TCP
// dial against this httptest server (the old MaxAdmin path) would fail its
// handshake instead of ever hitting /v1/servers.
func TestCheckFailoverFalsePositive_UsesProxyClientOverConfiguredMxsHost(t *testing.T) {
	hit := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/servers" {
			select {
			case hit <- struct{}{}:
			default:
			}
			w.Write([]byte(`{"data":[]}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	host, portStr, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatalf("could not split httptest server address: %s", err)
	}
	restPort, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("could not parse httptest server port: %s", err)
	}

	cluster := newTestCluster("mxs-fp-test")
	cluster.Conf.MxsOn = true
	cluster.Conf.CheckFalsePositiveMaxscale = true
	cluster.Conf.MxsRestApi = true
	cluster.Conf.MxsRestPort = restPort
	// Deliberately wrong/unreachable: proves the check never dials this.
	cluster.Conf.MxsHost = "mxshost-should-not-be-dialed.invalid"
	cluster.Conf.MxsPort = "6603"

	prx := &MaxscaleProxy{}
	prx.ClusterGroup = cluster
	prx.Host = host
	prx.Port = "6603"
	prx.User = "admin"
	prx.Pass = "mariadb"

	// MxsServerName left empty on purpose: CheckFailoverFalsePositive returns
	// false right after Connect() succeeds, which is exactly the boundary
	// this test needs -- it only has to prove Connect() reached the right
	// server, not exercise the full monitor-restart flow.
	master := &rmcluster.ServerMonitor{Id: "master", Host: "master", Port: "3306", URL: "master:3306", ClusterGroup: cluster}

	prx.CheckFailoverFalsePositive(func() *proxies.Server { s := rmcluster.ProxyServerOf(master); return &s })

	select {
	case <-hit:
	default:
		t.Fatalf("expected the false-positive check to reach the proxy's own REST endpoint (%s), not cluster.Conf.MxsHost", srv.URL)
	}
}
