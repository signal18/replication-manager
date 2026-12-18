// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/signal18/replication-manager/cluster/assistantplugin"
	assistantwire "github.com/signal18/replication-manager/cluster/assistantplugin/wire"
	"github.com/signal18/replication-manager/config"
)

// TestAssistantLiveRedacted: the live context of a question holds the topology and the settings the
// question writes, never a secret: a secret setting named in the question is left out entirely
// (not masked: a mask tells a length), whatever its name or value.
func TestAssistantLiveRedacted(t *testing.T) {
	cl := newTestClusterForAPI(t)
	cl.Conf.FailLimit = 3
	cl.Conf.Secrets = config.NewSecrets(map[string]config.Secret{"replication-credential": {Value: "repl:S3cr3tReplPass"}})
	cl.Conf.RplUser = "repl:S3cr3tReplPass"
	cl.Conf.AssistantLLMAPIKey = "sk-should-never-leave"
	live, _ := assistantLive(cl, "What does failover-limit do, and what are replication-credential and assistant-llm-api-key?", true)
	if live == nil || live.Topology != cl.GetTopology() {
		t.Fatalf("the topology: %+v", live)
	}
	if len(live.Settings) != 1 || live.Settings[0] != (assistantwire.Setting{Name: "failover-limit", Value: "3"}) {
		t.Fatalf("a setting the question names, when the user reads the settings: %+v", live.Settings)
	}
	b, _ := json.Marshal(live)
	for _, secret := range []string{"S3cr3tReplPass", "sk-should-never-leave", "replication-credential", "assistant-llm-api-key", config.SecretMask} {
		if strings.Contains(string(b), secret) {
			t.Fatalf("%q reached the context: %s", secret, b)
		}
	}
	// the user who cannot read the settings gets none of them
	live, _ = assistantLive(cl, "What does failover-limit do?", false)
	if len(live.Settings) != 0 {
		t.Fatalf("no setting without the settings right: %+v", live.Settings)
	}
}

// TestAssistantCut: an error message of the live context is bounded, valid UTF-8.
func TestAssistantCut(t *testing.T) {
	long := strings.Repeat("é", assistantMaxError)
	c := assistantCut(long)
	if len(c) > assistantMaxError+4 || !utf8.ValidString(c) || !strings.HasSuffix(c, " ...") {
		t.Fatalf("%d bytes, valid %v", len(c), utf8.ValidString(c))
	}
	if assistantCut("short") != "short" {
		t.Fatal("a short message is kept")
	}
}

// TestAssistantStatusNotInstalled: an instance without Vigie's plugin (a free one) shows nothing:
// not installed, no state.
func TestAssistantStatusNotInstalled(t *testing.T) {
	cl := newTestClusterForAPI(t)
	repman := newTestRepmanWithCluster(t, cl.Name, cl)
	repman.Conf.WorkingDir = t.TempDir()
	repman.Conf.ShareDir = t.TempDir()
	repman.Conf.AssistantEnabled = true
	defer repman.assistant().Close()
	st := repman.assistant().Status()
	if st.Installed || st.Available {
		t.Fatalf("%+v", st)
	}
	if err := repman.assistant().CannotAnswer(); err != nil {
		t.Fatalf("no state on an instance without the plugin: %v", err)
	}
	rec := httptest.NewRecorder()
	repman.handlerMuxAssistantStatus(rec, httptest.NewRequest(http.MethodGet, "/api/assistant/status", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"installed":false`) {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "apiKey") {
		t.Fatal("the status never carries the key")
	}
}

// TestAssistantAskRefusedWithoutACL: no valid ACL (no login here), the ask is refused before
// anything is queued.
func TestAssistantAskRefusedWithoutACL(t *testing.T) {
	cl := newTestClusterForAPI(t)
	repman := newTestRepmanWithCluster(t, cl.Name, cl)
	defer repman.assistant().Close()
	req := httptest.NewRequest(http.MethodPost, "/api/clusters/"+cl.Name+"/assistant/actions/ask", strings.NewReader(`{"question":"x"}`))
	req = setMuxVars(req, map[string]string{"clusterName": cl.Name})
	rec := httptest.NewRecorder()
	repman.handlerMuxAssistantAsk(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("want 403, got %d", rec.Code)
	}
	if st := repman.assistant().Status(); st.QueueLength != 0 || st.Busy {
		t.Fatalf("nothing queued: %+v", st)
	}
	_ = assistantplugin.QueueSize
}

// TestAssistantPages: the GUI pages an answer may open, as the GUI shows them to the user.
func TestAssistantPages(t *testing.T) {
	cases := []struct {
		settings, backups bool
		user              string
		want              []string
	}{
		{true, true, "alice", []string{assistantwire.PageSetup, assistantwire.PageConfigs, assistantwire.PageMaintenance}},
		{true, false, "alice", []string{assistantwire.PageSetup, assistantwire.PageConfigs}},
		{false, true, "alice", nil},
		{true, true, "admin", []string{assistantwire.PageSetup, assistantwire.PageConfigs, assistantwire.PageMaintenance, assistantwire.PageGlobalSetup}},
	}
	for _, c := range cases {
		if got := assistantPages(c.settings, c.backups, c.user); !slices.Equal(got, c.want) {
			t.Errorf("%+v: %v", c, got)
		}
	}
}
