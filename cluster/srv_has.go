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
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/hostmatch"
)

func (server *ServerMonitor) IsSemiSyncMaster() bool {
	return server.Status.Get("RPL_SEMI_SYNC_MASTER_STATUS") == "ON" || server.Status.Get("RPL_SEMI_SYNC_SOURCE_STATUS") == "ON"
}

func (server *ServerMonitor) IsLoadingJobListActive() bool {
	server.jobRefreshStateMutex.RLock()
	defer server.jobRefreshStateMutex.RUnlock()
	return server.IsLoadingJobList
}

func (server *ServerMonitor) NeedRefreshJobsPending() bool {
	server.jobRefreshStateMutex.RLock()
	defer server.jobRefreshStateMutex.RUnlock()
	return server.NeedRefreshJobs
}

func (server *ServerMonitor) HasJobsRefreshTTLExpired(ttl time.Duration) bool {
	if ttl <= 0 {
		return true
	}

	server.jobRefreshStateMutex.RLock()
	lastAttempt := server.lastJobsRefreshAttempt
	server.jobRefreshStateMutex.RUnlock()

	if lastAttempt.IsZero() {
		return true
	}

	return time.Since(lastAttempt) >= ttl
}

// HasTerminalJobsReconcileTTLExpired gates JobsReconcileSQL. It is
// deliberately tracked separately from lastJobsRefreshAttempt (used by the
// dashboard-poll-triggered JobsRefreshEntries): that path only refreshes the
// JobResults cache and never runs AfterJobProcess, so sharing one timestamp
// would let a recent dashboard poll silently suppress the reconciliation that
// actually runs StartSlave() -- reintroducing the bug this is meant to fix.
func (server *ServerMonitor) HasTerminalJobsReconcileTTLExpired(ttl time.Duration) bool {
	if ttl <= 0 {
		return true
	}

	server.jobRefreshStateMutex.RLock()
	lastAttempt := server.lastReconcileAttempt
	server.jobRefreshStateMutex.RUnlock()

	if lastAttempt.IsZero() {
		return true
	}

	return time.Since(lastAttempt) >= ttl
}

func (server *ServerMonitor) IsSemiSyncReplica() bool {
	// If MySQL or Percona 8.0 or greater
	if server.DBVersion.IsMySQLOrPercona() && server.DBVersion.GreaterEqual("8.0") {
		return server.Status.Get("RPL_SEMI_SYNC_SLAVE_STATUS") == "ON" || server.Status.Get("RPL_SEMI_SYNC_REPLICA_STATUS") == "ON"
	}
	if server.DBVersion.IsMariaDB() || (server.DBVersion.IsMySQLOrPercona() && server.DBVersion.Lower("8.0")) {
		return server.Status.Get("RPL_SEMI_SYNC_SLAVE_STATUS") == "ON"
	}

	return false
}

func (server *ServerMonitor) HasSemiSync() bool {
	return server.IsSemiSyncReplica() || server.IsSemiSyncMaster()
}

// IsSemiSyncReplicaEnabled reports whether semi-sync is enabled on the replica side of this server as
// configured (SHOW VARIABLES: rpl_semi_sync_slave_enabled on MariaDB and MySQL / Percona before 8.0.26,
// rpl_semi_sync_replica_enabled from 8.0.26), not as operating: it stays true while the replica status
// (IsSemiSyncReplica) turns OFF, which is the difference the election check relies on.
// Either name set to ON counts (a contradiction reads as enabled); a variable that is absent (plugin not
// loaded, variables not read yet, PostgreSQL) reads as not enabled.
func (server *ServerMonitor) IsSemiSyncReplicaEnabled() bool {
	if server.Variables == nil || server.Variables.Map == nil {
		return false
	}
	for _, name := range []string{"RPL_SEMI_SYNC_SLAVE_ENABLED", "RPL_SEMI_SYNC_REPLICA_ENABLED"} {
		if v := server.Variables.Get(name); strings.EqualFold(v, "ON") || v == "1" {
			return true
		}
	}
	return false
}

// IsSemiSyncReplicaOutOfSync is the election test of failover-at-sync (ERR00043): semi-sync is expected on
// this replica and its operating replica status is not ON. Expected means the replica side is enabled, or
// HaveSemiSync (replica or master status ON) as before: the enabled variable is added to the condition, none
// of the candidates the former test refused is accepted. HaveSemiSync itself is unchanged (enforcement,
// WARN0048 / WARN0060, API); it is a live status, so it is false on a replica whose IO thread stopped.
func (server *ServerMonitor) IsSemiSyncReplicaOutOfSync() bool {
	return (server.HaveSemiSync || server.IsSemiSyncReplicaEnabled()) && !server.SemiSyncSlaveStatus
}

func (server *ServerMonitor) HasWsrepSync() bool {
	if server.Status.Get("WSREP_LOCAL_STATE") == "4" {
		return true
	}
	return false
}

func (server *ServerMonitor) HasWsrepDonor() bool {
	if server.Status.Get("WSREP_LOCAL_STATE") == "2" {
		return true
	}
	return false
}

func (server *ServerMonitor) HasWsrepPrimary() bool {
	if server.Status.Get("WSREP_CLUSTER_STATUS") == "PRIMARY" {
		return true
	}
	return false
}

func (server *ServerMonitor) IsInDelayedHost() bool {
	delayedhosts := strings.Split(server.GetClusterConfig().HostsDelayed, ",")
	for _, url := range delayedhosts {
		if server.URL == url || server.Name == url {
			return true
		}
	}
	return false
}

func (server *ServerMonitor) IsMysqlDumpUValidOption(option string) bool {
	if strings.Contains(strings.ToLower(option), "system") && strings.Contains(strings.ToLower(option), "all") {
		if server.IsMySQL() {
			return false
		}
		if server.IsMariaDB() {
			if server.DBVersion.Major == 10 && server.DBVersion.Minor == 2 && server.DBVersion.Release >= 36 {
				return true
			}
			if server.DBVersion.Major == 10 && server.DBVersion.Minor == 3 && server.DBVersion.Release >= 27 {
				return true
			}
			if server.DBVersion.Major == 10 && server.DBVersion.Minor == 4 && server.DBVersion.Release >= 17 {
				return true
			}
			if server.DBVersion.Major == 10 && server.DBVersion.Minor == 5 && server.DBVersion.Release >= 8 {
				return true
			}
			if server.DBVersion.Major > 10 || (server.DBVersion.Major == 10 && server.DBVersion.Minor > 5) {
				return true
			}
		}
		return false
	}
	return true
	//BackupMysqldumpOptions
}

func (server *ServerMonitor) IsSlaveOfReplicationSource(name string) bool {
	cluster := server.ClusterGroup
	if server.Replications != nil {

		for _, ss := range server.NativeReplications().Rows() {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "IsSlaveOfReplicationSource check %s drop unlinked server %s ", ss.ConnectionName.String, name)
			if ss.ConnectionName.String == name {
				return true
			}
		}
	}
	return false
}

func (server *ServerMonitor) hasCookie(key string) bool {
	if server == nil {
		return false
	}
	if _, err := os.Stat(server.Datadir + "/@" + key); os.IsNotExist(err) {
		return false
	}
	return true
}

func (server *ServerMonitor) HasWaitStartCookie() bool {
	return server.hasCookie("cookie_waitstart")
}

func (server *ServerMonitor) HasWaitBackupCookie() bool {
	return server.hasCookie("cookie_waitbackup")
}

func (server *ServerMonitor) HasWaitLogicalBackupCookie() bool {
	return server.hasCookie("cookie_waitlogicalbackup")
}

func (server *ServerMonitor) HasWaitXtrabackupCookie() bool {
	return server.hasCookie("cookie_waitxtrabackup")
}

func (server *ServerMonitor) HasWaitMariabackupCookie() bool {
	return server.hasCookie("cookie_waitmariabackup")
}

func (server *ServerMonitor) HasWaitResticReseedCookie() bool {
	return server.hasCookie("cookie_waitresticreseed")
}

func (server *ServerMonitor) HasWaitStopCookie() bool {
	return server.hasCookie("cookie_waitstop")
}

func (server *ServerMonitor) HasWaitRestartCookie() bool {
	return server.hasCookie("cookie_waitrestart")
}

func (server *ServerMonitor) HasWaitOptimizeCookie() bool {
	return server.hasCookie("cookie_waitoptimize")
}

func (server *ServerMonitor) HasWaitMariadbUpgradeCookie() bool {
	return server.hasCookie("cookie_waitmariadbupgrade")
}

func (server *ServerMonitor) HasWaitReseedXtrabackupCookie() bool {
	return server.hasCookie("cookie_waitreseedxtrabackup")
}

func (server *ServerMonitor) HasWaitReseedMariabackupCookie() bool {
	return server.hasCookie("cookie_waitreseedmariabackup")
}

func (server *ServerMonitor) HasWaitFlashbackXtrabackupCookie() bool {
	return server.hasCookie("cookie_waitflashbackxtrabackup")
}

func (server *ServerMonitor) HasWaitFlashbackMariabackupCookie() bool {
	return server.hasCookie("cookie_waitflashbackmariabackup")
}

func (server *ServerMonitor) HasRestartCookie() bool {
	return server.hasCookie("cookie_restart")
}

func (server *ServerMonitor) HasRestartContainerCookie() bool {
	return server.hasCookie("cookie_restart_container")
}

func (server *ServerMonitor) HasProvisionCookie() bool {
	return server.hasCookie("cookie_prov")
}

func (server *ServerMonitor) HasReprovCookie() bool {
	return server.hasCookie("cookie_reprov")
}

func (server *ServerMonitor) HasWaitDBACredCookie() bool {
	return server.hasCookie("cookie_waitdbacred")
}

func (server *ServerMonitor) HasWaitSponsorCredCookie() bool {
	return server.hasCookie("cookie_waitsponsorcred")
}

func (server *ServerMonitor) HasUnprovisionCookie() bool {
	return server.hasCookie("cookie_unprov")
}

func (server *ServerMonitor) HasBackupLogicalCookie() bool {
	return server.hasCookie("cookie_logicalbackup") || server.HasBackupMysqldumpCookie() || server.HasBackupMydumperCookie() || server.HasBackupDumplingCookie()
}

func (server *ServerMonitor) HasConfigCookie() bool {
	return server.hasCookie("cookie_config")
}

func (server *ServerMonitor) HasConfigPathCookie() bool {
	return server.hasCookie("cookie_configpath")
}

func (server *ServerMonitor) HasConfigRefreshCookie() bool {
	return server.hasCookie("cookie_configrefresh")
}

func (server *ServerMonitor) HasNoConfigFetchCookie() bool {
	return server.hasCookie("cookie_noconfigfetch")
}

func (server *ServerMonitor) HasProvisionDBUsersCookie() bool {
	return server.hasCookie("cookie_provision_db_users")
}

func (server *ServerMonitor) HasWaitRunJobSSHCookie() bool {
	return server.hasCookie("cookie_waitrunjobssh")
}

func (server *ServerMonitor) HasBackupTypeCookie(backtype string) bool {
	switch backtype {
	case config.ConstBackupLogicalTypeMysqldump:
		return server.HasBackupMysqldumpCookie()
	case config.ConstBackupLogicalTypeMydumper:
		return server.HasBackupMydumperCookie()
	case config.ConstBackupLogicalTypeDumpling:
		return server.HasBackupDumplingCookie()
	case config.ConstBackupPhysicalTypeXtrabackup:
		return server.HasBackupXtrabackupCookie()
	case config.ConstBackupPhysicalTypeMariaBackup:
		return server.HasBackupMariabackupCookie()
	case "script":
		return server.HasBackupScriptCookie()
	}

	return false
}

func (server *ServerMonitor) HasBackupScriptCookie() bool {
	return server.hasCookie("cookie_backup_script")
}

func (server *ServerMonitor) HasBackupMysqldumpCookie() bool {
	return server.hasCookie("cookie_backup_mysqldump")
}

func (server *ServerMonitor) HasBackupMydumperCookie() bool {
	return server.hasCookie("cookie_backup_mydumper")
}

func (server *ServerMonitor) HasBackupDumplingCookie() bool {
	return server.hasCookie("cookie_backup_dumpling")
}

func (server *ServerMonitor) HasBackupPhysicalCookie() bool {
	return server.hasCookie("cookie_physicalbackup") || server.HasBackupXtrabackupCookie() || server.HasBackupMariabackupCookie()
}

func (server *ServerMonitor) HasBackupXtrabackupCookie() bool {
	return server.hasCookie("cookie_backup_xtrabackup")
}

func (server *ServerMonitor) HasBackupMariabackupCookie() bool {
	return server.hasCookie("cookie_backup_mariabackup")
}

func (server *ServerMonitor) HasReadOnly() bool {
	if server.IsPostgreSQLHost() {
		// a standby in recovery, or a server whose transactions default to read-only
		// (the PostgreSQL read_only, set by SetReadOnly and the switchover)
		return server.Variables.Get("IN_HOT_STANDBY") == "ON" || server.Variables.Get("DEFAULT_TRANSACTION_READ_ONLY") == "ON"
	}
	return server.Variables.Get("READ_ONLY") == "ON"
}

func (server *ServerMonitor) HasGtidStrictMode() bool {
	return server.Variables.Get("GTID_STRICT_MODE") == "ON"
}

func (server *ServerMonitor) HasBinlog() bool {
	return server.Variables.Get("LOG_BIN") == "ON"
}

func (server *ServerMonitor) HasBinlogCompress() bool {
	return server.Variables.Get("LOG_BIN_COMPRESS") == "ON"
}

func (server *ServerMonitor) HasBinlogSlaveUpdates() bool {
	return server.Variables.Get("LOG_SLAVE_UPDATES") == "ON"
}

func (server *ServerMonitor) HasBinlogRow() bool {
	return server.Variables.Get("BINLOG_FORMAT") == "ROW"
}

func (server *ServerMonitor) HasBinlogStatement() bool {
	return server.Variables.Get("BINLOG_FORMAT") == "STATEMENT"
}

func (server *ServerMonitor) HasBinlogMixed() bool {
	return server.Variables.Get("BINLOG_FORMAT") == "MIXED"
}

func (server *ServerMonitor) HasBinlogRowAnnotate() bool {
	return server.Variables.Get("BINLOG_ANNOTATE_ROW_EVENTS") == "ON"
}

func (server *ServerMonitor) HasSlaveIndempotent() bool {
	return server.Variables.Get("SLAVE_EXEC_MODE") == "IDEMPOTENT"
}

func (server *ServerMonitor) HasSlaveParallelOptimistic() bool {
	return server.Variables.Get("SLAVE_PARALLEL_MODE") == "OPTIMISTIC"
}

func (server *ServerMonitor) HasSSL() bool {
	if server.DBVersion.IsMySQLOrPerconaGreater84() {
		return server.Variables.Get("SSL_CA") != "" && server.Variables.Get("SSL_CERT") != "" && server.Variables.Get("SSL_KEY") != ""
	}
	return server.Variables.Get("HAVE_SSL") == "YES"
}

func (server *ServerMonitor) HasSlaveParallelConservative() bool {
	return server.Variables.Get("SLAVE_PARALLEL_MODE") == "CONSERVATIVE"
}

func (server *ServerMonitor) HasSlaveParallelSerialized() bool {
	return server.Variables.Get("SLAVE_PARALLEL_MODE") == "NONE"
}

func (server *ServerMonitor) HasSlaveParallelAggressive() bool {
	return server.Variables.Get("SLAVE_PARALLEL_MODE") == "AGGRESSIVE"
}

func (server *ServerMonitor) HasSlaveParallelMinimal() bool {
	return server.Variables.Get("SLAVE_PARALLEL_MODE") == "MINIMAL"
}

func (server *ServerMonitor) HasBinlogSlowSlaveQueries() bool {
	return server.Variables.Get("LOG_SLOW_SLAVE_STATEMENTS") == "ON"
}

func (server *ServerMonitor) HasInnoDBRedoLogDurable() bool {
	return server.Variables.Get("INNODB_FLUSH_LOG_AT_TRX_COMMIT") == "1"
}

func (server *ServerMonitor) HasBinlogDurable() bool {
	return server.Variables.Get("SYNC_BINLOG") == "1"
}

func (server *ServerMonitor) HasInnoDBChecksum() bool {
	return server.Variables.Get("INNODB_CHECKSUM") != "NONE"
}

func (server *ServerMonitor) HasWsrep() bool {
	return server.Variables.Get("WSREP_ON") == "ON"
}

func (server *ServerMonitor) HasEventScheduler() bool {
	return server.Variables.Get("EVENT_SCHEDULER") == "ON"
}

func (server *ServerMonitor) HasLogSlowQuery() bool {
	return server.Variables.Get("SLOW_QUERY_LOG") == "ON"
}

func (server *ServerMonitor) HasLogPFS() bool {
	return server.Variables.Get("PERFORMANCE_SCHEMA") == "ON"
}

func (server *ServerMonitor) HasLogMutex() bool {
	if !server.HasLogPFS() {
		return false
	}
	if !server.IsMariaDB() && !server.DBVersion.IsMySQLOrPercona() {
		return false
	}
	//if !server.GetCluster().Conf.MonitorPFSInstruments{
	//	 return false
	// }
	if !server.GetCluster().Conf.MonitorPFSMutex {
		return false
	}
	return true
}

func (server *ServerMonitor) HasLogLatch() bool {
	if !server.HasLogPFS() {
		return false
	}
	if !server.IsMariaDB() && !server.DBVersion.IsMySQLOrPercona() {
		return false
	}
	// if !server.GetCluster().Conf.MonitorPFSInstruments{
	//	 return false
	// }
	if !server.GetCluster().Conf.MonitorPFSLatch {
		return false
	}
	if server.IsMariaDB() && server.DBVersion.GreaterEqual("10.5") {
		return true
	}
	return false
}

func (server *ServerMonitor) HasLogPFSMemory() bool {
	if server.GetCluster().Conf.MonitorPFSMemory && server.HasLogPFS() {
		return true
	}
	return false
}

func (server *ServerMonitor) HasLogsInSystemTables() bool {
	return server.Variables.Get("LOG_OUTPUT") == "TABLE"
}

func (server *ServerMonitor) HasLogPFSSlowQuery() bool {
	ConsumerVariables, logs, err := dbhelper.GetPFSVariablesConsumer(server.Conn)
	server.ClusterGroup.LogSQL(logs, err, server.URL, "Monitor", config.LvlDbg, "Could not get PFS consumer %s %s", server.URL, err)
	return ConsumerVariables["SLOW_QUERY_PFS"] == "ON"
}

func (server *ServerMonitor) HasLogGeneral() bool {
	return server.Variables.Get("GENERAL_LOG") == "ON"
}

func (server *ServerMonitor) HasUserStats() bool {
	return server.Variables.Get("USERSTAT") == "ON"
}

func (server *ServerMonitor) HasMySQLGTID() bool {

	if !server.DBVersion.IsMySQL() && !server.DBVersion.IsPercona() {
		return false
	}
	if server.GetClusterConfig().ForceSlaveNoGtid {
		return false
	}

	if server.Variables.Get("ENFORCE_GTID_CONSISTENCY") == "ON" {
		return true
	}

	if server.Variables.Get("GTID_MODE") == "ON" {
		return true
	}

	return false
}

func (server *ServerMonitor) HasMariaDBGTID() bool {

	if !(server.DBVersion.IsMariaDB()) {
		return false
	}
	if server.DBVersion.Major < 10 {
		return false
	}
	if server.GetClusterConfig().ForceSlaveNoGtid {
		return false
	}

	return true
}

func (server *ServerMonitor) HasInstallPlugin(name string) bool {
	val, ok := server.Plugins.CheckAndGet(name)
	if !ok {
		return false
	}
	if val.Status == "ACTIVE" {
		return true
	}
	return false
}

// check if node see same master as the passed list
func (server *ServerMonitor) HasSiblings(sib []*ServerMonitor) bool {
	for _, sl := range sib {
		sssib, err := sl.GetSlaveStatus(sl.ReplicationSourceName)
		if err != nil {
			return false
		}
		ssserver, err := server.GetSlaveStatus(server.ReplicationSourceName)
		if err != nil {
			return false
		}
		if sssib.MasterServerID != ssserver.MasterServerID {
			return false
		}
	}
	return true
}

func (server *ServerMonitor) HasReplicationSQLThreadRunning() bool {
	ss, err := server.GetSlaveStatus(server.ReplicationSourceName)
	if err != nil {
		return false
	}
	return ss.SlaveSQLRunning.String == "yes"
}

func (server *ServerMonitor) HasReplicationIOThreadRunning() bool {
	ss, err := server.GetSlaveStatus(server.ReplicationSourceName)
	if err != nil {
		return false
	}
	return ss.SlaveIORunning.String == "yes"
}

func (sl serverList) HasAllSlavesRunning() bool {
	if len(sl) == 0 {
		return false
	}
	for _, s := range sl {
		ss, sserr := s.GetSlaveStatus(s.ReplicationSourceName)
		if sserr != nil {
			return false
		}
		if ss.SlaveSQLRunning.String != "Yes" || ss.SlaveIORunning.String != "Yes" {
			return false
		}
	}
	return true
}

/* Check Consistency parameters on server */
func (server *ServerMonitor) IsAcid() bool {
	if server.DBVersion.IsPostgreSQL() {
		if server.Variables.Get("FSYNC") == "ON" && server.Variables.Get("SYNCHRONOUS_COMMIT") == "ON" {
			return true
		}
	} else {
		syncBin := server.Variables.Get("SYNC_BINLOG")
		logFlush := server.Variables.Get("INNODB_FLUSH_LOG_AT_TRX_COMMIT")
		if syncBin == "1" && logFlush == "1" {
			return true
		}
	}

	return false
}

func (server *ServerMonitor) HasSlaves(sib []*ServerMonitor) bool {
	for _, sl := range sib {
		sssib, err := sl.GetSlaveStatus(sl.ReplicationSourceName)
		if err == nil {
			if server.ServerID == sssib.MasterServerID && sl.ServerID != server.ServerID {
				return true
			}
		}
	}
	return false
}

func (server *ServerMonitor) HasCycling() bool {
	currentSlave := server
	searchServerID := server.ServerID

	for range server.ClusterGroup.Servers {
		currentMaster, _ := server.ClusterGroup.GetMasterFromReplication(currentSlave)
		if currentMaster != nil {
			//	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral,"INFO", "Cycling my current master id :%d me id:%d", currentMaster.ServerID, currentSlave.ServerID)
			if currentMaster.ServerID == searchServerID {
				return true
			} else {
				currentSlave = currentMaster
			}
		} else {
			return false
		}
	}
	return false
}

func (server *ServerMonitor) HasHighNumberSlowQueries() bool {
	if server.Variables.Get("LONG_QUERY_TIME") == "0" || server.Variables.Get("LONG_QUERY_TIME") == "0.000010" {
		return false
	}
	slowquerynow, _ := strconv.ParseInt(server.Status.Get("SLOW_QUERIES"), 10, 64)
	slowquerybefore, _ := strconv.ParseInt(server.PrevStatus.Get("SLOW_QUERIES"), 10, 64)
	if server.MonitorTime-server.PrevMonitorTime > 0 {
		qpssecond := (slowquerynow - slowquerybefore) / (server.MonitorTime - server.PrevMonitorTime)
		if qpssecond > 20 {
			return true
		}
	}
	return false

}

// serverVersionPlaceholder is the version a ServerMonitor is created with, until the
// server answers: parsed as MySQL 0.0.0.
const serverVersionPlaceholder = "Unknowed-0.0.0"

// neverAnswered tells whether the server has not answered in this process: its version is
// still the placeholder (flavor set, 0.0.0). A failed version read leaves an empty
// version (no flavor), which is not taken for it (#2226).
func (server *ServerMonitor) neverAnswered() bool {
	v := server.DBVersion
	return v == nil || (v.Flavor != "" && v.Major == 0 && v.Minor == 0 && v.Release == 0)
}

// IsDown() returns true is the server is Failed or Suspect or or auth error
func (server *ServerMonitor) IsDown() bool {
	if server.State == stateFailed || server.State == stateSuspect || server.State == stateErrorAuth {
		return true
	}
	return false

}

func (server *ServerMonitor) IsRunning() bool {
	return !server.IsDown()
}

// The verdict of a server's last check (lastCheck), for the topology discovery (#2508, #2538).
const (
	// serverCheckNone: no check reached a verdict yet. The first check of a new monitor only opens
	// its connection pool and reads nothing (Ping): a start or a reload reads the servers at its
	// second pass.
	serverCheckNone int32 = iota
	// serverCheckRead: the last check connected to the server and read it (Refresh succeeded), nothing
	// more: not a statement on the server's role or state
	serverCheckRead
	// serverCheckFailed: the last check could not connect to the server
	serverCheckFailed
	// serverCheckUnread: the last check connected to the server but could not read it (Refresh failed)
	serverCheckUnread
)

// answeredLastCheck: the server's last check connected to it and read it (Ping, Refresh), and no check
// of it is still running: its replication, read_only and GTID position are this pass's. The state says
// less while no master is known: a standalone server stays Suspect after a start.
func (server *ServerMonitor) answeredLastCheck() bool {
	return server.lastCheck.Load() == serverCheckRead && server.monitorPhase.Load() == serverPhaseIdle
}

// connectedNotRead is the verdict of a check that connected to the server and returned before reading it (the pool
// just assigned, a failover running): a Failed verdict no longer holds and becomes Unread, so that the election and the
// fresh-node check do not skip a server that answers (#2615); any other verdict stays, as before.
func (server *ServerMonitor) connectedNotRead() int32 {
	if server.lastCheck.Load() == serverCheckFailed {
		return serverCheckUnread
	}
	return serverCheckNone
}

// failedLastCheck: the server's last check could not connect to it (a server never checked yet has no verdict, and
// one connected but not read is unread: neither failed).
func (server *ServerMonitor) failedLastCheck() bool {
	return server.lastCheck.Load() == serverCheckFailed
}

func (server *ServerMonitor) IsConnected() bool {
	cluster := server.ClusterGroup
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Waiting state running state is %s with topology %s", server.State, server.GetCluster().GetTopology())

	if server.State == stateFailed /*&& misc.Contains(cluster.ignoreList, s.URL) == false*/ {
		return false
	}
	if server.State == stateSuspect && server.GetCluster().GetTopology() != config.TopoUnknown {
		//supect is used to reload config and avoid backend state change to failed that would disable servers in proxies and cause glinch in cluster traffic
		// at the same time to enbale bootstrap replication we need to know when server are up
		return false
	}
	if server.Conn == nil {
		return false
	}
	return true
}

// IsFailed() returns true is the server is Failed or auth error
func (server *ServerMonitor) IsFailed() bool {
	if server.State == stateFailed || server.State == stateErrorAuth {
		return true
	}
	return false
}

func (server *ServerMonitor) IsSuspect() bool {
	if server.State == stateSuspect {
		return true
	}
	return false
}

// IsInStateFailed() returns true is the server state is failed
func (server *ServerMonitor) IsInStateFailed() bool {
	if server.State == stateFailed {
		return true
	}
	return false
}

func (server *ServerMonitor) IsReplicationBroken() bool {
	if !server.IsSQLThreadRunning() || !server.IsIOThreadRunning() {
		return true
	}
	return false
}

func (server *ServerMonitor) HasGTIDReplication() bool {
	if server.GetClusterConfig().ForceSlaveNoGtid {
		return false
	}
	if server.DBVersion.IsMySQLOrPercona() && !server.HaveMySQLGTID {
		return false
	} else if server.DBVersion.IsMariaDB() && server.DBVersion.Major == 5 {
		return false
	}
	return true
}

func (server *ServerMonitor) HasReplicationIssue() bool {
	ret := server.CheckReplication()
	// an IO thread retrying with no error yet (a reconnect) keeps the replica, as when it
	// read Running OK before #2218; retrying with an error (it never connects) is an issue
	if ret == "Running OK" || ret == "NOT OK, IO Connecting" ||
		((strings.HasPrefix(ret, "NOT OK, IO Connecting") || !server.IsIOThreadRunning()) && server.ClusterGroup.GetMaster() == nil) {
		return false
	}
	return true
}

// IsValidMasterCheck is the shared condition behind every "is this
// server a valid master" external-check endpoint
// (handlerMuxServersIsMasterStatus, handlerMuxServersPortIsMasterStatus,
// server/api_database.go) -- moved here, rather than left as a free
// function in the server package, since it's purely a function of this
// server's own state, the same home IsDown/IsMaster/HasReplicationIssue
// already have. Deliberately does NOT check cluster.IsActive() or
// cluster.IsInFailover(): both are monitor/cluster-level concerns (is this
// repman instance the active one for this cluster, is the cluster mid
// failover right now), not per-server ones -- callers gate on them
// separately alongside this.
func (server *ServerMonitor) IsValidMasterCheck() bool {
	return server.IsMaster() && !server.IsDown() && !server.IsMaintenance && !server.IsReadOnly()
}

// IsValidSlaveCheck is the shared condition behind the legacy "is this
// server a valid slave" external-check endpoints
// (handlerMuxServersIsSlaveStatus, handlerMuxServersPortIsSlaveStatus).
// Deliberately unchanged/bug-for-bug identical to its pre-existing behavior
// (only PRXServersReadOnMaster is consulted, never
// PRXServersReadOnMasterNoSlave -- see bug #6, HAPROXY_LIVE_K8S_TEST_REPORT.md):
// both routes are polled continuously by every already-deployed
// haproxy-mode=externalcheck cluster's checkslave script, so this is not the
// place for a behavior change. IsValidReaderCheck below is the fixed
// version, reached only via the new reader-status route. Deliberately does
// NOT check cluster.IsActive() -- see IsValidMasterCheck's doc comment.
func (server *ServerMonitor) IsValidSlaveCheck() bool {
	return !server.IsDown() && !server.IsMaintenance &&
		((server.IsSlave && !server.HasReplicationIssue()) ||
			(server.IsMaster() && server.ClusterGroup.Conf.PRXServersReadOnMaster))
}

// IsValidReaderCheck is bug #6's fix: the same shape as
// IsValidSlaveCheck, but the master branch goes through
// cluster.ShouldServeReadsFromMaster() (PRXServersReadOnMaster OR the
// PRXServersReadOnMasterNoSlave fallback) instead of PRXServersReadOnMaster
// alone. Reached only via handlerMuxServersPortIsReaderStatus's new route,
// never via slave-status/is-slave -- see that handler's doc comment for why
// this couldn't just be a change to IsValidSlaveCheck. Deliberately does NOT
// check cluster.IsActive() -- see IsValidMasterCheck's doc comment.
func (server *ServerMonitor) IsValidReaderCheck() bool {
	return !server.IsDown() && !server.IsMaintenance &&
		((server.IsSlave && !server.HasReplicationIssue()) ||
			(server.IsMaster() && server.ClusterGroup.ShouldServeReadsFromMaster()))
}

func (server *ServerMonitor) IsIgnored() bool {
	return server.Ignored
}

func (server *ServerMonitor) IsIgnoredReadonly() bool {
	return server.IgnoredRO
}

func (server *ServerMonitor) IsReadOnly() bool {
	return server.HaveReadOnly
}

func (server *ServerMonitor) IsReadWrite() bool {
	if server.IsFailed() || server.IsSuspect() {
		return false
	}
	return !server.HaveReadOnly
}

func (server *ServerMonitor) IsIOThreadRunning() bool {
	ss, sserr := server.GetSlaveStatus(server.ReplicationSourceName)
	if sserr != nil {
		return false
	}
	if ss.SlaveIORunning.String == "Yes" {
		return true
	}
	return false
}

func (server *ServerMonitor) IsSQLThreadRunning() bool {
	ss, sserr := server.GetSlaveStatus(server.ReplicationSourceName)
	if sserr != nil {
		return false
	}
	if ss.SlaveSQLRunning.String == "Yes" {
		return true
	}
	return false
}

func (server *ServerMonitor) IsPrefered() bool {
	return server.Prefered
}

func (server *ServerMonitor) IsMaster() bool {
	master := server.ClusterGroup.GetMaster()
	if master == nil {
		return false
	}
	if master.Id == server.Id {
		return true
	}
	return false
}

// IsPostgreSQLHost tells which driver opens this server, before any connection exists (the
// version is only known once connected). PostgreSQL when the cluster declares a PostgreSQL
// replication topology, or when the server's own host entry names a database
// (host:port/database): the second lets one PostgreSQL instance be monitored
// active-passive with no replication topology to declare. Once connected, the version
// read from the server says it too.
func (server *ServerMonitor) IsPostgreSQLHost() bool {
	if server.postgresDeclared || (server.DBVersion != nil && server.DBVersion.IsPostgreSQL()) {
		return true
	}
	if server.ClusterGroup == nil || server.ClusterGroup.Conf == nil {
		return false
	}
	return server.ClusterGroup.Conf.MasterSlavePgStream || server.ClusterGroup.Conf.MasterSlavePgLogical
}

func (server *ServerMonitor) IsMySQL() bool {
	return server.DBVersion.IsMySQL()
}

func (server *ServerMonitor) IsMariaDB() bool {
	if server.DBVersion == nil {
		return true
	}
	return server.DBVersion.IsMariaDB()
}

func (server *ServerMonitor) HasSuperReadOnlyCapability() bool {
	return server.DBVersion.IsMySQLOrPerconaGreater57()
}

func (server *ServerMonitor) IsLeader() bool {

	if server.State == stateMaster {
		return true
	}
	// vmaster for wsrep
	if server.ClusterGroup.vmaster != nil {
		if server.State == stateWsrep && server.ClusterGroup.vmaster == server {
			return true
		}
	}
	return false
}

func (server *ServerMonitor) IsSlaveOrSync() bool {

	if server.State == stateWsrep {
		if server.IsLeader() {
			return false
		}
		return true
	}
	// vmaster for wsrep
	if server.IsSlave {
		return true
	}
	return false
}

func (server *ServerMonitor) IsPurgingBinlog() bool {
	return server.InPurgingBinaryLog
}

func (server *ServerMonitor) HasErrantTransactions() bool {
	if server.ClusterGroup.StateMachine.IsInState("WARN0091@" + server.URL) {
		return true
	}
	return false
}

/* Check agains listed blocker MDEV issues */
func (server *ServerMonitor) HasBlockerIssue() bool {
	if server.ClusterGroup.StateMachine.IsInStateList("MDEV20821@" + server.URL) {
		return true
	}
	return false
}

/* Will be used if we already listed critical MDEV issues */
func (server *ServerMonitor) HasCriticalIssue() bool {
	/* Will be used if we already listed critical MDEV issues */
	// if server.ClusterGroup.StateMachine.IsInStateList("MDEV20821@" + server.URL) {
	// 	return true
	// }
	return false
}

/* Check agains listed major MDEV issues */
func (server *ServerMonitor) HasMajorIssue() bool {
	if server.ClusterGroup.StateMachine.IsInStateList("MDEV19577@" + server.URL) {
		return true
	}
	return false
}

/* Check agains listed MDEV issues, lower severity will include higher severity */
func (server *ServerMonitor) HasMdevIssue() bool {
	switch server.ClusterGroup.Conf.FailoverMdevLevel {
	case "blocker":
		return server.HasBlockerIssue()
	case "critical":
		return server.HasBlockerIssue() || server.HasCriticalIssue()
	case "major":
		return server.HasBlockerIssue() || server.HasCriticalIssue() || server.HasMajorIssue()
	default:
		return server.HasBlockerIssue()
	}
}

/* Check agains listed MDEV issues, lower severity will include higher severity */
func (server *ServerMonitor) HasReseedingState(tool string) bool {
	server.reseedMutex.Lock()
	current := server.IsReseeding
	server.reseedMutex.Unlock()
	return current == tool
}

/* Check agains listed MDEV issues, lower severity will include higher severity */
func (server *ServerMonitor) HasAnyReseedingState() bool {
	server.reseedMutex.Lock()
	current := server.IsReseeding
	server.reseedMutex.Unlock()
	return current != ""
}

func (server *ServerMonitor) GetReseedingState() (bool, string) {
	server.reseedMutex.Lock()
	current := server.IsReseeding
	server.reseedMutex.Unlock()
	if current == "" {
		return false, ""
	}
	return true, current
}

func (server *ServerMonitor) IsSlaveError() bool {
	return server.State == stateSlaveErr
}

func (server *ServerMonitor) IsSlaveLate() bool {
	return server.State == stateSlaveLate
}

func (server *ServerMonitor) IsStandAlone() bool {
	return server.State == stateUnconn
}

func (server *ServerMonitor) HasWaitAuditlogCookie() bool {
	return server.hasCookie("cookie_wait_auditlog")
}

func (server *ServerMonitor) HasWaitErrorlogCookie() bool {
	return server.hasCookie("cookie_wait_errorlog")
}

func (server *ServerMonitor) HasWaitSqlErrorlogCookie() bool {
	return server.hasCookie("cookie_wait_sql_errorlog")
}

func (server *ServerMonitor) HasWaitSlowqueryCookie() bool {
	return server.hasCookie("cookie_wait_slowquery")
}

func (server *ServerMonitor) HasWaitJobsCheckCookie() bool {
	return server.hasCookie("cookie_wait_jobs_check")
}

func (server *ServerMonitor) HasWaitJobsUpgradeCookie() bool {
	return server.hasCookie("cookie_wait_jobs_upgrade")
}

func (server *ServerMonitor) HasWaitDummyConfigSendCookie() bool {
	return server.hasCookie("cookie_wait_dummy_send")
}

func (server *ServerMonitor) GetWaitDummyConfigSendCookieModTime() (time.Time, error) {
	cookiePath := server.Datadir + "/@cookie_wait_dummy_send"

	fileInfo, err := os.Stat(cookiePath)
	if err != nil {
		return time.Time{}, err
	}

	return fileInfo.ModTime(), nil
}

func (server *ServerMonitor) GetWaitDummyConfigSendAddress() (string, string, error) {
	cookiePath := server.Datadir + "/@cookie_wait_dummy_send"

	content, err := os.ReadFile(cookiePath)
	if err != nil {
		return "", "", err
	}

	// Parse host:port
	parts := strings.Split(string(content), ":")
	if len(parts) != 2 {
		return "", "", fmt.Errorf("invalid cookie content: %s", string(content))
	}

	return parts[0], parts[1], nil
}

func (server *ServerMonitor) HasRollingJobsUpgradeCookie() bool {
	return server.hasCookie("cookie_rolling_jobs_upgrade")
}

// AccountsIgnoredBySkipNameResolve lists the accounts ('user'@'host') the server ignores
// because skip_name_resolve is on and their host is a DNS name: they stay in the
// privilege tables, the server does not know them (#2046).
func (server *ServerMonitor) AccountsIgnoredBySkipNameResolve() []string {
	if server.Variables == nil || server.Users == nil {
		return nil
	}
	if v := strings.ToUpper(server.Variables.Get("SKIP_NAME_RESOLVE")); v != "ON" && v != "1" {
		return nil
	}
	var out []string
	for _, u := range server.Users.ToNewMap() {
		if u != nil && hostmatch.IsDNSHost(u.Host) {
			out = append(out, fmt.Sprintf("'%s'@'%s'", u.User, u.Host))
		}
	}
	sort.Strings(out)
	return out
}
