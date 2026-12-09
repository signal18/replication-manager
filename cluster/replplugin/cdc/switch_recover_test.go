// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/cluster/replplugin/wire"
)

// A switch the target ran (the version's switched mark, the publisher's current mark on it) that the
// reader's applied state does not record: the reader adopts the version as current, reads its path
// from the switch, clears the reload-required note and the abandon mark an earlier run wrote, so the
// publisher's writes into the path are accepted again (the ClickHouse loop of 07/12-09/12).
func TestAdoptRecordedSwitch(t *testing.T) {
	dir := t.TempDir()
	root := &diskQueue{dir: dir}
	idx := wire.Index{Name: "sales_ch", SQL: "SELECT 1", Schema: "dwh", Table: "sales_ch"}
	id := indexID(idx)
	const old, nu = "2b37711f4aa844ccad67d810b81f4df8", "d45e0da9936a4da9b56f049513cf534f"
	if err := root.PutMark(wire.StreamCurrentMark, wire.StreamCurrent{UUID: nu}); err != nil {
		t.Fatal(err)
	}
	sub, _ := root.Sub(nu)
	ss := sub.(SubStreamer)
	if err := ss.PutMark(VersionSwitchedMark, versionSwitched{UUID: nu, GTID: "0-1-338", Seq: 21}); err != nil {
		t.Fatal(err)
	}
	if err := ss.PutMark(VersionAbandonedMark, versionAbandoned{UUID: nu, Reason: "interrupted"}); err != nil {
		t.Fatal(err)
	}
	a := &applier{tr: root, cfg: wire.Config{Indexes: []wire.Index{idx}}}
	done := wire.Applied{Seq: 22, GTID: "0-1-338", Stream: old,
		ReloadRequired: map[string]string{"sales_ch": "version " + nu + " interrupted"},
		Versions:       map[string]*wire.IndexVersions{"dwh.sales_ch": {Schema: "dwh", Table: "sales_ch", Current: &wire.IndexVersion{UUID: old, Table: "sales_ch", Index: id}}}}
	applied := filepath.Join(dir, "applied.json")
	changed, err := a.adoptRecordedSwitch(&done, applied)
	if err != nil || !changed {
		t.Fatalf("%v %v", changed, err)
	}
	if done.Stream != nu || done.Seq != 21 || done.Versions["dwh.sales_ch"].Current.UUID != nu || len(done.ReloadRequired) != 0 {
		t.Fatalf("%+v %+v", done, done.Versions["dwh.sales_ch"].Current)
	}
	if hasMark(sub, VersionAbandonedMark) {
		t.Fatal("abandon mark kept")
	}
	back, err := readApplied(applied)
	if err != nil || back.Stream != nu {
		t.Fatalf("%v %+v", err, back)
	}
	// once recorded, nothing more to do
	if changed, err := a.adoptRecordedSwitch(&done, applied); err != nil || changed {
		t.Fatal("adopted twice")
	}
	// a building version the mark switched in is promoted, not dropped
	done2 := wire.Applied{Seq: 5, Stream: old, Versions: map[string]*wire.IndexVersions{"dwh.sales_ch": {Schema: "dwh", Table: "sales_ch",
		Current: &wire.IndexVersion{UUID: old, Table: "sales_ch", Index: id}, Building: &wire.IndexVersion{UUID: nu, Table: "sales_ch_" + nu, Index: id, Sub: true}}}}
	if changed, err := a.adoptRecordedSwitch(&done2, applied); err != nil || !changed {
		t.Fatal(err)
	}
	vs := done2.Versions["dwh.sales_ch"]
	if vs.Building != nil || vs.Current.UUID != nu || !strings.EqualFold(vs.Current.Table, "sales_ch") {
		t.Fatalf("%+v %+v", vs.Current, vs.Building)
	}
}
