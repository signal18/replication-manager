// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"testing"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/misc"
	"github.com/signal18/replication-manager/utils/state"
)

// newIdentityTestCluster is a cluster on an orchestrator network (prov-net-cni) whose apps
// are declared in its config, as AddSeededApp leaves them.
func newIdentityTestCluster(t *testing.T, hosts ...[2]string) *Cluster {
	t.Helper()
	cl := newTestClusterForAddApp(t, "dev3")
	cl.Conf.ProvNetCNI = true
	cl.Conf.ProvOrchestratorCluster = "cloud18"
	for _, h := range hosts {
		cl.Conf.Apps = append(cl.Conf.Apps, &config.AppConfig{AppHost: h[0], AppPort: h[1], Deployment: config.NewDeploymentConfig()})
	}
	return cl
}

// An app declared by address is monitored at that address: the orchestrator's domain
// qualifies names only (10.60.63.246.dev3.svc.cloud18 resolved nowhere).
func TestAppDeclaredByIPIsNeverQualified(t *testing.T) {
	for host, want := range map[string]string{
		"10.60.63.246": "10.60.63.246",
		"[fd00::12]":   "[fd00::12]",
		"cache":        "cache.dev3.svc.cloud18",
	} {
		cl := newIdentityTestCluster(t, [2]string{host, "6379"})
		app := NewApp(0, cl, host+":6379")
		if app.GetHost() != want {
			t.Errorf("app %s: monitored at %q, want %q", host, app.GetHost(), want)
		}
		if app.GetName() != host {
			t.Errorf("app %s: name %q, want the host as declared", host, app.GetName())
		}
	}
	for _, s := range []string{"10.0.0.1", "[fd00::1]", "fd00::1", "::1"} {
		if !misc.IsIPLiteral(s) {
			t.Errorf("%q is an address", s)
		}
	}
	for _, s := range []string{"", "db1", "db1.dev3.svc.cloud18", "10.0.0.1.example", "[]"} {
		if misc.IsIPLiteral(s) {
			t.Errorf("%q is not an address", s)
		}
	}
}

// Two apps on one host and two ports are two apps: two ids, each found by its port.
func TestAppIdIncludesPort(t *testing.T) {
	cl := newIdentityTestCluster(t, [2]string{"10.60.63.246", "6379"}, [2]string{"10.60.63.246", "11211"})
	if err := cl.newAppList(); err != nil {
		t.Fatal(err)
	}
	if len(cl.Apps) != 2 {
		t.Fatalf("%d apps, want 2", len(cl.Apps))
	}
	a, b := cl.Apps[0], cl.Apps[1]
	if a.Id == b.Id {
		t.Fatalf("two apps on one host share id %s", a.Id)
	}
	if got := cl.GetAppFromName(b.Id); got != b {
		t.Fatalf("the id of the app on 11211 finds %v", got)
	}
	// the id is stable: a rebuild gives each app the same id again
	ids := map[string]string{a.Port: a.Id, b.Port: b.Id}
	if err := cl.newAppList(); err != nil {
		t.Fatal(err)
	}
	for _, app := range cl.Apps {
		if ids[app.Port] != app.Id {
			t.Fatalf("app on %s: id %s after a rebuild, was %s", app.Port, app.Id, ids[app.Port])
		}
	}
}

// An app is found, and dropped, by the host as typed or as monitored.
func TestAppFoundByDeclaredOrQualifiedHost(t *testing.T) {
	cl := newIdentityTestCluster(t, [2]string{"cache", "6379"}, [2]string{"cache", "11211"})
	if err := cl.newAppList(); err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{"cache", "cache.dev3.svc.cloud18"} {
		app, i := cl.GetAppByHostPort(host, "11211")
		if app == nil || i < 0 || app.GetPort() != "11211" {
			t.Fatalf("host %q port 11211: found %v at %d", host, app, i)
		}
	}
	if app, _ := cl.GetAppByHostPort("cache", "9999"); app != nil {
		t.Fatalf("a port the host does not serve found %s", app.Id)
	}
	cl.StateMachine = new(state.StateMachine)
	cl.StateMachine.Init()
	if err := cl.RemoveAppMonitor("cache", "11211"); err != nil {
		t.Fatalf("drop by the host as typed: %v", err)
	}
	if len(cl.Apps) != 1 || cl.Apps[0].GetPort() != "6379" {
		t.Fatalf("after the drop: %d apps, want the one on 6379", len(cl.Apps))
	}
	if len(cl.Conf.Apps) != 1 || cl.Conf.Apps[0].AppPort != "6379" {
		t.Fatalf("the dropped app is still in the config: %d entries", len(cl.Conf.Apps))
	}
}
