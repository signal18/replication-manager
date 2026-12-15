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
	"github.com/signal18/replication-manager/cluster/configurator"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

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

// pinFailedOnPeerCrash pins the old master of the arbitration peer's last election Failed, its state and
// its previous state, on the active that keeps the peer's crash (materializePeerCrash). The pin holds until
// the server answers (setSuspectUnlessPinned): that answer is the Failed->up edge of the server check, where
// the active fences it read-only and starts its rejoin under the elected master with the peer's crash,
// however soon it comes back (#2612). Before, the next failed check, its failure count below
// failover-falsepositive-ping-counter in a restarted process, set it Suspect again, and an old master back
// within seconds stayed StandAlone and writable, never rejoined.
//
// The flag is set first: a failed check running meanwhile (the end-of-split path runs next to the checks) finds
// it set and leaves the state Failed; the designation path runs once the checks of the pass are done.
func (server *ServerMonitor) pinFailedOnPeerCrash() {
	server.peerCrashPin.Store(true)
	server.SetState(stateFailed)
	server.SetPrevState(stateFailed)
}

// consumePeerCrashPin ends the pin at the server's Failed->up edge on the active, which has just fenced it
// read-only and started its rejoin (or logged why not): from then on the rejoin's own states report, and a
// later failed check of the server is a failed check like any other (#2612). A standby keeps nothing to
// consume: it is never pinned.
func (server *ServerMonitor) consumePeerCrashPin() {
	if server.ClusterGroup != nil && server.ClusterGroup.IsActive() {
		server.peerCrashPin.Store(false)
	}
}

// setSuspectUnlessPinned is the Suspect state of a failed check below the failure count, except for a server
// pinned Failed on the peer's election (pinFailedOnPeerCrash): it stays Failed until it answers (#2612).
func (server *ServerMonitor) setSuspectUnlessPinned() {
	if server.peerCrashPin.Load() {
		return
	}
	server.SetState(stateSuspect)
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
	if server.Conn == nil {
		return "", errNoServerConn
	}
	logs, err := server.setReadOnlyOn(server.Conn, server.IsReadOnly())
	if err == nil && server.IsPostgreSQLHost() {
		server.HaveReadOnly = true
	}
	return logs, err
}

// setReadOnlyOn sets the server read-only through conn: SetReadOnly passes its pool, the fence of the old
// master of the peer's election (fencePeerCrashPin) the connection of the check that sees it up. known is
// what the last collection read (IsReadOnly): a server known read-only gets no read_only statement. The
// statements run are returned, for the SQL log (they were lost to a shadowed variable on success). The
// cached variables are left to the collection.
func (server *ServerMonitor) setReadOnlyOn(conn *sqlx.DB, known bool) (string, error) {
	cluster := server.ClusterGroup
	if server.IsPostgreSQLHost() {
		// PostgreSQL's read_only is default_transaction_read_only, set live for every
		// session (a standby in recovery is read-only by nature and needs nothing)
		if known {
			return "", nil
		}
		return dbhelper.PostgresSetDefaultReadOnly(conn, true)
	}
	var run []string
	if !known {
		query, err := dbhelper.SetReadOnly(conn, true)
		run = append(run, query)
		if err != nil {
			return strings.Join(run, "; "), err
		}
	}
	if server.HasSuperReadOnlyCapability() && cluster.Conf.SuperReadOnly {
		query, err := dbhelper.SetSuperReadOnly(conn, true)
		run = append(run, query)
		if err != nil {
			return strings.Join(run, "; "), err
		}
	}
	return strings.Join(run, "; "), nil
}

// peerCrashFenceDue: the server is the old master of the arbitration peer's last election, pinned Failed by this
// active (pinFailedOnPeerCrash), and its fence is due when it answers (fencePeerCrashPin). The gates are those of
// the fence of any server back from Failed (Ping), without the discovered topology and the known master: a
// restarted active in a cluster whose only replica is the old master has an ERROR state (ERR00010) in every pass
// until the old master replicates again, so it is never discovered, and the elected master is the pin's (#2612).
// Never on a standby: it writes nothing (#2544).
func (server *ServerMonitor) peerCrashFenceDue() bool {
	cluster := server.ClusterGroup
	return cluster != nil && server.peerCrashPin.Load() && cluster.IsActive() && cluster.Conf.ReadOnly && !cluster.Conf.ActivePassive &&
		!server.HaveWsrep && !server.IsIgnoredReadonly() && !cluster.IsInFailover() && !cluster.IsActiveStagingServer(server)
}

// peerCrashFenceDueAtAnswer: the fence is due (peerCrashFenceDue) and this answer is the first one, the previous
// check of the server having failed or only assigned its pool (lastCheck, read before this check stores its own):
// the server check fences it then, before anything else (Ping). A pinned server read since is not fenced again by
// each check: its Failed->up edge, at its first full check, ends the pin.
func (server *ServerMonitor) peerCrashFenceDueAtAnswer() bool {
	return server.lastCheck.Load() != serverCheckRead && server.peerCrashFenceDue()
}

// fencePeerCrashPin sets read-only the old master of the arbitration peer's last election through conn: the
// connection of the check that sees it up, at its first answer and before anything else of that check (Ping), or
// its pool when the pin finds it answering already (materializePeerCrash). Its rejoin follows, at the Failed->up
// edge of the check. The statement is sent whatever the cached variables say: they predate the server's restart.
// The caller checks peerCrashFenceDue.
func (server *ServerMonitor) fencePeerCrashPin(conn *sqlx.DB, when string) {
	cluster := server.ClusterGroup
	if conn == nil {
		return
	}
	query, err := server.setReadOnlyOn(conn, false)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Could not fence %s read-only %s (%s): %s; fenced at its next answer", server.URL, when, query, err)
		return
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Fenced %s read-only %s (%s): the old master of the arbitration peer's last election", server.URL, when, query)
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
	if _, err := conn.Exec("FLUSH TABLES WITH READ LOCK"); err != nil {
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
		if cluster.Conf.TunnelHost != "" {
			dsn += "tcp(127.0.0.1:" + server.TunnelPort + ")/" + params
		} else if server.Host != "" {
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
	previous := server.IsReseeding
	server.IsReseeding = value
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
	server.reseedMutex.Lock()
	defer server.reseedMutex.Unlock()

	if server.IsReseeding != "" {
		return false, server.IsReseeding
	}

	server.IsReseeding = task
	server.physicalJobDispatched.Store(false) // a new reseed: its backup is not streamed yet
	server.clearRestoreKeptTables()           // WARN0280 was about the previous restore
	return true, ""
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
	switch cluster.GetOrchestrator() {
	case config.ConstOrchestratorOpenSVC, config.ConstOrchestratorKubernetes:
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
