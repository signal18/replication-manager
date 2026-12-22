// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package cluster

// The localhost orchestrator runs a proxy as a process on the monitor's own host: the proxy does
// it (HostProcessProxy, #2691); a proxy without that capability has nothing to run here.

func (cluster *Cluster) LocalhostProvisionProxyService(pri DatabaseProxy) error {
	pri.GetProxyConfig()
	if p, ok := pri.(HostProcessProxy); ok {
		return p.ProvisionProcess()
	}
	return nil
}

// LocalhostUnprovisionProxyService returns the first error of the proxy's removal (design 2.2).
func (cluster *Cluster) LocalhostUnprovisionProxyService(pri DatabaseProxy) error {
	if p, ok := pri.(HostProcessProxy); ok {
		return p.UnprovisionProcess()
	}
	return nil
}

func (cluster *Cluster) LocalhostStartProxyService(pri DatabaseProxy) error {
	if p, ok := pri.(HostProcessProxy); ok {
		p.StartProcess()
	}
	return nil
}

func (cluster *Cluster) LocalhostStopProxyService(pri DatabaseProxy) error {
	if p, ok := pri.(HostProcessProxy); ok {
		p.StopProcess()
	}
	return nil
}
