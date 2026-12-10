// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package config

import (
	"strings"
	"testing"
)

// An index added gets a generation; replaced, it keeps it; removed and added again with the same
// definition, it gets a new one (a new index for the plugin, its init runs again).
func TestReplicationPluginIndexGeneration(t *testing.T) {
	conf := &Config{}
	idx := ReplicationPluginIndex{Name: "sales", SQL: "SELECT a FROM s.t", SlaveSchema: "dwh", SlaveTable: "sales"}
	if err := conf.PutReplicationPluginIndex(idx); err != nil {
		t.Fatal(err)
	}
	g1 := conf.ReplicationPluginIndexList()[0].Generation
	idx.Generation = 42 // never the caller's
	if err := conf.PutReplicationPluginIndex(idx); err != nil {
		t.Fatal(err)
	}
	if g := conf.ReplicationPluginIndexList()[0].Generation; g1 == 0 || g != g1 {
		t.Fatalf("replaced: %d, added: %d", g, g1)
	}
	conf.DeleteReplicationPluginIndex("sales")
	if err := conf.PutReplicationPluginIndex(idx); err != nil {
		t.Fatal(err)
	}
	if g := conf.ReplicationPluginIndexList()[0].Generation; g == g1 || g == 42 {
		t.Fatalf("added again: %d, first: %d", g, g1)
	}
}

// doc-id: on for an index added (index mode), kept when the index is replaced without saying,
// changed when said, none for a table copy; saved in the TOML (it is part of the index's id).
func TestReplicationPluginIndexDocID(t *testing.T) {
	conf := &Config{}
	idx := ReplicationPluginIndex{Name: "sales", SQL: "SELECT a FROM s.t", SlaveSchema: "dwh", SlaveTable: "sales"}
	if err := conf.PutReplicationPluginIndex(idx); err != nil {
		t.Fatal(err)
	}
	if d := conf.ReplicationPluginIndexList()[0].DocID; d == nil || !*d {
		t.Fatalf("added: %v", d)
	}
	if err := conf.PutReplicationPluginIndex(idx); err != nil {
		t.Fatal(err)
	}
	if d := conf.ReplicationPluginIndexList()[0].DocID; d == nil || !*d {
		t.Fatalf("replaced without saying: %v", d)
	}
	off := false
	idx.DocID = &off
	if err := conf.PutReplicationPluginIndex(idx); err != nil {
		t.Fatal(err)
	}
	if d := conf.ReplicationPluginIndexList()[0].DocID; d == nil || *d {
		t.Fatalf("turned off: %v", d)
	}
	out, err := conf.ReplicationPluginIndexesToml("c1")
	if err != nil || !strings.Contains(out, "doc-id = false") {
		t.Fatalf("%v\n%s", err, out)
	}
	if err := conf.PutReplicationPluginIndex(ReplicationPluginIndex{Name: "logs", Mode: "table", Tables: []string{"s.t"}, SlaveSchema: "dwh"}); err != nil {
		t.Fatal(err)
	}
	for _, e := range conf.ReplicationPluginIndexList() {
		if e.Name == "logs" && e.DocID != nil {
			t.Fatalf("a table copy has no document id: %v", *e.DocID)
		}
	}
}

// A Manticore index names its app, keeps its document id and may be partitioned; target-app is
// saved in the TOML.
func TestReplicationPluginIndexManticore(t *testing.T) {
	conf := &Config{}
	idx := ReplicationPluginIndex{Name: "sales_mt", SQL: "SELECT a FROM s.t", SlaveSchema: "dwh", SlaveTable: "sales_mt", TargetEngine: "Manticore"}
	if err := conf.PutReplicationPluginIndex(idx); err == nil || !strings.Contains(err.Error(), "target-app") {
		t.Fatalf("no app: %v", err)
	}
	off := false
	idx.TargetApp, idx.DocID = "manticore1", &off
	if err := conf.PutReplicationPluginIndex(idx); err == nil || !strings.Contains(err.Error(), "doc-id") {
		t.Fatalf("doc-id off: %v", err)
	}
	idx.DocID = nil
	if err := conf.PutReplicationPluginIndex(idx); err != nil {
		t.Fatal(err)
	}
	// partitioned: one real-time table per partition (its purge not built yet)
	idx.PartitionColumn, idx.PartitionPeriod = "a", "25"
	if err := conf.PutReplicationPluginIndex(idx); err != nil {
		t.Fatalf("partitioned: %v", err)
	}
	idx.PartitionPurgeAfterDays = 30
	if err := conf.PutReplicationPluginIndex(idx); err == nil || !strings.Contains(err.Error(), "purge") {
		t.Fatalf("purge: %v", err)
	}
	idx.PartitionPurgeAfterDays = 0
	if out, err := conf.ReplicationPluginIndexesToml("c1"); err != nil || !strings.Contains(out, `target-app = "manticore1"`) {
		t.Fatalf("%v\n%s", err, out)
	}
}
