package cluster

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/backupmgr"
)

// These tests use the real restic binary and a repository (and cache) of the test's own, in its
// temporary directory: no existing repository is read or written. They fetch through the
// product's restic reader (resticSnapshotReader), with two real snapshots of one backup directory
// that hold different artifacts at the same path. They show that the fetch, the staging and the
// checks work against what restic really lists, dumps and restores; they do not restore into a
// database and say nothing about replication. Without the restic binary they skip.

type realRestic struct {
	t    *testing.T
	path string
	env  []string
}

func newRealRestic(t *testing.T, cluster *Cluster) *realRestic {
	t.Helper()
	path, err := exec.LookPath("restic")
	if err != nil {
		t.Skip("SKIP: restic binary not found, nothing here ran")
	}
	repo := t.TempDir()
	r := &realRestic{t: t, path: path, env: append(os.Environ(),
		"RESTIC_REPOSITORY="+repo, "RESTIC_PASSWORD=testpassword", "RESTIC_CACHE_DIR="+t.TempDir())}
	r.run("init")
	cluster.Conf.BackupResticBinaryPath = path
	cluster.Conf.BackupResticPassword = "testpassword"
	cluster.Conf.BackupResticLocalRepository = repo
	cluster.Conf.BackupResticRepository = repo
	cluster.ResticManager = backupmgr.NewResticRepo(path, nil, config.ConstLogModRestic)
	cluster.ResticManager.SetEnv(r.env)
	return r
}

func (r *realRestic) run(args ...string) []byte {
	r.t.Helper()
	cmd := exec.Command(r.path, args...)
	cmd.Env = r.env
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("restic %v: %v: %s", args, err, out)
	}
	return out
}

// backup snapshots dir and returns the snapshot id restic reports.
func (r *realRestic) backup(dir string) string {
	r.t.Helper()
	out := r.run("backup", "--json", dir)
	for _, line := range strings.Split(string(out), "\n") {
		var summary struct {
			MessageType string `json:"message_type"`
			SnapshotID  string `json:"snapshot_id"`
		}
		if json.Unmarshal([]byte(line), &summary) == nil && summary.MessageType == "summary" && summary.SnapshotID != "" {
			return summary.SnapshotID
		}
	}
	r.t.Fatalf("no snapshot id in restic output: %s", out)
	return ""
}

// treeDigest hashes the names and the content of a file or a folder.
func treeDigest(t *testing.T, root string) string {
	t.Helper()
	var lines []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		if d.IsDir() {
			lines = append(lines, "d "+rel)
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		lines = append(lines, fmt.Sprintf("f %s %x", rel, sha256.Sum256(b)))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(lines)
	return fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(lines, "\n"))))
}

func stageTestCopyTree(t *testing.T, src, dst string) {
	t.Helper()
	os.RemoveAll(dst)
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		target := dst
		if rel != "." {
			target = filepath.Join(dst, rel)
		}
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		return os.WriteFile(target, b, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
}

// Two real snapshots of one backup directory, each holding a different artifact at the same path and
// the record of its own backup under the same name. The older backup, kept only in its archive, is
// selected by id: its snapshot is fetched into the staging directory, the newer artifact at the path
// is preserved, and a catalogue that points the older id at the newer snapshot is refused, never
// served the newer artifact.
func TestStageArchivedBackup_RealRestic_OlderSnapshotAtSharedPath(t *testing.T) {
	older := struct {
		file string
		pos  uint64
		gtid string
	}{stageFile, stagePos, stageGtid}
	newer := struct {
		file string
		pos  uint64
		gtid string
	}{"binlog.000009", 7, "0-1-690"}

	kinds := []struct {
		name      string
		tool      string
		dest      string
		splitDump bool
		build     func(fx *stageFixture, file string, pos uint64, gtid string) string
	}{
		{"mysqldump single file", "mysqldump", "mysqldump.sql.gz", false, func(fx *stageFixture, f string, p uint64, g string) string {
			return fx.singleDump(dumpText(f, p, g, true))
		}},
		{"splitdump folder", "mysqldump", "splitdump", true, func(fx *stageFixture, f string, p uint64, g string) string { return fx.splitdump(f, p, g) }},
		{"mydumper folder", "mydumper", "mydumper", false, func(fx *stageFixture, f string, p uint64, g string) string { return fx.mydumper(f, p, g, true) }},
	}
	for _, k := range kinds {
		t.Run(k.name, func(t *testing.T) {
			fx := newStageFixtureWith(t, false)
			dest := filepath.Join(fx.dir, k.dest)
			record := func(id int64, file string, pos uint64, gtid string) *backupmgr.BackupMetadata {
				size, files := fx.fileCountAndSize(dest)
				return &backupmgr.BackupMetadata{
					Id: id, BackupMethod: backupmgr.BackupMethodLogical, BackupTool: k.tool, Source: fx.primary.URL, Dest: dest,
					Completed: true, SplitDump: k.splitDump, BinLogFileName: file, BinLogFilePos: pos, BinLogGtid: gtid, Size: size, FileCount: files,
				}
			}
			writeRecord := func(m *backupmgr.BackupMetadata) {
				raw, err := json.Marshal(m)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(fx.dir, k.tool+".meta.json"), raw, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			restic := newRealRestic(t, fx.cluster)

			// the older backup, snapshotted
			olderScratch := k.build(fx, older.file, older.pos, older.gtid)
			stageTestCopyTree(t, olderScratch, dest)
			recOlder := record(100, older.file, older.pos, older.gtid)
			writeRecord(recOlder)
			snapOlder := restic.backup(fx.dir)
			olderDigest := treeDigest(t, dest)

			// the newer backup replaces it at the same path, snapshotted too
			newerScratch := k.build(fx, newer.file, newer.pos, newer.gtid)
			stageTestCopyTree(t, newerScratch, dest)
			recNewer := record(200, newer.file, newer.pos, newer.gtid)
			writeRecord(recNewer)
			snapNewer := restic.backup(fx.dir)
			newerDigest := treeDigest(t, dest)
			if snapOlder == snapNewer || olderDigest == newerDigest {
				t.Fatalf("the fixture needs two snapshots holding different artifacts at one path")
			}

			// the catalogue: the older backup only in its archive, the newer one local and the last
			catOlder := *recOlder
			catOlder.OriginalRemoved, catOlder.Replaced = true, true
			catOlder.SetArchiveSnapshot("a1", snapOlder)
			catNewer := *recNewer
			catNewer.SetArchiveSnapshot("a1", snapNewer)
			fx.cluster.BackupMetaMap.Set(100, &catOlder)
			fx.cluster.BackupMetaMap.Set(200, &catNewer)
			fx.primary.backupMetaMutex.Lock()
			fx.primary.LastBackupMeta.Logical = &catNewer
			fx.primary.backupMetaMutex.Unlock()

			// selecting the older id fetches the older snapshot into staging
			staged, err := fx.primary.stageArchivedBackup(&catOlder)
			if err != nil {
				t.Fatalf("staging the older backup: %v", err)
			}
			if staged.Snapshot != snapOlder || staged.ID != 100 {
				t.Fatalf("staged %d from %s, want 100 from %s", staged.ID, staged.Snapshot, snapOlder)
			}
			if staged.Path == dest || filepath.Dir(staged.Work) != fx.dir {
				t.Fatalf("staged at %s in %s, the path %s is the newer backup's", staged.Path, staged.Work, dest)
			}
			if got := treeDigest(t, staged.Path); got != olderDigest {
				t.Fatalf("the staged artifact is not the older snapshot's")
			}
			if got := treeDigest(t, staged.Path); got == newerDigest {
				t.Fatal("the staged artifact is the newer one")
			}
			if treeDigest(t, dest) != newerDigest {
				t.Fatal("the newer artifact at the shared path was changed")
			}
			if staged.Meta.Id != 100 || staged.Meta.SplitDump != k.splitDump || staged.Meta.Dest != staged.Path {
				t.Fatalf("the record the restore takes: %+v", staged.Meta)
			}

			// the job's recheck accepts the historical record, from the staged copy
			rec, err := fx.replica.recheckStagedArchiveBackup(newReseedProbe(fx.primary), staged, fx.primary)
			if err != nil || rec.Id != 100 {
				t.Fatalf("recheck: %v", err)
			}
			staged.cleanup(fx.dir)
			if len(stagedWorkDirs(t, fx.dir)) != 0 {
				t.Fatal("work directory left")
			}

			// no fallback to the newer snapshot or artifact: the older id pointed at the newer snapshot is
			// refused, as is an unknown snapshot; neither stages anything or touches the path
			for name, snap := range map[string]string{"the newer snapshot": snapNewer, "an unknown snapshot": strings.Repeat("0", 64)} {
				bad := catOlder
				bad.ArchiveRefs, bad.ResticSnapshotID = nil, ""
				bad.SetArchiveSnapshot("a1", snap)
				if _, err := fx.primary.stageArchivedBackup(&bad); err == nil {
					t.Fatalf("backup 100 pointed at %s was staged", name)
				} else if name == "the newer snapshot" && !strings.Contains(err.Error(), "backup 200") && !strings.Contains(err.Error(), "does not match") && !strings.Contains(err.Error(), "bytes") && !strings.Contains(err.Error(), "position") {
					t.Fatalf("pointed at the newer snapshot: %v", err)
				}
				if len(stagedWorkDirs(t, fx.dir)) != 0 {
					t.Fatalf("%s: work directory left", name)
				}
				if treeDigest(t, dest) != newerDigest {
					t.Fatalf("%s: the newer artifact was changed", name)
				}
			}
		})
	}
}

// The same with encrypted artifacts: real encryption (finalizeBackupEncryption), real snapshots that
// hold the encrypted artifact and its integrity sidecar twice at one path. The older one is fetched
// with its own sidecar, decrypted and checked by the product's code (its HMAC first), and the newer
// pair at the path is untouched.
func TestStageArchivedBackup_RealRestic_EncryptedOlderSnapshotAtSharedPath(t *testing.T) {
	kinds := []struct {
		name  string
		tool  string
		plain string // the name the backup job writes before encrypting
		split bool
		build func(fx *stageFixture, t *testing.T, st string, file string, pos uint64, gtid string)
	}{
		{"mysqldump single file, encrypted", "mysqldump", "mysqldump.sql.gz", false, func(fx *stageFixture, t *testing.T, st, f string, p uint64, g string) {
			if err := os.WriteFile(st, gz(t, dumpText(f, p, g, true)), 0o644); err != nil {
				t.Fatal(err)
			}
		}},
		{"mydumper folder, encrypted", "mydumper", "mydumper", false, func(fx *stageFixture, t *testing.T, st, f string, p uint64, g string) {
			if err := os.Rename(fx.mydumper(f, p, g, true), st); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, k := range kinds {
		t.Run(k.name, func(t *testing.T) {
			fx := newStageFixtureWith(t, false)
			fx.enableEncryption("pw1")
			restic := newRealRestic(t, fx.cluster)

			var dest, sidecar string
			put := func(id int64, file string, pos uint64, gtid string) *backupmgr.BackupMetadata {
				enc, em := fx.encryptedArtifact(k.plain, func(st string) { k.build(fx, t, st, file, pos, gtid) })
				dest = filepath.Join(fx.dir, filepath.Base(enc))
				sidecar = backupmgr.IntegritySidecarPath(dest)
				stageTestCopyTree(t, enc, dest)
				stageTestCopyTree(t, backupmgr.IntegritySidecarPath(enc), sidecar)
				m := &backupmgr.BackupMetadata{
					Id: id, BackupMethod: backupmgr.BackupMethodLogical, BackupTool: k.tool, Source: fx.primary.URL, Dest: dest, Completed: true,
					BinLogFileName: file, BinLogFilePos: pos, BinLogGtid: gtid, Size: 987654, FileCount: 17,
					Encrypted: true, EncryptionAlgo: em.EncryptionAlgo, IntegrityAlgo: em.IntegrityAlgo, EncryptionKeyVersion: em.EncryptionKeyVersion,
				}
				raw, err := json.Marshal(m)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(fx.dir, k.tool+".meta.json"), raw, 0o644); err != nil {
					t.Fatal(err)
				}
				return m
			}

			recOlder := put(100, stageFile, stagePos, stageGtid)
			snapOlder := restic.backup(fx.dir)
			olderEnc, olderSide := treeDigest(t, dest), treeDigest(t, sidecar)

			recNewer := put(200, "binlog.000009", 7, "0-1-690")
			snapNewer := restic.backup(fx.dir)
			newerEnc, newerSide := treeDigest(t, dest), treeDigest(t, sidecar)
			if olderEnc == newerEnc || olderSide == newerSide || snapOlder == snapNewer {
				t.Fatal("the fixture needs two snapshots holding different encrypted artifacts and sidecars at one path")
			}

			catOlder := *recOlder
			catOlder.OriginalRemoved, catOlder.Replaced = true, true
			catOlder.SetArchiveSnapshot("a1", snapOlder)
			catNewer := *recNewer
			catNewer.SetArchiveSnapshot("a1", snapNewer)
			fx.cluster.BackupMetaMap.Set(100, &catOlder)
			fx.cluster.BackupMetaMap.Set(200, &catNewer)

			staged, err := fx.primary.stageArchivedBackup(&catOlder)
			if err != nil {
				t.Fatalf("staging the older encrypted backup: %v", err)
			}
			defer staged.cleanup(fx.dir)
			if staged.Snapshot != snapOlder || staged.Path == dest {
				t.Fatalf("staged from %s at %s", staged.Snapshot, staged.Path)
			}
			if treeDigest(t, staged.Path) != olderEnc || treeDigest(t, backupmgr.IntegritySidecarPath(staged.Path)) != olderSide {
				t.Fatal("the staged artifact and its sidecar are not the older snapshot's")
			}
			if treeDigest(t, dest) != newerEnc || treeDigest(t, sidecar) != newerSide {
				t.Fatal("the newer artifact or its sidecar at the shared path was changed")
			}
			if rec, err := fx.replica.recheckStagedArchiveBackup(newReseedProbe(fx.primary), staged, fx.primary); err != nil || rec.Id != 100 || !rec.Encrypted {
				t.Fatalf("recheck: %v", err)
			}

			// no fallback: the older id pointed at the newer snapshot is refused
			bad := catOlder
			bad.ArchiveRefs, bad.ResticSnapshotID = nil, ""
			bad.SetArchiveSnapshot("a1", snapNewer)
			if _, err := fx.primary.stageArchivedBackup(&bad); err == nil {
				t.Fatal("backup 100 pointed at the newer snapshot was staged")
			}
		})
	}
}

// On demand verification of the older of two real snapshots: the copy checked is the older
// snapshot's (its digest is the digest of the files as they were when that snapshot was taken), the
// result names that snapshot and backup, and the newer artifact at the path is untouched.
func TestVerifyArchivedBackup_RealRestic_OlderSnapshot(t *testing.T) {
	kinds := []struct {
		name      string
		tool      string
		dest      string
		splitDump bool
		build     func(fx *stageFixture, file string, pos uint64, gtid string) string
	}{
		{"mysqldump single file", "mysqldump", "mysqldump.sql.gz", false, func(fx *stageFixture, f string, p uint64, g string) string {
			return fx.singleDump(dumpText(f, p, g, true))
		}},
		{"splitdump folder", "mysqldump", "splitdump", true, func(fx *stageFixture, f string, p uint64, g string) string { return fx.splitdump(f, p, g) }},
		{"mydumper folder", "mydumper", "mydumper", false, func(fx *stageFixture, f string, p uint64, g string) string { return fx.mydumper(f, p, g, true) }},
	}
	for _, k := range kinds {
		t.Run(k.name, func(t *testing.T) {
			fx := newStageFixtureWith(t, false)
			dest := filepath.Join(fx.dir, k.dest)
			restic := newRealRestic(t, fx.cluster)
			take := func(id int64, file string, pos uint64, gtid string) (*backupmgr.BackupMetadata, string, string) {
				stageTestCopyTree(t, k.build(fx, file, pos, gtid), dest)
				size, files := fx.fileCountAndSize(dest)
				m := &backupmgr.BackupMetadata{Id: id, BackupMethod: backupmgr.BackupMethodLogical, BackupTool: k.tool, Source: fx.primary.URL, Dest: dest,
					Completed: true, SplitDump: k.splitDump, BinLogFileName: file, BinLogFilePos: pos, BinLogGtid: gtid, Size: size, FileCount: files}
				raw, _ := json.Marshal(m)
				if err := os.WriteFile(filepath.Join(fx.dir, k.tool+".meta.json"), raw, 0o644); err != nil {
					t.Fatal(err)
				}
				_, wanted := archiveStagePaths(m)
				digest, _, _, err := stagedContentDigest("/", wanted)
				if err != nil {
					t.Fatal(err)
				}
				return m, restic.backup(fx.dir), digest
			}
			recOlder, snapOlder, digestOlder := take(100, stageFile, stagePos, stageGtid)
			recNewer, snapNewer, digestNewer := take(200, "binlog.000009", 7, "0-1-690")
			if digestOlder == digestNewer || snapOlder == snapNewer {
				t.Fatal("the fixture needs two different snapshots at one path")
			}
			newerOnDisk := treeDigest(t, dest)

			catOlder := *recOlder
			catOlder.OriginalRemoved, catOlder.Replaced = true, true
			catOlder.SetArchiveSnapshot("a1", snapOlder)
			catNewer := *recNewer
			catNewer.SetArchiveSnapshot("a1", snapNewer)
			fx.cluster.BackupMetaMap.Set(100, &catOlder)
			fx.cluster.BackupMetaMap.Set(200, &catNewer)
			fx.primary.backupMetaMutex.Lock()
			fx.primary.LastBackupMeta.Logical = &catNewer
			fx.primary.backupMetaMutex.Unlock()

			seq, err := fx.primary.startVerificationRunFor(&catOlder, levelIntegrity, "r1", "a1", snapOlder)
			if err != nil {
				t.Fatal(err)
			}
			fx.primary.verifyArchivedBackupRun(&catOlder, levelIntegrity, "r1", seq)
			v := catOlder.ArchiveVerification
			if v == nil || v.Status != backupmgr.BackupVerificationPassed {
				t.Fatalf("result %+v", v)
			}
			if v.Archive.Snapshot != snapOlder || v.Archive.BackupID != 100 || v.Archive.SHA256 != digestOlder {
				t.Fatalf("it names %+v; the older files digest to %s, the newer to %s", v.Archive, digestOlder, digestNewer)
			}
			if treeDigest(t, dest) != newerOnDisk {
				t.Fatal("the newer backup at the path was changed")
			}
			// the newer backup's record file was not rewritten with the older record
			if onDisk, err := readBackupMetadataFile(filepath.Join(fx.dir, k.tool+".meta.json")); err != nil || onDisk.Id != 200 {
				t.Fatalf("the record file of the path: %+v %v", onDisk, err)
			}
			if len(stagedWorkDirs(t, fx.dir)) != 0 {
				t.Fatal("staging left")
			}
			// a catalogue that points the older id at the newer snapshot fails, naming nothing it did not read
			bad := catOlder
			bad.ArchiveRefs, bad.ResticSnapshotID, bad.ArchiveVerification, bad.VerificationRuns = nil, "", nil, nil
			bad.SetArchiveSnapshot("a1", snapNewer)
			seq, _ = fx.primary.startVerificationRunFor(&bad, levelIntegrity, "r2", "a1", snapNewer)
			fx.primary.verifyArchivedBackupRun(&bad, levelIntegrity, "r2", seq)
			if bv := bad.ArchiveVerification; bv == nil || bv.Status != backupmgr.BackupVerificationFailed {
				t.Fatalf("older id pointed at the newer snapshot: %+v", bv)
			}
		})
	}
}

// The encrypted pair (artifact and integrity sidecar) of a real snapshot, verified at the integrity
// level; a changed byte of the encrypted artifact in a later snapshot fails the HMAC.
func TestVerifyArchivedBackup_RealRestic_Encrypted(t *testing.T) {
	fx := newStageFixtureWith(t, false)
	fx.enableEncryption("pw1")
	restic := newRealRestic(t, fx.cluster)
	enc, em := fx.encryptedArtifact("mysqldump.sql.gz", func(st string) { os.WriteFile(st, gz(t, dumpText(stageFile, stagePos, stageGtid, true)), 0o644) })
	dest := filepath.Join(fx.dir, filepath.Base(enc))
	stageTestCopyTree(t, enc, dest)
	stageTestCopyTree(t, backupmgr.IntegritySidecarPath(enc), backupmgr.IntegritySidecarPath(dest))
	m := &backupmgr.BackupMetadata{Id: 100, BackupMethod: backupmgr.BackupMethodLogical, BackupTool: "mysqldump", Source: fx.primary.URL, Dest: dest, Completed: true,
		BinLogFileName: stageFile, BinLogFilePos: stagePos, BinLogGtid: stageGtid, Size: 987654, FileCount: 17,
		Encrypted: true, EncryptionAlgo: em.EncryptionAlgo, IntegrityAlgo: em.IntegrityAlgo, EncryptionKeyVersion: em.EncryptionKeyVersion}
	raw, _ := json.Marshal(m)
	os.WriteFile(filepath.Join(fx.dir, "mysqldump.meta.json"), raw, 0o644)
	good := restic.backup(fx.dir)
	// a later snapshot with one byte of the encrypted artifact changed
	b, _ := os.ReadFile(dest)
	b[len(b)/2] ^= 0xff
	os.WriteFile(dest, b, 0o644)
	damaged := restic.backup(fx.dir)

	for name, snap := range map[string]string{"intact": good, "damaged": damaged} {
		cat := *m
		cat.OriginalRemoved = true
		cat.SetArchiveSnapshot("a1", snap)
		fx.cluster.BackupMetaMap.Set(100, &cat)
		seq, _ := fx.primary.startVerificationRunFor(&cat, levelIntegrity, "r-"+name, "a1", snap)
		fx.primary.verifyArchivedBackupRun(&cat, levelIntegrity, "r-"+name, seq)
		v := cat.ArchiveVerification
		switch {
		case name == "intact" && (v == nil || v.Status != backupmgr.BackupVerificationPassed):
			t.Fatalf("intact: %+v", v)
		case name == "damaged" && (v == nil || v.Status != backupmgr.BackupVerificationFailed):
			t.Fatalf("a changed byte passed: %+v", v)
		}
		if v.Archive == nil || v.Archive.Snapshot != snap || !strings.HasSuffix(v.Archive.Artifact, ".enc") || len(v.Archive.Sidecars) != 1 {
			t.Fatalf("%s: what was checked %+v", name, v.Archive)
		}
	}
}
