// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Stephane Varoqui <svaroqui@gmail.com>
// License: GNU General Public License, version 3. Redistribution/Reuse of this code is permitted under the GNU v3 license, as an additional term ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integral text.

package cluster

import (
	"strings"

	"github.com/signal18/replication-manager/config"
)

// The shape of an engine server (PostgreSQL) follows the CLUSTER topology, not its
// template (#1925). The postgres templates describe the active-passive shape: one instance
// that moves with its data, a failover service on every agent over a DRBD volume. A
// member of a REPLICATED cluster (replication-master-slave-pg-stream, -pg-logical) has
// its own data and never moves: it belongs to one agent, on the local data pool of the
// cluster's database volumes (prov-db-volume-data), exactly like a MariaDB server. On
// 2026-10-08 the pg-stream and pg-logical members of preprod, deployed as 3-node failover
// services on DRBD, moved and broke at a node crash.

// isReplicatedEngineCluster: the cluster's engine servers replicate between themselves.
func (cluster *Cluster) isReplicatedEngineCluster() bool {
	return cluster.Conf != nil && (cluster.Conf.MasterSlavePgStream || cluster.Conf.MasterSlavePgLogical)
}

// isReplicatedEngineMember: the app is an engine server of a replicated cluster.
func (cluster *Cluster) isReplicatedEngineMember(appcnf *config.AppConfig) bool {
	return isDatabaseEngineApp(appcnf) && cluster.isReplicatedEngineCluster()
}

// engineMemberAgent picks ONE agent for a new replicated member: the least loaded of the
// cluster's database agents, counting the agents the OTHER engine servers already hold,
// ties broken by list order. The member being placed is excluded from the count (it is
// already in the app list when AddSeededApp places it). Deletions do not drift the choice:
// the count is what is held now, not how many were added. Empty when the cluster has no
// agent list.
func (cluster *Cluster) engineMemberAgent(placing *config.AppConfig) string {
	agents := splitAgents(cluster.Conf.ProvAgents)
	if len(agents) == 0 {
		agents = splitAgents(cluster.Conf.ProvAppAgents)
	}
	if len(agents) == 0 {
		return ""
	}
	load := map[string]int{}
	for _, a := range cluster.appsSnapshot() {
		if a == nil || a.AppConfig == nil || a.AppConfig == placing || !isDatabaseEngineApp(a.AppConfig) {
			continue
		}
		held := splitAgents(a.AppConfig.ProvAppAgents)
		if len(held) == 1 {
			load[held[0]]++
		}
	}
	best := agents[0]
	for _, ag := range agents[1:] {
		if load[ag] < load[best] {
			best = ag
		}
	}
	return best
}

// appsSnapshot copies the app list under the cluster lock: cluster.Apps is reassigned
// wholesale under that lock (newAppList, cluster_del.go).
func (cluster *Cluster) appsSnapshot() []*App {
	cluster.Lock()
	defer cluster.Unlock()
	return append([]*App(nil), cluster.Apps...)
}

func splitAgents(list string) []string {
	out := []string{}
	for _, a := range strings.Split(list, ",") {
		if a = strings.TrimSpace(a); a != "" {
			out = append(out, a)
		}
	}
	return out
}

// placeReplicatedEngineMember gives a replicated member its one agent, when the template
// left it on several (or none).
func (cluster *Cluster) placeReplicatedEngineMember(appcnf *config.AppConfig) {
	if !cluster.isReplicatedEngineMember(appcnf) {
		return
	}
	if len(splitAgents(appcnf.ProvAppAgents)) == 1 {
		return // already placed on one agent
	}
	if agent := cluster.engineMemberAgent(appcnf); agent != "" {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlInfo, "Engine server %s of a replicated cluster is placed on %s (own data, local pool, no failover move)", appcnf.AppHost, agent)
		appcnf.ProvAppAgents = agent
	}
}

// engineMemberVolumePool: the pool a replicated member's DRBD volumes use instead, the
// cluster's data pool: a DRBD volume exists to move with an instance, and a replicated
// member never moves. Empty keeps the template's pools. Volumes on any other pool are left
// as the template says.
func (cluster *Cluster) engineMemberVolumePool(appcnf *config.AppConfig) string {
	if !cluster.isReplicatedEngineMember(appcnf) {
		return ""
	}
	return strings.TrimSpace(cluster.Conf.ProvVolumeData)
}

// SizeEngineAppsFromDBPlan gives every engine app of the cluster the database plan's resource
// (prov-db-memory, prov-db-cpu-cores, prov-db-disk-size, which AlignDBResourceToPlan set from the
// plan's DBU): a server planned in DBU before its app exists (a PostgreSQL child) keeps that plan,
// where initDBSizingFromEngineApp would otherwise size the database from the template's app plan
// at the first provision.
func (cluster *Cluster) SizeEngineAppsFromDBPlan() {
	for _, a := range cluster.appsSnapshot() {
		if a == nil || !isDatabaseEngineApp(a.AppConfig) {
			continue
		}
		if cluster.Conf.ProvMem != "" {
			a.AppConfig.ProvAppMem = cluster.Conf.ProvMem
		}
		if cluster.Conf.ProvCores != "" {
			a.AppConfig.ProvAppCpuCores = cluster.Conf.ProvCores
		}
		if cluster.Conf.ProvDisk != "" {
			a.AppConfig.ProvAppDisk = cluster.Conf.ProvDisk
		}
	}
}

// AppMonitorModeRDBMS: the app-monitor-mode of an app whose monitor is a database server of the
// cluster (monitor_rdbms): the app runs no check of its own, its state is its server's
// (DEPLOY_VS_MONITOR_MODEL.md, step 1). A PostgreSQL engine app gets it at registration, and an
// engine app with no mode set is taken as rdbms.
const AppMonitorModeRDBMS = "rdbms"

// appMonitorServer is the ServerMonitor an app delegates its check to: its engine server when
// its app-monitor-mode is rdbms, or unset on an engine app; nil for any other app (it checks
// itself, or through its product plugin).
func (cluster *Cluster) appMonitorServer(app *App) *ServerMonitor {
	if app == nil || app.AppConfig == nil {
		return nil
	}
	mode := strings.ToLower(strings.TrimSpace(app.AppConfig.AppMonitorMode))
	if mode != AppMonitorModeRDBMS && mode != "" {
		return nil
	}
	return cluster.engineServerOfApp(app)
}

// refreshFromServer is the refresh of an app whose monitor is its server: no app check (no port
// probe, no fail count, no app alert, the server is checked once on the servers' tick and alerts
// there); the app's state and row are the server's. What is not a check stays: the credential
// adoption, the address other apps read, the deployment's PostgreSQL cap once the server runs.
func (app *App) refreshFromServer(server *ServerMonitor) error {
	cluster := app.ClusterGroup
	cluster.adoptEngineAppCredential(app)
	sub, err := cluster.GetAppsSubstitutionJSon(app)
	if err == nil {
		app.AppClusterSubstitute = sub
	}
	st := server.GetState()
	app.SetState(st)
	app.SetFailCount(0)
	app.SetWarnCount(0)
	if !server.IsDown() && st != stateMaintenance {
		app.ApplyOpenSVCPGCapIfPending()
	}
	// advance the app's previous state silently: the server logs its own transition (ALERT)
	app.CommitStateTransition()
	return err
}
