package backupmgr

import (
	"os"
	"path/filepath"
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
