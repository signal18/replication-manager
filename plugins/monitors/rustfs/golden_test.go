// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package rustfs

import (
	"testing"

	"github.com/signal18/replication-manager/plugins/monitors"
	mt "github.com/signal18/replication-manager/plugins/monitors/monitortest"
)

func statusFrom(r rustfsReady) *monitors.Status {
	return mt.WithChecks(Monitor{}, rustfsStatusFrom(r), nil)
}

// TestStatusGolden: what the check returns, per scenario (the golden recorded on develop before the move, #2702).
func TestStatusGolden(t *testing.T) {
	out := map[string]*monitors.Status{}
	// ready, degraded, no write quorum, and a whole check
	var r rustfsReady
	r.Ready, r.Status, r.Version = true, "ok", "1.0.7"
	r.Details.Storage.Ready, r.Details.Storage.ReadQuorum, r.Details.Storage.WriteQuorum, r.Details.Storage.Status = true, true, true, "connected"
	out["ready"] = statusFrom(r)
	r.Details.Storage.MissingDrives = []string{"/data1"}
	r.DegradedReasons = []string{"drive /data1 missing"}
	out["degraded"] = statusFrom(r)
	r.Details.Storage.WriteQuorum, r.Ready = false, false
	out["no_write_quorum"] = statusFrom(r)
	rfHost, rfPort := mt.HTTP(t, map[string]string{
		"/health/ready": `{"ready":true,"status":"ok","version":"1.0.7","details":{"storage":{"ready":true,"status":"connected","readQuorum":true,"writeQuorum":true,"unavailableDrives":["/data2"]}}}`,
	})
	out["check"] = mt.Check(t, Monitor{}, monitors.Target{Host: rfHost, Port: rfPort})
	out["graphs_full"] = statusFrom(rustfsReady{Ready: true, Status: "ok", Version: "1"})
	mt.CompareStatuses(t, out)
}
