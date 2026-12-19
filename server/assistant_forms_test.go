// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/signal18/replication-manager/cluster"
	assistantwire "github.com/signal18/replication-manager/cluster/assistantplugin/wire"
	"github.com/signal18/replication-manager/config"
)

// formsManager is a manager whose cluster c1 holds two app templates, with carl, who may add a
// server or an app and change the cluster's settings.
func formsManager(t *testing.T) (*ReplicationManager, *cluster.Cluster, *http.Request) {
	t.Helper()
	repman, cl := newTokenTestManager(t)
	repman.Conf.TokenTimeout = 1
	repman.initKeys()
	repman.Conf.ShareDir = "../share"
	dir := t.TempDir()
	repman.Conf.WorkingDir, cl.Conf.WorkingDir = dir, dir
	for name, content := range map[string]string{
		"wordpress/wordpress": "app-config-version = 2\napp-db-auto-create = true\napp-port = \"80\"\nprov-app-docker-img = \"wordpress:apache\"\n",
		"valkey/valkey":       "app-config-version = 2\napp-port = \"6379\"\napp-stateful = true\nprov-app-docker-img = \"valkey/valkey:8\"\n",
	} {
		path := filepath.Join(cluster.GlobalTemplatesRoot(dir), name+".toml")
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	carl := cluster.APIUser{User: "carl", Password: "z", Roles: map[string]bool{}}
	cl.SetUserGrants(&carl, "db-show cluster-create-monitor cluster-settings")
	cl.APIUsers["carl"] = carl
	return repman, cl, sessionRequest(t, repman, "carl", "z", false, nil)
}

// replies are the values of an answer's reply buttons.
func replies(a assistantwire.Answer) []string {
	var out []string
	for _, x := range a.Actions {
		if x.Kind == assistantwire.ActionReply {
			out = append(out, x.Target)
		}
	}
	return out
}

// formReply answers the user's form in progress, as the ask handler does.
func formReply(t *testing.T, repman *ReplicationManager, r *http.Request, user, message string, now time.Time) assistantwire.Answer {
	t.Helper()
	f, ok := repman.assistantForms().get(user, now)
	if !ok {
		t.Fatalf("no form in progress for %s", user)
	}
	return repman.assistantFormReply(r, user, f, message, now)
}

// TestAssistantFormCreateApp: "create an app" asks the New server window's questions in app mode,
// from forms.json: the template among the catalogue's (buttons), the host, the port (the template's
// as the default); an answer the window would refuse is asked again with the window's message; the
// last opens the window prefilled.
func TestAssistantFormCreateApp(t *testing.T) {
	repman, cl, carl := formsManager(t)
	now := time.Now()
	a := repman.assistantFormStart(carl, "carl", assistantwire.FlowCreateApp, cl, nil, now)
	if !strings.Contains(a.Text, "Which app? Pick a template of the catalogue.") || !slices.Contains(replies(a), "wordpress/wordpress") ||
		!slices.Contains(replies(a), "cancel") {
		t.Fatalf("the template question with the catalogue as buttons: %+v", a)
	}
	a = formReply(t, repman, carl, "carl", "no-such-template", now)
	if !strings.HasPrefix(a.Text, `Template: "no-such-template" is not in the list: pick one below.`) || strings.Contains(a.Text, "offers") ||
		!slices.Contains(replies(a), "valkey/valkey") || !slices.Contains(replies(a), "cancel") {
		t.Fatalf("a template out of the list is asked again, with the choices as buttons: %+v", a)
	}
	a = formReply(t, repman, carl, "carl", "wordpress/wordpress", now)
	if !strings.Contains(a.Text, "What name (host) for the app?") {
		t.Fatalf("the host next: %s", a.Text)
	}
	a = formReply(t, repman, carl, "carl", "  ", now)
	if !strings.HasPrefix(a.Text, "Host is required") {
		t.Fatalf("an empty host is the window's message, asked again: %s", a.Text)
	}
	a = formReply(t, repman, carl, "carl", "blog", now)
	if !strings.Contains(a.Text, "On which port does it listen?") || !slices.Contains(replies(a), "80") {
		t.Fatalf("the port, the template's as the default: %+v", a)
	}
	a = formReply(t, repman, carl, "carl", "99999", now)
	if !strings.HasPrefix(a.Text, "Port is required (1-65535)") {
		t.Fatalf("a port out of range: %s", a.Text)
	}
	a = formReply(t, repman, carl, "carl", "80", now)
	if len(a.Actions) != 1 || a.Actions[0].Name != assistantwire.FlowCreateApp || a.Actions[0].Target != "c1" || !a.Actions[0].Auto ||
		a.Actions[0].Prefill["template"] != "wordpress/wordpress" || a.Actions[0].Prefill["host"] != "blog" || a.Actions[0].Prefill["port"] != "80" {
		t.Fatalf("the window prefilled: %+v", a)
	}
	if _, ok := repman.assistantForms().get("carl", now); ok {
		t.Fatal("a finished form is forgotten")
	}
}

// TestAssistantFormCancelIdleForget: a form ends on a cancel, after an idle time, on a new
// conversation; a user who may not add an app is told why, with no form.
func TestAssistantFormCancelIdleForget(t *testing.T) {
	repman, cl, carl := formsManager(t)
	now := time.Now()
	repman.assistantFormStart(carl, "carl", assistantwire.FlowAddServer, cl, nil, now)
	if a := formReply(t, repman, carl, "carl", "Annuler", now); a.Text != "Cancelled: nothing was created." {
		t.Fatalf("%s", a.Text)
	}
	if _, ok := repman.assistantForms().get("carl", now); ok {
		t.Fatal("cancelled")
	}
	repman.assistantFormStart(carl, "carl", assistantwire.FlowAddServer, cl, nil, now)
	if _, ok := repman.assistantForms().get("carl", now.Add(assistantFormIdle+time.Second)); ok {
		t.Fatal("an idle form is forgotten")
	}
	repman.assistantFormStart(carl, "carl", assistantwire.FlowAddServer, cl, nil, now)
	repman.assistantForms().forget("carl")
	if _, ok := repman.assistantForms().get("carl", now); ok {
		t.Fatal("a new conversation forgets the form")
	}
	// a Cancel clicked once the questions were dropped is answered by the program, not the model
	if a, ok, _ := repman.assistantProgramAnswer(carl, "carl", "cancel", cl, nil, false); !ok || !strings.HasPrefix(a.Text, "Nothing to cancel") {
		t.Fatalf("%v %q", ok, a.Text)
	}
	alice := sessionRequest(t, repman, "alice", "x", false, nil)
	if a := repman.assistantFormStart(alice, "alice", assistantwire.FlowCreateApp, cl, nil, now); !strings.Contains(a.Text, "You may not add an app to c1") {
		t.Fatalf("alice may not: %s", a.Text)
	}
	if _, ok := repman.assistantForms().get("alice", now); ok {
		t.Fatal("no form for a user who may not")
	}
}

// TestAssistantFormNotAnAnswer: a form's question takes only an answer that fits it (a choice as
// written, by the start of its name or with a typo; a value of its type); a new request (opening a
// cluster, a question, a setting to change) drops the form, said in one line, and is answered; a
// plausible answer the window refuses is asked again with the choices.
func TestAssistantFormNotAnAnswer(t *testing.T) {
	repman, cl, carl := formsManager(t)
	now := time.Now()
	ask := func(q string) (assistantwire.Answer, bool, string) {
		t.Helper()
		return repman.assistantProgramAnswer(carl, "carl", q, cl, nil, false)
	}
	start := func() {
		t.Helper()
		repman.assistantForms().forget("carl")
		repman.assistantFormStart(carl, "carl", assistantwire.FlowCreateApp, cl, nil, now)
	}
	// a template by the start of its name, then by a typo
	for _, answer := range []string{"word", "wordpess", "WordPress", "wordpress/wordpress"} {
		start()
		if a, ok, _ := ask(answer); !ok || !strings.Contains(a.Text, "What name (host) for the app?") {
			t.Fatalf("%q is wordpress/wordpress: %+v", answer, a)
		}
	}
	start()
	if a, _, _ := ask("valkex"); !strings.Contains(a.Text, "What name (host) for the app?") {
		t.Fatalf("a typo of valkey: %s", a.Text)
	}
	// the live failure: "enter dev4" at the template step opened the cluster, never a template
	start()
	a, ok, dropped := ask("enter c1")
	if !ok || dropped != "" || !strings.HasPrefix(a.Text, "Create app abandoned.\nOpening c1.") || len(a.Actions) != 1 ||
		a.Actions[0].Name != assistantwire.FlowOpenCluster || a.Actions[0].Target != "c1" || !a.Actions[0].Auto {
		t.Fatalf("a request to open a cluster drops the form and opens it: %+v", a)
	}
	if _, inForm := repman.assistantForms().get("carl", now); inForm {
		t.Fatal("the form is dropped")
	}
	// a question for the model: dropped, the line goes with the model's answer
	start()
	if _, ok, dropped := ask("what is wordpress?"); ok || dropped != "Create app abandoned." {
		t.Fatalf("a question drops the form for the model: %v %q", ok, dropped)
	}
	// a setting to change: dropped, then its card
	start()
	if a, _, _ := ask("set failover-limit to 3"); !strings.HasPrefix(a.Text, "Create app abandoned.\nChange failover-limit on c1") ||
		len(a.Actions) != 1 || a.Actions[0].Kind != assistantwire.ActionSetting {
		t.Fatalf("a setting to change drops the form: %+v", a)
	}
	// plausible answers that do not pass: asked again, the form kept
	start()
	ask("wordpress")
	if a, _, _ := ask("my blog"); !strings.HasPrefix(a.Text, "Host: one word, without spaces.") || !slices.Contains(replies(a), "cancel") {
		t.Fatalf("a host of two words: %+v", a)
	}
	ask("blog")
	if a, _, _ := ask("abc"); !strings.HasPrefix(a.Text, "Port is required (1-65535)") || !slices.Contains(replies(a), "80") {
		t.Fatalf("a port that is not a number: %+v", a)
	}
	if _, inForm := repman.assistantForms().get("carl", now); !inForm {
		t.Fatal("an answer asked again keeps the form")
	}
	// every question offers Cancel
	start()
	if a, _, _ := ask("no-such-template"); !slices.Contains(replies(a), "cancel") {
		t.Fatalf("Cancel at every step: %+v", a)
	}
}

// TestAssistantFormConcurrent: two messages of one user at once (a double click, two tabs) each
// work on their own copy of the form: no data race (go test -race), and the form stays whole.
func TestAssistantFormConcurrent(t *testing.T) {
	repman, cl, carl := formsManager(t)
	now := time.Now()
	repman.assistantFormStart(carl, "carl", assistantwire.FlowCreateApp, cl, nil, now)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			answer := []string{"wordpress", "valkey", "no-such-template", "blog"}[i%4]
			repman.assistantProgramAnswer(carl, "carl", answer, cl, nil, false)
		}(i)
	}
	wg.Wait()
	if f, ok := repman.assistantForms().get("carl", now); ok && (f.form != "new-app" || f.values == nil) {
		t.Fatalf("the form stays whole: %+v", f)
	}
}

// TestAssistantMatchChoice: as written, its last part, a unique start, a typo; several: which.
func TestAssistantMatchChoice(t *testing.T) {
	list := []assistantChoice{{Name: "postgres/postgres", Value: "postgres/postgres"}, {Name: "postgres/postgres-peer", Value: "postgres/postgres-peer"},
		{Name: "MariaDB", Value: "mariadb"}, {Name: "dummy", Value: "dummy"}, {Name: "shared/dummy", Value: "shared/dummy"},
		{Name: "wordpress/wordpress", Value: "wordpress/wordpress"}}
	for answer, want := range map[string]string{"postgres": "postgres/postgres", "postgres-peer": "postgres/postgres-peer",
		"maria": "mariadb", "MariaDB": "mariadb", "mariadv": "mariadb", "dummy": "dummy", "shared/dummy": "shared/dummy",
		"wordpes": "wordpress/wordpress", "wrodpress": "wordpress/wordpress"} {
		if got, several := assistantMatchChoice(answer, list); got.Value != want || several != nil {
			t.Errorf("%q: got %q %v, want %q", answer, got.Value, several, want)
		}
	}
	if got, several := assistantMatchChoice("postgres/p", list); got.Value != "" || len(several) != 2 {
		t.Errorf("a start of two: which one: %v %v", got, several)
	}
	if got, several := assistantMatchChoice("enter dev4", list); got.Value != "" || several != nil {
		t.Errorf("nothing: %v %v", got, several)
	}
}

// TestAssistantSettingCard: a setting change is resolved and checked by the program: a valid
// change is a card (current and new value, the help line, for Apply and Undo), an unreadable value
// is said and asked again, an immutable key is refused with the existing message, a user without
// the right is told, several settings matching are asked with buttons, an instance setting needs
// the local admin.
func TestAssistantSettingCard(t *testing.T) {
	repman, cl, carl := formsManager(t)
	keyText, value, ok := assistantSettingRequestOf("set failover-limit to 3")
	if !ok || keyText != "failover-limit" || value != "3" {
		t.Fatalf("%q %q %v", keyText, value, ok)
	}
	a := repman.assistantSettingAnswer(carl, cl, keyText, value)
	if len(a.Actions) != 1 || a.Actions[0].Kind != assistantwire.ActionSetting {
		t.Fatalf("a card: %+v", a)
	}
	if c := a.Actions[0].Setting; c.Key != "failover-limit" || c.Scope != "cluster" || c.Cluster != "c1" || c.Current != "0" || c.New != "3" || c.Help == "" ||
		c.Tool != "cluster-set-setting" || c.ApplyValue != "3" || c.UndoValue != "0" {
		t.Fatalf("the card's change (the current value is what Undo sets back), through the MCP tool: %+v", c)
	}
	if a := repman.assistantSettingAnswer(carl, cl, "failover-limit", "abc"); !strings.Contains(a.Text, `failover-limit is a whole number: "abc" is not.`) || len(a.Actions) != 0 {
		t.Fatalf("a value that does not read: %+v", a)
	}
	cl.Conf.ImmuableFlagMap = map[string]interface{}{"failover-limit": 5}
	if a := repman.assistantSettingAnswer(carl, cl, "failover-limit", "3"); !strings.Contains(a.Text, errImmutableGlobalSetting.Error()) {
		t.Fatalf("an immutable key: %s", a.Text)
	}
	cl.Conf.ImmuableFlagMap = nil
	alice := sessionRequest(t, repman, "alice", "x", false, nil)
	if a := repman.assistantSettingAnswer(alice, cl, "failover-limit", "3"); !strings.Contains(a.Text, "You may not change failover-limit on c1") {
		t.Fatalf("without the right: %s", a.Text)
	}
	keyText, value, ok = assistantSettingRequestOf("passe la rétention à 7 jours")
	if !ok || keyText != "retention" || value != "7 jours" {
		t.Fatalf("%q %q %v", keyText, value, ok)
	}
	a = repman.assistantSettingAnswer(carl, cl, keyText, value)
	if r := replies(a); len(r) < 2 || !slices.Contains(r, "set backup-keep-daily to 7 jours on c1") {
		t.Fatalf("several settings: buttons: %+v", a)
	}
	if a := repman.assistantSettingAnswer(carl, cl, "backup-keep-daily", "7 jours"); len(a.Actions) != 1 || a.Actions[0].Setting.New != "7" {
		t.Fatalf("a French value: %+v", a)
	}
	keyText, value, ok = assistantSettingRequestOf("active le backup restic")
	if !ok || keyText != "backup restic" || value != "true" {
		t.Fatalf("%q %q %v", keyText, value, ok)
	}
	if a := repman.assistantSettingAnswer(carl, cl, keyText, value); len(a.Actions) != 1 || a.Actions[0].Setting.Key != "backup-restic" ||
		a.Actions[0].Setting.ApplyValue != "on" || a.Actions[0].Setting.UndoValue != "off" {
		t.Fatalf("a switch named by its words, set on and back off: %+v", a.Actions)
	}
	// verbose, the root command's flag and a cluster switch: never a key that ends with its word
	if a := repman.assistantSettingAnswer(carl, cl, "verbose", "true"); len(a.Actions) != 1 || a.Actions[0].Setting.Key != "verbose" ||
		a.Actions[0].Setting.ApplyValue != "on" {
		t.Fatalf("enable verbose: %+v %s", a.Actions, a.Text)
	}
	if a := repman.assistantSettingAnswer(carl, cl, "api-token-timeout", "24"); !strings.Contains(a.Text, "Only the local admin account changes global settings") {
		t.Fatalf("an instance setting: %s", a.Text)
	}
	// a key the cluster's orchestrator block sets: the settings API's refusal, and where to change it
	cl.Conf.SetOrchestratorBlocks(map[string]*config.OrchestratorConfig{"infra1": {Name: "infra1", Type: config.ConstOrchestratorOpenSVC}})
	if err := cl.Conf.ResolveOrchestrator("infra1"); err != nil {
		t.Fatal(err)
	}
	if a := repman.assistantSettingAnswer(carl, cl, "opensvc-host", "collector.example:443"); !strings.Contains(a.Text, "opensvc-host is set by orchestrator infra1") ||
		!strings.Contains(a.Text, "Setup → Orchestrators") || len(a.Actions) != 0 {
		t.Fatalf("an orchestrator's key: %+v", a)
	}
	// the cluster a request names at its end is the target, never a word of the setting or the value
	visible := []*cluster.Cluster{cl, {Name: "dev4-tpcc"}}
	if named, rest := assistantTrailingCluster("backup restic sur c1", visible); named != cl || rest != "backup restic" {
		t.Fatalf("%v %q", named, rest)
	}
	if named, rest := assistantTrailingCluster("3 on dev4-tpcx", visible); named == nil || named.Name != "dev4-tpcc" || rest != "3" {
		t.Fatalf("a cluster named with a typo: %v %q", named, rest)
	}
	if named, rest := assistantTrailingCluster("7 jours", visible); named != nil || rest != "7 jours" {
		t.Fatalf("no cluster named: %v %q", named, rest)
	}
	for _, q := range []string{"create an app in c1", "add a server to c1", "create a cluster"} {
		if _, _, ok := assistantSettingRequestOf(q); ok {
			t.Errorf("%q is a request to create, never a setting to change", q)
		}
	}
	if _, _, ok := assistantSettingRequestOf("What does failover-limit do?"); ok {
		t.Fatal("a question about a setting is not a change")
	}
}

// TestAssistantToolActions: the MCP tools that change something, as pages to open, only those the
// user's rights allow on the cluster.
func TestAssistantToolActions(t *testing.T) {
	repman, cl, carl := formsManager(t)
	// a creation with its own window: the flow that opens it; any other tool: a card to launch, the
	// cluster prefilled, destructive as the tool says
	names := func(acts []assistantwire.Action) []string {
		var out []string
		for _, a := range acts {
			window := assistantToolWindows[a.Name]
			if a.Target != "c1" || window && a.Kind != assistantwire.ActionFlow ||
				!window && (a.Kind != assistantwire.ActionRun || a.Run == nil || a.Run.Arguments["cluster_name"] != "c1") {
				t.Fatalf("a window or a card on the cluster: %+v", a)
			}
			out = append(out, a.Name)
		}
		return out
	}
	got := names(repman.assistantToolActions(carl, cl))
	if !slices.Contains(got, "app-add") || slices.Contains(got, "cluster-switchover") || slices.Contains(got, "get-cluster-health") {
		t.Fatalf("carl: add an app, never a switchover nor a read: %v", got)
	}
	alice := sessionRequest(t, repman, "alice", "x", false, nil)
	acts := repman.assistantToolActions(alice, cl)
	if got := names(acts); !slices.Contains(got, "cluster-switchover") || slices.Contains(got, "app-add") {
		t.Fatalf("alice holds cluster-switchover: %v", got)
	}
	for _, a := range acts {
		if a.Name == "cluster-switchover" && (!a.Run.Destructive || a.Run.Confirm != "c1") {
			t.Fatalf("a switchover is destructive, the cluster's name to type: %+v", a.Run)
		}
	}
}

// TestAssistantNewConversation: the new conversation needs a session.
func TestAssistantNewConversation(t *testing.T) {
	repman, _, _ := formsManager(t)
	rec := httptest.NewRecorder()
	repman.handlerMuxAssistantUserForget(rec, httptest.NewRequest(http.MethodPost, "/api/assistant/actions/new-conversation", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("%d", rec.Code)
	}
}
