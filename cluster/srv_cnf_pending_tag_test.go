// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"strings"
	"testing"
)

// A tag's variables (its file's lines, names compared as the delta does) are pending on a server
// until they no longer differ there: then they leave the pending set.
func TestPendingTagVariables(t *testing.T) {
	got := tagCnfVariables("# mariadb_command: SET GLOBAL local_infile =1;\n[mariadb]\nlocal-infile=1\nloose_rocksdb_block_size = 16384\n")
	if strings.Join(got, ",") != "local_infile,rocksdb_block_size" {
		t.Fatalf("%v", got)
	}
	sv := &ServerMonitor{}
	sv.pendingTag.names = map[string]bool{"local_infile": true, "rocksdb_block_size": true}
	f := sv.pendingTagFilter(map[string]bool{"local_infile": true})
	if !f["local_infile"] || f["rocksdb_block_size"] {
		t.Fatalf("still differing stays pending, converged leaves: %v", f)
	}
	if f := sv.pendingTagFilter(map[string]bool{}); f != nil {
		t.Fatalf("all converged: %v", f)
	}
	if cnfVarKey("Loose-Local-Infile") != "local_infile" {
		t.Fatal(cnfVarKey("Loose-Local-Infile"))
	}
}
