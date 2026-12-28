// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package regtest

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"hash/crc64"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/gtid"
	"github.com/signal18/replication-manager/utils/s18log"
)

// TestFailoverRejoinTaggedGtidDivergence (#2498), named-only (not in ALL): a former primary that returns holding transactions
// ONLY under an existing GTID tag, past the executed boundary recorded at the failover, must take the divergent recovery path of
// the rejoin, not the synchronous one. The rejoin compared the first entry of the returning server's identity in each list: on a
// MySQL set that is the untagged entry, so a tail confined to a tag was compared as untagged 22 against 22, judged "not ahead",
// and the old primary was re-attached by the synchronous rejoin although it held rows the new primary never had.
//
//	A  the primary: it holds the tail, and is stopped, then restarted;
//	B  the preferred replica: elected;  W  the other replica, the witness.
//
// The premise is built by this test and established by the server (GTID_SUBTRACT, GTID_SUBSET) before the failover, independently of
// the rejoin: A, B and W share a history that holds a positive untagged interval and one tag interval of A's own UUID; the receivers
// of B and W are stopped (the replication interface); a tail of tagTail transactions is committed on A under that same tag, on one
// pinned session, with GTID_NEXT='AUTOMATIC:<tag>'. The difference A minus B and A minus W must be exactly that tail, nothing
// untagged, and the tail rows must exist on A only. A premise that cannot be established is INCONCLUSIVE (a SKIP, never a PASS),
// and nothing is failed over.
//
// A is then stopped (confirmed: it no longer answers), the product's own failover promotes B (which must hold none of the tail,
// asked of the server), W follows B, the failover is confirmed idle, and the GTID boundary in the crash record of the failover must be
// the one the scenario needs: the untagged and the tagged identity of A's UUID at the endpoints of the shared history, the tail beyond
// it (INCONCLUSIVE otherwise: a boundary that cannot serve the scenario proves nothing about the comparator). A is then restarted and
// the product's own automatic rejoin runs. The assertion is on the branch the rejoin of A took, read from the general log of the
// cluster: only the lines after the restart this test issued, those the test wrote itself left out, the one attempt of A in them (from
// "Rejoin master incremental <A>" to "Rejoin of <A> ended"), tied to that crash record by its own "Crash info" line and, for the
// synchronous branch, by the boundary it prints. The synchronous rejoin announces itself ("Found same or lower GTID"), the divergent
// path ends in "Failed to autojoin incremental". Neither the thread states of A, nor its final rejoin result (reconciled to
// "recovered" one tick after a failed rejoin), nor the rows A keeps decide it: both branches reach them. FAIL: the synchronous branch
// was taken for a tail the boundary lacks. PASS: it was not, and the divergent path was. An attempt that cannot be read, tied or told
// from another is INCONCLUSIVE. The log is a ring that can lose lines: a lost line gives INCONCLUSIVE, but the verdict is not immune to
// the loss of lines the remaining ones do not betray.
//
// The test creates errant GTIDs on purpose, whatever build it runs on: with the rejoin methods that could repair them disabled (as
// here), a build with the fix of #2498 and a build without it both leave the former primary holding rows the new primary never had.
// It never repairs them: no flashback, restore or reseed method is enabled, nothing is reset, no empty transaction hides the
// divergence, the original primary is not promoted back and its schema is not dropped. After the failover the cluster is left
// DIVERGED and must be disposed or recovered by an operator; it is never a clean cluster. When the topology is not one the test
// positively identified (a stop not confirmed, a failover not idle or active again when the cleanup starts, no primary known, a
// restart still running) it changes nothing. A restart still running ends the test INCONCLUSIVE before any verdict on the rejoin, and a
// cleanup that did not run is a SKIP, never a PASS (an established FAIL stays a FAIL). That check is made once, not held: it does not
// make the cleanup atomic against a lifecycle operation that starts after it.
//
// Enforced, before anything is changed (a miss is a SKIP): the operator's declaration that the cluster is disposable (the cluster's
// exact name, no wildcard, in REPMAN_REGTEST_DISPOSABLE_CLUSTERS, a comma-separated list set in the environment of the replication-manager
// SERVER process: the client that calls the API is not read), a healthy three-server MySQL or Percona master-slave cluster with GTID
// auto-positioning, a lifecycle to restart the primary through, no pending crash record, a readable general log. NOT verifiable by the
// test: that the declaration is true. Nothing in the cluster says it (outside Kubernetes the framework has no marker for it), and a
// healthy topology, a cluster name or the ability to restart the database prove nothing: the declaration shows that an operator said so,
// not that the cluster is isolated or disposable. Run it by name, only on a dedicated disposable cluster (not in ALL):
// /api/clusters/<cluster>/tests/actions/run/testFailoverRejoinTaggedGtidDivergence
func (regtest *RegTest) TestFailoverRejoinTaggedGtidDivergence(cl *cluster.Cluster, conf string, test *cluster.Test) bool {
	r := &taggedRejoinRun{cl: cl, test: test, name: "testFailoverRejoinTaggedGtidDivergence", schema: "regtest_tagged_rejoin_2498_" + electionSuffix(), prefered: map[string]bool{}}
	return r.finish(r.run())
}

const (
	taggedRejoinTag     = "rm_issue_2498" // the GTID tag of this test only
	taggedRejoinHistory = 2               // transactions under the tag in the history the three servers share
	taggedRejoinTail    = 5               // transactions under the same tag on the returning primary only

	taggedRejoinSyncWait      = 90  // s: replicas execute a set
	taggedRejoinReceiverWait  = 30  // s: a receiver is seen stopped
	taggedRejoinFailoverWait  = 150 // s: the product's failover, from the stop of the primary
	taggedRejoinFollowWait    = 90  // s: the witness follows the new primary
	taggedRejoinRejoinWait    = 240 // s: restart of the primary to the end of its rejoin
	taggedRejoinLogPoll       = 200 * time.Millisecond
	taggedRejoinLogMaxLines   = 50000 // bound of the capture: a capture that fills up is a gap, not an extension
	taggedRejoinEvidenceLines = 120   // lines of the attempt logged as evidence
)

// the lines of the rejoin of one server that exist in the build without the fix: the entry of the incremental rejoin, the entry of the
// synchronous rejoin, the failure of the incremental rejoin (the divergent path) and the end of the attempt with its result.
const (
	rejoinSyncMarker     = "Found same or lower GTID"
	rejoinBoundaryLabel  = " and new elected master was "         // what the synchronous rejoin prints after the boundary it read in the crash record
	rejoinCascadeMarker  = "Cascading failover, found empty GTID" // the comparator found the returning server absent from the boundary
	rejoinEndLabel       = " ended: "
	rejoinCrashInfoLabel = "Crash info &{URL:" // the rejoin prints the crash record it runs for, "%+v", right after its start line
	rejoinAnyStartLabel  = "Rejoin master incremental "
)

func rejoinStartLine(url string) string { return "Rejoin master incremental " + url }
func rejoinAheadLine(url string) string { return "Failed to autojoin incremental to master " + url }
func rejoinEndLine(url string) string   { return "Rejoin of " + url + rejoinEndLabel }

// rejoinFailedResults are the results a rejoin that did not end in a re-attached server records (crash.go).
var rejoinFailedResults = []string{cluster.RejoinResultNotFlashback, cluster.RejoinResultNoMethod, cluster.RejoinResultFailed, cluster.RejoinResultRestoreRefused, cluster.RejoinResultPeerUnreached}

// ---- pure helpers (offline tested) ----

// rejoinAttempt is what the attempt read from the log must belong to: the returning server and the crash record of this test's failover
// (the one boundaryProblem accepted). echo is the text every line the test wrote itself carries (its name): such a line is never a
// marker of the product, whatever it quotes.
type rejoinAttempt struct {
	url      string // the returning server, A
	elected  string // ElectedMasterURL of the crash record
	ts       int64  // its UnixTimestamp
	archive  string // its ArchiveDir ("" when it has none)
	boundary string // its FailoverIOGtid as the rejoin prints it (List.Sprint)
	echo     string
}

// rejoinReading is what classifyRejoinBranch read: the branch ("sync", "ahead" or "inconclusive"), the result the attempt recorded ("" when
// not read), the reason, and the lines of the attempt from its start line to its end line (nil when it was not read whole).
type rejoinReading struct {
	branch, result, why string
	window              []string
}

func (r rejoinReading) inconclusive(format string, args ...interface{}) rejoinReading {
	r.branch, r.why = "inconclusive", fmt.Sprintf(format, args...)
	return r
}

// classifyRejoinBranch reads ONE rejoin attempt of the server at.url out of the captured general log. lines[from:] are the lines captured
// after the restart this test issued; lines[:from] only prove that no attempt of the server came before it. The lines the test wrote
// itself are dropped first. The attempt is the only "Rejoin master incremental <url>" after the restart to the "Rejoin of <url> ended:
// <result>" that follows it; it must not hold the start of another server, must hold the "Crash info" line of the crash record of
// this test's failover (server, elected primary, time, archive, boundary) and, for the synchronous rejoin, print that boundary. branch is
// "sync" (the synchronous rejoin was entered: its entry line is in the attempt), "ahead" (the incremental rejoin failed, which only the
// divergent path does: the synchronous rejoin returns without an error) or "inconclusive" (anything that cannot be tied to this
// restart, this server and this crash, a comparator that read a boundary without the server, the two markers contradicting each other,
// or neither being there).
func classifyRejoinBranch(lines []string, from int, at rejoinAttempt) rejoinReading {
	if from < 0 || from > len(lines) {
		from = len(lines)
	}
	own := func(l string) bool { return at.echo != "" && strings.Contains(l, at.echo) }
	for _, l := range lines[:from] {
		if !own(l) && (lineEndsWith(l, rejoinStartLine(at.url)) || strings.Contains(l, rejoinEndLine(at.url))) {
			return rejoinReading{}.inconclusive("an attempt of %s was observed before the restart this test issued (%q): it cannot be told from the attempt of that restart", at.url, strings.TrimSpace(l))
		}
	}
	var after []string
	for _, l := range lines[from:] {
		if !own(l) {
			after = append(after, l)
		}
	}
	start, starts := -1, 0
	for i, l := range after {
		if lineEndsWith(l, rejoinStartLine(at.url)) {
			if start < 0 {
				start = i
			}
			starts++
		}
	}
	switch {
	case start < 0:
		return rejoinReading{}.inconclusive("no %q line after the restart: the incremental rejoin of %s was not observed", rejoinStartLine(at.url), at.url)
	case starts > 1:
		return rejoinReading{}.inconclusive("%d attempts of %s after the restart (%q): which one belongs to the crash record of this test is not told by the log", starts, at.url, strings.TrimSpace(rejoinStartLine(at.url)))
	}
	end, result := -1, ""
	for i := start + 1; i < len(after); i++ {
		if k := strings.Index(after[i], rejoinEndLine(at.url)); k >= 0 {
			end, result = i, strings.TrimSpace(after[i][k+len(rejoinEndLine(at.url)):])
			break
		}
	}
	if end < 0 {
		return rejoinReading{}.inconclusive("no %q line after the start of the attempt: its end was not observed", strings.TrimSpace(rejoinEndLine(at.url)))
	}
	win := after[start : end+1]
	rd := rejoinReading{result: result, window: win}
	nSync, nAhead, nCascade, nInfo := 0, 0, 0, 0
	for i, l := range win {
		if i > 0 && strings.Contains(l, rejoinAnyStartLabel) {
			return rd.inconclusive("a second rejoin start (%q) is inside the attempt of %s: the attempts of two servers are mixed", strings.TrimSpace(l), at.url)
		}
		if strings.Contains(l, rejoinCrashInfoLabel) {
			nInfo++
			if why := crashInfoProblem(l, at); why != "" {
				return rd.inconclusive("the \"Crash info\" line of the attempt is not the crash record of this test's failover: %s", why)
			}
		}
		if strings.Contains(l, rejoinSyncMarker) {
			nSync++
			if !lineEndsWith(l, rejoinBoundaryLabel+at.boundary) {
				return rd.inconclusive("the synchronous entry line (%q) does not print the boundary %q of the crash record of this test's failover", strings.TrimSpace(l), at.boundary)
			}
		}
		if lineEndsWith(l, rejoinAheadLine(at.url)) {
			nAhead++
		}
		if strings.Contains(l, rejoinCascadeMarker) {
			nCascade++
		}
	}
	switch {
	case nInfo != 1:
		return rd.inconclusive("the attempt holds %d \"Crash info\" lines (want exactly one): it cannot be tied to the crash record of this test's failover", nInfo)
	case nCascade > 0:
		return rd.inconclusive("the rejoin read a boundary without the returning server (%q): that is not the comparison this test is about", rejoinCascadeMarker)
	case nSync > 0 && nAhead > 0:
		return rd.inconclusive("the attempt shows both the synchronous entry (%d) and the failure of the incremental rejoin (%d)", nSync, nAhead)
	case nSync > 0:
		rd.branch, rd.why = "sync", fmt.Sprintf("the synchronous rejoin was entered (%q, %d time, with the boundary of the crash record) and the attempt ended: %s", rejoinSyncMarker, nSync, result)
	case nAhead > 0:
		rd.branch, rd.why = "ahead", fmt.Sprintf("the incremental rejoin failed (%q) without entering the synchronous rejoin, and the attempt ended: %s", rejoinAheadLine(at.url), result)
	default:
		return rd.inconclusive("the attempt (%d lines, ended: %s) shows neither the synchronous entry nor the failure of the incremental rejoin", len(win), result)
	}
	return rd
}

// crashInfoProblem says why a "Crash info" line is not the crash record described by at ("" when it is). The line is the "%+v" of the record: the
// fields are matched one by one, each delimited by the space that follows it.
func crashInfoProblem(line string, at rejoinAttempt) string {
	want := []string{rejoinCrashInfoLabel + at.url + " ", " ElectedMasterURL:" + at.elected + " ", " UnixTimestamp:" + strconv.FormatInt(at.ts, 10) + " ", " FailoverIOGtidString:" + at.boundary + " "}
	if at.archive != "" {
		want = append(want, " ArchiveDir:"+at.archive+" ")
	}
	for _, w := range want {
		if !strings.Contains(line, w) {
			return fmt.Sprintf("it lacks %q", strings.TrimSpace(w))
		}
	}
	return ""
}

func lineEndsWith(line, tail string) bool { return strings.HasSuffix(strings.TrimSpace(line), tail) }

// rejoinResultFits says whether the result an attempt recorded agrees with the branch the log shows: the synchronous rejoin
// records a re-attached server, the divergent path a failed rejoin.
func rejoinResultFits(branch, result string) bool {
	failed := false
	for _, f := range rejoinFailedResults {
		failed = failed || result == f
	}
	switch branch {
	case "sync":
		return result == cluster.RejoinResultSuccess || result == cluster.RejoinResultNoDivergence
	case "ahead":
		return failed
	}
	return false
}

// gtidIntervals returns the interval text of one identity (uuid, tag; "" for the untagged one) in a MySQL GTID set text, "" when
// the set has none. The text is the one the server prints: uuid:1-22:tag_a:1-10,uuid2:...; a token that starts with a digit is an
// interval of the current identity, one that starts with a letter or an underscore opens a tag.
func gtidIntervals(set, uuid, tag string) string {
	for _, entry := range strings.Split(gtidNorm(set), ",") {
		parts := strings.Split(entry, ":")
		if len(parts) < 2 || !strings.EqualFold(parts[0], uuid) {
			continue
		}
		cur := ""
		var out []string
		for _, tok := range parts[1:] {
			if tok == "" {
				continue
			}
			if c := tok[0]; c < '0' || c > '9' {
				cur = tok
				continue
			}
			if cur == tag {
				out = append(out, tok)
			}
		}
		return strings.Join(out, ":")
	}
	return ""
}

var gtidSingleInterval = regexp.MustCompile(`^(\d+)(?:-(\d+))?$`)

// intervalBounds returns the lowest and the highest transaction number of an interval text "a-b", "a" or several of them joined by ":"
// (what gtidIntervals returns); ok is false for a text that is not made of intervals.
func intervalBounds(text string) (lo, hi uint64, ok bool) {
	if text == "" {
		return 0, 0, false
	}
	for i, part := range strings.Split(text, ":") {
		m := gtidSingleInterval.FindStringSubmatch(part)
		if m == nil {
			return 0, 0, false
		}
		a, err := strconv.ParseUint(m[1], 10, 64)
		b := a
		if err == nil && m[2] != "" {
			b, err = strconv.ParseUint(m[2], 10, 64)
		}
		if err != nil || b < a {
			return 0, 0, false
		}
		if i == 0 {
			lo = a
		}
		hi = b
	}
	return lo, hi, true
}

// gtidTransactions counts the transactions of an interval text "a-b" or "a" (-1 when the text is not one interval).
func gtidTransactions(interval string) int {
	lo, hi, ok := intervalBounds(interval)
	if !ok || strings.Contains(interval, ":") {
		return -1
	}
	return int(hi - lo + 1)
}

// taggedTailOnly says whether delta is exactly the tail of the test: one entry, the UUID uuid, the tag, one interval of n transactions.
func taggedTailOnly(delta, uuid, tag string, n int) (bool, string) {
	d := gtidNorm(delta)
	if strings.Contains(d, ",") {
		return false, fmt.Sprintf("the difference %q has more than one UUID", d)
	}
	if got := gtidIntervals(d, uuid, ""); got != "" {
		return false, fmt.Sprintf("the difference %q holds untagged transactions %s", d, got)
	}
	iv := gtidIntervals(d, uuid, tag)
	if gtidTransactions(iv) != n || !strings.EqualFold(d, uuid+":"+tag+":"+iv) {
		return false, fmt.Sprintf("the difference %q is not %d transactions of %s under the tag %s", d, n, uuid, tag)
	}
	return true, ""
}

// boundaryProblem says why the GTID boundary a failover recorded in its crash record cannot serve this scenario ("" when it can). The
// rejoin compares the executed set of the returning server with that boundary, so the scenario is the one under test only if the
// boundary holds, for the UUID of the returning server, the untagged identity and the identity of the tag, each at the endpoint of the
// history the three servers shared (history: the executed set before the tail, verified equal on the three servers; the endpoints are
// read from that native text), and the tail (its interval text under the tag) starts after the tagged endpoint. The recorded boundary
// then stops before the tail, which is not a check of its own. The identities are the ones the product's GTID abstraction derives for
// the UUID and the tag, the one the record is made with; the comparison is this test's own and never calls the comparator of the
// rejoin. A record without the UUID is the case this guards most: the rejoin reads it as a cascading failover and calls the server
// ahead whatever it compares, so the divergent path would be taken for another reason than the comparison under test.
func boundaryProblem(recorded *gtid.List, history, tail, uuid, tag string, crc *crc64.Table) string {
	if recorded == nil || len(*recorded) == 0 {
		return "the crash record holds no GTID boundary"
	}
	ids := gtid.NewMySQLList(strings.ToUpper(uuid)+":1", crc)
	tags := gtid.NewMySQLList(strings.ToUpper(uuid)+":"+strings.ToUpper(tag)+":1", crc)
	if len(*ids) != 1 || len(*tags) != 1 || (*ids)[0].DomainID != 0 || (*tags)[0].DomainID == 0 || (*ids)[0].ServerID != (*tags)[0].ServerID {
		return fmt.Sprintf("the identities of %s and of its tag %s cannot be derived", uuid, tag)
	}
	server, tagDomain := (*ids)[0].ServerID, (*tags)[0].DomainID
	_, histUntagged, ok1 := intervalBounds(gtidIntervals(history, uuid, ""))
	_, histTagged, ok2 := intervalBounds(gtidIntervals(history, uuid, tag))
	tailLo, _, ok3 := intervalBounds(gtidIntervals(tail, uuid, tag))
	if !ok1 || histUntagged == 0 || !ok2 || histTagged == 0 || !ok3 || tailLo <= histTagged {
		return fmt.Sprintf("the history %q and the tail %q do not give a positive untagged endpoint, a tagged endpoint and a tail that starts after it", history, tail)
	}
	var untagged, tagged []gtid.Gtid
	known := false
	for _, g := range *recorded {
		if g.ServerID != server {
			continue
		}
		known = true
		switch g.DomainID {
		case 0:
			untagged = append(untagged, g)
		case tagDomain:
			tagged = append(tagged, g)
		}
	}
	switch {
	case !known:
		return fmt.Sprintf("the UUID %s (identity %d) is absent from the recorded boundary %s: the rejoin reads that as a cascading failover", uuid, server, recorded.Sprint())
	case len(untagged) != 1:
		return fmt.Sprintf("the recorded boundary %s holds %d untagged identities of %s (want one)", recorded.Sprint(), len(untagged), uuid)
	case untagged[0].SeqNo == 0:
		return fmt.Sprintf("the untagged identity of %s is not positive in the recorded boundary %s", uuid, recorded.Sprint())
	case len(tagged) != 1:
		return fmt.Sprintf("the recorded boundary %s holds %d identities of the tag %s of %s (want one)", recorded.Sprint(), len(tagged), tag, uuid)
	case untagged[0].SeqNo != histUntagged:
		return fmt.Sprintf("the recorded untagged endpoint of %s is %d, the history established by the servers ends at %d", uuid, untagged[0].SeqNo, histUntagged)
	case tagged[0].SeqNo != histTagged:
		return fmt.Sprintf("the recorded endpoint of the tag %s of %s is %d, the history established by the servers ends at %d", tag, uuid, tagged[0].SeqNo, histTagged)
	}
	return ""
}

// tailHeld says how much of the GTID set tail the executed set of srv holds, every part evaluated by the server and every failed query an
// error, never an answer: "all", "none" (the part of tail the server lacks is tail itself) or "some".
func tailHeld(srv *cluster.ServerMonitor, tail string) (string, error) {
	executed, err := electionGTIDExecuted(srv)
	if err != nil {
		return "", err
	}
	lacking, err := subtract(srv, tail, executed)
	if err != nil {
		return "", err
	}
	if lacking == "" {
		return "all", nil
	}
	same, err := setsEqual(srv, lacking, tail)
	if err != nil {
		return "", err
	}
	if same {
		return "none", nil
	}
	return "some", nil
}

// tailLostVerdict reads the answer of tailHeld: only "none", from queries that did not fail, proves the tail is not on the server. A failed
// query, or a tail that was never established, proves nothing: "inconclusive", never "pass".
func tailLostVerdict(held string, err error, tail string) string {
	switch {
	case err != nil || tail == "":
		return "inconclusive"
	case held == "none":
		return "pass"
	case held == "some" || held == "all":
		return "fail"
	}
	return "inconclusive"
}

// taggedLogCapture keeps the lines the general log of the cluster gains while it runs. The ring of the log is small (200) and
// shared with the monitoring: it is read every taggedRejoinLogPoll and each distinct line (its second and its text) is kept once,
// oldest first. What the ring held when the capture started is never part of it. A snapshot that no longer holds the newest line
// of the previous one, or a capture that reached its bound, is a gap: a gap makes the capture unfit to prove an ABSENCE.
type taggedLogCapture struct {
	ring    *s18log.HttpLog
	mu      sync.Mutex
	lines   []string
	seen    map[string]struct{}
	last    string
	max     int // the bound of the capture
	started bool
	primed  bool
	gap     bool
	full    bool
	stop    chan struct{}
	done    chan struct{}
}

func newTaggedLogCapture(ring *s18log.HttpLog) *taggedLogCapture {
	return &taggedLogCapture{ring: ring, max: taggedRejoinLogMaxLines, seen: map[string]struct{}{}, stop: make(chan struct{}), done: make(chan struct{})}
}

func logKey(m s18log.HttpMessage) string { return m.Timestamp + "|" + m.Text }

// feed takes one snapshot of the ring, newest first (HttpLog.Entries).
func (c *taggedLogCapture) feed(entries []s18log.HttpMessage) {
	if len(entries) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.full {
		return
	}
	if !c.primed {
		for _, e := range entries {
			c.seen[logKey(e)] = struct{}{}
		}
		c.last, c.primed = logKey(entries[0]), true
		return
	}
	found := false
	for _, e := range entries {
		if logKey(e) == c.last {
			found = true
			break
		}
	}
	if !found {
		c.gap = true
	}
	for i := len(entries) - 1; i >= 0; i-- {
		k := logKey(entries[i])
		if _, ok := c.seen[k]; ok {
			continue
		}
		if len(c.lines) >= c.max {
			c.full, c.gap = true, true
			return
		}
		c.seen[k] = struct{}{}
		c.lines = append(c.lines, entries[i].Text)
	}
	c.last = logKey(entries[0])
}

func (c *taggedLogCapture) run() {
	defer close(c.done)
	t := time.NewTicker(taggedRejoinLogPoll)
	defer t.Stop()
	for {
		c.feed(c.ring.Entries())
		select {
		case <-c.stop:
			c.feed(c.ring.Entries())
			return
		case <-t.C:
		}
	}
}

func (c *taggedLogCapture) Stop() {
	if !c.started {
		return
	}
	select {
	case <-c.stop:
	default:
		close(c.stop)
	}
	select {
	case <-c.done:
	case <-time.After(5 * time.Second):
	}
}

func (c *taggedLogCapture) Lines() ([]string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.lines...), c.gap
}

// Mark reads the ring once more and returns the number of lines captured so far: the lines captured after it were written after this call
// started reading, so no line the product wrote before the action that follows is among them.
func (c *taggedLogCapture) Mark() int {
	c.feed(c.ring.Entries())
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.lines)
}

// Since returns the lines captured after mark (a value Mark returned).
func (c *taggedLogCapture) Since(mark int) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if mark < 0 || mark > len(c.lines) {
		mark = len(c.lines)
	}
	return append([]string(nil), c.lines[mark:]...)
}

// ---- the run ----

type taggedRejoinRun struct {
	cl      *cluster.Cluster
	test    *cluster.Test
	name    string
	schema  string
	orig    *cluster.ServerMonitor // A
	b, w    *cluster.ServerMonitor
	uuid    string
	passed  []string
	failed  []string
	skipped []string

	prefered map[string]bool
	capture  *taggedLogCapture
	db       *sql.DB   // the pinned session of A: GTID_NEXT is session state, one connection for the whole life of the session
	conn     *sql.Conn // never a pooled handle that could reconnect and lose it

	schemaOwned      bool
	receiversStopped bool
	primaryStopped   bool // the stop of A was issued: from there the topology may change under the failover
	stopConfirmed    bool // A no longer answers
	abandoned        string
	reached          bool           // a verdict on the branch was reached (PASS or FAIL): the class is REPRODUCED
	pre              string         // the executed set of A before the tail, the history of the three servers
	delta            string         // the tail, GTID_SUBTRACT evaluated by the server
	ctr0             int            // the failover counter before anything was changed
	crash            *cluster.Crash // the crash record of this test's failover, once its boundary is verified
	restart          chan struct{}  // closed when the restart helper of A (StartDatabaseWaitRejoin) returns; nil until this test issued one
	tStop            time.Time
}

func (r *taggedRejoinRun) logf(format string, args ...interface{}) {
	r.cl.LogModulePrintf(r.cl.Conf.Verbose, config.ConstLogModGeneral, "TEST", r.name+": "+format, args...)
}

func (r *taggedRejoinRun) errf(format string, args ...interface{}) {
	r.cl.LogModulePrintf(r.cl.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, r.name+": "+format, args...)
}

func (r *taggedRejoinRun) check(step string, ok bool, format string, args ...interface{}) bool {
	if ok {
		r.passed = append(r.passed, step)
		r.logf("CHECK %s PASS: %s", step, fmt.Sprintf(format, args...))
		return true
	}
	r.failed = append(r.failed, step)
	r.errf("CHECK %s FAIL: %s", step, fmt.Sprintf(format, args...))
	return false
}

// inconclusive records a precondition or an observation that could not be established: a SKIP, never a PASS and never a FAIL.
func (r *taggedRejoinRun) inconclusive(step, format string, args ...interface{}) bool {
	reason := fmt.Sprintf("INCONCLUSIVE %s: %s", step, fmt.Sprintf(format, args...))
	r.skipped = append(r.skipped, reason)
	r.logf("%s", reason)
	return false
}

// finish: the runner reports SKIP whenever SkipReason is set, whatever the result, so a FAIL clears it.
func (r *taggedRejoinRun) finish(ok bool) bool {
	class := " class=UNESTABLISHED"
	if r.reached {
		class = " class=REPRODUCED"
	}
	switch electionVerdict(ok, r.failed, r.skipped) {
	case "FAIL":
		r.test.SkipReason = ""
		r.logf("SUMMARY result=FAIL%s failed=%s passed=%s", class, strings.Join(r.failed, ","), strings.Join(r.passed, ","))
		return false
	case "SKIP":
		reason := strings.Join(r.skipped, "; ")
		r.test.SkipReason = reason
		r.logf("SUMMARY result=SKIP%s reason=%q passed=%s", class, reason, strings.Join(r.passed, ","))
	default:
		r.test.SkipReason = ""
		r.logf("SUMMARY result=PASS%s checks=%s", class, strings.Join(r.passed, ","))
	}
	return true
}

// abandon leaves the lab as it is: no recovery and no cleanup action runs after it (the failover is not confirmed idle).
func (r *taggedRejoinRun) abandon(reason string) { r.abandoned = reason }
func (r *taggedRejoinRun) resume()               { r.abandoned = "" }

func (r *taggedRejoinRun) servers() []*cluster.ServerMonitor {
	return []*cluster.ServerMonitor{r.orig, r.b, r.w}
}

func gtidNorm(s string) string { return strings.NewReplacer("\n", "", " ", "").Replace(s) }

// setsEqual is GTID_SUBSET both ways, evaluated by the server.
func setsEqual(srv *cluster.ServerMonitor, x, y string) (bool, error) {
	v, err := electionQuery(srv, "SELECT GTID_SUBSET(?, ?) AND GTID_SUBSET(?, ?)", x, y, y, x)
	return v == "1", err
}

func subtract(srv *cluster.ServerMonitor, x, y string) (string, error) {
	v, err := electionQuery(srv, "SELECT GTID_SUBTRACT(?, ?)", x, y)
	return gtidNorm(v), err
}

// ---- the pinned tagged session ----

func (r *taggedRejoinRun) openSession(srv *cluster.ServerMonitor) error {
	db, err := electionOpenIndependent(srv)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), electionSQLTimeout)
	defer cancel()
	conn, err := db.Conn(ctx)
	if err != nil {
		db.Close()
		return err
	}
	r.db, r.conn = db, conn
	return nil
}

func (r *taggedRejoinRun) sessExec(query string, args ...interface{}) error {
	if r.conn == nil {
		return errors.New("no pinned session")
	}
	ctx, cancel := context.WithTimeout(context.Background(), electionSQLTimeout)
	defer cancel()
	_, err := r.conn.ExecContext(ctx, query, args...)
	return err
}

// closeSession gives GTID_NEXT back to AUTOMATIC on the pinned session (whatever the verdict) and releases it.
func (r *taggedRejoinRun) closeSession() {
	if r.conn == nil {
		return
	}
	if err := r.sessExec("SET @@SESSION.gtid_next='AUTOMATIC'"); err != nil {
		r.errf("cleanup: GTID_NEXT of the pinned session could not be reset to AUTOMATIC (%s): the session is closed anyway", err)
	}
	r.conn.Close()
	r.db.Close()
	r.conn, r.db = nil, nil
}

// tagProbe proves a server parses a GTID tag and the account may use it, without consuming a GTID: GTID_NEXT is set to
// AUTOMATIC:<tag> on a session of its own and reset.
func tagProbe(srv *cluster.ServerMonitor) error {
	db, err := electionOpenIndependent(srv)
	if err != nil {
		return err
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), electionSQLTimeout)
	defer cancel()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "SET @@SESSION.gtid_next='AUTOMATIC:"+taggedRejoinTag+"'"); err != nil {
		return err
	}
	_, err = conn.ExecContext(ctx, "SET @@SESSION.gtid_next='AUTOMATIC'")
	return err
}

// ---- applicability: everything here is read-only, a miss is a SKIP before anything is changed ----

func (r *taggedRejoinRun) lifecycleMiss() string {
	cl := r.cl
	switch cl.GetOrchestrator() {
	case config.ConstOrchestratorOpenSVC, config.ConstOrchestratorKubernetes, config.ConstOrchestratorLocalhost:
		return ""
	case config.ConstOrchestratorOnPremise:
		if cl.Conf.OnPremiseSSH || cl.Conf.ProvDbStartPostScript != "" {
			return ""
		}
		return "orchestrator onpremise with neither onpremise-ssh nor prov-db-start-post-script: the stopped primary could not be restarted"
	}
	return "orchestrator " + cl.GetOrchestrator() + " has no database start this test can use"
}

// taggedRejoinDisposableEnv is the operator's declaration, in the environment of the replication-manager server process (this test runs
// there, not in the client), of the clusters set aside for this test (a comma-separated list of exact cluster names): the test leaves its
// cluster diverged, which nothing in the cluster can say is acceptable. It records that an operator said so, nothing more.
const taggedRejoinDisposableEnv = "REPMAN_REGTEST_DISPOSABLE_CLUSTERS"

// disposableClusterListed says whether name is in the comma-separated list: exact, case-sensitive, no wildcard (spaces around an entry
// are ignored).
func disposableClusterListed(list, name string) bool {
	for _, n := range strings.Split(list, ",") {
		if n = strings.TrimSpace(n); n != "" && n == name {
			return true
		}
	}
	return false
}

func (r *taggedRejoinRun) applicable() bool {
	cl := r.cl
	master := cl.GetMaster()
	switch {
	case !disposableClusterListed(os.Getenv(taggedRejoinDisposableEnv), cl.Name):
		return r.inconclusive("applicability", "the cluster %s is not declared disposable: this test leaves it diverged; the environment of the replication-manager server process must hold %s=%s (a comma-separated list of exact cluster names) to run it here", cl.Name, taggedRejoinDisposableEnv, cl.Name)
	case master == nil:
		return r.inconclusive("applicability", "no primary")
	case cl.GetTopologyTarget() != config.TopoMasterSlave || cl.GetTopology() != config.TopoMasterSlave:
		return r.inconclusive("applicability", "topology-target %s, discovered topology %s: master-slave needed", cl.GetTopologyTarget(), cl.GetTopology())
	case len(cl.Servers) != 3 || len(cl.GetSlaves()) != 2:
		return r.inconclusive("applicability", "a primary and two replicas needed, the cluster has %d servers and %d replicas", len(cl.Servers), len(cl.GetSlaves()))
	case cl.IsInFailover():
		return r.inconclusive("applicability", "a failover is in progress")
	case len(cl.GetCrashes()) != 0:
		return r.inconclusive("applicability", "%d crash record(s) are pending: they could be mistaken for the crash of this test", len(cl.GetCrashes()))
	case cl.Conf.MxsBinlogOn:
		return r.inconclusive("applicability", "maxscale-binlog is on: it selects the synchronous rejoin whatever the comparator says")
	case cl.Conf.FailLimit > 0 && cl.GetFailoverCtr() >= cl.Conf.FailLimit:
		return r.inconclusive("applicability", "failover-limit %d is reached (%d failovers): the failover of this test would be cancelled", cl.Conf.FailLimit, cl.GetFailoverCtr())
	}
	if miss := r.lifecycleMiss(); miss != "" {
		return r.inconclusive("applicability", "%s", miss)
	}
	r.orig = master
	r.ctr0 = cl.GetFailoverCtr()
	slaves := cl.GetSlaves()
	r.b, r.w = slaves[0], slaves[1]
	r.uuid, _ = electionQuery(master, "SELECT @@server_uuid")
	for _, s := range r.servers() {
		if s.DBVersion == nil || !s.DBVersion.IsMySQLOrPercona() {
			return r.inconclusive("applicability", "%s is not MySQL or Percona: the tagged GTID is a MySQL and Percona feature", s.URL)
		}
		if s.IsFailed() || s.IsDown() || s.IsSuspect() {
			return r.inconclusive("applicability", "%s is not up (%s): a healthy start is needed", s.URL, s.State)
		}
		if gm, err := electionQuery(s, "SELECT CONCAT(@@global.gtid_mode,'/',@@global.enforce_gtid_consistency)"); err != nil || gm != "ON/ON" {
			return r.inconclusive("applicability", "%s runs gtid_mode/enforce_gtid_consistency %q (err=%v): GTID replication needed", s.URL, gm, err)
		}
		if n, err := electionGlobalLockHolders(s); err != nil || n != 0 {
			return r.inconclusive("applicability", "%s holds %d global read lock(s) (err=%v)", s.URL, n, err)
		}
		if cl.GetStateMachine().IsInState("WARN0091@" + s.URL) {
			return r.inconclusive("applicability", "an errant transaction is already reported on %s (WARN0091): not a clean start", s.URL)
		}
		if err := tagProbe(s); err != nil {
			return r.inconclusive("applicability", "%s does not accept GTID_NEXT='AUTOMATIC:%s' (%v): tagged GTID unsupported or not permitted", s.URL, taggedRejoinTag, err)
		}
	}
	for _, s := range slaves {
		io, sqlThread, err := electionReplicaThreads(s)
		if err != nil || io != "Yes" || sqlThread != "Yes" {
			return r.inconclusive("applicability", "replica %s: I/O=%q SQL=%q (err=%v): a healthy start is needed", s.URL, io, sqlThread, err)
		}
		st, _, err := s.ReplicationLink().Status()
		src := s.ReplicationLink().SourceServer().Server
		if err != nil || st.AutoPosition != 1 || src == nil || src.URL != master.URL {
			return r.inconclusive("applicability", "replica %s does not follow the primary %s by GTID auto-positioning (Auto_Position=%d, err=%v)", s.URL, master.URL, st.AutoPosition, err)
		}
	}
	if r.b.ReplicationLink().Name() != r.w.ReplicationLink().Name() {
		return r.inconclusive("applicability", "the replicas are on different channels (%q, %q)", r.b.ReplicationLink().Name(), r.w.ReplicationLink().Name())
	}
	ring, ok := cl.GetWebLogsByType("general").(*s18log.HttpLog)
	if !ok || ring == nil {
		return r.inconclusive("applicability", "the general log of the cluster is not readable")
	}
	// the observation path is proven before anything is changed: a line written the way the rejoin writes its own (INFO, general) must
	// reach the buffer this test reads
	token := "capture-probe-" + electionSuffix()
	cl.LogModulePrintf(cl.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "%s %s", r.name, token)
	seen := electionWait(3, func() bool {
		for _, m := range ring.Entries() {
			if strings.Contains(m.Text, token) {
				return true
			}
		}
		return false
	})
	if !seen {
		return r.inconclusive("applicability", "an INFO line written by this test did not reach the general log buffer (http server off or log filtering): the rejoin attempt could not be read")
	}
	r.capture = newTaggedLogCapture(ring)
	return true
}

// configure sets what the test exercises, through the setters the other tests use; the runner restores the configuration. Flashback and
// every restore, reseed or force method stay off, MaxScale stays off (applicable), errant transaction and read-only protection stay as
// the cluster has them.
func (r *taggedRejoinRun) configure() {
	cl := r.cl
	for _, s := range r.servers() {
		r.prefered[s.URL] = s.IsPrefered()
	}
	cl.SetInteractive(false)
	cl.SetFailSync(false)
	cl.SetRplChecks(true)
	cl.SetCheckFalsePositiveHeartbeat(false)
	cl.SetRejoin(true)
	cl.SetRejoinFlashback(false)
	cl.SetRejoinDump(false)
	cl.Conf.AutorejoinForceRestore = false
	cl.Conf.AutorejoinZFSFlashback = false
	cl.Conf.AutorejoinLogicalBackup = false
	cl.Conf.AutorejoinPhysicalBackup = false
	cl.Conf.Autoseed = false
	cl.SetPrefMaster(r.b.URL)
	time.Sleep(2 * time.Second)
	c := cl.Conf
	r.logf("effective settings: orchestrator=%s failover-mode-interactive=%t failover-at-sync=%t check-replication-state=%t check-replication-errant-trx=%t failover-readonly-state=%t autorejoin=%t autorejoin-backup-binlog=%t autorejoin-flashback=%t autorejoin-mysqldump=%t autorejoin-force-restore=%t autorejoin-logical-backup=%t autorejoin-physical-backup=%t autorejoin-zfs-flashback=%t autoseed=%t maxscale-binlog=%t prefered=%s failover-limit=%d",
		cl.GetOrchestrator(), c.Interactive, c.FailSync, c.RplChecks, c.RplCheckErrantTrx, c.ReadOnly, c.Autorejoin, c.AutorejoinBackupBinlog, c.AutorejoinFlashback, c.AutorejoinMysqldump, c.AutorejoinForceRestore, c.AutorejoinLogicalBackup, c.AutorejoinPhysicalBackup, c.AutorejoinZFSFlashback, c.Autoseed, c.MxsBinlogOn, r.b.URL, c.FailLimit)
}

func (r *taggedRejoinRun) restorePrefered() {
	for _, s := range r.servers() {
		if s == nil {
			continue
		}
		if was, ok := r.prefered[s.URL]; ok {
			s.SetPrefered(was)
		}
	}
}

// ---- the premise ----

func (r *taggedRejoinRun) rowCount(srv *cluster.ServerMonitor, grp string) int {
	v, err := electionQuery(srv, "SELECT COUNT(*) FROM "+r.schema+".t WHERE grp=?", grp)
	if err != nil {
		return -1
	}
	n, _ := strconv.Atoi(v)
	return n
}

// taggedInsert commits n single-row transactions on the pinned session of A under the tag, GTID_NEXT back to AUTOMATIC at the end.
func (r *taggedRejoinRun) taggedInsert(grp string, n int) error {
	if err := r.sessExec("SET @@SESSION.gtid_next='AUTOMATIC:" + taggedRejoinTag + "'"); err != nil {
		return err
	}
	for i := 1; i <= n; i++ {
		if err := r.sessExec("INSERT INTO "+r.schema+".t(grp,n) VALUES(?,?)", grp, i); err != nil {
			r.sessExec("SET @@SESSION.gtid_next='AUTOMATIC'")
			return err
		}
	}
	return r.sessExec("SET @@SESSION.gtid_next='AUTOMATIC'")
}

func (r *taggedRejoinRun) receiversStoppedNow() bool {
	for _, s := range []*cluster.ServerMonitor{r.b, r.w} {
		io, sqlThread, err := electionReplicaThreads(s)
		if err != nil || io != "No" || sqlThread != "Yes" {
			return false
		}
	}
	return true
}

// buildPremise establishes, by the server, the divergence the rejoin must see. false: not established (recorded as INCONCLUSIVE).
func (r *taggedRejoinRun) buildPremise() bool {
	a, b, w := r.orig, r.b, r.w
	if err := electionExec(a, "CREATE DATABASE "+r.schema); err != nil {
		return r.inconclusive("premise", "create schema %s on %s: %s", r.schema, a.URL, err)
	}
	r.schemaOwned = true
	if err := electionExec(a, "CREATE TABLE "+r.schema+".t (id INT AUTO_INCREMENT PRIMARY KEY, grp VARCHAR(16) NOT NULL, n INT NOT NULL) ENGINE=InnoDB"); err != nil {
		return r.inconclusive("premise", "create table on %s: %s", a.URL, err)
	}
	if err := r.openSession(a); err != nil {
		return r.inconclusive("premise", "the pinned session on %s cannot be opened: %s", a.URL, err)
	}
	// the history the three servers share: a positive untagged interval (the DDL above) and one interval of the tag, both of A's UUID
	if err := r.taggedInsert("hist", taggedRejoinHistory); err != nil {
		return r.inconclusive("premise", "the tagged history cannot be committed on %s: %s", a.URL, err)
	}
	hist, err := electionGTIDExecuted(a)
	if err != nil || hist == "" {
		return r.inconclusive("premise", "the executed set of %s is unreadable (%q, %v)", a.URL, hist, err)
	}
	if !electionWait(taggedRejoinSyncWait, func() bool { return electionSubset(b, hist) && electionSubset(w, hist) }) {
		return r.inconclusive("premise", "the replicas did not execute the common history %s", hist)
	}
	untagged, tagged := gtidIntervals(hist, r.uuid, ""), gtidIntervals(hist, r.uuid, taggedRejoinTag)
	if untagged == "" || gtidTransactions(tagged) < taggedRejoinHistory {
		return r.inconclusive("premise", "the history %s does not hold a positive untagged interval (%q) and at least %d transactions under %s (%q) of %s", hist, untagged, taggedRejoinHistory, taggedRejoinTag, tagged, r.uuid)
	}
	for _, s := range []*cluster.ServerMonitor{b, w} {
		cur, _ := electionGTIDExecuted(s)
		if gtidIntervals(cur, r.uuid, "") != untagged || gtidIntervals(cur, r.uuid, taggedRejoinTag) != tagged {
			return r.inconclusive("premise", "%s does not hold A's history exactly (untagged %q tag %q): executed %q", s.URL, gtidIntervals(cur, r.uuid, ""), gtidIntervals(cur, r.uuid, taggedRejoinTag), cur)
		}
	}
	// the receivers of both replicas stop, through the replication interface; the tail is never copied
	r.receiversStopped = true
	for _, s := range []*cluster.ServerMonitor{b, w} {
		if _, err := s.ReplicationLink().StopCopyEvents(cluster.LinkByTest); err != nil {
			return r.inconclusive("premise", "stop the receiver of %s: %s", s.URL, err)
		}
	}
	if !electionWait(taggedRejoinReceiverWait, r.receiversStoppedNow) {
		return r.inconclusive("premise", "the receivers of the replicas are not seen stopped with their appliers running")
	}
	pre, err := electionGTIDExecuted(a)
	if err != nil || pre == "" {
		return r.inconclusive("premise", "the executed set of %s before the tail is unreadable (%q, %v)", a.URL, pre, err)
	}
	r.pre = pre
	for _, s := range []*cluster.ServerMonitor{b, w} {
		cur, cerr := electionGTIDExecuted(s)
		if eq, err := setsEqual(a, pre, cur); cerr != nil || err != nil || !eq {
			return r.inconclusive("premise", "%s does not hold exactly A's executed set before the tail (A %q, %s %q, equal=%t, errs=%v/%v)", s.URL, pre, s.URL, cur, eq, cerr, err)
		}
	}
	terr := r.taggedInsert("tail", taggedRejoinTail)
	r.closeSession() // GTID_NEXT back to AUTOMATIC while A is alive; nothing below uses the pinned session
	if terr != nil {
		return r.inconclusive("premise", "the tail cannot be committed on %s: %s", a.URL, terr)
	}
	post, err := electionGTIDExecuted(a)
	if err != nil || post == "" {
		return r.inconclusive("premise", "the executed set of %s after the tail is unreadable (%q, %v)", a.URL, post, err)
	}
	delta, err := subtract(a, post, pre)
	if err != nil {
		return r.inconclusive("premise", "GTID_SUBTRACT of the tail: %s", err)
	}
	r.delta = delta
	if ok, why := taggedTailOnly(delta, r.uuid, taggedRejoinTag, taggedRejoinTail); !ok {
		return r.inconclusive("premise", "%s (executed before %q, after %q): something else than the tail was committed on A", why, pre, post)
	}
	if gtidIntervals(post, r.uuid, "") != untagged {
		return r.inconclusive("premise", "the untagged interval of A changed (%q -> %q): the premise needs the same untagged endpoint", untagged, gtidIntervals(post, r.uuid, ""))
	}
	for _, s := range []*cluster.ServerMonitor{b, w} {
		// A minus the replica is exactly the tail, compared by the server (GTID_SUBSET both ways): the replica holds no part of it, whole or partial
		cur, cerr := electionGTIDExecuted(s)
		diff, err := subtract(a, post, cur)
		same := false
		if cerr == nil && err == nil {
			same, err = setsEqual(a, diff, delta)
		}
		if cerr != nil || err != nil || !same {
			return r.inconclusive("premise", "GTID_SUBTRACT(A, %s) is %q (errs=%v/%v, equal to the tail=%t), not exactly the tail %q", s.URL, diff, cerr, err, same, delta)
		}
	}
	if na, nb, nw := r.rowCount(a, "tail"), r.rowCount(b, "tail"), r.rowCount(w, "tail"); na != taggedRejoinTail || nb != 0 || nw != 0 {
		return r.inconclusive("premise", "tail rows: A %d (want %d), %s %d, %s %d (want 0)", na, taggedRejoinTail, b.URL, nb, w.URL, nw)
	}
	if !r.receiversStoppedNow() {
		return r.inconclusive("premise", "a receiver was running again before the primary was stopped")
	}
	r.check("premise", true, "A %s (UUID %s) holds %s past B %s and W %s, which hold the same history (untagged %s, %s %s); the difference is exactly the tail, the untagged endpoint is unchanged, the tail rows are on A only (%d), the receivers of both replicas are stopped", a.URL, r.uuid, delta, b.URL, w.URL, untagged, taggedRejoinTag, tagged, taggedRejoinTail)
	return true
}

// ---- the failover and the rejoin ----

func (r *taggedRejoinRun) follows(srv, source *cluster.ServerMonitor) bool {
	io, sqlThread, err := electionReplicaThreads(srv)
	if err != nil || io != "Yes" || sqlThread != "Yes" {
		return false
	}
	st, _, err := srv.ReplicationLink().Status()
	return err == nil && st.MasterHost.String == source.Host
}

// crashesOfRun are the crash records this test's failover made: the old primary, the elected replica, after the stop.
func (r *taggedRejoinRun) crashesOfRun(elected *cluster.ServerMonitor) []*cluster.Crash {
	var out []*cluster.Crash
	for _, cr := range r.cl.GetCrashes() {
		if cr != nil && cr.URL == r.orig.URL && cr.ElectedMasterURL == elected.URL && cr.UnixTimestamp >= r.tStop.Unix()-2 {
			out = append(out, cr)
		}
	}
	return out
}

func (r *taggedRejoinRun) failover() bool {
	cl := r.cl
	a, b, w := r.orig, r.b, r.w
	r.capture.start()
	ctr := r.ctr0
	wg := new(sync.WaitGroup)
	wg.Add(1)
	go cl.WaitFailover(wg)
	failoverDone := make(chan struct{})
	go func() { wg.Wait(); close(failoverDone) }()
	r.tStop = time.Now()
	r.primaryStopped = true
	if err := cl.StopDatabaseService(a); err != nil {
		r.errf("stop of %s: %s", a.URL, err)
	}
	// the on-premise stop is an SQL SHUTDOWN that reports no error: the primary is stopped when it no longer answers. A stop that is not
	// confirmed leaves the topology uncertain (the server may still stop, and the product then fail over): nothing is changed after it.
	if !electionWait(30, func() bool { v, err := electionQuery(a, "SELECT 1"); return err != nil || v != "1" }) {
		r.abandon(fmt.Sprintf("the stop of %s is not confirmed (it still answers 30 s after its stop): it may still stop and the product then fail over", a.URL))
		return r.inconclusive("failover", "the primary %s still answers 30 s after its stop: the stop is not confirmed, nothing was failed over that this test saw and nothing more is changed", a.URL)
	}
	r.stopConfirmed = true
	// from the stop until the failover is confirmed idle nothing is restarted, repointed, written or dropped: neither the recovery nor the cleanup
	// may touch a topology the failover is still changing
	r.abandon("the primary was stopped and the failover is not yet confirmed idle")
	select {
	case <-failoverDone:
	case <-time.After(taggedRejoinFailoverWait * time.Second):
	}
	if pendingWaitUntil(time.Now().Add(30*time.Second), func() bool { return !cl.IsInFailover() }).IsZero() {
		return r.check("failover-idle", false, "the failover is still active 30 s after WaitFailover: no recovery and no cleanup action is run, the lab is left for an explicit recovery")
	}
	r.resume()
	nm := cl.GetMaster()
	ro, _ := electionQuery(nm, "SELECT @@global.read_only")
	if !r.check("failover-promotion", nm != nil && nm.URL == b.URL && cl.GetFailoverCtr() == ctr+1 && ro == "0" && a.IsFailed(), "the product promoted %s (want the preferred replica %s), failover counter %d->%d, read_only=%s there, old primary failed=%t", urlOf(nm), b.URL, ctr, cl.GetFailoverCtr(), ro, a.IsFailed()) {
		return false
	}
	// the new primary holds none of the tail: asked of the server (what of the tail the executed set lacks is the tail), a failed query
	// proves nothing, and a part of the tail is as much a failure as all of it
	held, herr := tailHeld(b, r.delta)
	switch tailLostVerdict(held, herr, r.delta) {
	case "inconclusive":
		return r.inconclusive("failover-tail-lost", "whether the new primary %s holds the tail %q could not be established by the server (held=%q, err=%v)", b.URL, r.delta, held, herr)
	case "fail":
		return r.check("failover-tail-lost", false, "the new primary %s holds %s of the tail %s: the failover did not lose it, the premise of the scenario is gone", b.URL, held, r.delta)
	}
	r.check("failover-tail-lost", true, "none of the tail %s is in the executed set of the new primary %s (evaluated by the server)", r.delta, b.URL)
	followed := electionWait(taggedRejoinFollowWait, func() bool { return r.follows(w, b) })
	if !r.check("failover-witness", followed, "the witness %s follows the new primary %s", w.URL, b.URL) {
		return false
	}
	crs := r.crashesOfRun(b)
	if len(crs) != 1 {
		return r.inconclusive("crash-record", "%d crash record(s) of %s elected %s after the stop (want exactly one): the boundary the rejoin compares against was not identified", len(crs), a.URL, b.URL)
	}
	cr := crs[0]
	boundary := ""
	if cr.FailoverIOGtid != nil { // a record without a boundary is refused by boundaryProblem below
		boundary = cr.FailoverIOGtid.Sprint()
	}
	r.logf("EVIDENCE crash record: URL=%s ElectedMasterURL=%s FailoverIOGtid=%q FailoverIOGtidString=%q timestamp=%d archive=%q", cr.URL, cr.ElectedMasterURL, boundary, cr.FailoverIOGtidString, cr.UnixTimestamp, cr.ArchiveDir)
	if why := boundaryProblem(cr.FailoverIOGtid, r.pre, r.delta, r.uuid, taggedRejoinTag, cl.GetCrcTable()); why != "" {
		return r.inconclusive("crash-record", "%s: the boundary the rejoin compares against cannot serve this scenario", why)
	}
	r.crash = cr
	r.check("crash-boundary", true, "the crash record %s -> %s holds the boundary %s: the untagged and the %s identity of %s at the endpoints of the history the three servers shared (%s), before the tail %s", cr.URL, cr.ElectedMasterURL, boundary, taggedRejoinTag, r.uuid, r.pre, r.delta)
	return true
}

// restartActive says whether the restart helper this test started (StartDatabaseWaitRejoin) is still running.
func (r *taggedRejoinRun) restartActive() bool {
	if r.restart == nil {
		return false
	}
	select {
	case <-r.restart:
		return false
	default:
		return true
	}
}

// restartRunning: the restart helper is still running when this test stops waiting for it. A lifecycle operation is then in flight, so the
// topology is uncertain: the cleanup changes nothing (abandon) and no verdict is given on the rejoin branch, whatever the log shows
// (INCONCLUSIVE, a SKIP, never a PASS). The runner restores the cluster configuration when this test returns, helper running or not.
func (r *taggedRejoinRun) restartRunning(url string, endObserved bool) bool {
	if !r.restartActive() {
		return false
	}
	r.abandon(fmt.Sprintf("the restart of %s (StartDatabaseWaitRejoin) is still running", url))
	r.inconclusive("rejoin-restart", "the restart of %s (StartDatabaseWaitRejoin) is still running after the 30 s this test gave it past its wait for the rejoin (the end of the rejoin was observed: %t): a lifecycle operation is in flight, so no verdict is given on the rejoin branch and the cleanup changes nothing", url, endObserved)
	return true
}

// attemptEnded says whether the product wrote the end of the rejoin of a after the restart (the lines of the test itself are not the product).
func (r *taggedRejoinRun) attemptEnded(mark int, at rejoinAttempt) bool {
	for _, l := range r.capture.Since(mark) {
		if !strings.Contains(l, at.echo) && strings.Contains(l, rejoinEndLine(at.url)) {
			return true
		}
	}
	return false
}

func (r *taggedRejoinRun) rejoin() bool {
	cl := r.cl
	a, cr := r.orig, r.crash
	at := rejoinAttempt{url: a.URL, elected: cr.ElectedMasterURL, ts: cr.UnixTimestamp, archive: cr.ArchiveDir, boundary: cr.FailoverIOGtid.Sprint(), echo: r.name}
	r.logf("restarting %s through the product's own lifecycle, its automatic rejoin follows", a.URL)
	mark := r.capture.Mark()
	r.restart = make(chan struct{})
	go func(done chan struct{}) { defer close(done); cl.StartDatabaseWaitRejoin(a) }(r.restart)
	ended := electionWait(taggedRejoinRejoinWait, func() bool { return r.attemptEnded(mark, at) })
	// the helper waits for the rejoin with a timeout of its own: bounded here, and a helper still running when this test stops waiting is a
	// lifecycle operation in flight, so the topology is uncertain and the cleanup touches nothing
	select {
	case <-r.restart:
	case <-time.After(30 * time.Second):
	}
	if r.restartRunning(a.URL, ended) {
		return false
	}
	if !ended {
		return r.inconclusive("rejoin-branch", "no %q line within %d s of the restart of %s: the rejoin did not end or was not observed", strings.TrimSpace(rejoinEndLine(a.URL)), taggedRejoinRejoinWait, a.URL)
	}
	lines, gap := r.capture.Lines()
	rd := classifyRejoinBranch(lines, mark, at)
	r.logAttempt(rd.window)
	r.logf("EVIDENCE rejoin attempt: branch=%s initial result=%q capture gap=%t: %s", rd.branch, rd.result, gap, rd.why)
	r.reached = rd.branch == "sync" || rd.branch == "ahead"
	switch {
	case rd.branch == "inconclusive":
		return r.inconclusive("rejoin-branch", "%s", rd.why)
	case !rejoinResultFits(rd.branch, rd.result):
		r.reached = false
		return r.inconclusive("rejoin-branch", "the log shows the %s branch but the attempt recorded %q: the observation is contradictory", rd.branch, rd.result)
	case rd.branch == "sync":
		return r.check("rejoin-branch", false, "the synchronous rejoin was selected for %s although it holds %s under the tag %s past the boundary recorded at the failover (%s)", a.URL, r.delta, taggedRejoinTag, rd.why)
	}
	r.check("rejoin-branch", true, "%s", rd.why)
	// the result of the attempt is reconciled to "recovered" one monitoring tick after a failed rejoin: observed, never asserted as data repair
	wait := (cl.Conf.MonitoringTicker + 1) * 3
	electionWait(int(wait), func() bool {
		c := cl.GetLatestCrashForServer(a.URL)
		return c != nil && c.RejoinResult == cluster.RejoinResultRecovered
	})
	if c := cl.GetLatestCrashForServer(a.URL); c != nil {
		r.logf("EVIDENCE final result of the crash record of %s: %q (the initial result was %q; recovered is a reconciliation of a failed rejoin, not a repair of the data)", a.URL, c.RejoinResult, rd.result)
	}
	return true
}

// logAttempt logs the lines of the attempt, bounded.
func (r *taggedRejoinRun) logAttempt(window []string) {
	for i, l := range window {
		if i >= taggedRejoinEvidenceLines {
			r.logf("EVIDENCE attempt: more lines not shown")
			return
		}
		r.logf("EVIDENCE attempt: %s", l)
	}
}

// snapshot logs, read-only, what an operator needs to understand the state of the three servers.
func (r *taggedRejoinRun) snapshot(label string) {
	for _, s := range r.servers() {
		if s == nil {
			continue
		}
		ro, _ := electionQuery(s, "SELECT CONCAT(@@global.read_only,'/',@@global.super_read_only)")
		ge, _ := electionGTIDExecuted(s)
		line := fmt.Sprintf("%s: %s state=%s read_only/super=%s gtid_executed=%s rows hist=%d tail=%d", label, s.URL, s.State, ro, ge, r.rowCount(s, "hist"), r.rowCount(s, "tail"))
		if io, sqlThread, err := electionReplicaThreads(s); err == nil {
			line += fmt.Sprintf(" io=%s sql=%s", io, sqlThread)
			if st, _, err := s.ReplicationLink().Status(); err == nil {
				line += fmt.Sprintf(" source=%s last_io_error=%q last_sql_error=%q", st.MasterHost.String, st.LastIOError.String, st.LastSQLError.String)
			}
		}
		r.logf("EVIDENCE %s", line)
	}
}

// ---- cleanup ----

// leftBehind says what this test leaves on the servers when it does not clean up.
func (r *taggedRejoinRun) leftBehind() string {
	out := fmt.Sprintf("Left as they are: schema %s on %s (created by this run: %t), the receivers of %s and %s (stopped by this run: %t)", r.schema, urlOf(r.orig), r.schemaOwned, urlOf(r.b), urlOf(r.w), r.receiversStopped)
	if r.delta != "" {
		out += fmt.Sprintf(", the tail %s under the tag %s that only %s holds", r.delta, taggedRejoinTag, urlOf(r.orig))
	}
	return out + "."
}

// refuseCleanup logs why nothing is done: the topology is not one this test positively identified, and nothing is changed in one it
// cannot name. The server preferred flags this test set are left as they are, which is a change this test made and no cleanup undoes.
// A cleanup that did not run is recorded as INCONCLUSIVE (a SKIP): it never leaves a PASS, and a FAIL established before stays a FAIL.
func (r *taggedRejoinRun) refuseCleanup(why string) {
	r.errf("cleanup NOT RUN: %s. Nothing is started, repointed, switched back, written or dropped, and the preferred-server flags this test set (%s preferred) are left as they are. The runner restores the cluster configuration when this test returns whatever is still running (a failover or a restart that has not ended is not protected from that). %s The disposable cluster needs an explicit recovery or disposal.", why, urlOf(r.b), r.leftBehind())
	r.inconclusive("cleanup", "not run: %s", why)
}

// cleanupBlocked says why no cleanup action may run whatever the topology looks like: what this test caused is not confirmed idle
// (abandoned), or a failover is active now. It is one check at the decision point, not a lock: it does not make the cleanup atomic against a
// lifecycle operation that starts after it.
func (r *taggedRejoinRun) cleanupBlocked(failoverActive bool) string {
	switch {
	case r.abandoned != "":
		return r.abandoned
	case failoverActive:
		return "a failover is active: the topology is being changed by the product"
	}
	return ""
}

// cleanup acts only on a topology it has positively identified: the primary is A and no failover happened (the receivers started again take the
// tail and everything converges), or a failover confirmed idle replaced the primary (diverged on purpose, never repaired). Anything else is left
// untouched, and an active failover or an abandoned run is refused before the preferred flags, the service, the replication or the schema are touched.
func (r *taggedRejoinRun) cleanup() {
	r.closeSession()
	if r.capture != nil {
		r.capture.Stop()
	}
	if r.orig == nil {
		return
	}
	r.snapshot("before-cleanup")
	cl := r.cl
	if why := r.cleanupBlocked(cl.IsInFailover()); why != "" {
		r.refuseCleanup(why)
		return
	}
	m, ctr := cl.GetMaster(), cl.GetFailoverCtr()
	switch {
	case m == nil:
		r.refuseCleanup(fmt.Sprintf("no primary is known (it was %s)", r.orig.URL))
	case m.URL == r.orig.URL && ctr == r.ctr0:
		defer r.restorePrefered()
		r.cleanupNoFailover()
	case m.URL != r.orig.URL && r.primaryStopped && r.stopConfirmed && ctr > r.ctr0:
		defer r.restorePrefered()
		r.cleanupReplaced()
	default:
		r.refuseCleanup(fmt.Sprintf("the topology is not one this test can name: primary %s (it was %s), failover counter %d (it was %d), primary stopped by this test %t, stop confirmed %t", urlOf(m), r.orig.URL, ctr, r.ctr0, r.primaryStopped, r.stopConfirmed))
	}
}

// cleanupReplaced: the failover replaced the primary. The topology is diverged on purpose and is never repaired here (no switchback, no drop, no
// reset, no empty transaction). The service state is put back: a primary this test stopped and that is still down is started again, once.
func (r *taggedRejoinRun) cleanupReplaced() {
	cl := r.cl
	if r.orig.IsFailed() {
		if r.restart != nil {
			r.logf("cleanup: %s is down after the restart this test issued: it is not started a second time", r.orig.URL)
		} else {
			r.logf("cleanup: %s is still down after the failover: starting it (the product's rejoin follows)", r.orig.URL)
			cl.StartDatabaseWaitRejoin(r.orig)
		}
	}
	r.errf("TOPOLOGY DIVERGED: %s holds %s under the tag %s that the primary %s never had (schema %s kept as the evidence). Nothing was repaired, whichever build ran and whatever the rejoin recorded: this cluster must be disposed or recovered by an operator, it is not a clean cluster.", r.orig.URL, r.delta, taggedRejoinTag, urlOf(cl.GetMaster()), r.schema)
}

// cleanupNoFailover: A is the primary and no failover happened (started again when this test stopped it), so the receivers started again
// take the tail and everything converges.
func (r *taggedRejoinRun) cleanupNoFailover() {
	cl := r.cl
	answers := func() bool { v, err := electionQuery(r.orig, "SELECT 1"); return err == nil && v == "1" }
	if r.primaryStopped && !electionWait(taggedRejoinSyncWait, answers) {
		r.logf("cleanup: %s is down and no failover replaced it: starting it", r.orig.URL)
		cl.StartDatabaseService(r.orig)
		electionWait(taggedRejoinSyncWait, answers)
	}
	if r.receiversStopped {
		for _, s := range []*cluster.ServerMonitor{r.b, r.w} {
			if _, err := s.ReplicationLink().Start(cluster.LinkByTest); err != nil {
				r.errf("cleanup: start the receiver of %s: %s", s.URL, err)
			}
		}
	}
	electionWait(taggedRejoinSyncWait, func() bool {
		for _, s := range []*cluster.ServerMonitor{r.b, r.w} {
			if io, sqlThread, err := electionReplicaThreads(s); err != nil || io != "Yes" || sqlThread != "Yes" {
				return false
			}
		}
		return true
	})
	if want, err := electionGTIDExecuted(r.orig); err == nil && want != "" {
		synced := electionWait(taggedRejoinSyncWait, func() bool { return electionSubset(r.b, want) && electionSubset(r.w, want) })
		r.check("cleanup-converged", synced, "the replicas executed every transaction of the primary %s (%s)", r.orig.URL, want)
		if synced && r.schemaOwned {
			if err := electionExec(r.orig, "DROP DATABASE "+r.schema); err != nil {
				r.errf("cleanup: drop %s on %s: %s", r.schema, r.orig.URL, err)
			} else {
				r.logf("cleanup: dropped %s on %s (no failover happened and the replicas are converged)", r.schema, r.orig.URL)
			}
		}
	}
}

func (r *taggedRejoinRun) run() bool {
	if !r.applicable() {
		return true // SKIP: nothing was changed
	}
	r.logf("cluster %s: primary A %s (UUID %s), preferred replica B %s, witness W %s, tag %s", r.cl.Name, r.orig.URL, r.uuid, r.b.URL, r.w.URL, taggedRejoinTag)
	defer r.cleanup()
	r.configure()
	if !r.buildPremise() {
		return true // INCONCLUSIVE (recorded): no failover without the premise
	}
	if !r.failover() {
		return len(r.failed) == 0
	}
	r.rejoin()
	return len(r.failed) == 0
}

// capture start: the first snapshot is the ring as it is, never part of the capture.
func (c *taggedLogCapture) start() {
	c.feed(c.ring.Entries())
	c.started = true
	go c.run()
}
