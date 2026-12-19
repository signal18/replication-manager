// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package regtest

import (
	"os"
	"slices"
	"strings"
	"testing"
)

// testReseedCoverageAfterFailover fails the primary over and purges binary logs: it runs by name
// only. Out of the list ALL runs (GetTests) and out of testTargets (tied to that list), dispatched
// by name by the server, described as run by name in the list's comment.
func TestReseedCoverageAfterFailoverIsNamedOnly(t *testing.T) {
	const name, fn = "testReseedCoverageAfterFailover", "TestReseedCoverageAfterFailover"
	server, err := os.ReadFile("../server/regtest.go")
	if err != nil {
		t.Fatal(err)
	}
	list, err := os.ReadFile("regtest.go")
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(new(RegTest).GetTests(), name) {
		t.Errorf("%s must be named-only, GetTests (what ALL runs) returns it", name)
	}
	if _, ok := testTargets[name]; ok {
		t.Errorf("%s must not be in testTargets: a named-only test checks its own applicability", name)
	}
	if !strings.Contains(string(server), `test.Name == "`+name+`"`) || !strings.Contains(string(server), "regtest."+fn+"(cl, test.ConfigFile, &test)") {
		t.Errorf("server/regtest.go does not dispatch %s", name)
	}
	if !strings.Contains(string(list), "tests/actions/run/"+name) {
		t.Errorf("regtest.go does not describe %s as run by name", name)
	}
}

func TestGtidSeq(t *testing.T) {
	for in, want := range map[string]uint64{"0-1-5": 5, "1-1-9,0-2-7": 7, " 0-3-12 ": 12} {
		if got, ok := gtidSeq(in); !ok || got != want {
			t.Errorf("gtidSeq(%q) = %d %v, want %d", in, got, ok, want)
		}
	}
	for _, in := range []string{"", "1-1-9", "0-1", "0-1-x"} {
		if _, ok := gtidSeq(in); ok {
			t.Errorf("gtidSeq(%q) must have no domain 0 sequence", in)
		}
	}
}

func TestLastGtidOfDomain0AndAtLeast(t *testing.T) {
	if got := lastGtidOfDomain0("1-1-9,0-2-7"); got != "0-2-7" {
		t.Errorf("got %q", got)
	}
	for _, in := range []string{"", "1-1-9", "0-1"} {
		if got := lastGtidOfDomain0(in); got != "" {
			t.Errorf("lastGtidOfDomain0(%q) = %q", in, got)
		}
	}
	if !gtidAtLeast("0-1-9", "0-2-7") || gtidAtLeast("0-1-6", "0-2-7") || gtidAtLeast("", "0-2-7") {
		t.Error("gtidAtLeast")
	}
}

// the run reports its setup, assertion, cleanup and topology failures each on its own, and an ambiguous
// restore before all of them
func TestReseedCoverageRunClasses(t *testing.T) {
	for name, tc := range map[string]struct {
		run  reseedCoverageRun
		want string
	}{
		"pass":      {reseedCoverageRun{}, "PASS"},
		"topology":  {reseedCoverageRun{topology: []string{"x"}}, "TOPOLOGY_FAILED"},
		"cleanup":   {reseedCoverageRun{cleanup: []string{"x"}, topology: []string{"x"}}, "CLEANUP_FAILED"},
		"assertion": {reseedCoverageRun{failures: []string{"x"}, cleanup: []string{"x"}}, "ASSERTION_FAILED"},
		"setup":     {reseedCoverageRun{setup: []string{"x"}, failures: []string{"x"}}, "SETUP_INVALID"},
		"ambiguous": {reseedCoverageRun{ambiguous: "x", setup: []string{"x"}, failures: []string{"x"}}, "AMBIGUOUS_RESTORE"},
	} {
		if got := tc.run.class(); got != tc.want {
			t.Errorf("%s: %s, want %s", name, got, tc.want)
		}
		if tc.run.passed() != (tc.want == "PASS") {
			t.Errorf("%s: passed() disagrees with the class", name)
		}
	}
}

func TestReseedCoverageChannel(t *testing.T) {
	ok := channel{Rows: 1, IO: "Yes", SQL: "Yes", IOErr: "0", SQLErr: "0", Host: "db1", Port: "3306"}
	if !ok.healthy() {
		t.Error("a running channel without error is healthy")
	}
	for name, c := range map[string]channel{
		"two channels": {Rows: 2, IO: "Yes", SQL: "Yes"},
		"none":         {Rows: 0},
		"io stopped":   {Rows: 1, IO: "No", SQL: "Yes"},
		"1236":         {Rows: 1, IO: "No", SQL: "Yes", IOErr: "1236"},
		"sql error":    {Rows: 1, IO: "Yes", SQL: "Yes", SQLErr: "1062"},
	} {
		if c.healthy() {
			t.Errorf("%s must not be healthy", name)
		}
	}
}

func TestIndexOfAndFingerprint(t *testing.T) {
	if indexOf([]string{"a", "b"}, "b") != 1 || indexOf([]string{"a"}, "z") != -1 {
		t.Error("indexOf")
	}
	p := t.TempDir() + "/f"
	if err := os.WriteFile(p, []byte("abc"), 0o600); err != nil {
		t.Fatal(err)
	}
	fp, err := rcFingerprint(p)
	if err != nil || !strings.Contains(fp, "size=3") || !strings.Contains(fp, "sha256=ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad") {
		t.Fatalf("%q %v", fp, err)
	}
	if _, err := rcFingerprint(p + ".gone"); err == nil {
		t.Error("a missing file has no fingerprint")
	}
}

func TestRcCountNeverReturnsAZeroForAnError(t *testing.T) {
	if n, err := rcCount(nil, "SELECT COUNT(*) FROM x"); err == nil {
		t.Fatalf("no connection must be an error, got %d", n)
	}
}

func TestRestoreStatementMatchesWhatADumpRuns(t *testing.T) {
	for q, want := range map[string]bool{
		"INSERT INTO `t` VALUES (1),(2)":           true,
		"/*!40000 ALTER TABLE `t` DISABLE KEYS */": true,
		"LOCK TABLES `t` WRITE":                    true,
		"DROP TABLE IF EXISTS `t`":                 true,
		"create table t (id int)":                  true,
		"SELECT COUNT(*) FROM t":                   false,
		"SHOW GLOBAL STATUS":                       false,
		"":                                         false,
		"SET @@session.sql_log_bin=0":              false,
		"SHOW ALL SLAVES STATUS":                   false,
	} {
		if got := restoreStatement.MatchString(q); got != want {
			t.Errorf("%q: matched %v, want %v", q, got, want)
		}
	}
}

// the gate in front of case 2: a setup error or a failed assertion of case 1 each stop the run, and the
// classes keep them apart
func TestReseedCoverageCaseOneGate(t *testing.T) {
	for name, tc := range map[string]struct {
		setup, fail bool
		enter       bool
	}{
		"clean":         {false, false, true},
		"setup error":   {true, false, false},
		"failed assert": {false, true, false},
		"both":          {true, true, false},
	} {
		r := &reseedCoverageRun{}
		if tc.setup {
			r.setup = append(r.setup, "x")
		}
		if tc.fail {
			r.failures = append(r.failures, "y")
		}
		if enter := len(r.setup) == 0 && len(r.failures) == 0; enter != tc.enter {
			t.Errorf("%s: enters case 2 = %v, want %v", name, enter, tc.enter)
		}
	}
}

func TestBinlogExpiryOutlastsTheRun(t *testing.T) {
	for in, want := range map[string]bool{"0": true, "432000": true, "86400": true, "86399": false, "3600": false, "": false, "x": false, "5.000000": false} {
		if got := binlogExpiryOutlastsTheRun(in); got != want {
			t.Errorf("%q: %v, want %v", in, got, want)
		}
	}
}
