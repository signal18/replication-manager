// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"github.com/signal18/replication-manager/utils/version"
)

// A product-monitored app with the servers (MONITOR_PLUGIN.md, "Apps behind the Monitor
// interface"): every app checked by a product monitor plugin (Valkey/Redis, Memcached...) is a
// MASTER in its own right, listed with the cluster's servers by its role (Failed when down).
// Its replication links are the replication-plugin links that target it: the CDC destinations
// from a parent cluster into a Redis or a Memcached cluster, future work; none exists today, so
// the list is empty. A product's own replication (a Redis replica's role:slave and
// master_link_status) is product information in its Monitor panel, never a replication row:
// replicas of Redis are a Redis cluster (its own monitor plugin and topology, future work),
// never an app replicating another app. No app is a failover candidate (no Failover).

var _ Replicator = (*App)(nil)

// CanReplicate: the app takes the Replicator capability when a product monitor plugin checks it
// (its app-monitor-mode names a product, the cluster's monitor-app-product is on): it can be the
// target of a replication-plugin link. ReplicatorOf asks it.
func (app *App) CanReplicate() bool {
	_, ok := app.appProductMonitorFor()
	return ok
}

// ReplicationLinks: the replication-plugin links targeting the app. None exists yet (the Redis
// and Memcached CDC destinations are future work): an empty list.
func (app *App) ReplicationLinks() ReplicationList {
	return ReplicationList{}
}

// AppMonitorRow is a product-monitored app as the servers table shows a server: the same object
// (its id, its state), its role in the words of the servers (Master, or Failed / Suspect /
// Maintenance as the app's own), its replication rows, its product's version. Rebuilt each tick,
// never edited.
type AppMonitorRow struct {
	MonitorBase
	AppId           string `json:"appId"`
	IsSlave         bool   `json:"isSlave"`
	ReadOnly        string `json:"readOnly"`
	ReplicationType string `json:"replicationType"`
	// Ignored: an app is never elected (no Failover capability)
	Ignored bool `json:"ignored"`
	// BinaryLogFile, BinaryLogPos: the File:Pos column of the servers table, the product's
	// replication offset when it has one (Redis counts bytes, no file)
	BinaryLogFile string                 `json:"binaryLogFile"`
	BinaryLogPos  string                 `json:"binaryLogPos"`
	DBVersion     map[string]interface{} `json:"dbVersion"`
	Replications  ReplicationList        `json:"replications"`
	Monitor       *AppProductStatus      `json:"monitor,omitempty"`
}

// appRowState: the app's state in the servers' words. A failed, suspect or maintenance app keeps
// its state; a running one is a Master.
func appRowState(appState string) string {
	switch appState {
	case stateFailed, stateSuspect, stateMaintenance:
		return appState
	}
	return stateMaster
}

// monitorRow builds the app's row; nil for an app no product monitor plugin checks.
func (app *App) monitorRow() *AppMonitorRow {
	r, ok := ReplicatorOf(app)
	if !ok {
		return nil
	}
	st := app.GetProductStatus()
	links := r.ReplicationLinks()
	app.Lock()
	base := MonitorBase{MonitorKind: MonitorKindApp, Id: app.Id, Name: app.Name, URL: app.Host + ":" + app.Port, Host: app.Host, Port: app.Port,
		State: app.State, PrevState: app.PrevState, FailCount: app.FailCount, ServiceName: app.ServiceName, Agent: app.Agent, ClusterGroup: app.ClusterGroup}
	app.Unlock()
	base.State = appRowState(base.State)
	row := &AppMonitorRow{MonitorBase: base, AppId: app.Id, IsSlave: false, ReadOnly: "OFF", ReplicationType: "",
		Replications: links, Monitor: st, DBVersion: map[string]interface{}{"flavor": ""}, Ignored: true}
	if st != nil {
		row.DBVersion = map[string]interface{}{"flavor": st.Flavor}
		if v, _ := version.NewVersionFromString(st.Flavor, st.Version); v != nil {
			row.DBVersion = map[string]interface{}{"flavor": st.Flavor, "major": v.Major, "minor": v.Minor, "release": v.Release}
		}
		row.BinaryLogPos = st.Values["master_repl_offset"]
	}
	return row
}

// refreshMonitoredApps lists the cluster's product-monitored apps, each tick.
func (cluster *Cluster) refreshMonitoredApps() {
	rows := make([]*AppMonitorRow, 0)
	for _, a := range cluster.GetAppsCopy() {
		if a == nil {
			continue
		}
		if row := a.monitorRow(); row != nil {
			rows = append(rows, row)
		}
	}
	cluster.MonitoredApps = rows
}
