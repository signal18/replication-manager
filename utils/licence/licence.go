// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.
// See LICENSE in this directory for the integral text.

// Package licence evaluates the end of a Cloud18 licence (#2525). One evaluation for both forms
// of the licence: the signed licence file (license.json + license.sig, delivered in the -pull
// repository) and the licence plugin of an air-gapped seat (plugin-licence, its end set at build).
// Both are signed with the Signal18 plugin key, so the end cannot be moved by the client.
//
//	WARN0315  the licence ends within warnDays (default 30): renew.
//	WARN0316  the licence has ended, within the GraceMonths renewal grace: full function, renew.
//	ERR00122  the grace has elapsed: arbitration is off and a standby monitor pauses; the
//	          database, its monitoring and its failover are never affected.
//
// The grace is a fixed policy in the signed code, never a setting the client can stretch.
// The package imports the standard library only: the licence plugin binary links it.
package licence

import (
	"fmt"
	"strings"
	"time"
)

// GraceMonths is how long after the end the instance keeps full function before ERR00122.
const GraceMonths = 2

// DefaultWarnDays is how many days before the end WARN0315 opens.
const DefaultWarnDays = 30

// The state keys, the same for both licence forms.
const (
	KeyExpiring = "WARN0315"
	KeyGrace    = "WARN0316"
	KeyExpired  = "ERR00122"
)

// Status orders the verdicts from the best to the worst.
type Status int

const (
	Valid Status = iota
	Expiring
	Grace
	Expired
)

// Verdict is the evaluation of one licence at one instant. Key and Desc are empty when Valid.
type Verdict struct {
	Status Status
	Key    string
	Desc   string
}

// Better reports whether v is a better verdict than o: the best licence an instance holds wins,
// so a renewed licence clears the states of an older one still on disk (nothing is ever deleted).
func (v Verdict) Better(o Verdict) bool { return v.Status < o.Status }

// Evaluate returns the verdict of the licence name (its URI) ending at end (the first instant it
// is no longer valid), at now. A zero end is a licence without end: always Valid.
func Evaluate(name, kind string, end, now time.Time, warnDays int) Verdict {
	if end.IsZero() {
		return Verdict{Status: Valid}
	}
	if warnDays <= 0 {
		warnDays = DefaultWarnDays
	}
	what := "Cloud18 licence"
	if strings.EqualFold(kind, "test") {
		what = "Cloud18 test licence"
	}
	lastValid := end.Add(-time.Second).UTC().Format("2006-01-02")
	graceEnd := end.AddDate(0, GraceMonths, 0)
	graceLast := graceEnd.Add(-time.Second).UTC().Format("2006-01-02")
	switch {
	case !now.Before(graceEnd):
		return Verdict{Status: Expired, Key: KeyExpired, Desc: fmt.Sprintf(
			"%s %s ended on %s and its %d-month renewal grace ended on %s: arbitration is off and a standby monitor is paused; the databases, their monitoring and their failover are not affected. Renew the contract with Signal18: the renewed licence is applied at the next pull (or license-pull), no restart",
			what, name, lastValid, GraceMonths, graceLast)}
	case !now.Before(end):
		return Verdict{Status: Grace, Key: KeyGrace, Desc: fmt.Sprintf(
			"%s %s ended on %s: everything keeps working through the renewal grace, until %s; renew the contract with Signal18 before that date, after it arbitration is turned off and a standby monitor pauses",
			what, name, lastValid, graceLast)}
	case now.AddDate(0, 0, warnDays).After(end):
		return Verdict{Status: Expiring, Key: KeyExpiring, Desc: fmt.Sprintf(
			"%s %s ends on %s: renew the contract with Signal18; the renewed licence is applied at the next pull (or license-pull), no restart",
			what, name, lastValid)}
	}
	return Verdict{Status: Valid}
}

// Unusable is the verdict of a licence whose end cannot be read: enforced as an ended one.
func Unusable(name string, err error) Verdict {
	return Verdict{Status: Expired, Key: KeyExpired, Desc: fmt.Sprintf(
		"Cloud18 licence %s unusable (%v): arbitration is off and a standby monitor is paused; the databases, their monitoring and their failover are not affected. Ask Signal18 for a new licence",
		name, err)}
}

// ParseEnd returns the first instant a licence ending at s is no longer valid. s is an instant
// (RFC 3339, the licence file's expiresAt: valid until that instant included), a day YYYY-MM-DD
// (valid through that day) or a month YYYYMM (valid through that month), in UTC. An empty s is a
// licence without end: the zero time.
func ParseEnd(s string) (time.Time, error) {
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

// SeatEnd returns the end of an air-gapped seat's licence from its URI <company>.<YYYYMM>.<seat>.
func SeatEnd(uri string) (time.Time, error) {
	parts := strings.Split(uri, ".")
	if uri == "" || len(parts) != 3 || parts[0] == "" || parts[2] == "" {
		return time.Time{}, fmt.Errorf("licence URI %q is not <company>.<YYYYMM>.<seat>", uri)
	}
	month, err := time.Parse("200601", parts[1])
	if err != nil {
		return time.Time{}, fmt.Errorf("licence URI %q: expiry %q is not YYYYMM", uri, parts[1])
	}
	return month.AddDate(0, 1, 0), nil
}
