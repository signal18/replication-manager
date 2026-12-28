// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

// What the external tests of this directory (package cluster_test, which build the proxies of
// plugins/proxies) reach of the package's unexported code. Compiled into the tests only.

// OpenSVCAddProxyKindSections is openSVCAddProxyKindSections (prov_opensvc_prx.go).
func (cluster *Cluster) OpenSVCAddProxyKindSections(svcsection map[string]map[string]string, pri DatabaseProxy) {
	cluster.openSVCAddProxyKindSections(svcsection, pri)
}

// ProxyGetsHost is proxyGetsHost (prov_host_guest.go).
func ProxyGetsHost(prx DatabaseProxy) bool { return proxyGetsHost(prx) }
