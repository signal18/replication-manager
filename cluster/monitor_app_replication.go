// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"database/sql"
	"strconv"
	"strings"

	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/version"
)

// The Replicator capability of an app (MONITOR_PLUGIN.md): an app whose product monitor plugin
// declares replication (AppProductReplicator: Redis/Valkey yes, Memcached no) answers its
// replication links, read from the product (a Redis replica's link to its master), as detached
// rows of the replication interface: repman shows them, it does not repoint them, and no app is
// a failover candidate (no Failover capability). The cluster lists these apps with the database
// servers (MonitoredApps), in the same table, with their role.

// AppProductReplicator: a product monitor plugin whose product replicates declares it.
type AppProductReplicator interface {
	Replicates() bool
}

var _ Replicator = (*App)(nil)

// CanReplicate: the app's product monitor plugin declares replication (decided per app at run
// time: its app-monitor-mode, the cluster's monitor-app-product). ReplicatorOf asks it.
func (app *App) CanReplicate() bool {
	m, ok := app.appProductMonitorFor()
	if !ok {
		return false
	}
	r, ok := m.(AppProductReplicator)
	return ok && r.Replicates()
}

// appReplicationManifest: the plugin of a product's own replication, read only (no action: the
// verbs answer ErrReplicationNotSupported, CanFailover is false).
func appReplicationManifest(product, flavor string) ReplicationManifest {
	label := flavor
	if label == "" {
		label = product
	}
	return ReplicationManifest{Name: "app-" + product, Type: string(ReplicationKindNative), Label: label + " replication"}
}

// ReplicationLinks: the app's links to its master, from its last product check (none when the
// check failed, or for a product that does not replicate).
func (app *App) ReplicationLinks() ReplicationList {
	if !app.CanReplicate() {
		return nil
	}
	st := app.GetProductStatus()
	if st == nil || st.Error != "" {
		return nil
	}
	var out ReplicationList
	for _, l := range st.Links {
		if l.Role != "master" {
			continue
		}
		out = append(out, app.productReplication(l, st))
	}
	return out
}

// productReplication builds the row of a replica's link: IO = the link (master_link_status up),
// SQL = the replica applies what it receives (its process answers), the delay the seconds since
// its last exchange with the master, the positions the master's offset and the replica's (the
// lag in bytes is their difference).
func (app *App) productReplication(l AppProductLink, st *AppProductStatus) Replication {
	yesNo := func(b bool) sql.NullString {
		if b {
			return sql.NullString{String: "Yes", Valid: true}
		}
		return sql.NullString{String: "No", Valid: true}
	}
	up := l.Status == "up"
	row := dbhelper.SlaveStatus{
		Kind:             string(ReplicationKindNative),
		ConnectionName:   sql.NullString{String: "", Valid: true},
		MasterHost:       sql.NullString{String: l.Host, Valid: true},
		MasterPort:       sql.NullString{String: l.Port, Valid: true},
		SlaveIORunning:   yesNo(up),
		SlaveSQLRunning:  yesNo(true),
		ExecMasterLogPos: sql.NullString{String: st.Values["slave_repl_offset"], Valid: st.Values["slave_repl_offset"] != ""},
	}
	if up && l.LagSeconds >= 0 {
		row.SecondsBehindMaster = sql.NullInt64{Int64: l.LagSeconds, Valid: true}
	}
	if !up {
		row.LastIOError = sql.NullString{String: "link to master " + l.Host + ":" + l.Port + " is " + l.Status, Valid: true}
	}
	if m := app.masterAppOf(l); m != nil {
		if ms := m.GetProductStatus(); ms != nil && ms.Values["master_repl_offset"] != "" {
			row.ReadMasterLogPos = sql.NullString{String: ms.Values["master_repl_offset"], Valid: true}
		}
	}
	b := &replicationBase{manifest: appReplicationManifest(st.Product, st.Flavor), name: "", row: row,
		ends: replicationEnds{SourceServer: l.Host + ":" + l.Port, TargetServer: app.Host + ":" + app.Port}}
	if app.ClusterGroup != nil {
		b.ends.SourceCluster, b.ends.TargetCluster = app.ClusterGroup.Name, app.ClusterGroup.Name
	}
	return b
}

// masterAppOf: the app of the same cluster the link points to (its host, its port), nil when
// the master is not an app of this cluster.
func (app *App) masterAppOf(l AppProductLink) *App {
	if app.ClusterGroup == nil {
		return nil
	}
	for _, a := range app.ClusterGroup.GetAppsCopy() {
		if a == nil || a == app || a.AppConfig == nil || a.AppConfig.AppPort != l.Port {
			continue
		}
		if a.Host == l.Host || a.productHost() == l.Host || strings.SplitN(a.Host, ".", 2)[0] == l.Host {
			return a
		}
	}
	return nil
}

// AppMonitorRow is an app with the Replicator capability as the servers table shows a server:
// the same object (its id, its state), its role in the words of the servers (Master, Slave,
// SlaveErr...), its replication rows, its product's version. Rebuilt each tick, never edited.
type AppMonitorRow struct {
	MonitorBase
	AppId           string `json:"appId"`
	IsSlave         bool   `json:"isSlave"`
	ReadOnly        string `json:"readOnly"`
	ReplicationType string `json:"replicationType"`
	// Ignored: an app is never elected (no Failover capability)
	Ignored bool `json:"ignored"`
	// BinaryLogFile, BinaryLogPos: the File:Pos column of the servers table, the product's
	// replication offset (no file: Redis counts bytes)
	BinaryLogFile string                 `json:"binaryLogFile"`
	BinaryLogPos  string                 `json:"binaryLogPos"`
	DBVersion     map[string]interface{} `json:"dbVersion"`
	Replications  ReplicationList        `json:"replications"`
	Monitor       *AppProductStatus      `json:"monitor,omitempty"`
}

// appRowState: the app's state in the servers' words. A failed, suspect or maintenance app keeps
// its state; a running one shows its role: Master (it has replicas), Slave, SlaveErr (its link
// is down), StandAlone.
func appRowState(appState string, st *AppProductStatus, links ReplicationList) string {
	switch appState {
	case stateFailed, stateSuspect, stateMaintenance:
		return appState
	}
	if st == nil || st.Error != "" {
		return appState
	}
	if len(links) > 0 {
		if links[0].Row().SlaveIORunning.String != "Yes" {
			return stateSlaveErr
		}
		return stateSlave
	}
	if st.Role == MonitorRolePrimary {
		return stateMaster
	}
	return stateUnconn
}

// monitorRow builds the app's row; nil for an app without the Replicator capability.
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
	base.State = appRowState(base.State, st, links)
	row := &AppMonitorRow{MonitorBase: base, AppId: app.Id, IsSlave: len(links) > 0, ReadOnly: "OFF", ReplicationType: string(ReplicationKindNative),
		Replications: links, Monitor: st, DBVersion: map[string]interface{}{"flavor": ""}, Ignored: true}
	if row.Replications == nil {
		row.Replications = ReplicationList{}
	}
	if st != nil {
		row.DBVersion = map[string]interface{}{"flavor": st.Flavor}
		if v, _ := version.NewVersionFromString(st.Flavor, st.Version); v != nil {
			row.DBVersion = map[string]interface{}{"flavor": st.Flavor, "major": v.Major, "minor": v.Minor, "release": v.Release}
		}
		row.BinaryLogPos = st.Values["master_repl_offset"]
		if row.IsSlave && (st.Values["replica_read_only"] == "1" || st.Values["slave_read_only"] == "1") {
			row.ReadOnly = "ON"
		}
	}
	return row
}

// refreshMonitoredApps lists the cluster's apps that have the Replicator capability, each tick.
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

// appRowLagBytes: a replica's lag in bytes, from its row (the master's offset minus its own),
// -1 when one is unknown. For the tests and the API readers.
func appRowLagBytes(row dbhelper.SlaveStatus) int64 {
	m, err1 := strconv.ParseInt(row.ReadMasterLogPos.String, 10, 64)
	s, err2 := strconv.ParseInt(row.ExecMasterLogPos.String, 10, 64)
	if err1 != nil || err2 != nil || m < s {
		return -1
	}
	return m - s
}
