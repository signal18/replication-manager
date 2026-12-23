// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package rustfs

import (
	"testing"

	"github.com/signal18/replication-manager/plugins/monitors"
)

func TestRustfsStatusFrom(t *testing.T) {
	var r rustfsReady
	r.Ready, r.Status, r.Version = true, "ok", "1.0.7"
	r.Details.Storage.ReadQuorum, r.Details.Storage.WriteQuorum, r.Details.Storage.Status = true, true, "connected"
	st := statusFrom(r)
	if st.Status != "READY" || st.Version != "1.0.7" || st.Flavor != "rustfs" || len(st.Findings) != 0 {
		t.Fatalf("ready: %+v", st)
	}
	r.Details.Storage.MissingDrives = []string{"/data1"}
	st = statusFrom(r)
	if st.Status != "DEGRADED" || st.Findings[0].Severity != "WARN" || st.Values["missing_drives"] != "1" {
		t.Fatalf("degraded: %+v", st)
	}
	r.Details.Storage.WriteQuorum = false
	st = statusFrom(r)
	if st.Status != "NOT READY" || st.Findings[0].Severity != "ERROR" || st.Findings[0].Key != monitors.ErrHealth {
		t.Fatalf("no write quorum: %+v", st)
	}
	if _, ok := monitors.ByName("rustfs"); !ok {
		t.Fatal("rustfs not registered")
	}
}
