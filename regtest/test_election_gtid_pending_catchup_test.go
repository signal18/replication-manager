package regtest

import (
	"strings"
	"testing"
	"time"
)

// Pure functions of the pending relay-log catch-up scenario (no database, no mock): the lock and the observer, the applier, the
// election and the promotion are validated by the native regtest on real servers.

func TestPendingHoldBound(t *testing.T) {
	for _, c := range []struct {
		name     string
		delay    int64
		lockWait time.Duration
		want     time.Duration
		ok       bool
		note     string
	}{
		{"defaults: 30 s delay limit, 50 s lock wait", 30, 50 * time.Second, 25 * time.Second, true, "failover-max-slave-delay 30s"},
		{"delay limit disabled (-1): only the lock wait bounds the hold", -1, 50 * time.Second, 45 * time.Second, true, "disabled"},
		{"a larger delay limit is bounded by the lock wait", 300, 50 * time.Second, 45 * time.Second, true, "failover-max-slave-delay 300s"},
		{"delay limit 0: every delayed candidate is excluded", 0, 50 * time.Second, 0, false, "is 0"},
		{"another negative limit excludes every candidate", -5, 50 * time.Second, 0, false, "is -5"},
		{"a delay limit too small for the scenario", 15, 50 * time.Second, 0, false, "leaves 10s"},
		{"a lock wait too small for the scenario", 30, 20 * time.Second, 0, false, "innodb_lock_wait_timeout"},
		{"exactly the minimum is accepted", 22, 50 * time.Second, 17 * time.Second, true, "failover-max-slave-delay 22s"},
	} {
		got, note, ok := pendingHoldBound(c.delay, c.lockWait)
		if ok != c.ok || got != c.want || !strings.Contains(note, c.note) {
			t.Errorf("%s: pendingHoldBound(%d, %s) = %s, %q, %t; want %s, %q, %t", c.name, c.delay, c.lockWait, got, note, ok, c.want, c.note, c.ok)
		}
	}
}

func ps(ro int, applied bool, now string) pendingSample {
	return pendingSample{ReadOnly: ro, Applied: applied, Now6: now}
}

func TestClassifyOrdering(t *testing.T) {
	for _, c := range []struct {
		name string
		s    []pendingSample
		want string
	}{
		{"applied, then still read-only, then writable", []pendingSample{ps(1, false, "a"), ps(1, true, "b"), ps(1, true, "c"), ps(0, true, "d")}, "PASS"},
		{"writable with the target missing", []pendingSample{ps(1, false, "a"), ps(0, false, "b"), ps(0, true, "c")}, "FAIL"},
		{"a failure outweighs an earlier good ordering", []pendingSample{ps(1, true, "a"), ps(1, true, "b"), ps(0, false, "c")}, "FAIL"},
		{"application and promotion fell between two samples", []pendingSample{ps(1, false, "a"), ps(0, true, "b")}, "INCONCLUSIVE"},
		{"the target was never seen applied", []pendingSample{ps(1, false, "a"), ps(1, false, "b")}, "INCONCLUSIVE"},
		{"no sample at all", nil, "INCONCLUSIVE"},
		// the review of the ordering: a writable sample must be observed, and the proof (applied, then read-only again) precedes it
		{"never writable: the transition was not observed", []pendingSample{ps(1, true, "a"), ps(1, true, "b")}, "INCONCLUSIVE"},
		{"applied and read-only, never writable, after a pending one", []pendingSample{ps(1, false, "a"), ps(1, true, "b"), ps(1, true, "c")}, "INCONCLUSIVE"},
		{"read_only going back to 1 after a writable sample is not a proof", []pendingSample{ps(1, false, "a"), ps(0, true, "b"), ps(1, true, "c")}, "INCONCLUSIVE"},
		{"first applied sample is already writable", []pendingSample{ps(1, false, "a"), ps(0, true, "b"), ps(0, true, "c")}, "INCONCLUSIVE"},
		{"applied then writable with no read-only sample between", []pendingSample{ps(1, false, "a"), ps(1, true, "b"), ps(0, true, "c")}, "INCONCLUSIVE"},
		{"an earlier writable sample with the target missing is a failure whatever follows", []pendingSample{ps(1, false, "a"), ps(0, false, "b"), ps(1, true, "c"), ps(1, true, "d")}, "FAIL"},
		{"the shape of the accepted run: applied, read-only again, then the first writable", []pendingSample{ps(1, false, "s175"), ps(1, true, "s176"), ps(1, true, "s177"), ps(1, true, "s195"), ps(0, true, "s196"), ps(0, true, "s197")}, "PASS"},
	} {
		if got, why := classifyOrdering(c.s); got != c.want {
			t.Errorf("%s: classifyOrdering = %s (%s), want %s", c.name, got, why, c.want)
		}
	}
}

func TestClassifyPending(t *testing.T) {
	t0 := time.Now()
	mk := func(n int, mod func(i int, x *pendingSample)) []pendingSample {
		var s []pendingSample
		for i := 0; i < n; i++ {
			x := pendingSample{At: t0.Add(time.Duration(i) * 50 * time.Millisecond), ReadOnly: 1, Blocked: 1, Now6: "n", Source: "p"}
			if mod != nil {
				mod(i, &x)
			}
			s = append(s, x)
		}
		return s
	}
	for _, c := range []struct {
		name string
		s    []pendingSample
		ok   bool
	}{
		{"pending: read-only, not applied, blocked by the test lock, following the primary", mk(30, nil), true},
		{"too few samples", mk(5, nil), false},
		{"already applied", mk(30, func(i int, x *pendingSample) { x.Applied = i > 10 }), false},
		{"writable", mk(30, func(i int, x *pendingSample) { x.ReadOnly = 0 }), false},
		{"an unrelated wait is not the blocked transaction", mk(30, func(i int, x *pendingSample) { x.Blocked = 0 }), false},
		{"B follows another source", mk(30, func(i int, x *pendingSample) { x.Source = "other" }), false},
		{"B's source never observed", mk(30, func(i int, x *pendingSample) { x.Source = "" }), false},
		{"samples before the election do not count", mk(30, func(i int, x *pendingSample) { x.At = t0.Add(-time.Second) }), false},
	} {
		if ok, why := classifyPending(c.s, t0, "p", 20); ok != c.ok {
			t.Errorf("%s: classifyPending = %t (%s), want %t", c.name, ok, why, c.ok)
		}
	}
}

func TestClassifyElection(t *testing.T) {
	const a, b = "10.0.0.12:3306", "10.0.0.13:3306"
	for _, c := range []struct {
		name        string
		final, seen string
		premise     bool
		excluded    []string
		behind      int
		known       bool
		limit       int64
		want        string
	}{
		{"B is the primary", b, b, true, nil, 12, true, 30, "PASS"},
		{"B is the primary although the election was seen late", b, "", true, nil, 0, false, 30, "PASS"},
		{"B excluded by a delay over the limit is not elected: the product is right", a, a, true, nil, 31, true, 30, "INCONCLUSIVE"},
		{"B excluded by an eligibility state of the product", a, a, true, []string{"ERR00041"}, 12, true, 30, "INCONCLUSIVE"},
		{"A elected, B eligible, premise held: the wrong election", a, a, true, nil, 12, true, 30, "FAIL"},
		{"A elected, delay limit disabled, any delay: still the wrong election", a, a, true, nil, 600, true, -1, "FAIL"},
		{"A elected, the delay at exactly the limit is eligible", a, a, true, nil, 30, true, 30, "FAIL"},
		{"A elected, B's delay was never read: eligibility not established", a, a, true, nil, 0, false, 30, "INCONCLUSIVE"},
		{"A elected, B's receipt not confirmed at the election: premise not maintained", a, a, false, nil, 12, true, 30, "INCONCLUSIVE"},
		{"election not observed in time, A is the primary at the end", a, "", true, nil, 12, true, 30, "INCONCLUSIVE"},
		{"no primary at the end and no election observed", "<none>", "", true, nil, 0, false, 30, "INCONCLUSIVE"},
		{"B was elected but is not the primary at the end", a, b, true, nil, 12, true, 30, "FAIL"},
		// the election observed is judged by itself: B as the primary at the end does not hide an election of A
		{"A elected first, B the primary at the end, B eligible: the wrong election", b, a, true, nil, 12, true, 30, "FAIL"},
		{"A elected first, B the primary at the end, B excluded: the product is right", b, a, true, []string{"ERR00041"}, 12, true, 30, "INCONCLUSIVE"},
		{"A elected first, B the primary at the end, B's premise not confirmed", b, a, false, nil, 12, true, 30, "INCONCLUSIVE"},
	} {
		if got, why := classifyElection(c.final, c.seen, b, c.premise, c.excluded, c.behind, c.known, c.limit); got != c.want {
			t.Errorf("%s: classifyElection = %s (%s), want %s", c.name, got, why, c.want)
		}
	}
	// the FAIL names the elected replica and the evidence of B's eligibility; the INCONCLUSIVE one names the exclusion
	if _, why := classifyElection(a, a, b, true, nil, 12, true, 30); !strings.Contains(why, a) || !strings.Contains(why, "observed eligible") {
		t.Errorf("the FAIL does not carry its evidence: %q", why)
	}
	if _, why := classifyElection(a, a, b, true, []string{"ERR00041"}, 12, true, 30); !strings.Contains(why, "ERR00041") {
		t.Errorf("the INCONCLUSIVE does not name the exclusion: %q", why)
	}
}

func TestPendingExcluded(t *testing.T) {
	open := map[string]bool{"ERR00041@b:3306": true, "WARN0091@b:3306": true, "ERR00041@a:3306": true}
	got := pendingExcluded(func(k string) bool { return open[k] }, "b:3306")
	if strings.Join(got, ",") != "ERR00041,WARN0091" {
		t.Errorf("pendingExcluded = %v, want ERR00041 and WARN0091 (only B's)", got)
	}
	if got := pendingExcluded(func(string) bool { return false }, "b:3306"); len(got) != 0 {
		t.Errorf("no state open: %v", got)
	}
}

func TestPendingMaxBehind(t *testing.T) {
	t0 := time.Now()
	elected := t0.Add(5 * time.Second)
	s := []pendingSample{
		{At: t0.Add(-time.Second), Behind: "40"}, // before the stop
		{At: t0.Add(time.Second), Behind: "3"},
		{At: t0.Add(2 * time.Second), Behind: ""},     // not read
		{At: t0.Add(3 * time.Second), Behind: "NULL"}, // NULL: not a number
		{At: t0.Add(4 * time.Second), Behind: "12"},
		{At: t0.Add(5 * time.Second), Behind: "9"},
		{At: t0.Add(8 * time.Second), Behind: "75"}, // after the election: B repointed, its delay says nothing about its eligibility
	}
	if n, ok := pendingMaxBehind(s, t0, elected); !ok || n != 12 {
		t.Errorf("pendingMaxBehind = %d, %t; want 12, true (the highest from the stop to the election, not the spike after it)", n, ok)
	}
	if _, ok := pendingMaxBehind(s[2:4], t0, elected); ok {
		t.Errorf("no readable delay: must not be known")
	}
	if _, ok := pendingMaxBehind(nil, t0, elected); ok {
		t.Errorf("no sample: must not be known")
	}
}

func TestPendingBounded(t *testing.T) {
	if !pendingBounded(func() {}, time.Second) {
		t.Errorf("a quick function must report done")
	}
	block := make(chan struct{})
	start := time.Now()
	if pendingBounded(func() { <-block }, 50*time.Millisecond) {
		t.Errorf("a function that does not return must be reported as not done")
	}
	if time.Since(start) > 2*time.Second {
		t.Errorf("the wait is not bounded: %s", time.Since(start))
	}
	close(block)
}

// abandon: no recovery and no cleanup action may follow it (the cleanup checks the field before it touches the lab).
func TestElectionRunAbandon(t *testing.T) {
	r := &electionRun{}
	if r.abandoned != "" || r.recovered {
		t.Fatalf("a new run is not abandoned")
	}
	r.abandon("the failover is still active")
	if r.abandoned == "" || !r.recovered {
		t.Errorf("abandon must record its reason and stop the recovery: abandoned=%q recovered=%t", r.abandoned, r.recovered)
	}
	r.resume() // the failover was confirmed idle: the recovery and the cleanup run again
	if r.abandoned != "" || r.recovered {
		t.Errorf("resume must restore the normal recovery: abandoned=%q recovered=%t", r.abandoned, r.recovered)
	}
}
