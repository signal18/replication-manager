// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.
// Redistribution/Reuse of this code is permitted under the GNU v3 license, as
// an additional term, ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integral text.

package cluster

import (
	"fmt"
	"strings"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/gtid"
)

// The position a returning server replicates from (#2554). A MariaDB link on SLAVE_POS resumes
// at gtid_slave_pos, what the server replicated. A server that wrote as a master since its last
// replication has its own transactions only in gtid_binlog_pos: on SLAVE_POS its new source sends
// them again (the source has them, it replicated them from this server), the server applies its
// own transactions a second time and stops on them (an account that exists, 1396; a duplicate
// key, 1062; a missing row, 1032). Its position is then its current one (CURRENT_POS, which
// dbhelper writes MASTER_USE_GTID=SLAVE_POS, MASTER_DEMOTE_TO_SLAVE=1 from MariaDB 10.10), as the
// switchover points an old master.

// ownWritesPastReplicaPosition compares, domain by domain (MariaDB GTID lists), the last GTID of a
// server's binary log (gtid_binlog_pos) with its replica position (gtid_slave_pos): it returns the
// first entry of binlogPos that serverID wrote with a sequence past the replica position's in that
// domain, or in a domain the replica position does not hold, and the replica position's sequence
// there (0 when it holds none). It is MariaDB's rule for gtid_current_pos: such a domain is where
// gtid_current_pos and gtid_slave_pos differ. The entries of other servers never count: a replica
// with log_slave_updates holds its source's GTIDs in its binary log, already in its replica
// position.
func ownWritesPastReplicaPosition(binlogPos, slavePos string, serverID uint64) (own gtid.Gtid, replicaSeq uint64, found bool) {
	replica := make(map[uint64]uint64)
	for _, g := range *gtid.NewList(compactGTIDList(slavePos)) {
		replica[g.DomainID] = g.SeqNo
	}
	for _, g := range *gtid.NewList(compactGTIDList(binlogPos)) {
		if g.ServerID != serverID || g.SeqNo == 0 {
			continue
		}
		if seq, ok := replica[g.DomainID]; !ok || g.SeqNo > seq {
			return g, seq, true
		}
	}
	return gtid.Gtid{}, 0, false
}

// compactGTIDList drops the blanks and line breaks a GTID list variable can hold between its
// entries (gtid.NewList splits on commas only).
func compactGTIDList(s string) string {
	return strings.Join(strings.Fields(s), "")
}

// rejoinReplicaPositionStale reads on the server, at the moment of the re-slave and never from
// the cached variables (F5), whether its replica position is behind transactions it wrote itself
// (ownWritesPastReplicaPosition). MariaDB only: MySQL and Percona replicate on their executed set
// (MASTER_AUTO_POSITION), which holds their own transactions, and PostgreSQL has no such position.
// detail names the transaction, the domain and both positions for the log.
func (server *ServerMonitor) rejoinReplicaPositionStale() (stale bool, detail string, err error) {
	if !server.IsMariaDB() {
		return false, "", nil
	}
	if server.Conn == nil {
		return false, "", fmt.Errorf("no database connection pool to %s", server.URL)
	}
	cluster := server.ClusterGroup
	binlogPos, logs, err := dbhelper.GetVariableByName(server.Conn, "GTID_BINLOG_POS", server.DBVersion)
	cluster.LogSQL(logs, err, server.URL, "Rejoin", config.LvlErr, "Could not read gtid_binlog_pos of %s: %s", server.URL, err)
	if err != nil {
		return false, "", err
	}
	slavePos, logs, err := dbhelper.GetVariableByName(server.Conn, "GTID_SLAVE_POS", server.DBVersion)
	cluster.LogSQL(logs, err, server.URL, "Rejoin", config.LvlErr, "Could not read gtid_slave_pos of %s: %s", server.URL, err)
	if err != nil {
		return false, "", err
	}
	own, seq, found := ownWritesPastReplicaPosition(binlogPos, slavePos, uint64(server.ServerID))
	if !found {
		return false, "", nil
	}
	return true, fmt.Sprintf("its binary log ends on its own transaction %d-%d-%d in domain %d, past its replica position there (sequence %d; gtid_binlog_pos %q, gtid_slave_pos %q)",
		own.DomainID, own.ServerID, own.SeqNo, own.DomainID, seq, compactGTIDList(binlogPos), compactGTIDList(slavePos)), nil
}

// SetReplicationGTIDRejoinPosFromServer points a returning server to master on GTID without
// replaying its own transactions: on its replica position (SetReplicationGTIDSlavePosFromServer)
// when that position covers what it wrote, else on its current position
// (SetReplicationGTIDCurrentPosFromServer), with the reason logged. For the rejoin paths that set
// no position of their own: a path that sets gtid_slave_pos first (a flashback's target, a
// restored backup's) keeps SetReplicationGTIDSlavePosFromServer. A position it cannot read is
// not guessed: the link is left as it is and the error returned.
func (server *ServerMonitor) SetReplicationGTIDRejoinPosFromServer(master *ServerMonitor, reason string) (string, error) {
	cluster := server.ClusterGroup
	stale, detail, err := server.rejoinReplicaPositionStale()
	if err != nil {
		return "", fmt.Errorf("rejoin position of %s not read, link left as it is: %w", server.URL, err)
	}
	if !stale {
		return server.SetReplicationGTIDSlavePosFromServer(master, reason)
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
		"Rejoin of %s on its current position, not its replica position: %s; a replica position would make %s send them again", server.URL, detail, master.URL)
	server.ReplicationLink().Stop(reason)
	return server.SetReplicationGTIDCurrentPosFromServer(master, reason)
}

// rejoinPositionForReset is the replica position a RESET MASTER must leave on a server whose
// replica position is behind its own transactions (rejoinReplicaPositionStale), read before the
// reset: the reset drops its binary log, the only record that it applied them, and a START SLAVE
// on its old replica position would make its source send them again. It is the position the new
// master had received from it at the failover when the crash recorded one (FailoverIOGtid: what
// a rejoin that discards a divergent tail resumes from, as the flashback does), else its
// gtid_current_pos. "" when its replica position covers its own writes (or the server is not
// MariaDB): the reset then needs no position.
func (server *ServerMonitor) rejoinPositionForReset(crash *Crash) (string, error) {
	stale, detail, err := server.rejoinReplicaPositionStale()
	if err != nil || !stale {
		return "", err
	}
	cluster := server.ClusterGroup
	if crash != nil && crash.FailoverIOGtid != nil && len(*crash.FailoverIOGtid) > 0 {
		pos := crash.FailoverIOGtid.Sprint()
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
			"Rejoin of %s: %s; after its RESET MASTER its replica position is set to %s, what %s received from it at the failover", server.URL, detail, pos, crash.ElectedMasterURL)
		return pos, nil
	}
	current, logs, err := dbhelper.GetVariableByName(server.Conn, "GTID_CURRENT_POS", server.DBVersion)
	cluster.LogSQL(logs, err, server.URL, "Rejoin", config.LvlErr, "Could not read gtid_current_pos of %s: %s", server.URL, err)
	if err != nil {
		return "", err
	}
	current = compactGTIDList(current)
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
		"Rejoin of %s: %s; after its RESET MASTER its replica position is set to its current position %s", server.URL, detail, current)
	return current, nil
}

// resetMasterKeepingReplicaPosition is RESET MASTER for a rejoin that resumes replication after it
// (reset-master-reslave, ignore-delta-force): when the server's replica position is behind its own
// transactions, the position of rejoinPositionForReset is set right after the reset (SET GLOBAL
// gtid_slave_pos, the link stopped around it), so the START SLAVE that follows does not replay
// them. A position that cannot be read stops before the reset: the server is left as it was.
func (server *ServerMonitor) resetMasterKeepingReplicaPosition(crash *Crash, reason string) (string, error) {
	cluster := server.ClusterGroup
	pos, err := server.rejoinPositionForReset(crash)
	if err != nil {
		return "", fmt.Errorf("replica position of %s not read, no RESET MASTER: %w", server.URL, err)
	}
	logs, err := server.ResetMaster()
	cluster.LogSQL(logs, err, server.URL, "Rejoin", config.LvlErr, "RESET MASTER on %s failed: %s", server.URL, err)
	if err != nil || pos == "" {
		return logs, err
	}
	server.ReplicationLink().Stop(reason)
	plogs, err := server.ReplicationLink().SetPosition(Position{GTID: pos}, reason)
	cluster.LogSQL(plogs, err, server.URL, "Rejoin", config.LvlErr, "Failed SET GLOBAL gtid_slave_pos = \"%s\" on %s after its RESET MASTER: %s", pos, server.URL, err)
	return logs + ";" + plogs, err
}
