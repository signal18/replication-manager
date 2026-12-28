// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package regtest

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
)

// TestReseedExplicitBackupIDCleanupReport (#2398, follow-up of PR #2704): what the explicit-backup-ID regtest says at its end
// about the schema it created, when the DROP of that schema fails and the replica is behind.
//
// The end of testReseedExplicitBackupID drops the schema reseedtest it created and reports what remains (eidFixtureLeftover).
// For a DROP that returned an error on a replica that was not caught up, the report said both that the schema "was not
// dropped on the primary" and that it "was dropped on the primary and may remain on the replica": a statement about the primary
// that no evidence supported. This test runs the same drop-and-observe step the run's end uses (eidRun.dropFixture) and the same
// report (eidFixtureLeftover) on a schema of its own, in four cases, and checks what is said against what the two members really
// show. It starts no restore, takes no backup, attaches no archive and purges nothing.
//
// SIMULATED, and said so in every line that depends on it (the string "SIMULATED" is in the evidence and in the reported text):
//   - case A, the DROP that fails: the DROP statement is NOT sent; the step is given an error as if it had been refused. A real
//     failure of a DROP of the test's own schema would need a destructive or unsafe condition on the primary;
//   - cases A and B, the replica that is behind: the step is told the replica is not caught up. The replica really is caught up
//     (the test requires it at its start and reads it); what is simulated is the report of the lag, not a stopped replication;
//   - case D, the primary that cannot be read after the DROP: the count of schemas on the primary is given an error. The DROP
//     really ran.
//
// What is real and asserted: the schema, its table and rows (created on the primary and replicated), the DROP of cases B, C and
// D, the counts of the schemas named reseedtest on both members read through the product's own connections, and the text
// eidFixtureLeftover returns. What the assertions establish: that the report never says the schema was dropped on the primary
// when the DROP failed or the primary could not be read, that a confirmed primary-side drop on a replica that is behind is still
// reported as one, that a replica confirmed without the schema is reported so, and that a run with nothing wrong reports nothing.
// What they do not establish: anything about a DROP that fails for a natural reason, or about a replica that is really stopped.
//
// Named-only (not in ALL). A dedicated disposable MariaDB master-slave cluster declared in REPMAN_REGTEST_DISPOSABLE_CLUSTERS; any
// other is a SKIP before anything is changed. It refuses (SETUP_INVALID, stage PREFLIGHT, nothing changed) when the schema
// reseedtest exists on either member, when the replica is not healthy and caught up, when a backup or a reseed runs. It creates and
// drops the schema reseedtest only, and drops it only when it created it.
//
// Run by name: /api/clusters/<cluster>/tests/actions/run/testReseedExplicitBackupIDCleanupReport
func (regtest *RegTest) TestReseedExplicitBackupIDCleanupReport(cl *cluster.Cluster, conf string, test *cluster.Test) bool {
	if why := eidCleanupSkip(cl); why != "" {
		test.SkipReason = why
		return false
	}
	e := eidNewEdgeRun(cl)
	if e == nil {
		test.SkipReason = "needs a primary and a replica"
		return false
	}
	e.name = "explicit backup id cleanup report"
	r := &eidRun{edgeRun: e, started: time.Now(), evidence: map[string]any{}, outcomes: map[string]string{}}
	defer r.reportCleanupRun()
	return r.cleanupRun()
}

// eidCleanupSkip is why the test does not apply, "" when it does: the cluster of the explicit-ID test, without the backup settings
// that test needs.
func eidCleanupSkip(cl *cluster.Cluster) string {
	master := cl.GetMaster()
	switch {
	case !disposableClusterListed(os.Getenv(taggedRejoinDisposableEnv), cl.Name):
		return "the cluster is not declared disposable (" + taggedRejoinDisposableEnv + " in the environment of the replication-manager server process)"
	case master == nil:
		return "no primary"
	case !master.IsMariaDB():
		return "MariaDB only"
	case cl.GetTopologyTarget() != config.TopoMasterSlave || cl.GetTopology() != config.TopoMasterSlave:
		return fmt.Sprintf("master-slave needed: topology-target %s, discovered %s", cl.GetTopologyTarget(), cl.GetTopology())
	case len(cl.Servers) != 2 || len(cl.GetSlaves()) != 1:
		return fmt.Sprintf("exactly a primary and one replica needed (%d servers, %d replicas)", len(cl.Servers), len(cl.GetSlaves()))
	case cl.IsInFailover():
		return "a failover is in progress"
	case len(cl.GetCrashes()) != 0:
		return fmt.Sprintf("%d crash record(s) pending", len(cl.GetCrashes()))
	}
	return ""
}

const (
	eidSimDropErr = "SIMULATED (regtest seam): the DROP statement was not sent to the primary, the step was given this error"
	eidSimLag     = "SIMULATED (regtest seam): the replica is reported as not caught up; the test read it caught up"
	eidSimReadErr = "SIMULATED (regtest seam): the count of schemas on the primary was given this error"
)

// seedCleanupFixture creates the schema, its table and its rows on the primary and waits until the replica shows the schema.
func (r *eidRun) seedCleanupFixture(label string) bool {
	if err := r.seedTable(); err != nil {
		return r.check(label+": the fixture is created", false, err.Error())
	}
	if !eidWait(2*time.Minute, func() bool {
		n, err := eidCount(r.r, "SELECT COUNT(*) FROM information_schema.schemata WHERE schema_name='reseedtest'")
		return err == nil && n == 1
	}) {
		return r.check(label+": the fixture reached the replica", false, "the schema is not on the replica 2 minutes after it was created on the primary")
	}
	return true
}

func (r *eidRun) cleanupRun() (ok bool) {
	r.stage = "PREFLIGHT"
	e := r.edgeRun
	cl := r.cl
	switch {
	case cl.IsInBackup():
		return r.invalid("a backup of the cluster is running")
	}
	if busy, task := e.r.GetReseedingState(); busy {
		return r.invalid("%s is reseeding (%s)", e.r.URL, task)
	}
	for _, s := range []*cluster.ServerMonitor{e.m, e.r} {
		n, err := eidCount(s, "SELECT COUNT(*) FROM information_schema.schemata WHERE schema_name='reseedtest'")
		if err != nil || n != 0 {
			return r.invalid("the schema reseedtest could not be read or exists on %s (%d, %v): the test only creates its own", s.URL, n, err)
		}
	}
	if c, err := r.channel(e.r); err != nil || !c.healthy() {
		return r.invalid("the replica's channel is not healthy: %+v %v", c, err)
	}
	if lag := e.waitCaughtUp(); lag != "" {
		return r.invalid("the replica is not caught up: %s", lag)
	}
	r.stage = "EXECUTED" // from the first statement that writes
	// whatever happens, the schema this test created is not left behind: dropped for real, and only if it exists and the test owns it.
	// Once a case's DROP is accepted, it cannot claim a schema created after that DROP. The reads still decide whether cleanup is confirmed.
	created := false
	released := func() { created, r.schema = true, false }
	defer r.concludeAfter(&ok, func() {
		if !r.schema && !created {
			return
		}
		if n, err := eidCount(e.m, "SELECT COUNT(*) FROM information_schema.schemata WHERE schema_name='reseedtest'"); r.schema && err == nil && n > 0 {
			if err := eidExec(e.m, "DROP DATABASE IF EXISTS reseedtest"); err != nil {
				r.cleanup = append(r.cleanup, "the schema reseedtest, created by this test, could not be dropped on the primary: "+err.Error())
			}
		}
		for _, s := range []*cluster.ServerMonitor{e.m, e.r} {
			if !eidWait(2*time.Minute, func() bool {
				n, err := eidCount(s, "SELECT COUNT(*) FROM information_schema.schemata WHERE schema_name='reseedtest'")
				return err == nil && n == 0
			}) {
				r.cleanup = append(r.cleanup, fmt.Sprintf("the schema reseedtest is still on %s (or could not be read) 2 minutes after the end of the test", s.URL))
			}
		}
		if c, ok := r.waitHealthy(3 * time.Minute); !ok {
			r.topology = append(r.topology, fmt.Sprintf("the replica's channel is not healthy at the end: %+v", c))
		}
	})

	why := "the test created the schema and no restore is involved"
	said := func(lists ...[]string) string { return strings.Join(append([]string{}, flatten(lists)...), " | ") }

	// A. the DROP fails and the replica is reported behind (both simulated); the real members still show the schema
	r.outcomes["A"] = "NOT_RUN"
	if !r.seedCleanupFixture("A") {
		r.outcomes["A"] = "SETUP_FAILED"
		return r.cleanupConcluded()
	}
	ops := eidRealFixtureOps
	ops.drop = func(*cluster.ServerMonitor) error { return errors.New(eidSimDropErr) }
	end := r.dropFixture(true, why, eidSimLag, ops)
	cleanup, topology := eidFixtureLeftover(end, e.m.URL, e.r.URL)
	r.note("case_A_failed_drop_replica_behind", map[string]any{"simulated": []string{eidSimDropErr, eidSimLag}, "end": end, "cleanup": cleanup, "topology": topology})
	r.check("A1 the failed DROP is reported as the error it returned", end.DropErr == eidSimDropErr, fmt.Sprintf("DropErr=%q", end.DropErr))
	r.check("A2 the members really still hold the schema (read, not simulated)", end.PrimaryLeft == 1 && end.ReplicaLeft == 1, fmt.Sprintf("primary %d, replica %d", end.PrimaryLeft, end.ReplicaLeft))
	r.check("A3 the cleanup says the schema was not dropped on the primary, with the error", len(cleanup) == 1 && strings.Contains(cleanup[0], "was not dropped on the primary "+e.m.URL) && strings.Contains(cleanup[0], eidSimDropErr), strings.Join(cleanup, " | "))
	r.check("A4 the replica is said not to be shown absent, and the primary-side drop not confirmed", len(topology) == 1 && strings.Contains(topology[0], "the drop on the primary is not confirmed"), strings.Join(topology, " | "))
	r.check("A5 nothing says the schema was dropped on the primary", !strings.Contains(said(cleanup, topology), "was dropped on the primary"), said(cleanup, topology))
	r.outcomes["A"] = outcomeOf(r.failures, "A")

	// B. control: the DROP is real and confirmed on the primary, the replica is reported behind (simulated); the truth about the replica is read
	r.outcomes["B"] = "NOT_RUN"
	end = r.dropFixture(true, why, eidSimLag, eidRealFixtureOps)
	if end.DropErr == "" {
		released()
	}
	cleanup, topology = eidFixtureLeftover(end, e.m.URL, e.r.URL)
	r.note("case_B_confirmed_drop_replica_behind", map[string]any{"simulated": []string{eidSimLag}, "end": end, "cleanup": cleanup, "topology": topology})
	r.check("B1 the DROP was accepted and the schema is gone from the primary (read)", end.DropErr == "" && end.PrimaryLeft == 0, fmt.Sprintf("DropErr=%q primary %d", end.DropErr, end.PrimaryLeft))
	r.check("B2 nothing is left to clean up", len(cleanup) == 0, strings.Join(cleanup, " | "))
	wantB := "may remain on the replica until its SQL thread applies the drop"
	if end.ReplicaLeft == 0 {
		wantB = "is gone from it"
	}
	r.check("B3 the replica behind is told as seen at that moment ("+wantB+")", len(topology) == 1 && strings.Contains(topology[0], wantB) && !strings.Contains(topology[0], "not confirmed"), strings.Join(topology, " | "))
	r.check("B4 the replica really ends without the schema (read, 2 minutes)", eidWait(2*time.Minute, func() bool {
		n, err := eidCount(e.r, "SELECT COUNT(*) FROM information_schema.schemata WHERE schema_name='reseedtest'")
		return err == nil && n == 0
	}), "the replica still shows the schema")
	r.outcomes["B"] = outcomeOf(r.failures, "B")

	// C. control: nothing simulated; a run with nothing wrong reports nothing
	r.outcomes["C"] = "NOT_RUN"
	if r.seedCleanupFixture("C") {
		end = r.dropFixture(true, why, "", eidRealFixtureOps)
		if end.DropErr == "" {
			released()
		}
		cleanup, topology = eidFixtureLeftover(end, e.m.URL, e.r.URL)
		r.note("case_C_nothing_simulated", map[string]any{"simulated": []string{}, "end": end, "cleanup": cleanup, "topology": topology})
		r.check("C1 the schema is gone from both members (read)", end.DropErr == "" && end.PrimaryLeft == 0 && end.ReplicaLeft == 0, fmt.Sprintf("%+v", end))
		r.check("C2 nothing is reported", len(cleanup) == 0 && len(topology) == 0, said(cleanup, topology))
	}
	r.outcomes["C"] = outcomeOf(r.failures, "C")

	// D. the DROP is real and accepted, the primary cannot be read afterwards (simulated), the replica is reported behind (simulated)
	r.outcomes["D"] = "NOT_RUN"
	if r.seedCleanupFixture("D") {
		ops = eidRealFixtureOps
		ops.count = func(s *cluster.ServerMonitor) (int64, error) {
			if s == e.m {
				return 0, errors.New(eidSimReadErr)
			}
			return eidRealFixtureOps.count(s)
		}
		end = r.dropFixture(true, why, eidSimLag, ops)
		if end.DropErr == "" {
			released()
		}
		cleanup, topology = eidFixtureLeftover(end, e.m.URL, e.r.URL)
		r.note("case_D_accepted_primary_unread_replica_behind", map[string]any{"simulated": []string{eidSimReadErr, eidSimLag}, "end": end, "cleanup": cleanup, "topology": topology})
		r.check("D1 the DROP was accepted and the primary count is unknown", end.DropErr == "" && end.PrimaryLeft == -1, fmt.Sprintf("DropErr=%q primary %d", end.DropErr, end.PrimaryLeft))
		r.check("D2 the cleanup says the primary could not be read to show the schema gone", len(cleanup) == 1 && strings.Contains(cleanup[0], "could not be read to show that the schema reseedtest is gone"), strings.Join(cleanup, " | "))
		r.check("D3 the primary-side drop is said not confirmed, and not claimed", len(topology) == 1 && strings.Contains(topology[0], "the drop on the primary is not confirmed") && !strings.Contains(said(cleanup, topology), "was dropped on the primary"), said(cleanup, topology))
		n, err := eidCount(e.m, "SELECT COUNT(*) FROM information_schema.schemata WHERE schema_name='reseedtest'")
		r.check("D4 the schema really is gone from the primary (read afterwards: the report held back a claim that was true)", err == nil && n == 0, fmt.Sprintf("%d %v", n, err))
	}
	r.outcomes["D"] = outcomeOf(r.failures, "D")
	return r.cleanupConcluded()
}

func flatten(lists [][]string) []string {
	var out []string
	for _, l := range lists {
		out = append(out, l...)
	}
	return out
}

// outcomeOf is PASS when no failure of the case (a check named with the case letter) was recorded.
func outcomeOf(failures []string, c string) string {
	for _, f := range failures {
		if strings.HasPrefix(f, c) {
			return "ASSERTION_FAILED"
		}
	}
	return "PASS"
}

func (r *eidRun) cleanupConcluded() bool { return r.class() == "PASS" }

// concludeAfter runs the deferred end of a run and then takes what that end recorded into the native result: a cleanup or
// topology failure found there makes a result that was true false.
func (r *eidRun) concludeAfter(ok *bool, end func()) {
	end()
	*ok = *ok && r.cleanupConcluded()
}

// reportCleanupRun is the RESULT and OUTCOMES lines of the run, in the format of the explicit-ID test: the class, the stage, and the
// terminal restore outcome (no restore is dispatched by this test).
func (r *eidRun) reportCleanupRun() {
	for _, c := range []string{"A", "B", "C", "D"} {
		if _, ok := r.outcomes[c]; !ok {
			r.outcomes[c] = "NOT_RUN"
		}
	}
	out, _ := json.Marshal(map[string]any{
		"class": r.class(), "stage": r.stage, "ambiguous": r.ambiguous, "setup": r.setup, "assertions": r.failures,
		"cleanup": r.cleanup, "topology": r.topology, "not_run": r.notRun,
		"seconds":                  int(time.Since(r.started).Seconds()),
		"terminal_restore_outcome": map[string]string{"status": "NOT_APPLICABLE", "detail": "no restore was dispatched by the run"},
		"simulated":                []string{eidSimDropErr, eidSimLag, eidSimReadErr},
	})
	r.logf("TEST", "RESULT %s", out)
	oc, _ := json.Marshal(r.outcomes)
	r.logf("TEST", "OUTCOMES %s", oc)
	if ev, err := json.Marshal(r.evidence); err == nil {
		r.logf("TEST", "EVIDENCE_ALL %s", ev)
	}
}
