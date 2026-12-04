// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/gorilla/mux"
)

// The rows of the servers table and their actions are served by both routers: the HTTPS API's
// (api.go) and the dashboard's (http.go), the one the browser and the gateway reach. Registered on
// the first only, topology/rows answered 404 to the browser and the table stayed empty.
func TestMonitorRowRoutesOnBothRouters(t *testing.T) {
	for _, f := range []string{"api.go", "http.go"} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), "repman.apiMonitorRowHandlers(router)") {
			t.Errorf("%s does not register the rows routes (apiMonitorRowHandlers)", f)
		}
	}
	repman := &ReplicationManager{}
	router := mux.NewRouter()
	repman.apiMonitorRowHandlers(router)
	for _, tc := range []struct{ method, url string }{
		{http.MethodGet, "/api/clusters/c/topology/rows"},
		{http.MethodPost, "/api/clusters/c/servers/db1/replication-link-actions/cdc:index-a/stop"},
		{http.MethodPost, "/api/clusters/c/replication-plugin-index-actions/reload/a"},
		{http.MethodPost, "/api/clusters/c/apps/a/actions/reload"},
	} {
		var m mux.RouteMatch
		if !router.Match(httptest.NewRequest(tc.method, tc.url, nil), &m) || m.MatchErr != nil {
			t.Errorf("%s %s has no route", tc.method, tc.url)
		}
	}
}
