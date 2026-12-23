// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/signal18/replication-manager/utils/misc"
	"github.com/signal18/replication-manager/utils/s18log"
)

// What a job may remove of the backup directory when it ends: the staging directory it can show is its
// own, and nothing else. These tests call the removal with payloads and directories that are absent,
// malformed, inconsistent, outside the backup directory, symbolic links, another flow's: each leaves
// the whole tree as it was and says why in the log.

// capturedLog makes the cluster keep its log lines and returns a reader of them.
func capturedLog(t *testing.T, cl *Cluster) func() string {
	t.Helper()
	tl := s18log.NewTermLog(64)
	cl.tlog = &tl
	cl.Conf.Verbose = true
	return func() string {
		tl.L.Lock()
		defer tl.L.Unlock()
		return strings.Join(tl.Buffer, "\n")
	}
}

// ownedStage makes a staging work directory in dir as the staging does for backup 100 of snapOld
// staged for db1 (mod changes the owner file), with some fetched content.
func ownedStage(t *testing.T, dir string, mod func(o *archiveStageOwner)) string {
	t.Helper()
	work, err := os.MkdirTemp(dir, archiveStageWorkPrefix)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(work, "fetched", "deep"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "fetched", "deep", "dump.sql.gz"), []byte("dump"), 0o644); err != nil {
		t.Fatal(err)
	}
	o := archiveStageOwner{Schema: 1, Purpose: stagePurposeReseed, BackupID: 100, Snapshot: "snapOld", Server: "db1:3306", Started: time.Now()}
	if mod != nil {
		mod(&o)
	}
	if err := writeArchiveStageOwner(work, o); err != nil {
		t.Fatal(err)
	}
	return work
}

func jobStaged(work string) *stagedArchiveBackup {
	return &stagedArchiveBackup{ID: 100, Source: "db1:3306", Snapshot: "snapOld", Work: work}
}

func TestRemoveJobStagedWork_RemovesItsOwnAndOnlyItsOwn(t *testing.T) {
	fx := newStageFixture(t)
	own := ownedStage(t, fx.dir, nil)
	otherReseed := ownedStage(t, fx.dir, func(o *archiveStageOwner) { o.BackupID, o.Snapshot = 101, "snapOther" })
	verification := ownedStage(t, fx.dir, func(o *archiveStageOwner) { o.Purpose, o.RunID = stagePurposeVerification, "run-1" })
	archiveStagesInUse.Store(filepath.Clean(own), stagePurposeReseed)
	archiveStagesInUse.Store(filepath.Clean(verification), stagePurposeVerification)
	t.Cleanup(func() {
		archiveStagesInUse.Delete(filepath.Clean(own))
		archiveStagesInUse.Delete(filepath.Clean(verification))
	})
	note := filepath.Join(fx.dir, "notes.txt")
	os.WriteFile(note, []byte("keep"), 0o644)
	logs := capturedLog(t, fx.cluster)

	fx.replica.removeJobStagedWork("reseedmysqldump", jobStaged(own))

	if _, err := os.Lstat(own); !os.IsNotExist(err) {
		t.Fatalf("its own staging directory remains: %v", err)
	}
	for _, keep := range []string{otherReseed, verification, note, filepath.Join(otherReseed, "fetched", "deep", "dump.sql.gz")} {
		if _, err := os.Lstat(keep); err != nil {
			t.Errorf("%s was removed: %v", keep, err)
		}
	}
	if _, held := archiveStagesInUse.Load(filepath.Clean(own)); held {
		t.Error("the removed directory is still registered in use")
	}
	if purpose, held := archiveStagesInUse.Load(filepath.Clean(verification)); !held || purpose != stagePurposeVerification {
		t.Error("the verification's registration was changed")
	}
	if !strings.Contains(logs(), "Removed the staged copy "+own) {
		t.Errorf("the removal is not logged: %s", logs())
	}
	// again, as a second exit of the same job would: nothing is there, nothing else is touched
	before := treeOf(t, fx.cluster.Conf.WorkingDir)
	fx.replica.removeJobStagedWork("reseedmysqldump", jobStaged(own))
	sameTree(t, before, treeOf(t, fx.cluster.Conf.WorkingDir))
}

func TestRemoveJobStagedWork_NoStagedSelectionRemovesNothing(t *testing.T) {
	fx := newStageFixture(t)
	foreign := ownedStage(t, fx.dir, nil)
	before := treeOf(t, fx.cluster.Conf.WorkingDir)
	fx.replica.removeJobStagedWork("reseedmysqldump", nil)
	sameTree(t, before, treeOf(t, fx.cluster.Conf.WorkingDir))
	if _, err := os.Lstat(foreign); err != nil {
		t.Fatal(err)
	}
}

func TestRemoveJobStagedWork_LeavesWhatItCannotShowIsItsOwn(t *testing.T) {
	type tc struct {
		name  string
		build func(t *testing.T, fx *stageFixture) (staged *stagedArchiveBackup)
		why   string // the reason the log gives
	}
	same := func(mod func(o *archiveStageOwner)) func(t *testing.T, fx *stageFixture) *stagedArchiveBackup {
		return func(t *testing.T, fx *stageFixture) *stagedArchiveBackup {
			return jobStaged(ownedStage(t, fx.dir, mod))
		}
	}
	payload := func(mod func(s *stagedArchiveBackup)) func(t *testing.T, fx *stageFixture) *stagedArchiveBackup {
		return func(t *testing.T, fx *stageFixture) *stagedArchiveBackup {
			s := jobStaged(ownedStage(t, fx.dir, nil))
			mod(s)
			return s
		}
	}
	cases := []tc{
		{"no owner file", func(t *testing.T, fx *stageFixture) *stagedArchiveBackup {
			w := ownedStage(t, fx.dir, nil)
			os.Remove(filepath.Join(w, archiveStageOwnerFile))
			return jobStaged(w)
		}, "has no owner file"},
		{"an owner file that is not JSON", func(t *testing.T, fx *stageFixture) *stagedArchiveBackup {
			w := ownedStage(t, fx.dir, nil)
			os.WriteFile(filepath.Join(w, archiveStageOwnerFile), []byte("{not json"), 0o600)
			return jobStaged(w)
		}, "is not readable"},
		{"an owner file of no known schema", same(func(o *archiveStageOwner) { o.Schema = 7 }), "is not readable"},
		{"an owner file without a start time", same(func(o *archiveStageOwner) { o.Started = time.Time{} }), "is not readable"},
		{"a verification's directory", same(func(o *archiveStageOwner) { o.Purpose, o.RunID = stagePurposeVerification, "run-9" }), "not to a reseed"},
		{"a reseed directory carrying a run id", same(func(o *archiveStageOwner) { o.RunID = "run-9" }), "not to a reseed"},
		{"another backup's directory", same(func(o *archiveStageOwner) { o.BackupID = 101 }), "belongs to backup 101"},
		{"another snapshot's directory", same(func(o *archiveStageOwner) { o.Snapshot = "snapNew" }), "holds snapshot snapNew"},
		{"another source's directory", same(func(o *archiveStageOwner) { o.Server = "db2:3306" }), "was staged for db2:3306"},
		{"an owner file that is a link to another one", func(t *testing.T, fx *stageFixture) *stagedArchiveBackup {
			w := ownedStage(t, fx.dir, nil)
			real := filepath.Join(t.TempDir(), "owner.json")
			raw, _ := os.ReadFile(filepath.Join(w, archiveStageOwnerFile))
			os.WriteFile(real, raw, 0o600)
			os.Remove(filepath.Join(w, archiveStageOwnerFile))
			os.Symlink(real, filepath.Join(w, archiveStageOwnerFile))
			return jobStaged(w)
		}, "not a regular file"},
		{"a link named as a staging directory, to a valid one elsewhere", func(t *testing.T, fx *stageFixture) *stagedArchiveBackup {
			target := ownedStage(t, t.TempDir(), nil)
			link := filepath.Join(fx.dir, archiveStageWorkPrefix+"link")
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
			return jobStaged(link)
		}, "not a plain directory"},
		{"a file named as a staging directory", func(t *testing.T, fx *stageFixture) *stagedArchiveBackup {
			f := filepath.Join(fx.dir, archiveStageWorkPrefix+"file")
			os.WriteFile(f, []byte("x"), 0o644)
			return jobStaged(f)
		}, "not a plain directory"},
		{"a valid directory outside the backup directory", func(t *testing.T, fx *stageFixture) *stagedArchiveBackup {
			return jobStaged(ownedStage(t, t.TempDir(), nil))
		}, "is not a staging directory of"},
		{"the backup directory itself", func(t *testing.T, fx *stageFixture) *stagedArchiveBackup {
			ownedStage(t, fx.dir, nil)
			return jobStaged(fx.dir)
		}, "is not a staging directory of"},
		{"a directory of the backup directory that is not a staging one", func(t *testing.T, fx *stageFixture) *stagedArchiveBackup {
			d := filepath.Join(fx.dir, "keepme")
			os.MkdirAll(d, 0o755)
			writeArchiveStageOwner(d, archiveStageOwner{Schema: 1, Purpose: stagePurposeReseed, BackupID: 100, Snapshot: "snapOld", Server: "db1:3306", Started: time.Now()})
			return jobStaged(d)
		}, "is not a staging directory of"},
		{"below a staging directory, not directly under the backup directory", func(t *testing.T, fx *stageFixture) *stagedArchiveBackup {
			outer := ownedStage(t, fx.dir, nil)
			inner := filepath.Join(outer, archiveStageWorkPrefix+"inner")
			os.MkdirAll(inner, 0o755)
			writeArchiveStageOwner(inner, archiveStageOwner{Schema: 1, Purpose: stagePurposeReseed, BackupID: 100, Snapshot: "snapOld", Server: "db1:3306", Started: time.Now()})
			return jobStaged(inner)
		}, "is not a staging directory of"},
		{"a path that goes up and into another server's backup directory", func(t *testing.T, fx *stageFixture) *stagedArchiveBackup {
			other := filepath.Join(filepath.Dir(fx.dir), "db2_3306")
			os.MkdirAll(other, 0o755)
			w := ownedStage(t, other, nil)
			return jobStaged(filepath.Join(fx.dir, archiveStageWorkPrefix+"x", "..", "..", "db2_3306", filepath.Base(w)))
		}, "is not a staging directory of"},
		{"another server's backup directory", func(t *testing.T, fx *stageFixture) *stagedArchiveBackup {
			other := filepath.Join(filepath.Dir(fx.dir), "db2_3306")
			os.MkdirAll(other, 0o755)
			return jobStaged(ownedStage(t, other, nil))
		}, "is not a staging directory of"},
		{"another cluster's backup directory", func(t *testing.T, fx *stageFixture) *stagedArchiveBackup {
			other := filepath.Join(filepath.Dir(filepath.Dir(fx.dir)), "c2", "db1_3306")
			os.MkdirAll(other, 0o755)
			return jobStaged(ownedStage(t, other, nil))
		}, "is not a staging directory of"},
		{"a payload without a staging directory", payload(func(s *stagedArchiveBackup) { s.Work = "" }), "names no staging directory"},
		{"a payload without a snapshot", payload(func(s *stagedArchiveBackup) { s.Snapshot = "" }), "does not identify its staged backup"},
		{"a payload without a backup id", payload(func(s *stagedArchiveBackup) { s.ID = 0 }), "does not identify its staged backup"},
		{"a payload without a source", payload(func(s *stagedArchiveBackup) { s.Source = "" }), "does not identify its staged backup"},
		{"a payload with another backup id", payload(func(s *stagedArchiveBackup) { s.ID = 7 }), "belongs to backup 100"},
		{"a payload with another snapshot", payload(func(s *stagedArchiveBackup) { s.Snapshot = "snapElse" }), "holds snapshot snapOld"},
		{"a payload with another source", payload(func(s *stagedArchiveBackup) { s.Source = "db2:3306" }), "is not a staging directory of"},
		{"a directory a verification of this process holds", func(t *testing.T, fx *stageFixture) *stagedArchiveBackup {
			w := ownedStage(t, fx.dir, nil)
			archiveStagesInUse.Store(filepath.Clean(w), stagePurposeVerification)
			t.Cleanup(func() { archiveStagesInUse.Delete(filepath.Clean(w)) })
			return jobStaged(w)
		}, "is held by a verification"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fx := newStageFixture(t)
			logs := capturedLog(t, fx.cluster)
			staged := c.build(t, fx)
			before := treeOf(t, fx.cluster.Conf.WorkingDir)

			fx.replica.removeJobStagedWork("reseedmysqldump", staged)

			sameTree(t, before, treeOf(t, fx.cluster.Conf.WorkingDir))
			out := logs()
			if !strings.Contains(out, "is not removed") || !strings.Contains(out, c.why) {
				t.Errorf("the log does not say why the directory is left (%q): %s", c.why, out)
			}
			if strings.Contains(out, "Removed the staged copy") {
				t.Errorf("a removal is reported: %s", out)
			}
		})
	}
}

// The source of the staged backup is no longer in the cluster: its backup directory is still the one
// the rule gives for its URL, and the job removes its own staging there. A URL that gives no backup
// directory of this cluster removes nothing.
func TestRemoveJobStagedWork_SourceNoLongerMonitored(t *testing.T) {
	fx := newStageFixture(t)
	fx.replica.IP = "10.0.0.2" // a monitored server has its address; GetServerFromURL also matches IP:port
	fx.cluster.Servers = serverList{fx.replica}
	logs := capturedLog(t, fx.cluster)
	own := ownedStage(t, fx.dir, nil)
	other := ownedStage(t, fx.dir, func(o *archiveStageOwner) { o.BackupID = 5 })

	fx.replica.removeJobStagedWork("reseedmysqldump", jobStaged(own))

	if _, err := os.Lstat(own); !os.IsNotExist(err) {
		t.Fatalf("its staging directory remains: %v", err)
	}
	if _, err := os.Lstat(other); err != nil {
		t.Fatalf("another directory was removed: %v", err)
	}
	if !strings.Contains(logs(), "Removed the staged copy "+own) {
		t.Errorf("the removal is not logged: %s", logs())
	}

	// A URL that gives no backup directory of this cluster removes nothing. Each case puts a valid staging
	// directory, whose owner file names that very URL, in the directory a naive host_port rule would give
	// it: only the URL rules of archiveStageBase stand between the job and that directory.
	for _, c := range []struct{ source, dir, why string }{
		{"db1:03306", "db1_03306", "no valid port"},
		{"db1:0", "db1_0", "no valid port"},
		{"db1:port", "db1_port", "no valid port"},
		{"db1:-3306", "db1_-3306", "no valid port"},
		{"db1:+3306", "db1_+3306", "no valid port"},
		{"db1:", "db1_", "no valid port"},
		{":3306", "_3306", "no valid host name"},
		{"..:3306", ".._3306", "no valid host name"},
		{"d..b1:3306", "d..b1_3306", "no valid host name"},
		{"a\\b:3306", "a\\b_3306", "no valid host name"},
	} {
		t.Run("source "+c.source, func(t *testing.T) {
			dir := filepath.Join(filepath.Dir(fx.dir), c.dir)
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			victim := ownedStage(t, dir, func(o *archiveStageOwner) { o.Server = c.source })
			before := treeOf(t, fx.cluster.Conf.WorkingDir)
			s := jobStaged(victim)
			s.Source = c.source
			fx.replica.removeJobStagedWork("reseedmysqldump", s)
			sameTree(t, before, treeOf(t, fx.cluster.Conf.WorkingDir))
			if out := logs(); !strings.Contains(out, c.why) {
				t.Errorf("the log does not say why (%q): %s", c.why, out)
			}
		})
	}
	// a valid source that is another server's: the work directory is not in its backup directory
	t.Run("source of another server", func(t *testing.T) {
		victim := ownedStage(t, fx.dir, nil)
		before := treeOf(t, fx.cluster.Conf.WorkingDir)
		s := jobStaged(victim)
		s.Source = "db9:3306"
		fx.replica.removeJobStagedWork("reseedmysqldump", s)
		sameTree(t, before, treeOf(t, fx.cluster.Conf.WorkingDir))
	})
	// a URL without a port is db1:3306 for the server that was made from it (misc.SplitHostPort), so it is here
	t.Run("source without a port is the default port", func(t *testing.T) {
		own := ownedStage(t, fx.dir, func(o *archiveStageOwner) { o.Server = "db1" })
		s := jobStaged(own)
		s.Source = "db1"
		fx.replica.removeJobStagedWork("reseedmysqldump", s)
		if _, err := os.Lstat(own); !os.IsNotExist(err) {
			t.Errorf("the directory remains: %v", err)
		}
	})
}

// Through the job, with the source of the backup no longer monitored: when the owner file can not show
// the directory is this job's, the job ends as the refusal it is, the directory is left exactly as it
// was, and the log says it is left and why.
func TestProcessReseedLogical_UnmonitoredSourceWithoutAProvableOwnerLeavesTheDirectory(t *testing.T) {
	for _, c := range []struct {
		name   string
		change func(t *testing.T, work string)
		why    string
	}{
		{"the owner file is gone", func(t *testing.T, work string) { os.Remove(filepath.Join(work, archiveStageOwnerFile)) }, "has no owner file"},
		{"the owner file names another backup", func(t *testing.T, work string) {
			writeArchiveStageOwner(work, archiveStageOwner{Schema: 1, Purpose: stagePurposeReseed, BackupID: 101, Snapshot: "snapOld", Server: "db1:3306", Started: time.Now()})
		}, "belongs to backup 101"},
		{"the owner file names another source", func(t *testing.T, work string) {
			writeArchiveStageOwner(work, archiveStageOwner{Schema: 1, Purpose: stagePurposeReseed, BackupID: 100, Snapshot: "snapOld", Server: "db2:3306", Started: time.Now()})
		}, "was staged for db2:3306"},
		{"the owner file is a verification's", func(t *testing.T, work string) {
			writeArchiveStageOwner(work, archiveStageOwner{Schema: 1, Purpose: stagePurposeVerification, RunID: "r1", BackupID: 100, Snapshot: "snapOld", Server: "db1:3306", Started: time.Now()})
		}, "not to a reseed"},
		{"the owner file is not JSON", func(t *testing.T, work string) {
			os.WriteFile(filepath.Join(work, archiveStageOwnerFile), []byte("{"), 0o600)
		}, "is not readable"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := requestArchivedReseed(t)
			logs := capturedLog(t, r.fx.cluster)
			r.fx.cluster.Servers = serverList{r.fx.replica} // the source is no longer monitored
			c.change(t, r.work)
			before := treeOf(t, r.fx.cluster.Conf.WorkingDir)

			r.run()

			r.mustHaveFailedWithoutRestoring(t, "no longer in the cluster")
			sameTree(t, before, treeOf(t, r.fx.cluster.Conf.WorkingDir))
			out := logs()
			if !strings.Contains(out, "is not removed by the job") || !strings.Contains(out, c.why) || !strings.Contains(out, r.work) {
				t.Errorf("the log does not say the directory is left, where and why (%q): %s", c.why, out)
			}
			if strings.Contains(out, "Removed the staged copy") {
				t.Errorf("a removal is reported: %s", out)
			}
		})
	}
}

// The backup directory the removal expects for a source the cluster does not monitor is the one the
// production rule gives a server made from the same URL (SetCredential splits the URL with
// misc.SplitHostPortDB; GetMyBackupDirectory makes the directory): host names, a domain, IPv4, IPv6
// with its brackets, a port, a trailing database. The directory the production code created holds a
// staging the removal then takes.
func TestArchiveStageBase_IsTheProductionBackupDirectoryOfTheSameURL(t *testing.T) {
	for _, url := range []string{"db1:3306", "db1.example.net:3307", "10.0.0.5:3306", "[fd00::1]:3306", "[2001:db8::7]:3308", "db1:3306/appdb", "db1"} {
		t.Run(url, func(t *testing.T) {
			fx := newStageFixture(t)
			host, port, _ := misc.SplitHostPortDB(url)
			prod := &ServerMonitor{ClusterGroup: fx.cluster, Host: host, Port: port, URL: url}
			made := filepath.Clean(prod.GetMyBackupDirectory()) // creates it, as a backup does

			got, err := fx.cluster.archiveStageBase(url) // not monitored: the rule from the URL alone
			if err != nil || got != made {
				t.Fatalf("got %q (%v), the production directory is %q", got, err, made)
			}
			if st, serr := os.Stat(got); serr != nil || !st.IsDir() {
				t.Fatalf("the production directory does not exist: %v", serr)
			}
			fx.cluster.Servers = serverList{prod} // monitored: the server's own path, the same one
			if got, err = fx.cluster.archiveStageBase(url); err != nil || got != made {
				t.Fatalf("monitored: got %q (%v), want %q", got, err, made)
			}
			fx.cluster.Servers = serverList{fx.replica} // no longer monitored

			own := ownedStage(t, made, func(o *archiveStageOwner) { o.Server = url })
			s := jobStaged(own)
			s.Source = url
			fx.replica.removeJobStagedWork("reseedmysqldump", s)
			if _, err := os.Lstat(own); !os.IsNotExist(err) {
				t.Errorf("the staging in the production directory remains: %v", err)
			}
		})
	}
}

// A link inside the staging directory (a fetched tree can hold one) is removed with it, and what it
// points to, a file or a directory outside, stays.
func TestRemoveJobStagedWork_LinksInsideTheStagingAreNotFollowed(t *testing.T) {
	fx := newStageFixture(t)
	own := ownedStage(t, fx.dir, nil)
	outside := t.TempDir()
	os.WriteFile(filepath.Join(outside, "precious"), []byte("keep"), 0o644)
	for name, target := range map[string]string{"dir-link": outside, "file-link": filepath.Join(outside, "precious"), "dangling": filepath.Join(outside, "absent")} {
		if err := os.Symlink(target, filepath.Join(own, "fetched", name)); err != nil {
			t.Fatal(err)
		}
	}

	fx.replica.removeJobStagedWork("reseedmysqldump", jobStaged(own))

	if _, err := os.Lstat(own); !os.IsNotExist(err) {
		t.Errorf("its staging directory remains: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(outside, "precious")); err != nil || string(got) != "keep" {
		t.Errorf("what a link inside pointed to was reached: %q %v", got, err)
	}
}

// Symbolic links. A backup directory that is itself a link (an operator's volume) is where the staging
// was made, so the job removes its own staging there and nothing else of the volume. A staging
// directory swapped for a link between the checks and the removal: the link goes, never what it
// points to (os.RemoveAll does not follow it).
func TestRemoveJobStagedWork_BackupDirectoryThatIsALink(t *testing.T) {
	fx := newStageFixture(t)
	fx.cluster.Servers = serverList{fx.replica}
	volume := t.TempDir()
	link := filepath.Join(filepath.Dir(fx.dir), "db9_3306")
	if err := os.Symlink(volume, link); err != nil {
		t.Fatal(err)
	}
	own := ownedStage(t, link, func(o *archiveStageOwner) { o.Server = "db9:3306" })
	other := ownedStage(t, link, func(o *archiveStageOwner) { o.Server = "db9:3306"; o.BackupID = 5 })
	file := filepath.Join(volume, "mysqldump.sql.gz")
	os.WriteFile(file, []byte("a backup"), 0o644)
	s := jobStaged(own)
	s.Source = "db9:3306"

	fx.replica.removeJobStagedWork("reseedmysqldump", s)

	if _, err := os.Lstat(own); !os.IsNotExist(err) {
		t.Errorf("its staging directory remains: %v", err)
	}
	for _, keep := range []string{other, file, link} {
		if _, err := os.Lstat(keep); err != nil {
			t.Errorf("%s was removed: %v", keep, err)
		}
	}
}

func TestRemoveJobStagedWork_DirectorySwappedForALinkBeforeTheRemoval(t *testing.T) {
	fx := newStageFixture(t)
	logs := capturedLog(t, fx.cluster)
	own := ownedStage(t, fx.dir, nil)
	victim := t.TempDir()
	os.WriteFile(filepath.Join(victim, "precious"), []byte("keep"), 0o644)
	aside := own + ".aside"
	old := removeAllStagedWork
	removeAllStagedWork = func(path string) error {
		// the checks passed on a directory; now it is a link to the victim
		if err := os.Rename(path, aside); err != nil {
			t.Error(err)
		}
		if err := os.Symlink(victim, path); err != nil {
			t.Error(err)
		}
		return os.RemoveAll(path)
	}
	t.Cleanup(func() { removeAllStagedWork = old })

	fx.replica.removeJobStagedWork("reseedmysqldump", jobStaged(own))

	if got, err := os.ReadFile(filepath.Join(victim, "precious")); err != nil || string(got) != "keep" {
		t.Fatalf("what the link points to was reached: %q %v", got, err)
	}
	if _, err := os.Lstat(own); !os.IsNotExist(err) {
		t.Errorf("the link remains: %v", err)
	}
	if _, err := os.Lstat(aside); err != nil {
		t.Errorf("the directory moved aside was removed: %v", err)
	}
	_ = logs
}

// The staging is removed before the replica is released, so that a request made as soon as the job's
// state clears finds the backup directory free: on a refusal after the payload was read, and on a
// refusal before.
func TestProcessReseedLogical_StagedCopyIsRemovedBeforeTheReplicaIsReleased(t *testing.T) {
	for _, c := range []struct {
		name string
		run  func(r *armedArchiveRequest)
	}{
		{"refused after the payload was read (the staged copy changed)", func(r *armedArchiveRequest) {
			m := map[string]string{}
			if err := json.Unmarshal([]byte(r.payload), &m); err != nil {
				t.Fatal(err)
			}
			os.WriteFile(m[reseedStagedBackupPath], []byte("changed"), 0o644)
			if err := r.fx.replica.ProcessReseedLogical(r.task); err == nil || !strings.Contains(err.Error(), "changed since it was checked") {
				t.Fatalf("got %v", err)
			}
		}},
		{"refused before (no primary)", func(r *armedArchiveRequest) {
			r.fx.cluster.master = nil
			r.run()
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := requestArchivedReseed(t)
			armedAtRemoval := false
			removals := 0
			old := removeAllStagedWork
			removeAllStagedWork = func(path string) error {
				removals++
				armedAtRemoval = r.fx.replica.HasReseedingState(r.task)
				return os.RemoveAll(path)
			}
			t.Cleanup(func() { removeAllStagedWork = old })

			c.run(r)

			if removals != 1 {
				t.Fatalf("the staging was removed %d times, want once", removals)
			}
			if !armedAtRemoval {
				t.Error("the replica was already released when the staging was removed")
			}
			if r.fx.replica.HasAnyReseedingState() {
				t.Errorf("the replica is not released after the job: %q", r.fx.replica.IsReseeding)
			}
			if _, err := os.Lstat(r.work); !os.IsNotExist(err) {
				t.Errorf("the staging remains: %v", err)
			}
		})
	}
}

// A removal that fails is a failure the log reports, never a removal: the directory stays, the
// registration of its use stays, and the replica's job ends as it ended.
func TestRemoveJobStagedWork_RemovalFailureIsVisible(t *testing.T) {
	for _, c := range []struct {
		name string
		seam func(path string) error
		why  string
	}{
		{"the removal reports an error", func(string) error { return errors.New("device or resource busy") }, "device or resource busy"},
		{"the removal reports success and the directory is there", func(string) error { return nil }, "the directory is still there"},
		{"the removal fails half way", func(path string) error {
			os.Remove(filepath.Join(path, "fetched", "deep", "dump.sql.gz"))
			return errors.New("permission denied")
		}, "permission denied"},
	} {
		t.Run(c.name, func(t *testing.T) {
			fx := newStageFixture(t)
			logs := capturedLog(t, fx.cluster)
			own := ownedStage(t, fx.dir, nil)
			archiveStagesInUse.Store(filepath.Clean(own), stagePurposeReseed)
			t.Cleanup(func() { archiveStagesInUse.Delete(filepath.Clean(own)) })
			old := removeAllStagedWork
			removeAllStagedWork = c.seam
			t.Cleanup(func() { removeAllStagedWork = old })

			fx.replica.removeJobStagedWork("reseedmysqldump", jobStaged(own))

			if _, err := os.Lstat(own); err != nil {
				t.Fatalf("the directory is gone although the removal failed: %v", err)
			}
			out := logs()
			if !strings.Contains(out, "could not be removed") || !strings.Contains(out, c.why) || !strings.Contains(out, own) {
				t.Errorf("the failure is not logged with its reason and path: %s", out)
			}
			if strings.Contains(out, "Removed the staged copy") {
				t.Errorf("a removal that did not happen is reported as done: %s", out)
			}
			if _, held := archiveStagesInUse.Load(filepath.Clean(own)); !held {
				t.Error("the registration of a directory that is still there was dropped")
			}
		})
	}
}

// The real filesystem refusing: a read-only directory inside the staging directory.
func TestRemoveJobStagedWork_RealRemovalFailureIsVisible(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("a privileged user removes read-only directories")
	}
	fx := newStageFixture(t)
	logs := capturedLog(t, fx.cluster)
	own := ownedStage(t, fx.dir, nil)
	locked := filepath.Join(own, "fetched", "deep")
	if err := os.Chmod(locked, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o755) })

	fx.replica.removeJobStagedWork("reseedmysqldump", jobStaged(own))

	if _, err := os.Lstat(own); err != nil {
		t.Fatalf("the directory is gone: %v", err)
	}
	if out := logs(); !strings.Contains(out, "could not be removed") || strings.Contains(out, "Removed the staged copy") {
		t.Errorf("the failure is not reported as a failure: %s", out)
	}
}

// A refusal before the restore whose staging can not be removed still ends the job as the refusal it
// is, and releases the replica: the leftover is the log's to report, not the job result's.
func TestProcessReseedLogical_StagedCopyThatCannotBeRemovedDoesNotChangeTheJobsEnd(t *testing.T) {
	r := requestArchivedReseed(t)
	logs := capturedLog(t, r.fx.cluster)
	old := removeAllStagedWork
	removeAllStagedWork = func(string) error { return errors.New("device or resource busy") }
	t.Cleanup(func() { removeAllStagedWork = old })
	r.fx.cluster.master = nil

	r.run()

	r.mustHaveFailedWithoutRestoring(t, "No master found")
	if _, err := os.Lstat(r.work); err != nil {
		t.Fatalf("the directory is gone although the removal failed: %v", err)
	}
	if out := logs(); !strings.Contains(out, "could not be removed") || !strings.Contains(out, r.work) {
		t.Errorf("the leftover and its path are not logged: %s", out)
	}
}

// Barrier: while the job removes its staging directory, a staging of the same backup directory is
// refused (the directory is still the job's and a few minutes old); once the removal has ended the
// staging goes through, in a directory of its own, and a late second removal by the same job (a
// second exit) takes nothing of it.
func TestRemoveJobStagedWork_ConcurrentStagingIsRefusedThenIndependent(t *testing.T) {
	r := requestArchivedReseed(t)
	payloadMap, perr := parseJobPayload(r.payload)
	if perr != nil {
		t.Fatal(perr)
	}
	selection := stagedSelectionFromPayload(payloadMap)
	if selection == nil {
		t.Fatal("no staged selection in the payload")
	}
	inRemoval, release := make(chan struct{}), make(chan struct{})
	old := removeAllStagedWork
	removeAllStagedWork = func(path string) error {
		close(inRemoval)
		<-release
		return os.RemoveAll(path)
	}
	t.Cleanup(func() { removeAllStagedWork = old })
	r.fx.cluster.master = nil

	done := make(chan struct{})
	go func() {
		defer close(done)
		r.run()
	}()
	<-inRemoval

	_, err := r.fx.primary.stageArchivedBackup(r.a.cat)
	if !errors.Is(err, errArchiveStageBusy) {
		t.Errorf("a staging made while the job removes its own is not refused: %v", err)
	}
	if _, serr := os.Lstat(r.work); serr != nil {
		t.Errorf("the job's directory was removed by another flow: %v", serr)
	}
	if r.fx.cluster.removeStaleStagedWork(r.fx.dir, r.work, time.Now()) {
		t.Error("the sweep removed a directory a job is removing")
	}
	close(release)
	<-done

	r.mustHaveFailedWithoutRestoring(t, "No master found")
	r.fx.cluster.master = r.fx.primary
	next, err := r.fx.primary.stageArchivedBackup(r.a.cat)
	if err != nil {
		t.Fatalf("the staging after the removal is refused: %v", err)
	}
	t.Cleanup(func() { next.cleanup(r.fx.dir) })
	if next.Work == r.work {
		t.Fatal("the new staging reuses the job's directory")
	}
	r.fx.replica.removeJobStagedWork(r.task, selection) // a second exit of the same job
	if _, serr := os.Lstat(next.Work); serr != nil {
		t.Errorf("the job took another flow's directory: %v", serr)
	}
}
