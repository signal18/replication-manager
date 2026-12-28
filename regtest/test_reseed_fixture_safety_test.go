package regtest

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/backupmgr"
	"github.com/signal18/replication-manager/utils/state"
	"github.com/signal18/replication-manager/utils/version"
)

// The fixture ownership, cleanup and result decisions of the four reseed named tests (#2398). The named tests themselves need a
// disposable cluster and are not run by these tests.

func eidSafetyRun() *eidRun {
	e := &edgeRun{cl: &cluster.Cluster{Conf: &config.Config{}}, m: &cluster.ServerMonitor{URL: "db1:3306"}, r: &cluster.ServerMonitor{URL: "db2:3306"}}
	return &eidRun{edgeRun: e, evidence: map[string]any{}, outcomes: map[string]string{}}
}

// A directory that could not be read is not a directory without a staging folder.
func TestEidStagingDirsReadFailure(t *testing.T) {
	dir := t.TempDir()
	if left, err := eidStagingDirs(dir); err != nil || len(left) != 0 {
		t.Errorf("control: an empty directory: %v %v", left, err)
	}
	if err := os.Mkdir(filepath.Join(dir, ".archive-restore-stage-1"), 0o700); err != nil {
		t.Fatal(err)
	}
	if left, err := eidStagingDirs(dir); err != nil || len(left) != 1 {
		t.Errorf("control: one staging folder: %v %v", left, err)
	}
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{file, filepath.Join(dir, "absent")} {
		if _, err := eidStagingDirs(p); err == nil {
			t.Errorf("%s cannot be listed and no error is returned", p)
		}
	}
	r := eidSafetyRun()
	r.cl.Conf.WorkingDir = dir
	r.m.ClusterGroup = r.cl
	if _, err := r.stagingDirs(); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a missing backup directory must not be created by inspection: %v", err)
	}
	src, err := os.ReadFile("test_reseed_explicit_backup_id.go")
	if err != nil {
		t.Fatal(err)
	}
	if n, m := strings.Count(string(src), "lerr == nil && len(left) == 0"), strings.Count(string(src), "left, lerr = r.stagingDirs()")+strings.Count(string(src), "left, lerr := r.stagingDirs()"); n != 4 || m != 4 {
		t.Errorf("the four absence checks must require the read: %d checks, %d reads", n, m)
	}
}

// A run without a failure passes only when S4, S5 and the covered control were all established.
func TestEidRequiredOutcomes(t *testing.T) {
	all := func() map[string]string { return map[string]string{"S4": "PASS", "S5": "PASS", "S5_control": "PASS"} }
	r := eidSafetyRun()
	r.outcomes = all()
	if r.requireOutcomes(); r.class() != "PASS" {
		t.Errorf("control: %s %v", r.class(), r.failures)
	}
	for _, c := range []struct{ key, value string }{
		{"S4", "OBSERVED:REFUSED"}, {"S4", ""}, {"S4", "NOT_RUN:VERIFICATION_REFUSED"}, {"S5", ""}, {"S5", "FAILED"}, {"S5_control", ""},
	} {
		r := eidSafetyRun()
		r.outcomes = all()
		r.outcomes[c.key] = c.value
		if r.requireOutcomes(); r.class() != "ASSERTION_FAILED" {
			t.Errorf("%s=%q: class %s", c.key, c.value, r.class())
		}
	}
	// a run that already failed keeps what it says
	r = eidSafetyRun()
	r.invalid("preflight")
	if r.requireOutcomes(); r.class() != "SETUP_INVALID" || len(r.failures) != 0 {
		t.Errorf("a setup failure: %s %v", r.class(), r.failures)
	}
	src, err := os.ReadFile("test_reseed_explicit_backup_id.go")
	if err != nil {
		t.Fatal(err)
	}
	cc := string(src)[strings.Index(string(src), "func (r *eidRun) conclude() bool {"):]
	if !strings.Contains(cc[:strings.Index(cc, "\n}\n")], "r.requireOutcomes()") {
		t.Error("conclude does not require the outcomes")
	}
}

// What the deferred end records is part of the native result.
func TestEidConcludeAfter(t *testing.T) {
	r := eidSafetyRun()
	ok := true
	if r.concludeAfter(&ok, func() {}); !ok {
		t.Error("control: a clean end keeps the result")
	}
	r.concludeAfter(&ok, func() { r.cleanup = append(r.cleanup, "the schema is still there") })
	if ok {
		t.Error("a cleanup failure found at the end leaves the result true")
	}
	r = eidSafetyRun()
	ok = false
	if r.concludeAfter(&ok, func() {}); ok {
		t.Error("a false result must stay false")
	}
	src, err := os.ReadFile("test_reseed_explicit_backup_id_cleanup.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(src), "defer r.concludeAfter(&ok, func() {") {
		t.Error("cleanupRun does not take its deferred end into the result")
	}
}

// The schema is the run's only when its own CREATE DATABASE succeeded.
func TestEidSeedFixtureOwnership(t *testing.T) {
	failAt := func(n int) func(string) error {
		i := 0
		return func(q string) error {
			if i == 0 && q != "CREATE DATABASE reseedtest" {
				t.Errorf("the first statement must refuse an existing schema: %q", q)
			}
			i++
			if i == n {
				return errors.New("refused")
			}
			return nil
		}
	}
	for n, want := range map[int]bool{1: false, 2: true, 3: true, 0: true} {
		created, err := eidSeedFixture(failAt(n))
		if created != want || (err != nil) != (n != 0) {
			t.Errorf("failure at statement %d: created %v, err %v", n, created, err)
		}
	}
	src, err := os.ReadFile("test_reseed_sql_jobs_mode.go")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(src), "r.seed()") || strings.Contains(string(src), "r.schema = true") {
		t.Error("the SQL jobs mode test claims a schema it may not have created")
	}
}

func TestEidAndSjmRefuseAnExistingReplicaFixture(t *testing.T) {
	for _, name := range []string{"explicit ID", "SQL jobs"} {
		t.Run(name, func(t *testing.T) {
			r := eidSafetyRun()
			m, primary := physReseedMockServer(t)
			s, replica := physReseedMockServer(t)
			s.URL = "db2:3306"
			r.m, r.r = m, s
			q := regexp.QuoteMeta("SELECT COUNT(*) FROM information_schema.schemata WHERE schema_name='reseedtest'")
			primary.ExpectQuery(q).WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(0))
			replica.ExpectQuery(q).WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(1))
			var ok bool
			var setup []string
			if name == "explicit ID" {
				ok, setup = r.preflight(), r.setup
			} else {
				jobs := &sjmRun{edgeRun: r.edgeRun}
				ok, setup = jobs.preflight(), jobs.setup
			}
			if err := replica.ExpectationsWereMet(); err != nil {
				t.Error(err)
			}
			if ok || len(setup) != 1 || !strings.Contains(setup[0], "the schema reseedtest exists on "+s.URL) {
				t.Errorf("existing replica fixture: passed=%v setup=%v", ok, setup)
			}
		})
	}
}

// A registered copy never takes over a file that exists.
func TestEidClaimCopy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "copy.sql.gz")
	r := eidSafetyRun()
	if err := r.claimCopy(path); err != nil || len(r.copies) != 1 {
		t.Fatalf("control: %v %v", err, r.copies)
	}
	if err := os.WriteFile(path, []byte("someone else's"), 0o600); err != nil {
		t.Fatal(err)
	}
	r = eidSafetyRun()
	err := r.claimCopy(path)
	b, _ := os.ReadFile(path)
	if err == nil || len(r.copies) != 0 || string(b) != "someone else's" {
		t.Errorf("an existing file: err %v, claimed %v, content %q", err, r.copies, b)
	}
}

// A restore whose end is not shown may still read a registered copy.
func TestEidCopiesKeptWhileRestoreUnresolved(t *testing.T) {
	r := eidSafetyRun()
	r.copies = []string{"copy"}
	r.terminal = map[string]string{"status": "UNRESOLVED", "detail": "x"}
	if r.copiesMayBeRemoved() || r.class() != "CLEANUP_FAILED" {
		t.Errorf("unresolved: %s %v", r.class(), r.cleanup)
	}
	for _, status := range []string{"ENDED", "NOT_APPLICABLE"} {
		r := eidSafetyRun()
		r.copies = []string{"copy"}
		r.terminal = map[string]string{"status": status}
		if !r.copiesMayBeRemoved() || len(r.cleanup) != 0 {
			t.Errorf("%s: %v", status, r.cleanup)
		}
	}
}

func TestEidRemoveCopyDoesNotClaimAnExistingRecordByPath(t *testing.T) {
	r := eidSafetyRun()
	r.cl.BackupMetaMap = backupmgr.NewBackupMetaMap()
	path := filepath.Join(t.TempDir(), "own-copy.sql.gz")
	if err := r.claimCopy(path); err != nil {
		t.Fatal(err)
	}
	const id = 1
	r.pre = map[int64]bool{id: true}
	r.cl.BackupMetaMap.Set(id, &backupmgr.BackupMetadata{Id: id, Dest: path, Source: r.m.URL, Discovered: true})
	r.removeCopies()
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) || r.cl.BackupMetaMap.Get(id) == nil || len(r.cleanup) != 0 {
		t.Errorf("remove the owned file but do not try to unregister the foreign record: stat=%v cleanup=%v", err, r.cleanup)
	}
}

func TestEidUnreadableConfiguredRepoIsNotUnchanged(t *testing.T) {
	r := eidSafetyRun()
	r.cl.BackupMetaMap = backupmgr.NewBackupMetaMap()
	r.oldRepo, r.oldRepoSnapshots = t.TempDir(), -1
	if err := os.WriteFile(filepath.Join(r.oldRepo, "snapshots"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	r.archiveAccounting()
	if r.class() != "CLEANUP_FAILED" {
		t.Errorf("unreadable snapshots must fail the final check: %v", r.evidence["archive_accounting"])
	}
}

// Without terminal evidence for a request the SQL jobs mode test keeps its fixture and backup, however idle the members look.
func TestSjmPendingRequestKeepsTheFixture(t *testing.T) {
	e := eidSafetyRun().edgeRun
	r := &sjmRun{edgeRun: e, evidence: map[string]any{}, schema: true, own: map[int64]bool{1: true}, pending: "C1"}
	r.endOfRun() // no connection on the members: a DROP or a removal would fail loudly
	if len(r.cleanup) != 1 || !strings.Contains(r.cleanup[0], "kept, as evidence") || !strings.Contains(r.cleanup[0], "C1") || strings.Contains(r.cleanup[0], "cannot be read") {
		t.Errorf("cleanup %q", r.cleanup)
	}
	src, err := os.ReadFile("test_reseed_sql_jobs_mode.go")
	if err != nil {
		t.Fatal(err)
	}
	s := string(src)
	if strings.Count(s, "r.pending = name") != 2 || strings.Count(s, `r.pending = ""`) != 1 {
		t.Error("both kinds of request must be marked, and only the job's end clears the mark")
	}
	if strings.Contains(s, `strings.Join(live`) {
		t.Error("the processlist statements are not to be reported")
	}
}

// The dropped schema is confirmed gone from both members, else the run says it cannot confirm it.
func TestSjmDropOwnSchemaConfirmsBothMembers(t *testing.T) {
	run := func(replicaLeft int64, replicaErr error, lag string) []string {
		e := eidSafetyRun().edgeRun
		r := &sjmRun{edgeRun: e}
		r.dropOwnSchema(lag, eidFixtureOps{
			drop: func(*cluster.ServerMonitor) error { return nil },
			count: func(s *cluster.ServerMonitor) (int64, error) {
				if s == e.r {
					return replicaLeft, replicaErr
				}
				return 0, nil
			},
		})
		return r.cleanup
	}
	if c := run(0, nil, ""); len(c) != 0 {
		t.Errorf("control: gone from both: %v", c)
	}
	// one look when the replica is behind, so no two-minute wait here
	if c := run(1, nil, "behind"); len(c) != 1 || !strings.Contains(c[0], "may remain on the replica") {
		t.Errorf("still on the replica: %v", c)
	}
	if c := run(0, errors.New("unreadable"), "behind"); len(c) != 1 || !strings.Contains(c[0], "may remain on the replica") {
		t.Errorf("replica unreadable: %v", c)
	}
}

// eidAttachedRun is a run at its end or at the S3 boundary, on mocked members, with the archive attached as the run attaches it,
// a registered copy on disk and a setting changed.
func eidAttachedRun(t *testing.T) (*eidRun, string) {
	t.Helper()
	r := eidSafetyRun()
	r.m, _ = physReseedMockServer(t)
	r.r, _ = physReseedMockServer(t)
	cl := r.cl
	cl.Conf.WorkingDir = t.TempDir()
	cl.StateMachine = &state.StateMachine{}
	cl.StateMachine.Init()
	r.m.JobResults, r.r.JobResults = config.NewTasksMap(), config.NewTasksMap()
	cl.Servers = append(cl.Servers, r.m, r.r)
	cl.BackupMetaMap = backupmgr.NewBackupMetaMap()
	cl.VersionsMap = config.NewVersionsMap()
	v, _ := version.NewVersion("restic", 0, 17, 0)
	cl.VersionsMap.Set("restic", v) // no restic binary is run
	r.stage, r.task = "EXECUTED", "reseedmysqldump"

	saved := eidReadSettings(cl.Conf)
	r.settingsSaved = &saved
	r.archiveOrig = eidArchiveSettingsOf(cl)
	r.passwordSeen = eidSecretFingerprint(cl.Conf.GetDecryptedValue("backup-restic-password"))
	if err := cl.Conf.ApplyArchiveMode(config.ConstBackupArchiveModeResticLocal); err != nil {
		t.Fatal(err)
	}
	r.archiveOn, r.archiveEntry = true, cl.Conf.AttachedArchive() // the run's own entry
	cl.Conf.Autoseed = !saved.Autoseed

	path := filepath.Join(t.TempDir(), "copy.sql.gz")
	if err := os.WriteFile(path, []byte("copy"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.copies = []string{path}
	return r, path
}

func eidCheckRetained(t *testing.T, r *eidRun, copyPath string) {
	t.Helper()
	if !r.archiveOn || r.cl.Conf.BackupArchiveMode != config.ConstBackupArchiveModeResticLocal {
		t.Errorf("the archive was detached: attached=%v mode=%q", r.archiveOn, r.cl.Conf.BackupArchiveMode)
	}
	if _, err := os.Stat(copyPath); err != nil {
		t.Errorf("the registered copy was not kept: %v", err)
	}
	if r.cl.Conf.Autoseed == r.settingsSaved.Autoseed || r.settingsRestored {
		t.Error("the settings were put back under an unresolved restore")
	}
	if r.class() != "AMBIGUOUS_RESTORE" {
		t.Errorf("class %s, cleanup %v", r.class(), r.cleanup)
	}
}

// An UNRESOLVED terminal restore outcome without a recorded ambiguity authorizes no teardown, at either place that detaches the
// archive, and the run cannot pass.
func TestEidUnresolvedKeepsTheArchive(t *testing.T) {
	for name, end := range map[string]func(*eidRun){
		"conclude": func(r *eidRun) {
			if r.conclude() {
				t.Error("an unresolved run passed")
			}
		},
		"S3 boundary": func(r *eidRun) {
			r.scenarioCoverage()
			if len(r.jobs) != 0 || len(r.setup) != 0 {
				t.Errorf("S3 went on: jobs %v, setup %v", r.jobs, r.setup)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, path := eidAttachedRun(t)
			r.terminal = map[string]string{"status": "UNRESOLVED", "detail": "x"}
			end(r)
			eidCheckRetained(t, r, path)
		})
	}
}

// An ENDED outcome permits the detachment at the S3 boundary and authorizes nothing later: a request that follows, refused
// without proof that nothing changed, is observed afresh and keeps what is left.
func TestEidBoundaryOutcomeIsNotReused(t *testing.T) {
	r, path := eidAttachedRun(t)
	r.terminal = map[string]string{"status": "ENDED"}
	r.scenarioCoverage() // detaches, then stops at its first read of the mocked primary
	if r.archiveOn || r.cl.Conf.BackupArchiveMode == config.ConstBackupArchiveModeResticLocal || len(r.cleanup) != 0 {
		t.Fatalf("an ended restore permits the detachment: attached=%v mode=%q cleanup %v", r.archiveOn, r.cl.Conf.BackupArchiveMode, r.cleanup)
	}
	if len(r.setup) != 1 || !strings.Contains(r.setup[0], "not caught up") {
		t.Fatalf("setup %v", r.setup)
	}
	if r.terminal != nil {
		t.Fatalf("the S3 observation must not authorize final cleanup even if S3 stops before making a request: %v", r.terminal)
	}
	r.request("later", 1, func() error { return errors.New("refused") }) // no counters on the mock: a change is not excluded
	if r.conclude() {
		t.Error("an unresolved run passed")
	}
	if !strings.Contains(r.ambiguous, "UNRESOLVED") || r.terminal["status"] != "UNRESOLVED" || r.class() != "AMBIGUOUS_RESTORE" {
		t.Errorf("the earlier outcome was reused: ambiguous %q, terminal %v, class %s", r.ambiguous, r.terminal, r.class())
	}
	if _, err := os.Stat(path); err != nil || r.settingsRestored {
		t.Errorf("torn down after the later request: stat %v, settings restored %v", err, r.settingsRestored)
	}
}
