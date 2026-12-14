// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"strings"
	"testing"
)

// #2544: a standby runs the extra-master branch while the active switches over. Outside a split brain
// ERR00063 and the branch's lines name neither a split brain nor a rejoin; in split brain they are as before.
func TestExtraMasterWordsOutsideSplitBrain(t *testing.T) {
	c := &Cluster{}
	for _, w := range []string{c.extraMasterDesc(), "Re-designating real master b:3306" + c.afterSplitBrain() + " (was stale a:3306)"} {
		if strings.Contains(w, "split") || strings.Contains(w, "rejoin") {
			t.Fatalf("outside split brain: %q", w)
		}
	}
	c.IsSplitBrain = true
	if c.extraMasterDesc() != clusterError["ERR00063"] || c.afterSplitBrain() != " after split-brain" {
		t.Fatalf("in split brain the words are unchanged: %q, %q", c.extraMasterDesc(), c.afterSplitBrain())
	}
}
