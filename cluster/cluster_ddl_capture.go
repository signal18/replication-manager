// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"strings"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/dbhelper"
)

// The shared DDL capture of a PostgreSQL cluster (dbhelper.PostgresDDLCaptureSQL, CDC_SOURCES.md
// "Schema changes") has several consumers: the cluster's own logical replication (the native
// plugin's replication-plugin-capture-ddl) and every CDC feed that reads the cluster with its
// consent (the feed plugin's replication-plugin-capture-ddl). It is ACTIVE (its event triggers
// enabled) while at least one consumer wants it, and inactive (disabled: nothing logged) when none
// does (Stéphane, 16/12). A setting never removes its objects: only an explicit removal does (a
// feed's -drop of what it installed). reconcileDDLCapture is the one place that decides.

// ddlCaptureActive is the decision: the native logical replication wants the capture, or a feed
// with its consent does.
func ddlCaptureActive(native bool, feeds int) bool {
	return native || feeds > 0
}

// ddlCaptureFeeds are the clusters of this replication-manager whose CDC feed reads cluster
// with the consent to capture its DDL.
func (cluster *Cluster) ddlCaptureFeeds() []string {
	var out []string
	for _, c := range cluster.clusterList {
		if c == nil || c == cluster || !strings.EqualFold(strings.TrimSpace(c.Conf.ReplicationPluginFeedSourceCluster), cluster.Name) {
			continue
		}
		plugin := feedPluginOfKind["postgresql"]
		if c.Conf.ReplPluginBool(ReplPluginSettingCaptureDDL, false, replPluginNames(plugin)...) {
			out = append(out, c.Name)
		}
	}
	return out
}

// ddlCaptureNative: the cluster's own logical replication wants the capture.
func (cluster *Cluster) ddlCaptureNative() bool {
	return cluster.isPostgresLogical() && cluster.postgresCaptureDDL()
}

// reconcileDDLCapture sets the DDL capture of one server of the cluster as its consumers want it:
// the native replication wanting it installs (or re-installs) it whole, capture and replay
// (enabled); else the capture's event triggers are enabled when a feed wants it (a feed with its
// consent installs them itself when they are missing) and disabled when nobody does. Nothing is
// ever dropped here.
func (cluster *Cluster) reconcileDDLCapture(server *ServerMonitor) {
	if server == nil || server.Conn == nil || server.DBVersion == nil || !server.DBVersion.IsPostgreSQL() {
		return
	}
	if !cluster.isPostgresLogical() {
		// a physical (streaming) cluster: the capture lives on its primary, the standbys get it by
		// replication and refuse any change in recovery; only the primary is set
		if m := cluster.GetMaster(); m == nil || m != server {
			return
		}
	}
	if cluster.ddlCaptureNative() {
		logs, err := dbhelper.PostgresInstallDDLReplication(server.Conn)
		cluster.LogSQL(logs, err, server.URL, "Bootstrap", config.LvlErr, "Could not install the DDL replication on %s: %s", server.URL, err)
		return
	}
	feeds := cluster.ddlCaptureFeeds()
	active := ddlCaptureActive(false, len(feeds))
	logs, err := dbhelper.PostgresSetDDLCaptureEnabled(server.Conn, active)
	cluster.LogSQL(logs, err, server.URL, "Bootstrap", config.LvlWarn, "Could not set the DDL capture active=%t on %s (feeds that want it: %s): %s", active, server.URL, strings.Join(feeds, ","), err)
}

// ReconcileDDLCapture applies reconcileDDLCapture on every server of the cluster that answers: the
// changes of either plugin's setting and of a feed's source run one at a time; the bootstrap,
// subscription and promotion paths call reconcileDDLCapture without this lock (a hung server never
// holds them), harmless since every path is idempotent and reads the consumers at run time.
func (cluster *Cluster) ReconcileDDLCapture() {
	if cluster == nil {
		return
	}
	pgCaptureApplyMu.Lock()
	defer pgCaptureApplyMu.Unlock()
	for _, s := range cluster.GetServers() {
		if s != nil && !s.IsDown() {
			cluster.reconcileDDLCapture(s)
		}
	}
}

// ReconcileFeedSourceDDLCapture reconciles the capture of the clusters a feed of this cluster
// reads (its source now, and a former one: a feed moved away no longer wants it there).
func (cluster *Cluster) ReconcileFeedSourceDDLCapture(sources ...string) {
	if cluster == nil {
		return
	}
	seen := map[string]bool{}
	for _, name := range append(sources, cluster.Conf.ReplicationPluginFeedSourceCluster) {
		name = strings.TrimSpace(name)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		if src, err := cluster.GetClusterFromName(name); err == nil && src != nil {
			src.ReconcileDDLCapture()
		}
	}
}
