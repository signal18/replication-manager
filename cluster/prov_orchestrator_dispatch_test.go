// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"errors"
	"fmt"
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

// errorChanSendExceptions are the functions, by receiver type and name, that send on errorChan
// without being one provisioning operation: config-building helpers that report mid-flight
// (#1769, to remove with design 2.2). Each must still send, or its entry goes.
var errorChanSendExceptions = map[string]string{
	"Cluster.GetDatabaseServiceConfig":     "mid-flight send of a config helper (#1769)",
	"ServerMonitor.OpenSVCGetDBEnvSection": "mid-flight send of a config helper (#1769)",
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

// funcKey is a function's receiver type and name ("Cluster.Foo"), or its name alone.
func funcKey(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return fn.Name.Name
	}
	t := fn.Recv.List[0].Type
	if star, ok := t.(*ast.StarExpr); ok {
		t = star.X
	}
	if id, ok := t.(*ast.Ident); ok {
		return id.Name + "." + fn.Name.Name
	}
	return fn.Name.Name
}

// countErrorChanSends counts the sends of a function body, outside function literals.
func countErrorChanSends(body *ast.BlockStmt) int {
	sends := 0
	ast.Inspect(body, func(n ast.Node) bool {
		if st, ok := n.(ast.Stmt); ok && isErrorChanSend(st) {
			sends++
		}
		_, lit := n.(*ast.FuncLit)
		return !lit
	})
	return sends
}

// errorChanPathProblems checks every function of files that sends on errorChan, except
// exceptions: each return follows a send, or a call to another such function (a delegation:
// that one sends for it); each send goes on to a return or ends the function; the function ends
// with a send or a return. Statement lists of blocks, case and select clauses are all checked.
// seen gets the exceptions met with their sends.
func errorChanPathProblems(fset *token.FileSet, files []*ast.File, exceptions map[string]string, seen map[string]int) []string {
	// a delegation is a call to a function that sends as its contract: not an exception, and
	// a name no other function of the package carries (a call is matched by name only)
	senders := map[string]bool{}
	declared := map[string]int{}
	for _, f := range files {
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			declared[fn.Name.Name]++
			if _, excepted := exceptions[funcKey(fn)]; !excepted && countErrorChanSends(fn.Body) > 0 {
				senders[fn.Name.Name] = true
			}
		}
	}
	for name := range senders {
		if declared[name] > 1 {
			delete(senders, name)
		}
	}
	delegates := func(st ast.Stmt) bool {
		es, ok := st.(*ast.ExprStmt)
		if !ok {
			return false
		}
		call, ok := es.X.(*ast.CallExpr)
		if !ok {
			return false
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		return ok && senders[sel.Sel.Name]
	}
	var problems []string
	for _, f := range files {
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			sends := countErrorChanSends(fn.Body)
			if sends == 0 {
				continue
			}
			if _, ok := exceptions[funcKey(fn)]; ok {
				seen[funcKey(fn)] = sends
				continue
			}
			name := fn.Name.Name
			check := func(list []ast.Stmt, isBody bool) {
				for i, st := range list {
					if _, ret := st.(*ast.ReturnStmt); ret && (i == 0 || !(isErrorChanSend(list[i-1]) || delegates(list[i-1]))) {
						problems = append(problems, fmt.Sprintf("%s: %s returns without a send on errorChan just before", fset.Position(st.Pos()), name))
					}
					// a send, or a delegation, goes on to a return, unless it ends the function: a
					// send that the function goes on after is a second send on the same operation
					if (isErrorChanSend(st) || delegates(st)) && !(isBody && i == len(list)-1) {
						if i+1 >= len(list) {
							problems = append(problems, fmt.Sprintf("%s: %s sends on errorChan and goes on", fset.Position(st.Pos()), name))
						} else if _, ret := list[i+1].(*ast.ReturnStmt); !ret {
							problems = append(problems, fmt.Sprintf("%s: %s sends on errorChan and goes on", fset.Position(st.Pos()), name))
						}
					}
				}
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.FuncLit:
					return false
				case *ast.BlockStmt:
					check(x.List, x == fn.Body)
				case *ast.CaseClause:
					check(x.Body, false)
				case *ast.CommClause:
					check(x.Body, false)
				}
				return true
			})
			if l := len(fn.Body.List); l > 0 {
				last := fn.Body.List[l-1]
				if _, ret := last.(*ast.ReturnStmt); !ret && !isErrorChanSend(last) {
					problems = append(problems, fmt.Sprintf("%s: %s ends without a send on errorChan", fset.Position(last.Pos()), name))
				}
			}
		}
	}
	return problems
}

// #2628: the provisioning waits for exactly one errorChan send per operation. A return without a
// send leaves the adapter waiting forever with provisioningMutex held; a second send is read by
// the next provisioning operation of the cluster as its own result (#1769). The rules are those
// of errorChanPathProblems, on every non-test file of the cluster package.
func TestErrorChanOneSendPerPath(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var files []*ast.File
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	seen := map[string]int{}
	for _, p := range errorChanPathProblems(fset, files, errorChanSendExceptions, seen) {
		t.Error(p)
	}
	for key, why := range errorChanSendExceptions {
		if seen[key] == 0 {
			t.Errorf("exception %s (%s) no longer sends on errorChan: remove it", key, why)
		}
	}
}

// The lock finds what it is for: a case without a send before its return, a send that goes on,
// an end without a send; a delegation to a function that sends is accepted.
func TestErrorChanPathProblemsFinds(t *testing.T) {
	const src = `package cluster
func (c *Cluster) sendsOnce(x int) {
	switch x {
	case 1:
		c.errorChan <- nil
		return
	case 2:
		return
	}
	c.errorChan <- nil
}
func (c *Cluster) goesOn() error {
	c.errorChan <- nil
	c.log()
	return nil
}
func (c *Cluster) noEnd(x bool) {
	if x {
		c.errorChan <- nil
		return
	}
	c.log()
}
func (c *Cluster) delegates(x bool) {
	if x {
		c.sendsOnce(1)
		return
	}
	c.errorChan <- nil
}
func (c *Cluster) notADelegation(x bool) {
	if x {
		c.log()
		return
	}
	c.errorChan <- nil
}
func (c *Cluster) delegatesThenSends(x bool) {
	if x {
		c.sendsOnce(1)
		c.errorChan <- nil
		return
	}
	c.errorChan <- nil
}
`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "fixture.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(errorChanPathProblems(fset, []*ast.File{f}, nil, map[string]int{}), "\n")
	for _, want := range []string{"fixture.go:8:3: sendsOnce returns without a send", "goesOn sends on errorChan and goes on", "noEnd ends without a send",
		"notADelegation returns without a send", "delegatesThenSends sends on errorChan and goes on"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, ": delegates ") {
		t.Errorf("a delegation to a sender was reported:\n%s", got)
	}
}
