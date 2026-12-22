// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strings"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/backupmgr"
)

// Verification of a backup kept only in its restic archive (#2398 follow-up).
//
// On demand, as any verification (API, GUI, CLI), at the integrity or the restore level, whatever
// backup-verification says: that switch governs the verification after a backup, which this never
// triggers. The snapshot the catalogue records for the backup is fetched into the staging
// directory (srv_job_backup_archive_stage.go: the association checks, the encrypted artifact's
// sidecar, one staged copy at a time) and the levels run on that copy:
//
//	integrity  the copy is read as a restore reads it, without a database: mysqldump and
//	           splitdump as the local backups are (verifyLogicalBackupIntegrity); mydumper by
//	           verifyMydumperIntegrity (metadata, position, table file, every file read to its
//	           end: not a SQL parse, not a restore)
//	restore    integrity, then the copy is loaded into backup-verification-host and compared
//	           (verifyLogicalBackupRestore): the same host, credential and timeout as a local
//	           backup's test restore. A host that is a replica of the cluster is reseeded from the
//	           historical backup, after its own check that the primary still serves the position.
//
// The result is the backup's ArchiveVerification, with the archive, the snapshot, the artifact
// and a digest of the files that were read: it never replaces Verification (the file in the
// backup directory) and does not stand for it. It does not satisfy
// backup-verification-registered-proven: that setting asks for a test restore of the registered
// file itself. The automatic verification after a backup (verifiableLogicalBackup) is unchanged:
// a mydumper backup is not verified automatically, and no automatic test restore starts.

// verifiableArchivedBackup reports why the copy of meta in its archive can not be verified, and
// returns the snapshot to fetch.
func (cluster *Cluster) verifiableArchivedBackup(meta *backupmgr.BackupMetadata) (string, error) {
	switch {
	case meta.BackupMethod != backupmgr.BackupMethodLogical ||
		(meta.BackupTool != config.ConstBackupLogicalTypeMysqldump && meta.BackupTool != config.ConstBackupLogicalTypeMydumper):
		return "", fmt.Errorf("%w: a %v %s backup kept in its archive is not verified (mysqldump and mydumper are)", ErrBackupNotVerifiable, meta.BackupMethod, meta.BackupTool)
	case meta.NotABackup:
		return "", fmt.Errorf("%w: not a backup (%s)", ErrBackupNotVerifiable, meta.DiscoveryNote)
	case !meta.Completed:
		return "", fmt.Errorf("%w: the backup did not complete", ErrBackupNotVerifiable)
	}
	snapshot, why := cluster.archiveStageRefusal(meta)
	if why != "" {
		return "", fmt.Errorf("%w: it is only in its archive and %s", ErrBackupNotVerifiable, why)
	}
	return snapshot, nil
}

// archivedRunArchive is the archive a run on an archived backup names ("" for a run on a file).
func archivedRunArchive(cluster *Cluster, archived bool) string {
	if !archived {
		return ""
	}
	return cluster.Conf.AttachedArchive()
}

// writeVerificationMetaLocked writes the meta file of meta after a verification change. A backup
// whose original is gone, that is neither the last of its method nor discovered, has no file of its
// own: the file of its path (<tool>.meta.json) is a newer backup's, and the catalogue keeps this
// record. Call it under backupMetaMutex.
//
// That record is then persisted by the catalogue file only (backups.json), which the monitoring tick
// writes when it changed: a run or a result that must not wait for the tick is saved through
// saveVerificationCatalogue, after the lock is released.
func (server *ServerMonitor) writeVerificationMetaLocked(meta *backupmgr.BackupMetadata) error {
	if !server.verificationHasMetaFileLocked(meta) {
		return nil
	}
	return server.writeBackupMetaFileLocked(meta)
}

// verificationHasMetaFileLocked: meta has a meta file of its own. Call it under backupMetaMutex.
func (server *ServerMonitor) verificationHasMetaFileLocked(meta *backupmgr.BackupMetadata) bool {
	return !(meta.OriginalRemoved && !meta.Discovered && meta != server.lastBackupMetaForMethod(meta.BackupMethod))
}

// saveVerificationCatalogue writes the catalogue file now, for a record that has no meta file of its
// own (its path is a newer backup's: the file of the shared destination is never written for it).
// Call it with no server lock held.
func (server *ServerMonitor) saveVerificationCatalogue() error {
	return server.ClusterGroup.saveBackupCatalogueNow()
}

// saveVerificationCatalogueLogged is saveVerificationCatalogue for a result: a failure is logged and
// the next tick writes the file again.
func (server *ServerMonitor) saveVerificationCatalogueLogged(meta *backupmgr.BackupMetadata, what string) {
	server.backupMetaMutex.Lock()
	own := server.verificationHasMetaFileLocked(meta)
	server.backupMetaMutex.Unlock()
	if own {
		return
	}
	if err := server.saveVerificationCatalogue(); err != nil {
		cluster := server.ClusterGroup
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModBackupStream, config.LvlWarn, "Archive verification %s of backup %d not yet saved in the backup catalogue (written again by the next tick): %s", what, meta.Id, err)
	}
}

// recordVerificationSkipped ends the on-demand run as skipped, on the file's result or on the
// archive copy's.
func (server *ServerMonitor) recordVerificationSkipped(meta *backupmgr.BackupMetadata, archived bool, level, runID string, seq uint64, reason string) {
	if !archived {
		server.recordBackupVerificationSkipped(meta, level, runID, seq, reason)
		return
	}
	now := time.Now()
	v := &backupmgr.BackupVerification{Level: level, Status: backupmgr.BackupVerificationSkipped, RunID: runID, RunSequence: seq, StartTime: now, EndTime: now, Error: reason}
	server.backupMetaMutex.Lock()
	server.recordArchiveSkippedLocked(meta, v, runID)
	server.backupMetaMutex.Unlock()
	server.saveVerificationCatalogueLogged(meta, "run")
}

func (server *ServerMonitor) recordArchiveSkippedLocked(meta *backupmgr.BackupMetadata, v *backupmgr.BackupVerification, runID string) {
	cluster := server.ClusterGroup
	endVerificationRunLocked(meta, v)
	if prev := meta.ArchiveVerification; prev == nil || prev.Status == backupmgr.BackupVerificationRunning {
		if prev != nil {
			v.Archive = prev.Archive
		}
		meta.ArchiveVerification = v
	}
	if err := server.writeVerificationMetaLocked(meta); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModBackupStream, config.LvlWarn, "Archive verification run %s of backup %d not recorded in its meta file on %s: %s", runID, meta.Id, server.URL, err)
	}
}

// recordArchiveVerification sets the archive verification result of meta and ends its run.
func (server *ServerMonitor) recordArchiveVerification(meta *backupmgr.BackupMetadata, v *backupmgr.BackupVerification) {
	server.backupMetaMutex.Lock()
	server.recordArchiveVerificationLocked(meta, v)
	server.backupMetaMutex.Unlock()
	server.saveVerificationCatalogueLogged(meta, "result")
}

func (server *ServerMonitor) recordArchiveVerificationLocked(meta *backupmgr.BackupMetadata, v *backupmgr.BackupVerification) {
	cluster := server.ClusterGroup
	meta.ArchiveVerification = v
	if v != nil && v.Status != backupmgr.BackupVerificationRunning {
		endVerificationRunLocked(meta, v)
	}
	if err := server.writeVerificationMetaLocked(meta); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModBackupStream, config.LvlWarn, "Archive verification result of backup %d not written to its meta file on %s: %s", meta.Id, server.URL, err)
	}
}

// closeInterruptedArchiveVerification fails the archive verification and the archive runs of meta
// that its record shows running when no run of this process holds the backup: replication-manager
// stopped during them. It reads and changes the record in memory only.
func (server *ServerMonitor) closeInterruptedArchiveVerification(meta *backupmgr.BackupMetadata) {
	cluster := server.ClusterGroup
	if meta == nil {
		return
	}
	cluster.backupVerificationMu.Lock()
	_, running := cluster.backupVerifying.Load(meta.Id)
	cluster.backupVerificationMu.Unlock()
	if running {
		return
	}
	server.backupMetaMutex.Lock()
	defer server.backupMetaMutex.Unlock()
	if closeInterruptedArchiveRuns(meta, time.Now()) {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModBackupStream, config.LvlWarn, "Backup %d on %s: an archive verification was interrupted when replication-manager stopped, recorded as failed", meta.Id, server.URL)
	}
}

// closeInterruptedArchiveRuns ends as failed the archive verification of meta and the archive runs
// of its history that are still running. It reports whether it changed meta.
func closeInterruptedArchiveRuns(meta *backupmgr.BackupMetadata, now time.Time) bool {
	changed := false
	if v := meta.ArchiveVerification; v != nil && v.Status == backupmgr.BackupVerificationRunning {
		done := *v
		done.Status, done.EndTime = backupmgr.BackupVerificationFailed, now
		done.Error = "interrupted: replication-manager stopped during the verification"
		if done.Host != "" {
			done.Error += "; if " + done.Host + " is a replica of the cluster, it stays in maintenance with its replication stopped and its event scheduler off if it was on: reseed it and switch its event scheduler back on"
		}
		meta.ArchiveVerification = &done
		changed = true
	}
	var runs []backupmgr.BackupVerificationRun
	for i, r := range meta.VerificationRuns {
		if r.Status == backupmgr.BackupVerificationRunning && r.Snapshot != "" {
			if runs == nil {
				runs = append([]backupmgr.BackupVerificationRun(nil), meta.VerificationRuns...)
			}
			runs[i].Status, runs[i].EndTime = backupmgr.BackupVerificationFailed, now
			runs[i].Error = "interrupted: replication-manager stopped before the run ended"
			changed = true
		}
	}
	if runs != nil {
		meta.VerificationRuns = runs
	}
	return changed
}

// stagedContentDigest digests the files of wanted under work: the names relative to work and the
// content, in name order. It returns the digest, the number of files and their total size.
func stagedContentDigest(work string, wanted []string) (digest string, files int, size int64, err error) {
	var names []string
	for _, w := range wanted {
		root := filepath.Join(work, w)
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.Type().IsRegular() {
				names = append(names, p)
			} else if !d.IsDir() {
				return fmt.Errorf("%s is not a regular file", p)
			}
			return nil
		})
		if err != nil {
			return "", 0, 0, err
		}
	}
	sort.Strings(names)
	h := sha256.New()
	buf := make([]byte, 1<<20)
	for _, name := range names {
		rel, _ := filepath.Rel(work, name)
		f, err := os.Open(name)
		if err != nil {
			return "", 0, 0, err
		}
		info, err := f.Stat()
		if err != nil {
			f.Close()
			return "", 0, 0, err
		}
		fmt.Fprintf(h, "%s\x00%d\x00", rel, info.Size())
		n, err := io.CopyBuffer(h, f, buf)
		f.Close()
		if err != nil {
			return "", 0, 0, err
		}
		if n != info.Size() {
			return "", 0, 0, fmt.Errorf("%s changed while it was read", name)
		}
		files++
		size += n
	}
	return hex.EncodeToString(h.Sum(nil)), files, size, nil
}

// How a staged copy relates to the last archive verification recorded for its backup.
const (
	stagedCopyUnverified    = "unverified"     // no archive verification is recorded
	stagedCopyOther         = "other"          // the result is of another archive or snapshot: it says nothing of this copy
	stagedCopyFailed        = "failed"         // the last verification of this snapshot failed
	stagedCopyRunning       = "running"        // a verification of this snapshot is still running
	stagedCopyNotComparable = "not-comparable" // passed, but it read other files than this copy or recorded no digest
	stagedCopyIdentical     = "identical"      // passed, and the staged files have the digest it read
	stagedCopyDiffers       = "differs"        // passed, the same files and size, another digest
)

type stagedCopyAssociation struct {
	State string
	Text  string
}

// associateStagedCopy compares the staged copy with last, the archive verification the backup
// records. It says only what the digests establish: that the copy staged now has, or has not, the
// content digest of the files a verification read from the same snapshot of the same archive. It
// says nothing of the backup as it was taken: the record holds no digest of the original, which was
// removed after its push. The digest of the staged files is computed only when a passed result of
// this very snapshot could be compared with it.
func associateStagedCopy(last *backupmgr.BackupVerification, backupID int64, archive string, staged *stagedArchiveBackup) stagedCopyAssociation {
	if last == nil || last.Archive == nil {
		return stagedCopyAssociation{stagedCopyUnverified, "no archive verification is recorded for this backup"}
	}
	c := last.Archive
	if c.BackupID != backupID || c.Archive != archive || c.Snapshot != staged.Snapshot {
		return stagedCopyAssociation{stagedCopyOther, fmt.Sprintf("the recorded result is of snapshot %s of archive %s, not of this copy", c.Snapshot, c.Archive)}
	}
	switch last.Status {
	case backupmgr.BackupVerificationFailed:
		return stagedCopyAssociation{stagedCopyFailed, fmt.Sprintf("the last verification of this snapshot failed (%s level)", last.Level)}
	case backupmgr.BackupVerificationRunning:
		return stagedCopyAssociation{stagedCopyRunning, "a verification of this snapshot is running"}
	case backupmgr.BackupVerificationPassed:
	default:
		return stagedCopyAssociation{stagedCopyUnverified, "the recorded result is " + last.Status}
	}
	if c.SHA256 == "" || c.Artifact != filepath.Clean(staged.Dest) {
		return stagedCopyAssociation{stagedCopyNotComparable, "the passed verification recorded no digest of the files this copy holds"}
	}
	digest, files, size, err := stagedContentDigest(staged.Work, staged.Wanted)
	if err != nil || files != c.Files || size != c.Size {
		return stagedCopyAssociation{stagedCopyNotComparable, fmt.Sprintf("the passed verification read %d file(s) of %d bytes, this copy holds %d of %d (%v)", c.Files, c.Size, files, size, err)}
	}
	if digest != c.SHA256 {
		return stagedCopyAssociation{stagedCopyDiffers, "the staged files do not have the digest the passed verification read"}
	}
	return stagedCopyAssociation{stagedCopyIdentical, fmt.Sprintf("these files have the content digest %s that verification run %s (%s level, passed) read from the same snapshot; this does not identify them with the original, whose digest is not recorded", digest[:12], last.RunID, last.Level)}
}

// verifyArchivedBackupRun is the on-demand verification of meta, kept only in its archive, at
// level: the snapshot is fetched, the level is run on the fetched copy, and the result, which says
// what was read, is the backup's ArchiveVerification.
func (server *ServerMonitor) verifyArchivedBackupRun(meta *backupmgr.BackupMetadata, level, runID string, seq uint64) {
	cluster := server.ClusterGroup
	archive := cluster.Conf.AttachedArchive()
	server.backupMetaMutex.Lock()
	snapshot := strings.TrimSpace(meta.ArchiveSnapshot(archive))
	server.backupMetaMutex.Unlock()
	server.verifyArchivedBackupRunPinned(meta, level, runID, seq, archive, snapshot)
}

// verifyArchivedBackupRunPinned runs the verification on the archive and snapshot the API accepted
// (the run's record in the history names them): the staging refuses, and the run is skipped, when
// the catalogue records another now. Only a caller with no accepted pair resolves it (the tests:
// verifyArchivedBackupRun); the API's goroutine never does.
func (server *ServerMonitor) verifyArchivedBackupRunPinned(meta *backupmgr.BackupMetadata, level, runID string, seq uint64, archive, snapshot string) {
	cluster := server.ClusterGroup
	server.backupMetaMutex.Lock()
	record := *meta // the staging works on a copy: the record is changed by its results meanwhile
	server.backupMetaMutex.Unlock()
	artifact, wanted := archiveStagePaths(&record)
	read := &backupmgr.VerifiedArchiveCopy{Archive: archive, Snapshot: snapshot, BackupID: record.Id, Tool: record.BackupTool, Artifact: artifact}
	for _, w := range wanted {
		if w != artifact {
			read.Sidecars = append(read.Sidecars, w)
		}
	}
	v := &backupmgr.BackupVerification{Level: level, Status: backupmgr.BackupVerificationRunning, RunID: runID, RunSequence: seq, StartTime: time.Now(), Archive: read}
	var host, credential string
	if level == config.ConstBackupVerificationLevelRestore {
		host = strings.TrimSpace(cluster.Conf.BackupVerificationHost)
		credential = cluster.Conf.GetDecryptedValue("backup-verification-credential")
		v.Host = host
	}
	// the run is recorded running in the history already (the API accepted it); the result is
	// recorded running once the copy is fetched, so that a result the backup has stays visible while
	// it is fetched, and a run that finds the staging busy replaces nothing
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModBackupStream, config.LvlInfo, "Backup verification of %s backup %d from snapshot %s of archive %s (%s level) started on %s", record.BackupTool, record.Id, resticLogSnapshotID(cluster, snapshot), archive, level, server.URL)

	base := filepath.Clean(server.GetMyBackupDirectory())
	var notes, warnings []string
	var err error
	staged, serr := server.stageArchivedBackupFor(&record, archiveStageUse{Purpose: stagePurposeVerification, RunID: runID, SkipFormatCheck: true, Archive: archive, Snapshot: snapshot})
	switch {
	case errors.Is(serr, errArchiveStageBusy), errors.Is(serr, errArchiveRefChanged):
		// not a result about the backup: skipped, as a wait that ended is
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModBackupStream, config.LvlWarn, "Backup verification of backup %d not run: %s", record.Id, serr)
		server.recordVerificationSkipped(meta, true, level, runID, seq, "not run: "+serr.Error())
		return
	case serr != nil:
		err = serr
	default:
		defer staged.cleanup(base)
		digest, files, size, derr := stagedContentDigest(staged.Work, wanted)
		if derr != nil {
			err = fmt.Errorf("read the fetched copy: %w", derr)
			break
		}
		copyRead := *read
		copyRead.SHA256, copyRead.Files, copyRead.Size = digest, files, size
		v.Archive = &copyRead
		server.recordArchiveVerification(meta, v) // the copy under verification, while it runs
		notes, warnings, err = server.runArchivedVerification(&staged.Meta, level, host, credential)
		if err == nil {
			if sig, serr := stagedSignature(staged.Work, wanted); serr != nil || sig != staged.Signature {
				err = errors.New("the fetched copy changed while it was verified")
			}
		}
	}

	done := *v
	done.EndTime = time.Now()
	done.Notes = notes
	done.Warnings = warnings
	if err != nil {
		done.Status = backupmgr.BackupVerificationFailed
		done.Error = err.Error()
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModBackupStream, config.LvlErr, "Backup verification of %s backup %d from snapshot %s (%s level) failed on %s: %s", record.BackupTool, record.Id, resticLogSnapshotID(cluster, snapshot), level, server.URL, err)
	} else {
		done.Status = backupmgr.BackupVerificationPassed
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModBackupStream, config.LvlInfo, "Backup verification of %s backup %d from snapshot %s (%s level) passed on %s in %s", record.BackupTool, record.Id, resticLogSnapshotID(cluster, snapshot), level, server.URL, done.EndTime.Sub(done.StartTime).Round(time.Second))
	}
	for _, n := range notes {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModBackupStream, config.LvlInfo, "Backup verification of %s backup %d: %s", record.BackupTool, record.Id, n)
	}
	for _, w := range warnings {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModBackupStream, config.LvlWarn, "Backup verification of %s backup %d: %s", record.BackupTool, record.Id, w)
	}
	server.recordArchiveVerification(meta, &done)
}

// runArchivedVerification runs the levels on the staged copy m (its Dest is the staged path). A
// panic in what parses the backup, untrusted content, fails this verification, never the monitor.
func (server *ServerMonitor) runArchivedVerification(m *backupmgr.BackupMetadata, level, host, credential string) (notes, warnings []string, err error) {
	cluster := server.ClusterGroup
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("internal error: %v", r)
			stack := debug.Stack()
			if len(stack) > 4096 {
				stack = stack[:4096]
			}
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModBackupStream, config.LvlErr, "Backup verification of %s backup %d panicked: %v\n%s", m.BackupTool, m.Id, r, stack)
		}
	}()
	if m.BackupTool == config.ConstBackupLogicalTypeMydumper {
		notes, err = server.verifyMydumperIntegrity(m)
	} else {
		notes, err = server.verifyLogicalBackupIntegrity(m)
	}
	if err != nil || level != config.ConstBackupVerificationLevelRestore {
		return notes, nil, err
	}
	restoreNotes, warnings, err := verifyRestoreFor(server, m, host, credential)
	return append(notes, restoreNotes...), warnings, err
}

// verifyRestoreFor is the restore level: a variable for the tests that stand in for the
// verification server.
var verifyRestoreFor = func(server *ServerMonitor, m *backupmgr.BackupMetadata, host, credential string) ([]string, []string, error) {
	return server.verifyLogicalBackupRestore(m, host, credential)
}
