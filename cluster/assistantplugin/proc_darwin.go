// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

//go:build darwin

package assistantplugin

// oomFirst: macOS has no OOM score; the memory cap of the supervisor still applies where the
// resident size is known.
func oomFirst(pid int) error { return nil }

// residentBytes: not read on macOS (no /proc): the cap is not enforced there, the timeout is.
func residentBytes(pid int) int64 { return 0 }
