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
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jmoiron/sqlx"
	gzip "github.com/klauspost/pgzip"
	dumplingext "github.com/pingcap/dumpling/v4/export"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/backupmgr"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/misc"
	river "github.com/signal18/replication-manager/utils/river"
	"github.com/signal18/replication-manager/utils/splitdump"
	"github.com/signal18/replication-manager/utils/state"
	"github.com/signal18/replication-manager/utils/version"
)

var errJobCanceledByUser = errors.New("job canceled by user")

// PhysicalRestoreMeta is the structured result partialRestore()
// (share/configurator/overlay/mariadb/generic/init/dbjobs_new) reports back through the jobs table's
// payload column once a hot physical restore finishes: the GTID/binlog
// position it confirmed on the destination from the prepared backup's own
// info files. Shell only extracts and reports this -- resetting the binlog
// and applying the GTID is done here (applyPhysicalRestoreGTID), using
// repman's own vendor/version detection rather than a self-reported label.
type PhysicalRestoreMeta struct {
	Vendor     string `json:"vendor"`
	GTID       string `json:"gtid"`
	BinLogFile string `json:"binLogFile"`
	BinLogPos  string `json:"binLogPos"`
}

// fetchPhysicalRestoreMeta reads back the structured restore metadata
// partialRestore() wrote into this job's payload column. Returns (nil, nil)
// when the job left no payload (older dbjobs_new.sh, or nothing to report).
func (server *ServerMonitor) fetchPhysicalRestoreMeta(conn *sqlx.Conn, id int64) (*PhysicalRestoreMeta, error) {
	ctx, cancel := context.WithTimeout(context.Background(), JobTimeout)
	defer cancel()
	var payload string
	if err := conn.QueryRowxContext(ctx, "SELECT COALESCE(payload,'') FROM replication_manager_schema.jobs WHERE id=?", id).Scan(&payload); err != nil {
		return nil, err
	}
	payload = strings.TrimSpace(payload)
	if payload == "" {
		return nil, nil
	}
	var meta PhysicalRestoreMeta
	if err := json.Unmarshal([]byte(payload), &meta); err != nil {
		return nil, err
	}
	return &meta, nil
}

// RecoverPhysicalRestore is the vendor/topology-aware post-restore recovery
// owner shared by both job-completion transports: SQL mode's AfterJobProcess
// (fed from the jobs table's payload column) and API mode's
// handlerMuxServerJobState (server/api_database.go, fed from the job-state
// HTTP callback's "restore" field). Whichever transport a deployment uses,
// this is the one place that resets/applies GTID, restarts channels, and
// gates on topology -- callers only differ in how they report the outcome
// (jobs table vs HTTP/in-memory job state).
//
// Returns a non-empty warning (not an error) when recovery partially
// succeeded -- the managed channel is back, but extra channels were left
// stopped for operator review. A non-nil error means recovery did not
// complete: nothing was silently half-applied beyond what's stated.
// SetLastPhysicalRestoreMeta records restoreMeta as the server's most recent
// physical restore, under the same lock AfterJobProcess uses for SQL mode.
// Exported so API mode's job-state callback (handlerMuxServerJobState,
// server/api_database.go) can mirror that assignment -- it has no jobs table
// row to read the metadata back from, only the payload already decoded off
// the request body.
func (server *ServerMonitor) SetLastPhysicalRestoreMeta(restoreMeta *PhysicalRestoreMeta) {
	if restoreMeta == nil {
		return
	}
	server.backupMetaMutex.Lock()
	server.LastPhysicalRestoreMeta = restoreMeta
	server.backupMetaMutex.Unlock()
}

func (server *ServerMonitor) RecoverPhysicalRestore(restoreMeta *PhysicalRestoreMeta) (string, error) {
	cluster := server.ClusterGroup
	if server.PointInTimeMeta.IsInPITR {
		return "", nil
	}

	hasGTID, isPositional := physicalRestoreRecoveryMode(server.DBVersion, restoreMeta)
	isMultiSource := len(server.NativeReplications()) > 1

	// Relay topology stays fully blocked: a relay's risk is a downstream
	// dependent's continuity, a different problem from a multi-source
	// server's own recovery below, and not yet solved. Only gates when
	// there is an actual GTID or restore-confirmed binlog position to
	// apply -- a restore reporting neither (older dbjobs_new.sh, or none
	// found in the backup) still restarts channels as before.
	if (hasGTID || isPositional) && (server.IsRelay || (server.IsSlave && server.HasSlaves(cluster.slaves))) {
		return "", fmt.Errorf("physical restore recovery blocked on %s: server is a relay (other servers replicate from it) -- automatic recovery not supported, manual review required", server.URL)
	}

	// Reset the binlog and apply the restore-confirmed GTID position before
	// any channel restarts below -- a channel started against the wrong (or
	// absent) GTID baseline would either replicate a gap or fail outright.
	if err := server.applyPhysicalRestoreGTID(restoreMeta); err != nil {
		return "", err
	}

	// Non-GTID MySQL/Percona: re-point the managed channel at the binlog
	// file/position the restore itself confirmed, rather than leaving it on
	// whatever pointSlaveToMasterAutoDetect's positional branch computed
	// before the restore from the pre-restore data.
	if isPositional {
		if err := server.applyPhysicalRestorePositional(restoreMeta); err != nil {
			return "", err
		}
	}

	// Restart every channel by its real ConnectionName, symmetric with
	// StopAllSlaves() in JobReseedPhysicalBackup/JobFlashbackPhysicalBackup
	// -- except on a multi-source server with a GTID position or restore-
	// confirmed binlog position that was just applied: that only re-points
	// this server's managed channel
	// (server.ReplicationSourceName == cluster.Conf.MasterConn), not every
	// channel's own upstream source, so only the managed channel is
	// auto-restarted here. Extra channels are left stopped rather than
	// resumed against a baseline that may no longer match their own source
	// -- managed-channel-first recovery; merged multi-source recovery is a
	// later milestone.
	var slaveStartErrs []string
	var pausedChannels []string
	for _, rep := range server.NativeReplications().Rows() {
		channel := rep.ConnectionName.String
		if (hasGTID || isPositional) && isMultiSource && channel != server.ReplicationSourceName {
			label := channel
			if label == "" {
				label = "<default>"
			}
			pausedChannels = append(pausedChannels, fmt.Sprintf("%s (source %s:%s)", label, rep.MasterHost.String, rep.MasterPort.String))
			continue
		}
		if _, err := server.ReplicationChannelLink(channel).Start(LinkByReseed); err != nil {
			slaveStartErrs = append(slaveStartErrs, fmt.Sprintf("%s: %s", channel, err.Error()))
		}
	}
	if len(slaveStartErrs) > 0 {
		return "", errors.New(strings.Join(slaveStartErrs, "; "))
	}

	if len(pausedChannels) == 0 {
		return "", nil
	}
	warning := fmt.Sprintf("managed channel recovered; extra replication source(s) left stopped for operator review (restore recovery only re-points this server's managed channel): %s", strings.Join(pausedChannels, ", "))
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "%s on %s", warning, server.URL)
	return warning, nil
}

// applyPhysicalRestoreGTID resets the binlog and applies the GTID position a
// completed hot physical restore confirmed, before the caller restarts
// replication channels: MariaDB resets then sets gtid_slave_pos, MySQL/Percona
// GTID resets then sets GTID_PURGED. The vendor gate matches
// pointSlaveToMasterAutoDetect's (IsMySQLOrPercona(), any version) rather than
// the logical splitdump restore's >5.7 gate elsewhere in this file --
// GTID_PURGED exists on MySQL/Percona 5.6 too, and this path already routes
// 5.6+GTID targets through MASTER_AUTO_POSITION before restore, so GTID
// recovery after restore must accept them as well. A target without GTID
// replication enabled (HasMySQLGTID false on a non-MariaDB server, e.g.
// GTID_MODE=OFF) is left untouched -- setting GTID_PURGED there would just
// error.
// physicalRestoreRecoveryMode decides how RecoverPhysicalRestore should
// re-point replication after a hot physical restore: hasGTID when the
// restore confirmed a GTID position (applyPhysicalRestoreGTID handles it),
// isPositional when it's a non-GTID MySQL/Percona target with both a
// restore-confirmed binlog file AND position instead (applyPhysicalRestorePositional
// handles it) -- requiring both, not just the file, matters because
// dbhelper.ChangeMaster emits "MASTER_LOG_POS=" verbatim from whatever
// Logpos it's given, so a blank BinLogPos would otherwise produce invalid
// SQL rather than falling back cleanly. MariaDB and any restore reporting
// neither get false/false -- recovery then just restarts channels as before
// this function existed. A nil v (DBVersion not yet populated) is never
// MySQL/Percona, so it takes the same false/false path as MariaDB rather
// than panicking.
func physicalRestoreRecoveryMode(v *version.Version, meta *PhysicalRestoreMeta) (hasGTID, isPositional bool) {
	hasGTID = meta != nil && meta.GTID != ""
	isPositional = meta != nil && !hasGTID && meta.BinLogFile != "" && meta.BinLogPos != "" && v != nil && v.IsMySQLOrPercona()
	return hasGTID, isPositional
}

func (server *ServerMonitor) applyPhysicalRestoreGTID(meta *PhysicalRestoreMeta) error {
	if meta == nil || meta.GTID == "" {
		return nil
	}
	// the backup's GTID as the server's whole GTID state, its binlog's included (dbhelper
	// SetRestoredGTIDState): MariaDB gtid_binlog_state then gtid_slave_pos, MySQL GTID_PURGED
	if !server.IsMariaDB() && !(server.HasMySQLGTID() && server.DBVersion != nil && server.DBVersion.IsMySQLOrPercona()) {
		return nil
	}
	if server.Conn == nil {
		return fmt.Errorf("apply the backup's GTID: no database connection pool")
	}
	if logs, err := server.ResetMaster(); err != nil {
		return fmt.Errorf("reset binlog before GTID apply: %s (%s)", err, logs)
	}
	// the source's whole binlog state recorded with the backup (every former master of a domain),
	// the backup's GTID alone for a backup taken before it was recorded
	recorded := server.ClusterGroup.recordedGTIDBinlogState(meta.GTID)
	qs, err := dbhelper.SetRestoredGTIDState(server.Conn, server.DBVersion, meta.GTID, recorded)
	if err != nil {
		return fmt.Errorf("apply the backup's GTID %s: %s (%s)", meta.GTID, err, strings.Join(qs, "; "))
	}
	from := "the backup's GTID alone (no binlog state recorded with it)"
	if recorded != "" {
		from = "the source's binlog state recorded with the backup"
	}
	server.ClusterGroup.LogModulePrintf(server.ClusterGroup.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
		"Physical restore of %s: GTID state set to the backup's %s, from %s (%s)", server.URL, meta.GTID, from, strings.Join(qs, "; "))
	return nil
}

// recordedGTIDBinlogState is the source's GTID binary log state recorded with the physical backup
// whose GTID is gtid (the one a restore just reported), the latest such backup of the cluster; ""
// when none recorded it (a backup taken before, or another cluster's): the restore then takes the
// backup's GTID alone.
func (cluster *Cluster) recordedGTIDBinlogState(gtid string) string {
	if gtid == "" || cluster.BackupMetaMap == nil {
		return ""
	}
	var best *backupmgr.BackupMetadata
	cluster.BackupMetaMap.Callback(func(_ int64, m *backupmgr.BackupMetadata) bool {
		if m != nil && m.BackupMethod == backupmgr.BackupMethodPhysical && m.GTIDBinlogState != "" && strings.TrimSpace(m.BinLogGtid) == strings.TrimSpace(gtid) && (best == nil || m.Id > best.Id) {
			best = m
		}
		return true
	})
	if best == nil {
		return ""
	}
	return best.GTIDBinlogState
}

// applyPhysicalRestorePositional re-points the managed replication channel at
// the binlog file/position the restore itself confirmed (from
// mariadb_backup_binlog_info/xtrabackup_binlog_info, via
// share/configurator/overlay/mariadb/generic/init/dbjobs_new's partialRestore()), for a MySQL/Percona target
// with no GTID to recover through applyPhysicalRestoreGTID. Without this, a
// non-GTID MySQL/Percona target keeps whatever CHANGE MASTER coordinates
// pointSlaveToMasterAutoDetect's positional branch computed *before* the
// restore from pseudo-GTID matching on the pre-restore data -- stale
// coordinates once the restore has replaced that data with the backup's
// snapshot. A no-op when the restore reported no positional metadata (older
// dbjobs_new.sh, or none found in the backup): recovery then falls back to
// whatever CHANGE MASTER state the pre-restore setup already left in place,
// same as before this function existed.
func (server *ServerMonitor) applyPhysicalRestorePositional(meta *PhysicalRestoreMeta) error {
	if meta == nil || meta.BinLogFile == "" {
		return nil
	}
	cluster := server.ClusterGroup
	if cluster.master == nil {
		return fmt.Errorf("apply restore-confirmed binlog position: no master known for %s", server.URL)
	}
	changemasteropt := cluster.GetChangeMasterBaseOptForSlave(server, cluster.master, server.IsDelayed)
	changemasteropt.Logfile = meta.BinLogFile
	changemasteropt.Logpos = meta.BinLogPos
	changemasteropt.Mode = "POSITIONAL"
	if _, err := server.ReplicationLink().ChangeSource(SourceOf(changemasteropt), changemasteropt, LinkByReseed); err != nil {
		return fmt.Errorf("apply restore-confirmed binlog position: %s", err)
	}
	return nil
}

// errServerNotReseeding marks ProcessReseedPhysical/ProcessFlashbackPhysical's
// "not currently reseeding" bail-out so callers can tell it apart from a real
// mid-flight failure. This specific bail fires whenever HasReseedingState is
// already false when the function is entered -- including the case where a
// terminal-job reconciliation (JobsReconcileSQL) already ran
// AfterJobProcess for this task and cleared the flag on a job that finished
// successfully. Treating that case the same as a genuine failure would relabel
// an already-finished job as JobStateHalted in the runtime cache.
var errServerNotReseeding = errors.New("server is not in reseeding state")

func (server *ServerMonitor) JobBackupPhysical() error {
	return server.JobBackupPhysicalWithOptions(BackupRunOptions{})
}

func (server *ServerMonitor) AfterJobProcess(conn *sqlx.Conn, task DBTask) error {
	//Still use done=1 and state=3 to prevent unwanted changes
	query := "UPDATE replication_manager_schema.jobs SET result=CONCAT(result,'%s'), state=%d WHERE id=%d AND done=1 AND state=3"
	errStr := ""
	cluster := server.ClusterGroup
	if task.task == "" {
		return errors.New("Cannot check task. Task name is empty!")
	}

	switch task.task {
	case config.ConstBackupPhysicalTypeXtrabackup, config.ConstBackupPhysicalTypeMariaBackup:
		if server.LastBackupMeta.Physical != nil {
			server.SetBackupPhysicalCookie(task.task)
		}
		if server.LastBackupMeta.Physical != nil {
			server.LastBackupMeta.Physical.Completed = true
		}
		errStr = "Backup completed"
	case "reseedxtrabackup", "reseedmariabackup", "flashbackxtrabackup", "flashbackmariabackup":
		if server.HasWaitResticReseedCookie() {
			if err := server.DelWaitResticReseedCookie(); err != nil {
				if cluster != nil {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModRestic, config.LvlWarn,
						"Failed to clear restic reseed cookie after job completion for %s: %s", task.task, err)
				}
			}
		}
		defer server.cleanupResticReseedForTask(task.task, "job-finished")
		if server.HasReseedingState(task.task) {
			defer server.SetInReseedBackup("")
		}
		var restoreMeta *PhysicalRestoreMeta
		if meta, err := server.fetchPhysicalRestoreMeta(conn, task.id); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlDbg,
				"No structured restore metadata for job %d (%s) on %s: %s", task.id, task.task, server.URL, err)
		} else if meta != nil {
			restoreMeta = meta
			server.backupMetaMutex.Lock()
			server.LastPhysicalRestoreMeta = meta
			server.backupMetaMutex.Unlock()
		}
		warning, err := server.RecoverPhysicalRestore(restoreMeta)
		if err != nil {
			errStr = err.Error()
			if server.Conn != nil {
				// Set state as 6 to differ post-job error with in-job error (code: 5)
				server.ConnExecQueryWithTimeout(conn, JobTimeout, fmt.Sprintf(query, "\n"+errStr, JobStateErrorAfter, task.id))
			}
			return errors.New(errStr)
		}
		errStr = warning
	}
	server.ConnExecQueryWithTimeout(conn, JobTimeout, fmt.Sprintf(query, errStr, JobStateSuccess, task.id))
	return nil
}

// FinishReseedJobState clears the reseeding-in-progress flag and any leftover
// restic reseed cookie for a physical reseed/flashback task that just reached
// a terminal state (done or error). AfterJobProcess above (SQL mode's success
// path) and JobsCheckErrors (SQL mode's error path, cluster/srv_job.go) both
// do this inline via JobsReconcileSQL polling the jobs table -- API mode has
// no such table to reconcile from, so its job-state callback
// (handlerMuxServerJobState, server/api_database.go) calls this directly
// instead, on both its "done" and "error" branches. Exported because that
// callback lives in package server, not cluster.
func (server *ServerMonitor) FinishReseedJobState(task, reason string) {
	cluster := server.ClusterGroup
	if server.HasWaitResticReseedCookie() {
		if err := server.DelWaitResticReseedCookie(); err != nil {
			if cluster != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModRestic, config.LvlWarn,
					"Failed to clear restic reseed cookie after %s for %s on %s: %s", reason, task, server.URL, err)
			}
		}
	}
	server.cleanupResticReseedForTask(task, reason)
	if server.HasReseedingState(task) {
		server.SetInReseedBackup("")
	}
}

// MarkBackupPhysicalDone finishes a completed plain physical backup task
// (task is "xtrabackup" or "mariabackup", not a reseed/flashback name):
// it sets the tool-specific backup cookie, like the AfterJobProcess case above
// (SQL mode's terminal reconciliation), but only for a backup whose stream the
// receiver ended cleanly and that is completed. Completed comes from the job's finished
// state (#2587): writeBackupMetadata, at the end of the receiver, once the job reported done.
//
// The *cookie* is
// what FetchLastBackupMetadata (cluster/srv_bck.go, gated on
// HasBackupPhysicalCookie) requires to reload a physical backup into
// LastBackupMeta.Physical after a restart. SQL mode sets it inline via
// AfterJobProcess/JobsReconcileSQL; API mode has no jobs table to reconcile
// from, so its job-state callback (handlerMuxServerJobState,
// server/api_database.go) calls this directly on "done" instead. Without it,
// a backup taken in API mode is fully usable in the running process but
// silently disappears from the backup list on the next restart.
//
// A no-op for any task name other than the two plain physical backup types
// (including reseed/flashback names, and unknown tasks) -- callers can call
// this unconditionally from a shared completion path without an extra
// taskname check.
func (server *ServerMonitor) MarkBackupPhysicalDone(task string) {
	switch task {
	case config.ConstBackupPhysicalTypeXtrabackup, config.ConstBackupPhysicalTypeMariaBackup:
	default:
		return
	}

	// LastBackupMeta.Physical is shared with the restic completion goroutine
	// (UpdateBackupMetadataWithRestic) and, since this can now also run from
	// the API job-state HTTP handler, must go through the same mutex that
	// guards it there rather than the plain field access this used to be.
	//
	// Only a completed backup gets the cookie. A done that comes before the backup is completed
	// (the receiver completes it once it sees the job's done) leaves the cookie to the receiver's
	// end (jobFinishReceiveFile), which sets it with Completed.
	server.backupMetaMutex.Lock()
	received := server.LastBackupMeta.Physical != nil && server.LastBackupMeta.Physical.Completed
	server.backupMetaMutex.Unlock()

	if received {
		server.SetBackupPhysicalCookie(task)
	}
}

func (server *ServerMonitor) JobBackupPhysicalWithOptions(opts BackupRunOptions) (err error) {
	if server == nil {
		return nil
	}
	defer server.ClusterGroup.recoverBackupPanic("Physical backup of "+server.URL, &err)

	if server.IsDown() {
		return nil
	}

	cluster := server.ClusterGroup
	if err := cluster.preflightBackupEncryptionKey(); err != nil {
		return err
	}
	if err := cluster.backupFolderMoving(); err != nil {
		return err
	}
	if err := cluster.snapbackLock(server.URL); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Physical backup of %s refused: %s", server.URL, err)
		return err
	}
	if !cluster.waitForBackupSlot() {
		return errors.New("backup canceled: cluster shutting down")
	}

	resticEnabled := server.shouldRunRestic(opts)
	// the tool of this backup: the cluster's, or pg_basebackup in the jobs sidecar for a
	// PostgreSQL server (srv_job_postgres.go) -- one path for every tool
	physType := server.physicalBackupType()

	// Wait for the other running backup of this cluster while holding the slot taken above, the
	// way JobBackupLogicalWithOptions does. Calling this function again instead would take a
	// second slot while still holding the first: with the default single slot it waits for its
	// own slot forever, and with more slots it leaks one slot per retry (only one is released
	// when WARN0073 resolves). What can change meanwhile is checked at the start of every pass,
	// including the one that ends the wait, and the slot is given back if the backup can no
	// longer go on: WARN0073 is not open yet, so nothing else would release it.
	for {
		if cluster.exit.Load() {
			cluster.releaseBackupSlot()
			return errors.New("backup canceled: cluster shutting down")
		}
		if server.IsDown() {
			cluster.releaseBackupSlot()
			return fmt.Errorf("Can't backup when server down: %s", server.URL)
		}
		if !cluster.IsInBackup() {
			break
		}
		cluster.SetState("WARN0110", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(cluster.GetErrorList()["WARN0110"], "Physical", physType, server.URL), ErrFrom: "JOB", ServerUrl: server.URL})
		time.Sleep(1 * time.Second)
	}

	cluster.SetInPhysicalBackupState(true)
	// Live progress (cluster_backup_progress.go): the physical job runs in the DB jobs
	// container and streams to the SST receiver, which counts the bytes it reads into this
	// state (level bytes); ended with the state.
	cluster.StartBackupProgress(server, "physical", physType)
	cluster.SetState("WARN0073", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0073"], physType, server.URL), ErrFrom: "JOB", ServerUrl: server.URL})

	// Prevent backing up with incompatible tools
	if server.IsMariaDB() && server.DBVersion.GreaterEqual("10.1") && cluster.Conf.BackupPhysicalType == "xtrabackup" {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Master %s MariaDB version is greater than 10.1. Changing from xtrabackup to mariabackup as physical backup tools", server.URL)
		cluster.Conf.BackupPhysicalType = config.ConstBackupPhysicalTypeMariaBackup
		physType = config.ConstBackupPhysicalTypeMariaBackup
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Receive physical backup %s request for server: %s", physType, server.URL)

	now := time.Now()
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Physical backup %s started at %s for: %s", physType, now.Format(time.RFC3339), server.URL)
	var port string
	var backupext string = server.physicalBackupExtension(physType)
	var dest string = server.GetMyBackupDirectory() + physType
	if cluster.Conf.CompressBackups {
		backupext = backupext + ".gz"
		dest = dest + backupext
		if cluster.Conf.BackupKeepUntilValid {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Rename previous backup to .old")
			oldSrc := cluster.previousBackupArtifactPath(dest)
			if isEncryptedBackupArtifact(oldSrc) {
				cluster.renameBackupArtifactWithSidecar(oldSrc, oldSrc+".old")
			} else {
				exec.Command("mv", oldSrc, oldSrc+".old").Run()
			}
		}
		port, err = server.openPhysicalBackupReceiver(true, cluster.prepareBackupStaging(dest), physType)
	} else {
		dest = dest + backupext
		if cluster.Conf.BackupKeepUntilValid {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Rename previous backup to .old")
			oldSrc := cluster.previousBackupArtifactPath(dest)
			if isEncryptedBackupArtifact(oldSrc) {
				cluster.renameBackupArtifactWithSidecar(oldSrc, oldSrc+".old")
			} else {
				exec.Command("mv", oldSrc, oldSrc+".old").Run()
			}
		}
		port, err = server.openPhysicalBackupReceiver(false, cluster.prepareBackupStaging(dest), physType)
	}
	// The receiver writes to staging when encryption is on; metadata tracks
	// it until JobFinishReceiveFile publishes or discards it.
	if cluster.Conf.BackupEncryption {
		dest = dest + partialSuffixForCleanup
	}

	if err != nil {
		if isBackupStagingPath(dest) {
			os.RemoveAll(dest)
		}
		cluster.SetInPhysicalBackupState(false)
		cluster.EndBackupProgress(cluster.backupProgressFor(server, "physical"))
		return nil
	}

	// Reset last backup meta
	var prevId int64
	if prev := cluster.BackupMetaMap.GetPreviousBackup(physType, server.URL); prev != nil {
		prevId = prev.Id
	}

	// Check for previous backup size
	if cluster.Conf.BackupCheckFreeSpace {
		err = cluster.CheckEstimatedBackupSize("physical")
		if err != nil {
			return err
		}
	}

	// Remove from backup list, since the file will be replaced
	if !cluster.Conf.BackupKeepUntilValid {
		server.retireReplacedBackup(prevId)
	}

	server.LastBackupMeta.Physical = &backupmgr.BackupMetadata{
		Id:             now.Unix(),
		StartTime:      now,
		BackupMethod:   backupmgr.BackupMethodPhysical,
		BackupStrategy: backupmgr.BackupStrategyFull,
		BackupTool:     physType,
		Source:         server.URL,
		Role:           server.backupRole(),
		Dest:           dest,
		Compressed:     cluster.Conf.CompressBackups,
		Previous:       prevId,
		ResticEnabled:  resticEnabled,
	}
	server.ensureBackupSessionID(server.LastBackupMeta.Physical, backupmgr.BackupMethodPhysical, now)
	// the source's whole GTID binary log state, given back to a server restored from this backup
	// (applyPhysicalRestoreGTID): the backup tool records the last GTID of each domain only
	if server.Conn != nil {
		if st, q, err := dbhelper.GetGTIDBinlogState(server.Conn, server.DBVersion); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Physical backup of %s: its GTID binlog state not recorded (%s): %s; a restore takes the backup's GTID alone", server.URL, q, err)
		} else {
			server.LastBackupMeta.Physical.GTIDBinlogState = st
		}
	}

	cluster.BackupMetaMap.Set(server.LastBackupMeta.Physical.Id, server.LastBackupMeta.Physical)

	// In API mode the jobs script learns where to stream from receive-task, not from the jobs
	// table: that call hands out this receiver (PhysicalBackupReceiverPort) instead of opening a
	// second one on the same file.
	if cluster.Conf.SchedulerJobsMode == "api" && (physType == config.ConstBackupPhysicalTypeXtrabackup || physType == config.ConstBackupPhysicalTypeMariaBackup) {
		server.registerPhysicalBackupReceiver(physType, port)
	}

	_, err = server.JobInsertTask(physType, port, cluster.Conf.MonitorAddress)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Failed to insert physical backup task: %s (backup continues via SST)", err)
	}

	return nil
}

func physicalReceiverKey(task string) string {
	return "physical-backup-receiver:" + task
}

// registerPhysicalBackupReceiver records the port of the receiver the running physical backup
// of task opened, until that receiver ends (releasePhysicalBackupReceiver).
func (server *ServerMonitor) registerPhysicalBackupReceiver(task, port string) {
	server.streamTasks.Store(physicalReceiverKey(task), port)
}

// releasePhysicalBackupReceiver forgets the receiver on port, unless a newer one of the same
// task has been registered since: the end of an old receiver never drops the next backup's.
func (server *ServerMonitor) releasePhysicalBackupReceiver(task, port string) {
	server.streamTasks.CompareAndDelete(physicalReceiverKey(task), port)
}

// PhysicalBackupReceiverPort is the port the jobs script of an API-mode physical backup streams
// to (receive-task): the receiver the backup opened for it, so one backup has one receiver and
// one writer on its file. It fails when no physical backup of the task waits for its stream.
func (server *ServerMonitor) PhysicalBackupReceiverPort(task string) (string, error) {
	if v, ok := server.streamTasks.Load(physicalReceiverKey(task)); ok {
		return v.(string), nil
	}
	return "", fmt.Errorf("No physical backup %s waiting for its stream on %s", task, server.URL)
}

// isPhysicalBackupStreamTask tells the tasks whose receiver is the stream of a MariaDB/MySQL
// physical backup, the one whose receiver is opened by the backup and again by receive-task.
func isPhysicalBackupStreamTask(task string) bool {
	return task == config.ConstBackupPhysicalTypeXtrabackup || task == config.ConstBackupPhysicalTypeMariaBackup
}

func (server *ServerMonitor) JobReseedPhysicalBackup(backtype string) error {
	cluster := server.ClusterGroup
	if server.IsPostgreSQLHost() {
		return server.postgresReseedFromBackup(config.ConstTaskPgRestore)
	}
	if backtype == "default" {
		backtype = cluster.Conf.BackupPhysicalType
	}

	// Prevent reseed with incompatible tools
	if server.IsMariaDB() && server.DBVersion.GreaterEqual("10.1") && backtype == "xtrabackup" {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Node %s MariaDB version is greater than 10.1 and not compatible with xtrabackup. Cancelling reseed for data safety.", server.URL)
		return fmt.Errorf("Node %s MariaDB version is greater than 10.1 and not compatible with xtrabackup.", server.URL)
	}

	if !cluster.IsDiscovered() {
		return errors.New("Cluster not discovered yet")
	}

	master := cluster.GetMaster()
	if master == nil {
		return errors.New("No master found. Cancel reseed physical backup")
	}

	useMaster := true
	backupext := ".xbtream"
	if cluster.Conf.CompressBackups {
		backupext = backupext + ".gz"
	}

	file := backtype + backupext
	backupfile := master.GetMyBackupDirectory() + file

	bckserver := cluster.GetBackupServer()
	if bckserver != nil && bckserver.HasBackupTypeCookie(backtype) {
		archived := cluster.restoreArchivedOriginal(bckserver, backupmgr.BackupMethodPhysical, backtype)
		if cluster.backupArtifactExists(bckserver.GetMyBackupDirectory() + file) {
			backupfile = bckserver.GetMyBackupDirectory() + file
			useMaster = false
		} else if !archived {
			//Remove false cookie
			bckserver.DelBackupTypeCookie(backtype)
		}
	}

	if useMaster {
		archived := cluster.restoreArchivedOriginal(master, backupmgr.BackupMethodPhysical, backtype)
		if !cluster.backupArtifactExists(backupfile) {
			//Remove false cookie
			if !archived {
				master.DelBackupTypeCookie(backtype)
			}
			return fmt.Errorf("Cancelling reseed. No backup file found on master for %s", backtype)
		}
		bckserver = master
	}

	err := cluster.CheckPhysicalBackupToolVersion(bckserver)
	if err != nil && cluster.Conf.BackupRestoreVersionStrict {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "%s version is not compatible with restore version on %s. Cancelling reseed for data safety.", backtype, server.URL)
		return fmt.Errorf("Node %s backup tool version is not compatible with restore version.", server.URL)
	}

	// The backup this request sends is checked against the CURRENT primary before the wait
	// cookies are deleted, the reseed is armed, the job is inserted, any channel is stopped or
	// repointed, and anything is restored (#2398). The file is the one resolved above, bound to
	// its record (reseedablePhysicalBackup); the job sends that file, or refuses. What the
	// resolution above can already have done is unchanged: fetching the server's last backup
	// back from the archive (backup-archive-remove-original) and removing a backup cookie whose
	// file is missing. A point-in-time restore replays archived binary logs, not the
	// primary's: not checked.
	var selected *backupmgr.BackupMetadata
	if !server.PointInTimeMeta.IsInPITR && !cluster.IsActiveStagingServer(server) {
		meta, cerr := cluster.checkPhysicalReseedBackup(server, master, bckserver, backupfile, backtype)
		if cerr != nil {
			server.setReseedRefusal(true, master, cerr.Error(), reseedRefusedBeforeEffect)
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Physical reseed of %s refused before any change: %s", server.URL, cerr)
			return cerr
		}
		// the verdict is for the primary that was read: a failover meanwhile makes it void
		if perr := cluster.primaryUnchanged(master); perr != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Physical reseed of %s refused before any change: %s", server.URL, perr)
			return perr
		}
		selected = meta
	}

	//Delete wait physical backup cookie (either tool, whichever was pending)
	server.DelWaitXtrabackupCookie()
	server.DelWaitMariabackupCookie()

	task := "reseed" + backtype
	if ok, currentTask := server.TrySetInReseedBackup(task); !ok {
		err := fmt.Errorf("Server is in reseeding state by %s", currentTask)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Concurrent reseed blocked: server %s already reseeding with %s, cannot start %s", server.URL, currentTask, task)
		return err
	}
	server.clearReseedRefusal(true)

	// If reset failed, better to stop PITR
	if server.PointInTimeMeta.IsInPITR {
		server.ReplicationLink().Stop(LinkByReseed)
		_, err := server.ReplicationLink().Remove(LinkByReseed)
		if err != nil {
			if mysqlErr, ok := err.(*mysql.MySQLError); ok && mysqlErr.Number != 1617 {
				if server.HasReseedingState(task) {
					server.SetInReseedBackup("")
				}
				return err
			}
		}
		server.SetState(stateUnconn)

		cluster.Conf.BackupPhysicalType = backtype
	}

	if selected != nil {
		// the file checked is the file sent: the job re-resolves nothing, and refuses when the
		// primary can no longer serve it
		var payloadData string
		payloadData, err = physicalReseedSelectionPayload(backupfile, backtype, server.URL, selected.Id, bckserver.URL)
		if err == nil {
			_, err = server.JobInsertTaskWithPayload(task, server.SSTPort, cluster.Conf.MonitorAddress, payloadData)
		}
	} else {
		_, err = server.JobInsertTask(task, server.SSTPort, cluster.Conf.MonitorAddress)
	}
	if err != nil {
		if server.HasReseedingState(task) {
			server.SetInReseedBackup("")
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Receive reseed physical backup %s request for server: %s %s", backtype, server.URL, err)
		return err
	}

	// Stamp the phase as soon as the task is queued, not just once
	// WaitAndSendSST reaches it (which can be a monitor tick later, dispatched
	// off the WARN0074 resolved edge in StateProcessing) -- otherwise
	// GetReseedProgress reports InProgress with no phase/bytes/line for that
	// whole window, and the modal falls back to a generic "in progress · 0s".
	// Deliberately phase-only: NOT calling beginReseedProgress here too, since
	// WaitAndSendSST's sending_sst transition already calls it once the SST
	// send actually starts, which would reset reseedStart a second time and
	// make the elapsed counter jump backward when the phase changes.
	server.setReseedPhase(ReseedPhaseWaitingReceiver)

	// Set replication master to current master if not PITR. Stop every
	// channel (not just the managed one) before the hot partial-restore
	// window opens: partialRestore() pivots tablespaces into a live mysqld,
	// so any other channel left running would keep applying writes into the
	// same datadir while it's being restored. Symmetric with the restart
	// loop in AfterJobProcess.
	if !server.PointInTimeMeta.IsInPITR {
		logs, err := server.StopAllSlaves(LinkByReseed)
		if err != nil {
			cluster.LogSQL(logs, err, server.URL, "Rejoin", config.LvlErr, "Failed stop slave on server: %s %s", server.URL, err)
		}

		logs, err = cluster.pointSlaveToMasterAutoDetect(server, LinkByReseed)
		if err != nil {
			cluster.LogSQL(logs, err, server.URL, "Rejoin", config.LvlErr, "Reseed can't changing master for physical backup %s request for server: %s %s", backtype, server.URL, err)
			return err
		}
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Receive reseed physical backup %s request for server: %s", backtype, server.URL)
	cluster.dispatchPhysicalJob(server, task, false)

	return nil
}

// pipeDecryptReadCloser pairs a decrypted plaintext reader over a Restic dump
// pipe with that pipe's underlying *io.PipeReader, so closing it (as any
// io.ReadCloser consumer is expected to) also releases the pipe and lets the
// DumpSnapshot producer goroutine feeding it unwind instead of blocking
// forever on a write nobody will ever read.
type pipeDecryptReadCloser struct {
	plaintext io.Reader
	pipe      *io.PipeReader
}

func (p *pipeDecryptReadCloser) Read(b []byte) (int, error) { return p.plaintext.Read(b) }
func (p *pipeDecryptReadCloser) Close() error               { return p.pipe.Close() }

func (server *ServerMonitor) JobReseedPhysicalBackupWithPayload(backtype, backupPath string, extraPayload map[string]string) error {
	cluster := server.ClusterGroup
	if backtype == "default" {
		backtype = cluster.Conf.BackupPhysicalType
	}
	if backupPath == "" {
		return errors.New("backup path is empty")
	}
	backupfile := backupPath

	// Prevent reseed with incompatible tools
	if server.IsMariaDB() && server.DBVersion.GreaterEqual("10.1") && backtype == "xtrabackup" {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Node %s MariaDB version is greater than 10.1 and not compatible with xtrabackup. Cancelling reseed for data safety.", server.URL)
		return fmt.Errorf("Node %s MariaDB version is greater than 10.1 and not compatible with xtrabackup.", server.URL)
	}

	if !cluster.IsDiscovered() {
		return errors.New("Cluster not discovered yet")
	}

	master := cluster.GetMaster()
	if master == nil {
		return errors.New("No master found. Cancel reseed physical backup")
	}

	err := cluster.CheckPhysicalBackupToolVersion(master)
	if err != nil && cluster.Conf.BackupRestoreVersionStrict {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "%s version is not compatible with restore version on %s. Cancelling reseed for data safety.", backtype, server.URL)
		return fmt.Errorf("Node %s backup tool version is not compatible with restore version.", server.URL)
	}

	//Delete wait physical backup cookie (either tool, whichever was pending)
	server.DelWaitXtrabackupCookie()
	server.DelWaitMariabackupCookie()

	task := "reseed" + backtype
	if ok, currentTask := server.TrySetInReseedBackup(task); !ok {
		err := fmt.Errorf("Server is in reseeding state by %s", currentTask)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Concurrent reseed blocked: server %s already reseeding with %s, cannot start %s", server.URL, currentTask, task)
		return err
	}

	// If reset failed, better to stop PITR
	if server.PointInTimeMeta.IsInPITR {
		server.ReplicationLink().Stop(LinkByReseed)
		_, err := server.ReplicationLink().Remove(LinkByReseed)
		if err != nil {
			if mysqlErr, ok := err.(*mysql.MySQLError); ok && mysqlErr.Number != 1617 {
				if server.HasReseedingState(task) {
					server.SetInReseedBackup("")
				}
				return err
			}
		}
		server.SetState(stateUnconn)

		cluster.Conf.BackupPhysicalType = backtype
	}

	// Build comprehensive payload with backup metadata
	payload := map[string]string{
		"backup_path": backupfile,
		"backup_type": backtype,
		"server_url":  server.URL,
		"is_pitr":     fmt.Sprintf("%t", server.PointInTimeMeta.IsInPITR),
	}

	// Merge extra payload if provided
	for k, v := range extraPayload {
		payload[k] = v
	}

	payloadData, err := json.Marshal(payload)
	if err != nil {
		if server.HasReseedingState(task) {
			server.SetInReseedBackup("")
		}
		return fmt.Errorf("Failed to marshal payload: %v", err)
	}

	_, err = server.JobInsertTaskWithPayload(task, server.SSTPort, cluster.Conf.MonitorAddress, string(payloadData))
	if err != nil {
		if server.HasReseedingState(task) {
			server.SetInReseedBackup("")
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Receive reseed physical backup %s request for server: %s %s", backtype, server.URL, err)
		return err
	}

	// See the matching setReseedPhase call in JobReseedPhysicalBackup for why
	// this is stamped here rather than left to WaitAndSendSST alone.
	server.setReseedPhase(ReseedPhaseWaitingReceiver)

	// Set replication master to current master if not PITR. Stop every
	// channel (not just the managed one) before the hot partial-restore
	// window opens -- see the matching comment in JobReseedPhysicalBackup.
	if !server.PointInTimeMeta.IsInPITR {
		logs, err := server.StopAllSlaves(LinkByReseed)
		if err != nil {
			cluster.LogSQL(logs, err, server.URL, "Rejoin", config.LvlErr, "Failed stop slave on server: %s %s", server.URL, err)
		}

		logs, err = cluster.pointSlaveToMasterAutoDetect(server, LinkByReseed)
		if err != nil {
			cluster.LogSQL(logs, err, server.URL, "Rejoin", config.LvlErr, "Reseed can't changing master for physical backup %s request for server: %s %s", backtype, server.URL, err)
			return err
		}
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Receive reseed physical backup %s from path %s request for server: %s", backtype, backupfile, server.URL)
	cluster.dispatchPhysicalJob(server, task, false)

	return nil
}

// JobReseedPhysicalBackupFromPath maintains backward compatibility by calling the new payload-aware function
func (server *ServerMonitor) JobReseedPhysicalBackupFromPath(backtype, backupPath string) error {
	return server.JobReseedPhysicalBackupWithPayload(backtype, backupPath, nil)
}

func (server *ServerMonitor) JobFlashbackPhysicalBackup() error {
	cluster := server.ClusterGroup

	if !cluster.IsDiscovered() {
		return errors.New("Cluster not discovered yet")
	}

	master := cluster.GetMaster()
	if master == nil {
		return errors.New("No master found. Cancel flashback physical backup")
	}

	useSelfBackup := true
	backupext := ".xbtream"
	if cluster.Conf.CompressBackups {
		backupext = backupext + ".gz"
	}

	file := cluster.Conf.BackupPhysicalType + backupext
	backupfile := server.GetMyBackupDirectory() + file

	bckserver := cluster.GetBackupServer()
	if bckserver != nil && bckserver.HasBackupTypeCookie(cluster.Conf.BackupPhysicalType) {
		archived := cluster.restoreArchivedOriginal(bckserver, backupmgr.BackupMethodPhysical, cluster.Conf.BackupPhysicalType)
		if cluster.backupArtifactExists(bckserver.GetMyBackupDirectory() + file) {
			backupfile = bckserver.GetMyBackupDirectory() + file
			useSelfBackup = false
		} else if !archived {
			//Remove false cookie
			bckserver.DelBackupTypeCookie(cluster.Conf.BackupPhysicalType)
		}
	}

	if useSelfBackup {
		archived := cluster.restoreArchivedOriginal(server, backupmgr.BackupMethodPhysical, cluster.Conf.BackupPhysicalType)
		if !cluster.backupArtifactExists(backupfile) {
			//Remove false cookie
			if !archived {
				server.DelBackupTypeCookie(cluster.Conf.BackupPhysicalType)
			}
			return fmt.Errorf("Cancelling flashback. No backup file found on master for %s", cluster.Conf.BackupPhysicalType)
		}
	}

	//Delete wait physical backup cookie (either tool, whichever was pending)
	server.DelWaitXtrabackupCookie()
	server.DelWaitMariabackupCookie()

	task := "flashback" + cluster.Conf.BackupPhysicalType
	if ok, currentTask := server.TrySetInReseedBackup(task); !ok {
		err := fmt.Errorf("Server is in reseeding state by %s", currentTask)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Concurrent reseed blocked: server %s already reseeding with %s, cannot start %s", server.URL, currentTask, task)
		return err
	}

	_, err := server.JobInsertTask(task, server.SSTPort, cluster.Conf.MonitorAddress)
	if err != nil {
		if server.HasReseedingState(task) {
			server.SetInReseedBackup("")
		}
		return err
	}

	// See the matching setReseedPhase call in JobReseedPhysicalBackup for why
	// this is stamped here rather than left to WaitAndSendSST alone.
	server.setReseedPhase(ReseedPhaseWaitingReceiver)

	// Stop every channel (not just the managed one) before the hot
	// partial-restore window opens -- see the matching comment in
	// JobReseedPhysicalBackup.
	logs, err := server.StopAllSlaves(LinkByRejoin)
	if err != nil {
		cluster.LogSQL(logs, err, server.URL, "Rejoin", config.LvlErr, "Failed stop slave on server: %s %s", server.URL, err)
	}

	logs, err = cluster.pointSlaveToMasterAutoDetect(server, LinkByRejoin)
	if err != nil {
		cluster.LogSQL(logs, err, server.URL, "Rejoin", config.LvlErr, "Flashback can't changing master for physical backup %s request for server: %s %s", cluster.Conf.BackupPhysicalType, server.URL, err)
		if server.HasReseedingState(task) {
			server.SetInReseedBackup("")
		}
		return err
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Receive flashback physical backup %s request for server: %s", cluster.Conf.BackupPhysicalType, server.URL)
	cluster.dispatchPhysicalJob(server, task, true)

	return nil
}

type logicalReseedPlan struct {
	task              string
	backtype          string
	backupfile        string
	meta              *backupmgr.BackupMetadata
	splitUser         bool
	splitUserOverride bool
	restoreUser       bool
	skipMetadata      bool
	isPITR            bool
	fromPath          bool
}

func buildLogicalReseedPayload(backtype, backupPath string, splitUser, splitUserOverride, skipMetadata, isPITR bool, serverURL string, userRestore logicalReseedUserRestoreAssessment) (string, error) {
	payload := map[string]string{
		"backup_type":                       strings.TrimSpace(backtype),
		"backup_path":                       strings.TrimSpace(backupPath),
		"split_user":                        fmt.Sprintf("%t", splitUser),
		"split_user_override":               fmt.Sprintf("%t", splitUserOverride),
		"skip_metadata":                     fmt.Sprintf("%t", skipMetadata),
		"is_pitr":                           fmt.Sprintf("%t", isPITR),
		"server_url":                        strings.TrimSpace(serverURL),
		"restore_user_configured":           fmt.Sprintf("%t", userRestore.RestoreUserConfigured),
		"restore_user_effective":            fmt.Sprintf("%t", userRestore.RestoreUserEffective),
		"user_restore_preflight_applicable": fmt.Sprintf("%t", userRestore.Applicable),
		"user_sidecar_checked":              fmt.Sprintf("%t", userRestore.SidecarChecked),
		"user_sidecar_present":              fmt.Sprintf("%t", userRestore.SidecarPresent),
		"user_restore_preflight_message":    userRestore.Message,
	}
	payloadData, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("Failed to marshal logical reseed payload: %v", err)
	}
	return string(payloadData), nil
}

// logicalReseedUserRestoreAssessment is preflight-only, informational: it
// never changes what a logical reseed actually restores (that stays entirely
// governed by restoreUser as computed today, and by JobReseedMysqldump's own
// phase-two logic -- see reseedMysqldumpSystemReplaySource). It exists solely
// so an operator finds out, at plan/execution start, whether backed-up
// user/system SQL is actually going to be available, rather than only
// discovering that from JobReseedMysqldump's late phase-two no-op log after
// the (potentially long) application-data restore has already run. See
// doc/implementation/cluster/SYSTEM_ALL_RESEED_IMPLEMENTATION_STATUS.md.
type logicalReseedUserRestoreAssessment struct {
	// Applicable is false for backup formats where the mysql.users.sql.gz
	// sidecar isn't the relevant concept -- mydumper (its own per-file sidecar
	// convention) and splitdump-format mysqldump backups (system content
	// bundled as mysql.system-all.sql.gz inside the splitdump directory,
	// selected by restoreUser at restore time, not by a sidecar file's
	// presence). SidecarChecked/SidecarPresent are always false when this is
	// false; Message still explains why nothing more specific is said.
	Applicable            bool
	RestoreUserConfigured bool
	RestoreUserEffective  bool
	SidecarChecked        bool
	SidecarPresent        bool
	Message               string
}

// matchLogicalReseedBackupMeta is the single source of truth for whether meta
// may be trusted as describing backupPath, reused by both the actual restore
// dispatch (reseedMysqldumpWithMetadata) and the preflight helpers below
// (logicalReseedUsesMonolithicMysqldumpFormat, assessLogicalReseedUserRestoreAvailability's
// callers) so they can never diverge on it. meta with an empty Dest is
// trusted unconditionally (legacy/incomplete metadata that never recorded a
// destination path) -- otherwise meta.Dest must resolve to the same file as
// backupPath, or meta describes some other backup (e.g. a custom
// backup path reseed picking up stale metadata left over from an unrelated
// prior backup) and must not be trusted for this one; nil is returned in
// that case.
func matchLogicalReseedBackupMeta(meta *backupmgr.BackupMetadata, backupPath string) *backupmgr.BackupMetadata {
	if meta == nil || meta.Dest == "" {
		return meta
	}
	pathsMatch, err := comparePaths(meta.Dest, backupPath)
	if err != nil || !pathsMatch {
		return nil
	}
	return meta
}

// logicalReseedSplitUserProvenance records why splitUser holds the value it
// does. splitUser no longer gates actual restore behavior (restoreUser is
// cluster.Conf.BackupRestoreMysqlUser alone -- see JobReseedLogicalBackupPrepare);
// it is purely informational input to assessLogicalReseedUserRestoreAvailability,
// selecting which message explains why a mysql.users.sql.gz sidecar was or
// wasn't expected. Before splitUser was routed through
// resolveLogicalReseedSplitUser's trust check at all, "no split-user
// metadata" was a single message -- and, before restoreUser was decoupled
// from it, a single splitUser value -- conflating a valid backup that
// genuinely recorded backup-split-mysql-user=false with a custom
// backup path that has no trustworthy metadata at all (which could still
// inherit an unrelated prior backup's SplitUser=true).
type logicalReseedSplitUserProvenance int

const (
	// logicalReseedSplitUserProvenanceUntrusted means splitUser could not be
	// attributed to backup metadata known (via matchLogicalReseedBackupMeta)
	// to describe this exact backupPath -- e.g. no metadata at all, or
	// metadata left over from an unrelated prior backup. The common real
	// case is a custom backup path. resolveLogicalReseedSplitUser
	// defaults splitUser to false in this case -- unknown/custom is never
	// treated as "reuse whatever the last backup's contract was."
	logicalReseedSplitUserProvenanceUntrusted logicalReseedSplitUserProvenance = iota
	// logicalReseedSplitUserProvenanceMetadata means splitUser came from
	// backup metadata confirmed (via matchLogicalReseedBackupMeta) to
	// describe this exact backupPath.
	logicalReseedSplitUserProvenanceMetadata
	// logicalReseedSplitUserProvenanceOverride means splitUser was set by an
	// explicit operator override (JobReseedLogicalOptions.SplitUser), trusted
	// regardless of any metadata.
	logicalReseedSplitUserProvenanceOverride
)

// resolveLogicalReseedSplitUser is the single source of truth for a logical
// reseed's splitUser value and its provenance, so preflight messaging/payload
// can never diverge the way it could before this: an explicit operator
// override always wins; otherwise only backup metadata
// matchLogicalReseedBackupMeta confirms describes this exact backupfile may
// set splitUser; any other metadata (absent, or left over from an unrelated
// backup -- the concrete case this closes: a custom backup path
// colliding with stale metadata from a different prior backup) is treated as
// unknown, not as "reuse whatever the last backup's contract was", and
// splitUser defaults to false. Note splitUser no longer gates actual restore
// behavior (see restoreUser's own computation) -- this only controls which
// preflight message is shown.
func resolveLogicalReseedSplitUser(meta *backupmgr.BackupMetadata, backupfile string, override *bool) (trustedMeta *backupmgr.BackupMetadata, splitUser bool, provenance logicalReseedSplitUserProvenance) {
	trustedMeta = matchLogicalReseedBackupMeta(meta, backupfile)
	if trustedMeta != nil {
		splitUser = trustedMeta.SplitUser
		provenance = logicalReseedSplitUserProvenanceMetadata
	}
	if override != nil {
		splitUser = *override
		provenance = logicalReseedSplitUserProvenanceOverride
	}
	return trustedMeta, splitUser, provenance
}

// logicalReseedUsesMonolithicMysqldumpFormat reports whether backupfile, for
// backtype, will be restored via the monolithic JobReseedMysqldump path (and
// therefore consults the mysql.users.sql.gz sidecar) rather than the
// splitdump-native path (JobReseedSplitdumpWithMysql) or mydumper. Reuses the
// exact detection reseedMysqldumpWithMetadata/reseedMysqldumpWithSplitdump
// apply at execution time -- including matchLogicalReseedBackupMeta's
// path-match trust rule -- so preflight messaging and actual restore
// behavior never disagree about which format a given backup is.
func logicalReseedUsesMonolithicMysqldumpFormat(backtype, backupfile string, meta *backupmgr.BackupMetadata) bool {
	if backtype != config.ConstBackupLogicalTypeMysqldump && backtype != "script" {
		return false
	}
	meta = matchLogicalReseedBackupMeta(meta, backupfile)
	if meta != nil && (meta.SplitDump || isSplitDumpName(meta.Dest)) {
		return false
	}
	if isSplit, err := isSplitDumpDir(backupfile); err == nil && isSplit {
		return false
	}
	return true
}

// assessLogicalReseedUserRestoreAvailability computes the preflight
// assessment for a logical reseed's user/system SQL restore. It deliberately
// never reads the dump itself -- only cluster config, already-resolved
// backup metadata/override, the cheap format check above, and at most a
// single Stat of the mysql.users.sql.gz sidecar path -- so it adds no new
// dump-scanning cost to reseed planning or execution.
func assessLogicalReseedUserRestoreAvailability(backupfile string, restoreUserConfigured, splitUser bool, splitUserProvenance logicalReseedSplitUserProvenance, monolithicFormat bool) logicalReseedUserRestoreAssessment {
	a := logicalReseedUserRestoreAssessment{
		Applicable:            monolithicFormat,
		RestoreUserConfigured: restoreUserConfigured,
		// restoreUserConfigured alone, matching the actual restoreUser formula
		// (JobReseedLogicalBackupPrepare et al.) -- splitUser no longer gates
		// real restore behavior, only which message below is shown.
		RestoreUserEffective: restoreUserConfigured,
	}

	if !restoreUserConfigured {
		a.Message = "User restore disabled by configuration (backup-restore-mysql-user); backed-up user/system SQL will be skipped."
		return a
	}
	if !monolithicFormat {
		a.Message = "User restore enabled; this backup's format restores user/system content internally (not via a mysql.users.sql.gz sidecar)."
		return a
	}

	// restoreUser no longer depends on splitUser: JobReseedMysqldump always
	// checks for inline mysql.system-all content and, failing that, the
	// mysql.users.sql.gz sidecar, whenever restore-user is enabled -- so the
	// sidecar is always worth checking here too, regardless of splitUser.
	// splitUser/splitUserProvenance only refine *why* a sidecar may or may not
	// have been expected, once the check comes back empty.
	present, statErr := hasMysqldumpUserSidecar(backupfile)
	a.SidecarChecked = statErr == nil
	a.SidecarPresent = present
	switch {
	case statErr != nil:
		a.Message = fmt.Sprintf("User restore enabled; could not check for the mysql.users.sql.gz sidecar for this backup: %s. Reseed will continue; inline system content in the dump, if any, is still checked.", statErr)
	case present:
		a.Message = "User restore enabled; mysql.users.sql.gz sidecar found for this backup. If inline system content also exists in the dump, the dump remains authoritative."
	case splitUser:
		a.Message = "User restore enabled, but the mysql.users.sql.gz sidecar is missing for this backup. Reseed will continue; user restore will only occur if inline system content exists in the dump."
	default:
		switch splitUserProvenance {
		case logicalReseedSplitUserProvenanceOverride:
			a.Message = "User restore is enabled in configuration, and split-user was explicitly set to false for this reseed (no sidecar expected, and none was found); reseed will continue, and user restore will only occur if inline system content exists in the dump."
		case logicalReseedSplitUserProvenanceMetadata:
			a.Message = "User restore is enabled in configuration; this backup's own metadata records no split-user sidecar (backup-split-mysql-user was off when it was taken), and none was found. Reseed will continue; user restore will only occur if inline system content exists in the dump."
		default:
			a.Message = "User restore is enabled in configuration, but no backup metadata could be matched to this backup path (e.g. a custom path, or metadata belonging to a different backup), and no mysql.users.sql.gz sidecar was found. Reseed will continue; user restore will only occur if inline system content exists in the dump."
		}
	}
	return a
}

// resolveLogicalReseedUserRestore is the single place every logical-reseed/
// flashback entry point derives splitUser, restoreUser, and the preflight
// assessment from. Introduced after a flashback call site
// (JobFlashbackLogicalBackup) was found still repeating the old, pre-fix
// inline formula (cluster.Conf.BackupRestoreMysqlUser && meta.SplitUser) by
// hand -- entirely bypassing resolveLogicalReseedSplitUser/
// matchLogicalReseedBackupMeta/assessLogicalReseedUserRestoreAvailability,
// so it had neither the metadata-trust fix nor the restoreUser/splitUser
// decoupling. Routing every call site through one function instead of
// repeating this same handful of lines makes that class of divergence
// structurally harder to reintroduce: there is no formula left to copy
// incorrectly.
func resolveLogicalReseedUserRestore(cluster *Cluster, backtype, backupfile string, meta *backupmgr.BackupMetadata, override *bool) (restoreUser bool, splitUser bool, assessment logicalReseedUserRestoreAssessment) {
	_, splitUser, provenance := resolveLogicalReseedSplitUser(meta, backupfile, override)
	restoreUser = cluster.Conf.BackupRestoreMysqlUser
	monolithicFormat := logicalReseedUsesMonolithicMysqldumpFormat(backtype, backupfile, meta)
	assessment = assessLogicalReseedUserRestoreAvailability(backupfile, cluster.Conf.BackupRestoreMysqlUser, splitUser, provenance, monolithicFormat)
	return restoreUser, splitUser, assessment
}

func snapshotLogicalBackupMeta(server *ServerMonitor) *backupmgr.BackupMetadata {
	if server == nil {
		return nil
	}
	server.backupMetaMutex.Lock()
	defer server.backupMetaMutex.Unlock()
	if server.LastBackupMeta.Logical == nil {
		return nil
	}
	metaCopy := *server.LastBackupMeta.Logical
	return &metaCopy
}

func (server *ServerMonitor) JobReseedLogicalBackup(ctx context.Context, backtype string) error {
	if server.IsPostgreSQLHost() {
		return server.postgresReseedFromBackup(config.ConstTaskPgRestoreLogical)
	}
	_, err := server.JobReseedLogicalBackupPrepare(ctx, backtype)
	return err
}

func (server *ServerMonitor) JobReseedLogicalBackupPrepare(ctx context.Context, backtype string) (*logicalReseedPlan, error) {
	var err error
	cluster := server.ClusterGroup
	// a ColumnStore replica's seed is its schema replicated from the master (#2021)
	if server.isColumnstoreReplica() {
		if err := server.RebootstrapColumnstoreReplica(); err != nil {
			return nil, err
		}
		server.DelWaitLogicalBackupCookie()
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if backtype == "default" {
		backtype = cluster.Conf.BackupLogicalType
	}
	if backtype == config.ConstBackupLogicalTypeDumpling {
		return nil, errors.New("Logical reseed with dumpling is not supported")
	}
	task := "reseed" + backtype
	isPITR := server.PointInTimeMeta.IsInPITR

	if !cluster.IsDiscovered() {
		return nil, errors.New("Cluster not discovered yet")
	}

	master := cluster.GetMaster()
	if master == nil {
		return nil, errors.New("No master found")
	}

	if _, err := os.Stat(cluster.GetMysqlclientPath()); os.IsNotExist(err) {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "File does not exist %s", cluster.GetMysqlclientPath())
		return nil, err
	}

	if backtype == config.ConstBackupLogicalTypeMydumper && cluster.VersionsMap.Get("mydumper") == nil {
		return nil, errors.New("No mydumper version found")
	}

	useMaster := true
	source := master
	var dest string
	var destCandidates []string
	switch backtype {
	case config.ConstBackupLogicalTypeMysqldump, "script":
		dest = "mysqldump.sql.gz"
		destCandidates = []string{"mysqldump.sql.gz", "splitdump"}
	case config.ConstBackupLogicalTypeMydumper:
		dest = "mydumper"
	case config.ConstBackupLogicalTypeDumpling:
		dest = "dumpling"
	}
	if len(destCandidates) == 0 {
		destCandidates = []string{dest}
	}

	// The newest catalogued backup the CURRENT primary can still serve, chosen and checked here,
	// before any cookie, lock or replication statement (a chosen backup kept only in the archive is
	// fetched back first, as the old choice did): a backup the primary
	// purged past restores and then stops the replica with error 1236 (#2398). Left to the old
	// choice (the backup server's, else the primary's folder): a point-in-time restore (it
	// replays the archived binary logs, not the primary's), a load script (it seeds the
	// replica itself) and the staging standalone (it does not replicate from the primary).
	var selected *reseedCandidate
	if !isPITR && cluster.Conf.BackupLoadScript == "" && !cluster.IsActiveStagingServer(server) {
		sel, none := cluster.selectLogicalReseedBackup(server, master, backtype)
		if none != nil {
			if none.TargetSpecific {
				server.setTargetReseedRefusal(master, none.Error(), reseedRefusedBeforeEffect)
			} else {
				server.setReseedRefusal(false, master, none.Error(), reseedRefusedBeforeEffect)
			}
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Logical reseed of %s refused before any change: %s", server.URL, none.Error())
			return nil, none
		}
		if sel.Archived {
			cluster.restoreArchivedOriginal(sel.Server, backupmgr.BackupMethodLogical, backtype)
			if !cluster.backupArtifactExists(sel.Path) {
				err := fmt.Errorf("backup %d of %s is only in the archive and could not be fetched back to %s", sel.Meta.Id, sel.Server.URL, sel.Path)
				server.setReseedRefusal(false, master, err.Error(), reseedRefusedBeforeEffect)
				return nil, err
			}
		}
		// the verdict is for the primary that was read, and the fetch above can take long: a
		// failover meanwhile makes it void
		if perr := cluster.primaryUnchanged(master); perr != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Logical reseed of %s refused before any change: %s", server.URL, perr)
			return nil, perr
		}
		selected = sel
	}

	var backupfile string
	bckserver := cluster.GetBackupServer()
	if selected != nil {
		backupfile, source, bckserver, useMaster = selected.Path, selected.Server, selected.Server, false
	}
	if selected == nil && bckserver != nil && bckserver.HasBackupTypeCookie(backtype) {
		archived := cluster.restoreArchivedOriginal(bckserver, backupmgr.BackupMethodLogical, backtype)
		if resolved, ok := resolveLogicalBackupPathFromMeta(bckserver, backtype); ok {
			backupfile = resolved
			useMaster = false
			source = bckserver
		} else if resolved, ok := findExistingBackupPath(bckserver, destCandidates); ok {
			backupfile = resolved
			useMaster = false
			source = bckserver
		} else if !archived {
			//Remove false cookie
			bckserver.DelBackupTypeCookie(backtype)
		}
	}

	masterArchived := false
	if backupfile == "" {
		masterArchived = cluster.restoreArchivedOriginal(master, backupmgr.BackupMethodLogical, backtype)
		if resolved, ok := resolveLogicalBackupPathFromMeta(master, backtype); ok {
			backupfile = resolved
		} else if resolved, ok := findExistingBackupPath(master, destCandidates); ok {
			backupfile = resolved
		} else {
			backupfile = master.GetMyBackupDirectory() + dest
		}
	}

	if useMaster {
		if cluster.isDiscoveredBackupPath(backupfile) {
			return nil, fmt.Errorf("No backup file found on master for %s: %s was discovered in the backup folder, reseed from it on request", backtype, backupfile)
		}
		if err := cluster.backupFileLocked(backupfile); err != nil {
			return nil, fmt.Errorf("No usable backup file on master for %s: %w", backtype, err)
		}
		if !cluster.backupArtifactExists(backupfile) {
			//Remove false cookie
			if !masterArchived {
				master.DelBackupTypeCookie(backtype)
			}
			return nil, fmt.Errorf("No backup file found on master for %s", backtype)
		}

		bckserver = master
	}

	err = cluster.CheckLogicalBackupToolVersion(bckserver)
	if err != nil && cluster.Conf.BackupRestoreVersionStrict {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "%s version is not compatible with restore version on %s. Cancelling reseed for data safety.", backtype, server.URL)
		return nil, fmt.Errorf("Node %s backup tool version is not compatible with restore version.", server.URL)
	}

	// refused before the reseed takes its lock or touches anything: its START would run
	// replication from the old position before the reseed positions it
	if backtype == config.ConstBackupLogicalTypeMysqldump && !isPITR {
		if unpositioned, derr := dumpStartsReplicationUnpositioned(backupfile); derr == nil && unpositioned {
			return nil, errDumpStartsUnpositioned(backupfile)
		}
	}

	if ok, currentTask := server.TrySetInReseedBackup(task); !ok {
		err := fmt.Errorf("Server is in reseeding state by %s", currentTask)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Concurrent reseed blocked: server %s already reseeding with %s, cannot start %s", server.URL, currentTask, task)
		return nil, err
	}

	server.clearReseedRefusal(false)

	// Stamp the real start time now, before the potentially slow work below
	// (StopSlave/ResetSlave for PITR). No JobInsertTask call anywhere in this
	// function, so there is no DB row.
	server.JobsUpdateStateRuntimeOnly(task, "", 1, 0)

	resetReseed := func() {
		if server.HasReseedingState(task) {
			server.SetInReseedBackup("")
		}
	}

	//Delete wait logical backup cookie
	server.DelWaitLogicalBackupCookie()

	// whether this request attempts to stop and reset the link, and records it (WARN0252): the job's refusal depends on it
	requestStopAttempted := false

	// If reset failed, better to stop PITR
	if isPITR {
		server.ReplicationLink().Stop(LinkByReseed)
		_, err := server.ReplicationLink().Remove(LinkByReseed)
		if err != nil {
			if mysqlErr, ok := err.(*mysql.MySQLError); ok && mysqlErr.Number != 1617 {
				resetReseed()
				server.JobsUpdateStateRuntimeOnly(task, err.Error(), 5, 1)
				return nil, err
			}
		}
		server.SetState(stateUnconn)
	} else if requestAttemptsLinkStop(backtype, len(server.NativeReplications())) {
		requestStopAttempted = true
		// The replica's positions are cleared when the reseed is requested, not only right
		// before the restore: cleared there, a MariaDB replica with parallel replication that
		// was replicating with GTID stayed idle after the positional START SLAVE, with no
		// error (lab, MariaDB 10.11). RESET SLAVE without ALL: the positions and relay logs
		// go, the link stays (law T27, #2093). With several channels it is skipped, as in
		// ProcessReseedLogical.
		if logs, err := server.ReplicationLink().Stop(LinkByReseed); err != nil && !noReplicationChannel(err) {
			cluster.LogSQL(logs, err, server.URL, "Rejoin", config.LvlErr, "Failed stop slave on server: %s %s", server.URL, err)
		}
		server.markReseedStoppedLinks([]string{cluster.Conf.MasterConn}, "reseed requested from "+backupfile)
		if logs, err := server.ReplicationLink().ResetPositions(LinkByReseed); err != nil && !noReplicationChannel(err) {
			cluster.LogSQL(logs, err, server.URL, "Rejoin", config.LvlErr, "Failed reset slave positions on server: %s %s", server.URL, err)
		}
	}

	meta := snapshotLogicalBackupMeta(source)
	restoreUser, splitUser, userRestoreAssessment := resolveLogicalReseedUserRestore(cluster, backtype, backupfile, meta, nil)
	// Not logged here: ProcessReseedLogical re-derives and logs this same
	// assessment at LvlInfo when it actually runs ("Logical reseed
	// user/system restore for..."), which now follows prepare within seconds.
	payload, err := buildLogicalReseedPayload(backtype, backupfile, splitUser, false, false, isPITR, server.URL, userRestoreAssessment)
	if err != nil {
		resetReseed()
		server.JobsUpdateStateRuntimeOnly(task, err.Error(), 5, 1)
		return nil, err
	}

	if selected != nil {
		// the job restores this backup or refuses: it never falls back to another one
		if payload, err = addLogicalReseedSelection(payload, selected); err != nil {
			resetReseed()
			server.JobsUpdateStateRuntimeOnly(task, err.Error(), 5, 1)
			return nil, err
		}
		if requestStopAttempted {
			if payload, err = addLogicalReseedRequestStopAttempt(payload); err != nil {
				resetReseed()
				server.JobsUpdateStateRuntimeOnly(task, err.Error(), 5, 1)
				return nil, err
			}
		}
	}

	server.JobsUpdatePayloadRuntimeOnly(task, payload)
	cluster.SetState("WARN0075", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(cluster.GetErrorList()["WARN0075"], backtype, server.URL), ErrFrom: "JOB", ServerUrl: server.URL})

	plan := &logicalReseedPlan{
		task:         task,
		backtype:     backtype,
		backupfile:   backupfile,
		meta:         meta,
		splitUser:    splitUser,
		restoreUser:  restoreUser,
		skipMetadata: false,
		isPITR:       isPITR,
		fromPath:     false,
	}

	return plan, nil
}

func (server *ServerMonitor) JobReseedLogicalBackupProcess(ctx context.Context, plan *logicalReseedPlan) error {
	if plan == nil {
		return errors.New("Logical reseed plan is nil")
	}
	if plan.task == "" {
		return errors.New("Logical reseed task is empty")
	}
	gen, err := server.processReseedLogical(plan.task)
	if errors.Is(err, errReseedNotPublished) {
		// the job ran nothing: the row, if any, is not this run's to close
		return err
	}
	// the jobs-table row the prepare inserted (SQL jobs mode) is closed with this outcome, unless the task was
	// reserved again by a request while the job ran: the row, if any, is that request's
	server.whileOwningReservation(gen, plan.task, "jobs row", func() { server.closeLogicalReseedJobRow(plan.task, err) })
	return err
}

type JobReseedLogicalOptions struct {
	SplitUser    *bool
	SkipMetadata bool
	// Staged: the backup kept only in its archive that the request fetched and checked
	// (reseedFromArchivedBackup). The job restores that copy, with that record's metadata.
	Staged *stagedArchiveBackup
}

func formatMysqlRestoreError(stderr string) string {
	const (
		maxLines = 6
		maxBytes = 2048
	)
	trimmed := strings.TrimSpace(stderr)
	if trimmed == "" {
		return ""
	}
	lines := strings.Split(trimmed, "\n")
	filtered := make([]string, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		filtered = append(filtered, line)
	}
	if len(filtered) == 0 {
		return ""
	}
	var errLines []string
	for _, line := range filtered {
		lower := strings.ToLower(line)
		if strings.Contains(lower, "error") || strings.Contains(lower, "fatal") {
			errLines = append(errLines, line)
		}
	}
	if len(errLines) == 0 {
		errLines = filtered
	}
	if len(errLines) > maxLines {
		errLines = errLines[len(errLines)-maxLines:]
	}
	msg := strings.Join(errLines, "\n")
	if len(msg) > maxBytes {
		msg = msg[:maxBytes-3] + "..."
	}
	return strings.TrimSpace(msg)
}

func (server *ServerMonitor) executeMysqlRestore(reader io.Reader, force bool) error {
	return server.executeMysqlRestoreContext(context.Background(), reader, force)
}

func (server *ServerMonitor) executeMysqlRestoreContext(ctx context.Context, reader io.Reader, force bool) error {
	if reader == nil {
		return fmt.Errorf("mysql restore reader is nil")
	}

	cluster := server.ClusterGroup
	if cluster == nil {
		return fmt.Errorf("cluster not available")
	}

	if ctx == nil {
		ctx = context.Background()
	}

	mysqlPath := cluster.GetMysqlclientPath()
	if strings.TrimSpace(mysqlPath) == "" {
		return fmt.Errorf("mysql client path is empty")
	}
	if _, err := os.Stat(mysqlPath); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose,
			config.ConstLogModBackupStream,
			config.LvlErr,
			"mysql client not found at %s: %s", mysqlPath, err)
		return fmt.Errorf("mysql client not found at %s: %w", mysqlPath, err)
	}

	cliParams := append(cluster.GetDumpCredentials(server), server.GetSSLClientParam("client")...)
	cliParams = append(cliParams, strings.Split(cluster.Conf.BackupMysqlclientOptions, " ")...)
	if force && !slices.Contains(cliParams, "--force") {
		cliParams = append(cliParams, "--force")
	}
	cmd := exec.CommandContext(ctx, cluster.GetMysqlclientPath(), misc.RemoveEmptyString(cliParams)...)
	cmd.Stdin = reader
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		errOutput := formatMysqlRestoreError(stderr.String())
		if errOutput == "" {
			errOutput = err.Error()
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose,
			config.ConstLogModBackupStream,
			config.LvlErr,
			"mysql restore failed: %s", errOutput)
		return fmt.Errorf("mysql restore failed: %s: %w", errOutput, err)
	}

	return nil
}

// reseedArmedHook is called by JobReseedLogicalBackupFromPathPrepare between the reservation of the reseed
// task (TrySetInReseedBackup) and the publication of its payload. It exists for the tests that pause a
// request in that interval; it is nil in production.
var reseedArmedHook func(server *ServerMonitor, task string)

func (server *ServerMonitor) JobReseedLogicalBackupFromPathWithOptions(ctx context.Context, backtype, backupPath string, opts JobReseedLogicalOptions) error {
	_, err := server.JobReseedLogicalBackupFromPathPrepare(ctx, backtype, backupPath, opts)
	return err
}

func (server *ServerMonitor) JobReseedLogicalBackupFromPathPrepare(ctx context.Context, backtype, backupPath string, opts JobReseedLogicalOptions) (*logicalReseedPlan, error) {
	var err error
	cluster := server.ClusterGroup
	if err := server.refuseColumnstoreReplicaDump(); err != nil {
		return nil, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if backtype == "default" {
		backtype = cluster.Conf.BackupLogicalType
	}
	if backtype == config.ConstBackupLogicalTypeDumpling {
		return nil, errors.New("Logical reseed with dumpling is not supported")
	}
	if backupPath == "" {
		return nil, errors.New("backup path is empty")
	}
	backupfile := backupPath
	task := "reseed" + backtype
	isPITR := server.PointInTimeMeta.IsInPITR

	if !cluster.IsDiscovered() {
		return nil, errors.New("Cluster not discovered yet")
	}

	master := cluster.GetMaster()
	if master == nil {
		return nil, errors.New("No master found")
	}

	if _, err := os.Stat(cluster.GetMysqlclientPath()); os.IsNotExist(err) {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "File does not exist %s", cluster.GetMysqlclientPath())
		return nil, err
	}

	if backtype == config.ConstBackupLogicalTypeMydumper && cluster.VersionsMap.Get("mydumper") == nil {
		return nil, errors.New("No mydumper version found")
	}

	if err = cluster.CheckLogicalBackupToolVersion(master); err != nil && cluster.Conf.BackupRestoreVersionStrict {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "%s version is not compatible with restore version on %s. Cancelling reseed for data safety.", backtype, server.URL)
		return nil, fmt.Errorf("Node %s backup tool version is not compatible with restore version.", server.URL)
	}

	// a request for a backup kept in the archive publishes its job (task entry and payload) after it armed
	// the task: the dispatcher leaves the server alone until it has (TrySetInReseedBackupPublishing)
	ok, currentTask, gen := server.trySetInReseedBackupGen(task, opts.Staged != nil)
	if !ok {
		err := fmt.Errorf("Server is in reseeding state by %s", currentTask)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Concurrent reseed blocked: server %s already reseeding with %s, cannot start %s", server.URL, currentTask, task)
		return nil, err
	}
	if opts.Staged != nil {
		// only the request that armed the task ends its publication (a request that lost the race returned above)
		defer server.endReseedPublishingOf(gen)
	}
	// the request releases its own reservation only: a cancel may have released it, and another request reserved the
	// same task name since (#2398)
	resetReseed := func() {
		server.releaseReseedOf(gen)
	}

	// test seam: nil in production. Called once the task is reserved and before the payload is built
	// and stored, the interval in which a dispatch can see the previous task entry.
	if hook := reseedArmedHook; hook != nil {
		hook(server, task)
	}

	// a staged backup is never restored in point-in-time recovery: refused before the link is
	// stopped (the request refuses it too; a server that entered it since the request)
	if isPITR && opts.Staged != nil {
		resetReseed()
		return nil, fmt.Errorf("%s is in point-in-time recovery: not supported from an archived backup", server.URL)
	}

	//Delete wait logical backup cookie
	server.DelWaitLogicalBackupCookie()

	// If reset failed, better to stop PITR
	if isPITR {
		server.ReplicationLink().Stop(LinkByReseed)
		_, err := server.ReplicationLink().Remove(LinkByReseed)
		if err != nil {
			if mysqlErr, ok := err.(*mysql.MySQLError); ok && mysqlErr.Number != 1617 {
				resetReseed()
				return nil, err
			}
		}
		server.SetState(stateUnconn)
	}

	meta := snapshotLogicalBackupMeta(master)
	if opts.Staged != nil {
		// the chosen record's own metadata, never the primary's last backup's
		stagedMeta := opts.Staged.Meta
		meta = &stagedMeta
	}
	splitUserOverride := opts.SplitUser != nil
	restoreUser, splitUser, userRestoreAssessment := resolveLogicalReseedUserRestore(cluster, backtype, backupfile, meta, opts.SplitUser)
	// Not logged here: see the matching comment in JobReseedLogicalBackupPrepare
	// -- ProcessReseedLogical logs this same assessment at LvlInfo when it
	// actually runs.
	payload, err := buildLogicalReseedPayload(backtype, backupfile, splitUser, splitUserOverride, opts.SkipMetadata, isPITR, server.URL, userRestoreAssessment)
	if err == nil && opts.Staged != nil {
		// a server in point-in-time recovery had its link stopped above
		payload, err = addStagedSelection(payload, opts.Staged, isPITR)
	}
	if err != nil {
		resetReseed()
		return nil, err
	}

	_, err = server.storeReseedEntryHeldBy(gen, task, "0", cluster.Conf.MonitorAddress, payload)
	if err != nil {
		resetReseed()
		return nil, err
	}

	plan := &logicalReseedPlan{
		task:              task,
		backtype:          backtype,
		backupfile:        backupfile,
		meta:              meta,
		splitUser:         splitUser,
		splitUserOverride: splitUserOverride,
		restoreUser:       restoreUser,
		skipMetadata:      opts.SkipMetadata,
		isPITR:            isPITR,
		fromPath:          true,
	}

	return plan, nil
}

func findExistingBackupPath(server *ServerMonitor, candidates []string) (string, bool) {
	discovered := server.ClusterGroup.discoveredBackupPaths()
	for _, name := range candidates {
		path := server.GetMyBackupDirectory() + name
		// a backup found in the folder without metadata is never restored automatically:
		// its time may be a copy's (backup_discovery.go); it is reseeded on request only
		if discovered[filepath.Clean(path)] {
			continue
		}
		if _, err := os.Stat(path); err == nil {
			return path, true
		}
		// An encrypted backup replaces the plaintext artifact with a
		// ".enc"/".tar.enc" sibling (see finalizeBackupEncryption); the
		// caller's later open/decrypt (openRestoreArtifactStream /
		// resolveRestoreArtifactPath) resolves it from this same path.
		if _, err := os.Stat(path + ".enc"); err == nil {
			return path, true
		}
		if _, err := os.Stat(path + ".tar.enc"); err == nil {
			return path, true
		}
	}
	return "", false
}

func resolveLogicalBackupPathFromMeta(server *ServerMonitor, backtype string) (string, bool) {
	if server == nil {
		return "", false
	}
	server.backupMetaMutex.Lock()
	meta := server.LastBackupMeta.Logical
	if meta == nil || !meta.Completed || meta.Discovered {
		server.backupMetaMutex.Unlock()
		return "", false
	}
	if meta.BackupTool != "" && meta.BackupTool != backtype {
		server.backupMetaMutex.Unlock()
		return "", false
	}
	dest := strings.TrimSpace(meta.Dest)
	server.backupMetaMutex.Unlock()
	if dest == "" {
		return "", false
	}
	if !filepath.IsAbs(dest) {
		dest = filepath.Join(server.GetMyBackupDirectory(), dest)
	}
	if _, err := os.Stat(dest); err != nil {
		return "", false
	}
	return dest, true
}

func isSplitDumpDir(path string) (bool, error) {
	// An encrypted mysqldump directory artifact is only ever a splitdump
	// (finalizeBackupEncryption archives directories to ".tar.enc"). The
	// path may be the encrypted name itself (metadata Dest) or the
	// plaintext-style name with an encrypted sibling (discovery fallback
	// when no metadata is loaded, e.g. a fresh Repman host).
	if strings.HasSuffix(path, ".tar.enc") {
		return true, nil
	}
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			if fileExists(path + ".tar.enc") {
				return true, nil
			}
			if fileExists(path + ".enc") {
				return false, nil
			}
		}
		return false, err
	}
	if !info.IsDir() {
		return false, nil
	}
	metadataPath := filepath.Join(path, "metadata")
	if metaInfo, err := os.Stat(metadataPath); err == nil && !metaInfo.IsDir() {
		return true, nil
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if strings.HasSuffix(name, ".sql") || strings.HasSuffix(name, ".sql.gz") {
			return true, nil
		}
	}
	return false, nil
}

func (server *ServerMonitor) reseedMysqldumpWithSplitdump(ctx context.Context, backupPath string, restoreUser bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	isSplit, err := isSplitDumpDir(backupPath)
	if err != nil {
		return err
	}
	if isSplit {
		cluster := server.ClusterGroup
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo,
			"Splitdump detected at %s; restoring with mysql client", backupPath)
		return server.JobReseedSplitdumpWithMysql(ctx, backupPath, restoreUser)
	}
	return server.JobReseedMysqldump(ctx, backupPath, restoreUser)
}

func (server *ServerMonitor) reseedMysqldumpWithMetadata(ctx context.Context, backupPath string, restoreUser bool, meta *backupmgr.BackupMetadata) error {
	if ctx == nil {
		ctx = context.Background()
	}
	meta = matchLogicalReseedBackupMeta(meta, backupPath)
	if meta != nil && (meta.SplitDump || isSplitDumpName(meta.Dest)) {
		cluster := server.ClusterGroup
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo,
			"Splitdump metadata detected for %s; restoring with mysql client", backupPath)
		return server.JobReseedSplitdumpWithMysql(ctx, backupPath, restoreUser)
	}
	return server.reseedMysqldumpWithSplitdump(ctx, backupPath, restoreUser)
}

// ---------------------------------------------------------------------------
// Native Go splitdump loader (replaces the `mysql --force` subprocess).
//
// The subprocess path piped each shard to `mysql --force`, which skips a failing
// statement and still exits 0. executeMysqlRestoreContext only inspected stderr
// on a non-zero exit, so any shard that errored (typically the first shard, which
// carries LOCK TABLES / DISABLE KEYS and loses the deadlock race under N-way
// parallel load) was reported as a successful restore with its rows silently
// dropped. This loader instead runs every shard over a dedicated pinned
// connection, batches INSERT/REPLACE into transactions, RETRIES on transient
// InnoDB lock contention, and returns any other error so the restore fails loud.
// ---------------------------------------------------------------------------

const (
	splitdumpLockRetryMax    = 8
	splitdumpBatchStatements = 500
	splitdumpRetryBaseDelay  = 50 * time.Millisecond
	splitdumpRetryMaxDelay   = 5 * time.Second
)

// isRetryableDBError reports whether err is a transient InnoDB lock error that a
// plain transaction replay can resolve (deadlock victim / lock-wait timeout).
func isRetryableDBError(err error) bool {
	if err == nil {
		return false
	}
	var me *mysql.MySQLError
	if errors.As(err, &me) {
		switch me.Number {
		case 1213, 1205: // ER_LOCK_DEADLOCK, ER_LOCK_WAIT_TIMEOUT
			return true
		}
	}
	return false
}

func splitdumpRetryDelay(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	d := splitdumpRetryBaseDelay << uint(attempt-1)
	if d <= 0 || d > splitdumpRetryMaxDelay {
		return splitdumpRetryMaxDelay
	}
	return d
}

// prepareRestoreConn applies per-session state to a dedicated bulk-load
// connection: slow-log normalization and FK/UNIQUE checks disabled. These three
// statements are identical on MySQL and MariaDB. It owns neither of the two
// decisions that need version/flavor or topology awareness:
//   - binlog on/off (master vs slave) is realized at connection-acquisition time
//     (GetConnNoBinlog for a slave reseed vs a plain pinned conn for a master
//     restore), per the decision taken in buildLogicalRestorePreamble;
//   - the one-time binlog reset is done via the version-aware server.ResetMaster()
//     (which handles MySQL 8.4's RESET BINARY LOGS AND GTIDS vs RESET MASTER).
func (server *ServerMonitor) prepareRestoreConn(ctx context.Context, conn *sqlx.Conn) error {
	for _, q := range []string{
		"SET SESSION long_query_time=10",
		"SET SESSION FOREIGN_KEY_CHECKS=0",
		"SET SESSION UNIQUE_CHECKS=0",
	} {
		if _, err := conn.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	return nil
}

// restoreSystemCatalog replays a published mysql.system-all splitdump artifact
// (gzip-compressed SQL) over a single pinned connection. It is the narrow,
// dedicated phase-two path shared by normal splitdump restore (dispatched from
// restoreSplitdumpWithMysql) and direct-reseed catalogue replay: FK/UNIQUE
// session state only (prepareRestoreConn), then a plain statement stream —
// every INSTALL PLUGIN skip decision is made per-statement inside
// execSplitdumpSingle via a live dbhelper lookup, so this function carries no
// policy logic of its own. It deliberately never calls
// buildLogicalRestorePreamble, ResetMaster, or applies GTID — those stay
// exclusively in the callers that own the one-time, restore-wide binlog/GTID
// decisions.
//
// progressed reports whether any statement actually committed against conn
// before err (if any). Callers that drive retry orchestration (direct-reseed
// phase two, RetryDirectReseedSystemCatalog) use this to distinguish "failed
// before touching the destination" (safe to retry the whole artifact from the
// beginning) from "failed after partially applying the catalogue" (not safe —
// most --system=all statement classes besides INSTALL PLUGIN are not proven
// replay-idempotent). Callers that don't drive retry (restoreSplitdumpWithMysql's
// normal splitdump dispatch) may ignore it.
func (server *ServerMonitor) restoreSystemCatalog(ctx context.Context, conn *sqlx.Conn, systemArtifactPath string) (progressed bool, err error) {
	var progress atomic.Bool
	if err := server.prepareRestoreConn(ctx, conn); err != nil {
		return false, err
	}

	file, err := os.Open(systemArtifactPath)
	if err != nil {
		return false, err
	}
	defer file.Close()

	var reader io.Reader = server.countReseedReader(file)
	if strings.HasSuffix(strings.ToLower(systemArtifactPath), ".gz") {
		cluster := server.ClusterGroup
		parallelBlocks := cluster.getSanitizedParallelBlocks(config.ConstLogModTask)
		bufferSize := cluster.getSanitizedDecompressBufferSize(config.ConstLogModTask)
		gzReader, err := gzip.NewReaderN(reader, bufferSize, parallelBlocks)
		if err != nil {
			return false, err
		}
		defer gzReader.Close()
		reader = gzReader
	}

	execErr := server.streamSplitdumpStatements(ctx, conn, reader, systemArtifactPath, &progress)
	return progress.Load(), execErr
}

// restoreSplitdumpFileGo loads a single splitdump file over the supplied dedicated
// connection. It preserves the mysql.* special-casing of the subprocess path
// (gtid_slave_pos skip, missing-table skip) and optionally strips DEFINER clauses.
// mysql.system-all is never routed through here: restoreSystemCatalog is the
// dedicated phase-two path for that file (see restoreSplitdumpWithMysql's
// dispatch), and any INSTALL PLUGIN skip decision is made per-statement in
// execSplitdumpSingle via a live dbhelper lookup.
func (server *ServerMonitor) restoreSplitdumpFileGo(ctx context.Context, conn *sqlx.Conn, path string, stripDefiner bool) error {
	cluster := server.ClusterGroup

	schema := splitdump.SchemaFromFilename(path)
	table := splitdump.TableFromFilename(path)
	if schema == "mysql" {
		if splitdump.IsGtidSlavePosDataFile(path) {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModBackupStream, config.LvlWarn,
				"Splitdump restore skipped mysql.gtid_slave_pos data file: %s", filepath.Base(path))
			return nil
		}
		if table != "" && splitdump.IsMysqlTableCheckEligible(path) {
			exists, err := server.tableExists(schema, table)
			if err != nil {
				return err
			}
			if !exists {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModBackupStream, config.LvlWarn,
					"Splitdump restore skipped missing mysql table %s for %s", table, filepath.Base(path))
				return nil
			}
		}
	}

	// #2015: the seed of a ColumnStore child feeds replplugin-columnstore the rows of a
	// ColumnStore table (converted in the schema phase): its checkpoints load them with LOAD
	// DATA, the INSERTs are not executed
	toPlugin := false
	if cluster.columnstoreFeed.Load() != nil && !keepsItsEngine(schema, table) && table != "" &&
		!splitdump.IsSchemaFile(path) && !splitdump.IsPostFile(path) {
		if opts, _, err := dbhelper.GetTableOptions(server.Conn, server.DBVersion, schema, table); err == nil && strings.EqualFold(opts.Engine, "Columnstore") {
			toPlugin = true
		}
	}

	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()

	// Count compressed bytes streamed for the WARN0189 reseed-progress state.
	// beginReseedProgress (in restoreSplitdumpWithMysql) accumulates every shard
	// into one counter, so a splitdump reload shows live progress like the
	// monolithic path — instead of a silent "processing".
	var reader io.Reader = server.countReseedReader(file)
	if strings.HasSuffix(strings.ToLower(path), ".gz") {
		parallelBlocks := cluster.getSanitizedParallelBlocks(config.ConstLogModTask)
		bufferSize := cluster.getSanitizedDecompressBufferSize(config.ConstLogModTask)
		gzReader, err := gzip.NewReaderN(reader, bufferSize, parallelBlocks)
		if err != nil {
			return err
		}
		defer gzReader.Close()
		reader = gzReader
	}

	var doneStrip func(error)
	if stripDefiner {
		reader, doneStrip = splitdump.NewDefinerStrippingReader(reader)
	}

	if toPlugin {
		err := forEachSplitdumpStatement(reader, func(stmt string) error {
			if classifySplitdumpStatement(stmt) != splitdumpStmtInsert {
				return nil
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			_, err := cluster.sendColumnstoreRows(schema, table, []byte(stmt))
			return err
		})
		if doneStrip != nil {
			doneStrip(err)
		}
		if err == nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModBackupStream, config.LvlInfo,
				"Splitdump restore: %s sent to replplugin-columnstore", filepath.Base(path))
		}
		return err
	}

	if schema != "" {
		if _, err := conn.ExecContext(ctx, "USE `"+strings.ReplaceAll(schema, "`", "``")+"`"); err != nil {
			if doneStrip != nil {
				doneStrip(err)
			}
			return err
		}
	}

	execErr := server.streamSplitdumpStatements(ctx, conn, reader, path, nil)
	if doneStrip != nil {
		doneStrip(execErr)
	}
	// #2010: into a ColumnStore cluster, the InnoDB table just created becomes ColumnStore
	// before the data phase loads it; not the system tables nor the tables replication-manager
	// writes itself (heartbeat, pseudo-GTID, checksums: keepsItsEngine)
	if execErr == nil && cluster.HasConfigTopoColumnstore() && !keepsItsEngine(schema, table) && table != "" && splitdump.IsTableSchemaFile(path) {
		execErr = server.convertTableToColumnstore(ctx, conn, schema, table)
	}
	return execErr
}

// splitdumpStmtKind routes a restore statement.
type splitdumpStmtKind int

const (
	splitdumpStmtSkip   splitdumpStmtKind = iota // LOCK/UNLOCK TABLES, ALTER..DISABLE/ENABLE KEYS, the dump's footer statements
	splitdumpStmtInsert                          // INSERT/REPLACE (batchable)
	splitdumpStmtOther                           // everything else (autocommit single)
)

// classifySplitdumpStatement classifies a single terminator-stripped statement.
// DISABLE/ENABLE KEYS arrives wrapped in a /*!40000 ALTER TABLE ... */ executable
// comment, so it is matched by Contains rather than a statement-start prefix. Pure —
// unit-testable without a DB.
func classifySplitdumpStatement(stmt string) splitdumpStmtKind {
	up := strings.ToUpper(strings.TrimLeft(stmt, " \t\r\n("))
	switch {
	case strings.HasPrefix(up, "LOCK TABLES"), strings.HasPrefix(up, "UNLOCK TABLES"):
		return splitdumpStmtSkip
	case strings.Contains(up, "ALTER TABLE") && (strings.Contains(up, "DISABLE KEYS") || strings.Contains(up, "ENABLE KEYS")):
		return splitdumpStmtSkip
	// The statements a dump writes after its last table (isDumpFooterStatement): they land in
	// the last file, whose position and saved settings the splitter did not keep there.
	case isDumpFooterStatement(up):
		return splitdumpStmtSkip
	case strings.HasPrefix(up, "INSERT"), strings.HasPrefix(up, "REPLACE"):
		return splitdumpStmtInsert
	default:
		return splitdumpStmtOther
	}
}

// dumpFooterStatements are the statements mysqldump and mariadb-dump write after their last
// table, as the clients of MySQL 8.0, 8.4, Percona 8.0, 8.4 and MariaDB write them
// (upper-cased, whitespace collapsed, terminator stripped): the splitter puts them in the
// last file, a routines file on MySQL. Their other half is in the dump's header, which the
// splitter does not keep in the files (the position goes to the splitdump metadata):
//   - START SLAVE / START REPLICA of an older backup (--apply-slave-statements): the reseed
//     points and starts the replica once every file is loaded; run in a file, it fails on the
//     reset replica or starts replication while other files still load;
//   - the restores of the variables the header saved (@OLD_<name>, sql_log_bin from
//     @MYSQLDUMP_TEMP_LOG_BIN, the global INNODB_STATS_AUTO_RECALC): the saves are not in
//     the file, they would set NULL (ERROR 1231); the restore connections keep the settings
//     the reseed wants.
var dumpFooterStatements = map[string]bool{
	"START SLAVE":   true,
	"START REPLICA": true,
	"SET @@SESSION.SQL_LOG_BIN = @MYSQLDUMP_TEMP_LOG_BIN":                           true,
	"/*!40103 SET TIME_ZONE=@OLD_TIME_ZONE */":                                      true,
	"/*!50606 SET GLOBAL INNODB_STATS_AUTO_RECALC=@OLD_INNODB_STATS_AUTO_RECALC */": true,
	"/*!40101 SET SQL_MODE=@OLD_SQL_MODE */":                                        true,
	"/*!40014 SET FOREIGN_KEY_CHECKS=@OLD_FOREIGN_KEY_CHECKS */":                    true,
	"/*!40014 SET UNIQUE_CHECKS=@OLD_UNIQUE_CHECKS */":                              true,
	"/*!40101 SET CHARACTER_SET_CLIENT=@OLD_CHARACTER_SET_CLIENT */":                true,
	"/*!40101 SET CHARACTER_SET_RESULTS=@OLD_CHARACTER_SET_RESULTS */":              true,
	"/*!40101 SET COLLATION_CONNECTION=@OLD_COLLATION_CONNECTION */":                true,
	"/*!40111 SET SQL_NOTES=@OLD_SQL_NOTES */":                                      true,
	"/*M!100616 SET NOTE_VERBOSITY=@OLD_NOTE_VERBOSITY */":                          true,
}

// isDumpFooterStatement reports whether up, an upper-cased statement, is one of the dump's
// footer statements, whole (dumpFooterStatements).
func isDumpFooterStatement(up string) bool {
	stmt := strings.Join(strings.Fields(up), " ")
	return dumpFooterStatements[stmt]
}

// forEachSplitdumpStatement segments the SQL stream into complete statements and
// calls emit for each (terminator stripped, standalone comments dropped, DELIMITER
// honoured for trigger/routine bodies). Pure — no DB — so segmentation is testable
// without a live connection.
//
// Statement-end is a per-line HasSuffix(trimmed, delimiter) check. This is correct
// for mysqldump/splitdump output (single-line INSERT rows — newlines inside string
// values are escaped as \n — and DELIMITER-fenced multi-line routine/trigger
// bodies). It is NOT a general SQL tokenizer: a statement with a real embedded
// newline whose line happens to end in the delimiter would misparse. The source is
// always mysqldump, so that does not occur.
func forEachSplitdumpStatement(reader io.Reader, emit func(stmt string) error) error {
	return forEachDumpStatement(reader, false, emit)
}

// forEachDumpStatement is forEachSplitdumpStatement; rawEnd ends a statement only at a line that
// ends with the delimiter itself, nothing after it (the rule of myloader: the buffer ends with
// ";\n"), as mydumper writes trigger, routine and event bodies: no DELIMITER, the statements of a
// body end in "; " and only the last line of the object ends in ";".
func forEachDumpStatement(reader io.Reader, rawEnd bool, emit func(stmt string) error) error {
	br := bufio.NewReaderSize(reader, 1<<20)
	delimiter := ";"
	var stmt strings.Builder

	flushStmt := func() error {
		core := strings.TrimRight(stmt.String(), " \t\r\n")
		core = strings.TrimSuffix(core, delimiter)
		core = strings.TrimSpace(core)
		stmt.Reset()
		if core == "" {
			return nil
		}
		return emit(core)
	}

	for {
		line, readErr := br.ReadString('\n')
		body := strings.TrimRight(line, "\r\n")
		trimmed := strings.TrimSpace(body)

		if stmt.Len() == 0 {
			// DELIMITER is a client directive — never sent to the server.
			if len(trimmed) >= 9 && strings.EqualFold(trimmed[:9], "DELIMITER") {
				if fields := strings.Fields(trimmed); len(fields) >= 2 {
					delimiter = fields[1]
				}
				if readErr != nil {
					break
				}
				continue
			}
			// Standalone comment / blank line between statements.
			if trimmed == "" || strings.HasPrefix(trimmed, "-- ") || trimmed == "--" || strings.HasPrefix(trimmed, "#") {
				if readErr != nil {
					break
				}
				continue
			}
		}

		if stmt.Len() > 0 {
			stmt.WriteByte('\n')
		}
		stmt.WriteString(body)

		end := trimmed
		if rawEnd {
			end = body
		}
		if strings.HasSuffix(end, delimiter) {
			if err := flushStmt(); err != nil {
				return err
			}
		}
		if readErr != nil {
			if readErr != io.EOF {
				return readErr
			}
			break
		}
	}
	// Trailing statement with no terminator (rare) — do not drop it.
	if strings.TrimSpace(stmt.String()) != "" {
		return flushStmt()
	}
	return nil
}

// splitdumpExecutor is the DB side of the restore, injectable so planAndExecSplitdump
// is testable with a recording stub instead of a live connection.
type splitdumpExecutor struct {
	batch  func(stmts []string) error // run stmts in one retrying transaction
	single func(stmt string) error
}

// planAndExecSplitdump segments the stream (forEachSplitdumpStatement) and drives
// exec: INSERT/REPLACE batch (batchSize) into exec.batch; LOCK/UNLOCK/DISABLE-KEYS
// are dropped; everything else flushes the pending batch, then runs via exec.single.
func planAndExecSplitdump(reader io.Reader, batchSize int, exec splitdumpExecutor) error {
	return planAndExecStatements(forEachSplitdumpStatement, reader, batchSize, exec)
}

// planAndExecStatements is planAndExecSplitdump with the statement scanner chosen by the caller.
func planAndExecStatements(scan func(io.Reader, func(string) error) error, reader io.Reader, batchSize int, exec splitdumpExecutor) error {
	batch := make([]string, 0, batchSize)
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		err := exec.batch(batch)
		batch = batch[:0]
		return err
	}

	err := scan(reader, func(full string) error {
		switch classifySplitdumpStatement(full) {
		case splitdumpStmtSkip:
			return nil
		case splitdumpStmtInsert:
			batch = append(batch, full)
			if len(batch) >= batchSize {
				return flush()
			}
			return nil
		default:
			if err := flush(); err != nil {
				return err
			}
			return exec.single(full)
		}
	})
	if err != nil {
		return err
	}
	return flush()
}

// streamSplitdumpStatements segments the SQL stream (honouring DELIMITER for
// trigger/routine bodies) and executes it on conn: INSERT/REPLACE batch into
// retrying transactions; every other statement runs in autocommit; LOCK/UNLOCK
// TABLES and ALTER..{DISABLE,ENABLE} KEYS are dropped. The INSTALL PLUGIN skip
// decision (mysql.system-all replay) is made unconditionally, per statement,
// inside execSplitdumpSingle via a live dbhelper lookup — this function carries
// no policy of its own. progressed, if non-nil, is set the moment any statement
// actually commits against conn (a deliberately skipped INSTALL PLUGIN does not
// count) — restoreSystemCatalog uses this to tell retry orchestration whether a
// failure happened before or after any system-catalogue statement was committed,
// since only the former is safe to retry from the beginning (see
// RetryDirectReseedSystemCatalog). restoreSplitdumpFileGo has no use for this
// signal and passes nil. Segmentation and routing live in the pure
// forEachSplitdumpStatement / classifySplitdumpStatement / planAndExecSplitdump
// helpers; this wrapper just binds the executor to conn.
func (server *ServerMonitor) streamSplitdumpStatements(ctx context.Context, conn *sqlx.Conn, reader io.Reader, path string, progressed *atomic.Bool) error {
	// every statement passes here, batched (the data) or single: a logical restore with the
	// binlog on pauses here, between two transactions, on each rotation (logicalRestoreGate)
	rewrite := server.splitdumpGeneratedColumnsRewrite(path)
	return planAndExecSplitdump(reader, splitdumpBatchStatements, splitdumpExecutor{
		batch: func(stmts []string) error {
			if err := server.waitLogicalRestoreGate(); err != nil {
				return err
			}
			if rewrite != nil {
				for i := range stmts {
					stmts[i] = rewrite(stmts[i])
				}
			}
			return server.execSplitdumpBatch(ctx, conn, stmts, path, progressed)
		},
		single: func(stmt string) error {
			if err := server.waitLogicalRestoreGate(); err != nil {
				return err
			}
			return server.execSplitdumpSingle(ctx, conn, stmt, path, progressed)
		},
	})
}

// splitdumpGeneratedColumnsRewrite returns, for a data file of a table with generated
// columns (its -schema file in the backup says so), the rewrite of its INSERTs without
// those columns (splitdump.InsertWithoutGeneratedColumns): a dump without a column list
// carries their values, which the server refuses (MySQL 3105), a MariaDB client dumping a
// MySQL server (mysql.engine_cost, mysql.server_cost) or any table of the kind. nil for any
// other file. A statement the rewrite does not parse is sent unchanged: the server's error
// fails the restore as before.
func (server *ServerMonitor) splitdumpGeneratedColumnsRewrite(path string) func(string) string {
	base := filepath.Base(path)
	if splitdump.IsSchemaFile(base) || splitdump.IsPostFile(base) {
		return nil
	}
	cluster := server.ClusterGroup
	columns, generated, ok, err := splitdump.TableGeneratedColumns(path)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModBackupStream, config.LvlWarn,
			"Splitdump restore could not read the columns of %s, its rows are loaded as dumped: %s", base, err)
		return nil
	}
	if !ok {
		return nil
	}
	var names []string
	for i, c := range columns {
		if generated[i] {
			names = append(names, c)
		}
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModBackupStream, config.LvlInfo,
		"Splitdump restore loads the rows of %s without its generated column(s) %s: the server computes them", base, strings.Join(names, ", "))
	return func(stmt string) string {
		out, err := splitdump.InsertWithoutGeneratedColumns(stmt, columns, generated)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModBackupStream, config.LvlWarn,
				"Splitdump restore sends a statement of %s as dumped: %s", base, err)
			return stmt
		}
		return out
	}
}

// execSplitdumpBatch runs stmts inside a single transaction and retries the whole
// transaction on transient lock contention. A non-retryable error is returned so
// the caller aborts the restore instead of silently losing rows. See
// streamSplitdumpStatements for what progressed tracks.
func (server *ServerMonitor) execSplitdumpBatch(ctx context.Context, conn *sqlx.Conn, stmts []string, path string, progressed *atomic.Bool) error {
	cluster := server.ClusterGroup
	var lastErr error
	for attempt := 0; attempt <= splitdumpLockRetryMax; attempt++ {
		if attempt > 0 {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModBackupStream, config.LvlInfo,
				"Splitdump lock contention on %s, retrying transaction (%d/%d): %v",
				filepath.Base(path), attempt, splitdumpLockRetryMax, lastErr)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(splitdumpRetryDelay(attempt)):
			}
		}
		tx, err := conn.BeginTxx(ctx, nil)
		if err != nil {
			lastErr = err
			if isRetryableDBError(err) {
				continue
			}
			return err
		}
		failed := false
		for _, s := range stmts {
			if _, err := tx.ExecContext(ctx, s); err != nil {
				_ = tx.Rollback()
				lastErr = err
				failed = true
				if !isRetryableDBError(err) {
					return err
				}
				break
			}
		}
		if failed {
			continue
		}
		if err := tx.Commit(); err != nil {
			lastErr = err
			if isRetryableDBError(err) {
				continue
			}
			return err
		}
		if progressed != nil && len(stmts) > 0 {
			progressed.Store(true)
		}
		return nil
	}
	return fmt.Errorf("splitdump restore transaction on %s failed after %d retries: %w",
		filepath.Base(path), splitdumpLockRetryMax, lastErr)
}

// isInstallPluginStatement reports whether stmt is an INSTALL PLUGIN statement
// and, if so, extracts the plugin name (the token immediately following
// INSTALL PLUGIN, unquoted). Pure — unit-testable without a DB.
func isInstallPluginStatement(stmt string) (name string, ok bool) {
	trimmed := strings.TrimLeft(stmt, " \t\r\n(")
	const prefix = "INSTALL PLUGIN"
	if !strings.HasPrefix(strings.ToUpper(trimmed), prefix) {
		return "", false
	}
	rest := strings.TrimSpace(trimmed[len(prefix):])
	if rest == "" {
		return "", false
	}
	fields := strings.Fields(rest)
	if len(fields) == 0 {
		return "", false
	}
	name = strings.Trim(fields[0], "`\"'")
	if name == "" {
		return "", false
	}
	return name, true
}

// resolveInstallPluginSkip decides whether an INSTALL PLUGIN <name> statement may
// be skipped, using a live lookup on the same pinned restore connection (never the
// monitoring cache — see dbhelper.GetPluginStatusConn). Only an unambiguous,
// ACTIVE match is skipped; absent and NOT INSTALLED both execute normally (the
// latter mirrors InstallPlugin's own NOT INSTALLED handling in srv.go); every
// other outcome (present but not ACTIVE, ambiguous, or a lookup error) is
// surfaced to the caller, which treats a non-nil err as fatal.
func (server *ServerMonitor) resolveInstallPluginSkip(ctx context.Context, conn *sqlx.Conn, name string) (skip bool, err error) {
	status, observed, err := dbhelper.GetPluginStatusConn(ctx, conn, name, server.DBVersion)
	if err != nil {
		return false, fmt.Errorf("plugin lookup for %s failed: %w", name, err)
	}
	switch status {
	case dbhelper.PluginActive:
		return true, nil
	case dbhelper.PluginAbsent, dbhelper.PluginNotInstalled:
		return false, nil
	case dbhelper.PluginPresentNotActive:
		return false, fmt.Errorf("plugin %s is present but not ACTIVE (status: %s)", name, observed)
	default: // dbhelper.PluginAmbiguous
		return false, fmt.Errorf("plugin %s lookup returned ambiguous/duplicate rows", name)
	}
}

// accountAlreadyMatchesHash reports whether user@host already exists on the
// destination with exactly hash as its stored password, via a live lookup on
// the same pinned restore connection (dbhelper.GetUserAuthConn) -- the
// restore-time-truth check that lets execSplitdumpSingle skip re-sending a
// password-setting clause that strict_password_validation (MariaDB) can
// reject even when the value wouldn't actually change. A lookup error is
// returned to the caller, which treats it as "skip the optimization, not the
// statement" -- never fatal on its own, since this check only ever removes
// work, it never gates whether the underlying statement is allowed to run.
func (server *ServerMonitor) accountAlreadyMatchesHash(ctx context.Context, conn *sqlx.Conn, user string, host string, hash string) (skip bool, err error) {
	destHash, exists, err := dbhelper.GetUserAuthConn(ctx, conn, user, host, server.DBVersion)
	if err != nil {
		return false, err
	}
	if !exists {
		return false, nil
	}
	return destHash == hash, nil
}

// execSplitdumpSingle runs one non-INSERT statement in autocommit, retrying on
// lock contention. INSTALL PLUGIN is the sole exception to "every error is
// fatal": resolveInstallPluginSkip decides, from a live lookup, whether the
// statement may be deliberately skipped. There is no other continue-on-error
// path — a retry-exhausted or non-retryable error always propagates (DEFINER
// errors flow up to the strip-definer fallback in restore.go). See
// streamSplitdumpStatements for what progressed tracks; a deliberate skip does
// not set it, since nothing was sent to conn.
func (server *ServerMonitor) execSplitdumpSingle(ctx context.Context, conn *sqlx.Conn, stmt string, path string, progressed *atomic.Bool) error {
	cluster := server.ClusterGroup
	if name, ok := isInstallPluginStatement(stmt); ok {
		skip, err := server.resolveInstallPluginSkip(ctx, conn, name)
		if err != nil {
			return err
		}
		if skip {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModBackupStream, config.LvlDbg,
				"Splitdump restore skipped INSTALL PLUGIN %s: already ACTIVE", name)
			return nil
		}
	}
	createUserInfo, isCreateUser := isCreateUserStatement(stmt)
	alterUserFallback, createUserAccount, createUserHost := createUserInfo.AlterUser, createUserInfo.User, createUserInfo.Host
	if isCreateUser && createUserInfo.HashOK {
		if skip, err := server.accountAlreadyMatchesHash(ctx, conn, createUserInfo.User, createUserInfo.Host, createUserInfo.Hash); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModBackupStream, config.LvlDbg,
				"Splitdump restore: account equivalence lookup for %s@%s failed, proceeding without it: %s", createUserInfo.User, createUserInfo.Host, err)
		} else if skip {
			if remaining := strings.TrimSpace(createUserInfo.AfterHash); remaining == "" {
				// Nothing beyond the account and its password: the whole
				// statement is redundant, not just the password clause.
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModBackupStream, config.LvlDbg,
					"Splitdump restore skipped CREATE USER for %s@%s: destination already matches %s", createUserInfo.User, createUserInfo.Host, filepath.Base(path))
				return nil
			} else {
				// Other attributes (resource limits, lock state, password
				// expiry, REQUIRE, ...) accompany the password clause: those
				// must still be reconciled, so this can't be a full skip --
				// only the redundant password clause is dropped, replayed as
				// ALTER USER against the now-known-to-exist account. isCreateUser
				// is cleared so the 1396/ALTER-USER-fallback machinery below
				// (which still holds the OLD alterUserFallback text, password
				// clause included) doesn't also fire for this statement.
				//
				// Unlike isGrantWithIdentifiedByPassword, this path does not
				// bail out when a REQUIRE clause is present -- deliberately,
				// not an oversight. CREATE USER and ALTER USER share the same
				// REQUIRE syntax (the actively-maintained, canonical TLS-option
				// clause for both statement forms on MySQL and MariaDB alike),
				// unlike GRANT's own separate REQUIRE clause -- deprecated and
				// removed in MySQL 8 -- whose cross-version/flavor behavior is
				// what isGrantWithIdentifiedByPassword's caution is about.
				// AfterHash is also never re-parsed here, only carried through
				// byte-for-byte from wherever the hash literal ends, so there
				// is no REQUIRE-specific clause boundary this rewrite needs to
				// get right in the first place.
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModBackupStream, config.LvlDbg,
					"Splitdump restore: account %s@%s already has matching password, applying remaining attributes without IDENTIFIED BY PASSWORD for %s", createUserInfo.User, createUserInfo.Host, filepath.Base(path))
				stmt = "ALTER USER" + createUserInfo.AccountSpec + " " + remaining
				isCreateUser = false
			}
		}
	}
	if rewritten, grantUser, grantHost, grantHash, isGrant := isGrantWithIdentifiedByPassword(stmt); isGrant {
		if skip, err := server.accountAlreadyMatchesHash(ctx, conn, grantUser, grantHost, grantHash); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModBackupStream, config.LvlDbg,
				"Splitdump restore: account equivalence lookup for %s@%s failed, proceeding without it: %s", grantUser, grantHost, err)
		} else if skip {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModBackupStream, config.LvlDbg,
				"Splitdump restore: GRANT for %s@%s already has matching password, applying without its IDENTIFIED BY PASSWORD clause for %s", grantUser, grantHost, filepath.Base(path))
			stmt = rewritten
		}
	}
	var lastErr error
	for attempt := 0; attempt <= splitdumpLockRetryMax; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(splitdumpRetryDelay(attempt)):
			}
		}
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			// CREATE USER for an account that already exists (e.g. mariadb.sys,
			// or any account pre-created on the destination) fails with
			// ER_CANNOT_USER instead of applying the dumped definition. Replaying
			// it as ALTER USER makes the restore idempotent and actually brings
			// the existing account's auth/attributes in line with the backup,
			// rather than silently leaving it untouched.
			if isCreateUser && isCannotUserError(err) {
				if _, altErr := conn.ExecContext(ctx, alterUserFallback); altErr == nil {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModBackupStream, config.LvlDbg,
						"Splitdump restore: account %s@%s already existed for %s, applied as ALTER USER instead", createUserAccount, createUserHost, filepath.Base(path))
					if progressed != nil {
						progressed.Store(true)
					}
					return nil
				} else if isAccessDeniedError(altErr) && isKnownProtectedSystemAccount(createUserAccount, createUserHost) {
					// MySQL 8's SYSTEM_USER-protected bootstrap accounts
					// (mysql.sys/mysql.session/mysql.infoschema) exist
					// identically on any instance of that server version,
					// created by the engine itself, not by a prior backup --
					// so the destination's own copy is already correct, and
					// a replay connection without the SYSTEM_USER privilege
					// legitimately can't (and doesn't need to) touch it.
					// Narrowly gated on the specific access-denied error AND
					// the full account identity (user@host, not user alone --
					// an ordinary account that merely reuses one of these user
					// names on a different host is not the engine-provisioned
					// account), so a real CREATE USER privilege
					// misconfiguration on an ordinary account still surfaces
					// as a fatal error below, unchanged.
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModBackupStream, config.LvlDbg,
						"Splitdump restore skipped CREATE USER for protected system account %s@%s: already present and not modifiable by this connection (%s)", createUserAccount, createUserHost, altErr)
					return nil
				} else {
					// Neither fallback outcome applied: report both errors, not
					// just the original ER_CANNOT_USER. The 1396 alone ("already
					// exists") is not actionable on its own once a fallback was
					// attempted -- an operator needs to see *why* the fallback
					// didn't resolve it (a real privilege issue, a version/flavor
					// clause the rewrite doesn't handle, etc.), and swallowing
					// altErr here would hide exactly that.
					wrapped := fmt.Errorf("CREATE USER failed for existing account %s@%s (%w); ALTER USER fallback also failed: %s", createUserAccount, createUserHost, err, altErr)
					lastErr = wrapped
					// The retry loop below only ever inspects the original
					// CREATE USER error (now wrapped inside `wrapped`, still
					// reachable via errors.As/%w) -- it has no visibility into
					// altErr, so a transient failure specifically on the
					// ALTER USER fallback (lock wait/deadlock) would
					// otherwise never get retried, unlike every other
					// statement class in this function.
					if isRetryableDBError(altErr) {
						continue
					}
					return wrapped
				}
			}
			// MySQL 8 owns some tables of the mysql schema (the InnoDB statistics tables
			// mysql.innodb_table_stats and mysql.innodb_index_stats) and refuses any DDL on
			// them with ER_NO_SYSTEM_TABLE_ACCESS (3554): the DROP TABLE and CREATE TABLE a
			// dump writes for them can never apply, and the destination's own table, created
			// by the server for its version, is the one to keep. Gated on that error AND a
			// DROP/CREATE TABLE statement: any other statement or error still fails the
			// restore (the single-file restore only passed through `mysql --force`).
			if isSystemTableAccessError(err) && isTableDDLStatement(stmt) {
				server.markRestoreKeptTable(splitdump.SchemaFromFilename(path) + "." + splitdump.TableFromFilename(path))
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModBackupStream, config.LvlInfo,
					"Splitdump restore kept the server's own table, %s refused by the server for %s: %s", firstLine(stmt), filepath.Base(path), err)
				return nil
			}
			lastErr = err
			if isRetryableDBError(err) {
				continue
			}
			return err
		}
		if progressed != nil {
			progressed.Store(true)
		}
		return nil
	}
	return lastErr
}

// isSystemTableAccessError reports whether err is ER_NO_SYSTEM_TABLE_ACCESS (3554), the
// error MySQL 8 raises for DDL on a table of the mysql schema the server owns ("Access to
// system table 'mysql.innodb_index_stats' is rejected").
func isSystemTableAccessError(err error) bool {
	var me *mysql.MySQLError
	if errors.As(err, &me) {
		return me.Number == 3554
	}
	return false
}

// isTableDDLStatement reports whether stmt, a terminator-stripped statement without its
// leading comments (forEachSplitdumpStatement), is a DROP TABLE or a CREATE TABLE.
func isTableDDLStatement(stmt string) bool {
	up := strings.ToUpper(strings.TrimSpace(stmt))
	return strings.HasPrefix(up, "DROP TABLE ") || strings.HasPrefix(up, "CREATE TABLE ")
}

// createUserStatementInfo holds everything execSplitdumpSingle needs to
// evaluate, and possibly partially rewrite, a CREATE USER statement.
type createUserStatementInfo struct {
	AlterUser   string // CREATE USER rewritten to ALTER USER verbatim -- the existing ER_CANNOT_USER (1396) fallback
	User        string
	Host        string
	AccountSpec string // exact original text of the account token (leading whitespace, original quoting) -- needed to rebuild a password-stripped ALTER USER without re-serializing the account spec from parsed parts
	Hash        string // extracted password hash; "" if HashOK is false
	HashOK      bool
	AfterHash   string // whatever follows the IDENTIFIED BY PASSWORD clause, verbatim; "" if HashOK is false or nothing follows
}

// isCreateUserStatement reports whether stmt is a plain CREATE USER statement
// (not CREATE USER IF NOT EXISTS, which already tolerates a pre-existing
// account without erroring) and, if so, returns info describing it: the same
// statement with the CREATE USER keyword swapped for ALTER USER (the
// existing 1396 fallback), the unquoted user/host of the account it targets,
// and -- when the statement uses the classic `IDENTIFIED BY PASSWORD
// '<hash>'` clause -- the extracted hash plus enough to rebuild the
// statement with only that clause removed (AccountSpec, AfterHash), so the
// caller can check destination equivalence before ever sending CREATE USER
// or its ALTER USER fallback, and -- if other attributes accompany the
// password clause -- still reconcile those without resending a redundant
// password. mysqldump's --system=all output emits one CREATE USER statement
// per account, so this only needs to handle a single account per statement.
func isCreateUserStatement(stmt string) (info createUserStatementInfo, ok bool) {
	trimmed := strings.TrimLeft(stmt, " \t\r\n(")
	const prefix = "CREATE USER"
	if !strings.HasPrefix(strings.ToUpper(trimmed), prefix) {
		return createUserStatementInfo{}, false
	}
	rest := trimmed[len(prefix):]
	if strings.HasPrefix(strings.TrimSpace(strings.ToUpper(rest)), "IF NOT EXISTS") {
		return createUserStatementInfo{}, false
	}
	user, host, accountRest, accOK := parseCreateUserAccountRest(rest)
	if !accOK {
		return createUserStatementInfo{}, false
	}
	// accountSpec is the exact original text of the account token: accountRest
	// is a content-suffix of rest by construction (parseCreateUserAccountRest
	// only slices, never rewrites), so this never re-serializes the account
	// spec from parsed parts -- same reasoning isGrantWithIdentifiedByPassword
	// documents for its own accountSpec.
	accountSpec := rest[:len(rest)-len(accountRest)]
	hash, afterHash, hashOK := parseIdentifiedByPasswordClause(accountRest)
	return createUserStatementInfo{
		AlterUser:   "ALTER USER" + rest,
		User:        user,
		Host:        host,
		AccountSpec: accountSpec,
		Hash:        hash,
		HashOK:      hashOK,
		AfterHash:   afterHash,
	}, true
}

// parseIdentifiedByPasswordClause parses a leading `IDENTIFIED BY PASSWORD
// '<hash>'` clause (optionally preceded by whitespace) from rest -- the
// classic mysql_native_password auth-clause form mariadb-dump/mysqldump
// emits for CREATE USER and the TO-clause of GRANT statements. Any other
// clause (IDENTIFIED VIA/WITH, no auth clause at all, trailing content that
// doesn't start with this exact keyword sequence) is reported as ok=false --
// this function only ever recognizes this one fixed form, never guesses.
// Also returns afterClause, what's left of rest immediately after the
// closing quote of the hash literal, needed by isGrantWithIdentifiedByPassword
// to reconstruct the statement with only that clause removed.
func parseIdentifiedByPasswordClause(rest string) (hash string, afterClause string, ok bool) {
	s := strings.TrimLeft(rest, " \t\r\n")
	const prefix = "IDENTIFIED BY PASSWORD"
	if len(s) < len(prefix) || !strings.EqualFold(s[:len(prefix)], prefix) {
		return "", "", false
	}
	if len(s) > len(prefix) && !isSQLWordBoundaryByte(s[len(prefix)]) {
		// e.g. a hypothetical "IDENTIFIED BY PASSWORDX ..." -- the prefix
		// matched but isn't actually followed by a keyword/clause boundary,
		// so this isn't really the clause it looks like.
		return "", "", false
	}
	s = strings.TrimLeft(s[len(prefix):], " \t\r\n")
	hash, afterClause, ok = parseCreateUserToken(s)
	if !ok || hash == "" {
		return "", "", false
	}
	return hash, afterClause, true
}

// parseCreateUserAccount extracts the user and host from the account
// specification immediately following CREATE USER/ALTER USER -- e.g.
// 'mariadb.sys'@'localhost' -> ("mariadb.sys", "localhost"). A bare user with
// no @host (valid CREATE USER syntax) defaults to host "%", matching the
// server's own default.
func parseCreateUserAccount(rest string) (user string, host string, ok bool) {
	user, host, _, ok = parseCreateUserAccountRest(rest)
	return user, host, ok
}

// parseCreateUserAccountRest is parseCreateUserAccount plus what's left of
// rest immediately after the account spec (e.g. the auth clause tail),
// needed by callers that must keep parsing past the account -- see
// isCreateUserStatement's hash extraction and isGrantWithIdentifiedByPassword.
func parseCreateUserAccountRest(rest string) (user string, host string, tail string, ok bool) {
	s := strings.TrimSpace(rest)
	user, s, ok = parseCreateUserToken(s)
	if !ok {
		return "", "", "", false
	}
	if !strings.HasPrefix(s, "@") {
		return user, "%", s, true
	}
	host, tail, ok = parseCreateUserToken(s[1:])
	if !ok {
		return "", "", "", false
	}
	return user, host, tail, true
}

// parseCreateUserToken extracts one quoted-or-bare identifier (a user or
// host name) from the front of s, unquoted, and returns what's left of s
// immediately after it. A doubled quote character inside a quoted identifier
// (two single quotes / two double quotes / two backticks) is the standard SQL
// escape for a literal quote and is decoded,
// not treated as the closing quote; backslash-escaping is not handled (dump
// output that relies on it fails this parse, which fails the CREATE USER
// rewrite/matching safely -- see isCreateUserStatement's caller, which
// treats a parse failure the same as "not a CREATE USER statement" rather
// than guessing).
func parseCreateUserToken(s string) (token string, rest string, ok bool) {
	if s == "" {
		return "", "", false
	}
	if quote := s[0]; quote == '\'' || quote == '"' || quote == '`' {
		body := s[1:]
		var b strings.Builder
		for i := 0; i < len(body); i++ {
			if body[i] == quote {
				if i+1 < len(body) && body[i+1] == quote {
					b.WriteByte(quote)
					i++
					continue
				}
				return b.String(), body[i+1:], true
			}
			b.WriteByte(body[i])
		}
		return "", "", false // unterminated quote
	}
	end := strings.IndexAny(s, "@ \t,")
	if end == 0 {
		// The very first character is a delimiter (e.g. s starts with "@"):
		// an empty token, genuinely invalid.
		return "", "", false
	}
	if end < 0 {
		// No delimiter anywhere: a bare token that runs to the end of s (the
		// no-@host CREATE USER case parseCreateUserAccount's doc comment
		// describes), not a parse failure -- strings.IndexAny returning -1
		// here must not be conflated with "empty token" above.
		return s, "", true
	}
	return s[:end], s[end:], true
}

// isKnownProtectedSystemAccount reports whether user@host is one of the
// server-bootstrapped internal accounts that MySQL 8 restricts to
// connections holding the SYSTEM_USER privilege (mysql.sys, mysql.session,
// mysql.infoschema), or MariaDB's equivalent (mariadb.sys, which carries no
// such privilege restriction but is included here for the same "engine-
// provisioned, not backup content" reasoning). Matched on the full account
// identity, not the user name alone: MySQL/MariaDB account identity is
// user@host, and an ordinary account that merely reuses one of these user
// names on a different host is not the engine-provisioned account -- these
// are always created at @localhost. The user name is compared
// case-sensitively (MySQL/MariaDB user name comparison is case-sensitive by
// default, unlike host name comparison, which is not) since the engine never
// creates these accounts under any other casing.
func isKnownProtectedSystemAccount(user, host string) bool {
	if !strings.EqualFold(host, "localhost") {
		return false
	}
	switch user {
	case "mysql.sys", "mysql.session", "mysql.infoschema", "mariadb.sys":
		return true
	default:
		return false
	}
}

// isSQLWordBoundaryByte reports whether b cannot be part of a SQL bare
// identifier/keyword, i.e. it terminates one. Used to make prefix keyword
// matches whole-word (so "IDENTIFIED BY PASSWORDX" doesn't false-match
// "IDENTIFIED BY PASSWORD", and "TOKEN_COL" doesn't false-match a bare "TO").
func isSQLWordBoundaryByte(b byte) bool {
	return !(b == '_' || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9'))
}

// findTopLevelKeyword returns the byte index in s of the first case-insensitive,
// whole-word occurrence of keyword that is not inside a quoted/backtick-quoted
// span, or -1 if there is none. Quote spans use the same doubled-quote
// escaping convention as parseCreateUserToken, so a keyword-shaped substring
// inside a quoted identifier or string literal is correctly skipped rather
// than matched.
func findTopLevelKeyword(s string, keyword string) int {
	upper := strings.ToUpper(s)
	upperKeyword := strings.ToUpper(keyword)
	for i := 0; i < len(s); {
		c := s[i]
		if c == '\'' || c == '"' || c == '`' {
			j := i + 1
			for j < len(s) {
				if s[j] == c {
					if j+1 < len(s) && s[j+1] == c {
						j += 2
						continue
					}
					j++
					break
				}
				j++
			}
			i = j
			continue
		}
		if strings.HasPrefix(upper[i:], upperKeyword) {
			leftOK := i == 0 || isSQLWordBoundaryByte(s[i-1])
			rightIdx := i + len(keyword)
			rightOK := rightIdx >= len(s) || isSQLWordBoundaryByte(s[rightIdx])
			if leftOK && rightOK {
				return i
			}
		}
		i++
	}
	return -1
}

// isGrantWithIdentifiedByPassword reports whether stmt is a GRANT statement
// of the fixed, single-account shape mariadb-dump/mysqldump --system=all
// emits for a classic mysql_native_password account: `GRANT <privs> ON
// <priv_level> TO <account> IDENTIFIED BY PASSWORD '<hash>' [WITH GRANT
// OPTION]`. If it matches, rewritten is stmt with the `IDENTIFIED BY
// PASSWORD '<hash>'` clause removed (everything else, including a trailing
// WITH GRANT OPTION, preserved verbatim). Anything else -- no TO clause,
// multiple comma-separated accounts, an unparseable account spec, no
// IDENTIFIED BY PASSWORD clause, or a REQUIRE clause (whose interaction with
// clause removal across versions/flavors isn't established) -- reports
// ok=false, and the caller must execute stmt unmodified, exactly like today.
func isGrantWithIdentifiedByPassword(stmt string) (rewritten string, user string, host string, hash string, ok bool) {
	trimmed := strings.TrimLeft(stmt, " \t\r\n(")
	if !strings.HasPrefix(strings.ToUpper(trimmed), "GRANT") {
		return "", "", "", "", false
	}
	toIdx := findTopLevelKeyword(trimmed, "TO")
	if toIdx < 0 {
		return "", "", "", "", false
	}
	before := trimmed[:toIdx]
	afterTo := trimmed[toIdx+len("TO"):]
	user, host, tail, ok := parseCreateUserAccountRest(afterTo)
	if !ok {
		return "", "", "", "", false
	}
	hash, afterClause, ok := parseIdentifiedByPasswordClause(tail)
	if !ok {
		return "", "", "", "", false
	}
	if trimmedAfter := strings.TrimLeft(afterClause, " \t\r\n"); len(trimmedAfter) >= 7 && strings.EqualFold(trimmedAfter[:7], "REQUIRE") {
		return "", "", "", "", false
	}
	// accountSpec is the exact original text of the account token (including
	// its leading whitespace and original quoting), located via tail's length
	// -- tail is a content-suffix of afterTo by construction (every step
	// above only slices, never rewrites), so this never re-serializes the
	// account spec from parsed parts.
	accountSpec := afterTo[:len(afterTo)-len(tail)]
	rest := strings.TrimLeft(afterClause, " \t\r\n")
	if rest != "" {
		rest = " " + rest
	}
	rewritten = before + "TO" + accountSpec + rest
	return rewritten, user, host, hash, true
}

// isCannotUserError reports whether err is ER_CANNOT_USER (1396), the error
// CREATE USER raises when the target account already exists.
func isCannotUserError(err error) bool {
	var me *mysql.MySQLError
	if errors.As(err, &me) {
		return me.Number == 1396
	}
	return false
}

// isAccessDeniedError reports whether err is ER_SPECIFIC_ACCESS_DENIED_ERROR
// (1227), the error MySQL 8 raises for ALTER USER on a SYSTEM_USER-protected
// account when the connection lacks that privilege.
func isAccessDeniedError(err error) bool {
	var me *mysql.MySQLError
	if errors.As(err, &me) {
		return me.Number == 1227
	}
	return false
}

func (server *ServerMonitor) tableExists(schema, table string) (bool, error) {
	if server.Conn == nil {
		cluster := server.ClusterGroup
		if cluster != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModBackupStream, config.LvlWarn,
				"Splitdump restore skipped mysql table check for %s.%s: server connection not available", schema, table)
		}
		return false, nil
	}
	return tableExistsQuery(func() rowScanner {
		return server.Conn.QueryRow("SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = ? AND table_name = ?", schema, table)
	}, schema, table)
}

type rowScanner interface {
	Scan(dest ...any) error
}

func tableExistsQuery(query func() rowScanner, schema, table string) (bool, error) {
	if strings.TrimSpace(schema) == "" || strings.TrimSpace(table) == "" {
		return false, fmt.Errorf("schema and table are required")
	}
	if query == nil {
		return false, fmt.Errorf("query function is required")
	}
	var count int
	row := query()
	if row == nil {
		return false, fmt.Errorf("query returned nil row")
	}
	if err := row.Scan(&count); err != nil {
		return false, fmt.Errorf("table exists query failed: %w", err)
	}
	return count > 0, nil
}

func (server *ServerMonitor) buildLogicalRestorePreamble() (string, int, error) {
	cluster := server.ClusterGroup
	if cluster == nil {
		return "", 0, fmt.Errorf("cluster not available")
	}

	// Align logical restores: reset binlog state, control binlog writes, and normalize slow log behavior.
	sqlLogBin := 0
	resetmaster := "RESET MASTER;"
	if server.DBVersion.IsMySQLOrPerconaGreater84() {
		resetmaster = "RESET BINARY LOGS AND GTIDS;"
	}

	master := cluster.GetMaster()
	if master == nil {
		return "", 0, fmt.Errorf("No master found. Cancel backup reseeding %s", server.URL)
	}
	if server.URL == master.URL {
		sqlLogBin = 1
		resetmaster = ""
	}
	// the last guard of every logical restore: never into a ColumnStore replica (#2021)
	if err := server.refuseColumnstoreReplicaDump(); err != nil {
		return "", 0, err
	}

	cmdstring := fmt.Sprintf("%sSET sql_log_bin=%d;SET long_query_time=10;", resetmaster, sqlLogBin)
	return cmdstring, sqlLogBin, nil
}

func (server *ServerMonitor) JobReseedSplitdumpWithMysql(ctx context.Context, backupPath string, restoreUser bool) error {
	if err := server.ClusterGroup.checkLogicalRestoreArtifact(backupPath); err != nil {
		return err
	}
	return server.restoreSplitdumpWithMysql(ctx, backupPath, restoreUser)
}

// splitdumpGTIDPurged is the statement that gives a MySQL/Percona server with GTID the GTID of
// the splitdump it was loaded from, after the load; "" for any other server (a MariaDB server
// is positioned by setSeedGTIDSlavePos).
func (server *ServerMonitor) splitdumpGTIDPurged(gtidSet string) string {
	if server.IsMariaDB() || !server.HasMySQLGTID() || !server.DBVersion.IsMySQLOrPerconaGreater57() {
		return ""
	}
	return "SET @@GLOBAL.GTID_PURGED='" + strings.ReplaceAll(gtidSet, "'", "''") + "'"
}

func (server *ServerMonitor) restoreSplitdumpWithMysql(ctx context.Context, backupPath string, restoreUser bool) error {
	cluster := server.ClusterGroup
	if cluster == nil {
		return fmt.Errorf("cluster not available")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	server.clearRestoreKeptTables() // WARN0280 is about this restore from now on
	resolvedPath, cleanup, rerr := server.resolveRestoreArtifactPath(backupPath)
	if rerr != nil {
		return fmt.Errorf("[%s] Failed to resolve backup artifact for reseed: %s", server.URL, rerr)
	}
	defer cleanup()
	backupPath = resolvedPath

	_, sqlLogBin, err := server.buildLogicalRestorePreamble()
	if err != nil {
		return err
	}

	var meta *splitdump.Metadata
	meta, err = splitdump.ReadMetadata(backupPath)
	if err != nil {
		switch {
		case errors.Is(err, os.ErrNotExist):
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn,
				"Splitdump metadata not found; GTID will not be applied (%s)", backupPath)
		case errors.Is(err, splitdump.ErrMetadataInvalid):
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn,
				"Splitdump metadata invalid; GTID will not be applied (%s): %v", backupPath, err)
		default:
			return err
		}
		meta = nil
	} else if meta.SourceData == 0 && meta.File == "" && meta.Position == 0 {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo,
			"Splitdump metadata indicates source-data=0; GTID will not be applied (%s)", backupPath)
		meta = nil
	}
	server.logicalRestorePosition.Store(meta)

	start := time.Now()
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
		"Logical restore (splitdump+mysql) started at %s for: %s", start.Format(time.RFC3339), server.URL)
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo,
		"Splitdump restore sets sql_log_bin=%d for %s", sqlLogBin, server.URL)

	defer server.releaseReseedForJob(ctx)

	// Reseed progress (WARN0189): stamp the in-flight restore and its total size so
	// a long splitdump reload shows live "<streamed> out of <total>" per tick.
	// restoreSplitdumpFileGo wraps each shard reader into this one accumulating
	// counter (see countReseedReader).
	server.beginReseedProgress(&ReseedProgress{Backup: backupPath, Tool: "splitdump"}, sumSplitdumpBytes(backupPath))
	defer server.stopReseedProgress()

	// One-time, server-global step: reset the binlog before any data is loaded.
	// Only for a slave reseed (sqlLogBin==0); a master restore (sqlLogBin==1)
	// keeps its binlog so replicas receive the restored data. ResetMaster is
	// version/flavor-aware (RESET MASTER vs MySQL 8.4 RESET BINARY LOGS AND GTIDS).
	if sqlLogBin == 0 {
		if logs, err := server.ResetMaster(); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr,
				"Splitdump restore failed to reset binlog on %s: %v (%s)", server.URL, err, logs)
			return err
		}
	}
	// a master restore writes the backup to its binlog for its replicas: one binlog kept (#2124)
	if sqlLogBin == 1 {
		stopLogicalRestoreGate := server.startLogicalRestoreGate(ctx)
		defer stopLogicalRestoreGate()
	}
	// Open one dedicated pinned connection per parallel worker. We deliberately
	// avoid the shared server.Conn pool: statement ordering, session state
	// (USE / FK / UNIQUE) and transaction affinity all require a single connection
	// held for the whole of a file's load. Each worker gets its OWN *sqlx.DB
	// (GetNewDBConn) and pins one conn from it, rather than pinning N conns off a
	// single shared *sqlx.DB — so the load never contends with the monitor's own
	// pool and each worker's session state is fully isolated (a few extra pool
	// objects, bounded by BackupLogicalLoadThreads). Binlog state follows the
	// master/slave decision: GetConnNoBinlog for a slave reseed, a plain pinned conn
	// (binlog ON) for a master restore.
	parallel := cluster.Conf.BackupLogicalLoadThreads
	if parallel < 1 {
		parallel = 1
	}
	connPool := make(chan *sqlx.Conn, parallel)
	var dbHandles []*sqlx.DB
	closeAll := func() {
		close(connPool)
		for c := range connPool {
			_ = c.Close()
		}
		for _, h := range dbHandles {
			_ = h.Close()
		}
	}
	for i := 0; i < parallel; i++ {
		dbh, connErr := server.GetNewDBConn()
		if connErr != nil {
			closeAll()
			return connErr
		}
		dbHandles = append(dbHandles, dbh)

		var conn *sqlx.Conn
		if sqlLogBin == 0 {
			// slave reseed: keep the restore out of the binlog (dbh is this restore's own
			// pool, closed with it, so the session never reaches server.Conn)
			var nb *NoBinlogConn
			if nb, connErr = server.GetConnNoBinlog(dbh); nb != nil {
				conn = nb.Conn
			}
		} else {
			conn, connErr = dbh.Connx(ctx) // master restore: leave binlog ON so replicas receive the data
		}
		if connErr != nil {
			closeAll()
			return connErr
		}
		if connErr := server.prepareRestoreConn(ctx, conn); connErr != nil {
			_ = conn.Close()
			closeAll()
			return connErr
		}
		connPool <- conn
	}
	defer closeAll()

	borrow := func() *sqlx.Conn { return <-connPool }
	giveback := func(c *sqlx.Conn) { connPool <- c }

	if cluster.Conf.BackupSplitdumpCreateDatabases {
		schemas, schemaErr := splitdump.ListSchemas(backupPath)
		if schemaErr != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModBackupStream,
				config.LvlWarn, "Could not list schemas for CREATE DATABASE: %v", schemaErr)
		} else {
			conn := borrow()
			for _, schema := range schemas {
				escaped := strings.ReplaceAll(schema, "`", "``")
				if _, err := conn.ExecContext(ctx, "CREATE DATABASE IF NOT EXISTS `"+escaped+"`"); err != nil {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModBackupStream,
						config.LvlWarn, "CREATE DATABASE failed for %s: %v", schema, err)
				}
			}
			giveback(conn)
		}
	}

	// mysql.system-all is dispatched through the dedicated, narrow catalogue
	// replay helper (restoreSystemCatalog) rather than the general splitdump
	// file loader — same connection pool and schema-phase position, but no
	// DEFINER-stripping retry and no blanket error suppression. Every other
	// file's dispatch is unchanged.
	restoreFile := func(ctx context.Context, path string) error {
		conn := borrow()
		defer giveback(conn)
		if splitdump.IsMysqlSystemAll(filepath.Base(path)) {
			_, err := server.restoreSystemCatalog(ctx, conn, path)
			return err
		}
		return server.restoreSplitdumpFileGo(ctx, conn, path, false)
	}
	restoreFileWithoutDefiner := func(ctx context.Context, path string) error {
		conn := borrow()
		defer giveback(conn)
		if splitdump.IsMysqlSystemAll(filepath.Base(path)) {
			_, err := server.restoreSystemCatalog(ctx, conn, path)
			return err
		}
		return server.restoreSplitdumpFileGo(ctx, conn, path, true)
	}

	restoreErr := splitdump.Restore(backupPath, splitdump.RestoreOptions{
		Parallel:    cluster.Conf.BackupLogicalLoadThreads,
		RestoreUser: restoreUser,
		Logger: func(level, format string, args ...any) {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModBackupStream, level, format, args...)
		},
		Context:                   ctx,
		RestoreFileWithContext:    restoreFile,
		RestoreFileWithoutDefiner: restoreFileWithoutDefiner,
		DefinerStrict:             cluster.Conf.BackupRestoreDefinerStrict,
	})
	if restoreErr != nil {
		return restoreErr
	}

	if meta != nil && meta.GTID != "" && server.IsMariaDB() {
		// whatever the monitored channel (HaveMariaDBGTID reads replication-source-name's
		// only, which a child cluster's master has not), its own domains kept (#2124)
		if value, logs, err := server.setSeedGTIDSlavePos(meta.GTID); err != nil {
			cluster.LogSQL(logs, err, server.URL, "Reseed", config.LvlWarn, "Failed to apply splitdump GTID %s for MariaDB on %s: %s", meta.GTID, server.URL, err)
		} else {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo,
				"Applied splitdump GTID %s for MariaDB on %s: gtid_slave_pos %s", meta.GTID, server.URL, value)
		}
	} else if meta != nil && meta.GTID != "" {
		if query := server.splitdumpGTIDPurged(meta.GTID); query == "" {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn,
				"Splitdump GTID %s not applied on %s: no GTID replication on this server", meta.GTID, server.URL)
		} else {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo,
				"Applying splitdump GTID %s for MySQL on %s", meta.GTID, server.URL)
			if err := server.ExecQueryNoBinLog(query, time.Second); err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn,
					"Failed to apply splitdump GTID for MySQL on %s: %v", server.URL, err)
			}
		}
	}

	elapsed := time.Since(start).Round(time.Second)
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
		"Finish logical restore (splitdump+mysql) in %s (started at %s) for: %s",
		elapsed, start.Format(time.RFC3339), server.URL)
	server.Refresh()

	return nil
}

func comparePaths(left, right string) (bool, error) {
	// Intentionally use Abs+Clean (no EvalSymlinks) so paths can be compared
	// even when the target does not exist yet.
	leftAbs, err := filepath.Abs(left)
	if err != nil {
		return false, err
	}
	rightAbs, err := filepath.Abs(right)
	if err != nil {
		return false, err
	}
	return filepath.Clean(leftAbs) == filepath.Clean(rightAbs), nil
}

func isSplitDumpName(path string) bool {
	base := filepath.Base(path)
	if base == "splitdump" {
		return true
	}
	if !strings.HasPrefix(base, "splitdump.") {
		return false
	}
	suffix := strings.TrimPrefix(base, "splitdump.")
	if suffix == "" {
		return false
	}
	_, err := strconv.ParseInt(suffix, 10, 64)
	return err == nil
}

// resolveRejoinLogicalBackup is the logical backup of tool backtype a rejoin of server
// restores, with the selector, catalog and context it was chosen from: any node's backup,
// held to the rejoin gate (setRejoinBound). nil when none passes. JobFlashbackLogicalBackup
// restores it; RejoinLogicalBackupPick shows the same choice (#2365).
func (server *ServerMonitor) resolveRejoinLogicalBackup(master *ServerMonitor, backtype string) (RestoreSelector, []BackupCatalogEntry, ResolveContext, *BackupCatalogEntry) {
	cluster := server.ClusterGroup
	sel := cluster.getAutorejoinBackupSelector("logical")
	sel.Tool = []string{backtype} // restore dispatch is backtype-based → force the tool for consistency
	catalog := cluster.buildBackupCatalog()
	rctx := ResolveContext{MasterURL: master.URL, TargetURL: server.URL}
	server.setRejoinBound(&rctx)
	return sel, catalog, rctx, ResolveRestore(catalog, sel, rctx)
}

// RejoinLogicalBackupPick is the server a rejoin of server by a logical backup of tool
// backtype would restore from, "" when none passes the rejoin gate: what the regtests check.
func (server *ServerMonitor) RejoinLogicalBackupPick(backtype string) string {
	master := server.ClusterGroup.GetMaster()
	if master == nil {
		return ""
	}
	if _, _, _, pick := server.resolveRejoinLogicalBackup(master, backtype); pick != nil {
		return pick.Server
	}
	return ""
}

func (server *ServerMonitor) JobFlashbackLogicalBackup() error {
	var dest, backupfile string
	var err error

	cluster := server.ClusterGroup
	backtype := cluster.Conf.BackupLogicalType
	task := "flashback" + backtype

	// Ensure the cluster is discovered before proceeding
	if !cluster.IsDiscovered() {
		return errors.New("Cluster not discovered yet")
	}

	// Get the master node of the cluster
	master := cluster.GetMaster()
	if master == nil {
		return errors.New("No master found. Cancel reseed logical backup")
	}

	// Check if the server is already reseeding (atomic check-and-set)
	if ok, currentTask := server.TrySetInReseedBackup(task); !ok {
		err = fmt.Errorf("Server is in reseeding state by %s", currentTask)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Concurrent reseed blocked: server %s already reseeding with %s, cannot start %s", server.URL, currentTask, task)
		return err
	}

	// Stamp the real start time now, before the potentially slow work below
	// (backup file resolution, StopAllSlaves, pointSlaveToMaster, the restore
	// itself) -- but only for a type the dispatch below actually executes.
	// Stamping unconditionally here would risk leaving an unsupported type
	// stuck at "processing" forever, since the dispatch below has no case for
	// it; only stamp when we know a terminal call is guaranteed to follow,
	// without changing what counts as a supported type.
	if cluster.Conf.BackupLoadScript != "" || backtype == config.ConstBackupLogicalTypeMysqldump || backtype == config.ConstBackupLogicalTypeMydumper {
		server.JobsUpdateStateRuntimeOnly(task, "processing", JobStateRunning, 0)
	}

	// Decide on backup filename depending on the backup type
	useMaster := true
	source := master
	var destCandidates []string
	switch backtype {
	case config.ConstBackupLogicalTypeMysqldump, "script":
		dest = "mysqldump.sql.gz"
		destCandidates = []string{"mysqldump.sql.gz", "splitdump"}
	case config.ConstBackupLogicalTypeMydumper:
		dest = "mydumper"
	}
	if len(destCandidates) == 0 {
		destCandidates = []string{dest}
	}

	// Skip file lookup if using custom script
	if backtype != "script" {
		// Pick a logical backup of the configured tool from ANY node via the generic
		// restore selector (see doc/implementation/cluster/RESTORE_SELECTOR.md). Was:
		// a master-only lookup that aborted with "No backup file found on master"
		// whenever the elected master had never been backed up. In a rejoin any
		// consistent backup works — replication catches up the delta — so the source
		// node does not matter. A local or remote (mounted bucket) backup is read where it
		// is, an archive-only one fetched back first.
		sel, catalog, rctx, pick := server.resolveRejoinLogicalBackup(master, backtype)
		// a rejoin restores no backup ahead of what the new primary received at the failover,
		// and never falls back to the on-disk lookup below, which would take any file (#2365)
		if rctx.RejoinBoundGtid != "" {
			for _, e := range catalog {
				if e.Kind == "logical" && e.Tool == backtype && !rejoinBackupAllowed(e, rctx) {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "flashback %s on %s: backup %s of %s at GTID %q not restored, ahead of the failover position %s (it may hold transactions the new primary never received)", backtype, server.URL, e.Path, e.Server, e.Gtid, rctx.RejoinBoundGtid)
				}
			}
			if pick == nil {
				err = fmt.Errorf("no logical %s backup at or before the failover position %s, nor of the new primary %s since the failover: a backup ahead of it would bring back transactions the new primary never received", backtype, rctx.RejoinBoundGtid, rctx.RejoinElectedURL)
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "flashback %s on %s refused: %s", backtype, server.URL, err)
				server.JobsUpdateStateRuntimeOnly(task, err.Error(), 5, 1)
				server.SetInReseedBackup("")
				return err
			}
		}
		// a backup picked for being proven is checked again now: the proof refresh runs
		// every 30 heartbeats, its file may have changed since (#2023)
		if sel.Proven && pick != nil && !cluster.provenStillUnchanged(pick) {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Backup %s on %s changed since its test restore was checked: not used as a proven backup", pick.Path, pick.Server)
			pick = nil
		}
		// proven is a hard gate: without a proven backup there is none to restore, the
		// on-disk lookup below would take any file
		if sel.Proven && pick == nil {
			err = errors.New("no proven logical backup: autorejoin-backup-selector-logical requires one that passed a test restore and is unchanged since")
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "flashback %s on %s refused: %s", backtype, server.URL, err)
			server.JobsUpdateStateRuntimeOnly(task, err.Error(), 5, 1)
			server.SetInReseedBackup("")
			return err
		}
		// a backup only in the archive is fetched back into its server's backup directory
		// first; one that cannot be is refused, never replaced by another file (#2091)
		if pick != nil && pick.inArchiveOnly() {
			if err := cluster.fetchPickedBackup(pick, backupmgr.BackupMethodLogical, backtype); err != nil {
				err = fmt.Errorf("Cancelling reseed. %w", err)
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "flashback %s on %s refused: %s", backtype, server.URL, err)
				server.JobsUpdateStateRuntimeOnly(task, err.Error(), 5, 1)
				server.SetInReseedBackup("")
				return err
			}
		}
		if pick != nil {
			backupfile = pick.Path
			if s := cluster.GetServerFromURL(pick.Server); s != nil {
				source = s
			}
			useMaster = source == master
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "flashback %s: selector picked %s backup %s (%s)", backtype, source.URL, backupfile, pick.Location)
		} else {
			// Fallback (no catalogued backup — metadata not populated): legacy
			// on-disk lookup on master then backup server.
			masterArchived := cluster.restoreArchivedOriginal(master, backupmgr.BackupMethodLogical, backtype)
			backupfile, _ = findExistingBackupPath(master, destCandidates)
			if backupfile == "" {
				backupfile = master.GetMyBackupDirectory() + dest
			}
			bckserver := cluster.GetBackupServer()
			if bckserver != nil && bckserver.HasBackupTypeCookie(backtype) {
				archived := cluster.restoreArchivedOriginal(bckserver, backupmgr.BackupMethodLogical, backtype)
				if resolved, ok := findExistingBackupPath(bckserver, destCandidates); ok {
					backupfile = resolved
					useMaster = false
					source = bckserver
				} else if !archived {
					bckserver.DelBackupTypeCookie(backtype)
				}
			}
			if useMaster && cluster.isDiscoveredBackupPath(backupfile) {
				noBackupErr := fmt.Errorf("Cancelling reseed. No logical %s backup found on any node: %s was discovered in the backup folder, reseed from it on request", backtype, backupfile)
				server.JobsUpdateStateRuntimeOnly(task, noBackupErr.Error(), 5, 1)
				return noBackupErr
			}
			if err := cluster.backupFileLocked(backupfile); err != nil {
				noBackupErr := fmt.Errorf("Cancelling reseed. No usable logical %s backup: %w", backtype, err)
				server.JobsUpdateStateRuntimeOnly(task, noBackupErr.Error(), 5, 1)
				return noBackupErr
			}
			if useMaster {
				if !cluster.backupArtifactExists(backupfile) {
					if !masterArchived {
						master.DelBackupTypeCookie(cluster.Conf.BackupPhysicalType)
					}
					noBackupErr := fmt.Errorf("Cancelling reseed. No logical %s backup found on any node", backtype)
					server.JobsUpdateStateRuntimeOnly(task, noBackupErr.Error(), 5, 1)
					return noBackupErr
				}
			}
		}
	}

	// Reseed state already set atomically above, just add cleanup defer
	defer func() {
		// Clear reseed state if task is still marked
		if server.HasReseedingState(task) {
			server.SetInReseedBackup("")
		}
	}()

	// Stop ALL replication connections before the reseed. StopSlave() only stops
	// the cluster.Conf.MasterConn channel (empty by default → the unnamed default
	// connection), so a server replicating on a NAMED connection (e.g. 'curepipe')
	// stays running and the dump's embedded position statement fails with
	// ERROR 1198 "you have a running slave ... run STOP SLAVE '<name>' first".
	// StopAllSlaves iterates server.Replications and stops each by its real
	// ConnectionName, so every named channel is stopped.
	logs, err := server.StopAllSlaves(LinkByRejoin)
	if err != nil {
		cluster.LogSQL(logs, err, server.URL, "Rejoin", config.LvlErr, "Failed stop all slaves on server: %s %s", server.URL, err)
	}

	if server.DBVersion.IsMySQLOrPerconaGreater57() {
		if server.HasMySQLGTID() {
			logs, err = cluster.pointSlaveToMasterWithMode(server, "MASTER_AUTO_POSITION", LinkByRejoin)
		} else {
			logs, err = cluster.pointSlaveToMasterPositional(server, LinkByRejoin)
		}
	} else {
		logs, err = cluster.pointSlaveToMasterWithMode(server, "SLAVE_POS", LinkByRejoin)
	}
	if err != nil {
		cluster.LogSQL(logs, err, server.URL, "Rejoin", config.LvlErr, "flashback can't changing master for logical backup %s request for server: %s %s", cluster.Conf.BackupLogicalType, server.URL, err)
		server.JobsUpdateStateRuntimeOnly(task, err.Error(), 5, 1)
		return err
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Receive flashback logical backup %s request for server: %s", backtype, server.URL)

	// If a custom script is configured, use it
	if cluster.Conf.BackupLoadScript != "" {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Using script from backup-load-script on %s", server.URL)
		if err := server.JobReseedBackupScript(); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Error flashback %s on %s: %s", backtype, server.URL, err.Error())
			server.JobsUpdateStateRuntimeOnly(task, err.Error(), 5, 1)
			return err
		}
		server.JobsUpdateStateRuntimeOnly(task, "Flashback completed", 3, 1)
		return nil

		// Handle mysqldump-based reseed
	} else if backtype == config.ConstBackupLogicalTypeMysqldump {
		// Same trust rule and restoreUser formula as JobReseedLogicalBackupPrepare
		// (see resolveLogicalReseedUserRestore,
		// doc/implementation/cluster/SYSTEM_ALL_RESEED_IMPLEMENTATION_STATUS.md):
		// source.LastBackupMeta.Logical is read via snapshotLogicalBackupMeta
		// (thread-safe, unlike the raw field access this replaces) and, like the
		// main logical reseed flow, backupfile here can be selected from any
		// node via ResolveRestore/the legacy fallback lookup above, so source's
		// metadata is not guaranteed to describe this exact backupfile --
		// untrusted/unrelated metadata must not silently suppress user restore,
		// and restoreUser is no longer multiplied by splitUser at all.
		meta := snapshotLogicalBackupMeta(source)
		restoreUser, _, userRestoreAssessment := resolveLogicalReseedUserRestore(cluster, backtype, backupfile, meta, nil)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Flashback logical backup preflight for %s: %s", server.URL, userRestoreAssessment.Message)
		err := server.reseedMysqldumpWithMetadata(context.Background(), backupfile, restoreUser, meta)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Error flashback %s on %s: %s", backtype, server.URL, err.Error())
			server.JobsUpdateStateRuntimeOnly(task, err.Error(), 5, 1)
		} else {
			// Restart slave if needed. Symmetric with StopAllSlaves above: restart
			// every connection by its real ConnectionName so a multi-source server
			// does not leave its extra source connections stopped.
			if server.IsSlave {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Start slave after dump on %s", server.URL)
				for _, rep := range server.NativeReplications().Rows() {
					if logs, e := server.ReplicationChannelLink(rep.ConnectionName.String).Start(LinkByRejoin); e != nil {
						cluster.LogSQL(logs, e, server.URL, "Rejoin", config.LvlErr, "Failed start slave channel '%s' after flashback on %s: %s", rep.ConnectionName.String, server.URL, e)
					}
				}
			}

			server.JobsUpdateStateRuntimeOnly(task, "Flashback completed", 3, 1)
		}

		// Handle mydumper-based reseed
	} else if backtype == config.ConstBackupLogicalTypeMydumper {
		err := server.JobReseedMyLoader(backupfile, cluster.Conf.BackupRestoreMysqlUser)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Error flashback %s on %s: %s", backtype, server.URL, err.Error())
			server.JobsUpdateStateRuntimeOnly(task, err.Error(), 5, 1)
			return err
		} else {
			// Parse metadata from mydumper
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Parsing mydumper metadata ")
			meta, err2 := cluster.JobMyLoaderParseMeta(backupfile)
			if err2 != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "MyLoader metadata parsing: %s", err2)
				err = err2
			} else {
				err = server.applyMyLoaderReplicaPosition(meta)
				if err != nil {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Error flashback %s on %s: %s", backtype, server.URL, err)
				}

				if err == nil {
					// Symmetric with StopAllSlaves above (multi-source safe):
					// restart every connection by its real ConnectionName.
					for _, rep := range server.NativeReplications().Rows() {
						if logs, e := server.ReplicationChannelLink(rep.ConnectionName.String).Start(LinkByRejoin); e != nil {
							cluster.LogSQL(logs, e, server.URL, "Rejoin", config.LvlErr, "Failed start slave channel '%s' after flashback on %s: %s", rep.ConnectionName.String, server.URL, e)
						}
					}
				}
			}

			// the replication position not restored is a failed flashback: its replication
			// is not started, it would resume from the wrong position. The rejoin reads the
			// returned error (srv_rejoin.go), not only the job state.
			if err != nil {
				server.JobsUpdateStateRuntimeOnly(task, err.Error(), 5, 1)
				return err
			}
			server.JobsUpdateStateRuntimeOnly(task, "Flashback completed", 3, 1)
		}
	}

	return nil
}

// applyMyLoaderReplicaPosition sets the replication state of server, which myloader just
// loaded, to the position of the mydumper backup (its metadata), before its replication
// starts. myloader puts the data back to the backup's state and nothing else:
//   - MariaDB with GTID and a GTID set in the backup: the binary logs reset, then
//     gtid_slave_pos. The replica's own binary logs keep the GTIDs it applied before the
//     restore (gtid_binlog_pos): left in place, the first transaction after the backup is
//     older than them and gtid_strict_mode stops replication ("out-of-order sequence
//     number", #2365). The mysqldump reseed resets them the same way before its load;
//   - MySQL/Percona with GTID: the binary logs and GTIDs reset, then GTID_PURGED. The replica
//     kept the GTIDs of what it applied before the restore: with auto-position it would never
//     ask for the transactions written after the backup, and diverge. A backup without a GTID
//     set is refused;
//   - otherwise: the backup's binary log file and position (the replica was pointed at the
//     primary's current position before the restore, past what the backup lacks).
//
// Any failure, a position the backup does not hold included, is returned: replication is not
// started from the position the replica had before the load.
func (server *ServerMonitor) applyMyLoaderReplicaPosition(meta config.MyDumperMetaData) error {
	cluster := server.ClusterGroup
	gtid := myLoaderGtidSet(meta.BinLogUuid)
	switch {
	case server.IsMariaDB() && server.HaveMariaDBGTID && gtid != "":
		logs, err := server.ResetMaster()
		cluster.LogSQL(logs, err, server.URL, "Rejoin", config.LvlErr, "Failed to reset the binary logs of %s after the mydumper restore: %s", server.URL, err)
		if err != nil {
			return fmt.Errorf("reset the binary logs of %s: %w", server.URL, err)
		}
		if err := server.ExecQueryNoBinLog("SET GLOBAL gtid_slave_pos='"+gtid+"'", time.Second); err != nil {
			return fmt.Errorf("set gtid_slave_pos on %s from the mydumper metadata: %w", server.URL, err)
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "gtid_slave_pos of %s set from the mydumper metadata: %s", server.URL, gtid)
	case server.DBVersion != nil && server.DBVersion.IsMySQLOrPercona() && server.HasMySQLGTID():
		if gtid == "" {
			return fmt.Errorf("mydumper backup %s has no executed GTID set: %s replicates with GTID auto-position and could not resume from it", meta.MetaDir, server.URL)
		}
		logs, err := server.ResetMaster()
		cluster.LogSQL(logs, err, server.URL, "Rejoin", config.LvlErr, "Failed to reset the binary logs and GTIDs of %s after the mydumper restore: %s", server.URL, err)
		if err != nil {
			return fmt.Errorf("reset the binary logs and GTIDs of %s: %w", server.URL, err)
		}
		if err := server.ExecQueryNoBinLog("SET @@GLOBAL.GTID_PURGED='"+gtid+"'", time.Second); err != nil {
			return fmt.Errorf("set GTID_PURGED on %s from the mydumper metadata: %w", server.URL, err)
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "GTID_PURGED of %s set from the mydumper metadata: %s", server.URL, gtid)
	default:
		if meta.BinLogFileName == "" {
			return fmt.Errorf("mydumper backup %s holds no replication position (no GTID set usable by %s, no binary log file): replication of %s not restarted", meta.MetaDir, server.URL, server.URL)
		}
		if cluster.master == nil {
			return fmt.Errorf("no primary known to point %s at the mydumper backup's position %s:%d", server.URL, meta.BinLogFileName, meta.BinLogFilePos)
		}
		opt := cluster.GetChangeMasterBaseOptForSlave(server, cluster.master, server.IsDelayed)
		opt.Logfile, opt.Logpos, opt.Mode = meta.BinLogFileName, strconv.FormatUint(meta.BinLogFilePos, 10), "POSITIONAL"
		logs, err := server.ReplicationLink().ChangeSource(SourceOf(opt), opt, LinkByReseed)
		cluster.LogSQL(logs, err, server.URL, "Rejoin", config.LvlErr, "Failed to point %s at the mydumper backup's position: %s", server.URL, err)
		if err != nil {
			return fmt.Errorf("point %s at the mydumper backup's position %s:%d: %w", server.URL, meta.BinLogFileName, meta.BinLogFilePos, err)
		}
	}
	return nil
}

// myLoaderGtidSet returns a GTID set read from mydumper's metadata as a SQL string literal's
// content: its whitespace removed (a set of several sources can be written over several
// lines) and its quotes doubled.
func myLoaderGtidSet(set string) string {
	return strings.ReplaceAll(strings.Join(strings.Fields(set), ""), "'", "''")
}

func (server *ServerMonitor) JobReseedMyLoader(backupdir string, restoreUser bool) error {
	return server.jobReseedMyLoader(context.Background(), backupdir, restoreUser, false, false)
}

// JobReseedMyLoaderReplica is the myloader restore of the shared logical replica reseed (ProcessReseedLogical,
// see isOrdinaryMyLoaderReseed): the only caller whose restore gets the managed default options adapted to
// the myloader release (#2433). JobReseedMyLoader, used by the rejoin by logical backup, and the excluded
// reseeds keep the arguments as they are.
func (server *ServerMonitor) JobReseedMyLoaderReplica(backupdir string, restoreUser bool) error {
	return server.jobReseedMyLoader(context.Background(), backupdir, restoreUser, false, true)
}

// JobReseedMyLoaderFromParent loads another cluster's backup (a staging cluster seeded
// from its parent, #1988): the data only. The system schemas (mysql, sys) are never
// loaded and no account is replayed, so the node keeps its own root, replication and
// monitoring accounts and the system tables of its own release, whatever the parent's.
func (server *ServerMonitor) JobReseedMyLoaderFromParent(backupdir string) error {
	return server.jobReseedMyLoader(context.Background(), backupdir, false, true, false)
}

// ctx only tells which reservation the restore ends (releaseReseedForJob); the restore is not cancelled through it.
func (server *ServerMonitor) jobReseedMyLoader(ctx context.Context, backupdir string, restoreUser bool, fromParent bool, replicaReseed bool) error {
	cluster := server.ClusterGroup
	if err := server.refuseColumnstoreReplicaDump(); err != nil {
		return err
	}
	start := time.Now()
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Logical restore (myloader) started at %s for: %s", start.Format(time.RFC3339), server.URL)

	resolvedDir, cleanup, err := server.resolveRestoreArtifactPath(backupdir)
	if err != nil {
		return fmt.Errorf("[%s] Failed to resolve backup artifact for reseed: %s", server.URL, err)
	}
	defer cleanup()
	backupdir = resolvedDir

	threads := strconv.Itoa(cluster.Conf.BackupLogicalLoadThreads)

	// The account tables are set aside (renamed .skip) when the accounts must not be
	// restored, put back when they must (#1991): every grant table, not only mysql.user,
	// which is a view over mysql.global_priv since MariaDB 10.4.
	// Not for a seed from a parent: the directory is the parent's own backup (renaming
	// there would change it for the parent and race with another seed), and the system
	// schemas are excluded by regex anyway (#1998 review).
	if files, err := os.ReadDir(backupdir); err == nil && !fromParent {
		for _, file := range files {
			name := file.Name()
			if !isMysqlAccountTableFile(strings.TrimSuffix(name, ".skip")) {
				continue
			}
			// any compression (.sql, .sql.gz, .sql.zst): only the .skip suffix matters
			switch {
			case restoreUser && strings.HasSuffix(name, ".skip"):
				os.Rename(filepath.Join(backupdir, name), filepath.Join(backupdir, strings.TrimSuffix(name, ".skip")))
			case !restoreUser && !strings.HasSuffix(name, ".skip"):
				os.Rename(filepath.Join(backupdir, name), filepath.Join(backupdir, name+".skip"))
			}
		}
	}

	defer server.releaseReseedForJob(ctx)

	master := cluster.GetMaster()
	if master == nil {
		return fmt.Errorf("No master. Cancel backup reseeding %s", server.URL)
	}

	// Restore strategy (#1979), decided on the node before anything is loaded. A fresh
	// node keeps the system tables of its own release: the backup's raw mysql/sys tables
	// are never loaded over them (a 12.3 mysql.proc in 10.11 is error 1805), and the
	// accounts come from the master afterwards. A node with data restored by hand keeps
	// today's behavior.
	fresh := server.CheckFreshNode()
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Logical restore (myloader) strategy for %s: fresh %t (%s)", server.URL, fresh.Fresh, fresh.Reason)

	// the managed default options are adapted on the shared replica reseed path only: a restore on the master
	// (--enable-binlog), the seeding from a parent and the rejoin by logical backup keep the arguments as they are
	myargs := cluster.myLoaderRestoreArgs(adaptsMyLoaderDefaults(replicaReseed, server.URL == master.URL, fromParent))
	if server.URL == master.URL {
		myargs = append(myargs, "--enable-binlog")
	}
	if fresh.Fresh || fromParent {
		// The exclusion replaces any regex of backup-myloader-options: myloader keeps a
		// single one, and the system tables must never be loaded on a fresh node.
		kept := myargs[:0]
		for _, a := range myargs {
			if a == "-x" || a == "--regex" || strings.HasPrefix(a, "--regex=") || strings.HasPrefix(a, "-x=") {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Logical restore (myloader) of %s: backup-myloader-options regex %q replaced by the system tables exclusion", server.URL, a)
				continue
			}
			kept = append(kept, a)
		}
		myargs = append(kept, "--regex=^(?!(mysql|sys)\\.)")
	}

	myargs = append(myargs, cluster.GetDumpCredentials(server)...)
	myargs = append(myargs, "--directory="+backupdir, "--threads="+threads)
	dumpCmd := exec.Command(cluster.GetMyLoaderPath(), myargs...)

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Command: %s", strings.ReplaceAll(dumpCmd.String(), "="+cluster.GetDbPass(), "=XXXX"))

	stdoutIn, _ := dumpCmd.StdoutPipe()
	stderrIn, _ := dumpCmd.StderrPipe()
	dumpCmd.Start()
	// myloader reports its fatal error on stderr (copied at DBG) and then aborts: keep
	// its CRITICAL lines for the returned error, otherwise only the signal is seen.
	var critical myloaderCritical
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		server.copyLogs(stdoutIn, config.ConstLogModBackupStream, config.LvlDbg)
	}()
	go func() {
		defer wg.Done()
		server.copyLogsHook(stderrIn, config.ConstLogModBackupStream, config.LvlDbg, critical.observe)
	}()
	wg.Wait()
	if err := dumpCmd.Wait(); err != nil {
		return critical.wrap(err)
	}
	// From a parent the node keeps its own accounts: nothing to replay.
	if fresh.Fresh && !fromParent {
		sqlLogBin := 0
		if server.URL == master.URL {
			sqlLogBin = 1
		}
		if err := server.replayMasterSystemUsers(master, sqlLogBin); err != nil {
			return fmt.Errorf("logical restore of %s: data restored, accounts from %s not replayed: %w", server.URL, master.URL, err)
		}
	}
	elapsed := time.Since(start).Round(time.Second)
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Finish logical restore (myloader) in %s (started at %s) for: %s", elapsed, start.Format(time.RFC3339), server.URL)
	server.Refresh()

	return nil
}

// JobReseedMysqldump loads a single-file dump; ctx cancelled (job-cancel/<task>) kills its mysql
// client.
func (server *ServerMonitor) JobReseedMysqldump(ctx context.Context, backupfile string, restoreUser bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	cluster := server.ClusterGroup
	var err error
	defer server.releaseReseedForJob(ctx)
	if err := cluster.checkLogicalRestoreArtifact(backupfile); err != nil {
		return err
	}

	start := time.Now()
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Logical restore (mysqldump) started at %s for: %s", start.Format(time.RFC3339), server.URL)
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Sending logical backup to reseed %s", server.URL)

	server.ReplicationLink().Stop(LinkByReseed)

	// openRestoreArtifactStream transparently decrypts as it streams when
	// only an encrypted "<backupfile>.enc" sibling exists on disk; it never
	// materializes a second plaintext dump.
	gzfile, total, err := server.openRestoreArtifactStream(backupfile)
	if err != nil {
		return fmt.Errorf("[%s] Failed opening backup file in backup server for reseed:  %s ", server.URL, err)
	}
	defer gzfile.Close()

	// Progress: count compressed bytes streamed out of the file size so the per-tick
	// reseed state reports "<streamed> streamed out of <total> compressed backup at
	// <rate>/s". Rate is rolling (per tick) since it varies a lot by table.
	counted := server.startReseedProgress(&ReseedProgress{Backup: backupfile}, gzfile, total)
	defer server.stopReseedProgress()

	// Use configurable parallel blocks for better performance
	// For restore operations, use higher default (16) for speed, matching original behavior
	parallelBlocks := cluster.getSanitizedParallelBlocks(config.ConstLogModTask)
	bufferSize := cluster.getSanitizedDecompressBufferSize(config.ConstLogModTask)
	fz, err := gzip.NewReaderN(counted, bufferSize, parallelBlocks)
	if err != nil {
		return fmt.Errorf("[%s] Failed to unzip backup file in backup server for reseed:  %s ", server.URL, err)
	}
	defer fz.Close()

	cliParams := append(cluster.GetDumpCredentials(server), server.GetSSLClientParam("client")...)
	cliParams = append(cliParams, strings.Split(cluster.Conf.BackupMysqlclientOptions, " ")...)
	clientCmd := exec.CommandContext(ctx, cluster.GetMysqlclientPath(), misc.RemoveEmptyString(cliParams)...)

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Command: %s ", strings.Replace(clientCmd.String(), "="+cluster.GetDbPass(), "=XXXX", -1))

	cmdstring, sqlLogBin, err := server.buildLogicalRestorePreamble()
	if err != nil {
		return err
	}
	// a master restore writes the backup to its binlog for its replicas: one binlog kept, the
	// stream paused on each rotation until they applied it (#2124)
	var dumpStream io.Reader = fz
	if sqlLogBin == 1 {
		stopLogicalRestoreGate := server.startLogicalRestoreGate(ctx)
		defer stopLogicalRestoreGate()
		if g := server.logicalRestoreGate.Load(); g != nil {
			dumpStream = &logicalRestoreGateReader{r: fz, gate: g}
		}
	}

	// mysql.system-all content (INSTALL PLUGIN/CREATE USER/etc.) embedded in the
	// dump is classified out here and replayed separately through
	// restoreSystemCatalog instead of being piped blindly into the mysql client
	// below -- the file-based sibling of JobRejoinMysqldumpFromSource's live-stream
	// classify/replay model (see doc/implementation/cluster/
	// SYSTEM_ALL_RESEED_IMPLEMENTATION_STATUS.md). A dump with no system content
	// (the common case) just produces an empty, discarded artifact and finishes
	// after phase one below -- there is no separate "is this a --system=all dump"
	// pre-check driving which code path runs.
	jobIDSuffix, err := randomHexSuffix(6)
	if err != nil {
		return fmt.Errorf("[%s] Failed to generate reseed job id: %s", server.URL, err)
	}
	artifactWriter, err := server.newDirectReseedSystemArtifactWriter("mysqldump-"+jobIDSuffix, start)
	if err != nil {
		return fmt.Errorf("[%s] Failed to create system-catalogue artifact: %s", server.URL, err)
	}

	// StdinPipe (rather than Cmd.Stdin = io.MultiReader(...), used before this
	// change) gives splitdump.ClassifyStream a real io.Writer for its
	// ApplicationWriter, and means Wait() below reflects only process exit --
	// the pump goroutine below owns writing to it independently, same reasoning
	// as JobRejoinMysqldumpFromSource's identical choice.
	clientStdin, err := clientCmd.StdinPipe()
	if err != nil {
		artifactWriter.discard()
		return fmt.Errorf("[%s] Failed to create mysql client stdin pipe: %s", server.URL, err)
	}

	// Own the stdout/stderr pipe directly (rather than clientCmd.StdoutPipe())
	// so Cmd.Wait()'s unconditional close of its own registered pipes on
	// process exit can't race the stderr-tail drain goroutine below and
	// truncate the very diagnostic tail a failure needs -- same reasoning as
	// JobRejoinMysqldumpFromSource's identical pipe ownership.
	clientOutR, clientOutW, err := os.Pipe()
	if err != nil {
		artifactWriter.discard()
		clientStdin.Close()
		return fmt.Errorf("[%s] Failed to create mysql client output pipe: %s", server.URL, err)
	}
	clientCmd.Stdout = clientOutW
	clientCmd.Stderr = clientOutW

	if err := clientCmd.Start(); err != nil {
		artifactWriter.discard()
		clientStdin.Close()
		clientOutW.Close()
		clientOutR.Close()
		return fmt.Errorf("Can't start mysql client:%s at %s", err, strings.ReplaceAll(clientCmd.String(), "="+cluster.GetDbPass(), "=XXXX"))
	}
	// The child now holds its own inherited copy of clientOutW -- close ours so
	// the read end can see EOF once the child exits.
	clientOutW.Close()

	const stderrTailLines = 20
	wg := sync.WaitGroup{}
	var clientTail []string
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer clientOutR.Close()
		clientTail = server.copyLogsTail(clientOutR, config.ConstLogModBackupStream, mysqlClientLineLevel, stderrTailLines)
	}()

	type reseedPumpResult struct {
		result       splitdump.ClassifyResult
		err          error
		fromClassify bool
	}
	pumpResultCh := make(chan reseedPumpResult, 1)
	go func() {
		defer clientStdin.Close()
		// without the accounts, the dump's account-import role bracket is left out too
		// never a system schema's drop (--add-drop-database): it removed the grant tables of a
		// child seeded from its parent, which no --system=users replay recreates
		skip := splitdump.IsSystemSchemaDrop
		if !restoreUser {
			skip = func(line string) bool {
				return splitdump.IsSystemSchemaDrop(line) || splitdump.IsImportRoleBracket(line)
			}
		}
		result, pumpErr, fromClassify := runReseedMysqldumpPump(clientStdin, cmdstring, dumpStream, artifactWriter, skip)
		pumpResultCh <- reseedPumpResult{result: result, err: pumpErr, fromClassify: fromClassify}
	}()

	// No context/cancel, no stall watchdog: unlike JobRejoinMysqldumpFromSource
	// (which arbitrates between a live mysqldump subprocess and this mysql
	// client, either of which can stall the other), there is exactly one
	// subprocess here fed by a goroutine reading a local file, which cannot
	// "stall" the way a live network-fed dump can. Sequential Wait() then
	// wg.Wait() then draining the pump channel is sufficient.
	clientErr := clientCmd.Wait()
	wg.Wait()
	pr := <-pumpResultCh
	if pr.result.Skipped > 0 {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Logical restore of %s on %s: %d line(s) left out (a system schema's drop, and without restore-user the dump's account-import role bracket)", backupfile, server.URL, pr.result.Skipped)
	}

	if clientErr != nil || pr.err != nil {
		artifactWriter.discard()
		msg := reseedMysqldumpFailureMessage(server.URL, clientErr, pr.err, pr.fromClassify, clientTail)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "%s", msg)
		return errors.New(msg)
	}
	position := pr.result.Metadata
	server.logicalRestorePosition.Store(&position)

	// Phase two: exactly one system-catalogue source is ever replayed, matching
	// direct reseed's model where the classified artifact is the sole
	// authority. reseedMysqldumpSystemReplaySource makes that branch decision a
	// pure, directly testable function rather than inline control flow, so the
	// single-authority guarantee (restore-user=false always skips regardless of
	// content; an inline mysql.system-all match always wins over the sidecar,
	// which is therefore never even consulted) has unit coverage independent of
	// spawning a real mysql client -- see
	// doc/implementation/cluster/SYSTEM_ALL_RESEED_IMPLEMENTATION_STATUS.md.
	switch reseedMysqldumpSystemReplaySource(restoreUser, pr.result.HasSystemContent) {
	case reseedMysqldumpSystemSourceNone:
		artifactWriter.discard()
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo,
			"Logical restore (mysqldump): system replay phase skipped for %s (restore-user disabled)", server.URL)

	case reseedMysqldumpSystemSourceMainDump:
		if err := server.publishAndReplayReseedMysqldumpSystemArtifact(artifactWriter, pr.result.Metadata, "file:"+backupfile, sqlLogBin); err != nil {
			return err
		}

	default: // reseedMysqldumpSystemSourceSidecar
		// The main dump carried no mysql.system-all content -- expected on
		// MySQL/Percona, where --system=all is stripped from the dump options
		// (getDumpParameter, cluster_get.go) -- so mysql.users.sql.gz, if the
		// backup was taken with backup-split-mysql-user, is the only remaining
		// user-restore source.
		artifactWriter.discard()
		if err := server.replayReseedMysqldumpUserSidecar(backupfile, start, sqlLogBin); err != nil {
			return err
		}
	}

	elapsed := time.Since(start).Round(time.Second)
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Finish logical restore (mysqldump) in %s (started at %s) for: %s", elapsed, start.Format(time.RFC3339), server.URL)
	return nil
}

// reseedMysqldumpSystemReplayConn acquires the connection JobReseedMysqldump's
// phase two replays the extracted system-catalogue artifact over. Binlog
// state must match the preamble phase one already sent (SET sql_log_bin=%d,
// buildLogicalRestorePreamble) -- same branching restoreSplitdumpWithMysql
// uses for its own connection pool: GetConnNoBinlog for a slave reseed
// (sqlLogBin==0), a plain pinned connection -- binlog ON -- for a master
// restore (sqlLogBin==1, server.URL == cluster master), so replicas still
// receive the replayed system-catalogue statements instead of losing them to
// an unconditionally-unlogged replay connection.
func (server *ServerMonitor) reseedMysqldumpSystemReplayConn(ctx context.Context, dbh *sqlx.DB, sqlLogBin int) (*sqlx.Conn, error) {
	if sqlLogBin == 0 {
		// dbh is the reseed's own pool, closed with it: the unlogged session never
		// reaches server.Conn
		nb, err := server.GetConnNoBinlog(dbh)
		if nb == nil {
			return nil, err
		}
		return nb.Conn, err
	}
	return dbh.Connx(ctx)
}

// reseedMysqldumpSystemSource identifies which system-catalogue source (if
// any) JobReseedMysqldump's phase two replays.
type reseedMysqldumpSystemSource int

const (
	// reseedMysqldumpSystemSourceNone means phase two replays nothing:
	// restore-user is disabled, so neither an inline mysql.system-all match
	// nor the mysql.users.sql.gz sidecar is ever consulted, regardless of what
	// phase one's classify pass found.
	reseedMysqldumpSystemSourceNone reseedMysqldumpSystemSource = iota
	// reseedMysqldumpSystemSourceMainDump means the main dump's own classified
	// mysql.system-all content is the sole authority -- the sidecar, even if
	// present on disk, is never opened or consulted in this case.
	reseedMysqldumpSystemSourceMainDump
	// reseedMysqldumpSystemSourceSidecar means the main dump carried no
	// mysql.system-all content, so the mysql.users.sql.gz sidecar (if any) is
	// the only remaining candidate source.
	reseedMysqldumpSystemSourceSidecar
)

// reseedMysqldumpSystemReplaySource decides JobReseedMysqldump's phase-two
// branch: exactly one system-catalogue source is ever replayed, matching
// direct reseed's single-authority model. Pulled out as a pure function
// (rather than left as inline control flow) specifically so this decision --
// restore-user=false always wins over any content found, and an inline
// mysql.system-all match always wins over the sidecar -- has direct unit
// coverage without spawning a real mysql client or database connection.
func reseedMysqldumpSystemReplaySource(restoreUser bool, mainDumpHasSystemContent bool) reseedMysqldumpSystemSource {
	switch {
	case !restoreUser:
		return reseedMysqldumpSystemSourceNone
	case mainDumpHasSystemContent:
		return reseedMysqldumpSystemSourceMainDump
	default:
		return reseedMysqldumpSystemSourceSidecar
	}
}

// runReseedMysqldumpPump writes the restore preamble to appWriter, then
// classifies dumpReader (the main mysqldump stream) into application SQL
// (appWriter) and system-catalogue SQL (systemWriter) via
// splitdump.ClassifyStream. Phase one restores application SQL only --
// mysql.users.sql.gz, when relevant, is a phase-two-only source handled
// separately by replayReseedMysqldumpUserSidecar, never injected here, so
// there is exactly one authority for system/user SQL per restore (see
// JobReseedMysqldump). Factored out of JobReseedMysqldump's pump goroutine so
// the classify/dispatch logic can be tested with bytes.Buffer/strings.Reader
// fakes instead of a real mysql subprocess and gzip file.
//
// fromClassify reports whether a non-nil error originated inside
// ClassifyStream itself (system extraction) rather than while writing the
// preamble beforehand (application restore) -- callers use this to pick the
// right reseedStage for the returned error.
func runReseedMysqldumpPump(appWriter io.Writer, cmdstring string, dumpReader io.Reader, systemWriter io.Writer, skip func(string) bool) (result splitdump.ClassifyResult, err error, fromClassify bool) {
	if _, err := io.WriteString(appWriter, cmdstring); err != nil {
		return splitdump.ClassifyResult{}, fmt.Errorf("writing restore preamble to mysql client stdin: %w", err), false
	}
	result, err = splitdump.ClassifyStream(dumpReader, splitdump.ClassifyOptions{
		ApplicationWriter: appWriter,
		SystemWriter:      systemWriter,
		Skip:              skip,
	})
	if err != nil {
		return result, fmt.Errorf("classifying mysqldump output into application/system SQL: %w", err), true
	}
	return result, nil, false
}

// publishAndReplayReseedMysqldumpSystemArtifact is JobReseedMysqldump's sole
// phase-two replay path, shared by both possible system-catalogue sources:
// the classified main-dump artifact (mysql.system-all content found inline)
// and the mysql.users.sql.gz sidecar fallback (see
// replayReseedMysqldumpUserSidecar) -- whichever one phase one determined is
// the single authority for this restore. Reusing one publish/state/replay
// path for both keeps retryability, diagnostics, and artifact-state tracking
// identical regardless of which source produced the content, rather than
// growing a second, unaudited replay path for the fallback case.
func (server *ServerMonitor) publishAndReplayReseedMysqldumpSystemArtifact(artifactWriter *directReseedSystemArtifactWriter, meta splitdump.Metadata, sourceServer string, sqlLogBin int) error {
	cluster := server.ClusterGroup

	finalDir, publishErr := artifactWriter.publish(meta, directReseedArtifactExtra{
		SourceServer:          sourceServer,
		DestinationServer:     server.URL,
		DestinationFamily:     server.DBVersion.Flavor,
		DestinationMajorMinor: directReseedServerMajorMinor(server.DBVersion),
		BoundaryFormat:        "v1-eof-bounded",
		ArtifactState:         directReseedArtifactStatePublished,
	})
	if publishErr != nil {
		msg := fmt.Sprintf("%s: publish artifact for %s: %s", reseedStageSystemExtraction, server.URL, publishErr)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "%s", msg)
		return errors.New(msg)
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Logical restore (mysqldump): replaying system catalogue on %s", server.URL)
	// Mark in-progress before executing any SQL -- if we can't durably
	// record that replay is starting, we must not proceed to run
	// statements whose completion state we then couldn't reliably track
	// either.
	if err := setDirectReseedArtifactState(finalDir, directReseedArtifactStateReplayInProgress); err != nil {
		msg := fmt.Sprintf("%s: record replay-in-progress state for artifact %s: %s", reseedStageSystemCatalogReplay, finalDir, err)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "%s", msg)
		return errors.New(msg)
	}

	progressed, replayErr := func() (bool, error) {
		dbh, connErr := server.GetNewDBConn()
		if connErr != nil {
			return false, connErr
		}
		defer dbh.Close()
		conn, connErr := server.reseedMysqldumpSystemReplayConn(context.Background(), dbh, sqlLogBin)
		if connErr != nil {
			return false, connErr
		}
		defer conn.Close()
		return server.restoreSystemCatalog(context.Background(), conn, filepath.Join(finalDir, directReseedSystemArtifactName))
	}()

	if replayErr != nil {
		// A failure before any statement committed is safe to retry from
		// the beginning; a failure after at least one commit is not, since
		// most --system=all statement classes besides INSTALL PLUGIN are
		// not proven replay-idempotent.
		failState := directReseedArtifactStateReplayFailed
		if !progressed {
			failState = directReseedArtifactStateReplayFailedSafe
		}
		if stateErr := setDirectReseedArtifactState(finalDir, failState); stateErr != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn,
				"Failed to record artifact state %s for %s after replay failure: %s", failState, finalDir, stateErr)
		}
		msg := fmt.Sprintf("%s: %s: %s", reseedStageSystemCatalogReplay, server.URL, replayErr)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "%s", msg)
		return errors.New(msg)
	}
	if err := setDirectReseedArtifactState(finalDir, directReseedArtifactStateReplaySucceeded); err != nil {
		// The DB replay itself succeeded, but we can't durably prove it --
		// an artifact whose recorded state doesn't reflect reality is a
		// retry-safety hazard, so this is surfaced as a job failure rather
		// than silently proceeding.
		msg := fmt.Sprintf("%s: replay succeeded but failed to record terminal state for artifact %s: %s", reseedStageSystemCatalogReplay, finalDir, err)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "%s", msg)
		return errors.New(msg)
	}
	return nil
}

// replayReseedMysqldumpUserSidecar is JobReseedMysqldump's phase-two fallback:
// called only when restore-user is enabled and the main dump carried no
// mysql.system-all content (so nothing was published from phase one), it
// looks for the separate mysql.users.sql.gz sidecar produced by
// backup-split-mysql-user and, if present, classifies and replays it through
// the exact same publish/state/replay path as the main-dump artifact
// (publishAndReplayReseedMysqldumpSystemArtifact) -- it is never injected
// into phase one, so it can never be a second, concurrent source of
// system/user SQL alongside a classified main-dump artifact. A missing
// sidecar is a no-op, not a failure: it means the backup simply has no
// user-restore source available (e.g. it wasn't taken with
// backup-split-mysql-user), which JobReseedMysqldump's caller already
// tolerates for a dump with no mysql.system-all content either.
func (server *ServerMonitor) replayReseedMysqldumpUserSidecar(backupfile string, start time.Time, sqlLogBin int) error {
	cluster := server.ClusterGroup

	jobIDSuffix, err := randomHexSuffix(6)
	if err != nil {
		return fmt.Errorf("[%s] Failed to generate reseed job id: %s", server.URL, err)
	}
	sidecarArtifactWriter, err := server.newDirectReseedSystemArtifactWriter("mysqldump-user-"+jobIDSuffix, start)
	if err != nil {
		return fmt.Errorf("[%s] Failed to create system-catalogue artifact: %s", server.URL, err)
	}

	result, ok, classifyErr := server.classifyReseedMysqldumpUserSidecar(backupfile, sidecarArtifactWriter)
	if classifyErr != nil {
		sidecarArtifactWriter.discard()
		if errors.Is(classifyErr, os.ErrNotExist) {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo,
				"Logical restore (mysqldump): no system-catalogue content and no mysql.users.sql.gz sidecar found for %s; system replay phase skipped", server.URL)
			return nil
		}
		msg := fmt.Sprintf("%s: %s: %s", reseedStageSystemExtraction, server.URL, classifyErr)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "%s", msg)
		return errors.New(msg)
	}
	if !ok {
		sidecarArtifactWriter.discard()
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo,
			"Logical restore (mysqldump): mysql.users.sql.gz sidecar for %s contained no system-catalogue content; system replay phase skipped", server.URL)
		return nil
	}

	return server.publishAndReplayReseedMysqldumpSystemArtifact(sidecarArtifactWriter, result.Metadata, "file:"+mysqldumpUserSidecarPath(backupfile), sqlLogBin)
}

// classifyReseedMysqldumpUserSidecar opens the mysql.users.sql.gz sidecar (if
// any) next to backupfile and classifies it into systemWriter, the same
// splitdump.ClassifyStream pass runReseedMysqldumpPump uses for the main
// dump -- the sidecar is a raw mysqldump --system=user stream, not
// pre-classified, so dump preamble/comment lines are discarded rather than
// corrupting the system artifact. ok reports whether the sidecar both exists
// and produced system content; a missing sidecar is reported as an
// os.ErrNotExist-wrapping error (ok=false) so the caller can tell "no source
// available" apart from a genuine I/O or classify failure. Split out of
// replayReseedMysqldumpUserSidecar so the classify/skip decision is testable
// without a live database connection (publishAndReplayReseedMysqldumpSystemArtifact,
// unlike this function, calls GetNewDBConn).
func (server *ServerMonitor) classifyReseedMysqldumpUserSidecar(backupfile string, systemWriter io.Writer) (result splitdump.ClassifyResult, ok bool, err error) {
	sidecarReader, err := server.ReadMysqldumpUser(backupfile)
	if err != nil {
		return splitdump.ClassifyResult{}, false, err
	}
	defer sidecarReader.Close()
	result, err = splitdump.ClassifyStream(sidecarReader, splitdump.ClassifyOptions{
		ApplicationWriter: io.Discard,
		SystemWriter:      systemWriter,
	})
	if err != nil {
		return result, false, err
	}
	return result, result.HasSystemContent, nil
}

// reseedMysqldumpFailureMessage attributes a JobReseedMysqldump failure to the
// stage that caused it. Unlike reseedFailureMessage (JobRejoinMysqldumpFromSource's
// sibling, which arbitrates between two concurrent subprocesses racing each
// other), there is only one subprocess here -- the mysql client -- fed by a
// single pump goroutine reading a local file, so a nonzero client exit is
// always the authoritative signal: a concurrent pump error in that case is
// almost always collateral (a broken pipe from writing into a stdin the
// client already closed by dying), not an independent root cause.
func reseedMysqldumpFailureMessage(serverURL string, clientErr, pumpErr error, fromClassify bool, clientTail []string) string {
	if clientErr != nil {
		msg := fmt.Sprintf("%s: mysql client on %s: %s", reseedStageApplicationRestore, serverURL, clientErr)
		if len(clientTail) > 0 {
			msg += " | stderr: " + strings.Join(clientTail, " / ")
		}
		return msg
	}
	stage := reseedStageApplicationRestore
	if fromClassify {
		stage = reseedStageSystemExtraction
	}
	return fmt.Sprintf("%s: %s: %s", stage, serverURL, pumpErr)
}

// mysqldumpUserSidecarPath returns the path JobBackupMysqldumpUser writes and
// ReadMysqldumpUser/replayReseedMysqldumpUserSidecar read: the mysqldump
// --system=user sidecar produced alongside backupfile when
// backup-split-mysql-user is enabled.
func mysqldumpUserSidecarPath(backupfile string) string {
	return filepath.Join(filepath.Dir(backupfile), "mysql.users.sql.gz")
}

// hasMysqldumpUserSidecar reports whether the mysql.users.sql.gz sidecar
// exists next to backupfile, without opening or reading it -- a cheap
// existence probe for preflight messaging
// (assessLogicalReseedUserRestoreAvailability), reusing the exact path
// ReadMysqldumpUser/replayReseedMysqldumpUserSidecar consult at restore time
// so preflight and actual restore never disagree about where to look.
func hasMysqldumpUserSidecar(backupfile string) (bool, error) {
	_, err := os.Stat(mysqldumpUserSidecarPath(backupfile))
	if err == nil {
		return true, nil
	}
	if os.IsNotExist(err) {
		return false, nil
	}
	return false, err
}

// gzipFileReadCloser closes both the gzip reader and the underlying file it
// wraps -- gzip.Reader.Close (pgzip included) only closes the gzip stream,
// never the io.Reader it was built from, so ReadMysqldumpUser's caller needs
// a single Close that accounts for both or the underlying *os.File leaks.
type gzipFileReadCloser struct {
	*gzip.Reader
	file *os.File
}

func (g *gzipFileReadCloser) Close() error {
	gzErr := g.Reader.Close()
	fileErr := g.file.Close()
	if gzErr != nil {
		return gzErr
	}
	return fileErr
}

// ReadMysqldumpUser returns the decompressed mysql.users.sql.gz sidecar next
// to backupfile. A missing directory or sidecar file is reported as an error
// wrapping os.ErrNotExist so replayReseedMysqldumpUserSidecar can tell "no
// sidecar available" (a tolerated no-op) apart from a genuine I/O failure.
// The returned io.ReadCloser owns both the gzip reader and the underlying
// file; the caller must Close it.
func (server *ServerMonitor) ReadMysqldumpUser(backupfile string) (io.ReadCloser, error) {
	cluster := server.ClusterGroup
	var err error

	dir := filepath.Dir(backupfile)
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		return nil, fmt.Errorf("%w: directory %s does not exist", os.ErrNotExist, dir)
	}

	userpath := mysqldumpUserSidecarPath(backupfile)
	if _, err := os.Stat(userpath); os.IsNotExist(err) {
		return nil, fmt.Errorf("%w: file %s does not exist", os.ErrNotExist, userpath)
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Opening mysql.user file %s", userpath)

	gzfile, err := os.Open(userpath)
	if err != nil {
		return nil, fmt.Errorf("[%s] Failed opening mysql.user file in backup server for reseed:  %s ", server.URL, err)
	}

	// Use configurable parallel blocks for better performance
	// For restore operations, use higher default (16) for speed, matching original behavior
	parallelBlocks := cluster.getSanitizedParallelBlocks(config.ConstLogModTask)
	bufferSize := cluster.getSanitizedDecompressBufferSize(config.ConstLogModTask)
	fz, err := gzip.NewReaderN(gzfile, bufferSize, parallelBlocks)
	if err != nil {
		gzfile.Close()
		return nil, fmt.Errorf("[%s] Failed to unzip backup file in backup server for reseed:  %s ", server.URL, err)
	}

	return &gzipFileReadCloser{Reader: fz, file: gzfile}, nil
}

// JobReseedBackupScript will execute the backup load script
// The script will be executed with the following parameters:
// 1. Server Host
// 2. Master Host
// 2. Server Port
// 2. Master Port
// 3. User
// 4. Password
// 5. Cluster Name
func (server *ServerMonitor) JobReseedBackupScript() error {
	cluster := server.ClusterGroup
	defer server.SetInReseedBackup("")
	start := time.Now()
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Logical restore (script) started at %s for: %s", start.Format(time.RFC3339), server.URL)

	master := cluster.GetMaster()
	if master == nil {
		err := fmt.Errorf("No master found. Cancel backup reseeding %s", server.URL)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "%v", err)
		return err
	}
	cmd := exec.Command(cluster.Conf.BackupLoadScript, misc.Unbracket(server.Host), misc.Unbracket(master.Host), server.Port, master.Port, cluster.GetDbUser(), cluster.GetDbPass(), cluster.Name)

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Command backup load script: %s", strings.Replace(cmd.String(), "="+cluster.GetDbPass(), "=XXXX", 1))

	stdoutIn, _ := cmd.StdoutPipe()
	stderrIn, _ := cmd.StderrPipe()
	if err := cmd.Start(); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "My reload script start failed: %s", err)
		return err
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		server.copyLogs(stdoutIn, config.ConstLogModBackupStream, config.LvlDbg)
	}()
	go func() {
		defer wg.Done()
		server.copyLogs(stderrIn, config.ConstLogModBackupStream, config.LvlDbg)
	}()
	wg.Wait()
	if err := cmd.Wait(); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "My reload script: %s", err)
		return err
	}
	elapsed := time.Since(start).Round(time.Second)
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Finish logical restore (script) in %s (started at %s) for: %s", elapsed, start.Format(time.RFC3339), server.URL)
	return nil
}

// GetMyBackupDirectoryPath returns this server's backup output directory
// without creating it on disk. Use GetMyBackupDirectory when the directory
// needs to exist, e.g. before writing a backup file.
func (server *ServerMonitor) GetMyBackupDirectoryPath() string {
	return server.ClusterGroup.backupDirectoryPathOf(server.Host, server.Port)
}

// backupDirectoryPathOf is the backup directory of the server of this host and port, monitored or not.
func (cluster *Cluster) backupDirectoryPathOf(host, port string) string {
	return cluster.Conf.WorkingDir + "/" + config.ConstStreamingSubDir + "/" + cluster.Name + "/" + host + "_" + port + "/"
}

func (server *ServerMonitor) GetMyBackupDirectory() string {
	cluster := server.ClusterGroup
	s3dir := server.GetMyBackupDirectoryPath()

	if _, err := os.Stat(s3dir); os.IsNotExist(err) {
		mode := os.FileMode(os.ModePerm)
		if cluster.Conf.BackupEncryption {
			// Encrypted backup jobs use a short plaintext staging period, so
			// their directories must not be group/world readable.
			mode = 0700
		}
		err := os.MkdirAll(s3dir, mode)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Create backup path failed: %s: %s", s3dir, err)
		}
	}

	if cluster.Conf.BackupEncryption {
		cluster.cleanupStaleEncryptionArtifacts()
		cluster.tightenBackupDirectoryPermissionsOnce(s3dir)
	}

	return s3dir

}

// JobBackupScript execute a backup script
// The script must be able to handle the following parameters:
// 1. DB Server Host
// 2. Master Host
// 3. DB Server Port
// 4. Master Port
// 5. DB User
// 6. DB Password
// 7. Cluster Name
// 8. Destination File Path
func (server *ServerMonitor) JobBackupScript(destination string) error {
	var err error
	cluster := server.ClusterGroup

	master := cluster.GetMaster()
	if master == nil {
		return fmt.Errorf("No master found. Cancel backup script on %s", server.URL)
	}
	scriptCmd := exec.Command(cluster.Conf.BackupSaveScript, server.Host, master.Host, server.Port, master.Port, cluster.GetDbUser(), cluster.GetDbPass(), cluster.Name, destination)
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Command: %s", strings.Replace(scriptCmd.String(), cluster.GetDbPass(), "XXXX", -1))
	stdoutIn, _ := scriptCmd.StdoutPipe()
	stderrIn, _ := scriptCmd.StderrPipe()
	scriptCmd.Start()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		server.copyLogs(stdoutIn, config.ConstLogModBackupStream, config.LvlDbg)
	}()
	go func() {
		defer wg.Done()
		server.copyLogs(stderrIn, config.ConstLogModBackupStream, config.LvlDbg)
	}()

	wg.Wait()

	if err = scriptCmd.Wait(); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Backup script error: %s", err)
		return err
	}
	return err
}

// getBackupRegexPatterns returns appropriate regex patterns based on DB version
func (server *ServerMonitor) getBackupRegexPatterns() (*regexp.Regexp, *regexp.Regexp) {
	// A MariaDB client older than 11 names the connection: CHANGE MASTER '' TO (a dump
	// run by dbjobs with the DB node's own client, srv_job_backup_remote.go)
	binlogRegex := regexp.MustCompile(`CHANGE MASTER (?:'[^']*' )?TO MASTER_LOG_FILE='(.+)', MASTER_LOG_POS=(\d+)`)
	gtidRegex := regexp.MustCompile(`SET GLOBAL gtid_slave_pos='(.+)'`)

	if server.DBVersion.IsMySQLOrPerconaGreater84() {
		// The dump client is not necessarily the server's own: the MariaDB mysqldump repman
		// ships still writes the legacy CHANGE MASTER TO MASTER_LOG_* header against an 8.4
		// server, while a MySQL 8.4 client writes CHANGE REPLICATION SOURCE TO SOURCE_LOG_*.
		// Accept both, or the binlog position of the dump is never found.
		binlogRegex = regexp.MustCompile(`CHANGE (?:REPLICATION SOURCE|MASTER) TO (?:SOURCE|MASTER)_LOG_FILE='(.+)', (?:SOURCE|MASTER)_LOG_POS=(\d+)`)
	}
	if server.DBVersion.IsMySQLOrPerconaGreater57() {
		// A MySQL 8 client writes GTID_PURGED=/*!80000 '+'*/ '<set>': the '+' (append to
		// the purged set on restore) is not the set, and a set never starts with '+'
		gtidRegex = regexp.MustCompile(`GTID_PURGED\s*=\s*(?:/\*![0-9]*\s*'\+'\*/\s*)?(?:/\*![0-9]*\s*'([^'+][^']*)'\*/|'([^'+][^']*)')`)
	}

	return binlogRegex, gtidRegex
}

func (server *ServerMonitor) shouldParseDumpBinlogGTID() (bool, bool) {
	parseBinlog := true
	parseGTID := server.IsMariaDB() || server.DBVersion.IsMySQLOrPerconaGreater57()
	server.backupMetaMutex.Lock()
	meta := server.LastBackupMeta.Logical
	hasBinlog := meta != nil && meta.BinLogFileName != ""
	hasGTID := meta != nil && meta.BinLogGtid != ""
	server.backupMetaMutex.Unlock()
	if hasBinlog {
		parseBinlog = false
	}
	if hasGTID {
		parseGTID = false
	}
	return parseBinlog, parseGTID
}

// createGzipWriter creates a gzip writer with configurable compression
func (cluster *Cluster) createGzipWriter(filePath string, logModule int) (*os.File, *gzip.Writer, error) {
	f, err := os.Create(filePath)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, logModule, config.LvlErr,
			"Error creating file %s: %s", filePath, err.Error())
		return nil, nil, err
	}

	compressionLevel := cluster.getSanitizedCompressionLevel(logModule)
	gw, err := gzip.NewWriterLevel(f, compressionLevel)
	if err != nil {
		f.Close()
		cluster.LogModulePrintf(cluster.Conf.Verbose, logModule, config.LvlErr,
			"Error creating gzip writer: %s", err.Error())
		return nil, nil, err
	}

	return f, gw, nil
}

// spawnLogCopier spawns a goroutine to copy logs from reader to cluster logs
func (server *ServerMonitor) spawnLogCopier(wg *sync.WaitGroup, r io.Reader, module int, level string) {
	server.spawnLogCopierHook(wg, r, module, level, nil)
}

// spawnLogCopierHook is spawnLogCopier with a per-line observer (nil for none), used by
// the dump to feed its live progress from the verbose stream without a second reader.
func (server *ServerMonitor) spawnLogCopierHook(wg *sync.WaitGroup, r io.Reader, module int, level string, observe func(string)) {
	wg.Add(1)
	go func() {
		defer wg.Done()
		server.copyLogsHook(r, module, level, observe)
	}()
}

// drainErrorChannel drains all errors from a channel and combines them
func drainErrorChannel(errCh <-chan error) error {
	var combinedErr error
	for err := range errCh {
		if err != nil {
			combinedErr = errors.Join(combinedErr, err)
		}
	}
	return combinedErr
}

type splitDumpPipeline struct {
	teeWriter  io.Writer
	errCh      chan error
	pipeWriter *io.PipeWriter
	wg         *sync.WaitGroup
}

type fallbackWriter struct {
	primary  io.Writer
	fallback io.Writer
	failed   atomic.Bool
}

func (w *fallbackWriter) Write(p []byte) (int, error) {
	if w.failed.Load() {
		return w.fallback.Write(p)
	}
	if w.primary == nil {
		return w.fallback.Write(p)
	}
	n, err := w.primary.Write(p)
	if err != nil {
		w.failed.Store(true)
		return w.fallback.Write(p)
	}
	return n, nil
}

// setupSplitDumpPipeline sets up the splitdump processing pipeline
func (server *ServerMonitor) setupSplitDumpPipeline(
	ctx context.Context,
	outputDir string,
	allowRotate bool,
	cancel context.CancelFunc,
) *splitDumpPipeline {
	cluster := server.ClusterGroup

	splitDumpReader, splitDumpWriter := io.Pipe()
	splitDumpErrCh := make(chan error, 1)
	var splitDumpWG sync.WaitGroup
	splitDumpWG.Add(1)

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo,
		"Splitdump enabled for mysqldump output: %s", outputDir)

	// Splitdump processor goroutine
	go func() {
		defer splitDumpWG.Done()
		defer close(splitDumpErrCh)
		defer splitDumpReader.Close()
		stdoutR, stdoutW := io.Pipe()
		stderrR, stderrW := io.Pipe()

		var logWG sync.WaitGroup
		server.spawnLogCopier(&logWG, stdoutR, config.ConstLogModBackupStream, config.LvlDbg)
		server.spawnLogCopier(&logWG, stderrR, config.ConstLogModBackupStream, config.LvlDbg)

		err := cluster.SplitDumpWithCli(ctx, server, outputDir, allowRotate, splitDumpReader, stdoutW, stderrW)
		stdoutW.Close()
		stderrW.Close()
		logWG.Wait()

		if err != nil {
			splitDumpErrCh <- err
			cancel()
			_ = splitDumpWriter.CloseWithError(err)
		}
	}()

	teeWriter := splitDumpWriter

	return &splitDumpPipeline{
		teeWriter:  teeWriter,
		errCh:      splitDumpErrCh,
		pipeWriter: splitDumpWriter,
		wg:         &splitDumpWG,
	}
}

// backupStallWatchdog aborts a backup whose output has stopped accepting writes
// (a dead/hung backup volume). It samples a byte-progress counter every
// checkInterval; if the counter does not advance for stallTimeout, it invokes
// onStall and cancel() — which kills the dump + splitdump subprocesses and
// unblocks the pipe so the backup returns an error instead of hanging forever.
// It returns when done is closed (normal completion) or on stall. stallTimeout
// <= 0 disables it. Kept standalone so it is unit-testable without a DB or mount.
func backupStallWatchdog(done <-chan struct{}, cancel context.CancelFunc, progress *atomic.Int64, stallTimeout, checkInterval time.Duration, onStall func()) {
	if stallTimeout <= 0 {
		return
	}
	if checkInterval <= 0 {
		checkInterval = time.Second
	}
	ticker := time.NewTicker(checkInterval)
	defer ticker.Stop()

	last := progress.Load()
	var idle time.Duration
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
			cur := progress.Load()
			if cur != last {
				last = cur
				idle = 0
				continue
			}
			idle += checkInterval
			if idle >= stallTimeout {
				if onStall != nil {
					onStall()
				}
				cancel()
				return
			}
		}
	}
}

// backupStallLeakGrace is how long, after the stall watchdog has cancelled, we
// still wait for the backup's reader/pipeline goroutines to unwind before giving
// up on them. SIGKILL (from context cancel) frees a normal subprocess well within
// this window; a subprocess wedged in uninterruptible sleep (D-state) on a
// hard-hung mount never dies, so we stop waiting and leak it rather than hang the
// backup forever.
const backupStallLeakGrace = 60 * time.Second

// backupStallLeakGraceDuration is the configured leak grace (backup-write-stall-leak-grace),
// falling back to the backupStallLeakGrace default when unset (0 or negative) so an existing
// config keeps 60s. Exposed as a config key (T16) so a test can shrink it and an operator can
// tune it. See boundedWait.
func (cluster *Cluster) backupStallLeakGraceDuration() time.Duration {
	if cluster.Conf.BackupWriteStallLeakGrace > 0 {
		return time.Duration(cluster.Conf.BackupWriteStallLeakGrace) * time.Second
	}
	return backupStallLeakGrace
}

// boundedWait blocks until wg completes. If `fired` is signalled (the stall
// watchdog cancelled) and wg still hasn't completed after `grace`, it returns
// true — the goroutine is stuck (e.g. a subprocess in uninterruptible sleep on a
// hung mount that SIGKILL can't free) and must be treated as leaked so the caller
// can return instead of blocking indefinitely. Returns false on normal
// completion. The internal waiter goroutine leaks with wg only in the true case,
// which is exactly the unavoidable hard-hung-mount scenario.
func boundedWait(wg *sync.WaitGroup, fired <-chan struct{}, grace time.Duration) bool {
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
		return false
	case <-fired:
		select {
		case <-done:
			return false
		case <-time.After(grace):
			return true
		}
	}
}

func (server *ServerMonitor) JobBackupMysqldump(ctx context.Context, task, filename string, allowRotate bool) error {
	cluster := server.ClusterGroup
	var err error
	var bckConn *sqlx.DB
	if ctx == nil {
		ctx = context.Background()
	}

	// A dump run on the DB node blocks DDL there, around its dump client (srv_job_backup_remote.go)
	remote := server.LastBackupMeta.Logical != nil && server.LastBackupMeta.Logical.ExecRemote

	//Block DDL For Backup
	if !remote && server.MysqldumpLockDDL() {
		bckConn, err = server.GetNewDBConn()
		if err != nil {
			// the server down or refusing: no dump can be taken, the backup fails here (it used to
			// go on with a nil connection and panic, #2142)
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Error backup request: %s", err)
			return fmt.Errorf("cannot open the DDL lock connection on %s: %w", server.URL, err)
		}
		defer bckConn.Close()

		_, err = bckConn.Exec("BACKUP STAGE START")
		if err != nil {
			cluster.LogSQL("BACKUP STAGE START", err, server.URL, "JobBackupLogical", config.LvlWarn, "Failed SQL for server %s: %s ", server.URL, err)
		}
		_, err = bckConn.Exec("BACKUP STAGE BLOCK_DDL")
		if err != nil {
			cluster.LogSQL("BACKUP BLOCK_DDL", err, server.URL, "JobBackupLogical", config.LvlWarn, "Failed SQL for server %s: %s ", server.URL, err)
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Blocking DDL via BACKUP STAGE")
	}

	// Prepare regex patterns
	binlogRegex, gtidRegex := server.getBackupRegexPatterns()

	var bfile, bgtid string
	var bpos uint64

	dumpCtx, dumpCancel := context.WithCancel(ctx)
	defer dumpCancel()
	server.registerJobCancel(task, dumpCancel)
	defer server.clearJobCancel(task)
	if remote {
		// the dump runs on the DB node (srv_job_backup_remote.go)
		if err = server.jobBackupMysqldumpRemote(dumpCtx, task, filename, allowRotate, dumpCancel); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Error backup request: %s", err)
		}
		return err
	}
	dumpCmd := exec.CommandContext(dumpCtx, cluster.GetMysqlDumpPath(), cluster.GetMysqlBackupDumpOptions(server, server.JobGetDumpGtidParameter())...)

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Command: %s ", strings.Replace(dumpCmd.String(), "="+cluster.GetDbPass(), "=XXXX", -1))
	// Get the stdout pipe from the command
	stdout, err := dumpCmd.StdoutPipe()
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Error getting stdout pipe: %s", err)
		fmt.Println()
		return err
	}

	stderrIn, _ := dumpCmd.StderrPipe()

	// Setup output writer (gzip file or splitdump)
	var teeWriter io.Writer
	var splitDumpPipeline *splitDumpPipeline
	var f *os.File
	var gw *gzip.Writer

	if cluster.Conf.BackupMysqldumpSplitDump {
		splitDumpPipeline = server.setupSplitDumpPipeline(dumpCtx, filename, allowRotate, dumpCancel)
		teeWriter = &fallbackWriter{primary: splitDumpPipeline.teeWriter, fallback: io.Discard}
	} else {
		f, gw, err = cluster.createGzipWriter(filename, config.ConstLogModTask)
		if err != nil {
			return err
		}
		defer func() {
			if err := gw.Flush(); err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Error flushing gzip: %s", err.Error())
			}
			if err := gw.Close(); err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Error closing gzip: %s", err.Error())
			}
			f.Close()
		}()
		teeWriter = gw
	}

	// Start dump command
	if err := dumpCmd.Start(); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Error backup request: %s", err)
		if errors.Is(err, context.Canceled) && server.isJobCancelRequested(task) {
			return errors.Join(errJobCanceledByUser, err)
		}
		return err
	}

	// Process stdout stream
	teeReader := io.TeeReader(stdout, teeWriter)
	reader := bufio.NewReader(teeReader)
	buffer := make([]byte, cluster.Conf.SSTSendBuffer)
	errCh := make(chan error, 4)

	var wg sync.WaitGroup
	// The last lines of stderr go into the error of a failed dump, hence into the job's
	// result: what made it fail (e.g. "Column count of mysql.proc is wrong", which the
	// config-system-tables plugin reads, #2022), not only its exit status. Bounded (T18).
	stderrTail := newLineTail(5)
	// The verbose stream marks every table boundary: it feeds the schema level of the
	// live progress on its way to the log.
	server.spawnLogCopierHook(&wg, stderrIn, config.ConstLogModBackupStream, config.LvlDbg, func(line string) {
		stderrTail.add(line)
		if p := cluster.backupProgressFor(server, "logical"); p != nil {
			p.ObserveDumpLine(line)
		}
	})

	parseBinlog, parseGTID := server.shouldParseDumpBinlogGTID()
	parser := newDumpStreamParser(
		binlogRegex,
		gtidRegex,
		parseBinlog,
		parseGTID,
		func(file string, pos uint64) {
			server.backupMetaMutex.Lock()
			hasBinlog := server.LastBackupMeta.Logical != nil && server.LastBackupMeta.Logical.BinLogFileName != ""
			server.backupMetaMutex.Unlock()
			if hasBinlog {
				return
			}
			bfile = file
			bpos = pos
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo,
				"Binlog filename:%s, pos: %s", bfile, strconv.FormatUint(bpos, 10))
		},
		func(gtid string) {
			server.backupMetaMutex.Lock()
			hasGTID := server.LastBackupMeta.Logical != nil && server.LastBackupMeta.Logical.BinLogGtid != ""
			server.backupMetaMutex.Unlock()
			if hasGTID {
				return
			}
			bgtid = gtid
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo,
				"GTID:%s", bgtid)
		},
	)

	// A MySQL client writes the GTID_PURGED of several sources over several lines (one per
	// source): the lines reader joins them, as for a remote dump; the parser alone sees one line
	// at a time and records no GTID.
	positionLines := &dumpPositionLines{parser: parser}

	// Write-stall watchdog. A dead/hung backup output volume blocks the write
	// side of the pipe, which back-pressures this read loop; without this the
	// backup hangs forever and its deferred InLogicalBackup clear never runs
	// (the "STALLED pill that won't clear" incident). If no bytes flow for the
	// configured timeout, cancel the dump + splitdump subprocesses so the backup
	// fails cleanly and the caller's defers run. See
	// doc/implementation/cluster/BACKUP_DEAD_VOLUME_STALL.md.
	var bytesProgress atomic.Int64
	var stalled atomic.Bool
	stallDone := make(chan struct{})
	stallFired := make(chan struct{})
	if cluster.Conf.BackupWriteStallTimeout < 0 {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn,
			"backup-write-stall-timeout is negative (%d) — the write-stall watchdog is DISABLED; use 0 to disable intentionally, or a positive number of seconds to enable", cluster.Conf.BackupWriteStallTimeout)
	}
	stallTimeout := time.Duration(cluster.Conf.BackupWriteStallTimeout) * time.Second
	checkInterval := stallTimeout / 4
	if checkInterval < time.Second {
		checkInterval = time.Second
	}
	go backupStallWatchdog(stallDone, dumpCancel, &bytesProgress, stallTimeout, checkInterval, func() {
		stalled.Store(true)
		close(stallFired)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr,
			"Backup write stalled for %s with no output written (dead/hung backup volume?); aborting backup for %s", stallTimeout, server.URL)
	})

	// Main reading goroutine
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(errCh)
		errSent := false

		for {
			n, err := reader.Read(buffer)
			if err != nil && err != io.EOF {
				if !errSent {
					errCh <- fmt.Errorf("Error reading buffer: %w", err)
					errSent = true
				}
				break
			}
			if n == 0 {
				break
			}
			bytesProgress.Add(int64(n))
			if p := cluster.backupProgressFor(server, "logical"); p != nil {
				p.AddBytes(int64(n))
			}
			if parser.Enabled() {
				positionLines.Write(buffer[:n])
			}
		}

		positionLines.Flush()

		if splitDumpPipeline != nil {
			_ = splitDumpPipeline.pipeWriter.Close()
		}

		if err := dumpCmd.Wait(); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "mysqldump: %s", err)
			dumpErr := fmt.Errorf("mysqldump: %w", err)
			if tail := stderrTail.lines(); len(tail) > 0 {
				dumpErr = fmt.Errorf("mysqldump: %w | stderr: %s", err, strings.Join(tail, " / "))
			}
			select {
			case errCh <- dumpErr:
			default:
			}
		}
	}()

	// Bounded wait: normally block until the reader goroutine unwinds, but if the
	// watchdog cancelled and the subprocess is stuck in uninterruptible sleep
	// (D-state, a hard-hung NFS-style mount) SIGKILL cannot free it and this wait
	// would never return — so after backupStallLeakGrace give up, leak the stuck
	// goroutine, and return the stall error. Best-effort mitigation for the
	// hard-hung-mount case, not a hard guarantee — see BACKUP_DEAD_VOLUME_STALL.md.
	leaked := boundedWait(&wg, stallFired, cluster.backupStallLeakGraceDuration())
	close(stallDone) // stop the watchdog
	if leaked {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn,
			"Backup reader did not unwind %s after stall-cancel on %s (subprocess likely in uninterruptible sleep on a hung mount); leaking the stuck goroutine and returning stall error", backupStallLeakGrace, server.URL)
		return fmt.Errorf("backup aborted: no output written for %s (dead/hung backup volume; subprocess stuck and unkillable)", stallTimeout)
	}

	// Collect all errors
	var splitDumpErr, readErr error
	if splitDumpPipeline != nil {
		if boundedWait(splitDumpPipeline.wg, stallFired, backupStallLeakGrace) {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn,
				"Splitdump pipeline did not unwind %s after stall-cancel on %s (hung mount?); leaking and returning stall error", backupStallLeakGrace, server.URL)
			return fmt.Errorf("backup aborted: no output written for %s (dead/hung backup volume; splitdump stuck and unkillable)", stallTimeout)
		}
		splitDumpErr = drainErrorChannel(splitDumpPipeline.errCh)
		if splitDumpErr != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Splitdump error: %s", splitDumpErr)
		}
	}

	readErr = drainErrorChannel(errCh)
	combinedErr := errors.Join(splitDumpErr, readErr)

	// A watchdog-triggered stall cancels the same context as a user cancel, so
	// report it distinctly (and never as a user cancellation): surface a clear
	// stall error rather than the underlying "context canceled".
	if stalled.Load() {
		stallErr := fmt.Errorf("backup aborted: no output written for %s (dead/hung backup volume)", stallTimeout)
		if combinedErr != nil {
			return errors.Join(stallErr, combinedErr)
		}
		return stallErr
	}

	if combinedErr != nil {
		if errors.Is(combinedErr, context.Canceled) && server.isJobCancelRequested(task) {
			if cluster.Conf.BackupKeepUntilValid {
				if _, statErr := os.Stat(filename); statErr == nil {
					cancelPath := filename + ".canceled"
					if _, err := os.Stat(cancelPath); err == nil {
						cancelPath = fmt.Sprintf("%s.%d", cancelPath, time.Now().Unix())
					}
					if err := os.Rename(filename, cancelPath); err != nil {
						cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Failed to preserve canceled backup %s: %s", filename, err)
					} else {
						cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Preserved canceled backup at %s", cancelPath)
					}
				} else if !os.IsNotExist(statErr) {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Failed to inspect canceled backup %s: %s", filename, statErr)
				}
			}
			return errors.Join(errJobCanceledByUser, combinedErr)
		}
		return combinedErr
	}

	server.backupMetaMutex.Lock()
	if server.LastBackupMeta.Logical != nil {
		if server.LastBackupMeta.Logical.BinLogGtid == "" && bgtid != "" {
			server.LastBackupMeta.Logical.BinLogGtid = bgtid
		}
		if server.LastBackupMeta.Logical.BinLogFileName == "" && bfile != "" {
			server.LastBackupMeta.Logical.BinLogFileName = bfile
			server.LastBackupMeta.Logical.BinLogFilePos = bpos
		}
	}
	server.backupMetaMutex.Unlock()

	return err
}

// logicalBackupAccountsBlocker refuses a logical backup that dumps the server's accounts
// while some of them are hidden by skip_name_resolve: mariadb-dump runs SHOW CREATE USER
// on each account it lists and stops at the first one the server ignores (error 1133).
func (server *ServerMonitor) logicalBackupAccountsBlocker(logicalType string) error {
	cluster := server.ClusterGroup
	dumpsAccounts := cluster.Conf.BackupSplitMysqlUser ||
		(logicalType == config.ConstBackupLogicalTypeMysqldump && server.IsMariaDB() && strings.Contains(cluster.getDumpParameter(), "--system="))
	if !dumpsAccounts {
		return nil
	}
	hidden := server.AccountsIgnoredBySkipNameResolve()
	if len(hidden) == 0 {
		return nil
	}
	return fmt.Errorf("logical backup refused on %s: skip_name_resolve=ON makes the server ignore %d account(s) with a DNS host and the dump of the accounts stops on them (SHOW CREATE USER, error 1133): %s -- convert them to an IP, or to '%%' for an app account", server.URL, len(hidden), strings.Join(hidden, ", "))
}

// mysqldumpUserArgs is the --system=user dump of this server's accounts and grants, the
// one JobBackupMysqldumpUser writes as the users sidecar and replayMasterSystemUsers
// streams live from the master.
func (server *ServerMonitor) mysqldumpUserArgs() []string {
	args := append(server.ClusterGroup.GetDumpCredentials(server), server.GetSSLClientParam("client-dump")...)
	return append(args, "--insert-ignore", "--system=user")
}

func (server *ServerMonitor) JobBackupMysqldumpUser() error {
	cluster := server.ClusterGroup
	var err error

	dir := server.GetMyBackupDirectory()
	userpath := filepath.Join(dir, "mysql.users.sql.gz")

	dumpCmd := exec.Command(cluster.GetMysqlDumpPath(), server.mysqldumpUserArgs()...)

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Command: %s ", strings.Replace(dumpCmd.String(), "="+cluster.GetDbPass(), "=XXXX", -1))

	f, gw, err := cluster.createGzipWriter(userpath, config.ConstLogModTask)
	if err != nil {
		return err
	}

	// Buffer before gzip to improve compression
	bw := bufio.NewWriterSize(gw, 64*1024)
	defer func() {
		if err := bw.Flush(); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Error flushing buffer: %s", err.Error())
		}
		if err := gw.Close(); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Error closing gzip: %s", err.Error())
		}
		f.Close()
	}()

	dumpCmd.Stdout = gw
	stderrIn, _ := dumpCmd.StderrPipe()

	if err := dumpCmd.Start(); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Error backup request: %s", err)
		return err
	}

	var wg sync.WaitGroup
	server.spawnLogCopier(&wg, stderrIn, config.ConstLogModBackupStream, config.LvlDbg)
	wg.Wait()

	err = dumpCmd.Wait()
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "mysqldump: %s", err)
	}

	return err
}

// mydumper versions: trx-tables mode refuses a non-transactional table since
// mydumperTrxTablesRefusal, --no-trx-tables exists since mydumperNoTrxTablesOption.
const (
	mydumperTrxTablesRefusal  = "0.20.1"
	mydumperNoTrxTablesOption = "0.21.1"
)

// mydumperTrxTablesArgs adapts the backup-mydumper-options of a mydumper >= 0.18.1 backup and
// returns what it changed, for the log, and a warning when a configured option makes the backup
// fail.
//   - --less-locking and --trx-consistency-only are removed: mydumper 0.18.1 to 0.21 refuses them
//     as deprecated, 1.0 no longer knows them.
//   - From mydumper 0.20.1, MariaDB gets --trx-tables=0 when no trx-tables option is configured:
//     trx-tables mode is then the default and refuses a table that is not transactional, and the
//     system schema of every MariaDB has Aria tables. Before 0.20.1 nothing is added: trx-tables
//     is off by default there, and --trx-tables=0 would turn it on (a switch that takes no value).
//   - MySQL / Percona get nothing: mydumper's default applies.
//   - A trx-tables option configured is kept; the warning says when it fails the backup. From
//     0.20.1 the option takes its value as =value or as the next argument (--trx-tables 0).
func mydumperTrxTablesArgs(args []string, dumper *version.Version, mariadb bool) (updatedArgs []string, changes []string, warning string) {
	var removed []string
	trxOption, trxValue := "", "" // as configured, and as mydumper reads it
	for i, arg := range args {
		if arg == "--less-locking" || arg == "--trx-consistency-only" {
			removed = append(removed, arg)
			continue
		}
		if arg == "--trx-tables" || strings.HasPrefix(arg, "--trx-tables=") || arg == "--no-trx-tables" { // Check for both --trx-tables and --no-trx-tables to avoid conflicts
			trxOption, trxValue = arg, arg
			if arg == "--trx-tables" && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") && dumper.GreaterEqual(mydumperTrxTablesRefusal) {
				trxOption, trxValue = arg+" "+args[i+1], arg+"="+args[i+1]
			}
		}
		updatedArgs = append(updatedArgs, arg)
	}
	if len(removed) > 0 {
		changes = append(changes, strings.Join(removed, ", ")+" removed (refused by mydumper since 0.18.1)")
	}
	switch {
	case trxOption == "" && mariadb && dumper.GreaterEqual(mydumperTrxTablesRefusal):
		updatedArgs = append(updatedArgs, "--trx-tables=0")
		changes = append(changes, "--trx-tables=0 added (since mydumper "+mydumperTrxTablesRefusal+", the Aria system tables of MariaDB are dumped only with --trx-tables=0)")
	case trxOption == "--no-trx-tables" && !dumper.GreaterEqual(mydumperNoTrxTablesOption):
		fix := "use --trx-tables=0"
		if !dumper.GreaterEqual(mydumperTrxTablesRefusal) {
			fix = "remove it, trx-tables is off by default before mydumper " + mydumperTrxTablesRefusal
		}
		warning = "backup-mydumper-options sets --no-trx-tables, an option mydumper knows only since " + mydumperNoTrxTablesOption + ": the backup will fail; " + fix
	case mariadb && dumper.GreaterEqual(mydumperTrxTablesRefusal) && mydumperTrxTablesOn(trxValue):
		warning = "backup-mydumper-options sets " + trxOption + ": since mydumper " + mydumperTrxTablesRefusal + " the Aria system tables of MariaDB are refused in trx-tables mode, the backup will fail; remove it or use --trx-tables=0"
	}
	return updatedArgs, changes, warning
}

// mydumperTrxTablesOn reports whether a trx-tables option turns trx-tables mode on, read as mydumper
// reads it (mydumper_arguments.c: trx_tables=atoi(value), 1 without a value): --trx-tables alone, or
// a value whose atoi() is not 0, one optional sign then digits (1, 2, 01, 1x, -1). Any other value
// is 0, words included: =false, =no, =off, =true and = turn it off.
func mydumperTrxTablesOn(option string) bool {
	if option == "--trx-tables" {
		return true
	}
	value, ok := strings.CutPrefix(option, "--trx-tables=")
	if !ok {
		return false
	}
	if strings.HasPrefix(value, "-") || strings.HasPrefix(value, "+") {
		value = value[1:]
	}
	digits := len(value) - len(strings.TrimLeft(value, "0123456789"))
	return strings.Trim(value[:digits], "0") != ""
}

func (server *ServerMonitor) JobBackupMyDumper(ctx context.Context, outputdir string) error {
	cluster := server.ClusterGroup
	var err error
	var bckConn *sqlx.DB

	// Mydumper is fine with split user since we can
	server.LastBackupMeta.Logical.SplitUser = true

	dumper := cluster.VersionsMap.Get("mydumper")
	if dumper == nil {
		if err = cluster.RefreshMyDumperVersion(); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Error getting MyDumper version: %s", err)
			return err
		} else {
			dumper = cluster.VersionsMap.Get("mydumper")
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "MyDumper version: %s", dumper.ToString())
		}
	}

	if server.IsMariaDB() && server.DBVersion.GreaterEqual("10.7") && dumper.LowerEqual("0.10.1") {
		cluster.SetState("WARN0133", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0133"], dumper.ToString()), ErrFrom: "JOB"})
		return fmt.Errorf("MyDumper version %s is not compatible with MariaDB 10.7", dumper.ToString())
	}

	//Block DDL For Backup
	if server.IsMariaDB() && server.DBVersion.GreaterEqual("10.4") && dumper.Lower("0.12.3") && cluster.Conf.BackupLockDDL {
		bckConn, err = server.GetNewDBConn()
		if err != nil {
			// no connection: the backup fails here, never on a nil connection (#2142)
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Error backup request: %s", err)
			return fmt.Errorf("cannot open the DDL lock connection on %s: %w", server.URL, err)
		}
		defer bckConn.Close()

		_, err = bckConn.Exec("BACKUP STAGE START")
		if err != nil {
			cluster.LogSQL("BACKUP STAGE START", err, server.URL, "JobBackupLogical", config.LvlWarn, "Failed SQL for server %s: %s ", server.URL, err)
		}
		_, err = bckConn.Exec("BACKUP STAGE BLOCK_DDL")
		if err != nil {
			cluster.LogSQL("BACKUP BLOCK_DDL", err, server.URL, "JobBackupLogical", config.LvlWarn, "Failed SQL for server %s: %s ", server.URL, err)
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Blocking DDL via BACKUP STAGE")
	}

	threads := strconv.Itoa(cluster.Conf.BackupLogicalDumpThreads)
	myargs := cluster.GetMyDumperCompatibleOptions()

	// Handle deprecated flags for mydumper >= 0.18.1
	if dumper.GreaterEqual("0.18.1") {
		var changes []string
		var warning string
		myargs, changes, warning = mydumperTrxTablesArgs(myargs, dumper, server.IsMariaDB())
		if len(changes) > 0 {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "mydumper %s on %s: backup-mydumper-options adapted: %s", dumper.ToString(), server.URL, strings.Join(changes, "; "))
		}
		if warning != "" {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "mydumper %s on %s: %s", dumper.ToString(), server.URL, warning)
		}
	}

	if dumper.GreaterEqual("0.15.3") && !slices.Contains(myargs, "--clear") {
		myargs = append(myargs, "--clear")
	}
	myargs = append(myargs, "--outputdir", outputdir, "--threads", threads, "--host", misc.Unbracket(server.Host), "--port", server.Port, "--user", cluster.GetDbUser(), "--password", cluster.GetDbPass())

	if cluster.Conf.BackupMyDumperRegex != "" {
		myargs = append(myargs, "--regex", cluster.Conf.BackupMyDumperRegex)
	}

	// #2249: run mydumper under the same write-stall watchdog as the mysqldump path and the direct
	// reseed (T2: reuse backupStallWatchdog). mydumper writes to outputdir on a mount that can die
	// (writes fail ENOTCONN); it then hangs on its own pipes with nothing waiting on FUSE, so a plain
	// exec.Command + Wait() would block forever, holding the backup slot (WARN0175) and blocking every
	// later backup. The watchdog kills it when the output folder stops growing for
	// backup-write-stall-timeout.
	if ctx == nil { // context.WithCancel panics on a nil parent; JobBackupMysqldump guards it the same way
		ctx = context.Background()
	}
	dumpCtx, dumpCancel := context.WithCancel(ctx)
	defer dumpCancel()
	dumpCmd := exec.CommandContext(dumpCtx, cluster.GetMyDumperPath(), myargs...)

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "%s", strings.Replace(dumpCmd.String(), "="+cluster.GetDbPass(), "=XXXX", 1))
	stdoutIn, _ := dumpCmd.StdoutPipe()
	stderrIn, _ := dumpCmd.StderrPipe()
	if err = dumpCmd.Start(); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Error starting mydumper: %s", err)
		return err
	}

	if cluster.Conf.BackupWriteStallTimeout < 0 {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn,
			"backup-write-stall-timeout is negative (%d) — the mydumper write-stall watchdog is DISABLED; use 0 to disable intentionally, or a positive number of seconds to enable", cluster.Conf.BackupWriteStallTimeout)
	}
	stallTimeout := time.Duration(cluster.Conf.BackupWriteStallTimeout) * time.Second
	checkInterval := stallTimeout / 4
	if checkInterval < time.Second {
		checkInterval = time.Second
	}
	var folderBytes atomic.Int64
	var stalled atomic.Bool
	stallDone := make(chan struct{})
	stallFired := make(chan struct{})
	stallErr := fmt.Errorf("mydumper backup of %s stalled: no output growth for %s, aborted (hung backup volume?)", server.URL, stallTimeout)
	// mydumper writes the dump files itself (no stream to count), so the progress the watchdog
	// watches is the output folder's total size, polled. A stat that hangs on a dead mount freezes
	// the counter — which is itself the stall the watchdog then fires on — and leaks this one poller
	// goroutine stuck in dirBytes: bounded (one per stalled backup) and the deliberate price of not
	// blocking the monitor (F2), never unbounded growth (F3/F4). Called inline so a hung walk cannot
	// pile up overlapping walks. Note: the watchdog fires from the start, so backup-write-stall-timeout
	// must exceed mydumper's quiet startup (lock wait, metadata, chunk planning before the first file).
	if stallTimeout > 0 {
		go func() {
			t := time.NewTicker(checkInterval)
			defer t.Stop()
			for {
				select {
				case <-stallDone:
					return
				case <-t.C:
					folderBytes.Store(dirBytes(outputdir))
				}
			}
		}()
		go backupStallWatchdog(stallDone, dumpCancel, &folderBytes, stallTimeout, checkInterval, func() {
			stalled.Store(true)
			close(stallFired)
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr,
				"mydumper write stalled for %s with no output growth in %s (dead/hung backup volume?); aborting backup for %s", stallTimeout, outputdir, server.URL)
		})
	}

	var wg sync.WaitGroup
	var valid bool = true
	wg.Add(2)
	go func() {
		defer wg.Done()
		server.myDumperCopyLogs(stdoutIn, config.ConstLogModBackupStream, config.LvlDbg)
	}()
	go func() {
		defer wg.Done()
		valid = server.myDumperCopyLogs(stderrIn, config.ConstLogModBackupStream, config.LvlDbg)
	}()
	// Bound the wait: once the watchdog has cancelled, if mydumper is wedged in uninterruptible sleep
	// on a hard-hung mount (SIGKILL can't free it, its pipes never EOF), stop waiting and treat it as
	// leaked rather than hang the backup slot forever — as the mysqldump path does (boundedWait).
	if stallTimeout > 0 {
		if boundedWait(&wg, stallFired, cluster.backupStallLeakGraceDuration()) {
			// Leaked, as the mysqldump path: a process wedged on a hard-hung mount that SIGKILL
			// cannot free means dumpCmd.Wait() is never called and a zombie remains until the mount
			// recovers — better than hanging the backup slot forever.
			close(stallDone)
			return stallErr
		}
	} else {
		wg.Wait()
	}
	close(stallDone)
	if err = dumpCmd.Wait(); err != nil {
		if stalled.Load() {
			return stallErr
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Error mydumper:  %s", err)
		return err
	}
	if !valid {
		return fmt.Errorf("mydumper reported errors in output")
	}

	if e2 := cluster.JobParseMyDumperMeta(server.LastBackupMeta.Logical); e2 != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Error parsing mydumper metadata: %s", e2.Error())
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Success backup data via mydumper. Setting logical cookie")
	server.SetBackupLogicalCookie(config.ConstBackupLogicalTypeMydumper)

	return err
}

func (server *ServerMonitor) JobBackupDumpling(outputdir string) error {
	var err error
	cluster := server.ClusterGroup

	conf := dumplingext.DefaultConfig()
	conf.Database = ""
	conf.Host = misc.Unbracket(server.Host)
	conf.User = cluster.GetDbUser()
	conf.Port, _ = strconv.Atoi(server.Port)
	conf.Password = cluster.GetDbPass()

	conf.Threads = cluster.Conf.BackupLogicalDumpThreads
	conf.FileSize = 1000
	conf.StatementSize = dumplingext.UnspecifiedSize
	conf.OutputDirPath = outputdir
	conf.Consistency = "flush"
	conf.NoViews = true
	conf.StatusAddr = ":8281"
	conf.Rows = dumplingext.UnspecifiedSize
	conf.Where = ""
	conf.EscapeBackslash = true
	conf.LogLevel = config.LvlInfo

	err = dumplingext.Dump(conf)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Dumpling %s", err)
		return err
	}

	return err
}

func (server *ServerMonitor) JobBackupRiver() error {
	var err error
	cluster := server.ClusterGroup

	cfg := new(river.Config)
	cfg.MyHost = server.URL
	cfg.MyUser = server.User
	cfg.MyPassword = server.Pass
	cfg.MyFlavor = server.DBVersion.Flavor
	cfg.MyVersion = server.DBVersion

	//	cfg.ESAddr = *es_addr
	cfg.StatAddr = "127.0.0.1:12800"
	cfg.DumpServerID = 1001

	cfg.DumpPath = cluster.Conf.WorkingDir + "/" + cluster.Name + "/river"
	cfg.DumpExec = cluster.GetMysqlDumpPath()
	cfg.DumpOnly = true
	cfg.DumpInit = true
	cfg.BatchMode = "CSV"
	cfg.BatchSize = 100000
	cfg.BatchTimeOut = 1
	cfg.DataDir = cluster.Conf.WorkingDir + "/" + cluster.Name + "/river"

	os.RemoveAll(cfg.DumpPath)
	server.LastBackupMeta.Logical.Dest = cfg.DumpPath

	//cfg.Sources = []river.SourceConfig{river.SourceConfig{Schema: "test", Tables: []string{"test", "[*]"}}}
	cfg.Sources = []river.SourceConfig{river.SourceConfig{Schema: "test", Tables: []string{"City"}}}

	_, err = river.NewRiver(cfg)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Error river backup: %s", err)
	}

	return err
}

func (server *ServerMonitor) JobBackupLogical(ctx context.Context) error {
	return server.JobBackupLogicalWithOptions(ctx, BackupRunOptions{})
}

func (server *ServerMonitor) JobBackupLogicalWithOptions(ctx context.Context, opts BackupRunOptions) (err error) {
	if server == nil {
		return errors.New("No server defined")
	}
	defer server.ClusterGroup.recoverBackupPanic("Logical backup of "+server.URL, &err)
	if ctx == nil {
		ctx = context.Background()
	}

	cluster := server.ClusterGroup
	// the tool of this backup: the cluster's, or pg_dumpall in the jobs sidecar for a
	// PostgreSQL server (srv_job_postgres.go) -- one path for every tool
	logicalType := server.logicalBackupType()
	if err := cluster.preflightBackupEncryptionKey(); err != nil {
		return err
	}
	if err := cluster.backupFolderMoving(); err != nil {
		return err
	}
	if err := cluster.snapbackLock(server.URL); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Logical backup of %s refused: %s", server.URL, err)
		return err
	}

	resticEnabled := server.shouldRunRestic(opts)
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Request logical backup %s for: %s", logicalType, server.URL)
	if server.IsDown() {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Logical backup aborted: server %s is down (state=%s)", server.URL, server.State)
		return errors.New("Can't backup when server down")
	}

	// mysqldump runs on the DB node when scheduler-jobs-exec-remote lists it (#1628)
	execRemote := logicalType == config.ConstBackupLogicalTypeMysqldump && server.mysqldumpExecRemote()

	switch logicalType {
	case config.ConstBackupLogicalTypeMysqldump:
		if execRemote {
			break // the dump client of the DB node is used
		}
		if _, err := os.Stat(cluster.GetMysqlDumpPath()); os.IsNotExist(err) {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "File does not exist %s", cluster.GetMysqlDumpPath())
			return err
		}
	case config.ConstBackupLogicalTypeMydumper:
		if _, err := os.Stat(cluster.GetMyDumperPath()); os.IsNotExist(err) {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "File does not exist %s", cluster.GetMyDumperPath())
			return err
		}
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Logical backup acquiring slot for: %s (semaphore=%v)", server.URL, cluster.ServerGlobals != nil && cluster.ServerGlobals.BackupSemaphore != nil)
	if !cluster.waitForBackupSlot() {
		return errors.New("backup canceled: cluster shutting down")
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Logical backup slot acquired for: %s", server.URL)

	var waited bool
	for cluster.IsInBackup() {
		waited = true
		cluster.SetState("WARN0110", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(cluster.GetErrorList()["WARN0110"], "Logical", logicalType, server.URL), ErrFrom: "JOB", ServerUrl: server.URL})
		time.Sleep(1 * time.Second)
	}

	// an on-demand verification reading the previous backup of server: its file is rewritten
	server.startLogicalBackupAfterVerification()
	defer cluster.SetInLogicalBackupState(false)
	// Live progress (cluster_backup_progress.go): level running now, bytes as the dump
	// writes, schema as the verbose stream crosses tables; the per-table speeds are
	// emitted when the dump ends.
	progress := cluster.StartBackupProgress(server, "logical", logicalType)
	defer func() {
		progress.FinishTables(time.Now())
		cluster.emitBackupTableRates(server, progress)
		cluster.EndBackupProgress(progress)
	}()
	cluster.SetState("WARN0175", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0175"], logicalType, server.URL), ErrFrom: "JOB", ServerUrl: server.URL})

	if waited {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Resuming logical backup %s after waiting for previous backup to finish for: %s", logicalType, server.URL)
	}

	waited = false
	// Wait for logs job to finish to prevent conflicts with backup metadata updates
	for server.IsInSlowQueryCapture {
		if !waited {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Waiting for logs job to finish before starting backup on %s", server.URL)
			waited = true
		}
		time.Sleep(1 * time.Second)
	}

	// CRITICAL FIX: Set Restic flag AFTER validation passes to prevent orphaned flags
	// The defer clears InLogicalBackup immediately on return, but Restic backup
	// runs async. We must set InResticLogicalBackup NOW to maintain lock continuity.
	resticScheduled := false
	if resticEnabled {
		// Set Restic flag now to ensure atomic transition (no gap where IsInBackup() = false)
		cluster.SetInResticLogicalBackupState(true)
		defer func() {
			if !resticScheduled {
				cluster.SetInResticLogicalBackupState(false)
			}
		}()
	}

	start := time.Now()
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Logical backup %s started at %s for: %s", logicalType, start.Format(time.RFC3339), server.URL)
	var prevId int64
	if prev := cluster.BackupMetaMap.GetPreviousBackup(logicalType, server.URL); prev != nil {
		prevId = prev.Id
	}

	// Check for previous backup size
	if cluster.Conf.BackupCheckFreeSpace {
		err = cluster.CheckEstimatedBackupSize("logical")
		if err != nil {
			return err
		}
	}

	// Remove from backup list, since the file will be replaced
	if !cluster.Conf.BackupKeepUntilValid {
		server.retireReplacedBackup(prevId)
	}

	server.LastBackupMeta.Logical = &backupmgr.BackupMetadata{
		Id:             start.Unix(),
		StartTime:      start,
		BackupMethod:   backupmgr.BackupMethodLogical,
		BackupTool:     logicalType,
		BackupStrategy: backupmgr.BackupStrategyFull,
		Source:         server.URL,
		Role:           server.backupRole(),
		Previous:       prevId,
		ResticEnabled:  resticEnabled,
	}
	server.ensureBackupSessionID(server.LastBackupMeta.Logical, backupmgr.BackupMethodLogical, start)
	server.LastBackupMeta.Logical.ExecRemote = execRemote

	cluster.BackupMetaMap.Set(server.LastBackupMeta.Logical.Id, server.LastBackupMeta.Logical)

	// Removing previous valid backup state and start
	server.DelBackupLogicalCookie()

	// The dump of the accounts (--system=all of a MariaDB mysqldump, or the users sidecar)
	// stops on the first account skip_name_resolve hides from the server: refuse before
	// anything runs, with the accounts in the job result (WARN0366 shows it, #2046).
	if err := server.logicalBackupAccountsBlocker(logicalType); err != nil {
		server.JobsUpdateStateRuntimeOnly(logicalType, err.Error(), 5, 1)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "%s", err)
		return err
	}

	if cluster.Conf.BackupSplitMysqlUser {
		server.LastBackupMeta.Logical.SplitUser = true
		err := server.JobBackupMysqldumpUser()
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Error mysqldump backup request: %s", err.Error())
			return err
		}
	}

	//Skip other type if using backup script
	if cluster.Conf.BackupSaveScript != "" {
		task := "script"
		filename := server.GetMyBackupDirectory() + "mysqldump.sql.gz"

		// Override backup tool and destination. With encryption on the
		// script writes to a ".partial" staging name (see
		// prepareBackupStaging).
		filename = cluster.prepareBackupStaging(filename)
		server.LastBackupMeta.Logical.BackupTool = task
		server.LastBackupMeta.Logical.Dest = filename

		// Record task for metadata check. No JobInsertTask call for this task,
		// so there is no DB row regardless of scheduler state.
		server.JobsUpdateStateRuntimeOnly(task, "", 1, 0)

		err = server.JobBackupScript(filename)
		if err == nil {
			server.JobsUpdateStateRuntimeOnly(task, "Backup completed", 3, 1)
			server.LastBackupMeta.Logical.Completed = true
			server.SetBackupLogicalCookie(task)
		} else {
			server.JobsUpdateStateRuntimeOnly(task, err.Error(), 5, 1)
		}
	} else {
		task := logicalType

		// JobInsertTask creates a DB row only when the scheduler is active; when
		// it's off every JobsUpdateState call below for this task run must go
		// through JobsUpdateStateRuntimeOnly instead, or Start/End are never
		// stamped anywhere (there is no DB row and no SQL UPDATE will run).
		// JobsUpdateStateRuntimeOnly never returns an error (it only touches
		// the in-memory cache), so it's wrapped here to match JobsUpdateState's
		// signature and let every call site below share one variable.
		updateJobState := server.JobsUpdateState
		// A remote dump in scheduler-jobs-mode=sql writes its row once its receiver is open
		// (runRemoteDumpJobsRow): the row then carries the receiver port for dbjobs.
		remoteRow := execRemote && cluster.Conf.SchedulerJobsMode != "api"
		if cluster.Conf.MonitorScheduler && !remoteRow {
			server.JobInsertTask(task, "0", cluster.Conf.MonitorAddress)
		} else if !cluster.Conf.MonitorScheduler {
			updateJobState = func(task, result string, state, done int) error {
				server.JobsUpdateStateRuntimeOnly(task, result, state, done)
				return nil
			}
			updateJobState(task, "", 0, 0)
		}

		//Change to switch since we only allow one type of backup (for now)
		switch logicalType {
		case config.ConstBackupLogicalTypeMysqldump:
			if !execRemote {
				// a local run: no dbjobs may take the remote dump cookie JobInsertTask set
				server.delTaskCookie(task)
			}
			filename, outputdir, dest, compressed := server.resolveMysqldumpDest(cluster.Conf.BackupMysqldumpSplitDump)
			oldV, _ := cluster.GetToolsVersion("client-dump")
			if oldV != nil {
				server.LastBackupMeta.Logical.BackupToolVersion = oldV.ToString()
			}
			// The producer writes to staging; the .old rotation below still
			// targets the published artifact names.
			stagedFile := cluster.prepareBackupStaging(filename)
			stagedDir := cluster.prepareBackupStaging(outputdir)
			server.LastBackupMeta.Logical.Dest = cluster.prepareBackupStaging(dest)
			server.LastBackupMeta.Logical.Compressed = compressed
			server.LastBackupMeta.Logical.SplitDump = cluster.Conf.BackupMysqldumpSplitDump
			if cluster.Conf.BackupKeepUntilValid {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Rename previous backup to .old")
				if cluster.Conf.BackupMysqldumpSplitDump {
					oldSrc := cluster.previousBackupArtifactPath(outputdir)
					if isEncryptedBackupArtifact(oldSrc) {
						cluster.renameBackupArtifactWithSidecar(oldSrc, oldSrc+".old")
					} else {
						exec.Command("mv", oldSrc, oldSrc+".old").Run()
					}
				} else {
					oldSrc := cluster.previousBackupArtifactPath(filename)
					if isEncryptedBackupArtifact(oldSrc) {
						cluster.renameBackupArtifactWithSidecar(oldSrc, oldSrc+".old")
					} else {
						exec.Command("mv", oldSrc, oldSrc+".old").Run()
					}
				}
			}

			allowRotate := cluster.Conf.BackupKeepUntilValid
			if cluster.Conf.BackupMysqldumpSplitDump {
				err = server.JobBackupMysqldump(ctx, task, stagedDir, allowRotate)
			} else {
				err = server.JobBackupMysqldump(ctx, task, stagedFile, allowRotate)
			}
			if err != nil {
				result := err.Error()
				if errors.Is(err, errJobCanceledByUser) {
					result = "cancelled by user"
				}
				if e2 := updateJobState(task, result, 5, 1); e2 != nil {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Task only updated in runtime. Error while writing to jobs table: %s", e2.Error())
				}
			} else {
				if remoteRow {
					// dbjobs already recorded the end of the dump on the row
				} else if e2 := updateJobState(task, "Backup completed", 3, 1); e2 != nil {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Task only updated in runtime. Error while writing to jobs table: %s", e2.Error())
				}
				checkPath := stagedFile
				if cluster.Conf.BackupMysqldumpSplitDump {
					checkPath = stagedDir
				}
				_, e3 := os.Stat(checkPath)
				if e3 == nil {
					server.LastBackupMeta.Logical.EndTime = time.Now()
					server.LastBackupMeta.Logical.GetSizeAndFileCount()
					server.LastBackupMeta.Logical.Completed = true
					server.SetBackupLogicalCookie(config.ConstBackupLogicalTypeMysqldump)
				}
			}
		case config.ConstBackupLogicalTypeDumpling:
			outputdir := server.GetMyBackupDirectory() + "dumpling"
			oldV, _ := cluster.GetToolsVersion("dumpling")
			if oldV != nil {
				server.LastBackupMeta.Logical.BackupToolVersion = oldV.ToString()
			}
			stagedDir := cluster.prepareBackupStaging(outputdir)
			server.LastBackupMeta.Logical.Dest = stagedDir
			if cluster.Conf.BackupKeepUntilValid {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Rename previous backup to .old")
				oldSrc := cluster.previousBackupArtifactPath(outputdir)
				if isEncryptedBackupArtifact(oldSrc) {
					cluster.renameBackupArtifactWithSidecar(oldSrc, oldSrc+".old")
				} else {
					exec.Command("mv", oldSrc, oldSrc+".old").Run()
				}
			}

			err = server.JobBackupDumpling(stagedDir + "/")
			if err != nil {
				if e2 := updateJobState(task, err.Error(), 5, 1); e2 != nil {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Task only updated in runtime. Error while writing to jobs table: %s", e2.Error())
				}
			} else {
				if e2 := updateJobState(task, "Backup completed", 3, 1); e2 != nil {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Task only updated in runtime. Error while writing to jobs table: %s", e2.Error())
				}
				_, e3 := os.Stat(stagedDir)
				if e3 == nil {
					server.LastBackupMeta.Logical.EndTime = time.Now()
					server.LastBackupMeta.Logical.GetSizeAndFileCount()
					server.LastBackupMeta.Logical.Completed = true
					server.SetBackupLogicalCookie(config.ConstBackupLogicalTypeDumpling)
				}
			}
		case config.ConstBackupLogicalTypeMydumper:
			outputdir := server.GetMyBackupDirectory() + "mydumper"
			oldV, _ := cluster.GetToolsVersion("mydumper")
			if oldV != nil {
				server.LastBackupMeta.Logical.BackupToolVersion = oldV.ToString()
			}
			stagedDir := cluster.prepareBackupStaging(outputdir)
			server.LastBackupMeta.Logical.Dest = stagedDir
			server.LastBackupMeta.Logical.Compressed = true
			if cluster.Conf.BackupKeepUntilValid {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Rename previous backup to .old")
				oldSrc := cluster.previousBackupArtifactPath(outputdir)
				if isEncryptedBackupArtifact(oldSrc) {
					cluster.renameBackupArtifactWithSidecar(oldSrc, oldSrc+".old")
				} else {
					exec.Command("mv", oldSrc, oldSrc+".old").Run()
				}
			}
			err = server.JobBackupMyDumper(ctx, stagedDir+"/")
			if err != nil {
				if e2 := updateJobState(task, err.Error(), 5, 1); e2 != nil {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Task only updated in runtime. Error while writing to jobs table: %s", e2.Error())
				}
			} else {
				if e2 := updateJobState(task, "Backup completed", 3, 1); e2 != nil {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Task only updated in runtime. Error while writing to jobs table: %s", e2.Error())
				}

				_, e3 := os.Stat(stagedDir)
				if e3 == nil {
					server.LastBackupMeta.Logical.EndTime = time.Now()
					server.LastBackupMeta.Logical.GetSizeAndFileCount()
					server.LastBackupMeta.Logical.Completed = true
					server.SetBackupLogicalCookie(config.ConstBackupLogicalTypeMydumper)
				}
			}
		case string(config.ConstTaskPgDump):
			// PostgreSQL: the jobs sidecar streams pg_dumpall to a receiver; this waits for it
			dest := server.PostgresBackupDest(task)
			server.LastBackupMeta.Logical.Dest = cluster.prepareBackupStaging(dest)
			server.LastBackupMeta.Logical.Compressed = true
			err = server.runPostgresStreamTask(ctx, task, server.LastBackupMeta.Logical.Dest)
			if err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Error pg_dumpall backup request: %s", err.Error())
				if e2 := updateJobState(task, err.Error(), 5, 1); e2 != nil {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Task only updated in runtime. Error while writing to jobs table: %s", e2.Error())
				}
			} else {
				if e2 := updateJobState(task, "Backup completed", 3, 1); e2 != nil {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Task only updated in runtime. Error while writing to jobs table: %s", e2.Error())
				}
				server.LastBackupMeta.Logical.EndTime = time.Now()
				server.LastBackupMeta.Logical.GetSizeAndFileCount()
				server.LastBackupMeta.Logical.StreamSize = progress.View().BytesDone // the next run's progress denominator
				server.LastBackupMeta.Logical.Completed = true
				server.SetBackupLogicalCookie(task)
			}
		case config.ConstBackupLogicalTypeRiver:
			//No change on river
			err = server.JobBackupRiver()
			if err != nil {
				if e2 := updateJobState(task, err.Error(), 5, 1); e2 != nil {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Task only updated in runtime. Error while writing to jobs table: %s", e2.Error())
				}
			} else {
				if e2 := updateJobState(task, "Backup completed", 3, 1); e2 != nil {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Task only updated in runtime. Error while writing to jobs table: %s", e2.Error())
				}
			}
		}
	}

	if err == nil {
		if encErr := server.finalizeBackupEncryption(server.LastBackupMeta.Logical, "logical"); encErr != nil {
			err = encErr
			server.reportBackupEncryptionFailure(server.LastBackupMeta.Logical, "logical", encErr)
		}
	}
	if err != nil {
		// A failed job never leaves its plaintext staging output behind.
		cluster.discardBackupStaging(server.LastBackupMeta.Logical)
	}

	backupMeta := server.LastBackupMeta.Logical
	server.WriteBackupMetadata(backupmgr.BackupMethodLogical)
	if err == nil {
		// backup-verification: in this backup's slot, before the archive push below can
		// remove the original (a rolled back backup is not completed, not verified)
		server.verifyBackupAfterBackup(backupMeta)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "[SUCCESS] Finish logical backup %s for: %s", logicalType, server.URL)
	} else {
		// the error carries the tool's last stderr lines: why the backup failed, not only its exit status
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "[ERROR] Finish logical backup %s for: %s: %s", logicalType, server.URL, err)
	}
	elapsed := time.Since(start).Round(time.Second)
	backupLogLevel := config.LvlInfo
	if err != nil {
		backupLogLevel = config.LvlWarn
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, backupLogLevel, "Logical backup %s completed in %s (started at %s) for: %s", logicalType, elapsed, start.Format(time.RFC3339), server.URL)

	// Create restic snapshot asynchronously and update metadata when complete
	backtype := "logical"

	// NOTE: InResticLogicalBackup flag already set at function start for atomic transition
	// No need to set it again here - it's already protecting the async operation
	if resticEnabled && err == nil {
		// a snapshot is the server's backup directory in time, whatever the backup (#2091):
		// the backup's own path is taken out of it to restore
		resticPath := server.GetMyBackupDirectory()
		resticScheduled = true
		server.BackupRestic(backupmgr.BackupMethodLogical, server.LastBackupMeta.Logical, resticPath, server.BuildResticTags(backtype, logicalType, server.LastBackupMeta.Logical)...)
	}

	// a failed backup is the caller's failure too: a seed or a staging refresh that takes a
	// backup first never goes on with that backup's partial output
	return err
}

func (server *ServerMonitor) copyLogs(r io.Reader, module int, level string) {
	server.copyLogsHook(r, module, level, nil)
}

func (server *ServerMonitor) copyLogsHook(r io.Reader, module int, level string, observe func(string)) {
	cluster := server.ClusterGroup
	// ReadLines reads r to its end, lines of any length: a bufio.Scanner stopped at a line over
	// 64 KB and left the child blocked on a pipe nobody read (#2537).
	misc.ReadLines(r, 0, func(line string, truncated bool) {
		//Remove empty lines
		if strings.TrimSpace(line) != "" {
			if truncated {
				line += " [line cut]"
			}
			if observe != nil {
				observe(line)
			}
			cluster.LogModulePrintf(cluster.Conf.Verbose, module, level, "[%s] %s", server.Name, line)
		}
	})
}

// fixedLogLevel logs every line of an output at one level (copyLogsTail).
func fixedLogLevel(level string) func(string) string {
	return func(string) string { return level }
}

// mysqlClientLineLevel is the level of a line the mysql/mariadb client writes while it loads
// a dump (copyLogsTail): its errors (ERROR <code> ... at line <n>) at ERROR, every other line
// at debug. A load whose connection dropped wrote only such errors, at debug, and no file nor
// state showed them (#2365).
func mysqlClientLineLevel(line string) string {
	if strings.HasPrefix(strings.TrimSpace(line), "ERROR ") {
		return config.LvlErr
	}
	return config.LvlDbg
}

// withoutClientForce removes --force (-f) from the mysql client options. With --force the
// client goes on after an error and exits 0: a load whose connection dropped at its first
// statement failed every statement after it, exited 0, and the reseed reported "completed"
// and started replication on a server that had loaded nothing (#2365). dropped reports
// whether the options had it.
func withoutClientForce(options []string) (kept []string, dropped bool) {
	kept = make([]string, 0, len(options))
	for _, o := range options {
		if o == "--force" || o == "-f" {
			dropped = true
			continue
		}
		kept = append(kept, o)
	}
	return kept, dropped
}

// copyLogsTail behaves like copyLogs (streams every non-empty line to the
// module log, at the level levelOf gives the line) and additionally keeps a
// bounded tail of at most maxLines of the most recent output, so a caller can
// fold a short excerpt into a returned error without an unbounded buffer (T18).
// Oldest lines are dropped by reslicing into a fresh backing array so they
// don't keep old strings alive.
func (server *ServerMonitor) copyLogsTail(r io.Reader, module int, levelOf func(line string) string, maxLines int) []string {
	cluster := server.ClusterGroup
	tail := make([]string, 0, maxLines)
	appendTail := func(line string) {
		if maxLines <= 0 {
			return
		}
		if len(tail) == maxLines {
			fresh := make([]string, maxLines-1, maxLines)
			copy(fresh, tail[1:])
			tail = fresh
		}
		tail = append(tail, line)
	}
	// Lines are cut at 4MiB (T18: bounded, but large enough that a long real
	// stderr line, e.g. one echoing back a big INSERT, is kept), and ReadLines
	// reads r to its end whatever the line lengths, so the child never blocks
	// on its next stderr write (#2537).
	const maxLineSize = 4 << 20
	err := misc.ReadLines(r, maxLineSize, func(line string, truncated bool) {
		if strings.TrimSpace(line) == "" {
			return
		}
		if truncated {
			line += " [line cut]"
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, module, levelOf(line), "[%s] %s", server.Name, line)
		appendTail(line)
	})
	// A read failure (not EOF) feeds the tail: it goes into the error
	// JobRejoinMysqldumpFromSource returns, and a silently truncated read
	// would hide the very diagnostic this helper exists to capture.
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, module, config.LvlWarn, "[%s] stderr read stopped early: %s", server.Name, err)
		appendTail(fmt.Sprintf("[stderr read stopped early: %s]", err))
	}
	return tail
}

func (server *ServerMonitor) copyLogsPrefix(r io.Reader, module int, level string, prefix ...string) {
	cluster := server.ClusterGroup
	// ReadLines reads r to its end, lines of any length (#2537).
	misc.ReadLines(r, 0, func(line string, truncated bool) {
		if truncated {
			line += " [line cut]"
		}
		found := false
		for _, p := range prefix {
			if strings.HasPrefix(line, p) {
				cluster.LogModulePrintf(cluster.Conf.Verbose, module, level, "[%s] %s", server.Name, strings.TrimPrefix(line, p))
				found = true
				break
			}
		}

		if !found && strings.Contains(line, "bash:") {
			cluster.LogModulePrintf(cluster.Conf.Verbose, module, config.LvlWarn, "[%s] %s", server.Name, line) // Warning for bash error
		}
	})
}

func (server *ServerMonitor) copyTaskDebugLogs(r io.Reader, module int, task string) {
	cluster := server.ClusterGroup
	// ReadLines reads r to its end, lines of any length (#2537).
	misc.ReadLines(r, 0, func(line string, truncated bool) {
		//Remove empty lines
		if strings.TrimSpace(line) != "" {
			if truncated {
				line += " [line cut]"
			}
			cluster.LogTaskPrintDebug(cluster.Conf.Verbose, module, server.Name+task, "[%s] %s", server.Name, line)
		}
	})
}

func (server *ServerMonitor) myDumperCopyLogs(r io.Reader, module int, level string) bool {
	cluster := server.ClusterGroup
	valid := true
	// ReadLines reads r to its end, lines of any length (#2537).
	misc.ReadLines(r, 0, func(stream string, truncated bool) {
		if truncated {
			stream += " [line cut]"
		}
		if strings.Contains(stream, "Error") {
			if !strings.Contains(stream, "#mysql50#") {
				valid = false
			}
			cluster.LogModulePrintf(cluster.Conf.Verbose, module, config.LvlErr, "[%s] %s", server.Name, stream)
		} else {
			cluster.LogModulePrintf(cluster.Conf.Verbose, module, level, "[%s] %s", server.Name, stream)
		}
	})
	return valid
}

// BackupRestic pushes backupPath to the archive. meta is the backup being archived, captured
// now: the snapshot is recorded in it, and with backup-archive-remove-original its original is
// removed once the snapshot holds it. nil (binary log copies) records nothing.
// backupRole is the server's role as a backup starts (BackupMetadata.Role): master, slave,
// "" when it is neither (a standalone or failed server).
func (server *ServerMonitor) backupRole() string {
	switch {
	case server.IsMaster():
		return backupmgr.BackupRoleMaster
	case server.IsSlaveOrSync():
		return backupmgr.BackupRoleSlave
	}
	return ""
}

// recoverBackupPanic, deferred first in a backup step: a panic there fails that step, its
// error set (err nil for a step that returns none), never the monitor (F2); the step's own
// defers (slots, flags) have run by then.
func (cluster *Cluster) recoverBackupPanic(what string, err *error) {
	r := recover()
	if r == nil {
		return
	}
	stack := debug.Stack()
	if len(stack) > 4096 {
		stack = stack[:4096]
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "%s: internal error, stopped: %v\n%s", what, r, stack)
	if err != nil {
		*err = fmt.Errorf("%s: internal error: %v", what, r)
	}
}

func (server *ServerMonitor) BackupRestic(backupMethod backupmgr.BackupMethod, meta *backupmgr.BackupMetadata, backupPath string, tags ...string) {
	cluster := server.ClusterGroup
	defer cluster.recoverBackupPanic("Archive of the backup of "+server.URL, nil)
	server.backupResticWith(backupMethod, meta, backupPath, resticPushOptions{removeOriginal: func() bool { return cluster.Conf.BackupArchiveRemoveOriginal }, trigger: snapshotTriggerBackup}, tags...)
}

// resticPushOptions is how backupResticWith ends a push.
type resticPushOptions struct {
	// removeOriginal, called once the snapshot holds the backup, decides its removal
	removeOriginal func() bool
	// asked: the archive of one backup (ArchiveBackup) decides the removal itself, not
	// backup-archive-remove-original
	asked bool
	// noFlag: the push neither sets nor clears the in-archive flag a backup waits for (the
	// archive of a registered backup, whose file no backup rewrites); the restic task queue
	// orders it after the pushes before it
	noFlag bool
	// done, when not nil, is called once the push ended: nil with its snapshot recorded
	// (and the original removed or kept), else why it did not push
	done func(err error)
	// snapshot, when not nil, gets the snapshot the push made, before done
	snapshot func(id string)
	// noPurge: the archive is not asked to apply the retention policy after this push (the
	// snapshot taken before a snapback: a purge could take the snapshot it restores)
	noPurge bool
	// snapback: the push of a snapback, let through the snapback lock (snapbackLock)
	snapback bool
	// trigger: what takes the snapshot, its trigger: tag (snapshotTrigger*)
	trigger string
}

// What takes a snapshot, its fixed trigger: tag (#2091).
const (
	snapshotTriggerBackup   = "backup"   // a backup's snapshot of its backup directory
	snapshotTriggerManual   = "manual"   // the archive of one backup, asked
	snapshotTriggerSnapback = "snapback" // the backup directory before a snapback
	snapshotTriggerBinlogs  = "binlogs"  // binlog copies beyond backup-binlogs-keep in no snapshot
)

// backupResticWith is BackupRestic ending the push as opt says.
func (server *ServerMonitor) backupResticWith(backupMethod backupmgr.BackupMethod, meta *backupmgr.BackupMetadata, backupPath string, opt resticPushOptions, tags ...string) {
	cluster := server.ClusterGroup
	// no binlog copy lands in the directory while it is snapshotted: counted in until the push
	// ends, every end of it goes through opt.done (#2091)
	release := server.beginSnapshot()
	defer func() {
		if r := recover(); r != nil {
			release() // a push that panics never holds the binlog copies back
			panic(r)
		}
	}()
	// a snapshot of the whole backup directory holds its binlog copies: the keep removal may
	// then remove them (JobBackupBinlogPurge)
	newestBinlog := ""
	if strings.TrimSpace(backupPath) == "" || filepath.Clean(backupPath) == filepath.Clean(server.GetMyBackupDirectory()) {
		newestBinlog = server.newestBinlogCopy()
	}
	pushDone := opt.done
	opt.done = func(err error) {
		release()
		if err == nil {
			server.recordBinlogsInSnapshot(newestBinlog)
			// a backup in the archive: the binlog chain from it on is whole again
			if opt.trigger == snapshotTriggerBackup && meta != nil {
				cluster.clearBinlogGap(server.URL, meta.BinLogFileName)
			}
		}
		if pushDone != nil {
			pushDone(err)
		}
	}
	if opt.trigger != "" {
		tags = append(tags, "trigger:"+opt.trigger)
	}
	done := func(err error) {
		if opt.done != nil {
			opt.done(err)
		}
	}
	setFlag := func(value bool) {
		if opt.noFlag {
			return
		}
		switch backupMethod {
		case backupmgr.BackupMethodLogical:
			cluster.SetInResticLogicalBackupState(value)
		case backupmgr.BackupMethodPhysical:
			cluster.SetInResticPhysicalBackupState(value)
		}
	}

	// a directory not at its latest snapshot is never snapshotted (snapbackLock, #2091)
	if !opt.snapback {
		if err := cluster.snapbackLock(server.URL); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Archive of %s not pushed: %s", server.URL, err)
			setFlag(false)
			done(err)
			return
		}
	}

	// the attached archive is an external plugin's: it archives the backup itself (#2091)
	if a, ok := cluster.attachedExternalArchive(); ok {
		server.pushExternalArchive(a, backupMethod, meta, backupPath, opt, tags)
		return
	}

	// Defensive checks - clear flag and return early if prerequisites not met
	if !cluster.Conf.BackupRestic {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Restic backup called but disabled for %s", server.URL)
		setFlag(false)
		done(ErrBackupArchiveUnavailable)
		return
	}

	if cluster.ResticManager == nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Restic manager not initialized for %s, cannot backup", server.URL)
		setFlag(false)
		done(ErrBackupArchiveUnavailable)
		return
	}

	if strings.TrimSpace(backupPath) == "" {
		backupPath = server.GetMyBackupDirectory()
	}

	// Check if Restic backup is already in progress for this backup method
	// Note: The flag might already be set by the caller for atomic transition
	if cluster.IsInResticBackupForMethod(backupMethod) {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlDbg, "Restic backup flag already set for %s, proceeding with queue", server.URL)
	} else {
		// Set flag if not already set (for binlog backups, etc.)
		setFlag(true)
	}

	var needpurge bool

	resticLocalDir := cluster.GetResticEffectiveLocalRepoPath()
	defer cluster.UpdateDiskStat(resticLocalDir)

	if cluster.Conf.BackupCheckFreeSpace {
		diskstat, err := cluster.GetDiskStat(resticLocalDir)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Error getting disk stat for restic backup dir: %s", resticLocalDir)
			cluster.ResticManager.PauseWorkerOnDisk()
		} else {
			// Use specific treshold if defined
			treshold := cluster.Conf.BackupDiskTresholdCrit
			if cluster.Conf.BackupResticPurgeOldestOnDiskThreshold > 0 {
				treshold = cluster.Conf.BackupResticPurgeOldestOnDiskThreshold
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlDbg, "Using specific restic purge treshold %d%%", treshold)
			} else {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlDbg, "Using global backup disk treshold %d%%", treshold)
			}

			needpurge = diskstat.UsedPercent >= float64(treshold)

			if needpurge {
				if cluster.Conf.BackupResticPurgeOldestOnDiskSpace {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Restic backup disk usage %.2f%% over treshold %d%%. Purging oldest backup before new backup.", diskstat.UsedPercent, treshold)
					cluster.ResticManager.PurgeOldestBackup()
				} else {
					cluster.ResticManager.PauseWorkerOnDisk()
				}
			}
		}
	}

	resticHost := strings.TrimSpace(cluster.Conf.BackupResticHost)
	if strings.EqualFold(resticHost, "default") || strings.EqualFold(resticHost, "none") {
		resticHost = ""
	}

	// Add backup task asynchronously with callback to update metadata. Only
	// encrypted local backup jobs use plaintext staging, so preserve the
	// existing Restic task arguments when encryption is disabled.
	backupOpt := backupmgr.ResticBackupOption{
		DirPath: backupPath,
		Tags:    tags,
		Host:    resticHost,
	}
	// staging: the encryption's plaintext, and the binlog copies until complete (#2091)
	backupOpt.Exclude = []string{"*.partial"}
	// A fetch from the archive in progress (backup-archive-remove-original) is not a backup.
	backupOpt.Exclude = append(backupOpt.Exclude, archiveRestoreWorkDirPattern)
	// A push of one artifact holds Dest alone: add the integrity sidecar of an encrypted artifact,
	// without which it cannot be restored.
	if meta != nil && meta.Dest != "" && filepath.Clean(backupPath) == filepath.Clean(meta.Dest) && isEncryptedBackupArtifact(meta.Dest) {
		if sidecar := backupmgr.IntegritySidecarPath(meta.Dest); fileExists(sidecar) {
			backupOpt.ExtraPaths = []string{sidecar}
		}
	}
	resultCh := cluster.ResticManager.AddBackupTaskWithOptions(backupOpt)

	// Launch goroutine to wait for result and update metadata
	go func() {
		defer setFlag(false)

		result := <-resultCh
		if result.Error != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Restic backup failed for %s: %s", server.URL, result.Error)
			done(result.Error)
			return
		}

		if result.SnapshotID != "" {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Restic backup completed for %s: snapshot %s", server.URL, result.SnapshotID[:8])
			if meta != nil {
				server.UpdateBackupMetadataWithRestic(backupMethod, meta, result.SnapshotID)
				if opt.removeOriginal() {
					server.removeArchivedOriginalAsked(backupMethod, meta, result.SnapshotID, opt.asked)
				}
			}
			if opt.snapshot != nil {
				opt.snapshot(result.SnapshotID)
			}
			// the archive received a backup: it is asked to apply the retention policy (#2091)
			if cluster.Conf.ArchivePurgeAfterBackup() && !opt.noPurge {
				cluster.ResticPurgeRepo(false)
			}
			done(nil)
			return
		}
		done(errors.New("restic returned no snapshot"))
	}()
}

func (server *ServerMonitor) copyAndCapture(w io.Writer, r io.Reader) ([]byte, error) {
	var out []byte
	buf := make([]byte, 1024, 1024)
	for {
		n, err := r.Read(buf[:])
		if n > 0 {
			d := buf[:n]
			out = append(out, d...)
			_, err := w.Write(d)
			if err != nil {
				return out, err
			}
		}
		if err != nil {
			// Read returns io.EOF at the end of file, which is not an error for us
			if err == io.EOF {
				err = nil
			}
			return out, err
		}
	}
}

func (server *ServerMonitor) JobBackupBinlog(binlogfile string, isPurge bool) error {
	cluster := server.ClusterGroup
	var err error

	if err := cluster.preflightBackupEncryptionKey(); err != nil {
		return err
	}
	if !server.IsMaster() {
		err = errors.New("Cancelling backup because server is not master")
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPurge, config.LvlDbg, "%s", err.Error())
		return err
	}
	if cluster.IsInFailover() {
		err = errors.New("Cancel job copy binlog during failover")
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPurge, config.LvlDbg, "%s", err.Error())
		return err
	}
	if !cluster.Conf.BackupBinlogs {
		err = errors.New("Copy binlog not enable")
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPurge, config.LvlDbg, "%s", err.Error())
		return err
	}
	if inReseed, task := server.GetReseedingState(); inReseed {
		err = fmt.Errorf("Server is in reseeding state by %s", task)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPurge, config.LvlDbg, "%s", err.Error())
		return err
	}

	if _, err := os.Stat(cluster.GetMysqlBinlogPath()); os.IsNotExist(err) {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "File does not exist %s", cluster.GetMysqlBinlogPath())
		return err
	}

	//Skip setting in backup state due to batch purging
	if !isPurge {
		// the server's copy worker started it once no backup or snapshot runs (#2091)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Initiating backup binlog for %s", binlogfile)
		// never while the backup directory is snapshotted (#2091)
		server.beginBinlogCopy()
		defer server.endBinlogCopy()
		cluster.SetInBinlogBackupState(true)
		defer cluster.SetInBinlogBackupState(false)
	}

	if cluster.Conf.BackupCheckFreeSpace {
		err = cluster.CheckEstimatedBackupSize("binlog")
		if err != nil {
			return err
		}
	}

	server.SetBackingUpBinaryLog(true)
	defer server.SetBackingUpBinaryLog(false)
	progress := cluster.StartBackupProgress(server, "binlog", binlogfile)
	defer cluster.EndBackupProgress(progress)

	// With encryption on, mysqlbinlog writes into the ".partial" staging
	// directory; only finalizeBinlogCopy publishes the encrypted copy.
	copyDir := server.binlogCopyDir()
	// Replica server-id leased from the pool for the copy (#1886): the hard-coded 10000
	// collided with the metadata syncer and with the rejoin fetch.
	serverID, release, err := cluster.binlogServerIDPool().Acquire("binlog-backup")
	if err != nil {
		return err
	}
	defer release()
	params := append(cluster.GetBinlogCredentials(server), "--read-from-remote-server", "--raw", "--server-id="+strconv.FormatUint(uint64(serverID), 10), "--result-file="+copyDir)
	params = append(params, server.GetSSLClientParam("client-binlog")...)
	params = append(params, binlogfile)
	cmdrun := exec.Command(cluster.GetMysqlBinlogPath(), misc.RemoveEmptyString(params)...)
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlDbg, "%s %s", cluster.GetMysqlBinlogPath(), strings.ReplaceAll(strings.Join(cmdrun.Args, " "), "="+cluster.GetRplPass(), "=XXXX"))

	cmdErrPipe, _ := cmdrun.StderrPipe()
	cmdOutPipe, _ := cmdrun.StdoutPipe()

	if err := cmdrun.Start(); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Failed mysqlbinlog command: %s at %s", err, strings.Replace(cmdrun.String(), "="+cluster.GetDbPass(), "=XXXX", -1))
		server.discardBinlogCopy(copyDir, binlogfile)
		return err
	}

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		server.copyLogs(cmdErrPipe, config.ConstLogModTask, config.LvlErr)
	}()

	go func() {
		defer wg.Done()
		server.copyLogs(cmdOutPipe, config.ConstLogModTask, config.LvlDbg)
	}()

	wg.Wait()

	if err := cmdrun.Wait(); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "Failed to backup binlogs of %s,%s", server.URL, err.Error())
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "%s %s", cluster.GetMysqlBinlogPath(), strings.ReplaceAll(strings.Join(cmdrun.Args, " "), "="+cluster.GetRplPass(), "=XXXX"))
		server.discardBinlogCopy(copyDir, binlogfile)
		return err
	}

	// Encryption always runs on a successful copy, purge batch or not: a
	// purge-triggered fetch (JobBackupBinlogPurge re-downloading a missing
	// retained binlog) still produces a plaintext file on disk that must not
	// be left unencrypted just because it came from the purge path.
	if _, encErr := server.finalizeBinlogCopy(copyDir, binlogfile); encErr != nil {
		cluster.SetState("WARN0219", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(cluster.GetErrorList()["WARN0219"], server.URL, "binlog", encErr.Error()), ErrFrom: "JOB", ServerUrl: server.URL})
		return encErr
	}

	// a purge batch writes the binlog list once at its end
	if !isPurge {
		if idx := slices.Index(server.BinaryLogMetaToWrite, binlogfile); idx == -1 {
			server.BinaryLogMetaToWrite = append(server.BinaryLogMetaToWrite, binlogfile)
		}
		// no snapshot here: a snapshot is taken after a backup only, the binlogs copied since
		// the previous backup in it (#2091)
		server.WriteBackupBinlogMetadata()
	}

	return nil
}

func (server *ServerMonitor) JobBackupBinlogPurge(binlogfile string) error {
	cluster := server.ClusterGroup
	if !server.IsMaster() {
		return errors.New("Purge only master binlog")
	}
	if !cluster.Conf.BackupBinlogs {
		return errors.New("Copy binlog not enable")
	}

	// run by the server's copy worker once no backup or snapshot runs (runBinlogCopies, #2091)

	// the catch-up copies and the removal of the copies beyond keep: never while the backup
	// directory is snapshotted, counted once for all of them (#2091)
	server.beginBinlogCopy()
	defer server.endBinlogCopy()
	cluster.SetInBinlogBackupState(true)
	defer cluster.SetInBinlogBackupState(false)

	if !strings.Contains(binlogfile, ".") {
		return fmt.Errorf("not a binary log file name: %q", binlogfile)
	}
	binlogfilestart, _ := strconv.Atoi(strings.Split(binlogfile, ".")[1])
	prefix := strings.Split(binlogfile, ".")[0]
	// the keep window: the last backup-binlogs-keep binlogs, ending with the one just rotated
	// (#2091: it ended before it, so each copy was removed right after it was made)
	binlogfilestop := binlogfilestart - cluster.Conf.BackupBinlogsKeep + 1
	keeping := make(map[string]int)
	for binlogfilestop <= binlogfilestart {
		if binlogfilestop > 0 {
			filename := prefix + "." + fmt.Sprintf("%06d", binlogfilestop)
			if !cluster.backupArtifactExists(server.GetMyBackupDirectory() + "/" + filename) {
				if _, ok := server.BinaryLogFiles.CheckAndGet(filename); ok {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Backup master missing binlog of %s,%s", server.URL, filename)
					//Set true to skip sending to resting multiple times
					server.InitiateJobBackupBinlog(filename, true)
				} else if binlogOlderThan(filename, server.BinaryLogFileOldest) {
					// no copy and gone from the server: a loss, never a silent skip (#2142)
					cluster.noteBinlogGap(server, filename, "not copied: purged on the server before its copy")
				}
			}
			keeping[filename] = binlogfilestop
		}
		binlogfilestop++
	}
	files, err := os.ReadDir(server.GetMyBackupDirectory())
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Failed to read backup directory of %s,%s", server.URL, err.Error())
	}

	// with the archive on, a copy beyond the window no snapshot holds is kept for the
	// binlog-only snapshot the copy worker takes (snapshotHeldBinlogCopies); when that snapshot
	// is refused or failed, it is removed and the loss tracked (F12, #2091)
	archiveOn := server.shouldRunRestic(BackupRunOptions{})
	refusal := ""
	if archiveOn {
		refusal = server.binlogSnapshotRefusal()
	}
	var held, lost, unknown []string
	for _, file := range files {
		if isBackupIntegritySidecar(file.Name()) {
			continue
		}
		// An encrypted retained binlog is named "<logical-name>.enc" on disk;
		// keeping is keyed by the logical name, so the lookup (and the
		// removal-tracking below) must compare against that, not the raw
		// on-disk name, or a perfectly retained encrypted binlog gets
		// purged here and then re-fetched as a fresh, separately-encrypted
		// copy on the next cycle.
		logicalName := logicalArtifactName(file.Name())
		_, ok := keeping[logicalName]
		if strings.HasPrefix(file.Name(), prefix) && !ok {
			lose := false
			if in, known := server.binlogCopyInSnapshot(logicalName); archiveOn && !in {
				if refusal == "" {
					held = append(held, logicalName)
					continue
				}
				if !known && server.backupDiskOverWarn() == "" {
					// no snapshot recorded yet: the copy may well be in the archive, it is kept
					// until a backup's snapshot tells, not counted as lost; the space still wins
					unknown = append(unknown, logicalName)
					continue
				}
				lose = true
			}
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Purging binlog file from backup dir %s", file.Name())
			path := server.GetMyBackupDirectory() + "/" + file.Name()
			var removeErr error
			if isEncryptedBackupArtifact(path) {
				removeErr = cluster.removeBackupArtifactWithSidecar(path)
			} else {
				removeErr = os.Remove(path)
			}
			if removeErr == nil {
				server.BinaryLogMetaToRemove = append(server.BinaryLogMetaToRemove, logicalName)
				if lose {
					lost = append(lost, logicalName) // a copy still on disk is no loss (#2142)
				}
			}
		}
	}

	sort.Slice(held, func(i, j int) bool { return binlogNumber(held[i]) < binlogNumber(held[j]) })
	server.holdBinlogCopies(held)
	for _, b := range lost {
		cluster.noteBinlogGap(server, b, "removed from the backup directory in no snapshot: "+refusal)
	}
	if len(unknown) > 0 {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Binlog copies of %s kept beyond backup-binlogs-keep until a backup's snapshot records them: %v", server.URL, unknown)
	}

	server.WriteBackupBinlogMetadata()
	return nil
}

func (server *ServerMonitor) JobCapturePurge(path string, keep int) error {
	drop := make(map[string]int)

	files, err := os.ReadDir(path)
	if err != nil {
		return err
	}
	i := 0
	for _, file := range files {
		if strings.HasPrefix(file.Name(), "capture") {
			i++
			drop[file.Name()] = i
		}
	}
	for key, value := range drop {

		if value < len(drop)-keep {
			os.Remove(path + "/" + key)
		}

	}
	return nil
}

func (server *ServerMonitor) JobGetDumpGtidParameter() string {
	usegtid := ""
	// MySQL force GTID in server configuration the dump transparently include GTID pos. In MariaDB both positional or GTID is possible and so must be choose at dump
	// Issue #422
	// cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask,LvlInfo, "gniac2 %s: %s,", server.URL, server.GetVersion())
	if server.GetVersion().IsMariaDB() {
		if server.HasGTIDReplication() {
			usegtid = "--gtid=true"
		} else {
			usegtid = "--gtid=false"
		}
	}
	return usegtid
}

// wasCollateralKill reports whether err represents a process terminated by
// SIGKILL specifically -- the signal exec.CommandContext's default Cancel
// sends when its context is cancelled. JobRejoinMysqldumpFromSource ties
// mysqldump and the mysql client to one shared context and cancels it the
// moment either side fails, so the side that failed on its own always exits
// with a normal nonzero status while the side killed as a result exits via
// SIGKILL specifically. That's a property of the exit status itself, not of
// which goroutine happens to observe it first, so callers can use it to tell
// a genuine failure apart from a collateral kill without racing on timing.
func wasCollateralKill(err error) bool {
	return exitSignal(err) == syscall.SIGKILL
}

// wasCollateralPipeClose reports whether err represents mysqldump dying from
// SIGPIPE as a side effect of the pump's own unwind, rather than a genuine
// failure of its own. The pump (see JobRejoinMysqldumpFromSource) defers
// dumpStdoutR.Close() on every one of its own error returns, including
// preamble-write and mid-copy failures that have nothing to do with
// mysqldump itself; if mysqldump is still writing to the paired dumpStdoutW
// when that happens, its next write dies with SIGPIPE, before -- or
// independent of -- the shared context's SIGKILL ever lands.
//
// Unlike SIGKILL, SIGPIPE is not unambiguously ours: mysqldump could in
// principle die from a SIGPIPE against its own source-DB connection with no
// pump involvement at all. The pumpErr != nil guard is what makes this safe
// -- that pipe-closing unwind path only runs when the pump itself hit an
// error. If the pump never errored (pumpErr == nil), it never closed
// dumpStdoutR early, so a dump-side SIGPIPE in that case cannot be ours and
// must be reported as genuine.
func wasCollateralPipeClose(err, pumpErr error) bool {
	return pumpErr != nil && exitSignal(err) == syscall.SIGPIPE
}

// exitSignal returns the signal that terminated err's process, or 0 if err
// is not a signal-terminated *exec.ExitError (e.g. a normal nonzero exit, or
// a platform where ExitError.Sys() isn't a syscall.WaitStatus).
func exitSignal(err error) syscall.Signal {
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return 0
	}
	ws, ok := exitErr.Sys().(syscall.WaitStatus)
	if !ok || !ws.Signaled() {
		return 0
	}
	return ws.Signal()
}

// reseedStage names the failing stage of a direct reseed for job state/log
// messages, per SYSTEM_ALL_RESEED_FIX_PLAN.md's Cancellation and Failure
// Semantics table.
type reseedStage string

const (
	reseedStageApplicationRestore  reseedStage = "application restore"
	reseedStageSystemExtraction    reseedStage = "system extraction"
	reseedStageSystemCatalogReplay reseedStage = "system catalogue replay"
	reseedStageReplicationRestart  reseedStage = "replication restart"
)

// reseedFailureMessage builds the "Reseed failed: ..." message for
// JobRejoinMysqldumpFromSource from the three goroutines' results. It's a
// pure function of its arguments -- no subprocess or channel involved -- so
// the attribution logic (which of dumpErr/clientErr is a genuine failure
// versus a collateral kill caused by the other) can be table-tested directly
// against synthetic errors instead of racing real subprocesses.
func reseedFailureMessage(sourceURL, destURL string, dumpErr, clientErr, pumpErr error, dumpTail, clientTail []string) string {
	// Killing one side to unstick the other means a single real failure
	// commonly shows up as errors on BOTH Waits: the genuine one, plus a
	// collateral kill on the side we cancelled (or, for mysqldump
	// specifically, a SIGPIPE from the pump closing its stdout pipe early --
	// see wasCollateralPipeClose). Deciding which is "the" cause by which
	// goroutine happened to run first is a timing race; wasCollateralKill /
	// wasCollateralPipeClose instead inspect the exit status itself, which is
	// deterministic and independent of scheduling. That lets both
	// genuinely-independent failures be reported together, and a collateral
	// kill be excluded, with no dependence on timing.
	//
	// But a signal match alone isn't sufficient: SIGKILL/SIGPIPE only means
	// "collateral" if something in THIS function actually had a reason to
	// cancel() -- cancel() only ever fires from dump's own failure, client's
	// own failure, or the pump's own failure (see the goroutines above). If
	// none of those three happened, nothing here could have triggered a
	// cancel(), so a SIGKILL observed anyway (an external `kill -9`, the OOM
	// killer, a stray admin action, ...) cannot be blamed on us and must be
	// reported as genuine. Skipping this check would let a lone externally
	// killed side (dumpErr == nil, pumpErr == nil, clientErr == SIGKILL) be
	// scored not-genuine on signal alone, with nothing else to report --
	// producing an empty "Reseed failed: " with no cause listed at all.
	dumpOwnFailure := dumpErr != nil && !wasCollateralKill(dumpErr) && !wasCollateralPipeClose(dumpErr, pumpErr)
	clientOwnFailure := clientErr != nil && !wasCollateralKill(clientErr)
	triggerExists := pumpErr != nil || dumpOwnFailure || clientOwnFailure
	dumpGenuine := dumpErr != nil && (dumpOwnFailure || !triggerExists)
	clientGenuine := clientErr != nil && (clientOwnFailure || !triggerExists)

	var parts []string
	addDump := func() {
		p := fmt.Sprintf("mysqldump on %s: %s", sourceURL, dumpErr.Error())
		if len(dumpTail) > 0 {
			p += " | stderr: " + strings.Join(dumpTail, " / ")
		}
		parts = append(parts, p)
	}
	addClient := func() {
		p := fmt.Sprintf("mysql client on %s: %s", destURL, clientErr.Error())
		if len(clientTail) > 0 {
			p += " | stderr: " + strings.Join(clientTail, " / ")
		}
		parts = append(parts, p)
	}
	switch {
	case dumpErr == nil:
		// Covers dumpErr == nil && clientErr == nil too (e.g. a pump-only
		// failure with both processes exiting cleanly) -- addClient must
		// stay guarded on clientGenuine, never called unconditionally, or a
		// nil clientErr here would panic on err.Error(). Guarding on
		// clientGenuine rather than clientErr != nil also covers the case
		// where dump exits 0 on its own but the pump fails for an unrelated
		// reason (e.g. a read error on its own side) and its cancel()
		// collaterally SIGKILLs the still-running client: that exit must not
		// be reported as a genuine client failure.
		if clientGenuine {
			addClient()
		}
	case clientErr == nil:
		// Symmetric with the dumpErr == nil case above.
		if dumpGenuine {
			addDump()
		}
	case dumpGenuine && clientGenuine:
		// Both failed on their own -- a coincidental double fault, not one
		// side collaterally killing the other. Neither caused the other, so
		// report both instead of guessing.
		addDump()
		addClient()
	case clientGenuine:
		addClient()
	case dumpGenuine:
		addDump()
	default:
		// Both sides have errors but neither looks like a genuine own
		// failure by the signal heuristic (e.g. ExitError.Sys() isn't a
		// syscall.WaitStatus on this platform). Surface both rather than
		// silently pick one.
		addDump()
		addClient()
	}
	// The pump (dump stdout -> client stdin) is the glue between the two
	// processes, not a third competitor for "root cause" -- surface it
	// whenever it saw something, in addition to whatever dump/client
	// reported. It's often the earliest and clearest signal (e.g. an
	// immediate EPIPE the moment the client dies), and it's the only signal
	// at all in the rare case neither process's own exit status reflected
	// the failure.
	if pumpErr != nil {
		parts = append(parts, fmt.Sprintf("stdin pump (mysqldump to mysql client) on %s: %s", destURL, pumpErr.Error()))
	}
	return "Reseed failed: " + strings.Join(parts, "; ")
}

// progressCountingWriter wraps an io.Writer and adds each successful Write's
// byte count to progress, so a stall watchdog (backupStallWatchdog) can
// observe real forward progress through a pipe rather than just reads off
// the source. Wrapping the writer -- rather than counting bytes off the
// reader -- matters: a writer that stops draining (e.g. a wedged mysql
// client) must freeze the counter too, or the watchdog would keep seeing
// "progress" from reads alone while the pipe backs up.
type progressCountingWriter struct {
	w        io.Writer
	progress *atomic.Int64
}

func (c *progressCountingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.progress.Add(int64(n))
	return n, err
}

func (cluster *Cluster) JobRejoinMysqldumpFromSource(source *ServerMonitor, dest *ServerMonitor) error {
	task := "direct"

	// See CheckDirectReseedSourceDestVersion's doc comment for why this is
	// opt-in. Checked before any of this function's OWN state-changing side
	// effects (JobsUpdateStateRuntimeOnly, StopAllSlaves) -- but the caller
	// (e.g. RejoinDirectDump) sets dest.IsReseeding before arming this as a
	// goroutine, so a strict-mode block must clear that flag itself here or
	// dest is left permanently stuck reseeding.
	if cluster.Conf.BackupRestoreVersionStrict {
		if err := cluster.CheckDirectReseedSourceDestVersion(source, dest); err != nil {
			if dest.HasReseedingState(task) {
				dest.SetInReseedBackup("")
			}
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr,
				"Direct reseed source/destination family/version mismatch for %s. Cancelling reseed for data safety.", dest.URL)
			return fmt.Errorf("%w -- disable --backup-restore-version-strict to allow reseed across a source/destination family/version difference", err)
		}
	}

	defer dest.SetInReseedBackup("")
	dest.JobsUpdateStateRuntimeOnly(task, "processing", 1, 0)
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Rejoining from direct mysqldump from %s", source.URL)

	// Reseed progress (WARN0189): stamp the in-flight restore so the per-tick
	// state and the dashboard reseed modal show streamed bytes/avg speed
	// instead of a generic "in progress" timer, and so the backup/tool text
	// distinguishes this direct stream from a file-based mysqldump restore.
	// Total is unknown for a live stream (0 -- GetReseedProgress renders
	// Percent=-1 for that case, same as other unknown-total restores).
	dest.beginReseedProgress(&ReseedProgress{
		Backup: "direct stream from " + source.URL,
		Source: source.URL,
		Tool:   "mysqldump",
	}, 0)
	defer dest.stopReseedProgress()

	// Stop ALL replication connections before the RESET MASTER below. StopSlave()
	// only stops cluster.Conf.MasterConn (empty by default → the unnamed default
	// connection), so a dest replicating on a NAMED connection (e.g. 'curepipe')
	// keeps running and RESET MASTER fails with ERROR 1198 "run STOP SLAVE
	// '<name>' first". StopAllSlaves iterates dest.Replications and stops each by
	// its real ConnectionName.
	if logs, err := dest.StopAllSlaves(LinkByRejoin); err != nil {
		cluster.LogSQL(logs, err, dest.URL, "Rejoin", config.LvlErr, "Failed stop all slaves before direct dump reseed on %s: %s", dest.URL, err)
	}

	// Shared cancellable context across both subprocesses. mysqldump and the mysql
	// client run concurrently, wired together by an OS pipe with no unbounded
	// buffer: if the client dies first (bad SQL, lost connection...) nobody drains
	// mysqldump's stdout anymore and it blocks on the next write(); waiting on the
	// two commands sequentially (as this used to) then never returns, so the
	// deferred SetInReseedBackup("") above never runs and IsReseeding="direct"
	// stays stuck forever. Tying both commands to one context lets either side's
	// exit cancel and kill the other instead of hanging. Same failure shape as
	// doc/implementation/cluster/BACKUP_DEAD_VOLUME_STALL.md, one pipe hop earlier.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// On MySQL/Percona with GTID the dump's SET @@GLOBAL.GTID_PURGED is the position and the
	// channel's auto-position finds the rest: the active positional CHANGE REPLICATION SOURCE
	// of --source-data=1 is refused on an auto-position channel (error 1776) and stops the
	// load, so the position is only written as a comment there.
	dumpOptions := cluster.GetMysqlDumpOptions(source, dest.JobGetDumpGtidParameter())
	if source.HasMySQLGTID() {
		dumpOptions = cluster.GetMysqlBackupDumpOptions(source, dest.JobGetDumpGtidParameter())
	}
	dumpCmd := exec.CommandContext(ctx, cluster.GetMysqlDumpPath(), dumpOptions...)

	cliParams := append(cluster.GetDumpCredentials(dest), dest.GetSSLClientParam("client")...)
	clientOptions, forceDropped := withoutClientForce(strings.Split(cluster.Conf.BackupMysqlclientOptions, " "))
	if forceDropped {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn,
			"Direct reseed of %s: --force of backup-mysqlclient-options not used, the load stops at its first error", dest.URL)
	}
	cliParams = append(cliParams, clientOptions...)

	clientCmd := exec.CommandContext(ctx, cluster.GetMysqlclientPath(), misc.RemoveEmptyString(cliParams)...)

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Command: %s ", strings.Replace(dumpCmd.String(), "="+cluster.GetDbPass(), "=XXXX", -1))

	failPipeSetup := func(what string, err error) error {
		msg := fmt.Sprintf("Failed to create %s: %s", what, err)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "%s", msg)
		dest.JobsUpdateStateRuntimeOnly(task, msg, 5, 1)
		return err
	}

	// Own mysqldump's stdout/stderr and the client's stderr with plain
	// os.Pipe() pairs assigned directly to Cmd.Stdout/Cmd.Stderr, rather than
	// Cmd.StdoutPipe()/Cmd.StderrPipe(). Those helpers register their pipes in
	// Cmd's internal parentIOPipes list, and Cmd.Wait() unconditionally
	// force-closes every pipe on that list the instant the process exits --
	// regardless of whether our own reader goroutines below (the stderr tail
	// readers, the pump reading mysqldump's stdout) have finished draining
	// them. That race doesn't hang; it silently loses whatever was still
	// unread. For the stderr tails that's a truncated diagnostic; for the
	// pump reading dumpStdoutR, it's potentially truncated RESTORE DATA on an
	// otherwise-successful reseed. Plain *os.File pipes we create and own
	// ourselves are invisible to Cmd -- Wait() never touches them.
	// (Cmd.StdinPipe() doesn't have this problem: the same race there closes
	// clientStdin out from under the pump's blocked Write(), which is exactly
	// how we want a dead client to unstick a stuck pump -- so it stays.)
	var ownedPipes []*os.File
	newOwnedPipe := func() (*os.File, *os.File, error) {
		r, w, err := os.Pipe()
		if err != nil {
			return nil, nil, err
		}
		ownedPipes = append(ownedPipes, r, w)
		return r, w, nil
	}
	closeOwnedPipes := func() {
		for _, f := range ownedPipes {
			f.Close()
		}
	}

	dumpStdoutR, dumpStdoutW, err := newOwnedPipe()
	if err != nil {
		return failPipeSetup(fmt.Sprintf("mysqldump stdout pipe on %s", source.URL), err)
	}
	dumpStderrR, dumpStderrW, err := newOwnedPipe()
	if err != nil {
		closeOwnedPipes()
		return failPipeSetup(fmt.Sprintf("mysqldump stderr pipe on %s", source.URL), err)
	}
	clientStderrR, clientStderrW, err := newOwnedPipe()
	if err != nil {
		closeOwnedPipes()
		return failPipeSetup(fmt.Sprintf("mysql client stderr pipe on %s", dest.URL), err)
	}
	dumpCmd.Stdout = dumpStdoutW
	dumpCmd.Stderr = dumpStderrW
	clientCmd.Stderr = clientStderrW

	// Deliberately NOT clientCmd.Stdin = io.MultiReader(...). When Cmd.Stdin is
	// an io.Reader rather than an *os.File, exec spawns its OWN goroutine that
	// copies that reader into the child's stdin pipe, and Cmd.Wait() blocks
	// until BOTH the process has exited AND that hidden copy goroutine has
	// finished. That copy goroutine spends most of its time blocked in Read()
	// on dumpStdoutR -- so if the mysql client exits (or is killed) while
	// mysqldump is independently stalled (a source-side lock wait, a dead
	// network to the source, anything unrelated to us not draining its
	// output), the hidden copy goroutine never gets EOF, never notices the
	// client is gone, and clientCmd.Wait() never returns -- cancel() never
	// fires, dumpCmd is never killed, and the reseed hangs again despite every
	// fix above. Using an explicit StdinPipe() instead means Wait() reflects
	// ONLY process exit; we own the copy loop below (the "pump") as a
	// goroutine independent of Wait(), so a stuck pump cannot block
	// cancellation from firing.
	clientStdin, err := clientCmd.StdinPipe()
	if err != nil {
		closeOwnedPipes()
		return failPipeSetup(fmt.Sprintf("mysql client stdin pipe on %s", dest.URL), err)
	}

	// RESET MASTER (RESET BINARY LOGS AND GTIDS on MySQL/Percona 8.4+) wipes the
	// dest's binary logs and GTID state before the restore. This is required
	// because a "fresh" instance is not actually empty: on a Debian MariaDB
	// bootstrap the packaging writes to the binlog (creating debian-sys-maint,
	// its grants, and the debian-start upgrade/check work), which advances
	// gtid_binlog_pos. Left in place, that pre-existing GTID state conflicts with
	// the source position the dump carries (--gtid → SET GLOBAL gtid_slave_pos),
	// so the reseeded slave will not line up. RESET MASTER clears that residue so
	// the source's position applies onto a genuinely clean slate.
	// SET sql_log_bin=0 keeps the restore stream itself out of the binlog.
	// NOTE: RESET MASTER requires all slaves stopped — stop every (incl. named)
	// replication connection before reaching here, or it fails with ERROR 1198.
	cmdstring := "RESET MASTER;SET sql_log_bin=0;SET long_query_time=10;"
	if dest.DBVersion.IsMySQLOrPerconaGreater84() {
		cmdstring = "RESET BINARY LOGS AND GTIDS;SET sql_log_bin=0;SET long_query_time=10;"
	}

	// The pump below routes mysql.system-all content into this artifact
	// instead of the mysql client, so a pre-existing plugin/user row on dest
	// can no longer abort the whole reseed. Created before either subprocess
	// starts so a setup failure here can use the same early-return cleanup as
	// dumpCmd.Start() just below.
	reseedStart := time.Now()
	jobIDSuffix, err := randomHexSuffix(6)
	if err != nil {
		closeOwnedPipes()
		clientStdin.Close()
		return failPipeSetup("direct-reseed job id", err)
	}
	jobID := task + "-" + jobIDSuffix
	artifactWriter, err := dest.newDirectReseedSystemArtifactWriter(jobID, reseedStart)
	if err != nil {
		closeOwnedPipes()
		clientStdin.Close()
		return failPipeSetup(fmt.Sprintf("direct-reseed system artifact for %s", dest.URL), err)
	}

	if err := dumpCmd.Start(); err != nil {
		artifactWriter.discard()
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Failed mysqldump command: %s at %s", err, strings.Replace(dumpCmd.String(), "="+cluster.GetDbPass(), "=XXXX", -1))
		closeOwnedPipes()
		clientStdin.Close()
		dest.JobsUpdateStateRuntimeOnly(task, err.Error(), 5, 1)
		return err
	}
	// dumpCmd's child now holds its own inherited copies of dumpStdoutW and
	// dumpStderrW -- close ours so the read ends (still held below by the
	// pump and the stderr tail reader) can ever see EOF. Forgetting this is
	// the classic mirror-image bug to the premature-close race above: instead
	// of losing data to an early close, an fd we forgot to close keeps the
	// pipe "held open" forever and the reader blocks past the point the child
	// has actually exited.
	dumpStdoutW.Close()
	dumpStderrW.Close()

	if err := clientCmd.Start(); err != nil {
		artifactWriter.discard()
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Can't start mysql client:%s at %s", err, strings.Replace(clientCmd.String(), "="+cluster.GetDbPass(), "=XXXX", -1))
		clientStderrW.Close()
		clientStderrR.Close()
		clientStdin.Close()
		cancel() // dumpCmd already started but the client never will -- kill it now instead of letting it dump into a pipe nobody reads
		// Reap it: cancel() only signals the kill, it doesn't wait for the
		// process to actually exit. Returning without Wait() here would leave
		// an already-started mysqldump as an unreaped zombie.
		if werr := dumpCmd.Wait(); werr != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "mysqldump on %s exited after client start failure: %s", source.URL, werr)
		}
		dumpStdoutR.Close()
		dumpStderrR.Close()
		dest.JobsUpdateStateRuntimeOnly(task, err.Error(), 5, 1)
		return err
	}
	// Symmetric with dumpStdoutW/dumpStderrW above.
	clientStderrW.Close()

	const stderrTailLines = 20
	var wg sync.WaitGroup
	var dumpTail, clientTail []string
	wg.Add(2)

	go func() {
		defer wg.Done()
		defer dumpStderrR.Close()
		dumpTail = source.copyLogsTail(dumpStderrR, config.ConstLogModBackupStream, fixedLogLevel(config.LvlDbg), stderrTailLines)
	}()
	go func() {
		defer wg.Done()
		defer clientStderrR.Close()
		clientTail = dest.copyLogsTail(clientStderrR, config.ConstLogModBackupStream, mysqlClientLineLevel, stderrTailLines)
	}()

	// Write/read-stall watchdog: every fix above reacts to a subprocess
	// EXITING, with or without error. None of them help if nothing exits at
	// all -- mysqldump can wedge on a source-side lock wait, or the mysql
	// client can wedge mid-statement on the destination, with neither process
	// ever erroring or returning. That leaves the reseed exactly as stuck as
	// the bug this whole fix chain exists to close. This mirrors
	// backupStallWatchdog's use in JobBackupMysqldump for the identical shape
	// of incident one pipe hop over (see BACKUP_DEAD_VOLUME_STALL.md): track
	// bytes actually forwarded through the pump, and if that stops advancing
	// for backup-write-stall-timeout, treat it as stuck and cancel() the same
	// way an explicit failure would. Reuses the existing backup-write-stall-
	// timeout config rather than adding a second stall knob -- same signal
	// ("is data still flowing"), same semantics (0 disables, <0 warns+disables).
	// Uses dest.reseedBytes (the same counter beginReseedProgress above stamped
	// for the dashboard/WARN0189) rather than a local counter, so the stall
	// watchdog and the displayed progress can never diverge.
	var stalled atomic.Bool
	stallDone := make(chan struct{})
	stallFired := make(chan struct{})
	if cluster.Conf.BackupWriteStallTimeout < 0 {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn,
			"backup-write-stall-timeout is negative (%d) — the direct reseed stall watchdog is DISABLED; use 0 to disable intentionally, or a positive number of seconds to enable", cluster.Conf.BackupWriteStallTimeout)
	}
	stallTimeout := time.Duration(cluster.Conf.BackupWriteStallTimeout) * time.Second
	checkInterval := stallTimeout / 4
	if checkInterval < time.Second {
		checkInterval = time.Second
	}
	go backupStallWatchdog(stallDone, cancel, &dest.reseedBytes, stallTimeout, checkInterval, func() {
		stalled.Store(true)
		close(stallFired)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr,
			"Direct reseed stalled for %s with no bytes streamed from %s to %s; aborting", stallTimeout, source.URL, dest.URL)
	})

	// The pump: writes the SQL preamble then streams mysqldump's stdout into
	// the mysql client's stdin, replacing what Cmd.Stdin=io.MultiReader(...)
	// used to do implicitly (see the comments above clientCmd.StdinPipe() and
	// above the owned os.Pipe() setup for why neither Cmd helper is used
	// here). Owning this loop explicitly means a write/read failure here is
	// detected and can cancel() directly, instead of being invisible to
	// clientCmd.Wait().
	// classifyResult and classifyFailed are written only inside the pump
	// goroutine below and read only after pumpErrCh has been drained (via
	// boundedWait/<-pumpErrCh), so the channel send/receive establishes the
	// happens-before needed to read them race-free -- same pattern already
	// used for dumpTail/clientTail above.
	var classifyResult splitdump.ClassifyResult
	var classifyFailed bool
	pumpErrCh := make(chan error, 1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer clientStdin.Close()
		defer dumpStdoutR.Close()
		if _, err := io.WriteString(clientStdin, cmdstring); err != nil {
			cancel()
			pumpErrCh <- fmt.Errorf("writing restore preamble to mysql client stdin: %w", err)
			return
		}
		// Both destinations are wrapped in progressCountingWriter over the
		// SAME dest.reseedBytes counter -- the stall watchdog below tracks
		// that counter as "is data still flowing at all", not specifically
		// "is data still reaching the client". Wiring only the client side
		// would let a long --system=all tail (written only to the artifact)
		// freeze the counter while genuine forward progress is still
		// happening, causing a false-positive stall abort.
		counted := &progressCountingWriter{w: clientStdin, progress: &dest.reseedBytes}
		countedArtifact := &progressCountingWriter{w: artifactWriter, progress: &dest.reseedBytes}
		result, err := splitdump.ClassifyStream(dumpStdoutR, splitdump.ClassifyOptions{
			ApplicationWriter: counted,
			SystemWriter:      countedArtifact,
		})
		classifyResult = result
		if err != nil {
			cancel()
			classifyFailed = true
			pumpErrCh <- fmt.Errorf("classifying mysqldump output into application/system SQL: %w", err)
			return
		}
		pumpErrCh <- nil
	}()

	// Wait for both subprocesses concurrently -- NOT dumpCmd.Wait() then
	// clientCmd.Wait() in sequence. If the mysql client dies first, nobody
	// drains mysqldump's stdout pipe anymore and it blocks on the next write();
	// waiting on it first would never return. Whichever side fails cancels ctx
	// so the other is killed instead of left hanging.
	dumpErrCh := make(chan error, 1)
	clientErrCh := make(chan error, 1)
	wg.Add(2)
	go func() {
		defer wg.Done()
		err := dumpCmd.Wait()
		if err != nil {
			cancel()
		}
		dumpErrCh <- err
	}()
	go func() {
		defer wg.Done()
		err := clientCmd.Wait()
		if err != nil {
			cancel()
		}
		clientErrCh <- err
	}()

	// Bounded wait: normally block until every goroutine above (both stderr
	// tail readers, the pump, both Wait()s) has unwound. But if the watchdog
	// fired and a subprocess is stuck in uninterruptible sleep (D-state --
	// e.g. an NFS-style hard-hung source or destination mount), SIGKILL
	// cannot free it and this would never return. After backupStallLeakGrace,
	// give up, leak the stuck goroutine(s), and return the stall error
	// instead of hanging the reseed forever. Best-effort mitigation for the
	// hard-hung-mount case, not a hard guarantee -- see
	// BACKUP_DEAD_VOLUME_STALL.md.
	leaked := boundedWait(&wg, stallFired, cluster.backupStallLeakGraceDuration())
	close(stallDone) // stop the watchdog
	if leaked {
		artifactWriter.discard() // never publish a partial artifact (Cancellation and Failure Semantics: cancel during phase 1)
		msg := fmt.Sprintf("Direct reseed from %s to %s did not unwind %s after stall-cancel (subprocess likely stuck in uninterruptible sleep); giving up",
			source.URL, dest.URL, backupStallLeakGrace)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "%s", msg)
		dest.JobsUpdateStateRuntimeOnly(task, msg, 5, 1)
		return errors.New(msg)
	}

	dumpErr := <-dumpErrCh
	clientErr := <-clientErrCh
	pumpErr := <-pumpErrCh

	// A watchdog-triggered stall cancels the same context as any other
	// failure, so dumpErr/clientErr/pumpErr above would just read back
	// "context canceled" / "signal: killed" -- report the stall distinctly
	// instead so operators see a diagnosis, not a generic cancellation.
	if stalled.Load() {
		artifactWriter.discard() // never publish a partial artifact
		msg := fmt.Sprintf("Direct reseed aborted: no bytes streamed from %s to %s for %s (stuck mysqldump/mysql client)", source.URL, dest.URL, stallTimeout)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "%s", msg)
		dest.JobsUpdateStateRuntimeOnly(task, msg, 5, 1)
		return errors.New(msg)
	}

	if dumpErr != nil || clientErr != nil || pumpErr != nil {
		artifactWriter.discard() // never publish a partial artifact
		// classifyFailed's cancel() routinely SIGKILLs both still-running
		// subprocesses as a side effect; that collateral kill must not mask
		// the real root cause, so a subprocess error only overrides the
		// classify-side attribution when it's not explainable as collateral
		// (same wasCollateralKill/wasCollateralPipeClose reasoning
		// reseedFailureMessage uses internally).
		dumpOwnFailure := dumpErr != nil && !wasCollateralKill(dumpErr) && !wasCollateralPipeClose(dumpErr, pumpErr)
		clientOwnFailure := clientErr != nil && !wasCollateralKill(clientErr)
		stage := reseedStageApplicationRestore
		if classifyFailed && !dumpOwnFailure && !clientOwnFailure {
			stage = reseedStageSystemExtraction
		}
		msg := fmt.Sprintf("%s: %s", stage, reseedFailureMessage(source.URL, dest.URL, dumpErr, clientErr, pumpErr, dumpTail, clientTail))
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "%s", msg)
		dest.JobsUpdateStateRuntimeOnly(task, msg, 5, 1)
		return errors.New(msg)
	}

	// Phase two: replay the extracted system-catalogue artifact, if any, through
	// the narrow SQLx helper before touching replication. No system content is a
	// successful no-op (nothing to publish or replay); when present, publication
	// is atomic and the artifact is preserved on any phase-two failure so it can
	// be diagnosed or retried without repeating the (potentially long)
	// application-data restore above.
	if classifyResult.HasSystemContent {
		finalDir, publishErr := artifactWriter.publish(classifyResult.Metadata, directReseedArtifactExtra{
			SourceServer:          source.URL,
			DestinationServer:     dest.URL,
			SourceServerVersion:   source.DBVersion.ToString(),
			DestinationFamily:     dest.DBVersion.Flavor,
			DestinationMajorMinor: directReseedServerMajorMinor(dest.DBVersion),
			BoundaryFormat:        "v1-eof-bounded",
			ArtifactState:         directReseedArtifactStatePublished,
		})
		if publishErr != nil {
			msg := fmt.Sprintf("%s: publish artifact for %s: %s", reseedStageSystemExtraction, dest.URL, publishErr)
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "%s", msg)
			dest.JobsUpdateStateRuntimeOnly(task, msg, 5, 1)
			return errors.New(msg)
		}

		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Direct reseed: replaying system catalogue on %s", dest.URL)
		// Mark in-progress before executing any SQL: if we can't durably record
		// that replay is starting, we must not proceed to run statements whose
		// completion state we then couldn't reliably track either -- abort here
		// rather than replay blind.
		if err := setDirectReseedArtifactState(finalDir, directReseedArtifactStateReplayInProgress); err != nil {
			msg := fmt.Sprintf("%s: record replay-in-progress state for artifact %s: %s", reseedStageSystemCatalogReplay, finalDir, err)
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "%s", msg)
			dest.JobsUpdateStateRuntimeOnly(task, msg, 5, 1)
			return errors.New(msg)
		}

		progressed, replayErr := func() (bool, error) {
			dbh, connErr := dest.GetNewDBConn()
			if connErr != nil {
				return false, connErr
			}
			defer dbh.Close()
			// GetConnNoBinlog, matching this function's unconditional RESET
			// MASTER/SET sql_log_bin=0 preamble above -- JobRejoinMysqldumpFromSource
			// always targets a slave reseed, so the catalogue replay connection
			// stays out of the binlog like the rest of this restore.
			conn, connErr := dest.GetConnNoBinlog(dbh)
			if connErr != nil {
				return false, connErr
			}
			defer conn.Close()
			return dest.restoreSystemCatalog(ctx, conn.Conn, filepath.Join(finalDir, directReseedSystemArtifactName))
		}()

		if replayErr != nil {
			// A failure before any statement committed (connection/setup failure,
			// or the very first statement erroring) is safe to retry from the
			// beginning; a failure after at least one commit is not, since most
			// --system=all statement classes besides INSTALL PLUGIN are not proven
			// replay-idempotent (see RetryDirectReseedSystemCatalog).
			failState := directReseedArtifactStateReplayFailed
			if !progressed {
				failState = directReseedArtifactStateReplayFailedSafe
			}
			if stateErr := setDirectReseedArtifactState(finalDir, failState); stateErr != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn,
					"Failed to record artifact state %s for %s after replay failure: %s", failState, finalDir, stateErr)
			}
			msg := fmt.Sprintf("%s: %s: %s", reseedStageSystemCatalogReplay, dest.URL, replayErr)
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "%s", msg)
			dest.JobsUpdateStateRuntimeOnly(task, msg, 5, 1)
			return errors.New(msg)
		}
		if err := setDirectReseedArtifactState(finalDir, directReseedArtifactStateReplaySucceeded); err != nil {
			// The DB replay itself succeeded, but we can't durably prove it: an
			// artifact whose recorded state doesn't reflect reality is a
			// retry-safety hazard (a later retry decision would trust a stale
			// state), so this is surfaced as a job failure rather than silently
			// proceeding to restart replication.
			msg := fmt.Sprintf("%s: replay succeeded but failed to record terminal state for artifact %s: %s", reseedStageSystemCatalogReplay, finalDir, err)
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "%s", msg)
			dest.JobsUpdateStateRuntimeOnly(task, msg, 5, 1)
			return errors.New(msg)
		}
	} else {
		artifactWriter.discard()
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo,
			"Direct reseed: no system-catalogue content found for %s; system replay phase skipped", dest.URL)
	}

	// Symmetric with StopAllSlaves above: restart every replication connection by
	// its real ConnectionName. StartSlave() alone would restart only the default
	// MasterConn channel, leaving a multi-source dest's other source connections
	// stopped after they were stopped for the RESET MASTER. Only reached after
	// phase two (if any) has succeeded -- replication must never restart on top
	// of a failed or skipped catalogue replay.
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Start slave after dump on %s", dest.URL)
	var slaveStartErrs []string
	for _, rep := range dest.NativeReplications().Rows() {
		if logs, err := dest.ReplicationChannelLink(rep.ConnectionName.String).Start(LinkByRejoin); err != nil {
			cluster.LogSQL(logs, err, dest.URL, "Rejoin", config.LvlErr, "Failed start slave channel '%s' after direct dump reseed on %s: %s", rep.ConnectionName.String, dest.URL, err)
			slaveStartErrs = append(slaveStartErrs, fmt.Sprintf("%s: %s", rep.ConnectionName.String, err.Error()))
		}
	}

	if len(slaveStartErrs) > 0 {
		// The dump/restore itself succeeded, but a node that didn't actually
		// rejoin replication is not a successful reseed -- report it as a
		// failure instead of "completed", or the dest is left both broken
		// and looking done.
		msg := fmt.Sprintf("%s: restore completed but failed to start replication channel(s) on %s: %s", reseedStageReplicationRestart, dest.URL, strings.Join(slaveStartErrs, "; "))
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "%s", msg)
		dest.JobsUpdateStateRuntimeOnly(task, msg, 5, 1)
		return errors.New(msg)
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Reseed slave from %s to %s finished", source.URL, dest.URL)
	dest.JobsUpdateStateRuntimeOnly(task, "Reseed completed", 3, 1)
	return nil
}

func (server *ServerMonitor) JobBackupBinlogSSH(binlogfile string, isPurge bool) error {
	cluster := server.ClusterGroup
	if err := cluster.preflightBackupEncryptionKey(); err != nil {
		return err
	}
	if !server.IsMaster() {
		return errors.New("Copy only master binlog")
	}
	if cluster.IsInFailover() {
		return errors.New("Cancel job copy binlog during failover")
	}
	if !cluster.Conf.BackupBinlogs {
		return errors.New("Copy binlog not enable")
	}
	if !cluster.Conf.OnPremiseSSH {
		return errors.New("On-premise SSH not enable, cannot backup via SSH")
	}

	//Skip setting in backup state due to batch purging
	if !isPurge {
		// the server's copy worker started it once no backup or snapshot runs (#2091)

		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Initiating backup binlog for %s", binlogfile)
		// never while the backup directory is snapshotted (#2091)
		server.beginBinlogCopy()
		defer server.endBinlogCopy()
		cluster.SetInBinlogBackupState(true)
		defer cluster.SetInBinlogBackupState(false)
	}

	server.SetBackingUpBinaryLog(true)
	defer server.SetBackingUpBinaryLog(false)

	client, err := server.GetCluster().OnPremiseConnect(server)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "OnPremise run job on %s: %s", server.URL, err)
		return err
	}
	defer client.Close()

	remotefile := server.GetBinaryLogDir() + "/" + binlogfile
	copyDir := server.binlogCopyDir()
	localfile := filepath.Join(copyDir, binlogfile)

	fileinfo, err := client.Sftp().Stat(remotefile)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Error while getting binlog file [%s] stat:  %s", remotefile, err)
		return err
	}

	err = client.Sftp().Download(remotefile, localfile)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Download binlog error:  %s", err)
		server.discardBinlogCopy(copyDir, binlogfile)
		return err
	}

	localinfo, err := os.Stat(localfile)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Error while getting backed up binlog file [%s] stat:  %s", localfile, err)
		server.discardBinlogCopy(copyDir, binlogfile)
		return err
	}

	if fileinfo.Size() != localinfo.Size() {
		err := errors.New("Remote filesize is different with downloaded filesize")
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Error while getting backed up binlog file [%s] stat:  %s", localfile, err)
		server.discardBinlogCopy(copyDir, binlogfile)
		return err
	}

	// Encryption runs on every successful copy, purge batch or not (same as
	// JobBackupBinlog): a purge-triggered fetch must not stay plaintext.
	if _, encErr := server.finalizeBinlogCopy(copyDir, binlogfile); encErr != nil {
		cluster.SetState("WARN0219", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(cluster.GetErrorList()["WARN0219"], server.URL, "binlog", encErr.Error()), ErrFrom: "JOB", ServerUrl: server.URL})
		return encErr
	}

	// a purge batch writes the binlog list once at its end
	if !isPurge {

		if idx := slices.Index(server.BinaryLogMetaToWrite, binlogfile); idx == -1 {
			server.BinaryLogMetaToWrite = append(server.BinaryLogMetaToWrite, binlogfile)
		}
		// no snapshot here: a snapshot is taken after a backup only, the binlogs copied since
		// the previous backup in it (#2091)
		server.WriteBackupBinlogMetadata()
	}
	return nil
}

func (server *ServerMonitor) InitiateJobBackupBinlog(binlogfile string, isPurge bool) error {
	cluster := server.ClusterGroup

	switch cluster.Conf.BinlogCopyMode {
	case "client", "mysqlbinlog":
		return server.JobBackupBinlog(binlogfile, isPurge)
	case "ssh":
		return server.JobBackupBinlogSSH(binlogfile, isPurge)
	case "script":
		return cluster.BinlogCopyScript(server, binlogfile, isPurge)
	}

	return errors.New("Wrong configuration for Backup Binlog Method!")
}

// waitAndSendSSTReady reports whether the target has signaled it's ready to
// receive the SST stream, checked once per WaitAndSendSST/WaitAndSendSSTStream
// retry-loop iteration.
//
// SQL mode: dbjobs_new.sh's only interface with repman is writing state=2
// (JobStateHalted) into this server's own replication_manager_schema.jobs
// row once it's opened its receiver and is blocked on accept -- so this
// polls that row via GetJobCount, exactly as before.
//
// API mode has no jobs table at all: dbjobs reports the same "ready to
// receive" signal through the job-state HTTP callback instead
// (handlerMuxServerJobState's "waiting" case, server/api_database.go),
// which JobsUpdateState records as JobStateHalted in the in-memory
// JobResults cache and, per jobsUpdateState's runtimeOnly path, never
// writes to SQL in this mode. Polling GetJobCount there would query a jobs
// row that can never exist, so this checks JobResults instead -- without
// it, the sender spins through the whole retry loop and times out even
// though dbjobs already signaled readiness.
func (server *ServerMonitor) waitAndSendSSTReady(task string) (bool, error) {
	cluster := server.ClusterGroup
	if cluster.Conf.SchedulerJobsMode == "api" {
		t := server.JobResults.Get(task)
		return t != nil && t.State == JobStateHalted, nil
	}

	conn, err := server.GetConnNoBinlog(server.Conn)
	if err != nil {
		return false, fmt.Errorf("Error connecting to %s: %s", server.URL, err)
	}
	defer conn.Close()

	count, err := server.GetJobCount(conn.Conn, task, JobStateHalted)
	if err != nil {
		return false, fmt.Errorf("Error getting task on %s: %s", server.URL, err)
	}
	return count > 0, nil
}

func (server *ServerMonitor) WaitAndSendSST(task string, filename string, uncompress bool, loop int) error {
	cluster := server.ClusterGroup

	if !server.HasReseedingState(task) {
		return fmt.Errorf("Server is not in reseeding state on %s", server.URL)
	}

	if server.Conn == nil {
		return fmt.Errorf("No connection pool on %s", server.URL)
	}

	server.setReseedPhase(ReseedPhaseWaitingReceiver)

	// Use iterative loop instead of recursion to avoid stack buildup
	maxLoop := cluster.Conf.SSTWaitMaxLoop
	retryDelay := time.Second * time.Duration(cluster.Conf.SSTWaitRetryDelay)

	for attempt := loop; attempt < maxLoop; attempt++ {
		ready, err := server.waitAndSendSSTReady(task)
		if err != nil {
			return err
		}

		// Check if job is ready (state=2/JobStateHalted, waiting for SST --
		// SQL row in SQL mode, JobResults entry in API mode)
		if ready {
			server.JobsUpdateState(task, "processing", JobStateRunning, 0)
			server.setReseedPhase(ReseedPhaseSendingSST)
			// Total is 0 (unknown) here: whether it's trustworthy depends on which
			// sender path actually runs (raw file send vs. decompress-then-send),
			// decided inside SSTRunSender/SSTRunSendFile. SSTRunSendFile fills it
			// in once it knows the on-disk file size; the gzip-decompress path
			// leaves it 0, since bytes sent (decompressed) don't match the
			// compressed file size on disk.
			server.beginReseedProgress(&ReseedProgress{Backup: filename, Tool: cluster.Conf.BackupPhysicalType}, 0)
			go func() {
				sendStart := time.Now()
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModSST, config.LvlInfo, "SST send for %s started at %s (file: %s)", task, sendStart.Format(time.RFC3339), filename)
				err := cluster.SSTRunSender(filename, server, uncompress, newReseedProgressSink(server))
				elapsed := time.Since(sendStart).Round(time.Second)
				if err != nil {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModSST, config.LvlErr, "SST send for %s failed after %s: %s", task, elapsed, err.Error())
					// done=0: JobsCheckErrors (srv_job.go) owns settling this row —
					// it finds done=0/state=5 rows, runs restic-cookie/mount cleanup
					// for reseed/flashback task names, then marks done=1 with End set.
					// Marking done=1 here would hide the row from that cleanup.
					server.JobsUpdateState(task, err.Error(), JobStateErrorExec, 0)
					return
				}
				server.setReseedPhase(ReseedPhaseApplyingBackup)
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModSST, config.LvlInfo, "SST send for %s completed in %s (started at %s)", task, elapsed, sendStart.Format(time.RFC3339))
			}()
			return nil
		}

		// Wait before retrying (not last iteration)
		if attempt < maxLoop-1 {
			time.Sleep(retryDelay)
		}
	}

	// done=0: see JobsCheckErrors ownership note above.
	server.JobsUpdateState(task, "Waiting more than max loop", JobStateErrorExec, 0)
	server.SetNeedRefreshJobs(true)
	return errors.New("Error: waiting for " + task + " more than max loop.")
}

func (server *ServerMonitor) WaitAndSendSSTStream(ctx context.Context, task string, sourceName string, uncompress bool, loop int, opener SSTStreamOpener) error {
	cluster := server.ClusterGroup

	if ctx == nil {
		ctx = context.Background()
	}

	if opener == nil {
		return fmt.Errorf("SST stream opener is nil")
	}

	if !server.HasReseedingState(task) {
		return fmt.Errorf("Server is not in reseeding state on %s", server.URL)
	}

	if server.Conn == nil {
		return fmt.Errorf("No connection pool on %s", server.URL)
	}

	server.setReseedPhase(ReseedPhaseWaitingReceiver)

	// Use iterative loop instead of recursion to avoid stack buildup
	// and ensure responsive context cancellation
	maxLoop := cluster.Conf.SSTWaitMaxLoop
	retryDelay := time.Second * time.Duration(cluster.Conf.SSTWaitRetryDelay)

	for attempt := loop; attempt < maxLoop; attempt++ {
		// Check context cancellation at start of each iteration
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("SST stream canceled: %w", err)
		}

		ready, err := server.waitAndSendSSTReady(task)
		if err != nil {
			return err
		}

		// Check if job is ready (state=2/JobStateHalted, waiting for SST --
		// SQL row in SQL mode, JobResults entry in API mode)
		if ready {
			server.JobsUpdateState(task, "processing", JobStateRunning, 0)
			server.setReseedPhase(ReseedPhaseSendingSST)
			// Total is 0 (unknown) here for the same reason as WaitAndSendSST:
			// sstSendStream fills it in from the opener's expectedSize, but only
			// when not decompressing on the fly (uncompress=true means bytes sent
			// won't match the source's expected/compressed size).
			server.beginReseedProgress(&ReseedProgress{Backup: sourceName, Tool: cluster.Conf.BackupPhysicalType}, 0)
			go func() {
				sendStart := time.Now()
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModSST, config.LvlInfo, "SST stream send for %s started at %s (source: %s)", task, sendStart.Format(time.RFC3339), sourceName)
				if err := ctx.Err(); err != nil {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModSST, config.LvlErr, "SST stream for %s canceled before start: %s", task, err)
					// done=0: see JobsCheckErrors ownership note in WaitAndSendSST.
					server.JobsUpdateState(task, err.Error(), JobStateErrorExec, 0)
					return
				}
				err = cluster.SSTRunSenderStream(sourceName, opener, server, uncompress, newReseedProgressSink(server))
				elapsed := time.Since(sendStart).Round(time.Second)
				if err != nil {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModSST, config.LvlErr, "SST stream send for %s failed after %s: %s", task, elapsed, err.Error())
					server.JobsUpdateState(task, err.Error(), JobStateErrorExec, 0)
					return
				}
				server.setReseedPhase(ReseedPhaseApplyingBackup)
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModSST, config.LvlInfo, "SST stream send for %s completed in %s (started at %s)", task, elapsed, sendStart.Format(time.RFC3339))
			}()
			return nil
		}

		// Wait before retrying, but allow context cancellation during wait
		select {
		case <-ctx.Done():
			return fmt.Errorf("SST stream canceled: %w", ctx.Err())
		case <-time.After(retryDelay):
			// Continue to next iteration
		}
	}

	server.JobsUpdateState(task, "Waiting more than max loop", JobStateErrorExec, 0)
	server.SetNeedRefreshJobs(true)
	return errors.New("Error: waiting for " + task + " more than max loop.")
}

// pointLogicalReseedReplica points the managed channel (replication-source-name) at the
// primary after a mysqldump restore, from the backup's position, and starts it when the
// restore succeeded:
//   - MySQL/Percona with GTID: auto-position; the dump's GTID_PURGED is the position.
//   - MariaDB with a GTID in the backup and GTID replication (not force-slave-no-gtid-mode):
//     gtid_slave_pos set from it (a backup writes it as a comment only), then
//     MASTER_USE_GTID=slave_pos.
//   - otherwise: the binary log file and position of the backup; a backup without them keeps
//     the positional pointing replication-manager computes.
//
// Multi-source replication is not supported: extra channels stay stopped, with a warning,
// for the operator. The GTID state is the backup's, as it is: the restore replaced the one
// their sources would resume from.
func (server *ServerMonitor) pointLogicalReseedReplica(meta *backupmgr.BackupMetadata, start, pointedBeforeRestore, dumpStarted bool) error {
	cluster := server.ClusterGroup
	if cluster.master == nil {
		return fmt.Errorf("point %s after the restore: no primary known", server.URL)
	}
	// A restore positions the link, never moves it (law T27, #2093): a link pointing to
	// another source than the primary is left as it is, stopped, WARN0252 saying why;
	// moving it is the rejoin's job.
	if ok, why := server.reseedLinkPointsToPrimary(); !ok {
		server.markReseedStoppedLinks([]string{cluster.Conf.MasterConn}, why+": the reseed does not move a link, rejoin the server")
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn,
			"Reseed of %s: %s; the link is left stopped, a rejoin moves it", server.URL, why)
		return nil
	}
	// The channels were stopped before the load. A dump that starts replication itself
	// (dumpStarted: an older backup's STOP SLAVE ... CHANGE MASTER ... START SLAVE) has started
	// the managed channel from the position it set: running or still connecting now, it is left
	// as it is; stopped, set back and started again, what it executed meanwhile would be applied
	// twice. Without that dump, a running channel is positioned as any other.
	if start && dumpStarted {
		ss, _, serr := server.ReplicationChannelLink(server.ReplicationSourceName).Status()
		if serr != nil && !errors.Is(serr, sql.ErrNoRows) {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Reseed of %s: replication status after the restore: %s", server.URL, serr)
		} else if serr == nil && reseedChannelActive(ss.SlaveIORunning.String, ss.SlaveSQLRunning.String) {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Replication of %s started by the restored dump, left as it is", server.URL)
			return nil
		}
	}
	gtid, file, pos := logicalReseedPosition(server.logicalRestorePosition.Load(), meta)
	// an older backup (--apply-slave-statements) restarts replication at the end of its own load
	// (START SLAVE / START ALL SLAVES): the position is set on stopped channels only
	if logs, err := server.StopAllSlaves(LinkByReseed); err != nil {
		cluster.LogSQL(logs, err, server.URL, "Rejoin", config.LvlErr, "Failed stop all slaves on server: %s %s", server.URL, err)
	}
	// the managed channel the dump's START SLAVE started: StopAllSlaves stops the channels of
	// the monitor's last status, which has none since the RESET SLAVE ALL of the reseed
	if pointedBeforeRestore {
		if logs, err := server.ReplicationLink().Stop(LinkByReseed); err != nil {
			cluster.LogSQL(logs, err, server.URL, "Rejoin", config.LvlErr, "Failed stop slave on server: %s %s", server.URL, err)
		}
	}
	var logs string
	var err error
	switch {
	case server.HasMySQLGTID():
		logs, err = cluster.pointSlaveToMasterWithMode(server, "MASTER_AUTO_POSITION", LinkByReseed)
	case server.IsMariaDB() && gtid != "" && server.HasGTIDReplication():
		if err = server.ExecQueryNoBinLog("SET GLOBAL gtid_slave_pos='"+strings.ReplaceAll(gtid, "'", "''")+"'", time.Second); err != nil {
			return fmt.Errorf("point %s after the restore: set gtid_slave_pos: %w", server.URL, err)
		}
		logs, err = cluster.pointSlaveToMasterWithMode(server, "SLAVE_POS", LinkByReseed)
	case file != "":
		// pointed before the restore (an older MySQL/Percona backup), the dump's START SLAVE may
		// have started replication at the dump's position already: what it executed since is
		// kept, set back to the dump's position it would be applied twice
		if ss, _, err := server.ReplicationChannelLink(server.ReplicationSourceName).Status(); pointedBeforeRestore && err == nil {
			exec, _ := strconv.ParseUint(ss.ExecMasterLogPos.String, 10, 64)
			if f := ss.RelayMasterLogFile.String; f > file || (f == file && exec > pos) {
				file, pos = f, exec
			}
		}
		opt := cluster.GetChangeMasterBaseOptForSlave(server, cluster.master, server.IsDelayed)
		opt.Logfile, opt.Logpos, opt.Mode = file, strconv.FormatUint(pos, 10), "POSITIONAL"
		logs, err = server.ReplicationLink().ChangeSource(SourceOf(opt), opt, LinkByReseed)
	default:
		logs, err = cluster.pointSlaveToMasterAutoDetect(server, LinkByReseed)
	}
	if err != nil {
		cluster.LogSQL(logs, err, server.URL, "Rejoin", config.LvlErr, "Failed to point %s to the primary after the restore: %s", server.URL, err)
		return fmt.Errorf("point %s after the restore: %w", server.URL, err)
	}
	if !start {
		return nil
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Start slave after dump on %s", server.URL)
	if logs, err := server.ReplicationLink().Start(LinkByReseed); err != nil {
		cluster.LogSQL(logs, err, server.URL, "Rejoin", config.LvlErr, "Failed start slave after dump on %s: %s", server.URL, err)
		return fmt.Errorf("start replication of %s after the restore: %w", server.URL, err)
	}
	var paused, pausedChannels []string
	for _, rep := range server.NativeReplications().Rows() {
		if channel := rep.ConnectionName.String; channel != server.ReplicationSourceName {
			paused = append(paused, fmt.Sprintf("%s (source %s:%s)", channel, rep.MasterHost.String, rep.MasterPort.String))
			pausedChannels = append(pausedChannels, channel)
		}
	}
	// the managed channel runs again; the others stay stopped for review, WARN0252 naming them
	server.markReseedStoppedLinks(pausedChannels, "other replication sources stopped for the restore, left for review (multi-source is not supported by the reseed)")
	if len(paused) > 0 {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn,
			"managed channel recovered; extra replication source(s) left stopped for operator review (multi-source is not supported by the reseed): %s on %s", strings.Join(paused, ", "), server.URL)
	}
	return nil
}

// reseedChannelActive reports whether a channel's thread states (Slave_IO_Running,
// Slave_SQL_Running) show it started: a thread running, or the IO thread still connecting, as
// it is right after START SLAVE.
func reseedChannelActive(ioRunning, sqlRunning string) bool {
	return ioRunning == "Yes" || ioRunning == "Connecting" || sqlRunning == "Yes"
}

// dumpHasActiveChangeMaster reports whether the mysqldump file at path (gzip or plain SQL) sets
// a replication position with an active CHANGE MASTER / CHANGE REPLICATION SOURCE, as older
// backups (--master-data=1, --apply-slave-statements) do; the backups of this release write it
// as a comment. Only the header is read: the position comes before the first table data. A
// splitdump directory has none.
func dumpHasActiveChangeMaster(path string) (bool, error) {
	return dumpHeaderHas(path, func(l string) bool {
		return strings.HasPrefix(l, "CHANGE MASTER TO") || strings.HasPrefix(l, "CHANGE REPLICATION SOURCE TO")
	})
}

// dumpStartsReplication reports whether the mysqldump file at path (gzip or plain SQL) starts
// replication at the end of its own load from the position it sets: an older backup written
// with --apply-slave-statements (--apply-replica-statements) stops replication in its header
// (STOP SLAVE, STOP REPLICA, STOP ALL SLAVES) and starts it in its footer. The position must be
// active too, before the START (dumpReplicationStatements): with --master-data=2 /
// --dump-slave=2 it is a comment and the START resumes from the server's old position. A
// splitdump directory has none: the splitter leaves the START out of its files.
func dumpStartsReplication(path string) (bool, error) {
	stops, positioned, err := dumpReplicationStatements(path)
	return stops && positioned, err
}

// dumpStartsReplicationUnpositioned reports a mysqldump file that stops and starts replication
// (--apply-slave-statements) with its position as a comment (--dump-slave=2): its START would
// resume from the server's old position before repman positions it, so a reseed refuses it. A
// header that can not be read is not refused: the restore reads the same file and fails.
func dumpStartsReplicationUnpositioned(path string) (bool, error) {
	stops, positioned, err := dumpReplicationStatements(path)
	return stops && !positioned, err
}

// errDumpStartsUnpositioned is the refusal of a reseed or child seed from such a dump, returned
// for the caller to log once.
func errDumpStartsUnpositioned(path string) error {
	return fmt.Errorf("backup %s starts replication from the old position (--apply-slave-statements, position as a comment): take a new backup", path)
}

// dumpReplicationStatements reads the mysqldump file at path: whether it stops replication in
// its header (dumpStopLine, written with the START of its footer) and whether it sets an active
// position (dumpPositionLine). The header decides in one pass, and every backup written without
// the apply statements has no STOP there. A MariaDB dump whose header stops replication without
// a position is read on to its START (#2118): the MariaDB client with --gtid writes the SET
// GLOBAL gtid_slave_pos of --master-data=1 / --dump-slave=1 after the table data, just before
// the START, as v3.1.43's backups have it (MariaDB 11.4.13 client, read in the lab); with
// --master-data=2 / --dump-slave=2 that line is a comment too, and the dump stays unpositioned.
// A MySQL or Percona dump is decided by its header alone, as before.
func dumpReplicationStatements(path string) (stops, positioned bool, err error) {
	mariadb := false
	_, err = dumpHeaderHas(path, func(l string) bool {
		if strings.HasPrefix(l, "-- MariaDB dump") {
			mariadb = true
		}
		if dumpStopLine(l) {
			stops = true
		}
		if dumpPositionLine(l) {
			positioned = true
		}
		return stops && positioned
	})
	if err != nil || !stops || positioned || !mariadb {
		return stops, positioned, err
	}
	_, err = dumpLinesHave(path, false, func(l string) bool {
		if strings.HasPrefix(l, "SET GLOBAL gtid_slave_pos") {
			positioned = true
		}
		return dumpStartLine(l)
	})
	return stops, positioned, err
}

// dumpStopLine is a dump's STOP of replication (--apply-slave-statements,
// --apply-replica-statements), on a line of its own.
func dumpStopLine(l string) bool {
	return l == "STOP SLAVE;" || l == "STOP REPLICA;" || l == "STOP ALL SLAVES;"
}

// dumpStartLine is a dump's START of replication, the footer of its STOP, on a line of its own.
func dumpStartLine(l string) bool {
	return l == "START SLAVE;" || l == "START REPLICA;" || l == "START ALL SLAVES;"
}

// dumpPositionLine is an active replication position, not a comment: SET GLOBAL
// gtid_slave_pos, or a CHANGE MASTER / CHANGE REPLICATION SOURCE naming a binary log file.
// MariaDB's CHANGE MASTER TO MASTER_USE_GTID=slave_pos alone sets the mode, not the position.
func dumpPositionLine(l string) bool {
	return strings.HasPrefix(l, "SET GLOBAL gtid_slave_pos") ||
		((strings.HasPrefix(l, "CHANGE MASTER ") || strings.HasPrefix(l, "CHANGE REPLICATION SOURCE TO")) &&
			(strings.Contains(l, "MASTER_LOG_FILE") || strings.Contains(l, "SOURCE_LOG_FILE")))
}

// dumpHeaderHas reports whether a line of the header of the mysqldump file at path (gzip or
// plain SQL), before its first table data, matches. A splitdump directory has no header.
func dumpHeaderHas(path string, match func(line string) bool) (bool, error) {
	return dumpLinesHave(path, true, match)
}

// dumpLinesHave reports whether a line of the mysqldump file at path (gzip or plain SQL)
// matches, reading its header only (up to its first table data) or the whole file. A splitdump
// directory has neither.
func dumpLinesHave(path string, headerOnly bool, match func(line string) bool) (bool, error) {
	if !strings.HasSuffix(path, ".sql.gz") && !strings.HasSuffix(path, ".sql") {
		return false, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	var r io.Reader = f
	if strings.HasSuffix(path, ".gz") {
		zr, err := gzip.NewReader(f)
		if err != nil {
			return false, err
		}
		defer zr.Close()
		r = zr
	}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 64<<20)
	for sc.Scan() {
		l := sc.Text()
		if match(l) {
			return true, nil
		}
		if headerOnly && (strings.HasPrefix(l, "-- Dumping data for table") || strings.HasPrefix(l, "INSERT INTO")) {
			return false, nil
		}
	}
	return false, sc.Err()
}

// logicalReseedPosition is the replication position a mysqldump reseed points the replica
// at: the one read from the restored dump, else the one its backup recorded. A dump made
// with --source-data=0 has none.
func logicalReseedPosition(restored *splitdump.Metadata, meta *backupmgr.BackupMetadata) (gtid, file string, pos uint64) {
	if restored != nil && (restored.GTID != "" || restored.File != "") {
		return restored.GTID, restored.File, restored.Position
	}
	if meta != nil {
		return meta.BinLogGtid, meta.BinLogFileName, meta.BinLogFilePos
	}
	return "", "", 0
}

// ProcessReseedLogical runs the logical reseed job of the task the replica is armed for.
func (server *ServerMonitor) ProcessReseedLogical(task string) error {
	_, err := server.processReseedLogical(task)
	return err
}

// processReseedLogical is ProcessReseedLogical, and says the generation of the reservation the job ran under, for the
// caller's own end-of-job writes (whileOwningReservation).
func (server *ServerMonitor) processReseedLogical(task string) (uint64, error) {
	// The payload is read first, with the generation, under the lock of the publication mark (reseedJobPayload).
	jobPayload, gen, published := server.reseedJobPayload(task)
	if !published {
		// a request for an archived backup armed the task after the dispatcher looked at its gate and has not
		// stored its job: the entry is not this job's to run, and nothing of the replica is touched
		return gen, errReseedNotPublished
	}
	if hook := reseedJobOwnedHook; hook != nil {
		hook(server, task, gen)
	}
	return gen, server.runLogicalReseedJob(task, gen, jobPayload)
}

// reseedJobOwnedHook is a test seam, nil in production: called by processReseedLogical once the job has read its payload
// (and so owns the staged copy the payload names, reseedJobPayload) and before it runs.
var reseedJobOwnedHook func(server *ServerMonitor, task string, gen uint64)

func (server *ServerMonitor) runLogicalReseedJob(task string, gen uint64, jobPayload string) error {
	cluster := server.ClusterGroup
	master := cluster.GetMaster()

	// The reservation this job runs under is the one of generation gen. A cancel releases it while the job still runs and
	// a request can reserve the task again, and store its own job entry: the job then does not release the armed state,
	// write the task entry or mark the reseed failed, which are that request's. Its writes are made while it owns the
	// reservation (whileOwningReservation, which excludes the publication of a request's entry).
	entryUpdate := func(result string, state, done int) {
		server.whileOwningReservation(gen, task, fmt.Sprintf("entry state=%d done=%d", state, done), func() { server.JobsUpdateStateRuntimeOnly(task, result, state, done) })
	}
	markFailed := func(err error) {
		server.whileOwningReservation(gen, task, "failure mark", func() { server.MarkReseedFailed(err) })
	}
	// The payload is read and parsed once, first: an archived backup the request fetched and staged is
	// this job's to remove whichever way the job ends, an early refusal below included (the primary is
	// gone, the replica is no longer armed). Only the directory the payload names, once it passes the
	// checks of removeJobStagedWork, is removed. A payload that can not be read names no staged backup
	// and is reported here, so an early refusal does not hide it; a job with no payload (an unstaged job)
	// has nothing to report.
	payload, payloadErr := parseJobPayload(jobPayload)
	if payloadErr != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Invalid payload for %s on %s: %s; no staged backup can be identified from it", task, server.URL, payloadErr)
	}
	stagedBackup := stagedSelectionFromPayload(payload) // an archived backup the request fetched and checked (explicit id)
	stagedReleased := false
	releaseStaged := func() {
		if !stagedReleased {
			stagedReleased = true
			server.removeJobStagedWork(task, stagedBackup)
		}
	}
	defer releaseStaged()

	if err := server.refuseColumnstoreReplicaDump(); err != nil {
		return err
	}

	//Prevent multiple reseed
	if !server.reseedHeldBy(task, gen) {
		return fmt.Errorf("Server is not in %s state", task)
	}

	if master == nil {
		return errors.New("No master found")
	}

	if master != nil && cluster.Conf.SuperReadOnly && master.URL != server.URL && server.HasSuperReadOnlyCapability() {
		cluster.SetState("WARN0114", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0114"], server.URL), ErrFrom: "JOB"})
		return errors.New("Slave is in super read-only")
	}

	backupType := cluster.Conf.BackupLogicalType
	payloadBackupPath := ""
	selectedBackupID, selectedBackupSource := "", "" // the backup the request chose and checked (#2398)
	requestStopAttempted := false                    // the request attempted to stop the link and recorded it (WARN0252)
	splitUser := false
	splitUserOverride := false
	skipMetadata := false
	isPITR := server.PointInTimeMeta.IsInPITR

	parseBool := func(value string) (bool, bool) {
		trimmed := strings.TrimSpace(value)
		if trimmed == "" {
			return false, false
		}
		parsed, err := strconv.ParseBool(trimmed)
		if err != nil {
			return false, false
		}
		return parsed, true
	}

	if payloadErr == nil && payload != nil {
		if v := strings.TrimSpace(payload["backup_type"]); v != "" {
			backupType = v
		}
		if v := strings.TrimSpace(payload["backup_path"]); v != "" {
			payloadBackupPath = filepath.Clean(v)
		}
		selectedBackupID = strings.TrimSpace(payload[reseedSelectedBackupID])
		selectedBackupSource = strings.TrimSpace(payload[reseedSelectedBackupSource])
		requestStopAttempted = strings.TrimSpace(payload[reseedRequestStopAttempted]) == "true"
		if parsed, ok := parseBool(payload["split_user"]); ok {
			splitUser = parsed
		}
		if parsed, ok := parseBool(payload["split_user_override"]); ok {
			splitUserOverride = parsed
		}
		if parsed, ok := parseBool(payload["skip_metadata"]); ok {
			skipMetadata = parsed
		}
		if parsed, ok := parseBool(payload["is_pitr"]); ok {
			isPITR = parsed
		}
	}

	defer func() {
		// the staged copy goes first: the replica is released once it is removed, as it was
		releaseStaged()
		server.releaseReseedOf(gen)
	}()

	// An archived backup the request chose by id and staged: restored from its copy, with its
	// own record, or refused. Its work directory is the request's, removed when the job ends
	// (releaseStaged, above).
	var stagedMeta *backupmgr.BackupMetadata
	if stagedBackup != nil {
		rec, err := server.recheckStagedArchiveBackup(newReseedProbe(master), stagedBackup, master)
		if err != nil {
			server.setLogicalJobRefusal(master, err.Error(), requestStopAttempted)
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Logical reseed of %s refused before the restore: %s", server.URL, err)
			return err
		}
		if rec.BackupTool != backupType {
			err := fmt.Errorf("the request restores a %s backup, the staged record of backup %d is a %s one", backupType, rec.Id, rec.BackupTool)
			server.setLogicalJobRefusal(master, err.Error(), requestStopAttempted)
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Logical reseed of %s refused before the restore: %s", server.URL, err)
			return err
		}
		stagedMeta = rec
	}

	// A request that chose its backup (the default reseed) restores that one or refuses: the
	// primary can have purged, or changed, since the request, and the file must still be the
	// one that was checked. Explicit-ID, path and point-in-time reseeds carry no choice.
	if selectedBackupID != "" {
		if err := server.recheckSelectedReseedBackup(selectedBackupID, selectedBackupSource, payloadBackupPath, master); err != nil {
			server.setLogicalJobRefusal(master, err.Error(), requestStopAttempted)
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Logical reseed of %s refused before the restore: %s", server.URL, err)
			return err
		}
	}

	if cluster.Conf.BackupLoadScript != "" {
		// A backup chosen by id from its archive, staged and checked, is restored by this job or not at
		// all: the script is not told which backup to restore. Set after the request was accepted, it
		// refuses here, before the link is stopped or repointed and before the script runs; the staged
		// copy is removed with the job (the deferred removal above).
		if stagedBackup != nil {
			err := fmt.Errorf("backup %d is kept only in its archive and %s", stagedBackup.ID, archiveStageLoadScriptRefusal(cluster.Conf.BackupLoadScript))
			server.setLogicalJobRefusal(master, err.Error(), requestStopAttempted)
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Logical reseed of %s refused before the restore: %s", server.URL, err)
			return err
		}
		// Stamp the real start time now, before the potentially slow work below
		// (StopSlave, pointSlaveToMaster, the restore itself). No JobInsertTask
		// call anywhere in this function, in any scheduler state, so there is
		// never a DB row for a logical reseed task run.
		entryUpdate("processing", 1, 0)

		if !isPITR {
			logs, err := server.ReplicationLink().Stop(LinkByReseed)
			if err != nil {
				cluster.LogSQL(logs, err, server.URL, "Rejoin", config.LvlErr, "Failed stop slave on server: %s %s", server.URL, err)
			}

			if server.DBVersion.IsMySQLOrPercona() {
				if server.HasMySQLGTID() {
					cluster.pointSlaveToMasterWithMode(server, "MASTER_AUTO_POSITION", LinkByReseed)
				} else {
					cluster.pointSlaveToMasterPositional(server, LinkByReseed)
				}
			} else {
				cluster.pointSlaveToMasterWithMode(server, "SLAVE_POS", LinkByReseed)
			}
		}

		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Receive reseed logical backup %s request for server: %s", backupType, server.URL)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Using script from backup-load-script on %s", server.URL)
		if err := server.JobReseedBackupScript(); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Error reseed %s on %s: %s", backupType, server.URL, err.Error())
			markFailed(err)
			entryUpdate(err.Error(), 5, 1)
			return err
		}
		entryUpdate("Reseed completed", 3, 1)
		return nil
	}

	if backupType == config.ConstBackupLogicalTypeDumpling {
		return errors.New("Logical reseed with dumpling is not supported")
	}
	if backupType == config.ConstBackupLogicalTypeRiver {
		return errors.New("Logical reseed with internal backup type is not supported")
	}
	if backupType != config.ConstBackupLogicalTypeMysqldump && backupType != config.ConstBackupLogicalTypeMydumper {
		return fmt.Errorf("Logical reseed backup type %s is not supported", backupType)
	}

	// Stamp the real start time now, before the potentially slow work below
	// (StopSlave, pointSlaveToMaster, the restore itself). No JobInsertTask
	// call anywhere in this function, in any scheduler state, so there is
	// never a DB row for a logical reseed task run.
	entryUpdate("processing", 1, 0)

	useMaster := true
	source := master
	var dest string
	var destCandidates []string
	switch backupType {
	case config.ConstBackupLogicalTypeMysqldump:
		dest = "mysqldump.sql.gz"
		destCandidates = []string{"mysqldump.sql.gz", "splitdump"}
	case config.ConstBackupLogicalTypeMydumper:
		dest = "mydumper"
	}
	if len(destCandidates) == 0 {
		destCandidates = []string{dest}
	}

	var backupfile string
	if stagedMeta != nil {
		// the staged copy, checked above: never another backup, whatever the path is
		backupfile = stagedMeta.Dest
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Using staged copy %s of backup %d for %s", backupfile, stagedMeta.Id, task)
	} else if payloadBackupPath != "" {
		// a request that chose its backup never resolves another one here (#2398)
		accepted, perr := cluster.acceptLogicalPayloadPath(payloadBackupPath, selectedBackupID != "")
		if perr != nil {
			server.setLogicalJobRefusal(master, perr.Error(), requestStopAttempted)
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Logical reseed of %s refused before the restore: %s", server.URL, perr)
			return perr
		}
		switch {
		case accepted != "":
			backupfile = accepted
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Using payload backup path %s for %s", backupfile, task)
		case strings.EqualFold(payloadBackupPath, "STREAM"):
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Logical reseed payload path indicates STREAM for %s; falling back to discovered backup", task)
		default:
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Payload backup path not found for %s (%s); falling back to discovered backup", task, payloadBackupPath)
		}
	}

	if backupfile == "" && stagedMeta == nil {
		bckserver := cluster.GetBackupServer()
		if bckserver != nil && bckserver.HasBackupTypeCookie(backupType) {
			if resolved, ok := resolveLogicalBackupPathFromMeta(bckserver, backupType); ok {
				backupfile = resolved
				useMaster = false
				source = bckserver
			} else if resolved, ok := findExistingBackupPath(bckserver, destCandidates); ok {
				backupfile = resolved
				useMaster = false
				source = bckserver
			} else {
				//Remove false cookie
				bckserver.DelBackupTypeCookie(backupType)
			}
		}

		if backupfile == "" {
			if resolved, ok := resolveLogicalBackupPathFromMeta(master, backupType); ok {
				backupfile = resolved
			} else if resolved, ok := findExistingBackupPath(master, destCandidates); ok {
				backupfile = resolved
			} else {
				backupfile = master.GetMyBackupDirectory() + dest
			}
		}

		if useMaster {
			if cluster.isDiscoveredBackupPath(backupfile) {
				return fmt.Errorf("No backup file found on master for %s: %s was discovered in the backup folder, reseed from it on request", backupType, backupfile)
			}
			if err := cluster.backupFileLocked(backupfile); err != nil {
				return fmt.Errorf("No usable backup file on master for %s: %w", backupType, err)
			}
			if !cluster.backupArtifactExists(backupfile) {
				//Remove false cookie
				master.DelBackupTypeCookie(backupType)
				return fmt.Errorf("No backup file found on master for %s", backupType)
			}
		}
	}

	// the record the position is read from is the chosen backup's own, on the server it was
	// taken on, not the primary's (#2398)
	if selectedBackupID != "" && backupfile == payloadBackupPath {
		if chosen := cluster.GetServerFromURL(selectedBackupSource); chosen != nil {
			source = chosen
		}
	}
	meta := snapshotLogicalBackupMeta(source)
	if stagedMeta != nil {
		// the chosen record's own, matched to the staged path: never the source's last backup's
		meta = stagedMeta
	}
	var splitUserOverridePtr *bool
	if splitUserOverride {
		// A stable copy, not &splitUser: splitUser itself is about to be
		// reassigned by the call below, and taking its address here would
		// rely on Go's RHS-before-assignment evaluation order to read the
		// pre-reassignment value -- correct today, but fragile and non-obvious.
		overrideVal := splitUser
		splitUserOverridePtr = &overrideVal
	}
	// Re-resolved from fresh meta (not trusted from the payload's stored
	// split_user value) so a reseed prepared earlier and processed later
	// re-validates trust at execution time rather than inheriting whatever
	// prepare time computed -- metadata or the source server can have changed
	// in between (see resolveLogicalReseedUserRestore).
	restoreUser, splitUser, userRestoreAssessment := resolveLogicalReseedUserRestore(cluster, backupType, backupfile, meta, splitUserOverridePtr)

	// A mysqldump reseed follows the replica setup procedures of MySQL and MariaDB: stop
	// replication, load the dump, then point the replica and start it. The managed channel is
	// pointed after the load, by name (pointLogicalReseedReplica): a dump never names a
	// channel, and pointed with auto-position before the load a MySQL replica refuses the
	// file/position CHANGE MASTER of an older --master-data=1 backup (error 1776).
	pointAfterRestore := !isPITR && backupType == config.ConstBackupLogicalTypeMysqldump
	if pointAfterRestore {
		// refused before anything is stopped or loaded: its START would run replication from
		// the old position before the reseed positions it
		if unpositioned, derr := dumpStartsReplicationUnpositioned(backupfile); derr == nil && unpositioned {
			return errDumpStartsUnpositioned(backupfile)
		}
	}
	pointedBeforeRestore := false
	// false once the gate finds the link pointing to another source: nothing positions or
	// starts it after the restore, it stays stopped with WARN0252 (law T27, #2093)
	linkOnSource := true

	// Set replication master to current master if not PITR
	if pointAfterRestore {
		// every channel: the restore replaces the data all of them apply to. STOP is not DROP
		// (law T27): each channel stopped is recorded, WARN0252 until it runs again.
		server.markReseedStoppedLinks(server.replicationChannels(), "restore of "+backupfile)
		if logs, err := server.StopAllSlaves(LinkByReseed); err != nil {
			cluster.LogSQL(logs, err, server.URL, "Rejoin", config.LvlErr, "Failed stop all slaves on server: %s %s", server.URL, err)
		}
		// The positions and relay logs are cleared, the link kept (RESET SLAVE without ALL,
		// #2093): an older backup (--master-data=1, --apply-slave-statements) carries its own
		// CHANGE MASTER and START SLAVE, which must not start replication from an old position
		// before the position is set below. With several channels it is skipped.
		if len(server.NativeReplications()) <= 1 {
			if logs, err := server.ReplicationLink().ResetPositions(LinkByReseed); err != nil && !noReplicationChannel(err) {
				cluster.LogSQL(logs, err, server.URL, "Rejoin", config.LvlErr, "Failed reset slave positions on server: %s %s", server.URL, err)
			}
			// MySQL/Percona: an older backup's own START SLAVE fails on a replica without a
			// primary (error 1200, where MariaDB's START ALL SLAVES starts nothing), and the
			// restore stops there. Pointed at the primary first (no position, not started), the
			// dump's CHANGE MASTER sets the position and its START SLAVE starts replication there.
			if ok, _ := server.reseedLinkPointsToPrimary(); ok && server.DBVersion.IsMySQLOrPercona() && cluster.master != nil {
				if active, err := dumpHasActiveChangeMaster(backupfile); err != nil {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Can not read the replication statements of %s: %s", backupfile, err)
				} else if active {
					opt := cluster.GetChangeMasterBaseOptForSlave(server, cluster.master, server.IsDelayed)
					if logs, err := server.ReplicationLink().ChangeSource(SourceOf(opt), opt, LinkByReseed); err != nil {
						cluster.LogSQL(logs, err, server.URL, "Rejoin", config.LvlErr, "Failed to point %s to the primary before the restore: %s", server.URL, err)
					} else {
						pointedBeforeRestore = true
						cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Backup %s carries active replication statements: %s pointed to the primary before the restore", backupfile, server.URL)
					}
				}
			}
		}
	} else if !isPITR {
		logs, err := server.ReplicationLink().Stop(LinkByReseed)
		if err != nil && !noReplicationChannel(err) {
			cluster.LogSQL(logs, err, server.URL, "Rejoin", config.LvlErr, "Failed stop slave on server: %s %s", server.URL, err)
		}
		server.markReseedStoppedLinks([]string{cluster.Conf.MasterConn}, "restore of "+backupfile)

		// positioned on its source only: a link pointing elsewhere is not moved (law T27)
		var pointLogs string
		var pointErr error
		if ok, why := server.reseedLinkPointsToPrimary(); !ok {
			linkOnSource = false
			server.markReseedStoppedLinks([]string{cluster.Conf.MasterConn}, why+": the reseed does not move a link, rejoin the server")
		} else if server.DBVersion.IsMySQLOrPercona() {
			if server.HasMySQLGTID() {
				pointLogs, pointErr = cluster.pointSlaveToMasterWithMode(server, "MASTER_AUTO_POSITION", LinkByReseed)
			} else {
				pointLogs, pointErr = cluster.pointSlaveToMasterPositional(server, LinkByReseed)
			}
		} else {
			pointLogs, pointErr = cluster.pointSlaveToMasterWithMode(server, "SLAVE_POS", LinkByReseed)
		}
		if pointErr != nil {
			cluster.LogSQL(pointLogs, pointErr, server.URL, "Rejoin", config.LvlErr, "Failed to point %s to the primary before the restore: %s", server.URL, pointErr)
			// Error 3079, a MySQL/Percona replica with several channels and the managed one not
			// named: the statement did nothing and the relay log of the link stays in place. The
			// restore that follows would put the data back to the backup and the replica would
			// resume past the transactions it applied before, replication started, data short.
			// The reseed ends here, before anything is loaded; the link stays stopped and WARN0252
			// says so (law T27). Any other positioning error is logged above and the reseed goes on
			// as it always did: some failed states, a restore that stopped half-way, are repaired by
			// the next restore.
			if server.DBVersion.IsMySQLOrPercona() && isReplicaMultipleChannelsError(pointErr) {
				err := fmt.Errorf("reseed %s cancelled before the restore: positioning on the primary failed: %w", server.URL, pointErr)
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Error reseed %s on %s: %s", backupType, server.URL, err.Error())
				markFailed(err)
				entryUpdate(err.Error(), 5, 1)
				return err
			}
		}
	}

	// cancellable through job-cancel/<task>: a started logical restore ran on a background
	// context, job-cancel found nothing to cancel ("task already started") and the restore
	// went to its end
	ctx, cancel := context.WithCancel(withReseedGen(context.Background(), gen))
	defer cancel()
	server.registerJobCancel(task, cancel)
	defer server.clearJobCancel(task)
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Receive reseed logical backup %s request for server: %s", backupType, server.URL)
	if splitUserOverride {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo,
			"Using split-user override=%t for reseed logical backup from path %s on %s", splitUser, backupfile, server.URL)
	}
	// userRestoreAssessment was already resolved above (alongside
	// splitUser/restoreUser) from the same fresh meta -- re-derived at
	// execution start rather than parsed back out of the payload, so a reseed
	// prepared earlier and processed later still tells the same story now,
	// not just at prepare time (see resolveLogicalReseedUserRestore).
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Logical reseed user/system restore for %s: %s", server.URL, userRestoreAssessment.Message)

	var err error
	if backupType == config.ConstBackupLogicalTypeMysqldump {
		server.logicalRestorePosition.Store(nil)
		if skipMetadata {
			err = server.reseedMysqldumpWithSplitdump(ctx, backupfile, restoreUser)
		} else {
			err = server.reseedMysqldumpWithMetadata(ctx, backupfile, restoreUser, meta)
		}
		if pointAfterRestore {
			// an older backup's own STOP SLAVE ... START SLAVE (--apply-slave-statements)
			dumpStarted, derr := dumpStartsReplication(backupfile)
			if derr != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Can not read the replication statements of %s: %s", backupfile, derr)
			}
			// a failed restore too: the replica is never left without its primary
			if perr := server.pointLogicalReseedReplica(matchLogicalReseedBackupMeta(meta, backupfile), err == nil, pointedBeforeRestore, dumpStarted); perr != nil && err == nil {
				err = perr
			}
		}
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Error reseed %s on %s: %s", backupType, server.URL, err.Error())
			markFailed(err)
			entryUpdate(err.Error(), 5, 1)
			return err
		}

		if server.IsSlave && !isPITR && !pointAfterRestore && linkOnSource {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Start slave after dump on %s", server.URL)
			server.ReplicationLink().Start(LinkByReseed)
		}

		entryUpdate("Reseed completed", 3, 1)
		return nil
	}

	if backupType == config.ConstBackupLogicalTypeMydumper {
		// the managed default options are adapted on this shared replica reseed path (#2433), except a PITR and the
		// staging refresh, whose reload also comes here
		if isOrdinaryMyLoaderReseed(isPITR, cluster.IsRefreshStaging, cluster.IsActiveStagingServer(server)) {
			err = server.jobReseedMyLoader(ctx, backupfile, cluster.Conf.BackupRestoreMysqlUser, false, true)
		} else {
			err = server.jobReseedMyLoader(ctx, backupfile, cluster.Conf.BackupRestoreMysqlUser, false, false)
		}
		// the primary's position applies to a link pointing to the primary only (law T27)
		if err == nil && server.IsSlave && !isPITR && linkOnSource {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Parsing mydumper metadata ")
			meta, err2 := cluster.JobMyLoaderParseMeta(backupfile)
			if err2 != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "MyLoader metadata parsing: %s", err2)
				err = err2
			} else {
				err = server.applyMyLoaderReplicaPosition(meta)
			}

			if err == nil {
				server.ReplicationLink().Start(LinkByReseed)
			}
		}

		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Error reseed %s on %s: %s", backupType, server.URL, err.Error())
			markFailed(err)
			entryUpdate(err.Error(), 5, 1)
			return err
		}

		entryUpdate("Reseed completed", 3, 1)
		return nil
	}

	return fmt.Errorf("Logical reseed backup type %s is not supported", backupType)
}

func (server *ServerMonitor) ProcessReseedPhysical(task string) error {
	cluster := server.ClusterGroup
	master := cluster.GetMaster()

	//Prevent multiple reseed
	if !server.HasReseedingState(task) {
		return fmt.Errorf("Server is not in %s state: %w", task, errServerNotReseeding)
	}

	if master == nil {
		return errors.New("No master found")
	}

	if master != nil && cluster.Conf.SuperReadOnly && master.URL != server.URL && server.HasSuperReadOnlyCapability() {
		cluster.SetState("WARN0114", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0114"], server.URL), ErrFrom: "JOB"})
		return errors.New("Slave is in super read-only")
	}

	backupType := cluster.Conf.BackupPhysicalType
	payloadBackupPath := ""
	selectedBackupID, selectedBackupSource := "", "" // the backup the request chose and checked (#2398)
	resticSnapshotID := ""
	resticSourcePath := ""
	if taskInfo := server.JobResults.Get(task); taskInfo != nil && taskInfo.Payload != "" {
		payload := make(map[string]string)
		if err := json.Unmarshal([]byte(taskInfo.Payload), &payload); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Invalid payload for %s on %s: %s", task, server.URL, err)
		} else {
			if v := strings.TrimSpace(payload["backup_type"]); v != "" {
				if v != backupType {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Using payload backup type %s for %s (was %s)", v, task, backupType)
				}
				backupType = v
			}
			if v := strings.TrimSpace(payload["backup_path"]); v != "" {
				payloadBackupPath = filepath.Clean(v)
			}
			if v := strings.TrimSpace(payload["restic_snapshot_id"]); v != "" {
				resticSnapshotID = v
			}
			if v := strings.TrimSpace(payload["restic_source_path"]); v != "" {
				resticSourcePath = v
			}
			selectedBackupID = strings.TrimSpace(payload[reseedSelectedBackupID])
			selectedBackupSource = strings.TrimSpace(payload[reseedSelectedBackupSource])
		}
	}

	// A request that chose its backup (the default reseed) sends that one or refuses (#2398).
	// The replica's channels were stopped and repointed when the reseed was requested.
	if selectedBackupID != "" {
		if err := server.recheckSelectedPhysicalReseedBackup(selectedBackupID, selectedBackupSource, payloadBackupPath, backupType, master); err != nil {
			server.setReseedRefusal(true, master, err.Error(), reseedRefusedAtPhysicalJob)
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Physical reseed of %s refused before the restore: %s", server.URL, err)
			return err
		}
	}

	useMaster := true
	backupext := ".xbtream"
	if cluster.Conf.CompressBackups {
		backupext = backupext + ".gz"
	}

	file := backupType + backupext
	backupfile := master.GetMyBackupDirectory() + file

	if payloadBackupPath != "" {
		if strings.EqualFold(payloadBackupPath, "STREAM") {
			if cluster.ResticManager == nil {
				return fmt.Errorf("Cancelling reseed. Restic manager not available for %s", task)
			}
			if resticSnapshotID == "" || resticSourcePath == "" {
				return fmt.Errorf("Cancelling reseed. Missing restic snapshot metadata for %s", task)
			}

			ctx := context.Background()
			var expectedSize int64 = -1
			if sizeBytes, ok := getSnapshotSizeBytes(cluster, resticSnapshotID); ok {
				expectedSize = int64(sizeBytes)
			}

			streamOpener := func() (io.ReadCloser, int64, error) {
				pr, pw := io.Pipe()
				go func() {
					dumpErr := cluster.ResticManager.DumpSnapshot(resticSnapshotID, resticSourcePath, pw)
					if dumpErr != nil {
						_ = pw.CloseWithError(dumpErr)
						return
					}
					_ = pw.Close()
				}()

				// A snapshot taken after this server's own backup-encryption
				// ran (finalizeBackupEncryption) stores the .enc artifact,
				// not the plaintext xbstream -- decrypt the raw restic
				// stream before it reaches the SST sender, which otherwise
				// has no idea it's ciphertext.
				if strings.HasSuffix(strings.ToLower(resticSourcePath), ".enc") {
					// A stream cannot be retried: use the most likely password.
					password, err := cluster.backupStreamRestorePassword(resticSourcePath)
					if err != nil {
						pr.CloseWithError(err)
						return nil, 0, fmt.Errorf("cannot restore encrypted restic stream %s: %w", resticSourcePath, err)
					}
					decrypted, err := backupmgr.DecryptStream(pr, password)
					if err != nil {
						pr.CloseWithError(err)
						return nil, 0, fmt.Errorf("failed to decrypt restic stream %s: %w", resticSourcePath, err)
					}
					return &pipeDecryptReadCloser{plaintext: decrypted, pipe: pr}, expectedSize, nil
				}

				return pr, expectedSize, nil
			}

			cluster.LogModulePrintf(cluster.Conf.Verbose,
				config.ConstLogModRestic,
				config.LvlInfo,
				"Streaming snapshot %s using dump strategy to SST (file: %s)",
				resticLogSnapshotID(cluster, resticSnapshotID), resticSourcePath)

			uncompress := cluster.shouldUncompressOnSenderForReseed()
			go func() {
				err := server.WaitAndSendSSTStream(ctx, task, resticSourcePath, uncompress, 0, streamOpener)
				if err != nil {
					if server.HasReseedingState(task) {
						server.SetInReseedBackup("")
					}
				}
			}()
			return nil
		}

		backupfile = payloadBackupPath
		if !cluster.backupArtifactExists(backupfile) {
			return fmt.Errorf("Cancelling reseed. Payload backup path not found for %s: %s", task, backupfile)
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Using payload backup path %s for %s", backupfile, task)
	} else {
		bckserver := cluster.GetBackupServer()
		if bckserver != nil && bckserver.HasBackupTypeCookie(backupType) {
			archived := cluster.restoreArchivedOriginal(bckserver, backupmgr.BackupMethodPhysical, backupType)
			if cluster.backupArtifactExists(bckserver.GetMyBackupDirectory() + file) {
				backupfile = bckserver.GetMyBackupDirectory() + file
				useMaster = false
			} else if !archived {
				//Remove false cookie
				bckserver.DelBackupTypeCookie(backupType)
			}
		}

		if useMaster {
			archived := cluster.restoreArchivedOriginal(master, backupmgr.BackupMethodPhysical, backupType)
			if !cluster.backupArtifactExists(backupfile) {
				//Remove false cookie
				if !archived {
					master.DelBackupTypeCookie(backupType)
				}
				return fmt.Errorf("Cancelling reseed. No backup file found on master for %s", backupType)
			}
		}
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Sending master physical backup to reseed %s", server.URL)

	uncompress := cluster.shouldUncompressOnSenderForReseed()
	go func() {
		err := server.WaitAndSendSST(task, backupfile, uncompress, 0)
		if err != nil {
			if server.HasReseedingState(task) {
				server.SetInReseedBackup("")
			}
		}
	}()

	return nil
}

func (server *ServerMonitor) ProcessFlashbackPhysical(task string) error {

	cluster := server.ClusterGroup
	master := cluster.GetMaster()

	//Prevent multiple reseed
	if !server.HasReseedingState(task) {
		return fmt.Errorf("Server is not in physical flashback state: %w", errServerNotReseeding)
	}

	if master == nil {
		return errors.New("No master found")
	}

	if master != nil && cluster.Conf.SuperReadOnly && master.URL != server.URL && server.HasSuperReadOnlyCapability() {
		cluster.SetState("WARN0114", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0114"], server.URL), ErrFrom: "JOB"})
		return errors.New("Slave is in super read-only")
	}

	useSelfBackup := true
	backupext := ".xbtream"
	if cluster.Conf.CompressBackups {
		backupext = backupext + ".gz"
	}

	file := cluster.Conf.BackupPhysicalType + backupext
	backupfile := server.GetMyBackupDirectory() + file

	bckserver := cluster.GetBackupServer()
	if bckserver != nil && bckserver.HasBackupTypeCookie(cluster.Conf.BackupPhysicalType) {
		archived := cluster.restoreArchivedOriginal(bckserver, backupmgr.BackupMethodPhysical, cluster.Conf.BackupPhysicalType)
		if cluster.backupArtifactExists(bckserver.GetMyBackupDirectory() + file) {
			backupfile = bckserver.GetMyBackupDirectory() + file
			useSelfBackup = false
		} else if !archived {
			//Remove false cookie
			bckserver.DelBackupTypeCookie(cluster.Conf.BackupPhysicalType)
		}
	}

	if useSelfBackup {
		archived := cluster.restoreArchivedOriginal(server, backupmgr.BackupMethodPhysical, cluster.Conf.BackupPhysicalType)
		if !cluster.backupArtifactExists(backupfile) {
			//Remove false cookie
			if !archived {
				server.DelBackupTypeCookie(cluster.Conf.BackupPhysicalType)
			}
			return fmt.Errorf("Cancelling flashback. No backup file found for %s", cluster.Conf.BackupPhysicalType)
		}
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Sending physical backup to flashback %s", server.URL)

	uncompress := cluster.shouldUncompressOnSenderForReseed()
	go func() {
		err := server.WaitAndSendSST(task, backupfile, uncompress, 0)
		if err != nil {
			if server.HasReseedingState(task) {
				server.SetInReseedBackup("")
			}
		}
	}()

	return nil
}

// binlogMetaWaitTimeout bounds waitForBinlogMeta: the position line comes through the job's log
// pipe, a few seconds after the job's state at most. A line that never comes (an unparsed format,
// a log pipe that stopped) must not keep the global backup slot forever (#2250).
var binlogMetaWaitTimeout = 5 * time.Minute

// waitForBinlogMeta waits until the writelog API path fills in lastmeta.BinLogFileName, for
// binlogMetaWaitTimeout at most. It returns false when the deadline passed without a position.
//
// Lock contract: the caller MUST hold server.backupMetaMutex on entry, and it is held again on
// return; the wait itself runs with the mutex RELEASED. BinLogFileName is published by the
// writelog path (ParseLogEntries, which takes this SAME mutex to set it), so polling it while
// holding the lock is a self-deadlock: the poller would block forever on a value only settable
// by acquiring the lock it is already holding. That is exactly what wedged belair/db2's rejoin
// for a day. The per-iteration Lock/read/Unlock also keeps the read synchronized with the
// writer instead of reading the field bare (race-clean).
func (server *ServerMonitor) waitForBinlogMeta(lastmeta *backupmgr.BackupMetadata) bool {
	deadline := time.Now().Add(binlogMetaWaitTimeout)
	server.backupMetaMutex.Unlock()
	for {
		server.backupMetaMutex.Lock()
		if lastmeta.BinLogFileName != "" {
			return true // return holding the mutex, per the contract above
		}
		if time.Now().After(deadline) {
			return false
		}
		server.backupMetaMutex.Unlock()
		time.Sleep(time.Second)
	}
}

func (server *ServerMonitor) WriteBackupMetadata(backtype backupmgr.BackupMethod) {
	server.writeBackupMetadata(backtype, true)
}

// writeBackupMetadata writes the metadata of the last backup of backtype. streamed is false for
// the end of a physical backup's receiver whose stream did not end cleanly (no sender, nothing
// sent, cut midway): the job's own report is then not enough to call the backup completed, so
// the rest of the end (rollback to the previous backup when keep-until-valid is on) goes on as
// for a failed backup.
func (server *ServerMonitor) writeBackupMetadata(backtype backupmgr.BackupMethod, streamed bool) {
	// CRITICAL FIX: Lock to prevent concurrent metadata updates from async Restic callbacks
	server.backupMetaMutex.Lock()
	defer server.backupMetaMutex.Unlock()

	cluster := server.ClusterGroup
	var lastmeta *backupmgr.BackupMetadata

	defer cluster.UpdateDiskStat(server.GetMyBackupDirectory())

	switch backtype {
	case backupmgr.BackupMethodLogical:
		lastmeta = server.LastBackupMeta.Logical
		defer cluster.CheckLogicalBackupToolVersion(server) // Update backup tool version after backup
	case backupmgr.BackupMethodPhysical:
		lastmeta = server.LastBackupMeta.Physical
		defer cluster.CheckPhysicalBackupToolVersion(server) // Update backup tool version after backup
	default:
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Wrong backup type for metadata in %s", server.URL)
		return
	}
	if lastmeta == nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "No metadata available to write for %s", server.URL)
		return
	}
	server.ensureBackupSessionID(lastmeta, backtype, lastmeta.StartTime)

	if _, err := os.Stat(lastmeta.Dest); err == nil {
		lastmeta.GetSizeAndFileCount()
		lastmeta.EndTime = time.Now()
	}
	// Skip once encrypted: Dest is now a .enc/.tar.enc artifact whose bytes
	// are ciphertext (or, for a directory, a single tar.enc file rather
	// than the original tree), so neither the extension nor the magic-byte
	// sniff in DetectCompressionFromDest can see the real payload anymore --
	// it would misdetect a compressed dump as uncompressed. The producer
	// already recorded the true Compressed value before encryption ran.
	if strings.TrimSpace(lastmeta.Dest) != "" && !lastmeta.Encrypted {
		compressed, err := backupmgr.DetectCompressionFromDest(lastmeta.Dest)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Failed to detect compression for %s: %s", lastmeta.Dest, err)
		} else {
			lastmeta.Compressed = compressed
		}
	}

	task := server.JobResults.Get(lastmeta.BackupTool)

	// Drop backupMetaMutex while polling for the job to reach a terminal state. task.State is
	// advanced by jobsUpdateState (srv_job.go) and is NOT guarded by this mutex -- it was an
	// unsynchronized read before this change too -- so there is nothing to synchronize here.
	// We still release the lock so this poll cannot block the writelog path, which needs the
	// same mutex to publish BinLogFileName that waitForBinlogMeta waits for just below.
	//Wait until job result changed since we're using pointer
	server.backupMetaMutex.Unlock()
	for task.State < 3 {
		time.Sleep(time.Second)
	}
	server.backupMetaMutex.Lock()

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Continue for writing metadata for backup in %s", server.URL)

	if task.State == 3 || task.State == 4 {
		if backtype == backupmgr.BackupMethodPhysical && lastmeta.BackupTool == string(config.ConstTaskPgBaseBackup) {
			// PostgreSQL: no binary log position to wait for, the tar carries the WAL it needs
		} else if backtype == backupmgr.BackupMethodPhysical && !server.HaveBinlog {
			// no binary log: the backup tool prints no position, there is nothing to wait for
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "No binary log on %s: writing the physical backup metadata without a position", server.URL)
		} else if backtype == backupmgr.BackupMethodPhysical {
			//Wait for binlog metadata sent by writelog API
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Waiting for binlog info: %v", lastmeta)
			// Releases backupMetaMutex while polling and re-acquires before we mutate below; see
			// the waitForBinlogMeta contract -- this is the self-deadlock fix.
			if !server.waitForBinlogMeta(lastmeta) {
				// F12: the backup is kept without its position rather than holding the slot
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "No binlog position received for the physical backup on %s within %s: writing metadata without it", server.URL, binlogMetaWaitTimeout)
			}
		} else if lastmeta.BinLogFileName == "" {
			// Only a physical backup gets its binlog position from the DB node (writelog API).
			// A logical backup fills it while the dump is read, so once the dump function has
			// returned nothing can publish it any more: waiting here would never end and would
			// keep the backup state and its global slot held.
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "No binlog position found for logical backup on %s: writing metadata without it", server.URL)
		}
		if lastmeta.EncryptionFailed {
			// The underlying backup tool succeeded (that's why task.State is
			// 3/4), but a post-producer encryption step failed and already
			// marked this metadata Completed=false -- do not let the tool's
			// own job state re-derive Completed=true here and publish a
			// failed-encryption backup as a successful, Restic-eligible one.
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Backup encryption failed for %s; writing metadata as incomplete", server.URL)
		} else if !streamed {
			// The job reported success, but the receiver that ends here did not get the stream
			// a clean end: a backup another receiver completed stays so, any other is not completed.
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Backup of %s: its receiver did not get a cleanly ended stream, writing metadata without marking it completed", server.URL)
		} else {
			// the job reached its finished state ("completed OK!"): the one place, with SQL
			// mode's AfterJobProcess, that completes a physical backup (#2587)
			lastmeta.Completed = true
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Metadata completed: %v", lastmeta)
			cluster.BackupPostScript(server, backtype, lastmeta.Dest)
		}
	} else {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Error occured in backup, writing incomplete metadata for backup in %s", server.URL)
		if backtype == backupmgr.BackupMethodPhysical {
			// a job that failed leaves a backup that is not valid
			lastmeta.Completed = false
		}
	}

	// a logical backup's file as written (after its encryption): a file changed since, a
	// replacement put in its place by hand, is not used until registered (#2073)
	server.recordBackupRegistration(lastmeta)

	bjson, err := json.MarshalIndent(lastmeta, "", "\t")
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Failed to marshall metadata for backup in %s: %s", server.URL, err.Error())
	}

	metaPath := server.backupMetaFilePath(lastmeta)
	if metaPath == "" {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Failed to resolve metadata path for backup in %s", server.URL)
		return
	}
	if lastmeta.MetaFile == "" {
		lastmeta.MetaFile = metaPath
	}

	err = os.WriteFile(metaPath, bjson, 0644)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Failed to write metadata for backup in %s: %s", server.URL, err.Error())
	} else {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Created metadata for backup in %s", server.URL)
	}

	//Don't change river
	if cluster.Conf.BackupKeepUntilValid && lastmeta.BackupTool != config.ConstBackupLogicalTypeRiver && !lastmeta.Discovered {
		if lastmeta.Completed {
			// the previous backup of the type: kept by a snapshot, or gone (#2091)
			server.retireReplacedBackupLocked(lastmeta.Previous)
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Backup valid, removing old backup.")
			oldSibling := cluster.resolveOldSiblingPath(lastmeta.Dest)
			if isEncryptedBackupArtifact(oldSibling) {
				cluster.removeBackupArtifactWithSidecar(oldSibling)
			} else {
				exec.Command("rm", "-r", oldSibling).Run()
			}
		} else {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Error occured in backup, rolling back to old backup.")
			// The previous run's artifact is restored to ITS OWN prior name
			// (just the ".old" suffix stripped), not to lastmeta.Dest: this
			// run's encryption state (and therefore Dest's suffix) can differ
			// from the previous run's, so lastmeta.Dest is not necessarily
			// the name the restored bytes are actually valid under.
			oldSibling := cluster.resolveOldSiblingPath(lastmeta.Dest)
			restoredPath := strings.TrimSuffix(oldSibling, ".old")
			if isEncryptedBackupArtifact(lastmeta.Dest) {
				cluster.renameBackupArtifactWithSidecar(lastmeta.Dest, lastmeta.Dest+".err")
			} else {
				exec.Command("mv", lastmeta.Dest, lastmeta.Dest+".err").Run()
			}
			if isEncryptedBackupArtifact(oldSibling) {
				cluster.renameBackupArtifactWithSidecar(oldSibling, restoredPath)
			} else {
				exec.Command("mv", oldSibling, restoredPath).Run()
			}
			if isEncryptedBackupArtifact(lastmeta.Dest + ".err") {
				cluster.removeBackupArtifactWithSidecar(lastmeta.Dest + ".err")
			} else {
				exec.Command("rm", "-r", lastmeta.Dest+".err").Run()
			}

			// Revert to previous meta with same type
			cluster.BackupMetaMap.Delete(lastmeta.Id)
			switch backtype {
			case backupmgr.BackupMethodLogical:
				_, server.LastBackupMeta.Logical = server.GetLatestBackupMeta("logical", false)
			case backupmgr.BackupMethodPhysical:
				_, server.LastBackupMeta.Physical = server.GetLatestBackupMeta("physical", false)
			}
		}
	}
}

func (cluster *Cluster) CreateTmpClientConfFile() (string, error) {
	confOut, err := os.CreateTemp("", "client.cnf")
	if err != nil {
		return "", err
	}

	if _, err := confOut.Write([]byte("[client]\npassword=" + cluster.GetDbPass() + "\n")); err != nil {
		return "", err
	}
	if err := confOut.Close(); err != nil {
		return "", err
	}
	return confOut.Name(), nil

}

// hasPrintDefaultsContent checks if a .tmp file received from dbjobs contains
// actual mariadbd --print-defaults output (at least one "--" prefixed line).
// Returns false if the file is missing, empty, or has no variable lines.
// This prevents overwriting good config files when the receiver got no data
// (e.g. repman shutdown, network failure, or dbjobs timeout).
func hasPrintDefaultsContent(tmpFile string) bool {
	info, err := os.Stat(tmpFile)
	if err != nil || info.Size() == 0 {
		return false
	}
	f, err := os.Open(tmpFile)
	if err != nil {
		return false
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		if strings.HasPrefix(scanner.Text(), "--") {
			return true
		}
	}
	if scanner.Err() != nil {
		return false
	}
	return false
}

// completeReceivedPhysicalBackup publishes a physical backup whose stream ended cleanly: the
// artifact is encrypted and published when backup-encryption is on. It never marks the backup
// completed (#2587): a received stream is not a backup until its job reached its finished state
// (the jobs script found "completed OK!"), which writeBackupMetadata waits for right after and
// turns into Completed, as AfterJobProcess does in SQL mode. The job's error may arrive while the
// artifact is encrypted: withdrawFailedPhysicalBackup then sees a staging path, publishes nothing
// to withdraw, and only flags the failure, which is honoured here once the artifact is published.
func (server *ServerMonitor) completeReceivedPhysicalBackup(meta *backupmgr.BackupMetadata) {
	if encErr := server.finalizeBackupEncryption(meta, "physical"); encErr != nil {
		server.reportBackupEncryptionFailure(meta, "physical", encErr)
		return
	}
	server.backupMetaMutex.Lock()
	jobFailed := meta.SourceJobFailed
	server.backupMetaMutex.Unlock()
	if jobFailed {
		server.withdrawFailedPhysicalBackup(meta, "the backup job reported an error while its artifact was being encrypted")
	}
}

func (server *ServerMonitor) JobFinishReceiveFile(task string) error {
	return server.jobFinishReceiveFile(task, true)
}

// jobFinishReceiveFile ends the receiver of task. streamed is false when its stream did not
// end cleanly: no sender before its accept deadline, nothing sent, a read or write error
// midway. It then releases what the task held but never marks a physical backup completed,
// publishes, archives or sizes it.
func (server *ServerMonitor) jobFinishReceiveFile(task string, streamed bool) error {
	cluster := server.ClusterGroup
	if task == string(config.ConstTaskPgBaseBackup) {
		streamed = true // PostgreSQL: the sidecar opens its receiver itself, nothing doubled; ends as before
	}

	switch task {
	case "errorlog":
		server.DelWaitErrorlogCookie()
		server.maybeRetryDBLogMigration()
	case "slowquery":
		server.DelWaitSlowqueryCookie()
		server.maybeRetryDBLogMigration()
	case "auditlog":
		server.DelWaitAuditlogCookie()
		server.maybeRetryDBLogMigration()
	case "sqlerrorlog":
		server.DelWaitSqlErrorlogCookie()
		server.maybeRetryDBLogMigration()
	case string(config.ConstTaskPgDump), string(config.ConstTaskDump):
		// the stream of a jobs sidecar (or dbjobs remote dump) task ended: the backup
		// waiting on it goes on
		server.signalStreamTaskDone(task)
	case config.ConstBackupPhysicalTypeXtrabackup, config.ConstBackupPhysicalTypeMariaBackup, string(config.ConstTaskPgBaseBackup):
		backtype := "physical"
		if task == string(config.ConstTaskPgBaseBackup) {
			// the stream ended: the job is over whatever the sidecar's own report says or
			// when (WriteBackupMetadata waits on this state), and the server has a physical backup
			server.JobsUpdateStateRuntimeOnly(task, "received", JobStateSuccess, 1)
			if m := server.LastBackupMeta.Physical; m != nil && !m.Discovered && !isEmptyBackupStaging(m.Dest) {
				server.SetBackupPhysicalCookie(task)
			}
		}
		// The stream ended: the artifact is published, never completed here (#2587). Completed
		// comes from the job's finished state alone ("completed OK!"): writeBackupMetadata below
		// waits for the job's end, whichever of the two comes first, then completes the backup
		// and the archive follows, so the archive is never skipped nor run before the job's word.
		if server.LastBackupMeta.Physical != nil {
			// the bytes the receiver counted are the next run's progress denominator
			if p := cluster.backupProgressFor(server, "physical"); p != nil && streamed {
				server.LastBackupMeta.Physical.StreamSize = p.View().BytesDone
			}
			// SourceJobFailed is set by the job-state callback, from another goroutine
			server.backupMetaMutex.Lock()
			sourceJobFailed := server.LastBackupMeta.Physical.SourceJobFailed
			server.backupMetaMutex.Unlock()
			if sourceJobFailed && isBackupStagingPath(server.LastBackupMeta.Physical.Dest) {
				// The DB-side backup job already reported an error.
				server.reportBackupEncryptionFailure(server.LastBackupMeta.Physical, "physical", errors.New("the backup job reported an error"))
			} else if isEmptyBackupStaging(server.LastBackupMeta.Physical.Dest) {
				// No sender connected or nothing was streamed: never publish
				// an empty artifact as a valid encrypted backup.
				server.reportBackupEncryptionFailure(server.LastBackupMeta.Physical, "physical", errors.New("no data received from the backup stream"))
			} else if !streamed && isBackupStagingPath(server.LastBackupMeta.Physical.Dest) {
				// the stream was cut (or failed to be written): never encrypt and publish a part
				server.reportBackupEncryptionFailure(server.LastBackupMeta.Physical, "physical", errors.New("the backup stream did not end cleanly"))
			} else if !streamed {
				// No stream ended cleanly on this receiver (no sender, nothing sent, read error
				// midway): what the file holds is not a backup, so its end does not complete it.
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Physical backup %s of %s: its receiver did not get a cleanly ended stream, the backup is not marked completed", task, server.URL)
			} else {
				server.completeReceivedPhysicalBackup(server.LastBackupMeta.Physical)
			}
		}
		// the run's own metadata: with backup-keep-until-valid a failed run's end rolls
		// LastBackupMeta.Physical back to the previous backup, which is completed, and what follows
		// (the cookie, restic) is about this run, not that one
		run := server.LastBackupMeta.Physical
		server.writeBackupMetadata(backupmgr.BackupMethodPhysical, streamed)
		if streamed && run != nil && run.Completed && (task == config.ConstBackupPhysicalTypeXtrabackup || task == config.ConstBackupPhysicalTypeMariaBackup) {
			// the job's "done" may have come before the stream ended: MarkBackupPhysicalDone then
			// found the backup not received yet and left the cookie to this end
			server.SetBackupPhysicalCookie(task)
		}
		if streamed && server.LastBackupMeta.Physical != nil && !server.LastBackupMeta.Physical.StartTime.IsZero() {
			backupTool := server.LastBackupMeta.Physical.BackupTool
			if backupTool == "" {
				backupTool = cluster.Conf.BackupPhysicalType
			}
			elapsed := time.Since(server.LastBackupMeta.Physical.StartTime).Round(time.Second)
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Physical backup %s completed in %s (started at %s) for: %s", backupTool, elapsed, server.LastBackupMeta.Physical.StartTime.Format(time.RFC3339), server.URL)
		}

		// Transition from traditional backup lock to Restic lock atomically
		// Set Restic flag BEFORE clearing physical backup flag
		resticEnabled := streamed && run != nil && run.ResticEnabled && run.Completed
		if resticEnabled {
			cluster.SetInResticPhysicalBackupState(true)
			// a snapshot is the server's backup directory in time, whatever the backup (#2091)
			resticPath := server.GetMyBackupDirectory()
			server.BackupRestic(backupmgr.BackupMethodPhysical, run, resticPath, server.BuildResticTags(backtype, cluster.Conf.BackupPhysicalType, run)...)
		}

		cluster.SetInPhysicalBackupState(false)
		cluster.EndBackupProgress(cluster.backupProgressFor(server, "physical"))
	case "printdefault-current":
		filename := filepath.Join(server.Datadir, "current.cnf")
		tmpFile := filename + ".tmp"

		// Guard: do not overwrite good data with empty .tmp (e.g. repman shutdown
		// before dbjobs could send, or network failure). If the .tmp has no usable
		// content, keep the existing file and skip.
		if !hasPrintDefaultsContent(tmpFile) {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn,
				"Skipping current.cnf update: %s is empty or missing (receiver got no data)", tmpFile)
			break
		}

		os.Rename(filename, filename+".old")
		err := server.LoadFromTempConfigFile(tmpFile, filename)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Load from temp config error: %s", err)
			return err
		}

		err = server.ReadVariablesFromConfigFile(filename, "deployed", true)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Read variables from config error: %s", err)
			return err
		}
	case "printdefault-dummy":
		filename := filepath.Join(server.Datadir, "dummy.cnf")
		tmpFile := filename + ".tmp"

		// Guard: do not overwrite good data with empty .tmp (e.g. repman shutdown
		// before dbjobs could send, or network failure). If the .tmp has no usable
		// content, keep the existing file and skip.
		if !hasPrintDefaultsContent(tmpFile) {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn,
				"Skipping dummy.cnf update: %s is empty or missing (receiver got no data)", tmpFile)
			break
		}

		os.Rename(filename, filename+".old")
		err := server.LoadFromTempConfigFile(tmpFile, filename)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Load from temp config error: %s", err)
			return err
		}

		err = server.ReadVariablesFromConfigFile(filename, "config", true)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Read variables from config error: %s", err)
		}
		server.IsNeedPathCheck = true
	}
	return nil
}

// mysqlAccountTables are the grant tables of MariaDB and MySQL: what a restore without
// the source's accounts must never load (#1991).
var mysqlAccountTables = map[string]bool{
	"user": true, "global_priv": true, "db": true, "tables_priv": true, "columns_priv": true,
	"procs_priv": true, "proxies_priv": true, "roles_mapping": true, "role_edges": true,
	"default_roles": true, "global_grants": true, "password_history": true,
}

// isMysqlAccountTableFile reports whether a mydumper file holds a grant table, data
// (mysql.<table>.sql.gz, mysql.<table>.00000.sql.gz) or definition
// (mysql.<table>-schema.sql.gz).
func isMysqlAccountTableFile(name string) bool {
	rest, ok := strings.CutPrefix(name, "mysql.")
	if !ok {
		return false
	}
	table, _, _ := strings.Cut(rest, ".")
	table, _, _ = strings.Cut(table, "-schema")
	return mysqlAccountTables[table]
}

// lineTail keeps the last max lines written by one goroutine and read by another: the
// error lines of a dump, so neither the dump's verbose progress ("-- Retrieving ...")
// nor a blank line, and each line cut at lineTailMaxBytes (a job result, bounded, T18)
type lineTail struct {
	mu  sync.Mutex
	max int
	buf []string
}

const lineTailMaxBytes = 512

func newLineTail(max int) *lineTail { return &lineTail{max: max} }

func (t *lineTail) add(line string) {
	if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "-- ") {
		return
	}
	if len(line) > lineTailMaxBytes {
		line = line[:lineTailMaxBytes] + "…"
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.buf) == t.max {
		t.buf = append(t.buf[:0:0], t.buf[1:]...)
	}
	t.buf = append(t.buf, line)
}

func (t *lineTail) lines() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]string(nil), t.buf...)
}
