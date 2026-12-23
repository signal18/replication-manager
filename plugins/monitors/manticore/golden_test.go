// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package manticore

import (
	"testing"

	"github.com/signal18/replication-manager/plugins/monitors"
	mt "github.com/signal18/replication-manager/plugins/monitors/monitortest"
)

func statusFrom(s map[string]string, ntables int, names []string, per map[string]map[string]string, prev *monitors.Status) *monitors.Status {
	return mt.WithChecks(Monitor{}, manticoreStatusFrom(s, ntables, names, per, prev), prev)
}

// TestStatusGolden: what the check returns, per scenario (the golden recorded on develop before the move, #2702).
func TestStatusGolden(t *testing.T) {
	out := map[string]*monitors.Status{}
	// the rate from a previous check, and a first check
	ms := map[string]string{"version": "13.2.3 bd8f8a5c@25100822", "uptime": "100", "connections": "7", "queries": "1000"}
	per := map[string]map[string]string{"sales": {"indexed_documents": "211985593", "disk_bytes": "1000", "ram_bytes": "10"}}
	out["with_prev"] = statusFrom(ms, 1, []string{"sales"}, per, &monitors.Status{CheckedAt: mt.PrevAt, Counters: map[string]int64{"uptime": 90, "queries": 500}})
	out["first"] = statusFrom(ms, 3, []string{"sales"}, per, nil)
	gprev := &monitors.Status{CheckedAt: mt.PrevAt, Counters: map[string]int64{"uptime": 90, "queries": 500, "cmds": 10}}
	out["graphs_full"] = statusFrom(map[string]string{"version": "13", "uptime": "100", "connections": "7", "queries": "1000"}, 1, []string{"s"},
		map[string]map[string]string{"s": {"indexed_documents": "1", "disk_bytes": "2", "ram_bytes": "3"}}, gprev)
	mt.CompareStatuses(t, out)
}
