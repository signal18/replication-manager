// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"bufio"
	"bytes"
	stdgzip "compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/shirou/gopsutil/disk"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/backupmgr"
	"github.com/signal18/replication-manager/utils/misc"
	"github.com/signal18/replication-manager/utils/splitdump"
	"github.com/sirupsen/logrus"
)

// Reseed from a logical backup chosen by id that lives only in the attached restic archive
// (#2398 follow-up).
//
// The backup is fetched into a work directory of its own under the backup directory, never to
// its Dest: another backup, newer, may own that path, and the artifact is read, checked and
// restored from the work directory. The request checks, before anything is changed on the
// replica, that
//
//   - the catalogue holds a snapshot of the attached archive for this id (association by
//     catalogue, nothing more);
//   - the snapshot holds the artifact and its record: the record read in the snapshot names
//     the same id, source, destination, tool, format flags and position as the catalogue;
//   - the files the snapshot lists add up to the size and file count the record holds (not for an
//     encrypted artifact: the record measures the dump before it is encrypted);
//   - the fetched copy is complete and readable (the integrity checks of a discovered
//     backup, the dump's own footer or the splitdump manifest) and its own replication
//     position is the one recorded;
//   - the primary can serve that position (the coverage rule of the default reseed).
//
// None of it is a test restore, and none of it proves that the bytes are the ones the backup
// run wrote: no digest of a logical backup is recorded. It is the evidence the artifact in the
// snapshot is the backup of this id, and a refusal where that evidence is not there. The job
// repeats what can change in between (record, snapshot reference, work directory, primary,
// coverage) and restores from the work directory or refuses: it never resolves another backup.
// An encrypted artifact (.enc, .tar.enc) is fetched with its integrity sidecar (.hmac) and read
// through the product's own decryption (openRestoreArtifactStream, resolveRestoreArtifactPath):
// the HMAC is checked before any plaintext is read, with the current database password and the
// password history the restore of a local encrypted backup uses. No password that opens it is a
// refusal.
// The backup-verification switch and level are not read: they govern the verification of a
// backup, which this flow does not record, and a reseed request never runs a test restore. The
// same staging serves the on-demand verification of an archive-only backup
// (backup_verification_archive.go), which records its own result.
//
// Ownership: every work directory holds an owner file (who staged it, for which backup and
// snapshot, when). Only a directory with a valid owner file, directly under the backup directory,
// is ever removed as a leftover, and never one in use: a verification keeps its directory
// registered (archiveStagesInUse) until it ends, a reseed's stays until its job ends or a day has
// passed, and a server reseeding keeps every directory.

const (
	reseedStagedBackupID       = "staged_backup_id"
	reseedStagedBackupSource   = "staged_backup_source"
	reseedStagedBackupSnapshot = "staged_backup_snapshot"
	reseedStagedBackupDest     = "staged_backup_dest"
	reseedStagedBackupPath     = "staged_backup_path"
	reseedStagedBackupMeta     = "staged_backup_meta"
	reseedStagedBackupWork     = "staged_backup_work"
	reseedStagedBackupSig      = "staged_backup_signature"
	reseedStagedBackupPosition = "staged_backup_position"

	// archiveStageWorkPrefix is the prefix of a staging work directory: it matches
	// archiveRestoreWorkDirPattern, so the scheduled push leaves it out.
	archiveStageWorkPrefix = ".archive-restore-stage-"
	// archiveStageOwnerFile is the owner file of a work directory, at its root: the fetched
	// paths are below the directories restic mirrors, never next to it.
	archiveStageOwnerFile = ".owner.json"

	stagePurposeReseed       = "reseed"
	stagePurposeVerification = "verification"
)

// errArchiveStageBusy: another staged copy of the backup directory is in use.
var errArchiveStageBusy = errors.New("a staged copy of an archived backup is in use")

// archiveStageUse says what a staging is for.
type archiveStageUse struct {
	Purpose string
	RunID   string // the verification run
	// SkipFormatCheck leaves the format and position read of the staged copy to the caller (a
	// verification, whose levels do it and report it); the association checks still run.
	SkipFormatCheck bool
	// Archive and Snapshot pin what the caller accepted: when the attached archive or the snapshot the
	// catalogue records for the backup is no longer them, nothing is fetched (errArchiveRefChanged).
	// Empty: whatever is recorded now (the reseed, whose job rechecks the request's snapshot itself).
	Archive, Snapshot string
}

// errArchiveRefChanged: the archive or snapshot a staging was pinned to is not the recorded one now.
var errArchiveRefChanged = errors.New("the archive or snapshot of the backup changed")

// archiveStageOwner is the content of the owner file of a work directory.
type archiveStageOwner struct {
	Schema   int       `json:"schema"`
	Purpose  string    `json:"purpose"`
	BackupID int64     `json:"backupId"`
	Snapshot string    `json:"snapshot"`
	RunID    string    `json:"runId,omitempty"`
	Server   string    `json:"server"`
	Started  time.Time `json:"started"`
}

// archiveStagesInUse holds the work directories a flow of this process is using, by path, with
// their purpose.
var archiveStagesInUse sync.Map

// readArchiveStageOwner reads the owner file of work, which must be a plain directory.
func readArchiveStageOwner(work string) (*archiveStageOwner, error) {
	info, err := os.Lstat(work)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", work)
	}
	raw, err := os.ReadFile(filepath.Join(work, archiveStageOwnerFile))
	if err != nil {
		return nil, err
	}
	var o archiveStageOwner
	if err := json.Unmarshal(raw, &o); err != nil {
		return nil, err
	}
	if o.Schema != 1 || (o.Purpose != stagePurposeReseed && o.Purpose != stagePurposeVerification) || o.Started.IsZero() {
		return nil, errors.New("not an owner file of this flow")
	}
	return &o, nil
}

func writeArchiveStageOwner(work string, o archiveStageOwner) error {
	raw, err := json.Marshal(o)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(work, archiveStageOwnerFile), raw, 0o600)
}

// archiveSnapshotReader is what the staging asks of the archive: the entries of a snapshot, one
// file of it, and a restore of some paths into a directory. The restic one is the only one; the
// tests replace it.
type archiveSnapshotReader interface {
	List(snapshotID string, paths []string) ([]backupmgr.ResticLsEntry, error)
	Dump(snapshotID, path string, w io.Writer) error
	Restore(snapshotID, target string, include []string) error
}

type resticSnapshotReader struct{ repo *backupmgr.ResticManager }

func (r resticSnapshotReader) List(snapshotID string, paths []string) ([]backupmgr.ResticLsEntry, error) {
	return r.repo.ListSnapshotWithLogLevel(snapshotID, paths, true, logrus.DebugLevel)
}

func (r resticSnapshotReader) Dump(snapshotID, path string, w io.Writer) error {
	return r.repo.DumpSnapshot(snapshotID, path, w)
}

func (r resticSnapshotReader) Restore(snapshotID, target string, include []string) error {
	escaped := make([]string, len(include))
	for i, p := range include {
		escaped[i] = escapeResticPattern(p)
	}
	return r.repo.RestoreSnapshotSyncWithOptions(backupmgr.ResticRestoreOption{SnapshotID: snapshotID, TargetDir: target, Include: escaped})
}

// archiveSnapshotReaderFor is the reader of the attached restic archive; replaced by the tests.
var archiveSnapshotReaderFor = func(cluster *Cluster) archiveSnapshotReader {
	return resticSnapshotReader{repo: cluster.ResticManager}
}

// stagedArchiveBackup is a backup fetched from its snapshot into a work directory, with what the
// request checked about it. Meta is a copy of the catalogue record whose Dest is the staged path:
// the restore takes its format flags and position from it, never from the server's last backup.
type stagedArchiveBackup struct {
	ID        int64
	Source    string
	Snapshot  string
	Dest      string   // the original destination, as recorded: another backup may own it now
	Work      string   // the work directory this flow created and owns
	Path      string   // the staged artifact, in Work
	Signature string   // of the staged files, when they were checked
	Position  string   // the recorded position the staged copy was checked against
	Wanted    []string // the paths fetched, relative to Work
	Meta      backupmgr.BackupMetadata
}

// cleanup removes the work directory the staging created: nothing else.
func (s *stagedArchiveBackup) cleanup(base string) {
	if s == nil {
		return
	}
	removeArchiveStageWork(base, s.Work)
}

// removeArchiveStageWork removes work, only when it is a staging work directory directly under
// base: a payload or a caller can never take another path with it.
func removeArchiveStageWork(base, work string) {
	if work == "" || base == "" {
		return
	}
	work, base = filepath.Clean(work), filepath.Clean(base)
	if filepath.Dir(work) != base || !strings.HasPrefix(filepath.Base(work), archiveStageWorkPrefix) {
		return
	}
	archiveStagesInUse.Delete(work)
	os.RemoveAll(work)
}

// removeAllStagedWork removes a staging work directory of a job, and lstatStagedWork reads what is left of
// it afterwards (seams of the tests).
var (
	removeAllStagedWork = os.RemoveAll
	lstatStagedWork     = os.Lstat
)

// errStagedWorkGone: the staging work directory a job names is not there (removed already).
var errStagedWorkGone = errors.New("the staging directory is already removed")

// parseJobPayload is the payload of a job (its JSON text) as the job reads it: nil and no error when the
// job has none (an unstaged job may have none), an error when it is not a JSON object of strings.
func parseJobPayload(text string) (map[string]string, error) {
	if text == "" {
		return nil, nil
	}
	payload := make(map[string]string)
	if err := json.Unmarshal([]byte(text), &payload); err != nil {
		return nil, err
	}
	return payload, nil
}

// archiveStageBase is the backup directory a staging work directory of the source (the URL the job
// names) is made in: its server's backup directory when the cluster monitors it, else the one the
// same rule gives for that URL (working directory, cluster, host and port). Nothing is created. The
// job's payload never names the base: the work directory it names is checked against this.
func (cluster *Cluster) archiveStageBase(source string) (string, error) {
	if src := cluster.GetServerFromURL(source); src != nil {
		return filepath.Clean(src.GetMyBackupDirectoryPath()), nil
	}
	host, port, _ := misc.SplitHostPortDB(strings.TrimSpace(source))
	if n, err := strconv.Atoi(port); err != nil || n <= 0 || strconv.Itoa(n) != port {
		return "", fmt.Errorf("the source %q of the staged backup has no valid port", source)
	}
	if host == "" || host == "." || host == ".." || strings.ContainsAny(host, "/\\\x00") || strings.Contains(host, "..") {
		return "", fmt.Errorf("the source %q of the staged backup has no valid host name", source)
	}
	base := filepath.Clean(cluster.backupDirectoryPathOf(host, port))
	if filepath.Dir(base) != filepath.Clean(cluster.Conf.WorkingDir+"/"+config.ConstStreamingSubDir+"/"+cluster.Name) {
		return "", fmt.Errorf("the source %q of the staged backup is not a backup directory of cluster %s", source, cluster.Name)
	}
	return base, nil
}

// ownedStagedWork is the staging work directory a job may remove for the staged backup its payload
// names, or why it may not. The directory the payload names is only a candidate: it must be directly under
// the backup directory of the source (the base the rule gives, never one the payload gives), a plain
// directory (a symbolic link is not), with a regular owner file of a reseed staging that names the same
// backup, snapshot and source as the payload, and no verification may hold it. The owner file records
// the backup, snapshot and source of the staging, not the replica or the job it was made for (nothing
// does), so these checks show consistency with the payload, not a unique job: the path is the identity
// (a random name this process made for the request that armed the job). Anything missing, malformed or
// different is a reason and no directory. errStagedWorkGone: nothing to remove.
func (cluster *Cluster) ownedStagedWork(s *stagedArchiveBackup) (string, error) {
	if s.Work == "" {
		return "", errors.New("the job's payload names no staging directory")
	}
	if s.ID <= 0 || s.Snapshot == "" || s.Source == "" {
		return "", fmt.Errorf("the job's payload does not identify its staged backup (id %d, snapshot %q, source %q)", s.ID, s.Snapshot, s.Source)
	}
	base, err := cluster.archiveStageBase(s.Source)
	if err != nil {
		return "", err
	}
	work := filepath.Clean(s.Work)
	if filepath.Dir(work) != base || !strings.HasPrefix(filepath.Base(work), archiveStageWorkPrefix) {
		return "", fmt.Errorf("%s is not a staging directory of %s", work, base)
	}
	info, err := os.Lstat(work)
	if errors.Is(err, fs.ErrNotExist) {
		return "", errStagedWorkGone
	}
	if err != nil {
		return "", err
	}
	if !info.Mode().IsDir() {
		return "", fmt.Errorf("%s is not a plain directory", work)
	}
	ownerInfo, err := os.Lstat(filepath.Join(work, archiveStageOwnerFile))
	if err != nil {
		return "", fmt.Errorf("%s has no owner file: %w", work, err)
	}
	if !ownerInfo.Mode().IsRegular() {
		return "", fmt.Errorf("the owner file of %s is not a regular file", work)
	}
	o, err := readArchiveStageOwner(work)
	if err != nil {
		return "", fmt.Errorf("the owner file of %s is not readable: %w", work, err)
	}
	switch {
	case o.Purpose != stagePurposeReseed || o.RunID != "":
		return "", fmt.Errorf("%s belongs to a %s, not to a reseed", work, o.Purpose)
	case o.BackupID != s.ID:
		return "", fmt.Errorf("%s belongs to backup %d, the job's is backup %d", work, o.BackupID, s.ID)
	case o.Snapshot != s.Snapshot:
		return "", fmt.Errorf("%s holds snapshot %s, the job's is snapshot %s", work, o.Snapshot, s.Snapshot)
	case o.Server != s.Source:
		return "", fmt.Errorf("%s was staged for %s, the job's source is %s", work, o.Server, s.Source)
	}
	if purpose, held := archiveStagesInUse.Load(work); held && purpose != stagePurposeReseed {
		return "", fmt.Errorf("%s is held by a %s", work, purpose)
	}
	return work, nil
}

// removeJobStagedWork removes the staging directory of the staged backup a reseed job carries, when
// the payload's directory passes ownedStagedWork, whichever way the job ended. A directory that does not
// pass is left, with the reason logged. What is reported is what was observed after the removal: the
// directory is gone (removed), still there (the removal failed) or its state could not be read (not
// confirmed); a removal is never reported that was not observed, and the registration of a directory
// that may remain is kept. A job without a staged selection has nothing to remove.
func (server *ServerMonitor) removeJobStagedWork(task string, s *stagedArchiveBackup) {
	if s == nil {
		return
	}
	cluster := server.ClusterGroup
	work, err := cluster.ownedStagedWork(s)
	if errors.Is(err, errStagedWorkGone) {
		return
	}
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn,
			"The staged copy of backup %d of the %s job of %s is not removed by the job: %s. It stays where it is; a staging of an archived backup in that backup directory is refused while it is there, until it is removed by hand or, with a valid owner file and a source still monitored, it is older than %s and unused",
			s.ID, task, server.URL, err, staleStagedWorkAge)
		return
	}
	removeErr := removeAllStagedWork(work)
	_, statErr := lstatStagedWork(work)
	switch {
	case errors.Is(statErr, fs.ErrNotExist):
		// observed: the directory is not there
		archiveStagesInUse.Delete(work)
		if removeErr != nil && !errors.Is(removeErr, fs.ErrNotExist) {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn,
				"Removed the staged copy %s of backup %d of the %s job of %s, although the removal reported: %s", work, s.ID, task, server.URL, removeErr)
			return
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Removed the staged copy %s of backup %d of the %s job of %s", work, s.ID, task, server.URL)
	case statErr == nil:
		// observed: the directory is still there, whatever the removal reported
		reason := "the directory is still there"
		if removeErr != nil {
			reason = removeErr.Error() + "; the directory is still there"
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr,
			"The staged copy %s of backup %d of the %s job of %s could not be removed: %s. It is left; a staging of an archived backup in that backup directory is refused while it is there, until it is removed by hand or, with a valid owner file and a source still monitored, it is older than %s and unused",
			work, s.ID, task, server.URL, reason, staleStagedWorkAge)
	default:
		// not observed: the directory may or may not be there; its registration is kept
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr,
			"The removal of the staged copy %s of backup %d of the %s job of %s could not be confirmed: its state can not be read (%s; the removal reported: %v). It may still be there; a staging of an archived backup in that backup directory is refused while it is, until it is removed by hand or, with a valid owner file and a source still monitored, it is older than %s and unused",
			work, s.ID, task, server.URL, statErr, removeErr, staleStagedWorkAge)
	}
}

// recordedPosition is the position of a record as one comparable string.
func recordedPosition(m *backupmgr.BackupMetadata) string {
	return fmt.Sprintf("%s|%d|%s", m.BinLogFileName, m.BinLogFilePos, normalizeGTIDSet(m.BinLogGtid))
}

// stagedRestoreMeta is what, of a backup's record, the restore and its checks read the staged copy
// with: the tool, the dump form (single file, splitdump, the split-out accounts), the compression,
// the encryption (flag, formats, key version), the size and file count the copy was measured
// against and the method. The request records it in the job's payload, so the
// job restores with what the request checked: a record that differs by then is a refusal, never a
// fresher record's restore.
type stagedRestoreMeta struct {
	Method               backupmgr.BackupMethod `json:"method"`
	Tool                 string                 `json:"tool"`
	SplitDump            bool                   `json:"splitDump"`
	SplitUser            bool                   `json:"splitUser"`
	Compressed           bool                   `json:"compressed"`
	Encrypted            bool                   `json:"encrypted"`
	EncryptionAlgo       string                 `json:"encryptionAlgo"`
	IntegrityAlgo        string                 `json:"integrityAlgo"`
	EncryptionKeyVersion int                    `json:"encryptionKeyVersion"`
	Size                 int64                  `json:"size"`
	FileCount            int64                  `json:"fileCount"`
}

func restoreMetaOf(m *backupmgr.BackupMetadata) stagedRestoreMeta {
	return stagedRestoreMeta{Method: m.BackupMethod, Tool: m.BackupTool, SplitDump: m.SplitDump, SplitUser: m.SplitUser, Compressed: m.Compressed,
		Encrypted: m.Encrypted, EncryptionAlgo: m.EncryptionAlgo, IntegrityAlgo: m.IntegrityAlgo, EncryptionKeyVersion: m.EncryptionKeyVersion,
		Size: m.Size, FileCount: m.FileCount}
}

func (r stagedRestoreMeta) applyTo(m *backupmgr.BackupMetadata) {
	m.BackupMethod, m.BackupTool, m.SplitDump, m.SplitUser, m.Compressed = r.Method, r.Tool, r.SplitDump, r.SplitUser, r.Compressed
	m.Encrypted, m.EncryptionAlgo, m.IntegrityAlgo, m.EncryptionKeyVersion = r.Encrypted, r.EncryptionAlgo, r.IntegrityAlgo, r.EncryptionKeyVersion
	m.Size, m.FileCount = r.Size, r.FileCount
}

// archiveRestoreMetaDiff names what of the restore-relevant record differs between req, the
// request's, and live, the catalogue's now. "" when nothing does.
func archiveRestoreMetaDiff(req, live *backupmgr.BackupMetadata) string {
	a, b := restoreMetaOf(req), restoreMetaOf(live)
	if a == b {
		return ""
	}
	var d []string
	chk := func(name string, x, y any) {
		if x != y {
			d = append(d, fmt.Sprintf("%s %v -> %v", name, x, y))
		}
	}
	chk("method", a.Method, b.Method)
	chk("tool", a.Tool, b.Tool)
	chk("splitDump", a.SplitDump, b.SplitDump)
	chk("splitUser", a.SplitUser, b.SplitUser)
	chk("compressed", a.Compressed, b.Compressed)
	chk("encrypted", a.Encrypted, b.Encrypted)
	chk("encryptionAlgo", a.EncryptionAlgo, b.EncryptionAlgo)
	chk("integrityAlgo", a.IntegrityAlgo, b.IntegrityAlgo)
	chk("encryptionKeyVersion", a.EncryptionKeyVersion, b.EncryptionKeyVersion)
	chk("size", a.Size, b.Size)
	chk("fileCount", a.FileCount, b.FileCount)
	return strings.Join(d, ", ")
}

// normalizeGTIDSet drops the white space a client wraps a GTID set with.
func normalizeGTIDSet(s string) string {
	return strings.Join(strings.Fields(s), "")
}

// archiveStageRefusal says why meta, a backup kept only in its archive, cannot be staged, "" when
// it can. snapshot is the one of the attached archive that the catalogue records for it.
func (cluster *Cluster) archiveStageRefusal(meta *backupmgr.BackupMetadata) (snapshot string, why string) {
	switch {
	case meta == nil:
		return "", "no backup record"
	case meta.BackupMethod != backupmgr.BackupMethodLogical:
		return "", "only a logical backup can be reseeded from its archive"
	case meta.BackupTool != config.ConstBackupLogicalTypeMysqldump && meta.BackupTool != config.ConstBackupLogicalTypeMydumper:
		return "", fmt.Sprintf("a %s backup can not be reseeded from its archive", meta.BackupTool)
	case !meta.OriginalRemoved:
		return "", "its artifact is not only in the archive"
	case !meta.Completed:
		return "", "the backup is not completed"
	}
	if _, external := cluster.attachedExternalArchive(); external {
		return "", "the attached archive is an archive plugin's: only a restic archive can be read by this reseed"
	}
	if !cluster.Conf.BackupRestic || cluster.ResticManager == nil {
		return "", "no restic archive is attached"
	}
	if archiveBackupEncrypted(meta) {
		switch {
		case !strings.HasSuffix(meta.Dest, ".enc"):
			return "", fmt.Sprintf("its record says it is encrypted but its artifact %s is not an encrypted artifact name (.enc, .tar.enc)", filepath.Base(meta.Dest))
		case meta.EncryptionAlgo != "" && meta.EncryptionAlgo != backupmgr.EncryptionFormatOpenSSL:
			return "", fmt.Sprintf("it is encrypted with %q, which this build can not read", meta.EncryptionAlgo)
		case meta.IntegrityAlgo != "" && meta.IntegrityAlgo != backupmgr.IntegrityFormatHMACSHA256V1:
			return "", fmt.Sprintf("its integrity sidecar uses %q, which this build can not check", meta.IntegrityAlgo)
		}
	}
	snapshot = cluster.attachedSnapshot(meta)
	if snapshot == "" {
		return "", fmt.Sprintf("the catalogue records no snapshot of the attached archive %s for it", cluster.Conf.AttachedArchive())
	}
	return snapshot, ""
}

// archiveBackupEncrypted: the backup's artifact is a local encrypted artifact.
func archiveBackupEncrypted(meta *backupmgr.BackupMetadata) bool {
	return meta.Encrypted || isEncryptedBackupArtifact(meta.Dest)
}

// archiveStagePaths are the paths a backup needs from its snapshot: its artifact, the integrity
// sidecar of an encrypted artifact (without which it can not be opened), and the account sidecar
// of a single-file dump that has one.
func archiveStagePaths(meta *backupmgr.BackupMetadata) (artifact string, wanted []string) {
	artifact = filepath.Clean(meta.Dest)
	wanted = []string{artifact}
	if archiveBackupEncrypted(meta) {
		wanted = append(wanted, backupmgr.IntegritySidecarPath(artifact))
	}
	if meta.BackupTool == config.ConstBackupLogicalTypeMysqldump && !meta.SplitDump && meta.SplitUser {
		wanted = append(wanted, mysqldumpUserSidecarPath(artifact))
	}
	return artifact, wanted
}

// snapshotListing checks that the snapshot holds every wanted path and returns the size and the
// number of the files it holds under the artifact.
func snapshotListing(entries []backupmgr.ResticLsEntry, artifact string, wanted []string) (size, files int64, err error) {
	for _, w := range wanted {
		found := false
		for _, e := range entries {
			if e.Path == w || strings.HasPrefix(e.Path, w+"/") {
				found = true
				break
			}
		}
		if !found {
			return 0, 0, fmt.Errorf("the snapshot does not hold %s", w)
		}
	}
	for _, e := range entries {
		if e.Type == "file" && (e.Path == artifact || strings.HasPrefix(e.Path, artifact+"/")) {
			size += e.Size
			files++
		}
	}
	return size, files, nil
}

// archiveRecordMismatch compares the record read in the snapshot with the catalogue's: what
// makes the artifact in that snapshot the one of this id. "" when they agree.
func archiveRecordMismatch(cat, rec *backupmgr.BackupMetadata) string {
	switch {
	case rec.Id != cat.Id:
		return fmt.Sprintf("the record names backup %d", rec.Id)
	case rec.BackupTool != cat.BackupTool:
		return fmt.Sprintf("the record names the tool %q, the catalogue %q", rec.BackupTool, cat.BackupTool)
	case rec.Source != cat.Source:
		return fmt.Sprintf("the record names the source %q, the catalogue %q", rec.Source, cat.Source)
	case filepath.Clean(rec.Dest) != filepath.Clean(cat.Dest):
		return fmt.Sprintf("the record names the destination %s, the catalogue %s", rec.Dest, cat.Dest)
	case recordedPosition(rec) != recordedPosition(cat):
		return fmt.Sprintf("the record names the position %s, the catalogue %s", recordedPosition(rec), recordedPosition(cat))
	case rec.SplitDump != cat.SplitDump || rec.SplitUser != cat.SplitUser:
		return "the record and the catalogue differ on the format of the backup (splitdump, split user)"
	case rec.Encrypted != cat.Encrypted:
		return "the record and the catalogue differ on whether the backup is encrypted"
	}
	return ""
}

// snapshotBackupRecord reads in the snapshot the record of backup cat.Id: the file the backup
// writes beside its artifact, named by tool or by tool and id.
func snapshotBackupRecord(rd archiveSnapshotReader, base, snapshot string, cat *backupmgr.BackupMetadata) (*backupmgr.BackupMetadata, error) {
	var last error
	for _, name := range []string{fmt.Sprintf("%s.%d.meta.json", cat.BackupTool, cat.Id), cat.BackupTool + ".meta.json"} {
		var buf bytes.Buffer
		if err := rd.Dump(snapshot, filepath.Join(base, name), &limitedWriter{w: &buf, n: catalogueRecordMaxBytes}); err != nil {
			last = err
			continue
		}
		var rec backupmgr.BackupMetadata
		if err := json.Unmarshal(buf.Bytes(), &rec); err != nil {
			last = fmt.Errorf("%s: %w", name, err)
			continue
		}
		if rec.Id == cat.Id {
			return &rec, nil
		}
		last = fmt.Errorf("%s is the record of backup %d", name, rec.Id)
	}
	if last == nil {
		last = errors.New("no record file")
	}
	return nil, fmt.Errorf("the snapshot holds no record of backup %d: %w", cat.Id, last)
}

// stagedTreeSignature is a digest of the names, sizes, times and modes of every entry of root: a
// file, or a folder walked whole. A folder's own stat does not change when a file in it does.
func stagedTreeSignature(root string) (string, error) {
	var lines []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		lines = append(lines, fmt.Sprintf("%s|%d|%d|%o", rel, info.Size(), info.ModTime().UnixNano(), info.Mode()))
		return nil
	})
	if err != nil {
		return "", err
	}
	sort.Strings(lines)
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:]), nil
}

// stagedSignature is the signature of everything the staging fetched for the backup: its artifact,
// and the sidecars the restore reads beside it (the integrity sidecar of an encrypted artifact, the
// account sidecar of a single dump). work is the staging work directory the paths are fetched under.
func stagedSignature(work string, wanted []string) (string, error) {
	h := sha256.New()
	paths := append([]string(nil), wanted...)
	sort.Strings(paths)
	for _, w := range paths {
		sig, err := stagedTreeSignature(filepath.Join(work, w))
		if err != nil {
			return "", fmt.Errorf("%s: %w", w, err)
		}
		fmt.Fprintf(h, "%s=%s\n", w, sig)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// staleStagedWorkAge is how long a staging work directory may exist before it counts as a leftover
// of a job that never ran or of a crash: a reseed starts within minutes of its request.
const staleStagedWorkAge = 24 * time.Hour

// removeStaleStagedWork removes the staging work directory left, when it is demonstrably this
// flow's and no longer in use: directly under base, a plain directory with a valid owner file
// started more than staleStagedWorkAge ago, not held by a verification of this process, and no
// server of the cluster reseeding (a reseed requested earlier may still be queued for it). A
// directory without a valid owner file is never removed. It reports whether it removed it. A job
// that still wanted that copy refuses at its recheck, it never restores another backup.
func (cluster *Cluster) removeStaleStagedWork(base, left string, now time.Time) bool {
	base, left = filepath.Clean(base), filepath.Clean(left)
	if filepath.Dir(left) != base || !strings.HasPrefix(filepath.Base(left), archiveStageWorkPrefix) {
		return false
	}
	owner, err := readArchiveStageOwner(left)
	if err != nil || now.Sub(owner.Started) < staleStagedWorkAge {
		return false
	}
	if purpose, ok := archiveStagesInUse.Load(left); ok && purpose == stagePurposeVerification {
		return false
	}
	for _, s := range cluster.Servers {
		if s == nil {
			continue
		}
		if busy, _ := s.GetReseedingState(); busy {
			return false
		}
	}
	removeArchiveStageWork(base, left)
	if _, err = os.Lstat(left); err == nil {
		return false
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Removed the staged copy %s of backup %d (%s, started %s), left for more than %s", left, owner.BackupID, owner.Purpose, owner.Started.Format(time.RFC3339), staleStagedWorkAge)
	return true
}

// otherStagedWork names a staging work directory left in base, "" when none: one at a time, so
// a job that never ran cannot pile fetched backups up on the backup volume.
func otherStagedWork(base string) string {
	entries, err := os.ReadDir(base)
	if err != nil {
		return ""
	}
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), archiveStageWorkPrefix) {
			return filepath.Join(base, e.Name())
		}
	}
	return ""
}

// describeStagedWork says whose a work directory is, for a refusal.
func describeStagedWork(work string) string {
	if o, err := readArchiveStageOwner(work); err == nil {
		return fmt.Sprintf("%s: backup %d, %s, since %s", work, o.BackupID, o.Purpose, o.Started.Format(time.RFC3339))
	}
	return work + " (no owner file: not removed by replication-manager)"
}

// stageArchivedBackup fetches the backup meta, kept only in its archive, into a work directory
// and checks it as the contract above says. The work directory is removed on any error.
func (src *ServerMonitor) stageArchivedBackup(meta *backupmgr.BackupMetadata) (*stagedArchiveBackup, error) {
	return src.stageArchivedBackupFor(meta, archiveStageUse{Purpose: stagePurposeReseed})
}

// stageArchivedBackupFor is stageArchivedBackup for a use: the owner file names it, and the work
// directory is registered in use until it is removed.
func (src *ServerMonitor) stageArchivedBackupFor(meta *backupmgr.BackupMetadata, use archiveStageUse) (staged *stagedArchiveBackup, err error) {
	cluster := src.ClusterGroup
	snapshot, why := cluster.archiveStageRefusal(meta)
	if why != "" {
		return nil, fmt.Errorf("backup %d is kept only in its archive and %s", meta.Id, why)
	}
	if use.Snapshot != "" && (snapshot != use.Snapshot || cluster.Conf.AttachedArchive() != use.Archive) {
		return nil, fmt.Errorf("%w: backup %d was accepted for snapshot %s of archive %s, the catalogue now records %s of archive %s",
			errArchiveRefChanged, meta.Id, resticLogSnapshotID(cluster, use.Snapshot), use.Archive, resticLogSnapshotID(cluster, snapshot), cluster.Conf.AttachedArchive())
	}
	base := filepath.Clean(src.GetMyBackupDirectory())
	artifact, wanted := archiveStagePaths(meta)
	if !isStrictlyWithinBase(base, artifact) {
		return nil, fmt.Errorf("backup %d: %s is not an entry of the backup directory %s", meta.Id, artifact, base)
	}
	rd := archiveSnapshotReaderFor(cluster)

	// One fetch at a time per server, as restoreArchivedOriginal.
	src.archiveRestoreMutex.Lock()
	defer src.archiveRestoreMutex.Unlock()
	if left := otherStagedWork(base); left != "" && !cluster.removeStaleStagedWork(base, left, time.Now()) {
		return nil, fmt.Errorf("%w: %s; it is removed by the next request once it is older than %s and unused", errArchiveStageBusy, describeStagedWork(left), staleStagedWorkAge)
	}

	entries, err := rd.List(snapshot, wanted)
	if err != nil {
		return nil, fmt.Errorf("backup %d: cannot list snapshot %s: %w", meta.Id, resticLogSnapshotID(cluster, snapshot), err)
	}
	size, files, err := snapshotListing(entries, artifact, wanted)
	if err != nil {
		return nil, fmt.Errorf("backup %d: snapshot %s: %w", meta.Id, resticLogSnapshotID(cluster, snapshot), err)
	}
	// an encrypted artifact is not measured against the record: the record's size and file count
	// are those of the dump before it was encrypted (the HMAC and the decryption are its check)
	if !archiveBackupEncrypted(meta) {
		if meta.Size > 0 && size != meta.Size {
			return nil, fmt.Errorf("backup %d: the snapshot holds %d bytes of %s, the record %d", meta.Id, size, artifact, meta.Size)
		}
		if meta.FileCount > 0 && files != meta.FileCount {
			return nil, fmt.Errorf("backup %d: the snapshot holds %d file(s) under %s, the record %d", meta.Id, files, artifact, meta.FileCount)
		}
	}
	rec, err := snapshotBackupRecord(rd, base, snapshot, meta)
	if err != nil {
		return nil, fmt.Errorf("backup %d: %w", meta.Id, err)
	}
	if m := archiveRecordMismatch(meta, rec); m != "" {
		return nil, fmt.Errorf("backup %d: the record in snapshot %s does not match the catalogue: %s", meta.Id, resticLogSnapshotID(cluster, snapshot), m)
	}
	// Measured now, not from the cached disk stats; no measure, no fetch (F3).
	usage, err := disk.Usage(base)
	if err != nil {
		return nil, fmt.Errorf("backup %d: free space of %s: %w", meta.Id, base, err)
	}
	if usage.Free < uint64(size) {
		return nil, fmt.Errorf("backup %d: %d bytes free in %s, the backup needs %d", meta.Id, usage.Free, base, size)
	}

	work, err := os.MkdirTemp(base, archiveStageWorkPrefix)
	if err != nil {
		return nil, err
	}
	archiveStagesInUse.Store(filepath.Clean(work), use.Purpose)
	defer func() {
		if err != nil {
			removeArchiveStageWork(base, work)
		}
	}()
	if err = writeArchiveStageOwner(work, archiveStageOwner{Schema: 1, Purpose: use.Purpose, BackupID: meta.Id, Snapshot: snapshot, RunID: use.RunID, Server: src.URL, Started: time.Now()}); err != nil {
		return nil, fmt.Errorf("backup %d: owner file of the work directory: %w", meta.Id, err)
	}
	if err = rd.Restore(snapshot, work, wanted); err != nil {
		return nil, fmt.Errorf("backup %d: fetch from snapshot %s: %w", meta.Id, resticLogSnapshotID(cluster, snapshot), err)
	}
	path := filepath.Join(work, artifact)
	if _, err = os.Stat(path); err != nil {
		return nil, fmt.Errorf("backup %d: the fetch left no %s: %w", meta.Id, artifact, err)
	}
	staged = &stagedArchiveBackup{
		ID: meta.Id, Source: src.URL, Snapshot: snapshot, Dest: meta.Dest, Work: work, Path: path, Wanted: wanted,
		Position: recordedPosition(meta), Meta: *meta,
	}
	staged.Meta.Dest = path
	if !use.SkipFormatCheck {
		if err = src.checkStagedArchiveBackup(&staged.Meta); err != nil {
			return nil, fmt.Errorf("backup %d, fetched from snapshot %s: %w", meta.Id, resticLogSnapshotID(cluster, snapshot), err)
		}
	}
	if staged.Signature, err = stagedSignature(work, wanted); err != nil {
		return nil, fmt.Errorf("backup %d: %w", meta.Id, err)
	}
	return staged, nil
}

// checkStagedArchiveBackup reads the staged copy meta.Dest as its restore reads it and compares
// the replication position it holds with the recorded one. It records no verification: what it
// establishes is that the copy is complete and readable and holds the recorded position, not that
// it restores.
func (src *ServerMonitor) checkStagedArchiveBackup(meta *backupmgr.BackupMetadata) error {
	cluster := src.ClusterGroup
	staged := meta.Dest
	if archiveBackupEncrypted(meta) && (meta.SplitDump || meta.BackupTool == config.ConstBackupLogicalTypeMydumper) {
		// an encrypted folder is read as the restore reads it: decrypted (its HMAC checked first)
		// into a private temporary folder that goes when the check ends
		dir, cleanup, err := cluster.resolveRestoreArtifactPath(staged)
		if err != nil {
			return fmt.Errorf("open the encrypted folder %s: %w", filepath.Base(staged), err)
		}
		defer cleanup()
		staged = dir
	}
	switch {
	case meta.BackupTool == config.ConstBackupLogicalTypeMydumper:
		return cluster.checkStagedMydumper(meta, staged)
	case meta.SplitDump:
		if err := validateSplitDumpBackup(staged); err != nil {
			return err
		}
		md, err := splitdump.ReadMetadata(staged)
		if err != nil {
			return err
		}
		return stagedPositionMismatch(meta, md.File, md.Position, md.GTID)
	default:
		binlogRegex, _ := src.getBackupRegexPatterns()
		facts, err := cluster.readMysqldumpArtifact(staged, binlogRegex)
		if err != nil {
			return err
		}
		if !facts.comments {
			return errors.New("the dump is written without comments: no \"-- Dump completed\" line to tell that it is complete")
		}
		if !facts.completed {
			return errDumpNotCompleted
		}
		md, err := classifyStagedDump(cluster, staged)
		if err != nil {
			return err
		}
		if err := stagedPositionMismatch(meta, md.File, md.Position, md.GTID); err != nil {
			return err
		}
		if meta.SplitUser {
			sidecar := mysqldumpUserSidecarPath(staged)
			if _, err := cluster.readMysqldumpArtifact(sidecar, nil); err != nil {
				return fmt.Errorf("user sidecar %s: %w", filepath.Base(sidecar), err)
			}
		}
		return nil
	}
}

// classifyStagedDump reads a staged dump with the classifier the restore reads it with, and
// returns the position it holds: the one the restore points the replica at.
func classifyStagedDump(cluster *Cluster, path string) (splitdump.Metadata, error) {
	rc, _, err := cluster.openRestoreArtifactStream(path)
	if err != nil {
		return splitdump.Metadata{}, fmt.Errorf("open %s: %w", path, err)
	}
	defer rc.Close()
	plain := bufio.NewReader(rc)
	var r io.Reader = plain
	if magic, _ := plain.Peek(2); bytes.Equal(magic, []byte{0x1f, 0x8b}) || strings.HasSuffix(strings.TrimSuffix(path, ".enc"), ".gz") {
		gz, err := stdgzip.NewReader(plain)
		if err != nil {
			return splitdump.Metadata{}, fmt.Errorf("%s is not valid gzip: %w", path, err)
		}
		defer gz.Close()
		r = gz
	}
	res, err := splitdump.ClassifyStream(r, splitdump.ClassifyOptions{ApplicationWriter: io.Discard, SystemWriter: io.Discard})
	if err != nil {
		return splitdump.Metadata{}, fmt.Errorf("read %s: %w", path, err)
	}
	return res.Metadata, nil
}

// checkStagedMydumper checks a staged mydumper folder: its metadata says the dump finished and
// it holds a table file (inspectDiscoveredFolder: a completion line and a table, not a read of
// the data files), and the position the restore will read, with the parser the job uses
// (JobMyLoaderParseMeta), is the recorded one.
func (cluster *Cluster) checkStagedMydumper(meta *backupmgr.BackupMetadata, dir string) error {
	if cluster.VersionsMap == nil || cluster.VersionsMap.Get("mydumper") == nil {
		return errors.New("no mydumper version found: the position the restore reads can not be checked")
	}
	fi, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a mydumper folder", dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	names := make(map[string]bool, len(entries))
	for _, e := range entries {
		names[e.Name()] = true
	}
	probe := backupmgr.BackupMetadata{BackupTool: config.ConstBackupLogicalTypeMydumper}
	var failure string
	inspectDiscoveredFolder(&probe, func(name string) ([]byte, error) { return os.ReadFile(filepath.Join(dir, name)) }, names, func(format string, args ...any) {
		if failure == "" {
			failure = fmt.Sprintf(format, args...)
		}
	})
	if failure != "" {
		return errors.New(failure)
	}
	m, err := cluster.JobMyLoaderParseMeta(dir)
	if err != nil {
		return fmt.Errorf("mydumper metadata: %w", err)
	}
	return stagedPositionMismatch(meta, m.BinLogFileName, m.BinLogFilePos, m.BinLogUuid)
}

// stagedPositionMismatch compares the position a staged copy holds with the recorded one: every
// part the record has must be there and equal. A record's position the copy does not hold is
// refused, never taken as unchecked.
func stagedPositionMismatch(meta *backupmgr.BackupMetadata, file string, pos uint64, gtid string) error {
	if meta.BinLogFileName == "" && strings.TrimSpace(meta.BinLogGtid) == "" {
		return errors.New("the record holds no replication position")
	}
	if meta.BinLogFileName != "" {
		if file == "" {
			return fmt.Errorf("the copy holds no binary log position, the record has %s:%d", meta.BinLogFileName, meta.BinLogFilePos)
		}
		if file != meta.BinLogFileName || pos != meta.BinLogFilePos {
			return fmt.Errorf("the copy holds the binary log position %s:%d, the record has %s:%d", file, pos, meta.BinLogFileName, meta.BinLogFilePos)
		}
	}
	if g := normalizeGTIDSet(meta.BinLogGtid); g != "" {
		if normalizeGTIDSet(gtid) == "" {
			return fmt.Errorf("the copy holds no GTID set, the record has %s", g)
		}
		if normalizeGTIDSet(gtid) != g {
			return fmt.Errorf("the copy holds the GTID set %s, the record has %s", normalizeGTIDSet(gtid), g)
		}
	}
	return nil
}

// addStagedSelection adds to the reseed payload the backup the request staged and checked: the
// job restores that copy or refuses. These keys are not the default reseed's selection
// (reseedSelectedBackupID), whose job-time recheck requires the backup to be the last of its source.
func addStagedSelection(payload string, s *stagedArchiveBackup, requestStopAttempted bool) (string, error) {
	m := map[string]string{}
	if err := json.Unmarshal([]byte(payload), &m); err != nil {
		return "", fmt.Errorf("Failed to read logical reseed payload: %v", err)
	}
	m[reseedStagedBackupID] = strconv.FormatInt(s.ID, 10)
	m[reseedStagedBackupSource] = s.Source
	m[reseedStagedBackupSnapshot] = s.Snapshot
	m[reseedStagedBackupDest] = s.Dest
	m[reseedStagedBackupPath] = s.Path
	m[reseedStagedBackupWork] = s.Work
	m[reseedStagedBackupSig] = s.Signature
	m[reseedStagedBackupPosition] = s.Position
	rm, err := json.Marshal(restoreMetaOf(&s.Meta))
	if err != nil {
		return "", fmt.Errorf("Failed to marshal the staged backup's record: %v", err)
	}
	m[reseedStagedBackupMeta] = string(rm)
	if requestStopAttempted {
		m[reseedRequestStopAttempted] = "true"
	}
	out, err := json.Marshal(m)
	if err != nil {
		return "", fmt.Errorf("Failed to marshal logical reseed payload: %v", err)
	}
	return string(out), nil
}

// stagedSelectionFromPayload is the staged backup a payload names, nil when it names none.
func stagedSelectionFromPayload(payload map[string]string) *stagedArchiveBackup {
	idText := strings.TrimSpace(payload[reseedStagedBackupID])
	if idText == "" {
		return nil
	}
	id, _ := strconv.ParseInt(idText, 10, 64)
	s := &stagedArchiveBackup{
		ID:        id,
		Source:    strings.TrimSpace(payload[reseedStagedBackupSource]),
		Snapshot:  strings.TrimSpace(payload[reseedStagedBackupSnapshot]),
		Dest:      payload[reseedStagedBackupDest],
		Path:      payload[reseedStagedBackupPath],
		Work:      payload[reseedStagedBackupWork],
		Signature: payload[reseedStagedBackupSig],
		Position:  payload[reseedStagedBackupPosition],
	}
	// the record the request checked the copy with; absent or unreadable it stays empty, and the
	// job's recheck refuses (it never restores with a record of its own choosing)
	var rm stagedRestoreMeta
	if json.Unmarshal([]byte(payload[reseedStagedBackupMeta]), &rm) == nil {
		rm.applyTo(&s.Meta)
	}
	s.Meta.Id, s.Meta.Source = id, s.Source
	return s
}

// recheckStagedArchiveBackup is the job's look at the backup the request staged: the record and
// its snapshot reference as the request left them, the work directory and every file in it
// unchanged, and the position still servable by primary, read now. It returns the record the
// restore takes its metadata from. Any doubt is a refusal: another backup is never restored.
func (server *ServerMonitor) recheckStagedArchiveBackup(p reseedMasterProbe, s *stagedArchiveBackup, primary *ServerMonitor) (*backupmgr.BackupMetadata, error) {
	cluster := server.ClusterGroup
	if primary == nil {
		return nil, errors.New("no primary to serve the archived backup chosen by the request")
	}
	src := cluster.GetServerFromURL(s.Source)
	if src == nil {
		return nil, fmt.Errorf("the source %s of the archived backup chosen by the request is no longer in the cluster", s.Source)
	}
	base := filepath.Clean(src.GetMyBackupDirectory())
	if filepath.Dir(filepath.Clean(s.Work)) != base || !strings.HasPrefix(filepath.Base(s.Work), archiveStageWorkPrefix) || !isPathWithinBase(s.Work, s.Path) {
		return nil, fmt.Errorf("the staged copy %s is not in a staging directory of %s", s.Path, base)
	}
	live := cluster.BackupMetaMap.Get(s.ID)
	if live == nil {
		return nil, fmt.Errorf("backup %d, chosen by the request, is no longer in the catalogue", s.ID)
	}
	src.backupMetaMutex.Lock()
	rec := *live
	src.backupMetaMutex.Unlock()
	switch {
	case rec.Source != s.Source:
		return nil, fmt.Errorf("backup %d is no longer a backup of %s", s.ID, s.Source)
	case cluster.attachedSnapshot(&rec) != s.Snapshot:
		return nil, fmt.Errorf("backup %d no longer records snapshot %s of the attached archive", s.ID, resticLogSnapshotID(cluster, s.Snapshot))
	case filepath.Clean(rec.Dest) != filepath.Clean(s.Dest):
		return nil, fmt.Errorf("backup %d is no longer at %s", s.ID, s.Dest)
	case !rec.Completed:
		return nil, fmt.Errorf("backup %d is no longer complete", s.ID)
	case recordedPosition(&rec) != s.Position:
		return nil, fmt.Errorf("the position recorded for backup %d changed since the request", s.ID)
	}
	// the restore takes the record the request checked, never a fresher one: what the request read the
	// copy with is what the job restores it with, or the job refuses
	if s.Meta.BackupTool == "" {
		return nil, fmt.Errorf("the request did not record the metadata of backup %d it checked the staged copy with", s.ID)
	}
	if d := archiveRestoreMetaDiff(&s.Meta, &rec); d != "" {
		return nil, fmt.Errorf("the record of backup %d changed since the request (%s): the staged copy was checked with the earlier one", s.ID, d)
	}
	if err := cluster.backupUseRefusal(&rec); err != nil {
		return nil, fmt.Errorf("backup %d, chosen by the request: %w", s.ID, err)
	}
	if err := cluster.registeredReseedRefusal(&rec); err != nil {
		return nil, fmt.Errorf("backup %d, chosen by the request: %w", s.ID, err)
	}
	_, wanted := archiveStagePaths(&rec)
	sig, err := stagedSignature(s.Work, wanted)
	if err != nil {
		return nil, fmt.Errorf("the staged copy of backup %d is gone: %w", s.ID, err)
	}
	if sig != s.Signature {
		return nil, fmt.Errorf("the staged copy of backup %d changed since it was checked", s.ID)
	}
	// the catalogue's record, now known to hold what the request checked in every field the restore
	// reads; its Dest the staged copy
	rec.Dest = s.Path
	if cov := cluster.coverageOfBackup(p, primary, server, cluster.reseedTargetFor(server), &rec); cov.Verdict != coverageCovered {
		return nil, fmt.Errorf("backup %d can no longer be served by the primary %s (%s): %s", s.ID, primary.URL, cov.Verdict, cov.Reason)
	}
	return &rec, nil
}

// archiveStageLoadScriptRefusal is why a backup chosen by id from its archive is not restored while a
// backup-load-script is set, "" when it can be. The job then restores with the script, which is called
// with the replica, the primary, the ports, the credentials and the cluster name: it is told neither
// the backup, nor the snapshot, nor the staged copy, so the backup that was chosen and checked could
// not be the one restored. The script and its interface are left as they are; only this request is refused.
func archiveStageLoadScriptRefusal(loadScript string) string {
	if loadScript == "" {
		return ""
	}
	return "backup-load-script is set: the script is not told which backup to restore, so the backup chosen by id can not be restored with it; unset backup-load-script, or restore the backup from its snapshot"
}

// reseedFromArchivedBackup reseeds server from meta, a backup kept only in its archive: staged,
// checked and covered before the reseed is prepared, so a refusal here has changed nothing on the
// replica (the prepare itself stops the link of a server in point-in-time recovery).
func (cluster *Cluster) reseedFromArchivedBackup(server *ServerMonitor, meta *backupmgr.BackupMetadata) error {
	// refused before anything else: nothing is fetched, no job is made, the replica is not touched
	if why := archiveStageLoadScriptRefusal(cluster.Conf.BackupLoadScript); why != "" {
		return fmt.Errorf("backup %d is kept only in its archive and %s", meta.Id, why)
	}
	if _, why := cluster.archiveStageRefusal(meta); why != "" {
		return fmt.Errorf("backup %d is kept only in its archive and %s", meta.Id, why)
	}
	// point-in-time recovery has its own position and stops the replication link before any
	// refusal (the prepare): not supported for a staged backup, refused before anything is
	// fetched or changed
	if server.PointInTimeMeta.IsInPITR {
		return fmt.Errorf("backup %d is kept only in its archive: %s is in point-in-time recovery, which is not supported from an archived backup; leave it, or restore the backup from its snapshot", meta.Id, server.URL)
	}
	src := cluster.GetServerFromURL(meta.Source)
	if src == nil {
		return fmt.Errorf("backup %d is kept only in its archive: its source %s is no longer monitored", meta.Id, meta.Source)
	}
	primary := cluster.GetMaster()
	if primary == nil {
		return errors.New("no primary: the position of an archived backup can not be checked")
	}
	record := *meta
	// the recorded position first: a refusal costs no fetch
	if cov := cluster.coverageOfBackup(newReseedProbe(primary), primary, server, cluster.reseedTargetFor(server), &record); cov.Verdict != coverageCovered {
		return fmt.Errorf("backup %d can not seed %s from the primary %s (%s): %s", meta.Id, server.URL, primary.URL, cov.Verdict, cov.Reason)
	}
	staged, err := src.stageArchivedBackup(&record)
	if err != nil {
		return err
	}
	base := filepath.Clean(src.GetMyBackupDirectory())
	// the position of the copy, read from it: the primary read again, the one a failover in
	// between would have changed is refused
	if err := cluster.primaryUnchanged(primary); err != nil {
		staged.cleanup(base)
		return err
	}
	if cov := cluster.coverageOfBackup(newReseedProbe(primary), primary, server, cluster.reseedTargetFor(server), &staged.Meta); cov.Verdict != coverageCovered {
		staged.cleanup(base)
		return fmt.Errorf("backup %d, fetched from its snapshot, can not seed %s from the primary %s (%s): %s", meta.Id, server.URL, primary.URL, cov.Verdict, cov.Reason)
	}
	// What the copy about to be restored is, against the last archive verification of this backup:
	// reported, and refused only when a passed verification of the same scope read another copy (it is
	// no gate for a missing, failed, running, other-snapshot or not comparable result:
	// backup-verification is not a reseed gate)
	src.backupMetaMutex.Lock()
	var last *backupmgr.BackupVerification
	if meta.ArchiveVerification != nil {
		c := *meta.ArchiveVerification
		if c.Archive != nil {
			ac := *c.Archive
			c.Archive = &ac
		}
		last = &c
	}
	src.backupMetaMutex.Unlock()
	assoc := associateStagedCopy(last, meta.Id, cluster.Conf.AttachedArchive(), staged)
	switch assoc.State {
	case stagedCopyDiffers:
		staged.cleanup(base)
		return fmt.Errorf("backup %d: the copy fetched from snapshot %s does not match the result of verification run %s, which passed (%s): the fetched files and the verification record are inconsistent, and which of them is wrong is not established; nothing was restored", meta.Id, resticLogSnapshotID(cluster, staged.Snapshot), last.RunID, assoc.Text)
	case stagedCopyFailed:
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn,
			"Reseed of %s from backup %d goes on although the last verification of its copy in snapshot %s failed (%s level): %s", server.URL, meta.Id, resticLogSnapshotID(cluster, staged.Snapshot), last.Level, last.Error)
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo,
		"Reseed of %s from backup %d (%s) fetched from snapshot %s into %s, checked, requested; against the archive verification: %s", server.URL, meta.Id, meta.BackupTool, resticLogSnapshotID(cluster, staged.Snapshot), staged.Path, assoc.Text)
	if err := server.JobReseedLogicalBackupFromPathWithOptions(nil, meta.BackupTool, staged.Path, JobReseedLogicalOptions{Staged: staged}); err != nil {
		staged.cleanup(base)
		return err
	}
	return nil
}
