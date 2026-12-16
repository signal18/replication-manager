// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package regtest

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
	"time"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/misc"
)

// TestRejoinOldMasterWithDataRefusedAutoseedOn and ...Off are the proof of #2579: a former primary
// remembered by repman (a real switchover made it so), back with no crash record and holding data
// a restore would overwrite, is refused (restore-refused), whatever autoseed is, with a restore
// method armed (autorejoin-mysqldump): no RESET, no DROP, no CHANGE MASTER and no START reached it
// since its restart, its rows are those it had, its GTID position (gtid_binlog_pos) is unchanged and the
// newest binary log that existed before the stop is still there, no smaller (the restart may open a new
// file: that is not a reset), and it has no replication channel. This branch attaches nothing; the
// rejoin hooks and the fencing before it are unchanged.
//
// Named-only (not in ALL, not in testTargets, which are tied to ALL): on a build without the guard
// they can dispatch a restore that OVERWRITES the former primary of the cluster (whether the dump then
// completes depends on the run). Enforced, before anything is
// changed (a miss is a SKIP): the operator's declaration that the cluster is disposable (the
// cluster's exact name in REPMAN_REGTEST_DISPOSABLE_CLUSTERS, in the environment of the server
// process: it records that an operator said so, the test cannot verify it), OpenSVC or Kubernetes
// (the test stops and starts a database service; the On-Premise orchestrator starts a database
// through an SSH script this test does not configure), a healthy master-slave MariaDB cluster of
// exactly three servers (a master and two replicas, each replica with the one managed channel and no
// other, the master with none), no preferred-backup server (the elected master is the dump donor),
// no relay, no arbitration, no pending crash record, and the dump and SQL client binaries of the direct restore
// (backup-mysqldump-path, backup-mysqlclient-path) on the replication-manager host. Another shape SKIPs. MariaDB only: the
// counters of the restart are read as MariaDB names them; MySQL and Percona name them
// differently and need their own validation.
//
// The settings (autorejoin, autorejoin-mysqldump, autoseed) are set in memory by the test; the
// runner restores the configuration (SaveTestConf at its start, RestoreConf at its end): the test
// never saves it again. autorejoin-mysqldump is the first method RejoinMasterSST tries, so the
// restore an unguarded build sends is the direct mysqldump, whatever other method is armed.
//
// Outcomes are told apart, the framework's result being a boolean: a SKIP (SkipReason: an environment the
// test does not apply to), SETUP_INVALID (the scenario could not be established, or was lost, before the
// trigger: not a finding), ASSERTION_FAILED, UNSAFE_RESTORE_DISPATCHED (a restore step reached a server:
// the failure is permanent, and what the restore did is then read, read only, in six stages: dispatch,
// application, data, terminal restore outcome, rejoin accounting, cleanup) and CLEANUP_FAILED. An
// overwrite that is not observed is reported as such, and an end of the restore that the flags and the
// job records do not show is reported UNRESOLVED: a timeout establishes nothing.
//
// Cleanup is decided by what was PROVEN, not by what the test would like to do (oldMasterCleanupMode):
// before the first change of the former primary only the probe schema this run created is dropped;
// after it, nothing is written, dropped or attached unless the refusal, the absence of a restore step
// and the data were all proven, and then only when no restore is active on any of the three servers
// (checked again before each write); otherwise the retained state of every member is reported for the
// teardown of the disposable cluster. A cleanup that fails fails the test.
//
// Run by name: /api/clusters/<cluster>/tests/actions/run/testRejoinOldMasterWithDataRefusedAutoseedOn
func (regtest *RegTest) TestRejoinOldMasterWithDataRefusedAutoseedOn(cl *cluster.Cluster, conf string, test *cluster.Test) bool {
	return rejoinOldMasterWithDataRefused(cl, test, true)
}

func (regtest *RegTest) TestRejoinOldMasterWithDataRefusedAutoseedOff(cl *cluster.Cluster, conf string, test *cluster.Test) bool {
	return rejoinOldMasterWithDataRefused(cl, test, false)
}

const oldMasterProbePrefix = "regtest_old_master_refuse_"

// oldMasterTarget is the setup the named-only tests apply to, checked by the tests themselves.
var oldMasterTarget = TestTarget{TopologyTarget: []string{config.TopoMasterSlave}, NumberNodesTarget: 3}

// oldMasterCounters are the statements a restore sends, as MariaDB counts them since its start. Each is
// read as a row of SHOW GLOBAL STATUS: a counter the server does not report is an error, never a zero.
var oldMasterCounters = []string{"Com_reset", "Com_drop_table", "Com_drop_db", "Com_change_master", "Com_start_slave", "Com_start_all_slaves"}

// oldMasterRestoreTasks says whether a job task is a restore (the direct reseed, reseed*, flashback*).
func oldMasterRestoreTask(task string) bool {
	return task == "direct" || strings.HasPrefix(task, "reseed") || strings.HasPrefix(task, "flashback")
}

// oldMasterFacts are what the test observes of the cluster before it changes anything.
type oldMasterFacts struct {
	Declared      bool   // the cluster is in REPMAN_REGTEST_DISPOSABLE_CLUSTERS
	Orchestrator  string // cl.GetOrchestrator()
	TargetMiss    string // oldMasterTarget.missReason: "" when matched
	Servers       int    // number of servers of the cluster
	Discovered    string // cl.GetTopology(): what the monitor found, to compare with the declared topology
	ActivePassive bool
	Relay         bool // the dump would come from a relay: MxsBinlogOn or MultiTierSlave
	Arbitration   bool
	HaveMaster    bool
	MariaDB       bool
	ToolMiss      string // the dump or client binary the direct restore runs, absent on the replication-manager host: "" when both are there
}

// skipReason is why the test does not run on this cluster, "" when it does: a SKIP, before anything is changed.
func (f oldMasterFacts) skipReason() string {
	switch {
	case !f.Declared:
		return "the cluster is not declared disposable: on a build without the guard this test can overwrite the former primary; the environment of the replication-manager server process must hold " + taggedRejoinDisposableEnv + " with the exact name of the cluster"
	case f.Orchestrator != config.ConstOrchestratorOpenSVC && f.Orchestrator != config.ConstOrchestratorKubernetes:
		return "it stops and starts a database service through its orchestrator (OpenSVC or Kubernetes), the cluster's is " + f.Orchestrator
	case f.TargetMiss != "":
		return f.TargetMiss
	case f.Servers != 3:
		return fmt.Sprintf("the verified shape is a master and two replicas, the cluster has %d servers", f.Servers)
	case f.Discovered != config.TopoMasterSlave:
		return fmt.Sprintf("the topology the monitor discovered is %q, not %q", f.Discovered, config.TopoMasterSlave)
	case f.ActivePassive:
		return "active-passive mode"
	case f.Relay:
		return "a relay server (maxscale binlog or multi-tier replica) would be the dump source"
	case f.Arbitration:
		return "arbitration is on: a peer's verdict could create a crash record"
	case !f.HaveMaster:
		return "no master"
	case !f.MariaDB:
		return "MariaDB only: the restart counters are MariaDB's (MySQL and Percona count them as Com_change_replication_source, Com_replica_start...), their compatibility is validated separately"
	case f.ToolMiss != "":
		return f.ToolMiss
	}
	return ""
}

// oldMasterToolWhy says why the restore a build without the guard would run could not start on the
// replication-manager host, "" when the dump and client paths pass oldMasterExecutableWhy. Without
// them a restore could not start at all and its absence would read as a refusal: the test does not
// apply to this host (a SKIP, before anything is changed), it is not a finding and not a failed setup.
// It is an applicability check of the two paths, not a proof that the restore would succeed.
func oldMasterToolWhy(dump, client string) string {
	for _, tool := range []struct{ what, path string }{{"dump client (backup-mysqldump-path)", dump}, {"SQL client (backup-mysqlclient-path)", client}} {
		if why := oldMasterExecutableWhy(tool.path); why != "" {
			return fmt.Sprintf("the direct mysqldump restore needs the %s on the replication-manager host: %s", tool.what, why)
		}
	}
	return ""
}

// oldMasterExecutableWhy follows the product's own path, for the exact string GetMysqlDumpPath /
// GetMysqlclientPath returns: RejoinDirectDump first stats that string (relative to the working
// directory of the server process, never through PATH) and refuses when it does not exist, and
// JobRejoinMysqldumpFromSource then runs it with exec.CommandContext, which resolves a name without a
// separator through PATH and takes any other path as it is. So: the string must stat (a bare name
// the product's stat would reject is rejected here too, whatever PATH holds), be a regular file
// (a directory or a device is not a program; a symlink is followed, as the kernel does), and
// exec.LookPath, the resolution exec applies, must accept it for this process (a file this
// process may not execute, the execute permission as the kernel evaluates it, is refused). "" when it does.
//
// What it cannot establish: that the file is the dump or client it is named for, that it is compatible
// with the servers, that its libraries load, that no noexec mount or security policy blocks it, or
// that it is still there when a restore would run. Its purpose is narrower: that a PASS is not one in
// which, on this host, the restore a build without the guard sends could not even have started.
func oldMasterExecutableWhy(path string) string {
	fi, err := os.Stat(path)
	switch {
	case err != nil:
		return fmt.Sprintf("%q: %s", path, err)
	case fi.IsDir():
		return fmt.Sprintf("%q is a directory", path)
	case !fi.Mode().IsRegular():
		return fmt.Sprintf("%q is not a regular file (%s)", path, fi.Mode().Type())
	}
	if _, err := exec.LookPath(path); err != nil {
		return fmt.Sprintf("%q cannot be executed by the replication-manager process: %s", path, err)
	}
	return ""
}

func oldMasterObserve(cl *cluster.Cluster) oldMasterFacts {
	f := oldMasterFacts{
		Declared:      disposableClusterListed(os.Getenv(taggedRejoinDisposableEnv), cl.Name),
		Orchestrator:  cl.GetOrchestrator(),
		TargetMiss:    oldMasterTarget.missReason(cl),
		Servers:       len(cl.GetServers()),
		Discovered:    cl.GetTopology(),
		ActivePassive: cl.Conf.ActivePassive,
		Relay:         cl.Conf.MxsBinlogOn || cl.Conf.MultiTierSlave,
		Arbitration:   cl.Conf.Arbitration,
	}
	if m := cl.GetMaster(); m != nil {
		f.HaveMaster = true
		f.MariaDB = m.DBVersion != nil && m.DBVersion.IsMariaDB()
	}
	if f.Declared {
		f.ToolMiss = oldMasterToolWhy(cl.GetMysqlDumpPath(), cl.GetMysqlclientPath())
	}
	return f
}

// Cleanup modes: what the state of the proof allows.
const (
	oldMasterCleanupProbe    = "probe"    // nothing of the former primary was changed: drop the probe schema this run created
	oldMasterCleanupReattach = "reattach" // refusal, no restore step and data kept all proven: attach it again, then drop the probe
	oldMasterCleanupNone     = "none"     // a change was made and not everything is proven: write nothing, report what is retained
)

// oldMasterCleanupMode decides the cleanup from two facts only. touched: the test changed the former
// primary (its replication channel or its rows), from which a restore may reach it. proven: the
// refusal, the absence of any restore step since the restart, the data and the premise were all
// established. A destructive restore that was dispatched, or anything not proven, is never repaired by
// this test: it can neither tell what the restore did nor that it ended.
func oldMasterCleanupMode(touched, proven bool) string {
	switch {
	case !touched:
		return oldMasterCleanupProbe
	case proven:
		return oldMasterCleanupReattach
	}
	return oldMasterCleanupNone
}

// oldMasterVerdict is the result of the test: setup, assertions AND cleanup, a cleanup that failed or did
// not run included. A setup failure (the premise of the scenario could not be established or was lost
// before the trigger) is told apart from an assertion failure (the scenario ran and the node was not
// left as it must be): only the second is a finding about the code under test.
func oldMasterVerdict(mainOK bool, setupFailures, failures, cleanupFailures []string) (bool, string) {
	var parts []string
	if len(setupFailures) > 0 {
		parts = append(parts, "SETUP FAILED, not a finding about the code under test: "+strings.Join(setupFailures, "; "))
	}
	if !mainOK && len(failures) > 0 {
		parts = append(parts, "assertions: "+strings.Join(failures, "; "))
	}
	if !mainOK && len(setupFailures) == 0 && len(failures) == 0 {
		parts = append(parts, "assertions: failed without a reason")
	}
	if len(cleanupFailures) > 0 {
		parts = append(parts, "cleanup: "+strings.Join(cleanupFailures, "; "))
	}
	return len(parts) == 0, strings.Join(parts, " | ")
}

// oldMasterMarker is the identity of a history record: what the switchover wrote, compared as a value.
type oldMasterMarker struct {
	URL, Elected, Result, ArchiveDir string
	Ts, ResultTs                     int64
	Switchover                       bool
}

func oldMasterMarkerOf(c *cluster.Crash) *oldMasterMarker {
	if c == nil {
		return nil
	}
	return &oldMasterMarker{URL: c.URL, Elected: c.ElectedMasterURL, Result: c.RejoinResult, ArchiveDir: c.ArchiveDir, Ts: c.UnixTimestamp, ResultTs: c.RejoinResultTs, Switchover: c.Switchover}
}

// switchoverMarkerWhy says why a history record is not the one the switchover of THIS run wrote for the
// former primary, "" when it is: present, for the former primary, a switchover (not a failover), electing
// the donor, ended no-divergence, and born during the run (not before notBefore, in Unix seconds). An
// absent record is not accepted: the switchover records one.
func switchoverMarkerWhy(m *oldMasterMarker, former, donor string, notBefore int64) string {
	switch {
	case m == nil:
		return "no history record for the former primary: a switchover records one"
	case m.URL != former:
		return fmt.Sprintf("the record is of %s, not of %s", m.URL, former)
	case !m.Switchover:
		return "the record is of a failover, not of a switchover"
	case m.Elected != donor:
		return fmt.Sprintf("the record elects %q, not %q", m.Elected, donor)
	case m.Result != cluster.RejoinResultNoDivergence:
		return fmt.Sprintf("the record ended %q, not %q", m.Result, cluster.RejoinResultNoDivergence)
	case m.Ts < notBefore:
		return fmt.Sprintf("the record is dated %d, before this run's switchover (%d): stale", m.Ts, notBefore)
	}
	return ""
}

// failureThresholdWhy says why a server taken down and forgotten has not yet reached, again, the failed
// state the recovery edge needs: ForgetInstance zeroes the fail count, the monitor then moves the node
// through Suspect up to maxFail, and the edge back up is taken only from a previous state Failed. State
// and previous state read Failed from before the forget until the first poll after it: the count is what
// says that the polls happened.
func failureThresholdWhy(failCount, maxFail int, state, prevState string) string {
	if maxFail < 1 {
		maxFail = 1
	}
	switch {
	case failCount < maxFail:
		return fmt.Sprintf("fail count %d, below the threshold %d", failCount, maxFail)
	case state != "Failed":
		return fmt.Sprintf("state %q, not Failed", state)
	case prevState != "Failed":
		return fmt.Sprintf("previous state %q, not Failed", prevState)
	}
	return ""
}

// oldMasterOpTimeout (a variable only so that a unit test can shorten it) bounds every SQL operation of the test: the pool's DSN read timeout is an hour
// (db-servers-read-timeout), so a server that stops answering would otherwise hold the test for that long.
var oldMasterOpTimeout = 30 * time.Second

func oldMasterCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), oldMasterOpTimeout)
}

// oldMasterExec runs statements on one pinned connection of the pool with the binary log set as the
// statements need it, explicitly (logged: sql_log_bin=1, so that a schema or a drop replicates; not
// logged: sql_log_bin=0, so that nothing does), and puts the session's own value back before the
// connection returns to the pool: the driver's session reset does not reset SQL session variables. A
// connection whose value cannot be put back is discarded, not returned, and the error says so.
func oldMasterExec(s *cluster.ServerMonitor, logged bool, stmts ...string) error {
	_, err := oldMasterExecCount(s, logged, stmts...)
	return err
}

// oldMasterExecCount is oldMasterExec that also says how many statements ran to completion: an error
// after the last statement (the session value could not be put back) must not hide that they all ran.
// Every statement and the restore of the session value is bounded by oldMasterOpTimeout.
func oldMasterExecCount(s *cluster.ServerMonitor, logged bool, stmts ...string) (ran int, err error) {
	if s == nil || s.Conn == nil {
		return 0, fmt.Errorf("no connection")
	}
	ctx, cancel := oldMasterCtx()
	conn, err := s.Conn.Conn(ctx)
	cancel()
	if err != nil {
		return 0, err
	}
	var orig int
	ctx, cancel = oldMasterCtx()
	err = conn.QueryRowContext(ctx, "SELECT @@session.sql_log_bin").Scan(&orig)
	cancel()
	if err != nil {
		conn.Close()
		return 0, fmt.Errorf("read sql_log_bin: %w", err)
	}
	want := 0
	if logged {
		want = 1
	}
	defer func() {
		rctx, rcancel := oldMasterCtx()
		defer rcancel()
		if _, rerr := conn.ExecContext(rctx, fmt.Sprintf("SET SESSION sql_log_bin=%d", orig)); rerr != nil {
			conn.Raw(func(any) error { return driver.ErrBadConn }) // the pool drops it
			err = errors.Join(err, fmt.Errorf("restore sql_log_bin=%d: %w (connection discarded)", orig, rerr))
		}
		conn.Close()
	}()
	ctx, cancel = oldMasterCtx()
	_, err = conn.ExecContext(ctx, fmt.Sprintf("SET SESSION sql_log_bin=%d", want))
	cancel()
	if err != nil {
		return 0, fmt.Errorf("set sql_log_bin=%d: %w", want, err)
	}
	for _, stmt := range stmts {
		ctx, cancel = oldMasterCtx()
		_, err = conn.ExecContext(ctx, stmt)
		cancel()
		if err != nil {
			return ran, fmt.Errorf("%s: %w", stmt, err)
		}
		ran++
	}
	return ran, nil
}

// oldMasterJobBrief names a job entry without its payload or result: they can hold what a restore
// printed (a command line, an error with an address), and a test failure is a log line.
func oldMasterJobBrief(t config.Task) string {
	return fmt.Sprintf("task %s id %d done %d state %d start %d end %d", t.Task, t.Id, t.Done, t.State, t.Start, t.End)
}

// oldMasterStages is what is known of each stage of the scenario, said apart: an unsafe restore has a
// dispatch (the code under test sent it), an application (what it did to the data), a terminal outcome
// (the restore ended, or is not known to have), an accounting (what the rejoin recorded about it) and a
// cleanup outcome. A stage that was not reached says so; nothing is inferred from another stage.
type oldMasterStages struct {
	Dispatch, Application, Data, Terminal, Accounting, Cleanup string
}

func newOldMasterStages() oldMasterStages {
	n := "not reached"
	return oldMasterStages{Dispatch: n, Application: n, Data: n, Terminal: n, Accounting: n, Cleanup: n}
}

func (g oldMasterStages) String() string {
	return fmt.Sprintf("dispatch: %s | application: %s | data: %s | terminal restore outcome: %s | rejoin accounting: %s | cleanup: %s",
		g.Dispatch, g.Application, g.Data, g.Terminal, g.Accounting, g.Cleanup)
}

// oldMasterRun is one execution of the test.
type oldMasterRun struct {
	cl       *cluster.Cluster
	test     *cluster.Test
	autoseed bool
	label    string

	schema      string // the probe schema, unique to this run
	schemaOwned bool   // this run issued its CREATE (the name is unique and was absent): only then is it ever dropped
	touched     bool   // from the first change of the former primary
	proven      bool   // everything proven (set at the end of the assertions)
	dispatched  bool   // a restore step reached a server: the failure is permanent, whatever follows
	unresolved  bool   // a restore was dispatched and its end could not be established

	formerURL, donorURL, dumpURL string
	members                      []string // the URLs of the three servers, from the start
	setupFailures                []string // the premise could not be established, or was lost before the trigger
	failures                     []string // the scenario ran: what the node must be is not what it is
	consequences                 []string // what a dispatched restore did, read after it: evidence, not further assertions
	cleanupFailures              []string
	stages                       oldMasterStages
}

func (r *oldMasterRun) logf(format string, args ...interface{}) {
	tlsLogf(r.cl, r.label+": "+format, args...)
}

func (r *oldMasterRun) bad(format string, args ...interface{}) {
	r.failures = append(r.failures, fmt.Sprintf(format, args...))
}

func (r *oldMasterRun) setupBad(format string, args ...interface{}) {
	r.setupFailures = append(r.setupFailures, fmt.Sprintf(format, args...))
}

func (r *oldMasterRun) cleanupBad(format string, args ...interface{}) {
	r.cleanupFailures = append(r.cleanupFailures, fmt.Sprintf(format, args...))
}

func rejoinOldMasterWithDataRefused(cl *cluster.Cluster, test *cluster.Test, autoseed bool) (res bool) {
	r := &oldMasterRun{cl: cl, test: test, autoseed: autoseed, label: fmt.Sprintf("RejoinOldMasterWithDataRefused(autoseed=%t)", autoseed), stages: newOldMasterStages()}
	// What the test exercises, SKIP otherwise: nothing is changed before this is known. A SKIP is its own
	// outcome (test.SkipReason), never a setup, assertion or cleanup failure.
	if why := oldMasterObserve(cl).skipReason(); why != "" {
		test.SkipReason = why
		return false
	}
	if why := oldMasterHealthy(cl); why != "" {
		test.SkipReason = why
		return false
	}
	// The settings of the run, in memory, through the setters the other tests use (Autoseed has none): the
	// runner saved the whole configuration before the test (SaveTestConf copies Conf) and restores it when
	// the test returns (RestoreConf).
	cl.SetRejoin(true)
	cl.SetRejoinDump(true)
	cl.Conf.Autoseed = autoseed
	r.schema = oldMasterProbePrefix + electionSuffix()
	// the cleanup and the verdict, whatever way run ends (a panic too: the runner recovers it afterwards)
	defer func() {
		mode := oldMasterCleanupMode(r.touched, r.proven)
		r.cleanup()
		if len(r.cleanupFailures) == 0 {
			r.stages.Cleanup = "done (" + mode + ")"
		} else {
			r.stages.Cleanup = "FAILED or NOT RUN (" + mode + "): the state is retained and reported"
		}
		ok, msg := oldMasterVerdict(res, r.setupFailures, r.failures, r.cleanupFailures)
		class := oldMasterClass(r.dispatched, len(r.setupFailures), len(r.failures), len(r.cleanupFailures))
		r.logf("CLASS %s | %s", class, r.stages)
		if len(r.consequences) > 0 {
			r.logf("CONSEQUENCES read after the dispatch: %s", strings.Join(r.consequences, "; "))
		}
		if !ok {
			tlsLogf(cl, "FAIL %s [%s]: %s", r.label, class, msg)
		}
		res = ok
	}()
	return r.run()
}

// oldMasterClass names the kind of outcome, from the counts alone. The framework's result is a boolean: this
// is the diagnostic that tells a finding about the code under test from an invalid setup or a cleanup. An
// unsafe dispatch is a finding whatever else failed with it.
func oldMasterClass(dispatched bool, setup, failures, cleanup int) string {
	switch {
	case dispatched:
		return "UNSAFE_RESTORE_DISPATCHED"
	case setup > 0:
		return "SETUP_INVALID"
	case failures > 0:
		return "ASSERTION_FAILED"
	case cleanup > 0:
		return "CLEANUP_FAILED"
	}
	return "PASS"
}

// oldMasterHealthy says why the cluster is not the verified starting topology, "" when it is: a SKIP,
// before anything is changed. Three MariaDB servers, the master with no replication channel, each replica
// with the one managed channel and no other, from the master's host and port, no preferred-backup server
// (the elected master is then the dump donor), nothing failing over, no crash record, no restore.
func oldMasterHealthy(cl *cluster.Cluster) string {
	master := cl.GetMaster()
	servers := cl.GetServers()
	switch {
	case cl.IsInFailover():
		return "a failover or switchover is in progress"
	case master == nil || master.IsDown():
		return "no master answering"
	case len(cl.GetCrashes()) != 0:
		return fmt.Sprintf("%d crash record(s) are pending: they could be mistaken for the one this test looks for", len(cl.GetCrashes()))
	case len(servers) != 3 || len(cl.GetSlaves()) != 2:
		return fmt.Sprintf("the verified shape is a master and two replicas, the cluster has %d servers and %d replicas", len(servers), len(cl.GetSlaves()))
	}
	for _, s := range servers {
		if s == nil || s.IsDown() || s.Conn == nil {
			return "a server is not answering"
		}
		if s.DBVersion == nil || !s.DBVersion.IsMariaDB() {
			return "every server must be MariaDB: " + s.URL + " is not"
		}
		if s.PreferedBackup {
			return s.URL + " is a preferred backup server: the dump donor would not be the elected master"
		}
		if s.HasAnyReseedingState() {
			return "a restore is in progress on " + s.URL
		}
		n, err := oldMasterChannels(s)
		want := 1
		if s.URL == master.URL {
			want = 0
		}
		if err != nil || n != want {
			return fmt.Sprintf("%s has %d replication channel(s) (%v), the verified shape has %d", s.URL, n, err, want)
		}
		if s.URL != master.URL {
			if why := oldMasterReplicates(s, master); why != "" {
				return why
			}
		}
	}
	return ""
}

// oldMasterReplicates says why s does not replicate from source, "" when its channel runs with no error
// from the source's host AND port.
func oldMasterReplicates(s, source *cluster.ServerMonitor) string {
	st, err := tlsChannel(nil, s)
	switch {
	case err != nil:
		return fmt.Sprintf("the replication of %s is not readable: %s", s.URL, err)
	case st.SlaveIORunning.String != "Yes" || st.SlaveSQLRunning.String != "Yes":
		return fmt.Sprintf("%s does not replicate: io %s sql %s", s.URL, st.SlaveIORunning.String, st.SlaveSQLRunning.String)
	case st.LastIOErrno.String != "" && st.LastIOErrno.String != "0", st.LastSQLErrno.String != "" && st.LastSQLErrno.String != "0":
		return fmt.Sprintf("%s replicates with an error (io %s, sql %s)", s.URL, st.LastIOErrno.String, st.LastSQLErrno.String)
	case st.MasterHost.String != misc.Unbracket(source.Host) || st.MasterPort.String != source.Port:
		return fmt.Sprintf("%s replicates from %s:%s, not from %s:%s", s.URL, st.MasterHost.String, st.MasterPort.String, misc.Unbracket(source.Host), source.Port)
	}
	return ""
}

// oldMasterPremise is the state the scenario stands on: this run's switchover made the former primary the
// old master repman remembers, and nothing since has replaced it.
type oldMasterPremise struct {
	former, donor  *cluster.ServerMonitor // the objects of the start: a reload replaces them
	masterChangeTs int64                  // the switchover's: another switchover moves it, a failover counter does not
	failoverCtr    int
	marker         *oldMasterMarker // the switchover's record, until ForgetInstance deletes it on purpose
}

// premiseWhy says why the premise no longer holds, "" when it does. withMarker: the switchover's record
// must still be there as it was (before the forget); otherwise no record of the former primary may exist
// (after it), neither in the working set nor in the history: the no-crash state the test is about.
func (r *oldMasterRun) premiseWhy(p *oldMasterPremise, withMarker bool) string {
	cl := r.cl
	master := cl.GetMaster()
	switch {
	case cl.GetServerFromURL(r.formerURL) != p.former || cl.GetServerFromURL(r.donorURL) != p.donor:
		return "a server object was replaced (a configuration reload clears what the process remembers)"
	case master == nil || master.URL != r.donorURL:
		return "the master is no longer " + r.donorURL
	case cl.MasterChangeTs != p.masterChangeTs:
		return fmt.Sprintf("the master was designated again (%d, was %d): another switchover", cl.MasterChangeTs, p.masterChangeTs)
	case cl.FailoverCtr != p.failoverCtr:
		return "a failover took place"
	case cl.IsInFailover():
		return "a failover or switchover is in progress"
	case p.former.HasAnyReseedingState():
		return "a restore is running on " + r.formerURL
	case !cl.Conf.Autorejoin || !cl.Conf.AutorejoinMysqldump || cl.Conf.Autoseed != r.autoseed:
		return "the test's settings were replaced (a configuration reload)"
	}
	m := oldMasterMarkerOf(cl.GetLatestCrashForServer(r.formerURL))
	if withMarker {
		if m == nil || *m != *p.marker {
			return "the switchover's history record changed or is gone"
		}
		return ""
	}
	if m != nil {
		return fmt.Sprintf("a record of %s exists (result %q): the node would not be in the no-crash state", r.formerURL, m.Result)
	}
	for _, w := range cl.GetCrashes() {
		if w != nil && w.URL == r.formerURL {
			return "a working crash record of " + r.formerURL + " exists"
		}
	}
	return ""
}

// consequence records what a dispatched restore did to the node, read after it: evidence of the unsafe
// path, not a further assertion (the dispatch is already the failure).
func (r *oldMasterRun) consequence(format string, args ...interface{}) {
	msg := fmt.Sprintf(format, args...)
	r.consequences = append(r.consequences, msg)
	r.logf("consequence: %s", msg)
}

// topologyLine is the identity and the roles of the servers, as the monitor has them.
func (r *oldMasterRun) topologyLine() string {
	m := r.cl.GetMaster()
	var parts []string
	for _, s := range r.cl.GetServers() {
		if s == nil {
			parts = append(parts, "<server object missing>")
			continue
		}
		role := "replica"
		if m != nil && m.URL == s.URL {
			role = "master"
		}
		parts = append(parts, fmt.Sprintf("%s(%s,%s)", s.URL, role, s.GetState()))
	}
	return fmt.Sprintf("topology %q master-change %d failover-count %d: %s", r.cl.GetTopology(), r.cl.MasterChangeTs, r.cl.FailoverCtr, strings.Join(parts, " "))
}

func (r *oldMasterRun) run() bool {
	cl := r.cl
	master := cl.GetMaster()
	if master == nil {
		r.setupBad("no master")
		return false
	}
	r.formerURL = master.URL
	for _, s := range cl.GetServers() {
		if s == nil {
			r.setupBad("a server object is missing from the cluster")
			return false
		}
		r.members = append(r.members, s.URL)
	}
	probe := r.schema
	// every step up to the first change of the former primary is setup: a failure there is not a finding
	bad := r.setupBad
	r.logf("start: %s", r.topologyLine())

	// (The dump and client binaries the restore needs on this host were checked with the other
	// applicability facts, a SKIP, before the settings were touched: oldMasterToolWhy.)

	// 1. A logged probe on the master, created by this run (the name is unique and must be absent; a schema
	// that exists is not ours): logged, so that it replicates and its GTID is in the binlog. Ownership is
	// recorded BEFORE the statement is issued: a statement that ran and whose session restore then failed
	// must still be dropped (the drop is IF EXISTS), and nothing else is ever dropped.
	if n, err := oldMasterQueryString(master, "SELECT COUNT(*) FROM information_schema.schemata WHERE schema_name = '"+probe+"'"); err != nil || n != "0" {
		bad("the probe schema %s is not absent on %s (%q, %v)", probe, r.formerURL, n, err)
		return false
	}
	r.schemaOwned = true
	if err := oldMasterExec(master, true, "CREATE DATABASE "+probe); err != nil {
		bad("probe schema on %s: %s", r.formerURL, err)
		return false
	}
	if err := oldMasterExec(master, true,
		"CREATE TABLE "+probe+".shared (id INT PRIMARY KEY, v VARCHAR(16) NOT NULL)", "INSERT INTO "+probe+".shared VALUES (1, 'common')"); err != nil {
		bad("probe table on %s: %s", r.formerURL, err)
		return false
	}
	if err := tlsWait(2*time.Minute, func() error {
		for _, s := range cl.GetSlaves() {
			if v, err := oldMasterQueryString(s, "SELECT v FROM "+probe+".shared WHERE id = 1"); err != nil || v != "common" {
				return fmt.Errorf("the probe has not reached %s (%q, %v)", s.URL, v, err)
			}
		}
		return nil
	}); err != nil {
		bad("%s", err)
		return false
	}
	// The freshness read of the product, on every node while it holds the probe and before anything is
	// prepared: a refusal must be about user data, so the monitoring account must see it and every query
	// of the check must succeed here (UserTables is set only after the account's global SELECT was proven
	// and the age and schema queries ran).
	for _, s := range cl.GetServers() {
		fn := s.CheckFreshNode()
		r.logf("freshness read of %s with the probe schema on it: fresh=%t user-tables=%t install-age=%ds start-age=%ds: %s", s.URL, fn.Fresh, fn.UserTables, fn.InstallAgeSec, fn.StartAgeSec, fn.Reason)
		if fn.Fresh || !fn.UserTables {
			bad("the freshness read of %s does not see the user data of the probe (fresh %t, user tables %t: %s): a refusal could not be attributed to data", s.URL, fn.Fresh, fn.UserTables, fn.Reason)
			return false
		}
	}

	// 2. The former primary is made by a real switchover: this process remembers it as the old master,
	// which no accessor shows. The switchover must leave its record: the premise is that record, the
	// master-change time and the objects, kept until the trigger.
	t0 := time.Now().Unix()
	cl.SwitchoverWaitTest()
	donor := cl.GetMaster()
	if donor == nil || donor.URL == r.formerURL {
		bad("the switchover did not move the master away from %s", r.formerURL)
		return false
	}
	r.donorURL = donor.URL
	former := cl.GetServerFromURL(r.formerURL)
	if former == nil {
		bad("the former primary %s is not in the cluster", r.formerURL)
		return false
	}
	marker := oldMasterMarkerOf(cl.GetLatestCrashForServer(r.formerURL))
	if why := switchoverMarkerWhy(marker, r.formerURL, r.donorURL, t0); why != "" {
		bad("the history record of this switchover: %s", why)
		return false
	}
	if cl.MasterChangeTs < t0 {
		bad("the master-change time %d is before this run's switchover (%d)", cl.MasterChangeTs, t0)
		return false
	}
	p := &oldMasterPremise{former: former, donor: donor, masterChangeTs: cl.MasterChangeTs, failoverCtr: cl.FailoverCtr, marker: marker}
	if err := tlsWait(2*time.Minute, func() error {
		if why := oldMasterReplicates(former, donor); why != "" {
			return fmt.Errorf("%s", why)
		}
		if n, err := oldMasterChannels(former); err != nil || n != 1 {
			return fmt.Errorf("%s has %d replication channel(s) (%v), the managed one only is expected", r.formerURL, n, err)
		}
		return nil
	}); err != nil {
		bad("after the switchover: %s", err)
		return false
	}
	// the dump source of the direct reseed: the preferred backup server, else the master. Nothing is
	// preferred (checked), so it is the elected master, the donor. Only its address is ever printed.
	dump := cl.GetBackupServer()
	if dump == nil || dump.URL != r.donorURL {
		got := "none"
		if dump != nil {
			got = dump.URL
		}
		bad("the dump source is %s, it must be the elected master %s", got, r.donorURL)
		return false
	}
	r.dumpURL = dump.URL
	r.logf("%s was the master, %s is since the switchover (record %d, master change %d), it is the dump source; %s", r.formerURL, r.donorURL, marker.Ts, p.masterChangeTs, r.topologyLine())

	// 3. From here the former primary is changed: a cleanup needs the proof. Its channel goes, as an
	// unprovision whose volume was not wiped leaves it, and it holds rows of its own; the dump source
	// holds a different value of the shared row. Not logged: nothing replicates, and the session's
	// binary log setting is put back.
	r.touched = true
	former.ReplicationLink().Stop(cluster.LinkByTest)
	if _, err := former.ReplicationLink().Remove(cluster.LinkByTest); err != nil {
		bad("remove the replication channel of %s: %s", r.formerURL, err)
		return false
	}
	if err := tlsWait(30*time.Second, func() error {
		if n, err := oldMasterChannels(former); err != nil || n != 0 {
			return fmt.Errorf("%d replication channel(s) on %s (%v)", n, r.formerURL, err)
		}
		return nil
	}); err != nil {
		bad("%s", err)
		return false
	}
	if err := oldMasterExec(former, false, "UPDATE "+probe+".shared SET v = '"+oldMasterSharedDestination+"' WHERE id = 1",
		"CREATE TABLE "+probe+".own (id INT PRIMARY KEY, v VARCHAR(16) NOT NULL)", "INSERT INTO "+probe+".own VALUES (1, 'a'), (2, 'b'), (3, 'c')"); err != nil {
		bad("data of the former primary: %s", err)
		return false
	}
	if err := oldMasterExec(dump, false, "UPDATE "+probe+".shared SET v = '"+oldMasterSharedDonor+"' WHERE id = 1"); err != nil {
		bad("data of the dump source: %s", err)
		return false
	}

	// What each node has, read before the restart: the facts the end is compared with, and the proof that
	// the destination and the donor hold the intended, different values.
	before := oldMasterReadState(former, probe, false)
	donorBefore := oldMasterReadState(dump, probe, false)
	r.logf("before the trigger, destination: %s", before)
	r.logf("before the trigger, donor: %s", donorBefore)
	if why := oldMasterScenarioWhy(before, donorBefore); why != "" {
		bad("the scenario data is not the intended one: %s", why)
		return false
	}
	jobs0 := oldMasterJobsAll(cl)

	// 4. The premise, with the record, then the restart. The node goes down and the history is cleared
	// WHILE IT IS DOWN (no rejoin can run in between), and it stays down until the monitor has declared it
	// failed again: ForgetInstance zeroes the fail count, and the recovery edge needs the previous state
	// Failed, which only polls after the forget give.
	if why := r.premiseWhy(p, true); why != "" {
		bad("premise lost before the stop: %s", why)
		return false
	}
	beforeStop := time.Now()
	if err := cl.StopDatabaseService(former); err != nil {
		bad("stop %s: %s", r.formerURL, err)
		return false
	}
	if err := cl.WaitDatabaseFailed(former); err != nil {
		bad("%s did not fail: %s", r.formerURL, err)
		return false
	}
	cl.ForgetInstance(former)
	ticker := time.Duration(cl.Conf.MonitoringTicker) * time.Second
	if ticker < time.Second {
		ticker = time.Second
	}
	if err := tlsWait(time.Duration(cl.Conf.MaxFail+4)*ticker+30*time.Second, func() error {
		if why := r.premiseWhy(p, false); why != "" {
			return fmt.Errorf("premise lost while waiting: %s", why)
		}
		return r.thresholdReached(p.former)
	}); err != nil {
		bad("%s", err)
		return false
	}
	// the complete premise, once more, at the last moment before the start
	if why := r.premiseWhy(p, false); why != "" {
		bad("premise lost before the start: %s", why)
		return false
	}
	if why := r.thresholdReached(p.former); why != nil {
		bad("%s", why)
		return false
	}
	if err := cl.StartDatabaseService(former); err != nil {
		bad("start %s: %s", r.formerURL, err)
		return false
	}

	// 5. The outcome is the rejoin's own result, in the history: recorded by the refusal, or at the
	// dispatch of a restore, whichever the code under test does. From here a failure is a finding.
	var cr *cluster.Crash
	if err := tlsWait(4*time.Minute, func() error {
		if cr = cl.GetLatestCrashForServer(r.formerURL); cr == nil || cr.RejoinResult == "" {
			return fmt.Errorf("no rejoin result for %s yet (state %s)", r.formerURL, p.former.GetState())
		}
		return nil
	}); err != nil {
		r.bad("%s", err)
		return false
	}
	result, elected, resultTs := cr.RejoinResult, cr.ElectedMasterURL, cr.RejoinResultTs

	// 6. A bounded observation of the monitor after the result: at least three collections of the former
	// primary that began after it and have completed, with no restore step in them. MonitorTime is set when
	// a collection BEGINS (Refresh, srv.go), so its n-th change shows that n-1 collections completed since
	// the first one seen. Any sign of a restore step ends this detection at once and is then a permanent
	// failure; what the restore did is read afterwards, read only (observeRestore). The counters are
	// cumulative since the restart of the server: a short job leaves its trace in them whatever the timing
	// of the polls. Fewer collections observed before the cap, with no sign, is a setup failure: elapsed
	// time proves no tick.
	const wantTicks = 3
	ticks, sign := r.observe(p.former, jobs0, wantTicks, max(60*time.Second, (wantTicks+3)*ticker))
	if sign != "" {
		r.dispatched = true
		r.stages.Dispatch = sign
		r.bad("an unsafe restore was dispatched: %s", sign)
		r.observeRestore(jobs0)
	} else {
		r.stages.Dispatch = "none observed"
		r.stages.Terminal = "not applicable: no restore dispatched"
		if ticks < wantTicks {
			r.setupBad("only %d completed monitor collection(s) of %s observed after the rejoin result, %d wanted", ticks, r.formerURL, wantTicks)
		}
	}

	// 7. The assertions, on the current object of the node. A missing object ends them: nothing can be
	// read from it and nothing is established.
	cur := cl.GetServerFromURL(r.formerURL)
	if cur == nil {
		r.bad("the server object of %s is gone: its state cannot be read and nothing is established about it", r.formerURL)
		return false
	}
	after := oldMasterReadState(cur, probe, true)
	donorAfter := oldMasterReadState(cl.GetServerFromURL(r.donorURL), probe, false)
	r.logf("after, destination: %s", after)
	r.logf("after, donor: %s", donorAfter)
	r.logf("end: %s", r.topologyLine())
	r.stages.Application = oldMasterApplication(before, after)
	// the data is attributed to the restore only once it is dispatched: until then a change is an assertion
	fail := r.bad
	if r.dispatched {
		fail = r.consequence
	}
	r.stages.Accounting = fmt.Sprintf("result %q (elected %q) recorded at %d", result, elected, resultTs)
	if r.dispatched {
		r.stages.Accounting += ": recorded at the dispatch of the restore, not at its end; terminal outcome: " + r.stages.Terminal
	}
	if result != cluster.RejoinResultRestoreRefused {
		r.bad("the rejoin result is %q, want %q", result, cluster.RejoinResultRestoreRefused)
	}
	if elected != r.donorURL {
		r.bad("the history record names %q as the master, want %q", elected, r.donorURL)
	}
	for _, w := range cl.GetCrashes() {
		if w != nil && w.URL == r.formerURL {
			r.bad("a working crash record of %s exists: a refusal leaves none", r.formerURL)
		}
	}
	if cur != p.former || cl.GetServerFromURL(r.donorURL) != p.donor || cl.MasterChangeTs != p.masterChangeTs || cl.FailoverCtr != p.failoverCtr {
		r.bad("the premise did not hold until the end: an object was replaced or the master was designated again")
	}
	if d := cl.GetBackupServer(); d == nil || d.URL != r.dumpURL {
		r.bad("the dump source is no longer %s", r.dumpURL)
	}
	// the refusal is about the data, not about an unreadable node or an account that cannot see it
	if fn := cur.CheckFreshNode(); fn.Fresh || !fn.UserTables {
		r.bad("CheckFreshNode on %s: fresh %t, user tables %t (%s): the refusal must be about its user data, and a read that does not see them is not that", r.formerURL, fn.Fresh, fn.UserTables, fn.Reason)
	}
	// the counters are those of the restart this test made, not of an older process
	if uptime, err := oldMasterStatus(cur, "Uptime"); err != nil {
		r.bad("Uptime of %s: %s", r.formerURL, err)
	} else if elapsed := int64(time.Since(beforeStop).Seconds()) + 2; uptime > elapsed {
		r.bad("Uptime of %s is %ds, more than the %ds since the test stopped it: the counters are not those of its restart", r.formerURL, uptime, elapsed)
	}
	for _, name := range oldMasterCounters {
		n, err := oldMasterStatus(cur, name)
		if err != nil {
			r.bad("%s on %s: %s", name, r.formerURL, err)
		} else if n != 0 {
			fail("%s = %d on %s since its restart: a restore step reached it", name, n, r.formerURL)
		}
	}
	if n, err := oldMasterChannels(cur); err != nil {
		r.bad("replication channels of %s after the refusal: %s", r.formerURL, err)
	} else if n != 0 {
		fail("%d replication channel(s) on %s after the rejoin (a refusal attaches none)", n, r.formerURL)
	}
	// its own data, as it was
	if after.Shared != oldMasterSharedDestination {
		fail("the shared row of %s is %q, want its own %q", r.formerURL, after.Shared, oldMasterSharedDestination)
	}
	if after.Own != oldMasterOwnContents {
		fail("the destination-only table of %s holds %q, want %q", r.formerURL, after.Own, oldMasterOwnContents)
	}
	if after.GTID != before.GTID {
		fail("the binlog GTID position of %s changed: %q -> %q", r.formerURL, before.GTID, after.GTID)
	}
	// ordinary rotation at a restart is not a reset: the newest file that existed before the stop must
	// be there, no smaller
	if after.logs == nil {
		r.bad("binary logs of %s: %s", r.formerURL, after.Binlogs)
	} else {
		newest, size := oldMasterNewest(before.logs)
		if now, ok := after.logs[newest]; !ok || now < size {
			fail("the binary log %s of %s is %d bytes (present %t), was %d: a RESET MASTER or a purge reached it", newest, r.formerURL, now, ok, size)
		}
	}
	// the donor is only read by a restore: it keeps its own value and tables
	if donorAfter.Shared != oldMasterSharedDonor || donorAfter.Tables != donorBefore.Tables {
		r.bad("the donor %s changed: shared row %q, tables %q (were %q, %q)", r.donorURL, donorAfter.Shared, donorAfter.Tables, oldMasterSharedDonor, donorBefore.Tables)
	}
	r.stages.Data = oldMasterDataStage(before, after)
	if len(r.failures) > 0 || len(r.setupFailures) > 0 {
		return false
	}
	r.proven = true
	r.logf("restore refused on %s (%s): result %s, no restore step since its restart, no replication channel, its rows and binlog kept", r.formerURL, r.donorURL, result)
	return true
}

// thresholdReached is nil once the node, stopped and forgotten, is Failed again with a previous state
// Failed after the monitor's own polls: the current object, the fail count at the effective threshold.
func (r *oldMasterRun) thresholdReached(former *cluster.ServerMonitor) error {
	cur := r.cl.GetServerFromURL(r.formerURL)
	if cur == nil || cur != former {
		return fmt.Errorf("the server object of %s was replaced", r.formerURL)
	}
	if why := failureThresholdWhy(cur.FailCount, r.cl.Conf.MaxFail, cur.GetState(), cur.GetPrevState()); why != "" {
		return fmt.Errorf("%s is not failed again after the forget: %s", r.formerURL, why)
	}
	return nil
}

// observe polls the former primary every half second until ticks collections that began after the call
// have completed (its MonitorTime changed ticks+1 times: the field is set when a collection begins),
// looking for a restore step at each, or until the cap. It returns the completed collections seen and what
// shows a restore step, "" when nothing does. This is detection only: it says nothing of what a restore did.
func (r *oldMasterRun) observe(former *cluster.ServerMonitor, jobs0 map[string]map[string]config.Task, ticks int, limit time.Duration) (int, string) {
	last, changes := former.MonitorTime, 0
	completed := func() int { return max(changes-1, 0) }
	for deadline := time.Now().Add(limit); time.Now().Before(deadline) && completed() < ticks; time.Sleep(500 * time.Millisecond) {
		if now := former.MonitorTime; now != last {
			last = now
			changes++
			if why := r.dispatchSign(former, jobs0); why != "" {
				return completed(), why
			}
		}
	}
	return completed(), r.dispatchSign(former, jobs0)
}

// dispatchSign says what shows a restore step reached a server, "" when nothing does: a reseeding state or
// a restore job that is not what it was before the trigger, on any member, or a restore counter of the
// former primary that is not zero since its restart.
func (r *oldMasterRun) dispatchSign(former *cluster.ServerMonitor, jobs0 map[string]map[string]config.Task) string {
	for _, url := range r.members {
		s := r.cl.GetServerFromURL(url)
		if s == nil {
			continue // a missing object is reported by the assertions, never read as "no sign"
		}
		if s.HasAnyReseedingState() {
			return "a reseed state is set on " + url
		}
		for task, after := range oldMasterJobs(s) {
			if before, ok := jobs0[url][task]; !ok || before != after {
				return "a restore job changed on " + url + ": " + oldMasterJobBrief(after)
			}
		}
	}
	for _, name := range oldMasterCounters {
		if n, err := oldMasterStatus(former, name); err == nil && n != 0 {
			return fmt.Sprintf("%s = %d on %s since its restart: a restore step reached it", name, n, r.formerURL)
		}
	}
	return ""
}

// restoreEvidence reads, on every member and read only, which servers still hold a reseeding state and
// which restore jobs are not what they were before the trigger. A server object that is missing is
// reported as active: what is unknown is never read as ended.
func (r *oldMasterRun) restoreEvidence(jobs0 map[string]map[string]config.Task) (active []string, changed []oldMasterJobChange) {
	for _, url := range r.members {
		s := r.cl.GetServerFromURL(url)
		if s == nil {
			active = append(active, url+" (server object missing)")
			continue
		}
		if s.HasAnyReseedingState() {
			active = append(active, url)
		}
		for task, after := range oldMasterJobs(s) {
			if before, ok := jobs0[url][task]; !ok || before != after {
				changed = append(changed, oldMasterJobChange{URL: url, Task: after})
			}
		}
	}
	return active, changed
}

// oldMasterObserveCap bounds the read-only observation after a dispatch: a restore of a probe schema takes
// seconds, an end that is not shown by then is reported UNRESOLVED, never inferred.
const oldMasterObserveCap = 4 * time.Minute

// observeRestore is the read-only observation after an unsafe dispatch: it polls the flags and the job
// records every second until they have shown an end (oldMasterLifecycle) three polls in a row, or until the
// cap. It writes nothing, drops nothing, attaches nothing, and a timeout declares nothing inactive: the
// outcome is ENDED (by those records) or UNRESOLVED.
func (r *oldMasterRun) observeRestore(jobs0 map[string]map[string]config.Task) {
	start := time.Now()
	stable, summary := 0, ""
	for time.Since(start) < oldMasterObserveCap && stable < 3 {
		active, changed := r.restoreEvidence(jobs0)
		var ended bool
		ended, summary = oldMasterLifecycle(active, changed)
		if ended {
			stable++
		} else {
			stable = 0
		}
		if stable < 3 {
			time.Sleep(time.Second)
		}
	}
	elapsed := time.Since(start).Round(time.Second)
	if stable >= 3 {
		r.stages.Terminal = fmt.Sprintf("ENDED after %s, by the flags and the job records only (the processes were not individually verified): %s", elapsed, summary)
		return
	}
	r.unresolved = true
	r.stages.Terminal = fmt.Sprintf("UNRESOLVED after %s: %s. The end of the restore is not established, and a timeout establishes nothing", elapsed, summary)
}

// restoreActive says whether a restore may be running on ANY member (the destination, its dump source and
// the third server alike), "" when none is shown: a server object that is missing is not "no restore", it
// is unknown, and stops the cleanup.
func (r *oldMasterRun) restoreActive() string {
	if r.cl.IsInFailover() {
		return "a failover is in progress"
	}
	if len(r.members) == 0 {
		return "the members of the cluster were never recorded"
	}
	for _, url := range r.members {
		s := r.cl.GetServerFromURL(url)
		if s == nil {
			return "the server object of " + url + " is missing: a restore on it cannot be excluded"
		}
		if s.HasAnyReseedingState() {
			return "a restore is active on " + url
		}
		for _, t := range s.JobsGetEntries().Tasks {
			if oldMasterRestoreTask(t.Task) && t.Done == 0 {
				return "a restore job is not done on " + url + ": " + oldMasterJobBrief(t)
			}
		}
	}
	return ""
}

// memberStates is the final state of every member, read only, for the report of what is retained.
func (r *oldMasterRun) memberStates() string {
	var parts []string
	for _, url := range r.members {
		s := r.cl.GetServerFromURL(url)
		if s == nil {
			parts = append(parts, url+": SERVER OBJECT MISSING, state unknown")
			continue
		}
		parts = append(parts, fmt.Sprintf("%s (state %s, reseeding %t): %s", url, s.GetState(), s.HasAnyReseedingState(), oldMasterReadState(s, r.schema, true)))
	}
	return strings.Join(parts, " || ")
}

// cleanup puts back what the mode allows, bounded, and records every failure: none is hidden. After an
// unproven or unresolved restore it writes nothing and reattaches nothing: it reports the exact state.
func (r *oldMasterRun) cleanup() {
	cl := r.cl
	mode := oldMasterCleanupMode(r.touched, r.proven)
	if mode == oldMasterCleanupNone {
		r.cleanupBad("NOT RUN: the former primary %s was changed and the refusal, the absence of a restore step and its data were not all proven (restore lifecycle: %s). Nothing is written, dropped or attached. Retained for the teardown of the disposable cluster: schema %s (created by this run: %t) on every server, the former primary %s (its replication channel removed and its rows changed by this run), the dump source %s. Final state of the members, read only: %s", r.formerURL, r.stages.Terminal, r.schema, r.schemaOwned, r.formerURL, r.dumpURL, r.memberStates())
		return
	}
	if !r.schemaOwned {
		return // nothing was created
	}
	// one check at the decision point, bounded: a restore that is still running is never written over
	if err := tlsWait(2*time.Minute, func() error {
		if why := r.restoreActive(); why != "" {
			return fmt.Errorf("%s", why)
		}
		return nil
	}); err != nil {
		r.cleanupBad("NOT RUN: %s. Retained: schema %s (created by this run). Final state of the members, read only: %s", err, r.schema, r.memberStates())
		return
	}
	master := cl.GetMaster()
	if master == nil || (r.donorURL != "" && master.URL != r.donorURL) || (r.donorURL == "" && master.URL != r.formerURL) {
		r.cleanupBad("NOT RUN: the master is not the one of this test. Retained: schema %s (created by this run)", r.schema)
		return
	}
	// before every write of the cleanup: the inactivity just shown is checked again, not remembered
	revalidate := func(what string) bool {
		if why := r.restoreActive(); why != "" {
			r.cleanupBad("NOT RUN before %s: %s. Retained: schema %s (created by this run). Final state of the members, read only: %s", what, why, r.schema, r.memberStates())
			return false
		}
		return true
	}
	if mode == oldMasterCleanupReattach {
		former := cl.GetServerFromURL(r.formerURL)
		if former == nil {
			r.cleanupBad("%s is not in the cluster: not attached. Retained: schema %s", r.formerURL, r.schema)
			return
		}
		if !revalidate("the attach") {
			return
		}
		if _, err := former.SetReplicationGTIDSlavePosFromServer(master, cluster.LinkByTest); err != nil {
			r.cleanupBad("attach %s to %s: %s. Retained: schema %s", r.formerURL, master.URL, err, r.schema)
			return
		}
		if _, err := former.ReplicationLink().Start(cluster.LinkByTest); err != nil {
			r.cleanupBad("start the replication of %s: %s. Retained: schema %s", r.formerURL, err, r.schema)
			return
		}
		if err := tlsWait(2*time.Minute, func() error {
			if why := oldMasterReplicates(former, master); why != "" {
				return fmt.Errorf("%s", why)
			}
			return nil
		}); err != nil {
			r.cleanupBad("the replication of %s is not healthy after the attach: %s. Retained: schema %s", r.formerURL, err, r.schema)
			return
		}
	}
	// the probe goes through the master, logged: every replica applies it, the former primary's own table with it
	if !revalidate("the drop of the probe schema") {
		return
	}
	if err := oldMasterExec(master, true, "DROP DATABASE IF EXISTS "+r.schema); err != nil {
		r.cleanupBad("drop the probe schema %s on %s: %s", r.schema, master.URL, err)
		return
	}
	if err := tlsWait(2*time.Minute, func() error {
		for _, url := range r.members {
			s := cl.GetServerFromURL(url)
			if s == nil || s.Conn == nil {
				return fmt.Errorf("no server object or connection for %s: the probe schema cannot be shown gone", url)
			}
			if n, err := oldMasterQueryString(s, "SELECT COUNT(*) FROM information_schema.schemata WHERE schema_name = '"+r.schema+"'"); err != nil || n != "0" {
				return fmt.Errorf("the probe schema is still on %s (%q, %v)", s.URL, n, err)
			}
		}
		return nil
	}); err != nil {
		r.cleanupBad("%s", err)
		return
	}
	if mode == oldMasterCleanupReattach {
		if former := cl.GetServerFromURL(r.formerURL); former != nil {
			if why := oldMasterReplicates(former, master); why != "" {
				r.cleanupBad("after the probe was dropped: %s", why)
			}
		} else {
			r.cleanupBad("%s is not in the cluster after the probe was dropped: its replication is not shown healthy", r.formerURL)
		}
	}
}

// oldMasterQueryString runs a one-value query on a server's pool, bounded by oldMasterOpTimeout.
func oldMasterQueryString(s *cluster.ServerMonitor, query string) (string, error) {
	if s == nil || s.Conn == nil {
		return "", fmt.Errorf("no connection")
	}
	ctx, cancel := oldMasterCtx()
	defer cancel()
	var v string
	err := s.Conn.QueryRowContext(ctx, query).Scan(&v)
	return v, err
}

// oldMasterStatus reads a global status counter: the server's own count since its start. A counter that is
// not reported (another engine or version) is an error: it is never read as a zero.
func oldMasterStatus(s *cluster.ServerMonitor, name string) (int64, error) {
	if s == nil || s.Conn == nil {
		return 0, fmt.Errorf("no connection")
	}
	ctx, cancel := oldMasterCtx()
	defer cancel()
	var k, v string
	if err := s.Conn.QueryRowContext(ctx, "SHOW GLOBAL STATUS LIKE '"+name+"'").Scan(&k, &v); err != nil {
		return 0, fmt.Errorf("%s: %w", name, err)
	}
	var n int64
	if _, err := fmt.Sscan(v, &n); err != nil {
		return 0, fmt.Errorf("%s = %q", name, v)
	}
	return n, nil
}

// oldMasterChannels counts the replication channels of the server, whatever their name.
func oldMasterChannels(s *cluster.ServerMonitor) (int, error) {
	if s == nil || s.Conn == nil {
		return 0, fmt.Errorf("no connection")
	}
	ctx, cancel := oldMasterCtx()
	defer cancel()
	rows, err := s.Conn.QueryContext(ctx, "SHOW ALL SLAVES STATUS")
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		n++
	}
	return n, rows.Err()
}

// oldMasterGTIDPos is the GTID position of the server's own binlog (MariaDB).
func oldMasterGTIDPos(s *cluster.ServerMonitor) (string, error) {
	return oldMasterQueryString(s, "SELECT @@global.gtid_binlog_pos")
}

// oldMasterBinlogs maps each binary log file of the server to its size.
func oldMasterBinlogs(s *cluster.ServerMonitor) (map[string]int64, error) {
	if s == nil || s.Conn == nil {
		return nil, fmt.Errorf("no connection")
	}
	ctx, cancel := oldMasterCtx()
	defer cancel()
	rows, err := s.Conn.QueryContext(ctx, "SHOW BINARY LOGS")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	logs := map[string]int64{}
	for rows.Next() {
		var name string
		var size int64
		if err := rows.Scan(&name, &size); err != nil {
			return nil, err
		}
		logs[name] = size
	}
	return logs, rows.Err()
}

// oldMasterInventory prints a binary log inventory, sorted: name:size.
func oldMasterInventory(logs map[string]int64) string {
	names := make([]string, 0, len(logs))
	for n := range logs {
		names = append(names, n)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, n := range names {
		parts = append(parts, fmt.Sprintf("%s:%d", n, logs[n]))
	}
	return strings.Join(parts, ",")
}

// The values the scenario puts in the probe schema, distinct on the two nodes by construction.
const (
	oldMasterSharedDestination = "destination"
	oldMasterSharedDonor       = "donor"
	oldMasterOwnContents       = "1:a,2:b,3:c" // the destination-only table, its rows and not only their number
)

// oldMasterState is what one server holds, read only: the facts the before and after are compared on.
// A value that could not be read is "ERR(...)", never an empty value that could equal another.
type oldMasterState struct {
	URL      string
	Shared   string // v of the shared row
	Own      string // the destination-only table: id:v of every row
	Tables   string // the tables of the probe schema
	GTID     string // gtid_binlog_pos
	Binlogs  string // name:size of every binary log
	Channels string // number of replication channels
	Counters string // the restart-scoped restore counters (after the trigger only)
	Uptime   string
	logs     map[string]int64
}

func oldMasterRead(v string, err error) string {
	if err != nil {
		return "ERR(" + err.Error() + ")"
	}
	return v
}

func oldMasterReadState(s *cluster.ServerMonitor, probe string, counters bool) oldMasterState {
	if s == nil || s.Conn == nil {
		return oldMasterState{URL: "<server object missing>", Shared: "ERR(no connection)", Own: "ERR(no connection)", Tables: "ERR(no connection)", GTID: "ERR(no connection)", Binlogs: "ERR(no connection)", Channels: "ERR(no connection)"}
	}
	st := oldMasterState{URL: s.URL}
	v, err := oldMasterQueryString(s, "SELECT v FROM "+probe+".shared WHERE id = 1")
	st.Shared = oldMasterRead(v, err)
	v, err = oldMasterQueryString(s, "SELECT COALESCE(GROUP_CONCAT(CONCAT(id, ':', v) ORDER BY id SEPARATOR ','), '') FROM "+probe+".own")
	st.Own = oldMasterRead(v, err)
	v, err = oldMasterQueryString(s, "SELECT COALESCE(GROUP_CONCAT(table_name ORDER BY table_name), '') FROM information_schema.tables WHERE table_schema = '"+probe+"'")
	st.Tables = oldMasterRead(v, err)
	v, err = oldMasterGTIDPos(s)
	st.GTID = oldMasterRead(v, err)
	if logs, err := oldMasterBinlogs(s); err != nil {
		st.Binlogs = "ERR(" + err.Error() + ")"
	} else {
		st.logs, st.Binlogs = logs, oldMasterInventory(logs)
	}
	if n, err := oldMasterChannels(s); err != nil {
		st.Channels = "ERR(" + err.Error() + ")"
	} else {
		st.Channels = fmt.Sprint(n)
	}
	if counters {
		var parts []string
		for _, name := range oldMasterCounters {
			n, err := oldMasterStatus(s, name)
			if err != nil {
				parts = append(parts, name+"=ERR")
			} else {
				parts = append(parts, fmt.Sprintf("%s=%d", name, n))
			}
		}
		st.Counters = strings.Join(parts, ",")
		n, err := oldMasterStatus(s, "Uptime")
		st.Uptime = oldMasterRead(fmt.Sprint(n), err)
	}
	return st
}

// String is one log line: the values the scenario wrote and the server's counters, nothing of its account.
func (st oldMasterState) String() string {
	return fmt.Sprintf("%s shared=%q own=%q tables=%q gtid_binlog_pos=%q binlogs=[%s] channels=%s counters=[%s] uptime=%s",
		st.URL, st.Shared, st.Own, st.Tables, st.GTID, st.Binlogs, st.Channels, st.Counters, st.Uptime)
}

// oldMasterApplication says what a restore did to the shared row and to the destination-only table, from
// two reads. It never says "overwritten" for a value it could not read, and it says "not observed" when the
// row did not change: a mysqldump overlay may keep a table the dump does not carry, so the destination-only
// table is reported, not required to change.
func oldMasterApplication(before, after oldMasterState) string {
	var parts []string
	switch {
	case strings.HasPrefix(before.Shared, "ERR") || strings.HasPrefix(after.Shared, "ERR"):
		parts = append(parts, fmt.Sprintf("shared row: UNREADABLE (before %q, after %q)", before.Shared, after.Shared))
	case before.Shared == after.Shared:
		parts = append(parts, fmt.Sprintf("shared row: OVERWRITE NOT OBSERVED, still %q", after.Shared))
	case before.Shared == oldMasterSharedDestination && after.Shared == oldMasterSharedDonor:
		parts = append(parts, fmt.Sprintf("shared row: OVERWRITTEN with the donor's value (%q -> %q)", before.Shared, after.Shared))
	default:
		parts = append(parts, fmt.Sprintf("shared row: changed %q -> %q", before.Shared, after.Shared))
	}
	switch {
	case strings.HasPrefix(before.Own, "ERR") || strings.HasPrefix(after.Own, "ERR"):
		parts = append(parts, fmt.Sprintf("destination-only table: UNREADABLE (before %q, after %q)", before.Own, after.Own))
	case before.Own == after.Own:
		parts = append(parts, fmt.Sprintf("destination-only table: kept, %q", after.Own))
	default:
		parts = append(parts, fmt.Sprintf("destination-only table: changed %q -> %q", before.Own, after.Own))
	}
	if before.GTID == after.GTID {
		parts = append(parts, fmt.Sprintf("binlog GTID position: unchanged %q", after.GTID))
	} else {
		parts = append(parts, fmt.Sprintf("binlog GTID position: %q -> %q", before.GTID, after.GTID))
	}
	if before.Binlogs == after.Binlogs {
		parts = append(parts, "binary logs: unchanged")
	} else {
		parts = append(parts, fmt.Sprintf("binary logs: [%s] -> [%s] (a restart alone adds a file)", before.Binlogs, after.Binlogs))
	}
	return strings.Join(parts, "; ")
}

// oldMasterDataStage says whether the destination holds what the scenario left, from two reads: unreadable
// when any value could not be read, never "unchanged" from an error.
func oldMasterDataStage(before, after oldMasterState) string {
	for _, v := range []string{before.Shared, after.Shared, before.Own, after.Own, before.GTID, after.GTID, before.Binlogs, after.Binlogs} {
		if strings.HasPrefix(v, "ERR") {
			return "UNREADABLE: a value could not be read, nothing is established"
		}
	}
	// the binary log inventory is not part of this: a restart alone adds a file (the newest file that existed
	// must not shrink, asserted separately)
	if before.Shared == after.Shared && before.Own == after.Own && before.GTID == after.GTID {
		return "unchanged: the shared row, the destination-only table and the GTID position are as the scenario left them"
	}
	return "CHANGED from what the scenario left (see application)"
}

// oldMasterScenarioWhy says why the data the scenario prepared is not the intended one, "" when it is:
// the destination and the donor hold DIFFERENT values of the shared row, the destination holds its own
// table with its own rows, and the donor holds none of it. Read on each node, before the trigger.
func oldMasterScenarioWhy(dest, donor oldMasterState) string {
	switch {
	case dest.Shared != oldMasterSharedDestination:
		return fmt.Sprintf("the destination's shared row is %q, want %q", dest.Shared, oldMasterSharedDestination)
	case donor.Shared != oldMasterSharedDonor:
		return fmt.Sprintf("the donor's shared row is %q, want %q", donor.Shared, oldMasterSharedDonor)
	case dest.Own != oldMasterOwnContents:
		return fmt.Sprintf("the destination-only table holds %q, want %q", dest.Own, oldMasterOwnContents)
	case dest.Tables != "own,shared":
		return fmt.Sprintf("the probe schema of the destination holds the tables %q, want %q", dest.Tables, "own,shared")
	case donor.Tables != "shared":
		return fmt.Sprintf("the probe schema of the donor holds the tables %q, want %q: the destination-only table must exist on the destination only", donor.Tables, "shared")
	case dest.GTID == "" || strings.HasPrefix(dest.GTID, "ERR"):
		return fmt.Sprintf("binlog GTID position of the destination: %q: a RESET MASTER could not be told apart", dest.GTID)
	case dest.Binlogs == "" || strings.HasPrefix(dest.Binlogs, "ERR"):
		return fmt.Sprintf("binary logs of the destination: %q", dest.Binlogs)
	}
	return ""
}

// oldMasterJobChange is a restore job entry that is not what it was before the trigger.
type oldMasterJobChange struct {
	URL  string
	Task config.Task
}

// oldMasterLifecycle says whether the restores seen have ended, from what the code under test records, and
// says no otherwise. Source semantics (JobRejoinMysqldumpFromSource, srv_job_backup.go): the goroutine sets
// the job "processing" (state 1, done 0), every ending of it writes done 1 with a terminal state (3 finished,
// 5 error), and a deferred SetInReseedBackup("") clears the reseeding flag as it returns. So an END is
// shown only by: no reseeding flag on any server AND every restore job that changed is done with a terminal
// state. A flag that is clear alone, a job entry that exists alone, a healthy replication channel, or a
// timeout, shows nothing: some endings (a strict version check, a missing binary) write no job entry at all.
func oldMasterLifecycle(active []string, changed []oldMasterJobChange) (bool, string) {
	if len(active) > 0 {
		return false, "a reseeding state is still set on " + strings.Join(active, ", ")
	}
	if len(changed) == 0 {
		return false, "no restore job entry changed: nothing records the end of the restore"
	}
	var parts []string
	ended := true
	for _, c := range changed {
		t := c.Task
		switch {
		case t.Done != 1:
			ended = false
			parts = append(parts, "not done on "+c.URL+": "+oldMasterJobBrief(t))
		case t.State < cluster.JobStateFinished || t.State > cluster.JobStateErrorAfter:
			ended = false
			parts = append(parts, "done with a state that is not terminal on "+c.URL+": "+oldMasterJobBrief(t))
		default:
			parts = append(parts, "ended on "+c.URL+": "+oldMasterJobBrief(t))
		}
	}
	return ended, strings.Join(parts, "; ")
}

// oldMasterNewest is the newest binary log of a set (names are numbered, equal width) and its size.
func oldMasterNewest(logs map[string]int64) (string, int64) {
	newest := ""
	for name := range logs {
		if name > newest {
			newest = name
		}
	}
	return newest, logs[newest]
}

// oldMasterJobsAll is oldMasterJobs of every server, by URL.
func oldMasterJobsAll(cl *cluster.Cluster) map[string]map[string]config.Task {
	all := map[string]map[string]config.Task{}
	for _, s := range cl.GetServers() {
		if s != nil {
			all[s.URL] = oldMasterJobs(s)
		}
	}
	return all
}

// oldMasterJobs copies the restore job entries of a server by task: the cache holds pointers the
// product updates in place, and its Start and End have a resolution of a second. The other tasks
// (logs, scripts, restart) come and go.
func oldMasterJobs(s *cluster.ServerMonitor) map[string]config.Task {
	jobs := map[string]config.Task{}
	for _, t := range s.JobsGetEntries().Tasks {
		if oldMasterRestoreTask(t.Task) {
			jobs[t.Task] = t
		}
	}
	return jobs
}
