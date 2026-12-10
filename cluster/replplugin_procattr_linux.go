// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

//go:build linux

package cluster

import "syscall"

// replPluginSysProcAttr: a plugin process in its own process group (a signal to repman's group
// never reaches it half-way), ended by SIGTERM when repman dies (its parent-death signal): a repman
// killed (kill -9, an OOM) no longer leaves its plugins running beside the next one's.
func replPluginSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGTERM}
}

// replPluginProcRoot: where the processes are listed (reapReplPluginProcs).
const replPluginProcRoot = "/proc"
