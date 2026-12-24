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
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/signal18/replication-manager/cluster/configurator"

	"github.com/go-sql-driver/mysql"
	"github.com/jmoiron/sqlx"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/backupmgr"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/misc"
	"github.com/signal18/replication-manager/utils/state"
)

func (server *ServerMonitor) SetPlacement(k int, ProvAgents string, SlapOSDBPartitions string, SchedulerReceiverPorts string) {
	slapospartitions := strings.Split(SlapOSDBPartitions, ",")
	sstports := strings.Split(SchedulerReceiverPorts, ",")
	agents := strings.Split(ProvAgents, ",")
	if k < len(slapospartitions) {
		server.SlapOSDatadir = slapospartitions[k]
	}
	if ProvAgents != "" {
		server.Agent = agents[k%len(agents)]
	}
	server.SSTPort = sstports[k%len(sstports)]

	// Only probe the working agent for already-provisioned services to avoid
	// network calls (and spurious warnings) during initial placement.
	if server.HasProvisionCookie() {
		if err := server.GetWorkingOrchestratorNode(); err != nil {
			cluster := server.GetCluster()
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn, "Can not resolve working orchestrator node for %s: %s", server.URL, err)
		}
	}
}

func (server *ServerMonitor) SetSourceClusterName(name string) {
	server.SourceClusterName = name
}

func (server *ServerMonitor) SetIgnored(ignored bool) {
	server.Ignored = ignored
}

func (server *ServerMonitor) SetIgnoredReadonly(ignored bool) {
	server.IgnoredRO = ignored
}

func (server *ServerMonitor) SetEventScheduler(value bool) (string, error) {
	logs, err := dbhelper.SetEventScheduler(server.Conn, value, server.DBVersion)
	return logs, err
}

func (server *ServerMonitor) SetState(state string) {
	cluster := server.ClusterGroup
	if server.PrevState != state {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Server %s state transition from %s changed to: %s", server.URL, server.PrevState, state)
		_, file, no, ok := runtime.Caller(1)
		if ok {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTopology, config.LvlInfo, "Set state called from %s#%d\n", file, no)
		}
		cluster.BashScriptDbServersChangeState(server, state, server.PrevState)
	}
	server.State = state
}

func (server *ServerMonitor) SetPrevState(state string) {
	cluster := server.ClusterGroup
	if state == "" {
		return
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Server %s previous state set to: %s", server.URL, state)
	server.PrevState = state
}

func (server *ServerMonitor) SetFailed() {
	server.SetState(stateFailed)
	// Release the persistent binlog streamer so the TCP connection is freed promptly.
	server.CloseBinlogEventSyncer()
}

func (server *ServerMonitor) SetMaster() {
	cluster := server.ClusterGroup
	if server.State != stateMaster {
		// A real promotion (not the per-tick re-assert): anchor the rejoin guards.
		cluster.MasterChangeTs = time.Now().Unix()
	}
	server.SetState(stateMaster)
	//cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral,LvlInfo, "Server %s state transition from %s changed to: %s in SetMaster", server.URL, server.PrevState, stateMaster)
	_, file, no, ok := runtime.Caller(1)
	if ok {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTopology, config.LvlInfo, "SetMaster called from %s#%d\n", file, no)
	}
	for _, s := range cluster.Servers {
		s.HaveNoMasterOnStart = false
	}
}

func (server *ServerMonitor) SetPrefered(pref bool) {
	server.Prefered = pref
}

func (server *ServerMonitor) SetPreferedBackup(pref bool) {
	server.PreferedBackup = pref
}

func (server *ServerMonitor) SetSemiSyncReplica() (string, error) {
	logs := ""
	if !server.IsSemiSyncReplica() {
		logs, err := dbhelper.SetSemiSyncSlave(server.Conn, server.DBVersion)
		if err != nil {
			return logs, err
		}
	}
	return logs, nil
}

func (server *ServerMonitor) SetSemiSyncLeader() (string, error) {
	logs := ""
	if !server.IsSemiSyncMaster() {
		logs, err := dbhelper.SetSemiSyncMaster(server.Conn, server.DBVersion)
		if err != nil {
			return logs, err
		}
	}
	return logs, nil
}

// errNoServerConn is returned by the read-only switches of a server without a connection (an
// unconnected or failed server): the caller logs it, the monitor never dereferences a nil pool.
var errNoServerConn = errors.New("no connection to the server")

func (server *ServerMonitor) SetReadOnly() (string, error) {
	return server.SetReadOnlyContext(context.Background())
}

// SetReadOnlyContext is SetReadOnly bounded by ctx: the monitoring tick's callers pass the connect timeout, so that a
// server cut off by a network partition does not hold the tick for the pool's read timeout.
func (server *ServerMonitor) SetReadOnlyContext(ctx context.Context) (string, error) {
	cluster := server.ClusterGroup
	logs := ""
	if server.Conn == nil {
		return logs, errNoServerConn
	}
	if server.IsPostgreSQLHost() {
		// PostgreSQL's read_only is default_transaction_read_only, set live for every
		// session (a standby in recovery is read-only by nature and needs nothing)
		if server.IsReadOnly() {
			return logs, nil
		}
		logs, err := dbhelper.PostgresSetDefaultReadOnlyContext(ctx, server.Conn, true)
		if err == nil {
			server.HaveReadOnly = true
		}
		return logs, err
	}
	if !server.IsReadOnly() {
		logs, err := dbhelper.SetReadOnlyContext(ctx, server.Conn, true)
		if err != nil {
			return logs, err
		}
	}
	if server.HasSuperReadOnlyCapability() && cluster.Conf.SuperReadOnly {
		logs, err := dbhelper.SetSuperReadOnlyContext(ctx, server.Conn, true)
		if err != nil {
			return logs, err
		}
	}
	return logs, nil
}

// FreezeWithReadLock takes a global read lock on a DEDICATED single-session
// connection and HOLDS it. Unlike read_only — which a SUPER connection
// (repman itself) bypasses, and for which MariaDB has no super_read_only —
// FLUSH TABLES WITH READ LOCK blocks every writer including SUPER, so it is
// the only server-side way to truly stop a minority/old master from
// diverging during a split. The lock lives exactly as long as freezeConn
// stays open: UnfreezeReadLock (or the process dying) releases it, so a
// crash can never leave a client master frozen forever. Idempotent.
func (server *ServerMonitor) FreezeWithReadLock() error {
	return server.FreezeWithReadLockContext(context.Background())
}

// FreezeWithReadLockContext is FreezeWithReadLock bounded by ctx: the minority fail-safe runs it in the monitoring
// tick with the connect timeout; the lock taken stays held, on its own session, until the split resolves.
func (server *ServerMonitor) FreezeWithReadLockContext(ctx context.Context) error {
	cluster := server.ClusterGroup
	server.freezeMu.Lock()
	defer server.freezeMu.Unlock()
	if server.freezeConn != nil {
		return nil
	}
	conn, err := sqlx.Open("mysql", server.DSN)
	if err != nil {
		return err
	}
	// One session only: the lock is session-scoped, so the pool must never
	// hand out a second connection that isn't holding it.
	conn.SetMaxOpenConns(1)
	conn.SetMaxIdleConns(1)
	conn.SetConnMaxLifetime(0)
	// the session is opened by this statement (sqlx.Open does not connect): ctx and the DSN's connect timeout bound
	// both. A deadline that fires after the server took the lock closes the connection, which releases the lock.
	if _, err := conn.ExecContext(ctx, "FLUSH TABLES WITH READ LOCK"); err != nil {
		conn.Close()
		return err
	}
	server.freezeConn = conn
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Froze %s with FLUSH TABLES WITH READ LOCK (blocks even SUPER) — held until split resolves", server.URL)
	return nil
}

// UnfreezeReadLock releases the held global read lock by closing the
// dedicated connection. Called when the split resolves or before any
// recovery that must write (rejoin, flashback, reseed). Idempotent.
func (server *ServerMonitor) UnfreezeReadLock() {
	server.freezeMu.Lock()
	defer server.freezeMu.Unlock()
	if server.freezeConn == nil {
		return
	}
	server.freezeConn.Close()
	server.freezeConn = nil
	cluster := server.ClusterGroup
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Released read-lock freeze on %s", server.URL)
}

// IsFrozen reports whether this server is currently held under the read-lock freeze.
func (server *ServerMonitor) IsFrozen() bool {
	server.freezeMu.Lock()
	defer server.freezeMu.Unlock()
	return server.freezeConn != nil
}

func (server *ServerMonitor) SetLongQueryTime(queryTime string) (string, error) {

	log, err := dbhelper.SetLongQueryTime(server.Conn, queryTime)
	if err != nil {
		return log, err
	}
	server.SwitchSlowQuery()
	server.Refresh()
	server.SwitchSlowQuery()
	return log, nil
}

func (server *ServerMonitor) SetReadWrite() error {
	cluster := server.ClusterGroup
	if cluster.Conf.Arbitration && cluster.IsFailedArbitrator {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Cancel ReadWrite on %s caused by arbitration failed ", server.URL)
		return errors.New("Arbitration is Failed")
	}
	if server.Conn == nil {
		return errNoServerConn
	}
	if server.IsPostgreSQLHost() {
		if !server.IsReadOnly() {
			return nil
		}
		logs, err := dbhelper.PostgresSetDefaultReadOnly(server.Conn, false)
		cluster.LogSQL(logs, err, server.URL, "Rejoin", config.LvlErr, "Failed Set Read Write on %s : %s", server.URL, err)
		if err == nil {
			server.HaveReadOnly = false
		}
		return err
	}
	if server.IsReadOnly() {
		logs, err := dbhelper.SetReadOnly(server.Conn, false)
		cluster.LogSQL(logs, err, server.URL, "Rejoin", config.LvlErr, "Failed Set Read Write on %s : %s", server.URL, err)
		if err != nil {
			return err
		}
	}
	if server.HasSuperReadOnlyCapability() {
		logs, err := dbhelper.SetSuperReadOnly(server.Conn, false)
		cluster.LogSQL(logs, err, server.URL, "Rejoin", config.LvlErr, "Failed Set Super Read Write on %s : %s", server.URL, err)
		if err != nil {
			return err
		}
	}
	_, file, no, ok := runtime.Caller(1)
	if ok {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTopology, config.LvlInfo, "Set RW called from %s#%d\n", file, no)
	}
	return nil
}

func (server *ServerMonitor) SetMaintenance() {
	server.IsMaintenance = true
	// Persist membership so maintenance survives restart/config reload (see
	// newServerMonitor); AddMaintenanceSrv is a no-op if already tracked.
	server.ClusterGroup.AddMaintenanceSrv(server)
	server.ClusterGroup.BashScriptDbServersChangeState(server, stateMaintenance, server.State)
	server.ClusterGroup.SetProxyServerMaintenance(server.ServerID)
}

func (server *ServerMonitor) SetDSN() {
	cluster := server.ClusterGroup
	pgdsn := func() string {
		dsn := ""
		//push the password at the end because empty password may consider next parameter is paswword
		if cluster.HaveDBTLSCert {
			dsn += "sslmode=enable"
		} else {
			dsn += "sslmode=disable"
		}
		dsn += fmt.Sprintf(" host=%s port=%s user=%s dbname=%s connect_timeout=%d password=%s ", server.Host, server.Port, server.User, server.PostgressDB, cluster.Conf.Timeout, server.Pass)
		//dsn := fmt.Sprintf("host=%s port=%s user=%s password=%s dbname=%s connect_timeout=1", server.Host, server.Port, server.User, server.Pass, "postgres")

		return dsn
	}
	mydsn := func(port string) string {
		params := fmt.Sprintf("?timeout=%ds&readTimeout=%ds", cluster.Conf.Timeout, cluster.Conf.ReadTimeout)
		dsn := server.User + ":" + server.Pass + "@"
		if server.Host != "" {
			//don't use IP as it can change under orchestrator
			//	if server.IP != "" {
			//		dsn += "tcp(" + server.IP + ":" + server.Port + ")/" + params
			//	} else {

			//if strings.Contains(server.Host, ":") {
			//		dsn += "tcp(" + server.Host + ":" + server.Port + ")/" + params
			//	} else {
			dsn += "tcp(" + server.Host + ":" + port + ")/" + params
			//		}
		} else {
			dsn += "unix(" + cluster.Conf.Socket + ")/" + params
		}
		if cluster.HaveDBTLSCert {
			dsn += server.TLSConfigUsed
		} else if server.ForceTLSSkipVerify {
			dsn += ConstTLSSkipVerify
		} else {
			switch cluster.Conf.HostsTlsSslMode {
			case "PREFERRED":
				dsn += "&tls=preferred"
			case "REQUIRED":
				dsn += "&tls=skip-verify"
			}
		}
		return dsn
	}
	if server.IsPostgreSQLHost() {
		server.DSN = pgdsn()
	} else {
		server.DSN = mydsn(server.monitorExtraPort())
		// With db-servers-monitor-extra-port, the DSN of the service port is kept for the
		// fallback when the extra port fails (getNewDBConnPort, #2150).
		serviceDSN := ""
		if port := server.monitorExtraPort(); port != server.Port {
			serviceDSN = mydsn(server.Port)
		}
		server.extraPortFallback.setServiceDSN(serviceDSN)
		if cluster.HaveDBTLSCert {
			mysql.RegisterTLSConfig(ConstTLSCurrentConfigName, cluster.tlsconf)
			if cluster.HaveDBTLSOldCert {
				mysql.RegisterTLSConfig(ConstTLSOldConfigName, cluster.tlsoldconf)
			}
		}
	}
}

func (server *ServerMonitor) SetCredential(url string, user string, pass string) {
	var err error
	server.User = user
	server.Pass = pass
	server.URL = url
	// The url may come back without its database: the orchestrator domain is appended to the
	// name and port only, and a credential rotation passes server.URL. The database of the
	// host entry is kept, it was parsed once from the configuration.
	host, port, db := misc.SplitHostPortDB(url)
	server.Host, server.Port = host, port
	if db != "" {
		server.PostgressDB = db
	}
	cluster := server.ClusterGroup
	server.IP, err = dbhelper.CheckHostAddr(server.Host, cluster.Conf.DNSTimeout)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Cannot resolved DNS for host %s, error: %s", server.Host, err.Error())
	}
	if server.PostgressDB == "" {
		server.PostgressDB = "test"
	}
	server.SetDSN()

}

// errNoMySQLGTID: a MySQL/Percona replica or source without GTID has no GTID position
// to rejoin on; MASTER_AUTO_POSITION=1 is refused there (Error 1777, #2226).
var errNoMySQLGTID = errors.New("no GTID position to rejoin on, positional coordinates needed")

// mysqlGTIDRejoinError tells why a MySQL/Percona server cannot be pointed to master on
// its GTID position, nil when it can (always on MariaDB). MASTER_AUTO_POSITION needs
// gtid_mode ON on the source and ON or ON_PERMISSIVE on the replica: gtid_mode itself,
// not HasMySQLGTID, which enforce_gtid_consistency=ON alone satisfies (the first step of
// the OFF -> ON migration, gtid_mode still OFF).
func (server *ServerMonitor) mysqlGTIDRejoinError(master *ServerMonitor) error {
	if !server.DBVersion.IsMySQLOrPercona() {
		return nil
	}
	if server.GetClusterConfig().ForceSlaveNoGtid {
		return fmt.Errorf("%w: force-slave-no-gtid is on", errNoMySQLGTID)
	}
	if mode := server.Variables.Get("GTID_MODE"); mode != "ON" && mode != "ON_PERMISSIVE" {
		return fmt.Errorf("%w: %s has gtid_mode=%s", errNoMySQLGTID, server.URL, mode)
	}
	if master != nil && !master.IsMaxscale {
		if mode := master.Variables.Get("GTID_MODE"); mode != "ON" {
			return fmt.Errorf("%w: source %s has gtid_mode=%s", errNoMySQLGTID, master.URL, mode)
		}
	}
	return nil
}

func (server *ServerMonitor) SetReplicationGTIDSlavePosFromServer(master *ServerMonitor, reason string) (string, error) {
	cluster := server.ClusterGroup
	if err := server.mysqlGTIDRejoinError(master); err != nil {
		return "", err
	}
	server.ReplicationLink().Stop(reason)

	changemasteropt := cluster.GetChangeMasterBaseOptForSlave(server, master, server.IsDelayed)
	if server.IsMariaDB() {
		changemasteropt.Mode = "SLAVE_POS"
	} else {
		changemasteropt.Mode = "MASTER_AUTO_POSITION"
	}
	return server.ReplicationLink().ChangeSource(SourceOf(changemasteropt), changemasteropt, reason)
}

func (server *ServerMonitor) SetReplicationGTIDCurrentPosFromServer(master *ServerMonitor, reason string) (string, error) {
	cluster := server.ClusterGroup
	if err := server.mysqlGTIDRejoinError(master); err != nil {
		return "", err
	}

	changemasteropt := cluster.GetChangeMasterBaseOptForSlave(server, master, server.IsDelayed)
	if server.DBVersion.IsMySQLOrPerconaGreater57() {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Doing MySQL GTID switch of the old master")
		changemasteropt.Mode = "MASTER_AUTO_POSITION"
	} else {
		changemasteropt.Mode = "CURRENT_POS"
	}
	return server.ReplicationLink().ChangeSource(SourceOf(changemasteropt), changemasteropt, reason)
}

func (server *ServerMonitor) SetReplicationFromMaxscaleServer(master *ServerMonitor, reason string) (string, error) {
	opt := server.ClusterGroup.GetChangeMasterBaseOptForMxs(server, master)
	opt.Logfile = master.FailoverMasterLogFile
	opt.Logpos = master.FailoverMasterLogPos
	return server.ReplicationLink().ChangeSource(SourceOf(opt), opt, reason)
}

func (server *ServerMonitor) SetReplicationChannel(source string) (string, error) {
	logs := ""
	if server.DBVersion.IsMariaDB() {
		logs, err := dbhelper.SetDefaultMasterConn(server.Conn, source, server.DBVersion)
		if err != nil {
			return logs, err
		}
	}
	return logs, nil
}

func (server *ServerMonitor) SetInnoDBMonitor() {
	dbhelper.SetInnoDBLockMonitor(server.Conn)
}

func (server *ServerMonitor) createCookie(key string) error {
	cluster := server.ClusterGroup

	if _, err := os.Stat(server.Datadir + "/@" + key); os.IsNotExist(err) {
		newFile, err := os.Create(server.Datadir + "/@" + key)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Create cookie (%s) %s", key, err)
			return err
		}
		defer newFile.Close()
	}

	return nil
}

func (server *ServerMonitor) SetProvisionCookie() error {
	return server.createCookie("cookie_prov")
}

func (server *ServerMonitor) SetProvisionDBUsersCookie() error {
	return server.createCookie("cookie_provision_db_users")
}

func (server *ServerMonitor) SetUnprovisionCookie() error {
	return server.createCookie("cookie_unprov")
}

func (server *ServerMonitor) SetRestartCookie() error {
	return server.createCookie("cookie_restart")
}

func (server *ServerMonitor) SetRestartContainerCookie() error {
	return server.createCookie("cookie_restart_container")
}

func (server *ServerMonitor) SetWaitStartCookie() error {
	return server.createCookie("cookie_waitstart")
}

func (server *ServerMonitor) SetWaitStopCookie() error {
	return server.createCookie("cookie_waitstop")
}

func (server *ServerMonitor) SetWaitRestartCookie() error {
	return server.createCookie("cookie_waitrestart")
}

func (server *ServerMonitor) SetWaitOptimizeCookie() error {
	return server.createCookie("cookie_waitoptimize")
}

func (server *ServerMonitor) SetWaitMariadbUpgradeCookie() error {
	return server.createCookie("cookie_waitmariadbupgrade")
}

func (server *ServerMonitor) SetWaitReseedXtrabackupCookie() error {
	return server.createCookie("cookie_waitreseedxtrabackup")
}

func (server *ServerMonitor) SetWaitReseedMariabackupCookie() error {
	return server.createCookie("cookie_waitreseedmariabackup")
}

func (server *ServerMonitor) SetWaitFlashbackXtrabackupCookie() error {
	return server.createCookie("cookie_waitflashbackxtrabackup")
}

func (server *ServerMonitor) SetWaitFlashbackMariabackupCookie() error {
	return server.createCookie("cookie_waitflashbackmariabackup")
}

func (server *ServerMonitor) SetReprovCookie() error {
	return server.createCookie("cookie_reprov")
}

func (server *ServerMonitor) SetWaitDBACredCookie() error {
	return server.createCookie("cookie_waitdbacred")
}

func (server *ServerMonitor) SetWaitSponsorCredCookie() error {
	return server.createCookie("cookie_waitsponsorcred")
}

func (server *ServerMonitor) SetConfigCookie() error {
	return server.createCookie("cookie_config")
}

func (server *ServerMonitor) SetConfigPathCookie() error {
	return server.createCookie("cookie_configpath")
}

func (server *ServerMonitor) SetConfigRefreshCookie() error {
	return server.createCookie("cookie_configrefresh")
}

func (server *ServerMonitor) SetNoConfigFetchCookie() error {
	return server.createCookie("cookie_noconfigfetch")
}

func (server *ServerMonitor) SetWaitBackupCookie() error {
	return server.createCookie("cookie_waitbackup")
}

func (server *ServerMonitor) SetWaitLogicalBackupCookie() error {
	return server.createCookie("cookie_waitlogicalbackup")
}

// SetWaitXtrabackupCookie and SetWaitMariabackupCookie are tool-specific so
// CheckTaskNeeded (cluster/srv_chk.go) can tell which physical backup tool a
// pending API-mode task actually needs. A single shared cookie here would let
// dbjobs_new.sh's fixed poll order (xtrabackup checked before mariabackup)
// claim any pending physical backup as "xtrabackup" regardless of which tool
// cluster.Conf.BackupPhysicalType actually queued.
func (server *ServerMonitor) SetWaitXtrabackupCookie() error {
	return server.createCookie("cookie_waitxtrabackup")
}

func (server *ServerMonitor) SetWaitMariabackupCookie() error {
	return server.createCookie("cookie_waitmariabackup")
}

func (server *ServerMonitor) SetWaitResticReseedCookie() error {
	return server.createCookie("cookie_waitresticreseed")
}

func (server *ServerMonitor) SetBackupPhysicalCookie(tool string) error {
	switch tool {
	case config.ConstBackupPhysicalTypeXtrabackup, config.ConstBackupPhysicalTypeMariaBackup:
		return server.createCookie("cookie_backup_" + tool)
	default:
		return server.createCookie("cookie_physicalbackup")
	}
}

func (server *ServerMonitor) SetBackupLogicalCookie(tool string) error {
	switch tool {
	case "script", config.ConstBackupLogicalTypeMysqldump, config.ConstBackupLogicalTypeMydumper, config.ConstBackupLogicalTypeDumpling:
		return server.createCookie("cookie_backup_" + tool)
	default:
		return server.createCookie("cookie_logicalbackup")
	}
}

func (server *ServerMonitor) SetWaitRunJobSSHCookie() error {
	return server.createCookie("cookie_waitrunjobssh")
}

func (server *ServerMonitor) SetLoadingJobList(val bool) {
	server.jobRefreshStateMutex.Lock()
	server.IsLoadingJobList = val
	server.jobRefreshStateMutex.Unlock()
}

func (server *ServerMonitor) TryStartLoadingJobList() bool {
	server.jobRefreshStateMutex.Lock()
	defer server.jobRefreshStateMutex.Unlock()
	if server.IsLoadingJobList {
		return false
	}
	server.IsLoadingJobList = true
	return true
}

func (server *ServerMonitor) MarkJobsRefreshAttempt(at time.Time) {
	server.jobRefreshStateMutex.Lock()
	server.lastJobsRefreshAttempt = at
	server.jobRefreshStateMutex.Unlock()
}

func (server *ServerMonitor) MarkTerminalJobsReconcileAttempt(at time.Time) {
	server.jobRefreshStateMutex.Lock()
	server.lastReconcileAttempt = at
	server.jobRefreshStateMutex.Unlock()
}

func (server *ServerMonitor) SetReplicationCredentialsRotation(ss *dbhelper.SlaveStatus) {
	cluster := server.ClusterGroup
	if server.GetCluster().Conf.IsVaultUsed() {
		server.GetCluster().SetClusterReplicationCredentialsFromConfig()
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Vault replication user password rotation")
		err := server.rejoinSlaveChangePassword(ss)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Rejoin slave change password error: %s", err)
		}
		if server.GetCluster().Conf.VaultMode == VaultConfigStoreV2 {
			for _, u := range server.GetCluster().master.Users.ToNewMap() {
				if u.User == server.GetCluster().GetRplUser() {
					logs, err := dbhelper.SetUserPassword(server.GetCluster().master.Conn, server.GetCluster().master.DBVersion, u.Host, u.User, server.GetCluster().GetRplPass())
					cluster.LogSQL(logs, err, server.URL, "Security", config.LvlErr, "Alter user : %s", err)

				}

			}
		}
	}
}

func (server *ServerMonitor) SetBackingUpBinaryLog(value bool) {
	server.IsBackingUpBinaryLog = value
}

func (server *ServerMonitor) SetBinaryLogDir(value string) {
	server.BinaryLogDir = value
}

func (server *ServerMonitor) SetBinaryLogName(value string) {
	server.BinaryLogName = value
}

func (server *ServerMonitor) SetInCaptureMode(value bool) {
	server.InCaptureMode = value
}

func (server *ServerMonitor) SetInRefreshBinlog(value bool) {
	server.IsRefreshingBinlog = value
}

func (server *ServerMonitor) SetInRefreshBinlogMeta(value bool) {
	server.IsRefreshingBinlogMeta = value
}

func (server *ServerMonitor) SetInReseedBackup(value string) {
	server.reseedMutex.Lock()
	defer server.reseedMutex.Unlock()
	server.setInReseedBackupLocked(value)
}

// setInReseedBackupLocked is SetInReseedBackup with reseedMutex held by the caller.
func (server *ServerMonitor) setInReseedBackupLocked(value string) {
	previous := server.IsReseeding
	server.IsReseeding = value
	server.reseedPublishing = false // any change of the armed state ends the publication of the request that armed it
	if value != "" && value != previous {
		// A state armed by name (the direct rejoin, the staging reseed of a parent cluster, PostgreSQL) is a new owner of the
		// replica as much as a reservation is: it takes a new generation, so that a logical reseed job that was cancelled and is
		// still unwinding no longer finds its own generation current, and neither releases this state nor writes over it
		// (releaseReseedOf, whileOwningReservation). A re-arm of the state that is armed is the same owner and keeps it. A
		// release (value "") keeps the generation: a job is bound to the reservation it ran under, not to its release.
		server.reseedGen++
	}
	// Clear on both arm and release: a stale phase from a prior reseed must
	// never leak into a newly-armed one, and must not linger once idle.
	server.reseedPhase.Store("")
	if value == "" || value != previous {
		// released, or another task armed: the next one is dispatched (TrySetInReseedBackup also
		// resets it). Never on a re-arm of the same task: its backup would be streamed twice;
		// kept on another task, that one would never be streamed (#2142)
		server.physicalJobDispatched.Store(false)
	}
	if value == "" {
		// Physical SST reseed (WaitAndSendSST/WaitAndSendSSTStream) has no
		// synchronous scope to `defer stopReseedProgress()` from like the
		// logical/splitdump/direct-stream paths do: beginReseedProgress runs
		// inside the wait loop, but the actual outcome is only known inside a
		// detached goroutine, and even that goroutine finishing (SST send done)
		// isn't "done" -- dbjob still has to prepare/restore (the
		// applying_backup phase) before this releases. SetInReseedBackup("")
		// is the one signal common to every reseed path (physical included)
		// for "actually over now", so hooking cleanup here -- rather than at
		// each of WaitAndSendSST's several return points -- is what actually
		// closes the gap: assertReseedProgressStates (restore_progress.go)
		// raises WARN0189 purely from reseedInfo != nil, independent of
		// IsReseeding, so leaving reseedInfo set here would keep that WARNING
		// open indefinitely after a finished/failed/canceled reseed. Redundant
		// (but harmless) for paths that already defer stopReseedProgress
		// themselves.
		server.stopReseedProgress()
	}
}

// TrySetInReseedBackup atomically checks if the server is already in a reseeding state
// and sets it to the new task if not. Returns true if the state was successfully set,
// false if the server is already reseeding. This prevents concurrent reseed operations.
// Does not need to clear reseedPhase itself: it only succeeds when IsReseeding=="",
// a state only reachable via SetInReseedBackup(""), which already cleared it.
func (server *ServerMonitor) TrySetInReseedBackup(task string) (bool, string) {
	return server.trySetInReseedBackup(task, false)
}

// TrySetInReseedBackupPublishing arms the task like TrySetInReseedBackup and, in the same critical section,
// marks the request as still publishing its job: until the request stores the task entry and its payload
// (endReseedPublishing) or the armed state is released, the logical reseed dispatcher leaves the server alone
// (reseedIsPublishing). Between the reservation and the publication the task entry of the server is the one
// of an earlier request, or none; the dispatcher would run that one. The warning that triggers the dispatcher
// is opened again at every tick, so a dispatch deferred here is only delayed to the next tick.
func (server *ServerMonitor) TrySetInReseedBackupPublishing(task string) (bool, string) {
	return server.trySetInReseedBackup(task, true)
}

func (server *ServerMonitor) trySetInReseedBackup(task string, publishing bool) (bool, string) {
	ok, current, _ := server.trySetInReseedBackupGen(task, publishing)
	return ok, current
}

// trySetInReseedBackupGen is trySetInReseedBackup that also returns the generation of the reservation it made, read in
// the same critical section: a request tells its own reservation from the one of a request that reserved the same task
// name after a cancel released it.
func (server *ServerMonitor) trySetInReseedBackupGen(task string, publishing bool) (bool, string, uint64) {
	server.reseedMutex.Lock()
	defer server.reseedMutex.Unlock()

	if server.IsReseeding != "" {
		return false, server.IsReseeding, 0
	}

	server.IsReseeding = task
	server.reseedGen++
	server.reseedPublishing = publishing
	server.physicalJobDispatched.Store(false) // a new reseed: its backup is not streamed yet
	server.clearRestoreKeptTables()           // WARN0280 was about the previous restore
	return true, "", server.reseedGen
}

// endReseedPublishing: the request has stored its job (or gave up); the dispatcher may launch it.
func (server *ServerMonitor) endReseedPublishing() {
	server.reseedMutex.Lock()
	server.reseedPublishing = false
	server.reseedMutex.Unlock()
}

// endReseedPublishingOf is endReseedPublishing for the request that armed the task under generation gen: a request whose
// reservation was released (a cancel) and taken again by another request leaves the mark of the new reservation alone.
func (server *ServerMonitor) endReseedPublishingOf(gen uint64) {
	server.reseedMutex.Lock()
	if server.reseedGen == gen {
		server.reseedPublishing = false
	}
	server.reseedMutex.Unlock()
}

// errReseedRequestSuperseded: the reservation a request made was released (cancelled) before the request stored its job.
var errReseedRequestSuperseded = errors.New("the reseed request was cancelled before its job was stored")

// storeReseedEntryHeldBy stores the task entry of a request only while the request still holds its own reservation (the
// task armed, under generation gen), in one step with regard to the guarded writes of a job (reseedEntryMu). A request
// whose reservation was released by a cancel stores nothing, whether or not another request reserved the task since.
func (server *ServerMonitor) storeReseedEntryHeldBy(gen uint64, task, port, repmanhost, payload string) (int64, error) {
	server.reseedEntryMu.Lock()
	defer server.reseedEntryMu.Unlock()
	if !server.reseedHeldBy(task, gen) {
		return 0, errReseedRequestSuperseded
	}
	if hook := reseedPublishHook; hook != nil {
		hook(server, task)
	}
	return server.JobInsertTaskWithPayloadBudget(server.newReseedEntryConnBudget(), task, port, repmanhost, payload)
}

// reseedEntryConnWaitDefault is the default of db-servers-connect-timeout, used when that key is not positive.
const reseedEntryConnWaitDefault = 5 * time.Second

// reseedEntryConnWait is how long the connections an operation that holds reseedEntryMu opens may be waited for, in all: the
// connect timeout of the cluster (db-servers-connect-timeout), the same wait the monitor itself gives a connection of the server.
// The wait gets a deadline of its own because the driver's read timeout (db-servers-read-timeout, an hour by default) applies to
// each read of the handshake and no context ends the wait otherwise (GetConnNoBinlog): without it the lock of the server's
// cancels and publications is held for as long as the server stalls. It bounds the preparation of the connections (the dial, the
// handshake, the authentication and the sql_log_bin statement that follows them) and nothing else: see connWaitBudget.
func (server *ServerMonitor) reseedEntryConnWait() time.Duration {
	if t := time.Duration(server.ClusterGroup.Conf.Timeout) * time.Second; t > 0 {
		return t
	}
	return reseedEntryConnWaitDefault
}

func (server *ServerMonitor) newReseedEntryConnBudget() *connWaitBudget {
	return &connWaitBudget{left: server.reseedEntryConnWait()}
}

// connWaitBudget is the time one operation may spend, in all, preparing the connections it needs (GetConnNoBinlogCtx: the dial,
// the handshake, the authentication and the sql_log_bin=0 statement). Each preparation gets a context with a deadline of what is
// left, and what it took is taken off, so the time the operation spends on other statements between two preparations does not use
// it (those have their own JobTimeout). Inside a preparation the sql_log_bin statement ends at the earlier of the remaining
// budget and its own JobTimeout. A preparation that fails (the dial, the authentication or that statement) returns no
// connection: the one it opened is dropped from the pool. When the budget is spent the next preparation fails at once, with the
// deadline error, without waiting; a stalled first one therefore also spares the second one a full wait. A nil budget is no bound:
// GetConnNoBinlog. Not safe for concurrent use: one operation.
type connWaitBudget struct {
	left time.Duration
}

func (b *connWaitBudget) get(server *ServerMonitor, db *sqlx.DB) (*NoBinlogConn, error) {
	if b == nil {
		return server.GetConnNoBinlog(db)
	}
	ctx, cancel := context.WithTimeout(context.Background(), b.left)
	start := time.Now()
	conn, err := server.GetConnNoBinlogCtx(ctx, db)
	cancel()
	if b.left -= time.Since(start); b.left < 0 {
		b.left = 0
	}
	return conn, err
}

// reseedPublishHook is a test seam, nil in production: called by storeReseedEntryHeldBy once the request found its
// reservation current, with reseedEntryMu held, before the entry is stored.
var reseedPublishHook func(server *ServerMonitor, task string)

// reseedCancelWaitHook is a test seam, nil in production: called by a cancel that found reseedEntryMu held (a request is
// publishing its job, or a job is writing its end) just before it waits for it.
var reseedCancelWaitHook func(server *ServerMonitor)

// lockReseedEntryForCancel takes reseedEntryMu for a user's cancel and returns the function that releases it. A cancel
// writes the task entry and releases the reservation under it: a request's check of its reservation and the storing of its
// job are one step under the same lock (storeReseedEntryHeldBy), so a cancel is ordered either before the check (the
// request stores nothing) or after the storing (the cancel cancels the job the request stored); it never falls between.
// Lock order: before the jobs-table lock the cancel takes in the jobs table mode, above reseedMutex (a leaf, taken only
// inside the helpers called with this one held).
func (server *ServerMonitor) lockReseedEntryForCancel() (unlock func()) {
	if !server.reseedEntryMu.TryLock() {
		if hook := reseedCancelWaitHook; hook != nil {
			hook(server)
		}
		server.reseedEntryMu.Lock()
	}
	return server.reseedEntryMu.Unlock
}

// cancelledByUser is a user's cancel of reseed tasks in the runtime states: the task entries are marked cancelled and the
// reservations released as one step with regard to the publication of a request's job. The staged copies of the jobs that
// had not started are removed after the lock is released (removeCancelledStagedWork).
func (server *ServerMonitor) cancelledByUser(tasks []string) {
	var staged []cancelledStagedWork
	func() {
		defer server.lockReseedEntryForCancel()()
		for _, task := range tasks {
			server.JobsUpdateState(task, "cancelled by user", 5, 1)
			if s := server.cancelReleaseReseed(task); s != nil {
				staged = append(staged, cancelledStagedWork{task, s})
			}
		}
	}()
	server.removeCancelledStagedWork(staged)
}

// cancelledStagedWork is the staged copy of a published job that a cancel released before the job started.
type cancelledStagedWork struct {
	task   string
	staged *stagedArchiveBackup
}

// reseedCancelCleanupHook is a test seam, nil in production: called by removeCancelledStagedWork with no lock held, after
// the cancel released the reservation and before it removes the staged copies.
var reseedCancelCleanupHook func(server *ServerMonitor, task string)

// cancelReleaseReseed releases the reservation of task for a user's cancel (reseedEntryMu held by the caller) and says which
// staged copy the cancel is then responsible for, nil when it is none. The staged copy of an archived backup has one owner
// at a time, decided here in the one critical section that also releases the reservation:
//   - while the request that armed the task is still publishing, the request: it removes the copy itself when its job is not
//     stored (storeReseedEntryHeldBy fails once the reservation is released);
//   - once the job has started (reseedJobPayload recorded its generation), the job, which removes the copy when it ends and
//     may be reading it now: a cancel never removes files a job may be using;
//   - between the two, the job is published and not started, nobody would start it (the dispatcher needs the armed state)
//     and the cancel is: it returns the copy named in the payload of the entry the request stored. The entry is the
//     request's: it was stored before the publishing mark went down, and a later request can not store its own while the
//     caller holds reseedEntryMu.
//
// The removal is done by the caller after it released the locks (no I/O under reseedEntryMu or reseedMutex).
func (server *ServerMonitor) cancelReleaseReseed(task string) *stagedArchiveBackup {
	server.reseedMutex.Lock()
	if server.IsReseeding != task {
		server.reseedMutex.Unlock()
		return nil
	}
	publishing := server.reseedPublishing
	started := server.reseedJobGen == server.reseedGen
	server.setInReseedBackupLocked("")
	server.reseedMutex.Unlock()
	if publishing || started {
		return nil
	}
	e := server.JobResults.Get(task)
	if e == nil || e.Payload == "" {
		return nil
	}
	payload, err := parseJobPayload(e.Payload)
	if err != nil {
		return nil
	}
	return stagedSelectionFromPayload(payload)
}

// releaseUnnamedReseed is the catch-all of the cancel of a server that is down (reseedEntryMu held by the caller, the
// reservations of the tasks the cancel names already released by cancelReleaseReseed): whatever else is armed is released
// too, as the cancel of a down server always did, whichever task it named.
//
// One reservation is left alone: the one of a request for an archived backup whose job is published and has not started
// (the entry the request stored carries a staged copy in its payload). Its job and its copy are that request's, and the
// reservation is what lets the dispatcher start the job once the server is back; a cancel that did not name the task must
// not release it, because nobody would then remove the copy (cancelReleaseReseed hands it to the cancel that names the
// task) and the entry would be left waiting with nothing armed. A cancel that names the task releases it and removes the
// copy as before. Anything else (a physical reseed, a state armed by name, a request that is still publishing, a job that
// has started, a job with no staged copy) is released as before.
func (server *ServerMonitor) releaseUnnamedReseed() {
	server.reseedMutex.Lock()
	armed, gen := server.IsReseeding, server.reseedGen
	published := armed != "" && !server.reseedPublishing && server.reseedJobGen != gen
	server.reseedMutex.Unlock()
	if published {
		// the entry is not read under reseedMutex (as in cancelReleaseReseed); the caller holds reseedEntryMu, so a request
		// cannot store another one in the meantime
		if e := server.JobResults.Get(armed); e != nil && e.Payload != "" {
			if payload, err := parseJobPayload(e.Payload); err == nil && stagedSelectionFromPayload(payload) != nil {
				return
			}
		}
	}
	server.reseedMutex.Lock()
	defer server.reseedMutex.Unlock()
	if armed != "" && server.reseedGen != gen {
		return // armed by another owner since the look above: not this cancel's to release
	}
	server.setInReseedBackupLocked("")
}

// removeCancelledStagedWork removes what cancelReleaseReseed returned, with no lock held, by the checks that remove a job's
// copy (removeJobStagedWork): only the directory the payload names, when it is this flow's staging directory of that
// backup and snapshot; what does not pass stays and is reported, and a removal that could not be observed is not reported
// as done.
func (server *ServerMonitor) removeCancelledStagedWork(staged []cancelledStagedWork) {
	for _, w := range staged {
		if hook := reseedCancelCleanupHook; hook != nil {
			hook(server, w.task)
		}
		server.removeJobStagedWork(w.task, w.staged)
	}
}

// reseedIsPublishing: a request armed the reseed and has not stored its job yet.
func (server *ServerMonitor) reseedIsPublishing() bool {
	server.reseedMutex.Lock()
	defer server.reseedMutex.Unlock()
	return server.IsReseeding != "" && server.reseedPublishing
}

// errReseedNotPublished: the request that armed the task has not stored its job, so there is no entry of its own to
// run. Nothing was done; the dispatch is made at a later tick, once the request has stored its job.
var errReseedNotPublished = errors.New("the request that armed the reseed has not stored its job yet")

// reseedJobPayload is the payload of the task entry a logical reseed job runs ("" when there is none or it has
// none), read under reseedMutex, the lock the publication mark is kept under: published is false while the
// request that armed task has not stored its job, and the entry is then not read, because it is an earlier
// request's or none.
//
// The look at the mark in launchLogicalReseed is not enough. The job starts in a goroutine of its own, after that look,
// and finds the replica armed for its task name, as it expects: a cancel of the reservation and a request for an
// archived backup that reserves the same task can both come in between. The request stores its entry before it
// clears the mark, so an entry read while the mark is down is the entry of the reservation that is armed (or of none).
func (server *ServerMonitor) reseedJobPayload(task string) (payload string, gen uint64, published bool) {
	server.reseedMutex.Lock()
	defer server.reseedMutex.Unlock()
	if server.IsReseeding == task && server.reseedPublishing {
		return "", server.reseedGen, false
	}
	// The generation a job runs under is the one of the reservation that armed task. A job that starts when the replica is
	// not armed for task (its reservation was released by a cancel after the dispatcher read it, and nothing or another
	// owner armed the replica since) holds no reservation: it gets generation 0, which no reservation has, so that its
	// end neither releases nor writes over the state of whoever armed the replica since.
	gen = server.reseedGen
	if server.IsReseeding != task {
		gen = 0
	} else {
		// From here the job owns the staged copy its payload names: a cancel that comes after this point finds the job
		// started and leaves the copy to it (cancelReleaseReseed), one that came before it removed the copy itself.
		server.reseedJobGen = gen
	}
	if e := server.JobResults.Get(task); e != nil {
		return e.Payload, gen, true
	}
	return "", gen, true
}

// A cancel releases the reservation while the job it belongs to is still running, and a request can then reserve the
// same task name. The reservations are told apart by their generation (the job reads it with its payload, under the same
// lock): what a job does to the replica's armed state and to the task entry is its own only while its generation is the
// current one.
func (server *ServerMonitor) reseedCurrent(gen uint64) bool {
	server.reseedMutex.Lock()
	defer server.reseedMutex.Unlock()
	return server.reseedGen == gen
}

// reseedHeldBy: the replica is armed for task by the reservation of generation gen.
func (server *ServerMonitor) reseedHeldBy(task string, gen uint64) bool {
	server.reseedMutex.Lock()
	defer server.reseedMutex.Unlock()
	return server.IsReseeding == task && server.reseedGen == gen
}

// releaseReseedOf releases the armed state if it is still the reservation of generation gen: the end of a job never
// releases the reservation of a request that reserved the task after it.
func (server *ServerMonitor) releaseReseedOf(gen uint64) bool {
	server.reseedMutex.Lock()
	defer server.reseedMutex.Unlock()
	if server.reseedGen != gen || server.IsReseeding == "" {
		return false
	}
	server.setInReseedBackupLocked("")
	return true
}

type reseedGenCtxKey struct{}

// withReseedGen: the context of a logical reseed job names the reservation the job runs under.
func withReseedGen(ctx context.Context, gen uint64) context.Context {
	return context.WithValue(ctx, reseedGenCtxKey{}, gen)
}

// releaseReseedForJob is the release at the end of a restore function. Run by a logical reseed job (its context names
// the reservation) it releases that reservation only; run by any other caller it releases by name, as it always did.
func (server *ServerMonitor) releaseReseedForJob(ctx context.Context) {
	if ctx != nil {
		if gen, ok := ctx.Value(reseedGenCtxKey{}).(uint64); ok {
			server.releaseReseedOf(gen)
			return
		}
	}
	server.SetInReseedBackup("")
}

// reseedEntryWriteHook is a test seam, nil in production: called by whileOwningReservation once the generation is found
// current, with reseedEntryMu held, before f runs; what names the write.
var reseedEntryWriteHook func(server *ServerMonitor, task, what string)

// whileOwningReservation runs f, a write of a logical reseed job to the task entry, the reseed failure mark, the armed
// state or the jobs-table row, only if the reservation of generation gen is still the current one, and says whether it
// ran. The check and f are one step with regard to the publication of a request's job (storeReseedEntry takes the same
// lock): a request that reserved the task after the check can store its entry only after f has ended, so f never
// writes an entry that was stored under a later reservation. reseedMutex is a leaf lock and is not held across f:
// reseedEntryMu is the one held, above it.
func (server *ServerMonitor) whileOwningReservation(gen uint64, task, what string, f func()) bool {
	server.reseedEntryMu.Lock()
	defer server.reseedEntryMu.Unlock()
	if !server.reseedCurrent(gen) {
		return false
	}
	if hook := reseedEntryWriteHook; hook != nil {
		hook(server, task, what)
	}
	f()
	return true
}

// storeReseedEntry stores the task entry (and payload) of a request for a logical reseed. It is excluded from the
// guarded writes of a job that ran under an earlier reservation (whileOwningReservation).
func (server *ServerMonitor) storeReseedEntry(task, port, repmanhost, payload string) (int64, error) {
	server.reseedEntryMu.Lock()
	defer server.reseedEntryMu.Unlock()
	return server.JobInsertTaskWithPayloadBudget(server.newReseedEntryConnBudget(), task, port, repmanhost, payload)
}

func (server *ServerMonitor) SetNeedRefreshJobs(value bool) {
	server.jobRefreshStateMutex.Lock()
	server.NeedRefreshJobs = value
	server.jobRefreshStateMutex.Unlock()
}

func (server *ServerMonitor) SetRestartNode(value string) {
	server.restartParamsMu.Lock()
	server.RestartNode = value
	server.restartParamsMu.Unlock()
}

func (server *ServerMonitor) SetRestartRid(value string) {
	server.restartParamsMu.Lock()
	server.RestartRid = value
	server.restartParamsMu.Unlock()
}

// SetRestartParams stores the node and rid of the restart the restart container cookie
// asks for. The API and the jobs refresh write them while a background restart
// (CheckRestartContainerCookies) may clear them: always through this lock.
func (server *ServerMonitor) SetRestartParams(node, rid string) {
	server.restartParamsMu.Lock()
	server.RestartNode = node
	server.RestartRid = rid
	server.restartParamsMu.Unlock()
}

// GetRestartParams returns the node and rid stored for the restart container cookie.
func (server *ServerMonitor) GetRestartParams() (node, rid string) {
	server.restartParamsMu.Lock()
	defer server.restartParamsMu.Unlock()
	return server.RestartNode, server.RestartRid
}

func (server *ServerMonitor) SetPointInTimeMeta(value backupmgr.PointInTimeMeta) {
	server.PointInTimeMeta = value
}

func (server *ServerMonitor) SetSuspect() {
	server.SetState(stateSuspect)
}

func (server *ServerMonitor) SetMyGTIDTransitional(force bool) error {
	if server.DBVersion.IsMySQLOrPercona() && server.DBVersion.GreaterEqual("5.7.6") {
		if server.Variables.Get("ENFORCE_GTID_CONSISTENCY") == "OFF" {
			_, err := dbhelper.SetEnforceGTIDConsistency(server.Conn, "ON")
			if err != nil {
				return err
			}
		}

		if server.Variables.Get("GTID_MODE") == "OFF" {
			_, err := dbhelper.SetMySQLGtidMode(server.Conn, "OFF_PERMISSIVE")
			if err != nil {
				return err
			}
		}

		if server.Variables.Get("GTID_MODE") == "OFF_PERMISSIVE" {
			_, err := dbhelper.SetMySQLGtidMode(server.Conn, "ON_PERMISSIVE")
			if err != nil {
				return err
			}
		}

		if server.Variables.Get("GTID_MODE") == "ON_PERMISSIVE" && force {
			_, err := dbhelper.SetMySQLGtidMode(server.Conn, "ON")
			if err != nil {
				return err
			}
		}
	}

	return nil
}

func (server *ServerMonitor) SetDBCredentials(user, password string) error {
	cluster := server.ClusterGroup
	var found bool
	if !server.IsMaster() && server.IsSlave {
		return errors.New("Cannot set credentials on slave server")
	}

	conn, err := server.GetNewDBConn()
	if err != nil {
		return err
	}

	for _, u := range server.Users.ToNewMap() {
		if u.User == user {
			found = true
			logs, err := dbhelper.SetUserPassword(conn, server.DBVersion, u.Host, u.User, password)
			cluster.LogSQL(strings.ReplaceAll(logs, password, "*.*"), err, server.URL, "Security", config.LvlErr, "Alter user : %s", err)
			if err != nil {
				return err
			}
		}
	}

	if !found {
		// create user for replication-manager host
		logs, err := dbhelper.CreateUser(conn, server.DBVersion, cluster.Conf.MonitorAddress, user, password)
		cluster.LogSQL(logs, err, server.URL, "Security", config.LvlErr, "Create user : %s", err)
		if err != nil {
			return err
		}

		// create user with all db servers
		for _, h := range server.ClusterGroup.Servers {
			logs, err := dbhelper.CreateUser(conn, server.DBVersion, h.Host, user, password)
			cluster.LogSQL(logs, err, server.URL, "Security", config.LvlErr, "Create user : %s", err)
			if err != nil {
				return err
			}

		}

		// create user for all proxies
		for _, p := range server.ClusterGroup.Proxies {
			logs, err := dbhelper.CreateUser(conn, server.DBVersion, p.GetHost(), user, password)
			cluster.LogSQL(logs, err, server.URL, "Security", config.LvlErr, "Create user : %s", err)
			if err != nil {
				return err
			}
		}

		// create user for all apps if any
		for _, a := range server.ClusterGroup.Apps {
			logs, err := dbhelper.CreateUser(conn, server.DBVersion, a.GetHost(), user, password)
			cluster.LogSQL(logs, err, server.URL, "Security", config.LvlErr, "Create user : %s", err)
			if err != nil {
				return err
			}
		}
	}

	return nil
}

func (server *ServerMonitor) SetUserDBGrants(user, host string, grantOpt bool, grants ...string) error {
	cluster := server.ClusterGroup
	var logs string

	if server.IsSlave && !server.IsMaster() {
		return errors.New("Cannot set credentials on slave server")
	}

	dbconn, err := server.GetNewDBConn()
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(cluster.Conf.ExecTimeout)*time.Second)
	defer cancel()

	conn, err := dbconn.Connx(ctx)
	if err != nil {
		return err
	}

	if grantOpt {
		logs, err = dbhelper.SetUserGrantsWithGrantOption(ctx, conn, server.DBVersion, host, user, grants...)
	} else {
		logs, err = dbhelper.SetUserGrants(ctx, conn, server.DBVersion, host, user, grants...)
	}
	cluster.LogSQL(logs, err, server.URL, "Security", config.LvlErr, "Set user grants : %s", err)

	return nil
}

func (server *ServerMonitor) SetDBUserCredentials(user, pass string, withGrantOption bool, grants ...string) error {
	err := server.SetDBCredentials(user, pass)
	if err != nil {
		return err
	}

	if len(grants) == 0 {
		return nil
	}

	// refresh user list
	users, _, err := dbhelper.GetUsers(server.Conn, server.DBVersion)
	server.Users = dbhelper.FromNormalGrantsMap(server.Users, users)

	// set grants for all hosts of this user
	for _, u := range server.Users.ToNewMap() {
		if u.User == user {
			err = server.SetUserDBGrants(user, u.Host, withGrantOption, grants...)
		}
	}
	return err
}

func (server *ServerMonitor) CreateDBUserFromConfig(role string) error {
	cluster := server.ClusterGroup
	var err error
	switch role {
	case "dba":
		user, pass := misc.SplitPair(cluster.Conf.GetDecryptedValue("cloud18-dba-user-credentials"))
		if user == "" || pass == "" {
			if user == "" {
				user = "dba"
			}
			pass, _ = cluster.GeneratePassword()
			err = cluster.SetDatabaseCredentials(role, user+":"+pass)
			if err != nil {
				return err
			}
			user, pass = misc.SplitPair(cluster.Conf.GetDecryptedValue("cloud18-dba-user-credentials"))
		}

		err = server.SetDBUserCredentials(user, pass, true, "ALL PRIVILEGES ON *.*")
		if err != nil {
			return err
		}
	case "sponsor":
		user, pass := misc.SplitPair(cluster.Conf.GetDecryptedValue("cloud18-sponsor-user-credentials"))

		if user == "" || pass == "" {
			if user == "" {
				user = "sponsor"
			}
			pass, _ = cluster.GeneratePassword()
			err = cluster.SetDatabaseCredentials(role, user+":"+pass)
			if err != nil {
				return err
			}

			user, pass = misc.SplitPair(cluster.Conf.GetDecryptedValue("cloud18-sponsor-user-credentials"))
		}

		err = server.SetDBUserCredentials(user, pass, true, "ALL PRIVILEGES ON *.*")
		if err != nil {
			return err
		}
	default:
		return fmt.Errorf("Unknown role: %s", role)
	}

	return nil
}

func (server *ServerMonitor) RevokeDBUserGrants(user, host string) error {
	cluster := server.ClusterGroup
	var logs string

	if user == "" || host == "" {
		return errors.New("User and host are required")
	}

	if server.IsSlave && !server.IsMaster() {
		return errors.New("Cannot revoke credentials on slave server")
	}

	dbconn, err := server.GetNewDBConn()
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(cluster.Conf.ExecTimeout)*time.Second)
	defer cancel()

	conn, err := dbconn.Connx(ctx)
	if err != nil {
		return err
	}

	logs, err = dbhelper.RevokeUserGrants(ctx, conn, server.DBVersion, host, user)
	cluster.LogSQL(logs, err, server.URL, "Security", config.LvlErr, "Set user grants : %s", err)

	return nil
}

func (server *ServerMonitor) SetWaitAuditlogCookie() error {
	return server.createCookie("cookie_wait_auditlog")
}

func (server *ServerMonitor) SetWaitErrorlogCookie() error {
	return server.createCookie("cookie_wait_errorlog")
}

func (server *ServerMonitor) SetWaitSqlErrorlogCookie() error {
	return server.createCookie("cookie_wait_sql_errorlog")
}

func (server *ServerMonitor) SetWaitSlowqueryCookie() error {
	return server.createCookie("cookie_wait_slowquery")
}

func (server *ServerMonitor) SetWaitJobsCheckCookie() error {
	return server.createCookie("cookie_wait_jobs_check")
}

func (server *ServerMonitor) SetWaitJobsUpgradeCookie() error {
	return server.createCookie("cookie_wait_jobs_upgrade")
}

func (server *ServerMonitor) SetWaitDummyConfigSendCookie() error {
	return server.createCookie("cookie_wait_dummy_send")
}

func (server *ServerMonitor) SetRollingJobsUpgradeCookie() error {
	return server.createCookie("cookie_rolling_jobs_upgrade")
}

func (server *ServerMonitor) SetErrState(key, errtype, from, desc string, args ...interface{}) {
	cluster := server.ClusterGroup
	cluster.SetState(key, state.State{
		ErrType:   errtype,
		ErrDesc:   fmt.Sprintf(desc, args...),
		ErrFrom:   from,
		ServerUrl: server.URL,
	})
}

func (server *ServerMonitor) SetRunningJobs(running bool) {
	server.jobMutex.Lock()
	defer server.jobMutex.Unlock()
	server.IsRunningJobs = running
}

// TryAcquireJobLock atomically checks if a job is running and sets the flag if not
// Returns true if the lock was acquired, false if a job is already running
func (server *ServerMonitor) TryAcquireJobLock() bool {
	server.jobMutex.Lock()
	defer server.jobMutex.Unlock()

	if server.IsRunningJobs {
		return false
	}

	server.IsRunningJobs = true
	return true
}

// ReleaseJobLock releases the job lock
func (server *ServerMonitor) ReleaseJobLock() {
	server.jobMutex.Lock()
	defer server.jobMutex.Unlock()
	server.IsRunningJobs = false
}

func (server *ServerMonitor) SetDataDiverge() {
	if !server.GetCluster().Conf.MonitorChecksumScheduler {
		server.IsDataDiverge = false
		return
	}
	if server.DictTables == nil {
		server.IsDataDiverge = false
		return
	}
	for _, t := range server.Tables {
		td := server.DictTables.Get(t.TableSchema + "." + t.TableName)
		// A table not in the dictionary yet has no checksum result (#2465).
		if td != nil && len(td.TableChunksError) > 0 {
			server.IsDataDiverge = true
			return
		}
	}
	server.IsDataDiverge = false
}

// ReplicationSSLCaProvisioned is where the configurator ships the cluster CA in every
// database it provisions (the init bundle's etc/mysql/ssl); the servers use the
// certificates it signed only with the ssl tag.
const ReplicationSSLCaProvisioned = "/etc/mysql/ssl/ca-cert.pem"

// ReplicationTLS is the TLS material a CHANGE MASTER names: CA the CA file on the
// replica's host; ClearCA empties a CA kept in master.info; SSLOff turns TLS off.
type ReplicationTLS struct {
	CA      string
	ClearCA bool
	SSLOff  bool
}

// ReplicationTLSFor decides the TLS material of a CHANGE MASTER towards host:port, read
// live on the primary at that moment (never from the ServerMonitor, rebuilt at every
// reload). Tested on MariaDB 12.3 (#1933): a CA that did not sign the primary's
// certificate cuts the channel (error 2026), with or without certificate verification;
// a primary on its auto-generated certificate (11.4+) is verified through the
// replication password with no CA.
//   - Primary unreachable: nothing named (the channel keeps what it has).
//   - Primary without TLS and replication-use-ssl off: MASTER_SSL=0, an 11.4+ replica
//     would otherwise default to TLS and not connect (MDEV-35584).
//   - Primary on its auto-generated certificate: the CA is emptied.
//   - Primary on a configured certificate, with replication-use-ssl: the CA is named
//     from replication-ssl-ca, else the CA shipped on a provisioned cluster with the ssl
//     tag, else the replica's own ssl_ca when it is the primary's too (an absolute
//     path: a relative one is each node's own datadir file, MySQL's auto-generated
//     ca.pem, and empties the CA, #2218); otherwise the channel keeps its CA (one an
//     operator set stays).
func (server *ServerMonitor) ReplicationTLSFor(host, port string, useSSL bool) ReplicationTLS {
	cluster := server.ClusterGroup
	if cluster == nil || cluster.Conf == nil || server.DBVersion == nil || server.DBVersion.IsPostgreSQL() {
		return ReplicationTLS{}
	}
	primary := cluster.GetServerFromURL(host + ":" + port)
	if primary == nil || primary.DBVersion == nil {
		return ReplicationTLS{}
	}
	cert, ok := primary.liveVariable("SSL_CERT")
	if !ok {
		return ReplicationTLS{}
	}
	if !cert.Valid || cert.String == "" {
		// No configured certificate: an 11.4+ MariaDB generates one, an older server
		// (or one with TLS disabled) has none.
		if haveSSL, ok := primary.liveVariable("HAVE_SSL"); ok && haveSSL.Valid && !strings.EqualFold(haveSSL.String, "YES") {
			if useSSL {
				// replication-use-ssl asks for TLS the primary cannot give: the channel will
				// not connect, the replication error (and WARN0236) surfaces it.
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn,
					"Replication TLS of %s towards %s:%s: replication-use-ssl is on but the primary has no TLS (have_ssl %s)", server.URL, host, port, haveSSL.String)
			}
			return ReplicationTLS{SSLOff: !useSSL}
		}
		return ReplicationTLS{ClearCA: primary.DBVersion.IsMariaDB() && primary.DBVersion.GreaterEqual("11.4")}
	}
	if !useSSL {
		return ReplicationTLS{}
	}
	if cluster.Conf.ReplicationSSLCa != "" {
		return ReplicationTLS{CA: cluster.Conf.ReplicationSSLCa}
	}
	// Only the orchestrators that deploy the configurator's init bundle ship the CA at
	// that path; on-premise and local servers carry their own certificates.
	if cluster.serviceOrchestrator().Traits().IsContainer {
		if cluster.Configurator.HaveTag(configurator.TypeDB, "ssl") {
			return ReplicationTLS{CA: ReplicationSSLCaProvisioned}
		}
	}
	if ca, ok := server.liveVariable("SSL_CA"); ok && ca.String != "" {
		// A relative CA is a file in each node's own datadir: MySQL's auto_generate_certs
		// gives every node its own ca.pem under that one name, so an equal name proves
		// nothing about who signed the primary's certificate (error 2026, #2218). The
		// channel gets no CA, as for an auto-generated MariaDB certificate.
		if !filepath.IsAbs(ca.String) {
			return ReplicationTLS{ClearCA: true}
		}
		if pca, ok := primary.liveVariable("SSL_CA"); ok && pca.String == ca.String {
			return ReplicationTLS{CA: ca.String}
		}
	}
	return ReplicationTLS{}
}

// liveVariable reads a global variable on the server's connection now: ok false when it
// could not be read (no server, no connection, a failed query), Valid false when NULL.
func (server *ServerMonitor) liveVariable(name string) (sql.NullString, bool) {
	if server == nil || server.Conn == nil || server.DBVersion == nil || server.DBVersion.IsPostgreSQL() {
		return sql.NullString{}, false
	}
	v, _, err := dbhelper.GetVariableByNameNullable(server.Conn, name, server.DBVersion)
	if err != nil {
		if cluster := server.ClusterGroup; cluster != nil && cluster.Conf != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg,
				"Replication TLS: %s not readable on %s: %s", name, server.URL, err)
		}
		return sql.NullString{}, false
	}
	return v, true
}
