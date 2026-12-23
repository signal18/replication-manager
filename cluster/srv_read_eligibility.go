// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

// A server's eligibility for a proxy's read backend: moved from the HAProxy implementation
// (plugins/proxies/haproxy), which asks it through the exported forms, and also read by the
// cluster (HasNoValidSlave, cluster_has.go).

// hasBrokenReplicationForRead reports whether server's replication state
// disqualifies it from the HAProxy read backend -- the same classification
// Refresh() uses to DRAIN a server under haproxy-mode=runtimeapi (see the
// runtimeapi-only gate in Refresh()), reused here so Init()'s
// haproxy-mode=standby config generation excludes it up front instead.
func (server *ServerMonitor) hasBrokenReplicationForRead() bool {
	return server.State == stateSlaveErr || server.State == stateRelayErr ||
		server.State == stateSlaveLate || server.State == stateRelayLate ||
		server.State == stateWsrepLate || server.State == stateWsrepDonor ||
		server.IsIgnored()
}

// standbyReadIneligible is hasBrokenReplicationForRead() broadened with
// IsDown() (Failed/Suspect/ErrorAuth) for haproxy-mode=standby's read-backend
// decisions specifically (Init()'s per-server skip and its leader-fallback
// "is there a valid slave" check). runtimeapi doesn't need this broader set:
// HAProxy's own health check against the DB port independently marks a
// Failed/unreachable replica DOWN regardless of repman's own classification,
// so hasBrokenReplicationForRead() alone is enough for Refresh()'s DRAIN
// decision there. Standby's render has no equivalent live check to fall
// back on -- it IS the only mechanism -- so a Failed replica left out of
// this broader set would otherwise both count as a "valid" reader (wrongly
// excluding the leader fallback) and still get rendered into the read
// backend itself.
func (server *ServerMonitor) standbyReadIneligible() bool {
	return server.hasBrokenReplicationForRead() || server.IsDown()
}

// HasBrokenReplicationForRead is hasBrokenReplicationForRead, for the proxies of plugins/proxies.
func (server *ServerMonitor) HasBrokenReplicationForRead() bool {
	return server.hasBrokenReplicationForRead()
}

// StandbyReadIneligible is standbyReadIneligible, for the proxies of plugins/proxies.
func (server *ServerMonitor) StandbyReadIneligible() bool { return server.standbyReadIneligible() }
