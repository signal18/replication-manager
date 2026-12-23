// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"errors"
	"hash/crc64"
	"strings"
	"testing"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
)

// startTestCluster is a cluster with no orchestrator: every start fails, which the start reports.
func startTestCluster(t *testing.T) *Cluster {
	t.Helper()
	sm := new(state.StateMachine)
	sm.Init()
	dir := t.TempDir()
	return &Cluster{Name: "c1", Conf: &config.Config{WorkingDir: dir, FailMode: "automatic"}, WorkingDir: dir, StateMachine: sm,
		crcTable: crc64.MakeTable(crc64.ISO)}
}

// TestStartServicesPlan: the failed servers are started, the master first, then the others; a
// server that runs, one in maintenance, one the caller may not start are not, each said.
func TestStartServicesPlan(t *testing.T) {
	cl := startTestCluster(t)
	replica := &ServerMonitor{URL: "db2:3306", Id: "2", State: stateFailed}
	master := &ServerMonitor{URL: "db1:3306", Id: "1", State: stateFailed}
	running := &ServerMonitor{URL: "db3:3306", Id: "3", State: stateSlave}
	maint := &ServerMonitor{URL: "db4:3306", Id: "4", State: stateFailed, IsMaintenance: true}
	refused := &ServerMonitor{URL: "db5:3306", Id: "5", State: stateFailed}
	cl.Servers = serverList{replica, master, running, maint, refused}
	cl.master = master
	plan := cl.servicesStartPlan(func(path string) bool { return path != "/servers/5/actions/start" })
	var got []string
	for _, s := range plan {
		got = append(got, s.Name+" "+s.Status)
	}
	want := "db1:3306 pending, db2:3306 pending, db3:3306 running, db4:3306 skipped, db5:3306 skipped"
	if strings.Join(got, ", ") != want {
		t.Fatalf("the order and the statuses:\n got %s\nwant %s", strings.Join(got, ", "), want)
	}
	if !strings.Contains(plan[4].Detail, "db-start grant") || !strings.Contains(plan[3].Detail, "maintenance") || plan[0].Path != "/servers/1/actions/start" {
		t.Fatalf("why each is skipped, and each start's own path: %+v", plan)
	}
	// no master known: the preferred masters first
	cl.master = nil
	cl.Conf.PrefMaster = "db2:3306"
	if plan := cl.servicesStartPlan(nil); plan[0].Name != "db2:3306" {
		t.Fatalf("the preferred master first: %+v", plan)
	}
}

// TestStartServicesRun: a second start is refused while one runs; the start runs in the background,
// each service's start's error reported on that service, and the last start is kept.
func TestStartServicesRun(t *testing.T) {
	cl := startTestCluster(t)
	cl.Servers = serverList{&ServerMonitor{URL: "db1:3306", Id: "1", State: stateFailed}, &ServerMonitor{URL: "db2:3306", Id: "2", State: stateFailed}}
	cl.servicesRun = &ServicesRun{By: "alice", Started: time.Now()} // a start still running
	if running, err := cl.StartServices("carl", nil); !errors.Is(err, ErrServicesBusy) || running.By != "alice" {
		t.Fatalf("a second start while one runs: %+v %v", running, err)
	}
	cl.servicesRun = nil
	plan, err := cl.StartServices("carl", nil)
	if err != nil || plan.By != "carl" || len(plan.Services) != 2 || plan.Services[0].Status != "pending" {
		t.Fatalf("the plan at once: %+v %v", plan, err)
	}
	deadline := time.Now().Add(5 * time.Second)
	var last ServicesRun
	for time.Now().Before(deadline) {
		if last, _ = cl.LastServicesRun(); last.Done() {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !last.Done() || last.By != "carl" {
		t.Fatalf("the start ends and is kept: %+v", last)
	}
	for _, s := range last.Services {
		if s.Status != "failed" || !strings.Contains(s.Detail, "No valid orchestrator") {
			t.Fatalf("each service's own error, on that service: %+v", s)
		}
	}
	// once done, a new start runs
	if _, err := cl.StartServices("bob", nil); err != nil {
		t.Fatalf("a new start once the last is done: %v", err)
	}
}
