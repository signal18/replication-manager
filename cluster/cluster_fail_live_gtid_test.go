package cluster

import (
	"database/sql"
	"fmt"
	"hash/crc64"
	"reflect"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/gtid"
	"github.com/signal18/replication-manager/utils/version"
)

// PR #2464 / #2451: CHARACTERIZATION of the election of a MySQL or Percona replica while the primary is ALIVE (the live branch of
// electSwitchoverCandidate and of electFailoverCandidate). Nothing here changes production code.
//
// The two live branches rank a replica by `sl.SlaveGtid.GetSeqDomainIdNos(cluster.master.DomainID)`. For a MySQL or Percona primary the
// DomainID is 0, so the expression keeps the UNTAGGED groups of EVERY UUID and drops every TAGGED group: a MariaDB domain filter applied to
// MySQL identities, where the namespace of a sequence is the UUID plus the optional tag (a tag is not a continuation of a stream, and the
// same tag under two UUIDs is two sequences). Two symptoms follow: the progress of the primary's own tagged groups is not counted (the A2
// runtime finding), and the untagged progress of an unrelated UUID is (an external source's origin).
//
// Test review after the correction (documented, outcomes of the original 56 leaves unchanged): cases whose correct outcome is a UNIQUE winner also run with the
// candidates listed in the reverse order (bothOrders), and the guard "same tag under an unrelated UUID" was rebuilt so that the primary's own identities decide it
// (its first version tied and passed through the preferred host / the listing order). Cases that pin a tie keep their order: the tie is decided by the listing by contract.
//
// The tests drive the real election functions on the fixtures of newElectionCluster (struct fixtures, one sqlmock for the LOG_BIN read), and
// assert the returned candidate, never a helper. They do NOT establish: what a real Refresh reads, the freshness of the primary's reference,
// the catch-up of the promoted replica or the preservation of transactions (those are runtime properties; the A2 runtime run showed the
// five tagged transactions absent from the new primary and present on the old primary and the other replica). Three groups:
//
//	TestLiveGTIDRoot...                       facts of the cause (pass on the current code)
//	TestLiveGTIDMustRank...                   outcomes a correction must give (fail on the current code, for the domain filter)
//	TestLiveGTIDPreserved / ...Guards / Pins  outcomes that hold now and must keep holding

const (
	liveU   = "8501a198-ee26-11f1-a863-321ec875402d" // the live primary's UUID (the A2 runtime fixture)
	liveOld = "0a1b2c3d-1111-11f1-8888-aabbccddeeff" // a previous primary, still in the live primary's history
	liveX   = "981e038e-ee27-11f1-bf18-faa7b9ee2fd7" // an independent external source
)

// the A2 runtime fixture (native sets captured on MySQL 8.4.13)
var (
	liveRef17 = liveU + ":1-22:tag_alpha:1-3:5-6:tag_beta:1-17" // the primary
	liveA12   = liveU + ":1-22:tag_alpha:1-3:5-6:tag_beta:1-12" // replica A: behind in tag_beta only
	liveB17   = liveU + ":1-22:tag_alpha:1-3:5-6:tag_beta:1-17" // replica B: current
)

type liveCand struct {
	url        string
	pos        string
	executed   string
	retrieved  string // "" = the executed set
	ioStopped  bool
	sqlStopped bool // makes the candidate ineligible (SQL thread stopped, check-replication-state on)
	preferred  bool
	attributed bool // the managed channel has the live primary as its source: the identities of its Retrieved set belong to the primary's history
}

type liveCase struct {
	name        string
	flavor      string // MySQL (default), Percona, MariaDB
	ref         string // the live primary's gtid_executed as the monitor last read it ("" = unavailable)
	own         string // the live primary's UUID ("" = unknown)
	noRplChecks bool   // check-replication-state=false, the isolated condition of the A2 run
	prefMaster  string // cluster-level preferred host (switchover rigging)
	cands       []liveCand
	want        int
	bothOrders  bool // also run with the candidates listed in the reverse order (want follows the candidate): the outcome must not depend on the listing
}

func (c liveCase) reversed() liveCase {
	r := c
	r.cands = make([]liveCand, len(c.cands))
	for i, x := range c.cands {
		r.cands[len(c.cands)-1-i] = x
	}
	if c.want >= 0 {
		r.want = len(c.cands) - 1 - c.want
	}
	r.name += " (reverse order)"
	return r
}

func (c liveCase) build(t *testing.T) (*Cluster, []*ServerMonitor) {
	t.Helper()
	var cs []electionCand
	for _, x := range c.cands {
		ret := x.retrieved
		if ret == "" {
			ret = x.executed
		}
		e := electionCand{url: x.url, file: "mysql-bin.000001", pos: x.pos, io: "Yes", sql: "Yes", retrieved: ret, executed: x.executed, prefered: x.preferred}
		if c.flavor == "MariaDB" {
			e.file = "mariadb-bin.000001"
		}
		if x.ioStopped {
			e.io = "No"
		}
		if x.sqlStopped {
			e.sql = "No"
		}
		cs = append(cs, e)
	}
	flavor, major, minor := c.flavor, 8, 4
	if flavor == "" {
		flavor = "MySQL"
	}
	if flavor == "MariaDB" {
		major, minor = 11, 8
	}
	cl, l := newElectionCluster(t, flavor, major, minor, false, cs...)
	cl.Conf.RplChecks = !c.noRplChecks
	cl.Conf.PrefMaster = c.prefMaster
	crc := cl.GetCrcTable()
	if flavor != "MariaDB" {
		if c.ref != "" {
			cl.master.GTIDBinlogPos = gtid.NewMySQLList(c.ref, crc)
		}
		if c.own != "" {
			cl.master.HashUUID = crc64.Checksum([]byte(strings.ToUpper(c.own)), crc)
		}
	}
	// attribution of the candidates whose managed channel is the live primary (the topology's own resolution, GetMasterFromReplication)
	cl.master.ServerID = 1
	for i, x := range c.cands {
		s := l[i]
		s.ServerID = uint64(10 + i)
		if !x.attributed {
			continue
		}
		ret := x.retrieved
		if ret == "" {
			ret = x.executed
		}
		io, sqlRun := "Yes", "Yes"
		if x.ioStopped {
			io = "No"
		}
		if x.sqlStopped {
			sqlRun = "No"
		}
		s.Replications = s.replicationsOfRows(dbhelper.SlaveStatus{
			ConnectionName:      sql.NullString{String: "", Valid: true},
			MasterHost:          sql.NullString{String: "m", Valid: true},
			MasterPort:          sql.NullString{String: "3306", Valid: true},
			MasterServerID:      1,
			MasterLogFile:       sql.NullString{String: "mysql-bin.000001", Valid: true},
			ReadMasterLogPos:    sql.NullString{String: x.pos, Valid: true},
			SlaveIORunning:      sql.NullString{String: io, Valid: true},
			SlaveSQLRunning:     sql.NullString{String: sqlRun, Valid: true},
			SecondsBehindMaster: sql.NullInt64{Int64: 0, Valid: true},
			GtidIOPos:           sql.NullString{String: ret, Valid: ret != ""},
			RetrievedGtidSet:    sql.NullString{String: ret, Valid: ret != ""},
			ExecutedGtidSet:     sql.NullString{String: x.executed, Valid: x.executed != ""},
			UsingGtid:           sql.NullString{String: x.executed, Valid: x.executed != ""},
			GtidSlavePos:        sql.NullString{String: x.executed, Valid: x.executed != ""},
		})
	}
	return cl, l
}

// liveSums prints, per candidate, the two sums the ranking could use: the untagged groups of every UUID (the current expression) and every
// group (what the candidate holds in all identities).
func liveSums(l []*ServerMonitor) string {
	var b strings.Builder
	for i, s := range l {
		if s.SlaveGtid == nil {
			fmt.Fprintf(&b, " [%d %s nil]", i, s.URL)
			continue
		}
		fmt.Fprintf(&b, " [%d %s domain0=%d all-identities=%d]", i, s.URL, gSum(s.SlaveGtid.GetSeqDomainIdNos(0)), gSum(s.SlaveGtid.GetSeqNos()))
	}
	return b.String()
}

// elect runs one live branch. mode: "switchover" (electSwitchoverCandidate) or "failover-live" (electFailoverCandidate with the primary alive).
// It first asserts that the fixture's eligibility is what the case says, so that a result cannot come from an eligibility failure.
func (c liveCase) elect(t *testing.T, mode string) (int, *Cluster, []*ServerMonitor) {
	t.Helper()
	cl, l := c.build(t)
	for i, s := range l {
		got := cl.isSlaveElectable(s, false)
		if mode == "switchover" {
			got = got && cl.isSlaveElectableForSwitchover(s, false)
		}
		if want := !c.cands[i].sqlStopped; got != want {
			t.Fatalf("setup: candidate %d %s eligible=%v, the fixture says %v (an eligibility failure, not a ranking result)", i, s.URL, got, want)
		}
	}
	if mode == "switchover" {
		return cl.electSwitchoverCandidate(l, true), cl, l
	}
	return cl.electFailoverCandidate(l, true), cl, l
}

var liveModes = []string{"switchover", "failover-live"}

func (c liveCase) check(t *testing.T) {
	t.Helper()
	for _, mode := range liveModes {
		t.Run(mode, func(t *testing.T) {
			got, _, l := c.elect(t, mode)
			if got != c.want {
				t.Errorf("%s: elected %d, want %d;%s", c.name, got, c.want, liveSums(l))
			}
		})
	}
	if c.bothOrders {
		r := c.reversed()
		for _, mode := range liveModes {
			t.Run("reverse order "+mode, func(t *testing.T) {
				got, _, l := r.elect(t, mode)
				if got != r.want {
					t.Errorf("%s: elected %d, want %d;%s", r.name, got, r.want, liveSums(l))
				}
			})
		}
	}
}

// the A2 candidates: A (first, receiver stopped, behind in tag_beta only), B (current). In failover-live the first candidate is the
// preferred host so that a tie is deterministic (sort.Slice is not stable).
func liveA2(flavor string) liveCase {
	return liveCase{name: "A2 tag-only lag", flavor: flavor, ref: liveRef17, own: liveU, noRplChecks: true, bothOrders: true, want: 1, cands: []liveCand{
		{url: "a", pos: "1000000011335", executed: liveA12, ioStopped: true, preferred: true},
		{url: "b", pos: "1000000012810", executed: liveB17}}}
}

// ---- group 1: the cause, as facts (pass on the current code) -------------------------------------------------------------------------

func TestLiveGTIDRootCauseDomainFilter(t *testing.T) {
	c := liveA2("MySQL")
	for _, mode := range liveModes {
		t.Run(mode+" eligibility and sums", func(t *testing.T) {
			_, _, l := c.elect(t, mode) // asserts both candidates eligible
			d0a, d0b := gSum(l[0].SlaveGtid.GetSeqDomainIdNos(0)), gSum(l[1].SlaveGtid.GetSeqDomainIdNos(0))
			alla, allb := gSum(l[0].SlaveGtid.GetSeqNos()), gSum(l[1].SlaveGtid.GetSeqNos())
			if d0a != 22 || d0b != 22 {
				t.Fatalf("domain-0 sums %d/%d, want the tie 22/22 of the A2 run;%s", d0a, d0b, liveSums(l))
			}
			if alla != 40 || allb != 45 {
				t.Fatalf("all-identity sums %d/%d, want 40/45;%s", alla, allb, liveSums(l))
			}
		})
	}
	// control: the same five transactions untagged. The domain-0 sums differ and the current code elects B: the setup is sound and only the
	// tag makes the difference.
	ctl := liveCase{name: "control: untagged delta", ref: liveU + ":1-27:tag_alpha:1-3:5-6:tag_beta:1-12", own: liveU, noRplChecks: true, bothOrders: true, want: 1, cands: []liveCand{
		{url: "a", pos: "1000000011335", executed: liveA12, ioStopped: true, preferred: true},
		{url: "b", pos: "1000000012810", executed: liveU + ":1-27:tag_alpha:1-3:5-6:tag_beta:1-12"}}}
	ctl.check(t)
}

// ---- group 2: outcomes a correction must give (fail on the current code, for the domain filter) ---------------------------------------

func TestLiveGTIDMustRankTaggedProgress(t *testing.T) {
	liveA2("MySQL").check(t)
	t.Run("percona", func(t *testing.T) { liveA2("Percona").check(t) })
	// two tags of the same UUID are two sequences: ahead in one of them only
	t.Run("ahead in tag_alpha only", func(t *testing.T) {
		liveCase{name: "ahead in tag_alpha", ref: liveU + ":1-22:tag_alpha:1-9:tag_beta:1-12", own: liveU, noRplChecks: true, bothOrders: true, want: 1, cands: []liveCand{
			{url: "x", pos: "100", executed: liveU + ":1-22:tag_alpha:1-6:tag_beta:1-12", ioStopped: true, preferred: true},
			{url: "y", pos: "200", executed: liveU + ":1-22:tag_alpha:1-9:tag_beta:1-12"}}}.check(t)
	})
	t.Run("ahead in tag_beta only", func(t *testing.T) {
		liveCase{name: "ahead in tag_beta", ref: liveU + ":1-22:tag_alpha:1-9:tag_beta:1-12", own: liveU, noRplChecks: true, bothOrders: true, want: 1, cands: []liveCand{
			{url: "x", pos: "100", executed: liveU + ":1-22:tag_alpha:1-9:tag_beta:1-7", ioStopped: true, preferred: true},
			{url: "y", pos: "200", executed: liveU + ":1-22:tag_alpha:1-9:tag_beta:1-12"}}}.check(t)
	})
	// the same tag under the current UUID and under a previous primary's UUID that is part of the primary's history: two sequences. The
	// previous primary's tagged sequence is equal on both candidates; a merge or a maximum by tag alone would hide the difference in the
	// current UUID's sequence.
	t.Run("historical UUID carrying the same tag", func(t *testing.T) {
		hist := liveOld + ":1-10:tag_beta:1-30,"
		liveCase{name: "historical same tag", ref: hist + liveU + ":1-22:tag_beta:1-17", own: liveU, noRplChecks: true, bothOrders: true, want: 1, cands: []liveCand{
			{url: "x", pos: "100", executed: hist + liveU + ":1-22:tag_beta:1-12", ioStopped: true, preferred: true},
			{url: "y", pos: "200", executed: hist + liveU + ":1-22:tag_beta:1-17"}}}.check(t)
	})
}

// the untagged progress of an UNRELATED UUID is not the progress of the primary's history. The candidate that also replicates an external
// source holds more in total (50 against 33) and less of the primary's own (23 against 33). The fixture carries no errant-transaction state: in
// production the errant check excludes that candidate from a switchover, so this is the isolated condition of the Phase B runs (unit level only:
// no live runtime run of it exists).
func TestLiveGTIDMustNotCountUnrelatedUntaggedUUID(t *testing.T) {
	liveCase{name: "external untagged UUID", ref: liveU + ":1-33", own: liveU, noRplChecks: true, bothOrders: true, want: 0, cands: []liveCand{
		{url: "b", pos: "200", executed: liveU + ":1-33"},
		{url: "c", pos: "100", executed: liveU + ":1-23," + liveX + ":1-27", ioStopped: true}}}.check(t)
}

// the scalar contract of the existing score (a sum of upper endpoints over the identities, not interval containment), stated for the live
// branch as the failed-primary branch already states it. A is ahead in the untagged group, B in a tag: neither contains the other and the
// sum decides (37 against 39). Kept in its own function so that it can be dropped without touching the cause.
func TestLiveGTIDScalarContractAcrossIdentities(t *testing.T) {
	liveCase{name: "untagged ahead vs tag ahead", ref: liveU + ":1-25:tag_beta:1-17", own: liveU, noRplChecks: true, bothOrders: true, want: 1, cands: []liveCand{
		{url: "x", pos: "100", executed: liveU + ":1-25:tag_beta:1-12", ioStopped: true, preferred: true},
		{url: "y", pos: "200", executed: liveU + ":1-22:tag_beta:1-17"}}}.check(t)
}

// stale reference: the primary's last refresh predates the first transaction of a tag. With the reference alone the tag is not relevant; the
// identities of the Retrieved sets of the replicas attributed to the primary (the third source of the failed-primary reference) add it. Design
// point D2 of the report: expected 1 with that membership, 0 (the tie) without.
func TestLiveGTIDStaleReferenceRetrievedMembership(t *testing.T) {
	liveCase{name: "stale reference, attributed Retrieved membership", ref: liveU + ":1-22", own: liveU, noRplChecks: true, bothOrders: true, want: 1, cands: []liveCand{
		{url: "x", pos: "100", executed: liveU + ":1-22:tag_beta:1-12", ioStopped: true, preferred: true, attributed: true},
		{url: "y", pos: "200", executed: liveU + ":1-22:tag_beta:1-17", attributed: true}}}.check(t)
}

// the existing refusal contract on the failover side (TestElectFailoverMySQLRanksByGTID, case 3): the most advanced replica is ineligible, so
// the lagging eligible one is NOT elected and the answer is -1. The live branch of electFailoverCandidate is reached by isFoundCandidateMaster
// (the FoundCandidateMaster gate, which only tests -1): once tagged progress counts, a replica ahead only in a tag and ineligible makes the
// gate answer -1 where the current code answers "found". A visible gating change, in line with the failed-primary contract. The switchover
// excludes an ineligible candidate before ranking and is unchanged.
func TestLiveGTIDFailoverGateWithIneligibleTagLeader(t *testing.T) {
	c := liveCase{name: "tag leader ineligible", ref: liveRef17, own: liveU, want: -1, cands: []liveCand{
		{url: "a", pos: "100", executed: liveA12, preferred: true},
		{url: "b", pos: "200", executed: liveB17, sqlStopped: true}}}
	t.Run("failover-live", func(t *testing.T) {
		got, _, l := c.elect(t, "failover-live")
		if got != -1 {
			t.Errorf("elected %d, want -1 (the tag leader is ineligible: no lagging replica is elected);%s", got, liveSums(l))
		}
	})
	t.Run("switchover unchanged", func(t *testing.T) {
		got, _, l := c.elect(t, "switchover")
		if got != 0 {
			t.Errorf("switchover elected %d, want 0 (ineligible candidates are excluded before ranking);%s", got, liveSums(l))
		}
	})
}

// ---- group 3: outcomes that hold now and must keep holding -------------------------------------------------------------------------

func TestLiveGTIDPreserved(t *testing.T) {
	for _, flavor := range []string{"MySQL", "Percona"} {
		t.Run(flavor+" ordinary untagged", func(t *testing.T) {
			liveCase{name: "untagged", flavor: flavor, ref: liveU + ":1-9", own: liveU, want: 1, cands: []liveCand{
				{url: "x", pos: "100", executed: liveU + ":1-5"}, {url: "y", pos: "200", executed: liveU + ":1-9"}}}.check(t)
		})
	}
	t.Run("legitimate historical UUID, untagged", func(t *testing.T) {
		liveCase{name: "history untagged", ref: liveOld + ":1-10," + liveU + ":1-9", own: liveU, want: 1, cands: []liveCand{
			{url: "x", pos: "100", executed: liveOld + ":1-10," + liveU + ":1-5"}, {url: "y", pos: "200", executed: liveOld + ":1-10," + liveU + ":1-9"}}}.check(t)
	})
	t.Run("a lagging historical UUID is progress too", func(t *testing.T) {
		liveCase{name: "history lag", ref: liveOld + ":1-10," + liveU + ":1-9", own: liveU, want: 1, cands: []liveCand{
			{url: "x", pos: "100", executed: liveOld + ":1-7," + liveU + ":1-9"}, {url: "y", pos: "200", executed: liveOld + ":1-10," + liveU + ":1-9"}}}.check(t)
	})
	// reference unavailable: today's exact expression, so an untagged difference still decides
	t.Run("no reference, untagged difference", func(t *testing.T) {
		liveCase{name: "no reference untagged", want: 1, cands: []liveCand{
			{url: "x", pos: "100", executed: liveU + ":1-5"}, {url: "y", pos: "200", executed: liveU + ":1-9"}}}.check(t)
	})
	// preferred host of the switchover: returned before any ranking
	t.Run("switchover preferred host is returned before ranking", func(t *testing.T) {
		c := liveCase{name: "preferred", ref: liveU + ":1-9", own: liveU, prefMaster: "a", cands: []liveCand{
			{url: "a", pos: "100", executed: liveU + ":1-5"}, {url: "b", pos: "200", executed: liveU + ":1-9"}}}
		if got, _, l := c.elect(t, "switchover"); got != 0 {
			t.Errorf("elected %d, want 0 (the preferred host);%s", got, liveSums(l))
		}
	})
	// the ineligible tag leader is excluded before ranking in a switchover
	t.Run("switchover excludes an ineligible candidate first", func(t *testing.T) {
		c := liveCase{name: "ineligible leader", ref: liveRef17, own: liveU, cands: []liveCand{
			{url: "a", pos: "100", executed: liveA12}, {url: "b", pos: "200", executed: liveB17, sqlStopped: true}}}
		if got, _, l := c.elect(t, "switchover"); got != 0 {
			t.Errorf("elected %d, want 0;%s", got, liveSums(l))
		}
	})
	// MariaDB: the domain of the primary decides, the other domains are not counted (a domain is a stream there)
	t.Run("MariaDB multi-domain: the primary's domain decides", func(t *testing.T) {
		liveCase{name: "mariadb domain", flavor: "MariaDB", want: 1, cands: []liveCand{
			{url: "x", pos: "100", executed: "0-1-100,1-1-600"}, {url: "y", pos: "200", executed: "0-1-120,1-1-10"}}}.check(t)
	})
}

// guards against a wrong correction: they pass now only because tags are not counted at all.
func TestLiveGTIDGuards(t *testing.T) {
	// the same tag under an UNRELATED UUID is another sequence: it must add nothing, whatever its endpoint. x holds one more untagged
	// transaction of the primary's own UUID, y holds 40 transactions of the same tag under another UUID. (The first version of this guard
	// tied on the primary's identities and passed through the preferred host / the listing order: a dependence on the candidate order.)
	t.Run("same tag under an unrelated UUID adds nothing", func(t *testing.T) {
		liveCase{name: "same tag, unrelated UUID", ref: liveU + ":1-23:tag_beta:1-12", own: liveU, noRplChecks: true, bothOrders: true, want: 0, cands: []liveCand{
			{url: "x", pos: "100", executed: liveU + ":1-23:tag_beta:1-12", preferred: true},
			{url: "y", pos: "200", executed: liveU + ":1-22:tag_beta:1-12," + liveX + ":tag_beta:1-40"}}}.check(t)
	})
	// an unrelated UUID's TAGGED progress cannot reverse a ranking decided by the primary's own (untagged) identity: x holds 90 transactions of
	// a tag under another UUID and 3 fewer of the primary's own untagged sequence
	t.Run("unrelated tagged UUID cannot reverse the ranking", func(t *testing.T) {
		liveCase{name: "unrelated tagged", ref: liveU + ":1-25", own: liveU, noRplChecks: true, bothOrders: true, want: 1, cands: []liveCand{
			{url: "x", pos: "100", executed: liveU + ":1-22," + liveX + ":tag_beta:1-90", ioStopped: true},
			{url: "y", pos: "200", executed: liveU + ":1-25"}}}.check(t)
	})
}

// pinned limitations of the minimal design (documented, not endorsed)
func TestLiveGTIDPins(t *testing.T) {
	// the reference is unavailable: the legacy expression ranks, so a tag-only lag ties and the first candidate wins (as today)
	t.Run("no reference: a tag-only lag still ties", func(t *testing.T) {
		liveCase{name: "no reference, tag-only lag", noRplChecks: true, want: 0, cands: []liveCand{
			{url: "a", pos: "100", executed: liveA12, ioStopped: true, preferred: true}, {url: "b", pos: "200", executed: liveB17}}}.check(t)
	})
	// stale reference without attributed Retrieved membership: the new tag is not relevant yet, the tie remains
	t.Run("stale reference, no membership: the tie remains", func(t *testing.T) {
		liveCase{name: "stale reference, unattributed", ref: liveU + ":1-22", own: liveU, noRplChecks: true, want: 0, cands: []liveCand{
			{url: "x", pos: "100", executed: liveU + ":1-22:tag_beta:1-12", ioStopped: true, preferred: true},
			{url: "y", pos: "200", executed: liveU + ":1-22:tag_beta:1-17"}}}.check(t)
	})
	// the live contract ranks EXECUTED progress: B received 9-16 but applied 1-8, A applied 1-12 with its receiver stopped. Under
	// max(executed, retrieved) the answer would be B (and B's relay log is applied before the promotion); under executed it is A, which cannot
	// receive the rest. The trade-off of design point D3, pinned at the existing contract.
	t.Run("executed contract: applied progress decides over received", func(t *testing.T) {
		liveCase{name: "executed vs retrieved", ref: liveU + ":1-16", own: liveU, noRplChecks: true, want: 0, cands: []liveCand{
			{url: "a", pos: "1000", executed: liveU + ":1-12", ioStopped: true, preferred: true},
			{url: "b", pos: "2000", executed: liveU + ":1-8", retrieved: liveU + ":1-16"}}}.check(t)
	})
}

// ---- the arithmetic of the proposed design, with the EXISTING helpers unchanged ----------------------------------------------------------
//
// Narrow test: it shows what buildFailedPrimaryGTID + failedPrimaryGTID.progress(executed, nil) give for the fixtures above (the identities of the
// live primary's reference, optionally the Retrieved identities of its attributed replicas, and the executed set of each candidate). It does
// NOT drive the election and is not evidence that a correction works: it establishes that the existing helper, with no change of semantics,
// yields the outcomes of the expected-outcome column, and where it does not (the stale reference without membership).
func liveDesignScores(t *testing.T, c liveCase, membership bool) []uint64 {
	t.Helper()
	cl, l := c.build(t)
	crc := cl.GetCrcTable()
	var ref *gtid.List
	if c.ref != "" {
		ref = gtid.NewMySQLList(c.ref, crc)
	}
	var own uint64
	if c.own != "" {
		own = crc64.Checksum([]byte(strings.ToUpper(c.own)), crc)
	}
	var retrieved []*gtid.List
	if membership {
		for i, x := range c.cands {
			if x.attributed {
				ret := x.retrieved
				if ret == "" {
					ret = x.executed
				}
				_ = i
				retrieved = append(retrieved, gtid.NewMySQLList(ret, crc))
			}
		}
	}
	rel := buildFailedPrimaryGTID(ref, own, retrieved)
	out := make([]uint64, len(l))
	for i, s := range l {
		out[i] = gSum(rel.progress(s.SlaveGtid, nil))
	}
	return out
}

func TestLiveGTIDProposedDesignArithmetic(t *testing.T) {
	type tc struct {
		name       string
		c          liveCase
		membership bool
		want       []uint64 // scores of the candidates, in order
	}
	a2 := liveA2("MySQL")
	for _, x := range []tc{
		{"A2 tag-only lag", a2, false, []uint64{40, 45}},
		{"ahead in tag_alpha only", liveCase{ref: liveU + ":1-22:tag_alpha:1-9:tag_beta:1-12", own: liveU, cands: []liveCand{{url: "x", executed: liveU + ":1-22:tag_alpha:1-6:tag_beta:1-12"}, {url: "y", executed: liveU + ":1-22:tag_alpha:1-9:tag_beta:1-12"}}}, false, []uint64{40, 43}},
		{"historical UUID, same tag", liveCase{ref: liveOld + ":1-10:tag_beta:1-30," + liveU + ":1-22:tag_beta:1-17", own: liveU, cands: []liveCand{
			{url: "x", executed: liveOld + ":1-10:tag_beta:1-30," + liveU + ":1-22:tag_beta:1-12"}, {url: "y", executed: liveOld + ":1-10:tag_beta:1-30," + liveU + ":1-22:tag_beta:1-17"}}}, false, []uint64{74, 79}},
		{"external untagged UUID is not counted", liveCase{ref: liveU + ":1-33", own: liveU, cands: []liveCand{{url: "b", executed: liveU + ":1-33"}, {url: "c", executed: liveU + ":1-23," + liveX + ":1-27"}}}, false, []uint64{33, 23}},
		{"same tag under an unrelated UUID is not counted", liveCase{ref: liveU + ":1-22:tag_beta:1-12", own: liveU, cands: []liveCand{{url: "x", executed: liveU + ":1-22:tag_beta:1-12"}, {url: "y", executed: liveU + ":1-22:tag_beta:1-12," + liveX + ":tag_beta:1-40"}}}, false, []uint64{34, 34}},
		{"scalar sum, untagged ahead vs tag ahead", liveCase{ref: liveU + ":1-25:tag_beta:1-17", own: liveU, cands: []liveCand{{url: "x", executed: liveU + ":1-25:tag_beta:1-12"}, {url: "y", executed: liveU + ":1-22:tag_beta:1-17"}}}, false, []uint64{37, 39}},
		{"stale reference, no membership: the new tag is not relevant", liveCase{ref: liveU + ":1-22", own: liveU, cands: []liveCand{
			{url: "x", executed: liveU + ":1-22:tag_beta:1-12", attributed: true}, {url: "y", executed: liveU + ":1-22:tag_beta:1-17", attributed: true}}}, false, []uint64{22, 22}},
		{"stale reference, attributed Retrieved membership", liveCase{ref: liveU + ":1-22", own: liveU, cands: []liveCand{
			{url: "x", executed: liveU + ":1-22:tag_beta:1-12", attributed: true}, {url: "y", executed: liveU + ":1-22:tag_beta:1-17", attributed: true}}}, true, []uint64{34, 39}},
		{"executed contract: applied progress", liveCase{ref: liveU + ":1-16", own: liveU, cands: []liveCand{{url: "a", executed: liveU + ":1-12"}, {url: "b", executed: liveU + ":1-8", retrieved: liveU + ":1-16"}}}, false, []uint64{12, 8}},
		{"ordinary untagged", liveCase{ref: liveU + ":1-9", own: liveU, cands: []liveCand{{url: "x", executed: liveU + ":1-5"}, {url: "y", executed: liveU + ":1-9"}}}, false, []uint64{5, 9}},
	} {
		t.Run(x.name, func(t *testing.T) {
			got := liveDesignScores(t, x.c, x.membership)
			if !reflect.DeepEqual(got, x.want) {
				t.Fatalf("scores %v, want %v", got, x.want)
			}
		})
	}
}

// ---- applicability of the live reference: the master's own engine and version ---------------------------------------------------------
//
// liveMasterGTIDFor builds the reference only for a master on the MySQL or Percona GTID path (IsMySQLOrPerconaGreater57, nil safe): the
// Retrieved identities of attributed replicas must not establish a reference under a MariaDB, PostgreSQL, unsupported or unknown-version
// master, whose ranking stays the domain filter. The master needs no replication channel of its own (the fixture master has none). These are
// applicability-boundary tests on struct fixtures: the candidates are MySQL replicas under every master version, which is not a supported
// mixed-engine topology and is not claimed as one.
func liveApplicabilityFixture(t *testing.T, masterVersion *version.Version) (*Cluster, []*ServerMonitor) {
	t.Helper()
	c := liveA2("MySQL")
	for i := range c.cands {
		c.cands[i].attributed = true // the Retrieved sets of both candidates carry identities of the primary's history
	}
	cl, l := c.build(t)
	cl.master.DBVersion = masterVersion
	return cl, l
}

func TestLiveGTIDReferenceApplicability(t *testing.T) {
	supported := []struct {
		name string
		v    *version.Version
	}{
		{"MySQL 8.4", electionVersion("MySQL", 8, 4)}, {"Percona 8.4", electionVersion("Percona", 8, 4)}, {"MySQL 8.0", electionVersion("MySQL", 8, 0)},
		{"Percona 8.0", electionVersion("Percona", 8, 0)}, {"MySQL 5.7", electionVersion("MySQL", 5, 7)},
	}
	for _, x := range supported {
		t.Run("supported "+x.name, func(t *testing.T) {
			cl, l := liveApplicabilityFixture(t, x.v)
			if cl.liveMasterGTIDFor(l) == nil {
				t.Fatal("no live reference for a MySQL or Percona master: D1+D2 not used")
			}
			// the election uses it: B (the replica ahead in tag_beta) is elected
			if got := cl.electFailoverCandidate(l, true); got != 1 {
				t.Fatalf("elected %d, want 1;%s", got, liveSums(l))
			}
		})
	}
	unsupported := []struct {
		name string
		v    *version.Version
	}{
		{"MariaDB 11.8", electionVersion("MariaDB", 11, 8)}, {"PostgreSQL 16", electionVersion("PostgreSQL", 16, 0)},
		{"MySQL 5.6", electionVersion("MySQL", 5, 6)}, {"Percona 5.6", electionVersion("Percona", 5, 6)}, {"unknown flavor", electionVersion("", 0, 0)},
		{"unknown version (nil)", nil},
	}
	for _, x := range unsupported {
		t.Run("not applicable "+x.name, func(t *testing.T) {
			cl, l := liveApplicabilityFixture(t, x.v)
			if rel := cl.liveMasterGTIDFor(l); rel != nil {
				t.Errorf("a live reference of %d identities was built for a master that is not on the MySQL or Percona GTID path", len(rel))
			}
			if x.v == nil {
				return // the eligibility code of the elections reads the master's version: only the reference is asserted for an unknown one
			}
			// the ranking stays the domain filter: the A2 candidates tie on domain 0 (22/22) and the preferred host A wins the tie
			if got := cl.electFailoverCandidate(l, true); got != 0 {
				t.Errorf("elected %d, want 0 (the domain filter ties and the preferred host decides);%s", got, liveSums(l))
			}
		})
	}
	// a failed master is not this reference's case (failedPrimaryGTIDFor reads it)
	t.Run("failed master", func(t *testing.T) {
		cl, l := liveApplicabilityFixture(t, electionVersion("MySQL", 8, 4))
		cl.master.State = stateFailed
		if cl.liveMasterGTIDFor(l) != nil {
			t.Fatal("liveMasterGTIDFor built a reference for a failed master")
		}
	})
}

// candidate-level fallbacks under a supported master: a candidate off the MySQL GTID path, or of another engine, keeps the domain filter; a
// GTID candidate is scored through the reference.
func TestLiveGTIDCandidateLevelFallbackPreserved(t *testing.T) {
	cl, l := liveApplicabilityFixture(t, electionVersion("MySQL", 8, 4))
	rel := cl.liveMasterGTIDFor(l)
	if rel == nil {
		t.Fatal("no live reference under a MySQL master")
	}
	if got, want := gSum(cl.liveMasterSeqnos(l[1], rel)), gSum(rel.progress(l[1].SlaveGtid, nil)); got != want || got != 45 {
		t.Fatalf("GTID candidate scored %d, want %d (45 through the reference)", got, want)
	}
	l[0].HaveMySQLGTID = false
	l[0].SlaveGtid = gtid.NewList("0-1-7")
	if got := cl.liveMasterSeqnos(l[0], rel); !reflect.DeepEqual(got, l[0].SlaveGtid.GetSeqDomainIdNos(cl.master.DomainID)) || gSum(got) != 7 {
		t.Fatalf("a candidate off the GTID path scored %v, want the domain filter ([7])", got)
	}
	l[1].DBVersion = electionVersion("MariaDB", 11, 8)
	l[1].SlaveGtid = gtid.NewList("0-1-9")
	if got := cl.liveMasterSeqnos(l[1], rel); !reflect.DeepEqual(got, l[1].SlaveGtid.GetSeqDomainIdNos(cl.master.DomainID)) || gSum(got) != 9 {
		t.Fatalf("a MariaDB candidate scored %v, want the domain filter ([9])", got)
	}
}
