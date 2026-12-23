package cluster

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// The lock of the orchestrator migration (doc/implementation/cluster/ORCHESTRATOR_INTERFACE.md,
// section 5.3): the files that may still dispatch on the orchestrator type, and how many
// lines of each do. A dispatch line is a line that compares to a config.ConstOrchestrator*
// constant, compares ProvOrchestrator to a string, or calls a backend-prefixed method
// (OpenSVC*, K8S*, k8s*, OnPremise*, Localhost*, SlapOS*) through a selector.
//
// The counts are the inventory of the design document (section 1) plus the adapters and the
// backend files themselves. A new dispatch line anywhere fails the test; a line removed by a
// migration step fails it too, so the step lowers the count here in the same pull request
// and the list only ever shrinks. At the last step the list is the adapters and the
// registry alone.
//
// Measured at migration step 1: 710 lines in 75 files. The grep of the design document
// (227 lines) counts the type comparisons only; this measure adds the calls to the
// backend-prefixed methods, which are the dispatch the grep could not see (the 27 direct
// calls from server/ and mcp/, and the backends calling each other).
var orchestratorDispatchAllowed = map[string]int{
	// the interface, its registry and its adapters: the one place that may name a type
	"cluster/orchestrator_k8s.go":       18,
	"cluster/orchestrator_localhost.go": 1,  // the database stop no longer calls the on-premise one (plugins/orchestrators/onpremise); #2696: the backend in plugins/orchestrators/localhost
	"cluster/orchestrator_onpremise.go": 5,  // the database services moved to plugins/orchestrators/onpremise (section 17); the proxy services and onPremiseServices remain
	"cluster/orchestrator_opensvc.go":   50, // +3: the agent connection and the backend of the lifecycle actions (#2696, moved from prov_opensvc.go); +2: RenderDatabaseServiceDefinition, AppInstanceNodes (the action workflow's OpenSVC cases moved into the adapter); +1: AppServiceStopped; +1: AppConfigCurrent; +1: RemoveDatabaseBootstrapOption (#2636); +1: ServiceInstances (Vigie's state of a cluster); +4: the pool lists and the backend wrappers of the proxy and app renders (#2696, the render functions moved out of prov_opensvc_*.go)
	"cluster/orchestrator_proxmox.go":   2,  // step 3b: its Type(); the delivered orchestrator-proxmox of the VM creation
	"cluster/orchestrator_registry.go":  12, // step 3b: the proxmox case, serviceOrchestratorType; the script contract's case
	"cluster/orchestrator_script.go":    1,  // the script contract: the client's executable for type script, a delivered one otherwise
	// the backends themselves, until they move behind the adapters
	"cluster/prov_k8s_resize.go":         10,
	"cluster/prov_k8s.go":                2,
	"cluster/prov_k8s_db.go":             68, // develop at the 2026-11-23 merge (Kubernetes work landed after step 1); +1 the engines bundle's Kubernetes counterpart, called by the deployment builder itself (no switch on the type)
	"cluster/prov_k8s_jobs_key.go":       3,  // develop at the 2026-11-23 merge
	"cluster/prov_k8s_manifest.go":       2,
	"cluster/prov_k8s_prx.go":            18,
	"cluster/prov_onpremise_prx.go":      4,  // #2628: the shard proxy paths call the database functions that send nothing; section 17: through onPremiseServices
	"cluster/host_session.go":            2,  // section 17: the SSH session of every backend (OnPremiseGetSSHKey, OnPremiseConnect), cluster/hostsession
	"cluster/prov_host_guest.go":         4,  // #2624: a created VM's guest is reached with the on-premise SSH key and runner (OnPremiseGetSSHKey, OnPremiseSSHRun); #2641: proxyHostSuffix, the one formula of the proxies' names (moved here from three proxy constructors)
	"cluster/prov_opensvc.go":            5,  // #2696: the namespace, the nodes and the terminal moved to plugins/orchestrators/opensvc
	"cluster/prov_opensvc_app.go":        26, // #2696: the app lifecycle moved to plugins/orchestrators/opensvc; +2: the app maps marker (openSVCMarkAppMaps, OpenSVCAppConfigCurrent); +1: openSVCResizeAppDisk, moved from app_resize_disk.go (the app's live disk move is OpenSVC backend code)
	"cluster/prov_opensvc_db.go":         16, // #2696: the database lifecycle moved to plugins/orchestrators/opensvc
	"cluster/prov_opensvc_haproxy.go":    1,
	"cluster/prov_opensvc_prx.go":        7, // #2696: the proxy lifecycle moved to plugins/orchestrators/opensvc; #2691: the collector-API templates moved to the proxies (prx_<kind>_template.go)
	"cluster/prov_k8s_store.go":          3,
	"cluster/prov_opensvc_app_resize.go": 7, // moved out of the common code (ORCHESTRATOR_INTERFACE.md 15)
	"cluster/prov_opensvc_db_node.go":    3, // moved out of the common code (ORCHESTRATOR_INTERFACE.md 15)
	"cluster/prov_opensvc_prx_node.go":   1, // moved out of the common code (ORCHESTRATOR_INTERFACE.md 15)
	"cluster/prov_opensvc_resize.go":     5, // #2696: the keyword writes, the pg update and the volume resize moved to plugins/orchestrators/opensvc; moved out of the common code (ORCHESTRATOR_INTERFACE.md 15)
	"cluster/prov_opensvc_secret.go":     2, // moved out of the common code (ORCHESTRATOR_INTERFACE.md 15)
	// the dispatch sites of the inventory (design section 1), by file
	"cluster/cluster.go":                       1,
	"cluster/cluster_app.go":                   1,
	"cluster/cluster_chk.go":                   8,
	"cluster/prov_opensvc_compute_sensor.go":   1,
	"cluster/cluster_get.go":                   1,
	"cluster/cluster_sec_galera_sst.go":        1,
	"cluster/cluster_set.go":                   1,
	"cluster/configurator/configurator.go":     4,
	"cluster/configurator/configurator_get.go": 2, // isContainerOrchestrator, moved from distribution.go (#2684)
	"cluster/srv_job.go":                       1,
	"cluster/srv_job_backup.go":                1,
	"cluster/srv_volume_snapshot.go":           1, // OnPremiseConnect: the SSH session to the database host, as srv_job.go
	"mcp/tools_app.go":                         6,
	"server/api.go":                            1,
	"server/api_app.go":                        10,
	"server/api_cluster.go":                    3,
	"server/api_database.go":                   7,
	"server/api_proxy.go":                      2,
	"server/server.go":                         4,
	"server/server_child_cluster.go":           1,
	"server/server_secret_kv.go":               2,
	"server/server_selfservice.go":             3,
	"server/server_tty.go":                     5,
}

var backendMethodRe = regexp.MustCompile(`^(OpenSVC|K8S|k8s|OnPremise|Localhost|SlapOS)[A-Z]`)

// orchestratorDispatchLines returns the dispatch lines of one Go file, as distinct line numbers.
func orchestratorDispatchLines(t *testing.T, path string) map[int]bool {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	lines := map[int]bool{}
	mark := func(n ast.Node) { lines[fset.Position(n.Pos()).Line] = true }
	isConstOrchestrator := func(e ast.Expr) bool {
		sel, ok := e.(*ast.SelectorExpr)
		if !ok {
			return false
		}
		pkg, ok := sel.X.(*ast.Ident)
		return ok && pkg.Name == "config" && strings.HasPrefix(sel.Sel.Name, "ConstOrchestrator")
	}
	isProvOrchestrator := func(e ast.Expr) bool {
		sel, ok := e.(*ast.SelectorExpr)
		return ok && sel.Sel.Name == "ProvOrchestrator"
	}
	isString := func(e ast.Expr) bool {
		lit, ok := e.(*ast.BasicLit)
		return ok && lit.Kind == token.STRING
	}
	ast.Inspect(f, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.SelectorExpr:
			if isConstOrchestrator(x) {
				mark(x)
			}
		case *ast.BinaryExpr:
			if (x.Op == token.EQL || x.Op == token.NEQ) &&
				((isProvOrchestrator(x.X) && isString(x.Y)) || (isProvOrchestrator(x.Y) && isString(x.X))) {
				mark(x)
			}
		case *ast.CallExpr:
			if sel, ok := x.Fun.(*ast.SelectorExpr); ok && backendMethodRe.MatchString(sel.Sel.Name) {
				mark(x)
			}
		}
		return true
	})
	return lines
}

// orchestratorDispatchFiles lists the non-test Go files of the packages the lock covers.
func orchestratorDispatchFiles(t *testing.T) map[string]string {
	t.Helper()
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for _, dir := range []string{"cluster", "cluster/configurator", "server", "mcp"} {
		entries, err := os.ReadDir(filepath.Join(root, dir))
		if err != nil {
			t.Fatalf("read %s: %v", dir, err)
		}
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			files[dir+"/"+name] = filepath.Join(root, dir, name)
		}
	}
	return files
}

func TestNoOrchestratorDispatchOutsideRegistry(t *testing.T) {
	files := orchestratorDispatchFiles(t)
	counts := map[string]int{}
	for rel, path := range files {
		if n := len(orchestratorDispatchLines(t, path)); n > 0 {
			counts[rel] = n
		}
	}
	var problems []string
	for rel, got := range counts {
		want, ok := orchestratorDispatchAllowed[rel]
		switch {
		case !ok:
			problems = append(problems, fmt.Sprintf("%s: %d dispatch lines, not in the allowed list: route the operation through cluster.Orchestrator() instead of a switch on the type", rel, got))
		case got > want:
			problems = append(problems, fmt.Sprintf("%s: %d dispatch lines, %d allowed: a new switch on the orchestrator type was added", rel, got, want))
		case got < want:
			problems = append(problems, fmt.Sprintf("%s: %d dispatch lines, %d allowed: lower the allowed count in this pull request so the list keeps shrinking", rel, got, want))
		}
	}
	for rel, want := range orchestratorDispatchAllowed {
		if _, ok := files[rel]; !ok {
			problems = append(problems, fmt.Sprintf("%s: in the allowed list (%d) but no such file: remove it", rel, want))
		} else if _, ok := counts[rel]; !ok {
			problems = append(problems, fmt.Sprintf("%s: in the allowed list (%d) but has no dispatch line left: remove it", rel, want))
		}
	}
	sort.Strings(problems)
	for _, p := range problems {
		t.Error(p)
	}
	if testing.Verbose() {
		total := 0
		rels := make([]string, 0, len(counts))
		for rel := range counts {
			rels = append(rels, rel)
		}
		sort.Strings(rels)
		for _, rel := range rels {
			t.Logf("%-45s %d", rel, counts[rel])
			total += counts[rel]
		}
		t.Logf("total dispatch lines: %d in %d files", total, len(counts))
	}
}
