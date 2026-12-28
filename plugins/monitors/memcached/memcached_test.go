// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package memcached

import (
	"bufio"
	"strings"
	"testing"
	"time"

	"github.com/signal18/replication-manager/plugins/monitors"
)

func TestMemcachedStatus(t *testing.T) {
	s, err := ReadStats(bufio.NewReader(strings.NewReader("STAT version 1.6.32\r\nSTAT uptime 100\r\nSTAT bytes 95\r\nSTAT limit_maxbytes 100\r\nSTAT evictions 7\r\nSTAT curr_connections 2\r\nSTAT max_connections 4096\r\nSTAT get_hits 3\r\nSTAT get_misses 1\r\nSTAT cmd_get 4\r\nSTAT cmd_set 6\r\nSTAT rejected_connections 0\r\nSTAT listen_disabled_num 0\r\nEND\r\n")))
	if err != nil {
		t.Fatal(err)
	}
	st := statusFrom(s, nil)
	if st.Version != "1.6.32" || st.Values["hit_ratio"] != "75.0" || st.Values["memory_pct"] != "95.0" || len(st.Findings) != 0 {
		t.Fatalf("first check: %+v", st)
	}
	st.CheckedAt = time.Now()
	s["evictions"], s["uptime"], s["cmd_get"] = "9", "110", "104"
	st2 := statusFrom(s, st)
	if _, ok := findingKeys(st2)[monitors.ErrMemory]; !ok || st2.Values["ops_per_sec"] != "10" {
		t.Fatalf("evictions while full must open APPERR016, ops/s from the delta: %+v", st2)
	}
}

func findingKeys(st *monitors.Status) map[string]monitors.Finding {
	out := map[string]monitors.Finding{}
	for _, f := range st.Findings {
		out[f.Key] = f
	}
	return out
}
