// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"archive/tar"
	"bytes"
	stdgzip "compress/gzip"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	pgzip "github.com/klauspost/pgzip"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/backupmgr"
	"github.com/signal18/replication-manager/utils/misc"
)

// writeArtifact writes content at path, through a standard gzip writer when gz.
func writeArtifact(t *testing.T, path string, content []byte, gz bool) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if !gz {
		if _, err := f.Write(content); err != nil {
			t.Fatal(err)
		}
		return path
	}
	zw := stdgzip.NewWriter(f)
	if _, err := zw.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

// receiverEmptyGzip writes what the gzip receiver of a physical backup leaves when its stream
// carried nothing and its writer is closed: the parallel gzip writer's empty member.
func receiverEmptyGzip(t *testing.T, path string) int64 {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	gw, err := pgzip.NewWriterLevel(f, 6)
	if err != nil {
		t.Fatal(err)
	}
	if err := gw.SetConcurrency(1<<20, 4); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	f.Close()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Size()
}

func tarOf(t *testing.T, name string, content []byte) []byte {
	t.Helper()
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0600, Size: int64(len(content))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// #2557: a backup is completed only when its artifact holds a backup of its tool. The check
// reads the head of the artifact: an empty file, the gzip container of an empty stream (what a
// receiver nothing reached leaves), a stream that is not an xbstream (mariabackup, xtrabackup)
// or not a tar (pg_basebackup), a dump or a folder without data are not backups.
func TestBackupArtifactProblem(t *testing.T) {
	dir := t.TempDir()
	xb := xbFile("ibdata1", []byte(strings.Repeat("page", 1024)))

	emptyPg := filepath.Join(dir, "pg", "mariabackup.xbtream.gz")
	os.MkdirAll(filepath.Dir(emptyPg), 0755)
	size := receiverEmptyGzip(t, emptyPg)
	t.Logf("the parallel gzip writer of the receiver leaves %d bytes for an empty stream", size)

	emptyDir := filepath.Join(dir, "mydumper-empty")
	os.MkdirAll(emptyDir, 0755)
	os.WriteFile(filepath.Join(emptyDir, "metadata"), nil, 0644)
	fullDir := filepath.Join(dir, "mydumper-full")
	os.MkdirAll(filepath.Join(fullDir, "sub"), 0755)
	os.WriteFile(filepath.Join(fullDir, "sub", "app.t.00000.sql"), []byte("INSERT INTO t VALUES (1);"), 0644)

	for _, tc := range []struct {
		name string
		meta *backupmgr.BackupMetadata
		want string // "" valid, else a part of the problem
	}{
		{"no metadata", nil, "no backup metadata"},
		{"no artifact recorded", &backupmgr.BackupMetadata{BackupTool: "mariabackup"}, "no artifact recorded"},
		{"missing artifact", &backupmgr.BackupMetadata{BackupTool: "mariabackup", Dest: filepath.Join(dir, "gone.xbtream.gz")}, "no artifact at"},
		{"zero bytes", &backupmgr.BackupMetadata{BackupTool: "mariabackup", Dest: writeArtifact(t, filepath.Join(dir, "zero", "mariabackup.xbtream.gz"), nil, false)}, "is empty (0 bytes)"},
		{"empty stream of the receiver", &backupmgr.BackupMetadata{BackupTool: "mariabackup", Dest: emptyPg}, "an empty gzip stream"},
		{"empty standard gzip", &backupmgr.BackupMetadata{BackupTool: "xtrabackup", Dest: writeArtifact(t, filepath.Join(dir, "std", "xtrabackup.xbtream.gz"), nil, true)}, "an empty gzip stream"},
		{"not an xbstream", &backupmgr.BackupMetadata{BackupTool: "mariabackup", Dest: writeArtifact(t, filepath.Join(dir, "rnd", "mariabackup.xbtream.gz"), []byte("ERROR: the stream was refused"), true)}, "is not an xbstream"},
		{"xbstream compressed", &backupmgr.BackupMetadata{BackupTool: "mariabackup", Dest: writeArtifact(t, filepath.Join(dir, "ok", "mariabackup.xbtream.gz"), xb, true)}, ""},
		{"xbstream plain", &backupmgr.BackupMetadata{BackupTool: "xtrabackup", Dest: writeArtifact(t, filepath.Join(dir, "ok", "xtrabackup.xbtream"), xb, false)}, ""},
		{"xbstream in encryption staging", &backupmgr.BackupMetadata{BackupTool: "mariabackup", Dest: writeArtifact(t, filepath.Join(dir, "stg", "mariabackup.xbtream.gz"+partialSuffixForCleanup), xb, true)}, ""},
		{"a name .gz that is no gzip", &backupmgr.BackupMetadata{BackupTool: "mariabackup", Dest: writeArtifact(t, filepath.Join(dir, "bad", "mariabackup.xbtream.gz"), xb, false)}, "cannot be read"},
		{"pg_basebackup tar", &backupmgr.BackupMetadata{BackupTool: string(config.ConstTaskPgBaseBackup), Dest: writeArtifact(t, filepath.Join(dir, "pg1", "pgbasebackup.tar.gz"), tarOf(t, "PG_VERSION", []byte("17\n")), true)}, ""},
		{"pg_basebackup not a tar", &backupmgr.BackupMetadata{BackupTool: string(config.ConstTaskPgBaseBackup), Dest: writeArtifact(t, filepath.Join(dir, "pg2", "pgbasebackup.tar.gz"), []byte("pg_basebackup: error: connection refused"), true)}, "is not a tar"},
		{"mysqldump empty", &backupmgr.BackupMetadata{BackupTool: "mysqldump", Dest: writeArtifact(t, filepath.Join(dir, "md1", "mysqldump.sql.gz"), nil, true)}, "holds no data"},
		{"mysqldump", &backupmgr.BackupMetadata{BackupTool: "mysqldump", Dest: writeArtifact(t, filepath.Join(dir, "md2", "mysqldump.sql.gz"), []byte(validationDump), true)}, ""},
		{"folder without data", &backupmgr.BackupMetadata{BackupTool: "mydumper", Dest: emptyDir}, "holds no file with data"},
		{"folder with data", &backupmgr.BackupMetadata{BackupTool: "mydumper", Dest: fullDir}, ""},
		{"encrypted, not read", &backupmgr.BackupMetadata{BackupTool: "mariabackup", Encrypted: true, Dest: writeArtifact(t, filepath.Join(dir, "enc", "mariabackup.xbtream.gz.enc"), []byte("Salted__ciphertext"), false)}, ""},
		{"encrypted empty", &backupmgr.BackupMetadata{BackupTool: "mariabackup", Encrypted: true, Dest: writeArtifact(t, filepath.Join(dir, "enc0", "mariabackup.xbtream.gz.enc"), nil, false)}, "is empty (0 bytes)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := backupArtifactProblem(tc.meta)
			if tc.want == "" && got != "" {
				t.Fatalf("a backup of its tool is refused: %s", got)
			}
			if tc.want != "" && !strings.Contains(got, tc.want) {
				t.Fatalf("problem %q, want it to say %q", got, tc.want)
			}
		})
	}
}

// A logical backup whose tool ended well is completed, with its cookie, only when its artifact
// holds a dump; otherwise it fails with an end time and why, and no cookie offers it.
func TestCompleteLogicalBackup(t *testing.T) {
	_, server := newTestRuntimeOnlyClusterServer(t, "completion", "db1", "3306")
	dir := t.TempDir()

	empty := &backupmgr.BackupMetadata{BackupTool: "mysqldump", StartTime: time.Now(), Dest: writeArtifact(t, filepath.Join(dir, "a", "mysqldump.sql.gz"), nil, true)}
	err := server.completeLogicalBackup(empty, config.ConstBackupLogicalTypeMysqldump)
	if err == nil || !strings.Contains(err.Error(), "holds no data") {
		t.Fatalf("an empty dump must fail and say why, got %v", err)
	}
	if empty.Completed || empty.EndTime.IsZero() || !strings.Contains(empty.Error, "holds no data") {
		t.Fatalf("the failed dump must end, not completed, with its reason: %+v", empty)
	}
	if server.HasBackupMysqldumpCookie() {
		t.Fatal("an empty dump must not get the cookie that offers it to a reseed")
	}

	good := &backupmgr.BackupMetadata{BackupTool: "mysqldump", StartTime: time.Now(), Dest: writeArtifact(t, filepath.Join(dir, "b", "mysqldump.sql.gz"), []byte(validationDump), true)}
	if err := server.completeLogicalBackup(good, config.ConstBackupLogicalTypeMysqldump); err != nil {
		t.Fatalf("a dump with data: %v", err)
	}
	if !good.Completed || good.EndTime.IsZero() || good.Error != "" || good.Size == 0 || !server.HasBackupMysqldumpCookie() {
		t.Fatalf("a dump with data is completed, sized, with its cookie: %+v", good)
	}
}

// A run that returns before its end was recorded (an error before its tool ran) ends failed:
// an end time, why, WARN0366's source; an ended run is left as it is.
func TestEndUnfinishedBackupRun(t *testing.T) {
	cl, server := newTestRuntimeOnlyClusterServer(t, "completion", "db1", "3306")
	cl.BackupMetaMap = backupmgr.NewBackupMetaMap()
	start := time.Now().Add(-4 * time.Second)
	pending := &backupmgr.BackupMetadata{Id: 1, BackupTool: "mysqldump", BackupMethod: backupmgr.BackupMethodLogical, StartTime: start, Source: server.URL}
	server.endUnfinishedBackupRun(pending, errors.New("mysqldump: the users dump failed"))
	if pending.Completed || pending.EndTime.IsZero() || !strings.Contains(pending.Error, "the users dump failed") {
		t.Fatalf("the run must end failed with why: %+v", pending)
	}
	got := server.LastFailedBackup()
	if got == nil || got.Task != "mysqldump" || !strings.Contains(got.Result, "the users dump failed") || got.Start != start.Unix() {
		t.Fatalf("WARN0366 must report the run: %+v", got)
	}
	if text := failedBackupText(server, got); !strings.Contains(text, "the users dump failed") || !strings.Contains(text, "mysqldump backup started") {
		t.Fatalf("WARN0366 text %q", text)
	}

	ended := &backupmgr.BackupMetadata{Id: 2, BackupTool: "mysqldump", StartTime: start, EndTime: start.Add(time.Second), Completed: true}
	server.endUnfinishedBackupRun(ended, errors.New("late"))
	if !ended.Completed || ended.Error != "" {
		t.Fatalf("an ended run is not touched: %+v", ended)
	}
}

// WARN0366 reports a physical run that ended without a valid artifact as it reports a failed
// logical job; a backup of the server completed after it closes it.
func TestLastFailedBackupPhysicalRun(t *testing.T) {
	cl, server := newTestRuntimeOnlyClusterServer(t, "completion", "db1", "3306")
	cl.BackupMetaMap = backupmgr.NewBackupMetaMap()
	cl.DiskStatManager = misc.NewDiskStatManager()
	if server.LastFailedBackup() != nil {
		t.Fatal("nothing failed")
	}
	dest := writeArtifact(t, filepath.Join(t.TempDir(), "mariabackup.xbtream.gz"), nil, true)
	start := time.Now().Add(-time.Hour)
	meta := &backupmgr.BackupMetadata{Id: start.Unix(), BackupTool: "mariabackup", BackupMethod: backupmgr.BackupMethodPhysical, StartTime: start, Dest: dest, Source: server.URL}
	server.markBackupRunFailed(meta, backupArtifactProblem(meta))
	server.backupMetaMutex.Lock()
	server.endFailedBackupRunLocked(meta, false)
	server.backupMetaMutex.Unlock()

	got := server.LastFailedBackup()
	if got == nil || got.Task != "mariabackup" || !strings.Contains(got.Result, "an empty gzip stream") {
		t.Fatalf("the failed physical run must be WARN0366's: %+v", got)
	}
	open := false
	for _, st := range cl.StateMachine.GetOpenStates() {
		open = open || (st.ErrKey == "WARN0115" && strings.Contains(st.ErrDesc, server.URL))
	}
	if !open {
		t.Fatal("WARN0115, the alert of a failed physical backup, names the server")
	}
	// an older completed backup does not close it, a later one does
	cl.BackupMetaMap.Set(1, &backupmgr.BackupMetadata{Id: 1, Source: server.URL, BackupTool: "mysqldump", Completed: true, EndTime: start.Add(-time.Hour)})
	if server.LastFailedBackup() == nil {
		t.Fatal("a backup completed before the failure does not close it")
	}
	cl.BackupMetaMap.Set(2, &backupmgr.BackupMetadata{Id: 2, Source: server.URL, BackupTool: "mariabackup", Completed: true, EndTime: time.Now().Add(time.Minute)})
	if got := server.LastFailedBackup(); got != nil {
		t.Fatalf("a backup completed after the failure closes it: %+v", got)
	}
}

// The cookie of a failed run's tool goes when the run wrote over the artifact it vouched for:
// without backup-keep-until-valid, the artifact changed since the run started or gone. An
// artifact the run did not touch keeps it; a rollback keeps it.
func TestRemoveOverwrittenBackupCookie(t *testing.T) {
	cl, server := newTestRuntimeOnlyClusterServer(t, "completion", "db1", "3306")
	dir := t.TempDir()
	dest := writeArtifact(t, filepath.Join(dir, "mariabackup.xbtream.gz"), physicalReceiverPayload(), true)
	old := time.Now().Add(-time.Hour)
	os.Chtimes(dest, old, old)

	meta := &backupmgr.BackupMetadata{BackupTool: "mariabackup", StartTime: time.Now().Add(-time.Minute), Dest: dest}
	server.SetBackupPhysicalCookie("mariabackup")
	server.removeOverwrittenBackupCookie(meta)
	if !server.HasBackupMariabackupCookie() {
		t.Fatal("the artifact predates the run: its cookie stays, it is still the previous backup")
	}

	os.Chtimes(dest, time.Now(), time.Now())
	cl.Conf.BackupKeepUntilValid = true
	server.removeOverwrittenBackupCookie(meta)
	if !server.HasBackupMariabackupCookie() {
		t.Fatal("backup-keep-until-valid gives the previous backup back: its cookie stays")
	}

	cl.Conf.BackupKeepUntilValid = false
	server.removeOverwrittenBackupCookie(meta)
	if server.HasBackupMariabackupCookie() || server.HasBackupPhysicalCookie() {
		t.Fatal("the run wrote over the artifact: the cookie must not offer it any more")
	}

	server.SetBackupPhysicalCookie("mariabackup")
	meta.Dest = filepath.Join(dir, "gone.xbtream.gz") + partialSuffixForCleanup
	server.removeOverwrittenBackupCookie(meta)
	if server.HasBackupMariabackupCookie() {
		t.Fatal("no artifact in place: the cookie points to nothing")
	}
}

// A run whose artifact is gone (a failed dump, a staging discarded) ends with an end time and
// its reason, never pending in the catalogue, whatever its job reported.
func TestWriteBackupMetadataEndsRunWithoutArtifact(t *testing.T) {
	cl, server := newTestClusterServer(t)
	cl.DiskStatManager = misc.NewDiskStatManager()
	cl.VersionsMap = config.NewVersionsMap() // the end of the run checks the tool's version
	server.Datadir = t.TempDir()
	server.JobResults = config.NewTasksMap()
	server.JobResults.Set("mysqldump", &config.Task{Task: "mysqldump", State: JobStateErrorExec, Done: 1, Result: "mysqldump: Got error: 2013: Lost connection"})
	meta := &backupmgr.BackupMetadata{Id: 7, BackupTool: "mysqldump", BackupMethod: backupmgr.BackupMethodLogical, StartTime: time.Now().Add(-4 * time.Second),
		Dest: filepath.Join(t.TempDir(), "mysqldump.sql.gz"), Source: server.URL}
	server.LastBackupMeta.Logical = meta
	cl.BackupMetaMap.Set(meta.Id, meta)

	done := make(chan struct{})
	go func() {
		server.WriteBackupMetadata(backupmgr.BackupMethodLogical)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the end of the run waited")
	}
	if meta.EndTime.IsZero() || meta.Completed || !strings.Contains(meta.Error, "Lost connection") {
		t.Fatalf("a run without artifact must end failed with its reason: %+v", meta)
	}
	if got := server.LastFailedBackup(); got == nil || !strings.Contains(got.Result, "Lost connection") {
		t.Fatalf("WARN0366 reports it: %+v", got)
	}
}
