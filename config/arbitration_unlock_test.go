// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestReleaseLineOf(t *testing.T) {
	for in, want := range map[string]string{
		"v3.1.55": "3.1", "3.1.55": "3.1", "v4.0.3-12-gabcdef": "4.0", "4.0": "4.0", "v4.10rc1": "4.10",
		"": "", "dev": "", "v4": "", "v.1": "",
	} {
		if got := ReleaseLineOf(in); got != want {
			t.Errorf("ReleaseLineOf(%q) = %q, want %q", in, got, want)
		}
	}
}

// An arbitration unlocked on a release line stays unlocked on that line whatever the plan (a
// restart reads it back, an upgrade within the line too); another line follows its own licence
// (T34, #2529).
func TestArbitrationUnlockPerReleaseLine(t *testing.T) {
	defer resetArbitrationUnlock()
	dir := t.TempDir()
	free := &Config{Cloud18GitUser: "a@b.c", Cloud18SubscriptionPlan: "free"}
	support := &Config{Cloud18GitUser: "a@b.c", Cloud18SubscriptionPlan: "support"}

	resetArbitrationUnlock()
	if LoadArbitrationUnlock(dir, "3.1") || free.IsEligibleForArbitration() {
		t.Fatal("a never-unlocked free instance must not be eligible")
	}
	if !support.IsEligibleForArbitration() {
		t.Fatal("a support plan unlocks arbitration")
	}
	if err := MarkArbitrationUnlocked(dir, "3.1"); err != nil {
		t.Fatal(err)
	}
	if err := MarkArbitrationUnlocked(dir, "3.1"); err != nil { // once per line
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, ArbitrationUnlockFile)); string(b) != "3.1\n" {
		t.Fatalf("file holds %q, want one row for 3.1", b)
	}
	if !free.IsEligibleForArbitration() || !(&Config{}).IsEligibleForArbitration() {
		t.Fatal("unlocked: the plan answer free and an unregistration must keep arbitration")
	}

	// restart, or an upgrade within the line (3.1.54 -> 3.1.55): read back from the file
	resetArbitrationUnlock()
	if !LoadArbitrationUnlock(dir, "3.1") || !free.IsEligibleForArbitration() {
		t.Fatal("restart on the same line: arbitration must stay unlocked")
	}
	// a new line (3.1 -> 4.0) follows its own licence
	resetArbitrationUnlock()
	if LoadArbitrationUnlock(dir, "4.0") || free.IsEligibleForArbitration() {
		t.Fatal("another release line must not inherit the unlock")
	}
	if err := MarkArbitrationUnlocked(dir, "4.0"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, ArbitrationUnlockFile)); string(b) != "3.1\n4.0\n" {
		t.Fatalf("file holds %q, want both lines", b)
	}
	resetArbitrationUnlock()
	if !LoadArbitrationUnlock(dir, "3.1") {
		t.Fatal("going back to 3.1 keeps its unlock")
	}
}

// A write that fails keeps the unlock in force and is retried until the file holds the line; an
// unknown dir or line latches nothing (#2529 review).
func TestArbitrationUnlockWriteRetried(t *testing.T) {
	defer resetArbitrationUnlock()
	resetArbitrationUnlock()
	if LoadArbitrationUnlock("", "4.0") || LoadArbitrationUnlock(t.TempDir(), "") {
		t.Fatal("nothing to read: not unlocked")
	}
	dir := filepath.Join(t.TempDir(), "missing")
	if err := MarkArbitrationUnlocked(dir, "4.0"); err == nil {
		t.Fatal("a write into a missing directory must fail")
	}
	if !ArbitrationUnlocked() || ArbitrationUnlockRecorded() {
		t.Fatal("failed write: in force, not recorded")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if !LoadArbitrationUnlock(dir, "4.0") || ArbitrationUnlockRecorded() {
		t.Fatal("still in force and still not recorded before the retry")
	}
	if err := MarkArbitrationUnlocked(dir, "4.0"); err != nil || !ArbitrationUnlockRecorded() {
		t.Fatalf("retry: %v, recorded %v", err, ArbitrationUnlockRecorded())
	}
	resetArbitrationUnlock()
	if !LoadArbitrationUnlock(dir, "4.0") {
		t.Fatal("after the retry a restart reads it")
	}
}

func TestArbitrationUnlockConcurrent(t *testing.T) {
	defer resetArbitrationUnlock()
	resetArbitrationUnlock()
	dir := t.TempDir()
	done := make(chan struct{})
	for i := 0; i < 8; i++ {
		go func() {
			defer func() { done <- struct{}{} }()
			for j := 0; j < 50; j++ {
				LoadArbitrationUnlock(dir, "4.0")
				MarkArbitrationUnlocked(dir, "4.0")
				_ = (&Config{}).IsEligibleForArbitration()
			}
		}()
	}
	for i := 0; i < 8; i++ {
		<-done
	}
	if b, _ := os.ReadFile(filepath.Join(dir, ArbitrationUnlockFile)); string(b) != "4.0\n" {
		t.Fatalf("file holds %q", b)
	}
}
