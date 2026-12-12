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
	mu       sync.RWMutex
	loaded   bool
	unlocked bool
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
// line (once per process: later calls only return the state).
func LoadArbitrationUnlock(dir, line string) bool {
	a := &arbitrationUnlock
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.loaded {
		a.loaded = true
		if line != "" && dir != "" {
			for _, l := range arbitrationUnlockLines(dir) {
				if l == line {
					a.unlocked = true
				}
			}
		}
	}
	return a.unlocked
}

// MarkArbitrationUnlocked records that arbitration is unlocked on this instance for the release
// line: in memory at once, and in the working directory's file, once per line. The file write
// failing keeps the unlock in memory and returns the error (said by the caller).
func MarkArbitrationUnlocked(dir, line string) error {
	a := &arbitrationUnlock
	a.mu.Lock()
	defer a.mu.Unlock()
	a.loaded = true
	a.unlocked = true
	if line == "" || dir == "" {
		return nil
	}
	lines := arbitrationUnlockLines(dir)
	for _, l := range lines {
		if l == line {
			return nil
		}
	}
	lines = append(lines, line)
	path := filepath.Join(dir, ArbitrationUnlockFile)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(strings.Join(lines, "\n")+"\n"), 0600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// ArbitrationUnlocked: arbitration was unlocked on this instance for its release line.
func ArbitrationUnlocked() bool {
	a := &arbitrationUnlock
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.unlocked
}

// resetArbitrationUnlock is for tests.
func resetArbitrationUnlock() {
	a := &arbitrationUnlock
	a.mu.Lock()
	a.loaded, a.unlocked = false, false
	a.mu.Unlock()
}
