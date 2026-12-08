// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import "testing"

// A CDC plugin is paused when its source is gone (none, failed, refusing its credentials), never
// while it is only suspect: a 2 s DNS timeout on a test cluster's master stopped every index of its
// child and dropped the versions they were building (08/12).
func TestReplSourceLost(t *testing.T) {
	if !replSourceLost(nil) {
		t.Fatal("no source: lost")
	}
	for st, lost := range map[string]bool{stateMaster: false, stateSuspect: false, stateFailed: true, stateErrorAuth: true} {
		if got := replSourceLost(&ServerMonitor{State: st}); got != lost {
			t.Errorf("%s: lost %v, want %v", st, got, lost)
		}
	}
}
