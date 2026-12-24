// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// orchestratorPluginPrefix is the import path of the orchestrator backends (plugins/orchestrators/<name>).
const orchestratorPluginPrefix = "github.com/signal18/replication-manager/plugins/orchestrators/"

// orchestratorBackendAdapters is, for each backend moved to plugins/orchestrators/<name>, the one
// file of the cluster package allowed to import it: its adapter (ORCHESTRATOR_INTERFACE.md 17).
// The compiler keeps a backend from importing the cluster (the import cycle); this test keeps the
// common code from calling a backend's exported functions around the interface.
var orchestratorBackendAdapters = map[string]string{
	"localhost":  "cluster/orchestrator_seam_localhost.go",
	"onpremise":  "cluster/orchestrator_seam_onpremise.go",
	"opensvc":    "cluster/orchestrator_seam_opensvc.go",
	"slapos":     "cluster/orchestrator_seam_slapos.go",
	"script":     "cluster/orchestrator_seam_script.go",
	"kubernetes": "cluster/orchestrator_seam_k8s.go",
}

// TestOrchestratorBackendImportedByItsAdapterOnly: no non-test file of cluster, its subpackages,
// server or mcp imports a backend package, except that backend's adapter; and every moved backend
// is imported by its adapter.
func TestOrchestratorBackendImportedByItsAdapterOnly(t *testing.T) {
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	var problems []string
	for _, dir := range []string{"cluster", "server", "mcp"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			rel, _ := filepath.Rel(root, path)
			rel = filepath.ToSlash(rel)
			f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
			if err != nil {
				return err
			}
			for _, imp := range f.Imports {
				p, _ := strconv.Unquote(imp.Path.Value)
				if !strings.HasPrefix(p, orchestratorPluginPrefix) {
					continue
				}
				name := strings.SplitN(strings.TrimPrefix(p, orchestratorPluginPrefix), "/", 2)[0]
				if orchestratorBackendAdapters[name] == rel {
					seen[name] = true
					continue
				}
				problems = append(problems, rel+" imports "+p+": call the backend through cluster.Orchestrator(), its adapter is "+orchestratorBackendAdapters[name])
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for name, adapter := range orchestratorBackendAdapters {
		if !seen[name] {
			problems = append(problems, adapter+" does not import "+orchestratorPluginPrefix+name)
		}
	}
	sort.Strings(problems)
	for _, p := range problems {
		t.Error(p)
	}
}
