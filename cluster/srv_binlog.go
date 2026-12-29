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
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-mysql-org/go-mysql/mysql"
	"github.com/go-mysql-org/go-mysql/replication"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/backupmgr"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/misc"
	"github.com/signal18/replication-manager/utils/s18log"
	"github.com/signal18/replication-manager/utils/state"
)

// isMySQLError3159 reports whether err is MySQL/MariaDB error 3159
// (Connections using insecure transport prohibited; require_secure_transport=ON).
func isMySQLError3159(err error) bool {
	if e, ok := err.(*mysql.MyError); ok {
		return e.Code == 3159
	}
	return false
}

// binlogSyncerTLSConfig returns the TLS config for BinlogSyncerConfig.
// Returns cluster.tlsconf when full cert material is available, a minimal
// skip-verify config when the server auto-detected require_secure_transport=ON,
// or nil when plain-text is fine.
func (server *ServerMonitor) binlogSyncerTLSConfig() *tls.Config {
	cluster := server.ClusterGroup
	if cluster.HaveDBTLSCert {
		return cluster.tlsconf
	}
	if server.ForceTLSSkipVerify {
		return &tls.Config{InsecureSkipVerify: true}
	}
	return nil
}

// newSafeBinlogSyncer is the only place cluster code may call
// replication.NewBinlogSyncer directly; every call site in this file must go
// through it (enforced by TestBinlogSyncerConstructionOnlyThroughSafeWrapper
// in srv_binlog_test.go).
//
// go-mysql's NewBinlogSyncer calls Logger.Fatal(...) synchronously on
// ServerID==0, and BinlogSyncerLogger.Fatal panics with s18log.FatalError
// rather than calling os.Exit(1) precisely so this constructor can recover
// from it. The replica server-id pool (cluster_binlog_serverid.go) already refuses a
// zero base, so ServerID==0 never reaches
// this call in normal operation; this recover is defense in depth for a
// validation gap, a future call site that forgets it, or a future go-mysql
// version that fails closed somewhere else in the constructor.
//
// Recovery policy: this narrow boundary recovers ALL panics from the
// constructor call, not just *FatalError, and always returns an error instead
// — a single bad binlog syncer must never exit the process or affect other
// clusters. Every recovery is force-logged at Error level with the panic
// value and a stack trace via cfg.Logger.Recovered, regardless of what level
// the caller that receives the returned error chooses to log it at, so this
// specific failure mode is never silently downgraded to Debug.
func newSafeBinlogSyncer(cfg replication.BinlogSyncerConfig) (syncer *replication.BinlogSyncer, err error) {
	defer func() {
		if r := recover(); r != nil {
			syncer = nil
			if fe, ok := r.(*s18log.FatalError); ok {
				err = fmt.Errorf("binlog syncer construction failed: %w", fe)
			} else {
				err = fmt.Errorf("binlog syncer construction panicked: %v", r)
			}
			if l, ok := cfg.Logger.(*s18log.BinlogSyncerLogger); ok {
				l.Recovered(fmt.Sprintf("recovered from panic constructing binlog syncer: %v\n%s", r, debug.Stack()))
			}
		}
	}()
	return replication.NewBinlogSyncer(cfg), nil
}

func (server *ServerMonitor) RefreshBinaryLogs() error {
	var err error
	cluster := server.ClusterGroup
	var writeMeta bool

	//Don't check binlog of the ignored servers
	if server.IsIgnored() {
		err = errors.New("Server is ignored")
		return err
	}

	// PostgreSQL has no binary logs: nothing to list, and no ERR00014 to raise for it
	if server.DBVersion != nil && server.DBVersion.IsPostgreSQL() {
		return nil
	}

	if server.IsRefreshingBinlog {
		return errors.New("Server is refreshing binlogs")
	}

	server.SetInRefreshBinlog(true)
	defer server.SetInRefreshBinlog(false)

	var oldmeta = make(map[string]dbhelper.BinaryLogMetadata)
	if server.BinaryLogFilesCount == 0 {
		oldmeta, _ = server.ReadLocalBinaryLogMetadata()
	}

	count, oldest, trimmed, _, err := dbhelper.GetBinaryLogs(server.Conn, server.DBVersion, server.BinaryLogFiles)
	if err != nil {
		cluster.SetState("ERR00014", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["ERR00014"], server.URL, err), ErrFrom: "BINLOG", ServerUrl: server.URL})
	}

	if len(trimmed) > 0 {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPurge, config.LvlInfo, "Remove purged binlog from binlog metadata on %s: %s", server.Host+":"+server.Port, strings.Join(trimmed, ","))
	}

	if count > 0 {
		if server.BinaryLogFilesCount != count {
			server.BinaryLogFilesCount = count
			writeMeta = true
		}
		if server.BinaryLogFileOldest != oldest {
			server.BinaryLogFileOldest = oldest
			writeMeta = true
		}
		go server.RefreshBinlogMetadata(oldmeta, writeMeta)
	}

	return err
}

func (server *ServerMonitor) WaitForRefresh() {
	// Wait for binlog refreshed
	waitbinlog := true
	for waitbinlog {
		// Try to refresh if not refreshed
		err := server.RefreshBinaryLogs()
		if err != nil && err.Error() == "Server is refreshing binlogs" {
			time.Sleep(time.Second)
		} else {
			waitbinlog = false
		}
	}
}

func (server *ServerMonitor) RefreshBinlogMetaGoMySQL(meta *dbhelper.BinaryLogMetadata) error {
	var err error
	cluster := server.ClusterGroup
	port, _ := strconv.Atoi(server.Port)

	serverID, release, err := cluster.binlogServerIDPool().Acquire("binlog-meta")
	if err != nil {
		return err
	}
	defer release()

	cfg := replication.BinlogSyncerConfig{
		ServerID: serverID,
		Flavor:   server.DBVersion.Flavor,
		Host:     server.Host,
		Port:     uint16(port),
		User:     server.User,
		Password: server.Pass,
		Logger:   s18log.NewBinlogSyncerLogger(cluster, server.URL, "binlog-meta", config.ConstLogModPurge),
	}

	cfg.TLSConfig = server.binlogSyncerTLSConfig()

	syncer, err := newSafeBinlogSyncer(cfg)
	if err != nil {
		return err
	}
	defer syncer.Close()

	streamer, err := syncer.StartSync(mysql.Position{Name: meta.Filename, Pos: 0})
	if err != nil {
		return err
	}

	for {
		ctx, cancel := context.WithTimeout(context.Background(), time.Duration(cluster.Conf.MonitoringQueryTimeout)*time.Millisecond)
		ev, err := streamer.GetEvent(ctx)
		cancel()

		if err == context.DeadlineExceeded {
			// meet timeout
			return err
		}

		if ev != nil && ev.Header.EventType == replication.FORMAT_DESCRIPTION_EVENT {
			meta.Start = int64(ev.Header.Timestamp)
			ts := time.Unix(meta.Start, 0)
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPurge, config.LvlInfo, "Refreshed oldest timestamp on %s - %s: %s", server.Host+":"+server.Port, meta.Filename, ts.String())
			//Only update once for oldest binlog timestamp
			return nil
		}

		if err != nil {
			return err
		}
	}
}

func (server *ServerMonitor) RefreshBinlogMetaMySQL(meta *dbhelper.BinaryLogMetadata) error {
	var err error
	cluster := server.ClusterGroup
	serverID, release, err := cluster.binlogServerIDPool().Acquire("binlog-meta")
	if err != nil {
		return err
	}
	defer release()
	binsrvid := strconv.FormatUint(uint64(serverID), 10)

	if _, err := os.Stat(cluster.GetMysqlBinlogPath()); os.IsNotExist(err) {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "File does not exist %s", cluster.GetMysqlBinlogPath())
		return err
	}

	events, _, err := dbhelper.GetBinlogFormatDesc(server.Conn, meta.Filename)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPurge, config.LvlDbg, "Error while getting binlog events from oldest master binlog: %s. Err: %s", meta.Filename, err.Error())
		return err
	}

	for _, ev := range events {
		startpos := fmt.Sprintf("%d", ev.Pos)
		endpos := fmt.Sprintf("%d", ev.End_log_pos)

		binlogArgs := append(cluster.GetBinlogCredentials(server), server.GetSSLClientParam("client-binlog")...)
		binlogArgs = append(binlogArgs, "--read-from-remote-server", "--server-id="+binsrvid, "--start-position="+startpos, "--stop-position="+endpos, meta.Filename)
		mysqlbinlogcmd := exec.Command(cluster.GetMysqlBinlogPath(), misc.RemoveEmptyString(binlogArgs)...)

		result, err := mysqlbinlogcmd.Output()
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPurge, config.LvlDbg, "Error while extracting timestamp from oldest master binlog: %s. Err: %s", meta.Filename, err.Error())
			return err
		}

		ts, err := server.GetTimestampUsingRegex(string(result))
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPurge, config.LvlDbg, "%s. Host: %s - %s", err.Error(), server.Host+":"+server.Port, meta.Filename)
			return err
		}

		meta.Start = ts
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPurge, config.LvlInfo, "Refreshed oldest timestamp on binary log %s - %s : %s", server.Host+":"+server.Port, meta.Filename, time.Unix(ts, 0).String())

	}

	return err
}

func (server *ServerMonitor) RefreshBinlogMetadata(oldmetamap map[string]dbhelper.BinaryLogMetadata, forceWriteMeta bool) error {
	var err error
	var modified bool
	cluster := server.ClusterGroup

	if server.IsRefreshingBinlogMeta {
		return errors.New("Server is refreshing binlogs meta")
	}

	server.SetInRefreshBinlogMeta(true)
	defer server.SetInRefreshBinlogMeta(false)

	server.BinaryLogFiles.Range(func(k, v any) bool {
		err = nil
		meta := v.(*dbhelper.BinaryLogMetadata)
		readbinlog := true
		if meta.Source == "" {
			meta.Source = server.URL
			modified = true
		}

		if meta.Start == 0 {
			if old, ok := oldmetamap[k.(string)]; ok {
				if old.Start > 0 {
					meta.Start = old.Start
					readbinlog = false
				}
			}

			if readbinlog {
				if cluster.Conf.BinlogParseMode == config.ConstBackupBinlogTypeGoMySQL {
					err = server.RefreshBinlogMetaGoMySQL(meta)
				} else {
					err = server.RefreshBinlogMetaMySQL(meta)
				}
			}

			if err == nil {
				modified = true
			}
		}
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPurge, config.LvlDbg, "%s. Host: %s - %s", err.Error(), server.Host+":"+server.Port, meta.Filename)
		}

		return true
	})
	if start := server.oldestBinlogStart(); start > 0 {
		server.BinaryLogOldestTimestamp = start
	}

	if modified || forceWriteMeta {
		server.WriteNodeBinlogMetadata()
	}

	return err
}

// oldestBinlogStart is the start of the server's oldest binlog, read from its metadata, 0 when
// not read yet. The replica purge goes to the master's: since the per-file metadata (Aug
// 2024) BinaryLogOldestTimestamp was never set, and no replica was ever purged.
func (server *ServerMonitor) oldestBinlogStart() int64 {
	if server.BinaryLogFiles == nil || server.BinaryLogFileOldest == "" {
		return 0
	}
	if meta := server.BinaryLogFiles.Get(server.BinaryLogFileOldest); meta != nil {
		return meta.Start
	}
	return 0
}

// This process is detached so it will not blocking if waiting
func (server *ServerMonitor) CheckBinaryLogs(force bool) error {
	cluster := server.ClusterGroup
	var err error

	//Don't check binlog of the ignored servers
	if server.IsIgnored() {
		err = errors.New("Server is ignored")
		return err
	}
	// PostgreSQL has no binary log: its transaction log archive is the WAL archive shipped
	// by its jobs sidecar (srv_wal_archive.go). The binlog purge parsed "" as a binlog
	// name and crashed the process (preprod, 2026-10-06).
	if server.IsPostgreSQLHost() {
		return nil
	}

	if server.BinaryLogFilesCount == 0 {
		server.WaitForRefresh()
	}

	// If log has been rotated
	if (server.BinaryLogFilePrevious != "" && server.BinaryLogFilePrevious != server.BinaryLogFile) || force {
		// Always running, triggered by binlog rotation
		if cluster.Conf.BinlogRotationScript != "" && server.IsMaster() {
			cluster.BinlogRotationScript(server)
		}

		// the binlog closed is queued: the server's worker copies it, then runs the catch-up,
		// once no backup, snapshot or failover runs; the check never waits (#2091)
		if cluster.Conf.BackupBinlogs {
			server.queueBinlogCopy(server.BinaryLogFilePrevious)
		}

		server.RefreshBinaryLogs()
		// a restore with the binary log on keeps one binlog: it pauses until its replicas read
		// the rotated one, purged then (#2124)
		server.pauseLogicalRestoreOnBinlogRotation()
	} else {
		nodebinlogcount, err := dbhelper.CountBinaryLogs(server.Conn, server.DBVersion)
		if err != nil {
			return err
		}

		if server.BinaryLogFilesCount != nodebinlogcount {
			server.RefreshBinaryLogs()
		}
	}

	server.BinaryLogFilePrevious = server.BinaryLogFile

	// under the dynamic config the plan's max_binlog_total_size is set live, force-binlog-purge
	// or not: it was only written in the rendered config, and a running server kept no limit
	// (dev3 2026-10-22: 0 on the primary, 30G on a replica, a 9G plan) (#2142)
	if cluster.Conf.ProvDBApplyDynamicConfig && !cluster.Conf.ForceBinlogPurge && server.IsMariaDB() && server.DBVersion.GreaterEqual("11.4") && !server.restoreHoldsBinlogTotalSize.Load() {
		if err := server.SetMaxBinlogTotalSize(); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPurge, config.LvlWarn, err.Error())
		}
	}

	if cluster.Conf.ForceBinlogPurge && !server.DBVersion.IsPostgreSQL() {
		if cluster.IsInFailover() {
			err = errors.New("Cancel job purge slave binlog during failover")
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPurge, config.LvlDbg, err.Error())
			return err
		}

		if server.IsBackingUpBinaryLog {
			err = errors.New("Server is backing up binlogs")
			return err
		}
		go server.ForcePurgeBinlogs()
	}

	return err
}

func (server *ServerMonitor) ForcePurgeBinlogs() {
	cluster := server.ClusterGroup
	isMaster := server.IsMaster()

	if server.IsPurgingBinlog() {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPurge, config.LvlDbg, "Server is is waiting for previous binlog purge to finish")
		return
	}

	sizeLimit, masterJob, replicaJob := server.binlogPurgeJobs(isMaster)
	// max_binlog_total_size: the plan's under the dynamic config, else the binlog budget
	// (binlogTotalSizeTarget); a restore with the binary log on holds it while it runs (#2124);
	// the replica job runs either way: MariaDB never purges a replica by that size
	if sizeLimit && !server.restoreHoldsBinlogTotalSize.Load() {
		err := server.SetMaxBinlogTotalSize()
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPurge, config.LvlWarn, err.Error())
		}
	}
	if masterJob {
		go server.JobBinlogPurgeMaster()
	}
	if replicaJob {
		go server.JobBinlogPurgeSlave()
	}
}

// binlogPurgeJobs says how ForcePurgeBinlogs purges this server's binlogs: MariaDB 11.4 and
// up by max_binlog_total_size, older ones by the master job. A replica is purged by the
// replica job in both cases, to the master's oldest binlog: MariaDB purges by
// max_binlog_total_size only while slave_connections_needed_for_purge replicas (1 by
// default) are connected to the server, and nothing replicates from a replica, so its
// binlogs grew until the data disk was full and the database crashed (dev3, 2026-10-21).
func (server *ServerMonitor) binlogPurgeJobs(isMaster bool) (sizeLimit, masterJob, replicaJob bool) {
	cluster := server.ClusterGroup
	sizeLimit = server.IsMariaDB() && server.DBVersion.GreaterEqual("11.4")
	masterJob = !sizeLimit && isMaster && server.BinaryLogFilesCount > 2
	replicaJob = !isMaster && server.BinaryLogFilesCount > 2 && cluster.Conf.ForceBinlogPurgeReplicas && server.HaveBinlogSlaveUpdates && !cluster.StateMachine.CurState.Search("WARN0107") && !server.IsIgnored()
	return sizeLimit, masterJob, replicaJob
}

func (server *ServerMonitor) SetIsPurgingBinlog(value bool) {
	server.InPurgingBinaryLog = value
}

func (server *ServerMonitor) GetTimestampUsingRegex(str string) (int64, error) {
	var regex, err = regexp.Compile(`[0-9]{6}[ ]{1,2}[0-9:]{7,8}`)
	if err != nil {
		return 0, errors.New("Incorrect regexp.")
	}

	//Get First Timestamp From Binlog Format Desc and remove multiple space
	strin := strings.ReplaceAll(regex.FindString(str), "  ", " ")
	if strin == "" {
		return 0, errors.New("Timestamp not found on binlog")
	}

	strout := strings.Split(strin, " ")

	dt := strout[0]
	yy, err := strconv.Atoi(dt[:2])
	if err != nil {
		return 0, errors.New("Failed to parse year")
	}
	mm, err := strconv.Atoi(dt[2:4])
	if err != nil {
		return 0, errors.New("Failed to parse month")
	}
	dd, err := strconv.Atoi(dt[4:])
	if err != nil {
		return 0, errors.New("Failed to parse date of month")
	}

	tm := strings.Split(strout[1], ":")
	hr, err := strconv.Atoi(tm[0])
	if err != nil {
		return 0, errors.New("Failed to parse hour")
	}
	min, err := strconv.Atoi(tm[1])
	if err != nil {
		return 0, errors.New("Failed to parse minute")
	}
	sec, err := strconv.Atoi(tm[2])
	if err != nil {
		return 0, errors.New("Failed to parse second")
	}

	//4 digit hack
	now := time.Now()
	twodigit, _ := strconv.Atoi(now.Format("06"))
	yy = (now.Year() - twodigit) + yy

	//4 digit hack prevent wrong year
	if yy > now.Year() {
		yy = yy - 100
	}

	return time.Date(yy, time.Month(mm), dd, hr, min, sec, 0, time.Local).Unix(), nil
}

func (server *ServerMonitor) SetMaxBinlogTotalSize() error {
	// the plan's under the dynamic config, else the binlog budget (srv_binlog_budget.go), never
	// under the binlogs still queued for copy (binlogCopyHold)
	target, _ := server.binlogTotalSizeTarget()
	if hold := server.binlogCopyHold(); hold > target {
		target = hold
	}
	totalsize := int(target)
	if server.IsMariaDB() && server.DBVersion.GreaterEqual("11.4") { //Only MariaDB v.11.4 and up
		v, ok := server.Variables.CheckAndGet("MAX_BINLOG_TOTAL_SIZE")
		if !ok {
			return errors.New("Variable max_binlog_total_size not found")
		}

		size, err := strconv.Atoi(v)
		if err != nil {
			return err
		} else {
			if size != totalsize {
				_, err := dbhelper.SetMaxBinlogTotalSize(server.Conn, totalsize)
				if err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (server *ServerMonitor) JobBinlogPurgeMaster() {
	cluster := server.GetCluster()

	//Refresh slaves replication positions
	cluster.CheckSlavesReplicationsPurge()

	if cluster.SlavesConnected <= cluster.Conf.ForceBinlogPurgeMinReplica {
		if !cluster.StateMachine.CurState.Search("WARN0106") {
			cluster.SetState("WARN0106", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0106"], cluster.Conf.ForceBinlogPurgeMinReplica), ErrFrom: "PURGE", ServerUrl: server.URL})
		}
		return
	}

	if server.BinaryLogFilesCount == 0 {
		server.WaitForRefresh()
	}

	//Block multiple purge
	if server.IsPurgingBinlog() {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPurge, config.LvlDbg, "Master is waiting for previous binlog purge to finish")
		return
	}

	server.SetIsPurgingBinlog(true)
	defer server.SetIsPurgingBinlog(false)

	if cluster.IsInFailover() {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPurge, config.LvlDbg, "Cancel job purge binlog during failover")
		return
	}
	if !cluster.Conf.ForceBinlogPurge {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPurge, config.LvlDbg, "Purge binlog not enabled")
		return
	}

	if !server.IsMaster() {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPurge, config.LvlDbg, "Purge only master binlog")
		return
	}

	parts := strings.Split(server.BinaryLogFile, ".")
	last := len(parts) - 1
	prefix := strings.Join(parts[:last], ".")
	suffix, _ := strconv.Atoi(parts[last])

	if cluster.SlavesOldestMasterFile.Prefix != prefix {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPurge, config.LvlDbg, "Purge cancelled, master binlog file has different prefix")
		return
	}

	if suffix < cluster.SlavesOldestMasterFile.Suffix {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPurge, config.LvlDbg, "Purge cancelled because of inconsistency, slaves master filename is bigger than master binlog")
		return
	}

	//Purge binlog on restore
	if cluster.Conf.ForceBinlogPurgeOnRestore && server.HasAnyReseedingState() {

		filename := fmt.Sprintf("%s.%06d", cluster.SlavesOldestMasterFile.Prefix, cluster.SlavesOldestMasterFile.Suffix-1)
		//Only purge if master has more than 2 files
		if server.BinaryLogFilesCount > 2 && server.BinaryLogFileOldest < filename {
			server.PurgeBinlogTo(filename)
			server.RefreshBinaryLogs()
		}

		//Not needed to continue, since this only retain last two binlogs
		return
	}

	/**
	* The binlogs beyond the binlog budget (force-binlog-purge-total-size, else the disk's) are purged
	 **/
	if limit, _ := server.binlogTotalSizeTarget(); limit > 0 {
		var totalSize, maxSize uint = 0, uint(limit)
		var until = ""

		// DESC for setting the boundary
		binlogs := server.BinaryLogFiles.GetKeysDesc()
		for _, fname := range binlogs {
			meta := server.BinaryLogFiles.Get(fname)
			if meta == nil {
				// Exit on invalid binlog
				return
			}
			totalSize = totalSize + meta.Size
			if totalSize > maxSize {
				break
			}

			until = meta.Filename
		}

		if until != "" {
			// ASC for purging oldest
			binlogs := server.BinaryLogFiles.GetKeys()
			slavesMasterFile := fmt.Sprintf("%s.%06d", cluster.SlavesOldestMasterFile.Prefix, cluster.SlavesOldestMasterFile.Suffix)
			if until > slavesMasterFile {
				until = slavesMasterFile
				cluster.SetState("WARN0107", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0107"], cluster.SlavesOldestMasterFile.Prefix, cluster.SlavesOldestMasterFile.Suffix), ErrFrom: "CHECK", ServerUrl: server.URL})
			}

			idxUntil := slices.Index(binlogs, until)

			if idxUntil == -1 {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPurge, config.LvlDbg, "Purge cancelled because of inconsistency, binlog filename %s not found.", until)
				return
			}

			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPurge, config.LvlInfo, "Purging binlog of %s until %s. ", server.URL, until)
			server.PurgeBinlogTo(until)
			server.RefreshBinaryLogs()
		}
	} else {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPurge, config.LvlDbg, "Cancel job purge due to no total size")
	}

}

func (server *ServerMonitor) PurgeBinlogTo(filename string) {
	cluster := server.ClusterGroup
	// a binlog still to copy into the backup directory is kept (#2091)
	if pending := server.oldestPendingBinlogCopy(); pending != "" && filename > pending {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPurge, config.LvlInfo, "Purge of the binlogs of %s held at %s, still to copy into the backup directory (asked up to %s)", server.URL, pending, filename)
		filename = pending
	}
	//Check if file exists
	if _, ok := server.BinaryLogFiles.CheckAndGet(filename); ok {
		_, err := dbhelper.PurgeBinlogTo(server.Conn, server.DBVersion, filename)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPurge, config.LvlWarn, "Error purging binlog of %s,%s : %s", server.URL, filename, err.Error())
		} else {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPurge, config.LvlInfo, "[%s] Executed PURGE BINLOG TO %s", server.URL, filename)
		}
	} else {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPurge, config.LvlDbg, "Binlog filename not found on %s: %s", server.URL, filename)
	}
}

func (server *ServerMonitor) JobBinlogPurgeSlave() {
	cluster := server.GetCluster()
	master := cluster.GetMaster()

	//Only purge when master is valid
	if master != nil && master.Host == server.GetReplicationMasterHost() {
		if server.IsPurgingBinlog() {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPurge, config.LvlDbg, "Server is waiting for previous binlog purge to finish")
			return
		}

		server.SetIsPurgingBinlog(true)
		defer server.SetIsPurgingBinlog(false)

		//Only purge if slave connected and status is slave or slave late
		if server.State != stateSlave && server.State != stateSlaveLate {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPurge, config.LvlDbg, "Can not purge. Only connected slave is allowed to purge binlog")
			return
		}

		//Purge slaves to oldest master binlog timestamp and skip if slave only has 2 binary logs file left (Current Binlog and Prev Binlog)
		if server.BinaryLogOldestTimestamp > 0 && master.BinaryLogOldestTimestamp > server.BinaryLogPurgeBefore && server.BinaryLogFilesCount > 2 {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPurge, config.LvlInfo, "Purging slave binlog of %s from %s until oldest timestamp on master: %s", server.URL, time.Unix(server.BinaryLogOldestTimestamp, 0).String(), time.Unix(master.BinaryLogOldestTimestamp, 0).String())
			q, err := dbhelper.PurgeBinlogBefore(server.Conn, master.BinaryLogOldestTimestamp)
			if err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPurge, config.LvlDbg, "Error purging binlog of %s : %s", server.URL, err.Error())
			} else {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPurge, config.LvlDbg, "Executed query: %s", q)
			}
			server.BinaryLogPurgeBefore = master.BinaryLogOldestTimestamp
			server.RefreshBinaryLogs()
		}
	}
}

func (server *ServerMonitor) ReadLocalBinaryLogMetadata() (map[string]dbhelper.BinaryLogMetadata, error) {
	filename := server.GetDatabaseBasedir() + "/binary-logs.meta.json"
	_, err := os.Stat(filename)
	if err != nil {
		return nil, err
	}

	file, err := os.Open(filename)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	meta := make(map[string]dbhelper.BinaryLogMetadata)
	err = json.NewDecoder(file).Decode(&meta)
	if err != nil {
		return nil, err
	}

	return meta, nil
}

func (server *ServerMonitor) WriteNodeBinlogMetadata() {
	cluster := server.GetCluster()
	filename := server.GetDatabaseBasedir() + "/binary-logs.meta.json"

	bjson, err := server.BinaryLogFiles.MarshalIndent("", "\t")
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Failed to marshall metadata for binary logs in %s: %s", server.URL, err.Error())
	}

	info := "Created metadata for binary logs on %s"
	if _, err := os.Stat(filename); err == nil {
		info = "Updated metadata for binary logs on %s"
	}

	err = os.WriteFile(filename, bjson, 0644)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Failed to write metadata for binary logs in %s: %s", server.URL, err.Error())
	} else {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, info, server.URL)
	}
}

func (server *ServerMonitor) ReadBinlogBackupDirGoMySQL(meta *dbhelper.BinaryLogMetadata) error {
	var err error
	parser := replication.NewBinlogParser()

	file, err := os.Open(server.GetMyBackupDirectory() + "/" + meta.Filename)
	if err != nil {
		return err
	}
	defer file.Close()

	//Binary logs start at 4
	file.Seek(4, io.SeekStart)

	_, err = parser.ParseSingleEvent(file, func(e *replication.BinlogEvent) error {
		// Check if the event is FORMAT_DESCRIPTION_EVENT
		if e.Header.EventType == replication.FORMAT_DESCRIPTION_EVENT {
			meta.Start = int64(e.Header.Timestamp)
		}
		return nil
	})

	return err
}

func (server *ServerMonitor) GenerateBinlogFromBackupDir(metamap *map[string]dbhelper.BinaryLogMetadata) error {
	prefix := strings.Split(server.BinaryLogFile, ".")[0]

	files, err := os.ReadDir(server.GetMyBackupDirectory())
	if err != nil {
		return err
	}

	for _, file := range files {
		fname := file.Name()
		if isBackupIntegritySidecar(fname) {
			continue
		}
		// Skip encrypted binlog artifacts: their bytes are ciphertext,
		// not a parseable binlog stream, and ReadBinlogBackupDirGoMySQL would
		// otherwise abort this whole reconstruction on the first one hit.
		if isEncryptedArtifactSuffix(fname) {
			continue
		}
		if strings.HasPrefix(fname, prefix) {
			finfo, _ := file.Info()
			meta := dbhelper.BinaryLogMetadata{
				Source:   server.URL,
				Filename: fname,
				Size:     uint(finfo.Size()),
			}
			err := server.ReadBinlogBackupDirGoMySQL(&meta)
			if meta.Start > 0 {
				(*metamap)[fname] = meta
			} else {
				return err
			}
		}
	}

	return nil
}

func (server *ServerMonitor) WriteBackupBinlogMetadata() {
	cluster := server.GetCluster()
	fname := server.GetMyBackupDirectory() + "/binary-logs.meta.json"

	if len(server.BinaryLogMetaToWrite) == 0 && len(server.BinaryLogMetaToRemove) == 0 {
		return
	}

	var metamap = make(map[string]dbhelper.BinaryLogMetadata)
	info := "Created metadata for binary logs backup on %s"
	if _, err := os.Stat(fname); err == nil {
		info = "Updated metadata for binary logs  backup on %s"

		file, err := os.Open(fname)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Failed to read metadata for binary logs backup from file in %s: %s", server.URL, err.Error())
		} else {
			err := json.NewDecoder(file).Decode(&metamap)
			if err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Failed to decode metadata for binary logs backup from file in %s: %s", server.URL, err.Error())
			}
			file.Close()
		}
	} else {
		err := server.GenerateBinlogFromBackupDir(&metamap)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Failed to generate metadata for binary logs backup from dir in %s: %s", server.URL, err.Error())
		}
	}

	for _, bfile := range server.BinaryLogMetaToRemove {
		delete(metamap, bfile)
	}

	for _, bfile := range server.BinaryLogMetaToWrite {
		binlog, ok := server.BinaryLogFiles.CheckAndGet(bfile)
		if ok {
			metamap[bfile] = *binlog
		}
	}

	bjson, err := json.MarshalIndent(metamap, "", "\t")
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Failed to marshall metadata for binary logs backup in %s: %s", server.URL, err.Error())
	}

	err = os.WriteFile(fname, bjson, 0644)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Failed to write metadata for binary logs backup in %s: %s", server.URL, err.Error())
	} else {
		server.BinaryLogMetaToWrite = make([]string, 0)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, info, server.URL)
	}
}

func (server *ServerMonitor) FindLogPositionForTimestamp(binlogFile string, timestamp time.Time, maxRange int) (string, int, error) {
	cluster := server.ClusterGroup
	serverID, release, err := cluster.binlogServerIDPool().Acquire("restore-lookup")
	if err != nil {
		return "", 0, err
	}
	defer release()
	binsrvid := strconv.FormatUint(uint64(serverID), 10)

	if _, err := os.Stat(cluster.GetMysqlBinlogPath()); os.IsNotExist(err) {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "File does not exist %s", cluster.GetMysqlBinlogPath())
		return "", 0, err
	}

	timeString := timestamp.Format("2006-01-02 15:04:05")
	binlogArgs := append(cluster.GetBinlogCredentials(server), server.GetSSLClientParam("client-binlog")...)
	binlogArgs = append(binlogArgs, "--read-from-remote-server", "--server-id="+binsrvid, "--start-datetime", timeString, "--stop-datetime", timeString, "--base64-output=DECODE-ROWS", "--verbose", binlogFile)
	cmd := exec.Command(cluster.GetMysqlBinlogPath(), misc.RemoveEmptyString(binlogArgs)...)
	output, err := cmd.Output()
	if err != nil {
		return "", 0, fmt.Errorf("failed to execute mysqlbinlog: %w", err)
	}

	re := regexp.MustCompile(`# at (\d+)\n`)
	matches := re.FindStringSubmatch(string(output))
	if len(matches) < 2 {
		if maxRange > 0 {
			return server.FindNearestLogPosition(binlogFile, timestamp, maxRange)
		}
		return "", 0, fmt.Errorf("failed to find log position in binlog output")
	}

	logPos, err := strconv.Atoi(matches[1])
	if err != nil {
		return "", 0, fmt.Errorf("failed to convert log position to integer: %w", err)
	}

	return binlogFile, logPos, nil
}

func (server *ServerMonitor) FindNearestLogPosition(binlogFile string, timestamp time.Time, maxRetries int) (string, int, error) {
	cluster := server.ClusterGroup
	serverID, release, err := cluster.binlogServerIDPool().Acquire("restore-lookup")
	if err != nil {
		return "", 0, err
	}
	defer release()
	binsrvid := strconv.FormatUint(uint64(serverID), 10)

	if _, err := os.Stat(cluster.GetMysqlBinlogPath()); os.IsNotExist(err) {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "File does not exist %s", cluster.GetMysqlBinlogPath())
		return "", 0, err
	}

	startTime := timestamp
	for retry := 0; retry < maxRetries; retry++ {
		startTimeString := startTime.Format("2006-01-02 15:04:05")
		endTime := startTime.Add(1 * time.Minute)
		endTimeString := endTime.Format("2006-01-02 15:04:05")

		binlogArgs := append(cluster.GetBinlogCredentials(server), server.GetSSLClientParam("client-binlog")...)
		binlogArgs = append(binlogArgs, "--read-from-remote-server", "--server-id="+binsrvid, "--start-datetime", startTimeString, "--stop-datetime", endTimeString, "--base64-output=DECODE-ROWS", "--verbose", binlogFile)
		cmd := exec.Command(cluster.GetMysqlBinlogPath(), misc.RemoveEmptyString(binlogArgs)...)
		output, err := cmd.Output()
		if err != nil {
			return "", 0, fmt.Errorf("failed to execute mysqlbinlog: %w", err)
		}

		re := regexp.MustCompile(`# at (\d+)\n`)
		matches := re.FindStringSubmatch(string(output))
		if len(matches) >= 2 {
			logPos, err := strconv.Atoi(matches[1])
			if err != nil {
				return "", 0, fmt.Errorf("failed to convert log position to integer: %w", err)
			}
			return binlogFile, logPos, nil
		}

		// Increase the search range for the next retry
		startTime = startTime.Add(1 * time.Minute)
	}

	return "", 0, fmt.Errorf("no log position found after %d retries", maxRetries)
}

type LogEvent struct {
	Timestamp   time.Time
	LogPosition int
	EventType   string
	Query       string
}

func (server *ServerMonitor) ReadAndExecBinaryLogsWithinRange(start backupmgr.ReadBinaryLogsBoundary, end backupmgr.ReadBinaryLogsBoundary, dest *ServerMonitor) error {
	cluster := server.ClusterGroup
	binlogs := server.BinaryLogFiles.GetKeys()
	readStart := backupmgr.ReadBinaryLogsBoundary(start)
	hasReadOnce := false

	if end.Filename == "" {
		for _, key := range binlogs {
			binlog := server.BinaryLogFiles.Get(key)
			if binlog.Start <= end.Timestamp.Unix() {
				end.Filename = binlog.Filename
			}
		}
	}

	if end.Filename == "" {
		return fmt.Errorf("Last binlog not found")
	}

	if start.Filename == end.Filename {
		if err := server.GetBinlogPositionFromTimestamp(uint32(start.Position), &end); err != nil {
			return fmt.Errorf("failed to resolve binlog end position: %w", err)
		}
	} else {
		if err := server.GetBinlogPositionFromTimestamp(4, &end); err != nil {
			return fmt.Errorf("failed to resolve binlog end position: %w", err)
		}
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Continue for injecting binary logs on %s until %s pos: %d", dest.URL, end.Filename, end.Position)

	for _, key := range binlogs {
		binlog := server.BinaryLogFiles.Get(key)
		//Stop when the filename is bigger than end, or binlog first timestamp is bigger than end timestamp
		if binlog.Filename > end.Filename {
			if hasReadOnce {
				return nil
			} else {
				return fmt.Errorf("Oldest binlog filename or timestamp is newer than range end")
			}
		}

		if binlog.Filename >= start.Filename {
			hasReadOnce = true
			if readStart.Filename != binlog.Filename {
				readStart.Filename = binlog.Filename
				if !readStart.UseTimestamp {
					readStart.Position = 4
				}
			}

			err := server.ReadAndApplyBinaryLogsWithinRange(readStart, end, dest)
			if err != nil {
				return err
			}
		}
	}

	return nil
}

func (server *ServerMonitor) GetBinlogPositionFromTimestamp(start uint32, end *backupmgr.ReadBinaryLogsBoundary) error {
	cluster := server.ClusterGroup
	port, _ := strconv.Atoi(server.Port)

	serverID, release, err := cluster.binlogServerIDPool().Acquire("restore-lookup")
	if err != nil {
		return err
	}
	defer release()

	cfg := replication.BinlogSyncerConfig{
		ServerID: serverID,
		Flavor:   server.DBVersion.Flavor,
		Host:     server.Host,
		Port:     uint16(port),
		User:     server.User,
		Password: server.Pass,
		Logger:   s18log.NewBinlogSyncerLogger(cluster, server.URL, "binlog-position", config.ConstLogModPurge),
	}

	cfg.TLSConfig = server.binlogSyncerTLSConfig()

	syncer, err := newSafeBinlogSyncer(cfg)
	if err != nil {
		return err
	}
	defer syncer.Close()

	streamer, err := syncer.StartSync(mysql.Position{Name: end.Filename, Pos: start})
	if err != nil {
		return fmt.Errorf("failed to start binlog sync: %v", err)
	}

	var prevPosition uint32 = start
	var found bool

	for {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second*5)
		ev, err := streamer.GetEvent(ctx)
		if err != nil {
			cancel()
			return fmt.Errorf("failed to get binlog event: %v", err)
		}

		// Check if the event timestamp is after the specified timestamp
		if ev.Header.Timestamp >= uint32(end.Timestamp.Unix()) {
			if found {
				cancel()
				end.Position = int64(prevPosition)
				return nil
			}
			cancel()
			return fmt.Errorf("timestamp not found in binary log")
		}

		// Update previous position
		prevPosition = ev.Header.LogPos
		found = true
	}
}

func (server *ServerMonitor) ReadAndApplyBinaryLogsWithinRange(start backupmgr.ReadBinaryLogsBoundary, end backupmgr.ReadBinaryLogsBoundary, dest *ServerMonitor) error {
	cluster := server.ClusterGroup

	if _, err := os.Stat(cluster.GetMysqlBinlogPath()); os.IsNotExist(err) {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "File does not exist %s", cluster.GetMysqlBinlogPath())
		return err
	}

	if _, err := os.Stat(cluster.GetMysqlclientPath()); os.IsNotExist(err) {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "File does not exist %s", cluster.GetMysqlclientPath())
		return err
	}

	file, err := cluster.CreateTmpClientConfFile()
	if err != nil {
		return err
	}
	defer os.Remove(file)

	// Base parameters
	// Important! Server ID should use binlog owner to apply binary logs correctly
	params := make([]string, 0)
	params = append(params, "--read-from-remote-server", fmt.Sprintf("--server-id=%d", server.ServerID), "--user="+cluster.GetRplUser(), "--password="+cluster.GetRplPass(), "--host="+misc.Unbracket(server.Host), "--port="+server.Port)

	if start.Position > 0 {
		params = append(params, "--start-position="+strconv.FormatInt(start.Position, 10))
	}

	if start.Filename == end.Filename && end.Position > 0 {
		params = append(params, "--stop-position="+strconv.FormatInt(end.Position, 10))
	}

	// Binlog filename parameter
	params = append(params, server.GetSSLClientParam("client-binlog")...)
	params = append(params, start.Filename)

	binlogCmd := exec.Command(cluster.GetMysqlBinlogPath(), misc.RemoveEmptyString(params)...)
	iodumpreader, _ := binlogCmd.StdoutPipe()
	stderrIn, _ := binlogCmd.StderrPipe()

	cliParams := append(cluster.GetDumpCredentials(dest), server.GetSSLClientParam("client")...)
	cliParams = append(cliParams, `--force`, `--batch`)
	clientCmd := exec.Command(cluster.GetMysqlclientPath(), misc.RemoveEmptyString(cliParams)...)
	cliErrPipe, _ := clientCmd.StderrPipe()
	cliOutPipe, _ := clientCmd.StdoutPipe()

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Command: %s ", strings.ReplaceAll(binlogCmd.String(), cluster.GetRplPass(), "XXXX"))

	cmdstring := "RESET MASTER;SET sql_log_bin=0;"
	if server.DBVersion.IsMySQLOrPerconaGreater84() {
		cmdstring = "RESET BINARY LOGS AND GTIDS;SET sql_log_bin=0;"
	}

	clientCmd.Stdin = io.MultiReader(bytes.NewBufferString(cmdstring), iodumpreader)

	/*clientCmd.Stdin, err = dumpCmd.StdoutPipe()
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask,config.LvlErr, "Failed opening pipe: %s", err)
		return err
	}*/
	if err := binlogCmd.Start(); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Failed mysqlbinlog command: %s at %s", err, strings.ReplaceAll(binlogCmd.String(), cluster.GetDbPass(), "XXXX"))
		return err
	}
	if err := clientCmd.Start(); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Can't start mysql client:%s at %s", err, strings.ReplaceAll(clientCmd.String(), cluster.GetDbPass(), "XXXX"))
		return err
	}
	var wg sync.WaitGroup
	wg.Add(3)

	go func() {
		defer wg.Done()
		server.copyLogs(stderrIn, config.ConstLogModTask, config.LvlErr)
	}()
	go func() {
		defer wg.Done()
		dest.copyLogs(cliErrPipe, config.ConstLogModTask, config.LvlErr)
	}()

	go func() {
		defer wg.Done()
		dest.copyLogs(cliOutPipe, config.ConstLogModTask, config.LvlDbg)
	}()

	wg.Wait()

	if err := binlogCmd.Wait(); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Failed waiting mysqlbinlog command at %s : %s", server.URL, err)
	}
	if err := clientCmd.Wait(); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Failed waiting mysql client at %s : %s", dest.URL, err)
	}

	return nil
}

// ScanBinlogQueryEvents drains newly-arrived QUERY_EVENTs from the server's
// current binary log into server.BinlogEventLog for consumption by security
// plugins (cleartext-password, credit-card-leak, …).
//
// Design — persistent streamer, no double-fetch:
//
//   - A single *replication.BinlogSyncer + *replication.BinlogStreamer is kept
//     open on ServerMonitor (binlogEventSyncer / binlogEventStreamer).  The
//     connection is established lazily on the first call and reused on every
//     subsequent monitoring tick, so there is no reconnect overhead and no
//     re-scan of already-processed events.
//
//   - server.BinaryLogFile is the current binlog filename maintained by the
//     existing monitoring code (srv_binlog.go / CheckBinaryLogs).  When it
//     changes (rotation) the old streamer is closed and a new one is opened
//     starting from position 4 of the new file.
//
//   - Each call does a non-blocking drain: GetEvent is called with a 50 ms
//     budget.  When the streamer catches up with the writer the context
//     deadline fires and the loop exits immediately — the monitoring tick is
//     not blocked.
//
//   - On any hard error the streamer is torn down; it will be recreated on the
//     next tick.  CloseBinlogEventSyncer() must be called whenever the server
//     goes unreachable so the TCP connection is released promptly.
func (server *ServerMonitor) ScanBinlogQueryEvents() {
	cluster := server.ClusterGroup

	// server.BinaryLogFile is already refreshed every tick by CheckBinaryLogs /
	// the MasterStatus polling path — no extra DB query needed.
	currentFile := server.BinaryLogFile
	if currentFile == "" {
		return
	}

	port, _ := strconv.Atoi(server.Port)

	// Backoff after repeated hard resets (#1886): a stream killed again and again --
	// typically another replication manager presenting the same replica server-id --
	// used to be reopened on the very next tick, re-streaming the current binlog every
	// time. While the backoff runs the scanner stays closed and the state says why.
	// The state stays open for the whole time the reset counter is armed -- sleeping
	// or retrying -- and resolves only after a quiet window; opening it for the pause
	// alone would flap at every retry (the pstates lesson).
	now := time.Now()
	if server.binlogScanArmed(now) {
		phase := "scanning paused for " + server.binlogScanBackoff.Round(time.Second).String()
		if !now.Before(server.binlogScanBackoffUntil) {
			phase = "retrying after a pause of " + server.binlogScanBackoff.Round(time.Second).String()
		}
		cluster.SetState("WARN0227", state.State{ErrType: "WARNING",
			ErrDesc: fmt.Sprintf(clusterError["WARN0227"], server.URL, server.binlogScanResets,
				binlogScanResetWindow.String(), server.binlogScanLastReset.Format("15:04:05"),
				server.binlogEventServerID, phase),
			ErrFrom: "MON", ServerUrl: server.URL})
	}
	if now.Before(server.binlogScanBackoffUntil) {
		return
	}

	// (Re)open the streamer when it does not exist yet or when the binlog has
	// rotated to a new file.
	if server.binlogEventStreamer == nil || server.binlogEventFile != currentFile {
		// Tear down the previous syncer cleanly before opening a new one.
		server.CloseBinlogEventSyncer()

		// Lease a replica server-id for the life of the stream (released by
		// CloseBinlogEventSyncer); the pool keeps it apart from every other binlog
		// consumer of this instance and from the sibling instances' blocks.
		serverID, release, err := cluster.binlogServerIDPool().Acquire("event-scanner")
		if err != nil {
			// Every id streams already (a leak, or eleven real consumers): say it as a
			// state, not a debug line -- the scanner is silently off otherwise.
			cluster.SetState("WARN0228", state.State{ErrType: "WARNING",
				ErrDesc: fmt.Sprintf(clusterError["WARN0228"], server.URL, err.Error()),
				ErrFrom: "MON", ServerUrl: server.URL})
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPlugin, config.LvlWarn,
				"[binlog-scan] %s: %v -- scan skipped this tick", server.URL, err)
			return
		}
		server.binlogEventServerID = serverID
		server.binlogEventRelease = release

		cfg := replication.BinlogSyncerConfig{
			ServerID: serverID,
			Flavor:   server.DBVersion.Flavor,
			Host:     server.Host,
			Port:     uint16(port),
			User:     server.User,
			Password: server.Pass,
			Logger:   s18log.NewBinlogSyncerLogger(cluster, server.URL, "binlog-scan", config.ConstLogModPurge),
		}
		cfg.TLSConfig = server.binlogSyncerTLSConfig()

		syncer, err := newSafeBinlogSyncer(cfg)
		if err != nil {
			release()
			server.binlogEventRelease = nil
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPlugin, config.LvlDbg,
				"[binlog-scan] failed to create binlog syncer on %s: %v", server.URL, err)
			return
		}
		// Start from the beginning of the current file so we see all events
		// written since the last rotation.  Position 4 skips the 4-byte magic
		// header that precedes the first real event.
		// Start at the master's CURRENT position, never at the head of the file: the
		// scanner wants new events only, and a (re)connect at position 4 re-streams the
		// whole current file (65 MB on belair) for nothing (#1886).
		startPos := server.binlogScanStartPosition(currentFile)
		streamer, err := syncer.StartSync(startPos)
		if err != nil {
			syncer.Close()
			// If the server requires SSL and we haven't detected it yet via the
			// monitoring connection, set ForceTLSSkipVerify and retry once.
			if isMySQLError3159(err) && !server.ForceTLSSkipVerify && !cluster.HaveDBTLSCert {
				server.ForceTLSSkipVerify = true
				cluster.SetAutoTLS(true)
				server.SetDSN()
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPlugin, config.LvlWarn,
					"[binlog-scan] auto-enabled TLS with InsecureSkipVerify=true for %s (error 3159)."+
						" Certificate authenticity is NOT verified — configure monitoring-ssl-ca/cert/key for full TLS validation.", server.URL)
				cfg.TLSConfig = server.binlogSyncerTLSConfig()
				syncer, err = newSafeBinlogSyncer(cfg)
				if err != nil {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPlugin, config.LvlDbg,
						"[binlog-scan] failed to recreate binlog syncer on %s: %v", server.URL, err)
					return
				}
				streamer, err = syncer.StartSync(startPos)
				if err != nil {
					syncer.Close()
				}
			}
			if err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPlugin, config.LvlDbg,
					"[binlog-scan] StartSync failed on %s file %s: %v", server.URL, currentFile, err)
				return
			}
		}

		server.binlogEventSyncer = syncer
		server.binlogEventStreamer = streamer
		server.binlogEventFile = currentFile
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPlugin, config.LvlDbg,
			"[binlog-scan] opened streamer on %s file %s", server.URL, currentFile)
	}

	// Non-blocking drain: read new events until the writer catches up or the
	// short per-event budget expires.  50 ms is enough to collect a burst of
	// events without ever blocking the monitoring loop.
	const perEventBudget = 50 * time.Millisecond

	for {
		ctx, cancel := context.WithTimeout(context.Background(), perEventBudget)
		ev, err := server.binlogEventStreamer.GetEvent(ctx)
		cancel()

		if err == context.DeadlineExceeded {
			// Caught up with the writer — nothing more to read right now.
			break
		}
		if err != nil {
			// Hard error (connection reset, etc.) — tear down; the next tick reopens
			// unless the resets pile up, then noteBinlogScanReset arms a backoff.
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPlugin, config.LvlDbg,
				"[binlog-scan] streamer error on %s: %v — closing syncer", server.URL, err)
			server.CloseBinlogEventSyncer()
			if backoff := server.noteBinlogScanReset(time.Now()); backoff > 0 {
				scanID := server.binlogEventServerID
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPlugin, config.LvlWarn,
					"[binlog-scan] stream on %s reset %d times in %s: pausing the scanner for %s (another binlog consumer -- a replica, another replication manager, a mysqlbinlog fetch -- presents the same replica server-id %d)",
					server.URL, server.binlogScanResets, binlogScanResetWindow, backoff.Round(time.Second), scanID)
			}
			break
		}

		switch e := ev.Event.(type) {
		case *replication.QueryEvent:
			query := strings.TrimSpace(string(e.Query))
			// Skip transaction control statements.
			upperQuery := strings.ToUpper(query)
			if upperQuery == "BEGIN" || upperQuery == "COMMIT" || upperQuery == "ROLLBACK" {
				continue
			}
			ts := time.Unix(int64(ev.Header.Timestamp), 0).UTC()
			server.BinlogEventLog.Add(s18log.BinlogEvent{
				Timestamp: ts.Format("2006-01-02 15:04:05"),
				Schema:    string(e.Schema),
				Query:     query,
				ServerID:  ev.Header.ServerID,
			})
		}
	}
}

// Backoff policy of the event scanner (#1886). Resets are counted in a sliding window;
// from the third one the scanner pauses 30 s, doubling at every further reset up to
// 30 min. A window without resets forgets the count.
const (
	binlogScanResetWindow    = 10 * time.Minute
	binlogScanResetThreshold = 3
	binlogScanBackoffBase    = 30 * time.Second
	binlogScanBackoffMax     = 30 * time.Minute
)

// binlogScanBackoffFor returns the pause after the n-th reset of the window (0 below the
// threshold).
func binlogScanBackoffFor(resets int) time.Duration {
	if resets < binlogScanResetThreshold {
		return 0
	}
	d := binlogScanBackoffBase
	for i := binlogScanResetThreshold; i < resets && d < binlogScanBackoffMax; i++ {
		d *= 2
	}
	if d > binlogScanBackoffMax {
		d = binlogScanBackoffMax
	}
	return d
}

// binlogScanArmed reports whether the reset counter is at or past the threshold and its
// window has not expired: the WARN0227 state is open exactly then.
func (server *ServerMonitor) binlogScanArmed(now time.Time) bool {
	return server.binlogScanResets >= binlogScanResetThreshold && now.Sub(server.binlogScanLastReset) <= binlogScanResetWindow
}

// noteBinlogScanReset records a hard reset of the scanner stream at now and returns the
// backoff it arms (0 when none).
func (server *ServerMonitor) noteBinlogScanReset(now time.Time) time.Duration {
	if server.binlogScanFirstReset.IsZero() || now.Sub(server.binlogScanLastReset) > binlogScanResetWindow {
		server.binlogScanResets = 0
		server.binlogScanFirstReset = now
	}
	server.binlogScanResets++
	server.binlogScanLastReset = now
	server.binlogScanBackoff = binlogScanBackoffFor(server.binlogScanResets)
	if server.binlogScanBackoff > 0 {
		server.binlogScanBackoffUntil = now.Add(server.binlogScanBackoff)
	}
	return server.binlogScanBackoff
}

// binlogScanStartPosition is where a (re)opened event scanner starts reading: the
// master's current position when the monitor's last SHOW MASTER STATUS is about the
// same file, else the first event of the file (position 4, the classic fallback).
func (server *ServerMonitor) binlogScanStartPosition(currentFile string) mysql.Position {
	if server.MasterStatus.File == currentFile && server.MasterStatus.Position > 4 {
		return mysql.Position{Name: currentFile, Pos: uint32(server.MasterStatus.Position)}
	}
	return mysql.Position{Name: currentFile, Pos: 4}
}

// CloseBinlogEventSyncer tears down the persistent binlog streamer used by
// ScanBinlogQueryEvents.  Must be called when the server goes unreachable,
// during failover, or on shutdown so the TCP connection is released promptly.
func (server *ServerMonitor) CloseBinlogEventSyncer() {
	if server.binlogEventSyncer != nil {
		server.binlogEventSyncer.Close()
		server.binlogEventSyncer = nil
		server.binlogEventStreamer = nil
		server.binlogEventFile = ""
	}
	if server.binlogEventRelease != nil {
		server.binlogEventRelease()
		server.binlogEventRelease = nil
	}
}
