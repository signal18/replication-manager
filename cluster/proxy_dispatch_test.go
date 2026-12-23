package cluster

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// The lock of the proxy interface (#2688): the files that may still assert a concrete proxy
// type (pri.(*ProxySQLProxy), case *HaproxyProxy...), and how many lines of each do. The common
// code asks for a capability (prx_capability.go), never for a kind. A new assertion anywhere
// fails the test; one removed fails it too, so the count is lowered in the same pull request.
var proxyTypeAssertAllowed = map[string]int{
	// the backends' proxy provisioning: generic in the next step (proxies describe themselves)
	"cluster/prov_onpremise_prx.go": 11,
	// left to the pending on-premise HAProxy pull request (#2659)
	"cluster/prov_host_guest.go": 1,
	// inside the proxy implementations: a kind finding its own siblings
	"cluster/prx_mariadbshardproxy.go": 3,
	// the sharding proxy's API handlers (a qualified *cluster.MariadbShardProxy, counted since the
	// lock also reads the selector form): they go with the sharding proxy's move
	"server/api_cluster.go": 3,
	// not moved, for the maintainer (#2688): two assertions on the base *Proxy that never match
	// (no proxy is a bare *Proxy, #2690)
	"cluster/cluster_has.go":     1,
	"cluster/srv_log_plugins.go": 1,
}

var concreteProxyTypes = map[string]bool{
	"Proxy": true, "ProxySQLProxy": true, "HaproxyProxy": true, "MaxscaleProxy": true, "MariadbShardProxy": true,
	"SphinxProxy": true, "MyProxyProxy": true, "ConsulProxy": true, "ExternalProxy": true, "ProxyJanitor": true,
}

// isConcreteProxyStar: *ProxySQLProxy, or *maxscale.MaxscaleProxy for a proxy moved under
// plugins/proxies (the cluster package cannot import it; the server and mcp packages could).
func isConcreteProxyStar(e ast.Expr) bool {
	st, ok := e.(*ast.StarExpr)
	if !ok {
		return false
	}
	switch x := st.X.(type) {
	case *ast.Ident:
		return concreteProxyTypes[x.Name]
	case *ast.SelectorExpr:
		return concreteProxyTypes[x.Sel.Name]
	}
	return false
}

func proxyTypeAssertLines(t *testing.T, path string) int {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	lines := map[int]bool{}
	ast.Inspect(f, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.TypeAssertExpr:
			if x.Type != nil && isConcreteProxyStar(x.Type) {
				lines[fset.Position(x.Pos()).Line] = true
			}
		case *ast.TypeSwitchStmt:
			for _, c := range x.Body.List {
				for _, e := range c.(*ast.CaseClause).List {
					if isConcreteProxyStar(e) {
						lines[fset.Position(e.Pos()).Line] = true
					}
				}
			}
		}
		return true
	})
	return len(lines)
}

func TestNoConcreteProxyTypeOutsideItsImplementation(t *testing.T) {
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	for _, dir := range []string{"cluster", "server", "mcp"} {
		entries, err := os.ReadDir(filepath.Join(root, dir))
		if err != nil {
			t.Fatalf("read %s: %v", dir, err)
		}
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			if n := proxyTypeAssertLines(t, filepath.Join(root, dir, name)); n > 0 {
				counts[dir+"/"+name] = n
			}
		}
	}
	var problems []string
	for rel, got := range counts {
		want, ok := proxyTypeAssertAllowed[rel]
		switch {
		case !ok:
			problems = append(problems, rel+": asserts a concrete proxy type: ask for a capability (prx_capability.go) instead")
		case got != want:
			problems = append(problems, rel+": the count of concrete proxy type assertions changed: lower the allowed count, never raise it")
		}
	}
	for rel := range proxyTypeAssertAllowed {
		if _, ok := counts[rel]; !ok {
			problems = append(problems, rel+": in the allowed list but asserts no concrete proxy type any more: remove it")
		}
	}
	sort.Strings(problems)
	for _, p := range problems {
		t.Error(p)
	}
}
