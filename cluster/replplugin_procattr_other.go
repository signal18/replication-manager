// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

//go:build !linux

package cluster

import "syscall"

// replPluginSysProcAttr: its own process group (no parent-death signal outside Linux).
func replPluginSysProcAttr() *syscall.SysProcAttr { return &syscall.SysProcAttr{Setpgid: true} }

// replPluginProcRoot: no /proc to list outside Linux: nothing is reaped there.
const replPluginProcRoot = ""
