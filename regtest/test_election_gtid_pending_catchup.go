// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package regtest

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/signal18/replication-manager/cluster"
)

// TestElectionPendingRelayLogCatchUp (#2451), named-only (not in ALL): the failover elects the replica that RECEIVED the most
// even though another replica EXECUTED more, and the elected replica applies its pending relay log before it becomes writable.
//
//	P  the primary; A the preferred replica: executed ahead, its receiver stopped;
//	B  received the whole delta of the scenario (its transactions T1 to T8) but has PENDING relay-log transactions: its applier is BLOCKED (never stopped) by a row lock
//	   owned by this test, a dedicated transaction on a session of its own with a hard deadline.
//
// The primary is shut down (SQL SHUTDOWN, the established stop); the failover is the product's own. The test lock is released
// only after B is elected, still follows P, is read-only, and still misses target transactions; then the catch-up, the
// promotion and the ordering between them (target applied before writable) are observed. A stage that cannot be established is
// INCONCLUSIVE (a SKIP: never a PASS); an assertion that fails is a FAIL whatever else was inconclusive.
// Run it by name: /api/clusters/<cluster>/tests/actions/run/testElectionPendingRelayLogCatchUp
func (regtest *RegTest) TestElectionPendingRelayLogCatchUp(cl *cluster.Cluster, conf string, test *cluster.Test) bool {
	r := newElectionRun(cl, test, "testElectionPendingRelayLogCatchUp")
	r.step, r.scenario, r.anyUUID = "PC", (*electionRun).scenarioPendingCatchUp, true
	return r.finish(r.run())
}

const (
	pendingLockMargin     = 5 * time.Second  // kept free below failover-max-slave-delay and innodb_lock_wait_timeout
	pendingSetupAllowance = 5 * time.Second  // the steps between taking the lock and stopping the primary
	pendingFailoverNeed   = 12 * time.Second // stop -> detection -> election (about 5 s with the preamble) + the 3 s observation + margin
	pendingMinHold        = pendingSetupAllowance + pendingFailoverNeed
	pendingObserveFor     = 3 * time.Second // B is observed pending this long after the election, before the lock is released
	pendingSampleEvery    = 50 * time.Millisecond
	pendingMaxSamples     = 4000 // bounded: 200 s
	pendingMinSamples     = 20
)

// pendingHoldBound is how long the test-owned lock may be held, from the moment it is taken. B's replication delay grows from
// the blocked transaction, and a candidate over failover-max-slave-delay is not elected: the hold stays below that limit (and
// below innodb_lock_wait_timeout, so that the applier never times out and retries). The setters and the threshold are not
// changed. ok=false: the scenario cannot be established with this configuration (a SKIP before any change).
func pendingHoldBound(failMaxDelay int64, lockWait time.Duration) (time.Duration, string, bool) {
	lockCap := lockWait - pendingLockMargin
	if lockCap < pendingMinHold {
		return 0, fmt.Sprintf("innodb_lock_wait_timeout %s leaves %s for the hold, %s needed", lockWait, lockCap, pendingMinHold), false
	}
	switch {
	case failMaxDelay == -1:
		return lockCap, "failover-max-slave-delay is -1 (the delay limit is disabled): only innodb_lock_wait_timeout bounds the hold", true
	case failMaxDelay <= 0:
		return 0, fmt.Sprintf("failover-max-slave-delay is %d: every delayed candidate is excluded", failMaxDelay), false
	}
	delayCap := time.Duration(failMaxDelay)*time.Second - pendingLockMargin
	if delayCap < pendingMinHold {
		return 0, fmt.Sprintf("failover-max-slave-delay %ds leaves %s for the hold, %s needed", failMaxDelay, delayCap, pendingMinHold), false
	}
	bound := delayCap
	if lockCap < bound {
		bound = lockCap
	}
	return bound, fmt.Sprintf("failover-max-slave-delay %ds, innodb_lock_wait_timeout %s", failMaxDelay, lockWait), true
}

// pendingSample is one observation of B through its own session. The values of one sample come from one statement but are not
// proven to be read at one instant: a sample is an observation, not an atomic or continuous proof.
type pendingSample struct {
	At       time.Time // the observer's clock
	Now6     string    // B's own NOW(6)
	ReadOnly int
	SuperRO  int
	Applied  bool   // GTID_SUBSET(target, gtid_executed)
	Blocked  int    // waits of the worker applying T1 whose blocker is the test-owned lock's thread
	Source   string // SHOW REPLICA STATUS Source_Host, "" when not sampled or no channel
	Behind   string // Seconds_Behind_Source
}

// classifyOrdering says whether the samples establish that the target was applied BEFORE B became writable. A sample is one
// statement, not an instant: the target applied and read-only in the same row do not order each other. PASS: the first writable
// sample w exists, and the first sample with the target applied is followed by a still read-only sample, both before w (so the
// target was applied while B was read-only). FAIL: a sample writable with the target missing. Otherwise INCONCLUSIVE: no writable
// sample (the transition was not observed), or the application and the promotion fell between two samples.
func classifyOrdering(s []pendingSample) (verdict, why string) {
	for i, x := range s {
		if x.ReadOnly == 0 && !x.Applied {
			return "FAIL", fmt.Sprintf("sample %d (B's NOW(6) %s) shows B writable while the target is not applied", i, x.Now6)
		}
	}
	w := -1
	for i, x := range s {
		if x.ReadOnly == 0 {
			w = i
			break
		}
	}
	if w < 0 {
		return "INCONCLUSIVE", "no sample shows B writable: the promotion was not observed"
	}
	first := -1
	for i := 0; i < w; i++ {
		if s[i].Applied {
			first = i
			break
		}
	}
	if first < 0 {
		return "INCONCLUSIVE", fmt.Sprintf("no sample before the first writable one (%d, %s) shows the target applied", w, s[w].Now6)
	}
	for j := first + 1; j < w; j++ {
		if s[j].ReadOnly == 1 {
			return "PASS", fmt.Sprintf("sample %d (%s) shows the target applied, sample %d (%s) still read-only afterwards, sample %d (%s) is the first writable", first, s[first].Now6, j, s[j].Now6, w, s[w].Now6)
		}
	}
	return "INCONCLUSIVE", fmt.Sprintf("the first sample with the target applied (%d, %s) has no read-only sample between it and the first writable one (%d, %s): application and promotion fell between two samples", first, s[first].Now6, w, s[w].Now6)
}

// classifyPending says whether the samples since `since` establish B pending: read-only, the target not applied, the applier
// blocked by the test-owned lock (the specific wait), and B still following `source`.
func classifyPending(s []pendingSample, since time.Time, source string, min int) (bool, string) {
	n, followed := 0, false
	for _, x := range s {
		if x.At.Before(since) {
			continue
		}
		n++
		switch {
		case x.ReadOnly != 1:
			return false, fmt.Sprintf("B writable (read_only=%d) at %s", x.ReadOnly, x.Now6)
		case x.Applied:
			return false, fmt.Sprintf("the target was already applied at %s", x.Now6)
		case x.Blocked < 1:
			return false, fmt.Sprintf("B's applier is not blocked by the test-owned lock at %s", x.Now6)
		}
		if x.Source != "" {
			if x.Source != source {
				return false, fmt.Sprintf("B follows %s, not %s, at %s", x.Source, source, x.Now6)
			}
			followed = true
		}
	}
	if n < min {
		return false, fmt.Sprintf("%d samples since the election, %d needed", n, min)
	}
	if !followed {
		return false, "B's source was not observed"
	}
	return true, fmt.Sprintf("%d samples since the election: read-only, target not applied, applier blocked by the test lock, B follows %s", n, source)
}

// pendingExclusionCodes are the states the election's own eligibility checks open for a candidate (isSlaveElectable and
// electFailoverCandidate: no replication status, no binary log or ping, maintenance, replication delay over
// failover-max-slave-delay, SQL thread stopped, semi-sync out of sync, no master on start, divergent data) and the errant
// transaction one.
var pendingExclusionCodes = []string{"ERR00033", "ERR00040", "ERR00041", "ERR00042", "ERR00043", "ERR00047", "ERR00084", "ERR00103", "WARN0091"}

// pendingExcluded are the eligibility states open for the server at url (key code@url, as the other scenarios read them).
func pendingExcluded(inState func(key string) bool, url string) []string {
	var out []string
	for _, c := range pendingExclusionCodes {
		if inState(c + "@" + url) {
			out = append(out, c)
		}
	}
	return out
}

// pendingMaxBehind is the highest Seconds_Behind_Source the observer read from `since` to `until` (false: none was readable). The
// window is the stop of the primary to the election: after the election B is promoted or repointed, and its delay says nothing
// about its eligibility at the election.
func pendingMaxBehind(s []pendingSample, since, until time.Time) (int, bool) {
	max, ok := 0, false
	for _, x := range s {
		if x.At.Before(since) || x.At.After(until) {
			continue
		}
		if n, err := strconv.Atoi(x.Behind); err == nil {
			if !ok || n > max {
				max = n
			}
			ok = true
		}
	}
	return max, ok
}

// classifyElection judges the election alone, apart from the pending state of B: the scenario makes B the replica that
// received the most (the premise, established before the failure) while the preferred A executed more. observed is the replica
// seen elected while the failover was in progress ("" when no election was observed), final the primary at the end of the
// failover. An election observed that is not B is judged by itself whatever the primary at the end is: FAIL when B was OBSERVED
// eligible (no eligibility state of the election seen open for B in excluded, its replication delay from the stop to the election,
// behind, within failover-max-slave-delay, and its complete receipt of the scenario's delta still confirmed, premiseHeld),
// INCONCLUSIVE when an exclusion by the product was observed (the delay over the limit is ERR00041) or the premise is not
// confirmed at the election. These are observations: they are not the eligibility the election evaluated internally at its own
// moment, which the test cannot read (the state machine is read one monitoring tick later). PASS: B is the primary at the end and
// no other election was observed.
func classifyElection(final, observed, b string, premiseHeld bool, excluded []string, behind int, behindKnown bool, failMaxDelay int64) (verdict, why string) {
	switch {
	case observed == b && final != b:
		return "FAIL", fmt.Sprintf("B %s was elected but the primary at the end of the failover is %s", b, final)
	case (observed == "" || observed == b) && final == b:
		return "PASS", fmt.Sprintf("the primary is B %s, the replica that received the most", b)
	case observed == "":
		return "INCONCLUSIVE", fmt.Sprintf("no election was observed during the failover: B's eligibility at the election is not established (the primary at the end is %s)", final)
	case !premiseHeld:
		return "INCONCLUSIVE", fmt.Sprintf("%s was elected, but B's complete receipt of the scenario's delta was not confirmed at the election: the premise is not maintained", observed)
	case len(excluded) > 0:
		return "INCONCLUSIVE", fmt.Sprintf("%s was elected and an exclusion of B %s by the election's eligibility checks was observed (%s open)", observed, b, strings.Join(excluded, ", "))
	case !behindKnown:
		return "INCONCLUSIVE", fmt.Sprintf("%s was elected; B's replication delay was not observed up to the election, so its eligibility is not established", observed)
	case failMaxDelay != -1 && int64(behind) > failMaxDelay:
		return "INCONCLUSIVE", fmt.Sprintf("%s was elected; B's replication delay observed before the election reached %d s, over failover-max-slave-delay %d: B is not observed eligible (ERR00041 expected)", observed, behind, failMaxDelay)
	}
	return "FAIL", fmt.Sprintf("%s was elected although B %s received the scenario's whole delta and was observed eligible (no eligibility state observed open, replication delay observed at most %d s up to the election, failover-max-slave-delay %d); B is the replica that received the most, the preferred A executed more; the primary at the end is %s", observed, b, behind, failMaxDelay, final)
}

// ---- the test-owned lock: a dedicated transaction on a session of its own, released by a deadline whatever happens ----

type pendingLock struct {
	db       *sql.DB
	tx       *sql.Tx
	cancel   context.CancelFunc
	thread   int64 // the performance_schema thread of the holder session
	deadline time.Time
	once     sync.Once
	done     chan struct{}
}

// holdPendingLock takes a shared row lock (SELECT ... FOR SHARE) on pend.id in a transaction bound to a context with the deadline:
// at the deadline the transaction is rolled back by the driver and by the goroutine below, so a failed test never leaves an applier blocked.
func holdPendingLock(srv *cluster.ServerMonitor, schema string, id int, deadline time.Time) (*pendingLock, error) {
	db, err := electionOpenIndependent(srv)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		cancel()
		db.Close()
		return nil, err
	}
	var got int
	var thread int64
	if err := tx.QueryRowContext(ctx, "SELECT id, PS_CURRENT_THREAD_ID() FROM "+schema+".pend WHERE id=? FOR SHARE", id).Scan(&got, &thread); err != nil {
		tx.Rollback()
		cancel()
		db.Close()
		return nil, err
	}
	l := &pendingLock{db: db, tx: tx, cancel: cancel, thread: thread, deadline: deadline, done: make(chan struct{})}
	go func() { <-ctx.Done(); l.finish() }()
	return l, nil
}

func (l *pendingLock) finish() {
	l.once.Do(func() {
		l.tx.Rollback() // sql.ErrTxDone when the deadline already rolled it back
		l.cancel()
		l.db.Close()
		close(l.done)
	})
}

// pendingBounded runs f and reports whether it returned within d; f keeps running when it did not.
func pendingBounded(f func(), d time.Duration) bool {
	done := make(chan struct{})
	go func() { defer close(done); f() }()
	select {
	case <-done:
		return true
	case <-time.After(d):
		return false
	}
}

// Release rolls the lock back through its own transaction and session; idempotent. The rollback and the close of the session
// run beside the caller, which waits 10 s at most (a hung connection must not hang the test): false when it was not confirmed,
// the transaction is then still bound to its hold deadline.
func (l *pendingLock) Release() bool {
	return pendingBounded(l.finish, 10*time.Second)
}

// ---- the observer of B: its own session, never repman's objects ----

const pendingSampleSQL = "SELECT DATE_FORMAT(NOW(6),'%Y-%m-%d %H:%i:%s.%f'), @@global.read_only, @@global.super_read_only, GTID_SUBSET(?, @@global.gtid_executed), " +
	"(SELECT COUNT(*) FROM performance_schema.data_lock_waits w JOIN performance_schema.replication_applier_status_by_worker a ON a.THREAD_ID = w.REQUESTING_THREAD_ID WHERE w.BLOCKING_THREAD_ID = ? AND a.APPLYING_TRANSACTION = ?)"

// pendingBlockedSQL is the specific wait: the worker applying T1 waits for the test-owned lock's thread.
const pendingBlockedSQL = "SELECT COUNT(*) FROM performance_schema.data_lock_waits w JOIN performance_schema.replication_applier_status_by_worker a ON a.THREAD_ID = w.REQUESTING_THREAD_ID WHERE w.BLOCKING_THREAD_ID = ? AND a.APPLYING_TRANSACTION = ?"

type pendingSampler struct {
	db     *sql.DB
	cancel context.CancelFunc
	done   chan struct{}
	once   sync.Once
	mu     sync.Mutex
	out    []pendingSample
}

func startPendingSampler(srv *cluster.ServerMonitor, target string, holderThread int64, t1 string) (*pendingSampler, error) {
	db, err := electionOpenIndependent(srv)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &pendingSampler{db: db, cancel: cancel, done: make(chan struct{})}
	go s.run(ctx, target, holderThread, t1)
	return s, nil
}

func (s *pendingSampler) run(ctx context.Context, target string, thread int64, t1 string) {
	defer close(s.done)
	ticker := time.NewTicker(pendingSampleEvery)
	defer ticker.Stop()
	source, behind := "", ""
	for i := 0; ; i++ {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		qctx, qcancel := context.WithTimeout(ctx, 2*time.Second)
		x := pendingSample{At: time.Now()}
		var applied int
		if err := s.db.QueryRowContext(qctx, pendingSampleSQL, target, thread, t1).Scan(&x.Now6, &x.ReadOnly, &x.SuperRO, &applied, &x.Blocked); err == nil {
			x.Applied = applied == 1
			if i%5 == 0 {
				source, behind = pendingReplicaStatus(qctx, s.db)
			}
			x.Source, x.Behind = source, behind
			s.mu.Lock()
			if len(s.out) < pendingMaxSamples {
				s.out = append(s.out, x)
			}
			s.mu.Unlock()
		}
		qcancel()
	}
}

// pendingReplicaStatus reads Source_Host and Seconds_Behind_Source of the observed server through the observer's session
// ("" when the server has no replication channel, as B after its promotion).
func pendingReplicaStatus(ctx context.Context, db *sql.DB) (source, behind string) {
	for _, q := range []string{"SHOW REPLICA STATUS", "SHOW SLAVE STATUS"} {
		rows, err := db.QueryContext(ctx, q)
		if err != nil {
			continue
		}
		cols, _ := rows.Columns()
		if rows.Next() {
			vals := make([]sql.RawBytes, len(cols))
			ptrs := make([]interface{}, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if rows.Scan(ptrs...) == nil {
				for i, c := range cols {
					switch c {
					case "Source_Host", "Master_Host":
						source = string(vals[i])
					case "Seconds_Behind_Source", "Seconds_Behind_Master":
						behind = string(vals[i])
					}
				}
			}
		}
		rows.Close()
		return source, behind
	}
	return "", ""
}

func (s *pendingSampler) Samples() []pendingSample {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]pendingSample(nil), s.out...)
}

// Stop ends the observer (bounded) and closes its session; idempotent.
func (s *pendingSampler) Stop() {
	s.once.Do(func() {
		s.cancel()
		select {
		case <-s.done:
		case <-time.After(5 * time.Second):
		}
		s.db.Close()
	})
}

// pendingWaitUntil polls cond until it is true (the time it was seen) or `until` passes (the zero time).
func pendingWaitUntil(until time.Time, cond func() bool) time.Time {
	for {
		if cond() {
			return time.Now()
		}
		if time.Now().After(until) {
			return time.Time{}
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func pendingSummary(s []pendingSample) string {
	if len(s) == 0 {
		return "no sample"
	}
	var blocked, applied, writable, lastRO, maxBehind string
	max := -1
	for _, x := range s {
		if blocked == "" && x.Blocked > 0 {
			blocked = x.Now6
		}
		if applied == "" && x.Applied {
			applied = x.Now6
		}
		if writable == "" && x.ReadOnly == 0 {
			writable = x.Now6
		}
		if x.ReadOnly == 1 {
			lastRO = x.Now6
		}
		if n, err := strconv.Atoi(x.Behind); err == nil && n > max {
			max, maxBehind = n, x.Behind
		}
	}
	return fmt.Sprintf("%d samples every %s (an observation, not a continuous proof), B's own clock: first blocked %s, target applied %s, last read-only %s, first writable %s, max Seconds_Behind_Source %s",
		len(s), pendingSampleEvery, blocked, applied, lastRO, writable, maxBehind)
}

// ---- the scenario ----

// inconclusive records an unestablished precondition or transition: a SKIP, never a PASS (and never a control).
func (r *electionRun) inconclusive(step, format string, args ...interface{}) {
	reason := fmt.Sprintf("INCONCLUSIVE %s: %s", step, fmt.Sprintf(format, args...))
	r.skipped = append(r.skipped, reason)
	r.logf("%s", reason)
}

// electionGTIDContains is GTID_SUBSET(sub, super) evaluated by the server (exact containment, no parsing here).
func electionGTIDContains(srv *cluster.ServerMonitor, sub, super string) (bool, error) {
	v, err := electionQuery(srv, "SELECT GTID_SUBSET(?, ?)", sub, super)
	return v == "1", err
}

// tableDigest is a deterministic digest of the rows of the scenario's tables on one server.
func (r *electionRun) tableDigest(srv *cluster.ServerMonitor) (string, error) {
	return electionQuery(srv, "SELECT MD5(CONCAT_WS('|', (SELECT IFNULL(GROUP_CONCAT(CONCAT(id,':',tag) ORDER BY id),'') FROM "+r.schema+".marker), (SELECT IFNULL(GROUP_CONCAT(CONCAT(id,':',v) ORDER BY id),'') FROM "+r.schema+".pend)))")
}

func (r *electionRun) scenarioPendingCatchUp() {
	cl := r.cl
	master := cl.GetMaster()
	a, b := r.candidates()
	r.logf("PC: primary %s, preferred A %s (executed ahead, receiver stopped), B %s (received the most, pending relay log)", master.URL, a.URL, b.URL)
	cl.SetRplChecks(true)
	cl.SetPrefMaster(a.URL)
	time.Sleep(2 * time.Second)
	// the preamble of run() turned the false-positive heartbeat wait off; the runner restores the configuration after the test
	if !r.check("PC-preamble", !cl.GetConf().CheckFalsePositiveHeartbeat && cl.GetConf().RplChecks, "failover-falsepositive-heartbeat=%t (off expected) check-replication-state=%t (on expected)", cl.GetConf().CheckFalsePositiveHeartbeat, cl.GetConf().RplChecks) {
		return
	}

	// the time budget, from the configuration as it is (not changed)
	lw, err := electionQuery(b, "SELECT @@global.innodb_lock_wait_timeout")
	lockWait, aerr := strconv.Atoi(lw)
	if err != nil || aerr != nil {
		r.inconclusive("PC-budget", "innodb_lock_wait_timeout of B unreadable (%q, %v, %v)", lw, err, aerr)
		return
	}
	bound, note, ok := pendingHoldBound(cl.GetConf().FailMaxDelay, time.Duration(lockWait)*time.Second)
	if !ok {
		r.inconclusive("PC-budget", "%s", note)
		return
	}
	r.logf("PC: %s: the test lock may be held %s from the moment it is taken", note, bound)

	// the same managed channel and source, from the replication plugin objects, before any change
	la, lb := a.ReplicationLink(), b.ReplicationLink()
	srcOK := func(l cluster.Replication) bool {
		s := l.SourceServer().Server
		return s != nil && s.URL == master.URL
	}
	if !(la.Name() == lb.Name() && srcOK(la) && srcOK(lb)) {
		r.inconclusive("PC-channel", "A and B do not follow the primary %s on the same channel (A %q, B %q)", master.URL, la.Name(), lb.Name())
		return
	}
	r.logf("PC: A and B follow %s on the managed channel %q", master.URL, lb.Name())

	// the scenario's own table, with the row the test lock will cover
	if err := electionExec(master, "CREATE TABLE "+r.schema+".pend (id INT PRIMARY KEY, v VARCHAR(64)) ENGINE=InnoDB"); err != nil {
		r.check("PC-setup", false, "create pend: %s", err)
		return
	}
	if err := electionExec(master, "INSERT INTO "+r.schema+".pend VALUES (1,'init'),(2,'init'),(3,'init')"); err != nil {
		r.check("PC-setup", false, "insert pend: %s", err)
		return
	}
	if !r.syncAll(master, "PC-pend") {
		return
	}

	// preflight of the lock on B itself: it is granted under the existing read-only settings, changes no GTID state and is released
	// (B's gtid_executed is compared before and after, not searched for B's own uuid: after an earlier run B holds its own transactions)
	const roSQL = "SELECT CONCAT(@@global.read_only,'/',@@global.super_read_only)"
	gtid0, ge0 := electionGTIDExecuted(b)
	ro0, re0 := electionQuery(b, roSQL)
	if ge0 != nil || re0 != nil || gtid0 == "" || ro0 == "" {
		r.inconclusive("PC-lock-probe", "B's GTID or read-only state is not readable before the probe: gtid_executed %q (err=%v), read_only/super_read_only %q (err=%v)", gtid0, ge0, ro0, re0)
		return
	}
	probe, perr := holdPendingLock(b, r.schema, 1, time.Now().Add(electionSQLTimeout))
	if perr != nil {
		r.inconclusive("PC-lock-probe", "the row lock cannot be taken on B: %v", perr)
		return
	}
	held, herr := electionQuery(b, "SELECT COUNT(*) FROM performance_schema.data_locks WHERE OBJECT_SCHEMA=? AND OBJECT_NAME='pend' AND LOCK_TYPE='RECORD' AND LOCK_MODE LIKE 'S%' AND LOCK_STATUS='GRANTED' AND THREAD_ID=?", r.schema, probe.thread)
	probe.Release()
	gone, gerr := electionQuery(b, "SELECT COUNT(*) FROM performance_schema.data_locks WHERE OBJECT_SCHEMA=? AND THREAD_ID=?", r.schema, probe.thread)
	gtid1, ge1 := electionGTIDExecuted(b)
	ro1, re1 := electionQuery(b, roSQL)
	if herr != nil || gerr != nil || held == "0" || held == "" || gone != "0" {
		r.inconclusive("PC-lock-probe", "the probe lock was not seen granted then released on B (granted=%q err=%v, after release=%q err=%v)", held, herr, gone, gerr)
		return
	}
	if ge1 != nil || re1 != nil || gtid1 == "" || ro1 == "" {
		r.inconclusive("PC-lock-probe", "B's GTID or read-only state is not readable after the probe: gtid_executed %q (err=%v), read_only/super_read_only %q (err=%v)", gtid1, ge1, ro1, re1)
		return
	}
	if !r.check("PC-lock-probe", gtid0 == gtid1 && ro0 == ro1, "the lock probe on B changed nothing: gtid_executed %q -> %q, read_only/super_read_only %s -> %s", gtid0, gtid1, ro0, ro1) {
		return
	}

	// the test-owned lock: dedicated transaction, hard deadline; released on every exit path
	deadline := time.Now().Add(bound)
	lock, lerr := holdPendingLock(b, r.schema, 1, deadline)
	if lerr != nil {
		r.inconclusive("PC-lock", "the row lock cannot be taken on B: %v", lerr)
		return
	}
	defer lock.Release()
	r.logf("PC: test lock held on B (holder thread %d), deadline %s", lock.thread, deadline.Format("15:04:05.000"))

	// T1: the conflicting transaction on P, and the proof that B's applier is blocked ON IT by THIS lock
	before, berr := electionGTIDExecuted(master) // the primary's executed set before T1: the scenario's own transactions are what follows it
	if berr != nil || before == "" {
		r.inconclusive("PC-premise", "the primary's executed set before T1 is unreadable (%q err=%v)", before, berr)
		return
	}
	if err := electionExec(master, "UPDATE "+r.schema+".pend SET v='T1' WHERE id=1"); err != nil {
		r.check("PC-premise", false, "conflicting update on P: %s", err)
		return
	}
	t1, _ := electionQuery(master, "SELECT GTID_SUBTRACT(@@global.gtid_executed, ?)", before)
	if !electionWait(6, func() bool {
		n, err := electionQuery(b, pendingBlockedSQL, lock.thread, t1)
		return err == nil && n != "" && n != "0"
	}) {
		r.inconclusive("PC-blocked", "no wait of the worker applying %s on the holder thread %d on B within 6 s", t1, lock.thread)
		return
	}
	r.logf("PC: B's applier is blocked: the worker applying %s waits for the lock of thread %d", t1, lock.thread)

	// T2..T4: A executes them (B is blocked behind T1), then A's receiver stops (the lab mechanism of the F scenario)
	for _, tag := range []string{"t2", "t3", "t4"} {
		if !r.insert(master, tag) {
			r.check("PC-premise", false, "insert %s", tag)
			return
		}
	}
	aTarget, _ := electionGTIDExecuted(master)
	if !electionWait(electionSyncWait, func() bool { return electionSubset(a, aTarget) }) {
		r.inconclusive("PC-premise", "A did not execute %s", aTarget)
		return
	}
	if _, err := a.ReplicationLink().StopCopyEvents(cluster.LinkByTest); err != nil {
		r.check("PC-premise", false, "stop I/O thread of A: %s", err)
		return
	}
	if !electionWait(electionSyncWait, func() bool { return r.ioStopSQLRunning(a) }) {
		r.inconclusive("PC-premise", "A's receiver is not seen stopped with its applier running")
		return
	}

	// T5..T8: only B receives them
	for _, tag := range []string{"t5", "t6", "t7", "t8"} {
		if !r.insert(master, tag) {
			r.check("PC-premise", false, "insert %s", tag)
			return
		}
	}
	want, werr := electionGTIDExecuted(master) // the full target: the final consistency checks compare it
	digest, derr := r.tableDigest(master)
	if werr != nil || want == "" || derr != nil {
		r.inconclusive("PC-premise", "the primary's executed set or digest is unreadable (%q err=%v, digest err=%v)", want, werr, derr)
		return
	}
	// the transactions the scenario generated, T1 to T8: GTID_SUBTRACT(target, before). The receipt assertions are about this
	// delta, not about the primary's whole executed history
	delta, deltaErr := electionQuery(master, "SELECT GTID_SUBTRACT(?, ?)", want, before)
	if deltaErr != nil || delta == "" {
		r.inconclusive("PC-premise", "the scenario's transaction delta, %q minus %q, is unreadable or empty (%q err=%v)", want, before, delta, deltaErr)
		return
	}
	// B received the scenario's delta COMPLETELY: what is still missing, GTID_SUBTRACT of the delta and the set B received, is empty
	// and nothing is being queued (no position of the primary is compared: it moves with every write)
	var missing, queueing string
	received := func() bool {
		rs, rerr := electionQuery(b, "SELECT RECEIVED_TRANSACTION_SET FROM performance_schema.replication_connection_status WHERE CHANNEL_NAME=?", lb.Name())
		q, qerr := electionQuery(b, "SELECT QUEUEING_TRANSACTION FROM performance_schema.replication_connection_status WHERE CHANNEL_NAME=?", lb.Name())
		d, derr := electionQuery(b, "SELECT IFNULL(GTID_SUBTRACT(?, ?), 'NULL')", delta, rs)
		missing, queueing = d, q
		return rerr == nil && qerr == nil && derr == nil && d == "" && q == ""
	}
	if !electionWait(10, received) {
		r.inconclusive("PC-received", "B did not receive the scenario's delta %s completely: still missing %q, a transaction is being queued: %q", delta, missing, queueing)
		return
	}
	// exact containment, evaluated by the server, from the live statuses of A and B (before the failure)
	sa, _, ea := a.ReplicationLink().Status()
	sb, _, eb := b.ReplicationLink().Status()
	if ea != nil || eb != nil {
		r.inconclusive("PC-premise", "replication status unreadable (%v, %v)", ea, eb)
		return
	}
	aExec, aRet, bExec, bRet := sa.ExecutedGtidSet.String, sa.RetrievedGtidSet.String, sb.ExecutedGtidSet.String, sb.RetrievedGtidSet.String
	c1, e1 := electionGTIDContains(master, bExec, aExec) // B's executed set is inside A's
	c2, e2 := electionGTIDContains(master, aExec, bExec) // ... and A's is not inside B's
	c3, e3 := electionGTIDContains(master, delta, bRet)  // B received the whole delta
	c4, e4 := electionGTIDContains(master, delta, aRet)  // A did not
	c5, e5 := electionGTIDContains(master, delta, bExec) // B has NOT executed the delta: pending
	all := strings.Join([]string{aExec, bExec, aRet, bRet}, ",")
	c6, e6 := electionGTIDContains(master, all, want) // nothing but the primary's target in any set
	healthy := sb.SlaveIORunning.String == "Yes" && sb.SlaveSQLRunning.String == "Yes" && (sb.LastSQLErrno.String == "" || sb.LastSQLErrno.String == "0")
	for _, e := range []error{e1, e2, e3, e4, e5, e6} {
		if e != nil {
			r.inconclusive("PC-premise", "GTID containment unreadable: %v", e)
			return
		}
	}
	if !(c1 && !c2 && c3 && !c4 && !c5 && c6 && healthy) {
		r.inconclusive("PC-premise", "the received-versus-executed ordering is not established: A executed ⊃ B executed=%t/%t, B received the delta=%t, A did not=%t, B not executed the delta=%t, only the target's origin=%t, B applier healthy=%t (A executed %q retrieved %q; B executed %q retrieved %q; delta %q of target %q)", c1, !c2, c3, !c4, !c5, c6, healthy, aExec, aRet, bExec, bRet, delta, want)
		return
	}
	r.check("PC-premise", true, "A executed %s > B executed %s; B received the scenario's whole delta %s (target %s), A did not (retrieved %s); B's applier runs without error; same channel %q", aExec, bExec, delta, want, aRet, lb.Name())

	// the time budget again, now that the scenario is set up
	if left := time.Until(deadline); left < pendingFailoverNeed {
		r.inconclusive("PC-budget", "%s of the hold budget left before stopping the primary, %s needed (detection, election, observation)", left.Round(time.Millisecond), pendingFailoverNeed)
		return
	}
	smp, serr := startPendingSampler(b, want, lock.thread, t1)
	if serr != nil {
		r.inconclusive("PC-observer", "the observer session on B cannot be opened: %v", serr)
		return
	}
	defer smp.Stop()

	// the failover: the product's own, observed from a goroutine (WaitFailover also returns when its retry loop expires)
	ctr := cl.GetFailoverCtr()
	wg := new(sync.WaitGroup)
	wg.Add(1)
	go cl.WaitFailover(wg)
	failoverDone := make(chan struct{})
	go func() { wg.Wait(); close(failoverDone) }()
	tStop := time.Now()
	r.stop(master)
	// from the stop to the moment the failover is confirmed idle, every exit (a panic included) leaves the lab as it is: neither
	// the recovery nor the cleanup may touch a topology the failover is still changing
	r.abandon("the primary was stopped and the failover is not yet confirmed idle")
	r.logf("PC: primary stopped (SQL shutdown) in %s; %s of the hold budget left", time.Since(tStop).Round(time.Millisecond), time.Until(deadline).Round(time.Millisecond))

	// from here until the failover is idle, repman's objects are read only through the getters the other scenarios poll
	// (GetMaster, IsInFailover, GetFailoverCtr, the state machine's IsInState); B is read through the observer's own session.
	// ANY replica elected is observed: the election is judged below whoever it is, and the pending state of B apart from it.
	electedNow := func() string {
		if m := cl.GetMaster(); m != nil && m.URL != master.URL && cl.IsInFailover() {
			return m.URL
		}
		return ""
	}
	excluded := map[string]bool{} // the eligibility states of the election open for B, from the stop to one monitoring tick after the election
	noteExcluded := func() {
		for _, c := range pendingExcluded(cl.GetStateMachine().IsInState, b.URL) {
			excluded[c] = true
		}
	}
	electedAt := ""
	var tElected time.Time
	premiseHeld := true      // B still has the scenario's whole delta received at the election, read at once when another replica is elected
	observe := func() bool { // the first election, whoever it elects and whenever it happens: observed once
		if electedAt != "" {
			return true
		}
		noteExcluded()
		u := electedNow()
		if u == "" {
			return false
		}
		electedAt, tElected = u, time.Now()
		if u != b.URL {
			premiseHeld = received()
			r.logf("PC: %s is not B: B's complete receipt of the scenario's delta at the election: %t (still missing %q, queueing %q)", u, premiseHeld, missing, queueing)
		}
		return true
	}
	// until the hold deadline: the election, and the pending state of B when B is elected (an observation apart from the verdict)
	if !pendingWaitUntil(deadline, observe).IsZero() {
		r.logf("PC: %s elected by the failover in progress (%s after the primary's stop)", electedAt, tElected.Sub(tStop).Round(time.Millisecond))
		if electedAt == b.URL {
			electedB := func() bool { return electedNow() == b.URL }
			if time.Until(deadline) < pendingObserveFor {
				r.inconclusive("PC-pending", "only %s of the hold budget left at the election, %s needed to observe the pending state", time.Until(deadline).Round(time.Millisecond), pendingObserveFor)
			} else {
				time.Sleep(pendingObserveFor)
				ok, why := classifyPending(smp.Samples(), tElected, master.Host, pendingMinSamples)
				if ok && electedB() {
					r.check("PC-pending", true, "elected and pending: %s", why)
				} else {
					r.inconclusive("PC-pending", "the elected B was not observed pending: %s (still elected and in failover: %t)", why, electedB())
				}
			}
		}
	}
	if lock.Release() {
		r.logf("PC: the test lock is released (rolled back through its own transaction)")
	} else {
		r.errf("PC: the release of the test lock was not confirmed within 10 s; its transaction is bound to the hold deadline %s", deadline.Format("15:04:05.000"))
	}
	// the election is still observed after the lock is released, until the failover ends (bounded like its own waits): the verdict
	// on the election does not depend on the hold deadline, only the pending state does
	if electedAt == "" {
		pendingWaitUntil(time.Now().Add(time.Duration(electionSwitchWait)*time.Second), func() bool {
			select {
			case <-failoverDone:
				return true
			default:
			}
			return observe()
		})
		switch {
		case electedAt == "":
			r.inconclusive("PC-election", "no election was observed during the failover (failover counter %d -> %d, master %s)", ctr, cl.GetFailoverCtr(), urlOf(cl.GetMaster()))
		default:
			r.logf("PC: %s elected after the hold deadline (%s after the primary's stop)", electedAt, tElected.Sub(tStop).Round(time.Millisecond))
			if electedAt == b.URL {
				r.inconclusive("PC-pending", "B was elected only after the hold deadline: its pending state was not observed")
			}
		}
	}
	if electedAt != "" && electedAt != b.URL {
		// the eligibility states of the election appear in the state machine one monitoring tick later: read them for one tick
		pendingWaitUntil(tElected.Add(time.Duration(cl.GetConf().MonitoringTicker+1)*time.Second), func() bool { noteExcluded(); return false })
	}

	// the failover to its end, then independent verification; no recovery while it is active
	select {
	case <-failoverDone:
	case <-time.After(time.Duration(electionSwitchWait) * time.Second):
	}
	if pendingWaitUntil(time.Now().Add(30*time.Second), func() bool { return !cl.IsInFailover() }).IsZero() {
		// neither recover() nor the deferred cleanup() runs: no restart, no repoint, no write, no drop while the failover is active
		r.check("PC-failover-idle", false, "the failover is still active 30 s after WaitFailover: no recovery and no cleanup action is run, the lab is left for an explicit recovery")
		smp.Stop()
		r.abandon("the failover is still active 30 s after WaitFailover")
		return
	}
	r.resume() // the failover is idle: the recovery and the cleanup may run
	time.Sleep(500 * time.Millisecond)
	smp.Stop()
	samples := smp.Samples()
	r.logf("PC: evidence: %s", pendingSummary(samples))

	// The election verdict, independent of the pending state: the premise (B received the scenario's delta, A did not, B healthy) was
	// established before the failure; B's eligibility is what was OBSERVED (the eligibility states seen open for B from the stop to one
	// monitoring tick after the election, its replication delay from the stop to the election within failover-max-slave-delay), not
	// the evaluation the election made internally. Another replica elected although B was observed eligible is a FAIL, whenever the
	// election happens; an exclusion observed, or an election not observed, is INCONCLUSIVE with the evidence.
	nm := cl.GetMaster()
	var exList []string
	for _, c := range pendingExclusionCodes {
		if excluded[c] {
			exList = append(exList, c)
		}
	}
	behind, behindKnown := pendingMaxBehind(samples, tStop, tElected)
	switch verdict, why := classifyElection(urlOf(nm), electedAt, b.URL, premiseHeld, exList, behind, behindKnown, cl.GetConf().FailMaxDelay); verdict {
	case "PASS":
		r.check("PC-selection", true, "%s (the preferred A %s executed more)", why, a.URL)
	case "FAIL":
		r.check("PC-selection", false, "%s", why)
		return
	default:
		r.inconclusive("PC-selection", "%s", why)
		return
	}
	ro, _ := electionQuery(nm, "SELECT @@global.read_only")
	r.check("PC-promotion", cl.GetFailoverCtr() == ctr+1 && ro == "0" && master.IsFailed(), "failover counter %d->%d, read_only=%s on %s, old primary failed=%v", ctr, cl.GetFailoverCtr(), ro, nm.URL, master.IsFailed())
	switch verdict, why := classifyOrdering(samples); verdict {
	case "PASS":
		r.check("PC-ordering", true, "target applied before B became writable: %s", why)
	case "FAIL":
		r.check("PC-ordering", false, "%s", why)
	default:
		r.inconclusive("PC-ordering", "%s", why)
	}
	r.independentWrite("PC-writable", nm)
	r.check("PC-consistency", electionSubset(nm, want), "every transaction of the old primary (%s) is on the new primary %s", want, nm.URL)
	healthyA := electionWait(electionHealthWait, func() bool { return r.replicating(a, nm) })
	r.check("PC-replication", healthyA, "A %s replicates from the new primary %s", a.URL, nm.URL)
	if st, _, err := a.ReplicationLink().Status(); err == nil {
		r.check("PC-autoposition", st.AutoPosition == 1 && st.MasterHost.String == nm.Host, "A is repointed to %s by GTID auto-positioning (Auto_Position=%d, source %s)", nm.Host, st.AutoPosition, st.MasterHost.String)
	} else {
		r.check("PC-autoposition", false, "A's replication status: %s", err)
	}
	r.check("PC-delta-gtid", electionWait(electionHealthWait, func() bool { return electionSubset(a, want) }), "A executed the whole target %s", want)
	nA := -1
	electionWait(electionHealthWait, func() bool { nA, _ = r.count(a); return nA == r.rows })
	nNew, _ := r.count(nm)
	r.check("PC-rows", nNew == r.rows && nA == r.rows, "rows on the new primary=%d, on A=%d, committed=%d", nNew, nA, r.rows)
	dNew, e1d := r.tableDigest(nm)
	dA, e2d := r.tableDigest(a)
	r.check("PC-checksum", e1d == nil && e2d == nil && dNew == digest && dA == digest, "table digest on the old primary %s, the new primary %s (%v), A %s (%v)", digest, dNew, e1d, dA, e2d)
	if r.insert(nm, "post") {
		now, _ := electionGTIDExecuted(nm)
		r.check("PC-new-write", electionWait(electionHealthWait, func() bool { return electionSubset(a, now) }), "A executed the transaction written on the new primary after the promotion (%s)", now)
	} else {
		r.check("PC-new-write", false, "the write on the new primary %s after the promotion failed", nm.URL)
	}
	r.recover("PC")
}
