// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.
// Redistribution/Reuse of this code is permitted under the GNU v3 license, as
// an additional term, ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integral text.

package cluster

import (
	"fmt"
	"slices"

	_ "github.com/lib/pq"

	"github.com/signal18/replication-manager/config"
)

func (server *ServerMonitor) Uprovision() {
	cluster := server.ClusterGroup
	// one provisioning operation of the cluster at a time (#1769)
	cluster.provisioningMutex.Lock()
	defer cluster.provisioningMutex.Unlock()
	if err := cluster.OpenSVCUnprovisionDatabaseService(server); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not unprovision database service %s: %s", server.ServiceName, err)
	}
}

func (server *ServerMonitor) Provision() {
	cluster := server.ClusterGroup
	// one provisioning operation of the cluster at a time (#1769); the result is returned now
	// (design 2.2): sent on the old shared channel with no reader, it blocked this goroutine
	cluster.provisioningMutex.Lock()
	defer cluster.provisioningMutex.Unlock()
	if err := cluster.OpenSVCProvisionDatabaseService(server); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not provision database service %s: %s", server.ServiceName, err)
	}
}

// openSVCRefreshWorkingAgent sets the server's working agent to the node the daemon runs its
// service on (GetWorkingOrchestratorNode).
func (cluster *Cluster) openSVCRefreshWorkingAgent(server *ServerMonitor) error {

	srvname := server.ServiceName

	svc := cluster.OpenSVCConnect()
	agents, err := svc.GetServiceNodeFromState(srvname)
	if err != nil {
		return fmt.Errorf("unable to get database agent from OpenSVC: %v", err)
	}

	if len(agents) == 0 {
		return fmt.Errorf("no database agents found for service %s", srvname)
	}

	server.workingAgentMu.Lock()
	defer server.workingAgentMu.Unlock()
	if !slices.Contains(agents, server.Agent) {
		server.WorkingAgent = agents[0]
	} else {
		server.WorkingAgent = server.Agent
	}

	return nil
}
