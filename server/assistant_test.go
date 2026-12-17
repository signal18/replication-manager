// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/cluster/assistantplugin"
	assistantwire "github.com/signal18/replication-manager/cluster/assistantplugin/wire"
	"github.com/signal18/replication-manager/config"
)

// TestAssistantLiveRedacted: the live context of a question names the cluster and the settings the
// question writes, never a secret: a secret setting named in the question is left out entirely
// (not masked: a mask tells a length), whatever its name or value.
func TestAssistantLiveRedacted(t *testing.T) {
	cl := newTestClusterForAPI(t)
	cl.Conf.FailLimit = 3
	cl.Conf.Secrets = config.NewSecrets(map[string]config.Secret{"replication-credential": {Value: "repl:S3cr3tReplPass"}})
	cl.Conf.RplUser = "repl:S3cr3tReplPass"
	cl.Conf.AssistantLLMAPIKey = "sk-should-never-leave"
	live, _ := assistantLive(cl, "What does failover-limit do, and what are replication-credential and assistant-llm-api-key?", true)
	if !strings.HasPrefix(live, "Cluster test-cluster, topology ") {
		t.Fatalf("the cluster line: %q", live)
	}
	if !strings.Contains(live, "Config failover-limit = 3\n") {
		t.Fatalf("a setting the question names, when the user reads the settings: %q", live)
	}
	for _, secret := range []string{"S3cr3tReplPass", "sk-should-never-leave", "replication-credential", "assistant-llm-api-key", config.SecretMask} {
		if strings.Contains(live, secret) {
			t.Fatalf("%q reached the context: %q", secret, live)
		}
	}
	// the user who cannot read the settings gets none of them
	live, _ = assistantLive(cl, "What does failover-limit do?", false)
	if strings.Contains(live, "failover-limit") {
		t.Fatalf("no setting without the settings right: %q", live)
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

// TestAssistantReasonNamesDataSync: a copy of Vigie's data from the -pull repository that fails
// (here its place in the share directory taken by a file; on an instance, a share directory the
// monitor's user cannot write) is said in the reason of GWARN034 and of the status, not only in a
// log line; the next copy that succeeds clears it.
func TestAssistantReasonNamesDataSync(t *testing.T) {
	cl := newTestClusterForAPI(t)
	repman := newTestRepmanWithCluster(t, cl.Name, cl)
	pull := t.TempDir()
	src := filepath.Join(pull, "plugins", "data", assistantwire.DataDirName)
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "assistant-index.db"), []byte("index"), 0o644); err != nil {
		t.Fatal(err)
	}
	repman.Conf.ShareDir = t.TempDir()
	dst := filepath.Join(repman.Conf.ShareDir, "plugins", "data", assistantwire.DataDirName)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, []byte("not a directory"), 0o644); err != nil {
		t.Fatal(err)
	}
	repman.syncPluginDataFromPull(pull)
	reason := repman.assistantReason("the index of Vigie is not delivered or does not match the plugin")
	if !strings.Contains(reason, "(the copy of its data from the -pull repository failed: ") {
		t.Fatalf("the failed copy is not said: %q", reason)
	}
	if got := repman.assistantReason(""); got != "" {
		t.Fatalf("nothing to explain, nothing said: %q", got)
	}
	if err := os.Remove(dst); err != nil {
		t.Fatal(err)
	}
	repman.syncPluginDataFromPull(pull)
	if got := repman.assistantReason("x"); got != "x" {
		t.Fatalf("a copy that succeeds clears it: %q", got)
	}
	if _, err := os.Stat(filepath.Join(dst, "assistant-index.db")); err != nil {
		t.Fatalf("copied: %v", err)
	}
}
