// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"errors"
	"fmt"
	"strings"

	"github.com/signal18/replication-manager/utils/misc"
)

// The server list of a cluster, changed through the API or the GUI (add or remove a database
// monitor), is kept in the cluster's dynamic config like any setting changed there, so it survives
// a restart and reaches the peers through the config git (T25: the save gate alone writes it).
//   - A list that is not set in the system config: db-servers-hosts itself.
//   - A list set in the system config (/etc, the command line, the environment) stays as it is
//     there; a server added on top of it is kept in db-servers-hosts-added and monitored with it.
//     A server of the system config list cannot be removed through the API (it would come back at
//     the next start); a server added on top of it can.

// ErrServerListImmutable: the server is in the cluster's server list as set in the system config.
var ErrServerListImmutable = errors.New("this server is in the server list (db-servers-hosts) set in the system configuration (/etc, the command line or the environment): remove it there")

// ErrServerNotFound: no database server of the cluster has that address.
var ErrServerNotFound = errors.New("not found in the cluster")

// ServerListImmutable tells whether the cluster's server list is set in the system config.
func (cluster *Cluster) ServerListImmutable() bool {
	return cluster.Conf != nil && cluster.Conf.IsVariableImmutable("db-servers-hosts")
}

// immutableHosts is the server list as set in the system config, empty when it is not set there.
func (cluster *Cluster) immutableHosts() []string {
	if cluster.Conf == nil {
		return nil
	}
	v, ok := cluster.Conf.GetImmuableFlag("db-servers-hosts")
	if !ok {
		return nil
	}
	return splitHosts(fmt.Sprintf("%v", v))
}

// inImmutableServerList tells whether a monitored server was made from an entry of the system
// config list (its HostCnf: the entry as written there, a short name where the server's host is
// its FQDN).
func (cluster *Cluster) inImmutableServerList(s *ServerMonitor) bool {
	return s != nil && hostInList(cluster.immutableHosts(), s.HostCnf)
}

// hostsWithAdded is db-servers-hosts with the servers added on top of a system config list, each
// once: the list the cluster monitors. It is also kept in Conf.Hosts.
func (cluster *Cluster) hostsWithAdded() string {
	hosts := splitHosts(cluster.Conf.Hosts)
	for _, h := range splitHosts(cluster.Conf.HostsAdded) {
		if !hostInList(hosts, h) {
			hosts = append(hosts, h)
		}
	}
	cluster.Conf.Hosts = strings.Join(hosts, ",")
	return cluster.Conf.Hosts
}

// recordServerAdded keeps a server just added (hosts: the new list) in the dynamic config.
func (cluster *Cluster) recordServerAdded(srv, hosts string) {
	if cluster.ServerListImmutable() {
		added := splitHosts(cluster.Conf.HostsAdded)
		if !hostInList(added, srv) {
			added = append(added, srv)
		}
		cluster.Conf.HostsAdded = strings.Join(added, ",")
		cluster.Conf.SetDynamicFlag("db-servers-hosts-added", cluster.Conf.HostsAdded)
	} else {
		cluster.Conf.SetDynamicFlag("db-servers-hosts", hosts)
	}
	cluster.Save()
}

// recordServerRemoved keeps the list after a removal (hosts: the new list) in the dynamic config.
func (cluster *Cluster) recordServerRemoved(srv, hosts string) {
	if cluster.ServerListImmutable() {
		kept := make([]string, 0)
		for _, h := range splitHosts(cluster.Conf.HostsAdded) {
			if !hostInList([]string{srv}, h) {
				kept = append(kept, h)
			}
		}
		cluster.Conf.HostsAdded = strings.Join(kept, ",")
		cluster.Conf.SetDynamicFlag("db-servers-hosts-added", cluster.Conf.HostsAdded)
	} else {
		cluster.Conf.SetDynamicFlag("db-servers-hosts", hosts)
	}
	cluster.Save()
}

// canAddDatabaseServer: a new database server takes one node of the cluster's DBU plan (the plan
// is per node, prov-db-dbu; the cluster contract is prov-db-dbu x #nodes). The plan pot must be
// able to sell those units, the same gate as a plan increase (CanPlanIncrease); a cluster with no
// resource ledger has no pot to check.
func (cluster *Cluster) canAddDatabaseServer() error {
	if cluster.resources == nil || cluster.Conf.ProvDbDbu <= 0 {
		return nil
	}
	if ok, reason := cluster.resources.CanPlanIncrease(cluster.Name, ProfileDatabase, float64(cluster.Conf.ProvDbDbu)); !ok {
		return fmt.Errorf("no room in the DBU plan pot for one more database server (%d DBU per node): %s", cluster.Conf.ProvDbDbu, reason)
	}
	return nil
}

func splitHosts(list string) []string {
	out := make([]string, 0)
	for _, h := range strings.Split(list, ",") {
		if h = strings.TrimSpace(h); h != "" {
			out = append(out, h)
		}
	}
	return out
}

// hostInList compares host and port exactly, a missing port being the default one (as
// declaredDBServer): "db1" and "db1:3306" are the same server.
func hostInList(list []string, srv string) bool {
	host, port := misc.SplitHostPort(strings.TrimSpace(srv))
	for _, h := range list {
		if eh, ep := misc.SplitHostPort(h); strings.EqualFold(eh, host) && ep == port {
			return true
		}
	}
	return false
}
