// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

//go:build !linux

package regtest

import "errors"

// freeBytes: the room is read on Linux only; elsewhere the test is a setup failure, not a guess.
func freeBytes(path string) (uint64, error) {
	return 0, errors.New("the free space of the backup folder is read on Linux only")
}
