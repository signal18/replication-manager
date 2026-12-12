// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package config

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// Arbitration once unlocked on an instance stays unlocked for life on the same release line
// (DEVELOPMENT_LAWS.md T34, #2529): no licence end, plan answer, re-registration, unregistration,
// restart or upgrade within the line turns it off. Moving to another line (3.1 to 4.0) follows the
// licence of that line. The instance records each line it was unlocked on in a file of its working
// directory: a state of the instance, not a setting (never in the config repository, never pushed),
// written once per line.

// ArbitrationUnlockFile is the file, in the instance's working directory, that lists one release
// line per row on which arbitration was unlocked.
const ArbitrationUnlockFile = "arbitration-unlocked"

var arbitrationUnlock struct {
	mu        sync.RWMutex
	dir, line string // the source last read: a change of either reads the file again
	loaded    bool
	unlocked  bool // in force for this process
	recorded  bool // the file holds the line
}

// ReleaseLineOf is the release line (major.minor, "3.1") of a version ("v3.1.55", "3.1.55-12-gabc").
// "" when the version names none.
func ReleaseLineOf(version string) string {
	v := strings.TrimPrefix(strings.TrimSpace(version), "v")
	parts := strings.SplitN(v, ".", 3)
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return ""
	}
	minor := parts[1]
	if i := strings.IndexFunc(minor, func(r rune) bool { return r < '0' || r > '9' }); i >= 0 {
		minor = minor[:i]
	}
	if minor == "" {
		return ""
	}
	return parts[0] + "." + minor
}

func arbitrationUnlockLines(dir string) []string {
	b, err := os.ReadFile(filepath.Join(dir, ArbitrationUnlockFile))
	if err != nil {
		return nil
	}
	var lines []string
	for _, l := range strings.Split(string(b), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	return lines
}

// LoadArbitrationUnlock reads whether arbitration was unlocked on this instance for the release
// line, once per (dir, line); nothing is latched while either is unknown. An unlock already in
// force in this process stays in force.
func LoadArbitrationUnlock(dir, line string) bool {
	a := &arbitrationUnlock
	a.mu.RLock()
	if a.loaded && a.dir == dir && a.line == line {
		unlocked := a.unlocked
		a.mu.RUnlock()
		return unlocked
	}
	a.mu.RUnlock()
	if dir == "" || line == "" {
		return ArbitrationUnlocked()
	}
	recorded := false
	for _, l := range arbitrationUnlockLines(dir) {
		if l == line {
			recorded = true
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.dir, a.line, a.loaded = dir, line, true
	a.recorded = recorded
	a.unlocked = a.unlocked || recorded
	return a.unlocked
}

// ArbitrationUnlockRecorded: the working directory's file holds the line read last.
func ArbitrationUnlockRecorded() bool {
	a := &arbitrationUnlock
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.recorded
}

// MarkArbitrationUnlocked records that arbitration is unlocked on this instance for the release
// line: in force at once, and written to the working directory's file (synced) when it does not
// hold the line yet. A failed write keeps the unlock in force and returns the error: the caller
// calls again until the file holds it.
func MarkArbitrationUnlocked(dir, line string) error {
	a := &arbitrationUnlock
	a.mu.Lock()
	defer a.mu.Unlock()
	a.unlocked = true
	if dir == "" || line == "" {
		return nil
	}
	lines := arbitrationUnlockLines(dir)
	for _, l := range lines {
		if l == line {
			a.dir, a.line, a.loaded, a.recorded = dir, line, true, true
			return nil
		}
	}
	lines = append(lines, line)
	path := filepath.Join(dir, ArbitrationUnlockFile)
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	if _, err = f.WriteString(strings.Join(lines, "\n") + "\n"); err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	if d, derr := os.Open(dir); derr == nil {
		d.Sync()
		d.Close()
	}
	a.dir, a.line, a.loaded, a.recorded = dir, line, true, true
	return nil
}

// ArbitrationUnlocked: arbitration was unlocked on this instance for its release line.
func ArbitrationUnlocked() bool {
	a := &arbitrationUnlock
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.unlocked
}

// ResetArbitrationUnlock forgets the unlock in memory (tests of other packages).
func ResetArbitrationUnlock() { resetArbitrationUnlock() }

// resetArbitrationUnlock is for tests.
func resetArbitrationUnlock() {
	a := &arbitrationUnlock
	a.mu.Lock()
	a.dir, a.line, a.loaded, a.unlocked, a.recorded = "", "", false, false, false
	a.mu.Unlock()
}
