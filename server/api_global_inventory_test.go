package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/version"
)

// TestGlobalInventory: the inventory lists every object of a cluster the caller may see, one
// row each with its sizing from the cluster or app configuration, never a credential; a
// cluster-scoped API token and an anonymous call see nothing, as on the cluster list.
func TestGlobalInventory(t *testing.T) {
	repman, cl := newTokenTestManager(t)
	cl.Conf.ProvOrchestrator = "opensvc"
	cl.Conf.APIPublicURL = "https://repman.example:10005"
	cl.Topology = "master-slave"
	cl.Conf.ProvCores, cl.Conf.ProvMem, cl.Conf.ProvDisk, cl.Conf.ProvTags = "4", "8G", "1T", "innodb, ,ssd"
	cl.Conf.ProvProxCores, cl.Conf.ProvProxMem, cl.Conf.ProvProxDisk = "1", "512", "1"
	srv := &cluster.ServerMonitor{Id: "db1", Name: "db1:3306", Host: "db1", Port: "3306", State: "Master", Agent: "node1",
		DBVersion: &version.Version{Flavor: "MariaDB", Major: 11, Minor: 4, Release: 2}}
	cl.Servers = append(cl.Servers, srv)
	prx := &cluster.ProxySQLProxy{}
	prx.Id, prx.Name, prx.Host, prx.Port, prx.Type, prx.State = "px1", "px1", "px1", "6032", config.ConstProxySqlproxy, "ProxyRunning"
	prx.Pass, prx.ClusterGroup = "proxy-secret", cl
	cl.Proxies = append(cl.Proxies, prx)
	cl.Apps = append(cl.Apps, &cluster.App{Id: "app1", Name: "web", Host: "web", Port: "80", Type: "php", State: "AppRunning",
		Agent: "node2", Pass: "app-secret", Mutex: &sync.Mutex{},
		AppConfig: &config.AppConfig{ProvAppCpuCores: "2", ProvAppMem: "2G", ProvAppDisk: "20G", AppDbPass: "db-secret"}})

	global, err := repman.createAPIToken("alice", APITokenForm{Label: "global"}, "")
	if err != nil {
		t.Fatal(err)
	}
	rr := httptest.NewRecorder()
	repman.handlerMuxGlobalInventory(rr, bearerRequest(global.Token, "/api/global/inventory"))
	if rr.Code != http.StatusOK {
		t.Fatalf("global token: %d %s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	for _, secret := range []string{"proxy-secret", "app-secret", "db-secret"} {
		if strings.Contains(body, secret) {
			t.Errorf("the inventory must carry no credential, found %q", secret)
		}
	}
	var items []cluster.InventoryItem
	if err := json.Unmarshal(rr.Body.Bytes(), &items); err != nil {
		t.Fatal(err)
	}
	if len(items) != 3 {
		t.Fatalf("want 3 rows (database, proxy, app), got %d: %s", len(items), body)
	}
	byKind := map[string]cluster.InventoryItem{}
	for _, it := range items {
		if it.Cluster != "c1" || it.Topology != "master-slave" || it.Uri != "https://repman.example:10005" {
			t.Errorf("row %s: cluster %q topology %q uri %q", it.Name, it.Cluster, it.Topology, it.Uri)
		}
		byKind[it.Kind] = it
	}
	db := byKind[cluster.InventoryKindDatabase]
	if db.Engine != "MariaDB" || db.Version != "11.4.2" || db.State != "Master" || db.Node != "node1" ||
		db.CpuCores != 4 || db.MemoryGB != 8 || db.DiskGB != 1024 || db.Orchestrator != "opensvc" ||
		strings.Join(db.Tags, ",") != "innodb,ssd" {
		t.Errorf("database row: %+v", db)
	}
	px := byKind[cluster.InventoryKindProxy]
	if px.Engine != config.ConstProxySqlproxy || px.CpuCores != 1 || px.MemoryGB != 0.5 || px.DiskGB != 1 {
		t.Errorf("proxy row: %+v", px)
	}
	app := byKind[cluster.InventoryKindApp]
	if app.Engine != "php" || app.CpuCores != 2 || app.MemoryGB != 2 || app.DiskGB != 20 || app.Node != "node2" {
		t.Errorf("app row: %+v", app)
	}

	scoped, err := repman.createAPIToken("alice", APITokenForm{Label: "scoped", Clusters: []string{"c1"}}, "")
	if err != nil {
		t.Fatal(err)
	}
	rr = httptest.NewRecorder()
	repman.handlerMuxGlobalInventory(rr, bearerRequest(scoped.Token, "/api/global/inventory"))
	if rr.Code != http.StatusOK || strings.TrimSpace(rr.Body.String()) != "[]" {
		t.Errorf("a cluster-scoped token must see no row: %d %s", rr.Code, rr.Body.String())
	}

	rr = httptest.NewRecorder()
	repman.handlerMuxGlobalInventory(rr, httptest.NewRequest(http.MethodGet, "/api/global/inventory", nil))
	if rr.Code != http.StatusUnauthorized {
		t.Errorf("an anonymous call must be refused, got %d", rr.Code)
	}
}

// TestGlobalInventoryAgents: the orchestrator's agents are rows only for a caller holding
// cluster-show-agents (the Agents page's grant), one row per host with its clusters listed.
func TestGlobalInventoryAgents(t *testing.T) {
	repman, cl := newTokenTestManager(t)
	cl.Conf.ProvOrchestrator = "opensvc"
	cl.Agents = []cluster.Agent{{Id: "n1", HostName: "node1", CpuCores: 8, MemBytes: 16 << 30, OsName: "Linux", OsKernel: "6.1", Status: "up", Version: "3.0"}}

	agentRows := func(tok string) []cluster.InventoryItem {
		rr := httptest.NewRecorder()
		repman.handlerMuxGlobalInventory(rr, bearerRequest(tok, "/api/global/inventory"))
		if rr.Code != http.StatusOK {
			t.Fatalf("inventory: %d %s", rr.Code, rr.Body.String())
		}
		var items []cluster.InventoryItem
		if err := json.Unmarshal(rr.Body.Bytes(), &items); err != nil {
			t.Fatal(err)
		}
		var out []cluster.InventoryItem
		for _, it := range items {
			if it.Kind == cluster.InventoryKindAgent {
				out = append(out, it)
			}
		}
		return out
	}

	without, err := repman.createAPIToken("alice", APITokenForm{Label: "no-agents"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if rows := agentRows(without.Token); len(rows) != 0 {
		t.Errorf("without cluster-show-agents no agent row, got %+v", rows)
	}

	alice := cl.APIUsers["alice"]
	cl.SetUserGrants(&alice, "db-show cluster-switchover grant-show token cluster-show-agents")
	cl.APIUsers["alice"] = alice
	with, err := repman.createAPIToken("alice", APITokenForm{Label: "agents"}, "")
	if err != nil {
		t.Fatal(err)
	}
	rows := agentRows(with.Token)
	if len(rows) != 1 {
		t.Fatalf("one agent row, got %+v", rows)
	}
	a := rows[0]
	if a.Name != "node1" || a.Cluster != "c1" || a.Engine != "Linux 6.1" || a.CpuCores != 8 || a.MemoryGB != 16 || a.State != "up" || a.Version != "3.0" || a.Orchestrator != "opensvc" {
		t.Errorf("agent row: %+v", a)
	}
}
