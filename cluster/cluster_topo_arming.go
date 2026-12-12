// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"net"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/misc"
)

// The first arming of a master (#2508). When no master is known (a start, a reload), the topology
// discovery arms the server every replica of the cluster replicates from, read on the replicas;
// never a server for the binlog dump threads it has (WAL senders and unused replication slots on
// PostgreSQL): replication-manager's own binlog readers, a CDC, a backup tool or a WAL archiver open
// such sessions on any server, a standalone one included. The count is logged as a hint. Once a
// master is armed nothing here changes: it is kept as before (sticky), the split-brain branch
// included. See doc/implementation/cluster/FIRST_MASTER_ARMING.md.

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

// masterFromReplicas is the server every replica of the cluster replicates from, directly or through
// another replica of the cluster (an intermediate replica: a relay tier). nil when a replica
// replicates from no server of the cluster, when the replicas lead to different servers, or in a
// ring, where every server replicates from another (a multi-master pair or ring keeps its own
// election).
func (cluster *Cluster) masterFromReplicas() *ServerMonitor {
	return cluster.masterFromReplicaList(cluster.slaves)
}

// masterFromReplicaList is masterFromReplicas for the replicas listed (the saved master's decision
// lists the replicas answering before the discovery lists cluster.slaves, #2508).
func (cluster *Cluster) masterFromReplicaList(slaves []*ServerMonitor) *ServerMonitor {
	source := make(map[*ServerMonitor]*ServerMonitor, len(slaves))
	for _, sl := range slaves {
		src := cluster.replicaSource(sl)
		if src == nil {
			return nil
		}
		source[sl] = src
	}
	var root *ServerMonitor
	for _, sl := range slaves {
		top := source[sl]
		for hops := 0; ; hops++ {
			next, isReplica := source[top]
			if !isReplica {
				break
			}
			if hops >= len(slaves) {
				return nil
			}
			top = next
		}
		if root != nil && top != root {
			return nil
		}
		root = top
	}
	return root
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
