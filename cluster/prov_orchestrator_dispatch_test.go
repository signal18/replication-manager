// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"errors"
	"github.com/signal18/replication-manager/plugins/orchestrators"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
	"github.com/sirupsen/logrus"
)

// recordingOrchestrator is a backend that records the operations prov.go asks of it and never
// touches errorChan: a provisioning operation that reached the backend another way (a switch
// on the type calling a backend method) would not be recorded.
type recordingOrchestrator struct {
	unsupportedOrchestrator
	typ   string
	mu    sync.Mutex
	calls []string
}

func newRecordingOrchestrator(typ string) *recordingOrchestrator {
	o := &recordingOrchestrator{typ: typ}
	o.unsupportedOrchestrator.orch = o
	return o
}

func (o *recordingOrchestrator) Name() string               { return o.typ }
func (o *recordingOrchestrator) Type() string               { return o.typ }
func (o *recordingOrchestrator) Traits() OrchestratorTraits { return OrchestratorTraits{} }

func (o *recordingOrchestrator) record(op string) error {
	o.mu.Lock()
	o.calls = append(o.calls, op)
	o.mu.Unlock()
	return nil
}

// Provision records a database's provisioning, Start and Stop a database's and a proxy's, under
// the names the per-kind methods had (legacyOp).
func (o *recordingOrchestrator) Provision(d ServiceDescription) error {
	if d.Kind != orchestrators.KindDatabase {
		return o.unsupportedOrchestrator.Provision(d)
	}
	return o.record(legacyOp("Provision", d))
}
func (o *recordingOrchestrator) Start(d ServiceDescription, node string) error {
	if d.Kind != orchestrators.KindDatabase && d.Kind != orchestrators.KindProxy {
		return o.unsupportedOrchestrator.Start(d, node)
	}
	return o.record(legacyOp("Start", d))
}
func (o *recordingOrchestrator) Stop(d ServiceDescription, node string) error {
	if d.Kind != orchestrators.KindDatabase && d.Kind != orchestrators.KindProxy {
		return o.unsupportedOrchestrator.Stop(d, node)
	}
	return o.record(legacyOp("Stop", d))
}

func newDispatchTestCluster(t *testing.T, typ string) (*Cluster, *ServerMonitor, *recordingOrchestrator) {
	t.Helper()
	logger := logrus.New()
	logger.SetOutput(io.Discard)
	cl := &Cluster{
		Name:         "dispatch",
		Conf:         &config.Config{ProvOrchestrator: typ, WorkingDir: t.TempDir()},
		StateMachine: &state.StateMachine{},
		Logrus:       logger,
	}
	cl.StateMachine.Init()
	orch := newRecordingOrchestrator(typ)
	cl.Orchestrators = map[string]Orchestrator{typ: orch}
	server := &ServerMonitor{URL: "db1:3306", Host: "db1", Port: "3306", ClusterGroup: cl, Datadir: t.TempDir()}
	cl.Servers = serverList{server}
	return cl, server, orch
}

// #2628: the database lifecycle of prov.go reaches every backend through the interface, the
// cluster's orchestrator (cluster.orchestrator), whatever its type.
func TestDatabaseLifecycleThroughOrchestrator(t *testing.T) {
	for _, typ := range []string{config.ConstOrchestratorOpenSVC, config.ConstOrchestratorKubernetes, config.ConstOrchestratorOnPremise,
		config.ConstOrchestratorLocalhost, config.ConstOrchestratorSlapOS, config.ConstOrchestratorProxmox} {
		t.Run(typ, func(t *testing.T) {
			cl, server, orch := newDispatchTestCluster(t, typ)
			if err := cl.InitDatabaseService(server); err != nil {
				t.Fatalf("InitDatabaseService: %v", err)
			}
			if !server.HasProvisionCookie() {
				t.Fatal("a provision the orchestrator reported done left no provision cookie")
			}
			if cl.StateMachine.IsInFailover() {
				t.Fatal("the failover state of the provision was left behind")
			}
			if err := cl.StartDatabaseService(server); err != nil {
				t.Fatalf("StartDatabaseService: %v", err)
			}
			if err := cl.StopDatabaseService(server); err != nil {
				t.Fatalf("StopDatabaseService: %v", err)
			}
			want := []string{"ProvisionDatabaseService", "StartDatabaseService", "StopDatabaseService"}
			if len(orch.calls) != len(want) {
				t.Fatalf("calls = %v, want %v", orch.calls, want)
			}
			for i := range want {
				if orch.calls[i] != want[i] {
					t.Fatalf("calls = %v, want %v", orch.calls, want)
				}
			}
		})
	}
}

// An orchestrator type without a database service (an unknown prov-orchestrator, the null
// backend): the provision of one server provisions nothing and fails nothing, as the default
// branch of the switch did; start and stop answer "No valid orchestrator", as before.
func TestDatabaseLifecycleUnknownOrchestrator(t *testing.T) {
	cl, server, _ := newDispatchTestCluster(t, "nosuchorchestrator")
	cl.Orchestrators = nil
	if err := cl.InitDatabaseService(server); err != nil {
		t.Fatalf("InitDatabaseService: %v", err)
	}
	if server.HasProvisionCookie() {
		t.Fatal("nothing was provisioned, yet the provision cookie is set")
	}
	if cl.StateMachine.IsInFailover() {
		t.Fatal("the failover state was left behind")
	}
	for name, op := range map[string]func(*ServerMonitor) error{"start": cl.StartDatabaseService, "stop": cl.StopDatabaseService} {
		if err := op(server); err == nil || !strings.HasPrefix(err.Error(), "No valid orchestrator") || !errors.Is(err, ErrOrchestratorNotSupported) {
			t.Fatalf("%s: %v, want No valid orchestrator", name, err)
		}
	}
}

// The proxies go through proxyOrchestrator: the localhost backend for an HAProxy in standby mode,
// which runs on the monitor whatever orchestrator the databases run on (design 9.4), the
// cluster's otherwise.
func TestProxyOrchestratorResolution(t *testing.T) {
	cl, _, orch := newDispatchTestCluster(t, config.ConstOrchestratorOpenSVC)
	cl.Conf.HaproxyMode = "standby"
	standby := &fakeProxy{name: "haproxy1", proxyType: config.ConstProxyHaproxy, cluster: cl}
	if got := cl.proxyOrchestrator(standby).Type(); got != config.ConstOrchestratorLocalhost {
		t.Fatalf("HAProxy standby: %s, want %s", got, config.ConstOrchestratorLocalhost)
	}
	sql := &fakeProxy{name: "proxysql1", proxyType: config.ConstProxySqlproxy, cluster: cl}
	if got := unwrapOrchestrator(cl.proxyOrchestrator(sql)); got != Orchestrator(orch) {
		t.Fatalf("ProxySQL: %v, want the cluster's orchestrator", got)
	}
	cl.Conf.HaproxyMode = "runtimeapi"
	if got := unwrapOrchestrator(cl.proxyOrchestrator(standby)); got != Orchestrator(orch) {
		t.Fatalf("HAProxy runtimeapi: %v, want the cluster's orchestrator", got)
	}
}

// The functions of prov.go that provision, unprovision, start and stop a database, a proxy or
// an app hold no dispatch line any more (a switch on the orchestrator type, a backend method
// called directly): they reach the backend through the interface (#2628). The file-level lock
// (TestNoOrchestratorDispatchOutsideRegistry) counts lines; this one names the functions.
func TestProvisioningFunctionsHaveNoDispatch(t *testing.T) {
	routed := map[string]bool{
		"ProvisionServices": true, "InitDatabaseService": true, "InitProxyService": true, "InitAppService": true,
		"Unprovision": true, "UnprovisionProxyService": true, "UnprovisionDatabaseService": true,
		"StopDatabaseService": true, "StartDatabaseService": true, "StopProxyService": true, "StartProxyService": true,
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "prov.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	lines := orchestratorDispatchLines(t, "prov.go")
	seen := map[string]bool{}
	for _, d := range f.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Recv == nil || !routed[fn.Name.Name] {
			continue
		}
		seen[fn.Name.Name] = true
		from, to := fset.Position(fn.Pos()).Line, fset.Position(fn.End()).Line
		for l := from; l <= to; l++ {
			if lines[l] {
				t.Errorf("%s: dispatch on the orchestrator type at prov.go:%d", fn.Name.Name, l)
			}
		}
	}
	for name := range routed {
		if !seen[name] {
			t.Errorf("%s not found in prov.go", name)
		}
	}
}

// startServiceOp reports each operation's error once on its results channel.
func TestStartServiceOp(t *testing.T) {
	results := make(chan error, 3)
	boom := errors.New("boom")
	startServiceOp(results, func() error { return nil })
	startServiceOp(results, func() error { return boom })
	startServiceOp(results, func() error { return nil })
	failed := 0
	for i := 0; i < 3; i++ {
		if err := <-results; errors.Is(err, boom) {
			failed++
		}
	}
	if failed != 1 {
		t.Fatalf("%d failures read, want 1", failed)
	}
}

// #2628, design 2.2 (decision 1): the localhost and on-premise proxy removal return their result
// at once, and a proxy start returns without blocking.
func TestProxyServiceReturnsItsResult(t *testing.T) {
	logger := logrus.New()
	logger.SetOutput(io.Discard)
	cl := &Cluster{Name: "sends", Conf: &config.Config{}, Logrus: logger}
	prx := &fakeProxy{name: "p1", cluster: cl}
	local := newLocalhostOrchestrator(cl, "local")
	for name, op := range map[string]func(DatabaseProxy) error{
		"localhost unprovision": func(p DatabaseProxy) error { return local.Unprovision(fakeProxyDescription(cl, p)) }, "onpremise unprovision": func(p DatabaseProxy) error { return cl.onPremiseServices().Unprovision(fakeProxyDescription(cl, p)) },
		"localhost start": func(p DatabaseProxy) error { return local.Start(fakeProxyDescription(cl, p), "") }, "onpremise start": func(p DatabaseProxy) error { return cl.onPremiseServices().Start(fakeProxyDescription(cl, p), "") },
	} {
		done := make(chan error, 1)
		go func() { done <- op(prx) }()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s blocked", name)
		}
	}
}

// Design 2.2, decision 1 of section 8: the backends return their error; the only goroutine of a
// provisioning operation is prov.go's startServiceOp, with a result channel of its own. No
// non-test file of the package may declare a field named errorChan or send on a channel of that
// name: the shared channel the backends reported on (#1769) must not come back.
func TestNoBackendSendsOnErrorChan(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.SendStmt:
				if sel, ok := x.Chan.(*ast.SelectorExpr); ok && sel.Sel.Name == "errorChan" {
					t.Errorf("%s: a send on errorChan: return the error instead (design 2.2)", fset.Position(x.Pos()))
				}
			case *ast.Field:
				for _, id := range x.Names {
					if id.Name == "errorChan" {
						t.Errorf("%s: a field errorChan: the backends return their error (design 2.2)", fset.Position(x.Pos()))
					}
				}
			}
			return true
		})
	}
}

// The lock finds what it is for, on a fixture: a send on errorChan and a field of that name.
func TestNoBackendSendsOnErrorChanFinds(t *testing.T) {
	const src = `package cluster
type c struct{ errorChan chan error }
func (x *c) f() { x.errorChan <- nil }
`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "fixture.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	sends, fields := 0, 0
	ast.Inspect(f, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.SendStmt:
			if sel, ok := x.Chan.(*ast.SelectorExpr); ok && sel.Sel.Name == "errorChan" {
				sends++
			}
		case *ast.Field:
			for _, id := range x.Names {
				if id.Name == "errorChan" {
					fields++
				}
			}
		}
		return true
	})
	if sends != 1 || fields != 1 {
		t.Fatalf("%d sends, %d fields found, want 1 and 1", sends, fields)
	}
}

// fakeProxyDescription is the description of a fake proxy that has no identity getters: a
// description of its kind that resolves to it (serviceOf).
func fakeProxyDescription(cl *Cluster, p DatabaseProxy) ServiceDescription {
	d := ServiceDescription{Kind: orchestrators.KindProxy, Namespace: cl.Name, ID: "fake"}
	cl.registerService(serviceKey(d), serviceRef{proxy: p})
	return d
}
