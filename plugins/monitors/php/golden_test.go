// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package php

import (
	"testing"

	"github.com/signal18/replication-manager/plugins/monitors"
	mt "github.com/signal18/replication-manager/plugins/monitors/monitortest"
)

func statusFrom(fpm *phpFPMStatus, why string, prev *monitors.Status) *monitors.Status {
	return mt.WithChecks(Monitor{}, phpStatusFrom(fpm, why, prev), prev)
}

// TestStatusGolden: what the check returns, per scenario (the golden recorded on develop before the move, #2702).
func TestStatusGolden(t *testing.T) {
	out := map[string]*monitors.Status{}
	// the pool status with a previous check, a status not served
	out["pool"] = statusFrom(&phpFPMStatus{Pool: "www", ProcessManager: "dynamic", StartSince: 100, AcceptedConn: 600, ListenQueue: 1, MaxListenQueue: 3, ListenQueueLen: 128, IdleProcesses: 0, ActiveProcesses: 8, TotalProcesses: 8, MaxActiveProcesses: 8, MaxChildrenReached: 3, SlowRequests: 2},
		"", &monitors.Status{CheckedAt: mt.PrevAt, Counters: map[string]int64{"uptime": 90, "accepted": 100, "max_children_reached": 1}})
	out["no_status"] = statusFrom(nil, "connection refused", nil)
	mt.CompareStatuses(t, out)
}
