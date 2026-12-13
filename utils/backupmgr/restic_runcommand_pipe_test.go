package backupmgr

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
)

// fakeRestic writes an executable shell script standing for the restic binary.
func fakeRestic(t *testing.T, script string) *ResticManager {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "restic")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"+script+"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	repo := NewResticRepo(bin, nil, 0)
	repo.PauseWorker()
	t.Cleanup(repo.ShutdownWorker)
	return repo
}

// runWithin runs fn and fails the test when it has not returned within d.
func runWithin(t *testing.T, d time.Duration, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); fn() }()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s did not return within %v: the restic task queue would be frozen (#2537)", what, d)
	}
}

// TestRunCommandOutputLineOver64KB: "restic snapshots --json" prints its list as one JSON line.
// Over 64 KB the bufio.Scanner stopped reading stdout, restic blocked on the full pipe and
// RunCommand waited forever (#2537). The line must come back whole, and RunCommand return.
func TestRunCommandOutputLineOver64KB(t *testing.T) {
	// 400 KB on one line, written after a short stderr line, then stderr again: the stderr
	// reader is left waiting if stdout is not read to its end.
	repo := fakeRestic(t, `echo starting >&2
head -c 409600 /dev/zero | tr '\0' 'a'
echo
echo done >&2`)
	var stdout, stderr []byte
	var err error
	runWithin(t, 30*time.Second, "RunCommand", func() {
		stdout, stderr, err = repo.RunCommand([]string{"snapshots", "--json"}, logrus.DebugLevel, true)
	})
	if err != nil {
		t.Fatalf("RunCommand: %v (stderr %q)", err, stderr)
	}
	if got := strings.TrimRight(string(stdout), "\n"); len(got) != 409600 || strings.Trim(got, "a") != "" {
		t.Fatalf("stdout not captured whole: %d bytes", len(got))
	}
	if !strings.Contains(string(stderr), "starting") || !strings.Contains(string(stderr), "done") {
		t.Fatalf("stderr %q", stderr)
	}
}

// TestFetchRepoSnapshotListOver64KB: a real restic repository whose "snapshots --json" line is
// over 64 KB. FetchRepo must return and list every snapshot (#2537: the archive queue froze
// there). By default a few snapshots with long tags make the line long; with
// REPMAN_TEST_RESTIC_SNAPSHOTS=<n> the test makes n tiny snapshots instead, the shape of a
// real archive (a few hundred).
func TestFetchRepoSnapshotListOver64KB(t *testing.T) {
	repo, _, _, dataDir := newResticRepo(t, true)
	count, tags := 12, []string{strings.Repeat("t", 2048), strings.Repeat("u", 2048), strings.Repeat("v", 2048)}
	if n, err := strconv.Atoi(os.Getenv("REPMAN_TEST_RESTIC_SNAPSHOTS")); err == nil && n > 0 {
		count, tags = n, []string{"tiny"}
	}
	for i := 1; i < count; i++ { // newResticRepo made the first one
		if err := os.WriteFile(filepath.Join(dataDir, "file.txt"), []byte(strconv.Itoa(i)), 0644); err != nil {
			t.Fatal(err)
		}
		if _, err := repo.Backup(dataDir, tags); err != nil {
			t.Fatalf("backup %d: %v", i, err)
		}
	}
	var out []byte
	var err error
	runWithin(t, 2*time.Minute, "RunCommand snapshots --json", func() {
		out, _, err = repo.RunCommand([]string{"snapshots", "--json"}, logrus.DebugLevel, true)
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(out) <= 64*1024 {
		t.Fatalf("snapshot list is %d bytes, the test needs more than 64 KB", len(out))
	}
	t.Logf("snapshots --json: %d snapshots, %d bytes on one line", count, len(out))
	repo.Backups = nil
	runWithin(t, 2*time.Minute, "FetchRepo", func() { err = repo.FetchRepo() })
	if err != nil {
		t.Fatalf("FetchRepo: %v", err)
	}
	if len(repo.Backups) != count {
		t.Fatalf("FetchRepo listed %d snapshots, want %d", len(repo.Backups), count)
	}
}
