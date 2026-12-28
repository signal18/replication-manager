// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package memcached

import (
	"bufio"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/plugins/monitors"
	mt "github.com/signal18/replication-manager/plugins/monitors/monitortest"
)

func statusFrom(s map[string]string, prev *monitors.Status) *monitors.Status {
	return mt.WithChecks(Monitor{}, statusFromStats(s, prev), prev)
}

// TestStatusGolden: what the check returns, per scenario (the golden recorded on develop before the move, #2702).
func TestStatusGolden(t *testing.T) {
	out := map[string]*monitors.Status{}
	// a first check, then evictions while full, and a whole check
	stats := "STAT version 1.6.32\r\nSTAT uptime 100\r\nSTAT bytes 95\r\nSTAT limit_maxbytes 100\r\nSTAT evictions 7\r\nSTAT curr_connections 2\r\nSTAT max_connections 4096\r\nSTAT get_hits 3\r\nSTAT get_misses 1\r\nSTAT cmd_get 4\r\nSTAT cmd_set 6\r\nSTAT rejected_connections 0\r\nSTAT listen_disabled_num 0\r\nEND\r\n"
	s, err := ReadStats(bufio.NewReader(strings.NewReader(stats)))
	if err != nil {
		t.Fatal(err)
	}
	first := statusFrom(s, nil)
	out["first"] = first
	prev := *first
	prev.CheckedAt = mt.PrevAt
	s2 := map[string]string{}
	for k, v := range s {
		s2[k] = v
	}
	s2["evictions"], s2["uptime"], s2["cmd_get"], s2["rejected_connections"] = "9", "110", "104", "2"
	out["evicting"] = statusFrom(s2, &prev)
	mcHost, mcPort := mt.Memcached(t, stats)
	out["check"] = mt.Check(t, Monitor{}, monitors.Target{Host: mcHost, Port: mcPort})
	gprev := &monitors.Status{CheckedAt: mt.PrevAt, Counters: map[string]int64{"uptime": 90, "queries": 500, "cmds": 10}}
	out["graphs_full"] = statusFrom(map[string]string{"version": "1.6", "uptime": "100", "curr_items": "1", "curr_connections": "2", "evictions": "0",
		"get_hits": "5", "get_misses": "1", "bytes": "10", "limit_maxbytes": "100", "cmd_get": "20", "cmd_set": "10"}, gprev)
	mt.CompareStatuses(t, out)
}
