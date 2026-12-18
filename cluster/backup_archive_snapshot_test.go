package cluster

import (
	"testing"
	"time"

	"github.com/signal18/replication-manager/utils/backupmgr"
)

// GetBackupArchiveSnapshot reads the snapshot the restic callback records
// (UpdateBackupMetadataWithRestic, under backupMetaMutex) while it runs, on the backup it is given,
// not on the server's last backup. Under -race a read without the lock is reported (#2608).
func TestGetBackupArchiveSnapshotWithResticWriter(t *testing.T) {
	for _, c := range []struct{ name, archive string }{
		{"attached archive", "archive-local-1"},
		{"no archive", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			cl, server := newStagingTestServer(t)
			cl.Conf.BackupArchiveName = c.archive
			// the server's last backup holds a snapshot of its own: never the one the run reads
			latest := &backupmgr.BackupMetadata{Id: 1, BackupMethod: backupmgr.BackupMethodPhysical, Source: server.URL}
			latest.SetArchiveSnapshot(c.archive, "1a7e57aa")
			server.LastBackupMeta.Physical = latest
			run := &backupmgr.BackupMetadata{Id: 2, BackupMethod: backupmgr.BackupMethodPhysical, Source: server.URL}
			if got := server.GetBackupArchiveSnapshot(run, cl.Conf.AttachedArchive()); got != "" {
				t.Fatalf("run read %q before its snapshot was recorded: the server's last backup was read", got)
			}

			done := make(chan struct{})
			go func() {
				defer close(done)
				time.Sleep(20 * time.Millisecond)
				server.UpdateBackupMetadataWithRestic(backupmgr.BackupMethodPhysical, run, "961a8c6a")
			}()
			got := ""
			for deadline := time.Now().Add(5 * time.Second); got == "" && time.Now().Before(deadline); time.Sleep(time.Millisecond) {
				got = server.GetBackupArchiveSnapshot(run, cl.Conf.AttachedArchive())
			}
			<-done

			if got != "961a8c6a" {
				t.Fatalf("run read %q, want the snapshot recorded for it", got)
			}
			if got := server.GetBackupArchiveSnapshot(latest, cl.Conf.AttachedArchive()); got != "1a7e57aa" {
				t.Fatalf("last backup read %q, want its own snapshot", got)
			}
			// as recorded (#2091): in the archive refs only with an archive attached, else in the
			// legacy field only
			if c.archive != "" && (run.ResticSnapshotID != "" || run.ArchiveRefs[c.archive] != "961a8c6a") {
				t.Fatalf("attached archive: ResticSnapshotID %q, ArchiveRefs %v", run.ResticSnapshotID, run.ArchiveRefs)
			}
			if c.archive == "" && (run.ResticSnapshotID != "961a8c6a" || run.ArchiveRefs != nil) {
				t.Fatalf("no archive: ResticSnapshotID %q, ArchiveRefs %v", run.ResticSnapshotID, run.ArchiveRefs)
			}
		})
	}
}

// GetBackupArchiveSnapshot reads as ArchiveSnapshot does: a backup recorded before the archive
// list reads its snapshot as the one of any archive, a glued one only in its archive; no backup
// reads none.
func TestGetBackupArchiveSnapshotSelection(t *testing.T) {
	_, server := newStagingTestServer(t)
	legacy := &backupmgr.BackupMetadata{Id: 3, ResticSnapshotID: " 0ld5na95 "}
	for _, archive := range []string{"archive-local-1", ""} {
		if got := server.GetBackupArchiveSnapshot(legacy, archive); got != "0ld5na95" {
			t.Errorf("legacy backup in %q: %q, want 0ld5na95", archive, got)
		}
	}
	glued := &backupmgr.BackupMetadata{Id: 4}
	glued.SetArchiveSnapshot("archive-local-1", "9a1ed000")
	if got := server.GetBackupArchiveSnapshot(glued, "archive-local-1"); got != "9a1ed000" {
		t.Errorf("glued backup in its archive: %q, want 9a1ed000", got)
	}
	if got := server.GetBackupArchiveSnapshot(glued, "archive-s3"); got != "" {
		t.Errorf("glued backup in another archive: %q, want none", got)
	}
	if got := server.GetBackupArchiveSnapshot(nil, "archive-local-1"); got != "" {
		t.Errorf("no backup: %q, want none", got)
	}
}
