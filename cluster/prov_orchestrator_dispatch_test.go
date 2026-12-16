// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"errors"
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

func (o *recordingOrchestrator) ProvisionDatabaseService(*ServerMonitor) error {
	return o.record("ProvisionDatabaseService")
}
func (o *recordingOrchestrator) StartDatabaseService(*ServerMonitor) error {
	return o.record("StartDatabaseService")
}
func (o *recordingOrchestrator) StopDatabaseService(*ServerMonitor) error {
	return o.record("StopDatabaseService")
}
func (o *recordingOrchestrator) StartProxyService(DatabaseProxy) error {
	return o.record("StartProxyService")
}
func (o *recordingOrchestrator) StopProxyService(DatabaseProxy) error {
	return o.record("StopProxyService")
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
	if got := cl.proxyOrchestrator(sql); got != Orchestrator(orch) {
		t.Fatalf("ProxySQL: %v, want the cluster's orchestrator", got)
	}
	cl.Conf.HaproxyMode = "runtimeapi"
	if got := cl.proxyOrchestrator(standby); got != Orchestrator(orch) {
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

// noPendingSend fails when a goroutine still waits to send on errorChan: the send would be read
// by the next provisioning operation of the cluster as its own result (#1769).
func noPendingSend(t *testing.T, cl *Cluster, what string) {
	t.Helper()
	select {
	case v := <-cl.errorChan:
		t.Fatalf("%s: an extra send on errorChan (%v)", what, v)
	case <-time.After(200 * time.Millisecond):
	}
}

// The fan-out of prov.go through the adapters: each backend sends once on errorChan, each
// adapter reads once, every result reaches the caller and nothing is left on the channel.
func TestFanOutThroughAdaptersReadsEverySend(t *testing.T) {
	cl := &Cluster{errorChan: make(chan error)}
	boom := errors.New("boom")
	results := make(chan error, 3)
	for _, e := range []error{nil, boom, nil} {
		startServiceOp(results, func() error { return cl.awaitProvisioning(func() { cl.errorChan <- e }) })
	}
	failed := 0
	for i := 0; i < 3; i++ {
		select {
		case err := <-results:
			if errors.Is(err, boom) {
				failed++
			}
		case <-time.After(5 * time.Second):
			t.Fatal("a result never came")
		}
	}
	if failed != 1 {
		t.Fatalf("%d failures, want 1", failed)
	}
	noPendingSend(t, cl, "fan-out")
}

// #2628: the localhost and on-premise proxy removal report exactly one result, and a proxy
// start reports none (nothing reads errorChan for a start: its send blocked the caller for good).
func TestProxyServiceSendsOncePerOperation(t *testing.T) {
	logger := logrus.New()
	logger.SetOutput(io.Discard)
	cl := &Cluster{Name: "sends", Conf: &config.Config{}, Logrus: logger, errorChan: make(chan error)}
	prx := &fakeProxy{name: "p1", cluster: cl}

	for name, unprov := range map[string]func(DatabaseProxy) error{"localhost": cl.LocalhostUnprovisionProxyService, "onpremise": cl.OnPremiseUnprovisionProxyService} {
		if err := cl.awaitProvisioning(func() { unprov(prx) }); err != nil {
			t.Fatalf("%s unprovision: %v", name, err)
		}
		noPendingSend(t, cl, name+" unprovision")
	}
	for name, start := range map[string]func(DatabaseProxy) error{"localhost": cl.LocalhostStartProxyService, "onpremise": cl.OnPremiseStartProxyService} {
		done := make(chan error, 1)
		go func() { done <- start(prx) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s start blocked: it sends on errorChan, which nobody reads for a start", name)
		}
	}
}

// errorChanSendExceptions are the functions that send on errorChan without being one
// provisioning operation: config-building helpers that report mid-flight (#1769, to remove with
// design 2.2), and the OpenSVC database provisioning's app branch, whose app provisioning sends
// for it.
var errorChanSendExceptions = map[string]string{
	"GetDatabaseServiceConfig":        "mid-flight send of a config helper (#1769)",
	"OpenSVCGetDBEnvSection":          "mid-flight send of a config helper (#1769)",
	"OpenSVCProvisionDatabaseService": "the engine app branch returns after OpenSVCProvisionAppService, which sends",
}

// isErrorChanSend: a statement "cluster.errorChan <- x" (any receiver).
func isErrorChanSend(st ast.Stmt) bool {
	send, ok := st.(*ast.SendStmt)
	if !ok {
		return false
	}
	sel, ok := send.Chan.(*ast.SelectorExpr)
	return ok && sel.Sel.Name == "errorChan"
}

// #2628: the provisioning waits for exactly one errorChan send per operation. In every function
// of the cluster package that sends on errorChan, each return is right after a send in the same
// block, each send is right before a return (or ends the function), and the function ends with a
// send or a return: a return without a send leaves the
// adapter waiting forever with provisioningMutex held, a second send is read by the next
// provisioning operation of the cluster as its own result (#1769).
func TestErrorChanOneSendPerPath(t *testing.T) {
	files, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, e := range files {
		name := e.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			sends := 0
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if st, ok := n.(ast.Stmt); ok && isErrorChanSend(st) {
					sends++
				}
				_, lit := n.(*ast.FuncLit)
				return !lit
			})
			if sends == 0 || errorChanSendExceptions[fn.Name.Name] != "" {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if _, lit := n.(*ast.FuncLit); lit {
					return false
				}
				block, ok := n.(*ast.BlockStmt)
				if !ok {
					return true
				}
				for i, st := range block.List {
					if _, ret := st.(*ast.ReturnStmt); ret && (i == 0 || !isErrorChanSend(block.List[i-1])) {
						t.Errorf("%s: %s returns without a send on errorChan just before", fset.Position(st.Pos()), fn.Name.Name)
					}
					// a send goes on to a return, unless it ends the function: a send that the
					// function goes on after is a second send on the same operation
					if isErrorChanSend(st) && !(block == fn.Body && i == len(block.List)-1) {
						if i+1 >= len(block.List) {
							t.Errorf("%s: %s sends on errorChan and goes on", fset.Position(st.Pos()), fn.Name.Name)
						} else if _, ret := block.List[i+1].(*ast.ReturnStmt); !ret {
							t.Errorf("%s: %s sends on errorChan and goes on", fset.Position(st.Pos()), fn.Name.Name)
						}
					}
				}
				return true
			})
			if l := len(fn.Body.List); l > 0 {
				last := fn.Body.List[l-1]
				if _, ret := last.(*ast.ReturnStmt); !ret && !isErrorChanSend(last) {
					t.Errorf("%s: %s ends without a send on errorChan", fset.Position(last.Pos()), fn.Name.Name)
				}
			}
		}
	}
}
