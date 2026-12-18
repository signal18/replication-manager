// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package repmanmcp

import (
	"context"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/config"
)

// TestToolAnnotations: the MCP hints every client sees (tools/list): a read tool is read-only, a
// start, a backup or a setting is not destructive, a stop, a switchover, a removal stays
// destructive (the protocol's default); toolNotDestructive names only registered tools.
func TestToolAnnotations(t *testing.T) {
	s, _ := newTestMCP(true, true)
	for name := range toolNotDestructive {
		if _, ok := toolACLPaths[name]; !ok {
			t.Errorf("toolNotDestructive names %s, which is no tool", name)
		}
	}
	listed := map[string]bool{}
	for _, st := range s.mcp.ListTools() {
		a := st.Tool.Annotations
		listed[st.Tool.Name] = a.DestructiveHint != nil && *a.DestructiveHint
	}
	for name, destructive := range map[string]bool{"database-start": false, "cluster-start": false, "cluster-set-setting": false,
		"database-backup-logical": false, "database-stop": true, "cluster-switchover": true, "cluster-failover": true,
		"proxy-unprovision": true, "app-stop": true, "get-cluster-services": false, "list-clusters": false, "cluster-stop": true} {
		if got, ok := listed[name]; !ok || got != destructive {
			t.Errorf("%s: destructive %v, want %v", name, got, destructive)
		}
	}
	if info, ok := s.Tool("get-cluster-services"); !ok || !info.ReadOnly {
		t.Errorf("a read tool is read-only: %+v", info)
	}
	if info, ok := s.Tool("database-stop"); !ok || !info.Destructive || len(info.Required) != 2 || info.Params["server_name"] == "" {
		t.Errorf("a tool as a caller in process sees it: %+v", info)
	}
}

// TestCallToolAsRunsTheACL: a call in process runs the tool's ACL for the principal, even with the
// MCP's authentication off (that is for the stdio transport, never for the GUI's users), and a
// refusal comes back as the tool's error.
func TestCallToolAsRunsTheACL(t *testing.T) {
	for _, auth := range []bool{true, false} {
		s, f := newTestMCP(auth, true)
		f.clusters["c1"].Conf = &config.Config{WorkingDir: t.TempDir()}
		res, err := s.CallToolAs(context.Background(), &Principal{User: "carl"}, "cluster-start", map[string]any{"cluster_name": "c1"})
		if err != nil || !res.IsError || !strings.Contains(ResultText(res), "forbidden") {
			t.Fatalf("auth %v: refused without the right: %+v %v", auth, res, err)
		}
		f.allowed["carl /api/clusters/c1/services/actions/start"] = true
		res, err = s.CallToolAs(context.Background(), &Principal{User: "carl"}, "cluster-start", map[string]any{"cluster_name": "c1"})
		if err != nil || res.IsError || !strings.Contains(ResultText(res), `"by": "carl"`) {
			t.Fatalf("auth %v: run with the right, by carl: %+v %v", auth, res, err)
		}
		if _, err := s.CallToolAs(context.Background(), &Principal{User: "carl"}, "no-such-tool", nil); err == nil {
			t.Fatal("an unknown tool")
		}
	}
}

// TestToolURL: the REST URL a tool mirrors, for the rights an offer checks.
func TestToolURL(t *testing.T) {
	if url, ok := ToolURL("database-stop", "c1", map[string]string{"server_name": "db2:3306"}); !ok || url != "/api/clusters/c1/servers/db2:3306/actions/stop" {
		t.Errorf("%s %v", url, ok)
	}
	if _, ok := ToolURL("list-clusters", "c1", nil); ok {
		t.Error("a global tool has no cluster URL")
	}
}

// TestSecretArgument: an argument named for a secret is masked whatever its case or spelling.
func TestSecretArgument(t *testing.T) {
	for k, want := range map[string]bool{"password": true, "Password": true, "db_passwd": true, "api_key": true, "apiKey": true,
		"credential": true, "private_key": true, "TOKEN": true, "passphrase": true, "pwd": true, "Authorization": true, "ssh_key": true,
		"cluster_name": false, "setting_name": false, "server_name": false, "setting_value": false} {
		if got := secretArgument(k); got != want {
			t.Errorf("%s: %v, want %v", k, got, want)
		}
	}
	if got := logValue("mysql://repl:s3cret@db1:3306/x\nINFO fake line"); got != `mysql://****@db1:3306/x\nINFO fake line` {
		t.Errorf("a URL's credentials masked, on one line: %q", got)
	}
	if got := logValue("mysql://u:p@s/s@db1:3306"); got != "mysql://****@db1:3306" {
		t.Errorf("a password holding @ and /: %q", got)
	}
	if got := logValue(strings.Repeat("é", 150)); !strings.HasPrefix(got, strings.Repeat("é", 100)+"...") {
		t.Errorf("cut at a character's boundary: %q", got)
	}
	if got := logValue(strings.Repeat("a", 300)); len(got) > 230 || !strings.HasSuffix(got, "...(300 bytes)") {
		t.Errorf("a long value cut: %q", got)
	}
}
