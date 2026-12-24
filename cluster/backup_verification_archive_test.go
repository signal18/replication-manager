package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/klauspost/compress/zstd"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/backupmgr"
	"github.com/signal18/replication-manager/utils/version"
)

// These tests use the fake snapshot reader of the staging tests (srv_job_backup_archive_stage_test.go)
// and real encryption; the restore level is a stand-in for the verification server
// (verifyRestoreFor), the mydumper loader runs against a recording sqlmock connection. None of it
// loads a database: they show what is fetched, what is read, what is recorded and where.

const (
	levelIntegrity = config.ConstBackupVerificationLevelIntegrity
	levelRestore   = config.ConstBackupVerificationLevelRestore
)

// runArchived runs the on-demand verification of a (kept only in snapshot snap) synchronously, as
// its goroutine does once it holds the backup: the run is recorded first, then ended.
func (fx *stageFixture) runArchived(a *archived, level string) *backupmgr.BackupVerification {
	fx.t.Helper()
	snap := a.cat.ArchiveSnapshot("a1")
	seq, err := fx.primary.startVerificationRunFor(a.cat, level, "run-"+level, "a1", snap)
	if err != nil {
		fx.t.Fatal(err)
	}
	fx.primary.verifyArchivedBackupRun(a.cat, level, "run-"+level, seq)
	return a.cat.ArchiveVerification
}

// snapshotDigest is the digest of the files as the snapshot holds them, to compare with the digest
// recorded from the fetched copy.
func snapshotDigest(t *testing.T, fx *stageFixture, snap string, wanted []string) string {
	t.Helper()
	d, _, _, err := stagedContentDigest(fx.archive.root(snap), wanted)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestVerifiableArchivedBackup(t *testing.T) {
	fx := newStageFixture(t)
	ok := func() *backupmgr.BackupMetadata {
		m := &backupmgr.BackupMetadata{Id: 1, BackupMethod: backupmgr.BackupMethodLogical, BackupTool: "mysqldump", Source: fx.primary.URL, Dest: filepath.Join(fx.dir, "mysqldump.sql.gz"), Completed: true, OriginalRemoved: true}
		m.SetArchiveSnapshot("a1", "snap1")
		return m
	}
	cases := []struct {
		name   string
		change func(*backupmgr.BackupMetadata)
		want   string
	}{
		{"mysqldump", func(*backupmgr.BackupMetadata) {}, ""},
		{"mydumper", func(m *backupmgr.BackupMetadata) { m.BackupTool = "mydumper" }, ""},
		{"physical", func(m *backupmgr.BackupMetadata) { m.BackupMethod = backupmgr.BackupMethodPhysical }, "is not verified"},
		{"dumpling", func(m *backupmgr.BackupMetadata) { m.BackupTool = "dumpling" }, "is not verified"},
		{"not a backup", func(m *backupmgr.BackupMetadata) { m.NotABackup, m.DiscoveryNote = true, "no table" }, "not a backup"},
		{"not completed", func(m *backupmgr.BackupMetadata) { m.Completed = false }, "did not complete"},
		{"no snapshot of the attached archive", func(m *backupmgr.BackupMetadata) { m.ArchiveRefs, m.ResticSnapshotID = nil, "" }, "no snapshot"},
		{"encrypted with an unknown algorithm", func(m *backupmgr.BackupMetadata) {
			m.Encrypted, m.Dest, m.EncryptionAlgo = true, m.Dest+".enc", "x-v9"
		}, "can not read"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m := ok()
			c.change(m)
			snap, err := fx.cluster.verifiableArchivedBackup(m)
			switch {
			case c.want == "" && (err != nil || snap != "snap1"):
				t.Fatalf("snapshot %q, err %v", snap, err)
			case c.want != "" && (err == nil || !errors.Is(err, ErrBackupNotVerifiable) || !strings.Contains(err.Error(), c.want)):
				t.Fatalf("err %v, want %q", err, c.want)
			}
		})
	}
	fx.cluster.Conf.BackupRestic = false
	if _, err := fx.cluster.verifiableArchivedBackup(ok()); !errors.Is(err, ErrBackupNotVerifiable) || !strings.Contains(err.Error(), "no restic archive") {
		t.Fatalf("no restic: %v", err)
	}
}

// The file's own rules are unchanged: a mydumper backup on disk is still not verifiable (so the
// verification after a backup never takes it), and a backup whose original is gone is not
// verifiable from a file that is not there.
func TestVerifiableLogicalBackupIsUnchanged(t *testing.T) {
	fx := newStageFixture(t)
	m := &backupmgr.BackupMetadata{Id: 1, BackupMethod: backupmgr.BackupMethodLogical, BackupTool: "mydumper", Source: fx.primary.URL, Dest: filepath.Join(fx.dir, "mydumper"), Completed: true}
	if err := fx.cluster.verifiableLogicalBackup(m); !errors.Is(err, ErrBackupNotVerifiable) {
		t.Fatalf("mydumper on disk: %v", err)
	}
	m.BackupTool, m.OriginalRemoved = "mysqldump", true
	if err := fx.cluster.verifiableLogicalBackup(m); !errors.Is(err, ErrBackupNotVerifiable) || !strings.Contains(err.Error(), "only in its archive") {
		t.Fatalf("mysqldump whose original is gone: %v", err)
	}
}

// With the switch on and the level restore, a mydumper backup taken now starts no verification and
// no test restore: the automatic path asks verifiableLogicalBackup, which mydumper still fails.
func TestAutomaticVerificationNeverTakesMydumper(t *testing.T) {
	fx := newStageFixture(t)
	fx.cluster.Conf.BackupVerification = true
	fx.cluster.Conf.BackupVerificationLevel = levelRestore
	fx.cluster.Conf.BackupVerificationHost = "verify:3306"
	old := verifyRestoreFor
	called := 0
	verifyRestoreFor = func(*ServerMonitor, *backupmgr.BackupMetadata, string, string) ([]string, []string, error) {
		called++
		return nil, nil, nil
	}
	t.Cleanup(func() { verifyRestoreFor = old })
	m := &backupmgr.BackupMetadata{Id: 5, BackupMethod: backupmgr.BackupMethodLogical, BackupTool: "mydumper", Source: fx.primary.URL, Dest: filepath.Join(fx.dir, "mydumper"), Completed: true}
	fx.primary.verifyBackupAfterBackup(m)
	if m.Verification != nil || len(m.VerificationRuns) != 0 || called != 0 {
		t.Fatalf("a mydumper backup was verified automatically: %+v, restore called %d", m.Verification, called)
	}
	// and an archived backup is not taken by the automatic path either: it is on demand only
	a := fx.addArchived(6, "mysqldump", "mysqldump.sql.gz", "s", fx.singleDump(dumpText(stageFile, stagePos, stageGtid, true)), stageFile, stagePos, stageGtid)
	fx.primary.verifyBackupAfterBackup(a.cat)
	if a.cat.ArchiveVerification != nil || a.cat.Verification != nil || fx.archive.fetches != 0 {
		t.Fatalf("an archived backup was verified automatically")
	}
}

// ---- the integrity level on the fetched copy

func TestVerifyArchivedBackup_Integrity(t *testing.T) {
	kinds := []struct {
		name  string
		build func(fx *stageFixture) *archived
	}{
		{"mysqldump single file with its account sidecar", func(fx *stageFixture) *archived {
			a := fx.addArchived(1, "mysqldump", "mysqldump.sql.gz", "s1", fx.singleDump(dumpText(stageFile, stagePos, stageGtid, true)), stageFile, stagePos, stageGtid,
				func(cat, rec *backupmgr.BackupMetadata) { cat.SplitUser, rec.SplitUser = true, true })
			fx.archive.put("s1", mysqldumpUserSidecarPath(a.dest), gz(fx.t, "CREATE USER u;\n-- Dump completed on 2026-12-20\n"))
			return a
		}},
		{"splitdump folder", func(fx *stageFixture) *archived {
			return fx.addArchived(2, "mysqldump", "splitdump", "s2", fx.splitdump(stageFile, stagePos, stageGtid), stageFile, stagePos, stageGtid,
				func(cat, rec *backupmgr.BackupMetadata) { cat.SplitDump, rec.SplitDump = true, true })
		}},
		{"mydumper folder", func(fx *stageFixture) *archived {
			return fx.addArchived(3, "mydumper", "mydumper", "s3", fx.mydumper("binlog.000022", 355, "0-1-679", true), "binlog.000022", 355, "0-1-679")
		}},
		{"mysqldump encrypted", func(fx *stageFixture) *archived {
			fx.enableEncryption("pw1")
			enc, em := fx.encryptedArtifact("mysqldump.sql.gz", func(st string) { os.WriteFile(st, gz(fx.t, dumpText(stageFile, stagePos, stageGtid, true)), 0o644) })
			return fx.addEncrypted(4, "mysqldump", "s4", enc, em, stageFile, stagePos, stageGtid)
		}},
		{"mydumper encrypted folder", func(fx *stageFixture) *archived {
			fx.enableEncryption("pw1")
			enc, em := fx.encryptedArtifact("mydumper", func(st string) {
				if err := os.Rename(fx.mydumper("binlog.000022", 355, "0-1-679", true), st); err != nil {
					fx.t.Fatal(err)
				}
			})
			return fx.addEncrypted(5, "mydumper", "s5", enc, em, "binlog.000022", 355, "0-1-679")
		}},
	}
	for _, k := range kinds {
		t.Run(k.name, func(t *testing.T) {
			fx := newStageFixture(t)
			a := k.build(fx)
			snap := a.cat.ArchiveSnapshot("a1")
			// an earlier verification of the file, kept as it was
			earlier := &backupmgr.BackupVerification{Level: levelRestore, Status: backupmgr.BackupVerificationPassed, RunID: "local", Host: "verify:3306",
				Artifact: &backupmgr.ArtifactFingerprint{Files: 1, Size: 10, ModTime: time.Unix(1, 0)}}
			a.cat.Verification = earlier
			beforeFiles := dirNames(t, fx.dir)

			v := fx.runArchived(a, levelIntegrity)
			if v == nil || v.Status != backupmgr.BackupVerificationPassed || v.Level != levelIntegrity || v.Error != "" {
				t.Fatalf("result: %+v", v)
			}
			// what was checked
			_, wanted := archiveStagePaths(a.cat)
			var sidecars []string
			for _, w := range wanted[1:] {
				sidecars = append(sidecars, w)
			}
			got := v.Archive
			if got == nil || got.Archive != "a1" || got.Snapshot != snap || got.BackupID != a.cat.Id || got.Tool != a.cat.BackupTool || got.Artifact != a.dest || strings.Join(got.Sidecars, ",") != strings.Join(sidecars, ",") {
				t.Fatalf("what was checked: %+v", got)
			}
			if got.SHA256 == "" || got.Files == 0 || got.Size == 0 || got.SHA256 != snapshotDigest(t, fx, snap, wanted) {
				t.Fatalf("digest %q (%d files, %d bytes), the files in the snapshot digest to %q", got.SHA256, got.Files, got.Size, snapshotDigest(t, fx, snap, wanted))
			}
			if v.Artifact != nil {
				t.Fatalf("an archive result carries no file fingerprint: %+v", v.Artifact)
			}
			// the earlier result of the file is untouched
			if a.cat.Verification != earlier || earlier.Status != backupmgr.BackupVerificationPassed || earlier.Level != levelRestore || earlier.Artifact.Size != 10 {
				t.Fatalf("the verification of the file was changed: %+v", a.cat.Verification)
			}
			// the run history names the snapshot
			if n := len(a.cat.VerificationRuns); n != 1 || a.cat.VerificationRuns[0].Snapshot != snap || a.cat.VerificationRuns[0].Archive != "a1" || a.cat.VerificationRuns[0].Status != backupmgr.BackupVerificationPassed {
				t.Fatalf("runs: %+v", a.cat.VerificationRuns)
			}
			// no file of the backup directory was written (the record file of the path is another
			// backup's) and nothing is left of the staging
			if after := dirNames(t, fx.dir); after != beforeFiles {
				t.Fatalf("the backup directory changed: %q -> %q", beforeFiles, after)
			}
			if w := stagedWorkDirs(t, fx.dir); len(w) != 0 {
				t.Fatalf("staging left: %v", w)
			}
			if _, ok := archiveStagesInUse.Load(filepath.Clean(filepath.Join(fx.dir, "x"))); ok {
				t.Fatal("registry")
			}
		})
	}
}

func dirNames(t *testing.T, dir string) string {
	t.Helper()
	entries, _ := os.ReadDir(dir)
	var names []string
	for _, e := range entries {
		if e.Name() == ".backup-encryption-permissions-migrated" {
			continue // the marker the encryption code writes on its first use of a backup directory
		}
		names = append(names, e.Name())
	}
	return strings.Join(names, ",")
}

// A backup whose record file is the last backup's own is written, as the archive removal does.
func TestVerifyArchivedBackup_LastBackupRecordFileIsWritten(t *testing.T) {
	fx := newStageFixture(t)
	a := fx.addArchived(1, "mysqldump", "mysqldump.sql.gz", "s1", fx.singleDump(dumpText(stageFile, stagePos, stageGtid, true)), stageFile, stagePos, stageGtid)
	fx.primary.backupMetaMutex.Lock()
	fx.primary.LastBackupMeta.Logical = a.cat
	fx.primary.backupMetaMutex.Unlock()
	fx.runArchived(a, levelIntegrity)
	onDisk, err := readBackupMetadataFile(fx.primary.backupMetaFilePath(a.cat))
	if err != nil || onDisk.ArchiveVerification == nil || onDisk.ArchiveVerification.Status != backupmgr.BackupVerificationPassed || onDisk.ArchiveVerification.Archive.Snapshot != "s1" {
		t.Fatalf("meta file: %+v %v", onDisk, err)
	}
}

func TestVerifyArchivedBackup_Failures(t *testing.T) {
	cases := []struct {
		name  string
		level string
		build func(fx *stageFixture) *archived
		want  string
	}{
		{"mysqldump without its footer", levelIntegrity, func(fx *stageFixture) *archived {
			return fx.addArchived(1, "mysqldump", "mysqldump.sql.gz", "s", fx.singleDump(dumpText(stageFile, stagePos, stageGtid, false)), stageFile, stagePos, stageGtid)
		}, "did not finish"},
		{"mysqldump of another position than the record", levelIntegrity, func(fx *stageFixture) *archived {
			a := fx.addArchived(1, "mysqldump", "mysqldump.sql.gz", "s", fx.singleDump(dumpText(stageFile, stagePos+1, stageGtid, true)), stageFile, stagePos, stageGtid)
			return a
		}, "position"},
		{"splitdump with its manifest damaged", levelIntegrity, func(fx *stageFixture) *archived {
			d := fx.splitdump(stageFile, stagePos, stageGtid)
			os.WriteFile(filepath.Join(d, "manifest"), []byte("{"), 0o644)
			return fx.addArchived(2, "mysqldump", "splitdump", "s", d, stageFile, stagePos, stageGtid,
				func(cat, rec *backupmgr.BackupMetadata) { cat.SplitDump, rec.SplitDump = true, true })
		}, ""},
		{"mydumper whose dump did not finish", levelIntegrity, func(fx *stageFixture) *archived {
			return fx.addArchived(3, "mydumper", "mydumper", "s", fx.mydumper("binlog.000022", 355, "0-1-679", false), "binlog.000022", 355, "0-1-679")
		}, "did not finish"},
		{"mydumper of another position than the record", levelIntegrity, func(fx *stageFixture) *archived {
			return fx.addArchived(3, "mydumper", "mydumper", "s", fx.mydumper("binlog.000022", 356, "0-1-679", true), "binlog.000022", 355, "0-1-679")
		}, "position"},
		{"mydumper with a compressed file cut short", levelIntegrity, func(fx *stageFixture) *archived {
			d := fx.mydumper("binlog.000022", 355, "0-1-679", true)
			whole := gz(fx.t, "INSERT INTO `t` VALUES (1),(2),(3);\n"+strings.Repeat("-- padding\n", 200))
			os.WriteFile(filepath.Join(d, "app.t.00001.sql.gz"), whole[:len(whole)-12], 0o644)
			return fx.addArchived(3, "mydumper", "mydumper", "s", d, "binlog.000022", 355, "0-1-679")
		}, "app.t.00001.sql.gz"},
		{"mydumper with a damaged compressed file", levelIntegrity, func(fx *stageFixture) *archived {
			d := fx.mydumper("binlog.000022", 355, "0-1-679", true)
			whole := gz(fx.t, "INSERT INTO `t` VALUES (1),(2),(3);\n")
			whole[len(whole)-6] ^= 0xff // the CRC
			os.WriteFile(filepath.Join(d, "app.t.00001.sql.gz"), whole, 0o644)
			return fx.addArchived(3, "mydumper", "mydumper", "s", d, "binlog.000022", 355, "0-1-679")
		}, "app.t.00001.sql.gz"},
		{"the fetch fails", levelIntegrity, func(fx *stageFixture) *archived {
			a := fx.addArchived(1, "mysqldump", "mysqldump.sql.gz", "s", fx.singleDump(dumpText(stageFile, stagePos, stageGtid, true)), stageFile, stagePos, stageGtid)
			fx.archive.failGet = errors.New("repository unreachable")
			return a
		}, "repository unreachable"},
		{"the snapshot does not hold the artifact", levelIntegrity, func(fx *stageFixture) *archived {
			a := fx.addArchived(1, "mysqldump", "mysqldump.sql.gz", "s", fx.singleDump(dumpText(stageFile, stagePos, stageGtid, true)), stageFile, stagePos, stageGtid)
			os.Remove(filepath.Join(fx.archive.root("s"), a.dest))
			return a
		}, ""},
		{"the catalogue points at another snapshot (a newer backup's record)", levelIntegrity, func(fx *stageFixture) *archived {
			old := fx.addArchived(1, "mysqldump", "mysqldump.sql.gz", "snapOld", fx.singleDump(dumpText(stageFile, stagePos, stageGtid, true)), stageFile, stagePos, stageGtid)
			fx.addArchived(2, "mysqldump", "mysqldump.sql.gz", "snapNew", fx.singleDump(dumpText("binlog.000009", 7, "0-1-690", true)), "binlog.000009", 7, "0-1-690")
			old.cat.ArchiveRefs, old.cat.ResticSnapshotID = nil, ""
			old.cat.SetArchiveSnapshot("a1", "snapNew")
			return old
		}, "backup"},
		{"an encrypted artifact no password opens", levelIntegrity, func(fx *stageFixture) *archived {
			fx.enableEncryption("pw1")
			enc, em := fx.encryptedArtifact("mysqldump.sql.gz", func(st string) { os.WriteFile(st, gz(fx.t, dumpText(stageFile, stagePos, stageGtid, true)), 0o644) })
			a := fx.addEncrypted(1, "mysqldump", "s", enc, em, stageFile, stagePos, stageGtid)
			fx.enableEncryption("another")
			return a
		}, ""},
		{"the restore level, integrity fails first", levelRestore, func(fx *stageFixture) *archived {
			return fx.addArchived(1, "mysqldump", "mysqldump.sql.gz", "s", fx.singleDump(dumpText(stageFile, stagePos, stageGtid, false)), stageFile, stagePos, stageGtid)
		}, "did not finish"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fx := newStageFixture(t)
			restoreCalls := 0
			old := verifyRestoreFor
			verifyRestoreFor = func(*ServerMonitor, *backupmgr.BackupMetadata, string, string) ([]string, []string, error) {
				restoreCalls++
				return nil, nil, nil
			}
			t.Cleanup(func() { verifyRestoreFor = old })
			a := c.build(fx)
			earlier := &backupmgr.BackupVerification{Level: levelIntegrity, Status: backupmgr.BackupVerificationPassed, RunID: "local"}
			a.cat.Verification = earlier
			v := fx.runArchived(a, c.level)
			if v == nil || v.Status != backupmgr.BackupVerificationFailed || v.Error == "" || (c.want != "" && !strings.Contains(v.Error, c.want)) {
				t.Fatalf("result %+v, want a failure containing %q", v, c.want)
			}
			if restoreCalls != 0 {
				t.Fatalf("the restore level ran although the copy failed its integrity (%d)", restoreCalls)
			}
			if v.Archive == nil || v.Archive.BackupID != a.cat.Id || v.Archive.Snapshot == "" {
				t.Fatalf("a failure names what it checked: %+v", v.Archive)
			}
			if a.cat.Verification != earlier || earlier.Status != backupmgr.BackupVerificationPassed {
				t.Fatal("a failed archive verification changed the result of the file")
			}
			if w := stagedWorkDirs(t, fx.dir); len(w) != 0 {
				t.Fatalf("staging left: %v", w)
			}
			if r := a.cat.VerificationRuns; len(r) != 1 || r[0].Status != backupmgr.BackupVerificationFailed || r[0].Snapshot == "" {
				t.Fatalf("runs %+v", r)
			}
		})
	}
}

// ---- the restore level on the fetched copy

func TestVerifyArchivedBackup_RestoreLevelLoadsTheFetchedCopy(t *testing.T) {
	for _, tool := range []string{"mysqldump", "mydumper"} {
		t.Run(tool, func(t *testing.T) {
			fx := newStageFixture(t)
			fx.cluster.Conf.BackupVerificationHost = "verify:3306"
			var a *archived
			if tool == "mydumper" {
				a = fx.addArchived(3, "mydumper", "mydumper", "s3", fx.mydumper("binlog.000022", 355, "0-1-679", true), "binlog.000022", 355, "0-1-679")
			} else {
				a = fx.addArchived(1, "mysqldump", "mysqldump.sql.gz", "s1", fx.singleDump(dumpText(stageFile, stagePos, stageGtid, true)), stageFile, stagePos, stageGtid)
			}
			// a newer backup owns the path in the backup directory, with other content
			newer := fx.singleDump(dumpText("binlog.000009", 7, "0-1-690", true))
			if tool == "mysqldump" {
				stageTestCopyTree(t, newer, a.dest)
			}
			newerDigest := ""
			if tool == "mysqldump" {
				newerDigest = treeDigest(t, a.dest)
			}
			old := verifyRestoreFor
			var seen struct {
				calls      int
				dest, host string
				cred       string
				id         int64
				digest     string
				exists     bool
			}
			verifyRestoreFor = func(srv *ServerMonitor, m *backupmgr.BackupMetadata, host, credential string) ([]string, []string, error) {
				seen.calls++
				seen.dest, seen.host, seen.cred, seen.id = m.Dest, host, credential, m.Id
				if _, err := os.Stat(m.Dest); err == nil {
					seen.exists = true
					seen.digest = treeDigest(t, m.Dest)
				}
				return []string{"loaded into verify:3306 (fake)"}, []string{"app: the source has 1 view(s), the backup none"}, nil
			}
			t.Cleanup(func() { verifyRestoreFor = old })
			v := fx.runArchived(a, levelRestore)
			if v == nil || v.Status != backupmgr.BackupVerificationPassed || v.Level != levelRestore || v.Host != "verify:3306" {
				t.Fatalf("result %+v", v)
			}
			if seen.calls != 1 || seen.id != a.cat.Id || seen.host != "verify:3306" || !seen.exists {
				t.Fatalf("restore level: %+v", seen)
			}
			if seen.dest == a.dest || !strings.Contains(seen.dest, archiveStageWorkPrefix) {
				t.Fatalf("the restore level loaded %s: the staged copy was expected, not the path %s of the backup directory", seen.dest, a.dest)
			}
			if seen.digest != treeDigest(t, filepath.Join(fx.archive.root(a.cat.ArchiveSnapshot("a1")), a.dest)) {
				t.Fatal("what was loaded is not what the snapshot holds")
			}
			if newerDigest != "" && treeDigest(t, a.dest) != newerDigest {
				t.Fatal("the newer backup at the path was changed")
			}
			if len(v.Warnings) != 1 || len(v.Notes) < 1 {
				t.Fatalf("notes %v warnings %v", v.Notes, v.Warnings)
			}
			if w := stagedWorkDirs(t, fx.dir); len(w) != 0 {
				t.Fatalf("staging left: %v", w)
			}
		})
	}
}

func TestVerifyArchivedBackup_RestoreLevelFailureAndIntegrityLevelNeverLoads(t *testing.T) {
	fx := newStageFixture(t)
	a := fx.addArchived(1, "mysqldump", "mysqldump.sql.gz", "s1", fx.singleDump(dumpText(stageFile, stagePos, stageGtid, true)), stageFile, stagePos, stageGtid)
	old := verifyRestoreFor
	calls := 0
	verifyRestoreFor = func(*ServerMonitor, *backupmgr.BackupMetadata, string, string) ([]string, []string, error) {
		calls++
		return nil, nil, errors.New("the restored copy differs from the dump: app.t: 3 row(s) in the dump, 2 restored")
	}
	t.Cleanup(func() { verifyRestoreFor = old })
	if v := fx.runArchived(a, levelIntegrity); v.Status != backupmgr.BackupVerificationPassed || calls != 0 {
		t.Fatalf("the integrity level loads nothing: %+v, %d call(s)", v, calls)
	}
	a.cat.ArchiveVerification = nil
	v := fx.runArchived(a, levelRestore)
	if v.Status != backupmgr.BackupVerificationFailed || !strings.Contains(v.Error, "differs from the dump") || calls != 1 || v.Archive.Snapshot != "s1" {
		t.Fatalf("%+v %d", v, calls)
	}
}

// A staged copy changed while the verification ran is not a pass.
func TestVerifyArchivedBackup_ChangedWhileVerified(t *testing.T) {
	fx := newStageFixture(t)
	fx.cluster.Conf.BackupVerificationHost = "verify:3306"
	a := fx.addArchived(1, "mysqldump", "mysqldump.sql.gz", "s1", fx.singleDump(dumpText(stageFile, stagePos, stageGtid, true)), stageFile, stagePos, stageGtid)
	old := verifyRestoreFor
	verifyRestoreFor = func(_ *ServerMonitor, m *backupmgr.BackupMetadata, _, _ string) ([]string, []string, error) {
		return nil, nil, os.WriteFile(m.Dest, append(gz(t, dumpText(stageFile, stagePos, stageGtid, true)), 0), 0o644)
	}
	t.Cleanup(func() { verifyRestoreFor = old })
	v := fx.runArchived(a, levelRestore)
	if v.Status != backupmgr.BackupVerificationFailed || !strings.Contains(v.Error, "changed while it was verified") {
		t.Fatalf("%+v", v)
	}
}

// ---- staging shared with a reseed and with another verification

func TestVerifyArchivedBackup_BusyStagingIsSkippedNotFailed(t *testing.T) {
	fx := newStageFixture(t)
	a := fx.addArchived(1, "mysqldump", "mysqldump.sql.gz", "s1", fx.singleDump(dumpText(stageFile, stagePos, stageGtid, true)), stageFile, stagePos, stageGtid)
	held := fx.leftoverStage(time.Minute, stagePurposeReseed)
	v := fx.runArchived(a, levelIntegrity)
	if v == nil || v.Status != backupmgr.BackupVerificationSkipped || !strings.Contains(v.Error, "in use") || fx.archive.fetches != 0 {
		t.Fatalf("%+v, %d fetch(es)", v, fx.archive.fetches)
	}
	if _, err := os.Stat(held); err != nil {
		t.Fatal("the other flow's staged copy was removed")
	}
	if r := a.cat.VerificationRuns; len(r) != 1 || r[0].Status != backupmgr.BackupVerificationSkipped {
		t.Fatalf("runs %+v", r)
	}
	// a result the backup already has is kept by a later skipped run
	a.cat.ArchiveVerification = &backupmgr.BackupVerification{Level: levelIntegrity, Status: backupmgr.BackupVerificationPassed, RunID: "earlier", Archive: &backupmgr.VerifiedArchiveCopy{Snapshot: "s1"}}
	fx.runArchived(a, levelRestore)
	if a.cat.ArchiveVerification.RunID != "earlier" || a.cat.ArchiveVerification.Status != backupmgr.BackupVerificationPassed {
		t.Fatalf("a skipped run replaced a result: %+v", a.cat.ArchiveVerification)
	}
}

// While a verification holds its staged copy, a reseed request is refused (and says whose it is),
// and the stale-copy rule leaves it, whatever its age.
func TestVerifyArchivedBackup_HoldsItsStagingAgainstAReseed(t *testing.T) {
	fx := newStageFixture(t)
	a := fx.addArchived(1, "mysqldump", "mysqldump.sql.gz", "s1", fx.singleDump(dumpText(stageFile, stagePos, stageGtid, true)), stageFile, stagePos, stageGtid)
	old := verifyRestoreFor
	var reseedErr error
	var staleRemoved bool
	fx.cluster.Conf.BackupVerificationHost = "verify:3306"
	verifyRestoreFor = func(_ *ServerMonitor, _ *backupmgr.BackupMetadata, _, _ string) ([]string, []string, error) {
		// the verification is running its restore level: its work directory is registered, owned,
		// and in the way of another staging
		_, reseedErr = fx.primary.stageArchivedBackup(a.cat)
		for _, w := range stagedWorkDirs(t, fx.dir) {
			staleRemoved = fx.cluster.removeStaleStagedWork(fx.dir, filepath.Join(fx.dir, w), time.Now().Add(72*time.Hour)) || staleRemoved
		}
		return nil, nil, nil
	}
	t.Cleanup(func() { verifyRestoreFor = old })
	v := fx.runArchived(a, levelRestore)
	if v.Status != backupmgr.BackupVerificationPassed {
		t.Fatalf("%+v", v)
	}
	if !errors.Is(reseedErr, errArchiveStageBusy) || !strings.Contains(reseedErr.Error(), "backup 1, verification") {
		t.Fatalf("a reseed request during the verification: %v", reseedErr)
	}
	if staleRemoved {
		t.Fatal("a verification's work directory was removed as stale while it ran")
	}
}

// ---- results survive a restart of replication-manager as they are

func TestCloseInterruptedArchiveRuns(t *testing.T) {
	now := time.Now()
	m := &backupmgr.BackupMetadata{
		Id: 1, OriginalRemoved: true,
		Verification:        &backupmgr.BackupVerification{Level: levelIntegrity, Status: backupmgr.BackupVerificationPassed},
		ArchiveVerification: &backupmgr.BackupVerification{Level: levelRestore, Status: backupmgr.BackupVerificationRunning, Host: "verify:3306", Archive: &backupmgr.VerifiedArchiveCopy{Snapshot: "s1"}},
		VerificationRuns: []backupmgr.BackupVerificationRun{
			{Sequence: 1, RunID: "file", Status: backupmgr.BackupVerificationRunning}, // a run on the file: not this function's
			{Sequence: 2, RunID: "arch", Status: backupmgr.BackupVerificationRunning, Snapshot: "s1", Archive: "a1"},
			{Sequence: 3, RunID: "done", Status: backupmgr.BackupVerificationPassed, Snapshot: "s1", Archive: "a1"},
		},
	}
	if !closeInterruptedArchiveRuns(m, now) {
		t.Fatal("nothing closed")
	}
	if v := m.ArchiveVerification; v.Status != backupmgr.BackupVerificationFailed || !strings.Contains(v.Error, "interrupted") || !strings.Contains(v.Error, "verify:3306") || v.Archive.Snapshot != "s1" {
		t.Fatalf("%+v", v)
	}
	if m.Verification.Status != backupmgr.BackupVerificationPassed {
		t.Fatal("the result of the file was changed")
	}
	if r := m.VerificationRuns; r[0].Status != backupmgr.BackupVerificationRunning || r[1].Status != backupmgr.BackupVerificationFailed || r[2].Status != backupmgr.BackupVerificationPassed {
		t.Fatalf("runs %+v", r)
	}
	if closeInterruptedArchiveRuns(m, now) {
		t.Fatal("closed twice")
	}
}

// An archive verification is not the test restore of a registered file the setting asks for.
func TestArchiveVerificationDoesNotSatisfyRegisteredProven(t *testing.T) {
	fx := newStageFixture(t)
	fx.cluster.Conf.BackupVerificationRegisteredProven = true
	m := &backupmgr.BackupMetadata{Id: 9, Discovered: true, BackupMethod: backupmgr.BackupMethodLogical, BackupTool: "mysqldump", Source: fx.primary.URL, Completed: true,
		ArchiveVerification: &backupmgr.BackupVerification{Level: levelRestore, Status: backupmgr.BackupVerificationPassed, Archive: &backupmgr.VerifiedArchiveCopy{Snapshot: "s1"},
			Artifact: &backupmgr.ArtifactFingerprint{Files: 1, Size: 1}}}
	if err := fx.cluster.registeredReseedRefusal(m); !errors.Is(err, ErrBackupNotProven) {
		t.Fatalf("got %v", err)
	}
}

// ---- mydumper: classification, reading, and the loader

func TestClassifyMydumperFile(t *testing.T) {
	cases := []struct {
		name   string
		schema string
		phase  int
		ok     bool
	}{
		{"app-schema-create.sql", "app", mydumperPhaseSchemaCreate, true},
		{"app-schema-create.sql.zst", "app", mydumperPhaseSchemaCreate, true},
		{"app.t-schema.sql", "app", mydumperPhaseTable, true},
		{"app.t-schema.sql.gz", "app", mydumperPhaseTable, true},
		{"app.s-schema-sequence.sql", "app", mydumperPhaseTable, true},
		{"app.t.00000.sql", "app", mydumperPhaseData, true},
		{"app.t.00001.sql.zst", "app", mydumperPhaseData, true},
		{"app.t.00000.00003.sql.gz", "app", mydumperPhaseData, true},
		{"app.v-schema-view.sql", "app", mydumperPhaseView, true},
		{"app.t.00000.dat", "app", mydumperPhaseData, true},
		{"app.t.00000.dat.zst", "app", mydumperPhaseData, true},
		{"app.t.00000.csv.gz", "app", mydumperPhaseData, true},
		{"app.t-schema-triggers.sql.gz", "app", mydumperPhaseTrigger, true},
		{"app-schema-post.sql", "app", mydumperPhasePost, true},
		{"mysql.user-schema.sql.skip", "", 0, false},
		{"metadata", "", 0, false},
		{"metadata.partial", "", 0, false},
	}
	for _, c := range cases {
		f, ok := classifyMydumperFile(c.name)
		if ok != c.ok || (ok && (f.schema != c.schema || f.phase != c.phase)) {
			t.Errorf("%s: %+v %v, want %s phase %d ok %v", c.name, f, ok, c.schema, c.phase, c.ok)
		}
	}
}

func writeZstd(t *testing.T, path, content string) {
	t.Helper()
	var b bytes.Buffer
	w, err := zstd.NewWriter(&b)
	if err != nil {
		t.Fatal(err)
	}
	w.Write([]byte(content))
	w.Close()
	if err := os.WriteFile(path, b.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

// the folder mydumper writes: plain, gzip and zstd files, a view, a trigger, routines, and a
// system schema the load leaves out
func realisticMydumperFolder(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "mydumper")
	os.MkdirAll(dir, 0o755)
	w := func(name, content string) { os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644) }
	w("metadata", "# Started dump at: 2026-10-15 14:13:30\n[source]\nexecuted_gtid_set = \"0-1-679\"\nSOURCE_LOG_FILE = \"binlog.000022\"\nSOURCE_LOG_POS = 355\n# Finished dump at: 2026-10-15 14:13:37\n")
	w("app-schema-create.sql", "/*!40101 SET NAMES binary*/;\nCREATE DATABASE /*!32312 IF NOT EXISTS*/ `app` /*!40100 DEFAULT CHARACTER SET utf8mb4 */;\n")
	w("app.t-schema.sql", "/*!40101 SET NAMES binary*/;\nCREATE TABLE `t` (\n  `id` int(11) NOT NULL\n) ENGINE=InnoDB;\n")
	os.WriteFile(filepath.Join(dir, "app.t.00000.sql.gz"), gz(t, "/*!40101 SET NAMES binary*/;\nINSERT INTO `t` VALUES\n(1),\n(2);\n"), 0o644)
	writeZstd(t, filepath.Join(dir, "app.t.00001.sql.zst"), "/*!40101 SET NAMES binary*/;\nINSERT INTO `t` VALUES\n(3);\n")
	w("app.v-schema-view.sql", "CREATE ALGORITHM=UNDEFINED VIEW `v` AS select `t`.`id` AS `id` from `t`;\n")
	// bodies as mydumper 0.17.1 writes them (doc/implementation/cluster/MYDUMPER_SPLITDUMP_LOAD_TEST_REPORT.md):
	// no DELIMITER, the statements inside a body end in "; ", only the last line of the object ends in ";"
	w("app.t-schema-triggers.sql", "/*!40101 SET NAMES binary*/;\n/*!40014 SET FOREIGN_KEY_CHECKS=0*/;\n/*!50003 SET SESSION SQL_MODE=\"\" */;\nCREATE DEFINER=`root`@`%` TRIGGER `trg` AFTER INSERT ON `t` FOR EACH ROW BEGIN\n  INSERT INTO audit(x) VALUES (NEW.id); \n  SET @x = 1; \nEND;\n")
	w("app-schema-post.sql", "/*!40101 SET NAMES binary*/;\nCREATE DEFINER=`root`@`%` PROCEDURE `p`()\nBEGIN\n  SELECT 1; \n  SELECT 2; \nEND;\nCREATE DEFINER=`root`@`%` EVENT `e` ON SCHEDULE EVERY 1 DAY DO BEGIN\n  SELECT 3; \nEND;\n")
	w("mysql-schema-create.sql", "CREATE DATABASE /*!32312 IF NOT EXISTS*/ `mysql`;\n")
	w("mysql.user-schema.sql", "CREATE TABLE `user` (`Host` char(255));\n")
	w("mysql.user.00000.sql", "INSERT INTO `user` VALUES ('x');\n")
	return dir
}

func recordingConn(t *testing.T) (*sqlx.DB, *sqlx.Conn, *[]string) {
	t.Helper()
	var stmts []string
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherFunc(func(expected, actual string) error {
		stmts = append(stmts, actual)
		return nil
	})))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	mock.MatchExpectationsInOrder(false)
	for i := 0; i < 80; i++ {
		mock.ExpectExec("any").WillReturnResult(sqlmock.NewResult(0, 0))
	}
	for i := 0; i < 20; i++ {
		mock.ExpectBegin()
		mock.ExpectCommit()
	}
	sdb := sqlx.NewDb(db, "sqlmock")
	conn, err := sdb.Connx(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return sdb, conn, &stmts
}

// dedup drops a statement the matcher saw twice in a row (sqlmock matches an exec once to find
// its expectation and once to fulfil it).
func dedup(stmts []string) []string {
	var out []string
	for i, s := range stmts {
		if i == 0 || s != stmts[i-1] {
			out = append(out, s)
		}
	}
	return out
}

func indexOf(stmts []string, prefix string) int {
	for i, s := range stmts {
		if strings.HasPrefix(strings.TrimSpace(s), prefix) {
			return i
		}
	}
	return -1
}

func TestLoadMydumperForVerification(t *testing.T) {
	_, server := newStagingTestServer(t)
	sdb, conn, stmts := recordingConn(t)
	l := &backupVerificationLoad{server: server, ctx: context.Background(), conn: conn, db: sdb,
		ver: &version.Version{Flavor: "MariaDB", Major: 10, Minor: 11}, inv: newDumpInventory(), dropped: map[string]bool{},
		skipSchemas: backupVerificationSkippedSchemas}
	dir := realisticMydumperFolder(t)
	if err := server.loadMydumperForVerification(l, dir); err != nil {
		t.Fatal(err)
	}
	*stmts = dedup(*stmts)
	// the order myloader documents: schema, table, data (chunk order), then triggers, routines and events, then views
	order := []string{"DROP DATABASE IF EXISTS `app`", "CREATE DATABASE", "CREATE TABLE `t`", "INSERT INTO `t`", "CREATE DEFINER=`root`@`%` TRIGGER", "CREATE DEFINER=`root`@`%` PROCEDURE", "CREATE DEFINER=`root`@`%` EVENT", "CREATE ALGORITHM"}
	last := -1
	for _, p := range order {
		i := indexOf(*stmts, p)
		if i < 0 || i < last {
			t.Fatalf("%q at %d after %d, statements:\n%s", p, i, last, strings.Join(*stmts, "\n"))
		}
		last = i
	}
	// the data of both chunks (gzip and zstd) was sent, each in the schema of its file
	rows := int64(0)
	for _, s := range *stmts {
		if strings.HasPrefix(s, "INSERT INTO `t`") {
			rows += countInsertRows(s)
		}
	}
	if rows != 3 || l.inv.rows["app"]["t"] != 3 {
		t.Fatalf("rows sent %d, counted %d", rows, l.inv.rows["app"]["t"])
	}
	if indexOf(*stmts, "USE `app`") < 0 {
		t.Fatalf("no USE `app`:\n%s", strings.Join(*stmts, "\n"))
	}
	for _, s := range *stmts {
		if strings.Contains(s, "`mysql`") || strings.Contains(s, "`user`") {
			t.Fatalf("a system schema was loaded: %s", s)
		}
	}
	if len(l.inv.objects["app"]["view"]) != 1 || len(l.inv.objects["app"]["trigger"]) != 1 || len(l.inv.objects["app"]["procedure"]) != 1 || len(l.inv.objects["app"]["event"]) != 1 || !l.inv.objects["app"]["table"]["t"] {
		t.Fatalf("inventory: %v", l.inv.objects["app"])
	}
	// a trigger, a procedure and an event body each reach the server as ONE statement, inner "; " included
	for _, want := range []string{"INSERT INTO audit(x) VALUES (NEW.id); \n  SET @x = 1; \nEND", "SELECT 1; \n  SELECT 2; \nEND", "SELECT 3; \nEND"} {
		found := false
		for _, s := range *stmts {
			if strings.Contains(s, want) {
				found = true
			}
		}
		if !found {
			t.Fatalf("no statement holds the whole body %q:\n%s", want, strings.Join(*stmts, "\n---\n"))
		}
	}
	for _, s := range *stmts {
		if strings.TrimSpace(s) == "END" || strings.HasPrefix(s, "INSERT INTO audit") {
			t.Fatalf("a body was cut at an inner statement: %q", s)
		}
	}
	joined := strings.Join(l.notes, " | ")
	if len(l.notes) != 2 || !strings.Contains(joined, "not by myloader") || !strings.Contains(joined, "no --checksum") || !strings.Contains(joined, "system schema(s)") || !strings.Contains(joined, "mysql") {
		t.Fatalf("notes %v", l.notes)
	}
}

func TestLoadMydumperForVerification_Refusals(t *testing.T) {
	_, server := newStagingTestServer(t)
	mk := func() *backupVerificationLoad {
		sdb, conn, _ := recordingConn(t)
		return &backupVerificationLoad{server: server, ctx: context.Background(), conn: conn, db: sdb,
			ver: &version.Version{Flavor: "MariaDB", Major: 10, Minor: 11}, inv: newDumpInventory(), dropped: map[string]bool{}}
	}
	empty := filepath.Join(t.TempDir(), "m")
	os.MkdirAll(empty, 0o755)
	os.WriteFile(filepath.Join(empty, "metadata"), []byte("x"), 0o644)
	if err := server.loadMydumperForVerification(mk(), empty); err == nil || !strings.Contains(err.Error(), "no dump file") {
		t.Fatalf("an empty folder: %v", err)
	}
	if err := server.loadMydumperForVerification(mk(), filepath.Join(t.TempDir(), "absent")); err == nil {
		t.Fatal("a missing folder")
	}
	broken := realisticMydumperFolder(t)
	os.WriteFile(filepath.Join(broken, "app.t.00000.sql.gz"), []byte("not gzip but named so"), 0o644)
	if err := server.loadMydumperForVerification(mk(), broken); err == nil || !strings.Contains(err.Error(), "app.t.00000.sql.gz") {
		t.Fatalf("a damaged file: %v", err)
	}
}

func TestVerifyMydumperIntegrity_NotesWhatItDoesNotCheck(t *testing.T) {
	fx := newStageFixture(t)
	dir := realisticMydumperFolder(t)
	m := &backupmgr.BackupMetadata{Id: 1, BackupTool: "mydumper", Dest: dir, BinLogFileName: "binlog.000022", BinLogFilePos: 355, BinLogGtid: "0-1-679"}
	notes, err := fx.primary.verifyMydumperIntegrity(m)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(notes, " | ")
	if !strings.Contains(joined, "read to their end") || !strings.Contains(joined, "plain file(s) carry no checksum") {
		t.Fatalf("notes: %s", joined)
	}
	if strings.Contains(strings.ToLower(joined), "restor") && !strings.Contains(joined, "not") {
		t.Fatalf("the notes claim a restore: %s", joined)
	}
	// a GTID that differs from the record is a failure, as the reseed would refuse it
	m.BinLogGtid = "0-1-680"
	if _, err := fx.primary.verifyMydumperIntegrity(m); err == nil || !strings.Contains(err.Error(), "GTID") {
		t.Fatalf("another GTID: %v", err)
	}
}

// A mydumper statement ends at a line that ends with the delimiter and nothing after it; the
// splitdump scanner, used for mysqldump and splitdump files, still ends at a trimmed line, as before.
func TestForEachDumpStatement_MydumperBoundary(t *testing.T) {
	body := "CREATE TRIGGER `trg` AFTER INSERT ON `t` FOR EACH ROW BEGIN\n  INSERT INTO a VALUES (1); \n  INSERT INTO a VALUES (2); \nEND;\n"
	collect := func(scan func(io.Reader, func(string) error) error, src string) []string {
		var got []string
		if err := scan(strings.NewReader(src), func(s string) error { got = append(got, s); return nil }); err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := collect(forEachMydumperStatement, body); len(got) != 1 || !strings.HasSuffix(got[0], "END") || !strings.Contains(got[0], "VALUES (1); \n  INSERT") {
		t.Fatalf("mydumper boundary: %q", got)
	}
	if got := collect(forEachSplitdumpStatement, body); len(got) != 3 {
		t.Fatalf("the splitdump scanner is unchanged (it cuts a mydumper body, which is why the mydumper one exists): %q", got)
	}
	// a data statement: one row per line, the final ";" on the last row
	insert := "INSERT INTO `t` VALUES\n(1,\"a;\"),\n(2,\"b),(c\");\nINSERT INTO `t` VALUES\n(3,'x');\n"
	if got := collect(forEachMydumperStatement, insert); len(got) != 2 || countInsertRows(got[0]) != 2 {
		t.Fatalf("insert statements: %q", got)
	}
	// an older mydumper writes DELIMITER fences, which are still honoured
	fenced := "DELIMITER ;;\nCREATE TRIGGER `t2` BEFORE INSERT ON `t` FOR EACH ROW BEGIN\n  SET @a = 1;\nEND ;;\nDELIMITER ;\nSELECT 1;\n"
	if got := collect(forEachMydumperStatement, fenced); len(got) != 2 || !strings.Contains(got[0], "SET @a = 1;") || got[1] != "SELECT 1" {
		t.Fatalf("fenced: %q", got)
	}
	// CRLF
	if got := collect(forEachMydumperStatement, "SELECT 1;\r\nSELECT 2;\r\n"); len(got) != 2 {
		t.Fatalf("crlf: %q", got)
	}
}

// A folder taken with mydumper's LOAD DATA format has no SQL rows: the integrity level reads its
// files and says so, the restore level refuses rather than report a restore that loaded no row.
func TestMydumperLoadDataFolder(t *testing.T) {
	fx := newStageFixture(t)
	dir := realisticMydumperFolder(t)
	os.WriteFile(filepath.Join(dir, "app.t.00000.dat"), []byte("1\n2\n"), 0o644)
	m := &backupmgr.BackupMetadata{Id: 1, BackupTool: "mydumper", Dest: dir, BinLogFileName: "binlog.000022", BinLogFilePos: 355, BinLogGtid: "0-1-679"}
	notes, err := fx.primary.verifyMydumperIntegrity(m)
	if err != nil || !strings.Contains(strings.Join(notes, " | "), "LOAD DATA file(s)") {
		t.Fatalf("integrity: %v %v", notes, err)
	}
	sdb, conn, stmts := recordingConn(t)
	l := &backupVerificationLoad{server: fx.primary, ctx: context.Background(), conn: conn, db: sdb,
		ver: &version.Version{Flavor: "MariaDB", Major: 10, Minor: 11}, inv: newDumpInventory(), dropped: map[string]bool{}}
	if err := fx.primary.loadMydumperForVerification(l, dir); err == nil || !strings.Contains(err.Error(), "LOAD DATA") {
		t.Fatalf("restore: %v", err)
	}
	if len(*stmts) != 0 {
		t.Fatalf("something was loaded before the refusal: %v", *stmts)
	}
}

// A schema without its -schema-create file is a folder the product's myloader restore does not
// support: the restore level fails it before it loads anything (a clean pass would claim a restore the
// product can not make), the integrity level says so in its notes. A system schema without one is not
// a case (it is not loaded).
func TestMydumperFolderWithoutSchemaCreateFile(t *testing.T) {
	fx := newStageFixture(t)
	dir := realisticMydumperFolder(t)
	os.Remove(filepath.Join(dir, "app-schema-create.sql"))
	sdb, conn, stmts := recordingConn(t)
	l := &backupVerificationLoad{server: fx.primary, ctx: context.Background(), conn: conn, db: sdb,
		ver: &version.Version{Flavor: "MariaDB", Major: 10, Minor: 11}, inv: newDumpInventory(), dropped: map[string]bool{}, skipSchemas: backupVerificationSkippedSchemas}
	err := fx.primary.loadMydumperForVerification(l, dir)
	if err == nil || !strings.Contains(err.Error(), "no -schema-create file for schema(s) app") || !strings.Contains(err.Error(), "myloader") {
		t.Fatalf("restore level: %v", err)
	}
	if len(*stmts) != 0 {
		t.Fatalf("something was loaded before the refusal: %v", *stmts)
	}
	m := &backupmgr.BackupMetadata{Id: 1, BackupTool: "mydumper", Dest: dir, BinLogFileName: "binlog.000022", BinLogFilePos: 355, BinLogGtid: "0-1-679"}
	notes, err := fx.primary.verifyMydumperIntegrity(m)
	if err != nil || !strings.Contains(strings.Join(notes, " | "), "no -schema-create file for schema(s) app") {
		t.Fatalf("integrity level: %v %v", notes, err)
	}
	// the complete folder (the fixture's mysql schema has its own file, and is not loaded anyway)
	full := realisticMydumperFolder(t)
	os.Remove(filepath.Join(full, "mysql-schema-create.sql"))
	if missing := schemasWithoutCreateFile(mustDumpFiles(t, full), backupVerificationSkippedSchemas); len(missing) != 0 {
		t.Fatalf("a system schema without a create file was reported: %v", missing)
	}
}

func mustDumpFiles(t *testing.T, dir string) []mydumperDumpFile {
	t.Helper()
	files, err := mydumperDumpFiles(dir)
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// A mydumper folder without a table file, or whose position is not the record's, fails the integrity
// level: it is not a mydumper backup of that record, whatever its other files hold.
func TestVerifyMydumperIntegrity_Refusals(t *testing.T) {
	fx := newStageFixture(t)
	m := func(dir string) *backupmgr.BackupMetadata {
		return &backupmgr.BackupMetadata{Id: 1, BackupTool: "mydumper", Dest: dir, BinLogFileName: "binlog.000022", BinLogFilePos: 355, BinLogGtid: "0-1-679"}
	}
	dir := realisticMydumperFolder(t)
	os.Remove(filepath.Join(dir, "app.t-schema.sql"))
	os.Remove(filepath.Join(dir, "mysql.user-schema.sql"))
	if _, err := fx.primary.verifyMydumperIntegrity(m(dir)); err == nil {
		t.Fatal("a folder without a table file passed integrity")
	}
	dir = realisticMydumperFolder(t)
	os.WriteFile(filepath.Join(dir, "metadata"), []byte("# Started dump at: x\n[source]\nexecuted_gtid_set = \"0-1-679\"\nSOURCE_LOG_FILE = \"binlog.000022\"\nSOURCE_LOG_POS = 355\n"), 0o644) // no "Finished dump at"
	if _, err := fx.primary.verifyMydumperIntegrity(m(dir)); err == nil {
		t.Fatal("an unfinished dump passed integrity")
	}
}

// ---- the request/job side of a historical backup in PITR

func TestReseedFromArchivedBackup_PITRIsRefusedBeforeAnyFetch(t *testing.T) {
	fx := newStageFixture(t)
	a := fx.addArchived(1, "mysqldump", "mysqldump.sql.gz", "s1", fx.singleDump(dumpText(stageFile, stagePos, stageGtid, true)), stageFile, stagePos, stageGtid)
	fx.replica.PointInTimeMeta.IsInPITR = true
	err := fx.cluster.reseedFromArchivedBackup(fx.replica, a.cat)
	if err == nil || !strings.Contains(err.Error(), "point-in-time recovery") {
		t.Fatalf("got %v", err)
	}
	if fx.archive.lists != 0 || fx.archive.fetches != 0 || len(stagedWorkDirs(t, fx.dir)) != 0 {
		t.Fatalf("something was fetched: %d list(s), %d fetch(es)", fx.archive.lists, fx.archive.fetches)
	}
	if fx.replica.IsReseeding != "" {
		t.Fatalf("the replica was put in a reseeding state: %q", fx.replica.IsReseeding)
	}
}

// ---- the entry point the API, the GUI and the CLI share

// VerifyBackupByIDRun takes an archive-only backup, whatever backup-verification says (off here),
// runs it from its snapshot in the background, and answers with a run that ends in the backup's
// history, naming the snapshot. A backup on disk is verified from its file, as before.
func TestVerifyBackupByIDRun_ArchivedBackup(t *testing.T) {
	fx := newStageFixture(t)
	fx.cluster.Conf.BackupVerification = false // the automatic switch is not a gate of a manual verification
	a := fx.addArchived(7, "mydumper", "mydumper", "s7", fx.mydumper("binlog.000022", 355, "0-1-679", true), "binlog.000022", 355, "0-1-679")
	// a mydumper backup on disk stays unverifiable by file
	local := &backupmgr.BackupMetadata{Id: 8, BackupMethod: backupmgr.BackupMethodLogical, BackupTool: "mydumper", Source: fx.primary.URL, Dest: filepath.Join(fx.dir, "other"), Completed: true}
	fx.cluster.BackupMetaMap.Set(8, local)
	if _, err := fx.cluster.VerifyBackupByIDRun(8, levelIntegrity); !errors.Is(err, ErrBackupNotVerifiable) {
		t.Fatalf("mydumper on disk: %v", err)
	}
	if _, err := fx.cluster.VerifyBackupByIDRun(7, "deep"); !errors.Is(err, ErrBackupVerificationLevel) {
		t.Fatalf("level: %v", err)
	}
	done := make(chan struct{})
	started, err := fx.cluster.verifyBackupByIDRunThen(7, levelIntegrity, func() { close(done) })
	if err != nil {
		t.Fatal(err)
	}
	if started.ID != 7 || started.RunID == "" || started.Sequence != 1 {
		t.Fatalf("started %+v", started)
	}
	// the run is recorded running, naming the snapshot, before the API answers
	fx.primary.backupMetaMutex.Lock()
	r := a.cat.VerificationRuns[0]
	fx.primary.backupMetaMutex.Unlock()
	if r.Archive != "a1" || r.Snapshot != "s7" {
		t.Fatalf("run %+v", r)
	}
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("the verification did not end")
	}
	v := fx.primary.GetBackupVerification(a.cat)
	if v != nil {
		t.Fatalf("the result of the file was set by an archive verification: %+v", v)
	}
	av := a.cat.ArchiveVerification
	if av == nil || av.Status != backupmgr.BackupVerificationPassed || av.RunID != started.RunID || av.Archive.Snapshot != "s7" || av.Archive.BackupID != 7 {
		t.Fatalf("archive verification: %+v", av)
	}
	if a.cat.VerificationRuns[0].Status != backupmgr.BackupVerificationPassed {
		t.Fatalf("runs %+v", a.cat.VerificationRuns)
	}
	if _, ok := fx.cluster.backupVerifying.Load(int64(7)); ok {
		t.Fatal("the backup is still reserved")
	}
}

// A server that entered point-in-time recovery after the request: the prepare refuses a staged
// backup before it stops or removes the replication link, and leaves the server's reseeding state
// as it found it.
func TestPrepareStagedReseed_PITRRefusedBeforeTheLink(t *testing.T) {
	fx := newStageFixture(t)
	a := fx.addArchived(1, "mysqldump", "mysqldump.sql.gz", "s1", fx.singleDump(dumpText(stageFile, stagePos, stageGtid, true)), stageFile, stagePos, stageGtid)
	staged, err := fx.primary.stageArchivedBackup(a.cat)
	if err != nil {
		t.Fatal(err)
	}
	defer staged.cleanup(fx.dir)
	fx.replica.PointInTimeMeta.IsInPITR = true
	plan, err := fx.replica.JobReseedLogicalBackupFromPathPrepare(nil, "mysqldump", staged.Path, JobReseedLogicalOptions{Staged: staged})
	if err == nil || plan != nil || !strings.Contains(err.Error(), "point-in-time recovery") {
		t.Fatalf("plan %v, err %v", plan, err)
	}
	if fx.replica.IsReseeding != "" {
		t.Fatalf("the reseeding state was left: %q", fx.replica.IsReseeding)
	}
}

// ---- review findings (2026-12-22)

// sameSizeVariant returns a gzip single-file dump at the fixture position whose bytes differ from
// base's and whose size is the same: two snapshots of one backup that the association checks (id,
// source, position, size) can not tell apart.
func (fx *stageFixture) sameSizeVariant(base string) string {
	fx.t.Helper()
	sizeOf := func(p string) int64 {
		st, err := os.Stat(p)
		if err != nil {
			fx.t.Fatal(err)
		}
		return st.Size()
	}
	for _, c := range "uvwxyzabcdefghijklmnopqrs" {
		p := fx.singleDump(strings.Replace(dumpText(stageFile, stagePos, stageGtid, true), "CREATE TABLE t ", "CREATE TABLE "+string(c)+" ", 1))
		if sizeOf(p) == sizeOf(base) {
			return p
		}
	}
	fx.t.Fatal("no variant of the same size")
	return ""
}

// A run accepted for snapshot A, queued for a backup slot, while the catalogue's reference of the
// backup moves to snapshot B: the run must not verify B under A's name. Deterministic: the slot is
// held by the test until the reference has changed.
func TestVerifyBackupByIDRun_QueuedRunIsPinnedToItsAcceptedSnapshot(t *testing.T) {
	fx := newStageFixture(t)
	scratchA := fx.singleDump(dumpText(stageFile, stagePos, stageGtid, true))
	a := fx.addArchived(7, "mysqldump", "mysqldump.sql.gz", "sA", scratchA, stageFile, stagePos, stageGtid)
	scratchB := fx.sameSizeVariant(scratchA)
	fx.archive.putTree("sB", a.dest, scratchB)
	raw, _ := json.Marshal(a.rec)
	fx.archive.put("sB", filepath.Join(fx.dir, "mysqldump.meta.json"), raw)

	fx.cluster.ServerGlobals = &ServerGlobals{BackupSemaphore: make(chan struct{}, 1)}
	fx.cluster.ServerGlobals.BackupSemaphore <- struct{}{} // the slot is taken: the run queues
	done := make(chan struct{})
	started, err := fx.cluster.verifyBackupByIDRunThen(7, levelIntegrity, func() { close(done) })
	if err != nil {
		t.Fatal(err)
	}
	fx.primary.backupMetaMutex.Lock()
	if r := a.cat.VerificationRuns[0]; r.Snapshot != "sA" || r.Archive != "a1" {
		fx.primary.backupMetaMutex.Unlock()
		t.Fatalf("accepted for %+v", r)
	}
	a.cat.SetArchiveSnapshot("a1", "sB") // the reference moves while the run is queued
	fx.primary.backupMetaMutex.Unlock()
	<-fx.cluster.ServerGlobals.BackupSemaphore // the slot is free
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the run did not end")
	}
	fx.primary.backupMetaMutex.Lock()
	defer fx.primary.backupMetaMutex.Unlock()
	run := a.cat.VerificationRuns[0]
	av := a.cat.ArchiveVerification
	if run.RunID != started.RunID || run.Snapshot != "sA" {
		t.Fatalf("run %+v", run)
	}
	if av != nil && av.Archive != nil && av.Archive.Snapshot != run.Snapshot {
		t.Fatalf("the run says snapshot %s, its result says it read %s: %+v", run.Snapshot, av.Archive.Snapshot, av.Archive)
	}
	if run.Status == backupmgr.BackupVerificationPassed && av != nil && av.Archive.Snapshot == "sB" {
		t.Fatalf("snapshot B was verified for a run accepted for A")
	}
	if run.Status != backupmgr.BackupVerificationSkipped || !strings.Contains(av.Error, "changed") {
		t.Fatalf("a changed reference must end the run as skipped, not run: %+v / %+v", run, av)
	}
	if fx.archive.fetches != 0 {
		t.Fatalf("%d fetch(es) for a run that must not read anything", fx.archive.fetches)
	}
}

// The pin holds at the staging itself (the window between the run's own re-check and the fetch):
// another snapshot or another attached archive fetches nothing; the pinned pair fetches as usual.
func TestStageArchivedBackup_PinnedPairIsEnforced(t *testing.T) {
	fx := newStageFixture(t)
	a := fx.addArchived(7, "mysqldump", "mysqldump.sql.gz", "sA", fx.singleDump(dumpText(stageFile, stagePos, stageGtid, true)), stageFile, stagePos, stageGtid)
	use := func(archive, snap string) archiveStageUse {
		return archiveStageUse{Purpose: stagePurposeVerification, RunID: "r", SkipFormatCheck: true, Archive: archive, Snapshot: snap}
	}
	for name, u := range map[string]archiveStageUse{"another snapshot": use("a1", "sB"), "another archive": use("a2", "sA")} {
		if _, err := fx.primary.stageArchivedBackupFor(a.cat, u); !errors.Is(err, errArchiveRefChanged) {
			t.Fatalf("%s: %v", name, err)
		}
		if fx.archive.fetches != 0 || len(stagedWorkDirs(t, fx.dir)) != 0 {
			t.Fatalf("%s: something was fetched or left", name)
		}
	}
	staged, err := fx.primary.stageArchivedBackupFor(a.cat, use("a1", "sA"))
	if err != nil {
		t.Fatalf("the pinned pair: %v", err)
	}
	staged.cleanup(filepath.Clean(fx.primary.GetMyBackupDirectory()))
}

// The result of an archive verification is information, not a reseed gate. A reseed by ID of an
// archive-only backup reads the copy itself (the staging and its checks); the file's own
// verification still governs a registered backup (backup-verification-registered-proven), and an
// archive verification neither lifts nor adds to that. Absent, passed (integrity or restore),
// restore-level failed after an integrity pass, integrity failed: the request is treated the same.
func TestReseedFromBackupID_ArchiveVerificationIsNotAGate(t *testing.T) {
	now := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	av := func(level, status string) *backupmgr.BackupVerification {
		return &backupmgr.BackupVerification{Level: level, Status: status, EndTime: now, Error: "1064 in the test restore",
			Archive: &backupmgr.VerifiedArchiveCopy{Archive: "a1", Snapshot: "s", BackupID: 1, Tool: "mysqldump"}}
	}
	integrity, restore := config.ConstBackupVerificationLevelIntegrity, config.ConstBackupVerificationLevelRestore
	results := map[string]*backupmgr.BackupVerification{
		"absent":                                 nil,
		"integrity passed":                       av(integrity, backupmgr.BackupVerificationPassed),
		"restore passed":                         av(restore, backupmgr.BackupVerificationPassed),
		"integrity passed, restore level failed": av(restore, backupmgr.BackupVerificationFailed),
		"integrity failed":                       av(integrity, backupmgr.BackupVerificationFailed),
	}
	for name, result := range results {
		for _, registered := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s registered=%t", name, registered), func(t *testing.T) {
				fx := newStageFixture(t)
				file := "mysqldump.sql.gz"
				if registered {
					file = "copy.sql.gz"
				}
				a := fx.addArchived(1, "mysqldump", file, "s", fx.singleDump(dumpText(stageFile, stagePos, stageGtid, true)), stageFile, stagePos, stageGtid)
				a.cat.Discovered = registered
				if registered {
					a.cat.Registration = &backupmgr.BackupRegistration{RegisteredAt: now.Add(-time.Hour)}
				}
				a.cat.ArchiveVerification = result
				fx.cluster.Conf.BackupVerification, fx.cluster.Conf.BackupVerificationRegisteredProven = false, true
				fx.replica.SetInReseedBackup("reseedmysqldump") // the prepare refuses after the staging: no replica is touched
				err := fx.cluster.ReseedFromBackupID(fx.replica, 1)
				if registered {
					// the registered-backup rule is the file's: never verified as a file, not proven, whatever the archive says
					if !errors.Is(err, ErrBackupNotProven) || fx.archive.fetches != 0 {
						t.Fatalf("registered: got %v (fetches %d), want ErrBackupNotProven before any fetch", err, fx.archive.fetches)
					}
				} else if err == nil || !strings.Contains(err.Error(), "reseeding") || fx.archive.fetches != 1 {
					t.Fatalf("own backup: got %v (fetches %d), want the staging done and the prepare refusing", err, fx.archive.fetches)
				}
				if a.cat.ArchiveVerification != result {
					t.Fatalf("the archive verification the record held was replaced")
				}
				if a.cat.Verification != nil {
					t.Fatalf("the file's verification was set: %+v", a.cat.Verification)
				}
			})
		}
	}
}

// stagedDigestOf stages the archived backup once, as a verification does, and returns the copy's
// recorded view of it (archive, snapshot, artifact, files, size and content digest).
func stagedDigestOf(t *testing.T, fx *stageFixture, cat *backupmgr.BackupMetadata) *backupmgr.VerifiedArchiveCopy {
	t.Helper()
	st, err := fx.primary.stageArchivedBackup(cat)
	if err != nil {
		t.Fatal(err)
	}
	defer st.cleanup(filepath.Clean(fx.primary.GetMyBackupDirectory()))
	digest, files, size, err := stagedContentDigest(st.Work, st.Wanted)
	if err != nil {
		t.Fatal(err)
	}
	return &backupmgr.VerifiedArchiveCopy{Archive: fx.cluster.Conf.AttachedArchive(), Snapshot: st.Snapshot, BackupID: cat.Id, Tool: cat.BackupTool,
		Artifact: filepath.Clean(cat.Dest), Files: files, Size: size, SHA256: digest}
}

// What a recorded archive verification says about the copy staged for a restore: only what the
// digests establish. A missing, failed, other-snapshot or digest-less result is reported, never a
// match; only a passed result of this snapshot whose files, size and digest agree is identical, and
// the same files with another digest differ.
func TestAssociateStagedCopy(t *testing.T) {
	fx := newStageFixture(t)
	a := fx.addArchived(1, "mysqldump", "mysqldump.sql.gz", "s", fx.singleDump(dumpText(stageFile, stagePos, stageGtid, true)), stageFile, stagePos, stageGtid)
	read := stagedDigestOf(t, fx, a.cat)
	staged, err := fx.primary.stageArchivedBackup(a.cat)
	if err != nil {
		t.Fatal(err)
	}
	defer staged.cleanup(filepath.Clean(fx.primary.GetMyBackupDirectory()))
	archive := fx.cluster.Conf.AttachedArchive()
	result := func(status string, mut func(c *backupmgr.VerifiedArchiveCopy)) *backupmgr.BackupVerification {
		c := *read
		if mut != nil {
			mut(&c)
		}
		return &backupmgr.BackupVerification{Status: status, Level: config.ConstBackupVerificationLevelIntegrity, RunID: "run1", Archive: &c}
	}
	for _, c := range []struct {
		name string
		last *backupmgr.BackupVerification
		want string
	}{
		{"nothing recorded", nil, stagedCopyUnverified},
		{"a result without its copy", &backupmgr.BackupVerification{Status: backupmgr.BackupVerificationPassed}, stagedCopyUnverified},
		{"passed, same copy", result(backupmgr.BackupVerificationPassed, nil), stagedCopyIdentical},
		{"passed, another content", result(backupmgr.BackupVerificationPassed, func(c *backupmgr.VerifiedArchiveCopy) { c.SHA256 = strings.Repeat("0", 64) }), stagedCopyDiffers},
		{"passed, another snapshot", result(backupmgr.BackupVerificationPassed, func(c *backupmgr.VerifiedArchiveCopy) { c.Snapshot = "other" }), stagedCopyOther},
		{"passed, another archive", result(backupmgr.BackupVerificationPassed, func(c *backupmgr.VerifiedArchiveCopy) { c.Archive = "other" }), stagedCopyOther},
		{"passed, another backup", result(backupmgr.BackupVerificationPassed, func(c *backupmgr.VerifiedArchiveCopy) { c.BackupID = 2 }), stagedCopyOther},
		{"passed, no digest recorded", result(backupmgr.BackupVerificationPassed, func(c *backupmgr.VerifiedArchiveCopy) { c.SHA256 = "" }), stagedCopyNotComparable},
		{"passed, no file count recorded", result(backupmgr.BackupVerificationPassed, func(c *backupmgr.VerifiedArchiveCopy) { c.Files = 0 }), stagedCopyNotComparable},
		// the same scope (artifact, tool, sidecars) with another count or size: not the copy that passed
		{"passed, other files, the same scope", result(backupmgr.BackupVerificationPassed, func(c *backupmgr.VerifiedArchiveCopy) { c.Files++ }), stagedCopyDiffers},
		{"passed, other size, the same scope", result(backupmgr.BackupVerificationPassed, func(c *backupmgr.VerifiedArchiveCopy) { c.Size++ }), stagedCopyDiffers},
		// another scope: nothing is known of this copy, whatever the numbers
		{"passed, another artifact", result(backupmgr.BackupVerificationPassed, func(c *backupmgr.VerifiedArchiveCopy) { c.Artifact = "/elsewhere/x.sql.gz" }), stagedCopyNotComparable},
		{"passed, another artifact and other files", result(backupmgr.BackupVerificationPassed, func(c *backupmgr.VerifiedArchiveCopy) { c.Artifact = "/elsewhere/x.sql.gz"; c.Files++ }), stagedCopyNotComparable},
		{"passed, another tool and other size", result(backupmgr.BackupVerificationPassed, func(c *backupmgr.VerifiedArchiveCopy) { c.Tool = "mydumper"; c.Size++ }), stagedCopyNotComparable},
		// as many files and bytes and another digest: refused whatever the scope, as before the scope was looked at
		{"passed, same count and size, another digest, another tool", result(backupmgr.BackupVerificationPassed, func(c *backupmgr.VerifiedArchiveCopy) { c.Tool = ""; c.SHA256 = strings.Repeat("0", 64) }), stagedCopyDiffers},
		{"passed, same count and size, another digest, another sidecar", result(backupmgr.BackupVerificationPassed, func(c *backupmgr.VerifiedArchiveCopy) {
			c.Sidecars = []string{c.Artifact + ".x"}
			c.SHA256 = strings.Repeat("0", 64)
		}), stagedCopyDiffers},
		{"passed, a sidecar this copy does not hold, other files", result(backupmgr.BackupVerificationPassed, func(c *backupmgr.VerifiedArchiveCopy) { c.Sidecars = []string{c.Artifact + ".x"}; c.Files++ }), stagedCopyNotComparable},
		{"failed, this snapshot", result(backupmgr.BackupVerificationFailed, nil), stagedCopyFailed},
		{"running, this snapshot", result(backupmgr.BackupVerificationRunning, nil), stagedCopyRunning},
	} {
		got := associateStagedCopy(c.last, 1, archive, staged)
		if got.State != c.want {
			t.Errorf("%s: %s (%s), want %s", c.name, got.State, got.Text, c.want)
		}
	}
	if got := associateStagedCopy(result(backupmgr.BackupVerificationPassed, nil), 1, archive, staged); !strings.Contains(got.Text, "does not identify them with the original") {
		t.Errorf("an identical copy must not be described as the original: %s", got.Text)
	}
}

// Through the request: a passed verification of this snapshot whose digest the fetched copy does not
// have refuses the reseed, nothing is left staged; the copy that has the digest goes on.
func TestReseedFromBackupID_PassedVerificationMustBeTheCopyRestored(t *testing.T) {
	for _, c := range []struct {
		name    string
		mut     func(c *backupmgr.VerifiedArchiveCopy)
		refused bool
	}{
		{"same copy", nil, false},
		{"another digest of the same files", func(c *backupmgr.VerifiedArchiveCopy) { c.SHA256 = strings.Repeat("f", 64) }, true},
		{"other files of the same scope: a known mismatch", func(c *backupmgr.VerifiedArchiveCopy) { c.Files += 3; c.SHA256 = strings.Repeat("f", 64) }, true},
		{"another scope: not comparable, no refusal", func(c *backupmgr.VerifiedArchiveCopy) {
			c.Artifact += ".other"
			c.Files += 3
			c.SHA256 = strings.Repeat("f", 64)
		}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			fx := newStageFixture(t)
			a := fx.addArchived(1, "mysqldump", "mysqldump.sql.gz", "s", fx.singleDump(dumpText(stageFile, stagePos, stageGtid, true)), stageFile, stagePos, stageGtid)
			read := stagedDigestOf(t, fx, a.cat)
			if c.mut != nil {
				c.mut(read)
			}
			a.cat.ArchiveVerification = &backupmgr.BackupVerification{Status: backupmgr.BackupVerificationPassed, Level: config.ConstBackupVerificationLevelIntegrity, RunID: "run1", Archive: read}
			fx.replica.SetInReseedBackup("reseedmysqldump") // the prepare refuses after the staging
			before := fx.archive.fetches
			err := fx.cluster.ReseedFromBackupID(fx.replica, 1)
			if fx.archive.fetches != before+1 {
				t.Fatalf("fetches %d -> %d", before, fx.archive.fetches)
			}
			if c.refused {
				if err == nil || !strings.Contains(err.Error(), "does not match the result of verification run run1, which passed") {
					t.Fatalf("got %v, want the refusal naming the run", err)
				}
				entries, _ := os.ReadDir(fx.primary.GetMyBackupDirectory())
				for _, en := range entries {
					if strings.HasPrefix(en.Name(), archiveStageWorkPrefix) {
						t.Fatalf("staging left behind: %s", en.Name())
					}
				}
			} else if err == nil || !strings.Contains(err.Error(), "reseeding") {
				t.Fatalf("got %v, want the staging done and the prepare refusing", err)
			}
			if a.cat.Verification != nil {
				t.Fatalf("the file's verification was set: %+v", a.cat.Verification)
			}
		})
	}
}

// persistedCatalogueRecord reads backup id from the catalogue file on disk, as a restart would.
func persistedCatalogueRecord(t *testing.T, c *Cluster, id int64) *backupmgr.BackupMetadata {
	t.Helper()
	data, err := os.ReadFile(c.backupCataloguePath(backupCatalogueBackupsFile))
	if err != nil {
		return nil
	}
	var metas []*backupmgr.BackupMetadata
	if err := json.Unmarshal(data, &metas); err != nil {
		t.Fatalf("the catalogue file: %v", err)
	}
	for _, m := range metas {
		if m.Id == id {
			return m
		}
	}
	return nil
}

// historicalFixture: backup 100 only in its archive and a newer backup 200 that owns its destination
// and its record file, on the active replication-manager with a catalogue directory.
func historicalFixture(t *testing.T) (*stageFixture, *archived, *backupmgr.BackupMetadata, string) {
	t.Helper()
	fx := newStageFixture(t)
	fx.cluster.WorkingDir = t.TempDir()
	fx.cluster.Status = ConstMonitorActif
	a := fx.addArchived(100, "mysqldump", "mysqldump.sql.gz", "s", fx.singleDump(dumpText(stageFile, stagePos, stageGtid, true)), stageFile, stagePos, stageGtid)
	newer := addLogicalBackup(t, fx.primary, 200, a.cat.EndTime.AddDate(0, 0, 1), "0-1-690")
	newer.Dest = a.dest
	fx.primary.backupMetaMutex.Lock()
	err := fx.primary.writeBackupMetaFileLocked(newer)
	path := fx.primary.backupMetaFilePath(newer)
	fx.primary.backupMetaMutex.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	return fx, a, newer, path
}

// A run accepted for a record that has no meta file of its own (its path is the newer backup's) is
// recorded durably before the API answers, in the catalogue file: a restart after the answer finds
// the run, and the newer backup's own file is not touched.
func TestVerifyArchived_AcceptedRunOfAHistoricalRecordIsDurable(t *testing.T) {
	fx, _, _, newerFile := historicalFixture(t)
	newerBefore, err := os.ReadFile(newerFile)
	if err != nil {
		t.Fatal(err)
	}
	fx.cluster.ServerGlobals = &ServerGlobals{BackupSemaphore: make(chan struct{}, 1)}
	fx.cluster.ServerGlobals.BackupSemaphore <- struct{}{} // the slot is taken: the run stays queued, accepted
	slotHeld := true
	done := make(chan struct{})
	started, err := fx.cluster.verifyBackupByIDRunThen(100, levelIntegrity, func() { close(done) })
	if err != nil {
		t.Fatal(err)
	}
	// The queued run is a goroutine that goes on once the slot is free. However the test ends, the slot
	// is freed and the run is waited for before the fixtures are torn down (cleanups run last in, first
	// out, so before the temporary directories are removed and the archive reader is put back):
	// otherwise the run writes the catalogue into a directory being removed and reads the reader of
	// whichever test runs next.
	t.Cleanup(func() {
		if slotHeld {
			<-fx.cluster.ServerGlobals.BackupSemaphore
		}
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			t.Error("the queued verification run did not end")
		}
	})
	// no monitoring tick has passed: only what the acceptance wrote is on disk
	rec := persistedCatalogueRecord(t, fx.cluster, 100)
	if rec == nil || len(rec.VerificationRuns) != 1 || rec.VerificationRuns[0].RunID != started.RunID || rec.VerificationRunSequence != started.Sequence {
		t.Fatalf("the accepted run is not in the catalogue file before the next tick: %+v", rec)
	}
	newerAfter, _ := os.ReadFile(newerFile)
	if !bytes.Equal(newerBefore, newerAfter) {
		t.Fatalf("the newer backup's record file was changed")
	}
	// a restart: the run the last process left running is closed, not lost, not running
	fx.cluster.BackupMetaMap = backupmgr.NewBackupMetaMap()
	fx.cluster.loadBackupCatalogue()
	got := fx.cluster.BackupMetaMap.Get(100)
	if got == nil || len(got.VerificationRuns) != 1 || got.VerificationRuns[0].RunID != started.RunID || got.VerificationRuns[0].Status != backupmgr.BackupVerificationFailed ||
		!strings.Contains(got.VerificationRuns[0].Error, "interrupted") {
		t.Fatalf("after a restart: %+v", got)
	}
	slotHeld = false
	<-fx.cluster.ServerGlobals.BackupSemaphore // the queued run may go on; the cleanup above waits for it to end
}

// The catalogue cannot be written: the run is not accepted and nothing is left running in memory.
func TestVerifyArchived_RunIsNotAcceptedWhenItsRecordCannotBeSaved(t *testing.T) {
	fx, a, _, _ := historicalFixture(t)
	// a file where the catalogue directory must be: every write of the catalogue fails
	if err := os.WriteFile(filepath.Join(fx.cluster.WorkingDir, backupCatalogueDir), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	fx.cluster.ServerGlobals = &ServerGlobals{BackupSemaphore: make(chan struct{}, 1)}
	fx.cluster.ServerGlobals.BackupSemaphore <- struct{}{}
	_, err := fx.cluster.VerifyBackupByIDRun(100, levelIntegrity)
	if err == nil || !strings.Contains(err.Error(), "not recorded") {
		t.Fatalf("got %v, want the run refused as not recorded", err)
	}
	fx.primary.backupMetaMutex.Lock()
	runs, seq := len(a.cat.VerificationRuns), a.cat.VerificationRunSequence
	fx.primary.backupMetaMutex.Unlock()
	if runs != 0 || seq != 0 {
		t.Fatalf("a refused run is left in memory: %d run(s), sequence %d", runs, seq)
	}
	if _, running := fx.cluster.backupVerifying.Load(int64(100)); running {
		t.Fatal("the backup is still reserved by the refused run")
	}
	<-fx.cluster.ServerGlobals.BackupSemaphore
}

// The result of a run on a historical record is in the catalogue file when the run ends, and a
// restart reads it back; the newer backup's file is not touched by it.
func TestVerifyArchived_ResultOfAHistoricalRecordIsDurable(t *testing.T) {
	fx, _, _, newerFile := historicalFixture(t)
	newerBefore, _ := os.ReadFile(newerFile)
	done := make(chan struct{})
	started, err := fx.cluster.verifyBackupByIDRunThen(100, levelIntegrity, func() { close(done) })
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the run did not end")
	}
	rec := persistedCatalogueRecord(t, fx.cluster, 100)
	if rec == nil || rec.ArchiveVerification == nil || rec.ArchiveVerification.RunID != started.RunID || rec.ArchiveVerification.Status != backupmgr.BackupVerificationPassed ||
		rec.ArchiveVerification.Archive == nil || rec.ArchiveVerification.Archive.SHA256 == "" {
		t.Fatalf("the result is not in the catalogue file when the run ended: %+v", rec)
	}
	if len(rec.VerificationRuns) != 1 || rec.VerificationRuns[0].Status != backupmgr.BackupVerificationPassed {
		t.Fatalf("the run history in the catalogue file: %+v", rec.VerificationRuns)
	}
	if after, _ := os.ReadFile(newerFile); !bytes.Equal(newerBefore, after) {
		t.Fatalf("the newer backup's record file was changed")
	}
	fx.cluster.BackupMetaMap = backupmgr.NewBackupMetaMap()
	fx.cluster.loadBackupCatalogue()
	if got := fx.cluster.BackupMetaMap.Get(100); got == nil || got.ArchiveVerification == nil || got.ArchiveVerification.Status != backupmgr.BackupVerificationPassed {
		t.Fatalf("after a restart: %+v", got)
	}
}
