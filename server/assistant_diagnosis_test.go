// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/signal18/replication-manager/cluster"
	assistantwire "github.com/signal18/replication-manager/plugins/assistant/wire"
	"github.com/signal18/replication-manager/utils/dbhelper"
)

// db is a database server of the fixtures: its monitor state, and the instances its orchestrator
// observes (observed false: the orchestrator does not tell).
func db(name, state string, observed bool, instances ...cluster.ServiceInstance) assistantUnit {
	down := state == "Failed" || state == "Suspect" || state == "ErrorAuth"
	return assistantUnit{name: name, state: state, down: down, service: "dev3/svc/" + strings.Split(name, ":")[0], observed: observed,
		instances: instances, replica: state == "Slave" || state == "SlaveLate" || state == "SlaveErr"}
}

// TestAssistantDiagnose: the rules on fixtures: every service stopped, every service up, absent,
// not observed, the orchestrator down, a failed master with replicas, a frozen service.
func TestAssistantDiagnose(t *testing.T) {
	stopped := cluster.ServiceInstance{Node: "n1", Avail: "down", Stopped: true, Provisioned: "true"}
	up := cluster.ServiceInstance{Node: "n1", Avail: "up", Provisioned: "true"}
	first := func(f assistantFacts) string {
		t.Helper()
		d := assistantDiagnose(f)
		if len(d) == 0 {
			t.Fatalf("no diagnosis for %+v", f)
		}
		return d[0].text
	}

	// the live case: every service of the cluster stopped on the orchestrator
	f := assistantFacts{cluster: "dev3", orchestrator: "infra1 (opensvc)", master: "db1:3306", databases: []assistantUnit{
		db("db1:3306", "Failed", true, stopped), db("db2:3306", "Failed", true, stopped), db("db3:3306", "Failed", true, stopped)}}
	got := first(f)
	if !strings.HasPrefix(got, "Every database server of dev3 is down because its service is stopped on purpose on the orchestrator: not a database crash.") ||
		!strings.Contains(got, "db1:3306 Failed, service dev3/svc/db1 on n1 down (stopped on purpose)") {
		t.Errorf("every service stopped: %s", got)
	}
	if acts := assistantDiagnosisActions(f); len(acts) != 1 || acts[0].Name != assistantwire.FlowOpenCluster || acts[0].Target != "dev3" ||
		acts[0].Label != "Start the services of dev3 from its page" || acts[0].Auto {
		t.Errorf("the start of the services, suggested: %+v", acts)
	}

	// every service up, the databases down: network or credentials, with the connection error
	f.databases = []assistantUnit{db("db1:3306", "Failed", true, up), db("db2:3306", "Failed", true, up)}
	f.connErrors = map[string]string{"db1:3306": "Server db1:3306 connection failed: Access denied for user"}
	got = first(f)
	if !strings.Contains(got, "while its service runs on the orchestrator") || !strings.Contains(got, "a network or a credential problem") ||
		!strings.Contains(got, "The monitor's last connection error: Server db1:3306 connection failed: Access denied for user") {
		t.Errorf("every service up: %s", got)
	}
	if acts := assistantDiagnosisActions(f); len(acts) != 0 {
		t.Errorf("nothing to start: %+v", acts)
	}

	// no instance at all: absent from the orchestrator, the proxy's too
	f.databases = []assistantUnit{db("db1:3306", "Failed", true), db("db2:3306", "Failed", true)}
	f.proxies = []assistantUnit{{name: "proxysql1:6032", state: "Failed", down: true, service: "dev3/svc/proxysql1", observed: true}}
	d := assistantDiagnose(f)
	if len(d) != 2 || !strings.Contains(d[0].text, "absent from the orchestrator (not provisioned, or removed)") ||
		d[1].text != "proxysql1:6032 is Failed because its service is absent from the orchestrator: service dev3/svc/proxysql1: no instance on the orchestrator." {
		t.Errorf("absent: %+v", d)
	}
	f.proxies = nil

	// an orchestrator that does not tell: the monitor's view only, said
	f.databases = []assistantUnit{db("db1:3306", "Failed", false), db("db2:3306", "Failed", false)}
	if got = first(f); !strings.Contains(got, "The orchestrator does not tell the state of their services.") {
		t.Errorf("not observed: %s", got)
	}

	// the orchestrator does not answer: said first
	f.orchErr = errors.New("dial tcp: connection refused")
	if got = first(f); !strings.HasPrefix(got, "The orchestrator infra1 (opensvc) does not answer (dial tcp: connection refused)") {
		t.Errorf("orchestrator down: %s", got)
	}
	f.orchErr = nil

	// a failed master, its replicas up: failover territory, as the settings say
	f.databases = []assistantUnit{db("db1:3306", "Failed", true, up), db("db2:3306", "Slave", true, up), db("db3:3306", "Slave", true, up)}
	f.manual, f.failLimit, f.failCount = true, 3, 1
	if got = first(f); !strings.Contains(got, "The master db1:3306 is Failed while 2 replicas run: failover territory.") ||
		!strings.Contains(got, "manual: repman waits for an operator to fail over; 1 failovers done of failover-limit 3") {
		t.Errorf("failover territory: %s", got)
	}

	// a frozen service: said, and its thaw suggested
	frozen := cluster.ServiceInstance{Node: "n2", Avail: "up", Frozen: true}
	f.databases = []assistantUnit{db("db1:3306", "Master", true, up), db("db2:3306", "Slave", true, frozen)}
	d = assistantDiagnose(f)
	if len(d) != 1 || !strings.Contains(d[0].text, "db2:3306: its service is frozen on n2") {
		t.Errorf("frozen: %+v", d)
	}
	if acts := assistantDiagnosisActions(f); len(acts) != 1 || acts[0].Label != "Thaw the frozen services of dev3 from its page" {
		t.Errorf("the thaw, suggested: %+v", acts)
	}
}

// hangingOrch is an orchestrator whose reads wait until released: an orchestrator call that hangs.
type hangingOrch struct {
	cluster.Orchestrator
	release chan struct{}
}

func (h hangingOrch) Name() string { return "slow" }
func (h hangingOrch) Type() string { return "opensvc" }
func (h hangingOrch) Check() error { <-h.release; return nil }
func (h hangingOrch) Instances(cluster.ServiceDescription) ([]cluster.ServiceInstance, error) {
	<-h.release
	return nil, nil
}

// TestAssistantObserveBounded: reads not back in time are said, never waited for; while they hang,
// the next question starts none (at most one round of goroutines per cluster, F4); once they
// return, the next question reads again.
func TestAssistantObserveBounded(t *testing.T) {
	saved := assistantServiceReadTimeout
	assistantServiceReadTimeout = 50 * time.Millisecond
	defer func() { assistantServiceReadTimeout = saved }()
	orch := hangingOrch{release: make(chan struct{})}
	facts := func() assistantFacts {
		return assistantFacts{cluster: "slow-cluster", databases: []assistantUnit{{name: "db1:3306", state: "Failed", down: true, service: "s/svc/db1"}}}
	}
	f := facts()
	assistantObserve(orch, &f)
	if f.databases[0].readErr == nil || !strings.Contains(f.databases[0].readErr.Error(), "no answer within") || f.orchErr == nil {
		t.Fatalf("not back in time: %+v %v", f.databases[0], f.orchErr)
	}
	c, _ := assistantObserving.Load("slow-cluster")
	inFlight := c.(*atomic.Int32)
	f = facts()
	assistantObserve(orch, &f)
	if f.orchErr == nil || !strings.Contains(f.orchErr.Error(), "has not returned yet") || inFlight.Load() != 2 {
		t.Fatalf("while the previous round hangs, none started: %v (%d reads in flight, the first round's 2)", f.orchErr, inFlight.Load())
	}
	close(orch.release)
	deadline := time.Now().Add(5 * time.Second)
	for {
		f = facts()
		assistantObserve(orch, &f)
		if f.orchErr == nil || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if f.orchErr != nil || !f.databases[0].observed {
		t.Fatalf("once returned, read again: %v %+v", f.orchErr, f.databases[0])
	}
}

// TestAssistantStateDiagnosisText: the state answer starts with the diagnosis, then the facts,
// each server with what the orchestrator observes of its service.
func TestAssistantStateDiagnosisText(t *testing.T) {
	_, cl, _ := formsManager(t)
	cl.Servers = append(cl.Servers, &cluster.ServerMonitor{URL: "db1:3306", State: "Failed"})
	stopped := cluster.ServiceInstance{Node: "n1", Avail: "down", Stopped: true}
	f := assistantFacts{cluster: "c1", databases: []assistantUnit{db("db1:3306", "Failed", true, stopped)}}
	a := assistantClusterStateText(cl, f, nil)
	for _, want := range []string{"\nDiagnosis:\n- Every database server of c1 is down because its service is stopped on purpose on the orchestrator",
		"\nDatabase servers:\n- db1:3306: Failed; service dev3/svc/db1 on n1 down (stopped on purpose)"} {
		if !strings.Contains(a.Text, want) {
			t.Errorf("missing %q in\n%s", want, a.Text)
		}
	}
	if len(a.Actions) != 1 || a.Actions[0].Label != "Start the services of c1 from its page" {
		t.Errorf("%+v", a.Actions)
	}
	// the cluster asked about: its orchestrator does not tell here (no orchestrator configured)
	if got := assistantReadFacts(cl, nil); len(got.databases) != 1 || got.databases[0].observed || got.orchErr != nil {
		t.Errorf("an orchestrator that does not tell: %+v", got)
	}
	// a master whose checks fail while it reads Master: said down, its links as last seen
	cl.Conf.MaxFail = 5
	feed := fakeLink{manifest: cluster.ReplicationManifest{Name: "repl-mariadb-mariadb-cdc", Type: "cdc", Label: "MariaDB CDC"}, name: "feed",
		from: cluster.Endpoint{Host: "peer/dev3-tpcc"}, row: dbhelper.SlaveStatus{SlaveIORunning: yes("Yes"), SlaveSQLRunning: yes("Yes")}}
	cl.Servers = append(cl.Servers, &cluster.ServerMonitor{URL: "db2:3306", State: "Master", FailCount: 12, Replications: cluster.ReplicationList{feed}})
	if a := assistantClusterStateText(cl, f, nil); !strings.Contains(a.Text, "\n- db2:3306: Master (down: its last 12 checks failed); as last seen: MariaDB CDC feed") {
		t.Errorf("a master read up while down:\n%s", a.Text)
	}
}
