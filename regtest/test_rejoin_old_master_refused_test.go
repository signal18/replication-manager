package regtest

import (
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
)

var oldMasterNamed = map[string]string{
	"testRejoinOldMasterWithDataRefusedAutoseedOn":  "TestRejoinOldMasterWithDataRefusedAutoseedOn",
	"testRejoinOldMasterWithDataRefusedAutoseedOff": "TestRejoinOldMasterWithDataRefusedAutoseedOff",
}

// The tests overwrite the former primary of a cluster on a build without the guard: they run by name
// only. Out of the list ALL runs (GetTests returns it) and out of testTargets (TestTargetsDeclared
// ties it to that list), dispatched by name by the server, described as run by name in the list's comment.
func TestRejoinOldMasterRefusedIsNamedOnly(t *testing.T) {
	server, err := os.ReadFile("../server/regtest.go")
	if err != nil {
		t.Fatal(err)
	}
	list, err := os.ReadFile("regtest.go")
	if err != nil {
		t.Fatal(err)
	}
	all := new(RegTest).GetTests()
	for name, fn := range oldMasterNamed {
		if slices.Contains(all, name) {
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
}

// Every reason not to run is a SKIP, before anything is changed, and the destructive declaration
// comes first: a cluster nobody declared disposable is never read for anything else.
func TestRejoinOldMasterRefusedSkipReason(t *testing.T) {
	ok := oldMasterFacts{Declared: true, Orchestrator: config.ConstOrchestratorOpenSVC, Servers: 3, Discovered: config.TopoMasterSlave, HaveMaster: true, MariaDB: true}
	if why := ok.skipReason(); why != "" {
		t.Fatalf("a declared OpenSVC MariaDB cluster is a target, got: %s", why)
	}
	k8s := ok
	k8s.Orchestrator = config.ConstOrchestratorKubernetes
	if why := k8s.skipReason(); why != "" {
		t.Fatalf("Kubernetes is a target, got: %s", why)
	}
	for _, c := range []struct {
		name string
		f    func(f *oldMasterFacts)
		want string
	}{
		{"not declared", func(f *oldMasterFacts) { f.Declared = false }, taggedRejoinDisposableEnv},
		{"on-premise", func(f *oldMasterFacts) { f.Orchestrator = config.ConstOrchestratorOnPremise }, "orchestrator"},
		{"localhost", func(f *oldMasterFacts) { f.Orchestrator = config.ConstOrchestratorLocalhost }, "orchestrator"},
		{"target missed", func(f *oldMasterFacts) { f.TargetMiss = "number-nodes-target 3, cluster has 1" }, "number-nodes-target"},
		{"two servers", func(f *oldMasterFacts) { f.Servers = 2 }, "master and two replicas"},
		{"four servers", func(f *oldMasterFacts) { f.Servers = 4 }, "master and two replicas"},
		{"discovered topology differs", func(f *oldMasterFacts) { f.Discovered = config.TopoMultiMasterRing }, "discovered"},
		{"active-passive", func(f *oldMasterFacts) { f.ActivePassive = true }, "active-passive"},
		{"relay", func(f *oldMasterFacts) { f.Relay = true }, "relay"},
		{"arbitration", func(f *oldMasterFacts) { f.Arbitration = true }, "arbitration"},
		{"no master", func(f *oldMasterFacts) { f.HaveMaster = false }, "no master"},
		{"MySQL or Percona", func(f *oldMasterFacts) { f.MariaDB = false }, "MariaDB only"},
		{"dump or client binary absent", func(f *oldMasterFacts) { f.ToolMiss = oldMasterToolWhy("/nonexistent/mysqldump", "/nonexistent/mysql") }, "backup-mysqldump-path"},
	} {
		f := ok
		c.f(&f)
		if why := f.skipReason(); !strings.Contains(why, c.want) {
			t.Errorf("%s: SkipReason %q, want it to name %q", c.name, why, c.want)
		}
	}
	// the declaration is read first: an undeclared On-Premise MySQL cluster is reported as undeclared
	f := oldMasterFacts{Orchestrator: config.ConstOrchestratorOnPremise}
	if why := f.skipReason(); !strings.Contains(why, taggedRejoinDisposableEnv) {
		t.Errorf("the declaration comes first, got %q", why)
	}
}

// The dump and client of the restore are an environment prerequisite, checked the way the product reaches
// them: the exact string must stat (RejoinDirectDump), be a regular file and be executable for this process
// (exec.CommandContext). A SKIP names the setting and the path; a path form the product's own stat refuses is
// refused here too.
func TestOldMasterToolWhy(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, mode os.FileMode) string {
		p := dir + "/" + name
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"), mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil { // the umask does not apply to Chmod
			t.Fatal(err)
		}
		return p
	}
	valid := write("valid", 0o755)
	noexec := write("noexec", 0o644)
	if err := os.Mkdir(dir+"/adir", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(valid, dir+"/link-valid"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dir+"/adir", dir+"/link-dir"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dir+"/absent", dir+"/link-dangling"); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, path, want string // want "" = accepted
	}{
		{"valid file", valid, ""},
		{"symlink to a valid file", dir + "/link-valid", ""},
		{"missing", dir + "/absent", "no such file"},
		{"dangling symlink", dir + "/link-dangling", "no such file"},
		{"empty path", "", "no such file"},
		{"directory", dir + "/adir", "is a directory"},
		{"symlink to a directory", dir + "/link-dir", "is a directory"},
		{"file without execute permission", noexec, "cannot be executed"},
		{"device", "/dev/null", "not a regular file"},
	} {
		why := oldMasterExecutableWhy(c.path)
		if (c.want == "") != (why == "") || !strings.Contains(why, c.want) {
			t.Errorf("%s: %q gave %q, want it to contain %q (empty = accepted)", c.name, c.path, why, c.want)
		}
		if c.want != "" && c.path != "" && !strings.Contains(why, c.path) {
			t.Errorf("%s: the reason must name the path %q, got %q", c.name, c.path, why)
		}
	}
	// Each of the two programs is checked and named by its setting; the first miss is the reason.
	if why := oldMasterToolWhy(valid, valid); why != "" {
		t.Errorf("both programs are there, got %q", why)
	}
	if why := oldMasterToolWhy(dir+"/absent", valid); !strings.Contains(why, "backup-mysqldump-path") {
		t.Errorf("a missing dump client is reported with its setting, got %q", why)
	}
	if why := oldMasterToolWhy(valid, dir+"/adir"); !strings.Contains(why, "backup-mysqlclient-path") || !strings.Contains(why, "is a directory") {
		t.Errorf("a directory as SQL client is reported with its setting, got %q", why)
	}
	if why := oldMasterToolWhy(noexec, valid); !strings.Contains(why, "backup-mysqldump-path") || !strings.Contains(why, "cannot be executed") {
		t.Errorf("a dump client without execute permission is reported with its setting, got %q", why)
	}
}

// A name without a separator: the product stats it relative to the working directory of the server
// process, so a program that is on PATH only is refused, as the product refuses it; one that stats AND that
// exec resolves through PATH is accepted; one that stats but that PATH does not resolve is refused.
func TestOldMasterExecutableWhyBareName(t *testing.T) {
	prog := t.TempDir()
	if err := os.WriteFile(prog+"/oldmaster-tool", []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	here := t.TempDir()
	t.Chdir(here)
	t.Setenv("PATH", prog)
	if why := oldMasterExecutableWhy("oldmaster-tool"); !strings.Contains(why, "no such file") {
		t.Errorf("on PATH only, the product's stat refuses it: got %q", why)
	}
	if err := os.WriteFile(here+"/oldmaster-tool", []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if why := oldMasterExecutableWhy("oldmaster-tool"); why != "" {
		t.Errorf("in the working directory and on PATH, accepted by the product's stat and resolved by exec: got %q", why)
	}
	t.Setenv("PATH", t.TempDir())
	if why := oldMasterExecutableWhy("oldmaster-tool"); !strings.Contains(why, "cannot be executed") {
		t.Errorf("stats but PATH does not resolve it: got %q", why)
	}
}

// The entry points SKIP and return false without a declaration or on another orchestrator; they
// touch no server (the clusters here have none to touch).
func TestRejoinOldMasterRefusedSkipsBeforeChangingAnything(t *testing.T) {
	newCluster := func(orchestrator string) *cluster.Cluster {
		cl := &cluster.Cluster{Name: "disposable-1", Conf: new(config.Config)}
		cl.Conf.ProvOrchestrator = orchestrator
		cl.Conf.TopologyTarget = config.TopoMasterSlave
		cl.Servers = make([]*cluster.ServerMonitor, 3)
		cl.Topology = config.TopoMasterSlave
		return cl
	}
	for name, run := range map[string]func(*RegTest, *cluster.Cluster, string, *cluster.Test) bool{
		"on":  (*RegTest).TestRejoinOldMasterWithDataRefusedAutoseedOn,
		"off": (*RegTest).TestRejoinOldMasterWithDataRefusedAutoseedOff,
	} {
		for _, c := range []struct{ env, orch, why string }{
			{"", config.ConstOrchestratorOpenSVC, taggedRejoinDisposableEnv},
			{"another-cluster", config.ConstOrchestratorOpenSVC, taggedRejoinDisposableEnv},
			{"disposable-1", config.ConstOrchestratorOnPremise, "orchestrator"},
			{"disposable-1", config.ConstOrchestratorOpenSVC, "no master"},
		} {
			t.Setenv(taggedRejoinDisposableEnv, c.env)
			cl := newCluster(c.orch)
			var test cluster.Test
			autoseed0 := cl.Conf.Autoseed
			if run(new(RegTest), cl, "", &test) {
				t.Errorf("%s/%q/%s: a test that cannot run is not a PASS", name, c.env, c.orch)
			}
			if !strings.Contains(test.SkipReason, c.why) {
				t.Errorf("%s/%q/%s: SkipReason %q, want it to name %q", name, c.env, c.orch, test.SkipReason, c.why)
			}
			if cl.Conf.Autoseed != autoseed0 || cl.Conf.AutorejoinMysqldump {
				t.Errorf("%s/%q/%s: the settings were changed before the SKIP", name, c.env, c.orch)
			}
		}
	}
}

// What the cleanup may do depends on what was proven, never on what the test would like to do.
func TestRejoinOldMasterRefusedCleanupMode(t *testing.T) {
	for _, c := range []struct {
		touched, proven bool
		want            string
	}{
		{false, false, oldMasterCleanupProbe}, // nothing of the former primary changed: the probe this run created
		{false, true, oldMasterCleanupProbe},
		{true, true, oldMasterCleanupReattach}, // refusal, no restore step, data kept: attach, then drop
		{true, false, oldMasterCleanupNone},    // a change and no proof (a restore may have run): write nothing
	} {
		if got := oldMasterCleanupMode(c.touched, c.proven); got != c.want {
			t.Errorf("touched %t proven %t: %q, want %q", c.touched, c.proven, got, c.want)
		}
	}
}

// A cleanup that failed or did not run fails the test, whatever the assertions said; a pass needs all
// three clean, and a setup failure is not reported as a finding about the code under test.
func TestRejoinOldMasterRefusedVerdictAccountsForCleanup(t *testing.T) {
	if ok, msg := oldMasterVerdict(true, nil, nil, nil); !ok || msg != "" {
		t.Errorf("setup, assertions and cleanup fine: %v %q", ok, msg)
	}
	if ok, msg := oldMasterVerdict(true, nil, nil, []string{"attach failed"}); ok || !strings.Contains(msg, "cleanup: attach failed") {
		t.Errorf("a failed cleanup must fail a test whose assertions passed: %v %q", ok, msg)
	}
	if ok, msg := oldMasterVerdict(false, nil, []string{"restore step"}, nil); ok || !strings.Contains(msg, "assertions: restore step") || strings.Contains(msg, "SETUP") {
		t.Errorf("a failed assertion fails and is not a setup failure: %v %q", ok, msg)
	}
	if ok, msg := oldMasterVerdict(false, []string{"premise lost"}, nil, nil); ok || !strings.Contains(msg, "SETUP FAILED") || strings.Contains(msg, "assertions:") {
		t.Errorf("a setup failure is told apart from a finding: %v %q", ok, msg)
	}
	ok, msg := oldMasterVerdict(false, nil, []string{"a"}, []string{"b"})
	if ok || !strings.Contains(msg, "assertions: a") || !strings.Contains(msg, "cleanup: b") {
		t.Errorf("both are reported: %v %q", ok, msg)
	}
	if ok, msg := oldMasterVerdict(false, nil, nil, nil); ok || msg == "" {
		t.Errorf("a failure without a reason is still a failure: %v %q", ok, msg)
	}
}

// The record of THIS switchover is required, and only that one.
func TestSwitchoverMarkerWhy(t *testing.T) {
	good := oldMasterMarker{URL: "db1:3306", Elected: "db2:3306", Result: cluster.RejoinResultNoDivergence, Ts: 1000, ResultTs: 1000, Switchover: true}
	if why := switchoverMarkerWhy(&good, "db1:3306", "db2:3306", 1000); why != "" {
		t.Fatalf("the record of this switchover is accepted: %s", why)
	}
	for _, c := range []struct {
		name string
		m    func(m *oldMasterMarker) *oldMasterMarker
		want string
	}{
		{"absent", func(m *oldMasterMarker) *oldMasterMarker { return nil }, "no history record"},
		{"another server", func(m *oldMasterMarker) *oldMasterMarker { m.URL = "db3:3306"; return m }, "not of"},
		{"failover", func(m *oldMasterMarker) *oldMasterMarker { m.Switchover = false; return m }, "failover"},
		{"another elected master", func(m *oldMasterMarker) *oldMasterMarker { m.Elected = "db3:3306"; return m }, "elects"},
		{"another result", func(m *oldMasterMarker) *oldMasterMarker { m.Result = cluster.RejoinResultRestoreRefused; return m }, "ended"},
		{"stale", func(m *oldMasterMarker) *oldMasterMarker { m.Ts = 999; return m }, "stale"},
	} {
		m := good
		if why := switchoverMarkerWhy(c.m(&m), "db1:3306", "db2:3306", 1000); !strings.Contains(why, c.want) {
			t.Errorf("%s: %q, want it to name %q", c.name, why, c.want)
		}
	}
}

// After ForgetInstance the state and previous state still read Failed from before it: the fail count is
// what says that the monitor polled again. All of count, state and previous state are required.
func TestFailureThresholdWhy(t *testing.T) {
	if why := failureThresholdWhy(5, 5, "Failed", "Failed"); why != "" {
		t.Errorf("at the threshold with both states Failed: %s", why)
	}
	if why := failureThresholdWhy(9, 5, "Failed", "Failed"); why != "" {
		t.Errorf("above the threshold: %s", why)
	}
	for _, c := range []struct {
		failCount, maxFail int
		state, prev, want  string
	}{
		{0, 5, "Failed", "Failed", "below the threshold"}, // the stale state right after the forget
		{4, 5, "Suspect", "Suspect", "below the threshold"},
		{5, 5, "Failed", "Suspect", "previous state"}, // the tick that declared it: the edge needs the next one
		{5, 5, "Suspect", "Failed", "not Failed"},
		{0, 0, "Failed", "Failed", "below the threshold"}, // a threshold of 0 is read as 1: zero polls prove nothing
	} {
		if why := failureThresholdWhy(c.failCount, c.maxFail, c.state, c.prev); !strings.Contains(why, c.want) {
			t.Errorf("%+v: %q, want it to name %q", c, why, c.want)
		}
	}
}

// The probe SQL helper sets the binary log as the statements need it, explicitly, and puts the session's
// own value back, whether the statements succeed or fail; a connection it cannot restore is discarded.
func TestOldMasterExecRestoresSessionBinlog(t *testing.T) {
	newServer := func(t *testing.T) (*cluster.ServerMonitor, sqlmock.Sqlmock, *sqlx.DB) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		x := sqlx.NewDb(db, "sqlmock")
		return &cluster.ServerMonitor{URL: "db1:3306", Conn: x}, mock, x
	}
	orig := func(mock sqlmock.Sqlmock, v int) {
		mock.ExpectQuery("SELECT @@session.sql_log_bin").WillReturnRows(sqlmock.NewRows([]string{"v"}).AddRow(v))
	}
	for _, c := range []struct {
		name         string
		logged       bool
		orig         int
		set, restore string
	}{
		{"unlogged from a logging session", false, 1, "SET SESSION sql_log_bin=0", "SET SESSION sql_log_bin=1"},
		{"logged from a session left unlogged", true, 0, "SET SESSION sql_log_bin=1", "SET SESSION sql_log_bin=0"},
	} {
		s, mock, _ := newServer(t)
		orig(mock, c.orig)
		mock.ExpectExec(c.set).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectExec("DROP DATABASE x").WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectExec(c.restore).WillReturnResult(sqlmock.NewResult(0, 0))
		if err := oldMasterExec(s, c.logged, "DROP DATABASE x"); err != nil {
			t.Errorf("%s: %v", c.name, err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	// a failing statement stops the list and the value is still put back, with the statement's error
	s, mock, _ := newServer(t)
	orig(mock, 1)
	mock.ExpectExec("SET SESSION sql_log_bin=0").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("UPDATE t").WillReturnError(errors.New("boom"))
	mock.ExpectExec("SET SESSION sql_log_bin=1").WillReturnResult(sqlmock.NewResult(0, 0))
	if err := oldMasterExec(s, false, "UPDATE t", "UPDATE never"); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Errorf("the statement's error is returned: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
	// a value that cannot be put back is an error and the connection is discarded, not returned to the pool
	s, mock, x := newServer(t)
	orig(mock, 1)
	mock.ExpectExec("SET SESSION sql_log_bin=0").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("UPDATE t").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("SET SESSION sql_log_bin=1").WillReturnError(errors.New("denied"))
	err := oldMasterExec(s, false, "UPDATE t")
	if err == nil || !strings.Contains(err.Error(), "restore sql_log_bin=1") || !strings.Contains(err.Error(), "discarded") {
		t.Errorf("a failed restore is reported: %v", err)
	}
	if st := x.Stats(); st.Idle != 0 || st.InUse != 0 {
		t.Errorf("the connection must be discarded, idle %d in use %d", st.Idle, st.InUse)
	}
	// a session that cannot say its setting is not used
	s, mock, _ = newServer(t)
	mock.ExpectQuery("SELECT @@session.sql_log_bin").WillReturnError(errors.New("no"))
	if err := oldMasterExec(s, true, "DROP DATABASE x"); err == nil {
		t.Error("an unreadable session setting is an error")
	}
	if err := oldMasterExec(nil, true, "x"); err == nil {
		t.Error("no server is an error")
	}
}

// A test failure is a log line: a job is named by its task and its numbers, never by its payload or result.
func TestRejoinOldMasterRefusedJobBriefHasNoPayload(t *testing.T) {
	got := oldMasterJobBrief(config.Task{Id: 7, Task: "direct", Done: 1, State: 5, Result: "Error 1698 for user 'u'@'10.0.0.9'", Payload: "--password=s3cret", Server: "10.0.0.9"})
	for _, leak := range []string{"1698", "s3cret", "10.0.0.9", "password"} {
		if strings.Contains(got, leak) {
			t.Errorf("the brief of a job shows %q: %s", leak, got)
		}
	}
	if !strings.Contains(got, "direct") || !strings.Contains(got, "id 7") {
		t.Errorf("the brief names the task and its id: %s", got)
	}
	for task, want := range map[string]bool{"direct": true, "reseed": true, "reseedmysqldump": true, "flashbackxtrabackup": true, "errorlog": false, "restart": false, "script": false} {
		if oldMasterRestoreTask(task) != want {
			t.Errorf("restore task %q: want %t", task, want)
		}
	}
}

// A status counter the server does not report is an error, never a zero: an absent MariaDB counter on
// another engine must not read as "no restore step".
func TestRejoinOldMasterStatusNeverReadsAbsentAsZero(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := &cluster.ServerMonitor{URL: "db2:3306", Conn: sqlx.NewDb(db, "sqlmock")}
	rows := func(k, v string) *sqlmock.Rows {
		return sqlmock.NewRows([]string{"Variable_name", "Value"}).AddRow(k, v)
	}
	mock.ExpectQuery("SHOW GLOBAL STATUS LIKE 'Com_reset'").WillReturnRows(rows("Com_reset", "0"))
	mock.ExpectQuery("SHOW GLOBAL STATUS LIKE 'Com_reset'").WillReturnRows(rows("Com_reset", "3"))
	mock.ExpectQuery("SHOW GLOBAL STATUS LIKE 'Com_start_all_slaves'").WillReturnRows(sqlmock.NewRows([]string{"Variable_name", "Value"})) // not reported
	mock.ExpectQuery("SHOW GLOBAL STATUS LIKE 'Com_replica_start'").WillReturnError(errors.New("boom"))
	mock.ExpectQuery("SHOW GLOBAL STATUS LIKE 'Com_reset'").WillReturnRows(rows("Com_reset", "x"))
	if n, err := oldMasterStatus(s, "Com_reset"); err != nil || n != 0 {
		t.Errorf("reported 0: %d %v", n, err)
	}
	if n, err := oldMasterStatus(s, "Com_reset"); err != nil || n != 3 {
		t.Errorf("reported 3: %d %v", n, err)
	}
	if n, err := oldMasterStatus(s, "Com_start_all_slaves"); err == nil {
		t.Errorf("an absent counter must be an error, read as %d", n)
	}
	if _, err := oldMasterStatus(s, "Com_replica_start"); err == nil {
		t.Error("a failed read must be an error")
	}
	if _, err := oldMasterStatus(s, "Com_reset"); err == nil {
		t.Error("a value that is not a number must be an error")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
	if _, err := oldMasterStatus(nil, "Com_reset"); err == nil {
		t.Error("no server must be an error")
	}
}

// The newest binary log is the one a restart must leave, no smaller: a restart adds a file, a reset removes them.
func TestRejoinOldMasterNewestBinlog(t *testing.T) {
	name, size := oldMasterNewest(map[string]int64{"mariadb-bin.000001": 330, "mariadb-bin.000002": 353})
	if name != "mariadb-bin.000002" || size != 353 {
		t.Errorf("newest %s %d", name, size)
	}
}

// The class of an outcome tells a finding from an invalid setup or a cleanup: an unsafe dispatch is a
// finding whatever else failed with it, and nothing but a clean run is a PASS.
func TestOldMasterClass(t *testing.T) {
	for _, c := range []struct {
		dispatched               bool
		setup, failures, cleanup int
		want                     string
	}{
		{false, 0, 0, 0, "PASS"},
		{false, 1, 0, 0, "SETUP_INVALID"},
		{false, 0, 1, 0, "ASSERTION_FAILED"},
		{false, 0, 0, 1, "CLEANUP_FAILED"},
		{false, 1, 1, 1, "SETUP_INVALID"},
		{true, 0, 1, 1, "UNSAFE_RESTORE_DISPATCHED"},
		{true, 1, 0, 0, "UNSAFE_RESTORE_DISPATCHED"},
	} {
		if got := oldMasterClass(c.dispatched, c.setup, c.failures, c.cleanup); got != c.want {
			t.Errorf("%+v: %s, want %s", c, got, c.want)
		}
	}
}

// An end of a restore is shown by the flags AND the job records together, and by nothing else.
func TestOldMasterLifecycle(t *testing.T) {
	done := func(state int) []oldMasterJobChange {
		return []oldMasterJobChange{{URL: "db1:3306", Task: config.Task{Task: "direct", Done: 1, State: state}}}
	}
	for _, c := range []struct {
		name    string
		active  []string
		changed []oldMasterJobChange
		ended   bool
		in      string
	}{
		{"a flag is still set", []string{"db1:3306"}, done(3), false, "reseeding state is still set"},
		{"a flag clear and no job entry at all", nil, nil, false, "nothing records the end"},
		{"a job still processing", nil, []oldMasterJobChange{{URL: "db1:3306", Task: config.Task{Task: "direct", Done: 0, State: 1}}}, false, "not done"},
		{"done with a state that is not terminal", nil, done(1), false, "not terminal"},
		{"finished", nil, done(3), true, "ended on db1:3306"},
		{"ended in error", nil, done(5), true, "state 5"},
		{"a server object missing is reported active", []string{"db3:3306 (server object missing)"}, done(3), false, "missing"},
		{"two jobs, one still running", nil, append(done(3), oldMasterJobChange{URL: "db3:3306", Task: config.Task{Task: "reseed", Done: 0, State: 1}}), false, "not done on db3:3306"},
	} {
		ended, why := oldMasterLifecycle(c.active, c.changed)
		if ended != c.ended || !strings.Contains(why, c.in) {
			t.Errorf("%s: ended %t (%q), want %t naming %q", c.name, ended, why, c.ended, c.in)
		}
	}
}

// What a restore did is said as observed: an overwrite is reported only when the donor's value is there,
// "not observed" when the row did not change, and an unreadable value is never an outcome. A destination-only
// table that survives (a mysqldump overlay) is reported, not an error.
func TestOldMasterApplication(t *testing.T) {
	base := oldMasterState{Shared: "destination", Own: oldMasterOwnContents, GTID: "0-1-10", Binlogs: "b.000001:400"}
	over := base
	over.Shared = "donor"
	over.GTID = "0-2-14"
	over.Binlogs = "b.000001:400,b.000002:360"
	if got := oldMasterApplication(base, over); !strings.Contains(got, "OVERWRITTEN with the donor's value") || !strings.Contains(got, "destination-only table: kept") || !strings.Contains(got, `"0-1-10" -> "0-2-14"`) {
		t.Errorf("overlay: %s", got)
	}
	if got := oldMasterApplication(base, base); !strings.Contains(got, "OVERWRITE NOT OBSERVED") || strings.Contains(got, "OVERWRITTEN") {
		t.Errorf("no change: %s", got)
	}
	gone := base
	gone.Shared, gone.Own = "ERR(no connection)", "ERR(no connection)"
	if got := oldMasterApplication(base, gone); !strings.Contains(got, "UNREADABLE") || strings.Contains(got, "OVERWRITTEN") || strings.Contains(got, "NOT OBSERVED") {
		t.Errorf("unreadable: %s", got)
	}
	odd := base
	odd.Shared = "something else"
	if got := oldMasterApplication(base, odd); !strings.Contains(got, `changed "destination" -> "something else"`) {
		t.Errorf("another value: %s", got)
	}
	if got := oldMasterDataStage(base, gone); !strings.Contains(got, "UNREADABLE") {
		t.Errorf("data stage of unreadable values: %s", got)
	}
	if got := oldMasterDataStage(base, base); !strings.HasPrefix(got, "unchanged") {
		t.Errorf("data stage unchanged: %s", got)
	}
	rot := base
	rot.Binlogs = "b.000001:400,b.000002:330" // a restart adds a file: not a change of the data
	if got := oldMasterDataStage(base, rot); !strings.HasPrefix(got, "unchanged") {
		t.Errorf("a restart's new binary log is not a data change: %s", got)
	}
	if got := oldMasterDataStage(base, over); !strings.HasPrefix(got, "CHANGED") {
		t.Errorf("data stage changed: %s", got)
	}
}

// The scenario's intended values are verified on each node before the trigger: distinct values of the shared
// row, the destination-only table on the destination only, a readable position and inventory.
func TestOldMasterScenarioWhy(t *testing.T) {
	dest := oldMasterState{Shared: oldMasterSharedDestination, Own: oldMasterOwnContents, Tables: "own,shared", GTID: "0-1-10", Binlogs: "b.000001:400"}
	donor := oldMasterState{Shared: oldMasterSharedDonor, Tables: "shared"}
	if why := oldMasterScenarioWhy(dest, donor); why != "" {
		t.Fatalf("the intended scenario: %s", why)
	}
	for name, f := range map[string]func(d, o *oldMasterState){
		"destination value":   func(d, o *oldMasterState) { d.Shared = "common" },
		"donor value":         func(d, o *oldMasterState) { o.Shared = "common" },
		"same value both":     func(d, o *oldMasterState) { d.Shared, o.Shared = "x", "x" },
		"own contents":        func(d, o *oldMasterState) { d.Own = "1:a,2:b" },
		"own table unread":    func(d, o *oldMasterState) { d.Own = "ERR(x)" },
		"donor has own table": func(d, o *oldMasterState) { o.Tables = "own,shared" },
		"destination tables":  func(d, o *oldMasterState) { d.Tables = "shared" },
		"no position":         func(d, o *oldMasterState) { d.GTID = "" },
		"position unread":     func(d, o *oldMasterState) { d.GTID = "ERR(x)" },
		"no binlogs":          func(d, o *oldMasterState) { d.Binlogs = "" },
	} {
		d, o := dest, donor
		f(&d, &o)
		if oldMasterScenarioWhy(d, o) == "" {
			t.Errorf("%s: accepted", name)
		}
	}
}

// A server that is not there reads as an error everywhere: never as an empty value that could equal another.
func TestOldMasterReadStateMissingServer(t *testing.T) {
	st := oldMasterReadState(nil, "probe", true)
	for name, v := range map[string]string{"shared": st.Shared, "own": st.Own, "tables": st.Tables, "gtid": st.GTID, "binlogs": st.Binlogs, "channels": st.Channels} {
		if !strings.HasPrefix(v, "ERR") {
			t.Errorf("%s of a missing server reads %q", name, v)
		}
	}
	if oldMasterScenarioWhy(st, st) == "" {
		t.Error("a missing server is not a scenario")
	}
}

// The session value is put back even when it is the last step that fails: the statements all ran, and
// the caller must be told so (a schema created and not recorded would never be dropped).
func TestOldMasterExecCountAfterRestoreFailure(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := &cluster.ServerMonitor{URL: "db1:3306", Conn: sqlx.NewDb(db, "sqlmock")}
	mock.ExpectQuery("SELECT @@session.sql_log_bin").WillReturnRows(sqlmock.NewRows([]string{"v"}).AddRow(1))
	mock.ExpectExec("SET SESSION sql_log_bin=1").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("CREATE DATABASE p").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("SET SESSION sql_log_bin=1").WillReturnError(errors.New("denied"))
	ran, err := oldMasterExecCount(s, true, "CREATE DATABASE p")
	if ran != 1 || err == nil || !strings.Contains(err.Error(), "discarded") {
		t.Errorf("ran %d err %v: the statement ran and the failed restore is reported", ran, err)
	}
	// a statement that fails stops the count where it stopped
	s2db, mock2, _ := sqlmock.New()
	defer s2db.Close()
	s2 := &cluster.ServerMonitor{URL: "db2:3306", Conn: sqlx.NewDb(s2db, "sqlmock")}
	mock2.ExpectQuery("SELECT @@session.sql_log_bin").WillReturnRows(sqlmock.NewRows([]string{"v"}).AddRow(1))
	mock2.ExpectExec("SET SESSION sql_log_bin=0").WillReturnResult(sqlmock.NewResult(0, 0))
	mock2.ExpectExec("UPDATE a").WillReturnResult(sqlmock.NewResult(0, 1))
	mock2.ExpectExec("UPDATE b").WillReturnError(errors.New("boom"))
	mock2.ExpectExec("SET SESSION sql_log_bin=1").WillReturnResult(sqlmock.NewResult(0, 0))
	if ran, err := oldMasterExecCount(s2, false, "UPDATE a", "UPDATE b", "UPDATE c"); ran != 1 || err == nil {
		t.Errorf("ran %d err %v, want 1 and the error", ran, err)
	}
}

// Every SQL operation of the test is bounded: a server that stops answering costs the bound, not the
// driver's hour-long read timeout.
func TestOldMasterQueriesAreBounded(t *testing.T) {
	old := oldMasterOpTimeout
	oldMasterOpTimeout = 50 * time.Millisecond
	defer func() { oldMasterOpTimeout = old }()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := &cluster.ServerMonitor{URL: "db1:3306", Conn: sqlx.NewDb(db, "sqlmock")}
	mock.ExpectQuery("SELECT v").WillDelayFor(2 * time.Second).WillReturnRows(sqlmock.NewRows([]string{"v"}).AddRow("x"))
	start := time.Now()
	if _, err := oldMasterQueryString(s, "SELECT v"); err == nil {
		t.Error("a query that does not answer within the bound is an error")
	}
	if time.Since(start) > time.Second {
		t.Errorf("the query was not cut at the bound: %s", time.Since(start))
	}
}

// A restore is not shown inactive on a server that is not there, nor on a member nobody recorded: the
// cleanup stops. The third member counts like the other two.
func TestOldMasterRestoreActiveMissingServer(t *testing.T) {
	cl := &cluster.Cluster{Name: "disposable-1", Conf: new(config.Config), StateMachine: &state.StateMachine{}}
	r := &oldMasterRun{cl: cl}
	if why := r.restoreActive(); !strings.Contains(why, "never recorded") {
		t.Errorf("no recorded members: %q", why)
	}
	r.members = []string{"db1:3306", "db2:3306", "db3:3306"}
	if why := r.restoreActive(); !strings.Contains(why, "db1:3306 is missing") {
		t.Errorf("a missing object is unknown, not inactive: %q", why)
	}
	active, changed := r.restoreEvidence(nil)
	if len(active) != 3 || len(changed) != 0 {
		t.Errorf("missing objects are reported as not ended: %v %v", active, changed)
	}
	if got := r.memberStates(); strings.Count(got, "SERVER OBJECT MISSING") != 3 {
		t.Errorf("the final state names each missing member: %s", got)
	}
	// every member is read, the third one included: a restore job not done on it stops the cleanup, and
	// a job done does not
	mk := func(host string, task config.Task) *cluster.ServerMonitor {
		s := &cluster.ServerMonitor{URL: host + ":3306", Host: host, Port: "3306", JobResults: config.NewTasksMap()}
		if task.Task != "" {
			s.JobResults.Set(task.Task, &task)
		}
		return s
	}
	cl.Servers = []*cluster.ServerMonitor{mk("db1", config.Task{Task: "direct", Done: 1, State: 3}), mk("db2", config.Task{}), mk("db3", config.Task{Task: "reseed", Done: 0, State: 1})}
	if why := r.restoreActive(); !strings.Contains(why, "db3:3306") || !strings.Contains(why, "not done") {
		t.Errorf("the third member's running restore is seen: %q", why)
	}
	cl.Servers[2] = mk("db3", config.Task{Task: "reseed", Done: 1, State: 4})
	if why := r.restoreActive(); why != "" {
		t.Errorf("every restore done, nothing active: %q", why)
	}
}

// A state line holds the values the scenario wrote and the counters, nothing of the server object.
func TestOldMasterStateStringIsNotAServerDump(t *testing.T) {
	st := oldMasterState{URL: "db1:3306", Shared: "destination", Own: "1:a", Tables: "own,shared", GTID: "0-1-2", Binlogs: "b:1", Channels: "0"}
	if got := st.String(); !strings.Contains(got, `shared="destination"`) || strings.Contains(strings.ToLower(got), "pass") {
		t.Errorf("state line: %s", got)
	}
}
