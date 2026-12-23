// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package manticore

import (
	"testing"
	"time"

	"github.com/signal18/replication-manager/plugins/monitors"
)

// The Manticore product status: its version and counters, its tables' documents and sizes summed,
// the query rate from the previous check; registered as app-monitor-mode manticore.
func TestManticoreProductStatus(t *testing.T) {
	if _, ok := monitors.ByName("manticore"); !ok {
		t.Fatal("manticore is not a product monitor")
	}
	s := map[string]string{"version": "13.2.3 bd8f8a5c@25100822", "uptime": "100", "connections": "7", "queries": "1000"}
	per := map[string]map[string]string{"sales": {"indexed_documents": "211985593", "disk_bytes": "1000", "ram_bytes": "10"}}
	prev := &monitors.Status{CheckedAt: time.Now(), Counters: map[string]int64{"uptime": 90, "queries": 500}}
	st := statusFrom(s, 1, []string{"sales"}, per, prev)
	if st.Version != "13.2.3 bd8f8a5c@25100822" || st.Flavor != "manticore" || st.Role != monitors.RoleStandalone {
		t.Fatalf("%+v", st)
	}
	for k, want := range map[string]string{"tables": "1", "documents": "211985593", "table_sales_documents": "211985593", "disk_bytes": "1000", "queries_per_sec": "50"} {
		if st.Values[k] != want {
			t.Fatalf("%s = %q, want %q (%v)", k, st.Values[k], want, st.Values)
		}
	}
}
