// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"testing"

	"github.com/signal18/replication-manager/utils/backupmgr"
)

// A restore finds the source's binlog state recorded with the physical backup it restored, by the
// backup's GTID, the latest such backup; none recorded (an older backup): "".
func TestRecordedGTIDBinlogState(t *testing.T) {
	c := &Cluster{BackupMetaMap: backupmgr.NewBackupMetaMap()}
	c.BackupMetaMap.Set(1, &backupmgr.BackupMetadata{Id: 1, BackupMethod: backupmgr.BackupMethodPhysical, BinLogGtid: "1-22-64604", GTIDBinlogState: "1-11-64590,1-22-64600"})
	c.BackupMetaMap.Set(2, &backupmgr.BackupMetadata{Id: 2, BackupMethod: backupmgr.BackupMethodLogical, BinLogGtid: "1-22-64604", GTIDBinlogState: "logical"})
	c.BackupMetaMap.Set(3, &backupmgr.BackupMetadata{Id: 3, BackupMethod: backupmgr.BackupMethodPhysical, BinLogGtid: "1-22-70000"})
	if got := c.recordedGTIDBinlogState("1-22-64604"); got != "1-11-64590,1-22-64600" {
		t.Fatalf("got %q", got)
	}
	if got := c.recordedGTIDBinlogState("1-22-70000"); got != "" {
		t.Fatalf("a backup without a recorded state: %q", got)
	}
	if got := c.recordedGTIDBinlogState(""); got != "" {
		t.Fatalf("no GTID: %q", got)
	}
}
