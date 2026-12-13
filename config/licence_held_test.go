// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package config

import (
	"errors"
	"testing"
	"time"
)

// T34: a commercial plugin starts with a paid licence of the instance, valid or expired, or a test
// licence still running; never without a licence or with an ended test licence.
func TestCommercialPluginsLicensed(t *testing.T) {
	defer resetInstanceLicence()
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	past, future := now.AddDate(0, -1, 0), now.AddDate(0, 1, 0)
	for _, c := range []struct {
		name    string
		file    *HeldLicence
		plugin  *HeldLicence
		refused string
		ok      bool
	}{
		{"no licence", nil, nil, "", false},
		{"no licence, a copied licence refused", nil, nil, "identity mismatch", false},
		{"paid valid", &HeldLicence{Kind: "support", End: future}, nil, "", true},
		{"paid expired: kept for life", &HeldLicence{Kind: "support", End: past}, nil, "", true},
		{"paid before kinds, no end", &HeldLicence{}, nil, "", true},
		{"test running", &HeldLicence{Kind: "test", End: future}, nil, "", true},
		{"test ended", &HeldLicence{Kind: "test", End: past}, nil, "", false},
		{"test ended, licence plugin of a seat", &HeldLicence{Kind: "test", End: past}, &HeldLicence{Kind: "support", End: past}, "", true},
	} {
		resetInstanceLicence()
		SetLicenceFile(c.file)
		SetLicencePlugin(c.plugin)
		SetLicenceRefused(c.refused)
		err := CommercialPluginsLicensed(now)
		if (err == nil) != c.ok {
			t.Errorf("%s: licensed %v, want %v (%v)", c.name, err == nil, c.ok, err)
		}
		if err != nil && !errors.Is(err, ErrNoCommercialLicence) {
			t.Errorf("%s: %v does not wrap ErrNoCommercialLicence", c.name, err)
		}
	}
	// a licence once held is kept when a later file is missing or refused (nil keeps it)
	resetInstanceLicence()
	SetLicenceFile(&HeldLicence{Kind: "support"})
	SetLicenceFile(nil)
	SetLicenceRefused("signature mismatch")
	if err := CommercialPluginsLicensed(now); err != nil {
		t.Fatalf("a refused later file must not take back the licence held: %v", err)
	}
}

func TestParseLicenceEnd(t *testing.T) {
	for in, want := range map[string]time.Time{
		"2026-12-31T23:59:59Z": time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
		"2026-12-31":           time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
		"202612":               time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
		"":                     {},
	} {
		got, err := ParseLicenceEnd(in)
		if err != nil || !got.Equal(want) {
			t.Errorf("ParseLicenceEnd(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	if _, err := ParseLicenceEnd("soon"); err == nil {
		t.Error("an unreadable end must be an error")
	}
}

// A test licence delivered after a paid one never replaces it: what was paid is kept for life.
func TestPaidLicenceKeptOverLaterTest(t *testing.T) {
	defer resetInstanceLicence()
	resetInstanceLicence()
	now := time.Now()
	SetLicenceFile(&HeldLicence{URI: "a.b.c", Kind: "support", End: now.AddDate(0, -1, 0)})
	SetLicenceFile(&HeldLicence{URI: "a.b.c", Kind: "test", End: now.AddDate(0, 0, -1)})
	if err := CommercialPluginsLicensed(now); err != nil {
		t.Fatalf("the paid licence must be kept: %v", err)
	}
	SetLicenceFile(&HeldLicence{URI: "a.b.c", Kind: "support", End: now.AddDate(1, 0, 0)})
	if l := HeldLicences(); len(l) != 1 || !l[0].End.After(now) {
		t.Fatalf("a renewed paid licence replaces the expired one: %+v", l)
	}
}

// The verdict is evaluated again at each change of the licences held, otherwise at most once per
// LicenceCheckInterval: a test licence that ends is seen within the interval, never at every tick.
func TestCommercialVerdictInterval(t *testing.T) {
	defer resetInstanceLicence()
	resetInstanceLicence()
	now := time.Now()
	SetLicenceFile(&HeldLicence{URI: "a.b.c", Kind: "test", End: now.Add(10 * time.Second)})
	if CommercialPluginsLicensed(now) != nil {
		t.Fatal("running test licence")
	}
	if CommercialPluginsLicensed(now.Add(20*time.Second)) != nil {
		t.Fatal("within the interval the last verdict is kept")
	}
	if CommercialPluginsLicensed(now.Add(LicenceCheckInterval+time.Second)) == nil {
		t.Fatal("after the interval the ended test licence stops the commercial plugins")
	}
	SetLicenceFile(&HeldLicence{URI: "a.b.c", Kind: "support", End: now.Add(-time.Hour)})
	if CommercialPluginsLicensed(now.Add(LicenceCheckInterval+2*time.Second)) != nil {
		t.Fatal("a licence change is evaluated at once: a paid licence lets them start")
	}
}
