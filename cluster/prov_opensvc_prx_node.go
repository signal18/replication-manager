// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//
//	Stephane Varoqui  <svaroqui@gmail.com>
//
// This source code is licensed under the GNU General Public License, version 3.
// Redistribution/Reuse of this code is permitted under the GNU v3 license, as
// an additional term, ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integral text.
package cluster

import (
	"fmt"
	"slices"
)

// openSVCRefreshProxyWorkingAgent sets the proxy's working agent to the node the daemon runs
// its service on (GetWorkingOrchestratorNode).
func (cluster *Cluster) openSVCRefreshProxyWorkingAgent(proxy *Proxy) error {

	srvname := cluster.Name + "/svc/" + proxy.GetName()

	svc := cluster.OpenSVCConnect()
	agents, err := svc.GetServiceNodeFromState(srvname)
	if err != nil {
		return fmt.Errorf("unable to get database agent from OpenSVC: %v", err)
	}

	if len(agents) == 0 {
		return fmt.Errorf("no database agents found for service %s", srvname)
	}

	proxy.workingAgentMu.Lock()
	if !slices.Contains(agents, proxy.GetAgent()) {
		proxy.WorkingAgent = agents[0]
	} else {
		proxy.WorkingAgent = proxy.GetAgent()
	}
	proxy.workingAgentMu.Unlock()

	return nil
}
