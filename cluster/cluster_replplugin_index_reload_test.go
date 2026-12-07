// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"errors"
	"slices"
	"testing"

	"github.com/signal18/replication-manager/config"
)

// A Reload looks for the tables the index writes on its child: one gone (the child reprovisioned)
// makes the reload a rebuild from scratch; an unknown answer never does.
func TestReplPluginIndexTablesGone(t *testing.T) {
	have := map[string]bool{"dwh.sales": true, "dwh.orders2": true, "dwh.items": true}
	exists := func(schema, table string) (bool, error) { return have[schema+"."+table], nil }
	cases := []struct {
		name string
		e    config.ReplicationPluginIndex
		want []string
	}{
		{"index there", config.ReplicationPluginIndex{SlaveSchema: "dwh", SlaveTable: "sales"}, nil},
		{"index gone", config.ReplicationPluginIndex{SlaveSchema: "dwh", SlaveTable: "orders"}, []string{"orders"}},
		// a slice writes <t>_s<n>: the front there, its own table gone
		{"slice gone", config.ReplicationPluginIndex{SlaveSchema: "dwh", SlaveTable: "orders2", Slice: 1}, []string{"orders2_s1"}},
		{"table mode", config.ReplicationPluginIndex{SlaveSchema: "dwh", Mode: "table", Tables: []string{"app.items", "app.stock", "app.*"}}, []string{"stock"}},
		{"table mode renamed", config.ReplicationPluginIndex{SlaveSchema: "dwh", Mode: "table", Tables: []string{"app.stock"}, SlaveTable: "items"}, nil},
		{"no schema", config.ReplicationPluginIndex{SlaveTable: "orders"}, nil},
	}
	for _, c := range cases {
		if got := tablesGone(c.e, exists); !slices.Equal(got, c.want) {
			t.Errorf("%s: gone %v, want %v", c.name, got, c.want)
		}
	}
	failing := func(string, string) (bool, error) { return false, errors.New("no session") }
	if got := tablesGone(config.ReplicationPluginIndex{SlaveSchema: "dwh", SlaveTable: "orders"}, failing); len(got) != 0 {
		t.Errorf("an unknown answer is never gone: %v", got)
	}
}

// An index written into an app (ClickHouse): its tables are the app's, never looked for on the
// child's master, so its reload is a version beside the live table.
func TestReplPluginIndexTablesGoneApp(t *testing.T) {
	cl := &Cluster{}
	if got := cl.replPluginIndexTablesGone(config.ReplicationPluginIndex{SlaveSchema: "dwh", SlaveTable: "sales", TargetEngine: "clickhouse", TargetApp: "clickhouse1"}); got != nil {
		t.Fatalf("%v", got)
	}
}
