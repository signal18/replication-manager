package repmanmcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/peer"
	log "github.com/sirupsen/logrus"
)

// fakeRepman records the ACL questions the MCP layer asks and answers them from
// a table, so the mapping tool → REST URL is tested without a real server.
type fakeRepman struct {
	clusters  map[string]*cluster.Cluster
	catalogue config.MarketplaceCatalogue
	allowed   map[string]bool // "user url" → allowed
	asked     []string
	events    []string
}

func (f *fakeRepman) GetClusters() map[string]*cluster.Cluster { return f.clusters }
func (f *fakeRepman) ListAppTemplates(cl *cluster.Cluster) []string {
	return []string{"dummy", "phpmyadmin/phpmyadmin"}
}
func (f *fakeRepman) GetClusterByName(n string) *cluster.Cluster               { return f.clusters[n] }
func (f *fakeRepman) GetVersion() string                                       { return "test" }
func (f *fakeRepman) GetFullVersion() string                                   { return "test" }
func (f *fakeRepman) GetStatus() string                                        { return "running" }
func (f *fakeRepman) GetConf() *config.Config                                  { return &config.Config{} }
func (f *fakeRepman) SetClusterSetting(*cluster.Cluster, string, string) error { return nil }
func (f *fakeRepman) SwitchClusterSetting(*cluster.Cluster, string) error      { return nil }
func (f *fakeRepman) SetClusterSettingAs(*Principal, *cluster.Cluster, string, string) error {
	return nil
}
func (f *fakeRepman) SwitchClusterSettingAs(*Principal, *cluster.Cluster, string) error { return nil }
func (f *fakeRepman) CDCLinkActionAs(*Principal, *cluster.Cluster, string, string) (any, error) {
	return nil, nil
}
func (f *fakeRepman) LogSecurityEvent(event, user, remote, msg string) {
	f.events = append(f.events, event)
}
func (f *fakeRepman) AuthenticateMCP(r *http.Request) (*Principal, error) {
	if r.Header.Get("Authorization") == "Bearer good" {
		return &Principal{User: "alice", AuthMethod: "token", TokenID: "t1"}, nil
	}
	return nil, http.ErrNoCookie
}
func (f *fakeRepman) AuthorizeMCPGlobal(p *Principal, grant string) bool {
	f.asked = append(f.asked, p.User+" global:"+grant)
	return grant == "" || f.allowed[p.User+" global:"+grant]
}
func (f *fakeRepman) Cloud18Status() map[string]any         { return map[string]any{"registered": false} }
func (f *fakeRepman) Cloud18RegisterStatus() map[string]any { return map[string]any{"state": "idle"} }
func (f *fakeRepman) Cloud18Register(e, u string) (map[string]any, error) {
	return map[string]any{"state": "pending"}, nil
}
func (f *fakeRepman) Cloud18RegisterConfirm(e, u string) (map[string]any, error) {
	return map[string]any{"state": "complete"}, nil
}
func (f *fakeRepman) Cloud18Unregister() (map[string]any, error)        { return map[string]any{}, nil }
func (f *fakeRepman) MarketplaceCatalogue() config.MarketplaceCatalogue { return f.catalogue }
func (f *fakeRepman) Cloud18SubscriptionPlans() (json.RawMessage, error) {
	return json.RawMessage(`[]`), nil
}
func (f *fakeRepman) Cloud18Subscription() (json.RawMessage, error) {
	return json.RawMessage(`{}`), nil
}
func (f *fakeRepman) Cloud18ChangeSubscription(p string) (map[string]any, error) {
	return map[string]any{"plan": p}, nil
}
func (f *fakeRepman) Cloud18ClustersForSale() ([]*peer.PeerCluster, error) { return nil, nil }
func (f *fakeRepman) Cloud18CreateCluster(p *Principal, spec Cloud18ClusterSpec, confirm bool) (map[string]any, error) {
	return map[string]any{"cluster": spec.ClusterName, "confirm": confirm}, nil
}
func (f *fakeRepman) CreateChildClusterAs(p *Principal, parent string, kind string, spec ChildClusterSpec) (int, string, error) {
	return 200, "{}", nil
}
func (f *fakeRepman) Cloud18CreateClusterToken(p *Principal, infra, name, label, grants string, days int) (map[string]any, error) {
	return map[string]any{"cluster": name, "token": "x"}, nil
}
func (f *fakeRepman) Cloud18GetCluster(p *Principal, infra, name string) (map[string]any, error) {
	return map[string]any{"cluster": name}, nil
}
func (f *fakeRepman) ClusterPrice(name string) (map[string]any, error) {
	return map[string]any{"cluster": name, "monthCost": 0.0}, nil
}
func (f *fakeRepman) Cloud18GetClusterPrice(p *Principal, infra, name string) (map[string]any, error) {
	return map[string]any{"cluster": name, "monthCost": 0.0}, nil
}
func (f *fakeRepman) Cloud18ClusterOptions(p *Principal, dimension, flavor, infra string) (map[string]any, error) {
	return nil, nil
}
func (f *fakeRepman) Cloud18ClusterQuote(p *Principal, spec Cloud18ClusterSpec) ([]map[string]any, error) {
	return nil, nil
}
func (f *fakeRepman) Cloud18InfrastructuresAccess(p *Principal) ([]Cloud18InfrastructureAccess, error) {
	return []Cloud18InfrastructureAccess{{ApiPublicUrl: "https://infra.example:10005", Identity: p.User, MCPServerConfig: map[string]any{"type": "sse", "url": "https://infra.example:10005/api/mcp/sse"}}}, nil
}
func (f *fakeRepman) Cloud18Infrastructures() ([]Cloud18Infrastructure, error) {
	return []Cloud18Infrastructure{{ApiPublicUrl: "https://infra.example:10005", Clusters: 2}}, nil
}
func (f *fakeRepman) AuthorizeMCP(p *Principal, clusterName string, url string) bool {
	f.asked = append(f.asked, p.User+" "+url)
	return f.allowed[p.User+" "+url]
}

func newTestMCP(auth bool, write bool) (*MCPServer, *fakeRepman) {
	f := &fakeRepman{
		clusters: map[string]*cluster.Cluster{"c1": {Name: "c1"}, "c2": {Name: "c2"}},
		allowed:  map[string]bool{},
	}
	conf := &config.Config{MCPAuthEnabled: auth, Version: "test"}
	return NewMCPServer(f, conf, log.New()), f
}

// call sends a tools/call JSON-RPC message through the MCP server and returns
// the textual result, so the ACL wrapper installed by addTool is exercised.
func call(s *MCPServer, ctx context.Context, name string, args map[string]any) string {
	msg, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": name, "arguments": args},
	})
	out, _ := json.Marshal(s.mcp.HandleMessage(ctx, msg))
	return string(out)
}

func TestEveryToolHasAnACLMapping(t *testing.T) {
	s, _ := newTestMCP(true, true)
	registered := map[string]bool{}
	for _, tool := range s.mcp.ListTools() {
		registered[tool.Tool.Name] = true
		if _, ok := toolACLPaths[tool.Tool.Name]; !ok {
			t.Errorf("tool %s has no entry in toolACLPaths (it would be refused)", tool.Tool.Name)
		}
	}
	for name := range toolACLPaths {
		if !registered[name] {
			t.Errorf("toolACLPaths maps %s which is not a registered tool", name)
		}
	}
}

func TestACLURLBuilding(t *testing.T) {
	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{"cluster_name": "c1", "server_name": "db1", "setting_name": "failover-mode", "setting_value": "manual", "snapshot_id": "abc"}
	cases := map[string]string{
		"cluster-switchover":               "/api/clusters/c1/actions/switchover",
		"cluster-create-staging":           "/api/clusters/c1/actions/create-staging",
		"cluster-create-child":             "/api/clusters/c1/actions/create-child",
		"cluster-alter-engine":             "/api/clusters/c1/actions/alter-engine",
		"cluster-rebalance-columnstore":    "/api/clusters/c1/actions/columnstore-rebalance",
		"get-database-variables":           "/api/clusters/c1/servers/db1/variables",
		"cluster-set-setting":              "/api/clusters/c1/settings/actions/set/failover-mode/manual",
		"cluster-archive-purge":            "/api/clusters/c1/restic/purge/abc",
		"get-cluster-settings":             "/api/clusters/c1/settings",
		"get-cluster-topology":             "/api/clusters/c1",
		"database-restore-physical-backup": "/api/clusters/c1/servers/db1/actions/reseed/physicalbackup",
	}
	for tool, want := range cases {
		if got := aclURL("c1", toolACLPaths[tool], req); got != want {
			t.Errorf("%s: got %s want %s", tool, got, want)
		}
	}
}

func TestToolCallRunsTheClusterACL(t *testing.T) {
	s, f := newTestMCP(true, true)
	args := map[string]any{"cluster_name": "c1"}

	// No principal on the context: refused before the handler.
	out := call(s, context.Background(), "get-cluster-health", args)
	if !strings.Contains(out, "unauthenticated") {
		t.Errorf("no principal must be refused, got %s", out)
	}
	// Principal without the grant: refused, the ACL was asked with the mirrored URL.
	ctx := withPrincipal(context.Background(), &Principal{User: "alice", AuthMethod: "token"})
	out = call(s, ctx, "cluster-switchover", args)
	if !strings.Contains(out, "forbidden") {
		t.Errorf("missing grant must be refused, got %s", out)
	}
	if len(f.asked) == 0 || f.asked[len(f.asked)-1] != "alice /api/clusters/c1/actions/switchover" {
		t.Errorf("ACL must be asked with the mirrored REST URL, got %v", f.asked)
	}
	// Grant present: the handler runs (c1 has no real master, so the tool answers
	// with its own error, which proves the ACL gate was passed).
	f.allowed["alice /api/clusters/c1/actions/switchover"] = true
	out = call(s, ctx, "cluster-switchover", args)
	if strings.Contains(out, "forbidden") || strings.Contains(out, "unauthenticated") {
		t.Errorf("granted URL must reach the handler, got %s", out)
	}
	// Unknown cluster name still goes through the ACL (which refuses it).
	out = call(s, ctx, "get-cluster-health", map[string]any{"cluster_name": "nope"})
	if !strings.Contains(out, "forbidden") {
		t.Errorf("unknown cluster must be refused by the ACL, got %s", out)
	}
}

func TestListClustersFollowsVisibility(t *testing.T) {
	s, f := newTestMCP(true, false)
	ctx := withPrincipal(context.Background(), &Principal{User: "alice", AuthMethod: "token"})
	f.allowed["alice /api/clusters/c1"] = true
	out := call(s, ctx, "list-clusters", nil)
	if !strings.Contains(out, "c1") || strings.Contains(out, "c2") {
		t.Errorf("only c1 is visible, got %s", out)
	}
	// Auth off: everything visible, ACL never asked, no principal needed.
	s2, f2 := newTestMCP(false, false)
	out = call(s2, context.Background(), "list-clusters", nil)
	if !strings.Contains(out, "c1") || !strings.Contains(out, "c2") {
		t.Errorf("auth off must list every cluster, got %s", out)
	}
	if len(f2.asked) != 0 {
		t.Error("auth off must not ask the ACL")
	}
}

func TestInjectPrincipalAndMiddleware(t *testing.T) {
	s, f := newTestMCP(true, false)
	r, _ := http.NewRequest("GET", "/sse", nil)
	r.Header.Set("Authorization", "Bearer good")
	if p := principalFrom(s.injectPrincipal(context.Background(), r)); p == nil || p.User != "alice" {
		t.Error("a valid bearer must yield the principal in the context")
	}
	r.Header.Set("Authorization", "Bearer bad")
	if p := principalFrom(s.injectPrincipal(context.Background(), r)); p != nil {
		t.Error("an invalid bearer must yield no principal")
	}
	rec := &recorder{}
	authMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { rec.next = true }), f, log.New()).ServeHTTP(rec, r)
	if rec.next || rec.code != http.StatusUnauthorized || len(f.events) == 0 || f.events[0] != "mcp_auth_failure" {
		t.Errorf("bad bearer: next=%v code=%d events=%v", rec.next, rec.code, f.events)
	}
}

type recorder struct {
	code int
	next bool
	h    http.Header
}

func (r *recorder) Header() http.Header {
	if r.h == nil {
		r.h = http.Header{}
	}
	return r.h
}
func (r *recorder) Write(b []byte) (int, error) { return len(b), nil }
func (r *recorder) WriteHeader(c int)           { r.code = c }

func TestResolveServerByAnyName(t *testing.T) {
	srv := &cluster.ServerMonitor{Id: "db123", Name: "db1", Host: "db1.c1.svc", Port: "3306", URL: "db1.c1.svc:3306"}
	cl := &cluster.Cluster{Name: "c1", Servers: []*cluster.ServerMonitor{srv}}
	for _, name := range []string{"db123", "db1", "db1.c1.svc", "db1.c1.svc:3306"} {
		if got := resolveServer(cl, name); got != srv {
			t.Errorf("%q must resolve the server", name)
		}
	}
	if resolveServer(cl, "nope") != nil || resolveServer(cl, "") != nil {
		t.Error("unknown or empty name must not resolve")
	}
}

func TestAPIHandlerRoutesUnderBasePath(t *testing.T) {
	s, _ := newTestMCP(true, false)
	h := s.Handler()
	// Unauthenticated: the middleware answers 401 before any routing.
	rec := &recorder{}
	r, _ := http.NewRequest("GET", APIBasePath+"/sse", nil)
	h.ServeHTTP(rec, r)
	if rec.code != http.StatusUnauthorized {
		t.Errorf("unauthenticated /api/mcp/sse must be 401, got %d", rec.code)
	}
	// Authenticated message call without a session: routed to the message
	// endpoint (JSON-RPC error), proving the base path is honoured.
	rec = &recorder{}
	r, _ = http.NewRequest("POST", APIBasePath+"/message", nil)
	r.Header.Set("Authorization", "Bearer good")
	h.ServeHTTP(rec, r)
	if rec.code == http.StatusNotFound || rec.code == http.StatusUnauthorized {
		t.Errorf("authenticated /api/mcp/message must reach the MCP server, got %d", rec.code)
	}
	// Anything else under the prefix is a 404 from the MCP server itself.
	rec = &recorder{}
	r, _ = http.NewRequest("GET", APIBasePath+"/nope", nil)
	r.Header.Set("Authorization", "Bearer good")
	h.ServeHTTP(rec, r)
	if rec.code != http.StatusNotFound {
		t.Errorf("unknown path under the prefix must be 404, got %d", rec.code)
	}
	// The handler is built once.
	if s.apiHandler == nil {
		t.Error("Handler must be cached")
	}
}

func TestGlobalToolsUseGlobalGrant(t *testing.T) {
	s, f := newTestMCP(true, true)
	ctx := withPrincipal(context.Background(), &Principal{User: "alice", AuthMethod: "token"})
	// A read: any principal.
	out := call(s, ctx, "list-cloud18-infrastructures", nil)
	if !strings.Contains(out, "infra.example") {
		t.Errorf("read must pass for any principal, got %s", out)
	}
	// An action without the grant: refused, the global grant was asked.
	out = call(s, ctx, "cloud18-register", map[string]any{"email": "a@b.c", "uri": "d.s.z"})
	if !strings.Contains(out, "forbidden") || !strings.Contains(out, "global-admin-show") {
		t.Errorf("action without grant must be refused naming the grant, got %s", out)
	}
	if f.asked[len(f.asked)-1] != "alice global:global-admin-show" {
		t.Errorf("global grant must be asked, got %v", f.asked)
	}
	// With the grant: the handler runs.
	f.allowed["alice global:global-admin-show"] = true
	out = call(s, ctx, "cloud18-register", map[string]any{"email": "a@b.c", "uri": "d.s.z"})
	if !strings.Contains(out, "pending") {
		t.Errorf("granted action must run, got %s", out)
	}
	// No principal: refused.
	out = call(s, context.Background(), "get-cloud18-status", nil)
	if !strings.Contains(out, "unauthenticated") {
		t.Errorf("no principal must be refused, got %s", out)
	}
}

// Review finding: ACL rule patterns are matched as substrings of the URL, so a
// tool argument must never be able to smuggle another rule's pattern in.
func TestACLURLEscapesArguments(t *testing.T) {
	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{
		"cluster_name":  "c1",
		"setting_name":  "x",
		"setting_value": "x/actions/rotate-passwords",
	}
	got := aclURL("c1", toolACLPaths["cluster-set-setting"], req)
	if strings.Contains(got, "/actions/rotate-passwords") {
		t.Fatalf("an argument must not inject a rule pattern: %s", got)
	}
	if !strings.Contains(got, "x%2Factions%2Frotate-passwords") {
		t.Errorf("argument must be path-escaped: %s", got)
	}
	if got := aclURL("c1/actions/switchover", "/settings", req); strings.Contains(got, "c1/actions") {
		t.Errorf("cluster name must be escaped too: %s", got)
	}
}

// Every placeholder in a template must be an argument the tool declares, so
// the map and the tool schemas cannot drift silently.
func TestTemplatePlaceholdersAreToolArguments(t *testing.T) {
	s, _ := newTestMCP(true, true)
	tools := map[string]mcp.Tool{}
	for name, st := range s.mcp.ListTools() {
		tools[name] = st.Tool
	}
	for name, template := range toolACLPaths {
		tool, ok := tools[name]
		if !ok {
			continue // completeness is TestEveryToolHasAnACLMapping's job
		}
		for placeholder, arg := range templateArgs {
			if !strings.Contains(template, placeholder) {
				continue
			}
			if _, declared := tool.InputSchema.Properties[arg]; !declared {
				t.Errorf("tool %s template %q uses %s but declares no %s argument", name, template, placeholder, arg)
			}
		}
		if i := strings.Index(template, "{"); i >= 0 {
			ph := template[i : strings.Index(template, "}")+1]
			if _, known := templateArgs[ph]; !known {
				t.Errorf("tool %s template %q has unknown placeholder %s", name, template, ph)
			}
		}
	}
}

// A cluster tool called without cluster_name is refused, not routed through
// the cluster-less branch.
func TestClusterToolNeedsClusterName(t *testing.T) {
	s, f := newTestMCP(true, true)
	f.allowed["alice /api/clusters/c1"] = true
	ctx := withPrincipal(context.Background(), &Principal{User: "alice", AuthMethod: "token"})
	out := call(s, ctx, "get-cluster-health", map[string]any{})
	if !strings.Contains(out, "needs cluster_name") {
		t.Fatalf("cluster tool without cluster_name must be refused: %s", out)
	}
	if len(f.asked) != 0 {
		t.Errorf("no ACL lookup must run without a cluster: %v", f.asked)
	}
}

// list-cloud18-archive-offers answers lists, never null, and an unknown price stays null.
func TestListArchiveOffers(t *testing.T) {
	s, f := newTestMCP(true, false)
	if out := call(s, context.Background(), "list-cloud18-archive-offers", nil); !strings.Contains(out, "unauthenticated") {
		t.Fatalf("no principal must be refused, got %s", out)
	}
	ctx := withPrincipal(context.Background(), &Principal{User: "alice", AuthMethod: "token"})
	// the tool's text, decoded
	answer := func() map[string]any {
		t.Helper()
		var rpc struct {
			Result struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		out := call(s, ctx, "list-cloud18-archive-offers", nil)
		var body map[string]any
		if err := json.Unmarshal([]byte(out), &rpc); err != nil || len(rpc.Result.Content) != 1 || json.Unmarshal([]byte(rpc.Result.Content[0].Text), &body) != nil {
			t.Fatalf("not a JSON answer: %s", out)
		}
		return body
	}
	if body := answer(); fmt.Sprint(body["s3"]) != "[]" || fmt.Sprint(body["archives"]) != "[]" {
		t.Fatalf("an empty catalogue must answer empty lists, got %v", body)
	}
	price := 0.2577
	f.catalogue = config.MarketplaceCatalogue{
		S3:       []config.MarketplaceS3{{Name: "s3-a", Partner: "p", Cloud18SSO: true, Auth: "cloud18-sso"}},
		Archives: []config.MarketplaceArchiveOffer{{Name: "pbs-a", Partner: "p", Plugin: "archive-pbs", SizeUnit: "TB", PriceEurBauMonth: &price}},
	}
	body := answer()
	s3 := body["s3"].([]any)[0].(map[string]any)
	offer := body["archives"].([]any)[0].(map[string]any)
	if s3["name"] != "s3-a" || s3["cloud18Sso"] != true || offer["priceEurBauMonth"] != 0.2577 {
		t.Fatalf("catalogue = %v", body)
	}
	if v, ok := offer["priceEurMonth"]; !ok || v != nil {
		t.Fatalf("an unknown price must be null, got %v", offer)
	}
}
