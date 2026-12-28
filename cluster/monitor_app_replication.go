// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"path/filepath"
	"strings"

	"github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/utils/version"
)

// A product-monitored app with the servers (MONITOR_PLUGIN.md, "Apps behind the Monitor
// interface"): every app checked by a product monitor plugin (Valkey/Redis, Memcached...) is a
// MASTER in its own right, listed with the cluster's servers by its role (Failed when down).
// Its replication links are the replication-plugin links that target it: the CDC indexes written
// into it (Manticore, Valkey, Memcached destinations, cdcFeedsOfApp). A product's own replication (a Redis replica's role:slave and
// master_link_status) is product information in its Monitor panel, never a replication row:
// replicas of Redis are a Redis cluster (its own monitor plugin and topology, future work),
// never an app replicating another app. No app is a failover candidate (no Failover).

var _ Replicator = (*App)(nil)

// CanReplicate: the app takes the Replicator capability when a product monitor plugin of a data
// product checks it (its app-monitor-mode names a product, the cluster's monitor-app-product is on):
// it can be the target of a replication-plugin link and is a row of the database servers table. An
// application's monitor (AppProductMonitorApplication: php) gives no such capability: the app keeps
// its product checks and its place among the apps. ReplicatorOf asks it.
func (app *App) CanReplicate() bool {
	m, ok := app.appProductMonitorFor()
	if !ok {
		return false
	}
	if a, isApp := m.(AppProductMonitorApplication); isApp && a.IsApplication() {
		return false
	}
	return true
}

// ReplicationLinks: the replication-plugin links targeting the app, the CDC indexes of its
// cluster written into it (target-app: Manticore, Valkey, Memcached), each as the index row a
// database master shows (SlaveIdx, SlaveIdxErr, SlaveIdxLate). A link of a cluster of memcache
// targets each of its masters: it is a row of every app it writes keys into.
func (app *App) ReplicationLinks() ReplicationList {
	if app == nil || app.ClusterGroup == nil {
		return ReplicationList{}
	}
	return app.ClusterGroup.cdcFeedsOfApp(app)
}

// cdcFeedsOfApp are the feeds of the cluster whose target, or one of whose members, is app's
// endpoint, as detached replications (their verbs answer an error: the link is managed on the
// cluster's index), their ends and state set as a server's row has them.
func (cluster *Cluster) cdcFeedsOfApp(app *App) ReplicationList {
	out := ReplicationList{}
	if cluster == nil || app == nil {
		return out
	}
	host, port := app.productHost(), atoiPort(app.GetPort())
	targets := func(c wire.Config) bool {
		for _, e := range append([]wire.Endpoint{c.Target}, c.TargetMembers...) {
			// the app's port, or the endpoint a CDC index writes into (RabbitMQ: AMQP, cdcEndpoint)
			if (e.Port == port || e.Port == app.cdcEndpoint("rabbitmq").Port) && strings.EqualFold(e.Host, host) {
				return true
			}
		}
		return false
	}
	paths, cfgs := cluster.cdcFeedConfigs()
	for _, p := range paths {
		c := cfgs[p]
		if !targets(c) {
			continue
		}
		r := cluster.cdcFeedReplication(nil, p, c)
		r.sourceCluster, r.source = cluster.resolveEndpoint(cdcSourceOf(c), cdcSourcePortOf(c))
		r.ends = replicationEnds{TargetCluster: cluster.Name, TargetServer: host + ":" + app.GetPort(), State: cluster.replicationLinkState(r.row)}
		out = append(out, r)
	}
	return out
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

// appFeedLink is the CDC feed named link (cdc:<feed>) whose target is none of the cluster's
// servers (an app, the dashboard's app row: cdcFeedsOfApp), as a link of server, the cluster's
// server the action was asked on (its link-change record, WARN0352, says the link was stopped):
// nil for another name, or a feed into a server (that one is on its server's own list).
func (cluster *Cluster) appFeedLink(server *ServerMonitor, link string) Replication {
	if cluster == nil || server == nil || !strings.HasPrefix(link, cdcLinkPrefix) {
		return nil
	}
	paths, cfgs := cluster.cdcFeedConfigs()
	for _, p := range paths {
		if cdcLinkPrefix+strings.TrimSuffix(filepath.Base(p), filepath.Ext(p)) != link {
			continue
		}
		c := cfgs[p]
		for _, sv := range cluster.Servers {
			if sv != nil && strings.EqualFold(sv.Host, c.Target.Host) && atoiPort(sv.Port) == c.Target.Port {
				return nil
			}
		}
		return cluster.cdcFeedReplication(server, p, c)
	}
	return nil
}
