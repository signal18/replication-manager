// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"strings"
	"sync"
)

// A tag added or dropped changes the generated configuration; until the server runs it, its deployed
// configuration still holds the old values, and the delta (02_delta.cnf: deployed values that differ
// from the generated configuration) kept them: read after the tags' files at the next start, it put
// the old value back and the tag never took effect (dev4-dwh 01/12: the localinfile tag added, its
// local-infile=1 overridden by local_infile=0 from the delta, DuckDB's loads refused with error
// 4166). The variables of a tag that changed are a pending change on each server: the delta leaves
// them out until the server's deployed configuration agrees with the generated one (they are no
// longer in its delta), then they are its own again. An operator's value of such a variable is kept
// through 01_preserved.cnf, as for a dropped tag (#1976).

// pendingTagVars are a server's variables of a tag that changed, not converged yet (lower case,
// dashes as underscores, no loose_ prefix).
type pendingTagVars struct {
	mu    sync.Mutex
	names map[string]bool
}

// cnfVarKey is a variable name as the delta and the tags compare it.
func cnfVarKey(name string) string {
	n := strings.ToLower(strings.TrimSpace(name))
	n = strings.ReplaceAll(n, "-", "_")
	n = strings.TrimPrefix(n, "loose_")
	return n
}

// tagCnfVariables are the variables a tag's file sets ("name = value" lines, comments and sections
// left out).
func tagCnfVariables(cnf string) []string {
	var out []string
	for _, line := range strings.Split(cnf, "\n") {
		l := strings.TrimSpace(line)
		if l == "" || strings.HasPrefix(l, "#") || strings.HasPrefix(l, ";") || strings.HasPrefix(l, "[") || strings.HasPrefix(l, "!") {
			continue
		}
		name, _, _ := strings.Cut(l, "=")
		if k := cnfVarKey(name); k != "" {
			out = append(out, k)
		}
	}
	return out
}

// markTagChanged marks the variables of tag pending on every server of the cluster.
func (cluster *Cluster) markTagChanged(tag string) {
	names := tagCnfVariables(cluster.Configurator.GetTagMyCnf(tag))
	if len(names) == 0 {
		return
	}
	for _, srv := range cluster.Servers {
		if srv == nil {
			continue
		}
		srv.pendingTag.mu.Lock()
		if srv.pendingTag.names == nil {
			srv.pendingTag.names = map[string]bool{}
		}
		for _, n := range names {
			srv.pendingTag.names[n] = true
		}
		srv.pendingTag.mu.Unlock()
	}
}

// pendingTagFilter is the set of the server's pending tag variables still in its delta, the others
// (converged: no longer differing) dropped; nil when none.
func (server *ServerMonitor) pendingTagFilter(inDelta map[string]bool) map[string]bool {
	server.pendingTag.mu.Lock()
	defer server.pendingTag.mu.Unlock()
	if len(server.pendingTag.names) == 0 {
		return nil
	}
	for n := range server.pendingTag.names {
		if !inDelta[n] {
			delete(server.pendingTag.names, n)
		}
	}
	if len(server.pendingTag.names) == 0 {
		return nil
	}
	out := make(map[string]bool, len(server.pendingTag.names))
	for n := range server.pendingTag.names {
		out[n] = true
	}
	return out
}
