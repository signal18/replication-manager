// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"bufio"
	"bytes"
	stdgzip "compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/backupmgr"
	"github.com/signal18/replication-manager/utils/state"
)

// The end of a backup run (#2557). A run is completed only when its artifact holds a backup of
// its tool, whatever its job reported: a job that reported done while nothing reached
// replication-manager (its stream refused, no sender) left an empty file that was catalogued
// completed and offered as a restore source. The check reads the head of the artifact only:
//   - mariabackup, xtrabackup: the stream holds data and starts with the xbstream magic, which
//     opens every chunk of --stream=xbstream;
//   - pg_basebackup: the stream holds data and is a tar (the ustar magic of its first header);
//   - a logical dump: it holds data (a file, decompressed; a folder, one file with data);
//   - an encrypted artifact: it holds data (its ciphertext is not read here).
//
// The floor is the decompressed content: the gzip container of an empty stream (20 bytes from a
// standard writer, 25 from the parallel writer of the receiver) is no data. A stream cut in the
// middle of a chunk that ended cleanly is not detected here: the job's own report (mariabackup's
// "completed OK!") and the checks of the restore are (TestPhysicalBackupTruncatedStreamEndingCleanlyIsNotDetected).
// The artifact of backup-save-script is the client's script's (law F6): its exit status decides,
// as before.
//
// A run that fails the check, never received data, or stopped before its artifact ends failed:
// an end time, its reason in the catalogue (BackupMetadata.Error), WARN0366 naming the server
// and the reason until a backup of the server completes, WARN0115 for a physical backup (its
// alert), and never a restore source: not completed, and the cookie of the artifact it
// overwrote is removed.

// backupArtifactHeadMax is what the check reads of an artifact, decompressed: the xbstream
// magic and the first tar header.
const backupArtifactHeadMax = 512

// xbstreamMagic opens every chunk of an xbstream (mbstream, xbstream): the first bytes of the
// stream of mariabackup and xtrabackup --stream=xbstream.
var xbstreamMagic = []byte("XBSTCK01")

// tarMagic, at tarMagicOffset of the first header: a tar (pg_basebackup -Ft), POSIX or GNU.
var tarMagic = []byte("ustar")

const tarMagicOffset = 257

// backupFailureReasonMax bounds the reason recorded with a failed backup (its metadata, its
// state): the head says what failed, the tail carries the tool's last words.
const backupFailureReasonMax = 400

// boundedBackupReason is reason cut to backupFailureReasonMax: its head and its tail.
func boundedBackupReason(reason string) string {
	reason = strings.TrimSpace(reason)
	if len(reason) > backupFailureReasonMax {
		half := backupFailureReasonMax / 2
		reason = reason[:half] + " ... " + reason[len(reason)-half:]
	}
	return reason
}

// readArtifactHead returns up to max bytes of the file at path, decompressed when it is a gzip
// (its magic, or its .gz name, a staging one included): the gzip container of an empty stream
// reads as no byte. An error when the file cannot be read, or is not a valid gzip.
func readArtifactHead(path string, max int) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	br := bufio.NewReader(f)
	var r io.Reader = br
	magic, _ := br.Peek(2)
	if bytes.Equal(magic, []byte{0x1f, 0x8b}) || strings.HasSuffix(strings.TrimSuffix(path, partialSuffixForCleanup), ".gz") {
		zr, err := stdgzip.NewReader(br)
		if err != nil {
			return nil, fmt.Errorf("not a valid gzip: %w", err)
		}
		defer zr.Close()
		r = zr
	}
	head := make([]byte, max)
	n, err := io.ReadFull(r, head)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return head[:n], err
	}
	return head[:n], nil
}

// folderHoldsData reports whether the folder at dir holds a regular file with data, stopping at
// the first one.
func folderHoldsData(dir string) bool {
	found := false
	filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !d.Type().IsRegular() {
			return nil
		}
		if info, err := d.Info(); err == nil && info.Size() > 0 {
			found = true
			return fs.SkipAll
		}
		return nil
	})
	return found
}

// backupArtifactProblem says why the artifact of the backup run meta is not a backup of its
// tool, "" when it is (the rules above). It reads the head of the artifact only.
func backupArtifactProblem(meta *backupmgr.BackupMetadata) string {
	if meta == nil {
		return "no backup metadata"
	}
	dest := strings.TrimSpace(meta.Dest)
	if dest == "" {
		return "no artifact recorded"
	}
	info, err := os.Stat(dest)
	if err != nil {
		return fmt.Sprintf("no artifact at %s: %s", dest, err)
	}
	if info.IsDir() {
		if !folderHoldsData(dest) {
			return fmt.Sprintf("the folder %s holds no file with data", dest)
		}
		return ""
	}
	if info.Size() == 0 {
		return fmt.Sprintf("%s is empty (0 bytes): no data was received", dest)
	}
	if meta.Encrypted || strings.HasSuffix(dest, ".enc") {
		return "" // ciphertext, not read here: its size is the check
	}
	head, err := readArtifactHead(dest, backupArtifactHeadMax)
	if err != nil {
		return fmt.Sprintf("%s (%d bytes) cannot be read: %s", dest, info.Size(), err)
	}
	if len(head) == 0 {
		return fmt.Sprintf("%s holds no data (%d bytes, an empty gzip stream): nothing was received", dest, info.Size())
	}
	switch meta.BackupTool {
	case config.ConstBackupPhysicalTypeMariaBackup, config.ConstBackupPhysicalTypeXtrabackup:
		if !bytes.HasPrefix(head, xbstreamMagic) {
			return fmt.Sprintf("%s (%d bytes) is not an xbstream: it starts with %q", dest, info.Size(), head[:min(len(head), len(xbstreamMagic))])
		}
	case string(config.ConstTaskPgBaseBackup):
		if len(head) < tarMagicOffset+len(tarMagic) || !bytes.Equal(head[tarMagicOffset:tarMagicOffset+len(tarMagic)], tarMagic) {
			return fmt.Sprintf("%s (%d bytes) is not a tar", dest, info.Size())
		}
	}
	return ""
}

// markBackupRunFailed records that the backup run of meta is not a backup: not completed, its
// reason (the first one recorded is kept, the most precise), its end time. The end of the run
// (writeBackupMetadata) reports it.
func (server *ServerMonitor) markBackupRunFailed(meta *backupmgr.BackupMetadata, reason string) {
	if meta == nil {
		return
	}
	server.backupMetaMutex.Lock()
	defer server.backupMetaMutex.Unlock()
	markBackupRunFailedLocked(meta, reason)
}

// markBackupRunFailedLocked is markBackupRunFailed with backupMetaMutex held.
func markBackupRunFailedLocked(meta *backupmgr.BackupMetadata, reason string) {
	meta.Completed = false
	if meta.Error == "" {
		meta.Error = boundedBackupReason(reason)
	}
	if meta.EndTime.IsZero() {
		meta.EndTime = time.Now()
	}
}

// endFailedBackupRunLocked reports the end of a backup run that did not complete, with
// backupMetaMutex held: the run is recorded for WARN0366, a warning says why, a physical one
// opens WARN0115 (the alert of a failed physical backup) unless its job reported the error, which
// opened it then (JobsCheckErrors, failPhysicalBackupRun), and the cookie of its tool goes when
// the run wrote over the artifact it vouched for (see removeOverwrittenBackupCookie).
func (server *ServerMonitor) endFailedBackupRunLocked(meta *backupmgr.BackupMetadata, jobFailed bool) {
	if meta == nil || meta.Completed || meta.Discovered || meta.BackupTool == config.ConstBackupLogicalTypeRiver {
		return
	}
	cluster := server.ClusterGroup
	markBackupRunFailedLocked(meta, "not completed")
	start := meta.StartTime
	if start.IsZero() {
		start = meta.EndTime
	}
	server.lastFailedBackupRun.Store(&config.Task{Task: meta.BackupTool, Result: meta.Error, Start: start.Unix(), End: meta.EndTime.Unix(), State: JobStateErrorExec, Done: 1})
	if cluster == nil {
		return
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Backup %s of %s started %s not completed: %s", meta.BackupTool, server.URL, start.Format(time.RFC3339), meta.Error)
	if meta.BackupMethod == backupmgr.BackupMethodPhysical && !jobFailed {
		server.openFailedPhysicalBackupState()
	}
	server.removeOverwrittenBackupCookie(meta)
}

// openFailedPhysicalBackupState opens WARN0115 for the server: a physical backup of it failed (a
// one-tick state, the alert of monitoring-alert-trigger).
func (server *ServerMonitor) openFailedPhysicalBackupState() {
	if cluster := server.ClusterGroup; cluster != nil && cluster.Conf != nil && cluster.StateMachine != nil {
		cluster.SetState("WARN0115", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0115"], server.URL), ErrFrom: "JOB", ServerUrl: server.URL})
	}
}

// removeOverwrittenBackupCookie removes the cookie of the tool of the failed run meta when the
// run wrote over the artifact the cookie vouched for: no backup-keep-until-valid rollback gives
// the previous one back, and the artifact in place (plain or encrypted) changed since the run
// started, or is gone. A cookie of an artifact the run did not touch (it failed before writing,
// or wrote to its encryption staging) still describes a backup that is there: it stays. The
// start is taken overwrittenArtifactSlack early: a file system that records whole seconds stamps
// a file truncated right after the start before it.
func (server *ServerMonitor) removeOverwrittenBackupCookie(meta *backupmgr.BackupMetadata) {
	cluster := server.ClusterGroup
	if cluster == nil || cluster.Conf.BackupKeepUntilValid || meta.Dest == "" {
		return
	}
	published := logicalArtifactName(strings.TrimSuffix(meta.Dest, partialSuffixForCleanup))
	for _, p := range []string{published, published + ".enc", published + ".tar.enc"} {
		if info, err := os.Stat(p); err == nil && info.ModTime().Before(meta.StartTime.Add(-overwrittenArtifactSlack)) {
			return
		}
	}
	server.DelBackupTypeCookie(meta.BackupTool)
}

// overwrittenArtifactSlack: see removeOverwrittenBackupCookie.
const overwrittenArtifactSlack = 2 * time.Second

// completeLogicalBackup ends a logical backup whose tool reported success: completed, with the
// cookie of tool, when its artifact holds a dump; failed otherwise. The error says why.
func (server *ServerMonitor) completeLogicalBackup(meta *backupmgr.BackupMetadata, tool string) error {
	if meta == nil {
		return errors.New("no backup metadata")
	}
	if problem := backupArtifactProblem(meta); problem != "" {
		server.markBackupRunFailed(meta, problem)
		return fmt.Errorf("logical backup %s of %s not completed: %s", tool, server.URL, problem)
	}
	meta.EndTime = time.Now()
	meta.GetSizeAndFileCount()
	meta.Completed = true
	server.SetBackupLogicalCookie(tool)
	return nil
}

// endUnfinishedBackupRun ends a backup run that returns before its end was recorded (an error
// before its tool ran, a panic): failed, with its end time and why, never left pending in the
// catalogue. Nothing is written to disk and no cookie is removed: the run left no artifact.
func (server *ServerMonitor) endUnfinishedBackupRun(meta *backupmgr.BackupMetadata, err error) {
	if meta == nil {
		return
	}
	reason := "it stopped before its end was recorded"
	if err != nil {
		reason = err.Error()
	}
	server.backupMetaMutex.Lock()
	defer server.backupMetaMutex.Unlock()
	if !meta.EndTime.IsZero() || meta.Completed {
		return
	}
	markBackupRunFailedLocked(meta, reason)
	start := meta.StartTime
	if start.IsZero() {
		start = meta.EndTime
	}
	server.lastFailedBackupRun.Store(&config.Task{Task: meta.BackupTool, Result: meta.Error, Start: start.Unix(), End: meta.EndTime.Unix(), State: JobStateErrorExec, Done: 1})
	if cluster := server.ClusterGroup; cluster != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Backup %s of %s started %s not completed: %s", meta.BackupTool, server.URL, start.Format(time.RFC3339), meta.Error)
	}
}

// LastFailedBackup is the backup attempt WARN0366 reports: the server's last backup run,
// physical or logical, that ended without a valid artifact; nil when none, when a backup of the
// server completed after it, or when it is a logical one ERR00118 reports already (a logical job
// in error, LastFailedLogicalBackup).
func (server *ServerMonitor) LastFailedBackup() *config.Task {
	run := server.lastFailedBackupRun.Load()
	if run == nil {
		return nil
	}
	if b := server.LastCompletedBackup(); b != nil && b.EndTime.Unix() >= run.End {
		return nil
	}
	if slices.Contains(logicalBackupTasks, run.Task) && server.LastFailedLogicalBackup() != nil {
		return nil
	}
	return run
}

// noStreamReason says why a physical backup's receiver got no stream that ended cleanly: its
// artifact's problem when it has one (nothing received), the last stream of the server's jobs a
// receiver refused since the run started (WARN0277), else a stream cut or a write error.
func (server *ServerMonitor) noStreamReason(meta *backupmgr.BackupMetadata) string {
	reason := "its stream did not end cleanly (cut, or a read or write error)"
	if problem := backupArtifactProblem(meta); problem != "" {
		reason = problem
	}
	if r, ok := server.jobStreamRefused.Load().(jobStreamRefusal); ok && meta != nil && !r.At.Before(meta.StartTime) {
		reason += "; the stream of its job was refused: " + r.Reason
	}
	return reason
}
