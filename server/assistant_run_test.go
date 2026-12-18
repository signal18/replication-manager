// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/mux"
	"github.com/signal18/replication-manager/cluster"
	assistantwire "github.com/signal18/replication-manager/cluster/assistantplugin/wire"
	"github.com/signal18/replication-manager/config"
)

// runManager is formsManager with carl's grants set, and the server db1:3306 failed in c1.
func runManager(t *testing.T, grants string) (*ReplicationManager, *cluster.Cluster, *http.Request) {
	t.Helper()
	repman, cl, _ := formsManager(t)
	carl := cl.APIUsers["carl"]
	cl.SetUserGrants(&carl, grants)
	cl.APIUsers["carl"] = carl
	cl.Servers = append(cl.Servers, &cluster.ServerMonitor{Id: "db1", URL: "db1:3306", Host: "db1", Port: "3306", State: "Failed"})
	return repman, cl, sessionRequest(t, repman, "carl", "z", false, nil)
}

// runAs posts a run as the session of r.
func runAs(t *testing.T, repman *ReplicationManager, r *http.Request, body AssistantRunRequest) (int, AssistantRunResult, string) {
	t.Helper()
	data, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, "/api/assistant/actions/run", bytes.NewReader(data))
	req.Header.Set("Authorization", r.Header.Get("Authorization"))
	req.RemoteAddr = r.RemoteAddr
	rec := httptest.NewRecorder()
	repman.handlerMuxAssistantRun(rec, req)
	var res AssistantRunResult
	_ = json.Unmarshal(rec.Body.Bytes(), &res)
	return rec.Code, res, rec.Body.String()
}

// TestAssistantRunSafe: a safe tool (cluster-start) runs on one call, as the user, its result shown.
func TestAssistantRunSafe(t *testing.T) {
	repman, _, carl := runManager(t, "db-show db-start")
	code, res, raw := runAs(t, repman, carl, AssistantRunRequest{Tool: "cluster-start", Arguments: map[string]string{"cluster_name": "c1"}})
	if code != http.StatusOK || !res.OK || !strings.Contains(res.Text, `"by": "carl"`) || !strings.Contains(res.Text, `"name": "db1:3306"`) {
		t.Fatalf("a safe tool runs, its result shown: %d %s", code, raw)
	}
	// its follow tool, the outcome of each service
	if code, res, raw := runAs(t, repman, carl, AssistantRunRequest{Tool: "get-cluster-services", Arguments: map[string]string{"cluster_name": "c1"}}); code != http.StatusOK ||
		!res.OK || !strings.Contains(res.Text, `"db1:3306"`) {
		t.Fatalf("the start followed: %d %s", code, raw)
	}
}

// TestAssistantRunNotTheMCPClientPolicy: an instance whose MCP takes Cloud18 logins and API tokens
// only (mcp-server-auth) refuses a password login on the MCP, while Vigie's run endpoint, behind the
// GUI's session check, runs the tool as that user with the REST rule.
func TestAssistantRunNotTheMCPClientPolicy(t *testing.T) {
	repman, _, carl := runManager(t, "db-show db-start")
	repman.Conf.MCPServerAuth = config.ConstMCPAuthCloud18
	if _, err := repman.AuthenticateMCP(carl); err == nil || !strings.Contains(err.Error(), "Cloud18 logins and API tokens only") {
		t.Fatalf("the MCP refuses the password login: %v", err)
	}
	code, res, raw := runAs(t, repman, carl, AssistantRunRequest{Tool: "cluster-start", Arguments: map[string]string{"cluster_name": "c1"}})
	if code != http.StatusOK || !res.OK || !strings.Contains(res.Text, `"by": "carl"`) {
		t.Fatalf("Vigie runs it as the session's user: %d %s", code, raw)
	}
}

// TestAssistantRunDestructive: a destructive tool is refused without its target's name typed, or
// with another one, and runs with it.
func TestAssistantRunDestructive(t *testing.T) {
	repman, _, carl := runManager(t, "db-show db-stop")
	stop := AssistantRunRequest{Tool: "database-stop", Arguments: map[string]string{"cluster_name": "c1", "server_name": "db1:3306"}}
	if code, _, raw := runAs(t, repman, carl, stop); code != http.StatusBadRequest || !strings.Contains(raw, "type db1:3306 to confirm") {
		t.Fatalf("without the name typed: %d %s", code, raw)
	}
	stop.Confirm = "db1"
	if code, _, raw := runAs(t, repman, carl, stop); code != http.StatusBadRequest {
		t.Fatalf("with another name: %d %s", code, raw)
	}
	stop.Confirm = "db1:3306"
	if code, res, raw := runAs(t, repman, carl, stop); code != http.StatusOK || !res.OK || !strings.Contains(res.Text, "server stop initiated") {
		t.Fatalf("with the name typed: %d %s", code, raw)
	}
	// a destructive tool that names no target: never from a card, an empty confirm included
	if code, _, raw := runAs(t, repman, carl, AssistantRunRequest{Tool: "database-stop", Arguments: map[string]string{}}); code != http.StatusBadRequest ||
		!strings.Contains(raw, "names no target") {
		t.Fatalf("no target: %d %s", code, raw)
	}
}

// TestAssistantRunNoRight: a user without the tool's right gets its refusal, nothing runs.
func TestAssistantRunNoRight(t *testing.T) {
	repman, cl, carl := runManager(t, "db-show")
	code, res, raw := runAs(t, repman, carl, AssistantRunRequest{Tool: "cluster-start", Arguments: map[string]string{"cluster_name": "c1"}})
	if code != http.StatusOK || res.OK || !strings.Contains(res.Text, "forbidden") {
		t.Fatalf("refused by the tool's ACL: %d %s", code, raw)
	}
	if _, ran := cl.LastServicesRun(); ran {
		t.Fatal("nothing ran")
	}
	if code, _, _ := runAs(t, repman, carl, AssistantRunRequest{Tool: "no-such-tool"}); code != http.StatusNotFound {
		t.Fatalf("an unknown tool: %d", code)
	}
}

// TestAssistantRunCards: the card of a tool for a user who may run it (cluster-start, followed by
// get-cluster-services), none for one who may not; a card missing arguments asks them in the chat, and
// the last answer gives the card to run, destructive with its target's name to type.
func TestAssistantRunCards(t *testing.T) {
	repman, cl, carl := runManager(t, "db-show db-start db-stop")
	card := repman.assistantRunAction(carl, cl, "cluster-start", map[string]string{"cluster_name": "c1"}, "Start the services of c1")
	if card == nil || card.Kind != assistantwire.ActionRun || card.Run.Follow != "get-cluster-services" || card.Run.Destructive || len(card.Run.Missing) != 0 {
		t.Fatalf("the cluster-start card: %+v", card)
	}
	alice := sessionRequest(t, repman, "alice", "x", false, nil)
	if card := repman.assistantRunAction(alice, cl, "cluster-start", map[string]string{"cluster_name": "c1"}, ""); card != nil {
		t.Fatalf("none for a user who may not: %+v", card.Run)
	}
	stop := repman.assistantRunCard(cl, "database-stop", map[string]string{"cluster_name": "c1"}, "")
	if stop == nil || !stop.Run.Destructive || !slices.Equal(stop.Run.Missing, []string{"server_name"}) || stop.Run.Fill != "run database-stop on c1" {
		t.Fatalf("a card missing its server: %+v", stop.Run)
	}
	now := time.Now()
	a, ok, _ := repman.assistantProgramAnswer(carl, "carl", stop.Run.Fill, cl, nil, false)
	if !ok || !slices.Contains(replies(a), "db1:3306") || !slices.Contains(replies(a), "cancel") {
		t.Fatalf("the server asked, the cluster's servers as buttons: %+v", a)
	}
	a, _, _ = repman.assistantProgramAnswer(carl, "carl", "db1:3306", cl, nil, false)
	if len(a.Actions) != 1 || a.Actions[0].Run == nil || a.Actions[0].Run.Arguments["server_name"] != "db1:3306" || a.Actions[0].Run.Confirm != "db1:3306" {
		t.Fatalf("the card to run, its target's name to type: %+v", a)
	}
	if _, inForm := repman.assistantForms().get("carl", now); inForm {
		t.Fatal("the form is done")
	}
}

// TestAssistantStartableCard: services stopped on the orchestrator offer the start (a card when the
// user may launch cluster-start, else the page); an absent one, its provisioning.
func TestAssistantStartableCard(t *testing.T) {
	stopped := cluster.ServiceInstance{Node: "n1", Avail: "down", Stopped: true}
	f := assistantFacts{cluster: "c1", databases: []assistantUnit{db("db1:3306", "Failed", true, stopped)}}
	if !assistantStartable(f) {
		t.Fatal("a stopped service with an instance is startable")
	}
	acts := assistantDiagnosisActions(f)
	if len(acts) != 1 || acts[0].Label != assistantStartPageLabel("c1") {
		t.Fatalf("the start from the page: %+v", acts)
	}
	f.databases = []assistantUnit{db("db1:3306", "Failed", true)}
	if acts := assistantDiagnosisActions(f); assistantStartable(f) || len(acts) != 1 || !strings.HasPrefix(acts[0].Label, "Provision the services of c1") {
		t.Fatalf("absent: provision, never a start: %+v", acts)
	}
}

// TestServicesStartREST: the cluster's start over REST: a user with one start grant passes the
// route and each service is started only with its own grant (the others skipped, said); a user
// with none is refused; GET gives the last start.
func TestServicesStartREST(t *testing.T) {
	repman, _, carl := runManager(t, "db-show proxy-start")
	post := func(r *http.Request, method string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/api/clusters/c1/services/actions/start", nil)
		req.Header.Set("Authorization", r.Header.Get("Authorization"))
		req = mux.SetURLVars(req, map[string]string{"clusterName": "c1"})
		rec := httptest.NewRecorder()
		if method == http.MethodPost {
			repman.handlerMuxServicesStart(rec, req)
		} else {
			repman.handlerMuxServicesStartStatus(rec, req)
		}
		return rec
	}
	rec := post(carl, http.MethodPost)
	if rec.Code != http.StatusAccepted || !strings.Contains(rec.Body.String(), `"status":"skipped"`) || !strings.Contains(rec.Body.String(), "db-start grant") {
		t.Fatalf("a database skipped without db-start: %d %s", rec.Code, rec.Body.String())
	}
	if rec := post(carl, http.MethodGet); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"by":"carl"`) {
		t.Fatalf("the last start: %d %s", rec.Code, rec.Body.String())
	}
	alice := sessionRequest(t, repman, "alice", "x", false, nil)
	if rec := post(alice, http.MethodPost); rec.Code != http.StatusForbidden {
		t.Fatalf("no start grant: %d", rec.Code)
	}
}

// TestServicesStopCard: "stop the services of c1" is the cluster-stop card, destructive (the
// cluster's name to type), refused by the run without it; "démarre les services de c1" is the
// cluster-start card; a user without the stop grants gets no card.
func TestServicesStopCard(t *testing.T) {
	repman, cl, carl := runManager(t, "db-show db-start db-stop")
	a, ok, _ := repman.assistantProgramAnswer(carl, "carl", "stop the services of c1", cl, nil, false)
	if !ok || len(a.Actions) != 1 || a.Actions[0].Run == nil || a.Actions[0].Run.Tool != "cluster-stop" || !a.Actions[0].Run.Destructive ||
		a.Actions[0].Run.Confirm != "c1" || a.Actions[0].Run.Follow != "get-cluster-services" {
		t.Fatalf("the stop card: %+v", a)
	}
	if code, _, raw := runAs(t, repman, carl, AssistantRunRequest{Tool: "cluster-stop", Arguments: map[string]string{"cluster_name": "c1"}}); code != http.StatusBadRequest ||
		!strings.Contains(raw, "type c1 to confirm") {
		t.Fatalf("a stop without the cluster's name: %d %s", code, raw)
	}
	if a, _, _ := repman.assistantProgramAnswer(carl, "carl", "démarre les services de c1", cl, nil, false); len(a.Actions) != 1 || a.Actions[0].Run.Tool != "cluster-start" {
		t.Fatalf("the start card: %+v", a)
	}
	dana := sessionRequest(t, repman, "alice", "x", false, nil)
	if a, _, _ := repman.assistantProgramAnswer(dana, "alice", "stop the services of c1", cl, nil, false); len(a.Actions) != 0 ||
		!strings.HasPrefix(a.Text, "You may not stop the services of c1") {
		t.Fatalf("no card without the grants: %+v", a)
	}
}

// TestServicesStopREST: a running service the caller may not stop refuses the whole stop (403),
// nothing held.
func TestServicesStopREST(t *testing.T) {
	repman, cl, carl := runManager(t, "db-show proxy-stop")
	cl.Servers[len(cl.Servers)-1].State = "Master"
	req := httptest.NewRequest(http.MethodPost, "/api/clusters/c1/services/actions/stop", nil)
	req.Header.Set("Authorization", carl.Header.Get("Authorization"))
	req = mux.SetURLVars(req, map[string]string{"clusterName": "c1"})
	rec := httptest.NewRecorder()
	repman.handlerMuxServicesStop(rec, req)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "db-stop grant") || cl.ServicesHeld() != nil {
		t.Fatalf("refused, nothing held: %d %s", rec.Code, rec.Body.String())
	}
}

// TestDiagnoseHold: the services stopped on purpose are said first, and their start offered.
func TestDiagnoseHold(t *testing.T) {
	f := assistantFacts{cluster: "c1", hold: &cluster.ServicesHold{By: "carl", At: time.Date(2026, 12, 18, 21, 0, 0, 0, time.UTC), FailoverModeBefore: "automatic"},
		databases: []assistantUnit{db("db1:3306", "Failed", false)}}
	d := assistantDiagnose(f)
	if len(d) == 0 || !strings.HasPrefix(d[0].text, "The services of c1 were stopped on purpose by carl at 2026-12-18 21:00 UTC: its failover is held") {
		t.Fatalf("the stop said first: %+v", d)
	}
	if !assistantStartable(f) || assistantDiagnosisActions(f)[0].Label != assistantStartPageLabel("c1") {
		t.Fatal("its start offered")
	}
}

// TestChildCreateWindow: a request to create a child or a staging cluster is the button of the
// parent's window (the MCP tool cluster-create-child, cluster-create-staging), for the parent it
// names, else the one selected, else each one the user may create it of; never the New cluster form.
func TestChildCreateWindow(t *testing.T) {
	for q, want := range map[string]string{"How do I create a child cluster?": "cluster-create-child",
		"Comment créer un sous-cluster ?": "cluster-create-child", "créer un cluster enfant de c1": "cluster-create-child",
		"create a staging cluster": "cluster-create-staging", "create a new cluster": assistantwire.FlowCreateCluster} {
		if got := assistantActionOf(q); got != want {
			t.Errorf("%q: %q, want %q", q, got, want)
		}
	}
	repman, cl, carl := runManager(t, "db-show cluster-replication")
	a, ok, _ := repman.assistantProgramAnswer(carl, "carl", "How do I create a child cluster?", nil, nil, false)
	if !ok || len(a.Actions) != 1 || a.Actions[0].Kind != assistantwire.ActionFlow || a.Actions[0].Name != "cluster-create-child" ||
		a.Actions[0].Target != "c1" || !strings.HasPrefix(a.Text, "A child cluster of c1 is created from its page") {
		t.Fatalf("the parent's window: %+v", a)
	}
	if a, _, _ := repman.assistantProgramAnswer(carl, "carl", "Comment créer un sous-cluster ?", cl, nil, false); len(a.Actions) != 1 || a.Actions[0].Target != "c1" {
		t.Fatalf("the cluster selected: %+v", a)
	}
	alice := sessionRequest(t, repman, "alice", "x", false, nil)
	if a, _, _ := repman.assistantProgramAnswer(alice, "alice", "create a child cluster of c1", nil, nil, false); len(a.Actions) != 0 ||
		!strings.Contains(a.Text, "with a right") {
		t.Fatalf("without the right: %+v", a)
	}
}
