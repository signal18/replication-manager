// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/utils/dbhelper"
)

// The own-server_id rule (#2398): the replica's IO thread discards the events that carry its own
// server_id, so a backup older than the transactions the replica itself authored, which the primary's
// binary logs still hold, loses them when it is restored. Observed by the named regtest on a
// disposable cluster: db1 15936173, db2 18168517, backup B of db2 at 0-18168517-25, db1's gtid_binlog_state
// 0-18168517-28,0-15936173-31 (the rows 21, 22 and the marker written on db2 after B, GTIDs 26-28).

const (
	runtimeDB1   = 15936173
	runtimeDB2   = 18168517
	runtimeState = "0-18168517-28,0-15936173-31"
)

// the parser keeps every (domain, server_id) entry: one GTID per domain would drop the target's.
func TestParseMariaGTIDList_KeepsEveryDomainServerEntry(t *testing.T) {
	got, err := parseMariaGTIDList(runtimeState + ",1-77-5")
	if err != nil {
		t.Fatal(err)
	}
	want := []mariaGTID{{"0", "18168517", 28}, {"0", "15936173", 31}, {"1", "77", 5}}
	if len(got) != len(want) {
		t.Fatalf("%d entries, want %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("entry %d: %+v, want %+v", i, got[i], want[i])
		}
	}
	// the answer does not depend on the order the server lists the entries in
	for _, st := range []string{"0-18168517-28,0-15936173-31", "0-15936173-31,0-18168517-28"} {
		if c := mariadbOwnEventsCoverage("0-18168517-25", st, reseedTarget{Applies: true, Known: true, ServerID: runtimeDB2}); c.Verdict != coverageNotCovered {
			t.Fatalf("state %q: %v %s", st, c.Verdict, c.Reason)
		}
	}
	// the bounds of an unsigned 32-bit server_id; beyond them an entry is malformed, not skipped
	if c := mariadbOwnEventsCoverage("0-4294967295-5", "0-4294967295-9", reseedTarget{Applies: true, Known: true, ServerID: 4294967295}); c.Verdict != coverageNotCovered {
		t.Fatalf("max server_id: %v %s", c.Verdict, c.Reason)
	}
	if c := mariadbOwnEventsCoverage("0-1-5", "0-4294967296-9", reseedTarget{Applies: true, Known: true, ServerID: 1}); c.Verdict != coverageUnknown {
		t.Fatalf("server_id past 32 bits: %v %s", c.Verdict, c.Reason)
	}
}

func TestMariadbOwnEventsCoverage(t *testing.T) {
	db2 := reseedTarget{Applies: true, Known: true, ServerID: runtimeDB2}
	cases := []struct {
		name    string
		backup  string
		state   string
		target  reseedTarget
		want    coverageVerdict
		reasonH string
	}{
		// 1. the observed case
		{"B: db2's own transactions 26-28 follow it in the primary's log", "0-18168517-25", runtimeState, db2, coverageNotCovered, "server_id 18168517"},
		{"B: the reason names the sequence of the last own transaction", "0-18168517-25", runtimeState, db2, coverageNotCovered, "sequence 28"},
		// 2. safe: taken after those transactions were incorporated
		{"a backup of db1 taken after db2's transactions is safe for db2", "0-15936173-31", runtimeState, db2, coverageCovered, ""},
		{"a backup of db1 right after db2's last transaction", "0-15936173-29", runtimeState, db2, coverageCovered, ""},
		{"a backup of db2 itself taken after its last transaction (equal)", "0-18168517-28", runtimeState, db2, coverageCovered, ""},
		{"one transaction short is not enough", "0-18168517-27", runtimeState, db2, coverageNotCovered, "sequence 28"},
		// 4. a different target
		{"B for a replica that authored nothing in the log", "0-18168517-25", runtimeState, reseedTarget{Applies: true, Known: true, ServerID: 424242}, coverageCovered, ""},
		{"B for db1: db1's own 29-31 follow B too", "0-18168517-25", runtimeState, reseedTarget{Applies: true, Known: true, ServerID: runtimeDB1}, coverageNotCovered, "server_id 15936173"},
		{"a backup for db1 past db1's own transactions", "0-15936173-31", runtimeState, reseedTarget{Applies: true, Known: true, ServerID: runtimeDB1}, coverageCovered, ""},
		// unknown, never covered
		{"the target's server_id is not known", "0-18168517-25", runtimeState, reseedTarget{Applies: true, Why: "no connection to the replica"}, coverageUnknown, "no connection"},
		{"a zero server_id is not an identity", "0-18168517-25", runtimeState, reseedTarget{Applies: true, Known: true, ServerID: 0}, coverageUnknown, "server_id"},
		{"empty state", "0-18168517-25", "", db2, coverageUnknown, "empty"},
		{"malformed state", "0-18168517-25", "garbage", db2, coverageUnknown, "not readable"},
		{"malformed state entry is not skipped", "0-18168517-25", "0-18168517-28,0-1", db2, coverageUnknown, "not readable"},
		{"malformed backup position", "0-18168517", runtimeState, db2, coverageUnknown, "not readable"},
		{"empty backup position", "", runtimeState, db2, coverageUnknown, "has no entry"},
		// 4. several domains
		{"two domains, the own transactions of domain 1 are after the backup", "0-1-12,1-1-3", "0-1-9,0-77-12,1-77-5,1-1-3", reseedTarget{Applies: true, Known: true, ServerID: 77}, coverageNotCovered, "domain 1"},
		{"two domains, past both", "0-1-12,1-1-6", "0-1-9,0-77-12,1-77-5,1-1-6", reseedTarget{Applies: true, Known: true, ServerID: 77}, coverageCovered, ""},
		{"the target authored in a domain the backup's position lacks: unknown", "0-1-12", "0-1-9,0-77-12,1-77-5", reseedTarget{Applies: true, Known: true, ServerID: 77}, coverageUnknown, "no entry for that domain"},
		{"a domain the backup lacks, nothing of the target's in it", "0-1-12", "0-1-9,0-77-12,1-1-5", reseedTarget{Applies: true, Known: true, ServerID: 77}, coverageCovered, ""},
		// compatibility: the target never wrote in the log
		{"the state holds no entry of the target (a replica added later)", "0-15936173-31", "0-15936173-31", db2, coverageCovered, ""},
		// WARN0111: the cluster-level warning is not a judgement of any replica
		{"rule not applied (cluster-level, or a flavor it was not examined on)", "0-18168517-25", runtimeState, reseedTarget{}, coverageCovered, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := mariadbOwnEventsCoverage(c.backup, c.state, c.target)
			if got.Verdict != c.want {
				t.Fatalf("verdict %v (%s), want %v", got.Verdict, got.Reason, c.want)
			}
			if c.reasonH != "" && !strings.Contains(got.Reason, c.reasonH) {
				t.Fatalf("reason %q does not mention %q", got.Reason, c.reasonH)
			}
			if got.Verdict == coverageCovered && got.Reason != "" {
				t.Fatalf("covered with a reason: %q", got.Reason)
			}
		})
	}
}

// the retention verdict is kept: the new rule only ever refuses more, and the observed B passes
// the retention check, so the refusal is the new rule's alone.
func TestEvaluateReseedCoverageFor(t *testing.T) {
	db2 := reseedTarget{Applies: true, Known: true, ServerID: runtimeDB2}
	// db1 after the purge of the run: its log starts at 0-15936173-19 and holds B and everything after
	runtime := func() *fakeProbe {
		return &fakeProbe{oldest: "binlog.000002", start: "0-15936173-19", startKnown: true, state: runtimeState}
	}
	b := reseedPosition{GTID: "0-18168517-25", Source: "db2:3306"}
	if c := evaluateReseedCoverage(runtime(), "db1:3306", false, true, b); c.Verdict != coverageCovered {
		t.Fatalf("B passes what the primary retains (the regtest's purge boundary): %v %s", c.Verdict, c.Reason)
	}
	if c := evaluateReseedCoverageFor(runtime(), "db1:3306", false, true, b, db2); c.Verdict != coverageNotCovered || !strings.Contains(c.Reason, "discards") {
		t.Fatalf("B for db2: %v %s", c.Verdict, c.Reason)
	}
	// retention refuses first, with its own reason
	old := reseedPosition{GTID: "0-15936173-14", Source: "db1:3306"}
	if c := evaluateReseedCoverageFor(runtime(), "db1:3306", false, true, old, db2); c.Verdict != coverageNotCovered || !strings.Contains(c.Reason, "purged") {
		t.Fatalf("A is purged: %v %s", c.Verdict, c.Reason)
	}
	// an unreadable state is unknown, not covered
	bad := runtime()
	if c := evaluateReseedCoverageFor(&stateFailsSecondRead{fakeProbe: bad}, "db1:3306", false, true, b, db2); c.Verdict != coverageUnknown {
		t.Fatalf("state read fails: %v %s", c.Verdict, c.Reason)
	}
	// not applied: WARN0111's evaluation, and a MySQL GTID replica (the rule was not examined there)
	if c := evaluateReseedCoverageFor(runtime(), "db1:3306", false, true, b, reseedTarget{}); c.Verdict != coverageCovered {
		t.Fatalf("cluster-level: %v %s", c.Verdict, c.Reason)
	}
	my := &fakeProbe{subset: true, executed: true}
	if c := evaluateReseedCoverageFor(my, "db1:3306", true, false, reseedPosition{GTID: "uuid:1-5"}, reseedTarget{Applies: true, Why: "not read"}); c.Verdict != coverageCovered {
		t.Fatalf("MySQL GTID is judged as before: %v %s", c.Verdict, c.Reason)
	}
	// an own-id entry does not make a positional (non-GTID) backup judged by this rule
	files := &fakeProbe{files: files("binlog.000001", "binlog.000002")}
	if c := evaluateReseedCoverageFor(files, "db1:3306", false, false, reseedPosition{File: "binlog.000002", Pos: 4, Source: "db1:3306"}, db2); c.Verdict != coverageCovered {
		t.Fatalf("positional: %v %s", c.Verdict, c.Reason)
	}
}

// stateFailsSecondRead answers the retention reads and then cannot read the state again.
type stateFailsSecondRead struct {
	*fakeProbe
	n int
}

func (s *stateFailsSecondRead) binlogState() (string, error) {
	s.n++
	if s.n >= 2 {
		return "", errors.New("timeout")
	}
	return s.fakeProbe.binlogState()
}

// the primary of the runtime: after the purge of the run it holds B's GTID and db2's later transactions
func runtimePrimary() *fakeProbe {
	return &fakeProbe{oldest: "binlog.000002", start: "0-15936173-19", startKnown: true, state: runtimeState}
}

// 3. candidate selection. Each case isolates the unsafe backup: it is judged on its own, and the
// verdict that rejected it is read off the candidate, not inferred from what was selected.
func TestSelectLogicalReseedBackup_RejectsTheUnsafeCandidate(t *testing.T) {
	t.Run("B alone: refused, with the own-transaction reason, and B passes the retention check", func(t *testing.T) {
		cluster, db1, db2 := newReseedCoverageCluster(t)
		withServerIDs(t, map[string]uint32{db1.URL: runtimeDB1, db2.URL: runtimeDB2})
		b := addLogicalBackup(t, db2, 20, time.Now(), "0-18168517-25")
		withProbe(t, runtimePrimary())
		sel, none := cluster.selectLogicalReseedBackup(db2, db1, "mysqldump")
		if sel != nil || none == nil || none.Unknown {
			t.Fatalf("B must be refused for db2: %v %v", sel, none)
		}
		if !strings.Contains(none.Detail, "backup 20 of db2:3306 (not covered)") || !strings.Contains(none.Detail, "authored by the replica itself") {
			t.Fatalf("the refusal must name B and why: %s", none.Detail)
		}
		// the retention check alone covers B: only the new rule refuses it
		if c := evaluateReseedCoverage(runtimePrimary(), db1.URL, false, true, backupPosition(b)); c.Verdict != coverageCovered {
			t.Fatalf("B is retained: %v %s", c.Verdict, c.Reason)
		}
	})
	t.Run("B newest, a safe backup of db1 older: B is evaluated first and skipped", func(t *testing.T) {
		cluster, db1, db2 := newReseedCoverageCluster(t)
		withServerIDs(t, map[string]uint32{db1.URL: runtimeDB1, db2.URL: runtimeDB2})
		t0 := time.Now()
		c := addLogicalBackup(t, db1, 21, t0, "0-15936173-31")
		b := addLogicalBackup(t, db2, 22, t0.Add(time.Hour), "0-18168517-25")
		withProbe(t, runtimePrimary())
		cands := cluster.logicalReseedCandidates("mysqldump", true)
		if len(cands) != 2 || cands[0].Meta.Id != b.Id {
			t.Fatalf("B must be the first candidate for this test to mean anything: %+v", cands)
		}
		var order []int64
		sel, none := pickReseedCandidate(cands, func(cd *reseedCandidate) reseedCoverage {
			order = append(order, cd.Meta.Id)
			return cluster.coverageOfBackup(runtimePrimary(), db1, db2, cluster.reseedTargetFor(db2), cd.Meta)
		})
		if none != nil || sel == nil || sel.Meta.Id != c.Id {
			t.Fatalf("the safe backup of db1 is selected: %v %v", sel, none)
		}
		if len(order) != 2 || order[0] != b.Id {
			t.Fatalf("B was judged first: %v", order)
		}
		if cands[0].Coverage.Verdict != coverageNotCovered || !strings.Contains(cands[0].Coverage.Reason, "authored by the replica itself") {
			t.Fatalf("B's own verdict is the rejection: %v %s", cands[0].Coverage.Verdict, cands[0].Coverage.Reason)
		}
		// and through the real entry point
		sel, none = cluster.selectLogicalReseedBackup(db2, db1, "mysqldump")
		if none != nil || sel.Meta.Id != c.Id || sel.Server != db1 {
			t.Fatalf("selected %v %v", sel, none)
		}
	})
	t.Run("the safe backup is not usable either: refused, B named", func(t *testing.T) {
		cluster, db1, db2 := newReseedCoverageCluster(t)
		withServerIDs(t, map[string]uint32{db1.URL: runtimeDB1, db2.URL: runtimeDB2})
		addLogicalBackup(t, db1, 23, time.Now(), "0-15936173-14") // purged past
		addLogicalBackup(t, db2, 24, time.Now().Add(time.Hour), "0-18168517-25")
		withProbe(t, runtimePrimary())
		sel, none := cluster.selectLogicalReseedBackup(db2, db1, "mysqldump")
		if sel != nil || none == nil || none.Unknown {
			t.Fatalf("%v %v", sel, none)
		}
		if !strings.Contains(none.Detail, "backup 24 of db2:3306 (not covered)") || !strings.Contains(none.Detail, "backup 23 of db1:3306 (not covered)") {
			t.Fatalf("both are named: %s", none.Detail)
		}
	})
	t.Run("the same B for a replica that authored nothing is selected (no false refusal)", func(t *testing.T) {
		cluster, db1, db2 := newReseedCoverageCluster(t)
		withServerIDs(t, map[string]uint32{db1.URL: runtimeDB1, db2.URL: 424242})
		b := addLogicalBackup(t, db2, 25, time.Now(), "0-18168517-25")
		withProbe(t, runtimePrimary())
		sel, none := cluster.selectLogicalReseedBackup(db2, db1, "mysqldump")
		if none != nil || sel.Meta.Id != b.Id {
			t.Fatalf("%v %v", sel, none)
		}
	})
	t.Run("the replica's identity cannot be read: refused as unknown", func(t *testing.T) {
		cluster, db1, db2 := newReseedCoverageCluster(t)
		withServerIDs(t, map[string]uint32{db1.URL: runtimeDB1}) // db2 unreadable
		addLogicalBackup(t, db1, 26, time.Now(), "0-15936173-31")
		withProbe(t, runtimePrimary())
		sel, none := cluster.selectLogicalReseedBackup(db2, db1, "mysqldump")
		if sel != nil || none == nil || !none.Unknown || !strings.Contains(none.Detail, "server_id") {
			t.Fatalf("an unreadable identity is a refusal, not a pass: %v %v", sel, none)
		}
	})
	t.Run("the identity is read once for all the candidates, live", func(t *testing.T) {
		cluster, db1, db2 := newReseedCoverageCluster(t)
		reads := withServerIDs(t, map[string]uint32{db1.URL: runtimeDB1, db2.URL: runtimeDB2})
		db2.ServerID = 1 // the monitor's copy is a placeholder until its refresh: never used
		addLogicalBackup(t, db1, 27, time.Now(), "0-15936173-14")
		addLogicalBackup(t, db2, 28, time.Now().Add(time.Hour), "0-18168517-25")
		withProbe(t, runtimePrimary())
		cluster.selectLogicalReseedBackup(db2, db1, "mysqldump")
		if *reads != 1 {
			t.Fatalf("%d reads of the replica's server_id, want 1", *reads)
		}
	})
}

// the unsafe B is refused by the request before anything is touched, as any refusal is.
func TestJobReseedLogicalBackupPrepare_OwnEventsRefuseBeforeAnyChange(t *testing.T) {
	cluster, db1, db2 := newReseedCoverageCluster(t)
	withServerIDs(t, map[string]uint32{db1.URL: runtimeDB1, db2.URL: runtimeDB2})
	addLogicalBackup(t, db2, 30, time.Now(), "0-18168517-25")
	withProbe(t, runtimePrimary())
	if err := db2.SetWaitLogicalBackupCookie(); err != nil {
		t.Fatal(err)
	}
	plan, err := db2.JobReseedLogicalBackupPrepare(nil, "default")
	var none *errNoReseedBackup
	if !errors.As(err, &none) || plan != nil {
		t.Fatalf("expected the refusal, got plan %v err %v", plan, err)
	}
	if db2.HasReseedingState("reseedmysqldump") || db2.IsReseeding != "" || !db2.HasWaitLogicalBackupCookie() || len(db2.reseedStoppedLinkList()) != 0 {
		t.Fatal("nothing may be armed, cleared or stopped")
	}
	db2.checkReseedRefusal()
	cluster.StateMachine.ClearState()
	if !cluster.StateMachine.IsInStateList("WARN0392") {
		t.Fatal("WARN0392 must say the reseed was refused")
	}
	r, _ := db2.reseedRefusal.Load().(reseedRefusal)
	if !strings.Contains(r.desc, "authored by the replica itself") {
		t.Fatalf("the state must say why: %s", r.desc)
	}
}

// 4. the job's look: the replica's identity is read again by the job, and the primary is the job's.
func TestRecheckSelectedReseedBackup_OwnEvents(t *testing.T) {
	t.Run("the replica's server_id changed since the request", func(t *testing.T) {
		_, db1, db2 := newReseedCoverageCluster(t)
		ids := map[string]uint32{db1.URL: runtimeDB1, db2.URL: 424242}
		reads := withServerIDs(t, ids)
		b := addLogicalBackup(t, db2, 31, time.Now(), "0-18168517-25")
		withProbe(t, runtimePrimary())
		if err := db2.recheckSelectedReseedBackup("31", db2.URL, b.Dest, db1); err != nil {
			t.Fatalf("B for a replica that authored nothing: %v", err)
		}
		// SET GLOBAL server_id between the request and the job
		ids[db2.URL] = runtimeDB2
		err := db2.recheckSelectedReseedBackup("31", db2.URL, b.Dest, db1)
		if err == nil || !strings.Contains(err.Error(), "can no longer be served") || !strings.Contains(err.Error(), "authored by the replica itself") {
			t.Fatalf("the job must judge the identity it reads now: %v", err)
		}
		if *reads != 2 {
			t.Fatalf("%d reads, one per recheck expected", *reads)
		}
	})
	t.Run("the replica cannot be read at the job", func(t *testing.T) {
		_, db1, db2 := newReseedCoverageCluster(t)
		withServerIDs(t, map[string]uint32{db1.URL: runtimeDB1})
		b := addLogicalBackup(t, db2, 32, time.Now(), "0-18168517-25")
		withProbe(t, runtimePrimary())
		if err := db2.recheckSelectedReseedBackup("32", db2.URL, b.Dest, db1); err == nil || !strings.Contains(err.Error(), "unknown") {
			t.Fatalf("unknown is not covered: %v", err)
		}
	})
	t.Run("the primary the job reads holds the replica's own transactions, the request's did not", func(t *testing.T) {
		_, db1, db2 := newReseedCoverageCluster(t)
		withServerIDs(t, map[string]uint32{db1.URL: runtimeDB1, db2.URL: runtimeDB2})
		b := addLogicalBackup(t, db2, 33, time.Now(), "0-18168517-25")
		atRequest := runtimePrimary()
		atRequest.state = "0-18168517-25,0-15936173-31" // db2 had authored nothing after B
		withProbe(t, atRequest)
		if err := db2.recheckSelectedReseedBackup("33", db2.URL, b.Dest, db1); err != nil {
			t.Fatalf("at the request: %v", err)
		}
		withProbe(t, runtimePrimary()) // the primary the job reads
		if err := db2.recheckSelectedReseedBackup("33", db2.URL, b.Dest, db1); err == nil {
			t.Fatal("judged against the job's primary state, B is refused")
		}
	})
}

// a failover during the request: the choice made for the former primary is void, with the new rule too.
func TestSelectLogicalReseedBackup_ChangedPrimaryIsVoid(t *testing.T) {
	cluster, db1, db2 := newReseedCoverageCluster(t)
	withServerIDs(t, map[string]uint32{db1.URL: runtimeDB1, db2.URL: 424242})
	addLogicalBackup(t, db2, 34, time.Now(), "0-18168517-25")
	p := runtimePrimary()
	p.onRead = func() { cluster.master = db2 } // a failover during the evaluation
	withProbe(t, p)
	sel, none := cluster.selectLogicalReseedBackup(db2, db1, "mysqldump")
	if none != nil || sel == nil {
		t.Fatalf("the selection itself is for the primary it read: %v %v", sel, none)
	}
	if err := cluster.primaryUnchanged(db1); err == nil {
		t.Fatal("the request must see that the primary changed before it changes anything")
	}
}

// WARN0111 is a cluster-level warning: some backup can seed a replica of the primary. It does not
// read, or judge by, any replica: a backup unsafe for one replica does not open it, and a request
// for that replica is refused on its own.
func TestWARN0111_IsNotJudgedPerReplica(t *testing.T) {
	cluster, db1, db2 := newReseedCoverageCluster(t)
	reads := withServerIDs(t, map[string]uint32{db1.URL: runtimeDB1, db2.URL: runtimeDB2})
	d, _, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	db1.Conn = sqlx.NewDb(d, "mysql")
	addLogicalBackup(t, db2, 40, time.Now(), "0-18168517-25") // B: unsafe for db2 only
	withProbe(t, runtimePrimary())
	if ok, unknown, why := cluster.logicalBackupServesMaster(); !ok || unknown {
		t.Fatalf("a backup the primary can serve to a replica that authored nothing: ok=%v unknown=%v %s", ok, unknown, why)
	}
	if *reads != 0 {
		t.Fatalf("WARN0111 must not read any replica's server_id (%d reads)", *reads)
	}
	// the request for db2 says otherwise, for db2
	if sel, none := cluster.selectLogicalReseedBackup(db2, db1, "mysqldump"); sel != nil || none == nil {
		t.Fatalf("db2 is refused: %v %v", sel, none)
	}
	// and the warning still opens when nothing can serve any replica
	addLogicalBackup(t, db2, 41, time.Now().Add(time.Minute), "0-15936173-3")
	if ok, unknown, _ := cluster.logicalBackupServesMaster(); ok || unknown {
		t.Fatalf("purged past for every replica: ok=%v unknown=%v", ok, unknown)
	}
}

// the physical path shares the position check: its record carries the same GTID position and the
// same request and job-time calls; it was not run against a cluster (unit only).
func TestPhysicalReseed_OwnEvents(t *testing.T) {
	cluster, db1, db2 := newReseedCoverageCluster(t)
	withServerIDs(t, map[string]uint32{db1.URL: runtimeDB1, db2.URL: runtimeDB2})
	_, path := addPhysicalBackup(t, db2, 50, "0-18168517-25")
	withProbe(t, runtimePrimary())
	if _, err := cluster.checkPhysicalReseedBackup(db2, db1, db2, path, "mariabackup"); err == nil || !strings.Contains(err.Error(), "authored by the replica itself") {
		t.Fatalf("physical B for db2: %v", err)
	}
	_, path = addPhysicalBackup(t, db1, 51, "0-15936173-31")
	if meta, err := cluster.checkPhysicalReseedBackup(db2, db1, db1, path, "mariabackup"); err != nil || meta.Id != 51 {
		t.Fatalf("a physical backup of db1 after db2's transactions: %v %v", meta, err)
	}
	if err := db2.recheckSelectedPhysicalReseedBackup("51", db1.URL, path, "mariabackup", db1); err != nil {
		t.Fatalf("recheck: %v", err)
	}
	withServerIDs(t, map[string]uint32{db1.URL: runtimeDB1}) // db2 unreadable at the job
	if err := db2.recheckSelectedPhysicalReseedBackup("51", db1.URL, path, "mariabackup", db1); err == nil {
		t.Fatal("an unreadable identity at the job is a refusal")
	}
}

func TestReseedTargetFor(t *testing.T) {
	cluster, db1, db2 := newReseedCoverageCluster(t)
	reads := withServerIDs(t, map[string]uint32{db1.URL: runtimeDB1, db2.URL: runtimeDB2})
	db2.ServerID = 99 // the placeholder the monitor holds before its first refresh
	got := cluster.reseedTargetFor(db2)
	if !got.Applies || !got.Known || got.ServerID != runtimeDB2 || *reads != 1 {
		t.Fatalf("%+v after %d reads", got, *reads)
	}
	if got := cluster.reseedTargetFor(nil); !got.Applies || got.Known {
		t.Fatalf("no replica is not an identity: %+v", got)
	}
	withServerIDs(t, map[string]uint32{})
	if got := cluster.reseedTargetFor(db2); !got.Applies || got.Known || got.Why == "" {
		t.Fatalf("an unreadable identity says why: %+v", got)
	}
}

// the statement: SELECT @@GLOBAL.server_id through dbhelper; NULL, 0, a value past 32 bits, a
// non-number and a statement error are errors, never an identity.
func TestDbhelperServerIDContext(t *testing.T) {
	d, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	db := sqlx.NewDb(d, "mysql")
	ctx, cancel := (&serverReseedProbe{deadline: time.Now().Add(time.Minute)}).ctx()
	defer cancel()
	for _, c := range []struct {
		name string
		row  any
		err  error
		want uint32
		fail bool
	}{
		{"an id", "18168517", nil, 18168517, false},
		{"the largest id", "4294967295", nil, 4294967295, false},
		{"NULL", nil, nil, 0, true},
		{"zero", "0", nil, 0, true},
		{"past 32 bits", "4294967296", nil, 0, true},
		{"not a number", "abc", nil, 0, true},
		{"empty", "", nil, 0, true},
		{"statement error", nil, errors.New("access denied"), 0, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			q := mock.ExpectQuery(`SELECT @@GLOBAL.server_id`)
			if c.err != nil {
				q.WillReturnError(c.err)
			} else {
				q.WillReturnRows(sqlmock.NewRows([]string{"s"}).AddRow(c.row))
			}
			id, query, err := dbhelper.ServerIDContext(ctx, db)
			if query != "SELECT @@GLOBAL.server_id" {
				t.Fatalf("query %q", query)
			}
			if c.fail != (err != nil) || (!c.fail && id != c.want) || (c.fail && id != 0) {
				t.Fatalf("id %d err %v", id, err)
			}
		})
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// 5. the state a refusal for the replica's own transactions leaves (#2398). WARN0111 asks whether
// some backup can seed a replica of the primary: it reads what the primary retains and does not
// read the replica. The refusal of a request for one replica on the own-server_id rule is a verdict
// WARN0111 does not reach, so a cluster evaluation that finds the backup servable must not close
// it: the same request would be refused again. WARN0392 keeps the last refusal, which is not
// the current validity of the backup: it is closed by a request of the same kind that passes, a
// change of primary or a refusal that changed nothing and that the retention alone explained.
func TestHasValidBackup_OwnEventsRefusalSurvivesClusterVerdict(t *testing.T) {
	// refused sets up the issue's replica db2 with its own backup B, refused for its own transactions
	// or, when db2's server_id cannot be read, as unknown.
	refused := func(t *testing.T, readable bool) (*Cluster, *ServerMonitor, *ServerMonitor) {
		cluster, db1, db2 := newReseedCoverageCluster(t)
		ids := map[string]uint32{db1.URL: runtimeDB1}
		if readable {
			ids[db2.URL] = runtimeDB2
		}
		withServerIDs(t, ids)
		addLogicalBackup(t, db2, 40, time.Now(), "0-18168517-25")
		withProbe(t, runtimePrimary())
		if err := db2.SetWaitLogicalBackupCookie(); err != nil {
			t.Fatal(err)
		}
		// 1. the request is refused for db2
		_, err := db2.JobReseedLogicalBackupPrepare(nil, "default")
		var none *errNoReseedBackup
		if !errors.As(err, &none) || !none.TargetSpecific {
			t.Fatalf("expected the refusal, marked as the replica's own: %v", err)
		}
		if r, _ := db2.reseedRefusal.Load().(reseedRefusal); r.desc == "" || r.physical || r.atJob {
			t.Fatalf("the refusal must be recorded as one that changed nothing: %+v", r)
		}
		return cluster, db1, db2
	}
	// open is WARN0392 as the next tick publishes it.
	open := func(cluster *Cluster, db2 *ServerMonitor) bool {
		cluster.StateMachine.ClearState()
		db2.checkReseedRefusal()
		cluster.StateMachine.ClearState()
		return cluster.StateMachine.IsInStateList("WARN0392")
	}
	for _, c := range []struct {
		name     string
		readable bool
		reason   string
	}{
		{"the replica authored transactions after B", true, "authored by the replica itself"},
		{"the replica's server_id cannot be read", false, "server_id could not be read"},
	} {
		t.Run(c.name, func(t *testing.T) {
			cluster, db1, db2 := refused(t, c.readable)
			if !open(cluster, db2) {
				t.Fatal("WARN0392 must be open after the refusal")
			}
			// 2. the cluster-level verdict passes for the same backup: B is held by the primary
			d, _, _ := sqlmock.New()
			db1.Conn = sqlx.NewDb(d, "mysql")
			if ok, unknown, why := cluster.logicalBackupServesMaster(); !ok || unknown {
				t.Fatalf("WARN0111 must find B servable: ok %v unknown %v %s", ok, unknown, why)
			}
			// 3. two evaluations, with ticks between them
			for i := 0; i < 2; i++ {
				cluster.HasValidBackup()
				if cluster.StateMachine.IsInState("WARN0111") {
					t.Fatal("WARN0111 must be closed: a backup the primary can serve exists")
				}
				// 4. the explanation is still there
				if !open(cluster, db2) {
					t.Fatalf("evaluation %d closed WARN0392 although the request would be refused again", i+1)
				}
			}
			if r, _ := db2.reseedRefusal.Load().(reseedRefusal); !strings.Contains(r.desc, c.reason) {
				t.Fatalf("the state must keep saying why: %s", r.desc)
			}
			// the clears that are intended still apply to it
			db2.clearReseedRefusal(true)
			if !open(cluster, db2) {
				t.Fatal("a request of the physical kind passing does not close a logical refusal")
			}
			db2.clearReseedRefusal(false)
			if open(cluster, db2) {
				t.Fatal("a request of the same kind that passes the check closes it")
			}
		})
	}
	// what the retention alone explained is closed by a backup the primary can serve, as before
	t.Run("a refusal the retention explains is closed by a servable backup", func(t *testing.T) {
		cluster, db1, db2 := newReseedCoverageCluster(t)
		addLogicalBackup(t, db1, 5, time.Now(), "0-10141662-1") // purged past
		withProbe(t, issue2398Primary())
		_, err := db2.JobReseedLogicalBackupPrepare(nil, "default")
		var none *errNoReseedBackup
		if !errors.As(err, &none) || none.TargetSpecific {
			t.Fatalf("expected the refusal, not marked as the replica's own: %v", err)
		}
		if !open(cluster, db2) {
			t.Fatal("WARN0392 must be open after the refusal")
		}
		addLogicalBackup(t, db2, 6, time.Now(), "0-15733912-6") // a backup the primary can serve
		d, _, _ := sqlmock.New()
		db1.Conn = sqlx.NewDb(d, "mysql")
		cluster.HasValidBackup()
		if open(cluster, db2) {
			t.Fatal("a backup that can seed a replica of the primary closes a refusal the retention explained")
		}
	})
	t.Run("a change of primary closes it", func(t *testing.T) {
		cluster, db1, db2 := refused(t, true)
		d, _, _ := sqlmock.New()
		db1.Conn = sqlx.NewDb(d, "mysql")
		cluster.HasValidBackup()
		if !open(cluster, db2) {
			t.Fatal("WARN0392 must be open")
		}
		cluster.master = db2
		db2.State, db1.State = stateMaster, stateSlave
		if open(cluster, db2) {
			t.Fatal("a refusal for another primary is stale")
		}
	})
}
