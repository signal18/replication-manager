// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/backupmgr"
	"github.com/sirupsen/logrus"
)

// What the staged copy of an explicit-id reseed is against the last archive verification of its backup,
// through the request: a passed verification of this backup, archive, snapshot and artifact whose
// scope (the artifact and its sidecars) is the one fetched, and whose files, size or digest the fetched
// copy does not have, refuses the request before the replica is touched. Every other result keeps the
// policy it had: a verification is no gate for a reseed.

// gateKinds are the backup formats a verification reads: their scope is the artifact and, for a
// single-file dump with split-out accounts and for an encrypted artifact, a sidecar.
func gateKinds(t *testing.T) []struct {
	name  string
	build func(fx *stageFixture) *archived
} {
	return []struct {
		name  string
		build func(fx *stageFixture) *archived
	}{
		{"mysqldump single file", func(fx *stageFixture) *archived {
			return fx.addArchived(1, "mysqldump", "mysqldump.sql.gz", "s1", fx.singleDump(dumpText(stageFile, stagePos, stageGtid, true)), stageFile, stagePos, stageGtid)
		}},
		{"mysqldump single file with its account sidecar", func(fx *stageFixture) *archived {
			a := fx.addArchived(1, "mysqldump", "mysqldump.sql.gz", "s1", fx.singleDump(dumpText(stageFile, stagePos, stageGtid, true)), stageFile, stagePos, stageGtid,
				func(cat, rec *backupmgr.BackupMetadata) { cat.SplitUser, rec.SplitUser = true, true })
			fx.archive.put("s1", mysqldumpUserSidecarPath(a.dest), gz(fx.t, "CREATE USER u;\n-- Dump completed on 2026-12-20\n"))
			return a
		}},
		{"splitdump folder", func(fx *stageFixture) *archived {
			return fx.addArchived(1, "mysqldump", "splitdump", "s1", fx.splitdump(stageFile, stagePos, stageGtid), stageFile, stagePos, stageGtid,
				func(cat, rec *backupmgr.BackupMetadata) { cat.SplitDump, rec.SplitDump = true, true })
		}},
		{"mydumper folder", func(fx *stageFixture) *archived {
			return fx.addArchived(1, "mydumper", "mydumper", "s1", fx.mydumper("binlog.000022", 355, "0-1-679", true), "binlog.000022", 355, "0-1-679")
		}},
		{"mysqldump encrypted (integrity sidecar)", func(fx *stageFixture) *archived {
			fx.enableEncryption("pw1")
			enc, em := fx.encryptedArtifact("mysqldump.sql.gz", func(st string) { os.WriteFile(st, gz(fx.t, dumpText(stageFile, stagePos, stageGtid, true)), 0o644) })
			return fx.addEncrypted(1, "mysqldump", "s1", enc, em, stageFile, stagePos, stageGtid)
		}},
	}
}

// gateRequest is what a request for backup a of fx, made as the API makes it, did.
type gateRequest struct {
	err        error
	armed      bool     // a reseed job is armed on the replica
	payload    string   // the payload of the job it armed
	statements []string // sent to the replica
	workDirs   []string // staging directories left in the backup directory
	wantID     int64    // the backup asked for
	wantSnap   string   // and the snapshot the catalogue records for it
	restored   []string // the snapshots fetched by the request, in order; nil when the archive is a real restic repository
	counted    bool     // restored is known
}

// gateDecoy records another archived backup, valid and at the same position, in a snapshot of its own: a
// request that took another backup than the one asked for would fetch it, and the snapshots fetched say so.
func gateDecoy(fx *stageFixture) {
	if fx.cluster.BackupMetaMap.Get(999) == nil {
		fx.addArchived(999, "mysqldump", "decoy.sql.gz", "sDecoy", fx.singleDump(dumpText(stageFile, stagePos, stageGtid, true)), stageFile, stagePos, stageGtid)
	}
}

// gateAsk asks for the reseed of the replica from backup a with the replica recording every statement
// it is sent (a request sends none) and the job recorded in memory.
func gateAsk(t *testing.T, fx *stageFixture, a *archived) gateRequest {
	t.Helper()
	if fx.archive != nil {
		gateDecoy(fx)
	}
	fx.cluster.SqlErrorLog, fx.cluster.SqlGeneralLog = logrus.New(), logrus.New()
	fx.cluster.Conf.Secrets = config.NewSecrets(map[string]config.Secret{
		"replication-credential": {Value: "repl:s3cr3t"},
		"db-servers-credential":  {Value: "root:pw1"}, // what an encrypted artifact is opened with
	})
	fx.cluster.Conf.SchedulerJobsMode = "api"
	seen := &seenStatements{}
	matcher := sqlmock.QueryMatcherFunc(func(expectedSQL, actualSQL string) error {
		seen.add(actualSQL)
		return sqlmock.QueryMatcherRegexp.Match(expectedSQL, actualSQL)
	})
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(matcher))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	fx.replica.Conn = sqlx.NewDb(db, "sqlmock")
	// one expectation left open, so that every statement sent is seen by the matcher
	mock.ExpectExec("STOP (SLAVE|REPLICA)")
	task := "reseed" + a.cat.BackupTool
	r := gateRequest{wantID: a.cat.Id, wantSnap: a.cat.ArchiveSnapshot("a1")}
	before := 0
	if fx.archive != nil {
		before = len(fx.archive.restored)
	}
	r.err = fx.cluster.ReseedFromBackupID(fx.replica, a.cat.Id)
	r.armed = fx.replica.HasReseedingState(task)
	if res := fx.replica.JobResults.Get(task); res != nil {
		r.payload = res.Payload
	}
	r.statements = seen.all()
	r.workDirs = stagedWorkDirs(t, fx.dir)
	if fx.archive != nil {
		r.counted, r.restored = true, append([]string(nil), fx.archive.restored[before:]...)
	}
	return r
}

// onlyItsSnapshot: the one fetch the request made read the snapshot of the backup asked for, and no
// other (the decoy's snapshot, the snapshot of another backup, is never read).
func (r gateRequest) onlyItsSnapshot(t *testing.T) {
	t.Helper()
	if r.counted && (len(r.restored) != 1 || r.restored[0] != r.wantSnap) {
		t.Fatalf("snapshots fetched %q, want only %q", r.restored, r.wantSnap)
	}
}

// refused: the request failed on the verification, nothing was armed, sent or left staged, and no
// other backup was chosen in its place (one fetch, no job, the catalogue's records are the ones the
// test left).
func (r gateRequest) mustBeRefused(t *testing.T, runID string) {
	t.Helper()
	if r.err == nil || !strings.Contains(r.err.Error(), "does not match the result of verification run "+runID+", which passed") {
		t.Fatalf("got %v, want the refusal naming verification run %s", r.err, runID)
	}
	if r.armed || r.payload != "" {
		t.Fatalf("a reseed job was armed for a copy known to differ: %q", r.payload)
	}
	if len(r.statements) != 0 {
		t.Fatalf("a statement reached the replica: %q", r.statements)
	}
	if len(r.workDirs) != 0 {
		t.Fatalf("the staging is left behind: %v", r.workDirs)
	}
	r.onlyItsSnapshot(t)
}

// proceeds: the request went on: the job is armed for the staged copy of this backup, read from the
// snapshot recorded for it, and the replica has not been touched.
func (r gateRequest) mustProceed(t *testing.T, id int64) {
	t.Helper()
	if r.err != nil {
		t.Fatalf("the request is refused: %v", r.err)
	}
	if !r.armed {
		t.Fatal("no reseed job is armed")
	}
	p := map[string]string{}
	if err := json.Unmarshal([]byte(r.payload), &p); err != nil {
		t.Fatalf("payload %q: %v", r.payload, err)
	}
	if !strings.Contains(p["backup_path"], archiveStageWorkPrefix) || p[reseedStagedBackupPath] != p["backup_path"] {
		t.Fatalf("the job does not restore the staged copy: %v", p)
	}
	if p[reseedStagedBackupID] != strconv.FormatInt(id, 10) || id != r.wantID {
		t.Fatalf("the job names backup %q, asked for %d: %v", p[reseedStagedBackupID], id, p)
	}
	if p[reseedStagedBackupSnapshot] != r.wantSnap || r.wantSnap == "" {
		t.Fatalf("the job names snapshot %q, the catalogue records %q for backup %d: %v", p[reseedStagedBackupSnapshot], r.wantSnap, id, p)
	}
	if len(r.statements) != 0 {
		t.Fatalf("a statement reached the replica: %q", r.statements)
	}
	if len(r.workDirs) != 1 {
		t.Fatalf("the staged copy the job owns: work %v", r.workDirs)
	}
	r.onlyItsSnapshot(t)
}

// verified runs the real integrity verification of the fetched copy and returns its recorded result.
func (fx *stageFixture) verified(a *archived) *backupmgr.BackupVerification {
	fx.t.Helper()
	v := fx.runArchived(a, levelIntegrity)
	if v == nil || v.Status != backupmgr.BackupVerificationPassed || v.Archive == nil || v.Archive.SHA256 == "" || v.Archive.Files == 0 {
		fx.t.Fatalf("the verification that sets the scene did not pass: %+v", v)
	}
	return v
}

// mutate replaces the verification the record holds with a copy whose archive copy mut changed.
func mutateVerification(a *archived, mut func(v *backupmgr.BackupVerification, c *backupmgr.VerifiedArchiveCopy)) {
	v := *a.cat.ArchiveVerification
	c := *v.Archive
	c.Sidecars = append([]string(nil), c.Sidecars...)
	v.Archive = &c
	mut(&v, &c)
	a.cat.ArchiveVerification = &v
}

// 1 and 6: the copy that passed is the copy fetched; nothing recorded, and results that are not a
// passed one of this very snapshot, go on as before.
func TestReseedFromBackupID_VerificationResultsThatDoNotRefuse(t *testing.T) {
	archive := "a1"
	other := func(mut func(c *backupmgr.VerifiedArchiveCopy)) func(v *backupmgr.BackupVerification, c *backupmgr.VerifiedArchiveCopy) {
		return func(v *backupmgr.BackupVerification, c *backupmgr.VerifiedArchiveCopy) { mut(c) }
	}
	// a result that would be a known mismatch were it a passed one of this snapshot
	differing := func(c *backupmgr.VerifiedArchiveCopy) { c.Files += 3; c.Size += 7; c.SHA256 = strings.Repeat("f", 64) }
	cases := []struct {
		name string
		mut  func(v *backupmgr.BackupVerification, c *backupmgr.VerifiedArchiveCopy) // nil: the record is left as the verification wrote it
		none bool                                                                    // no archive verification at all
	}{
		{"a passed verification and the same copy", nil, false},
		{"no verification recorded", nil, true},
		{"failed, this snapshot, the copy differs", func(v *backupmgr.BackupVerification, c *backupmgr.VerifiedArchiveCopy) {
			v.Status, v.Error = backupmgr.BackupVerificationFailed, "boom"
			differing(c)
		}, false},
		{"running, this snapshot, the copy differs", func(v *backupmgr.BackupVerification, c *backupmgr.VerifiedArchiveCopy) {
			v.Status = backupmgr.BackupVerificationRunning
			differing(c)
		}, false},
		{"skipped, the copy differs", func(v *backupmgr.BackupVerification, c *backupmgr.VerifiedArchiveCopy) {
			v.Status = backupmgr.BackupVerificationSkipped
			differing(c)
		}, false},
		{"passed, another snapshot, the copy differs", other(func(c *backupmgr.VerifiedArchiveCopy) { c.Snapshot = "other"; differing(c) }), false},
		{"passed, another archive, the copy differs", other(func(c *backupmgr.VerifiedArchiveCopy) { c.Archive = "other"; differing(c) }), false},
		{"passed, another backup, the copy differs", other(func(c *backupmgr.VerifiedArchiveCopy) { c.BackupID = 99; differing(c) }), false},
	}
	_ = archive
	for _, k := range gateKinds(t) {
		for _, c := range cases {
			t.Run(k.name+"/"+c.name, func(t *testing.T) {
				fx := newStageFixture(t)
				a := k.build(fx)
				fx.verified(a)
				before := a.cat.ArchiveVerification
				if c.none {
					a.cat.ArchiveVerification = nil
					before = nil
				} else if c.mut != nil {
					mutateVerification(a, c.mut)
					before = a.cat.ArchiveVerification
				}
				gateAsk(t, fx, a).mustProceed(t, a.cat.Id)
				if a.cat.ArchiveVerification != before {
					t.Fatal("the archive verification the record held was replaced")
				}
			})
		}
	}
}

// 2, 3, 4: a passed verification of this backup, archive, snapshot and artifact, over the scope
// fetched now: the copy with another file count, another total size or another content is refused.
func TestReseedFromBackupID_KnownMismatchOfAPassedVerificationIsRefused(t *testing.T) {
	cases := []struct {
		name string
		mut  func(c *backupmgr.VerifiedArchiveCopy)
	}{
		{"another file count", func(c *backupmgr.VerifiedArchiveCopy) { c.Files++ }},
		{"another file count, a digest of its own", func(c *backupmgr.VerifiedArchiveCopy) { c.Files += 3; c.SHA256 = strings.Repeat("f", 64) }},
		{"another total size", func(c *backupmgr.VerifiedArchiveCopy) { c.Size += 7 }},
		{"another total size, a digest of its own", func(c *backupmgr.VerifiedArchiveCopy) { c.Size++; c.SHA256 = strings.Repeat("f", 64) }},
		{"the same files and size, another content", func(c *backupmgr.VerifiedArchiveCopy) { c.SHA256 = strings.Repeat("f", 64) }},
		{"another count, size and content", func(c *backupmgr.VerifiedArchiveCopy) { c.Files += 2; c.Size *= 2; c.SHA256 = strings.Repeat("0", 64) }},
	}
	for _, k := range gateKinds(t) {
		for _, c := range cases {
			t.Run(k.name+"/"+c.name, func(t *testing.T) {
				fx := newStageFixture(t)
				a := k.build(fx)
				v := fx.verified(a)
				mutateVerification(a, func(_ *backupmgr.BackupVerification, cc *backupmgr.VerifiedArchiveCopy) { c.mut(cc) })
				recorded := a.cat.ArchiveVerification
				gateAsk(t, fx, a).mustBeRefused(t, v.RunID)
				if a.cat.ArchiveVerification != recorded {
					t.Fatal("the archive verification the record held was replaced")
				}
			})
		}
	}
}

// What this proves: the request refuses a fetched copy whose files differ from what a passed verification
// recorded, for changes the record's own size and file count do not see (a sidecar, which the record's size
// does not count; a folder of a record that holds no file count). What it does not: the archive is the
// fake one, which serves other bytes under the same snapshot id. A real restic snapshot is immutable, so
// this stands for a damaged or tampered repository, or a verification record that does not describe its
// snapshot; it is not a restic scenario.
func TestReseedFromBackupID_FakeArchiveServesOtherFilesForTheVerifiedSnapshot(t *testing.T) {
	t.Run("the account sidecar is another size", func(t *testing.T) {
		fx := newStageFixture(t)
		a := gateKinds(t)[1].build(fx)
		v := fx.verified(a)
		fx.archive.put("s1", mysqldumpUserSidecarPath(a.dest), gz(t, "CREATE USER u;\nCREATE USER v;\n-- Dump completed on 2026-12-20\n"))
		gateAsk(t, fx, a).mustBeRefused(t, v.RunID)
	})
	t.Run("the account sidecar is the same size, another content", func(t *testing.T) {
		fx := newStageFixture(t)
		a := gateKinds(t)[1].build(fx)
		v := fx.verified(a)
		old, _ := os.ReadFile(filepath.Join(fx.archive.root("s1"), mysqldumpUserSidecarPath(a.dest)))
		same := gz(t, "CREATE USER v;\n-- Dump completed on 2026-12-20\n") // "u" -> "v": the same length
		if len(same) != len(old) || string(same) == string(old) {
			t.Fatalf("the scene needs the same size and another content: %d and %d bytes", len(old), len(same))
		}
		fx.archive.put("s1", mysqldumpUserSidecarPath(a.dest), same)
		gateAsk(t, fx, a).mustBeRefused(t, v.RunID)
	})
	t.Run("a folder holds one file more", func(t *testing.T) {
		fx := newStageFixture(t)
		a := gateKinds(t)[3].build(fx)
		a.cat.FileCount, a.cat.Size = 0, 0 // a record that does not say what the folder holds
		a.rec.FileCount, a.rec.Size = 0, 0
		v := fx.verified(a)
		fx.archive.put("s1", filepath.Join(a.dest, "extra-file"), []byte("one file more"))
		gateAsk(t, fx, a).mustBeRefused(t, v.RunID)
	})
}

// 5: another scope, no scope or no comparison data in the result: it says nothing of this copy, the
// request goes on as it did, even when the numbers it recorded differ.
func TestReseedFromBackupID_NonComparableVerificationDoesNotRefuse(t *testing.T) {
	differing := func(c *backupmgr.VerifiedArchiveCopy) { c.Files += 3; c.Size += 7; c.SHA256 = strings.Repeat("f", 64) }
	cases := []struct {
		name string
		mut  func(c *backupmgr.VerifiedArchiveCopy)
	}{
		{"another artifact path", func(c *backupmgr.VerifiedArchiveCopy) { c.Artifact = "/elsewhere/x.sql.gz"; differing(c) }},
		{"another tool", func(c *backupmgr.VerifiedArchiveCopy) { c.Tool = "other-tool"; differing(c) }},
		{"a sidecar the copy does not hold", func(c *backupmgr.VerifiedArchiveCopy) {
			c.Sidecars = append(c.Sidecars, c.Artifact+".other")
			differing(c)
		}},
		{"the sidecars not recorded", func(c *backupmgr.VerifiedArchiveCopy) { c.Sidecars = nil; differing(c) }},
		{"no digest recorded", func(c *backupmgr.VerifiedArchiveCopy) { c.SHA256 = ""; c.Files += 3; c.Size += 7 }},
		{"no file count recorded", func(c *backupmgr.VerifiedArchiveCopy) { c.Files = 0; c.Size += 7; c.SHA256 = strings.Repeat("f", 64) }},
	}
	for _, k := range gateKinds(t) {
		for _, c := range cases {
			// the sidecar cases that change nothing for a backup that has none are not another scope
			if (c.name == "the sidecars not recorded") && !strings.Contains(k.name, "sidecar") {
				continue
			}
			t.Run(k.name+"/"+c.name, func(t *testing.T) {
				fx := newStageFixture(t)
				a := k.build(fx)
				fx.verified(a)
				mutateVerification(a, func(_ *backupmgr.BackupVerification, cc *backupmgr.VerifiedArchiveCopy) { c.mut(cc) })
				gateAsk(t, fx, a).mustProceed(t, a.cat.Id)
			})
		}
	}
}

// 7: a historical backup whose destination a newer backup of the same server owns: its verification is
// compared with its own staged copy, the newer backup is not the one chosen, and its record is not touched.
func TestReseedFromBackupID_HistoricalRecordSharingItsDestination(t *testing.T) {
	for _, c := range []struct {
		name    string
		mut     func(c *backupmgr.VerifiedArchiveCopy)
		refused bool
	}{
		{"same copy", nil, false},
		{"another file count", func(c *backupmgr.VerifiedArchiveCopy) { c.Files++ }, true},
		{"another size", func(c *backupmgr.VerifiedArchiveCopy) { c.Size++ }, true},
		{"another content", func(c *backupmgr.VerifiedArchiveCopy) { c.SHA256 = strings.Repeat("f", 64) }, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			fx := newStageFixture(t)
			a := fx.addArchived(100, "mysqldump", "mysqldump.sql.gz", "s1", fx.singleDump(dumpText(stageFile, stagePos, stageGtid, true)), stageFile, stagePos, stageGtid)
			newer := addLogicalBackup(t, fx.primary, 200, a.cat.EndTime.AddDate(0, 0, 1), "0-1-690")
			newer.Dest = a.dest
			newerVerification := newer.ArchiveVerification
			v := fx.verified(a)
			if c.mut != nil {
				mutateVerification(a, func(_ *backupmgr.BackupVerification, cc *backupmgr.VerifiedArchiveCopy) { c.mut(cc) })
			}
			r := gateAsk(t, fx, a)
			if c.refused {
				r.mustBeRefused(t, v.RunID)
			} else {
				r.mustProceed(t, 100)
				p := map[string]string{}
				json.Unmarshal([]byte(r.payload), &p)
				if p["staged_backup_id"] != "100" {
					t.Fatalf("the job does not name backup 100: %v", p)
				}
			}
			if newer.ArchiveVerification != newerVerification || fx.cluster.BackupMetaMap.Get(200) != newer {
				t.Fatal("the newer backup's record was touched")
			}
		})
	}
}

// A copy that can not be read for the comparison establishes nothing: not comparable, as before (the
// staging has its own checks of what the restore reads).
func TestAssociateStagedCopy_UnreadableCopyIsNotComparable(t *testing.T) {
	fx := newStageFixture(t)
	a := fx.addArchived(1, "mysqldump", "mysqldump.sql.gz", "s1", fx.singleDump(dumpText(stageFile, stagePos, stageGtid, true)), stageFile, stagePos, stageGtid)
	v := fx.verified(a)
	staged, err := fx.primary.stageArchivedBackup(a.cat)
	if err != nil {
		t.Fatal(err)
	}
	defer staged.cleanup(filepath.Clean(fx.primary.GetMyBackupDirectory()))
	if got := associateStagedCopy(v, 1, fx.cluster.Conf.AttachedArchive(), staged); got.State != stagedCopyIdentical {
		t.Fatalf("the scene: %s (%s)", got.State, got.Text)
	}
	if err := os.Remove(staged.Path); err != nil {
		t.Fatal(err)
	}
	// the file is gone: the digest can not be taken, whatever the numbers of the result are
	v2 := *v
	c := *v.Archive
	c.Files++
	v2.Archive = &c
	if got := associateStagedCopy(&v2, 1, fx.cluster.Conf.AttachedArchive(), staged); got.State != stagedCopyNotComparable {
		t.Fatalf("an unreadable copy: %s (%s), want %s", got.State, got.Text, stagedCopyNotComparable)
	}
}

// What this proves, over a real restic repository (the restic binary, a repository on disk): the
// verification fetches its copy by restic and records the scope it read; the request fetches the same
// snapshot by restic, stages and checks it, finds the copy identical to what the verification recorded
// and arms the job for the staged copy of that backup and snapshot ("the copy that passed"); with the
// verification's recorded file count changed in memory (the repository is not altered), the request is
// refused before a job is armed ("another file count").
// What it does not: the test stops at the armed job. The job is not run (no ProcessReseedLogical, no
// statement to the replica, no mysql, mysqldump or myloader restore); the position coverage is a fake probe;
// fetches are not counted for a real repository, so the snapshot read is shown by the payload and by the
// staging directory only; a change of the files in the repository is not exercised (see the fake-archive
// test above).
func TestReseedFromBackupID_RealRestic_RequestComparedWithPassedVerification(t *testing.T) {
	kinds := []struct {
		name  string
		tool  string
		dest  string
		build func(fx *stageFixture, dest string) *backupmgr.BackupMetadata
	}{
		{"mysqldump with its account sidecar", "mysqldump", "mysqldump.sql.gz", func(fx *stageFixture, dest string) *backupmgr.BackupMetadata {
			stageTestCopyTree(t, fx.singleDump(dumpText(stageFile, stagePos, stageGtid, true)), dest)
			if err := os.WriteFile(mysqldumpUserSidecarPath(dest), gz(t, "CREATE USER u;\n-- Dump completed on 2026-12-20\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			size, files := fx.fileCountAndSize(dest)
			return &backupmgr.BackupMetadata{Id: 1, BackupMethod: backupmgr.BackupMethodLogical, BackupTool: "mysqldump", Source: fx.primary.URL, Dest: dest, Completed: true,
				SplitUser: true, BinLogFileName: stageFile, BinLogFilePos: stagePos, BinLogGtid: stageGtid, Size: size, FileCount: files}
		}},
		{"mydumper folder", "mydumper", "mydumper", func(fx *stageFixture, dest string) *backupmgr.BackupMetadata {
			stageTestCopyTree(t, fx.mydumper("binlog.000022", 355, "0-1-679", true), dest)
			size, files := fx.fileCountAndSize(dest)
			return &backupmgr.BackupMetadata{Id: 1, BackupMethod: backupmgr.BackupMethodLogical, BackupTool: "mydumper", Source: fx.primary.URL, Dest: dest, Completed: true,
				BinLogFileName: "binlog.000022", BinLogFilePos: 355, BinLogGtid: "0-1-679", Size: size, FileCount: files}
		}},
	}
	for _, k := range kinds {
		for _, mismatch := range []bool{false, true} {
			name := k.name + "/the copy that passed"
			if mismatch {
				name = k.name + "/another file count"
			}
			t.Run(name, func(t *testing.T) {
				fx := newStageFixtureWith(t, false)
				restic := newRealRestic(t, fx.cluster)
				dest := filepath.Join(fx.dir, k.dest)
				m := k.build(fx, dest)
				raw, _ := json.Marshal(m)
				if err := os.WriteFile(filepath.Join(fx.dir, k.tool+".meta.json"), raw, 0o644); err != nil {
					t.Fatal(err)
				}
				snap := restic.backup(fx.dir)
				cat := *m
				cat.OriginalRemoved, cat.Replaced = true, true
				cat.SetArchiveSnapshot("a1", snap)
				os.RemoveAll(dest)
				os.Remove(mysqldumpUserSidecarPath(dest))
				fx.cluster.BackupMetaMap.Set(1, &cat)
				a := &archived{cat: &cat, dest: dest}
				v := fx.runArchived(a, levelIntegrity)
				if v == nil || v.Status != backupmgr.BackupVerificationPassed || v.Archive == nil || v.Archive.SHA256 == "" {
					t.Fatalf("the verification that sets the scene did not pass: %+v", v)
				}
				if mismatch {
					mutateVerification(a, func(_ *backupmgr.BackupVerification, c *backupmgr.VerifiedArchiveCopy) { c.Files++ })
					gateAsk(t, fx, a).mustBeRefused(t, v.RunID)
					return
				}
				gateAsk(t, fx, a).mustProceed(t, 1)
			})
		}
	}
}

// A result that matches in backup, archive, snapshot, artifact, file count and size, and has another
// digest, was refused before the scope was looked at, whatever its tool or sidecars say: the files it
// read and the files fetched are as many and as large, and are not the same bytes. That is kept.
func TestReseedFromBackupID_SameCountAndSizeOtherDigestIsRefusedWhateverTheScope(t *testing.T) {
	other := strings.Repeat("f", 64)
	cases := []struct {
		name string
		mut  func(c *backupmgr.VerifiedArchiveCopy)
	}{
		{"the tool is not recorded", func(c *backupmgr.VerifiedArchiveCopy) { c.Tool = ""; c.SHA256 = other }},
		{"another tool", func(c *backupmgr.VerifiedArchiveCopy) { c.Tool = "other-tool"; c.SHA256 = other }},
		{"the sidecars are not recorded", func(c *backupmgr.VerifiedArchiveCopy) { c.Sidecars = nil; c.SHA256 = other }},
		{"another sidecar", func(c *backupmgr.VerifiedArchiveCopy) { c.Sidecars = []string{c.Artifact + ".other"}; c.SHA256 = other }},
		{"another sidecar added", func(c *backupmgr.VerifiedArchiveCopy) {
			c.Sidecars = append(append([]string(nil), c.Sidecars...), c.Artifact+".other")
			c.SHA256 = other
		}},
	}
	for _, k := range gateKinds(t) {
		for _, c := range cases {
			t.Run(k.name+"/"+c.name, func(t *testing.T) {
				fx := newStageFixture(t)
				a := k.build(fx)
				v := fx.verified(a)
				mutateVerification(a, func(_ *backupmgr.BackupVerification, cc *backupmgr.VerifiedArchiveCopy) { c.mut(cc) })
				got := a.cat.ArchiveVerification.Archive
				if got.Files != v.Archive.Files || got.Size != v.Archive.Size || got.SHA256 == v.Archive.SHA256 {
					t.Fatalf("the scene is the same count and size with another digest: %+v", got)
				}
				gateAsk(t, fx, a).mustBeRefused(t, v.RunID)
			})
		}
	}
}

// archiveOfResult is the "archive" object of a result, as its serialized record holds it.
func serializedWithoutSize(t *testing.T, v *backupmgr.BackupVerification) *backupmgr.BackupVerification {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	arch := m["archive"].(map[string]any)
	delete(arch, "size") // what omitempty writes for a size of zero, and what an incomplete or older record lacks
	raw, _ = json.Marshal(m)
	out := &backupmgr.BackupVerification{}
	if err := json.Unmarshal(raw, out); err != nil {
		t.Fatal(err)
	}
	if out.Archive == nil || out.Archive.Size != 0 || out.Archive.Files != v.Archive.Files || out.Archive.SHA256 != v.Archive.SHA256 || out.Archive.Files <= 0 {
		t.Fatalf("the scene is a result with its count and digest and no size: %+v", out.Archive)
	}
	return out
}

// A passed result whose serialized record has no size (omitempty writes none for zero) but a file count
// and a digest, while the staged copy has bytes: a record that lacks one of its comparison data, which
// never refused, whatever its digest or its count. Size zero and size absent can not be told apart in
// the record, so a size of zero is not taken for a difference.
func TestReseedFromBackupID_ResultWithoutSizeDoesNotRefuse(t *testing.T) {
	cases := []struct {
		name string
		mut  func(c *backupmgr.VerifiedArchiveCopy)
	}{
		{"the digest and the count match", nil},
		{"the digest differs", func(c *backupmgr.VerifiedArchiveCopy) { c.SHA256 = strings.Repeat("f", 64) }},
		{"the count differs", func(c *backupmgr.VerifiedArchiveCopy) { c.Files += 2 }},
		{"the count and the digest differ", func(c *backupmgr.VerifiedArchiveCopy) { c.Files += 2; c.SHA256 = strings.Repeat("f", 64) }},
	}
	for _, k := range gateKinds(t) {
		for _, c := range cases {
			t.Run(k.name+"/"+c.name, func(t *testing.T) {
				fx := newStageFixture(t)
				a := k.build(fx)
				v := fx.verified(a)
				if v.Archive.Size <= 0 {
					t.Fatalf("the scene needs a result that recorded a size: %+v", v.Archive)
				}
				if c.mut != nil {
					mutateVerification(a, func(_ *backupmgr.BackupVerification, cc *backupmgr.VerifiedArchiveCopy) { c.mut(cc) })
				}
				a.cat.ArchiveVerification = serializedWithoutSize(t, a.cat.ArchiveVerification)
				gateAsk(t, fx, a).mustProceed(t, a.cat.Id)
			})
		}
	}
}

// The same record with the size written as zero is the same record: the size is not in the serialized
// result either way.
func TestVerifiedArchiveCopy_ZeroSizeIsNotWritten(t *testing.T) {
	raw, err := json.Marshal(backupmgr.VerifiedArchiveCopy{Archive: "a1", Snapshot: "s", Files: 2, Size: 0, SHA256: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"size"`) {
		t.Fatalf("a zero size is written: %s", raw)
	}
	var c backupmgr.VerifiedArchiveCopy
	if err := json.Unmarshal([]byte(`{"archive":"a1","snapshot":"s","files":2,"size":0,"sha256":"x"}`), &c); err != nil || c.Size != 0 || c.Files != 2 {
		t.Fatalf("an explicit zero size: %+v, %v", c, err)
	}
}

// A copy whose files are all empty (total size zero) is compared as before: with a result that recorded
// the same count and, as a zero is not written, no size, another digest differs and the same digest is
// identical. Such a passed result can exist (see TestArchivedMysqldumpWithoutHeaderOrPosition). A request
// for a single-file mysqldump does not reach the comparison with an empty copy, because its staging refuses
// a dump with no header and footer; the comparison is made directly here, on a staged copy built by hand.
func TestAssociateStagedCopy_ZeroSizeCopyKeepsItsDigestComparison(t *testing.T) {
	work := t.TempDir()
	dest := "/backups/c1/db1_3306/empty.sql.gz"
	if err := os.MkdirAll(filepath.Dir(filepath.Join(work, dest)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, dest), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	staged := &stagedArchiveBackup{ID: 1, Snapshot: "s", Dest: dest, Work: work, Wanted: []string{dest}, Meta: backupmgr.BackupMetadata{BackupTool: "mysqldump"}}
	digest, files, size, err := stagedContentDigest(work, staged.Wanted)
	if err != nil || files != 1 || size != 0 {
		t.Fatalf("the scene: %d file(s), %d bytes, %v", files, size, err)
	}
	result := func(sha string) *backupmgr.BackupVerification {
		return &backupmgr.BackupVerification{Status: backupmgr.BackupVerificationPassed, Archive: &backupmgr.VerifiedArchiveCopy{
			Archive: "a1", Snapshot: "s", BackupID: 1, Tool: "mysqldump", Artifact: dest, Files: 1, SHA256: sha}}
	}
	if got := associateStagedCopy(result(digest), 1, "a1", staged); got.State != stagedCopyIdentical {
		t.Fatalf("the same digest: %s (%s)", got.State, got.Text)
	}
	if got := associateStagedCopy(result(strings.Repeat("f", 64)), 1, "a1", staged); got.State != stagedCopyDiffers {
		t.Fatalf("another digest of the same empty copy: %s (%s), want %s", got.State, got.Text, stagedCopyDiffers)
	}
}

// An empty artifact named .gz is not a gzip stream: its verification fails. This says nothing of an empty
// uncompressed artifact, which passes the integrity level when the record holds no position
// (TestArchivedMysqldumpWithoutHeaderOrPosition).
func TestVerifyArchivedBackup_EmptyGzipArtifactFails(t *testing.T) {
	fx := newStageFixture(t)
	empty := filepath.Join(t.TempDir(), "mysqldump.sql.gz")
	if err := os.WriteFile(empty, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	a := fx.addArchived(1, "mysqldump", "mysqldump.sql.gz", "s1", empty, stageFile, stagePos, stageGtid, func(cat, rec *backupmgr.BackupMetadata) { cat.Size, rec.Size = 0, 0 })
	v := fx.runArchived(a, levelIntegrity)
	if v == nil || v.Status == backupmgr.BackupVerificationPassed {
		t.Fatalf("an empty .gz artifact passed its verification: %+v", v)
	}
}
