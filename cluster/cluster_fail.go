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
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/gtid"
	"github.com/signal18/replication-manager/utils/state"
	"github.com/signal18/replication-manager/utils/version"
)

// MasterFailover triggers a leader change and returns the new master URL when single possible leader
func (cluster *Cluster) MasterFailover(fail bool) bool {
	if cluster.Conf.ActivePassive {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Failover/Switchover not allowed in active-passive mode")
		return false
	}
	// Failover under arbitration is gated by the arbitrator's per-failover
	// winner check (isActiveArbitration, in the CheckFailed false-positive
	// chain) — the 3.0 model. It must NOT be gated on the active/standby
	// status: that status is a continuous leader election used by config
	// sync and the scheduler, and it cannot reliably latch, so requiring it
	// here deadlocked failover (a healthy node whose peer is standby could
	// never promote, so it could never fail over). The arbitrator, asked at
	// the moment of failure, picks the single winner.

	if cluster.GetTopology() == config.TopoMultiMasterRing || cluster.GetTopology() == config.TopoMultiMasterWsrep || cluster.GetTopology() == config.TopoMultiMasterGrouprep {
		res := cluster.VMasterFailover(fail)
		return res
	}
	if cluster.IsInFailover() {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Cancel already in failover")
		return false
	}

	if !fail {
		cluster.SetState("ERR00100", state.State{ErrType: "ERR00100", ErrDesc: fmt.Sprintf(clusterError["ERR00100"], time.Now().Format(time.RFC3339)), ErrFrom: "SWITCHOVER"})
	}

	cluster.StateMachine.SetFailoverState()
	defer cluster.StateMachine.RemoveFailoverState()
	if cluster.isPostgresStreaming() || cluster.isPostgresLogical() {
		// its own failover: none of the statements below exists on PostgreSQL
		return cluster.postgresFailover(fail)
	}
	// Phase 1: Cleanup and election
	var err error
	if !fail {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "--------------------------")
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Starting master switchover")
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "--------------------------")
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Checking long running updates on master %d", cluster.Conf.SwitchWaitWrite)
		if cluster.master == nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Cannot switchover without a master")
			return false
		}
		if cluster.master.Conn == nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Cannot switchover without a master connection")
			return false
		}
		if !cluster.waitLongRunningWrites(cluster.master) {
			return false
		}

		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Flushing tables on master %s", cluster.master.URL)
		if !cluster.flushTablesBeforeSwitchover(cluster.master) {
			return false
		}

	} else {
		if cluster.Conf.MultiMasterGrouprep {
			// group replication auto elect a new master in case of failure do nothing
			return true
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "------------------------")
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Starting master failover")
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "------------------------")
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Electing a new master")
	for _, s := range cluster.slaves {
		s.Refresh()
	}
	var key int
	if fail {
		key = cluster.electFailoverCandidate(cluster.slaves, true)
	} else {
		key = cluster.electSwitchoverCandidate(cluster.slaves, true)
	}
	if key == -1 {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "No candidates found")
		return false
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Slave %s has been elected as a new master", cluster.slaves[key].URL)

	if fail && !cluster.isSlaveElectable(cluster.slaves[key], true) {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Elected slave have issue cancelling failover: %v", cluster.slaves[key].URL)
		return false
	}
	// Shuffle the server list
	var skey int
	for k, server := range cluster.Servers {
		if cluster.slaves[key].URL == server.URL {
			skey = k
			break
		}
	}
	cluster.oldMaster = cluster.master
	cluster.master = cluster.Servers[skey]
	cluster.master.SetMaster()
	if !cluster.Conf.MultiMaster {
		cluster.slaves[key].delete(&cluster.slaves)
	}
	cluster.failoverPreScript(fail)

	// Phase 2: Reject updates and sync slaves on switchover
	var readLock *lockSession
	if !fail {
		readLock = cluster.oldMaster.freeze()
		// The old master's read lock ends with the switchover whatever path leaves it, a panic
		// included; once phase 4 released it, this is a no-op (#2553).
		defer readLock.release(cluster.dbExecTimeout())
	}
	// Sync candidate depending on the master status.
	// If it's a switchover, use MASTER_POS_WAIT to sync.
	// If it's a failover, wait for the SQL thread to read all relay logs.
	// If maxsclale we should wait for relay catch via old style

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Waiting for candidate master %s to apply relay log", cluster.master.URL)
	err = cluster.master.ReadAllRelayLogs()
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Error while reading relay logs on candidate %s: %s", cluster.master.URL, err)
	}

	//cluster.failoverCrash()

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Save replication status and crash infos before opening traffic")
	ms, err := cluster.master.GetSlaveStatus(cluster.master.ReplicationSourceName)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Failover can not fetch replication info on new master: %s", err)
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "master_log_file=%s", ms.MasterLogFile.String)
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "master_log_pos=%s", ms.ReadMasterLogPos.String)
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Candidate semisync %t", cluster.master.SemiSyncSlaveStatus)
	crash := new(Crash)
	if !fail {
		crash.Switchover = true
	}
	crash.UnixTimestamp = time.Now().Unix()
	crash.URL = cluster.oldMaster.URL
	crash.ElectedMasterURL = cluster.master.URL
	crash.FailoverMasterLogFile, crash.FailoverMasterLogPos = failoverSourcePosition(ms)
	crash.NewMasterLogFile = cluster.master.BinaryLogFile
	crash.NewMasterLogPos = cluster.master.BinaryLogPos
	if cluster.master.DBVersion.IsMariaDB() {
		if cluster.Conf.MxsBinlogOn {
			crash.FailoverIOGtid = cluster.master.CurrentGtid
		} else {
			crash.FailoverIOGtid = gtid.NewList(ms.GtidIOPos.String)
		}
	} else if cluster.master.DBVersion.IsMySQLOrPerconaGreater57() && cluster.master.HasGTIDReplication() {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "MySQL GTID saving crash info for replication ExexecutedGtidSet %s", ms.ExecutedGtidSet.String)
		crash.FailoverIOGtid = gtid.NewMySQLList(strings.ToUpper(ms.ExecutedGtidSet.String), cluster.GetCrcTable())
	}
	cluster.master.FailoverSemiSyncSlaveStatus = cluster.master.SemiSyncSlaveStatus
	crash.FailoverSemiSyncSlaveStatus = cluster.master.SemiSyncSlaveStatus
	crash.FailoverSemiSyncMasterStatus = cluster.oldMaster != nil && cluster.oldMaster.SemiSyncMasterStatus

	// if relay server than failover and switchover converge to a new binlog  make this happen
	var relaymaster *ServerMonitor
	if cluster.Conf.MxsBinlogOn || cluster.Conf.MultiTierSlave {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Candidate master has to catch up with relay server log position")
		relaymaster = cluster.GetRelayServer()
		if relaymaster != nil {
			rs, err := relaymaster.GetSlaveStatus(relaymaster.ReplicationSourceName)
			if err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Can't find slave status on relay server %s", relaymaster.URL)
			}
			relaymaster.Refresh()

			binlogfiletoreach, _ := strconv.Atoi(strings.Split(rs.MasterLogFile.String, ".")[1])
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Relay server log pos reached %d", binlogfiletoreach)
			logs, err := dbhelper.ResetMaster(cluster.master.Conn, cluster.Conf.MasterConn, cluster.master.DBVersion)
			cluster.LogSQL(logs, err, cluster.master.URL, "MasterFailover", config.LvlInfo, "Reset Master on candidate Master")
			ctbinlog := 0
			for ctbinlog < binlogfiletoreach {
				ctbinlog++
				logs, err := dbhelper.FlushBinaryLogsLocal(cluster.master.Conn)
				cluster.LogSQL(logs, err, cluster.master.URL, "MasterFailover", config.LvlInfo, "Flush Log on new Master %d", ctbinlog)
			}
			time.Sleep(2 * time.Second)
			sms, logs, err := dbhelper.GetMasterStatus(cluster.master.Conn, cluster.master.DBVersion)
			cluster.master.FailoverMasterLogFile = sms.File
			cluster.master.FailoverMasterLogPos = "4"
			crash.FailoverMasterLogFile = sms.File
			crash.FailoverMasterLogPos = "4"
			cluster.LogSQL(logs, err, cluster.master.URL, "MasterFailover", config.LvlInfo, "Backing up master pos %s %s", crash.FailoverMasterLogFile, crash.FailoverMasterLogPos)

		} else {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "No relay server found")
		}
	} // end relay server

	// Phase 3: Prepare new master
	if !cluster.Conf.MultiMaster && !cluster.Conf.MultiMasterGrouprep {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Stopping slave threads on new master")
		if cluster.master.DBVersion.IsMariaDB() || cluster.master.DBVersion.Minor < 7 {
			logs, err := cluster.master.ReplicationLink().Stop(failoverOrSwitchover(fail))
			cluster.LogSQL(logs, err, cluster.master.URL, "MasterFailover", config.LvlErr, "Failed stopping slave on new master %s %s", cluster.master.URL, err)
		}
		if cluster.master.ClusterGroup.Conf.FailoverSemiSyncState {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Enable semisync leader and disable semisync replica on %s", cluster.master.URL)
			logs, err := cluster.master.SetSemiSyncLeader()
			cluster.LogSQL(logs, err, cluster.master.URL, "Rejoin", config.LvlErr, "Failed enable semisync leader and disable semisync replica on %s %s", cluster.master.URL, err)
		}
	}
	cluster.Crashes = append(cluster.Crashes, crash)
	// Write this failover's crash to its OWN crash-bin dir + crash.json the moment
	// it happens (option B) so the majority's disk reflects the crash immediately
	// and its history (scanned from crash-bin dirs) stays synchronized. The old
	// master's binlog delta is filled in later at rejoin (saveBinlog, same dir).
	cluster.ensureCrashArchive(crash)
	cluster.LoadFailoverHistory()
	cluster.ConfigManager.SaveConfig(cluster, true)

	if !cluster.Conf.MultiMaster && !cluster.Conf.MultiMasterGrouprep {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Resetting slave on new master and set read/write mode on")
	}
	err = openNewMaster(cluster.master.ReplicationLink(), failoverOrSwitchover(fail), !cluster.Conf.MultiMaster && !cluster.Conf.MultiMasterGrouprep, !fail, cluster.master.Refresh, cluster.master.SetReadWrite)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Could not set new master as read-write")
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Failover proxies")
	cluster.failoverProxies()
	cluster.failoverProxiesWaitMonitor()
	cluster.failoverPostScript(fail)
	cluster.failoverEnableEventScheduler()
	// Insert a bogus transaction in order to have a new GTID pos on master
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Inject fake transaction on new master %s ", cluster.master.URL)
	// On a session of its own, bounded on both sides: behind a read lock left on the new master it waited
	// 17 minutes in the monitoring tick (#2553).
	logs, err := cluster.master.execOnLockSession(cluster.switchoverLockTimeout(), dbhelper.FlushTables)
	cluster.LogSQL(logs, err, cluster.master.URL, "MasterFailover", config.LvlErr, "Could not flush tables on new master for fake trx %s", err)
	if lockWaitExpired(err) {
		cluster.setSwitchoverLockWaitState(cluster.master, "FLUSH TABLES (its first transaction as master)", err, "that transaction is not written: the next write on the new master gives it its first GTID")
	}

	if !fail {
		// Get latest GTID pos
		//cluster.master.Refresh() moved just before opening writes
		cluster.oldMaster.Refresh()

		// ********
		// Phase 4: Demote old master to slave
		// ********
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Killing new connections on old master showing before update route")
		dbhelper.KillThreads(cluster.oldMaster.Conn, cluster.oldMaster.DBVersion)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Switching old leader to slave")
		// UNLOCK TABLES on the session that took the read lock, then that session closed: through the pool
		// it ran on another session and the lock stayed on an idle one (#2553). The KillThreads above
		// usually ended the session already, and its lock with it: the error is then expected.
		logs, err := readLock.release(cluster.dbExecTimeout())
		cluster.LogSQL(logs, err, cluster.oldMaster.URL, "MasterFailover", config.LvlInfo, "UNLOCK TABLES on the read-lock session of old master %s: %s (the session is closed, the lock with it)", cluster.oldMaster.URL, err)

		// Moved in freeze
		//cluster.oldMaster.StopSlave() // This is helpful in some cases the old master can have an old replication running
		one_shoot_slave_pos := false
		if cluster.oldMaster.DBVersion.IsMariaDB() && !cluster.oldMaster.HaveMariaDBGTID && cluster.oldMaster.DBVersion.Major >= 10 && cluster.Conf.SwitchoverCopyOldLeaderGtid {
			logs, err := cluster.oldMaster.ReplicationLink().SetPosition(Position{GTID: cluster.master.GTIDBinlogPos.Sprint()}, failoverOrSwitchover(fail))
			cluster.LogSQL(logs, err, cluster.oldMaster.URL, "MasterFailover", config.LvlErr, "Could not set old master gtid_slave_pos , reason: %s", err)
			one_shoot_slave_pos = true
		}

		cluster.LogSQL(logs, err, cluster.oldMaster.URL, "MasterFailover", config.LvlErr, "Could not check old master GTID status: %s", err)
		var changeMasterErr error
		var changemasteropt dbhelper.ChangeMasterOpt
		changemasteropt.Host = cluster.master.Host
		changemasteropt.Port = cluster.master.Port
		changemasteropt.User = cluster.GetRplUser()
		changemasteropt.Password = cluster.GetRplPass()
		changemasteropt.Logfile = cluster.master.BinaryLogFile
		changemasteropt.Logpos = cluster.master.BinaryLogPos
		changemasteropt.Retry = strconv.Itoa(cluster.Conf.ForceSlaveHeartbeatRetry)
		changemasteropt.Heartbeat = strconv.Itoa(cluster.Conf.ForceSlaveHeartbeatTime)
		changemasteropt.RetryCount = strconv.Itoa(cluster.Conf.MasterRetryCount)
		changemasteropt.SSL = cluster.Conf.ReplicationSSL
		changemasteropt.Channel = cluster.Conf.MasterConn
		changemasteropt.IsDelayed = cluster.oldMaster.IsDelayed
		changemasteropt.Delay = strconv.Itoa(cluster.oldMaster.ClusterGroup.Conf.HostsDelayedTime)
		changemasteropt.PostgressDB = cluster.master.PostgressDB
		oldmasterneedslavestart := true
		if !cluster.oldMaster.HasMariaDBGTID() && !cluster.oldMaster.HasMySQLGTID() {
			changemasteropt.Mode = "POSITIONAL"
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Doing positional switch of old Master")
		} else if cluster.oldMaster.HasMySQLGTID() {
			// We can do MySQL 5.7 style failover
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Doing MySQL GTID switch of the old master")
			changemasteropt.Mode = "MASTER_AUTO_POSITION"
		} else if !cluster.Conf.MxsBinlogOn {
			// current pos is needed on old master as writes diverges from slave pos
			// if gtid_slave_pos was forced use slave_pos : positional to GTID promotion
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Doing MariaDB GTID switch of the old master")
			if one_shoot_slave_pos {
				changemasteropt.Mode = "SLAVE_POS"
			} else {
				changemasteropt.Mode = "CURRENT_POS"
			}
		} else {
			// Is Maxscale
			// Don't start slave until the relay as been point to new master
			oldmasterneedslavestart = false
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Pointing old master to relay server")
			if relaymaster.MxsHaveGtid {
				changemasteropt.Mode = "SLAVE_POS"
				changemasteropt.Host = relaymaster.Host
				changemasteropt.Port = relaymaster.Port
			} else {
				changemasteropt.Mode = "POSITIONAL"
				changemasteropt.Host = relaymaster.Host
				changemasteropt.Port = relaymaster.Port
				changemasteropt.Logfile = crash.FailoverMasterLogFile
				changemasteropt.Logpos = crash.FailoverMasterLogPos
			}
		}
		logs, changeMasterErr = cluster.oldMaster.ReplicationLink().ChangeSource(SourceOf(changemasteropt), changemasteropt, failoverOrSwitchover(fail))
		cluster.LogSQL(logs, changeMasterErr, cluster.oldMaster.URL, "MasterFailover", config.LvlErr, "Change master failed on old master, reason:%s ", changeMasterErr)
		startSlaveErr := error(nil)
		if oldmasterneedslavestart {
			logs, startSlaveErr = cluster.oldMaster.ReplicationLink().Start(failoverOrSwitchover(fail))
			cluster.LogSQL(logs, startSlaveErr, cluster.oldMaster.URL, "MasterFailover", config.LvlErr, "Start slave failed on old master,%s reason:  %s ", cluster.oldMaster.URL, startSlaveErr)
			err = startSlaveErr
		}
		if changeMasterErr == nil && startSlaveErr == nil {
			// The old master is re-slaved by the switchover itself, never by the rejoin
			// path, and a switchover has no divergent tail by construction (old master
			// frozen under FTWRL, candidate caught up before promotion). Stamp the outcome
			// the rejoin would: the record leaves the working set and history shows
			// "no-divergence" instead of a crash awaiting analysis.
			cluster.finishCrashRecord(crash, RejoinResultNoDivergence)
		}

		if !cluster.Conf.ActivePassive && cluster.Conf.ReadOnly {
			logs, err = cluster.oldMaster.SetReadOnly()
			cluster.LogSQL(logs, err, cluster.oldMaster.URL, "MasterFailover", config.LvlErr, "Could not set old master as read-only, %s", err)
			/*	} else {
				logs, err = cluster.oldMaster.SetReadWrite()
				cluster.LogSQL(logs, err, cluster.oldMaster.URL, "MasterFailover", config.LvlErr, "Could not set old master as read-write, %s", err)
			*/
		} else if cluster.Conf.MultiMaster && cluster.Conf.MultiMasterConcurrentWrite {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "topology multi-master, remove read_only on old master")
			err = cluster.oldMaster.SetReadWrite()
			if err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Could not set old master as read-write, %s", err)
			}
		}

		if cluster.Conf.SwitchDecreaseMaxConn {
			logs, err := dbhelper.SetMaxConnections(cluster.oldMaster.Conn, cluster.oldMaster.maxConn, cluster.oldMaster.DBVersion)
			cluster.LogSQL(logs, err, cluster.oldMaster.URL, "MasterFailover", config.LvlErr, "Could not set max connection, %s", err)
		}
		if cluster.Conf.SwitchLockUserOnFreeze {
			err = cluster.oldMaster.UnLockUsers()
			cluster.LogSQL(logs, err, cluster.oldMaster.URL, "MasterFailover", config.LvlErr, "Could not unlock users, %s", err)
		}
		// Add the old master to the slaves list
		cluster.oldMaster.SetState(stateSlave)
		if !cluster.Conf.MultiMaster {
			cluster.slaves = append(cluster.slaves, cluster.oldMaster)
		}
	}
	// End Old Alive Leader as new replica

	// Multi source on old leader case
	cluster.FailoverExtraMultiSource(cluster.oldMaster, cluster.master, fail)

	// ********
	// Phase 5: Switch slaves to new master
	// ********
	cluster.SwitchSlavesToMaster(fail)
	// if consul or internal proxy need to adapt read only route to new slaves
	cluster.backendStateChangeProxies()
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Master switch on %s complete", cluster.master.URL)
	cluster.master.FailCount = 0
	// Both failover and switchover change the master: anchor the rejoin staleness
	// guards on it (#1793). FailoverTs below stays failover-only (it drives the
	// between-failover throttle).
	cluster.MasterChangeTs = time.Now().Unix()
	if fail {
		cluster.FailoverCtr++
		cluster.FailoverTs = time.Now().Unix()
	}

	// Not a prefered master this code is not default
	// such code is to dangerous documentation is needed
	/*	if cluster.Conf.FailoverSwitchToPrefered && fail == true && cluster.Conf.PrefMaster != "" && !cluster.master.IsPrefered() {
		prm := cluster.foundPreferedMaster(cluster.slaves)
		if prm != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Switchover after failover not on a prefered leader after failover")
			cluster.MasterFailover(false)
		}
	}*/

	return true
}

func (cluster *Cluster) pointSlaveToMasterWithMode(sl *ServerMonitor, mode string, reason string) (string, error) {
	changemasteropt := cluster.GetChangeMasterBaseOptForSlave(sl, cluster.master, sl.IsDelayed)
	changemasteropt.Mode = mode

	return sl.ReplicationLink().ChangeSource(SourceOf(changemasteropt), changemasteropt, reason)
}

// pointSlaveToMasterAutoDetect picks the GTID mode for CHANGE MASTER/CHANGE
// REPLICATION SOURCE from the target's own vendor rather than hardcoding
// "SLAVE_POS" -- that mode emits MASTER_USE_GTID=SLAVE_POS, a MariaDB-only
// clause that MySQL/Percona rejects outright, so calling
// pointSlaveToMasterWithMode(sl, "SLAVE_POS") unconditionally breaks the
// CHANGE MASTER step on a MySQL/Percona target before a physical
// reseed/flashback ever starts streaming. Mirrors the mode selection already
// used for logical reseed/flashback below in this file.
func (cluster *Cluster) pointSlaveToMasterAutoDetect(sl *ServerMonitor, reason string) (string, error) {
	switch changeMasterStrategyFor(sl.DBVersion, sl.HasMySQLGTID()) {
	case changeMasterAutoPosition:
		return cluster.pointSlaveToMasterWithMode(sl, "MASTER_AUTO_POSITION", reason)
	case changeMasterPositional:
		return cluster.pointSlaveToMasterPositional(sl, reason)
	default:
		return cluster.pointSlaveToMasterWithMode(sl, "SLAVE_POS", reason)
	}
}

type changeMasterStrategy int

const (
	changeMasterSlavePos changeMasterStrategy = iota
	changeMasterAutoPosition
	changeMasterPositional
)

// changeMasterStrategyFor picks the GTID mode based on vendor, mirroring the
// logical reseed/flashback gating elsewhere in this file: MySQL/Percona use
// MASTER_AUTO_POSITION when GTID is available and positional replication
// otherwise, since SLAVE_POS is a MariaDB-only clause MySQL/Percona reject.
func changeMasterStrategyFor(v *version.Version, hasGTID bool) changeMasterStrategy {
	if v != nil && v.IsMySQLOrPercona() {
		if hasGTID {
			return changeMasterAutoPosition
		}
		return changeMasterPositional
	}
	return changeMasterSlavePos
}

func (cluster *Cluster) pointSlaveToMasterPositional(sl *ServerMonitor, reason string) (string, error) {
	changemasteropt := cluster.GetChangeMasterBaseOptForSlave(sl, cluster.master, sl.IsDelayed)

	pseudoGTID, logs, err := sl.GetLastPseudoGTID()
	cluster.LogSQL(logs, err, sl.URL, "MasterFailover", config.LvlErr, "Could not get pseudoGTID on slave %s, %s", sl.URL, err)
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Found pseudoGTID %s", pseudoGTID)
	slFile, slPos, logs, err := sl.GetBinlogPosFromPseudoGTID(pseudoGTID)
	cluster.LogSQL(logs, err, sl.URL, "MasterFailover", config.LvlErr, "Could not find pseudoGTID in slave %s, %s", sl.URL, err)
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Found Coordinates on slave %s, %s", slFile, slPos)
	slSkip, logs, err := sl.GetNumberOfEventsAfterPos(slFile, slPos)
	cluster.LogSQL(logs, err, sl.URL, "MasterFailover", config.LvlErr, "Could not find number of events after pseudoGTID in slave %s, %s", sl.URL, err)
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Found %d events to skip after coordinates on slave %s,%s", slSkip, slFile, slPos)

	mFile, mPos, logs, err := cluster.master.GetBinlogPosFromPseudoGTID(pseudoGTID)
	cluster.LogSQL(logs, err, cluster.master.URL, "MasterFailover", config.LvlErr, "Could not find pseudoGTID in master %s, %s", cluster.master.URL, err)
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Found coordinate on master %s ,%s", mFile, mPos)
	mFile, mPos, logs, err = cluster.master.GetBinlogPosAfterSkipNumberOfEvents(mFile, mPos, slSkip)
	cluster.LogSQL(logs, err, cluster.master.URL, "MasterFailover", config.LvlErr, "Could not skip event after pseudoGTID in master %s, %s", cluster.master.URL, err)
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Found skip coordinate on master %s, %s", mFile, mPos)

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Doing Positional switch of slave %s", sl.URL)
	changemasteropt.Logfile = mFile
	changemasteropt.Logpos = mPos
	changemasteropt.Mode = "POSITIONAL"

	return sl.ReplicationLink().ChangeSource(SourceOf(changemasteropt), changemasteropt, reason)
}

func (cluster *Cluster) pointSlaveToMasterMxsNoGtid(sl *ServerMonitor, reason string) (string, error) {
	opt := cluster.GetChangeMasterBaseOptForMxs(sl, cluster.master)
	return sl.ReplicationLink().ChangeSource(SourceOf(opt), opt, reason)
}

func (cluster *Cluster) SwitchSlavesToMaster(fail bool) {
	var err error
	var logs string
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Switching other slaves to the new master")
	for _, sl := range cluster.slaves {

		// Don't switch if slave was the old master or is in a multiple master or loop setup or with relay server or in wsrep state  .

		if cluster.Conf.MultiMaster || cluster.Conf.MultiMasterGrouprep || sl.State == stateWsrep || sl.State == stateWsrepDonor || sl.State == stateWsrepLate || (cluster.oldMaster != nil && sl.URL == cluster.oldMaster.URL) || sl.State == stateMaster || (!sl.IsRelay && cluster.Conf.MxsBinlogOn) {
			continue
		}
		// maxscale is in the list of slave

		if !fail && !cluster.Conf.MxsBinlogOn && cluster.Conf.SwitchSlaveWaitCatch {
			sl.WaitSyncToMaster(cluster.oldMaster)
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Change master on slave %s", sl.URL)
		logs, err = sl.ReplicationLink().Stop(failoverOrSwitchover(fail))
		cluster.LogSQL(logs, err, cluster.oldMaster.URL, "MasterFailover", config.LvlErr, "Could not stop slave on server %s, %s", sl.URL, err)
		if !fail && !cluster.Conf.MxsBinlogOn && cluster.Conf.SwitchSlaveWaitCatch {
			if cluster.Conf.SwitchoverCopyOldLeaderGtid && sl.DBVersion.IsMariaDB() {
				logs, err := sl.ReplicationLink().SetPosition(Position{GTID: cluster.oldMaster.GTIDBinlogPos.Sprint()}, failoverOrSwitchover(fail))
				cluster.LogSQL(logs, err, sl.URL, "MasterFailover", config.LvlErr, "Could not set gtid_slave_pos on slave %s, %s", sl.URL, err)
			}
		}

		var changeMasterErr error

		// Not MariaDB and not using MySQL GTID, 2.0 stop doing any thing until pseudo GTID
		if !sl.HasMariaDBGTID() && !cluster.master.HasMySQLGTID() {
			if cluster.Conf.AutorejoinSlavePositionalHeartbeat {
				logs, changeMasterErr = cluster.pointSlaveToMasterPositional(sl, failoverOrSwitchover(fail))
			} else {
				sl.SetMaintenance()
			}
			// do nothing stay connected to dead master proceed with relay fix later

		} else if cluster.oldMaster.DBVersion.IsMySQLOrPerconaGreater57() && cluster.master.HasMySQLGTID() {
			logs, changeMasterErr = cluster.pointSlaveToMasterWithMode(sl, "MASTER_AUTO_POSITION", failoverOrSwitchover(fail))
		} else if !cluster.Conf.MxsBinlogOn {
			logs, changeMasterErr = cluster.pointSlaveToMasterWithMode(sl, "SLAVE_POS", failoverOrSwitchover(fail))
		} else { // We deduct we are in maxscale binlog server , but can have support for GTID or not

			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Pointing relay to the new master: %s:%s", cluster.master.Host, cluster.master.Port)
			if sl.MxsHaveGtid {
				logs, changeMasterErr = cluster.pointSlaveToMasterWithMode(sl, "SLAVE_POS", failoverOrSwitchover(fail))
			} else {
				logs, changeMasterErr = cluster.pointSlaveToMasterMxsNoGtid(sl, failoverOrSwitchover(fail))
			}
		}
		cluster.LogSQL(logs, changeMasterErr, sl.URL, "MasterFailover", config.LvlErr, "Change master failed on slave %s, %s", sl.URL, changeMasterErr)
		logs, err = sl.ReplicationLink().Start(failoverOrSwitchover(fail))
		cluster.LogSQL(logs, err, sl.URL, "MasterFailover", config.LvlErr, "Could not start slave on server %s, %s", sl.URL, err)
		// now start the old master as relay is ready
		if cluster.Conf.MxsBinlogOn && !fail {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Restarting old master replication relay server ready")
			cluster.oldMaster.ReplicationLink().Start(failoverOrSwitchover(fail))
		}
		if !cluster.Conf.ActivePassive && cluster.Conf.ReadOnly && !cluster.Conf.MxsBinlogOn && !sl.IsIgnoredReadonly() {
			logs, err = sl.SetReadOnly()
			cluster.LogSQL(logs, err, sl.URL, "MasterFailover", config.LvlErr, "Could not set slave %s as read-only, %s", sl.URL, err)
		} else {
			if !cluster.Conf.MxsBinlogOn {
				err = sl.SetReadWrite()
				if err != nil {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Could not remove slave %s as read-only, %s", sl.URL, err)
				}
			}
		}
	}
}

// LongWriteWait is the tracked fact "a switchover is waiting for long writes to complete on
// the master". Set by waitLongRunningWrites for the duration of the wait, nil otherwise. It
// is the LIVE signal: the switchover runs on the monitor goroutine (cluster.Run's select on
// switchoverChan), so no tick, no state processing and no alert happens while it waits; the
// cluster JSON serves this field directly. The state machine gets WARN0217 like ERR00100:
// set during the switchover, opened at the first tick after it, with the wait's outcome.
type LongWriteWait struct {
	ServerURL string    `json:"serverUrl"`
	Count     int       `json:"count"`
	Since     time.Time `json:"since"`
	Deadline  time.Time `json:"deadline"`
}

// waitLongRunningWrites is the switchover long-write guard, run before anything is frozen
// or locked on the master. It counts the write statements running for at least
// switchover-wait-write-query seconds and the InnoDB transactions open for at least that
// long. Since nothing is locked yet the application does not see this wait, so instead of
// refusing at once it re-checks every 2 s for at most switchover-wait-trx seconds and goes
// on as soon as they are gone. Still there at the deadline: refuse, listing each offender
// with its age and rows modified. They are never killed: the rollback of a killed
// transaction runs unbounded, on the server about to be demoted.
func (cluster *Cluster) waitLongRunningWrites(server *ServerMonitor) bool {
	qt, logs, err := dbhelper.CheckLongRunningWrites(server.Conn, cluster.Conf.SwitchWaitWrite)
	cluster.LogSQL(logs, err, server.URL, "MasterFailover", config.LvlDbg, "CheckLongRunningWrites")
	if qt == 0 {
		return true
	}
	since := time.Now()
	found := qt
	deadline := since.Add(time.Duration(cluster.Conf.SwitchWaitTrx) * time.Second)
	cluster.SwitchoverLongWriteWait = &LongWriteWait{ServerURL: server.URL, Count: qt, Since: since, Deadline: deadline}
	defer func() { cluster.SwitchoverLongWriteWait = nil }()
	// One WARN0217 per wait, its description rewritten with the outcome before returning:
	// the state map keeps the first Add for a key, so delete it before setting it again.
	setWaitState := func(outcome string) {
		cluster.StateMachine.DeleteState(state.BuildStateKey("WARN0217", server.URL))
		cluster.SetState("WARN0217", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0217"], server.URL, found, cluster.Conf.SwitchWaitWrite, outcome), ErrFrom: "SWITCHOVER", ServerUrl: server.URL})
	}
	setWaitState(fmt.Sprintf("waiting up to switchover-wait-trx=%ds for them to complete", cluster.Conf.SwitchWaitTrx))
	// WARN once when the wait starts, with the sessions, and once with the outcome: a WARN
	// line goes to the alert channels, so the progress every 2 s is DEBUG (#2065). The live
	// count is SwitchoverLongWriteWait in the cluster JSON, the outcome is WARN0217.
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Long updates running on master %s: %d write query/transaction past switchover-wait-write-query=%ds, waiting up to switchover-wait-trx=%ds for them to complete", server.URL, qt, cluster.Conf.SwitchWaitWrite, cluster.Conf.SwitchWaitTrx)
	cluster.logLongRunningWrites(server, config.LvlWarn)
	for qt > 0 && time.Now().Before(deadline) {
		cluster.SwitchoverLongWriteWait = &LongWriteWait{ServerURL: server.URL, Count: qt, Since: cluster.SwitchoverLongWriteWait.Since, Deadline: deadline}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Long updates running on master %s: %d write query/transaction, %ds left of switchover-wait-trx=%ds", server.URL, qt, int(time.Until(deadline).Seconds()), cluster.Conf.SwitchWaitTrx)
		time.Sleep(2 * time.Second)
		qt, logs, err = dbhelper.CheckLongRunningWrites(server.Conn, cluster.Conf.SwitchWaitWrite)
		cluster.LogSQL(logs, err, server.URL, "MasterFailover", config.LvlDbg, "CheckLongRunningWrites")
	}
	if qt > 0 {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Long updates running on master. Cannot switchover: %d write query/transaction on %s still past switchover-wait-write-query=%ds after switchover-wait-trx=%ds, not killed (rollback time unknown)", qt, server.URL, cluster.Conf.SwitchWaitWrite, cluster.Conf.SwitchWaitTrx)
		cluster.logLongRunningWrites(server, config.LvlWarn)
		setWaitState(fmt.Sprintf("still running after switchover-wait-trx=%ds, switchover cancelled", cluster.Conf.SwitchWaitTrx))
		return false
	}
	waited := int(time.Since(since).Seconds())
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Long updates on master %s completed after %ds, proceeding with switchover", server.URL, waited)
	setWaitState(fmt.Sprintf("completed after %ds, switchover proceeding", waited))
	return true
}

// flushTablesBeforeSwitchover runs FLUSH NO_WRITE_TO_BINLOG TABLES on the master a switchover demotes,
// before anything is frozen: a query or a transaction that holds its tables stops the switchover there.
// On a session of its own, the session's lock_wait_timeout and the statement's deadline both
// switchover-wait-trx: the FLUSH never outlives the switchover's wait, on the server either. It ran on a
// pooled session from a goroutine the switchover stopped waiting for, and went on waiting on the master,
// every new query on its tables queued behind it (#2553). Out of time: the switchover is cancelled
// (WARN0415). Another error: logged, the switchover goes on, as before.
func (cluster *Cluster) flushTablesBeforeSwitchover(master *ServerMonitor) bool {
	logs, err := master.execOnLockSession(cluster.switchoverLockTimeout(), dbhelper.FlushTablesNoLog)
	cluster.LogSQL(logs, err, master.URL, "MasterFailover", config.LvlDbg, "FlushTablesNoLog")
	if lockWaitExpired(err) {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Long running trx on master at least %d, can not switchover ", cluster.Conf.SwitchWaitTrx)
		cluster.setSwitchoverLockWaitState(master, "FLUSH TABLES", err, "the switchover is cancelled: a query or a transaction holds tables of the master; switch over again once it ended")
		return false
	}
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Could not flush tables on master: %v", err)
	}
	return true
}

// longRunningWritesLogged caps the sessions logLongRunningWrites lists: each line goes to
// the alert channels, a master with hundreds of long sessions must not send hundreds (#2065).
const longRunningWritesLogged = 10

// logLongRunningWrites logs one line per session the long-write guard counts, at level, the
// first longRunningWritesLogged of them and a line for the rest.
func (cluster *Cluster) logLongRunningWrites(server *ServerMonitor, level string) {
	pl, logs, err := dbhelper.GetLongRunningWrites(server.Conn, cluster.Conf.SwitchWaitWrite)
	cluster.LogSQL(logs, err, server.URL, "MasterFailover", config.LvlDbg, "GetLongRunningWrites")
	if err != nil {
		return
	}
	if len(pl) > longRunningWritesLogged {
		defer cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, level, "Long update on %s: %d more session(s) not listed", server.URL, len(pl)-longRunningWritesLogged)
		pl = pl[:longRunningWritesLogged]
	}
	for _, p := range pl {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, level, "Long update on %s: session %d user %s host %s command %s running %.0fs, trx open %ds rows modified %d rows locked %d: %s", server.URL, p.Id, p.User, p.Host, p.Command, p.Time.Float64, p.TrxTime, p.TrxRowsModified, p.TrxRowsLocked, p.Info.String)
	}
}

func (cluster *Cluster) failoverProxiesWaitMonitor() {
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Waiting %ds for unmanaged proxy to monitor route change", cluster.Conf.SwitchSlaveWaitRouteChange)
	time.Sleep(time.Duration(cluster.Conf.SwitchSlaveWaitRouteChange) * time.Second)
}

func (cluster *Cluster) failoverEnableEventScheduler() {

	if cluster.Conf.FailEventScheduler {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Enable Event Scheduler on the new master")
		logs, err := cluster.master.SetEventScheduler(true)
		cluster.LogSQL(logs, err, cluster.master.URL, "MasterFailover", config.LvlErr, "Could not enable event scheduler on the new master")
	}
	if cluster.Conf.FailEventStatus {
		for _, v := range cluster.master.EventStatus {
			if v.Status == 3 {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Set ENABLE for event %s %s on new master", v.Db, v.Name)
				logs, err := dbhelper.SetEventStatus(cluster.master.Conn, v, 1, cluster.master.DBVersion)
				cluster.LogSQL(logs, err, cluster.master.URL, "MasterFailover", config.LvlErr, "Could not Set ENABLE for event %s %s on new master", v.Db, v.Name)
			}
		}
	}
}

// FailoverExtraMultiSource care of master extra muti source replications
func (cluster *Cluster) FailoverExtraMultiSource(oldMaster *ServerMonitor, NewMaster *ServerMonitor, fail bool) error {

	// the replications the failover may move: a plugin that can promote and change the source
	// (never a CDC feed)
	for _, link := range oldMaster.Replications {
		rep := link.Row()
		if CanFailover(link) && link.Name() != cluster.Conf.MasterConn {
			myparentrplpassword := ""
			parentCluster := cluster.GetParentClusterFromReplicationSource(rep)
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Failover replication source %s ", rep.ConnectionName.String)
			// need a way to found parent replication password
			if parentCluster != nil {
				myparentrplpassword = parentCluster.GetRplPass()
			} else {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Unable to found a monitored cluster for replication source %s ", rep.ConnectionName.String)
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Moving source %s with empty password to preserve replication stream on new master", rep.ConnectionName.String)
			}

			var changemasteropt dbhelper.ChangeMasterOpt
			changemasteropt.Host = rep.MasterHost.String
			changemasteropt.Port = rep.MasterPort.String
			changemasteropt.User = rep.MasterUser.String
			changemasteropt.Password = myparentrplpassword
			changemasteropt.Retry = strconv.Itoa(cluster.Conf.ForceSlaveHeartbeatRetry)
			// the moved channel keeps its period (read as 0 before #2208: its heartbeats went off)
			changemasteropt.Heartbeat = strconv.FormatFloat(rep.SlaveHeartbeatPeriod, 'f', -1, 64)
			changemasteropt.RetryCount = strconv.Itoa(cluster.Conf.MasterRetryCount)
			changemasteropt.Logfile = rep.MasterLogFile.String
			changemasteropt.Logpos = rep.ExecMasterLogPos.String
			changemasteropt.SSL = cluster.Conf.ReplicationSSL
			changemasteropt.Channel = rep.ConnectionName.String
			changemasteropt.IsDelayed = false
			changemasteropt.Delay = "0"
			changemasteropt.DoDomainIds = rep.DoDomainIds.String
			changemasteropt.IgnoreDomainIds = rep.IgnoreDomainIds.String
			changemasteropt.IgnoreServerIds = rep.IgnoreServerIds.String
			changemasteropt.PostgressDB = NewMaster.PostgressDB
			if strings.ToUpper(rep.UsingGtid.String) == "NO" {
				changemasteropt.Mode = "POSITIONAL"
			} else {
				if strings.ToUpper(rep.UsingGtid.String) == "SLAVE_POS" || strings.ToUpper(rep.UsingGtid.String) == "CURRENT_POS" {
					changemasteropt.Mode = strings.ToUpper(rep.UsingGtid.String)

				} else if rep.RetrievedGtidSet.Valid && rep.ExecutedGtidSet.String != "" {
					changemasteropt.Mode = "MASTER_AUTO_POSITION"
				}
			}
			logs, err := NewMaster.ReplicationChannelLink(rep.ConnectionName.String).ChangeSource(SourceOf(changemasteropt), changemasteropt, failoverOrSwitchover(fail))
			cluster.LogSQL(logs, err, NewMaster.URL, "MasterFailover", config.LvlErr, "Change master failed on slave %s, %s", NewMaster.URL, err)
			if !fail && err == nil {
				logs, err := link.Remove(failoverOrSwitchover(fail))
				cluster.LogSQL(logs, err, oldMaster.URL, "MasterFailover", config.LvlErr, "Reset replication source %s failed on %s, %s", rep.ConnectionName.String, oldMaster.URL, err)
			}
			logs, err = NewMaster.ReplicationChannelLink(rep.ConnectionName.String).Start(failoverOrSwitchover(fail))
			cluster.LogSQL(logs, err, NewMaster.URL, "MasterFailover", config.LvlErr, "Start replication source %s failed on %s, %s", rep.ConnectionName.String, NewMaster.URL, err)

		}
	}
	return nil
}

func (cluster *Cluster) electSwitchoverGroupReplicationCandidate(l []*ServerMonitor, forcingLog bool) int {
	//	Return prefered if exists
	for i, sl := range l {
		// Skip if child cluster
		if sl.SourceClusterName != cluster.Name {
			continue
		}
		if cluster.IsInPreferedHosts(sl) {
			// if (cluster.Conf.LogLevel > 1 || forcingLog) && cluster.IsInFailover() {
			if cluster.IsInFailover() {
				cluster.LogModulePrintf(forcingLog, config.ConstLogModGeneral, config.LvlDbg, "Election rig: %s elected as preferred master", sl.URL)
			}
			return i
		}
	}
	//	Return one not ignored not full , not prefered
	for i, sl := range l {
		// Skip if child cluster
		if sl.SourceClusterName != cluster.Name {
			continue
		}
		if sl.IsIgnored() {
			cluster.SetState("ERR00037", state.State{ErrType: config.LvlWarn, ErrDesc: fmt.Sprintf(clusterError["ERR00037"], sl.URL), ServerUrl: sl.URL, ErrFrom: "CHECK"})
			continue
		}
		if cluster.IsInPreferedHosts(sl) {
			continue
		}
		if sl.IsFull {
			continue
		}
		return i
	}
	return -1
}

// receivedGtid is the GTID position a replica received from its source: the position both elections rank by while the master
// is down. The parser follows the GTID format of the engine: MariaDB's Gtid_IO_Pos is a domain-server-seq list (gtid.NewList);
// MySQL's and Percona's Retrieved_Gtid_Set is a UUID set (gtid.NewMySQLList, #2451).
// A replica without GTID replication has no retrieved set and scores 0: the binlog position decides only when the highest
// election score is 0.
func (cluster *Cluster) receivedGtid(sl *ServerMonitor, ss *dbhelper.SlaveStatus) *gtid.List {
	if sl.DBVersion.IsMySQLOrPerconaGreater57() && sl.HasGTIDReplication() {
		return gtid.NewMySQLList(ss.RetrievedGtidSet.String, cluster.GetCrcTable())
	}
	return gtid.NewList(ss.GtidIOPos.String)
}

// failedPrimaryGTID is the set of identities (gtid.Identity: a UUID and, for a tagged GTID, its tag) whose progress counts when the
// failed master's replicas are ranked. A replica that restarted with relay_log_recovery=ON, or was reset, applied everything but has
// an empty Retrieved_Gtid_Set: its progress is in its executed set, which is server-wide, so only the identities that belong to the
// failed master's history are read from it. The identity is the origin of a transaction; which server delivered it does not change it.
type failedPrimaryGTID map[gtid.Identity]struct{}

// buildFailedPrimaryGTID selects the relevant identities: those of the master's last-known executed set (ref, nil when no
// refresh of the master ever completed), those of the Retrieved sets of the replicas attributed to the master (retrieved, the
// managed channel only) and the master's own untagged UUID (own, its HashUUID, 0 when unknown). A nil or empty reference adds
// nothing. It returns nil when no identity is established at all: the failed master's replicas are then ranked as before
// (receivedGtid), a compatibility fallback that does not resolve the case of a replica whose Retrieved_Gtid_Set was cleared.
// The reference is only read: it is the monitored list and is neither sorted nor modified.
func buildFailedPrimaryGTID(ref *gtid.List, own uint64, retrieved []*gtid.List) failedPrimaryGTID {
	r := failedPrimaryGTID{}
	for _, l := range retrieved {
		if l == nil {
			continue
		}
		for _, g := range *l {
			r[g.Identity()] = struct{}{}
		}
	}
	if ref != nil {
		for _, g := range *ref {
			r[g.Identity()] = struct{}{}
		}
	}
	if own != 0 {
		r[gtid.Identity{ServerID: own}] = struct{}{}
	}
	if len(r) == 0 {
		return nil
	}
	return r
}

// progress is the replica's progress on the failed master's history: for each relevant identity the higher of its executed
// and its received sequence (retrieved is the managed channel's Retrieved set), through the identity-wise merge of utils/gtid. An
// identity that is not relevant contributes nothing, whichever set holds it. The reference decides which identities count, never
// how far they went: a replica may hold more than the master's last snapshot. The sequences are the upper endpoints of
// gtid.NewMySQLList, as for any other election score.
func (r failedPrimaryGTID) progress(executed, retrieved *gtid.List) []uint64 {
	var e, t gtid.List
	if executed != nil {
		e = *executed
	}
	if retrieved != nil {
		t = *retrieved
	}
	var relevant gtid.List
	for _, g := range e.MergeByIdentity(t) {
		if _, ok := r[g.Identity()]; ok {
			relevant = append(relevant, g)
		}
	}
	return relevant.GetSeqNos()
}

// isReplicatingFromFailedMaster tells whether the managed channel of the replica has the failed master as its source, as the
// topology resolves it (GetMasterFromReplication). It decides only which replicas add identities to the relevant ones: a
// replica below a relay, or on an external source, is not attributed and adds none.
func (cluster *Cluster) isReplicatingFromFailedMaster(sl *ServerMonitor) bool {
	src, _ := cluster.GetMasterFromReplication(sl)
	return src != nil && cluster.master != nil && src.URL == cluster.master.URL
}

// failedPrimaryGTIDSources says what established the relevant identities of one election, as counts only: never a GTID set, the
// master's UUID or its executed set. It is what the election diagnostic logs.
type failedPrimaryGTIDSources struct {
	master    string // the failed master's URL
	applies   bool   // the master is failed and a replica of the cluster that the election does not exclude is on the MySQL or Percona GTID path: the failed-master reading above is used
	reference int    // entries of the master's last-known executed set (0: no refresh of the master ever completed, or the set it read is empty)
	replicas  int    // replicas whose managed channel has the failed master as its source
	retrieved int    // entries in their Retrieved sets, counted per replica: an identity held by several replicas counts once for each
	own       bool   // the master's own UUID is known
	relevant  int    // distinct identities established, however many sources gave them: 0 is the compatibility fallback (receivedGtid)
}

// diagnostic is the line an election logs about its relevant identities, once per election and never per replica; no level and no
// text when the failed-master reading of the MySQL or Percona GTID path does not apply (the master is alive, or no replica the
// election keeps is on that path). The level follows forcingLog as elecSkipLevel does, because electFailoverCandidate also runs on every monitoring tick while
// the master is failed: the compatibility fallback, a degraded ranking, is a WARNING in a real failover attempt and DEBUG on a poll;
// the sources of an established set are INFO in an attempt and DEBUG on a poll. A missing last-known executed set alone is not the
// fallback while a replica's Retrieved set or the master's own UUID gives an identity.
func (s failedPrimaryGTIDSources) diagnostic(forcingLog bool) (level, msg string) {
	if !s.applies {
		return "", ""
	}
	own := "unknown"
	if s.own {
		own = "known"
	}
	from := fmt.Sprintf("last-known executed set %d, %d attributed replicas with %d in their retrieved sets, own UUID %s", s.reference, s.replicas, s.retrieved, own)
	if s.relevant == 0 {
		return elecSkipLevel(forcingLog), fmt.Sprintf("Election GTID origins of failed master %s: none established (%s); falling back to retrieved GTID progress; replicas with an empty retrieved set may have their progress understated", s.master, from)
	}
	level = config.LvlDbg
	if forcingLog {
		level = config.LvlInfo
	}
	return level, fmt.Sprintf("Election GTID origins of failed master %s: %d relevant (%s)", s.master, s.relevant, from)
}

// logFailedPrimaryGTID writes the diagnostic of an election that has just read its relevant identities.
func (cluster *Cluster) logFailedPrimaryGTID(forcingLog bool, src failedPrimaryGTIDSources) {
	if level, msg := src.diagnostic(forcingLog); level != "" {
		cluster.LogModulePrintf(forcingLog, config.ConstLogModWriterElection, level, "%s", msg)
	}
}

// newFailedPrimaryGTID is the relevant identities alone (see failedPrimaryGTIDFor).
func (cluster *Cluster) newFailedPrimaryGTID(l []*ServerMonitor) failedPrimaryGTID {
	rel, _ := cluster.failedPrimaryGTIDFor(l)
	return rel
}

// failedPrimaryGTIDFor is read once by each election, before its loop, so that every replica is ranked against the same
// identities; nil while the master is not failed, and when no identity is established (see buildFailedPrimaryGTID). The
// replicas on the MySQL or Percona GTID path are the ones it concerns, the master only gives its state, last-known executed
// set and UUID. The sources say where the identities came from, for the election diagnostic.
func (cluster *Cluster) failedPrimaryGTIDFor(l []*ServerMonitor) (failedPrimaryGTID, failedPrimaryGTIDSources) {
	m := cluster.master
	if m == nil || m.State != stateFailed {
		return nil, failedPrimaryGTIDSources{}
	}
	return cluster.masterGTIDFor(l)
}

// liveMasterGTIDFor is the same set of identities while the master is ALIVE (read once by each election, before its loop); nil
// when the master is failed (failedPrimaryGTIDFor reads that case), when the master is not on the MySQL or Percona GTID path (a
// MariaDB, PostgreSQL, unsupported or unknown version: the domain filter ranks, and a Retrieved identity of an attributed replica must
// not establish a reference there; the master itself needs no replication channel) and when no identity is established. The master's reference is
// its cached executed set, which is the last snapshot the monitor acquired: a failed read keeps the previous one, so it can be older
// than a tick, and an identity born since is missing from it; the Retrieved identities of the attributed replicas add the ones they
// already received. The reference is therefore not claimed complete, and it carries no provenance of a transaction.
func (cluster *Cluster) liveMasterGTIDFor(l []*ServerMonitor) failedPrimaryGTID {
	if m := cluster.master; m == nil || m.State == stateFailed || !m.DBVersion.IsMySQLOrPerconaGreater57() {
		return nil
	}
	rel, _ := cluster.masterGTIDFor(l)
	return rel
}

// masterGTIDFor reads the identities of the master's history, whatever its state: the reading of failedPrimaryGTIDFor.
func (cluster *Cluster) masterGTIDFor(l []*ServerMonitor) (failedPrimaryGTID, failedPrimaryGTIDSources) {
	m := cluster.master
	src := failedPrimaryGTIDSources{master: m.URL, own: m.HashUUID != 0}
	var retrieved []*gtid.List
	for _, sl := range l {
		// A server the election excludes takes no part in it at any step (4845bb091): it is no donor of the reference either, skipped
		// before its managed channel is read, counted or an identity added, by the predicate of electFailoverCandidate (Ignoredconf) and
		// electSwitchoverCandidate. Not isSlaveElectable: that decides who may be elected, not whose history is the master's.
		if sl.IsIgnored() || sl.SourceClusterName != cluster.Name || !isFailoverCandidate(sl) ||
			!sl.DBVersion.IsMySQLOrPerconaGreater57() || !sl.HasGTIDReplication() {
			continue
		}
		src.applies = true
		ss, err := sl.GetSlaveStatus(sl.ReplicationSourceName)
		if err != nil || !cluster.isReplicatingFromFailedMaster(sl) {
			continue
		}
		list := gtid.NewMySQLList(ss.RetrievedGtidSet.String, cluster.GetCrcTable())
		retrieved = append(retrieved, list)
		src.replicas++
		src.retrieved += len(*list)
	}
	var ref *gtid.List
	if m.DBVersion == nil || !m.DBVersion.IsMariaDB() {
		ref = m.GTIDBinlogPos
	}
	if ref != nil {
		src.reference = len(*ref)
	}
	rel := buildFailedPrimaryGTID(ref, m.HashUUID, retrieved)
	src.relevant = len(rel)
	return rel, src
}

// failedMasterSeqnos are the sequences a replica is ranked by while the master is down. A replica on the MySQL or Percona GTID
// path is ranked by its progress on the relevant identities (progress), from its executed set and the Retrieved set of its
// managed channel, whichever server delivers it. Any other replica, and every replica when no identity is established, keeps
// receivedGtid on the domain of the master.
func (cluster *Cluster) failedMasterSeqnos(sl *ServerMonitor, ss *dbhelper.SlaveStatus, rel failedPrimaryGTID) []uint64 {
	if rel == nil || !sl.DBVersion.IsMySQLOrPerconaGreater57() || !sl.HasGTIDReplication() {
		return cluster.receivedGtid(sl, ss).GetSeqDomainIdNos(cluster.master.DomainID)
	}
	crc := cluster.GetCrcTable()
	return rel.progress(gtid.NewMySQLList(ss.ExecutedGtidSet.String, crc), gtid.NewMySQLList(ss.RetrievedGtidSet.String, crc))
}

// liveMasterSeqnos are the sequences a replica is ranked by while the master is alive. A replica on the MySQL or Percona GTID path is
// ranked by its EXECUTED progress on the identities of the master's history (rel, liveMasterGTIDFor): an identity is a UUID and, for a
// tagged GTID, its tag, so a tag is a namespace inside its UUID and the same tag under another UUID is another sequence. Received
// (Retrieved) progress does not count while the master is alive. Any other replica, and every replica when no identity is established,
// keeps the domain filter of the master: the domain is a MariaDB replication stream, and it is 0 for a MySQL or Percona master.
func (cluster *Cluster) liveMasterSeqnos(sl *ServerMonitor, rel failedPrimaryGTID) []uint64 {
	if rel == nil || !sl.DBVersion.IsMySQLOrPerconaGreater57() || !sl.HasGTIDReplication() {
		return sl.SlaveGtid.GetSeqDomainIdNos(cluster.master.DomainID)
	}
	return rel.progress(sl.SlaveGtid, nil)
}

// Returns a candidate from a list of slaves. If there's only one slave it will be the de facto candidate.
func (cluster *Cluster) electSwitchoverCandidate(l []*ServerMonitor, forcingLog bool) int {
	ll := len(l)
	seqList := make([]uint64, ll)
	posList := make([]uint64, ll)
	hipos := 0
	hiseq := 0
	var max uint64
	var maxpos uint64
	// identities ranked while the master is down, read once for every replica, and the diagnostic of where they came from
	rel, src := cluster.failedPrimaryGTIDFor(l)
	cluster.logFailedPrimaryGTID(forcingLog, src)
	live := cluster.liveMasterGTIDFor(l)

	for i, sl := range l {
		/* If server is in child cluster, do not elect it in switchover */
		if sl.SourceClusterName != cluster.Name {
			continue
		}
		/* a monitored object whose monitor plugin does not declare the failover capability is never elected */
		if !isFailoverCandidate(sl) {
			continue
		}
		/* If server is in the ignore list, do not elect it in switchover */
		if sl.IsIgnored() {
			cluster.SetState("ERR00037", state.State{ErrType: config.LvlWarn, ErrDesc: fmt.Sprintf(clusterError["ERR00037"], sl.URL), ServerUrl: sl.URL, ErrFrom: "CHECK"})
			continue
		}
		if sl.IsFull {
			continue
		}
		//Need comment//
		if sl.IsRelay {
			cluster.SetState("ERR00036", state.State{ErrType: config.LvlWarn, ErrDesc: fmt.Sprintf(clusterError["ERR00036"], sl.URL), ServerUrl: sl.URL, ErrFrom: "CHECK"})
			continue
		}
		if !sl.HasBinlog() && !sl.IsIgnored() && !sl.IsPostgreSQLHost() {
			cluster.SetState("ERR00013", state.State{ErrType: config.LvlWarn, ErrDesc: fmt.Sprintf(clusterError["ERR00013"], sl.URL), ErrFrom: "CHECK", ServerUrl: sl.URL})
			continue
		}
		if cluster.Conf.MultiMaster && sl.State == stateMaster {
			cluster.SetState("ERR00035", state.State{ErrType: config.LvlWarn, ErrDesc: fmt.Sprintf(clusterError["ERR00035"], sl.URL), ServerUrl: sl.URL, ErrFrom: "CHECK"})
			continue
		}

		// The tests below should run only in case of a switchover as they require the master to be up.
		if !cluster.isSlaveElectableForSwitchover(sl, forcingLog) {
			cluster.SetState("ERR00034", state.State{ErrType: config.LvlWarn, ErrDesc: fmt.Sprintf(clusterError["ERR00034"], sl.URL), ServerUrl: sl.URL, ErrFrom: "CHECK"})
			continue
		}
		/* binlog + ping  */
		if !cluster.isSlaveElectable(sl, forcingLog) {
			cluster.SetState("ERR00039", state.State{ErrType: config.LvlWarn, ErrDesc: fmt.Sprintf(clusterError["ERR00039"], sl.URL), ServerUrl: sl.URL, ErrFrom: "CHECK"})
			continue
		}
		if sl.IsDataDiverge && !cluster.Conf.FailoverDivergentData {
			cluster.SetState("ERR00103", state.State{ErrType: config.LvlWarn, ErrDesc: fmt.Sprintf(clusterError["ERR00103"], sl.URL), ErrFrom: "CHECK", ServerUrl: sl.URL})
			continue
		}

		/* Rig the election if the examined slave is preferred candidate master in switchover */
		if cluster.IsInPreferedHosts(sl) {
			// if (cluster.Conf.LogLevel > 1 || forcingLog) && cluster.IsInFailover() {
			if cluster.IsInFailover() {
				cluster.LogModulePrintf(forcingLog, config.ConstLogModWriterElection, config.LvlInfo, "Election rig: %s elected as preferred master", sl.URL)
			}
			return i
		}
		if sl.HaveNoMasterOnStart && !cluster.Conf.FailRestartUnsafe {
			cluster.SetState("ERR00084", state.State{ErrType: config.LvlWarn, ErrDesc: fmt.Sprintf(clusterError["ERR00084"], sl.URL), ServerUrl: sl.URL, ErrFrom: "CHECK"})
			continue
		}
		ss, errss := sl.GetSlaveStatus(sl.ReplicationSourceName)
		// not a slave
		if errss != nil && !cluster.Conf.FailRestartUnsafe {
			//Skip slave in election %s have no master log file, slave might have failed
			cluster.SetState("ERR00033", state.State{ErrType: config.LvlWarn, ErrDesc: fmt.Sprintf(clusterError["ERR00033"], sl.URL), ServerUrl: sl.URL, ErrFrom: "CHECK"})
			continue
		}
		// Fake position if none as new slave
		filepos := "1"
		logfile := "master.000001"
		if errss == nil {
			filepos = ss.ReadMasterLogPos.String
			logfile = ss.MasterLogFile.String
		}
		if !strings.Contains(logfile, ".") {
			continue
		}
		for len(filepos) < 12 {
			filepos = "0" + filepos
		}

		pos := strings.Split(logfile, ".")[1] + filepos
		binlogposreach, _ := strconv.ParseUint(pos, 10, 64)

		posList[i] = binlogposreach

		seqnos := gtid.NewList("1-1-1").GetSeqNos()

		if errss == nil {
			if cluster.master.State != stateFailed {
				//	seqnos = sl.SlaveGtid.GetSeqNos()
				seqnos = cluster.liveMasterSeqnos(sl, live)
			} else {
				seqnos = cluster.failedMasterSeqnos(sl, ss, rel)
			}
		}

		for _, v := range seqnos {
			seqList[i] += v
		}
		if seqList[i] > max {
			max = seqList[i]
			hiseq = i
		}
		if posList[i] > maxpos {
			maxpos = posList[i]
			hipos = i
		}

	} //end loop all slaves
	if max > 0 {
		/* Return key of slave with the highest seqno. */
		return hiseq
	}
	if maxpos > 0 {
		/* Return key of slave with the highest pos. */
		return hipos
	}
	return -1
}

// electFailoverCandidate found the most up to date and look after a possibility to failover on it
func (cluster *Cluster) electFailoverCandidate(l []*ServerMonitor, forcingLog bool) int {

	ll := len(l)
	seqList := make([]uint64, ll)
	posList := make([]uint64, ll)

	var maxseq uint64
	var maxpos uint64
	type Trackpos struct {
		URL                   string
		Indice                int
		Pos                   uint64
		Seq                   uint64
		Prefered              bool
		Ignoredconf           bool
		Ignoredrelay          bool
		Ignoredmultimaster    bool
		Ignoredreplication    bool
		IgnoredMinorVersion   bool
		IgnoredErrantTrx      bool
		IgnoredBlocker        bool
		IgnoredDataDivergence bool
		Weight                uint
		DelayStat             DelayStat
	}

	// HaveOneValidReader is used to state that at least one replicat is available for reading via proxies
	// In such case it is needed to add the leader in the reader server list
	// To avoid oveloading the leader with to many read we ignore replication delay and IO thread status
	HaveOneValidReader := false

	trackposList := make([]Trackpos, ll)
	// identities ranked while the master is down, read once for every replica, and the diagnostic of where they came from
	rel, src := cluster.failedPrimaryGTIDFor(l)
	cluster.logFailedPrimaryGTID(forcingLog, src)
	live := cluster.liveMasterGTIDFor(l)
	for i, sl := range l {
		trackposList[i].URL = sl.URL
		trackposList[i].Indice = i
		trackposList[i].Prefered = sl.IsPrefered() && sl.SourceClusterName == cluster.Name   //Never set child cluster as prefered
		trackposList[i].Ignoredconf = sl.IsIgnored() || sl.SourceClusterName != cluster.Name || !isFailoverCandidate(sl) //Always ignore if child cluster, or not a failover candidate by its monitor plugin
		trackposList[i].Ignoredrelay = sl.IsRelay
		trackposList[i].DelayStat = sl.DelayStat.Total
		trackposList[i].IgnoredErrantTrx = sl.HasErrantTransactions()
		trackposList[i].IgnoredBlocker = sl.HasBlockerIssue()
		trackposList[i].IgnoredDataDivergence = sl.IsDataDiverge
		// An ignored server (the ignore list, a child cluster's server added to this one,
		// a server its monitor plugin rules out) takes no part in the election at any step:
		// its position is not read, so it never sets the highest position the cluster's own
		// replicas are compared with. A child's master ahead of the parent's replicas made
		// every own replica "behind" and the failover found no candidate (ERR00032).
		if trackposList[i].Ignoredconf {
			continue
		}
		if sl.IsRelay {
			cluster.SetState("ERR00036", state.State{ErrType: config.LvlWarn, ErrDesc: fmt.Sprintf(clusterError["ERR00036"], sl.URL), ErrFrom: "CHECK", ServerUrl: sl.URL})
			continue
		}
		if sl.IsFull {
			continue
		}
		if cluster.Conf.MultiMaster && sl.State == stateMaster {
			cluster.SetState("ERR00035", state.State{ErrType: config.LvlWarn, ErrDesc: fmt.Sprintf(clusterError["ERR00035"], sl.URL), ErrFrom: "CHECK", ServerUrl: sl.URL})
			trackposList[i].Ignoredmultimaster = true
			continue
		}
		if sl.HaveNoMasterOnStart && !cluster.Conf.FailRestartUnsafe {
			cluster.SetState("ERR00084", state.State{ErrType: config.LvlWarn, ErrDesc: fmt.Sprintf(clusterError["ERR00084"], sl.URL), ServerUrl: sl.URL, ErrFrom: "CHECK"})
			continue
		}
		if !sl.HasBinlog() && !sl.IsIgnored() && !sl.IsPostgreSQLHost() {
			cluster.SetState("ERR00013", state.State{ErrType: config.LvlWarn, ErrDesc: fmt.Sprintf(clusterError["ERR00013"], sl.URL), ErrFrom: "CHECK", ServerUrl: sl.URL})
			continue
		}
		if sl.IsDataDiverge && !cluster.Conf.FailoverDivergentData {
			cluster.SetState("ERR00103", state.State{ErrType: config.LvlWarn, ErrDesc: fmt.Sprintf(clusterError["ERR00103"], sl.URL), ErrFrom: "CHECK", ServerUrl: sl.URL})
			continue
		}
		if cluster.GetTopology() == config.TopoMultiMasterWsrep && cluster.vmaster != nil {
			if cluster.vmaster.URL == sl.URL {
				continue
			} else if sl.State == stateWsrep {
				return i
			} else {
				continue
			}
		}
		if cluster.master == nil {
			continue
		}

		ss, errss := sl.GetSlaveStatus(sl.ReplicationSourceName)
		// not a slave
		if errss != nil && !cluster.Conf.FailRestartUnsafe {
			cluster.SetState("ERR00033", state.State{ErrType: config.LvlWarn, ErrDesc: fmt.Sprintf(clusterError["ERR00033"], sl.URL), ErrFrom: "CHECK", ServerUrl: sl.URL})
			trackposList[i].Ignoredreplication = true
			continue
		}
		trackposList[i].Ignoredreplication = !cluster.isSlaveElectable(sl, false)
		if !HaveOneValidReader {
			HaveOneValidReader = cluster.isSlaveValidReader(sl, false)
		}
		// Fake position if none as new slave
		filepos := "1"
		logfile := "master.000001"
		if errss == nil {
			filepos = ss.ReadMasterLogPos.String
			logfile = ss.MasterLogFile.String
		}
		if !strings.Contains(logfile, ".") {
			continue
		}
		for len(filepos) < 12 {
			filepos = "0" + filepos
		}

		pos := strings.Split(logfile, ".")[1] + filepos
		binlogposreach, _ := strconv.ParseUint(pos, 10, 64)

		posList[i] = binlogposreach
		trackposList[i].Pos = binlogposreach

		seqnos := gtid.NewList("1-1-1").GetSeqNos()

		if errss == nil {
			if cluster.master.State != stateFailed {
				// Need MySQL GTID support
				seqnos = cluster.liveMasterSeqnos(sl, live)
			} else {
				seqnos = cluster.failedMasterSeqnos(sl, ss, rel)
			}
		}

		for _, v := range seqnos {
			seqList[i] += v
		}
		trackposList[i].Seq = seqList[i]
		if seqList[i] > maxseq {
			maxseq = seqList[i]

		}
		if posList[i] > maxpos {
			maxpos = posList[i]

		}

	} //end loop all slaves

	if !HaveOneValidReader {
		cluster.SetState("ERR00085", state.State{ErrType: config.LvlWarn, ErrDesc: clusterError["ERR00085"], ErrFrom: "CHECK"})
	}

	if !cluster.Conf.FailoverCheckDelayStat {
		sort.Slice(trackposList[:], func(i, j int) bool {
			return trackposList[i].Seq > trackposList[j].Seq
		})
	} else {
		sort.Slice(trackposList[:], func(i, j int) bool {
			if trackposList[i].Seq != trackposList[j].Seq {
				return trackposList[i].Seq > trackposList[j].Seq
			}
			if trackposList[i].DelayStat.SlaveErrCount != trackposList[j].DelayStat.SlaveErrCount {
				return trackposList[i].DelayStat.SlaveErrCount < trackposList[j].DelayStat.SlaveErrCount
			}
			if trackposList[i].DelayStat.DelayCount != trackposList[j].DelayStat.DelayCount {
				return trackposList[i].DelayStat.DelayCount < trackposList[j].DelayStat.DelayCount
			}
			if trackposList[i].DelayStat.DelayAvg != trackposList[j].DelayStat.DelayAvg {
				return trackposList[i].DelayStat.DelayAvg < trackposList[j].DelayStat.DelayAvg
			}
			return trackposList[i].DelayStat.Counter > trackposList[j].DelayStat.Counter
		})
	}
	if forcingLog {
		data, _ := json.MarshalIndent(trackposList, "", "\t")
		cluster.LogModulePrintf(forcingLog, config.ConstLogModWriterElection, config.LvlInfo, "Election matrice: %s ", data)
	}

	if maxseq > 0 {
		/* Return key of slave with the highest seqno. */

		//send the prefered if equal max
		for _, p := range trackposList {
			if p.Seq == maxseq && !p.Ignoredrelay && !p.Ignoredmultimaster && !p.Ignoredreplication && !p.Ignoredconf && p.Prefered {
				return p.Indice
			}
		}
		//send one with maxseq
		for _, p := range trackposList {
			if p.Seq == maxseq && !p.Ignoredrelay && !p.Ignoredmultimaster && !p.Ignoredreplication && !p.Ignoredconf {
				return p.Indice
			}
		}

		data, _ := json.MarshalIndent(trackposList, "", "\t")
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModWriterElection, config.LvlDbg, "Election matrice maxseq >0: %s ", data)
		return -1
	}

	if !cluster.Conf.FailoverCheckDelayStat {
		sort.Slice(trackposList[:], func(i, j int) bool {
			return trackposList[i].Pos > trackposList[j].Pos
		})
	} else {
		sort.Slice(trackposList[:], func(i, j int) bool {
			if trackposList[i].Pos != trackposList[j].Pos {
				return trackposList[i].Pos > trackposList[j].Pos
			}
			if trackposList[i].DelayStat.SlaveErrCount != trackposList[j].DelayStat.SlaveErrCount {
				return trackposList[i].DelayStat.SlaveErrCount < trackposList[j].DelayStat.SlaveErrCount
			}
			if trackposList[i].DelayStat.DelayCount != trackposList[j].DelayStat.DelayCount {
				return trackposList[i].DelayStat.DelayCount < trackposList[j].DelayStat.DelayCount
			}
			if trackposList[i].DelayStat.DelayAvg != trackposList[j].DelayStat.DelayAvg {
				return trackposList[i].DelayStat.DelayAvg < trackposList[j].DelayStat.DelayAvg
			}
			return trackposList[i].DelayStat.Counter > trackposList[j].DelayStat.Counter
		})
	}

	if maxpos > 0 {
		/* Return key of slave with the highest pos. */
		for _, p := range trackposList {
			if p.Pos == maxpos && !p.Ignoredrelay && !p.Ignoredmultimaster && !p.Ignoredreplication && !p.Ignoredconf && p.Prefered {
				return p.Indice
			}
		}
		//send one with maxpos
		for _, p := range trackposList {
			if p.Pos == maxpos && !p.Ignoredrelay && !p.Ignoredmultimaster && !p.Ignoredreplication && !p.Ignoredconf {
				return p.Indice
			}
		}

		data, _ := json.MarshalIndent(trackposList, "", "\t")
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModWriterElection, config.LvlDbg, "Election matrice maxpos>0: %s ", data)
		return -1
	}

	data, _ := json.MarshalIndent(trackposList, "", "\t")
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModWriterElection, config.LvlDbg, "Election matrice: %s ", data)
	return -1
}

// elecSkipLevel keeps the per-slave electability "Skipping" reasons at WARN
// only during a real failover attempt (forcingLog); routine every-tick polls
// log them at DEBUG. Without this a persistently-broken slave (e.g. SlaveErr)
// floods the log every tick — the state machine already carries the reason
// (ERR00042 etc.) for observability.
func elecSkipLevel(forcingLog bool) string {
	if forcingLog {
		return config.LvlWarn
	}
	return config.LvlDbg
}

func (cluster *Cluster) isSlaveElectable(sl *ServerMonitor, forcingLog bool) bool {
	//Ignore if child cluster
	if sl.SourceClusterName != cluster.Name {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModWriterElection, config.LvlWarn, "Slave is not from this cluster chanel channel  %s: %s  ", sl.SourceClusterName, sl.URL)
		return false
	}
	ss, err := sl.GetSlaveStatus(sl.ReplicationSourceName)
	if err != nil {
		cluster.LogModulePrintf(forcingLog, config.ConstLogModWriterElection, config.LvlWarn, "Error in getting slave status in testing slave electable %s: %s  ", sl.URL, err)
		return false
	}
	//if master is alived and IO Thread stops then not a good candidate and not forced
	if ss.SlaveIORunning.String == "No" && cluster.Conf.RplChecks && !cluster.IsMasterFailed() {
		cluster.SetState("ERR00087", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["ERR00087"], sl.URL), ErrFrom: "CHECK", ServerUrl: sl.URL})
		// if cluster.Conf.LogLevel > 1 || forcingLog {
		cluster.LogModulePrintf(forcingLog, config.ConstLogModWriterElection, elecSkipLevel(forcingLog), "Unsafe failover condition. Slave %s IO Thread is stopped %s. Skipping", sl.URL, cluster.redactCredentialUsers(ss.LastIOError.String))
		// }
		return false
	}

	/* binlog + ping  */
	if !dbhelper.CheckSlavePrerequisites(sl.Conn, sl.Host, sl.DBVersion) {
		cluster.SetState("ERR00040", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["ERR00040"], sl.URL), ErrFrom: "CHECK", ServerUrl: sl.URL})
		// if cluster.Conf.LogLevel > 1 || forcingLog {
		cluster.LogModulePrintf(forcingLog, config.ConstLogModWriterElection, config.LvlWarn, "Slave %s does not ping or has no binlogs. Skipping", sl.URL)
		// }
		return false
	}
	if sl.IsMaintenance {
		cluster.SetState("ERR00047", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["ERR00047"], sl.URL), ErrFrom: "CHECK", ServerUrl: sl.URL})
		// if cluster.Conf.LogLevel > 1 || forcingLog {
		cluster.LogModulePrintf(forcingLog, config.ConstLogModWriterElection, config.LvlWarn, "Slave %s is in maintenance. Skipping", sl.URL)
		// }
		return false
	}

	if ss.SecondsBehindMaster.Int64 > cluster.Conf.FailMaxDelay && cluster.Conf.FailMaxDelay != -1 && cluster.Conf.RplChecks {
		cluster.SetState("ERR00041", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["ERR00041"]+" Sql: "+sl.GetProcessListReplicationLongQuery(), sl.URL, cluster.Conf.FailMaxDelay, ss.SecondsBehindMaster.Int64), ErrFrom: "CHECK", ServerUrl: sl.URL})
		// if cluster.Conf.LogLevel > 1 || forcingLog {
		cluster.LogModulePrintf(forcingLog, config.ConstLogModWriterElection, config.LvlWarn, "Unsafe failover condition. Slave %s has more than failover-max-delay %d seconds with replication delay %d. Skipping", sl.URL, cluster.Conf.FailMaxDelay, ss.SecondsBehindMaster.Int64)
		// }

		return false
	}

	if ss.SlaveSQLRunning.String == "No" && cluster.Conf.RplChecks {
		cluster.SetState("ERR00042", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["ERR00042"], sl.URL), ErrFrom: "CHECK", ServerUrl: sl.URL})
		// if cluster.Conf.LogLevel > 1 || forcingLog {
		cluster.LogModulePrintf(forcingLog, config.ConstLogModWriterElection, elecSkipLevel(forcingLog), "Unsafe failover condition. Slave %s SQL Thread is stopped. Skipping", sl.URL)
		// }
		return false
	}

	//if master is alived and connection issues, we have to refetch password from vault
	if ss.SlaveIORunning.String == "Connecting" && !cluster.IsMasterFailed() {
		cluster.LogModulePrintf(forcingLog, config.ConstLogModWriterElection, config.LvlDbg, "isSlaveElect lastIOErrno: %s", ss.LastIOErrno.String)
		if ss.LastIOErrno.String == "1045" {
			cluster.SetState("ERR00088", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["ERR00088"], sl.URL), ErrFrom: "CHECK", ServerUrl: sl.URL})
			sl.SetReplicationCredentialsRotation(ss)
		}
	}

	if cluster.isSlaveBlockedBySemiSync(sl) {
		cluster.SetState("ERR00043", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["ERR00043"], sl.URL), ErrFrom: "CHECK", ServerUrl: sl.URL})
		// if cluster.Conf.LogLevel > 1 || forcingLog {
		cluster.LogModulePrintf(forcingLog, config.ConstLogModWriterElection, config.LvlWarn, "Semi-sync slave %s is out of sync. Skipping", sl.URL)
		// }
		return false
	}

	if cluster.Conf.FailoverMdevCheck && sl.HasMdevIssue() {
		// if cluster.Conf.LogLevel > 1 || forcingLog {
		cluster.LogModulePrintf(forcingLog, config.ConstLogModWriterElection, config.LvlWarn, "MDEV check are enabled. Slave %s has MDEV issue with higher priority than '%s'. Skipping", sl.URL, cluster.Conf.FailoverMdevLevel)
		// }
		return false
	}

	if sl.IsIgnored() {
		// if cluster.Conf.LogLevel > 1 || forcingLog {
		cluster.LogModulePrintf(forcingLog, config.ConstLogModWriterElection, config.LvlWarn, "Slave is in ignored list %s", sl.URL)
		// }
		return false
	}
	return true
}

// isSlaveBlockedBySemiSync is the election test of failover-at-sync, kept behind check-replication-state like
// the other election checks. electSwitchoverCandidate runs isSlaveElectable too: a switchover meets it with
// failover-at-sync, next to the switchover-at-sync test of isSlaveElectableForSwitchover.
func (cluster *Cluster) isSlaveBlockedBySemiSync(sl *ServerMonitor) bool {
	return cluster.Conf.FailSync && cluster.Conf.RplChecks && sl.IsSemiSyncReplicaOutOfSync()
}

func (cluster *Cluster) isSlaveValidReader(sl *ServerMonitor, forcingLog bool) bool {
	ss, err := sl.GetSlaveStatus(sl.ReplicationSourceName)
	if err != nil {
		cluster.LogModulePrintf(forcingLog, config.ConstLogModWriterElection, config.LvlWarn, "Error in getting slave status in testing slave electable %s: %s  ", sl.URL, err)
		return false
	}

	if sl.IsMaintenance {
		cluster.SetState("ERR00047", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["ERR00047"], sl.URL), ErrFrom: "CHECK", ServerUrl: sl.URL})
		// if cluster.Conf.LogLevel > 1 || forcingLog {
		cluster.LogModulePrintf(forcingLog, config.ConstLogModWriterElection, config.LvlWarn, "Slave %s is in maintenance. Skipping", sl.URL)
		// }
		return false
	}

	/*if ss.SecondsBehindMaster.Int64 > cluster.Conf.FailMaxDelay && cluster.Conf.FailMaxDelay != -1  {
		cluster.SetState("ERR00041", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["ERR00041"]+" Sql: "+sl.GetProcessListReplicationLongQuery(), sl.URL, cluster.Conf.FailMaxDelay, ss.SecondsBehindMaster.Int64), ErrFrom: "CHECK", ServerUrl: sl.URL})
		if cluster.Conf.LogLevel > 1 || forcingLog {
			cluster.LogModulePrintf(forcingLog, config.ConstLogModGeneral,LvlWarn, "Unsafe failover condition. Slave %s has more than failover-max-delay %d seconds with replication delay %d. Skipping", sl.URL, cluster.Conf.FailMaxDelay, ss.SecondsBehindMaster.Int64)
		}

		return false
	}
	if sl.HaveSemiSync && sl.SemiSyncSlaveStatus == false && cluster.Conf.FailSync && cluster.Conf.RplChecks {
		cluster.SetState("ERR00043", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["ERR00043"], sl.URL), ErrFrom: "CHECK", ServerUrl: sl.URL})
		if cluster.Conf.LogLevel > 1 || forcingLog {
			cluster.LogModulePrintf(forcingLog, config.ConstLogModGeneral,LvlWarn, "Semi-sync slave %s is out of sync. Skipping", sl.URL)
		}
		return false
	}
	*/
	if ss.SlaveSQLRunning.String == "No" {
		cluster.SetState("ERR00042", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["ERR00042"], sl.URL), ErrFrom: "CHECK", ServerUrl: sl.URL})
		// if cluster.Conf.LogLevel > 1 || forcingLog {
		cluster.LogModulePrintf(forcingLog, config.ConstLogModWriterElection, elecSkipLevel(forcingLog), "Unsafe failover condition. Slave %s SQL Thread is stopped. Skipping", sl.URL)
		// }
		return false
	}
	if sl.IsIgnored() {
		// if cluster.Conf.LogLevel > 1 || forcingLog {
		cluster.LogModulePrintf(forcingLog, config.ConstLogModWriterElection, config.LvlWarn, "Slave is in ignored list %s", sl.URL)
		// }
		return false
	}
	return true
}

// VMasterFailover triggers a leader change and returns the new master URL when all possible leader multimaster ring or galera
func (cluster *Cluster) VMasterFailover(fail bool) bool {
	if cluster.IsInFailover() {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Cancel already in failover")
		return false
	}

	cluster.StateMachine.SetFailoverState()
	defer cluster.StateMachine.RemoveFailoverState()
	// Phase 1: Cleanup and election
	var err error
	cluster.oldMaster = cluster.vmaster
	if !fail {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "----------------------------------")
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Starting virtual master switchover")
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "----------------------------------")
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Checking long running updates on virtual master %d", cluster.Conf.SwitchWaitWrite)
		if cluster.vmaster == nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Cannot switchover without a virtual master")
			return false
		}
		if cluster.vmaster.Conn == nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Cannot switchover without a vmaster connection")
			return false
		}
		if !cluster.waitLongRunningWrites(cluster.vmaster) {
			return false
		}

		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Flushing tables on virtual master %s", cluster.vmaster.URL)
		if !cluster.flushTablesBeforeSwitchover(cluster.vmaster) {
			return false
		}
		cluster.master = cluster.vmaster
	} else {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "-------------------------------")
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Starting virtual master failover")
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "-------------------------------")
		cluster.oldMaster = cluster.GetMaster()
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Electing a new virtual master")
	for _, s := range cluster.slaves {
		s.Refresh()
	}
	var key int
	if cluster.GetTopology() != config.TopoMultiMasterWsrep && cluster.GetTopology() != config.TopoMultiMasterGrouprep {
		key = cluster.electVirtualCandidate(cluster.oldMaster, true)
	} else {
		if cluster.Conf.MultiMasterGrouprep {
			key = cluster.electSwitchoverGroupReplicationCandidate(cluster.slaves, true)
		} else {
			key = cluster.electFailoverCandidate(cluster.slaves, true)
		}

	}
	if key == -1 {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "No candidates found")
		return false
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Server %s has been elected as a new master", cluster.slaves[key].URL)

	// Shuffle the server list

	var skey int
	for k, server := range cluster.Servers {
		if cluster.slaves[key].URL == server.URL {
			skey = k
			break
		}
	}
	cluster.vmaster = cluster.Servers[skey]
	cluster.master = cluster.Servers[skey]
	cluster.failoverPreScript(fail)

	// Phase 2: Reject updates and sync slaves on switchover. Not on a group: the
	// group's primary change (group_replication_set_as_primary) waits for the old
	// PRIMARY's transactions and makes it read-only itself, and a freeze (FTWRL,
	// max_connections 1) stops that change (#2170); Galera for MDEV-9134.
	var readLock *lockSession
	if !fail && cluster.GetTopology() != config.TopoMultiMasterWsrep && !cluster.Conf.MultiMasterGrouprep {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Rejecting updates on %s (old master)", cluster.oldMaster.URL)
		readLock = cluster.oldMaster.freeze()
		// released in phase 4, and on every other path out of the switchover (#2553)
		defer readLock.release(cluster.dbExecTimeout())
	}
	if !fail && cluster.Conf.MultiMasterGrouprep {
		logs, errswitch := cluster.slaves[key].GroupReplication().Promote(LinkBySwitchover)
		if errswitch != nil {
			// the group kept its PRIMARY: so does replication-manager
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Server %s could not be made the group's PRIMARY (%s): %s; switchover canceled", cluster.slaves[key].URL, logs, errswitch)
			cluster.vmaster = cluster.oldMaster
			cluster.master = cluster.oldMaster
			return false
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Server %s is the group's new PRIMARY", cluster.slaves[key].URL)
	}
	// Failover for ring
	if cluster.GetTopology() != config.TopoMultiMasterWsrep && cluster.GetTopology() != config.TopoMultiMasterGrouprep {
		// Sync candidate depending on the master status.
		// If it's a switchover, use MASTER_POS_WAIT to sync.
		// If it's a failover, wait for the SQL thread to read all relay logs.
		// If maxsclale we should wait for relay catch via old style

		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Waiting for candidate master to apply relay log")
		err = cluster.master.ReadAllRelayLogs()
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Error while reading relay logs on candidate: %s", err)
		}

		crash := new(Crash)
		if !fail {
			crash.Switchover = true
		}
		crash.UnixTimestamp = time.Now().Unix()
		crash.URL = cluster.oldMaster.URL
		crash.ElectedMasterURL = cluster.master.URL
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Save replication status before electing")
		ms, err := cluster.master.GetSlaveStatus(cluster.master.ReplicationSourceName)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Faiover can not fetch replication info on new master: %s", err)
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "master_log_file=%s", ms.MasterLogFile.String)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "master_log_pos=%s", ms.ReadMasterLogPos.String)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Candidate was in sync=%t", cluster.master.SemiSyncSlaveStatus)
		//		cluster.master.FailoverMasterLogFile = cluster.master.MasterLogFile
		//		cluster.master.FailoverMasterLogPos = cluster.master.MasterLogPos
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO ", "Save crash information")

		crash.FailoverMasterLogFile, crash.FailoverMasterLogPos = failoverSourcePosition(ms)
		if cluster.master.DBVersion.IsMariaDB() {
			if cluster.Conf.MxsBinlogOn {
				//	cluster.master.FailoverIOGtid = cluster.master.CurrentGtid
				crash.FailoverIOGtid = cluster.master.CurrentGtid
			} else {
				//	cluster.master.FailoverIOGtid = gtid.NewList(ms.GtidIOPos.String)
				crash.FailoverIOGtid = gtid.NewList(ms.GtidIOPos.String)
			}
		} else if cluster.master.DBVersion.IsMySQLOrPerconaGreater57() && cluster.master.HasGTIDReplication() {
			crash.FailoverIOGtid = gtid.NewMySQLList(strings.ToUpper(ms.ExecutedGtidSet.String), cluster.GetCrcTable())
		}
		cluster.master.FailoverSemiSyncSlaveStatus = cluster.master.SemiSyncSlaveStatus
		crash.FailoverSemiSyncSlaveStatus = cluster.master.SemiSyncSlaveStatus
		crash.FailoverSemiSyncMasterStatus = cluster.oldMaster != nil && cluster.oldMaster.SemiSyncMasterStatus
		cluster.Crashes = append(cluster.Crashes, crash)
		// Same as the failover path: write the crash to its own crash-bin dir now
		// (option B) so disk + history stay synchronized; delta filled at rejoin.
		cluster.ensureCrashArchive(crash)
		cluster.LoadFailoverHistory()
		cluster.ConfigManager.SaveConfig(cluster, true)
	}

	// Phase 3: Prepare new master

	err = cluster.master.SetReadWrite()
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Could not set new master as read-write %s", err)
	}
	// Call post-failover script before unlocking the old master.
	cluster.failoverProxies()
	cluster.failoverProxiesWaitMonitor()
	cluster.failoverEnableEventScheduler()
	cluster.failoverPostScript(fail)
	if cluster.Conf.FailEventStatus {
		for _, v := range cluster.master.EventStatus {
			if v.Status == 3 {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Set ENABLE for event %s %s on new master", v.Db, v.Name)
				logs, err := dbhelper.SetEventStatus(cluster.vmaster.Conn, v, 1, cluster.vmaster.DBVersion)
				cluster.LogSQL(logs, err, cluster.vmaster.URL, "MasterFailover", config.LvlErr, "Could not Set ENABLE for event %s %s on new master", v.Db, v.Name)
			}
		}
	}

	if !fail {
		// Get latest GTID pos
		cluster.oldMaster.Refresh()

		// ********
		// Phase 4: Demote old master to slave
		// ********
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Switching old master as a slave")
		// on the session that took the read lock, then closed (#2553); nil when no freeze took it
		logs, err := readLock.release(cluster.dbExecTimeout())
		cluster.LogSQL(logs, err, cluster.oldMaster.URL, "MasterFailover", config.LvlInfo, "UNLOCK TABLES on the read-lock session of old master %s: %s (the session is closed, the lock with it)", cluster.oldMaster.URL, err)

		if !cluster.Conf.ActivePassive && cluster.Conf.ReadOnly {
			logs, err = cluster.oldMaster.SetReadOnly()
			cluster.LogSQL(logs, err, cluster.oldMaster.URL, "MasterFailover", config.LvlErr, "Could not set old master as read-only, %s", err)

		} else {
			err = cluster.oldMaster.SetReadWrite()
			if err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Could not set old master as read-write, %s", err)
			}
		}
		// Galara does not freeze old master because of bug https://jira.mariadb.org/browse/MDEV-9134
		if cluster.Conf.SwitchDecreaseMaxConn && cluster.GetTopology() != config.TopoMultiMasterWsrep {
			logs, err := dbhelper.SetMaxConnections(cluster.oldMaster.Conn, cluster.oldMaster.maxConn, cluster.oldMaster.DBVersion)
			cluster.LogSQL(logs, err, cluster.oldMaster.URL, "MasterFailover", config.LvlErr, "Could not set max connections on %s %s", cluster.oldMaster.URL, err)
		}
		// Add the old master to the slaves list
		if cluster.Conf.MultiMasterGrouprep {
			cluster.oldMaster.SetState(stateSlave)
			cluster.slaves = append(cluster.slaves, cluster.oldMaster)
		}
	}
	if cluster.GetTopology() == config.TopoMultiMasterRing {
		// ********
		// Phase 5: Closing loop
		// ********
		cluster.CloseRing(cluster.oldMaster)
	}
	if cluster.GetTopology() == config.TopoMultiMasterWsrep {
		// ********
		// Phase 5: Case where assyc slave point to wsrep cluster node
		// ********
		cluster.SwitchSlavesToMaster(fail)
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Virtual Master switch on %s complete", cluster.vmaster.URL)
	cluster.vmaster.FailCount = 0
	if fail {
		cluster.FailoverCtr++
		cluster.FailoverTs = time.Now().Unix()
	}
	// Galera keeps the new virtual master as its master: the discovery sets a wsrep master
	// only when GetMaster is nil, which the vmaster never lets happen, and CheckFailed skips
	// a cluster without one, so after a switchover or a failover the loss of the new master
	// was neither failed over nor reported (no ERR00002 in manual mode, #2191)
	if cluster.GetTopology() != config.TopoMultiMasterWsrep {
		cluster.master = nil
	}

	return true
}

func (cluster *Cluster) electVirtualCandidate(oldMaster *ServerMonitor, forcingLog bool) int {

	for i, sl := range cluster.Servers {
		/* If server is in the ignore list, do not elect it */
		if sl.IsIgnored() {
			cluster.SetState("ERR00037", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["ERR00037"], sl.URL), ErrFrom: "CHECK"})
			// if cluster.Conf.LogLevel > 1 || forcingLog {
			cluster.LogModulePrintf(forcingLog, config.ConstLogModGeneral, config.LvlDbg, "%s is in the ignore list. Skipping", sl.URL)
			// }
			continue
		}
		if sl.State != stateFailed && sl.ServerID != oldMaster.ServerID {
			return i
		}

	}
	return -1
}

func (cluster *Cluster) CloseRing(oldMaster *ServerMonitor) error {
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Closing ring around %s", cluster.oldMaster.URL)
	child := cluster.GetRingChildServer(cluster.oldMaster)
	if child == nil {
		return errors.New("Can't find child in ring")
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Child is %s", child.URL)
	parent := cluster.GetRingParentServer(oldMaster)
	if parent == nil {
		return errors.New("Can't find parent in ring")
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Parent is %s", parent.URL)
	logs, err := child.ReplicationLink().Stop(LinkByFailover)
	cluster.LogSQL(logs, err, child.URL, "MasterFailover", config.LvlErr, "Could not stop slave on server %s, %s", child.URL, err)

	hasMyGTID := parent.HasMySQLGTID()

	var changeMasterErr error
	changeMasterOpt := dbhelper.ChangeMasterOpt{
		Host:        parent.Host,
		Port:        parent.Port,
		User:        cluster.GetRplUser(),
		Password:    cluster.GetRplPass(),
		Retry:       strconv.Itoa(cluster.Conf.ForceSlaveHeartbeatRetry),
		Heartbeat:   strconv.Itoa(cluster.Conf.ForceSlaveHeartbeatTime),
		RetryCount:  strconv.Itoa(cluster.Conf.MasterRetryCount),
		SSL:         cluster.Conf.ReplicationSSL,
		Channel:     cluster.Conf.MasterConn,
		PostgressDB: parent.PostgressDB,
	}

	// Not MariaDB and not using MySQL GTID, 2.0 stop doing any thing until pseudo GTID
	if parent.DBVersion.IsMySQLOrPerconaGreater57() {
		if hasMyGTID {
			changeMasterOpt.Mode = "MASTER_AUTO_POSITION"
		} else {
			changeMasterOpt.Mode = ""
		}
		logs, changeMasterErr = child.ReplicationLink().ChangeSource(SourceOf(changeMasterOpt), changeMasterOpt, LinkByFailover)
	} else {
		//MariaDB all cases use GTID
		changeMasterOpt.Mode = "SLAVE_POS"
		logs, changeMasterErr = child.ReplicationLink().ChangeSource(SourceOf(changeMasterOpt), changeMasterOpt, LinkByFailover)
	}

	cluster.LogSQL(logs, changeMasterErr, child.URL, "MasterFailover", config.LvlErr, "Could not change masteron server %s, %s", child.URL, changeMasterErr)

	logs, err = child.ReplicationLink().Start(LinkByFailover)
	cluster.LogSQL(logs, err, child.URL, "MasterFailover", config.LvlErr, "Could not start slave on server %s, %s", child.URL, err)

	return nil
}

// openNewMaster is the order the promotion of a MariaDB/MySQL candidate keeps, on purpose: the
// link ends first (Promote: RESET SLAVE ALL, when promote), then on a switchover (refresh) the new
// master's position is read, then read_only goes off. The position read is the one the other
// replicas are repointed to: read after read_only off, a write of an application connected
// directly could slip in before it, and positional replicas would skip it (F5: nothing proves no
// traffic reaches the new master before the proxies switch). Returns SetReadWrite's error;
// Promote logs its own.
func openNewMaster(link Replication, reason string, promote, refresh bool, refreshServer func() error, setReadWrite func() error) error {
	if promote {
		link.Promote(reason)
	}
	if refresh {
		// Get Fresh GTID pos before open traffic
		refreshServer()
	}
	return setReadWrite()
}

// failoverSourcePosition is where, in the old master's binary log, the elected replica stopped:
// the end of the last transaction it applied (Relay_Master_Log_File, Exec_Master_Log_Pos), read
// once its relay log is applied (ReadAllRelayLogs). Not what it received (Master_Log_File,
// Read_Master_Log_Pos): that can be inside a transaction it received in part and never applied,
// and the lost events captured from there missed that transaction's start (its GTID event):
// on a test failover 4 transactions saved for 5 past the rejoin GTID, the first one rewound in
// part only. The received position is the fallback when the executed one is not reported.
func failoverSourcePosition(ms *dbhelper.SlaveStatus) (string, string) {
	if ms == nil {
		return "", ""
	}
	if ms.RelayMasterLogFile.String != "" && ms.ExecMasterLogPos.String != "" {
		return ms.RelayMasterLogFile.String, ms.ExecMasterLogPos.String
	}
	return ms.MasterLogFile.String, ms.ReadMasterLogPos.String
}
