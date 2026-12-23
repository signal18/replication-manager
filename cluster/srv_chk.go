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
	"runtime"
	"strings"
	"time"

	"github.com/signal18/replication-manager/cluster/configurator"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/monitors/rdbms"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/misc"
	"github.com/signal18/replication-manager/utils/state"
)

func (server *ServerMonitor) CheckDBConfigPath() {
	if server.IsIgnored() {
		return
	}
	cluster := server.ClusterGroup
	if cluster.IsInFailover() {
		return
	}

	changed := false

	v, ok := server.VariablesMap.CheckAndGet("INNODB_DATA_HOME_DIR")
	if ok {
		value := v.Deployed
		if !server.IsDown() {
			value = v.Runtime
		}

		if value != nil && value.String() == "/var/lib/mysql/.system/innodb" && cluster.Configurator.HaveTag(configurator.TypeDB, "nosplitpath") {
			_, file, no, ok := runtime.Caller(1)
			if ok {
				server.ClusterGroup.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Path Cookie called from %s#%d\n", file, no)
			}
			server.SetConfigPathCookie()
			changed = true
		}

		if (value == nil || value.String() == "") && !cluster.Configurator.HaveTag(configurator.TypeDB, "nosplitpath") {
			_, file, no, ok := runtime.Caller(1)
			if ok {
				server.ClusterGroup.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Path Cookie called from %s#%d\n", file, no)
			}
			server.SetConfigPathCookie()
			changed = true
		}

		if value != nil && v.Config != nil && value.String() != v.Config.String() {
			_, file, no, ok := runtime.Caller(1)
			if ok {
				server.ClusterGroup.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Path Cookie called from %s#%d\n", file, no)
			}
			server.SetConfigPathCookie()
			changed = true
		}

		if !changed {
			if value != nil && value.String() == "/var/lib/mysql/.system/innodb" && !cluster.Configurator.HaveTag(configurator.TypeDB, "nosplitpath") {
				_, file, no, ok := runtime.Caller(1)
				if ok {
					server.ClusterGroup.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Path Cookie called from %s#%d\n", file, no)
				}
				server.SetConfigPathCookie()
				changed = true
			}

			if (value == nil || value.String() == "") && cluster.Configurator.HaveTag(configurator.TypeDB, "nosplitpath") {
				_, file, no, ok := runtime.Caller(1)
				if ok {
					server.ClusterGroup.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Path Cookie called from %s#%d\n", file, no)
				}
				server.SetConfigPathCookie()
				changed = true
			}

			if !changed {
				server.DelConfigPathCookie()
			}
		}

		if value != nil && v.Config != nil {
			server.IsNeedPathCheck = false
		}

	}
}

// CheckMaxConnections Check 80% of max connection reach
func (server *ServerMonitor) CheckMaxConnections() {
	server.openChecks(rdbms.ChecksConnections)
}

// CheckVersion: the known bugs of the server's version (MDEV20821, MDEV28310, MDEV19577)
func (server *ServerMonitor) CheckVersion() {
	server.openChecks(rdbms.ChecksVersion)
}

// CheckDisks check mariadb disk plugin ti see if it get free space
func (server *ServerMonitor) CheckDisks() {
	server.openChecks(rdbms.ChecksDisks)
}

// openChecks opens the states of one group of the database monitor's checks
// (plugins/monitors/rdbms): each finding is the server's state, its message clusterError[Key]
// with its arguments (or its fixed text), in the cluster's state machine, as before.
func (server *ServerMonitor) openChecks(group string) {
	server.openFindings(rdbms.Monitor.Checks(&server.Observation, server.checkSettings(group)))
}

// openReadChecks opens the states of the checks of one read of a Refresh (the read groups),
// where the cluster applies that read.
func (server *ServerMonitor) openReadChecks(group string, reads *rdbms.RefreshReads) {
	s := server.checkSettings(group)
	s.Reads = reads
	server.openFindings(rdbms.Monitor.Checks(&server.Observation, s))
}

// openFindings opens each finding as the server's state (none named when the check always
// opened it without one).
func (server *ServerMonitor) openFindings(findings []rdbms.Finding) {
	cluster := server.ClusterGroup
	for _, f := range findings {
		desc := f.Text
		if desc == "" {
			desc = fmt.Sprintf(clusterError[f.Key], f.Args...)
		}
		url := server.URL
		if f.NoServer {
			url = ""
		}
		cluster.SetState(f.Key, state.State{ErrType: f.Severity, ErrDesc: desc, ErrFrom: f.From, ServerUrl: url})
	}
}

// checkSettings: what the checks of a group read besides the Observation, copied per call.
func (server *ServerMonitor) checkSettings(group string) rdbms.Settings {
	cluster := server.ClusterGroup
	conf := cluster.Conf
	s := rdbms.Settings{Group: group, URL: server.URL, PostgreSQL: server.IsPostgreSQLHost(), DiskUsagePct: conf.MonitorDiskUsagePct,
		Elapsed: server.MonitorTime - server.PrevMonitorTime, AutorejoinFlashback: conf.AutorejoinFlashback,
		ForceSlaveSemisync: conf.ForceSlaveSemisync, ForceBinlogRow: conf.ForceBinlogRow, ForceSyncBinlog: conf.ForceSyncBinlog,
		ForceSyncInnoDB: conf.ForceSyncInnoDB, ForceBinlogAnnotate: conf.ForceBinlogAnnotate, ForceBinlogChecksum: conf.ForceBinlogChecksum,
		ForceBinlogCompress: conf.ForceBinlogCompress, ForceBinlogSlowQ: conf.ForceBinlogSlowqueries, ForceSlaveGtid: conf.ForceSlaveGtid,
		ForceSlaveGtidStrict: conf.ForceSlaveGtidStrict,
		HaveSemiSync:         server.HaveSemiSync, HaveInnodbTrxCommit: server.HaveInnodbTrxCommit, HaveChecksum: server.HaveChecksum,
		HaveBinlogSync: server.HaveBinlogSync, HaveBinlogRow: server.HaveBinlogRow, HaveBinlogAnnotate: server.HaveBinlogAnnotate,
		HaveBinlogSlowqueries: server.HaveBinlogSlowqueries, HaveBinlogCompress: server.HaveBinlogCompress,
		HaveBinlogSlaveUpdates: server.HaveBinlogSlaveUpdates, HaveGtidStrictMode: server.HaveGtidStrictMode, Disks: server.Disks,
		ColumnstoreDown: server.ColumnstoreDown}
	if group == rdbms.ChecksMaster || group == rdbms.ChecksReplica {
		s.Topology = cluster.GetTopology()
		s.Discovered = cluster.IsDiscovered()
	}
	if group == rdbms.ChecksReplica {
		s.ReplicationUsingGtid = server.GetReplicationUsingGtid()
	}
	return s
}

func (server *ServerMonitor) checkStoppedReplication(ss *dbhelper.SlaveStatus) string {
	//	log.Printf("replicationCheck %s %s", server.SQLThread, server.IOThread)
	if ss.SlaveSQLRunning.String == "Yes" && ss.SlaveIORunning.String == "No" {
		if !server.IsRelay && !server.IsMaxscale {
			server.SetState(stateSlaveErr)
		} else if server.IsRelay {
			server.SetState(stateRelayErr)
		}
		// IO error 1236 = requested GTID not in master's binlog: this server executed
		// extra transactions and diverged. Cluster-level rejoin blocker (WARN0188):
		// reset-master-reslave cannot recover it — RejoinMethodsStatus disables it.
		if ss.LastIOErrno.String == "1236" {
			server.ClusterGroup.SetState("WARN0188", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0188"], server.URL), ErrFrom: "REJOIN", ServerUrl: server.URL})
		}
		return fmt.Sprintf("NOT OK, IO Stopped (%s)", ss.LastIOErrno.String)
	} else if ss.SlaveSQLRunning.String == "No" && ss.SlaveIORunning.String == "Yes" {
		if !server.IsRelay && !server.IsMaxscale {
			server.SetState(stateSlaveErr)
		} else if server.IsRelay {
			server.SetState(stateRelayErr)
		}
		return fmt.Sprintf("NOT OK, SQL Stopped (%s)", ss.LastSQLErrno.String)
	} else if ss.SlaveSQLRunning.String == "No" && ss.SlaveIORunning.String == "No" {
		if !server.IsRelay && !server.IsMaxscale {
			server.SetState(stateSlaveErr)
		} else if server.IsRelay {
			server.SetState(stateRelayErr)
		}
		return "NOT OK, ALL Stopped"
	} else if ss.SlaveIORunning.String == "Connecting" {
		// the IO thread retries its source (the SQL thread is never "Connecting": this
		// tested it before #2218, and a replica that never connected showed Running OK).
		// The server stays a slave, the election is unchanged; an error while retrying
		// is a state naming it (a TLS handshake failure, 2026, is WARN0236's).
		if !server.IsRelay && !server.IsMaxscale {
			server.SetState(stateSlave)
		} else if server.IsRelay {
			server.SetState(stateRelay)
		}
		if ss.LastIOErrno.String != "" && ss.LastIOErrno.String != "0" {
			if ss.LastIOErrno.String == "2026" {
				return "NOT OK, IO Connecting (2026)"
			}
			server.ClusterGroup.SetState("WARN0269", state.State{ErrType: config.LvlWarn, ErrDesc: fmt.Sprintf(clusterError["WARN0269"], server.URL, ss.ConnectionName.String, ss.LastIOErrno.String, server.ClusterGroup.redactCredentialUsers(ss.LastIOError.String)), ErrFrom: "TOPO", ServerUrl: server.URL})
			return fmt.Sprintf("NOT OK, IO Connecting (%s)", ss.LastIOErrno.String)
		}
		return "NOT OK, IO Connecting"
	}

	if !server.IsRelay && !server.IsMaxscale {
		server.SetState(stateSlave)
	} else if server.IsRelay {
		server.SetState(stateRelay)
	}
	return "Running OK"
}

func (server *ServerMonitor) checkLateReplication(ss *dbhelper.SlaveStatus) string {
	if ss.SecondsBehindMaster.Int64 > server.ClusterGroup.Conf.FailMaxDelay && server.ClusterGroup.Conf.RplChecks {
		if !server.IsRelay && !server.IsMaxscale {
			server.SetState(stateSlaveLate)
		} else if server.IsRelay {
			server.SetState(stateRelayLate)
		}

	} else {
		if !server.IsRelay && !server.IsMaxscale {
			server.SetState(stateSlave)
		} else if server.IsRelay {
			server.SetState(stateRelay)
		}
	}

	if server.ClusterGroup.Conf.DelayStatCapture {
		server.DelayStat.UpdateDelayStat(ss.SecondsBehindMaster.Int64, server.ClusterGroup.Conf.DelayStatRotate) // Capture Delay Stat
	}
	return "Behind master"
}

// CheckReplication Check replication health and return status string
func (server *ServerMonitor) CheckReplication() string {
	cluster := server.ClusterGroup
	if server.HaveWsrep {
		if server.IsWsrepSync {
			server.SetState(stateWsrep)
			return "Galera OK"
		} else if server.IsWsrepDonor {
			server.SetState(stateWsrepDonor)
			return "Galera OK"
		} else {
			server.SetState(stateWsrepLate)
			return "Galera Late"
		}
	}
	if cluster.StateMachine.IsInFailover() {
		return "In Failover"
	}
	if (server.IsDown()) && !server.IsSlave {
		return "Master OK"
	}

	if cluster.master != nil {
		if server.ServerID == cluster.master.ServerID {
			return "Master OK"
		}
	}

	if server.IsMaintenance {
		server.SetState(stateMaintenance)
		return "Maintenance"
	}
	// when replication stopped Valid is null
	ss, err := server.GetSlaveStatus(server.ReplicationSourceName)
	if err != nil {
		return "Not a slave"
	}
	if !ss.SecondsBehindMaster.Valid {
		return server.checkStoppedReplication(ss)
	}

	if ss.SecondsBehindMaster.Int64 > 0 {
		return server.checkLateReplication(ss)
	}

	if !server.IsRelay && !server.IsMaxscale {
		server.SetState(stateSlave)
	} else if server.IsRelay {
		server.SetState(stateRelay)
	}

	if cluster.Conf.DelayStatCapture {
		server.DelayStat.UpdateDelayStat(ss.SecondsBehindMaster.Int64, cluster.Conf.DelayStatRotate) // Capture Delay Stat with 0 seconds behind master
	}
	return "Running OK"
}

// CheckSlaveSettings check slave variables & enforce if set
// slaveParallelModeEnforceCooldown bounds how often CheckSlaveSettings may stop/start a
// slave's SQL thread to change slave_parallel_mode (a failed SET must not flap replication
// every tick).
const slaveParallelModeEnforceCooldown = 5 * time.Minute

func (server *ServerMonitor) CheckSlaveSettings() {
	if server.IsIgnored() {
		return
	}
	sl := server
	cluster := server.ClusterGroup
	// A standby never enforces settings on a replica (GH-1847): every force-* below is a
	// SET GLOBAL / plugin install decided from THIS monitor's view; the active does it.
	if !cluster.IsActive() {
		return
	}
	master := cluster.GetMaster()
	if sl.IsPostgreSQLHost() {
		// PostgreSQL has no semi-sync plugin: nothing to enforce, nothing to warn about
	} else if cluster.Conf.ForceSlaveSemisync && !sl.HaveSemiSync && cluster.GetTopology() != config.TopoMultiMasterWsrep && cluster.GetTopology() != config.TopoMultiMasterGrouprep {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "DEBUG", "Enforce semisync on slave %s", sl.URL)
		logs, err := dbhelper.InstallSemiSync(sl.Conn, server.DBVersion)
		cluster.LogSQL(logs, err, sl.URL, "Monitor", config.LvlErr, "Could not enforce semisync on %s: %s", sl.URL, err)
	}

	if cluster.Conf.ForceBinlogRow && !sl.HaveBinlogRow {
		// In non-multimaster mode, enforce read-only flag if the option is set
		dbhelper.SetBinlogFormat(sl.Conn, "ROW")
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Enforce binlog format ROW on slave %s", sl.URL)
	}
	if !cluster.Conf.ActivePassive && cluster.Conf.ForceSlaveReadOnly && sl.ReadOnly == "OFF" && !server.IsIgnoredReadonly() && !cluster.IsMultiMaster() && !server.IsMaster() {
		// In non-multimaster mode, enforce read-only flag if the option is set
		sl.SetReadOnly()
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Enforce read only on slave %s, ReadOnly:%s, InIgnored:%t MultiMaster:%t", sl.URL, sl.ReadOnly, server.IsIgnoredReadonly(), cluster.IsMultiMaster())
	}
	sl.checkReplicationHeartbeatPeriod()
	if cluster.Conf.ForceSlaveGtid && sl.GetReplicationUsingGtid() == "No" {
		hasErr := false
		if master != nil && master.DBVersion.IsMySQLOrPercona() && master.DBVersion.GreaterEqual("5.7.6") && !master.HaveMySQLGTID {
			err := master.SetMyGTIDTransitional(false)
			if err != nil {
				hasErr = true
				cluster.SetState("ERR00098", state.State{ErrType: config.LvlErr, ErrDesc: fmt.Sprintf(clusterError["ERR00098"], err.Error()), ErrFrom: "TOPO"})
			}
		}

		if sl.DBVersion.IsMySQLOrPercona() && sl.DBVersion.GreaterEqual("5.7.6") && !cluster.StateMachine.IsInState("ERR00098") && !hasErr {
			err := sl.SetMyGTIDTransitional(false)
			if err != nil {
				hasErr = true
				cluster.SetState("ERR00099", state.State{ErrType: config.LvlErr, ErrDesc: fmt.Sprintf(clusterError["ERR00099"], sl.URL, err.Error()), ErrFrom: "TOPO", ServerUrl: sl.URL})
			}
		}

		// If master is in GTID mode ON or ON_PERMISSIVE, and slave has GTID mode ON_PERMISSIVE
		if !cluster.StateMachine.IsInStateList("ERR00099@"+sl.URL, "ERR00098") && !hasErr {
			if !sl.DBVersion.IsMySQLOrPercona() || !sl.DBVersion.GreaterEqual("5.7.6") || sl.SlaveStatus.AutoPosition != 1 {
				sl.ReplicationLink().Configure(LinkOptions{GTIDMode: "slave_pos"}, LinkByMonitor)
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Enforce GTID replication on slave %s", sl.URL)
			}

			// If slave is in GTID mode ON_PERMISSIVE, and master is in GTID mode ON
			if sl.State == stateSlave && sl.DBVersion.IsMySQLOrPercona() && sl.DBVersion.GreaterEqual("5.7.6") && sl.SlaveStatus.AutoPosition == 1 && sl.Variables.Get("GTID_MODE") == "ON_PERMISSIVE" {
				_, err := dbhelper.SetMySQLGtidMode(sl.Conn, "ON")
				if err != nil {
					cluster.SetState("ERR00099", state.State{ErrType: config.LvlErr, ErrDesc: fmt.Sprintf(clusterError["ERR00099"], err.Error()), ErrFrom: "TOPO", ServerUrl: sl.URL})
				}
			}
		}
	}
	if cluster.Conf.ForceSlaveGtidStrict && !sl.IsReplicationUsingGtidStrict() && cluster.GetTopology() != config.TopoMultiMasterWsrep && server.IsMariaDB() {
		sl.ReplicationLink().Configure(LinkOptions{GTIDStrict: true}, LinkByMonitor)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Enforce GTID strict mode on slave %s", sl.URL)
	}

	if cluster.Conf.ForceSlaveIdempotent && !sl.HaveSlaveIdempotent && cluster.GetTopology() != config.TopoMultiMasterWsrep && server.IsMariaDB() {
		sl.ReplicationLink().Configure(LinkOptions{ExecMode: "IDEMPOTENT"}, LinkByMonitor)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Enforce replication mode idempotent on slave %s", sl.URL)
	} /* else if !sl.IsIgnored() && cluster.Conf.ForceSlaveIdempotent && sl.HaveSlaveIdempotent && cluster.GetTopology() != config.TopoMultiMasterWsrep && server.IsMariaDB() {
		cluster.SetState("WARN0103", state.State{ErrType: config.LvlWarn, ErrDesc: fmt.Sprintf(clusterError["WARN0103"], sl.URL), ErrFrom: "TOPO", ServerUrl: sl.URL})
	}*/
	if cluster.Conf.ForceSlaveStrict && sl.HaveSlaveIdempotent && cluster.GetTopology() != config.TopoMultiMasterWsrep && server.IsMariaDB() {
		sl.ReplicationLink().Configure(LinkOptions{ExecMode: "STRICT"}, LinkByMonitor)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Enforce replication mode strict on slave %s", sl.URL)
	} /*else if !sl.IsIgnored() && cluster.Conf.ForceSlaveStrict &&  && cluster.GetTopology() != config.TopoMultiMasterWsrep && server.IsMariaDB() {
		cluster.SetState("WARN0104", state.State{ErrType: config.LvlWarn, ErrDesc: fmt.Sprintf(clusterError["WARN0103"], sl.URL), ErrFrom: "TOPO", ServerUrl: sl.URL})
	} */
	// Parallel replication mode enforcement. force-slave-parallel-mode wins when set; when it
	// is empty and prov-db-apply-dynamic-config is on, OPTIMISTIC is enforced (decision
	// 2026-09-16: under dynamic config the mode is repman's, and optimistic is the one that
	// parallelises beyond the binlog group commit size -- on a low-concurrency master the
	// group size is ~1, so conservative applies serially whatever the worker count). The
	// setter stops and restarts the SQL thread (SetSlaveParallelMode), so it is rate-limited
	// per server: one attempt per slaveParallelModeEnforceCooldown, and a failure is a state
	// (WARN0216) instead of a silent per-tick stop/start of the slave.
	forcedMode := strings.ToUpper(cluster.Conf.ForceSlaveParallelMode)
	if forcedMode == "" && cluster.Conf.ProvDBApplyDynamicConfig {
		forcedMode = "OPTIMISTIC"
	}
	if forcedMode != "" && cluster.GetTopology() != config.TopoMultiMasterWsrep && server.IsMariaDB() {
		var wantMode string
		switch {
		case forcedMode == "OPTIMISTIC" && !sl.HaveSlaveOptimistic:
			wantMode = "OPTIMISTIC"
		case forcedMode == "SERIALIZED" && !sl.HaveSlaveSerialized:
			wantMode = "NONE"
		case forcedMode == "AGGRESSIVE" && !sl.HaveSlaveAggressive:
			wantMode = "AGGRESSIVE"
		case forcedMode == "MINIMAL" && !sl.HaveSlaveMinimal:
			wantMode = "MINIMAL"
		case forcedMode == "CONSERVATIVE" && !sl.HaveSlaveConservative:
			wantMode = "CONSERVATIVE"
		}
		if wantMode != "" && time.Since(sl.lastParallelModeEnforce) > slaveParallelModeEnforceCooldown {
			sl.lastParallelModeEnforce = time.Now()
			if _, err := sl.ReplicationLink().Configure(LinkOptions{ParallelMode: wantMode}, LinkByMonitor); err != nil {
				cluster.SetState("WARN0216", state.State{ErrType: config.LvlWarn, ErrDesc: fmt.Sprintf(clusterError["WARN0216"], sl.URL, strings.ToLower(forcedMode), err.Error()), ErrFrom: "TOPO", ServerUrl: sl.URL})
			} else {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Enforce replication parallel mode %s on slave %s", strings.ToLower(forcedMode), sl.URL)
			}
		}
	}
	if cluster.Conf.ForceSyncInnoDB && !sl.HaveInnodbTrxCommit {
		dbhelper.SetSyncInnodb(sl.Conn)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Enforce InnoDB durability on slave %s", sl.URL)
	}
	if cluster.Conf.ForceBinlogChecksum && !sl.HaveChecksum {
		dbhelper.SetBinlogChecksum(sl.Conn)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Enforce checksum on slave %s", sl.URL)
	}
	if cluster.Conf.ForceBinlogSlowqueries && !sl.HaveBinlogSlowqueries {
		dbhelper.SetBinlogSlowqueries(sl.Conn)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Enforce log slow queries of replication on slave %s", sl.URL)
	}
	if cluster.Conf.ForceBinlogAnnotate && !sl.HaveBinlogAnnotate && server.IsMariaDB() {
		dbhelper.SetBinlogAnnotate(sl.Conn)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Enforce annotate on slave %s", sl.URL)
	}

	if cluster.Conf.ForceBinlogCompress && !sl.HaveBinlogCompress && sl.DBVersion.IsMariaDB() && sl.DBVersion.Major >= 10 && sl.DBVersion.Minor >= 2 {
		dbhelper.SetBinlogCompress(sl.Conn)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Enforce binlog compression on slave %s", sl.URL)
	}
	// the warnings of the settings not enforced (WARN0048-0058, WARN0007)
	sl.openChecks(rdbms.ChecksReplica)

}

// CheckMasterSettings check master variables & enforce if set
func (server *ServerMonitor) CheckMasterSettings() {
	if cluster := server.ClusterGroup; cluster != nil && !cluster.IsActive() {
		return // a standby never enforces settings on the master (GH-1847)
	}
	if server.IsIgnored() {
		return
	}
	cluster := server.ClusterGroup
	if server.IsPostgreSQLHost() {
		// PostgreSQL has no semi-sync plugin: nothing to enforce, nothing to warn about
	} else if cluster.Conf.ForceSlaveSemisync && !server.HaveSemiSync {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Enforce semisync on Master %s", server.URL)
		logs, err := dbhelper.InstallSemiSync(server.Conn, server.DBVersion)
		cluster.LogSQL(logs, err, server.URL, "Monitor", config.LvlErr, "Could not enforce semisync on %s: %s", server.URL, err)
	}
	if cluster.Conf.ForceBinlogRow && !server.HaveBinlogRow {
		dbhelper.SetBinlogFormat(server.Conn, "ROW")
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Enforce binlog format ROW on Master %s", server.URL)
	}
	if cluster.Conf.ForceSyncBinlog && !server.HaveBinlogSync {
		dbhelper.SetSyncBinlog(server.Conn)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Enforce sync binlog on Master %s", server.URL)
	}
	if cluster.Conf.ForceSyncInnoDB && !server.HaveBinlogSync {
		dbhelper.SetSyncInnodb(server.Conn)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Enforce innodb durability on Master %s", server.URL)
	}
	if cluster.Conf.ForceBinlogAnnotate && !server.HaveBinlogAnnotate && server.IsMariaDB() {
		dbhelper.SetBinlogAnnotate(server.Conn)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Enforce binlog annotate on master %s", server.URL)
	}
	if cluster.Conf.ForceBinlogChecksum && !server.HaveChecksum {
		dbhelper.SetBinlogChecksum(server.Conn)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Enforce ckecksum annotate on master %s", server.URL)
	}
	if cluster.Conf.ForceBinlogCompress && !server.HaveBinlogCompress && server.IsMariaDB() && server.DBVersion.Major >= 10 && server.DBVersion.Minor >= 2 {
		dbhelper.SetBinlogCompress(server.Conn)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Enforce binlog compression on master %s", server.URL)
	}
	// the warnings of the settings not enforced (WARN0060-0070, WARN0007)
	server.openChecks(rdbms.ChecksMaster)
}

// CheckSlaveSameMasterGrants check same serers grants as the master
func (server *ServerMonitor) CheckSlaveSameMasterGrants() bool {
	cluster := server.ClusterGroup
	if cluster.GetMaster() == nil || server.IsIgnored() || !cluster.Conf.CheckGrants {
		return true
	}
	for _, user := range cluster.GetMaster().Users.ToNewMap() {
		if _, ok := server.Users.CheckAndGet("'" + user.User + "'@'" + user.Host + "'"); !ok {
			cluster.SetState("ERR00056", state.State{ErrType: "ERROR", ErrDesc: fmt.Sprintf(clusterError["ERR00056"], fmt.Sprintf("'%s'@'%s'", user.User, user.Host), server.URL), ErrFrom: "TOPO", ServerUrl: server.URL})
			return false
		}
	}
	return true
}

// CheckPrivileges replication manager user privileges on live servers
func (server *ServerMonitor) CheckPrivileges() {
	cluster := server.ClusterGroup
	if !cluster.Conf.MonitorCheckGrants {
		return
	}
	// if cluster.Conf.LogLevel > 2 {
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Privilege check on %s", server.URL)
	// }
	if server.State != "" && !server.IsDown() && !server.IsRelay {
		myhost, logs, err := dbhelper.GetHostFromConnection(server.Conn, cluster.GetDbUser(), server.DBVersion)
		cluster.LogSQL(logs, err, server.URL, "Monitor", config.LvlDbg, "Check Privileges can't get hostname from server %s connection on %s: %s", server.State, server.URL, err)
		myip, err := misc.GetIPSafe(misc.Unbracket(myhost))
		// if cluster.Conf.LogLevel > 2 {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Client connection found on server %s with IP %s for host %s", server.URL, myip, myhost)
		// }
		if err != nil {
			cluster.SetState("ERR00078", state.State{ErrType: "ERROR", ErrDesc: fmt.Sprintf(clusterError["ERR00005"], credentialUserLabel("db-servers-credential"), server.URL, myhost, cluster.redactCredentialError(err)), ErrFrom: "CONF", ServerUrl: server.URL})
		} else {
			priv, logs, err := dbhelper.GetPrivileges(server.Conn, cluster.GetDbUser(), cluster.RepMgrHostname, myip, server.DBVersion)
			cluster.LogSQL(logs, err, server.URL, "Monitor", config.LvlDbg, clusterError["ERR00005"], credentialUserLabel("db-servers-credential"), cluster.RepMgrHostname, cluster.redactCredentialError(err))
			if err != nil {
				cluster.SetState("ERR00005", state.State{ErrType: "ERROR", ErrDesc: fmt.Sprintf(clusterError["ERR00005"], credentialUserLabel("db-servers-credential"), cluster.RepMgrHostname, cluster.redactCredentialError(err)), ErrFrom: "CONF", ServerUrl: server.URL})
			}
			if priv.Repl_client_priv == "N" {
				cluster.SetState("ERR00006", state.State{ErrType: "ERROR", ErrDesc: fmt.Sprintf(clusterError["ERR00006"], server.URL), ErrFrom: "CONF", ServerUrl: server.URL})
			}
			if priv.Super_priv == "N" {
				cluster.SetState("ERR00008", state.State{ErrType: "ERROR", ErrDesc: fmt.Sprintf(clusterError["ERR00008"], server.URL), ErrFrom: "CONF", ServerUrl: server.URL})
			}
			if priv.Reload_priv == "N" {
				cluster.SetState("ERR00009", state.State{ErrType: "ERROR", ErrDesc: fmt.Sprintf(clusterError["ERR00009"], server.URL), ErrFrom: "CONF", ServerUrl: server.URL})
			}
		}
		// Check replication user has correct privs.
		for _, sv2 := range cluster.Servers {
			if sv2.URL != server.URL && !sv2.IsRelay && !sv2.IsDown() {
				rplhost, _ := misc.GetIPSafe(misc.Unbracket(sv2.Host))
				rpriv, logs, err := dbhelper.GetPrivileges(server.Conn, cluster.GetRplUser(), sv2.Host, rplhost, server.DBVersion)
				cluster.LogSQL(logs, err, server.URL, "Monitor", config.LvlDbg, clusterError["ERR00015"], credentialUserLabel("replication-credential"), sv2.URL, cluster.redactCredentialError(err))
				if err != nil {
					cluster.SetState("ERR00015", state.State{ErrType: "ERROR", ErrDesc: fmt.Sprintf(clusterError["ERR00015"], credentialUserLabel("replication-credential"), sv2.URL, cluster.redactCredentialError(err)), ErrFrom: "CONF", ServerUrl: sv2.URL})
				}
				if err == nil && rpriv.Repl_slave_priv == "Y" {
					server.setReplicationUserErr("") // the account is there with its grant: WARN0390 goes (F5)
				}
				if rpriv.Repl_slave_priv == "N" {
					cluster.SetState("ERR00007", state.State{ErrType: "ERROR", ErrDesc: fmt.Sprintf(clusterError["ERR00007"], sv2.URL), ErrFrom: "CONF", ServerUrl: sv2.URL})
				}
			}
		}
	}
}

func (server *ServerMonitor) CheckMonitoringCredentialsRotation() {
	cluster := server.GetCluster()
	if cluster.Conf.IsVaultUsed() {
		client, err := cluster.GetVaultConnection()
		if err != nil {
			//cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral,config.LvlErr, "Fail Vault connection: %v", err)
			return
		}
		//if opensvc and shard proxy clusterhead
		if server.IsCompute && cluster.Conf.ClusterHead == "" {
			_, newpass, err := cluster.GetVaultShardProxyCredentials(client)
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Vault shard proxy check rotation %s , %s , %s", server.Pass, newpass, err)
			if newpass != server.Pass && err == nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Vault shard proxy is Shard proxy and clusterhead")

				cluster.SetClusterProxyCredentialsFromConfig()
				cluster.SetClusterMonitorCredentialsFromConfig()
				server.SetCredential(server.URL, cluster.GetShardUser(), cluster.GetShardPass())
				for _, u := range server.Users.ToNewMap() {
					if u.User == cluster.GetShardUser() {
						dbhelper.SetUserPassword(server.Conn, server.DBVersion, u.Host, u.User, cluster.GetShardPass())
					}
				}
			}
		} else {
			//if is database
			_, newpass, err := cluster.GetVaultMonitorCredentials(client)
			if newpass != server.Pass && err == nil {

				cluster.SetClusterMonitorCredentialsFromConfig()
				server.SetCredential(server.URL, cluster.GetDbUser(), cluster.GetDbPass())
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Vault monitoring user password rotation")
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Vault monitoring credential applied to %s", server.URL) // never the user nor the password (F10)

				for _, pri := range cluster.Proxies {
					if m, ok := pri.(MonitorAccountHolder); ok {
						m.RotateMonitoringPasswords(newpass)
					}
				}
				//upgrade openSVC secret
				err = cluster.ProvisionRotatePasswords(newpass)
				if err != nil {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Fail of ProvisionRotatePasswords during rotation password: %v", err)
				}
			}
		}
	}
}

// CheckTaskNeeded check if we have to run a task and remove the cookie to avoid to run it again
func (server *ServerMonitor) CheckTaskNeeded(checktype string) (bool, error) {
	// Check if we have to run the task and remove the cookie to avoid to run it again
	switch config.TaskName(checktype) {
	case config.ConstTaskSlowQuery:
		if server.HasWaitSlowqueryCookie() {
			server.DelWaitSlowqueryCookie()
			return true, nil
		}
	case config.ConstTaskError:
		if server.HasWaitErrorlogCookie() {
			server.DelWaitErrorlogCookie()
			return true, nil
		}
	case config.ConstTaskAuditLog:
		if server.HasWaitAuditlogCookie() {
			server.DelWaitAuditlogCookie()
			return true, nil
		}
	case config.ConstTaskSqlError:
		if server.HasWaitSqlErrorlogCookie() {
			server.DelWaitSqlErrorlogCookie()
			return true, nil
		}
	case config.ConstTaskJobsCheck:
		if server.HasWaitJobsCheckCookie() {
			server.DelWaitJobsCheckCookie()
			return true, nil
		}
	case config.ConstTaskJobsUpgrade:
		if server.HasWaitJobsUpgradeCookie() {
			server.DelWaitJobsUpgradeCookie()
			return true, nil
		}
	// Remote tasks only — logical tasks (mydumper, analyze) are executed
	// directly by replication-manager and must not be dispatched to the dbjobs
	// script to avoid double execution. mysqldump is dispatched only when
	// scheduler-jobs-exec-remote lists it (srv_job_backup_remote.go).
	case config.ConstTaskXB:
		if server.HasWaitXtrabackupCookie() {
			server.DelWaitXtrabackupCookie()
			return true, nil
		}
	case config.ConstTaskMB:
		if server.HasWaitMariabackupCookie() {
			server.DelWaitMariabackupCookie()
			return true, nil
		}
	case config.ConstTaskPgDump, config.ConstTaskPgBaseBackup, config.ConstTaskPgStandby, config.ConstTaskPgReseed, config.ConstTaskPgSchemaSync, config.ConstTaskPgRestore, config.ConstTaskPgRestoreLogical, config.ConstTaskPgReseedLogical:
		// PostgreSQL tasks run in the jobs sidecar (srv_job_postgres.go)
		if server.hasCookie(postgresJobCookie(checktype)) {
			server.delCookie(postgresJobCookie(checktype))
			return true, nil
		}
	case config.ConstTaskDump:
		if server.hasCookie(postgresJobCookie(checktype)) {
			server.delCookie(postgresJobCookie(checktype))
			return true, nil
		}
	case config.ConstTaskOptimize:
		if server.HasWaitOptimizeCookie() {
			server.DelWaitOptimizeCookie()
			return true, nil
		}
	case config.ConstTaskMariadbUpgrade:
		if server.HasWaitMariadbUpgradeCookie() {
			server.DelWaitMariadbUpgradeCookie()
			return true, nil
		}
	case config.ConstTaskRestart:
		if server.HasWaitRestartCookie() {
			server.DelWaitRestartCookie()
			return true, nil
		}
	case config.ConstTaskStop:
		if server.HasWaitStopCookie() {
			server.DelWaitStopCookie()
			return true, nil
		}
	case config.ConstTaskStart:
		if server.HasWaitStartCookie() {
			server.DelWaitStartCookie()
			return true, nil
		}
	case config.ConstTaskReseedXB:
		if server.HasWaitReseedXtrabackupCookie() {
			server.DelWaitReseedXtrabackupCookie()
			return true, nil
		}
	case config.ConstTaskReseedMB:
		if server.HasWaitReseedMariabackupCookie() {
			server.DelWaitReseedMariabackupCookie()
			return true, nil
		}
	case config.ConstTaskFlashXB:
		if server.HasWaitFlashbackXtrabackupCookie() {
			server.DelWaitFlashbackXtrabackupCookie()
			return true, nil
		}
	case config.ConstTaskFlashMB:
		if server.HasWaitFlashbackMariabackupCookie() {
			server.DelWaitFlashbackMariabackupCookie()
			return true, nil
		}
	case config.ConstTaskZFS:
		// ZFS snapback has no wait cookie — always delegate to script
		return false, nil
	case config.ConstTaskAriaPack:
		if server.hasCookie(ariaPackCookie) {
			server.delCookie(ariaPackCookie)
			return true, nil
		}
	case config.ConstTaskCpimport:
		if server.hasCookie(cpimportCookie) {
			server.delCookie(cpimportCookie)
			return true, nil
		}
	default:
		return false, fmt.Errorf("unknown checktype %s", checktype)
	}
	return false, nil
}

func (server *ServerMonitor) CheckNeedConfigFetch() {
	if server.IsIgnored() {
		return
	}
	cluster := server.ClusterGroup
	// Default action from cluster config
	if cluster.Conf.ProvDbStartFetchConfig && server.HasNoConfigFetchCookie() {
		server.DelNoConfigFetchCookie()
	} else if !cluster.Conf.ProvDbStartFetchConfig && !server.HasNoConfigFetchCookie() {
		server.SetNoConfigFetchCookie()
	}
}
