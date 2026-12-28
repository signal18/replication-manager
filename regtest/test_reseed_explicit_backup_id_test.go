// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package regtest

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/backupmgr"
)

func TestEidParseGtid(t *testing.T) {
	for _, c := range []struct {
		in   string
		want eidGtid
		ok   bool
	}{
		{"0-18290107-70", eidGtid{0, 18290107, 70}, true},
		{"[0-1-5,1-2-3]", eidGtid{0, 1, 5}, true},
		{"", eidGtid{}, false},
		{"[]", eidGtid{}, false},
		{"abc", eidGtid{}, false},
	} {
		got, ok := eidParseGtid(c.in)
		if ok != c.ok || got != c.want {
			t.Errorf("eidParseGtid(%q) = %+v, %v; want %+v, %v", c.in, got, ok, c.want, c.ok)
		}
	}
}

// the list of a binary log is what was executed before it: the log serves a request that continues
// from a position not before that list.
func TestEidServedByBinlog(t *testing.T) {
	want := eidGtid{0, 18290107, 70}
	for _, c := range []struct {
		name, list string
		served     bool
		seq        int64
		listed     bool
	}{
		{"events after the request were purged", "[0-18290107-130]", false, 130, true},
		{"the list is exactly the request: the next event is in this log", "[0-18290107-70]", true, 70, true},
		{"the list is before the request", "[0-18290107-60]", true, 60, true},
		{"no list for the domain: the log holds all of its events", "[]", true, 0, false},
		{"another domain only", "[1-2-9]", true, 0, false},
		{"the domain has another server's transactions: not judged served", "[0-5-130]", false, 130, true},
		{"several domains, the request's among them", "[1-2-9,0-18290107-130]", false, 130, true},
	} {
		served, seq, listed := eidServedByBinlog(c.list, want)
		if served != c.served || seq != c.seq || listed != c.listed {
			t.Errorf("%s: eidServedByBinlog(%q) = %v, %d, %v; want %v, %d, %v", c.name, c.list, served, seq, listed, c.served, c.seq, c.listed)
		}
	}
}

func TestEidSameCounters(t *testing.T) {
	a := map[string]int64{"Com_stop_slave": 1, "Com_start_slave": 2}
	if !eidSameCounters(a, map[string]int64{"Com_stop_slave": 1, "Com_start_slave": 2}) {
		t.Error("equal counters reported different")
	}
	if eidSameCounters(a, map[string]int64{"Com_stop_slave": 2, "Com_start_slave": 2}) {
		t.Error("different counters reported equal")
	}
	if eidSameCounters(nil, nil) || eidSameCounters(a, nil) {
		t.Error("counters that could not be read must never compare equal")
	}
}

func TestEidPayloadKeys(t *testing.T) {
	got := eidPayloadKeys(`{"backup_path":"/b/x","backup_type":"mysqldump","selected_backup_id":"7","server_url":"s","split_user":"true"}`)
	if got["backup_path"] != "/b/x" || got["selected_backup_id"] != "7" || got["backup_type"] != "mysqldump" {
		t.Errorf("keys %v", got)
	}
	if _, ok := got["server_url"]; ok {
		t.Errorf("a key that does not say which backup was kept: %v", got)
	}
	if len(eidPayloadKeys("")) != 0 || len(eidPayloadKeys("not json")) != 0 {
		t.Error("an empty or invalid payload has no keys")
	}
	if _, ok := eidPayloadKeys(`{"backup_path":"/b/x"}`)["selected_backup_id"]; ok {
		t.Error("an explicit-ID payload must not report a selected_backup_id it does not hold")
	}
}

func TestEidExpiryOutlastsTheRun(t *testing.T) {
	for in, want := range map[string]bool{"0": true, "86400": true, "432000": true, "3600": false, "": false, "x": false} {
		if got := eidExpiryOutlastsTheRun(in); got != want {
			t.Errorf("eidExpiryOutlastsTheRun(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestEidSameTask(t *testing.T) {
	if !eidSameTask(nil, nil) {
		t.Error("two absent records are the same")
	}
	a := &config.Task{Id: 1, State: 3, Done: 1, End: 10}
	b := *a
	if !eidSameTask(a, &b) {
		t.Error("equal records reported different")
	}
	b.End = 11
	if eidSameTask(a, &b) || eidSameTask(a, nil) || eidSameTask(nil, a) {
		t.Error("a changed or absent record reported the same")
	}
}

// Only the records the run's own operations produced are requested by id; ownership is never an id's
// value: an older and a newer id that the run did not produce are both left alone, and a record that
// was in the catalogue before the run is not the run's even when the run claims its id.
func TestEidPartitionArchiveOnly(t *testing.T) {
	logical := func(only bool) *backupmgr.BackupMetadata {
		return &backupmgr.BackupMetadata{BackupMethod: backupmgr.BackupMethodLogical, Completed: true, OriginalRemoved: only}
	}
	reg := logical(true)
	reg.Discovered = true
	phys := logical(true)
	phys.BackupMethod = backupmgr.BackupMethodPhysical
	notDone := logical(true)
	notDone.Completed = false
	all := map[int64]*backupmgr.BackupMetadata{
		1000: logical(true),  // in the catalogue before the run
		1999: logical(true),  // before the run, an id that looks like the run's time
		2000: logical(true),  // the run's own
		2500: logical(true),  // the run's own
		2550: logical(true),  // not produced by the run, though its id is later than the run's start (a scheduled backup)
		2600: logical(true),  // kept: H1
		2700: logical(false), // still on disk
		2800: reg, 2900: phys, 2950: notDone, 2990: nil,
		3000: logical(true), // claimed by the run but in the catalogue before it: never the run's
	}
	own := map[int64]bool{2000: true, 2500: true, 2600: true, 2700: true, 2800: true, 2900: true, 2950: true, 3000: true}
	pre := map[int64]bool{1000: true, 1999: true, 3000: true}
	mine, foreign := eidPartitionArchiveOnly(all, 2600, own, pre)
	if len(mine) != 2 || mine[0] != 2000 || mine[1] != 2500 {
		t.Fatalf("mine: %v", mine)
	}
	if len(foreign) != 4 || foreign[0] != 1000 || foreign[1] != 1999 || foreign[2] != 2550 || foreign[3] != 3000 {
		t.Fatalf("foreign (never requested): %v", foreign)
	}
	if m, f := eidPartitionArchiveOnly(all, 2600, nil, nil); len(m) != 0 || len(f) != 6 {
		t.Fatalf("a run that produced nothing requests nothing: %v %v", m, f)
	}
}

// An id the run's operation produced is claimed; (the refusal of an id that was in the catalogue
// before the run needs the run's reporting and is exercised by the partition test above).
func TestEidClaimNewID(t *testing.T) {
	r := &eidRun{pre: map[int64]bool{10: true}}
	if !r.claimID(11, "a") || !r.own[11] || r.own[10] {
		t.Fatalf("a new id is claimed and nothing else: %v", r.own)
	}
}

// The restore of S4 follows a verification only when its own run ended passed for the snapshot and
// archive asked for, and the backup's archive verification is that run's result for that backup.
func TestEidVerificationGate(t *testing.T) {
	run := func(status, snap, arch string) backupmgr.BackupVerificationRun {
		return backupmgr.BackupVerificationRun{Status: status, Snapshot: snap, Archive: arch}
	}
	good := func() *backupmgr.BackupVerification {
		return &backupmgr.BackupVerification{
			Status: backupmgr.BackupVerificationPassed, Level: config.ConstBackupVerificationLevelIntegrity, RunID: "r1",
			Archive: &backupmgr.VerifiedArchiveCopy{BackupID: 7, Snapshot: "s1", Files: 2, SHA256: strings.Repeat("a", 64)},
		}
	}
	for _, c := range []struct {
		name string
		got  bool
		want bool
	}{
		{"run passed", eidRunPassedFor(run(backupmgr.BackupVerificationPassed, "s1", "a1"), "s1", "a1"), true},
		{"run failed", eidRunPassedFor(run(backupmgr.BackupVerificationFailed, "s1", "a1"), "s1", "a1"), false},
		{"run skipped", eidRunPassedFor(run(backupmgr.BackupVerificationSkipped, "s1", "a1"), "s1", "a1"), false},
		{"run still running", eidRunPassedFor(run(backupmgr.BackupVerificationRunning, "s1", "a1"), "s1", "a1"), false},
		{"run of another snapshot", eidRunPassedFor(run(backupmgr.BackupVerificationPassed, "s2", "a1"), "s1", "a1"), false},
		{"run of another archive", eidRunPassedFor(run(backupmgr.BackupVerificationPassed, "s1", "a2"), "s1", "a1"), false},
		{"record is the run's", eidArchiveRecordFor(good(), 7, "s1", "r1"), true},
		{"no record", eidArchiveRecordFor(nil, 7, "s1", "r1"), false},
		{"record of another run", eidArchiveRecordFor(good(), 7, "s1", "r2"), false},
		{"record of another backup", eidArchiveRecordFor(good(), 8, "s1", "r1"), false},
		{"record of another snapshot", eidArchiveRecordFor(good(), 7, "s2", "r1"), false},
		{"record without a digest", eidArchiveRecordFor(func() *backupmgr.BackupVerification { v := good(); v.Archive.SHA256 = ""; return v }(), 7, "s1", "r1"), false},
		{"record failed", eidArchiveRecordFor(func() *backupmgr.BackupVerification {
			v := good()
			v.Status = backupmgr.BackupVerificationFailed
			return v
		}(), 7, "s1", "r1"), false},
		{"record of the restore level", eidArchiveRecordFor(func() *backupmgr.BackupVerification {
			v := good()
			v.Level = config.ConstBackupVerificationLevelRestore
			return v
		}(), 7, "s1", "r1"), false},
		{"record without its archive copy", eidArchiveRecordFor(func() *backupmgr.BackupVerification { v := good(); v.Archive = nil; return v }(), 7, "s1", "r1"), false},
	} {
		if c.got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, c.got, c.want)
		}
	}
}

// The run's archive repository is a folder it creates: one that exists, whatever it holds or whoever
// made it, is never used; the default archive folder is never it and the product reads nothing inside
// the default folder as another repository.
func TestEidClaimArchiveRepo(t *testing.T) {
	wd := t.TempDir()
	streaming := filepath.Join(wd, config.ConstStreamingSubDir)
	if _, err := eidClaimArchiveRepo(wd, "c1", 100); err == nil {
		t.Fatal("no streaming folder: the claim must fail, and create nothing")
	}
	if _, err := os.Stat(eidOwnRepoParent(wd, 100)); !os.IsNotExist(err) {
		t.Fatalf("a failed claim created a folder: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(streaming, "archive", "c1", "snapshots"), 0o700); err != nil { // the cluster's existing default repository
		t.Fatal(err)
	}
	repo, err := eidClaimArchiveRepo(wd, "c1", 100)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if filepath.Base(repo) != "c1" || filepath.Dir(repo) != eidOwnRepoParent(wd, 100) {
		t.Fatalf("repo %s: the cluster name must end it, so the product does not append one", repo)
	}
	if rel, err := filepath.Rel(filepath.Join(streaming, "archive"), repo); err != nil || !strings.HasPrefix(rel, "..") {
		t.Fatalf("repo %s is inside the default archive folder (rel %q): the product would read it as the default repository", repo, rel)
	}
	if repo == eidDefaultArchiveRepo(wd, "c1") {
		t.Fatal("the default repository was claimed")
	}
	if _, err := eidClaimArchiveRepo(wd, "c1", 100); err == nil {
		t.Fatal("a second claim of the same folder succeeded: an existing folder is never reused")
	}
	// the existing default repository was not touched
	if _, err := os.Stat(filepath.Join(streaming, "archive", "c1", "snapshots")); err != nil {
		t.Fatalf("the default repository changed: %v", err)
	}
	// an existing folder of another origin at the claimed name is never taken, even when empty
	if err := os.Mkdir(eidOwnRepoParent(wd, 200), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := eidClaimArchiveRepo(wd, "c1", 200); err == nil {
		t.Fatal("an existing empty folder was taken")
	}
	for _, name := range []string{"", "a/b", `a\b`} {
		if _, err := eidClaimArchiveRepo(wd, name, 300); err == nil {
			t.Errorf("cluster name %q accepted", name)
		}
	}
	if _, err := eidClaimArchiveRepo("", "c1", 300); err == nil {
		t.Error("no working directory accepted")
	}
}

// A secret is compared through its fingerprint and never held or reported: equal values give equal
// fingerprints, a changed or removed value another one, none a nil-like empty one.
func TestEidSecretFingerprint(t *testing.T) {
	if eidSecretFingerprint("") != "" {
		t.Fatal("an unset secret has no fingerprint")
	}
	a, b := eidSecretFingerprint("one"), eidSecretFingerprint("two")
	if a == "" || a == b || a != eidSecretFingerprint("one") {
		t.Fatalf("fingerprints: %q %q", a, b)
	}
	if strings.Contains(a, "one") {
		t.Fatal("the fingerprint holds the value")
	}
}

// A backup is the run's own only when it is the record of the job the primary ran for the request: the
// id the server holds for its last job, not in the catalogue before, started after the request, and the
// only new logical record. A backup somebody else started (a scheduled one) is never attributed.
func TestEidAttribute(t *testing.T) {
	req := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	before := map[int64]bool{100: true, 200: true}
	for _, c := range []struct {
		name  string
		job   int64
		start time.Time
		fresh []int64
		ok    bool
	}{
		{"the job's record is the only new one", 300, req.Add(time.Second), []int64{300}, true},
		{"started in the same second as the request", 300, req, []int64{300}, true},
		{"no job recorded", 0, req, nil, false},
		{"the job's record was in the catalogue before: a stale last job", 200, req, []int64{300}, false},
		{"the last job started before the request", 300, req.Add(-time.Minute), []int64{300}, false},
		{"a scheduled backup completed meanwhile as well", 300, req.Add(time.Second), []int64{299, 300}, false},
		{"only another backup is new: the run's job left no record", 300, req.Add(time.Second), []int64{301}, false},
		{"nothing new in the catalogue", 300, req.Add(time.Second), nil, false},
	} {
		if err := eidAttribute(c.job, c.start, req, before, c.fresh); (err == nil) != c.ok {
			t.Errorf("%s: %v, want ok=%v", c.name, err, c.ok)
		}
	}
}

// What the first backup replaces is listed from the folder and the catalogue; the run goes on only when that list is empty.
func TestEidReplacementInventoryAndRefusal(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	primary := "db1:3306"
	// a clean environment: an empty folder and an empty catalogue need nothing and are not refused
	inv, err := eidReplacementInventory(dir, "mysqldump", primary, nil, eidEntryFacts)
	if err != nil || len(inv) != 0 || eidRefuseOccupied(inv, dir, "mysqldump") != nil {
		t.Fatalf("a clean environment must pass: %+v %v", inv, err)
	}
	// a folder that does not exist yet is clean too
	if inv, err := eidReplacementInventory(filepath.Join(dir, "absent"), "mysqldump", primary, nil, eidEntryFacts); err != nil || len(inv) != 0 {
		t.Fatalf("an absent folder is clean: %+v %v", inv, err)
	}

	write("mysqldump.sql.gz", "dump A")
	write("mysqldump.meta.json", "{}")
	write("eid-copy-1.sql.gz", "someone's registered copy: not the tool's name")
	write("mydumper.meta.json", "another tool")
	rec := func(id int64, dest string, orig, disc bool, src string) *backupmgr.BackupMetadata {
		return &backupmgr.BackupMetadata{Id: id, Source: src, BackupTool: "mysqldump", Dest: dest, OriginalRemoved: orig, Discovered: disc}
	}
	records := map[int64]*backupmgr.BackupMetadata{
		1: rec(1, filepath.Join(dir, "mysqldump.sql.gz"), false, false, primary), // the local backup it would replace
		2: rec(2, filepath.Join(dir, "mysqldump.sql.gz"), true, false, primary),  // only in its archive: not touched
		3: rec(3, filepath.Join(dir, "eid-copy-1.sql.gz"), false, true, primary), // registered: not touched
		4: rec(4, filepath.Join(dir, "mysqldump.sql.gz"), false, false, "db2:3306"),
		5: rec(5, "/elsewhere/mysqldump.sql.gz", false, false, primary),
	}
	inv, err = eidReplacementInventory(dir, "mysqldump", primary, records, eidEntryFacts)
	if err != nil {
		t.Fatal(err)
	}
	if len(inv) != 3 || inv[0].Kind != "file" || inv[1].Kind != "file" || inv[2].Kind != "record" || inv[2].ID != 1 {
		t.Fatalf("inventory %+v", inv)
	}
	if inv[0].Bytes == 0 || inv[0].Path != filepath.Join(dir, "mysqldump.meta.json") {
		t.Fatalf("sizes and order %+v", inv)
	}
	// an environment with an existing backup is refused, and the refusal says what is there and what to do, with no mention of a file to write
	err = eidRefuseOccupied(inv, dir, "mysqldump")
	if err == nil {
		t.Fatal("an existing backup was accepted")
	}
	for _, want := range []string{"3 thing(s)", "mysqldump.sql.gz", "catalogue record 1", "never replaces what it did not create"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not say %q: %v", want, err)
		}
	}
	if strings.Contains(strings.ToLower(err.Error()), "consent") {
		t.Errorf("the refusal must not ask for a consent: %v", err)
	}
	// a long list is cut, not dropped
	var many []eidReplaced
	for i := 0; i < 9; i++ {
		many = append(many, eidReplaced{Kind: "file", Path: fmt.Sprintf("/x/%d", i)})
	}
	if err := eidRefuseOccupied(many, "/x", "mysqldump"); err == nil || !strings.Contains(err.Error(), "and 4 more") {
		t.Errorf("a long list: %v", err)
	}
	// a mydumper backup is a folder: listed by the size of its tree
	if err := os.MkdirAll(filepath.Join(dir, "mydumper", "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "mydumper", "sub", "a.sql"), []byte("12345"), 0o600); err != nil {
		t.Fatal(err)
	}
	inv, err = eidReplacementInventory(dir, "mydumper", primary, nil, eidEntryFacts)
	if err != nil || len(inv) != 2 || inv[0].Kind != "dir" && inv[1].Kind != "dir" {
		t.Fatalf("mydumper inventory %+v %v", inv, err)
	}
	for _, it := range inv {
		if it.Kind == "dir" && it.Bytes != 5 {
			t.Errorf("the size of a tree is the sum of its regular files: %+v", it)
		}
	}
	// something that is neither a file nor a folder is an error, not an empty answer
	if err := os.Symlink("/etc/hostname", filepath.Join(dir, "mysqldump.link")); err == nil {
		if _, err := eidReplacementInventory(dir, "mysqldump", primary, nil, eidEntryFacts); err == nil {
			t.Error("a symbolic link in the folder must be an error, not skipped")
		}
	}
}

// A fake of the primary's backup folder and of the catalogue: what the product does when a record is removed through DeleteBackupByID
// (the artifact and the metadata file of a live record, the record only of a replaced one), reduced to what the decision depends on.
type eidFakeFolder struct {
	dir     string
	primary string
	cat     map[int64]*backupmgr.BackupMetadata
	removed []int64
	fail    map[int64]error
	busy    map[int64]int // removals to refuse with the busy error first
}

func newEidFakeFolder(t *testing.T) *eidFakeFolder {
	return &eidFakeFolder{dir: t.TempDir(), primary: "db1:3306", cat: map[int64]*backupmgr.BackupMetadata{}, fail: map[int64]error{}, busy: map[int64]int{}}
}

func (f *eidFakeFolder) put(t *testing.T, name string) {
	if err := os.WriteFile(filepath.Join(f.dir, name), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// the run's own backups, as the product leaves them: H1 replaced (the record only is left), A archive-only, C the live one
func (f *eidFakeFolder) firstRun(t *testing.T) {
	dest := filepath.Join(f.dir, "mysqldump.sql.gz")
	f.put(t, "mysqldump.sql.gz")
	f.put(t, "mysqldump.meta.json")
	f.cat[11] = &backupmgr.BackupMetadata{Id: 11, Source: f.primary, BackupTool: "mysqldump", Dest: dest, Replaced: true}
	f.cat[12] = &backupmgr.BackupMetadata{Id: 12, Source: f.primary, BackupTool: "mysqldump", Dest: dest, OriginalRemoved: true, Replaced: true}
	f.cat[13] = &backupmgr.BackupMetadata{Id: 13, Source: f.primary, BackupTool: "mysqldump", Dest: dest}
}

func (f *eidFakeFolder) ops() eidOwnedOps {
	return eidOwnedOps{
		catalogue: func() map[int64]*backupmgr.BackupMetadata { return f.cat },
		inventory: func() ([]eidReplaced, error) {
			return eidReplacementInventory(f.dir, "mysqldump", f.primary, f.cat, eidEntryFacts)
		},
		remove: func(id int64) error {
			if f.busy[id] > 0 {
				f.busy[id]--
				return cluster.ErrBackupVerificationRunning
			}
			if err := f.fail[id]; err != nil {
				return err
			}
			m := f.cat[id]
			if m == nil {
				return cluster.ErrBackupNotFound
			}
			if !m.Replaced {
				_ = os.Remove(m.Dest)
				_ = os.Remove(filepath.Join(f.dir, "mysqldump.meta.json"))
			}
			delete(f.cat, id)
			f.removed = append(f.removed, id)
			return nil
		},
		busy: func(err error) bool { return errors.Is(err, cluster.ErrBackupVerificationRunning) },
		wait: 50 * time.Millisecond, step: time.Millisecond,
	}
}

// The three environments of the rule: clean, with a backup that is not the run's, and a second run after the run's own first one.
func TestEidOwnedRemovalAndRepeatRun(t *testing.T) {
	own := map[int64]bool{11: true, 12: true, 13: true}

	// the first run on a clean environment: it starts from an empty folder, makes its backups, removes them at its end
	f := newEidFakeFolder(t)
	if inv, _ := f.ops().inventory(); eidRefuseOccupied(inv, f.dir, "mysqldump") != nil {
		t.Fatal("the first run is refused on a clean folder")
	}
	f.firstRun(t)
	// before its end the folder is occupied: a second run now would be refused
	if inv, _ := f.ops().inventory(); eidRefuseOccupied(inv, f.dir, "mysqldump") == nil {
		t.Fatal("the run's own backups are not seen by a second run")
	}
	res := eidRemoveOwned(true, own, f.primary, f.ops())
	if res.Skipped != "" || len(res.Failed) != 0 || len(res.Left) != 0 || len(res.Others) != 0 {
		t.Fatalf("the run's own backups were not all removed: %+v", res)
	}
	if fmt.Sprint(res.Removed) != "[13 12 11]" {
		t.Errorf("newest first: %v", res.Removed)
	}
	if lines := eidOwnedCleanup(res); len(lines) != 0 {
		t.Errorf("a complete removal reports nothing: %v", lines)
	}
	// the second run after the run's own first one: the folder is empty again, so it is not refused
	if inv, _ := f.ops().inventory(); eidRefuseOccupied(inv, f.dir, "mysqldump") != nil {
		t.Errorf("the second run is refused after a complete removal: %+v", inv)
	}

	// an environment with an existing backup: refused before the run starts, and a run that did not start from an empty folder removes nothing
	g := newEidFakeFolder(t)
	g.firstRun(t) // someone else's
	if inv, _ := g.ops().inventory(); eidRefuseOccupied(inv, g.dir, "mysqldump") == nil {
		t.Fatal("an existing backup was accepted")
	}
	res = eidRemoveOwned(false, own, g.primary, g.ops())
	if res.Skipped == "" || len(g.removed) != 0 || len(g.cat) != 3 {
		t.Errorf("a run that did not start clean removed something: %+v removed %v", res, g.removed)
	}
	if lines := eidOwnedCleanup(res); len(lines) != 1 || !strings.Contains(lines[0], "were not removed") {
		t.Errorf("the skip is visible: %v", lines)
	}

	// a record that is not the run's is never removed, and its file stays with it: the end says what is left
	h := newEidFakeFolder(t)
	h.firstRun(t)
	res = eidRemoveOwned(true, map[int64]bool{12: true, 13: true}, h.primary, h.ops())
	if fmt.Sprint(res.Others) != "[11]" || fmt.Sprint(res.Removed) != "[13 12]" {
		t.Errorf("a foreign record: %+v", res)
	}
	if h.cat[11] == nil {
		t.Error("a record that is not the run's was removed")
	}
	if lines := eidOwnedCleanup(res); len(lines) == 0 {
		t.Errorf("what is left must be reported (the next run refuses): %+v", res)
	}

	// a file that no record of the run accounts for is left, and reported, not deleted by its name
	k := newEidFakeFolder(t)
	k.firstRun(t)
	k.put(t, "mysqldump.sql.gz.part")
	res = eidRemoveOwned(true, own, k.primary, k.ops())
	if len(res.Left) != 1 || !strings.HasSuffix(res.Left[0].Path, "mysqldump.sql.gz.part") {
		t.Errorf("an unaccounted file: %+v", res)
	}
	if _, err := os.Stat(filepath.Join(k.dir, "mysqldump.sql.gz.part")); err != nil {
		t.Errorf("an unaccounted file was deleted: %v", err)
	}
	if lines := eidOwnedCleanup(res); len(lines) != 1 || !strings.Contains(lines[0], "mysqldump.sql.gz.part") {
		t.Errorf("the leftover is named: %v", lines)
	}

	// a removal the product refuses: reported with the id and the reason, the others are still tried
	m := newEidFakeFolder(t)
	m.firstRun(t)
	m.fail[13] = errors.New("backup is still running")
	res = eidRemoveOwned(true, own, m.primary, m.ops())
	if len(res.Failed) != 1 || !strings.Contains(res.Failed[0], "record 13: backup is still running") || fmt.Sprint(res.Removed) != "[12 11]" {
		t.Errorf("a refused removal: %+v", res)
	}
	if len(eidOwnedCleanup(res)) < 2 {
		t.Errorf("the failure and what it left are both visible: %v", eidOwnedCleanup(res))
	}

	// a refusal that passes (a verification running) is repeated for a bounded time; one that does not pass is not
	n := newEidFakeFolder(t)
	n.firstRun(t)
	n.busy[13] = 3
	res = eidRemoveOwned(true, own, n.primary, n.ops())
	if len(res.Failed) != 0 || fmt.Sprint(res.Removed) != "[13 12 11]" {
		t.Errorf("a busy refusal is repeated: %+v", res)
	}
	p := newEidFakeFolder(t)
	p.firstRun(t)
	p.busy[13] = 1 << 30
	res = eidRemoveOwned(true, own, p.primary, p.ops())
	if len(res.Failed) != 1 || p.cat[13] == nil {
		t.Errorf("a refusal that never passes is bounded and reported: %+v", res)
	}

	// a record the run claimed is the run's whatever server it names (a failover during the run), and one it did not claim is not, whichever
	// server it names
	v := newEidFakeFolder(t)
	v.firstRun(t)
	v.cat[14] = &backupmgr.BackupMetadata{Id: 14, Source: "db2:3306", BackupTool: "mysqldump", Dest: filepath.Join(v.dir, "other.sql.gz"), Replaced: true}
	v.cat[15] = &backupmgr.BackupMetadata{Id: 15, Source: "db2:3306", BackupTool: "mysqldump", Dest: filepath.Join(v.dir, "other2.sql.gz"), Replaced: true}
	res = eidRemoveOwned(true, map[int64]bool{11: true, 12: true, 13: true, 14: true}, v.primary, v.ops())
	if v.cat[14] != nil || v.cat[15] == nil || len(res.Others) != 0 { // Others lists the primary's folder only; 15 is neither removed nor listed
		t.Errorf("own record of another source / foreign record of another source: %+v, left %v", res, v.cat)
	}

	// a record that is already gone is done, not a failure
	q := newEidFakeFolder(t)
	q.firstRun(t)
	delete(q.cat, 12)
	res = eidRemoveOwned(true, own, q.primary, q.ops())
	if len(res.Failed) != 0 {
		t.Errorf("a record already gone: %+v", res)
	}
}

// The bespoke consent file of the first version of these tests is gone and nothing replaces it: no code of the regtest package reads a file
// to decide that the run may replace something.
func TestNoConsentFileInTheNamedReseedTests(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, banned := range []string{"eid-replace-consent", "eidReadConsent", "eidConsentCovers", "eidConsentPath", "preserveReplaced"} {
			if strings.Contains(string(src), banned) {
				t.Errorf("%s still holds %q", f, banned)
			}
		}
	}
}

// Every setting the run changes is written back, the ones a restore used to leave (Autoseed and the
// autorejoin methods) included, and a read after the restore is what was read before.
func TestEidSettingsRestore(t *testing.T) {
	c := &config.Config{}
	c.Autoseed, c.AutorejoinMysqldump, c.AutorejoinLogicalBackup, c.AutorejoinPhysicalBackup = true, true, true, true
	c.AutorejoinZFSFlashback, c.AutorejoinFlashback, c.AutorejoinForceRestore = true, true, true
	c.BackupVerificationRegisteredProven, c.BackupMysqldumpSplitDump, c.BackupArchiveRemoveOriginal = true, true, true
	c.ForceSlaveNoGtid, c.ForceSlaveGtid = true, true
	c.SchedulerBackupLogical, c.SchedulerBackupPhysical = true, true
	c.SchedulerJobsExecRemote, c.BackupLogicalType, c.BackupResticLocalRepository = "mysqldump", "mydumper", "/a/b"
	before := eidReadSettings(c)
	// what run() sets, and the archive attach (the repository setting, the removal)
	c.BackupVerificationRegisteredProven, c.SchedulerJobsExecRemote, c.BackupMysqldumpSplitDump, c.BackupLogicalType = false, "", false, "mysqldump"
	c.Autoseed = false
	c.AutorejoinMysqldump, c.AutorejoinLogicalBackup, c.AutorejoinPhysicalBackup = false, false, false
	c.AutorejoinZFSFlashback, c.AutorejoinFlashback, c.AutorejoinForceRestore = false, false, false
	c.BackupArchiveRemoveOriginal, c.BackupResticLocalRepository = false, "/run/own"
	c.SchedulerBackupLogical = false
	if eidReadSettings(c) == before {
		t.Fatal("the changes were not seen")
	}
	before.restore(c)
	if got := eidReadSettings(c); got != before {
		t.Fatalf("after restore %+v, before %+v", got, before)
	}
	if !c.Autoseed || !c.AutorejoinMysqldump || !c.AutorejoinForceRestore {
		t.Fatal("autoseed and the autorejoin methods are not back")
	}
}

// TestEidAttachWithPinnedModeKey reproduces a case met in a run: a cluster whose file pins
// backup-restic-aws. Connecting a run-owned entry alone leaves the mode at none, restic off (no restic
// manager would start); the mode setter the run now also calls turns it on and keeps the entry's own repository.
func TestEidAttachWithPinnedModeKey(t *testing.T) {
	conf := &config.Config{}
	conf.ImmuableFlagMap = map[string]interface{}{"backup-restic-aws": false}
	conf.BackupArchiveMode = config.ConstBackupArchiveModeNone
	name := "eid-1"
	if err := conf.SetArchiveSetting(name, "plugin", config.ArchivePluginForMode(config.ConstBackupArchiveModeResticLocal), false); err != nil {
		t.Fatal(err)
	}
	if err := conf.SetArchiveSetting(name, "local-repository", "/x/archive-eid-1/c", false); err != nil {
		t.Fatal(err)
	}
	if err := conf.SwitchArchive(name); err != nil {
		t.Fatal(err)
	}
	if conf.BackupRestic {
		t.Fatalf("expected the pinned key to leave restic off after SwitchArchive alone (the run's defect); mode=%q", conf.BackupArchiveMode)
	}
	if err := conf.ApplyArchiveMode(config.ConstBackupArchiveModeResticLocal); err != nil {
		t.Fatal(err)
	}
	if !conf.BackupRestic || conf.BackupArchiveMode != config.ConstBackupArchiveModeResticLocal {
		t.Fatalf("restic=%v mode=%q after the mode setter", conf.BackupRestic, conf.BackupArchiveMode)
	}
	if conf.AttachedArchive() != name || conf.BackupResticLocalRepository != "/x/archive-eid-1/c" {
		t.Fatalf("attached=%q repo=%q: the run's own entry and repository must stay", conf.AttachedArchive(), conf.BackupResticLocalRepository)
	}
}

func TestEidTerminalOutcome(t *testing.T) {
	ended := func(l string, id int64) *eidJob {
		return &eidJob{Label: l, ID: id, Accepted: true, Ended: true, State: 3}
	}
	refusedClean := &eidJob{Label: "R", ID: 9, ReqErr: "refused", Same: true}
	refusedDirty := &eidJob{Label: "D", ID: 8, ReqErr: "refused", Same: false}
	neverReturned := &eidJob{Label: "P", ID: 7} // registered before the call, never completed: no error, not accepted
	notEnded := &eidJob{Label: "N", ID: 6, Accepted: true}
	cases := []struct {
		name                          string
		jobs                          []*eidJob
		active, unreadable, ambiguous string
		want                          string
	}{
		{"none dispatched", nil, "", "", "", "NOT_APPLICABLE"},
		{"only a clean refusal", []*eidJob{refusedClean}, "", "", "", "NOT_APPLICABLE"},
		{"two ended, nothing active (the run of 12:53Z)", []*eidJob{ended("S1_X", 1), ended("F_Y", 2)}, "", "", "", "ENDED"},
		{"ended and a clean refusal", []*eidJob{ended("S1_X", 1), refusedClean}, "", "", "", "ENDED"},
		{"ended but a restore is shown active", []*eidJob{ended("S1_X", 1)}, "a reseeding state is set on db2", "", "", "UNRESOLVED"},
		{"a refusal that cannot be shown clean", []*eidJob{refusedDirty}, "", "", "", "UNRESOLVED"},
		{"a request that never returned", []*eidJob{ended("S1_X", 1), neverReturned}, "", "", "", "UNRESOLVED"},
		{"accepted, end not shown", []*eidJob{notEnded}, "", "", "", "UNRESOLVED"},
		{"cancelled row does not prove the restore ended", []*eidJob{{Label: "C", ID: 5, Accepted: true, Ended: true, State: 5, Result: "cancelled by user"}}, "", "", "", "UNRESOLVED"},
		{"the run is ambiguous", []*eidJob{ended("S1_X", 1)}, "", "", "x did not end", "UNRESOLVED"},
		{"the members cannot be read", []*eidJob{ended("S1_X", 1)}, "", "a server object is missing", "", "UNRESOLVED"},
		{"nothing dispatched but the members cannot be read is unresolved", nil, "", "a server object is missing", "", "UNRESOLVED"},
	}
	for _, c := range cases {
		got, detail := eidTerminalOutcome(c.jobs, c.active, c.unreadable, c.ambiguous)
		if got != c.want || detail == "" {
			t.Errorf("%s: %s (%s), want %s", c.name, got, detail, c.want)
		}
	}
}

func TestEidUnregisterRetry(t *testing.T) {
	busy := errors.New("busy")
	n := 0
	if err := eidUnregisterRetry(func() error {
		n++
		if n < 3 {
			return busy
		}
		return nil
	}, func() bool { return false }, busy, time.Second, time.Millisecond); err != nil || n != 3 {
		t.Fatalf("busy twice then ok: err=%v calls=%d", err, n)
	}
	if err := eidUnregisterRetry(func() error { return busy }, func() bool { return true }, busy, time.Second, time.Millisecond); err != nil {
		t.Fatalf("a record shown gone is success: %v", err)
	}
	other := errors.New("other")
	n = 0
	if err := eidUnregisterRetry(func() error { n++; return other }, func() bool { return false }, busy, time.Second, time.Millisecond); err != other || n != 1 {
		t.Fatalf("another error is returned at once: %v calls=%d", err, n)
	}
	if err := eidUnregisterRetry(func() error { return busy }, func() bool { return false }, busy, 5*time.Millisecond, time.Millisecond); err != busy {
		t.Fatalf("still busy after the bound: %v", err)
	}
}

// TestEidRowRangesDoNotOverlap: the scenarios of a run insert into one table whose id is the primary key.
// The plan the code uses (eidRowPlan) is pairwise disjoint and every id write in the source goes through it:
// addRows takes a plan block, not numbers, and the plan's blocks and markers are each used.
func TestEidRowRangesDoNotOverlap(t *testing.T) {
	plan := eidRowPlan()
	for i := range plan {
		if plan[i].From > plan[i].To {
			t.Errorf("%s: empty block [%d,%d]", plan[i].Name, plan[i].From, plan[i].To)
		}
		for j := i + 1; j < len(plan); j++ {
			if plan[i].From <= plan[j].To && plan[j].From <= plan[i].To {
				t.Errorf("%s [%d,%d] overlaps %s [%d,%d]", plan[i].Name, plan[i].From, plan[i].To, plan[j].Name, plan[j].From, plan[j].To)
			}
		}
	}
	if len(plan) != 16 {
		t.Errorf("the plan lists %d blocks: a block was added or removed, check the scenarios that use it", len(plan))
	}
	b, err := os.ReadFile("test_reseed_explicit_backup_id.go")
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	if m := regexp.MustCompile(`addRows\(\s*[0-9]`).FindAllString(src, -1); len(m) > 0 {
		t.Errorf("addRows is called with numbers (%d times): a scenario must take its block from eidRowPlan", len(m))
	}
	for _, name := range []string{"eidRowsSeed", "eidRowsS2", "eidRowsS4", "eidRowsRotate", "eidRowsS4b", "eidRowsS3", "eidRowsS5", "eidRowsS5Rotate", "eidRowsS5c"} {
		if !strings.Contains(src, name+",") && !strings.Contains(src, name+".") {
			t.Errorf("%s is in the plan but no scenario uses it", name)
		}
	}
	for _, mk := range []string{"eidMarkerCopy", "eidMarkerFallback", "eidMarkerHistorical", "eidMarkerUncovered", "eidMarkerCovered"} {
		if strings.Count(src, mk) < 3 { // the declaration, the plan and at least one use
			t.Errorf("%s is declared and planned but not used", mk)
		}
	}
}

// TestEidS5Wiring: S5 runs for both formats, after S4 and before S3 (S5's purge must not leave S3's local backups
// behind a purge they did not take), and S3 and S5 purge through the same guarded helper, never through a statement.
func TestEidS5Wiring(t *testing.T) {
	b, err := os.ReadFile("test_reseed_explicit_backup_id.go")
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	i4, i5, i3 := strings.Index(src, "r.scenarioHistoricalArchive() && r.ambiguous"), strings.Index(src, "r.scenarioUncoveredArchive() && r.ambiguous"), strings.Index(src, "r.scenarioCoverage()")
	if i4 < 0 || i5 < i4 || i3 < i5 {
		t.Errorf("the mysqldump flow must be S4, S5, S3 (positions %d %d %d)", i4, i5, i3)
	}
	if !strings.Contains(src, "ok = r.scenarioUncoveredArchive()") {
		t.Error("the mydumper flow does not run S5")
	}
	if strings.Count(src, "r.purgePast(") != 2 {
		t.Errorf("the scenarios must purge through purgePast only: %d calls", strings.Count(src, "r.purgePast("))
	}
	if strings.Contains(src, "PURGE BINARY LOGS") || strings.Contains(src, "PURGE MASTER LOGS") {
		t.Error("the regtest sends a purge statement itself: it must go through the product's guarded PurgeBinlogTo")
	}
	for _, c := range []string{"\"S5 the request for the uncovered archive-only backup B is refused\"", "not covered", "S5 control C: the request for the covered archive-only backup is accepted"} {
		if !strings.Contains(src, c) {
			t.Errorf("S5 lost %s", c)
		}
	}
}

// A run created reseedtest, its replica could not catch up (the restore of a control
// failed), and the end of the run returned before the drop: the schema stayed on the primary, the report did not
// say so, and the next run stopped at its preflight. These tests hold the decision and what is said.
func TestEidFixtureDecision(t *testing.T) {
	cases := []struct {
		name string
		f    eidFixtureFacts
		want bool
	}{
		{"created, restores ended, replica caught up", eidFixtureFacts{Created: true, Restore: "ENDED"}, true},
		{"created, no restore dispatched", eidFixtureFacts{Created: true, Restore: "NOT_APPLICABLE"}, true},
		{"created, the replica is behind or broken (the run that left it)", eidFixtureFacts{Created: true, Restore: "ENDED", ReplicaLagWhy: "SQL thread not caught up after 5m0s"}, true},
		{"created, replication stopped on an error", eidFixtureFacts{Created: true, Restore: "ENDED", ReplicaLagWhy: "replication stopped on an error"}, true},
		{"not created by the run: the name alone is no ownership", eidFixtureFacts{Created: false, Restore: "NOT_APPLICABLE"}, false},
		{"not created, whatever else holds", eidFixtureFacts{Created: false, Restore: "ENDED"}, false},
		{"created, a restore may still use it (ambiguous, alone)", eidFixtureFacts{Created: true, Ambiguous: "S4 did not end", Restore: "ENDED"}, false},
		{"created, a restore may still use it (ambiguous, outcome not read)", eidFixtureFacts{Created: true, Ambiguous: "S4 did not end"}, false},
		{"created, the members show a restore active", eidFixtureFacts{Created: true, Restore: "UNRESOLVED", RestoreWhy: "a reseeding state is set on db2"}, false},
	}
	for _, c := range cases {
		drop, why := eidFixtureDecision(c.f)
		if drop != c.want || why == "" {
			t.Errorf("%s: drop=%v (%s), want %v", c.name, drop, why, c.want)
		}
	}
}

func TestEidFixtureLeftover(t *testing.T) {
	const m, r = "db1:3306", "db2:3306"
	has := func(l []string, sub string) bool {
		for _, x := range l {
			if strings.Contains(x, sub) {
				return true
			}
		}
		return false
	}
	cases := []struct {
		name                      string
		f                         eidFixtureEnd
		wantCleanup, wantTopology string // a substring that must be said, "" = nothing at all
		forbid                    string // a substring that no entry may contain (a claim the evidence does not establish)
	}{
		{"success: dropped and gone from both", eidFixtureEnd{Created: true, Drop: true}, "", "", ""},
		{"not created by the run: nothing of the run's remains", eidFixtureEnd{Created: false}, "", "", ""},
		{"kept as unsafe: says it remains and why", eidFixtureEnd{Created: true, Drop: false, Why: "a restore of the run is not shown to have ended", PrimaryLeft: -1, ReplicaLeft: -1}, "was NOT dropped and remains on the primary db1:3306", "", ""},
		{"the drop failed", eidFixtureEnd{Created: true, Drop: true, DropErr: "DROP DATABASE: lock wait timeout", PrimaryLeft: 1, ReplicaLeft: -1}, "was not dropped on the primary db1:3306: DROP DATABASE: lock wait timeout", "", ""},
		{"the drop is accepted but the schema is still on the primary", eidFixtureEnd{Created: true, Drop: true, PrimaryLeft: 1, ReplicaLeft: 1}, "still on the primary db1:3306", "", ""},
		{"the primary could not be read after the drop: not claimed gone", eidFixtureEnd{Created: true, Drop: true, PrimaryLeft: -1, ReplicaLeft: 0}, "could not be read to show that the schema reseedtest is gone", "", ""},
		{"the replica is behind: dropped on the primary, replica not verified", eidFixtureEnd{Created: true, Drop: true, ReplicaLagWhy: "SQL thread not caught up", PrimaryLeft: 0, ReplicaLeft: 1}, "", "may remain on the replica until its SQL thread applies the drop", ""},
		{"the replica is behind but already without it", eidFixtureEnd{Created: true, Drop: true, ReplicaLagWhy: "SQL thread not caught up", PrimaryLeft: 0, ReplicaLeft: 0}, "", "is gone from it", ""},
		{"the replica could not be read: not claimed gone", eidFixtureEnd{Created: true, Drop: true, PrimaryLeft: 0, ReplicaLeft: -1}, "", "could not be read to show", ""},
		{"the replica still has it after the wait", eidFixtureEnd{Created: true, Drop: true, PrimaryLeft: 0, ReplicaLeft: 1}, "still on the replica db2:3306", "", ""},
		// the failed DROP and the replica that is behind (a simulated pair in the named regtest, the same facts here): the
		// cleanup says the drop failed, and nothing says the schema was dropped on the primary
		{"the drop failed and the replica is behind: no claim of a primary-side drop", eidFixtureEnd{Created: true, Drop: true, DropErr: "DROP DATABASE: lock wait timeout", ReplicaLagWhy: "SQL thread not caught up", PrimaryLeft: 1, ReplicaLeft: 1}, "was not dropped on the primary db1:3306: DROP DATABASE: lock wait timeout", "the drop on the primary is not confirmed", "was dropped on the primary"},
		{"the drop failed, the primary cannot be read, the replica is behind", eidFixtureEnd{Created: true, Drop: true, DropErr: "connection reset", ReplicaLagWhy: "replication stopped on an error", PrimaryLeft: -1, ReplicaLeft: -1}, "returned an error on the primary db1:3306 (connection reset), and the primary could not be read afterwards", "the drop on the primary is not confirmed", "was dropped on the primary"},
		{"the drop returned an error but the schema is not seen on the primary: the error does not establish the outcome", eidFixtureEnd{Created: true, Drop: true, DropErr: "connection reset", PrimaryLeft: 0, ReplicaLeft: 0}, "the error does not establish the outcome", "", "was not dropped on the primary"},
		{"the drop is accepted, the primary cannot be read, the replica is behind: no claim of a primary-side drop", eidFixtureEnd{Created: true, Drop: true, ReplicaLagWhy: "SQL thread not caught up", PrimaryLeft: -1, ReplicaLeft: 1}, "could not be read to show that the schema reseedtest is gone after the drop", "the drop on the primary is not confirmed", "was dropped on the primary"},
		{"the drop failed and the replica is behind but without the schema: only what was seen is said of the replica", eidFixtureEnd{Created: true, Drop: true, DropErr: "DROP DATABASE: lock wait timeout", ReplicaLagWhy: "SQL thread not caught up", PrimaryLeft: 1, ReplicaLeft: 0}, "was not dropped on the primary db1:3306", "is gone from it", "was dropped on the primary"},
		{"the drop failed on a replica that is caught up: no topology entry", eidFixtureEnd{Created: true, Drop: true, DropErr: "DROP DATABASE: lock wait timeout", PrimaryLeft: 1, ReplicaLeft: 1}, "was not dropped on the primary db1:3306", "", "was dropped on the primary"},
	}
	for _, c := range cases {
		cl, tp := eidFixtureLeftover(c.f, m, r)
		if (c.wantCleanup == "") != (len(cl) == 0) || (c.wantCleanup != "" && !has(cl, c.wantCleanup)) {
			t.Errorf("%s: cleanup %q, want %q", c.name, cl, c.wantCleanup)
		}
		if (c.wantTopology == "") != (len(tp) == 0) || (c.wantTopology != "" && !has(tp, c.wantTopology)) {
			t.Errorf("%s: topology %q, want %q", c.name, tp, c.wantTopology)
		}
		if c.forbid != "" && (has(cl, c.forbid) || has(tp, c.forbid)) {
			t.Errorf("%s: says %q, which the evidence does not establish: cleanup %q topology %q", c.name, c.forbid, cl, tp)
		}
	}
}

func TestEidLeftoverAdvice(t *testing.T) {
	cols := []string{"id:int(11)", "v:varchar(64)"}
	shaped := eidLeftoverAdvice([]string{"edge"}, cols, 1140, "2026-12-23 19:51:31")
	if !strings.Contains(shaped, "shape of the fixture a run of this test creates") || !strings.Contains(shaped, "1140 row(s)") ||
		!strings.Contains(shaped, "does not establish") || !strings.Contains(shaped, "never drops a schema it did not create") {
		t.Errorf("fixture shape: %s", shaped)
	}
	for name, tables := range map[string][]string{"an extra table": {"edge", "orders"}, "another table": {"orders"}, "empty": nil} {
		got := eidLeftoverAdvice(tables, cols, 3, "x")
		if !strings.Contains(got, "NOT the shape") || !strings.Contains(got, "may belong to someone else") {
			t.Errorf("%s: %s", name, got)
		}
	}
	// the right table with other columns is not the fixture either
	if got := eidLeftoverAdvice([]string{"edge"}, []string{"id:bigint(20)", "name:text"}, 3, "x"); !strings.Contains(got, "NOT the shape") {
		t.Errorf("edge with other columns: %s", got)
	}
}

// A preflight refusal changes nothing; a failure after the first change is another class of event. The
// report carries the stage, so the two are told apart without reading the scenarios.
func TestEidStageIsReported(t *testing.T) {
	src, err := os.ReadFile("test_reseed_explicit_backup_id.go")
	if err != nil {
		t.Fatal(err)
	}
	s := string(src)
	for _, want := range []string{`r.stage = "PREFLIGHT"`, `r.stage = "EXECUTED"`, `"stage": r.stage`} {
		if strings.Count(s, want) != 1 {
			t.Errorf("%q must appear once in the run and its report", want)
		}
	}
	at := func(sub string) int {
		i := strings.Index(s, sub)
		if i < 0 {
			t.Errorf("%q is missing: an order that compares with a missing call proves nothing", sub)
		}
		return i
	}
	// PREFLIGHT is the first thing run() does, EXECUTED comes after the preflight passed and after the folder was read once more,
	// before the first scenario writes
	if !(at("func (r *eidRun) run() bool {") < at(`r.stage = "PREFLIGHT"`) && at(`r.stage = "PREFLIGHT"`) < at("saved := eidReadSettings(cl.Conf)") &&
		at("saved := eidReadSettings(cl.Conf)") < at("if !r.preflight() {") && at("if !r.preflight() {") < at(`r.stage = "EXECUTED"`) &&
		at("if !r.confirmFolderEmpty() {") < at(`r.stage = "EXECUTED"`) && at(`r.stage = "EXECUTED"`) < at("r.scenarioLocal()")) {
		t.Error("the stage is PREFLIGHT from the first line of run, and EXECUTED only after the preflight passed and the folder was read again, before the scenarios")
	}
	// the rule about what the first backup replaces: refused in the preflight, read again before the writes, removal of the run's own at the end
	pf0 := s[at("func (r *eidRun) preflight() bool {"):]
	pf0 = pf0[:strings.Index(pf0, "\n}\n")]
	if !strings.Contains(pf0, "r.requireEmptyFolder()") {
		t.Error("the preflight must refuse a backup folder that holds anything of the tool")
	}
	cc := s[at("func (r *eidRun) conclude() bool {"):]
	cc = cc[:strings.Index(cc, "\n}\n")]
	for _, w := range []string{"r.settleArchive()", "r.removeCopies()", "r.removeOwnBackups()", "r.finish()"} {
		if !strings.Contains(cc, w) {
			t.Errorf("conclude() does not call %s", w)
		}
	}
	if !(strings.Index(cc, "r.settleArchive()") < strings.Index(cc, "r.removeCopies()") && strings.Index(cc, "r.removeCopies()") < strings.Index(cc, "r.removeOwnBackups()") &&
		strings.Index(cc, "r.removeOwnBackups()") < strings.Index(cc, "r.finish()")) {
		t.Error("the run's own backups are removed after the archive is put back and the copies removed, and before the final checks")
	}
	if !strings.Contains(cc, "!r.terminalEstablished()") || strings.Index(cc, "!r.terminalEstablished()") > strings.Index(cc, "r.settleArchive()") {
		t.Error("nothing is removed when a restore may still run (an end that is not established returns first)")
	}
	// the preflight itself writes nothing: no statement that changes data or a file, no job request
	pf := s[at("func (r *eidRun) preflight() bool {"):]
	pf = pf[:strings.Index(pf, "\n}\n")]
	for _, w := range []string{"eidExec(", "os.Remove", "os.Mkdir", "os.WriteFile", "os.Create", "os.OpenFile", "r.request(", "r.explicit(", "ReseedFromBackupID", "r.seedTable(", "r.restoreSettings(", "Conf.Set"} {
		if strings.Contains(pf, w) {
			t.Errorf("preflight() must stay read only, it contains %s", w)
		}
	}
}

func TestEidConfiguredRepoChanged(t *testing.T) {
	cases := []struct {
		name          string
		old           string
		before, after int
		want          bool
	}{
		{"read, unchanged", "/r", 3, 3, false},
		{"read, a snapshot appeared", "/r", 3, 4, true},
		{"read, a snapshot disappeared", "/r", 3, 2, true},
		{"read, the folder is gone (-1)", "/r", 3, -1, true},
		{"never read: the run ended in its preflight (the count was never taken)", "", 0, -1, false},
	}
	for _, c := range cases {
		if got := eidConfiguredRepoChanged(c.old, c.before, c.after); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// dropFixture is the step the end of the run and testReseedExplicitBackupIDCleanupReport share: what it does with the DROP and
// what it reads afterwards, with the operations replaced by recorders (no database).
func TestEidDropFixtureSteps(t *testing.T) {
	m, r := &cluster.ServerMonitor{}, &cluster.ServerMonitor{}
	run := &eidRun{edgeRun: &edgeRun{m: m, r: r}}
	counts := map[*cluster.ServerMonitor]int64{m: 1, r: 1}
	var dropped int
	ops := func(dropErr error, readErr map[*cluster.ServerMonitor]bool) eidFixtureOps {
		return eidFixtureOps{
			drop: func(s *cluster.ServerMonitor) error {
				dropped++
				if dropErr == nil {
					counts[m], counts[r] = 0, 0
				}
				return dropErr
			},
			count: func(s *cluster.ServerMonitor) (int64, error) {
				if readErr[s] {
					return 0, errors.New("unreadable")
				}
				return counts[s], nil
			},
		}
	}
	reset := func() { counts[m], counts[r], dropped = 1, 1, 0 }

	reset()
	if end := run.dropFixture(false, "kept", "", ops(nil, nil)); dropped != 0 || end.DropErr != "" || end.PrimaryLeft != -1 || end.ReplicaLeft != -1 {
		t.Errorf("a schema that is not to be dropped: %d drops, %+v", dropped, end)
	}
	reset()
	end := run.dropFixture(true, "", "behind", ops(errors.New("refused"), nil))
	if dropped != 1 || end.DropErr != "refused" || end.PrimaryLeft != 1 || end.ReplicaLeft != 1 || end.ReplicaLagWhy != "behind" {
		t.Errorf("failed drop, replica behind: %d drops, %+v", dropped, end)
	}
	reset()
	end = run.dropFixture(true, "", "", ops(nil, nil))
	if end.DropErr != "" || end.PrimaryLeft != 0 || end.ReplicaLeft != 0 {
		t.Errorf("drop confirmed on both members: %+v", end)
	}
	reset()
	end = run.dropFixture(true, "", "behind", ops(nil, map[*cluster.ServerMonitor]bool{m: true}))
	if end.DropErr != "" || end.PrimaryLeft != -1 || end.ReplicaLeft != 0 {
		t.Errorf("primary unreadable after an accepted drop: %+v", end)
	}
	cl, tp := eidFixtureLeftover(end, "db1", "db2")
	if strings.Contains(strings.Join(append(cl, tp...), "|"), "was dropped on the primary") {
		t.Errorf("an unread primary is reported as dropped: %q %q", cl, tp)
	}
}

// The named test is registered where the others are, and the end of the run uses the step the test exercises.
func TestEidCleanupReportIsWired(t *testing.T) {
	srv, err := os.ReadFile("../server/regtest.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(srv), `test.Name == "testReseedExplicitBackupIDCleanupReport"`) {
		t.Error("testReseedExplicitBackupIDCleanupReport is not dispatched by server/regtest.go")
	}
	src, err := os.ReadFile("test_reseed_explicit_backup_id.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(src), "r.dropFixture(drop, why, lag, eidRealFixtureOps)") || strings.Contains(string(src), `eidExec(e.m, "DROP DATABASE IF EXISTS reseedtest")`) {
		t.Error("finish() must drop through dropFixture with the real operations, so that the named test exercises the step the run uses")
	}
}
