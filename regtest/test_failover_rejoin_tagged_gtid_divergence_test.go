package regtest

import (
	"errors"
	"fmt"
	"hash/crc64"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/gtid"
	"github.com/signal18/replication-manager/utils/s18log"
)

// The test creates errant GTIDs and leaves a diverged cluster: it is named-only, out of the list ALL runs and out of testTargets
// (TestTargetsDeclared ties testTargets to that list), and the server dispatches it by name (a name that is not dispatched runs nothing
// and the runner would report a FAIL for no reason).
func TestTaggedRejoinRegistration(t *testing.T) {
	const named = "testFailoverRejoinTaggedGtidDivergence"
	if slices.Contains(tests, named) {
		t.Errorf("%s must be named-only, it is in the list ALL runs", named)
	}
	if _, ok := testTargets[named]; ok {
		t.Errorf("%s must not be in testTargets: a named-only test checks its own applicability", named)
	}
	src, err := os.ReadFile("../server/regtest.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(src), `test.Name == "`+named+`"`) || !strings.Contains(string(src), "regtest.TestFailoverRejoinTaggedGtidDivergence(cl, test.ConfigFile, &test)") {
		t.Errorf("server/regtest.go does not dispatch %s", named)
	}
}

const (
	u1, u2   = "10.0.0.1:3306", "10.0.0.1:33060"
	elected  = "10.0.0.2:3306"
	testName = "testFailoverRejoinTaggedGtidDivergence"
)

// the UUID and the boundary of the crash record of a validated run of this test (the product's own output)
const (
	runUUID     = "c6609cbe-f2c5-11f1-b586-3e560c4a07e9"
	runBoundary = "0-13033112786678307589-2,867824226186440879-13033112786678307589-2"
)

func testAt() rejoinAttempt {
	return rejoinAttempt{url: u1, elected: elected, ts: 1796706740, archive: "/data/rmg/crash-bin-20261208121220", boundary: "0-7-2,5-7-2", echo: testName}
}

// crashInfoLine is the "Crash info %+v" line of the rejoin, in the form the product writes it.
func crashInfoLine(at rejoinAttempt) string {
	return fmt.Sprintf("[general] Crash info &{URL:%s FailoverMasterLogFile:mysql-bin.000001 FailoverMasterLogPos:1432 NewMasterLogFile:mysql-bin.000001 NewMasterLogPos:1524 FailoverSemiSyncSlaveStatus:false FailoverSemiSyncMasterStatus:false FailoverIOGtid:0xc0001 FailoverIOGtidString:%s ElectedMasterURL:%s UnixTimestamp:%d Switchover:false DeltaArchive: DeltaDecoded: DeltaFlashbackDecoded: DeltaAnalyzed:true DeltaFlashable:true DeltaTransactions:0 DeltaRowEvents:5 DeltaDDL:0 DeltaStatementDML:0 DeltaGTIDs:[] RejoinResult: RejoinResultTs:0 ArchiveDir:%s RejoinMethod: Rearmed:false}",
		at.url, at.boundary, at.elected, at.ts, at.archive)
}

func attempt(at rejoinAttempt, mid ...string) []string {
	out := []string{"[general] Waiting Rejoin 3", "[general] Rejoin master incremental " + at.url, crashInfoLine(at)}
	return append(out, mid...)
}

func ended(url, result string) string { return "[general] Rejoin of " + url + " ended: " + result }

func TestClassifyRejoinBranch(t *testing.T) {
	at := testAt()
	syncMid := []string{"[general] Found same or lower GTID 0-7-2,5-7-7 and new elected master was " + at.boundary, "[general] Doing MySQL GTID switch of the old master"}
	aheadMid := []string{"[general] Rejoining node seq 7, master seq 2 on GTID domain 5 of server id 7", "[general] Failed to autojoin incremental to master " + u1, "[general] State transfer rejoin failed"}
	join := func(parts ...[]string) []string {
		var out []string
		for _, p := range parts {
			out = append(out, p...)
		}
		return out
	}
	echo := func(line string) string { return "[general] " + testName + ": EVIDENCE attempt: " + line }
	noise := []string{"[general] monitoring tick", "[general] Waiting failover end"}
	with := func(mod func(*rejoinAttempt)) rejoinAttempt { a := at; mod(&a); return a }
	other := with(func(a *rejoinAttempt) { a.url = u2 })
	okAhead := join(attempt(at, aheadMid...), []string{ended(u1, "no-rejoin-method")})
	earlierSync := join(attempt(at, syncMid...), []string{ended(u1, "success")})

	for _, c := range []struct {
		name   string
		lines  []string
		from   int // the number of lines captured before the restart
		branch string
		result string
		why    string // a part of the reason of an inconclusive reading: the case must reach ITS guard, not another
	}{
		{"synchronous rejoin", join(attempt(at, syncMid...), []string{ended(u1, "success")}), 0, "sync", "success", ""},
		{"synchronous rejoin of a delta-free node", join(attempt(at, syncMid...), []string{ended(u1, "no-divergence")}), 0, "sync", "no-divergence", ""},
		{"divergent path", okAhead, 0, "ahead", "no-rejoin-method", ""},
		{"divergent path, flashback verdict", join(attempt(at, aheadMid...), []string{ended(u1, "not-flashback-able")}), 0, "ahead", "not-flashback-able", ""},
		{"lines before the restart are only context", join(noise, okAhead), len(noise), "ahead", "no-rejoin-method", ""},
		{"a synchronous marker after the restart but before the attempt only", join([]string{"[general] Found same or lower GTID x"}, okAhead), 0, "ahead", "no-rejoin-method", ""},

		// R4: the attempt is the one of this restart, of this server and of this crash. (v1 read the LAST attempt of the server: superseded,
		// a second attempt after the restart is ambiguous now, it is not silently selected)
		{"two attempts after the restart", join(earlierSync, okAhead), 0, "inconclusive", "", "2 attempts of"},
		{"a complete attempt of the server before the restart", join(earlierSync, noise, okAhead), len(earlierSync) + len(noise), "inconclusive", "", "was observed before the restart"},
		{"the start of an attempt of the server before the restart", join(attempt(at), noise, okAhead), len(attempt(at)) + len(noise), "inconclusive", "", "was observed before the restart"},
		{"another server of a longer port", join(attempt(other, aheadMid...), []string{ended(u2, "no-rejoin-method")}), 0, "inconclusive", "", "was not observed"},
		{"the start of another server inside the attempt", join(attempt(at), []string{"[general] Rejoin master incremental " + u2}, aheadMid, []string{ended(u1, "no-rejoin-method")}), 0, "inconclusive", "no-rejoin-method", "second rejoin start"},
		{"no Crash info line", join([]string{"[general] Rejoin master incremental " + u1}, aheadMid, []string{ended(u1, "no-rejoin-method")}), 0, "inconclusive", "no-rejoin-method", "holds 0"},
		{"two Crash info lines", join(attempt(at), []string{crashInfoLine(at)}, aheadMid, []string{ended(u1, "no-rejoin-method")}), 0, "inconclusive", "no-rejoin-method", "holds 2"},
		{"the Crash info of another crash (time)", join(attempt(with(func(a *rejoinAttempt) { a.ts++ }), aheadMid...), []string{ended(u1, "no-rejoin-method")}), 0, "inconclusive", "no-rejoin-method", "UnixTimestamp:"},
		{"the Crash info of another crash (elected server)", join(attempt(with(func(a *rejoinAttempt) { a.elected = "10.0.0.3:3306" }), aheadMid...), []string{ended(u1, "no-rejoin-method")}), 0, "inconclusive", "no-rejoin-method", "ElectedMasterURL:"},
		{"the Crash info of another crash (boundary)", join(attempt(with(func(a *rejoinAttempt) { a.boundary = "0-7-2,5-7-3" }), aheadMid...), []string{ended(u1, "no-rejoin-method")}), 0, "inconclusive", "no-rejoin-method", "FailoverIOGtidString:"},
		{"the Crash info of another crash (archive)", join(attempt(with(func(a *rejoinAttempt) { a.archive = "/data/rmg/crash-bin-other" }), aheadMid...), []string{ended(u1, "no-rejoin-method")}), 0, "inconclusive", "no-rejoin-method", "ArchiveDir:"},
		{"the Crash info of another server", join([]string{"[general] Rejoin master incremental " + u1, crashInfoLine(other)}, aheadMid, []string{ended(u1, "no-rejoin-method")}), 0, "inconclusive", "no-rejoin-method", "Crash info &{URL:"},
		{"the synchronous entry prints another boundary", join(attempt(at, "[general] Found same or lower GTID 0-7-2,5-7-7 and new elected master was 0-7-2,5-7-3"), []string{ended(u1, "success")}), 0, "inconclusive", "success", "does not print the boundary"},
		{"the comparator read a boundary without the server", join(attempt(at, "[general] Cascading failover, found empty GTID, forcing full state transfer"), aheadMid, []string{ended(u1, "no-rejoin-method")}), 0, "inconclusive", "no-rejoin-method", "boundary without the returning server"},

		// the lines the test wrote itself quote the markers: they are not the product
		{"only the test's own echo of an attempt", []string{echo("[general] Rejoin master incremental " + u1), echo(crashInfoLine(at)), echo(aheadMid[1]), echo(ended(u1, "no-rejoin-method"))}, 0, "inconclusive", "", "was not observed"},
		{"an echo of the end does not end the attempt", join(attempt(at, aheadMid...), []string{echo(ended(u1, "success"))}), 0, "inconclusive", "", "its end was not observed"},
		{"an echo of the failure does not make a synchronous attempt contradictory", join(attempt(at, syncMid...), []string{echo(aheadMid[1]), ended(u1, "success")}), 0, "sync", "success", ""},
		{"an echo of an attempt before the restart is not an earlier attempt", join([]string{echo("[general] Rejoin master incremental " + u1), echo(ended(u1, "success"))}, okAhead), 2, "ahead", "no-rejoin-method", ""},

		{"the end is not observed", attempt(at, aheadMid...), 0, "inconclusive", "", "its end was not observed"},
		{"the start is not observed", join(aheadMid, []string{ended(u1, "no-rejoin-method")}), 0, "inconclusive", "", "was not observed"},
		{"both markers", join(attempt(at, append(append([]string{}, syncMid...), aheadMid...)...), []string{ended(u1, "failed")}), 0, "inconclusive", "failed", "both the synchronous entry"},
		{"neither marker", join(attempt(at, "[general] Rejoined GTID sequence 2 from server id 7"), []string{ended(u1, "success")}), 0, "inconclusive", "success", "neither the synchronous entry"},
		{"no lines", nil, 0, "inconclusive", "", "was not observed"},
	} {
		rd := classifyRejoinBranch(c.lines, c.from, at)
		if rd.branch != c.branch || rd.result != c.result {
			t.Errorf("%s: branch %q result %q (%s), want %q %q", c.name, rd.branch, rd.result, rd.why, c.branch, c.result)
		}
		if c.branch == "inconclusive" && (c.why == "" || !strings.Contains(rd.why, c.why)) {
			t.Errorf("%s: reason %q does not hold %q: the case must reach its own guard", c.name, rd.why, c.why)
		}
		if rd.branch != "inconclusive" {
			if !rejoinResultFits(rd.branch, rd.result) {
				t.Errorf("%s: the result %q does not fit the branch %q", c.name, rd.result, rd.branch)
			}
			if len(rd.window) == 0 || !strings.HasSuffix(rd.window[0], "Rejoin master incremental "+u1) || !strings.Contains(rd.window[len(rd.window)-1], " ended: ") {
				t.Errorf("%s: the window is not the attempt from its start line to its end line: %v", c.name, rd.window)
			}
		}
	}
	// a crash record without an archive is tied by its other fields
	noArchive := with(func(a *rejoinAttempt) { a.archive = "" })
	if rd := classifyRejoinBranch(okAhead, 0, noArchive); rd.branch != "ahead" {
		t.Errorf("a crash record without an archive: %q (%s)", rd.branch, rd.why)
	}
	// the synchronous branch is a re-attached server, never a failed rejoin, and the divergent one the opposite
	for _, c := range []struct {
		branch, result string
		want           bool
	}{
		{"sync", "success", true}, {"sync", "no-divergence", true}, {"sync", "no-rejoin-method", false}, {"sync", "recovered", false},
		{"ahead", "no-rejoin-method", true}, {"ahead", "failed", true}, {"ahead", "success", false}, {"ahead", "recovered", false}, {"inconclusive", "success", false},
	} {
		if got := rejoinResultFits(c.branch, c.result); got != c.want {
			t.Errorf("rejoinResultFits(%q, %q) = %t, want %t", c.branch, c.result, got, c.want)
		}
	}
}

func TestGtidIntervals(t *testing.T) {
	const u = "3e11fa47-71ca-4123-9e33-c80aa9429562"
	set := u + ":1-22:tag_alpha:1-10:tag_beta:1-12,aaaaaaaa-0000-0000-0000-000000000001:1-3"
	for _, c := range []struct{ tag, want string }{{"", "1-22"}, {"tag_alpha", "1-10"}, {"tag_beta", "1-12"}, {"tag_gamma", ""}} {
		if got := gtidIntervals(set, u, c.tag); got != c.want {
			t.Errorf("tag %q: %q, want %q", c.tag, got, c.want)
		}
	}
	if got := gtidIntervals(set, "aaaaaaaa-0000-0000-0000-000000000001", ""); got != "1-3" {
		t.Errorf("another uuid: %q", got)
	}
	if got := gtidIntervals(strings.ToUpper(set), u, "TAG_ALPHA"); got != "1-10" {
		t.Errorf("upper case text: %q", got)
	}
	// a tag only: the untagged identity of that UUID is absent
	if got := gtidIntervals(u+":tag_alpha:1-10", u, ""); got != "" {
		t.Errorf("tag only, untagged: %q", got)
	}
	// several untagged intervals and a newline, as the server prints a long set
	if got := gtidIntervals(u+":1-3:5-9:tag_alpha:2\n,bbbbbbbb-0000-0000-0000-000000000002:1", u, ""); got != "1-3:5-9" {
		t.Errorf("two intervals: %q", got)
	}
	for in, want := range map[string]int{"1-5": 5, "7": 1, "": -1, "1-5:7": -1, "a": -1, "5-1": -1} {
		if got := gtidTransactions(in); got != want {
			t.Errorf("gtidTransactions(%q) = %d, want %d", in, got, want)
		}
	}
	for _, c := range []struct {
		in     string
		lo, hi uint64
		ok     bool
	}{
		{"1-2", 1, 2, true}, {"7", 7, 7, true}, {"1-3:5-9", 1, 9, true}, {"", 0, 0, false}, {"a-3", 0, 0, false}, {"1-", 0, 0, false}, {"9-3", 0, 0, false}, {"1-3:x", 0, 0, false},
	} {
		if lo, hi, ok := intervalBounds(c.in); lo != c.lo || hi != c.hi || ok != c.ok {
			t.Errorf("intervalBounds(%q) = %d %d %t, want %d %d %t", c.in, lo, hi, ok, c.lo, c.hi, c.ok)
		}
	}
}

func TestTaggedTailOnly(t *testing.T) {
	const u = "3e11fa47-71ca-4123-9e33-c80aa9429562"
	for _, c := range []struct {
		delta string
		want  bool
	}{
		{u + ":rm_issue_2498:3-7", true},
		{strings.ToUpper(u) + ":rm_issue_2498:3-7", true},
		{u + ":rm_issue_2498:3-6", false},                                        // four transactions
		{u + ":rm_issue_2498:3-7:9", false},                                      // a gap: not one interval
		{u + ":8:rm_issue_2498:3-7", false},                                      // an untagged transaction too
		{u + ":other:3-7", false},                                                // another tag
		{u + ":rm_issue_2498:3-7,aaaaaaaa-0000-0000-0000-000000000001:1", false}, // another UUID
		{"", false},
	} {
		if got, why := taggedTailOnly(c.delta, u, "rm_issue_2498", 5); got != c.want {
			t.Errorf("%q: %t (%s), want %t", c.delta, got, why, c.want)
		}
	}
}

// R2: the boundary a failover recorded must be the one the scenario needs. runUUID and runBoundary are the identity of the UUID and of the
// tag and the endpoints of the history in the crash record of a validated run (the product's own output).
func TestBoundaryProblem(t *testing.T) {
	crc := crc64.MakeTable(crc64.ECMA)
	const (
		tag     = "rm_issue_2498"
		history = runUUID + ":1-2:" + tag + ":1-2" // the executed set of the three servers before the tail
		tail    = runUUID + ":" + tag + ":3-7"
		server  = 13033112786678307589
		dom     = 867824226186440879
	)
	// the GTID abstraction of the product reads the history the way the record of a real run was written
	if got := gtid.NewMySQLList(strings.ToUpper(history), crc).Sprint(); got != runBoundary {
		t.Fatalf("the GTID abstraction reads the history %q as %s, the record of a real run holds %s", history, got, runBoundary)
	}
	// the lists are built field by field: gtid.NewList reads the 32-bit identities of MariaDB, a MySQL record holds CRC-64 ones
	list := func(entries ...gtid.Gtid) *gtid.List { l := gtid.List(entries); return &l }
	g := func(domain, srv, seq uint64) gtid.Gtid { return gtid.Gtid{DomainID: domain, ServerID: srv, SeqNo: seq} }
	for _, c := range []struct {
		name     string
		recorded *gtid.List
		history  string
		tail     string
		problem  string // a part of the reason, "" when the boundary serves the scenario
	}{
		{"the record of a real run", list(g(0, server, 2), g(dom, server, 2)), history, tail, ""},
		{"the identities in the other order", list(g(dom, server, 2), g(0, server, 2)), history, tail, ""},
		{"another UUID beside it", list(g(0, 5, 9), g(0, server, 2), g(dom, server, 2)), history, tail, ""},
		{"no list", nil, history, tail, "no GTID boundary"},
		{"an empty list", list(), history, tail, "no GTID boundary"},
		{"the UUID is absent (read as a cascading failover)", list(g(0, 5, 9)), history, tail, "absent from the recorded boundary"},
		{"the untagged identity is missing", list(g(dom, server, 2)), history, tail, "0 untagged identities"},
		{"the untagged identity is not positive", list(g(0, server, 0), g(dom, server, 2)), history, tail, "not positive"},
		{"the untagged identity is twice there", list(g(0, server, 2), g(0, server, 2), g(dom, server, 2)), history, tail, "2 untagged identities"},
		{"the tagged identity is missing", list(g(0, server, 2)), history, tail, "0 identities of the tag"},
		{"the tagged identity is twice there", list(g(0, server, 2), g(dom, server, 2), g(dom, server, 2)), history, tail, "2 identities of the tag"},
		{"the untagged endpoint differs from the history", list(g(0, server, 3), g(dom, server, 2)), history, tail, "untagged endpoint"},
		{"the tagged endpoint differs from the history", list(g(0, server, 2), g(dom, server, 1)), history, tail, "endpoint of the tag"},
		{"the tagged endpoint reaches into the tail", list(g(0, server, 2), g(dom, server, 7)), history, tail, "endpoint of the tag"},
		{"another tag of the UUID only", list(g(0, server, 2), g(dom+1, server, 2)), history, tail, "0 identities of the tag"},
		{"the history has no tagged interval", list(g(0, server, 2), g(dom, server, 2)), runUUID + ":1-2", tail, "do not give"},
		{"the history has no untagged interval", list(g(0, server, 2), g(dom, server, 2)), runUUID + ":" + tag + ":1-2", tail, "do not give"},
		{"the tail does not start after the history", list(g(0, server, 2), g(dom, server, 2)), history, runUUID + ":" + tag + ":2-7", "do not give"},
		{"a tail of another tag", list(g(0, server, 2), g(dom, server, 2)), history, runUUID + ":other:3-7", "do not give"},
	} {
		got := boundaryProblem(c.recorded, c.history, c.tail, runUUID, tag, crc)
		switch {
		case c.problem == "" && got != "":
			t.Errorf("%s: refused: %s", c.name, got)
		case c.problem != "" && !strings.Contains(got, c.problem):
			t.Errorf("%s: problem %q, want one holding %q", c.name, got, c.problem)
		}
	}
}

// R1: the new primary holds none of the tail only on the answer "none" of queries that succeeded.
func TestTailLostVerdict(t *testing.T) {
	const tail = "u:t:3-7"
	boom := errors.New("connection reset")
	for _, c := range []struct {
		held, want string
		err        error
		tail       string
	}{
		{"none", "pass", nil, tail},
		{"all", "fail", nil, tail},
		{"some", "fail", nil, tail}, // a part of the tail is as much a failure as all of it
		{"none", "inconclusive", boom, tail},
		{"", "inconclusive", boom, tail},
		{"all", "inconclusive", boom, tail},
		{"none", "inconclusive", nil, ""}, // a tail that was never established proves nothing
		{"", "inconclusive", nil, tail},
		{"unexpected", "inconclusive", nil, tail},
	} {
		if got := tailLostVerdict(c.held, c.err, c.tail); got != c.want {
			t.Errorf("tailLostVerdict(%q, %v, %q) = %s, want %s", c.held, c.err, c.tail, got, c.want)
		}
	}
}

// the operator's declaration of the disposable clusters: an exact name in a comma-separated list, never a part of one
func TestDisposableClusterListed(t *testing.T) {
	for _, c := range []struct {
		list, name string
		want       bool
	}{
		{"rmg", "rmg", true}, {"a, rmg ,b", "rmg", true}, {"", "rmg", false}, {"rmg2", "rmg", false}, {"rm", "rmg", false}, {"a,b", "rmg", false}, {",,", "", false}, {"RMG", "rmg", false},
		{"*", "rmg", false}, {"rm*,r?g", "rmg", false}, // no wildcard
	} {
		if got := disposableClusterListed(c.list, c.name); got != c.want {
			t.Errorf("disposableClusterListed(%q, %q) = %t, want %t", c.list, c.name, got, c.want)
		}
	}
}

// outcome is what the runner sees of a finished run: a FAIL is a false return, a SKIP a SkipReason, else a PASS.
func outcome(r *taggedRejoinRun) string {
	ok := r.finish(len(r.failed) == 0)
	switch {
	case !ok:
		return "FAIL"
	case r.test.SkipReason != "":
		return "SKIP"
	}
	return "PASS"
}

func bareRun(failed ...string) *taggedRejoinRun {
	return &taggedRejoinRun{cl: &cluster.Cluster{Name: "t", Conf: &config.Config{}}, test: &cluster.Test{}, name: "t", failed: failed}
}

// A cleanup that did not run, and a restart still running when the test stops waiting, are never a PASS; a FAIL established before stays a FAIL.
// What is NOT asserted here: that cleanup() and rejoin() call these at the right moment (they need a cluster).
func TestUnfinishedRunIsNeverAPass(t *testing.T) {
	if got := outcome(bareRun()); got != "PASS" {
		t.Fatalf("control: a run with nothing recorded = %s, want PASS", got)
	}
	r := bareRun()
	r.refuseCleanup("a failover is active")
	if got := outcome(r); got != "SKIP" || !strings.Contains(r.test.SkipReason, "cleanup") {
		t.Errorf("a refused cleanup = %s (skip reason %q), want SKIP naming the cleanup", got, r.test.SkipReason)
	}
	r = bareRun("rejoin-branch")
	r.refuseCleanup("a failover is active")
	if got := outcome(r); got != "FAIL" || !slices.Equal(r.failed, []string{"rejoin-branch"}) || r.test.SkipReason != "" {
		t.Errorf("a refused cleanup after an established FAIL = %s, failed %v, skip reason %q, want FAIL, [rejoin-branch], none", got, r.failed, r.test.SkipReason)
	}

	// the restart helper: running (open channel), returned (closed), never issued (nil)
	r = bareRun()
	r.restart = make(chan struct{})
	if !r.restartRunning("a", true) || r.abandoned == "" {
		t.Errorf("a restart still running: restartRunning = false or the run is not abandoned (%q)", r.abandoned)
	}
	if got := outcome(r); got != "SKIP" || !strings.Contains(r.test.SkipReason, "rejoin-restart") {
		t.Errorf("a restart still running = %s (skip reason %q), want SKIP naming rejoin-restart", got, r.test.SkipReason)
	}
	for name, ch := range map[string]chan struct{}{"returned": func() chan struct{} { c := make(chan struct{}); close(c); return c }(), "never issued": nil} {
		r = bareRun()
		r.restart = ch
		if r.restartRunning("a", true) || r.abandoned != "" || len(r.skipped) != 0 {
			t.Errorf("a restart %s: restartRunning true, or something was recorded (abandoned %q, skipped %v)", name, r.abandoned, r.skipped)
		}
	}
}

// The reasons that forbid every cleanup action whatever the topology looks like: an abandoned run first, then a failover active now.
func TestCleanupBlocked(t *testing.T) {
	for _, c := range []struct {
		abandoned      string
		failoverActive bool
		blocked        bool
	}{
		{"", false, false}, {"", true, true}, {"not idle", false, true}, {"not idle", true, true},
	} {
		r := bareRun()
		r.abandoned = c.abandoned
		got := r.cleanupBlocked(c.failoverActive)
		if (got != "") != c.blocked {
			t.Errorf("cleanupBlocked(abandoned %q, failover active %t) = %q, blocked want %t", c.abandoned, c.failoverActive, got, c.blocked)
		}
		if c.abandoned != "" && got != c.abandoned {
			t.Errorf("an abandoned run keeps its own reason: got %q, want %q", got, c.abandoned)
		}
	}
}

func msgs(texts ...string) []s18log.HttpMessage {
	var out []s18log.HttpMessage // newest first, as HttpLog.Entries returns them
	for i := len(texts) - 1; i >= 0; i-- {
		out = append(out, s18log.HttpMessage{Timestamp: "t:" + texts[i], Text: texts[i]})
	}
	return out
}

// the capture keeps each distinct line once, oldest first, never what the ring held when it started, and tells a gap.
func TestTaggedLogCapture(t *testing.T) {
	c := newTaggedLogCapture(nil)
	c.feed(msgs("old 1", "old 2"))
	if l, gap := c.Lines(); len(l) != 0 || gap {
		t.Fatalf("what the ring held at the start is not part of the capture: %v gap=%t", l, gap)
	}
	c.feed(msgs("old 1", "old 2", "a", "b"))
	c.feed(msgs("old 1", "old 2", "a", "b")) // the same snapshot again: nothing new
	c.feed(msgs("old 2", "a", "b", "c", "d"))
	l, gap := c.Lines()
	if want := []string{"a", "b", "c", "d"}; !slices.Equal(l, want) || gap {
		t.Errorf("lines %v gap=%t, want %v and no gap", l, gap, want)
	}
	// the lines after a mark are those captured after it
	if got := c.Since(2); !slices.Equal(got, []string{"c", "d"}) {
		t.Errorf("Since(2) = %v", got)
	}
	if got := c.Since(99); len(got) != 0 {
		t.Errorf("Since beyond the end = %v", got)
	}
	if got := c.Since(-1); len(got) != 0 {
		t.Errorf("Since of a negative mark = %v", got)
	}
	// a snapshot that no longer holds the newest line of the previous one: lines went by unseen
	c.feed(msgs("x", "y", "z"))
	if _, gap := c.Lines(); !gap {
		t.Errorf("a snapshot sharing nothing with the previous one must be a gap")
	}
}

// Mark reads the ring first: a line written before it is never among the lines after it.
func TestTaggedLogCaptureMark(t *testing.T) {
	ring := s18log.NewHttpLog(20)
	add := func(text string) { ring.Add(s18log.HttpMessage{Timestamp: "t:" + text, Text: text}) }
	add("before the capture")
	c := newTaggedLogCapture(&ring)
	c.feed(ring.Entries())
	add("written before the mark")
	mark := c.Mark()
	add("written after the mark")
	c.feed(ring.Entries())
	if got := c.Since(mark); !slices.Equal(got, []string{"written after the mark"}) {
		t.Errorf("lines after the mark: %v", got)
	}
	if l, _ := c.Lines(); !slices.Equal(l, []string{"written before the mark", "written after the mark"}) {
		t.Errorf("lines: %v", l)
	}
}

func TestTaggedLogCaptureBound(t *testing.T) {
	c := newTaggedLogCapture(nil)
	c.max = 3
	c.feed(msgs("start"))
	c.feed(msgs("start", "l1", "l2", "l3", "l4", "l5"))
	l, gap := c.Lines()
	if want := []string{"l1", "l2", "l3"}; !slices.Equal(l, want) || !gap {
		t.Errorf("a capture over its bound keeps %v and says it is incomplete, got %v gap=%t", want, l, gap)
	}
	c.feed(msgs("start", "l1", "l2", "l3", "l4", "l5", "l6"))
	if after, _ := c.Lines(); !slices.Equal(l, after) {
		t.Errorf("a full capture grew: %v -> %v", l, after)
	}
}
