// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import "testing"

// The benchmark's steps: all (the default) prepares and runs, prepare loads only, run runs on the
// tables there; anything else is refused before anything starts.
func TestSysbenchSteps(t *testing.T) {
	for _, c := range []struct {
		in           string
		prepare, run bool
	}{{"", true, true}, {"all", true, true}, {"prepare", true, false}, {"run", false, true}} {
		p, r, err := SysbenchSteps(c.in)
		if err != nil || p != c.prepare || r != c.run {
			t.Errorf("%q: %v %v %v", c.in, p, r, err)
		}
	}
	if _, _, err := SysbenchSteps("cleanup"); err == nil {
		t.Fatal("an unknown step must be refused")
	}
}
