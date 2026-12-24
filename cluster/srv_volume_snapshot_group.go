// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"os/exec"

	"github.com/signal18/replication-manager/plugins/orchestrators"
)

// snapshotCmdOwnGroup runs cmd in a process group of its own, killed whole at its deadline:
// a zfs rollback or an lvconvert started by the snapshot helper, or the children of the alert
// script, stop with it, not only the process started (orchestrators.OwnProcessGroup, the one
// the scripts of the orchestrator contract and of the actions run in; nothing on a system
// without process groups).
func snapshotCmdOwnGroup(cmd *exec.Cmd) { orchestrators.OwnProcessGroup(cmd) }
