// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package onpremise

import (
	"fmt"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/cluster/hostsession"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/orchestrators"
)

// fakeHost is a cluster as the backend sees it, without the cluster package: the backend is
// tested on its own.
type fakeHost struct {
	ssh   hostsession.Config
	dbs   []orchestrators.Database
	tags  map[string]bool
	lines []string
}

func (h *fakeHost) Log(level string, format string, args ...interface{}) {
	h.lines = append(h.lines, level+" "+fmt.Sprintf(format, args...))
}
func (h *fakeHost) SSH() hostsession.Config             { return h.ssh }
func (h *fakeHost) Databases() []orchestrators.Database { return h.dbs }
func (h *fakeHost) HaveDBTag(tag string) bool           { return h.tags[tag] }
func (h *fakeHost) StartDatabaseScript() string         { return "/nonexistent/start" }
func (h *fakeHost) UpgradeDatabaseScript() string       { return "/nonexistent/upgrade" }
func (h *fakeHost) BootstrapCommand(path string) string { return "bootstrap " + path }
func (h *fakeHost) RedactGuestOutput(_ orchestrators.Database, out string) string {
	return out
}

type fakeDB struct{ name, host string }

func (d fakeDB) GetName() string           { return d.name }
func (d fakeDB) GetHost() string           { return d.host }
func (d fakeDB) GetURL() string            { return d.host + ":3306" }
func (d fakeDB) GetSshEnv() string         { return "" }
func (d fakeDB) SetWaitStartCookie() error { return nil }
func (d fakeDB) Shutdown() error           { return nil }
func (d fakeDB) PrepareScriptUpgrade()     {}

// The identity of the backend and its terminal login, from the host's SSH settings.
func TestBackendIdentityAndTerminal(t *testing.T) {
	h := &fakeHost{ssh: hostsession.Config{User: "deploy", Password: "pw", KeyPath: "/k", Port: 2222}}
	b := New(h, "onprem1")
	if b.Name() != "onprem1" || b.Type() != config.ConstOrchestratorOnPremise {
		t.Fatalf("identity: %s %s", b.Name(), b.Type())
	}
	if tr := b.Traits(); !tr.HostBySSH || !tr.UpgradesByScript || !tr.AlwaysProvisioned || tr.IsContainer || tr.HasHost {
		t.Fatalf("traits: %+v", tr)
	}
	cmd := b.TerminalCommand(orchestrators.TerminalRequest{Host: "db1"})
	if cmd != (orchestrators.TerminalCommand{Host: "db1", Port: "2222", Username: "deploy", Password: "pw", Key: "/k"}) {
		t.Fatalf("terminal: %+v", cmd)
	}
}

// With onpremise-ssh off, every host is named in the error and a slot without a server is
// skipped; a nil server cannot be provisioned or started.
func TestBackendWithoutSSH(t *testing.T) {
	h := &fakeHost{dbs: []orchestrators.Database{fakeDB{"db1", "h1"}, nil, fakeDB{"db3", "h3"}}}
	b := New(h, "onpremise")
	agents, err := b.Nodes()
	if err == nil || len(agents) != 0 || !strings.Contains(err.Error(), "h1:3306") || !strings.Contains(err.Error(), "h3:3306") ||
		!strings.Contains(err.Error(), "could not read 2 host(s)") {
		t.Fatalf("nodes: %v %v", agents, err)
	}
	if err := b.ProvisionDatabase(nil); err == nil || !strings.Contains(err.Error(), "no server instance") {
		t.Fatalf("provision of nil: %v", err)
	}
	if err := b.ProvisionDatabase(fakeDB{"db1", "h1"}); err == nil || !strings.Contains(err.Error(), "onpremise-ssh disable") {
		t.Fatalf("provision without ssh: %v", err)
	}
	if len(h.lines) == 0 || !strings.HasPrefix(h.lines[len(h.lines)-1], config.LvlErr+" OnPremise provision database failed to connect") {
		t.Fatalf("the failure is logged: %v", h.lines)
	}
}
