package cluster

import (
	"database/sql"
	"fmt"
	"hash/crc64"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/gtid"
)

// #2451 / PR #2464: an ignored server takes no part in the failover election at any step (release 4845bb091). That includes the
// reference the replicas are ranked against (masterGTIDFor): the identities an ignored replica received must not enter it, or a server
// the election does not consider decides who wins. A donor adds identities only through the Retrieved_Gtid_Set of its managed channel (masterGTIDFor,
// membership only); its executed set adds none directly (K9). The reference then decides which sequences, in the OTHER replicas' executed and
// retrieved sets, count in their scores. The exclusion predicate is the election's own: ignored, another cluster's server,
// or not a failover candidate of its monitor plugin. It is not isSlaveElectable: a replica that cannot be promoted now (SQL thread
// stopped, semi-sync out of sync) is still a witness of what the primary sent.
//
// The fixture is analytic. The primary P has the cached executed set P:1-100; the identity X (or the tagged identity P:tg) is not in it.
// A and B are eligible, with an EMPTY managed Retrieved set (a relay-log reset): A executed P:1-100, B executed P:1-90 and X:1-100. C is
// ignored, attributed to the primary and the only server that donates X. If C donates, X is relevant and B scores 190 against 100; if it
// does not, the reference is P and A scores 100 against 90. The expected values are written by hand, never computed through the code under
// test. Every case runs the production builders (failedPrimaryGTIDFor, liveMasterGTIDFor, masterGTIDFor) and the election entry points
// (electFailoverCandidate, electSwitchoverCandidate) with the primary failed and alive, on the default managed channel.

const (
	dnP   = "a1b2c3d4-0001-11f1-8000-0000000000a1" // the primary
	dnX   = "a1b2c3d4-0002-11f1-8000-0000000000b2" // an identity only a donor holds
	dnRef = dnP + ":1-100"                         // the primary's last-known executed set: no X, no tag
)

func dnID(uuid string) gtid.Identity {
	return gtid.Identity{ServerID: crc64.Checksum([]byte(strings.ToUpper(uuid)), crc64.MakeTable(crc64.ECMA))}
}

// dnTagID is the identity of a tagged GTID, read through the GTID abstraction: the same UUID with another tag is another identity.
func dnTagID(t *testing.T, tagged string) gtid.Identity {
	t.Helper()
	l := gtid.NewMySQLList(tagged, crc64.MakeTable(crc64.ECMA))
	if l == nil || len(*l) != 1 {
		t.Fatalf("setup: %q is not one tagged GTID entry", tagged)
	}
	return (*l)[0].Identity()
}

// dnReplica is one replica of a case.
type dnReplica struct {
	url        string
	exec, ret  string // the server's executed set, the managed channel's Retrieved set ("" = genuinely empty)
	pos        string
	ignored    bool
	child      bool // a server of another cluster (a child's)
	sqlStopped bool
}

var (
	dnA = dnReplica{url: "a", exec: dnP + ":1-100", pos: "1000"}
	dnB = dnReplica{url: "b", exec: dnP + ":1-90," + dnX + ":1-100", pos: "900"}
	dnC = dnReplica{url: "c", exec: dnX + ":1-1", ret: dnX + ":1-1", pos: "100", ignored: true}
	dnD = dnReplica{url: "d", exec: dnX + ":1-1", ret: dnX + ":1-1", pos: "50"}
)

func dnWith(r dnReplica, f func(*dnReplica)) dnReplica { f(&r); return r }

func dnRow(r dnReplica) dbhelper.SlaveStatus {
	sqlRun := "Yes"
	if r.sqlStopped {
		sqlRun = "No"
	}
	return dbhelper.SlaveStatus{
		ConnectionName:      sql.NullString{String: "", Valid: true},
		MasterHost:          sql.NullString{String: "m", Valid: true},
		MasterPort:          sql.NullString{String: "3306", Valid: true},
		MasterServerID:      1,
		MasterLogFile:       sql.NullString{String: "mysql-bin.000001", Valid: true},
		ReadMasterLogPos:    sql.NullString{String: r.pos, Valid: true},
		SlaveIORunning:      sql.NullString{String: "Yes", Valid: true},
		SlaveSQLRunning:     sql.NullString{String: sqlRun, Valid: true},
		SecondsBehindMaster: sql.NullInt64{Int64: 0, Valid: true},
		RetrievedGtidSet:    sql.NullString{String: r.ret, Valid: true},
		ExecutedGtidSet:     sql.NullString{String: r.exec, Valid: true},
	}
}

// dnBuild is a MySQL 8.4 cluster whose primary is failed or alive, with its cached executed set (ref, "" = none) and UUID (own, "" = unknown).
func dnBuild(t *testing.T, failed bool, ref, own string, reps ...dnReplica) (*Cluster, []*ServerMonitor) {
	t.Helper()
	var cands []electionCand
	for _, r := range reps {
		cands = append(cands, electionCand{url: r.url, file: "mysql-bin.000001", pos: r.pos, io: "Yes", sql: "Yes", retrieved: r.ret, executed: r.exec})
	}
	cl, servers := newElectionCluster(t, "MySQL", 8, 4, failed, cands...)
	crc := cl.GetCrcTable()
	cl.master.ServerID = 1
	if ref != "" {
		cl.master.GTIDBinlogPos = gtid.NewMySQLList(ref, crc)
	}
	if own != "" {
		cl.master.HashUUID = dnID(own).ServerID
	}
	for i, r := range reps {
		s := servers[i]
		s.ServerID = uint64(2 + i)
		s.Ignored = r.ignored
		if r.child {
			s.SourceClusterName = "child"
		}
		s.Replications = s.replicationsOfRows(dnRow(r))
		s.SlaveGtid = gtid.NewMySQLList(r.exec, crc) // as ServerMonitor.Refresh builds it from the row
	}
	return cl, servers
}

// dnPremises asserts, at the production accessors, that the fixture says what the case says: the sets, the attribution of every
// replica to the primary (an unattributed donor could not be tested) and the eligibility of each replica.
func dnPremises(t *testing.T, cl *Cluster, servers []*ServerMonitor, reps []dnReplica) {
	t.Helper()
	for i, r := range reps {
		s := servers[i]
		ss, err := s.GetSlaveStatus(s.ReplicationSourceName)
		if err != nil {
			t.Fatalf("setup: %s: %v", r.url, err)
		}
		if ss.RetrievedGtidSet.String != r.ret || ss.ExecutedGtidSet.String != r.exec {
			t.Fatalf("setup: %s sets %q / %q, case says %q / %q", r.url, ss.ExecutedGtidSet.String, ss.RetrievedGtidSet.String, r.exec, r.ret)
		}
		if (r.url == "a" || r.url == "b") && r.ret != "" {
			t.Fatalf("setup: the managed Retrieved set of %s must be empty", r.url)
		}
		if !cl.isReplicatingFromFailedMaster(s) {
			t.Fatalf("setup: %s is not attributed to the primary: its donation could not be tested", r.url)
		}
		if !r.ignored && !r.child && cl.isSlaveElectable(s, false) == r.sqlStopped {
			t.Fatalf("setup: %s isSlaveElectable must be %t", r.url, !r.sqlStopped)
		}
	}
}

// dnMode is one election entry point with the primary failed or alive.
type dnMode struct {
	name       string
	failed     bool
	switchover bool
}

var dnModes = []dnMode{
	{"failed primary, failover", true, false},
	{"failed primary, switchover election", true, true},
	{"live primary, failover", false, false},
	{"live primary, switchover", false, true},
}

func (m dnMode) elect(cl *Cluster, l []*ServerMonitor) int {
	if m.switchover {
		return cl.electSwitchoverCandidate(l, true)
	}
	return cl.electFailoverCandidate(l, true)
}

// reference is the identities the production builder reads for the mode's primary state.
func (m dnMode) reference(cl *Cluster, l []*ServerMonitor) failedPrimaryGTID {
	if m.failed {
		rel, _ := cl.failedPrimaryGTIDFor(l)
		return rel
	}
	return cl.liveMasterGTIDFor(l)
}

// score is the sequence the election ranks s by, through the production functions of the mode's primary state.
func (m dnMode) score(t *testing.T, cl *Cluster, s *ServerMonitor, l []*ServerMonitor) uint64 {
	t.Helper()
	rel := m.reference(cl, l)
	if m.failed {
		ss, err := s.GetSlaveStatus(s.ReplicationSourceName)
		if err != nil {
			t.Fatalf("score: %s: %v", s.URL, err)
		}
		return gSum(cl.failedMasterSeqnos(s, ss, rel))
	}
	return gSum(cl.liveMasterSeqnos(s, rel))
}

func dnWinner(t *testing.T, got int, l []*ServerMonitor) string {
	t.Helper()
	if got < 0 {
		return ""
	}
	if got >= len(l) {
		t.Fatalf("election returned %d of %d servers", got, len(l))
	}
	return l[got].URL
}

func dnIndex(l []*ServerMonitor, url string) int {
	for i, s := range l {
		if s.URL == url {
			return i
		}
	}
	return -1
}

func dnWithout(reps []dnReplica, url string) []dnReplica {
	var out []dnReplica
	for _, r := range reps {
		if r.url != url {
			out = append(out, r)
		}
	}
	return out
}

func dnNames(reps []dnReplica) string {
	var b strings.Builder
	for _, r := range reps {
		b.WriteString(r.url)
	}
	return b.String()
}

func dnHas(rel failedPrimaryGTID, id gtid.Identity) bool { _, ok := rel[id]; return ok }

// The regression. C, ignored, is the only donor of an identity the primary's reference lacks: an untagged UUID X, and the tag tg of the
// primary's own UUID (an identity is a UUID and its tag). It must not make the identity relevant, so A wins in every entry point whatever
// the order of the servers, and removing C changes neither the reference, nor the scores, nor the winner.
func TestIgnoredDonorCannotChangeTheElectedReplica(t *testing.T) {
	const tagged = dnP + ":tg:1-100"
	cases := []struct {
		name  string
		b, c  dnReplica
		extra gtid.Identity // the identity the ignored donor must not add
	}{
		{"untagged X", dnB, dnC, dnID(dnX)},
		{"tagged P:tg",
			dnWith(dnB, func(r *dnReplica) { r.exec = dnP + ":1-90," + tagged }),
			dnWith(dnC, func(r *dnReplica) { r.exec, r.ret = dnP+":tg:1-1", dnP+":tg:1-1" }),
			dnTagID(t, dnP+":tg:1-1")},
	}
	for _, c := range cases {
		for _, mode := range dnModes {
			for _, reps := range [][]dnReplica{{dnA, c.b, c.c}, {c.c, c.b, dnA}} {
				t.Run(fmt.Sprintf("%s/%s/%s", c.name, mode.name, dnNames(reps)), func(t *testing.T) {
					cl, l := dnBuild(t, mode.failed, dnRef, dnP, reps...)
					dnPremises(t, cl, l, reps)
					if c.extra == dnID(dnP) {
						t.Fatalf("setup: the donated identity must differ from P")
					}
					rel := mode.reference(cl, l)
					if rel == nil || !dnHas(rel, dnID(dnP)) {
						t.Fatalf("the reference must hold the primary's identity P: %v", rel)
					}
					if dnHas(rel, c.extra) {
						t.Errorf("the ignored C made %+v relevant", c.extra)
					}
					if len(rel) != 1 {
						t.Errorf("reference holds %d identities, want only P", len(rel))
					}
					scoreA, scoreB := mode.score(t, cl, l[dnIndex(l, "a")], l), mode.score(t, cl, l[dnIndex(l, "b")], l)
					if scoreA != 100 || scoreB != 90 {
						t.Errorf("scores A=%d B=%d, want 100 and 90 (190 if the donated identity were relevant)", scoreA, scoreB)
					}
					got := dnWinner(t, mode.elect(cl, l), l)
					if got != "a" {
						t.Errorf("elected %q, want a", got)
					}
					// removing C changes nothing
					reps2 := dnWithout(reps, "c")
					cl2, l2 := dnBuild(t, mode.failed, dnRef, dnP, reps2...)
					dnPremises(t, cl2, l2, reps2)
					rel2 := mode.reference(cl2, l2)
					if len(rel) != len(rel2) || dnHas(rel, dnID(dnP)) != dnHas(rel2, dnID(dnP)) || dnHas(rel, c.extra) != dnHas(rel2, c.extra) {
						t.Errorf("the reference differs without C: %d identities with, %d without", len(rel), len(rel2))
					}
					if mode.score(t, cl2, l2[dnIndex(l2, "a")], l2) != scoreA || mode.score(t, cl2, l2[dnIndex(l2, "b")], l2) != scoreB {
						t.Errorf("the scores of A and B differ without C")
					}
					if got2 := dnWinner(t, mode.elect(cl2, l2), l2); got2 != got {
						t.Errorf("winner %q with C, %q without", got, got2)
					}
					// the diagnostic counts only the donors the election keeps: A and B, no Retrieved entry
					want := failedPrimaryGTIDSources{master: "m:3306", applies: true, reference: 1, replicas: 2, retrieved: 0, own: true, relevant: 1}
					if _, src := cl.masterGTIDFor(l); src != want {
						t.Errorf("diagnostic counts\n got  %+v\n want %+v", src, want)
					}
				})
			}
		}
	}
}

// Controls: what the exclusion must not touch, and the case where the primary's own UUID is the only seed. wantX says whether X must be
// in the reference ("" winner = no candidate); failover and switchover entries may differ (wantSwitch, when set).
func TestIgnoredDonorControls(t *testing.T) {
	cases := []struct {
		name       string
		ref, own   string
		reps       []dnReplica
		wantX      *bool // nil: not asserted
		want       string
		wantSwitch string // winner of the switchover entries when it differs
		wantRefLen int    // 0: not asserted
		sources    *failedPrimaryGTIDSources
	}{
		{name: "K1 an ignored replica ahead of everyone is never elected and sets no maximum", ref: dnRef, own: dnP,
			reps: []dnReplica{dnWith(dnA, func(r *dnReplica) { r.exec = dnP + ":1-90" }), dnWith(dnB, func(r *dnReplica) { r.exec = dnP + ":1-80" }),
				dnWith(dnC, func(r *dnReplica) { r.exec, r.ret = dnP+":1-100", dnP+":1-100" })}, wantX: dnBool(false), want: "a", wantRefLen: 1},
		{name: "K2 X in the primary's cached executed set stays relevant", ref: dnRef + "," + dnX + ":1-1", own: dnP,
			reps: []dnReplica{dnA, dnB, dnC}, wantX: dnBool(true), want: "b", wantRefLen: 2},
		{name: "K3 the primary's own UUID is the only seed", ref: "", own: dnP,
			reps: []dnReplica{dnA, dnB, dnC}, wantX: dnBool(false), want: "a", wantRefLen: 1},
		{name: "K4 a non-ignored attributed replica still enriches the reference", ref: dnRef, own: dnP,
			reps: []dnReplica{dnA, dnB, dnD}, wantX: dnBool(true), want: "b", wantRefLen: 2},
		{name: "K5 a child cluster's server stays excluded", ref: dnRef, own: dnP,
			reps: []dnReplica{dnA, dnB, dnWith(dnC, func(r *dnReplica) { r.ignored, r.child = false, true })}, wantX: dnBool(false), want: "a", wantRefLen: 1},
		{name: "K6 a non-ignored SQL-stopped replica still donates (not isSlaveElectable)", ref: dnRef, own: dnP,
			reps: []dnReplica{dnA, dnB, dnWith(dnD, func(r *dnReplica) { r.sqlStopped = true })}, wantX: dnBool(true), want: "b", wantRefLen: 2},
		{name: "K7 the most advanced non-ignored replica is ineligible: the refusal stays", ref: dnRef, own: dnP,
			reps: []dnReplica{dnWith(dnA, func(r *dnReplica) { r.exec = dnP + ":1-90" }), dnWith(dnA, func(r *dnReplica) { r.url, r.exec, r.pos, r.sqlStopped = "b", dnP+":1-100", "900", true }), dnC},
			want: "", wantSwitch: "a"},
		{name: "K9 a replica's executed set donates nothing directly: only its Retrieved set does", ref: dnRef, own: dnP,
			reps: []dnReplica{dnA, dnB, dnWith(dnD, func(r *dnReplica) { r.ret = "" })}, wantX: dnBool(false), want: "a", wantRefLen: 1},
		{name: "K8 every replica ignored: no candidate, the primary's identities remain, no donor is counted", ref: dnRef, own: dnP,
			reps: []dnReplica{dnWith(dnA, func(r *dnReplica) { r.ignored = true }), dnWith(dnB, func(r *dnReplica) { r.ignored = true }), dnC}, wantX: dnBool(false), want: "", wantRefLen: 1,
			sources: &failedPrimaryGTIDSources{master: "m:3306", applies: false, reference: 1, replicas: 0, retrieved: 0, own: true, relevant: 1}},
	}
	for _, c := range cases {
		for _, mode := range dnModes {
			t.Run(fmt.Sprintf("%s/%s", c.name, mode.name), func(t *testing.T) {
				cl, l := dnBuild(t, mode.failed, c.ref, c.own, c.reps...)
				dnPremises(t, cl, l, c.reps)
				rel := mode.reference(cl, l)
				if rel == nil || !dnHas(rel, dnID(dnP)) {
					t.Fatalf("the primary's identity P must stay in the reference: %v", rel)
				}
				if c.wantX != nil && dnHas(rel, dnID(dnX)) != *c.wantX {
					t.Errorf("X in the reference = %t, want %t", dnHas(rel, dnID(dnX)), *c.wantX)
				}
				if c.wantRefLen != 0 && len(rel) != c.wantRefLen {
					t.Errorf("reference holds %d identities, want %d", len(rel), c.wantRefLen)
				}
				if c.sources != nil {
					if _, src := cl.masterGTIDFor(l); src != *c.sources {
						t.Errorf("diagnostic counts\n got  %+v\n want %+v", src, *c.sources)
					}
				}
				want := c.want
				if mode.switchover && c.wantSwitch != "" {
					want = c.wantSwitch
				}
				if got := dnWinner(t, mode.elect(cl, l), l); got != want {
					t.Errorf("elected %q, want %q", got, want)
				}
			})
		}
	}
}

func dnBool(b bool) *bool { return &b }
