// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package config

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// A commercial plugin (enterprise tier: archive, snapshot and replication plugins; on 3.1 the
// built-in enterprise-* log plugins) starts only when the instance holds a licence for its own
// identity (T34): a paid licence, valid OR expired (what was paid is kept for life), or a test
// licence still running. No licence, a licence of another identity, an ended test licence: the
// plugin is not started (nothing is deleted) and GWARN031 says why. Free plugins never depend on a
// licence. The signature proves the plugin's origin; the licence grants the right to run it.
//
// The licence is instance-wide: the server reads it (the signed licence file license.json +
// license.sig of the -pull repository, or cloud18-license-file; the licence plugin) and sets it
// here; every cluster reads the same rule.

// LicenceKindTest is the kind of a test licence (a registered instance, a month); every other kind
// (support, or none for a licence signed before kinds existed) is a paid licence.
const LicenceKindTest = "test"

// HeldLicence is a licence the instance holds, verified for its identity.
type HeldLicence struct {
	URI    string    // domain.subdomain.zone it is signed for
	Plan   string    // the plan it carries
	Kind   string    // test, support ("" before kinds: paid)
	End    time.Time // first instant it is no longer valid; zero: no end
	Source string    // where it was read: the file's path, or plugin-licence
}

// Paid: not a test licence.
func (l *HeldLicence) Paid() bool {
	return !strings.EqualFold(strings.TrimSpace(l.Kind), LicenceKindTest)
}

// Running: no end, or not reached at now.
func (l *HeldLicence) Running(now time.Time) bool {
	return l.End.IsZero() || now.Before(l.End)
}

// LicenceCheckInterval: the commercial plugins' licence verdict is evaluated again at each change of
// the licences held (each licence read, at every pull) and otherwise at most once per interval (an
// end reached while nothing is read), never at every tick.
const LicenceCheckInterval = time.Minute

var instanceLicence struct {
	mu      sync.RWMutex
	version uint64 // bumped at each change of the licences held: the verdict is evaluated again
	// the last verdict, evaluated at verdictAt for version verdictVersion
	verdict        error
	verdictAt      time.Time
	verdictVersion uint64
	verdictSet     bool
	file           *HeldLicence // the licence file accepted last (kept when the file disappears)
	plugin         *HeldLicence // the licence plugin installed
	refused        string       // why the last licence file read was refused
}

// SetLicenceFile records the licence file the instance holds; nil keeps the one held (a licence once
// granted is never taken back by us: a missing or refused file does not remove it). A later file
// replaces the one held only when it grants at least as much (betterLicence): a test licence after a
// paid one keeps the paid one, what was paid is kept for life.
func SetLicenceFile(l *HeldLicence) {
	instanceLicence.mu.Lock()
	defer instanceLicence.mu.Unlock()
	if l == nil {
		return
	}
	instanceLicence.version++
	instanceLicence.refused = ""
	if old := instanceLicence.file; old == nil || old.URI != l.URI || !betterLicence(old, l) {
		instanceLicence.file = l
	}
}

// betterLicence: a grants more than b: paid before test, then the later end (no end is the latest).
func betterLicence(a, b *HeldLicence) bool {
	if a.Paid() != b.Paid() {
		return a.Paid()
	}
	switch {
	case a.End.IsZero():
		return !b.End.IsZero()
	case b.End.IsZero():
		return false
	}
	return a.End.After(b.End)
}

// SetLicencePlugin records the licence plugin the instance holds, nil when there is none.
func SetLicencePlugin(l *HeldLicence) {
	instanceLicence.mu.Lock()
	instanceLicence.version++
	instanceLicence.plugin = l
	instanceLicence.mu.Unlock()
}

// SetLicenceRefused records why the last licence file read was refused ("" clears it).
func SetLicenceRefused(reason string) {
	instanceLicence.mu.Lock()
	if instanceLicence.refused != reason {
		instanceLicence.version++
	}
	instanceLicence.refused = reason
	instanceLicence.mu.Unlock()
}

// LicenceRefused is why the last licence file read was refused, "" when it was not.
func LicenceRefused() string {
	instanceLicence.mu.RLock()
	defer instanceLicence.mu.RUnlock()
	return instanceLicence.refused
}

// HeldLicences are the licences the instance holds (file first, then plugin).
func HeldLicences() []HeldLicence {
	instanceLicence.mu.RLock()
	defer instanceLicence.mu.RUnlock()
	var out []HeldLicence
	for _, l := range []*HeldLicence{instanceLicence.file, instanceLicence.plugin} {
		if l != nil {
			out = append(out, *l)
		}
	}
	return out
}

// ErrNoCommercialLicence: the instance holds no licence that lets a commercial plugin start.
var ErrNoCommercialLicence = errors.New("no Cloud18 licence of this instance lets a commercial plugin start")

// CommercialPluginsLicensed is nil when the instance may start a commercial plugin at now: a paid
// licence of its identity (valid or expired), or a test licence still running. Otherwise the error
// says why, wrapping ErrNoCommercialLicence. The verdict is evaluated again when the licences held
// change, otherwise at most once per LicenceCheckInterval: every gate (each tick, each job) reads
// the last one.
func CommercialPluginsLicensed(now time.Time) error {
	instanceLicence.mu.RLock()
	if instanceLicence.verdictSet && instanceLicence.verdictVersion == instanceLicence.version {
		if age := now.Sub(instanceLicence.verdictAt); age >= 0 && age < LicenceCheckInterval {
			v := instanceLicence.verdict
			instanceLicence.mu.RUnlock()
			return v
		}
	}
	instanceLicence.mu.RUnlock()
	instanceLicence.mu.Lock()
	defer instanceLicence.mu.Unlock()
	v := evaluateCommercialLicence(now)
	instanceLicence.verdict, instanceLicence.verdictAt, instanceLicence.verdictVersion, instanceLicence.verdictSet = v, now, instanceLicence.version, true
	return v
}

// evaluateCommercialLicence is the rule at now; the caller holds instanceLicence.mu.
func evaluateCommercialLicence(now time.Time) error {
	var ended []string
	for _, l := range []*HeldLicence{instanceLicence.file, instanceLicence.plugin} {
		if l == nil {
			continue
		}
		if l.Paid() || l.Running(now) {
			return nil
		}
		ended = append(ended, fmt.Sprintf("the test licence of %s ended on %s", l.URI, l.End.Add(-time.Second).UTC().Format("2006-01-02")))
	}
	why := "no licence held"
	if len(ended) > 0 {
		why = strings.Join(ended, "; ")
	}
	if instanceLicence.refused != "" {
		why += "; the licence file was refused: " + instanceLicence.refused
	}
	return fmt.Errorf("%w: %s", ErrNoCommercialLicence, why)
}

// CommercialPluginsAllowed: the instance may start a commercial plugin now.
func (conf *Config) CommercialPluginsAllowed() bool {
	return CommercialPluginsLicensed(time.Now()) == nil
}

// ParseLicenceEnd returns the first instant a licence ending at s is no longer valid: an RFC 3339
// instant (the licence file's expiresAt, valid until that instant included), a day YYYY-MM-DD (valid
// through that day) or a month YYYYMM (valid through that month), in UTC. Empty: no end (zero).
func ParseLicenceEnd(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC().Add(time.Second).Truncate(time.Second), nil
	}
	if d, err := time.Parse("2006-01-02", s); err == nil {
		return d.AddDate(0, 0, 1), nil
	}
	if m, err := time.Parse("200601", s); err == nil {
		return m.AddDate(0, 1, 0), nil
	}
	return time.Time{}, fmt.Errorf("licence end %q is not an RFC 3339 instant, YYYY-MM-DD or YYYYMM", s)
}

// ResetHeldLicences forgets every licence held (tests of other packages).
func ResetHeldLicences() { resetInstanceLicence() }

// resetInstanceLicence is for tests.
func resetInstanceLicence() {
	instanceLicence.mu.Lock()
	instanceLicence.version++
	instanceLicence.file, instanceLicence.plugin, instanceLicence.refused = nil, nil, ""
	instanceLicence.mu.Unlock()
}
