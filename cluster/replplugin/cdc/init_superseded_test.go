// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"testing"

	"github.com/signal18/replication-manager/cluster/replplugin/wire"
)

// A live-stream init part whose init the capture builds again as a version beside it is skipped;
// a version's own applier, an init with no version beside it, or a fresh feed whose first version
// is the live stream itself, never.
func TestInitSuperseded(t *testing.T) {
	c := &capture{state: wire.State{Stream: "live0000000000000000000000000000"}}
	in := &wire.InitPart{Index: "sales@1", Schema: "dwh", Table: "sales"}
	key := wire.InitKey(in.Index, in.Schema, in.Table)
	a := &applier{superseded: c.versionBuiltBeside}
	if a.initSuperseded(in) {
		t.Fatal("no version: applied")
	}
	c.state.Versions = map[string]string{key: c.state.Stream}
	c.noteBesides()
	if a.initSuperseded(in) {
		t.Fatal("the live stream is the version (a fresh feed): applied")
	}
	c.state.Versions[key] = "a62c19e655a0448bb8d9cf28ae67fc85"
	c.noteBesides()
	if !a.initSuperseded(in) {
		t.Fatal("a version beside the live stream: the live parts are skipped")
	}
	// the in-place init's parts carry the id of the definition they were read with
	if !a.initSuperseded(&wire.InitPart{Index: "sales@0", Schema: "dwh", Table: "sales"}) {
		t.Fatal("another definition of the same index: superseded too")
	}
	if a.initSuperseded(&wire.InitPart{Index: "other@1", Schema: "dwh", Table: "sales"}) {
		t.Fatal("another index: applied")
	}
	if (&applier{superseded: c.versionBuiltBeside, versionUUID: "a62c19e655a0448bb8d9cf28ae67fc85"}).initSuperseded(in) {
		t.Fatal("the version's own applier never skips")
	}
}

// The core tells the destination the tables an init part loads (tracked state), so a process
// restarted in the middle of an init writes them as the one that made them: Manticore without the
// key deletes and id lookups.
func TestMarkInitTables(t *testing.T) {
	m := &Manticore{}
	a := &applier{dest: m}
	a.markInitTables([]wire.TableFiles{{Table: "sales_0123456789abcdef0123456789abcdef"}})
	if !m.isFresh("sales_0123456789abcdef0123456789abcdef") || m.isFresh("sales") {
		t.Fatal("the init's table marked, only it")
	}
}
