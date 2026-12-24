package cluster

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"reflect"
	"sort"
	"testing"

	"github.com/signal18/replication-manager/config"
)

// The backend x method matrix of doc/implementation/cluster/ORCHESTRATOR_INTERFACE.md,
// section 2.5, as a test. For every method of the Orchestrator interface and every backend,
// the table says what the adapter does today:
//   - implemented: the adapter calls a backend method (the AST of its file declares it);
//   - notSupported: the adapter declares no method and the embedded unsupportedOrchestrator
//     answers ErrOrchestratorNotSupported, which the test calls and checks;
//   - legacyDiffers: implemented, and the switch statement of prov.go does something else
//     today (the localhost stop); listed so the difference is a fact of the matrix, not a
//     surprise of migration step 2.
//
// A method of the interface without a row fails the test, so the matrix and the interface
// cannot drift apart. The implemented cells are not called: they reach real orchestrators
// and wait on their answers; their behaviour is the regtest suite's to prove (T13).
type matrixStatus string

const (
	implemented   matrixStatus = "implemented"
	notSupportedS matrixStatus = "notSupported"
	legacyDiffers matrixStatus = "legacyDiffers"
)

// orchestratorMatrix: method -> backend type -> status. A method absent for a type is a
// test failure, not a default.
var orchestratorMatrix = map[string]map[string]matrixStatus{
	// OrchestratorInfo: every backend answers.
	"Name":        allBackends(implemented),
	"Type":        allBackends(implemented),
	"Traits":      allBackends(implemented),
	"Layout":      allBackends(implemented),
	"ProxyLayout": allBackends(implemented),
	"Check":       allBackends(implemented),
	// NodeInventory
	"Nodes":     allBackends(implemented),
	"Storages":  backends(implemented, implemented, notSupportedS, notSupportedS, notSupportedS),
	"NodeStats": backends(implemented, notSupportedS, notSupportedS, notSupportedS, notSupportedS),
	// Service: one service whatever its kind (SERVICE_DESCRIPTION.md section 8); a backend
	// that has the action for one kind declares the method
	"Provision":          allBackends(implemented),
	"Unprovision":        allBackends(implemented),
	"Start":              allBackends(implemented),
	"Stop":               backends(implemented, implemented, implemented, legacyDiffers, implemented),
	"Restart":            backends(implemented, implemented, notSupportedS, notSupportedS, notSupportedS),
	"Freeze":             openSVCOnly(),
	"Unfreeze":           openSVCOnly(),
	"Abort":              openSVCOnly(),
	"ClearInstanceState": openSVCOnly(),
	"Refresh":            backends(implemented, implemented, notSupportedS, notSupportedS, notSupportedS),
	"Definition":         openSVCOnly(),
	"Instances":          openSVCOnly(),
	"Resize":             backends(implemented, implemented, notSupportedS, notSupportedS, notSupportedS),
	"Reload":             openSVCOnly(),
	"ConfigKey":          openSVCOnly(),
	"SetConfigKey":       openSVCOnly(),
	// the named leftovers of section 8
	"Upgrade":             backends(notSupportedS, notSupportedS, implemented, notSupportedS, notSupportedS),
	"PrepareTestDatabase": openSVCOnly(),
	"WorkingNode":         openSVCOnly(),
	"InstanceNodes":       openSVCOnly(),
	"RunningImage":        openSVCOnly(),
	"ConfigCurrent":       openSVCOnly(),
	"ArmResourceCap":      openSVCOnly(),
	"ApplyResourceCap":    openSVCOnly(),
	"ResourceCap":         openSVCOnly(),
	"ProvisionRoutes":     openSVCOnly(),
	"WithdrawRoutes":      openSVCOnly(),
	"WithdrawDropped":     openSVCOnly(),
	// the host (VM) of a hypervisor backend: proxmox (init)
	"HostStatus": allBackends(notSupportedS),
	// DatabaseBackend and the backend's own reads
	"DatabaseResizer":          allBackends(implemented),
	"RunsJobsContainer":        backends(implemented, implemented, notSupportedS, notSupportedS, notSupportedS),
	"ApplyDatabaseTagDefaults": backends(notSupportedS, notSupportedS, notSupportedS, implemented, notSupportedS),
	"ScrapeResourceSensors":    openSVCOnly(),
	"FollowAdminPassword":      backends(implemented, implemented, notSupportedS, notSupportedS, notSupportedS),
	"WriteClusterConfigKey":    openSVCOnly(),
	"CheckDatabaseSecret":      openSVCOnly(),
	// Namespace: the cluster's namespace and its secret
	"CreateNamespace": allBackends(notSupportedS),
	"RemoveNamespace": openSVCOnly(),
	"Secrets":         backends(implemented, implemented, notSupportedS, notSupportedS, notSupportedS),
	"FreePort":        backends(notSupportedS, notSupportedS, notSupportedS, implemented, notSupportedS),
	"Domain":          backends(implemented, implemented, notSupportedS, notSupportedS, notSupportedS),
	// NamespaceSecrets: the keys of the secret the backend names
	"InitCredentials":        backends(implemented, implemented, notSupportedS, notSupportedS, notSupportedS),
	"RotateDatabasePassword": backends(implemented, implemented, notSupportedS, notSupportedS, notSupportedS),
	// TerminalOrchestrator
	"TerminalCommand":  backends(implemented, notSupportedS, implemented, notSupportedS, notSupportedS),
	"DefaultContainer": backends(implemented, notSupportedS, notSupportedS, notSupportedS, notSupportedS),
}

// The proxmox column: the on-premise backend's cells (it embeds the on-premise adapter for
// the services, design 10.4) and the methods of its host half (KindHost) implemented.
func init() {
	hostMethods := map[string]bool{"Provision": true, "Unprovision": true, "Start": true, "Stop": true,
		"Restart": true, "HostStatus": true}
	for method, row := range orchestratorMatrix {
		if hostMethods[method] {
			row[config.ConstOrchestratorProxmox] = implemented
			continue
		}
		row[config.ConstOrchestratorProxmox] = row[config.ConstOrchestratorOnPremise]
	}
}

// matrixBackends is the column order of backends(): OpenSVC, Kubernetes, on-premise,
// localhost, SlapOS; then proxmox, whose column is derived from the on-premise one (init).
var matrixBackends = []string{
	config.ConstOrchestratorOpenSVC,
	config.ConstOrchestratorKubernetes,
	config.ConstOrchestratorOnPremise,
	config.ConstOrchestratorLocalhost,
	config.ConstOrchestratorSlapOS,
	config.ConstOrchestratorProxmox,
}

// matrixFiles are the adapter files of each backend: a backend that embeds another adapter
// declares its methods in both.
var matrixFiles = map[string][]string{
	config.ConstOrchestratorOpenSVC:    {"orchestrator_seam_opensvc.go", "../plugins/orchestrators/opensvc/orchestrator.go", "../plugins/orchestrators/opensvc/orchestrator_provision.go", "../plugins/orchestrators/opensvc/orchestrator_refresh.go", "../plugins/orchestrators/opensvc/orchestrator_namespace.go"},
	config.ConstOrchestratorKubernetes: {"orchestrator_seam_k8s.go", "../plugins/orchestrators/kubernetes/orchestrator.go"},
	config.ConstOrchestratorOnPremise:  {"orchestrator_seam_onpremise.go", "../plugins/orchestrators/onpremise/orchestrator.go"},
	config.ConstOrchestratorLocalhost:  {"orchestrator_seam_localhost.go", "orchestrator_seam_onpremise.go", "../plugins/orchestrators/localhost/orchestrator.go"},
	config.ConstOrchestratorSlapOS:     {"orchestrator_seam_slapos.go", "orchestrator_seam_onpremise.go", "../plugins/orchestrators/slapos/orchestrator.go"},
	config.ConstOrchestratorProxmox:    {"orchestrator_proxmox.go", "orchestrator_seam_onpremise.go", "../plugins/orchestrators/onpremise/orchestrator.go"},
}

func backends(opensvc, kube, onpremise, local, slapos matrixStatus) map[string]matrixStatus {
	return map[string]matrixStatus{
		config.ConstOrchestratorOpenSVC:    opensvc,
		config.ConstOrchestratorKubernetes: kube,
		config.ConstOrchestratorOnPremise:  onpremise,
		config.ConstOrchestratorLocalhost:  local,
		config.ConstOrchestratorSlapOS:     slapos,
	}
}

func allBackends(s matrixStatus) map[string]matrixStatus { return backends(s, s, s, s, s) }

func openSVCOnly() map[string]matrixStatus {
	return backends(implemented, notSupportedS, notSupportedS, notSupportedS, notSupportedS)
}

// methodsNotReturningError are the interface methods whose answer carries no error; a
// notSupported cell of theirs is the zero value, checked as such.
var methodsNotReturningError = map[string]bool{
	"Name": true, "Type": true, "Traits": true, "Layout": true, "ProxyLayout": true,
	"Secrets": true, "InitCredentials": true, "DefaultContainer": true, "RunsJobsContainer": true,
}

// declaredMethods are the methods an adapter file declares on its receiver type; a method whose
// body only hands the call to the backend's not-supported answers (seam.Unsupported) is not one.
func declaredMethods(t *testing.T, file string) map[string]bool {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, file, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", file, err)
	}
	methods := map[string]bool{}
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Recv == nil || forwardsToUnsupported(fn) {
			continue
		}
		methods[fn.Name.Name] = true
	}
	return methods
}

func matrixCluster(t *testing.T, orchestrator string) *Cluster {
	t.Helper()
	conf := &config.Config{ProvOrchestrator: orchestrator}
	return &Cluster{Name: "matrix", Conf: conf}
}

// forwardsToUnsupported: the method's body is "return <x>.Unsupported.<its name>(...)".
func forwardsToUnsupported(fn *ast.FuncDecl) bool {
	if fn.Body == nil || len(fn.Body.List) != 1 {
		return false
	}
	ret, ok := fn.Body.List[0].(*ast.ReturnStmt)
	if !ok || len(ret.Results) != 1 {
		return false
	}
	call, ok := ret.Results[0].(*ast.CallExpr)
	if !ok {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != fn.Name.Name {
		return false
	}
	inner, ok := sel.X.(*ast.SelectorExpr)
	return ok && inner.Sel.Name == "Unsupported"
}

func TestOrchestratorMatrix(t *testing.T) {
	ifaceType := reflect.TypeOf((*Orchestrator)(nil)).Elem()
	methods := make([]string, 0, ifaceType.NumMethod())
	for i := 0; i < ifaceType.NumMethod(); i++ {
		methods = append(methods, ifaceType.Method(i).Name)
	}
	sort.Strings(methods)

	// every method of the interface has a row, and every row names a method of the interface
	for _, method := range methods {
		if _, ok := orchestratorMatrix[method]; !ok {
			t.Errorf("method %s of the Orchestrator interface has no row in orchestratorMatrix: add it to the matrix and to the design document", method)
		}
	}
	for method := range orchestratorMatrix {
		if _, ok := ifaceType.MethodByName(method); !ok {
			t.Errorf("orchestratorMatrix names %s, which the Orchestrator interface does not have", method)
		}
	}

	for _, backend := range matrixBackends {
		declared := map[string]bool{}
		for _, file := range matrixFiles[backend] {
			for method := range declaredMethods(t, file) {
				declared[method] = true
			}
		}
		cl := matrixCluster(t, backend)
		orch := cl.Orchestrator()
		if orch.Type() != backend {
			t.Fatalf("%s: registry built a %q orchestrator", backend, orch.Type())
		}
		value := reflect.ValueOf(orch)
		for _, method := range methods {
			want, ok := orchestratorMatrix[method][backend]
			if !ok {
				t.Errorf("%s.%s: no cell in the matrix", backend, method)
				continue
			}
			// the AST says what the adapter does: a method it declares is implemented, one
			// it leaves to unsupportedOrchestrator is not supported
			got := notSupportedS
			if declared[method] {
				got = implemented
			}
			wantDeclared := want == implemented || want == legacyDiffers
			if (got == implemented) != wantDeclared {
				t.Errorf("%s.%s: the matrix says %s, the adapter file %s says %s", backend, method, want, matrixFiles[backend], got)
			}
			if want != notSupportedS {
				continue
			}
			// a not-supported cell is called: it answers the sentinel (or the zero value when
			// the method carries no error) without touching its arguments
			m := value.MethodByName(method)
			args := make([]reflect.Value, m.Type().NumIn())
			for i := range args {
				args[i] = reflect.Zero(m.Type().In(i))
			}
			out := m.Call(args)
			if methodsNotReturningError[method] {
				if method == "Secrets" {
					// the cluster's secret (a zero description): a writer answering the sentinel
					store := out[0].Interface().(orchestratorStore)
					if _, _, err := store.ReadCurrent("k"); !errors.Is(err, ErrOrchestratorNotSupported) {
						t.Errorf("%s.Secrets().ReadCurrent: got %v, want ErrOrchestratorNotSupported", backend, err)
					}
				}
				continue
			}
			last := out[len(out)-1]
			err, _ := last.Interface().(error)
			if !errors.Is(err, ErrOrchestratorNotSupported) {
				t.Errorf("%s.%s: got %v, want ErrOrchestratorNotSupported", backend, method, err)
			}
		}
	}
}

// The null orchestrator of an unknown type answers the sentinel on every method that
// carries an error and never panics.
func TestOrchestratorNullAnswersEveryMethod(t *testing.T) {
	cl := matrixCluster(t, "nothing-like-this")
	orch := cl.Orchestrator()
	if orch.Type() != "" || orch.Name() != "nothing-like-this" {
		t.Fatalf("null orchestrator: type %q name %q", orch.Type(), orch.Name())
	}
	value := reflect.ValueOf(orch)
	ifaceType := reflect.TypeOf((*Orchestrator)(nil)).Elem()
	for i := 0; i < ifaceType.NumMethod(); i++ {
		method := ifaceType.Method(i).Name
		if methodsNotReturningError[method] {
			continue
		}
		m := value.MethodByName(method)
		args := make([]reflect.Value, m.Type().NumIn())
		for j := range args {
			args[j] = reflect.Zero(m.Type().In(j))
		}
		out := m.Call(args)
		err, _ := out[len(out)-1].Interface().(error)
		if !errors.Is(err, ErrOrchestratorNotSupported) {
			t.Errorf("null.%s: got %v, want ErrOrchestratorNotSupported", method, err)
		}
	}
}
