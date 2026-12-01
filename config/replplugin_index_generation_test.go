// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package config

import "testing"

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
