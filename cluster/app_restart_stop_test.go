// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/monitors"
	"github.com/signal18/replication-manager/plugins/orchestrators"
	osvcbackend "github.com/signal18/replication-manager/plugins/orchestrators/opensvc"
)

// The orchestrator's view of an app's instances: stopped only when none runs and none is still
// in an action; "stopping" with the container already down is not stopped (the start sent then
// is refused 408); a node limits the judgement to its instance.
func TestOpenSVCInstancesStopped(t *testing.T) {
	cases := []struct {
		name   string
		states []ServiceInstance
		node   string
		want   bool
	}{
		{"running", []ServiceInstance{{Node: "n1", Avail: "up", MonitorState: "idle"}}, "", false},
		{"stopping, container already down", []ServiceInstance{{Node: "n1", Avail: "down", MonitorState: "stopping"}}, "", false},
		{"stop asked, not begun", []ServiceInstance{{Node: "n1", Avail: "up", MonitorState: "idle"}}, "ALL", false},
		{"partly down", []ServiceInstance{{Node: "n1", Avail: "warn", MonitorState: "idle"}}, "", false},
		{"stop failed", []ServiceInstance{{Node: "n1", Avail: "down", MonitorState: "stop failed"}}, "", false},
		{"stopped", []ServiceInstance{{Node: "n1", Avail: "down", MonitorState: "stopped"}}, "", true},
		{"stopped, idle", []ServiceInstance{{Node: "n1", Avail: "down", MonitorState: "idle"}, {Node: "n2", Avail: "n/a", MonitorState: "idle"}}, "*", true},
		{"one of two still up", []ServiceInstance{{Node: "n1", Avail: "down", MonitorState: "idle"}, {Node: "n2", Avail: "up", MonitorState: "idle"}}, "", false},
		{"node given: its instance stopped, the other up", []ServiceInstance{{Node: "n1", Avail: "down", MonitorState: "idle"}, {Node: "n2", Avail: "up", MonitorState: "idle"}}, "N1", true},
		{"node given: its instance stopping", []ServiceInstance{{Node: "n1", Avail: "down", MonitorState: "stopping"}, {Node: "n2", Avail: "up", MonitorState: "idle"}}, "n1", false},
		{"no instance", nil, "", true},
	}
	for _, c := range cases {
		got, detail, err := orchestrators.InstancesStopped(c.states, c.node)
		if err != nil || got != c.want {
			t.Errorf("%s: stopped=%v (%s) err=%v, want %v", c.name, got, detail, err, c.want)
		}
	}
}

// The start sent while the instance still stops: the orchestrator's 408 is sent again until the
// start is accepted; another error comes back at once; a stop that never ends gives up at the
// deadline with the orchestrator's answer.
func TestStartWhenStopped(t *testing.T) {
	stopping := errors.New(`unexpected status code: 408, body: {"detail":"dev3-cdcver/svc/elasticsearch1 is stopping on s18-fr-4: the instance monitor reads the request when the action ends, and may refuse it then","status":408,"title":"set instance monitor"}`)
	calls := 0
	if err := osvcbackend.StartWhenStopped(func() error {
		calls++
		if calls < 3 {
			return stopping
		}
		return nil
	}, time.Minute, time.Millisecond); err != nil || calls != 3 {
		t.Fatalf("408 then OK: err=%v calls=%d", err, calls)
	}
	other := errors.New("unexpected status code: 404, body: object not found")
	calls = 0
	if err := osvcbackend.StartWhenStopped(func() error { calls++; return other }, time.Minute, time.Millisecond); err != other || calls != 1 {
		t.Fatalf("another error returns at once: err=%v calls=%d", err, calls)
	}
	calls = 0
	if err := osvcbackend.StartWhenStopped(func() error { calls++; return stopping }, 20*time.Millisecond, time.Millisecond); err != stopping || calls < 2 {
		t.Fatalf("a stop that never ends gives up at the deadline: err=%v calls=%d", err, calls)
	}
}

// stopRecordingOrchestrator answers the app stop and the orchestrator's stopped state: stopping
// for the first stoppingReads reads, then stopped. notSupported: it does not tell.
type stopRecordingOrchestrator struct {
	unsupportedOrchestrator
	mu            sync.Mutex
	stopCalls     int
	reads         int
	stoppingReads int
	never         bool
	notSupported  bool
	downReads     int // AppInstanceNodes: no instance up for that many reads, then one
	nodeReads     int
}

func (o *stopRecordingOrchestrator) Start(ServiceDescription, string) error { return nil }
func (o *stopRecordingOrchestrator) InstanceNodes(ServiceDescription) ([]string, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.nodeReads++
	if o.nodeReads <= o.downReads {
		return []string{}, nil
	}
	return []string{"n1"}, nil
}

func newStopRecordingOrchestrator() *stopRecordingOrchestrator {
	o := &stopRecordingOrchestrator{}
	o.unsupportedOrchestrator.orch = o
	return o
}

func (o *stopRecordingOrchestrator) Name() string               { return "recorder" }
func (o *stopRecordingOrchestrator) Type() string               { return config.ConstOrchestratorOpenSVC }
func (o *stopRecordingOrchestrator) Traits() OrchestratorTraits { return OrchestratorTraits{} }
func (o *stopRecordingOrchestrator) Stop(ServiceDescription, string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.stopCalls++
	return nil
}

// Instances: the app's instance on n1, stopping for stoppingReads reads (or never stopped), then
// stopped (the common code judges them, orchestrators.InstancesStopped).
func (o *stopRecordingOrchestrator) Instances(ServiceDescription) ([]ServiceInstance, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.notSupported {
		return nil, notSupported("ServiceInstances", o)
	}
	o.reads++
	if o.never || o.reads <= o.stoppingReads {
		return []ServiceInstance{{Node: "n1", Avail: "down", MonitorState: "stopping"}}, nil
	}
	return []ServiceInstance{{Node: "n1", Avail: "down", MonitorState: "stopped"}}, nil
}

func stopTestApp(t *testing.T, orch Orchestrator) (*Cluster, *App) {
	t.Helper()
	conf := &config.Config{ProvOrchestrator: config.ConstOrchestratorOpenSVC, MonitorWaitRetry: 1, MonitoringTicker: 1}
	cl := &Cluster{Name: "c1", Conf: conf}
	cl.Orchestrators = map[string]Orchestrator{config.ConstOrchestratorOpenSVC: orch}
	app := &App{Id: "a1", Name: "elasticsearch1", ClusterGroup: cl, AppConfig: &config.AppConfig{AppMonitorInterval: 1}, Mutex: &sync.Mutex{}}
	return cl, app
}

// The slow stop: the app's own check already reads it down (its port refuses at the first
// second), the orchestrator still stops it. The stop step ends only once the orchestrator
// observes it stopped, so the start that follows is not refused.
func TestAppMemberStopWaitsForTheOrchestrator(t *testing.T) {
	savePoll := actionWaitPoll
	defer func() { actionWaitPoll = savePoll }()
	actionWaitPoll = time.Millisecond

	orch := newStopRecordingOrchestrator()
	orch.stoppingReads = 5
	cl, app := stopTestApp(t, orch)
	app.SetState(stateFailed) // the monitor: down already
	m := cl.AppActionMembers(app, "")[0]
	if err := m.Stop(DeployAction{Kind: ActionRestart}); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if orch.stopCalls != 1 || orch.reads != 6 {
		t.Fatalf("the stop step must wait for the orchestrator's stopped state: stops=%d reads=%d", orch.stopCalls, orch.reads)
	}

	// never stopped: the step fails at its deadline with what the orchestrator shows
	orch = newStopRecordingOrchestrator()
	orch.never = true
	cl, app = stopTestApp(t, orch)
	app.SetState(stateFailed)
	m = cl.AppActionMembers(app, "")[0]
	err := m.Stop(DeployAction{Kind: ActionRestart})
	if err == nil || !strings.Contains(err.Error(), "not stopped by the orchestrator") || !strings.Contains(err.Error(), `monitor "stopping"`) {
		t.Fatalf("a stop that does not end fails the step with the orchestrator's state: %v", err)
	}

	// an orchestrator that does not tell: the app's monitor state decides
	orch = newStopRecordingOrchestrator()
	orch.notSupported = true
	cl, app = stopTestApp(t, orch)
	app.SetState(stateFailed)
	m = cl.AppActionMembers(app, "")[0]
	if err := m.Stop(DeployAction{Kind: ActionRestart}); err != nil {
		t.Fatalf("monitor fallback: %v", err)
	}
}

// The product checks never go through an HTTP proxy, and a stopped app (its port refuses) is a
// failure, never a slow check: the Elasticsearch check of a refused address says so.
func TestAppProductCheckBypassesProxyAndRefusedIsGone(t *testing.T) {
	tr, ok := monitors.HTTP.Transport.(*http.Transport)
	if !ok || tr.Proxy != nil {
		t.Fatal("the product check transport must have no proxy, whatever HTTP_PROXY says")
	}
	// the transport http.DefaultClient uses reads the proxy from the environment
	if http.DefaultTransport.(*http.Transport).Proxy == nil {
		t.Fatal("expected Go's default transport to read the proxy from the environment")
	}
	if monitors.HTTPNoRedirect.Transport != monitors.HTTP.Transport {
		t.Fatal("the PHP check shares the proxy-less transport")
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	host, port, _ := net.SplitHostPort(l.Addr().String())
	l.Close() // nothing listens there any more: refused
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	es, _ := appProductMonitorByName("elasticsearch")
	_, err = monitors.Check(ctx, es, AppProductTarget{Host: host, Port: port})
	if err == nil || !appProductGone(err) {
		t.Fatalf("a refused Elasticsearch is gone, never slow: %v", err)
	}
}

// The start step: the app's monitor state still reads the one from before the restart (not
// down), the orchestrator has not started an instance yet. The step waits for the
// orchestrator's running instance before it trusts the monitor state.
func TestAppMemberStartWaitsForARunningInstance(t *testing.T) {
	savePoll := actionWaitPoll
	defer func() { actionWaitPoll = savePoll }()
	actionWaitPoll = time.Millisecond

	orch := newStopRecordingOrchestrator()
	cl, app := stopTestApp(t, orch)
	app.SetState("AppWarning") // stale: from before the restart
	m := cl.AppActionMembers(app, "")[0]
	orch.mu.Lock()
	orch.nodeReads, orch.downReads = 0, 4
	orch.mu.Unlock()
	if err := m.Start(DeployAction{Kind: ActionRestart}); err != nil {
		t.Fatalf("start: %v", err)
	}
	if orch.nodeReads != 5 {
		t.Fatalf("the start step must wait for a running instance: %d reads", orch.nodeReads)
	}
}
