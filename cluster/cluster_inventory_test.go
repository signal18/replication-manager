package cluster

import "testing"

// TestMergeInventoryAgents: an agent serving several clusters is one row, its clusters listed.
func TestMergeInventoryAgents(t *testing.T) {
	rows := MergeInventoryAgents([]InventoryItem{
		{Cluster: "b", Kind: InventoryKindAgent, Host: "node1", Name: "node1"},
		{Cluster: "a", Kind: InventoryKindAgent, Host: "node1", Name: "node1"},
		{Cluster: "a", Kind: InventoryKindAgent, Host: "node0", Name: "node0"},
	})
	if len(rows) != 2 || rows[0].Host != "node0" || rows[1].Host != "node1" || rows[1].Cluster != "a, b" {
		t.Fatalf("merged agents: %+v", rows)
	}
}
