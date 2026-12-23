// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/config"
	"github.com/sirupsen/logrus"
)

// The staging directory a request fetched an archived backup into belongs to the job that request
// armed. Whatever way the job ends, it is that job's to remove: an early refusal included (the primary
// is gone, the replica is no longer armed, the source is no longer monitored). Nothing else is removed
// with it, and a directory the job can not demonstrably own is left where it is, with the reason logged.

// armedArchiveRequest is a successful archive-only request by explicit id: the job is armed, nothing
// was sent to the replica, and the staging directory is the request's own.
type armedArchiveRequest struct {
	fx      *stageFixture
	a       *archived
	task    string
	seen    *seenStatements
	mock    sqlmock.Sqlmock
	work    string // the staging directory the request made
	payload string
	fetches int // the snapshots fetched by the request
}

func requestArchivedReseed(t *testing.T) *armedArchiveRequest {
	t.Helper()
	fx := newStageFixture(t)
	fx.cluster.Conf.SuperReadOnly = false
	a := fx.addArchived(100, "mysqldump", "mysqldump.sql.gz", "snapOld", fx.singleDump(dumpText(stageFile, stagePos, stageGtid, true)), stageFile, stagePos, stageGtid)
	gateDecoy(fx) // another valid backup in a snapshot of its own: a fallback would fetch it
	fx.cluster.SqlErrorLog, fx.cluster.SqlGeneralLog = logrus.New(), logrus.New()
	fx.cluster.Conf.Secrets = config.NewSecrets(map[string]config.Secret{"replication-credential": {Value: "repl:s3cr3t"}})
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
	mock.ExpectExec("STOP (SLAVE|REPLICA)") // left open: every statement sent is seen by the matcher

	if err := fx.cluster.ReseedFromBackupID(fx.replica, a.cat.Id); err != nil {
		t.Fatalf("the request is refused: %v", err)
	}
	task := "reseed" + a.cat.BackupTool
	if !fx.replica.HasReseedingState(task) {
		t.Fatal("the request did not arm the reseed job")
	}
	r := &armedArchiveRequest{fx: fx, a: a, task: task, seen: seen, mock: mock, fetches: len(fx.archive.restored)}
	if res := fx.replica.JobResults.Get(task); res != nil {
		r.payload = res.Payload
	}
	m := map[string]string{}
	if err := json.Unmarshal([]byte(r.payload), &m); err != nil {
		t.Fatal(err)
	}
	r.work = m[reseedStagedBackupWork]
	if r.work == "" || filepath.Dir(r.work) != fx.dir || !strings.HasPrefix(filepath.Base(r.work), archiveStageWorkPrefix) {
		t.Fatalf("the job does not name a staging directory of the backup directory: %q", r.work)
	}
	owner, err := readArchiveStageOwner(r.work)
	if err != nil || owner.Purpose != stagePurposeReseed || owner.BackupID != 100 || owner.Snapshot != "snapOld" || owner.Server != fx.primary.URL {
		t.Fatalf("the staging directory is not the request's own: %+v (%v)", owner, err)
	}
	if len(fx.archive.restored) != 1 || fx.archive.restored[0] != "snapOld" {
		t.Fatalf("the request fetched %q, want only snapOld", fx.archive.restored)
	}
	if got := seen.all(); len(got) != 0 {
		t.Fatalf("the request sent statements to the replica: %q", got)
	}
	return r
}

// run dispatches the armed job as the monitor does and waits for the dispatcher to end.
func (r *armedArchiveRequest) run() {
	r.fx.cluster.launchLogicalReseed(r.fx.replica)
	r.fx.cluster.tickWG.Wait()
}

// mustHaveFailedWithoutRestoring: the terminal state a job refused before its restore has, whichever
// refusal it was: a failure, the replica released, nothing sent to it, no other backup fetched.
func (r *armedArchiveRequest) mustHaveFailedWithoutRestoring(t *testing.T, why string) {
	t.Helper()
	res := r.fx.replica.JobResults.Get(r.task)
	if res == nil || res.State != JobStateErrorExec || res.Done != 1 || !strings.Contains(res.Result, why) {
		t.Errorf("the job did not end as a failure saying %q: %+v", why, res)
	}
	if r.fx.replica.HasReseedingState(r.task) || r.fx.replica.HasAnyReseedingState() {
		t.Errorf("the replica is still armed: %q", r.fx.replica.IsReseeding)
	}
	if got := r.seen.all(); len(got) != 0 {
		t.Errorf("statements reached the replica: %q", got)
	}
	if len(r.fx.archive.restored) != r.fetches {
		t.Errorf("another snapshot was fetched after the request: %q", r.fx.archive.restored)
	}
	if links := r.fx.replica.reseedStoppedLinkList(); len(links) != 0 {
		t.Errorf("the replica's link was changed: %v", links)
	}
}

// The primary is gone when the armed job is processed: it fails with "No master found" before the
// restore, nothing is sent, nothing else is fetched, and the staging directory the request made goes
// with the job. Left, it would make every later staging of the backup directory refuse (one at a time)
// until it is a day old.
func TestProcessReseedLogical_PrimaryGoneAfterArmingRemovesItsStagedCopy(t *testing.T) {
	r := requestArchivedReseed(t)
	r.fx.cluster.master = nil // the primary is no longer there

	r.run()

	r.mustHaveFailedWithoutRestoring(t, "No master found")
	if left := stagedWorkDirs(t, r.fx.dir); len(left) != 0 {
		t.Errorf("the job's staging directory is left in the backup directory: %v", left)
	}
	// the consequence of a leftover: the next staging of this backup directory
	r.fx.cluster.master = r.fx.primary
	if staged, err := r.fx.primary.stageArchivedBackup(r.a.cat); err != nil {
		t.Errorf("a later staging of the backup directory is refused: %v", err)
	} else {
		staged.cleanup(r.fx.dir)
	}
}

// Every refusal the job makes before it reads anything else of its payload, after a request armed it
// with a staged copy: the staging goes with the job, nothing is sent to the replica, the restore is
// not attempted, no other backup is taken in its place.
func TestProcessReseedLogical_EarlyRefusalsRemoveTheirStagedCopy(t *testing.T) {
	cases := []struct {
		name   string
		change func(r *armedArchiveRequest)
		direct bool // the job is called directly: the dispatcher would not launch it
		want   string
	}{
		{"the primary is gone", func(r *armedArchiveRequest) { r.fx.cluster.master = nil }, false, "No master found"},
		{"the replica is no longer armed", func(r *armedArchiveRequest) { r.fx.replica.SetInReseedBackup("") }, true, "is not in reseedmysqldump state"},
		{"the replica is armed for another task", func(r *armedArchiveRequest) { r.fx.replica.SetInReseedBackup("reseedmydumper") }, true, "is not in reseedmysqldump state"},
		{"super read-only and a replica that has it", func(r *armedArchiveRequest) {
			r.fx.cluster.Conf.SuperReadOnly = true
			r.fx.replica.DBVersion = mysqlVersion(t)
		}, false, "super read-only"},
		{"the replica is a replica of a ColumnStore cluster", func(r *armedArchiveRequest) { r.fx.cluster.Conf.TopologyTarget = config.TopoColumnstore }, false, "ColumnStore"},
		{"the source of the backup is no longer monitored", func(r *armedArchiveRequest) { r.fx.cluster.Servers = serverList{r.fx.replica} }, false, "no longer in the cluster"},
		{"the source is no longer monitored and the primary is gone", func(r *armedArchiveRequest) {
			r.fx.cluster.Servers = serverList{r.fx.replica}
			r.fx.cluster.master = nil
		}, false, "No master found"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := requestArchivedReseed(t)
			c.change(r)
			var err error
			if c.direct {
				err = r.fx.replica.ProcessReseedLogical(r.task)
				if err == nil || !strings.Contains(err.Error(), c.want) {
					t.Fatalf("got %v, want %q", err, c.want)
				}
			} else {
				r.run()
				r.mustHaveFailedWithoutRestoring(t, c.want)
			}
			if got := r.seen.all(); len(got) != 0 {
				t.Errorf("statements reached the replica: %q", got)
			}
			if len(r.fx.archive.restored) != r.fetches {
				t.Errorf("another snapshot was fetched after the request: %q", r.fx.archive.restored)
			}
			if left := stagedWorkDirs(t, r.fx.dir); len(left) != 0 {
				t.Errorf("the job's staging directory is left in the backup directory: %v", left)
			}
		})
	}
}

// A job that went as far as its restore, and failed there or after it, removes its own staging and
// nothing else of the backup directory: not the newer backup at the Dest the record names, not a file
// next to it, not another flow's directory. (The one-connection mock of these tests can not repoint
// the replica, so no job here ends in success: the removal is one deferred function, whatever the
// exit.)
func TestProcessReseedLogical_StagedJobEndsRemoveOnlyItsOwnStagedCopy(t *testing.T) {
	for _, c := range []struct {
		name   string
		client string // the mysql client: succeeds or fails
		want   string // how the job fails
	}{
		{"the restore completes and the job fails after it", "#!/bin/sh\ncat > /dev/null\nexit 0\n", "after the restore"},
		{"the restore fails", "#!/bin/sh\ncat > /dev/null\necho 'ERROR 1045 denied' >&2\nexit 1\n", "ERROR 1045"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := requestArchivedReseed(t)
			client := filepath.Join(t.TempDir(), "mysql")
			if err := os.WriteFile(client, []byte(c.client), 0o755); err != nil {
				t.Fatal(err)
			}
			r.fx.cluster.Conf.BackupMysqlclientPath = client
			// the replica answers every statement of the restore and its repoint
			r.mock.MatchExpectationsInOrder(false)
			for i := 0; i < 40; i++ {
				r.mock.ExpectExec(".*").WillReturnResult(sqlmock.NewResult(0, 0))
			}

			// what must survive the job: a file, another flow's staging directory, and the backup
			// that owns the Dest the record names (a newer one, written there since)
			newer := r.a.dest
			if err := os.WriteFile(newer, []byte("a newer backup"), 0o644); err != nil {
				t.Fatal(err)
			}
			bystander := filepath.Join(r.fx.dir, "notes.txt")
			other := r.fx.leftoverStage(time.Hour, stagePurposeVerification)
			otherFile := filepath.Join(other, "fetched")
			if err := os.WriteFile(bystander, []byte("keep"), 0o644); err != nil {
				t.Fatal(err)
			}
			// a verification holds its directory: the job's removal is not the sweep of the directory
			archiveStagesInUse.Store(filepath.Clean(other), stagePurposeVerification)
			t.Cleanup(func() { archiveStagesInUse.Delete(filepath.Clean(other)) })

			r.run()

			res := r.fx.replica.JobResults.Get(r.task)
			if res == nil || res.Done != 1 {
				t.Fatalf("the job did not end: %+v", res)
			}
			if res.State != JobStateErrorExec || !strings.Contains(res.Result, c.want) {
				t.Errorf("the job did not fail as the case says (%q): %+v", c.want, res)
			}
			if len(r.seen.all()) == 0 {
				t.Error("the job did not reach the replica: this case is for a job that went as far as its restore")
			}
			if _, err := os.Stat(r.work); !os.IsNotExist(err) {
				t.Errorf("the job's staging directory remains: %v", err)
			}
			for _, keep := range []string{bystander, otherFile, newer} {
				if _, err := os.Stat(keep); err != nil {
					t.Errorf("%s was removed with the job: %v", keep, err)
				}
			}
			if got, _ := os.ReadFile(newer); string(got) != "a newer backup" {
				t.Errorf("the newer backup at Dest was changed: %q", got)
			}
			if r.fx.replica.HasAnyReseedingState() {
				t.Errorf("the replica is still armed: %q", r.fx.replica.IsReseeding)
			}
		})
	}
}

// A job that carries no staged selection (the default reseed, a local backup chosen by id, a path)
// takes nothing of the backup directory with it when it is refused early, whatever other flows left
// there; and a payload that can not be read names nothing to remove.
func TestProcessReseedLogical_JobsWithoutAStagedSelectionLeaveStagingDirectoriesAlone(t *testing.T) {
	for _, c := range []struct {
		name    string
		payload func(t *testing.T, fx *stageFixture) string
	}{
		{"an unstaged job", func(t *testing.T, fx *stageFixture) string {
			p, err := buildLogicalReseedPayload("mysqldump", "", false, false, false, false, fx.replica.URL, logicalReseedUserRestoreAssessment{})
			if err != nil {
				t.Fatal(err)
			}
			return p
		}},
		{"a payload that is not JSON", func(t *testing.T, fx *stageFixture) string { return "{not json" }},
		{"no payload", func(t *testing.T, fx *stageFixture) string { return "" }},
	} {
		t.Run(c.name, func(t *testing.T) {
			fx := newStageFixture(t)
			fx.cluster.Conf.SuperReadOnly = false
			task := "reseedmysqldump"
			owned := fx.leftoverStage(48*time.Hour, stagePurposeReseed) // another reseed's, a leftover with an owner file
			unowned := fx.leftoverStage(48*time.Hour, "")               // a directory with no owner file
			verifying := fx.leftoverStage(time.Minute, stagePurposeVerification)
			fx.replica.SetInReseedBackup(task)
			if p := c.payload(t, fx); p != "" {
				fx.replica.JobsUpdatePayloadRuntimeOnly(task, p)
			}
			fx.cluster.master = nil
			before := treeOf(t, fx.cluster.Conf.WorkingDir)

			fx.cluster.launchLogicalReseed(fx.replica)
			fx.cluster.tickWG.Wait()

			res := fx.replica.JobResults.Get(task)
			if res == nil || res.State != JobStateErrorExec || !strings.Contains(res.Result, "No master found") {
				t.Errorf("the job did not end as the refusal it is: %+v", res)
			}
			sameTree(t, before, treeOf(t, fx.cluster.Conf.WorkingDir))
			for _, d := range []string{owned, unowned, verifying} {
				if _, err := os.Stat(d); err != nil {
					t.Errorf("%s was removed: %v", d, err)
				}
			}
		})
	}
}

// treeOf lists every path under root, with the target of each symbolic link and the size of each
// file: what a removal can change.
func treeOf(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			target, _ := os.Readlink(p)
			out = append(out, rel+" -> "+target)
		case info.Mode().IsRegular():
			out = append(out, rel+" "+info.Mode().String()+" "+strings.Repeat("x", int(info.Size()%7)))
		default:
			out = append(out, rel+"/")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(out)
	return out
}

func sameTree(t *testing.T, before, after []string) {
	t.Helper()
	if strings.Join(before, "\n") != strings.Join(after, "\n") {
		t.Errorf("the tree changed.\nbefore:\n%s\nafter:\n%s", strings.Join(before, "\n"), strings.Join(after, "\n"))
	}
}
