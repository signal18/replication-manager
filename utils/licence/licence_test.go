package licence

import (
	"strings"
	"testing"
	"time"
)

func TestParseEnd(t *testing.T) {
	cases := []struct {
		in, want string
		err      bool
	}{
		{"", "", false},
		{"2026-12-31T23:59:59Z", "2027-01-01T00:00:00Z", false}, // the licence file's expiresAt: last valid instant
		{"2026-12-31", "2027-01-01T00:00:00Z", false},
		{"202612", "2027-01-01T00:00:00Z", false},
		{"notadate", "", true},
	}
	for _, c := range cases {
		got, err := ParseEnd(c.in)
		if (err != nil) != c.err {
			t.Fatalf("ParseEnd(%q) err = %v, want error %v", c.in, err, c.err)
		}
		if c.err {
			continue
		}
		s := ""
		if !got.IsZero() {
			s = got.UTC().Format(time.RFC3339)
		}
		if s != c.want {
			t.Errorf("ParseEnd(%q) = %q, want %q", c.in, s, c.want)
		}
	}
}

func TestEvaluate(t *testing.T) {
	end, _ := ParseEnd("2026-12-31T23:59:59Z")
	at := func(s string) time.Time {
		v, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	cases := []struct {
		now  string
		want Status
		key  string
	}{
		{"2026-11-01T00:00:00Z", Valid, ""},
		{"2026-12-02T00:00:01Z", Expiring, KeyExpiring}, // within 30 days
		{"2026-12-31T23:59:59Z", Expiring, KeyExpiring}, // the last valid second
		{"2027-01-01T00:00:00Z", Grace, KeyGrace},       // ended: grace, full function
		{"2027-02-28T23:59:59Z", Grace, KeyGrace},       // the last second of the 2-month grace
		{"2027-03-01T00:00:00Z", Expired, KeyExpired},   // grace over
	}
	for _, c := range cases {
		v := Evaluate("acme.east.z1", "support", end, at(c.now), 30)
		if v.Status != c.want || v.Key != c.key {
			t.Errorf("at %s: %+v, want status %d key %q", c.now, v, c.want, c.key)
		}
	}
	// no end: always valid
	if v := Evaluate("acme.east.z1", "support", time.Time{}, at("2099-01-01T00:00:00Z"), 30); v.Status != Valid {
		t.Errorf("no end: %+v, want valid", v)
	}
	// each text says what to do, and names a test licence as such
	v := Evaluate("acme.east.z1", "test", end, at("2027-03-15T00:00:00Z"), 30)
	for _, want := range []string{"test licence", "2026-12-31", "2027-02-28", "Renew", "not affected"} {
		if !strings.Contains(v.Desc, want) {
			t.Errorf("ERR00122 text %q lacks %q", v.Desc, want)
		}
	}
	if !(Verdict{Status: Valid}).Better(v) || v.Better(Verdict{Status: Grace}) {
		t.Error("Better: a valid licence is better than an ended one")
	}
}

func TestSeatEnd(t *testing.T) {
	end, err := SeatEnd("company.202612.1")
	if err != nil || end.Format("2006-01-02") != "2027-01-01" {
		t.Fatalf("SeatEnd = %v, %v", end, err)
	}
	for _, bad := range []string{"", "acme.east.z1", "company.2026-12.1", "company.202612"} {
		if _, err := SeatEnd(bad); err == nil {
			t.Errorf("SeatEnd(%q) accepted", bad)
		}
	}
}
