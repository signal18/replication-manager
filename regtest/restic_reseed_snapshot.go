// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package regtest

import (
	"time"

	clusterpkg "github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/utils/backupmgr"
)

// waitResticSnapshot waits for run, the metadata of the backup the test just started on server, to
// hold its snapshot in the cluster's attached archive, and returns it ("" after timeout). The
// snapshot is read as the product reads it (ArchiveSnapshot of the attached archive, #2091): with an
// archive attached it is recorded in the backup's archive refs only, and ResticSnapshotID stays
// empty. It is read under the server's backup metadata lock (GetBackupArchiveSnapshot), which the
// restic callback holds while it records the snapshot.
// Waiting on the run itself, not on the server's last backup, keeps a snapshot of an earlier
// backup out: a failed backup reverts the server's last backup to the previous one.
func waitResticSnapshot(cl *clusterpkg.Cluster, server *clusterpkg.ServerMonitor, run *backupmgr.BackupMetadata, timeout time.Duration) string {
	deadline := time.Now().Add(timeout)
	for {
		if id := server.GetBackupArchiveSnapshot(run, cl.Conf.AttachedArchive()); id != "" {
			return id
		}
		if !time.Now().Before(deadline) {
			return ""
		}
		time.Sleep(2 * time.Second)
	}
}
