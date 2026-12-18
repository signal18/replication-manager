// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package textdist

import "testing"

func TestDistance(t *testing.T) {
	cases := []struct {
		a, b string
		max  int
		want int
	}{
		{"application", "application", 2, 0},
		{"appllication", "application", 2, 1}, // a letter doubled
		{"aplication", "application", 2, 1},   // a letter missing
		{"applicaiton", "application", 2, 1},  // two letters swapped
		{"applcaiton", "application", 2, 2},
		{"cluster", "clsuter", 1, 1},
		{"cluster", "server", 2, 3}, // over max: max+1
		{"créer", "creer", 1, 1},    // runes, not bytes
		{"a", "abcdef", 2, 3},       // the lengths alone are too far apart
		{"", "", 0, 0},
	}
	for _, c := range cases {
		if got := Distance(c.a, c.b, c.max); got != c.want {
			t.Errorf("Distance(%q, %q, %d) = %d, want %d", c.a, c.b, c.max, got, c.want)
		}
	}
	if !Within("appllication", "application", 1) || Within("cluster", "server", 2) {
		t.Error("Within")
	}
}

func TestTolerance(t *testing.T) {
	for w, want := range map[string]int{"app": 0, "apps": 0, "aider": 1, "cluster": 1, "appllication": 2, "nouvelle": 2} {
		if got := Tolerance(w); got != want {
			t.Errorf("Tolerance(%q) = %d, want %d", w, got, want)
		}
	}
}
