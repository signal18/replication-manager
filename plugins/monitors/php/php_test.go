// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package php

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/signal18/replication-manager/cluster/configurator"
	"github.com/signal18/replication-manager/plugins/monitors"
)

// PHP: the site's answer is the check (a 502 fails it), the pool status its values and findings; a
// status not served is a config finding, never a failure.
func TestPHPProductStatus(t *testing.T) {
	m, ok := monitors.ByName("php")
	if !ok || m.ConfiguratorType() != configurator.TypePHP {
		t.Fatal("php is not a product monitor of type php")
	}
	prev := &monitors.Status{CheckedAt: time.Now(), Counters: map[string]int64{"uptime": 90, "accepted": 100, "max_children_reached": 1}}
	st := statusFrom(&phpFPMStatus{Pool: "www", StartSince: 100, AcceptedConn: 600, ActiveProcesses: 8, TotalProcesses: 8, MaxChildrenReached: 3}, "", prev)
	if st.Values["ops_per_sec"] != "50" || st.Values["pool"] != "www" || len(st.Findings) != 1 || st.Findings[0].Key != monitors.ErrConnections {
		t.Fatalf("%+v", st)
	}
	st = statusFrom(nil, "connection refused", nil)
	if len(st.Findings) != 1 || st.Findings[0].Key != monitors.ErrStatus {
		t.Fatalf("%+v", st.Findings)
	}
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusBadGateway) }))
	defer site.Close()
	host, port, _ := net.SplitHostPort(site.Listener.Addr().String())
	if _, err := monitors.Check(context.Background(), m, monitors.Target{Host: host, Port: port, Timeout: time.Second}); err == nil {
		t.Fatal("a 502 of the site is the app's failure")
	}
}
