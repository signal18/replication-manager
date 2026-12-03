// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package regtest

import "testing"

// An index-mode child (the PostgreSQL child) is fed by its replication plugin only: the child
// creation check never waits for a native channel it cannot have.
func TestChildHasNativeChannel(t *testing.T) {
	cases := []struct {
		extra map[string]any
		want  bool
	}{
		{nil, true},
		{map[string]any{"destination": "repl-mariadb-columnstore-cdc", "tables": "s.*"}, true},
		{map[string]any{"destination": "repl-mariadb-postgresql-cdc", "mode": "index"}, false},
	}
	for _, c := range cases {
		if got := childHasNativeChannel(c.extra); got != c.want {
			t.Errorf("childHasNativeChannel(%v) = %v, want %v", c.extra, got, c.want)
		}
	}
}
