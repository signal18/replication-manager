// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/signal18/replication-manager/cluster/configurator"
)

// ClickHouse: /ping, the system tables read as one status, the memory limit and the partition with
// the most parts turned into findings; the configurator type clickhouse.
func TestClickHouseProductCheck(t *testing.T) {
	m, ok := appProductMonitorByName("clickhouse")
	if !ok || m.ConfiguratorType() != configurator.TypeClickHouse {
		t.Fatal("clickhouse is not a product monitor of type clickhouse")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, _ := r.BasicAuth(); u != "default" || p != "s3cret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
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
	defer srv.Close()
	host, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	st, err := m.Check(context.Background(), AppProductTarget{Host: host, Port: port, Password: "s3cret", Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]string{"version": "26.8.57.3", "parts": "40", "store_bytes": "2048", "tables": "3", "maxmemory": "1000", "memory_pct": "95.0", "max_parts": "3100"} {
		if st.Values[k] != want {
			t.Fatalf("%s = %q, want %q (%v)", k, st.Values[k], want, st.Values)
		}
	}
	keys := map[string]string{}
	for _, f := range st.Findings {
		keys[f.Key] = f.Severity
	}
	if keys[ErrAppProductMemory] != "WARN" || keys[ErrAppProductHealth] != "ERROR" {
		t.Fatalf("findings %+v", st.Findings)
	}
	if _, err := m.Check(context.Background(), AppProductTarget{Host: host, Port: port, Password: "wrong", Timeout: time.Second}); err == nil || strings.Contains(err.Error(), "wrong") {
		t.Fatalf("a refused password is a failure, never logged: %v", err)
	}
}

// PHP: the site's answer is the check (a 502 fails it), the pool status its values and findings; a
// status not served is a config finding, never a failure.
func TestPHPProductStatus(t *testing.T) {
	m, ok := appProductMonitorByName("php")
	if !ok || m.ConfiguratorType() != configurator.TypePHP {
		t.Fatal("php is not a product monitor of type php")
	}
	prev := &AppProductStatus{CheckedAt: time.Now(), Counters: map[string]int64{"uptime": 90, "accepted": 100, "max_children_reached": 1}}
	st := phpStatusFrom(&phpFPMStatus{Pool: "www", StartSince: 100, AcceptedConn: 600, ActiveProcesses: 8, TotalProcesses: 8, MaxChildrenReached: 3}, "", prev)
	if st.Values["ops_per_sec"] != "50" || st.Values["pool"] != "www" || len(st.Findings) != 1 || st.Findings[0].Key != ErrAppProductConnections {
		t.Fatalf("%+v", st)
	}
	st = phpStatusFrom(nil, "connection refused", nil)
	if len(st.Findings) != 1 || st.Findings[0].Key != ErrAppProductStatus || appProductStateDomain(ErrAppProductStatus) != AppProductDomainConfig {
		t.Fatalf("%+v", st.Findings)
	}
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusBadGateway) }))
	defer site.Close()
	host, port, _ := net.SplitHostPort(site.Listener.Addr().String())
	if _, err := m.Check(context.Background(), AppProductTarget{Host: host, Port: port, Timeout: time.Second}); err == nil {
		t.Fatal("a 502 of the site is the app's failure")
	}
}
