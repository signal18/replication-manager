// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package opensvc

import (
	"fmt"
	"strings"

	"gopkg.in/ini.v1"
)

// Where a service runs, as the agent says: the nodes of its live definition (a refresh keeps the
// placement it was provisioned with) and the node its daemon runs it on (its working agent).

// ServiceNodes reads the live service's DEFAULT.nodes: a template refresh keeps the placement
// the service was provisioned with (one node: pinned, its data is there only; several: failover
// on exactly those nodes, where its volume is).
func (b *Backend) ServiceNodes(serviceName string) ([]string, error) {
	parts := strings.SplitN(serviceName, "/", 3)
	if len(parts) != 3 {
		return nil, fmt.Errorf("invalid service name format %q, expected namespace/kind/name", serviceName)
	}
	raw, err := b.Svc.GetObjectConfigFileV3(parts[0], parts[1], parts[2])
	if err != nil {
		return nil, fmt.Errorf("placement of %s unknown, template not refreshed: %w", serviceName, err)
	}
	return LiveConfigNodes(raw)
}

// LiveConfigNodes parses a service definition's DEFAULT.nodes.
func LiveConfigNodes(b []byte) ([]string, error) {
	cfg, err := ini.Load(b)
	if err != nil {
		return nil, err
	}
	return strings.Fields(cfg.Section("DEFAULT").Key("nodes").String()), nil
}

// RunningNodes are the nodes the daemon runs the service on (the working agent is chosen among
// them); none is an error.
func (b *Backend) RunningNodes(serviceName string) ([]string, error) {
	agents, err := b.Svc.GetServiceNodeFromState(serviceName)
	if err != nil {
		return nil, fmt.Errorf("unable to get database agent from OpenSVC: %v", err)
	}
	if len(agents) == 0 {
		return nil, fmt.Errorf("no database agents found for service %s", serviceName)
	}
	return agents, nil
}
