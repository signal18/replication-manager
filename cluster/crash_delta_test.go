// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//
//	Stephane Varoqui  <svaroqui@gmail.com>
//
// This source code is licensed under the GNU General Public License, version 3.
// Redistribution/Reuse of this code is permitted under the GNU v3 license, as
// an additional term, ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integral text.
package cluster

import (
	"os"
	"strings"
	"testing"
)

// TestBackfillDeltaFromArchiveDir pins the delta-persistence recovery: when a crash's
// metadata lost the decoded paths but the binlog + .sql are still in its archive dir
// (the observed empty-delta-after-restart bug), backfill re-links them from disk.
func TestBackfillDeltaFromArchiveDir(t *testing.T) {
	dir := t.TempDir()
	binlog := "curepipe-server123-log-bin.000014"
	for name, body := range map[string]string{
		binlog:                    "BINLOG",
		binlog + ".sql":           "DELTA SQL",
		binlog + ".flashback.sql": "UNDO SQL",
	} {
		if err := os.WriteFile(dir+"/"+name, []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}

	crash := &Crash{ArchiveDir: dir, FailoverMasterLogFile: "log-bin.000014"}
	crash.backfillDeltaFromArchiveDir()

	if want := dir + "/" + binlog + ".sql"; crash.DeltaDecoded != want {
		t.Fatalf("DeltaDecoded = %q, want %q", crash.DeltaDecoded, want)
	}
	if want := dir + "/" + binlog; crash.DeltaArchive != want {
		t.Fatalf("DeltaArchive = %q, want %q", crash.DeltaArchive, want)
	}
	if want := dir + "/" + binlog + ".flashback.sql"; crash.DeltaFlashbackDecoded != want {
		t.Fatalf("DeltaFlashbackDecoded = %q, want %q", crash.DeltaFlashbackDecoded, want)
	}
}

// TestBackfillDeltaFromArchiveDir_NoClobber verifies backfill never overwrites a delta
// path that is already set (the in-memory record is authoritative when present).
func TestBackfillDeltaFromArchiveDir_NoClobber(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(dir+"/some-log-bin.000001.sql", []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	crash := &Crash{ArchiveDir: dir, DeltaDecoded: "/already/set.sql"}
	crash.backfillDeltaFromArchiveDir()
	if crash.DeltaDecoded != "/already/set.sql" {
		t.Fatalf("backfill overwrote an existing DeltaDecoded: %q", crash.DeltaDecoded)
	}
}

// A zero-length reverse preview is not linked; the forward preview and a valid reverse preview are, as before.
func TestBackfillDeltaFromArchiveDir_EmptyReversePreview(t *testing.T) {
	for name, c := range map[string]struct {
		fwd, rev         string
		wantFwd, wantRev bool
	}{
		"empty reverse, whole forward":      {"DELTA SQL", "", true, false},
		"whole pair":                        {"DELTA SQL", "UNDO SQL", true, true},
		"empty forward is linked as before": {"", "UNDO SQL", true, true},
	} {
		dir := t.TempDir()
		binlog := "curepipe-server123-log-bin.000014"
		os.WriteFile(dir+"/"+binlog+".sql", []byte(c.fwd), 0644)
		os.WriteFile(dir+"/"+binlog+".flashback.sql", []byte(c.rev), 0644)
		os.WriteFile(dir+"/"+binlog+".flashback.sql.tmp-123", []byte("PARTIAL"), 0600)
		crash := &Crash{ArchiveDir: dir}
		crash.backfillDeltaFromArchiveDir()
		if (crash.DeltaDecoded != "") != c.wantFwd || (crash.DeltaFlashbackDecoded != "") != c.wantRev {
			t.Errorf("%s: forward %q reverse %q", name, crash.DeltaDecoded, crash.DeltaFlashbackDecoded)
		}
		if strings.Contains(crash.DeltaFlashbackDecoded, ".tmp-") {
			t.Errorf("%s: a temporary file was linked: %q", name, crash.DeltaFlashbackDecoded)
		}
	}
}
