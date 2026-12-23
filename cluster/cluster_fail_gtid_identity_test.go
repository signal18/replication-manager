package cluster

import (
	"database/sql"
	"hash/crc64"
	"io"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/monitors/rdbms"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/gtid"
	"github.com/signal18/replication-manager/utils/state"
	"github.com/sirupsen/logrus"
)

// #2451, F1: the progress of a replica on the failed master's stream (failedPrimaryGTID). The tests are pure functions on GTID
// lists and, for the attribution of a replica to its source, on struct fixtures: no database, no sqlmock. The inputs are the ones
// measured on the F1 scenario (attempt 1 of the investigation), its control, the recorded independent-channel scenario, the
// recorded sets of the pending relay-log scenario (with a constructed UUID), and the forms of the parser tests for the rest. The election itself (candidate selection, transaction
// coverage, data consistency) is validated by the native regtests, not here.

var gtidTestCrc = crc64.MakeTable(crc64.ECMA)

const (
	gP   = "c1d0fc15-ed86-11f1-9505-6ad594146d3e" // primary of the measured F1 scenario
	gCtl = "000c2c5b-ed88-11f1-b6f9-ca0d27c0fdf6" // primary of its control
	gT3P = "31619546-eca7-11f1-a313-2e0f0eb00e1c" // primary of the independent-channel scenario
	gT3X = "32df2d73-eca7-11f1-b30c-66d1ed327939" // the independent source of channel xsrc
	gU   = "aaaaaaaa-0000-11f1-8000-000000000001"
	gV   = "aaaaaaaa-0000-11f1-8000-000000000002"
	gL   = "8abcc317-ed84-11f1-b848-8a3df4b275cc" // a replica's own UUID after binlogged FLUSH RELAY LOGS
	gPFl = "57bdff02-ed84-11f1-883c-a64fbf8b3ed0"
)

func gl(s string) *gtid.List { return gtid.NewMySQLList(s, gtidTestCrc) }

func gOwn(uuid string) uint64 {
	return crc64.Checksum([]byte(strings.ToUpper(uuid)), gtidTestCrc)
}

func gSum(v []uint64) (s uint64) {
	for _, x := range v {
		s += x
	}
	return
}

// gCand is one replica of a case: executed and managed Retrieved set, and whether the topology attributes its channel to the master
// (attribution only decides whether its Retrieved identities may enter the relevant ones, never how far the replica progressed).
type gCand struct {
	exec, ret  string
	attributed bool
}

// score is the sequence the election ranks the replica by: its progress on the relevant identities, and, when no identity is
// established (rel nil), the reading of the PR head (receivedGtid: the Retrieved set on the domain 0).
func (c gCand) score(rel failedPrimaryGTID) uint64 {
	if rel == nil {
		return gSum(gl(c.ret).GetSeqDomainIdNos(0))
	}
	return gSum(rel.progress(gl(c.exec), gl(c.ret)))
}

// relFor builds the identities exactly as newFailedPrimaryGTID does from the cached rows: the master's reference and UUID, and the
// Retrieved set of the attributed replicas.
func relFor(ref *string, own uint64, cands ...gCand) failedPrimaryGTID {
	var r *gtid.List
	if ref != nil {
		r = gl(*ref)
	}
	var ret []*gtid.List
	for _, c := range cands {
		if c.attributed {
			ret = append(ret, gl(c.ret))
		}
	}
	return buildFailedPrimaryGTID(r, own, ret)
}

func sp(s string) *string { return &s }

// The progress of A and B in each case. wantPR is the score of the PR head, which ranks by the raw Retrieved set of the domain 0:
// kept to show where the two differ (the PR head cannot rank B in the F1 cases).
func TestFailedPrimaryGTIDProgress(t *testing.T) {
	cases := []struct {
		name       string
		ref        *string
		own        uint64
		a, b       gCand
		wantA      uint64
		wantB      uint64
		wantWinner string // A, B or tie
	}{
		{"F1 restart (recorded): B applied 67, Retrieved empty", sp(gP + ":1-67"), gOwn(gP),
			gCand{gP + ":1-62", gP + ":1-62", true}, gCand{gP + ":1-67", "", true}, 62, 67, "B"},
		{"F1 control (recorded): one write after B's restart", sp(gCtl + ":1-68"), gOwn(gCtl),
			gCand{gCtl + ":1-62", gCtl + ":1-62", true}, gCand{gCtl + ":1-68", gCtl + ":68", true}, 62, 68, "B"},
		{"pending relay log (recorded sets, constructed UUID): B received 16, executed 8", sp(gU + ":1-16"), gOwn(gU),
			gCand{gU + ":1-12", gU + ":1-12", true}, gCand{gU + ":1-8", gU + ":1-16", true}, 12, 16, "B"},
		{"pending relay log, immediate source not resolved (no replica attributed)", sp(gU + ":1-16"), gOwn(gU),
			gCand{gU + ":1-12", gU + ":1-12", false}, gCand{gU + ":1-8", gU + ":1-16", false}, 12, 16, "B"},
		{"F1 restart, immediate source not resolved (no replica attributed)", sp(gP + ":1-67"), gOwn(gP),
			gCand{gP + ":1-62", gP + ":1-62", false}, gCand{gP + ":1-67", "", false}, 62, 67, "B"},
		{"independent channel (recorded): C executed X:1-27 too", sp(gT3P + ":1-33"), gOwn(gT3P),
			gCand{gT3P + ":1-23," + gT3X + ":1-27", gT3P + ":1-23", true}, gCand{gT3P + ":1-33", gT3P + ":1-33", true}, 23, 33, "B"},
		{"stale reference, received beyond it", sp(gU + ":1-100"), gOwn(gU),
			gCand{gU + ":1-100", gU + ":1-100", true}, gCand{gU + ":1-100", gU + ":101-105", true}, 100, 105, "B"},
		{"stale reference, applied beyond it, Retrieved cleared", sp(gU + ":1-100"), gOwn(gU),
			gCand{gU + ":1-100", gU + ":1-100", true}, gCand{gU + ":1-105", "", true}, 100, 105, "B"},
		{"multiple UUIDs, B cleared", sp(gU + ":1-100,\n" + gV + ":1-50"), gOwn(gU),
			gCand{gU + ":1-100," + gV + ":1-40", gU + ":1-100," + gV + ":1-40", true}, gCand{gU + ":1-100,\n" + gV + ":1-50", "", true}, 140, 150, "B"},
		{"multiple UUIDs, equal sums stay a tie (the scalar)", sp(gU + ":1-100," + gV + ":1-50"), gOwn(gU),
			gCand{gU + ":1-100," + gV + ":1-30", "", true}, gCand{gU + ":1-80," + gV + ":1-50", "", true}, 130, 130, "tie"},
		{"tags of one UUID stay separate and count", sp(gU + ":1-10:x:1-5:y:1-3"), gOwn(gU),
			gCand{gU + ":1-10:x:1-5:y:1-2", gU + ":1-10:x:1-5:y:1-2", true}, gCand{gU + ":1-10:x:1-5:y:1-3", "", true}, 17, 18, "B"},
		{"the tag decides when the untagged progress is equal", sp(gU + ":1-10:x:1-5"), gOwn(gU),
			gCand{gU + ":1-10:x:1-3", gU + ":1-10:x:1-3", true}, gCand{gU + ":1-10:x:1-5", gU + ":1-10:x:1-5", true}, 13, 15, "B"},
		{"errant local origin is not progress", sp(gPFl + ":1-428"), gOwn(gPFl),
			gCand{gPFl + ":1-424," + gL + ":1-6", gPFl + ":1-424", true}, gCand{gPFl + ":1-428", gPFl + ":1-428", true}, 424, 428, "B"},
		{"normal state: nothing changes", sp(gP + ":1-67"), gOwn(gP),
			gCand{gP + ":1-62", gP + ":1-62", true}, gCand{gP + ":1-67", gP + ":1-67", true}, 62, 67, "B"},
		{"new identity after the snapshot, in a Retrieved set", sp(gU + ":1-100"), 0,
			gCand{gU + ":1-100," + gV + ":1-3", gU + ":1-100," + gV + ":1-3", true}, gCand{gU + ":1-100," + gV + ":1-5", "", true}, 103, 105, "B"},
		{"all Retrieved cleared, executed unequal", sp(gP + ":1-67"), gOwn(gP),
			gCand{gP + ":1-62", "", true}, gCand{gP + ":1-67", "", true}, 62, 67, "B"},
		{"all Retrieved cleared, executed equal: the existing tie rule, no position tier", sp(gP + ":1-67"), gOwn(gP),
			gCand{gP + ":1-67", "", true}, gCand{gP + ":1-67", "", true}, 67, 67, "tie"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rel := relFor(c.ref, c.own, c.a, c.b)
			a, b := c.a.score(rel), c.b.score(rel)
			if a != c.wantA || b != c.wantB {
				t.Fatalf("scores A %d B %d, want A %d B %d", a, b, c.wantA, c.wantB)
			}
			got := "tie"
			if a > b {
				got = "A"
			} else if b > a {
				got = "B"
			}
			if got != c.wantWinner {
				t.Fatalf("highest score %s, want %s", got, c.wantWinner)
			}
		})
	}
}

// The residual of the design: a new identity that is in no replica's Retrieved set cannot be told from an unrelated executed
// origin, so it does not count; the primary's own untagged UUID (O1) is the one case that is known.
func TestFailedPrimaryGTIDNewIdentityInNoRetrievedSet(t *testing.T) {
	ref := sp(gU + ":1-100")
	a := gCand{gU + ":1-100," + gV + ":1-3", "", true}
	b := gCand{gU + ":1-100," + gV + ":1-5", "", true}
	rel := relFor(ref, 0, a, b) // the primary's UUID unknown
	if a.score(rel) != 100 || b.score(rel) != 100 {
		t.Fatalf("without O1: A %d B %d, want 100 100 (V not relevant)", a.score(rel), b.score(rel))
	}
	rel = relFor(ref, gOwn(gV), a, b) // V is the primary's own UUID
	if a.score(rel) != 103 || b.score(rel) != 105 {
		t.Fatalf("with O1: A %d B %d, want 103 105", a.score(rel), b.score(rel))
	}
}

// Composite identity: a UUID and each of its tags are distinct identities; nothing merges them.
func TestFailedPrimaryGTIDIdentitiesAreSeparate(t *testing.T) {
	l := gl(gU + ":1-10:x:1-5:y:1-3," + gV + ":1-7")
	rel := buildFailedPrimaryGTID(l, 0, nil)
	if len(rel) != 4 {
		t.Fatalf("%d identities, want 4 (U, U/x, U/y, V)", len(rel))
	}
	got := rel.progress(l, nil)
	// the order of the vector is not part of the contract (the consumer sums it): compared sorted
	sort.Slice(got, func(i, j int) bool { return got[i] > got[j] })
	if !reflect.DeepEqual(got, []uint64{10, 7, 5, 3}) {
		t.Fatalf("progress %v, want [10 7 5 3]: one endpoint per identity, tags not merged", got)
	}
	// an executed set with only one of the tags counts only that identity
	if got := gSum(rel.progress(gl(gU+":1-10:y:1-3"), nil)); got != 13 {
		t.Fatalf("U and U/y: %d, want 13", got)
	}
}

// Reference construction: R1 (reference), R2 (Retrieved of the attributed replicas), O1 (the primary's own untagged UUID).
func TestBuildFailedPrimaryGTID(t *testing.T) {
	id := func(uuid, tag string) gtid.Identity {
		d := uint64(0)
		if tag != "" {
			d = gOwn(tag)
		}
		return gtid.Identity{ServerID: gOwn(uuid), DomainID: d}
	}
	set := func(ids ...gtid.Identity) failedPrimaryGTID {
		m := failedPrimaryGTID{}
		for _, i := range ids {
			m[i] = struct{}{}
		}
		return m
	}
	cases := []struct {
		name string
		ref  *gtid.List
		own  uint64
		ret  []*gtid.List
		want failedPrimaryGTID // nil: no identity established, the PR-head reading is kept
	}{
		{"reference only (R1), tags included", gl(gU + ":1-10:x:1-5," + gV + ":1-2"), 0, nil, set(id(gU, ""), id(gU, "x"), id(gV, ""))},
		{"Retrieved only (R2): no reference", nil, 0, []*gtid.List{gl(gU + ":1-9")}, set(id(gU, ""))},
		{"R1 and R2 are united", gl(gU + ":1-10"), 0, []*gtid.List{gl(gV + ":1-9")}, set(id(gU, ""), id(gV, ""))},
		{"O1: the primary's untagged UUID", nil, gOwn(gU), nil, set(id(gU, ""))},
		{"O1 adds the untagged identity only, no tag", gl(gU + ":x:1-5"), gOwn(gU), nil, set(id(gU, "x"), id(gU, ""))},
		{"empty reference adds nothing: no identity", gl(""), 0, nil, nil},
		{"nothing known: no identity", nil, 0, nil, nil},
		{"a nil Retrieved list is skipped: no identity", nil, 0, []*gtid.List{nil}, nil},
		{"an empty Retrieved list adds nothing: no identity", nil, 0, []*gtid.List{gl("")}, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := buildFailedPrimaryGTID(c.ref, c.own, c.ret)
			if c.want == nil {
				if got != nil {
					t.Fatalf("identities %v, want none (nil)", got)
				}
				return
			}
			if got == nil || !reflect.DeepEqual(got, c.want) {
				t.Fatalf("identities %v, want %v", got, c.want)
			}
		})
	}
	// the zero HashUUID of a master that never completed a refresh is the CRC-64 of the empty string: O1 must not read it as an identity
	if crc64.Checksum([]byte(""), gtidTestCrc) != 0 {
		t.Fatal("the CRC-64 (ECMA) of an empty UUID is not 0: HashUUID == 0 no longer means unknown")
	}
	// the identity O1 adds is the ServerID the GTID abstraction gives the primary's UUID (srv.go: HashUUID = crc64 of the upper-case SERVER_UUID)
	if got := (*gl(gU + ":1-5"))[0].ServerID; got != gOwn(gU) {
		t.Fatalf("ServerID of the abstraction %d != HashUUID formula %d", got, gOwn(gU))
	}
}

// Missing reference: the identities come from the Retrieved sets of the attributed replicas and the primary's UUID; when none is
// established the PR-head reading is kept (no manufactured zero score).
func TestFailedPrimaryGTIDMissingReference(t *testing.T) {
	a := gCand{gP + ":1-62", gP + ":1-62", true}
	b := gCand{gP + ":1-67", "", true}
	// no reference: A's Retrieved still establishes the identity, B's executed progress counts: B is ranked first
	rel := relFor(nil, 0, a, b)
	if a.score(rel) != 62 || b.score(rel) != 67 {
		t.Fatalf("no reference, A holds the identity in Retrieved: A %d B %d, want 62 67", a.score(rel), b.score(rel))
	}
	// no reference and every Retrieved set cleared: no identity is established, the PR-head reading is kept (the Retrieved set on the
	// domain 0: here 0 and 0, so the existing positional fallback decides). It does not resolve F1 and says so.
	a.ret = ""
	rel = relFor(nil, 0, a, b)
	if rel != nil {
		t.Fatalf("identities %v established from nothing", rel)
	}
	if a.score(rel) != 0 || b.score(rel) != 0 {
		t.Fatalf("PR-head reading: A %d B %d, want 0 0", a.score(rel), b.score(rel))
	}
	// the same fallback keeps the PR-head score of a replica whose Retrieved set is not empty
	if got := (gCand{gP + ":1-62", gP + ":1-62", false}).score(nil); got != 62 {
		t.Fatalf("PR-head reading of an unattributed replica: %d, want 62", got)
	}
	// the primary's UUID known (O1) re-establishes it even then
	rel = relFor(nil, gOwn(gP), a, b)
	if a.score(rel) != 62 || b.score(rel) != 67 {
		t.Fatalf("O1 only: A %d B %d, want 62 67", a.score(rel), b.score(rel))
	}
	// an empty reference is not a history: it adds nothing, so nothing is established here either
	if rel = relFor(sp(""), 0, a, b); rel != nil {
		t.Fatalf("an empty reference established %v", rel)
	}
}

// Attribution decides which replicas may add identities, not how far a replica progressed. A replica whose managed row does not
// resolve to the failed master (a relay, an external source, a host name the topology does not match) keeps its received progress on
// the identities that are relevant; it cannot introduce an identity of its own.
func TestFailedPrimaryGTIDUnattributedReplica(t *testing.T) {
	ref := sp(gP + ":1-67")
	own := gOwn(gP)
	attributed := gCand{gP + ":1-62", gP + ":1-62", true}
	// received 90 through a relay, executed 62: the identity is the master's, so the received progress counts
	relay := gCand{gP + ":1-62", gP + ":1-90", false}
	rel := relFor(ref, own, attributed, relay)
	if got := relay.score(rel); got != 90 {
		t.Fatalf("unattributed replica scored %d, want 90 (a relevant identity keeps its received progress)", got)
	}
	// an identity that only an unattributed row holds does not become relevant, in its Retrieved or in its executed set
	other := gCand{gV + ":1-9," + gP + ":1-60", gV + ":1-9", false}
	rel = relFor(ref, own, attributed, other)
	if _, ok := rel[gtid.Identity{ServerID: gOwn(gV)}]; ok {
		t.Fatal("the Retrieved set of an unattributed replica made an identity relevant")
	}
	if got := other.score(rel); got != 60 {
		t.Fatalf("unattributed replica with an unknown identity scored %d, want 60 (V contributes nothing)", got)
	}
	// without any reference or attributed replica, an unattributed row establishes nothing
	if rel = relFor(nil, 0, other); rel != nil {
		t.Fatalf("an unattributed row established %v", rel)
	}
}

// The monitored GTID lists are read, never sorted, merged or modified: the order as well as the content is the same afterwards.
func TestFailedPrimaryGTIDDoesNotMutateLists(t *testing.T) {
	// deliberately not in the order gtid.List.Equal would sort them into (domain, server): the UUID with the larger ServerID first
	hi, lo := gU, gV
	if gOwn(gV) > gOwn(gU) {
		hi, lo = gV, gU
	}
	ref := gl(hi + ":1-50:y:1-4," + lo + ":1-100:x:1-5")
	if (*ref)[0].ServerID < (*ref)[len(*ref)-1].ServerID {
		t.Fatal("the fixture is already in ascending ServerID order: it would not detect a sort")
	}
	exec := gl(hi + ":1-40," + lo + ":1-100:x:1-3")
	ret := gl(hi + ":1-90")
	snap := func(l *gtid.List) []gtid.Gtid { return append([]gtid.Gtid(nil), (*l)...) }
	r0, e0, t0 := snap(ref), snap(exec), snap(ret)
	rel := buildFailedPrimaryGTID(ref, gOwn(hi), []*gtid.List{ret})
	rel.progress(exec, ret)
	rel.progress(exec, nil)
	for name, p := range map[string]struct{ before, after []gtid.Gtid }{
		"reference": {r0, []gtid.Gtid(*ref)}, "executed": {e0, []gtid.Gtid(*exec)}, "retrieved": {t0, []gtid.Gtid(*ret)},
	} {
		if !reflect.DeepEqual(p.before, p.after) {
			t.Fatalf("%s list changed (order or content):\n before %+v\n after  %+v", name, p.before, p.after)
		}
	}
}

// Attribution of a replica to its source, through the topology's own resolution (GetMasterFromReplication): struct fixtures, no
// database. The servers carry distinct non-zero ServerIDs: with equal IDs the resolution skips every server and returns nil.
func gAttributionCluster() (*Cluster, *ServerMonitor, *ServerMonitor, *ServerMonitor) {
	logger := logrus.New()
	logger.SetOutput(io.Discard)
	cl := &Cluster{Name: "attr", Conf: &config.Config{}, StateMachine: &state.StateMachine{}, Logrus: logger, crcTable: gtidTestCrc}
	cl.StateMachine.Init()
	mk := func(host string, id uint64) *ServerMonitor {
		return &ServerMonitor{Observation: rdbms.Observation{DBVersion: electionVersion("MySQL", 8, 4), Variables: config.NewStringsMap()}, URL: host + ":3306", Host: host, Port: "3306", ServerID: id, ClusterGroup: cl, SourceClusterName: cl.Name, HaveMySQLGTID: true}
	}
	m, a, relay := mk("m", 1), mk("a", 2), mk("relay", 3)
	m.State = stateFailed
	cl.master = m
	cl.Servers = serverList{m, a, relay}
	return cl, m, a, relay
}

func gRow(srv *ServerMonitor, host, port, io, sqlRun string, sourceID uint64, exec, ret string) {
	srv.Replications = srv.replicationsOfRows(dbhelper.SlaveStatus{
		ConnectionName:   sql.NullString{String: "", Valid: true},
		MasterHost:       sql.NullString{String: host, Valid: true},
		MasterPort:       sql.NullString{String: port, Valid: true},
		MasterServerID:   sourceID,
		SlaveIORunning:   sql.NullString{String: io, Valid: true},
		SlaveSQLRunning:  sql.NullString{String: sqlRun, Valid: true},
		ExecutedGtidSet:  sql.NullString{String: exec, Valid: true},
		RetrievedGtidSet: sql.NullString{String: ret, Valid: true},
	})
}

func TestIsReplicatingFromFailedMaster(t *testing.T) {
	cl, _, a, relay := gAttributionCluster()
	// the master is down: the IO thread is not running, the topology compares host and port
	gRow(a, "m", "3306", "Connecting", "Yes", 1, "", "")
	if !cl.isReplicatingFromFailedMaster(a) {
		t.Fatal("a replica whose source is the failed master (host and port) is not attributed")
	}
	// its source is another server of the cluster (a relay): not the master
	gRow(a, "relay", "3306", "Connecting", "Yes", 3, "", "")
	if cl.isReplicatingFromFailedMaster(a) {
		t.Fatal("a replica below a relay was attributed to the master")
	}
	// an external source
	gRow(a, "elsewhere.example", "3306", "Connecting", "Yes", 99, "", "")
	if cl.isReplicatingFromFailedMaster(a) {
		t.Fatal("a replica on an external source was attributed to the master")
	}
	// IO and SQL threads running: the topology compares the source's server_id
	gRow(a, "m", "3306", "Yes", "Yes", 1, "", "")
	if !cl.isReplicatingFromFailedMaster(a) {
		t.Fatal("running threads, source server_id = master: not attributed")
	}
	gRow(a, "m", "3306", "Yes", "Yes", 3, "", "")
	if cl.isReplicatingFromFailedMaster(a) {
		t.Fatal("running threads, source server_id of the relay: attributed to the master")
	}
	_ = relay
}

// newFailedPrimaryGTID and failedMasterSeqnos on the struct fixtures: the master's reference is read once, the attributed replica's
// Retrieved counts, the unattributed one's does not, a replica that is not on the MySQL GTID path keeps receivedGtid.
func TestNewFailedPrimaryGTIDFromRows(t *testing.T) {
	cl, m, a, relay := gAttributionCluster()
	m.GTIDBinlogPos = gl(gP + ":1-67")
	m.HashUUID = gOwn(gP)
	gRow(a, "m", "3306", "Connecting", "Yes", 1, gP+":1-62", gP+":1-62")
	gRow(relay, "a", "3306", "Connecting", "Yes", 2, gP+":1-60", gP+":1-90")
	l := []*ServerMonitor{a, relay}
	rel := cl.newFailedPrimaryGTID(l)
	if rel == nil {
		t.Fatal("no identities while the master is failed")
	}
	ssA, _ := a.GetSlaveStatus(a.ReplicationSourceName)
	ssR, _ := relay.GetSlaveStatus(relay.ReplicationSourceName)
	if got := gSum(cl.failedMasterSeqnos(a, ssA, rel)); got != 62 {
		t.Fatalf("attributed replica: %d, want 62", got)
	}
	if got := gSum(cl.failedMasterSeqnos(relay, ssR, rel)); got != 90 {
		t.Fatalf("replica below a relay: %d, want 90 (its received progress on the relevant identity counts, attributed or not)", got)
	}
	// a master that is not failed: nothing changes, the live path is not touched
	m.State = stateMaster
	if cl.newFailedPrimaryGTID(l) != nil {
		t.Fatal("identities built while the master is not failed")
	}
	m.State = stateFailed
	// a master that never completed a refresh (the corner of a repman restart with the primary down): no reference, no UUID; the
	// identities come from the attributed replicas' Retrieved sets
	m.GTIDBinlogPos, m.HashUUID = nil, 0
	rel = cl.newFailedPrimaryGTID(l)
	if got := gSum(cl.failedMasterSeqnos(a, ssA, rel)); got != 62 {
		t.Fatalf("no reference: attributed replica %d, want 62", got)
	}
	// no reference, no UUID, and no replica attributed to the master: no identity is established, every replica keeps receivedGtid (the
	// PR-head reading: the Retrieved set on the domain 0)
	gRow(a, "elsewhere.example", "3306", "Connecting", "Yes", 99, gP+":1-62", gP+":1-62")
	if rel = cl.newFailedPrimaryGTID(l); rel != nil {
		t.Fatalf("identities %v established with nothing attributed", rel)
	}
	ssA, _ = a.GetSlaveStatus(a.ReplicationSourceName)
	if got := gSum(cl.failedMasterSeqnos(relay, ssR, rel)); got != 90 {
		t.Fatalf("fallback, replica below a relay: %d, want 90 (receivedGtid)", got)
	}
	// a replica without GTID replication is not on the new path: receivedGtid on the master's domain
	a.HaveMySQLGTID = false
	if got := cl.failedMasterSeqnos(a, ssA, rel); len(got) != 0 {
		t.Fatalf("replica without GTID replication: %v, want no sequence (it keeps receivedGtid, empty here)", got)
	}
}
