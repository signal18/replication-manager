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
	if code, res, raw := runAs(t, repman, carl, AssistantRunRequest{Tool: "get-cluster-start", Arguments: map[string]string{"cluster_name": "c1"}}); code != http.StatusOK ||
		!res.OK || !strings.Contains(res.Text, `"db1:3306"`) {
		t.Fatalf("the start followed: %d %s", code, raw)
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
}

// TestAssistantRunNoRight: a user without the tool's right gets its refusal, nothing runs.
func TestAssistantRunNoRight(t *testing.T) {
	repman, cl, carl := runManager(t, "db-show")
	code, res, raw := runAs(t, repman, carl, AssistantRunRequest{Tool: "cluster-start", Arguments: map[string]string{"cluster_name": "c1"}})
	if code != http.StatusOK || res.OK || !strings.Contains(res.Text, "forbidden") {
		t.Fatalf("refused by the tool's ACL: %d %s", code, raw)
	}
	if _, ran := cl.LastServicesStart(); ran {
		t.Fatal("nothing ran")
	}
	if code, _, _ := runAs(t, repman, carl, AssistantRunRequest{Tool: "no-such-tool"}); code != http.StatusNotFound {
		t.Fatalf("an unknown tool: %d", code)
	}
}

// TestAssistantRunCards: the card of a tool for a user who may run it (cluster-start, followed by
// get-cluster-start), none for one who may not; a card missing arguments asks them in the chat, and
// the last answer gives the card to run, destructive with its target's name to type.
func TestAssistantRunCards(t *testing.T) {
	repman, cl, carl := runManager(t, "db-show db-start db-stop")
	card := repman.assistantRunAction(carl, cl, "cluster-start", map[string]string{"cluster_name": "c1"}, "Start the services of c1")
	if card == nil || card.Kind != assistantwire.ActionRun || card.Run.Follow != "get-cluster-start" || card.Run.Destructive || len(card.Run.Missing) != 0 {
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
