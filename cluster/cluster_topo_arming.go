// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"fmt"
	"net"
	"strings"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/misc"
)

// The first arming of a master (#2508). When no master is known (a start, a reload), the topology
// discovery arms the server every replica of the cluster replicates from, read on the replicas;
// never a server for the binlog dump threads it has (WAL senders and unused replication slots on
// PostgreSQL): replication-manager's own binlog readers, a CDC, a backup tool or a WAL archiver open
// such sessions on any server, a standalone one included. The count is logged as a hint. Replicas
// that lead to two servers or more arm nothing, and ERR00147 names those servers with their replicas
// (#2544). Once a master is armed nothing here changes: it is kept as before (sticky), the
// split-brain branch included. A server the replicas lead to that is down is kept as the master that
// failed, never set Master (#2677, setMasterFromReplicas). See
// doc/implementation/cluster/FIRST_MASTER_ARMING.md.

// armsMasterFromReplicas: the targets whose master, when none is known, is the server every replica
// replicates from: all but active-passive (its master is armed by rule), Galera and group replication
// (their members elect it). The configured target is read as written, as the inference always did: a
// target left at its default (master-slave) with a legacy flag set keeps the inference.
func (cluster *Cluster) armsMasterFromReplicas() bool {
	switch cluster.Conf.TopologyTarget {
	case config.TopoActivePassive, config.TopoMultiMasterWsrep, config.TopoMultiMasterGrouprep:
		return false
	}
	return true
}

// serverCheckInFlight: a server's check of this pass is still running (past its deadline, CheckLate),
// so its replication is not read yet for this pass.
func (cluster *Cluster) serverCheckInFlight() bool {
	for _, s := range cluster.Servers {
		if s != nil && s.monitorPhase.Load() != serverPhaseIdle {
			return true
		}
	}
	return false
}

// replicaSource is the server of the cluster that replica sl replicates from on the cluster's channel
// (replication-source-name), nil when it is none of them. A replica connected to its source names it
// by server id (Master_Server_Id; on PostgreSQL the id the monitor gives the source it recognized);
// otherwise, or when no server has that id, by the source host and port it is set to: as written, as
// a server's resolved address, or once the name is resolved (an alias, a CNAME, sameServerAddress).
// A name is resolved only when no server matches it as written, and only once it answers at all: an
// unresolvable name costs one bounded lookup, not one per server.
func (cluster *Cluster) replicaSource(sl *ServerMonitor) *ServerMonitor {
	ss, err := sl.GetSlaveStatus(sl.ReplicationSourceName)
	if err != nil || ss == nil {
		return nil
	}
	if ss.MasterServerID != 0 && ss.SlaveIORunning.String == "Yes" {
		// a server id two servers share (WARN0087) names neither of them: the host does
		var byID *ServerMonitor
		for _, s := range cluster.Servers {
			if s != nil && s != sl && s.ServerID == ss.MasterServerID {
				if byID != nil {
					byID = nil
					break
				}
				byID = s
			}
		}
		if byID != nil {
			return byID
		}
	}
	host, port := misc.Unbracket(ss.MasterHost.String), ss.MasterPort.String
	if host == "" {
		return nil
	}
	for _, s := range cluster.Servers {
		if s != nil && s != sl && s.Port == port && (s.Host == host || (s.IP != "" && s.IP == host)) {
			return s
		}
	}
	if net.ParseIP(host) != nil || len(resolveServerAddrs(host)) == 0 {
		return nil
	}
	for _, s := range cluster.Servers {
		if s != nil && s != sl && sameServerAddress(host, port, s) {
			return s
		}
	}
	return nil
}

// replicaRoot is a server some replicas of the cluster lead to, with those replicas.
type replicaRoot struct {
	server   *ServerMonitor
	replicas []*ServerMonitor
}

// masterFromReplicas is the server every replica of the cluster replicates from, directly or through
// another replica of the cluster (an intermediate replica: a relay tier). nil when a replica
// replicates from no server of the cluster, when the replicas lead to different servers, or in a
// ring, where every server replicates from another (a multi-master pair or ring keeps its own
// election). When the replicas lead to different servers, conflict lists each of them with its
// replicas, in the order of the replicas (ERR00147 names them, #2544); it is nil otherwise.
func (cluster *Cluster) masterFromReplicas() (master *ServerMonitor, conflict []replicaRoot) {
	source := make(map[*ServerMonitor]*ServerMonitor, len(cluster.slaves))
	for _, sl := range cluster.slaves {
		src := cluster.replicaSource(sl)
		if src == nil {
			return nil, nil
		}
		source[sl] = src
	}
	var roots []replicaRoot
	for _, sl := range cluster.slaves {
		top := source[sl]
		for hops := 0; ; hops++ {
			next, isReplica := source[top]
			if !isReplica {
				break
			}
			if hops >= len(cluster.slaves) {
				return nil, nil
			}
			top = next
		}
		known := false
		for i := range roots {
			if roots[i].server == top {
				roots[i].replicas = append(roots[i].replicas, sl)
				known = true
				break
			}
		}
		if !known {
			roots = append(roots, replicaRoot{server: top, replicas: []*ServerMonitor{sl}})
		}
	}
	switch len(roots) {
	case 0:
		return nil, nil
	case 1:
		return roots[0].server, nil
	}
	return nil, roots
}

// setMasterFromReplicas makes m, the server every replica of the cluster replicates from
// (masterFromReplicas), the cluster's master. A server that answers is armed: set Master. A server that
// is down for the failure detection, Failed or refused (IsFailed), or its last check failed with its
// failures at the count that declares a server failed (DatabaseDown), is kept as the master that failed:
// the master pointer is the same, its state and previous state stay as the detection set them. Set
// Master, it read Master at every pass while each check of it failed: a child cluster's server still
// replicates from a dead master, TopologyClusterDown drops that master for want of a live replica of
// the cluster's own, the inference found it again through the child's link, and neither the failover
// nor ERR00002 saw a failed master (#2677). Kept Failed, the failover, ERR00002 and the server's return
// read its state as the detection gives it. A count left from before a check that answered is not a
// failure: a Suspect server keeps its count until its state changes.
func (cluster *Cluster) setMasterFromReplicas(m *ServerMonitor) {
	cluster.master = m
	if m.IsFailed() || (cluster.DatabaseDown(m) && m.failedLastCheck()) {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTopology, config.LvlDbg,
			"Server %s, the server every replica of the cluster replicates from, is down: kept as the failed master, not set master", m.URL)
		return
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTopology, config.LvlInfo, "Server %s was set master: every replica of the cluster replicates from it", m.URL)
	m.SetMaster()
}

// replicaRootsText names each server the replicas lead to with its replicas, for ERR00147:
// "db1:3306 (replicas db2:3306, db3:3306), db4:3306 (replica db5:3306)".
func replicaRootsText(roots []replicaRoot) string {
	parts := make([]string, 0, len(roots))
	for _, r := range roots {
		urls := make([]string, 0, len(r.replicas))
		for _, sl := range r.replicas {
			urls = append(urls, sl.URL)
		}
		what := "replica"
		if len(urls) > 1 {
			what = "replicas"
		}
		parts = append(parts, fmt.Sprintf("%s (%s %s)", r.server.URL, what, strings.Join(urls, ", ")))
	}
	return strings.Join(parts, ", ")
}

// hintDumpThreadsWithoutMaster logs, once per change, the binlog dump threads of a server that no
// master being known does not arm (#2508): what a count-based discovery would have armed.
func (cluster *Cluster) hintDumpThreadsWithoutMaster(sv *ServerMonitor) {
	if sv.hintedBinlogDumpThreads == sv.BinlogDumpThreads {
		return
	}
	sv.hintedBinlogDumpThreads = sv.BinlogDumpThreads
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTopology, config.LvlInfo,
		"Server %s has %d binlog dump thread(s) and no master is known: not armed for them, the master is the server every replica of the cluster replicates from",
		sv.URL, sv.BinlogDumpThreads)
}
