package cluster

import (
	"strings"
	"testing"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/backupmgr"
)

// GH-2044: the server's last logical backup decides WARN0366 (config domain): a failed
// one opens it, a later one ended OK closes it, other jobs (a reseed) do not count.
func TestLastFailedLogicalBackup(t *testing.T) {
	s := &ServerMonitor{URL: "db2:3306", JobResults: config.NewTasksMap()}
	if s.LastFailedLogicalBackup() != nil {
		t.Fatal("no backup ran: nothing")
	}
	s.JobResults.Set("mysqldump", &config.Task{Task: "mysqldump", Done: 1, State: 5, End: 100, Result: "mysqldump: exit status 2 | stderr: Column count of mysql.proc is wrong"})
	if got := s.LastFailedLogicalBackup(); got == nil || got.Task != "mysqldump" {
		t.Fatalf("the last logical backup failed: %+v", got)
	}
	s.JobResults.Set("direct", &config.Task{Task: "direct", Done: 1, State: 4, End: 200, Result: "Reseed done"})
	if s.LastFailedLogicalBackup() == nil {
		t.Fatal("a reseed is not a logical backup of the server: still failed")
	}
	s.JobResults.Set("mydumper", &config.Task{Task: "mydumper", Done: 1, State: 3, End: 300, Result: "Backup completed"})
	if got := s.LastFailedLogicalBackup(); got != nil {
		t.Fatalf("a later logical backup ended OK: %+v", got)
	}
	s.JobResults.Set("mysqldump", &config.Task{Task: "mysqldump", Done: 0, State: 2, End: 0})
	if got := s.LastFailedLogicalBackup(); got != nil {
		t.Fatalf("a running backup does not reopen it: %+v", got)
	}
}

// #2113: a logical backup replication-manager took itself is in the catalogue, not in the
// jobs table: completed after the failed job, it closes WARN0366, logical or physical; older, another server's or
// an incomplete one does not.
func TestLastFailedLogicalBackupCatalogue(t *testing.T) {
	cl := newEventLogTestCluster(t, 1)
	cl.BackupMetaMap = backupmgr.NewBackupMetaMap()
	s := &ServerMonitor{URL: "db1:3306", JobResults: config.NewTasksMap(), ClusterGroup: cl}
	s.JobResults.Set("mysqldump", &config.Task{Task: "mysqldump", Done: 1, State: 5, End: 1000, Result: "mysqldump: exit status 2"})
	s.JobResults.Set("mydumper", &config.Task{Task: "mydumper", Done: 0, State: 0}) // never run
	cl.BackupMetaMap.Set(1, &backupmgr.BackupMetadata{Id: 1, Source: "db1:3306", BackupMethod: backupmgr.BackupMethodLogical, Completed: true, EndTime: time.Unix(900, 0)})
	cl.BackupMetaMap.Set(2, &backupmgr.BackupMetadata{Id: 2, Source: "db2:3306", BackupMethod: backupmgr.BackupMethodLogical, Completed: true, EndTime: time.Unix(2000, 0)})
	cl.BackupMetaMap.Set(4, &backupmgr.BackupMetadata{Id: 4, Source: "db1:3306", BackupMethod: backupmgr.BackupMethodLogical, Completed: false, EndTime: time.Unix(2000, 0)})
	if s.LastFailedLogicalBackup() == nil {
		t.Fatal("older, another server's or not completed: the failure stands")
	}
	cl.BackupMetaMap.Set(5, &backupmgr.BackupMetadata{Id: 5, Source: "db1:3306", BackupMethod: backupmgr.BackupMethodLogical, Completed: true, EndTime: time.Unix(1500, 0)})
	if got := s.LastFailedLogicalBackup(); got != nil {
		t.Fatalf("a completed logical backup after the failure closes it: %+v", got)
	}
}

// A completed physical backup of the server after the failure closes it too: the server
// has a good backup again.
func TestLastFailedLogicalBackupClosedByPhysical(t *testing.T) {
	cl := newEventLogTestCluster(t, 1)
	cl.BackupMetaMap = backupmgr.NewBackupMetaMap()
	s := &ServerMonitor{URL: "db1:3306", JobResults: config.NewTasksMap(), ClusterGroup: cl}
	s.JobResults.Set("mysqldump", &config.Task{Task: "mysqldump", Done: 1, State: 5, Start: 1000, End: 1000, Result: "mysqldump canceled: context deadline exceeded"})
	cl.BackupMetaMap.Set(1, &backupmgr.BackupMetadata{Id: 1, Source: "db1:3306", BackupTool: "mysqldump", BackupMethod: backupmgr.BackupMethodLogical, Completed: true, EndTime: time.Unix(991, 0)})
	got := s.LastFailedLogicalBackup()
	if got == nil {
		t.Fatal("the good dump ended before the failed one: the failure stands")
	}
	text := failedBackupText(s, got)
	for _, want := range []string{"mysqldump backup started 1970-01-01 00:16:40 UTC stopped after 0s", "context deadline exceeded", "its last completed backup is the mysqldump of db1:3306 that ended 1970-01-01 00:16 UTC"} {
		if !strings.Contains(text, want) {
			t.Fatalf("WARN0366 %q lacks %q", text, want)
		}
	}
	cl.BackupMetaMap.Set(2, &backupmgr.BackupMetadata{Id: 2, Source: "db1:3306", BackupMethod: backupmgr.BackupMethodPhysical, Completed: true, EndTime: time.Unix(2000, 0)})
	if got := s.LastFailedLogicalBackup(); got != nil {
		t.Fatalf("a completed physical backup after the failure closes it: %+v", got)
	}
}

// WARN0367: restorable is a completed backup of any server newer than the binary log
// retention; any completed one when the primary never purges.
func TestNoRestorableBackupText(t *testing.T) {
	cl, m := readinessCluster(t) // primary with a 7-day binary log retention
	cl.BackupMetaMap = backupmgr.NewBackupMetaMap()
	if text := cl.noRestorableBackupText(); !strings.Contains(text, "no completed backup in the catalogue") {
		t.Fatalf("no backup: %q", text)
	}
	cl.BackupMetaMap.Set(1, &backupmgr.BackupMetadata{Id: 1, Source: "db2:3306", BackupTool: "mysqldump", Completed: false, EndTime: time.Now()})
	if text := cl.noRestorableBackupText(); text == "" {
		t.Fatal("an incomplete backup is no backup")
	}
	cl.BackupMetaMap.Set(2, &backupmgr.BackupMetadata{Id: 2, Source: "db2:3306", BackupTool: "mysqldump", Completed: true, EndTime: time.Now().Add(-240 * time.Hour)})
	if text := cl.noRestorableBackupText(); !strings.Contains(text, "the mysqldump of db2:3306") || !strings.Contains(text, "older than the binary log retention") {
		t.Fatalf("10 days old, 7-day retention: %q", text)
	}
	cl.BackupMetaMap.Set(3, &backupmgr.BackupMetadata{Id: 3, Source: "db2:3306", BackupTool: "mariabackup", Completed: true, EndTime: time.Now().Add(-time.Hour)})
	if text := cl.noRestorableBackupText(); text != "" {
		t.Fatalf("a replica's physical backup of an hour ago restores: %q", text)
	}
	m.Variables.Set("BINLOG_EXPIRE_LOGS_SECONDS", "0")
	cl.BackupMetaMap.Delete(3)
	if text := cl.noRestorableBackupText(); text != "" {
		t.Fatalf("the primary never purges: any completed backup restores, got %q", text)
	}
}
