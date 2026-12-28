package regtest

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/cluster"
)

// The four named reseed tests of #2398 (PR #2704) run by name only. A compile-time reference to each entry point, so that a rename of
// one of them cannot leave a dispatch that points at nothing.
var _ = []func(*RegTest, *cluster.Cluster, string, *cluster.Test) bool{
	(*RegTest).TestReseedExplicitBackupID,
	(*RegTest).TestReseedExplicitBackupIDMydumper,
	(*RegTest).TestReseedExplicitBackupIDCleanupReport,
	(*RegTest).TestReseedSQLJobsMode,
}

// Each is dispatched by name by server/regtest.go to its entry point, is documented as run by name in regtest.go, is not in the list that
// ALL runs and is not in testTargets (a named-only test checks its own applicability): adding the tests changes neither what ALL runs nor
// the dispatch of any existing test.
func TestNamedReseedTestsAreNamedOnlyAndDispatched(t *testing.T) {
	server, err := os.ReadFile("../server/regtest.go")
	if err != nil {
		t.Fatal(err)
	}
	list, err := os.ReadFile("regtest.go")
	if err != nil {
		t.Fatal(err)
	}
	for name, fn := range map[string]string{
		"testReseedExplicitBackupID":              "TestReseedExplicitBackupID",
		"testReseedExplicitBackupIDMydumper":      "TestReseedExplicitBackupIDMydumper",
		"testReseedExplicitBackupIDCleanupReport": "TestReseedExplicitBackupIDCleanupReport",
		"testReseedSQLJobsMode":                   "TestReseedSQLJobsMode",
	} {
		if slices.Contains(new(RegTest).GetTests(), name) {
			t.Errorf("%s must be named-only: GetTests (what ALL runs) returns it", name)
		}
		if _, ok := testTargets[name]; ok {
			t.Errorf("%s must not be in testTargets", name)
		}
		if n := strings.Count(string(server), `test.Name == "`+name+`"`); n != 1 {
			t.Errorf("server/regtest.go dispatches %s %d time(s), want once", name, n)
		}
		if !strings.Contains(string(server), "res = regtest."+fn+"(cl, test.ConfigFile, &test)") {
			t.Errorf("server/regtest.go does not call %s for %s", fn, name)
		}
		if !strings.Contains(string(list), "tests/actions/run/"+name) {
			t.Errorf("regtest.go does not describe %s as run by name", name)
		}
		if n := strings.Count(string(list), `"`+name+`"`); n != 0 {
			t.Errorf("%s appears as a quoted name in regtest.go (%d): the list ALL runs", name, n)
		}
	}
}

// What every one of them needs before it changes anything is the declared disposable cluster, as the other named tests that change a cluster
// do (the same variable, no other): a cluster that is not listed is a SKIP.
func TestNamedReseedTestsNeedTheDeclaredDisposableCluster(t *testing.T) {
	for _, f := range []string{"test_reseed_explicit_backup_id.go", "test_reseed_explicit_backup_id_cleanup.go"} {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(src), "disposableClusterListed(os.Getenv(taggedRejoinDisposableEnv), cl.Name)") {
			t.Errorf("%s does not require the cluster to be declared disposable", f)
		}
		if strings.Count(string(src), "os.Getenv(") != 1 || strings.Contains(string(src), "LookupEnv") {
			t.Errorf("%s reads an environment variable other than the declared disposable list", f)
		}
	}
	// the jobs-mode test applies the explicit-ID test's applicability (eidSkip) first
	src, err := os.ReadFile("test_reseed_sql_jobs_mode.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(src), "eidSkip(cl, config.ConstBackupLogicalTypeMysqldump)") || strings.Contains(string(src), "os.Getenv(") {
		t.Error("testReseedSQLJobsMode must take its applicability from eidSkip and read no environment itself")
	}
}

// The sql jobs-mode test follows the same rule about the primary's backup folder: refused in its preflight, read again before its backup,
// the backup claimed only when attributed to its own job, and removed at the end of the run.
func TestSjmFollowsTheBackupFolderRule(t *testing.T) {
	b, err := os.ReadFile("test_reseed_sql_jobs_mode.go")
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	at := func(sub string) int {
		i := strings.Index(s, sub)
		if i < 0 {
			t.Fatalf("%q not found", sub)
		}
		return i
	}
	pf := s[at("func (r *sjmRun) preflight() bool {"):]
	pf = pf[:strings.Index(pf, "\n}\n")]
	if !strings.Contains(pf, "r.requireEmptyFolder()") {
		t.Error("the preflight must refuse an occupied backup folder")
	}
	run := s[at("func (r *sjmRun) run() (ok bool) {"):]
	run = run[:strings.Index(run, "\n}\n")]
	if !(strings.Index(run, "r.requireEmptyFolder()") < strings.Index(run, `r.backupOwned("S1 local backup")`)) || strings.Contains(run, `r.backup("S1`) {
		t.Error("the folder is read again before the backup, and the backup is the attributed one")
	}
	end := s[at("func (r *sjmRun) endOfRun() {"):]
	end = end[:strings.Index(end, "\n}\n")]
	if strings.Index(end, "r.dropOwnSchema(") < 0 || strings.Index(end, "r.dropOwnSchema(") > strings.Index(end, "r.removeOwnBackup()") || !strings.Contains(end, "r.removeOwnBackup()") {
		t.Error("the run's own backup is removed at the end, after the schema")
	}
}
