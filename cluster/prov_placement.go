// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import "strings"

// The placement of the database and proxy services for failover: whether a service follows its
// data to another node, and the node list it may run on. The descriptions carry it
// (prov_describe.go); the orchestrator places the service accordingly.

// Active-passive on a failover volume (#2004). The active-passive topology has no replica:
// the HA of its single server is the volume's. Its database service is placed on the
// server's agents (failover, orchestrate ha) over a failover-capable pool
// (prov-db-volume-data-failover, DRBD), so OpenSVC moves it with its data when its node is
// lost. Replicated topologies keep one server pinned per node: replication is their HA.
// ColumnStore is the exception (#2021): each server holds a dbroot of the shared data,
// none is a copy of another, so each is its own failover service, every dbroot alive.
// Stop, start and restart already follow the node the service runs on (placementNode).

// dbFailoverPlacement tells whether the cluster's database services are placed for
// failover: active-passive or columnstore, volume disks, a failover pool set.
func (cluster *Cluster) dbFailoverPlacement() bool {
	return (cluster.HasConfigTopoActivePassive() || cluster.HasConfigTopoColumnstore()) && cluster.Conf.ProvDiskType == "volume" &&
		strings.TrimSpace(cluster.Conf.ProvVolumeDataFailover) != ""
}

// dbFailoverNodes is the node list of a failover database service: the server's agent
// first, then the other agents of the server.
func (server *ServerMonitor) dbFailoverNodes() []string {
	return failoverNodes(server.Agent, server.ClusterGroup.GetDatabaseAgentNames(server))
}

// failoverNodes is a failover service's node list: its agent first, then the other agents,
// each once, in order.
func failoverNodes(agent string, others ...[]string) []string {
	nodes := []string{}
	seen := map[string]bool{}
	all := []string{agent}
	for _, list := range others {
		all = append(all, list...)
	}
	for _, n := range all {
		if n = strings.TrimSpace(n); n != "" && !seen[n] {
			seen[n] = true
			nodes = append(nodes, n)
		}
	}
	return nodes
}

// A single proxy placed for failover (#2289), the proxy side of #2004. With one proxy, the
// application's only way to the database is that proxy: pinned to one node, it is lost with
// its node. Its service is placed on its agent then the other agents (prov-proxy-agents, then
// the database agents), one instance at a time, and OpenSVC restarts it on the next node.
// A proxy is stateless: the init container fetches its configuration from repman at every
// start (prov-proxy-start-fetch-config), so a local volume on each node is enough; on a
// failover pool (DRBD) the volume moves with it, shared, as on the database path. The
// service name does not change, so <proxy>.<cluster>.svc.<orchestrator cluster> follows it.
// Two proxies or more keep one pinned per node: they are each other's HA. The legacy
// zpool + prov-proxy-agents-failover placement keeps precedence. Applied to the v3 template
// only, as the database placement.

// proxyFailoverPlacement tells whether the cluster's proxy is placed for failover: its only
// proxy, prov-proxy-single-failover on, the legacy failover placement not set.
func (cluster *Cluster) proxyFailoverPlacement() bool {
	return cluster.Conf.ProvProxySingleFailover && len(cluster.Proxies) == 1 &&
		!(cluster.Conf.ProvProxDiskPool == "zpool" && cluster.Conf.ProvProxAgentsFailover != "")
}

// proxyFailoverNodes is the node list of a single proxy's failover service: its agent first,
// then the proxy agents, then the database agents.
func (cluster *Cluster) proxyFailoverNodes(agent string) []string {
	return failoverNodes(agent, strings.Split(cluster.Conf.ProvProxAgents, ","), cluster.GetDatabaseAgentNames(nil))
}
