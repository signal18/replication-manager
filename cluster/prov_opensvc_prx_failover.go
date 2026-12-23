// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"strings"
)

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
