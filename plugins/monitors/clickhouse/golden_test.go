// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package clickhouse

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/plugins/monitors"
	mt "github.com/signal18/replication-manager/plugins/monitors/monitortest"
)

// statusFrom: the status of a row with the findings of its checks, as a whole check returns it.
func statusFrom(row map[string]string) *monitors.Status {
	return mt.WithChecks(Monitor{}, clickhouseStatusFrom(row), nil)
}

// TestStatusGolden: what the check returns, per scenario (the golden recorded on develop before the move, #2702).
func TestStatusGolden(t *testing.T) {
	out := map[string]*monitors.Status{}
	// the read-only and healthy rows, and a whole check over HTTP
	out["readonly"] = statusFrom(map[string]string{"version": "26.8.57.3", "readonly_replicas": "2", "replication_queue": "5"})
	out["healthy"] = statusFrom(map[string]string{"version": "26.8.57.3", "readonly_replicas": "0", "uptime": "100", "memory_used": "10", "maxmemory": "1000"})
	ch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ping" {
			w.Write([]byte("Ok.\n"))
			return
		}
		q := r.URL.Query().Get("query")
		switch {
		case strings.Contains(q, "version()"):
			w.Write([]byte("version\tuptime\tmemory_used\tmerges\tqueries\n26.8.57.3\t100\t950\t2\t3\n"))
		case strings.Contains(q, "uniqExact"):
			w.Write([]byte("parts\trows\tbytes\ttables\n40\t1000000\t2048\t3\n"))
		case strings.Contains(q, "max_parts"):
			w.Write([]byte("max_parts_table\tmax_parts_partition\tmax_parts\nsales.orders\t202612\t3100\n"))
		case strings.Contains(q, "server_settings"):
			w.Write([]byte("memory_limit\n1000\n"))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(ch.Close)
	chHost, chPort, _ := net.SplitHostPort(ch.Listener.Addr().String())
	out["check"] = mt.Check(t, Monitor{}, monitors.Target{Host: chHost, Port: chPort})
	// a full answer, every graphed key in it
	out["graphs_full"] = statusFrom(map[string]string{"version": "26.8", "uptime": "10", "memory_used": "100", "memory_limit": "1000", "merges": "1", "queries": "2",
		"parts": "3", "rows": "4", "bytes": "5", "max_parts": "3", "readonly_replicas": "0", "replication_queue": "0"})
	mt.CompareStatuses(t, out)
}
