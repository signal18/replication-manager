// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.
// Redistribution/Reuse of this code is permitted under the GNU v3 license, as
// an additional term, ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this source distribution for more information.

package cluster

import (
	"math"
	"strconv"
)

// SMT (hyperthreading) and the DBU core (#1958).
//
// Cloud18 sells real resources: a DBU core is a real core. The CPU cap of a
// container is a quota in logical CPUs (threads), and on an SMT node two
// threads share one physical core: with both busy, each delivers about 55-60%
// of a core (bso-fr-1, Xeon Gold 6342, sysbench: x1.09 cpu, x1.19 memory).
// With resource-manager-smt-gain = g (the throughput of a core with all its
// threads busy, relative to one thread):
//   - capacity: an SMT node is worth cores x g core equivalents;
//   - quota: a DBU core gets threads-per-core / g logical CPUs on that node.
// A node without SMT (threads = cores, or threads unknown) and a gain of 1 or
// less leave both as they were.

// The node methods (HasSMT, ThreadsPerCore, CoreEquivalents, CPUQuotaFactor) are Agent's, in
// plugins/orchestrators/agent.go.

// smtGainInForce is the instance's SMT gain, from the ResourceManager; the cluster copy only
// without a manager (unit tests).
func (cluster *Cluster) smtGainInForce() float64 {
	if cluster.resources != nil {
		if g := cluster.resources.SmtGain(); g > 0 {
			return g
		}
	}
	return cluster.Conf.ResourceManagerSmtGain
}

// cpuQuotaCoresOnNode turns a container's cores into the logical CPUs of quota
// on the node it runs on. An unknown node keeps the cores.
func (cluster *Cluster) cpuQuotaCoresOnNode(node string, cores float64) float64 {
	if node == "" {
		return cores
	}
	for _, a := range cluster.Agents {
		if a.HostName == node {
			return cores * a.CPUQuotaFactor(cluster.smtGainInForce())
		}
	}
	return cores
}

// serverNode is the node a server runs on, or is placed on.
func serverNode(server *ServerMonitor) string {
	if server == nil {
		return ""
	}
	if server.WorkingAgent != "" {
		return server.WorkingAgent
	}
	return server.Agent
}

// dockerCPUsOnNode renders the container's CPU cap as docker --cpus on the server's
// node, in logical CPUs (cpuQuotaCoresOnNode): the plan's contract
// (GetDBContainerCPUCapCores, 2 DBU = 2 cores), as the om3 slice quota and the --memory
// cap, never prov-db-cpu-cores alone, which left a 2-DBU ColumnStore server on 1 core
// while its slice allowed 2 (belair-mcs 2026-10-15). A prov-db-cpu-cores that does not
// parse is passed as before.
func (cluster *Cluster) dockerCPUsOnNode(server *ServerMonitor) string {
	if _, err := strconv.ParseFloat(cluster.Conf.ProvCores, 64); err != nil {
		return cluster.Conf.ProvCores + ".0"
	}
	cores := cluster.GetDBContainerCPUCapCores()
	q := cluster.cpuQuotaCoresOnNode(serverNode(server), cores)
	if q == cores && q == math.Trunc(q) {
		return strconv.FormatFloat(q, 'f', 0, 64) + ".0" // unchanged rendering without SMT
	}
	return strconv.FormatFloat(q, 'f', 2, 64)
}
