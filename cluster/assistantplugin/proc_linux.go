// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

//go:build linux

package assistantplugin

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// oomFirst writes oom_score_adj 1000: under memory pressure the kernel kills the assistant before
// replication-manager (raising the score needs no privilege).
func oomFirst(pid int) error {
	if err := os.WriteFile(fmt.Sprintf("/proc/%d/oom_score_adj", pid), []byte("1000"), 0); err != nil {
		return fmt.Errorf("oom_score_adj 1000: %w", err)
	}
	return nil
}

// residentBytes is VmRSS of /proc/<pid>/status, 0 when unreadable.
func residentBytes(pid int) int64 {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return 0
	}
	for _, l := range strings.Split(string(b), "\n") {
		if !strings.HasPrefix(l, "VmRSS:") {
			continue
		}
		f := strings.Fields(strings.TrimPrefix(l, "VmRSS:"))
		if len(f) == 0 {
			return 0
		}
		kb, _ := strconv.ParseInt(f[0], 10, 64)
		return kb * 1024
	}
	return 0
}
