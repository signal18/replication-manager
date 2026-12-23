// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"fmt"
	"strings"

	"github.com/signal18/replication-manager/opensvc"
	ini "gopkg.in/ini.v1"
)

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

// openSVCServiceNodes reads the live service's DEFAULT.nodes: a template refresh keeps the
// placement the service was provisioned with (one node: pinned, its data is there only;
// several: failover on exactly those nodes, where its volume is).
func (cluster *Cluster) openSVCServiceNodes(svc opensvc.Collector, serviceName string) ([]string, error) {
	parts := strings.SplitN(serviceName, "/", 3)
	if len(parts) != 3 {
		return nil, fmt.Errorf("invalid service name format %q, expected namespace/kind/name", serviceName)
	}
	b, err := svc.GetObjectConfigFileV3(parts[0], parts[1], parts[2])
	if err != nil {
		return nil, fmt.Errorf("placement of %s unknown, template not refreshed: %w", serviceName, err)
	}
	return liveConfigNodes(b)
}

// liveConfigNodes parses a service definition's DEFAULT.nodes.
func liveConfigNodes(b []byte) ([]string, error) {
	cfg, err := ini.Load(b)
	if err != nil {
		return nil, err
	}
	return strings.Fields(cfg.Section("DEFAULT").Key("nodes").String()), nil
}
