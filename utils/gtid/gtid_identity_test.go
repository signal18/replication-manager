package gtid

import (
	"reflect"
	"sort"
	"testing"
)

// F1 candidate 3: the identity of a GTID (ServerID, DomainID) and the operation that keeps the highest sequence per identity. The
// tests that follow TestMergeContract describe the EXISTING Merge, which is not changed: they pass unchanged on the PR head's gtid.go.

const mysqlTestUUID3 = "aaaaaaaa-0000-11f1-8000-000000000003"

func entries(l List) []Gtid {
	out := append([]Gtid(nil), l...)
	sort.Slice(out, func(i, j int) bool {
		if out[i].ServerID != out[j].ServerID {
			return out[i].ServerID < out[j].ServerID
		}
		if out[i].DomainID != out[j].DomainID {
			return out[i].DomainID < out[j].DomainID
		}
		return out[i].SeqNo < out[j].SeqNo
	})
	return out
}

func sameEntries(t *testing.T, got List, want ...Gtid) {
	t.Helper()
	if !reflect.DeepEqual(entries(got), entries(List(want))) {
		t.Fatalf("entries (as a set)\n got  %+v\n want %+v", entries(got), entries(List(want)))
	}
}

func TestGtidIdentity(t *testing.T) {
	u, v := mysqlWant(mysqlTestUUID1, "", 10), mysqlWant(mysqlTestUUID2, "", 10)
	ux, vx := mysqlWant(mysqlTestUUID1, "x", 10), mysqlWant(mysqlTestUUID2, "x", 10)
	if u.Identity() == v.Identity() || u.Identity() == ux.Identity() || ux.Identity() == vx.Identity() {
		t.Fatal("two UUIDs, or a UUID and its tag, share an identity")
	}
	if got, want := u.Identity(), (Identity{ServerID: u.ServerID, DomainID: 0}); got != want {
		t.Fatalf("Identity() = %+v, want %+v", got, want)
	}
	if mysqlWant(mysqlTestUUID1, "", 10).Identity() != mysqlWant(mysqlTestUUID1, "", 99).Identity() {
		t.Fatal("the sequence is part of the identity")
	}
	if a, b := (Gtid{DomainID: 1, ServerID: 2}), (Gtid{DomainID: 2, ServerID: 1}); a.Identity() == b.Identity() {
		t.Fatal("ServerID and DomainID are interchangeable in Identity")
	}
}

func TestMergeByIdentity(t *testing.T) {
	g := func(uuid, tag string, seq uint64) Gtid { return mysqlWant(uuid, tag, seq) }
	u1, u2, u3 := mysqlTestUUID1, mysqlTestUUID2, mysqlTestUUID3
	cases := []struct {
		name  string
		a, b  List
		want  []Gtid
		order []Gtid // the order of first appearance, a first
	}{
		{"multiple untagged UUIDs stay separate", List{g(u1, "", 100), g(u2, "", 50)}, List{g(u1, "", 90), g(u3, "", 7)},
			[]Gtid{g(u1, "", 100), g(u2, "", 50), g(u3, "", 7)}, []Gtid{g(u1, "", 100), g(u2, "", 50), g(u3, "", 7)}},
		{"one UUID, different tags stay separate", List{g(u1, "", 10), g(u1, "x", 5)}, List{g(u1, "y", 3), g(u1, "x", 8)},
			[]Gtid{g(u1, "", 10), g(u1, "x", 8), g(u1, "y", 3)}, []Gtid{g(u1, "", 10), g(u1, "x", 8), g(u1, "y", 3)}},
		{"the same tag of different UUIDs stays separate", List{g(u1, "x", 5), g(u2, "x", 9)}, List{g(u2, "x", 4), g(u1, "x", 6)},
			[]Gtid{g(u1, "x", 6), g(u2, "x", 9)}, []Gtid{g(u1, "x", 6), g(u2, "x", 9)}},
		{"overlapping identities keep the highest sequence, from either list", List{g(u1, "", 100), g(u2, "", 3)}, List{g(u1, "", 105), g(u2, "", 2)},
			[]Gtid{g(u1, "", 105), g(u2, "", 3)}, []Gtid{g(u1, "", 105), g(u2, "", 3)}},
		{"an identity in one list only is kept", List{g(u1, "", 10)}, List{g(u2, "", 20)},
			[]Gtid{g(u1, "", 10), g(u2, "", 20)}, []Gtid{g(u1, "", 10), g(u2, "", 20)}},
		{"duplicate identities in the receiver: the maximum, not the last", List{g(u1, "", 10), g(u1, "", 5)}, List{},
			[]Gtid{g(u1, "", 10)}, []Gtid{g(u1, "", 10)}},
		{"duplicate identities in the argument and across the lists", List{g(u1, "", 5)}, List{g(u1, "", 12), g(u1, "", 7)},
			[]Gtid{g(u1, "", 12)}, []Gtid{g(u1, "", 12)}},
		{"equal sequences give one entry", List{g(u1, "", 10)}, List{g(u1, "", 10)},
			[]Gtid{g(u1, "", 10)}, []Gtid{g(u1, "", 10)}},
		{"a zero sequence is an entry like any other", List{g(u1, "", 0)}, List{g(u2, "", 4)},
			[]Gtid{g(u1, "", 0), g(u2, "", 4)}, []Gtid{g(u1, "", 0), g(u2, "", 4)}},
		{"both empty", List{}, List{}, nil, nil},
		{"nil operands", nil, nil, nil, nil},
		{"empty receiver", List{}, List{g(u2, "", 4), g(u1, "", 1)}, []Gtid{g(u2, "", 4), g(u1, "", 1)}, []Gtid{g(u2, "", 4), g(u1, "", 1)}},
		{"empty argument", List{g(u2, "", 4), g(u1, "", 1)}, List{}, []Gtid{g(u2, "", 4), g(u1, "", 1)}, []Gtid{g(u2, "", 4), g(u1, "", 1)}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a0, b0 := append(List(nil), c.a...), append(List(nil), c.b...)
			got := c.a.MergeByIdentity(c.b)
			sameEntries(t, got, c.want...)
			if len(got) != len(c.order) || (len(got) > 0 && !reflect.DeepEqual([]Gtid(got), c.order)) {
				t.Fatalf("order of first appearance\n got  %+v\n want %+v", got, c.order)
			}
			// neither operand is modified, in content or in order
			if !reflect.DeepEqual(append(List(nil), c.a...), a0) || !reflect.DeepEqual(append(List(nil), c.b...), b0) {
				t.Fatalf("an operand was modified: a %+v -> %+v, b %+v -> %+v", a0, c.a, b0, c.b)
			}
			// the result is made of copies: writing into it changes neither operand
			for i := range got {
				got[i].SeqNo = 1 << 60
			}
			if !reflect.DeepEqual(append(List(nil), c.a...), a0) || !reflect.DeepEqual(append(List(nil), c.b...), b0) {
				t.Fatal("the result shares memory with an operand")
			}
		})
	}
}

// Input non-mutation with spare capacity: the result must not be a view of the receiver's backing array.
func TestMergeByIdentityDoesNotShareMemory(t *testing.T) {
	backing := make(List, 2, 8)
	backing[0], backing[1] = mysqlWant(mysqlTestUUID1, "", 10), mysqlWant(mysqlTestUUID2, "", 20)
	recv := backing[:2]
	recv.MergeByIdentity(List{mysqlWant(mysqlTestUUID3, "", 5)})
	if full := backing[:3]; full[2] != (Gtid{}) {
		t.Fatalf("the receiver's spare capacity was written: %+v", full[2])
	}
}

// The election consumer: after the relevant entries are selected, the existing accessor gives the sequences.
func TestMergeByIdentityThenGetSeqNos(t *testing.T) {
	u, v := mysqlTestUUID1, mysqlTestUUID2
	exec := *NewMySQLList(u+":1-67,\n"+v+":1-9", mysqlTestCRC)
	ret := *NewMySQLList(u+":68-70", mysqlTestCRC)
	got := exec.MergeByIdentity(ret).GetSeqNos()
	if !reflect.DeepEqual(got, []uint64{70, 9}) {
		t.Fatalf("GetSeqNos() of the merge = %v, want [70 9]", got)
	}
}

// ---- the existing Merge, characterized (not changed): MariaDB semantics ----

func TestMergeContract(t *testing.T) {
	g := func(domain, server, seq uint64) Gtid { return Gtid{DomainID: domain, ServerID: server, SeqNo: seq} }
	cases := []struct {
		name string
		a, b List
		want []Gtid
	}{
		{"grouped by DomainID alone: two servers of a domain give one entry", List{g(0, 1, 10)}, List{g(0, 2, 12)}, []Gtid{g(0, 2, 12)}},
		{"different domains stay separate", List{g(0, 1, 10)}, List{g(1, 1, 3)}, []Gtid{g(0, 1, 10), g(1, 1, 3)}},
		{"receiver duplicates of a domain: the LAST wins whatever its SeqNo", List{g(0, 1, 10), g(0, 2, 5)}, List{}, []Gtid{g(0, 2, 5)}},
		{"a receiver duplicate that lost is still replaced by a greater entry of the argument", List{g(0, 1, 10), g(0, 2, 5)}, List{g(0, 3, 7)}, []Gtid{g(0, 3, 7)}},
		{"argument entry equal to the receiver's: the receiver's entry, with its ServerID, is kept", List{g(0, 1, 10)}, List{g(0, 2, 10)}, []Gtid{g(0, 1, 10)}},
		{"argument entry lower: the receiver's is kept", List{g(0, 1, 10)}, List{g(0, 2, 9)}, []Gtid{g(0, 1, 10)}},
		{"argument duplicates: the highest wins", List{}, List{g(0, 1, 5), g(0, 2, 8), g(0, 3, 6)}, []Gtid{g(0, 2, 8)}},
		{"MySQL-shaped lists: every untagged UUID collapses into one entry", List{g(0, 11, 100), g(0, 22, 50)}, List{g(0, 33, 7)}, []Gtid{g(0, 22, 50)}},
		{"MySQL-shaped lists: the same tag of different UUIDs collapses", List{g(77, 11, 5), g(77, 22, 9)}, List{}, []Gtid{g(77, 22, 9)}},
		{"both empty", List{}, List{}, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a0, b0 := append(List(nil), c.a...), append(List(nil), c.b...)
			got := c.a.Merge(c.b)
			sameEntries(t, got, c.want...) // the order of Merge is not defined: compared as a set
			if !reflect.DeepEqual(append(List(nil), c.a...), a0) || !reflect.DeepEqual(append(List(nil), c.b...), b0) {
				t.Fatalf("an operand was modified: a %+v -> %+v, b %+v -> %+v", a0, c.a, b0, c.b)
			}
			for i := range got {
				got[i].SeqNo = 1 << 60
			}
			if !reflect.DeepEqual(append(List(nil), c.a...), a0) || !reflect.DeepEqual(append(List(nil), c.b...), b0) {
				t.Fatal("the result shares memory with an operand")
			}
		})
	}
}
