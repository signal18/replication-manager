package cluster

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/backupmgr"
	"github.com/signal18/replication-manager/utils/splitdump"
	"github.com/signal18/replication-manager/utils/version"
)

// ---- a snapshot reader over directories, one per snapshot, mirroring absolute paths as restic
// restores them. Nothing here shares a directory or a repository with another test.

type fakeArchive struct {
	t       *testing.T
	roots   map[string]string
	listErr error
	failGet error
	lists   int
	dumps   int
	fetches int
	// restored holds the snapshot of every fetch, in order: a test sees which snapshot was read, not only how many fetches were made
	restored []string
}

func newFakeArchive(t *testing.T) *fakeArchive {
	t.Helper()
	f := &fakeArchive{t: t, roots: map[string]string{}}
	old := archiveSnapshotReaderFor
	archiveSnapshotReaderFor = func(*Cluster) archiveSnapshotReader { return f }
	t.Cleanup(func() { archiveSnapshotReaderFor = old })
	return f
}

func (f *fakeArchive) root(snap string) string {
	if f.roots[snap] == "" {
		f.roots[snap] = f.t.TempDir()
	}
	return f.roots[snap]
}

func (f *fakeArchive) put(snap, path string, data []byte) {
	f.t.Helper()
	p := filepath.Join(f.root(snap), path)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0o644); err != nil {
		f.t.Fatal(err)
	}
}

// putTree copies the file or folder src into the snapshot at path.
func (f *fakeArchive) putTree(snap, path, src string) {
	f.t.Helper()
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if rel == "." {
			f.put(snap, path, data)
		} else {
			f.put(snap, filepath.Join(path, rel), data)
		}
		return nil
	})
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *fakeArchive) List(snap string, paths []string) ([]backupmgr.ResticLsEntry, error) {
	f.lists++
	if f.listErr != nil {
		return nil, f.listErr
	}
	var out []backupmgr.ResticLsEntry
	root := f.root(snap)
	for _, p := range paths {
		filepath.WalkDir(filepath.Join(root, p), func(q string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			rel, _ := filepath.Rel(root, q)
			e := backupmgr.ResticLsEntry{Path: "/" + rel, Type: "file"}
			if d.IsDir() {
				e.Type = "dir"
			} else if info, err := d.Info(); err == nil {
				e.Size = info.Size()
			}
			out = append(out, e)
			return nil
		})
	}
	return out, nil
}

func (f *fakeArchive) Dump(snap, path string, w io.Writer) error {
	f.dumps++
	data, err := os.ReadFile(filepath.Join(f.root(snap), path))
	if err != nil {
		return err
	}
	_, err = w.Write(data)
	return err
}

func (f *fakeArchive) Restore(snap, target string, include []string) error {
	f.fetches++
	f.restored = append(f.restored, snap)
	if f.failGet != nil {
		return f.failGet
	}
	root := f.root(snap)
	for _, p := range include {
		err := filepath.WalkDir(filepath.Join(root, p), func(q string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			rel, _ := filepath.Rel(root, q)
			data, err := os.ReadFile(q)
			if err != nil {
				return err
			}
			dst := filepath.Join(target, rel)
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return err
			}
			return os.WriteFile(dst, data, 0o644)
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// ---- artifacts as the tools write them

func gz(t *testing.T, s string) []byte {
	t.Helper()
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	if _, err := w.Write([]byte(s)); err != nil {
		t.Fatal(err)
	}
	w.Close()
	return b.Bytes()
}

// dumpText is a mariadb-dump with its position (master-data=2 and gtid: the header lines are
// comments for the first, a statement for the second).
func dumpText(file string, pos uint64, gtid string, footer bool) string {
	s := "-- MariaDB dump 10.19  Distrib 11.8.10-MariaDB, for Linux (x86_64)\n--\n"
	s += fmt.Sprintf("-- CHANGE MASTER TO MASTER_LOG_FILE='%s', MASTER_LOG_POS=%d;\n", file, pos)
	if gtid != "" {
		s += fmt.Sprintf("SET GLOBAL gtid_slave_pos='%s';\n", gtid)
	}
	s += "CREATE TABLE t (id int);\n"
	if footer {
		s += "-- Dump completed on 2026-12-20 10:00:00\n"
	}
	return s
}

// the position every artifact below holds unless a case says otherwise
const (
	stageFile = "binlog.000001"
	stagePos  = 442
	stageGtid = "0-1-679"
)

type stageFixture struct {
	t        *testing.T
	cluster  *Cluster
	primary  *ServerMonitor // db1: the source of the archived backups, and the primary
	replica  *ServerMonitor // db2: the server reseeded
	archive  *fakeArchive
	dir      string // the backup directory of the source
	covering *fakeProbe
}

func newStageFixture(t *testing.T) *stageFixture { return newStageFixtureWith(t, true) }

// newStageFixtureWith: fake false leaves the archive reader the product's (restic), for the tests
// that bring their own repository.
func newStageFixtureWith(t *testing.T, fake bool) *stageFixture {
	t.Helper()
	cluster, db1, db2 := newReseedCoverageCluster(t)
	cluster.Conf.BackupRestic = true
	cluster.Conf.BackupArchiveName = "a1"
	cluster.ResticManager = backupmgr.NewResticRepo("", nil, config.ConstLogModRestic)
	cluster.VersionsMap = config.NewVersionsMap()
	v, _ := version.NewVersionFromString("mydumper", "0.19.3-1")
	if v == nil {
		t.Fatal("mydumper version")
	}
	cluster.VersionsMap.Set("mydumper", v)
	fx := &stageFixture{t: t, cluster: cluster, primary: db1, replica: db2, dir: filepath.Clean(db1.GetMyBackupDirectory())}
	if fake {
		fx.archive = newFakeArchive(t)
	}
	// the primary's binary logs hold the position of every artifact below
	fx.covering = &fakeProbe{oldest: "binlog.000001", start: "", startKnown: true, state: "0-1-700"}
	withProbe(t, fx.covering)
	return fx
}

// archived is one backup kept only in snapshot snap: its record in the catalogue, the same record
// and the artifact (built under scratch) in the snapshot.
type archived struct {
	cat, rec *backupmgr.BackupMetadata
	dest     string
	scratch  string
}

func (fx *stageFixture) fileCountAndSize(path string) (size, files int64) {
	filepath.WalkDir(path, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if info, err := d.Info(); err == nil {
				size += info.Size()
				files++
			}
		}
		return nil
	})
	return
}

// addArchived records backup id of tool, its artifact the file or folder scratch (copied into snap
// at name, under the backup directory), with the position the record holds.
func (fx *stageFixture) addArchived(id int64, tool, name, snap, scratch, file string, pos uint64, gtid string, mutate ...func(cat, rec *backupmgr.BackupMetadata)) *archived {
	fx.t.Helper()
	dest := filepath.Join(fx.dir, name)
	size, files := fx.fileCountAndSize(scratch)
	mk := func() *backupmgr.BackupMetadata {
		return &backupmgr.BackupMetadata{
			Id: id, BackupMethod: backupmgr.BackupMethodLogical, BackupTool: tool, Source: fx.primary.URL, Dest: dest,
			Completed: true, BinLogFileName: file, BinLogFilePos: pos, BinLogGtid: gtid, Size: size, FileCount: files,
		}
	}
	cat, rec := mk(), mk()
	cat.OriginalRemoved, cat.Replaced = true, true
	cat.SetArchiveSnapshot("a1", snap)
	for _, m := range mutate {
		m(cat, rec)
	}
	fx.archive.putTree(snap, dest, scratch)
	raw, err := json.Marshal(rec)
	if err != nil {
		fx.t.Fatal(err)
	}
	fx.archive.put(snap, filepath.Join(fx.dir, tool+".meta.json"), raw)
	fx.cluster.BackupMetaMap.Set(id, cat)
	return &archived{cat: cat, rec: rec, dest: dest, scratch: scratch}
}

func (fx *stageFixture) singleDump(text string) string {
	p := filepath.Join(fx.t.TempDir(), "mysqldump.sql.gz")
	if err := os.WriteFile(p, gz(fx.t, text), 0o644); err != nil {
		fx.t.Fatal(err)
	}
	return p
}

func (fx *stageFixture) splitdump(file string, pos uint64, gtid string) string {
	dir := writeValidSplitDumpForValidation(fx.t)
	md := fmt.Sprintf("[source]\nFile = %s\nPosition = %d\n", file, pos)
	if gtid != "" {
		md += "Executed_Gtid_Set = " + gtid + "\n"
	}
	if err := os.WriteFile(filepath.Join(dir, "metadata"), []byte(md), 0o644); err != nil {
		fx.t.Fatal(err)
	}
	// the manifest lists the metadata as a plain file: rewritten only if it hashes it
	if m, err := splitdump.ReadManifest(dir); err == nil {
		splitdump.WriteManifest(dir, m)
	}
	return dir
}

func (fx *stageFixture) mydumper(file string, pos uint64, gtid string, finished bool) string {
	dir := filepath.Join(fx.t.TempDir(), "mydumper")
	writeDiscoveryMydumper(fx.t, dir, finished, true)
	meta := fmt.Sprintf("# Started dump at: 2026-10-15 14:13:30\n[source]\nexecuted_gtid_set = \"%s\"\nSOURCE_LOG_FILE = \"%s\"\nSOURCE_LOG_POS = %d\n", gtid, file, pos)
	if finished {
		meta += "# Finished dump at: 2026-10-15 14:13:37\n"
	}
	if err := os.WriteFile(filepath.Join(dir, "metadata"), []byte(meta), 0o644); err != nil {
		fx.t.Fatal(err)
	}
	return dir
}

func sum(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(b))
}

func stagedWorkDirs(t *testing.T, dir string) []string {
	t.Helper()
	entries, _ := os.ReadDir(dir)
	var out []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), archiveStageWorkPrefix) {
			out = append(out, e.Name())
		}
	}
	return out
}

// ---- pure checks

func TestStagedPositionMismatch(t *testing.T) {
	rec := func(file string, pos uint64, gtid string) *backupmgr.BackupMetadata {
		return &backupmgr.BackupMetadata{BinLogFileName: file, BinLogFilePos: pos, BinLogGtid: gtid}
	}
	cases := []struct {
		name string
		meta *backupmgr.BackupMetadata
		file string
		pos  uint64
		gtid string
		want string // "" accepted
	}{
		{"file and position and gtid equal", rec("b.1", 5, "0-1-9"), "b.1", 5, "0-1-9", ""},
		{"gtid set wrapped by the client", rec("b.1", 5, "0-1-9,0-2-4"), "b.1", 5, "0-1-9,\n0-2-4", ""},
		{"file only (no GTID replication)", rec("b.1", 5, ""), "b.1", 5, "", ""},
		{"gtid only (a record without a file)", rec("", 0, "0-1-9"), "", 0, "0-1-9", ""},
		{"another position in the same file", rec("b.1", 5, "0-1-9"), "b.1", 6, "0-1-9", "position b.1:6"},
		{"another file", rec("b.1", 5, "0-1-9"), "b.2", 5, "0-1-9", "position b.2:5"},
		{"another gtid at the same file and position (an idle primary)", rec("b.1", 5, "0-1-9"), "b.1", 5, "0-1-8", "GTID set 0-1-8"},
		{"the copy holds no file", rec("b.1", 5, ""), "", 0, "", "no binary log position"},
		{"the copy holds no gtid the record has", rec("b.1", 5, "0-1-9"), "b.1", 5, "", "no GTID set"},
		{"the record holds no position", rec("", 0, ""), "b.1", 5, "0-1-9", "no replication position"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := stagedPositionMismatch(c.meta, c.file, c.pos, c.gtid)
			if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
				t.Fatalf("got %v, want %q", err, c.want)
			}
		})
	}
}

func TestArchiveRecordMismatch(t *testing.T) {
	base := func() *backupmgr.BackupMetadata {
		return &backupmgr.BackupMetadata{Id: 7, BackupTool: "mysqldump", Source: "db1:3306", Dest: "/b/mysqldump.sql.gz", BinLogFileName: "b.1", BinLogFilePos: 5, BinLogGtid: "0-1-9"}
	}
	cases := []struct {
		name   string
		change func(*backupmgr.BackupMetadata)
		want   string
	}{
		{"same record", func(*backupmgr.BackupMetadata) {}, ""},
		{"another id", func(m *backupmgr.BackupMetadata) { m.Id = 8 }, "backup 8"},
		{"another tool", func(m *backupmgr.BackupMetadata) { m.BackupTool = "mydumper" }, "tool"},
		{"another source", func(m *backupmgr.BackupMetadata) { m.Source = "db2:3306" }, "source"},
		{"another destination", func(m *backupmgr.BackupMetadata) { m.Dest = "/b/other.sql.gz" }, "destination"},
		{"another position", func(m *backupmgr.BackupMetadata) { m.BinLogFilePos = 6 }, "position"},
		{"another gtid", func(m *backupmgr.BackupMetadata) { m.BinLogGtid = "0-1-10" }, "position"},
		{"another format", func(m *backupmgr.BackupMetadata) { m.SplitUser = true }, "format"},
		{"encrypted in the snapshot only", func(m *backupmgr.BackupMetadata) { m.Encrypted = true }, "encrypted"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := base()
			c.change(rec)
			got := archiveRecordMismatch(base(), rec)
			if c.want == "" && got != "" || c.want != "" && !strings.Contains(got, c.want) {
				t.Fatalf("got %q, want %q", got, c.want)
			}
		})
	}
}

func TestSnapshotListing(t *testing.T) {
	entries := []backupmgr.ResticLsEntry{
		{Path: "/b/mydumper", Type: "dir"}, {Path: "/b/mydumper/metadata", Type: "file", Size: 10}, {Path: "/b/mydumper/a.sql", Type: "file", Size: 5},
		{Path: "/b/mydumper2", Type: "dir"}, {Path: "/b/mydumper2/x", Type: "file", Size: 99},
	}
	size, files, err := snapshotListing(entries, "/b/mydumper", []string{"/b/mydumper"})
	if err != nil || size != 15 || files != 2 {
		t.Fatalf("a folder counts its own files only, not a sibling that shares its prefix: %d %d %v", size, files, err)
	}
	if _, _, err := snapshotListing(entries, "/b/mydumper", []string{"/b/mydumper", "/b/mysql.users.sql.gz"}); err == nil || !strings.Contains(err.Error(), "mysql.users.sql.gz") {
		t.Fatalf("a wanted sidecar the snapshot lacks: %v", err)
	}
}

func TestStagedTreeSignature(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "d")
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "metadata"), []byte("m"), 0o644)
	os.WriteFile(filepath.Join(dir, "app.t-schema.sql"), []byte("create"), 0o644)
	base, err := stagedTreeSignature(dir)
	if err != nil {
		t.Fatal(err)
	}
	if again, _ := stagedTreeSignature(dir); again != base {
		t.Fatal("not stable")
	}
	cases := map[string]func(){
		"a file rewritten in a folder whose own stat the rewrite does not change": func() { os.WriteFile(filepath.Join(dir, "app.t-schema.sql"), []byte("a longer create"), 0o644) },
		"a file renamed (myloader's .skip)":                                       func() { os.Rename(filepath.Join(dir, "app.t-schema.sql"), filepath.Join(dir, "app.t-schema.sql.skip")) },
		"a file added":                                                            func() { os.WriteFile(filepath.Join(dir, "extra.sql"), []byte("x"), 0o644) },
	}
	for name, change := range cases {
		change()
		got, _ := stagedTreeSignature(dir)
		if got == base {
			t.Fatalf("%s: signature unchanged", name)
		}
		base = got
	}
}

func TestRemoveArchiveStageWork(t *testing.T) {
	base := t.TempDir()
	mk := func(rel string) string {
		p := filepath.Join(base, rel)
		os.MkdirAll(p, 0o755)
		return p
	}
	own, other, nested := mk(archiveStageWorkPrefix+"x"), mk("mysql-bin"), mk(filepath.Join("sub", archiveStageWorkPrefix+"y"))
	removeArchiveStageWork(base, other)
	removeArchiveStageWork(base, nested)
	removeArchiveStageWork(base, base)
	removeArchiveStageWork(base, "")
	for _, p := range []string{other, nested, base} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("%s removed: only a staging directory directly under the backup directory is", p)
		}
	}
	removeArchiveStageWork(base, own)
	if _, err := os.Stat(own); !os.IsNotExist(err) {
		t.Fatal("the staging directory was not removed")
	}
}

func TestArchiveStageRefusal(t *testing.T) {
	fx := newStageFixture(t)
	ok := func() *backupmgr.BackupMetadata {
		m := &backupmgr.BackupMetadata{Id: 1, BackupMethod: backupmgr.BackupMethodLogical, BackupTool: "mysqldump", Dest: filepath.Join(fx.dir, "mysqldump.sql.gz"), Completed: true, OriginalRemoved: true}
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
		{"physical", func(m *backupmgr.BackupMetadata) { m.BackupMethod = backupmgr.BackupMethodPhysical }, "logical"},
		{"dumpling", func(m *backupmgr.BackupMetadata) { m.BackupTool = "dumpling" }, "dumpling"},
		{"original still on disk", func(m *backupmgr.BackupMetadata) { m.OriginalRemoved = false }, "not only in the archive"},
		{"not completed", func(m *backupmgr.BackupMetadata) { m.Completed = false }, "not completed"},
		{"encrypted, an encrypted artifact name", func(m *backupmgr.BackupMetadata) {
			m.Encrypted, m.Dest = true, m.Dest+".enc"
			m.EncryptionAlgo, m.IntegrityAlgo = backupmgr.EncryptionFormatOpenSSL, backupmgr.IntegrityFormatHMACSHA256V1
		}, ""},
		{"encrypted, a plain artifact name", func(m *backupmgr.BackupMetadata) { m.Encrypted = true }, "not an encrypted artifact name"},
		{"encrypted with another algorithm", func(m *backupmgr.BackupMetadata) {
			m.Encrypted, m.Dest, m.EncryptionAlgo = true, m.Dest+".enc", "aes-gcm-v9"
		}, "can not read"},
		{"another integrity algorithm", func(m *backupmgr.BackupMetadata) {
			m.Encrypted, m.Dest, m.IntegrityAlgo = true, m.Dest+".enc", "sha3-v9"
		}, "can not check"},
		{"no snapshot of the attached archive", func(m *backupmgr.BackupMetadata) { m.ArchiveRefs = nil; m.ResticSnapshotID = "" }, "no snapshot"},
		{"a snapshot of another archive only", func(m *backupmgr.BackupMetadata) {
			m.ArchiveRefs = nil
			m.ResticSnapshotID = ""
			m.SetArchiveSnapshot("other", "s")
		}, "no snapshot"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m := ok()
			c.change(m)
			snap, why := fx.cluster.archiveStageRefusal(m)
			if c.want == "" && (why != "" || snap != "snap1") || c.want != "" && !strings.Contains(why, c.want) {
				t.Fatalf("snapshot %q, refusal %q, want %q", snap, why, c.want)
			}
		})
	}
	fx.cluster.Conf.BackupRestic = false
	if _, why := fx.cluster.archiveStageRefusal(ok()); !strings.Contains(why, "no restic archive") {
		t.Fatalf("no restic: %q", why)
	}
}

// ---- the request: staging and its checks

// An older backup whose Dest a newer backup of the source owns: its own snapshot is fetched into a
// work directory, the newer file at Dest is untouched, and the record the restore takes is the
// chosen one, at the staged path.
func TestStageArchivedBackup_OlderBackupAtSharedDest(t *testing.T) {
	fx := newStageFixture(t)
	old := fx.addArchived(100, "mysqldump", "mysqldump.sql.gz", "snapOld", fx.singleDump(dumpText(stageFile, stagePos, stageGtid, true)), stageFile, stagePos, stageGtid)
	newerText := dumpText("binlog.000009", 7, "0-1-690", true)
	if err := os.WriteFile(old.dest, gz(t, newerText), 0o644); err != nil { // the newer backup's file, at the same Dest
		t.Fatal(err)
	}
	before := sum(t, old.dest)

	staged, err := fx.primary.stageArchivedBackup(old.cat)
	if err != nil {
		t.Fatal(err)
	}
	if staged.Path == old.dest || !strings.HasPrefix(staged.Path, staged.Work+string(filepath.Separator)) || filepath.Dir(staged.Work) != fx.dir {
		t.Fatalf("staged at %s in %s", staged.Path, staged.Work)
	}
	if sum(t, old.dest) != before {
		t.Fatal("the file at Dest, the newer backup's, was modified")
	}
	if got := sum(t, staged.Path); got != sum(t, old.scratch) {
		t.Fatalf("the staged copy is not the snapshot's artifact")
	}
	if staged.ID != 100 || staged.Snapshot != "snapOld" || staged.Signature == "" || staged.Meta.Dest != staged.Path || staged.Meta.BinLogGtid != stageGtid {
		t.Fatalf("%+v", staged)
	}
	if matchLogicalReseedBackupMeta(&staged.Meta, staged.Path) == nil {
		t.Fatal("the restore must trust the staged record for the staged path")
	}
	staged.cleanup(fx.dir)
	if len(stagedWorkDirs(t, fx.dir)) != 0 {
		t.Fatal("work directory left")
	}
}

// The formats behave differently: a single dump has an account sidecar, a splitdump carries its
// manifest and the record's flags, mydumper is a folder read through its metadata.
func TestStageArchivedBackup_Formats(t *testing.T) {
	cases := []struct {
		name  string
		build func(fx *stageFixture) *archived
		check func(t *testing.T, fx *stageFixture, a *archived, s *stagedArchiveBackup)
	}{
		{"mysqldump with its account sidecar", func(fx *stageFixture) *archived {
			a := fx.addArchived(1, "mysqldump", "mysqldump.sql.gz", "s1", fx.singleDump(dumpText(stageFile, stagePos, stageGtid, true)), stageFile, stagePos, stageGtid,
				func(cat, rec *backupmgr.BackupMetadata) { cat.SplitUser, rec.SplitUser = true, true })
			return a
		}, func(t *testing.T, fx *stageFixture, a *archived, s *stagedArchiveBackup) {
			if _, err := os.Stat(mysqldumpUserSidecarPath(s.Path)); err != nil {
				t.Fatalf("the sidecar is not beside the staged dump: %v", err)
			}
		}},
		{"splitdump", func(fx *stageFixture) *archived {
			return fx.addArchived(2, "mysqldump", "splitdump", "s2", fx.splitdump(stageFile, stagePos, stageGtid), stageFile, stagePos, stageGtid,
				func(cat, rec *backupmgr.BackupMetadata) { cat.SplitDump, rec.SplitDump = true, true })
		}, func(t *testing.T, fx *stageFixture, a *archived, s *stagedArchiveBackup) {
			if !s.Meta.SplitDump {
				t.Fatal("the record's own SplitDump flag must reach the restore")
			}
		}},
		{"mydumper", func(fx *stageFixture) *archived {
			return fx.addArchived(3, "mydumper", "mydumper", "s3", fx.mydumper("binlog.000022", 355, "0-1-679", true), "binlog.000022", 355, "0-1-679")
		}, func(t *testing.T, fx *stageFixture, a *archived, s *stagedArchiveBackup) {
			m, err := fx.cluster.JobMyLoaderParseMeta(s.Path)
			if err != nil || m.BinLogFileName != "binlog.000022" || m.BinLogFilePos != 355 || m.BinLogUuid != "0-1-679" {
				t.Fatalf("the position the restore reads from the staged folder: %+v %v", m, err)
			}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fx := newStageFixture(t)
			if c.name == "mysqldump with its account sidecar" {
				// the sidecar is a separate artifact of the same snapshot
				defer func() {}()
			}
			a := c.build(fx)
			if a.cat.SplitUser {
				fx.archive.put(a.cat.ArchiveSnapshot("a1"), mysqldumpUserSidecarPath(a.dest), gz(t, "CREATE USER u;\n-- Dump completed on 2026-12-20\n"))
			}
			s, err := fx.primary.stageArchivedBackup(a.cat)
			if err != nil {
				t.Fatal(err)
			}
			c.check(t, fx, a, s)
			s.cleanup(fx.dir)
		})
	}
}

func TestStageArchivedBackup_Refusals(t *testing.T) {
	good := dumpText(stageFile, stagePos, stageGtid, true)
	cases := []struct {
		name  string
		build func(fx *stageFixture) *archived
		want  string
		after func(fx *stageFixture) // before the call
	}{
		{"the artifact of another backup, at another position, under this id", func(fx *stageFixture) *archived {
			return fx.addArchived(1, "mysqldump", "mysqldump.sql.gz", "s", fx.singleDump(dumpText("binlog.000009", 7, "0-1-690", true)), stageFile, stagePos, stageGtid)
		}, "position", nil},
		{"the same position, another gtid (an idle primary)", func(fx *stageFixture) *archived {
			return fx.addArchived(1, "mysqldump", "mysqldump.sql.gz", "s", fx.singleDump(dumpText(stageFile, stagePos, "0-1-1", true)), stageFile, stagePos, stageGtid)
		}, "GTID set", nil},
		{"a dump that did not end", func(fx *stageFixture) *archived {
			return fx.addArchived(1, "mysqldump", "mysqldump.sql.gz", "s", fx.singleDump(dumpText(stageFile, stagePos, stageGtid, false)), stageFile, stagePos, stageGtid)
		}, "did not finish", nil},
		{"a dump with no gtid the record has", func(fx *stageFixture) *archived {
			return fx.addArchived(1, "mysqldump", "mysqldump.sql.gz", "s", fx.singleDump(dumpText(stageFile, stagePos, "", true)), stageFile, stagePos, stageGtid)
		}, "no GTID set", nil},
		{"the record in the snapshot names another backup", func(fx *stageFixture) *archived {
			return fx.addArchived(1, "mysqldump", "mysqldump.sql.gz", "s", fx.singleDump(good), stageFile, stagePos, stageGtid,
				func(cat, rec *backupmgr.BackupMetadata) { rec.Id = 2 })
		}, "record of backup 2", nil},
		{"the record in the snapshot differs from the catalogue", func(fx *stageFixture) *archived {
			return fx.addArchived(1, "mysqldump", "mysqldump.sql.gz", "s", fx.singleDump(good), stageFile, stagePos, stageGtid,
				func(cat, rec *backupmgr.BackupMetadata) { rec.BinLogFilePos = 999 })
		}, "does not match the catalogue", nil},
		{"the snapshot lists another size than the record", func(fx *stageFixture) *archived {
			return fx.addArchived(1, "mysqldump", "mysqldump.sql.gz", "s", fx.singleDump(good), stageFile, stagePos, stageGtid,
				func(cat, rec *backupmgr.BackupMetadata) { cat.Size++ })
		}, "bytes", nil},
		{"the snapshot lists another file count than the record", func(fx *stageFixture) *archived {
			return fx.addArchived(3, "mydumper", "mydumper", "s", fx.mydumper("binlog.000022", 355, "0-1-679", true), "binlog.000022", 355, "0-1-679",
				func(cat, rec *backupmgr.BackupMetadata) { cat.FileCount++ })
		}, "file(s)", nil},
		{"the snapshot lacks the artifact", func(fx *stageFixture) *archived {
			a := fx.addArchived(1, "mysqldump", "mysqldump.sql.gz", "s", fx.singleDump(good), stageFile, stagePos, stageGtid)
			os.Remove(filepath.Join(fx.archive.root("s"), a.dest))
			return a
		}, "does not hold", nil},
		{"the snapshot lacks the record", func(fx *stageFixture) *archived {
			a := fx.addArchived(1, "mysqldump", "mysqldump.sql.gz", "s", fx.singleDump(good), stageFile, stagePos, stageGtid)
			os.Remove(filepath.Join(fx.archive.root("s"), fx.dir, "mysqldump.meta.json"))
			return a
		}, "no record of backup 1", nil},
		{"the account sidecar the record needs is not in the snapshot", func(fx *stageFixture) *archived {
			return fx.addArchived(1, "mysqldump", "mysqldump.sql.gz", "s", fx.singleDump(good), stageFile, stagePos, stageGtid,
				func(cat, rec *backupmgr.BackupMetadata) { cat.SplitUser, rec.SplitUser = true, true })
		}, "mysql.users.sql.gz", nil},
		{"a splitdump whose manifest lists a file that is gone", func(fx *stageFixture) *archived {
			dir := fx.splitdump(stageFile, stagePos, stageGtid)
			a := fx.addArchived(2, "mysqldump", "splitdump", "s", dir, stageFile, stagePos, stageGtid,
				func(cat, rec *backupmgr.BackupMetadata) { cat.SplitDump, rec.SplitDump = true, true })
			os.Remove(filepath.Join(fx.archive.root("s"), a.dest, "app.t.00000.sql.gz"))
			a.cat.Size, a.cat.FileCount = 0, 0 // the listing is not what this case is about
			return a
		}, "missing", nil},
		{"a splitdump at another position", func(fx *stageFixture) *archived {
			return fx.addArchived(2, "mysqldump", "splitdump", "s", fx.splitdump("binlog.000009", 7, "0-1-690"), stageFile, stagePos, stageGtid,
				func(cat, rec *backupmgr.BackupMetadata) { cat.SplitDump, rec.SplitDump = true, true })
		}, "position", nil},
		{"a mydumper dump that did not finish", func(fx *stageFixture) *archived {
			return fx.addArchived(3, "mydumper", "mydumper", "s", fx.mydumper("binlog.000022", 355, "0-1-679", false), "binlog.000022", 355, "0-1-679")
		}, "did not finish", nil},
		{"a mydumper dump at another position", func(fx *stageFixture) *archived {
			return fx.addArchived(3, "mydumper", "mydumper", "s", fx.mydumper("binlog.000022", 356, "0-1-679", true), "binlog.000022", 355, "0-1-679")
		}, "position", nil},
		{"the archive cannot be listed", func(fx *stageFixture) *archived {
			fx.archive.listErr = errors.New("repository locked")
			return fx.addArchived(1, "mysqldump", "mysqldump.sql.gz", "s", fx.singleDump(good), stageFile, stagePos, stageGtid)
		}, "repository locked", nil},
		{"the fetch fails", func(fx *stageFixture) *archived {
			fx.archive.failGet = errors.New("pack missing")
			return fx.addArchived(1, "mysqldump", "mysqldump.sql.gz", "s", fx.singleDump(good), stageFile, stagePos, stageGtid)
		}, "pack missing", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fx := newStageFixture(t)
			a := c.build(fx)
			_, err := fx.primary.stageArchivedBackup(a.cat)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want %q", err, c.want)
			}
			if w := stagedWorkDirs(t, fx.dir); len(w) != 0 {
				t.Fatalf("work directory left after a refusal: %v", w)
			}
			if _, err := os.Stat(a.dest); !os.IsNotExist(err) {
				t.Fatalf("a refused staging wrote to Dest: %v", err)
			}
		})
	}
}

// One staged copy at a time: a job that never ran cannot pile fetched backups on the volume, and
// the copy left is never removed by a request.
func TestStageArchivedBackup_OneAtATime(t *testing.T) {
	fx := newStageFixture(t)
	a := fx.addArchived(1, "mysqldump", "mysqldump.sql.gz", "s", fx.singleDump(dumpText(stageFile, stagePos, stageGtid, true)), stageFile, stagePos, stageGtid)
	left := filepath.Join(fx.dir, archiveStageWorkPrefix+"left")
	os.MkdirAll(left, 0o755)
	os.WriteFile(filepath.Join(left, "keep"), []byte("x"), 0o644)
	if _, err := fx.primary.stageArchivedBackup(a.cat); err == nil || !errors.Is(err, errArchiveStageBusy) {
		t.Fatalf("got %v", err)
	}
	if _, err := os.Stat(filepath.Join(left, "keep")); err != nil {
		t.Fatal("a staged copy that is not this request's was removed")
	}
	if fx.archive.fetches != 0 {
		t.Fatal("fetched although a staged copy is there")
	}
}

// ---- the request as a whole: what is refused before anything is fetched or changed

func TestReseedFromArchivedBackup_RefusalsBeforeAnyFetch(t *testing.T) {
	fx := newStageFixture(t)
	a := fx.addArchived(1, "mysqldump", "mysqldump.sql.gz", "s", fx.singleDump(dumpText(stageFile, stagePos, stageGtid, true)), stageFile, stagePos, stageGtid)

	// the primary's binary logs start past the position
	fx.covering.oldest, fx.covering.start, fx.covering.state = "binlog.000005", "0-1-900", "0-1-950"
	err := fx.cluster.reseedFromArchivedBackup(fx.replica, a.cat)
	if err == nil || !strings.Contains(err.Error(), "can not seed") || !strings.Contains(err.Error(), "(not covered)") {
		t.Fatalf("a position the primary purged: %v", err)
	}
	// unknown coverage is a refusal, not a pass
	fx.covering.oldest, fx.covering.oldestErr = "", errors.New("connection refused")
	if err := fx.cluster.reseedFromArchivedBackup(fx.replica, a.cat); err == nil || !strings.Contains(err.Error(), "can not seed") || !strings.Contains(err.Error(), "(unknown)") {
		t.Fatalf("unknown coverage: %v", err)
	}
	if fx.archive.lists+fx.archive.fetches+fx.archive.dumps != 0 || len(stagedWorkDirs(t, fx.dir)) != 0 {
		t.Fatal("the archive was read although the primary can not serve the position")
	}
	// no primary
	fx.cluster.master = nil
	if err := fx.cluster.reseedFromArchivedBackup(fx.replica, a.cat); err == nil || !strings.Contains(err.Error(), "no primary") {
		t.Fatalf("no primary: %v", err)
	}
}

// Past staging, a refusal of the prepare removes the work directory the request made, and the
// payload it would have sent names the staged backup and not the default reseed's selection.
func TestReseedFromArchivedBackup_PrepareRefusalRemovesStaging(t *testing.T) {
	fx := newStageFixture(t)
	a := fx.addArchived(1, "mysqldump", "mysqldump.sql.gz", "s", fx.singleDump(dumpText(stageFile, stagePos, stageGtid, true)), stageFile, stagePos, stageGtid)
	fx.replica.SetInReseedBackup("reseedmysqldump") // a reseed of this server is running: the prepare refuses
	err := fx.cluster.reseedFromArchivedBackup(fx.replica, a.cat)
	if err == nil || !strings.Contains(err.Error(), "reseeding") {
		t.Fatalf("got %v", err)
	}
	if w := stagedWorkDirs(t, fx.dir); len(w) != 0 {
		t.Fatalf("work directory left: %v", w)
	}
	if fx.archive.fetches != 1 {
		t.Fatalf("expected one fetch, got %d", fx.archive.fetches)
	}
}

func TestStagedSelectionPayload(t *testing.T) {
	s := &stagedArchiveBackup{ID: 100, Source: "db1:3306", Snapshot: "snapOld", Dest: "/b/mysqldump.sql.gz", Work: "/b/.archive-restore-stage-1", Path: "/b/.archive-restore-stage-1/b/mysqldump.sql.gz", Signature: "sig", Position: "b.1|5|0-1-9"}
	payload, err := buildLogicalReseedPayload("mysqldump", s.Path, false, false, false, true, "db2:3306", logicalReseedUserRestoreAssessment{})
	if err != nil {
		t.Fatal(err)
	}
	payload, err = addStagedSelection(payload, s, true)
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]string{}
	json.Unmarshal([]byte(payload), &m)
	if m[reseedSelectedBackupID] != "" || m[reseedSelectedBackupSource] != "" {
		t.Fatalf("a staged request must not carry the default reseed's selection, whose job recheck needs the last backup of its source: %v", m)
	}
	if m[reseedRequestStopAttempted] != "true" {
		t.Fatal("a server in point-in-time recovery had its link stopped by the prepare: the job's refusal must say so")
	}
	got := stagedSelectionFromPayload(m)
	if got == nil || got.ID != s.ID || got.Source != s.Source || got.Snapshot != s.Snapshot || got.Work != s.Work || got.Path != s.Path || got.Signature != s.Signature || got.Position != s.Position || got.Dest != s.Dest {
		t.Fatalf("round trip: %+v", got)
	}
	delete(m, reseedStagedBackupID)
	if stagedSelectionFromPayload(m) != nil {
		t.Fatal("a payload without a staged id names no staged backup")
	}
}

// ---- the job: what it repeats

func stagedJobFixture(t *testing.T) (*stageFixture, *archived, *stagedArchiveBackup, string) {
	t.Helper()
	fx := newStageFixture(t)
	fx.cluster.Conf.SuperReadOnly = false
	a := fx.addArchived(100, "mysqldump", "mysqldump.sql.gz", "snapOld", fx.singleDump(dumpText(stageFile, stagePos, stageGtid, true)), stageFile, stagePos, stageGtid)
	// a newer backup of the source, local, at the same Dest: the last one of its server
	newer := addLogicalBackup(t, fx.primary, 200, a.cat.EndTime.AddDate(0, 0, 1), "0-1-690")
	newer.Dest = a.dest
	staged, err := fx.primary.stageArchivedBackup(a.cat)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := buildLogicalReseedPayload("mysqldump", staged.Path, false, false, false, false, fx.replica.URL, logicalReseedUserRestoreAssessment{})
	if err != nil {
		t.Fatal(err)
	}
	if payload, err = addStagedSelection(payload, staged, false); err != nil {
		t.Fatal(err)
	}
	task := "reseed" + config.ConstBackupLogicalTypeMysqldump
	fx.replica.SetInReseedBackup(task)
	fx.replica.JobsUpdatePayloadRuntimeOnly(task, payload)
	return fx, a, staged, task
}

// The historical record is not the last backup of its server: the default reseed's recheck refuses
// it, the staged one does not take that path.
func TestRecheckStagedArchiveBackup_HistoricalRecordIsNotTheLastBackup(t *testing.T) {
	fx, a, staged, _ := stagedJobFixture(t)
	if err := fx.replica.recheckSelectedReseedBackup("100", fx.primary.URL, a.dest, fx.primary); err == nil || !strings.Contains(err.Error(), "last backup") {
		t.Fatalf("the default reseed's recheck is for the last backup: %v", err)
	}
	rec, err := fx.replica.recheckStagedArchiveBackup(newReseedProbe(fx.primary), staged, fx.primary)
	if err != nil {
		t.Fatalf("the staged recheck must accept the historical record: %v", err)
	}
	if rec.Id != 100 || rec.Dest != staged.Path || rec.BinLogGtid != stageGtid {
		t.Fatalf("the record the restore takes: %+v", rec)
	}
}

// The job gets the record the request checked the copy with through its payload (it has no other
// way to know it), restores with the catalogue's record only when it holds the same in every field the
// restore reads, and refuses a payload that carries none.
func TestRecheckStagedArchiveBackup_RequestRecordTravelsInThePayload(t *testing.T) {
	fx, a, staged, task := stagedJobFixture(t)
	a.cat.SplitUser = false
	payload := map[string]string{}
	if err := json.Unmarshal([]byte(fx.replica.JobResults.Get(task).Payload), &payload); err != nil {
		t.Fatal(err)
	}
	fromPayload := stagedSelectionFromPayload(payload)
	if fromPayload == nil || restoreMetaOf(&fromPayload.Meta) != restoreMetaOf(&staged.Meta) || restoreMetaOf(&fromPayload.Meta).Tool != "mysqldump" {
		t.Fatalf("the payload's record: %+v, the request's %+v", fromPayload, restoreMetaOf(&staged.Meta))
	}
	rec, err := fx.replica.recheckStagedArchiveBackup(newReseedProbe(fx.primary), fromPayload, fx.primary)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Dest != staged.Path || restoreMetaOf(rec) != restoreMetaOf(&staged.Meta) {
		t.Fatalf("the job's record: %+v", rec)
	}
	// a payload with no record of the request's: refused, the catalogue's record is not taken instead
	delete(payload, reseedStagedBackupMeta)
	bare := stagedSelectionFromPayload(payload)
	if _, err := fx.replica.recheckStagedArchiveBackup(newReseedProbe(fx.primary), bare, fx.primary); err == nil || !strings.Contains(err.Error(), "did not record the metadata") {
		t.Fatalf("a payload without the request's record: %v", err)
	}
	// the record changes while the job waits: refused with the payload's record too
	a.cat.SplitDump = true
	if _, err := fx.replica.recheckStagedArchiveBackup(newReseedProbe(fx.primary), fromPayload, fx.primary); err == nil || !strings.Contains(err.Error(), "splitDump false -> true") {
		t.Fatalf("a changed record: %v", err)
	}
}

func TestRecheckStagedArchiveBackup_Refusals(t *testing.T) {
	cases := []struct {
		name   string
		change func(fx *stageFixture, a *archived, s *stagedArchiveBackup)
		want   string
	}{
		{"unchanged", func(*stageFixture, *archived, *stagedArchiveBackup) {}, ""},
		{"a staged file changed", func(fx *stageFixture, a *archived, s *stagedArchiveBackup) {
			os.WriteFile(s.Path, gz(t, dumpText("binlog.000009", 7, "0-1-690", true)), 0o644)
		}, "changed since it was checked"},
		{"the staged copy is gone", func(fx *stageFixture, a *archived, s *stagedArchiveBackup) { os.RemoveAll(s.Work) }, "gone"},
		{"the work directory is not a staging directory of the source", func(fx *stageFixture, a *archived, s *stagedArchiveBackup) {
			s.Work = filepath.Join(fx.dir, "mysql-bin")
		}, "not in a staging directory"},
		{"the backup left the catalogue", func(fx *stageFixture, a *archived, s *stagedArchiveBackup) {
			fx.cluster.BackupMetaMap.Delete(int64(100))
		}, "no longer in the catalogue"},
		{"the catalogue records another snapshot", func(fx *stageFixture, a *archived, s *stagedArchiveBackup) {
			a.cat.ArchiveRefs, a.cat.ResticSnapshotID = nil, ""
			a.cat.SetArchiveSnapshot("a1", "snapOther")
		}, "no longer records snapshot"},
		{"the record's position changed", func(fx *stageFixture, a *archived, s *stagedArchiveBackup) { a.cat.BinLogFilePos++ }, "position recorded"},
		{"the record moved", func(fx *stageFixture, a *archived, s *stagedArchiveBackup) { a.cat.Dest += ".moved" }, "no longer at"},
		{"the backup is no longer complete", func(fx *stageFixture, a *archived, s *stagedArchiveBackup) { a.cat.Completed = false }, "no longer complete"},
		// what the restore reads the copy with: the request's record, or a refusal
		{"the tool changed", func(fx *stageFixture, a *archived, s *stagedArchiveBackup) { a.cat.BackupTool = "mydumper" }, "tool mysqldump -> mydumper"},
		{"the dump form changed to a splitdump", func(fx *stageFixture, a *archived, s *stagedArchiveBackup) { a.cat.SplitDump = true }, "splitDump false -> true"},
		{"the split-out accounts flag changed", func(fx *stageFixture, a *archived, s *stagedArchiveBackup) { a.cat.SplitUser = true }, "splitUser false -> true"},
		{"the compression flag changed", func(fx *stageFixture, a *archived, s *stagedArchiveBackup) { a.cat.Compressed = !a.cat.Compressed }, "compressed"},
		{"the record became encrypted", func(fx *stageFixture, a *archived, s *stagedArchiveBackup) { a.cat.Encrypted = true }, "encrypted false -> true"},
		{"the encryption format changed", func(fx *stageFixture, a *archived, s *stagedArchiveBackup) { a.cat.EncryptionAlgo = "other" }, "encryptionAlgo"},
		{"the integrity format changed", func(fx *stageFixture, a *archived, s *stagedArchiveBackup) { a.cat.IntegrityAlgo = "other" }, "integrityAlgo"},
		{"the key version changed", func(fx *stageFixture, a *archived, s *stagedArchiveBackup) { a.cat.EncryptionKeyVersion = 9 }, "encryptionKeyVersion"},
		{"the recorded size changed", func(fx *stageFixture, a *archived, s *stagedArchiveBackup) { a.cat.Size++ }, "size"},
		{"the recorded file count changed", func(fx *stageFixture, a *archived, s *stagedArchiveBackup) { a.cat.FileCount++ }, "fileCount"},
		{"the source changed", func(fx *stageFixture, a *archived, s *stagedArchiveBackup) { a.cat.Source = "other:3306" }, "no longer a backup of"},
		// not what the restore reads: a verification result, a run history, the archive refs of another archive
		{"a verification result was recorded meanwhile", func(fx *stageFixture, a *archived, s *stagedArchiveBackup) {
			a.cat.ArchiveVerification = &backupmgr.BackupVerification{Status: backupmgr.BackupVerificationFailed}
			a.cat.VerificationRuns = []backupmgr.BackupVerificationRun{{RunID: "x"}}
			a.cat.SetArchiveSnapshot("a2", "other-archive-snapshot")
		}, ""},
		{"the primary purged past the position", func(fx *stageFixture, a *archived, s *stagedArchiveBackup) {
			fx.covering.oldest, fx.covering.start, fx.covering.state = "binlog.000005", "0-1-900", "0-1-950"
		}, "no longer be served"},
		{"the primary can not be read", func(fx *stageFixture, a *archived, s *stagedArchiveBackup) {
			fx.covering.oldest, fx.covering.oldestErr = "", errors.New("connection refused")
		}, "no longer be served"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fx, a, staged, _ := stagedJobFixture(t)
			c.change(fx, a, staged)
			_, err := fx.replica.recheckStagedArchiveBackup(newReseedProbe(fx.primary), staged, fx.primary)
			if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
				t.Fatalf("got %v, want %q", err, c.want)
			}
		})
	}
	fx, _, staged, _ := stagedJobFixture(t)
	if _, err := fx.replica.recheckStagedArchiveBackup(newReseedProbe(nil), staged, nil); err == nil || !strings.Contains(err.Error(), "no primary") {
		t.Fatalf("no primary: %v", err)
	}
}

// Through the job: a refusal is the job's refusal, nothing was restored, no other backup was taken
// in its place, the replica's link was not touched, and the staged copy is removed with the job.
func TestProcessReseedLogical_StagedRefusals(t *testing.T) {
	cases := []struct {
		name   string
		change func(fx *stageFixture, a *archived, s *stagedArchiveBackup)
		want   string
	}{
		{"a staged file changed after the request", func(fx *stageFixture, a *archived, s *stagedArchiveBackup) {
			os.WriteFile(s.Path, gz(t, dumpText("binlog.000009", 7, "0-1-690", true)), 0o644)
		}, "changed since it was checked"},
		{"the staged copy is gone: not the newer backup at Dest, not another one", func(fx *stageFixture, a *archived, s *stagedArchiveBackup) { os.RemoveAll(s.Work) }, "gone"},
		{"the primary purged the position since the request", func(fx *stageFixture, a *archived, s *stagedArchiveBackup) {
			fx.covering.oldest, fx.covering.start, fx.covering.state = "binlog.000005", "0-1-900", "0-1-950"
		}, "no longer be served"},
		{"the record became a splitdump's while the job waited", func(fx *stageFixture, a *archived, s *stagedArchiveBackup) { a.cat.SplitDump = true }, "splitDump false -> true"},
		{"the record became encrypted while the job waited", func(fx *stageFixture, a *archived, s *stagedArchiveBackup) {
			a.cat.Encrypted, a.cat.EncryptionAlgo = true, "openssl"
		}, "encrypted false -> true"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fx, a, staged, task := stagedJobFixture(t)
			newerBefore := sum(t, a.dest)
			c.change(fx, a, staged)
			err := fx.replica.ProcessReseedLogical(task)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want %q", err, c.want)
			}
			if strings.Contains(err.Error(), "falling back") {
				t.Fatalf("a fallback: %v", err)
			}
			r, _ := fx.replica.reseedRefusal.Load().(reseedRefusal)
			if !r.atJob || !strings.Contains(r.desc, c.want) {
				t.Fatalf("the job's refusal must be kept as the state: %+v", r)
			}
			if len(fx.replica.reseedStoppedLinkList()) != 0 {
				t.Fatalf("the job stopped channels: %v", fx.replica.reseedStoppedLinkList())
			}
			if w := stagedWorkDirs(t, fx.dir); len(w) != 0 {
				t.Fatalf("the staged copy is removed when the job ends: %v", w)
			}
			if got := sum(t, a.dest); got != newerBefore {
				t.Fatal("the newer backup's file at Dest was modified")
			}
		})
	}
}

// The default reseed keeps its own recheck: a payload that selects a backup that is not the last of
// its source is refused by the job, staged keys or not present.
func TestProcessReseedLogical_DefaultSelectionKeepsItsRecheck(t *testing.T) {
	fx, a, staged, task := stagedJobFixture(t)
	staged.cleanup(fx.dir)
	payload, err := buildLogicalReseedPayload("mysqldump", a.dest, false, false, false, false, fx.replica.URL, logicalReseedUserRestoreAssessment{})
	if err != nil {
		t.Fatal(err)
	}
	payload, err = addLogicalReseedSelection(payload, &reseedCandidate{Server: fx.primary, Meta: a.cat, Path: a.dest})
	if err != nil {
		t.Fatal(err)
	}
	fx.replica.JobsUpdatePayloadRuntimeOnly(task, payload)
	if err := fx.replica.ProcessReseedLogical(task); err == nil || !strings.Contains(err.Error(), "last backup") {
		t.Fatalf("the default reseed's job recheck: %v", err)
	}
}

// The existing verification settings and refusals, as the explicit-id request meets them for a backup
// kept only in its archive. The switch and the level decide the automatic verification after a
// backup: they do not decide this request, which never runs a verification and records none. The
// refusals of a registered backup (a failed verification of its current file, and
// backup-verification-registered-proven) stay in front of the fetch. The last two columns are what
// this change leaves: the request goes on to the staging (one fetch) or stops at the gate (none),
// and a verification the record already holds is never replaced.
func TestReseedFromBackupID_ArchivedBackupMatrix(t *testing.T) {
	registeredAt := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	fp := backupmgr.ArtifactFingerprint{Size: 10}
	verification := func(level string, status string, art *backupmgr.ArtifactFingerprint) *backupmgr.BackupVerification {
		return &backupmgr.BackupVerification{Level: level, Status: status, EndTime: registeredAt.Add(time.Minute), Artifact: art, Error: "1062"}
	}
	integrity, restore := config.ConstBackupVerificationLevelIntegrity, config.ConstBackupVerificationLevelRestore
	cases := []struct {
		name       string
		registered bool // a discovered backup: the gate applies
		on         bool // backup-verification
		level      string
		proven     bool // backup-verification-registered-proven
		ver        *backupmgr.BackupVerification
		refused    error // the existing refusal; nil: the request goes on to the staging
	}{
		{"own backup, switch off, integrity, never verified", false, false, integrity, true, nil, nil},
		{"own backup, switch on, restore level, never verified", false, true, restore, true, nil, nil},
		{"own backup, switch on, restore level, last verification failed", false, true, restore, true, verification(restore, backupmgr.BackupVerificationFailed, &fp), nil},
		{"own backup, switch off, last verification passed", false, false, integrity, true, verification(integrity, backupmgr.BackupVerificationPassed, nil), nil},
		{"registered, proven required, never verified", true, true, restore, true, nil, ErrBackupNotProven},
		{"registered, proven required, integrity passed only", true, true, restore, true, verification(integrity, backupmgr.BackupVerificationPassed, nil), ErrBackupNotProven},
		{"registered, proven required, test restore passed on its file", true, false, integrity, true, verification(restore, backupmgr.BackupVerificationPassed, &fp), nil},
		{"registered, proven required, last verification failed", true, true, restore, true, verification(restore, backupmgr.BackupVerificationFailed, &fp), ErrBackupVerificationFailed},
		{"registered, proven not required, never verified", true, false, integrity, false, nil, nil},
		{"registered, proven not required, last verification failed", true, false, integrity, false, verification(restore, backupmgr.BackupVerificationFailed, &fp), ErrBackupVerificationFailed},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fx := newStageFixture(t)
			name := "mysqldump.sql.gz"
			if c.registered {
				name = "copy.sql.gz" // a registered copy has a name of its own, not the scheduled backup's
			}
			a := fx.addArchived(1, "mysqldump", name, "s", fx.singleDump(dumpText(stageFile, stagePos, stageGtid, true)), stageFile, stagePos, stageGtid)
			a.cat.Discovered = c.registered
			if c.registered {
				a.cat.Registration = &backupmgr.BackupRegistration{Artifact: fp, RegisteredAt: registeredAt}
			}
			a.cat.Verification = c.ver
			fx.cluster.Conf.BackupVerification, fx.cluster.Conf.BackupVerificationLevel, fx.cluster.Conf.BackupVerificationRegisteredProven = c.on, c.level, c.proven
			fx.replica.SetInReseedBackup("reseedmysqldump") // the prepare refuses once the staging is done: no replica is touched

			err := fx.cluster.ReseedFromBackupID(fx.replica, 1)
			if c.refused != nil {
				if !errors.Is(err, c.refused) || fx.archive.fetches != 0 || fx.archive.lists != 0 {
					t.Fatalf("got %v (fetches %d), want %v before any fetch", err, fx.archive.fetches, c.refused)
				}
			} else if err == nil || !strings.Contains(err.Error(), "reseeding") || fx.archive.fetches != 1 {
				t.Fatalf("got %v (fetches %d), want the staging done and the prepare refusing", err, fx.archive.fetches)
			}
			if a.cat.Verification != c.ver {
				t.Fatalf("the verification the record held was replaced: %+v", a.cat.Verification)
			}
			if len(stagedWorkDirs(t, fx.dir)) != 0 {
				t.Fatal("work directory left")
			}
		})
	}
}

// ---- encrypted artifacts: real encryption (finalizeBackupEncryption, as the backup job does), the
// product's own decryption on the fetched copy

// enableEncryption turns backup encryption on with the database root password pass.
func (fx *stageFixture) enableEncryption(pass string) {
	fx.t.Helper()
	fx.cluster.Conf.BackupEncryption = true
	fx.cluster.Conf.Secrets = config.NewSecrets(map[string]config.Secret{"db-servers-credential": {Value: "root:" + pass}})
}

// encryptedArtifact writes name as the backup job does (the staging name, then the encryption) in a
// scratch folder and returns the encrypted artifact and the metadata the encryption set.
func (fx *stageFixture) encryptedArtifact(name string, write func(staging string)) (string, *backupmgr.BackupMetadata) {
	fx.t.Helper()
	dest := filepath.Join(fx.t.TempDir(), name)
	staging := fx.cluster.prepareBackupStaging(dest)
	write(staging)
	meta := &backupmgr.BackupMetadata{Dest: staging}
	if err := fx.primary.finalizeBackupEncryption(meta, "logical"); err != nil {
		fx.t.Fatalf("finalizeBackupEncryption: %v", err)
	}
	return meta.Dest, meta
}

// addEncrypted records the encrypted backup enc (its integrity sidecar beside it) as kept only in
// snapshot snap. The record's size and file count are those of the dump before it was encrypted:
// not the encrypted file's.
func (fx *stageFixture) addEncrypted(id int64, tool, snap, enc string, em *backupmgr.BackupMetadata, file string, pos uint64, gtid string, mutate ...func(cat, rec *backupmgr.BackupMetadata)) *archived {
	fx.t.Helper()
	all := append([]func(cat, rec *backupmgr.BackupMetadata){func(cat, rec *backupmgr.BackupMetadata) {
		for _, m := range []*backupmgr.BackupMetadata{cat, rec} {
			m.Encrypted, m.EncryptionAlgo, m.IntegrityAlgo, m.EncryptionKeyVersion = true, em.EncryptionAlgo, em.IntegrityAlgo, em.EncryptionKeyVersion
			m.Size, m.FileCount = 987654, 17
			if strings.HasSuffix(enc, ".tar.enc") {
				m.SplitDump = tool == "mysqldump"
			}
		}
	}}, mutate...)
	a := fx.addArchived(id, tool, filepath.Base(enc), snap, enc, file, pos, gtid, all...)
	fx.archive.putTree(snap, backupmgr.IntegritySidecarPath(a.dest), backupmgr.IntegritySidecarPath(enc))
	return a
}

func TestStageArchivedBackup_Encrypted(t *testing.T) {
	cases := []struct {
		name  string
		build func(fx *stageFixture) *archived
		suff  string
	}{
		{"mysqldump single file", func(fx *stageFixture) *archived {
			enc, em := fx.encryptedArtifact("mysqldump.sql.gz", func(st string) { os.WriteFile(st, gz(t, dumpText(stageFile, stagePos, stageGtid, true)), 0o644) })
			return fx.addEncrypted(1, "mysqldump", "s1", enc, em, stageFile, stagePos, stageGtid)
		}, ".enc"},
		{"splitdump folder", func(fx *stageFixture) *archived {
			enc, em := fx.encryptedArtifact("splitdump", func(st string) {
				if err := os.Rename(fx.splitdump(stageFile, stagePos, stageGtid), st); err != nil {
					t.Fatal(err)
				}
			})
			return fx.addEncrypted(2, "mysqldump", "s2", enc, em, stageFile, stagePos, stageGtid)
		}, ".tar.enc"},
		{"mydumper folder", func(fx *stageFixture) *archived {
			enc, em := fx.encryptedArtifact("mydumper", func(st string) {
				if err := os.Rename(fx.mydumper("binlog.000022", 355, "0-1-679", true), st); err != nil {
					t.Fatal(err)
				}
			})
			return fx.addEncrypted(3, "mydumper", "s3", enc, em, "binlog.000022", 355, "0-1-679")
		}, ".tar.enc"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fx := newStageFixture(t)
			fx.enableEncryption("pw1")
			a := c.build(fx)
			if a.cat.Size == fx.cluster.BackupMetaMap.Get(a.cat.Id).Size && a.cat.Size != 987654 {
				t.Fatal("fixture: the record must hold the size of the dump before encryption")
			}
			s, err := fx.primary.stageArchivedBackup(a.cat)
			if err != nil {
				t.Fatalf("an encrypted backup kept only in its archive: %v", err)
			}
			defer s.cleanup(fx.dir)
			if !strings.HasSuffix(s.Path, c.suff) || !s.Meta.Encrypted {
				t.Fatalf("staged %s, encrypted flag %v", s.Path, s.Meta.Encrypted)
			}
			if _, err := os.Stat(backupmgr.IntegritySidecarPath(s.Path)); err != nil {
				t.Fatalf("the integrity sidecar is not beside the staged artifact: %v", err)
			}
			// what is signed covers the sidecar: a changed sidecar is a changed copy
			_, wanted := archiveStagePaths(&s.Meta)
			_ = wanted
			_, wantedOrig := archiveStagePaths(a.cat)
			side := filepath.Join(s.Work, backupmgr.IntegritySidecarPath(a.dest))
			before, err := stagedSignature(s.Work, wantedOrig)
			if err != nil || before != s.Signature {
				t.Fatalf("signature %q %v, recorded %q", before, err, s.Signature)
			}
			raw, _ := os.ReadFile(side)
			if err := os.WriteFile(side, append(raw, '\n'), 0o644); err != nil {
				t.Fatal(err)
			}
			if after, _ := stagedSignature(s.Work, wantedOrig); after == s.Signature {
				t.Fatal("a changed integrity sidecar left the signature unchanged")
			}
		})
	}
}

func TestStageArchivedBackup_EncryptedRefusals(t *testing.T) {
	single := func(fx *stageFixture, mutate ...func(cat, rec *backupmgr.BackupMetadata)) *archived {
		enc, em := fx.encryptedArtifact("mysqldump.sql.gz", func(st string) { os.WriteFile(st, gz(t, dumpText(stageFile, stagePos, stageGtid, true)), 0o644) })
		return fx.addEncrypted(1, "mysqldump", "s1", enc, em, stageFile, stagePos, stageGtid, mutate...)
	}
	cases := []struct {
		name  string
		build func(fx *stageFixture) *archived
		want  string // "" any refusal
	}{
		{"a changed byte of the encrypted file in the snapshot", func(fx *stageFixture) *archived {
			a := single(fx)
			snap := a.cat.ArchiveSnapshot("a1")
			p := filepath.Join(fx.archive.root(snap), a.dest)
			raw, _ := os.ReadFile(p)
			raw[len(raw)/2] ^= 0xff
			os.WriteFile(p, raw, 0o644)
			return a
		}, ""},
		{"the integrity sidecar is not in the snapshot", func(fx *stageFixture) *archived {
			a := single(fx)
			os.Remove(filepath.Join(fx.archive.root(a.cat.ArchiveSnapshot("a1")), backupmgr.IntegritySidecarPath(a.dest)))
			return a
		}, "does not hold"},
		{"the sidecar of another backup", func(fx *stageFixture) *archived {
			a := single(fx)
			other, _ := fx.encryptedArtifact("other.sql.gz", func(st string) { os.WriteFile(st, gz(t, "-- MariaDB dump 10\n-- Dump completed on x\n"), 0o644) })
			raw, _ := os.ReadFile(backupmgr.IntegritySidecarPath(other))
			fx.archive.put(a.cat.ArchiveSnapshot("a1"), backupmgr.IntegritySidecarPath(a.dest), raw)
			return a
		}, ""},
		{"a password that does not open it", func(fx *stageFixture) *archived {
			a := single(fx)
			fx.enableEncryption("another-password")
			return a
		}, ""},
		{"no database password at all", func(fx *stageFixture) *archived {
			a := single(fx)
			fx.cluster.Conf.Secrets = config.NewSecrets(map[string]config.Secret{"db-servers-credential": {Value: "root:"}})
			return a
		}, ""},
		{"the record in the snapshot says it is not encrypted", func(fx *stageFixture) *archived {
			return single(fx, func(cat, rec *backupmgr.BackupMetadata) { rec.Encrypted = false })
		}, "whether the backup is encrypted"},
		{"the record is encrypted with an algorithm this build does not read", func(fx *stageFixture) *archived {
			return single(fx, func(cat, rec *backupmgr.BackupMetadata) {
				cat.EncryptionAlgo, rec.EncryptionAlgo = "aes-gcm-v9", "aes-gcm-v9"
			})
		}, "can not read"},
		{"the encrypted dump holds another position than the record", func(fx *stageFixture) *archived {
			enc, em := fx.encryptedArtifact("mysqldump.sql.gz", func(st string) { os.WriteFile(st, gz(t, dumpText(stageFile, stagePos+1, stageGtid, true)), 0o644) })
			return fx.addEncrypted(1, "mysqldump", "s1", enc, em, stageFile, stagePos, stageGtid)
		}, "position"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fx := newStageFixture(t)
			fx.enableEncryption("pw1")
			a := c.build(fx)
			if _, err := fx.primary.stageArchivedBackup(a.cat); err == nil || c.want != "" && !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want a refusal containing %q", err, c.want)
			}
			if w := stagedWorkDirs(t, fx.dir); len(w) != 0 {
				t.Fatalf("a refused request left %v", w)
			}
		})
	}
}

// ---- a staging directory left by a job that never ran

// leftoverStage creates a staging work directory under the backup directory as a flow of this
// product leaves one: an owner file started age ago (none when purpose is ""), some fetched content.
func (fx *stageFixture) leftoverStage(age time.Duration, purpose string) string {
	fx.t.Helper()
	left, err := os.MkdirTemp(fx.dir, archiveStageWorkPrefix)
	if err != nil {
		fx.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(left, "fetched"), []byte("x"), 0o644); err != nil {
		fx.t.Fatal(err)
	}
	if purpose != "" {
		if err := writeArchiveStageOwner(left, archiveStageOwner{Schema: 1, Purpose: purpose, BackupID: 7, Snapshot: "s", Server: fx.primary.URL, Started: time.Now().Add(-age)}); err != nil {
			fx.t.Fatal(err)
		}
	}
	return left
}

func TestRemoveStaleStagedWork(t *testing.T) {
	cases := []struct {
		name      string
		age       time.Duration
		purpose   string
		inUse     string // registered in use by this process with this purpose
		reseeding bool
		removed   bool
	}{
		{"a copy fetched minutes ago belongs to a reseed that has yet to start", 10 * time.Minute, stagePurposeReseed, "", false, false},
		{"an old copy while a server is reseeding", 48 * time.Hour, stagePurposeReseed, "", true, false},
		{"an old reseed copy and no reseed: a leftover", 48 * time.Hour, stagePurposeReseed, "", false, true},
		{"an old reseed copy this process still holds is a job that never ran: a leftover", 48 * time.Hour, stagePurposeReseed, stagePurposeReseed, false, true},
		{"an old copy a running verification holds is in use, whatever its age", 48 * time.Hour, stagePurposeVerification, stagePurposeVerification, false, false},
		{"an old verification copy no verification holds (a crash)", 48 * time.Hour, stagePurposeVerification, "", false, true},
		{"an old directory without an owner file is not demonstrably ours", 48 * time.Hour, "", "", false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fx := newStageFixture(t)
			left := fx.leftoverStage(c.age, c.purpose)
			if c.inUse != "" {
				archiveStagesInUse.Store(filepath.Clean(left), c.inUse)
				t.Cleanup(func() { archiveStagesInUse.Delete(filepath.Clean(left)) })
			}
			if c.reseeding {
				fx.replica.IsReseeding = "mysqldump"
			}
			if got := fx.cluster.removeStaleStagedWork(fx.dir, left, time.Now()); got != c.removed {
				t.Fatalf("removed %v, want %v", got, c.removed)
			}
			if _, err := os.Stat(left); c.removed == (err == nil) {
				t.Fatalf("directory present after: %v, removed %v", err == nil, c.removed)
			}
		})
	}

	t.Run("only an owned staging directory directly under the backup directory goes", func(t *testing.T) {
		fx := newStageFixture(t)
		old := time.Now().Add(-72 * time.Hour)
		other := filepath.Join(fx.dir, "keep-me") // not a staging name, with a valid owner file
		os.MkdirAll(other, 0o755)
		writeArchiveStageOwner(other, archiveStageOwner{Schema: 1, Purpose: stagePurposeReseed, Started: old})
		nested := filepath.Join(fx.dir, "sub", archiveStageWorkPrefix+"x") // not directly under it
		os.MkdirAll(nested, 0o755)
		writeArchiveStageOwner(nested, archiveStageOwner{Schema: 1, Purpose: stagePurposeReseed, Started: old})
		target := t.TempDir() // a symlink to a directory elsewhere, named as a staging directory
		writeArchiveStageOwner(target, archiveStageOwner{Schema: 1, Purpose: stagePurposeReseed, Started: old})
		link := filepath.Join(fx.dir, archiveStageWorkPrefix+"link")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		for _, p := range []string{other, nested, link} {
			if fx.cluster.removeStaleStagedWork(fx.dir, p, time.Now()) {
				t.Fatalf("%s was removed", p)
			}
		}
		for _, p := range []string{other, nested, target, filepath.Join(target, archiveStageOwnerFile)} {
			if _, err := os.Lstat(p); err != nil {
				t.Fatalf("%s: %v", p, err)
			}
		}
	})
	t.Run("an owner file that is not this flow's", func(t *testing.T) {
		fx := newStageFixture(t)
		left := fx.leftoverStage(0, "")
		os.WriteFile(filepath.Join(left, archiveStageOwnerFile), []byte(`{"schema":2,"purpose":"reseed","started":"2020-01-01T00:00:00Z"}`), 0o600)
		if fx.cluster.removeStaleStagedWork(fx.dir, left, time.Now()) {
			t.Fatal("removed")
		}
	})
}

// A request finds an old leftover, removes it and stages its own copy; a recent one it refuses, and
// says whose it is. One without an owner file it never removes.
func TestStageArchivedBackup_StaleLeftoverIsReplaced(t *testing.T) {
	fx := newStageFixture(t)
	a := fx.addArchived(1, "mysqldump", "mysqldump.sql.gz", "s1", fx.singleDump(dumpText(stageFile, stagePos, stageGtid, true)), stageFile, stagePos, stageGtid)
	left := fx.leftoverStage(time.Minute, stagePurposeVerification)
	_, err := fx.primary.stageArchivedBackup(a.cat)
	if !errors.Is(err, errArchiveStageBusy) || !strings.Contains(err.Error(), "backup 7, verification") {
		t.Fatalf("a recent leftover: %v", err)
	}
	old := time.Now().Add(-48 * time.Hour)
	writeArchiveStageOwner(left, archiveStageOwner{Schema: 1, Purpose: stagePurposeVerification, BackupID: 7, Started: old})
	s, err := fx.primary.stageArchivedBackup(a.cat)
	if err != nil {
		t.Fatalf("an old leftover: %v", err)
	}
	defer s.cleanup(fx.dir)
	if _, err := os.Stat(left); err == nil {
		t.Fatal("the leftover is still there")
	}
	own, err := readArchiveStageOwner(s.Work)
	if err != nil || own.Purpose != stagePurposeReseed || own.BackupID != 1 || own.Snapshot != "s1" {
		t.Fatalf("the owner file of the new work directory: %+v %v", own, err)
	}
	if _, ok := archiveStagesInUse.Load(filepath.Clean(s.Work)); !ok {
		t.Fatal("the work directory is not registered in use")
	}
	s.cleanup(fx.dir)
	if _, ok := archiveStagesInUse.Load(filepath.Clean(s.Work)); ok {
		t.Fatal("still registered after its cleanup")
	}
	// a directory without an owner file blocks, and stays
	bare := fx.leftoverStage(72*time.Hour, "")
	if _, err := fx.primary.stageArchivedBackup(a.cat); !errors.Is(err, errArchiveStageBusy) || !strings.Contains(err.Error(), "no owner file") {
		t.Fatalf("a directory without an owner file: %v", err)
	}
	if _, err := os.Stat(bare); err != nil {
		t.Fatal(err)
	}
}
