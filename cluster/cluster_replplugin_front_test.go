// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"testing"

	"github.com/signal18/replication-manager/config"
)

// The tables several sliced indexes fill, each with its slices in order; an index alone or a copy
// makes no front. A front reads through one connection key per slice, at most the server's DBU.
func TestSharedFrontGroups(t *testing.T) {
	g := sharedFrontGroups([]config.ReplicationPluginIndex{
		{Name: "b", SlaveSchema: "dwh", SlaveTable: "sales", Slice: 9},
		{Name: "alone", SlaveSchema: "dwh", SlaveTable: "orders"},
		{Name: "a", SlaveSchema: "DWH", SlaveTable: "Sales", Slice: 2},
		{Name: "copy", Mode: "table", Tables: []string{"app.x"}, SlaveSchema: "dwh", Slice: 3},
	})
	if len(g) != 1 || len(g[0].slices) != 2 || g[0].slices[0].Name != "a" || g[0].slices[1].Name != "b" {
		t.Fatalf("%+v", g)
	}
	for _, c := range []struct{ n, dbu, want int }{{2, 8, 2}, {5, 2, 2}, {3, 0, 1}, {0, 4, 1}} {
		if got := frontKeys(c.n, c.dbu); got != c.want {
			t.Fatalf("%d slices, %d DBU: %d keys", c.n, c.dbu, got)
		}
	}
}
