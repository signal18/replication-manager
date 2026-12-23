// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"testing"

	"github.com/signal18/replication-manager/plugins/replication/wire"
)

// A changed index keeps its live definition computed until its new version is switched in; an
// unchanged one, a new one and a table-mode one are not doubled.
func TestLiveIndexesReplaced(t *testing.T) {
	live := []wire.Index{{Name: "a", SQL: "SELECT 1", Schema: "d", Table: "a"}, {Name: "b", SQL: "SELECT 2", Schema: "d", Table: "b"}, {Name: "c", Mode: wire.IndexModeTable, Tables: []string{"s.t"}}}
	cfg := []wire.Index{{Name: "a", SQL: "SELECT 1 WHERE 1", Schema: "d", Table: "a"}, live[1], {Name: "n", SQL: "SELECT 3", Schema: "d", Table: "n"}, {Name: "c", Mode: wire.IndexModeTable, Tables: []string{"s.u"}}}
	old := liveIndexesReplaced(live, cfg)
	if len(old) != 1 || old[0].SQL != "SELECT 1" {
		t.Fatal(old)
	}
	if len(liveIndexesReplaced(nil, cfg)) != 0 {
		t.Fatal("no live definitions recorded: none")
	}
}

// A version is made in the index's shadow-reload-engine when set, else in its target engine; a
// table that is not a version always in the target engine.
func TestLoadEngine(t *testing.T) {
	idx := wire.Index{TargetEngine: "Aria", ShadowReloadEngine: "InnoDB"}
	if loadEngine(idx, true) != "InnoDB" || loadEngine(idx, false) != "Aria" || loadEngine(wire.Index{TargetEngine: "Aria"}, true) != "Aria" {
		t.Fatal(loadEngine(idx, true), loadEngine(idx, false))
	}
}
