// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.
package cdc

import "testing"

// A load window is sized by its count: with the spool (parts of a gigabyte, mapped files) its bytes
// are bounded by half the spool's bound and half the free space above the reserve, so 16 parts of a
// gigabyte make one window (four did at 4 GB, 08/12); without a spool, parts in memory, 4 GB.
func TestLoadWindowBytes(t *testing.T) {
	saveDir, saveMax, saveFree := spoolDir, spoolMaxMB, spoolFree
	defer func() { spoolDir, spoolMaxMB, spoolFree = saveDir, saveMax, saveFree }()

	spoolDir = ""
	if loadWindowBytes() != loadWindowBytesMax {
		t.Fatal("no spool: the parts in memory, 4 GB")
	}
	// a spool without spool_max_mb (a TOML that omits it): the filesystem's room, 32 GB at most
	spoolDir, spoolMaxMB = t.TempDir(), 0
	spoolFree = func(string) (int64, int64, error) { return 6 << 40, 6 << 40, nil }
	if got := loadWindowBytes(); got != loadWindowSpoolDefault {
		t.Fatalf("spool without spool_max_mb: %d MB, want 32 GB", got>>20)
	}
	spoolDir, spoolMaxMB = t.TempDir(), 64<<10
	spoolFree = func(string) (int64, int64, error) { return 6 << 40, 6 << 40, nil }
	if got := loadWindowBytes(); got != 32<<30 || got/(1<<30) < 16 {
		t.Fatalf("spool of 64 GB on a large filesystem: %d MB, want 32 GB (16 parts of a gigabyte)", got>>20)
	}
	// little free space above the reserve: the window shrinks with it, never under 4 GB
	spoolFree = func(string) (int64, int64, error) { return 20 << 30, 100 << 30, nil }
	if got := loadWindowBytes(); got != 5<<30 {
		t.Fatalf("20 GB free, reserve 10 GB: %d MB, want 5 GB", got>>20)
	}
	spoolFree = func(string) (int64, int64, error) { return 11 << 30, 100 << 30, nil }
	if got := loadWindowBytes(); got != loadWindowBytesMax {
		t.Fatalf("almost no room: %d MB, want the 4 GB floor (the spool's own bound stops the build)", got>>20)
	}
}
