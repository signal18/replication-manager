// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.
// Redistribution/Reuse of this code is permitted under the GNU v3 license, as
// an additional term, ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integral text.

package gtid

import (
	"hash/crc64"
	"reflect"
	"strings"
	"testing"
)

func TestGtid(t *testing.T) {
	gtid := "0-1-100,1-2-101"
	list := NewList(gtid)
	domains := list.GetDomainIDs()
	if domains[0] != 0 || domains[1] != 1 {
		t.Error("Domains should be {0,1}")
	}
	servers := list.GetServerIDs()
	if servers[0] != 1 || servers[1] != 2 {
		t.Error("Servers should be {1,2}")
	}
	seqnos := list.GetSeqNos()
	if seqnos[0] != 100 || seqnos[1] != 101 {
		t.Error("Sequences should be {100,101}")
	}
}

func TestEmptyGtid(t *testing.T) {
	gtid := ""
	list := NewList(gtid)
	if len(*list) != 0 {
		t.Error("Expected empty Gtid List slice")
	}
}

func TestEqualGtid(t *testing.T) {
	gtid1 := "16045609-16045609-29,11026797-11026797-147"
	gtid2 := "11026797-11026797-147"
	list1 := NewList(gtid1)
	list2 := NewList(gtid2)
	re := list1.Equal(list2)
	t.Log("Comparison returned ", re)
}

// MySQL GTID sets (NewMySQLList / NewMySQLGtid). The inputs are forms MySQL accepts (GTID sets of MySQL 8.4); the expected entries
// are written by hand from the mapping the abstraction documents: ServerID is the CRC-64 of the upper-case UUID, DomainID is 0 for
// the untagged group and the CRC-64 of the upper-case tag otherwise, and SeqNo is the upper endpoint of the group's intervals.
// "control" cases pass with the parser as it was before the grouping of intervals and tags, "fix" cases do not.
const (
	mysqlTestUUID1 = "3e11fa47-71ca-4123-9e33-c80aa9429562"
	mysqlTestUUID2 = "8f67b9d3-ed38-4222-a8fb-b23d4997f37f"
)

var mysqlTestCRC = crc64.MakeTable(crc64.ECMA)

func mysqlWant(uuid, tag string, seq uint64) Gtid {
	g := Gtid{ServerID: crc64.Checksum([]byte(strings.ToUpper(uuid)), mysqlTestCRC), SeqNo: seq}
	if tag != "" {
		g.DomainID = crc64.Checksum([]byte(strings.ToUpper(tag)), mysqlTestCRC)
	}
	return g
}

func mysqlInput(s string) string {
	return strings.NewReplacer("{U}", mysqlTestUUID1, "{V}", mysqlTestUUID2).Replace(s)
}

func TestNewMySQLList(t *testing.T) {
	u, v := mysqlTestUUID1, mysqlTestUUID2
	for _, c := range []struct {
		kind, name, in string
		want           []Gtid
	}{
		// ordinary single untagged intervals
		{"control", "position", "{U}:5", []Gtid{mysqlWant(u, "", 5)}},
		{"control", "interval", "{U}:1-100", []Gtid{mysqlWant(u, "", 100)}},
		{"control", "interval not starting at 1", "{U}:50-100", []Gtid{mysqlWant(u, "", 100)}},
		{"control", "two UUIDs on separate lines", "{U}:1-100,\n{V}:1-50", []Gtid{mysqlWant(u, "", 100), mysqlWant(v, "", 50)}},
		{"control", "two UUIDs with spaces", "{U}:1-5 , {V}:1-3", []Gtid{mysqlWant(u, "", 5), mysqlWant(v, "", 3)}},
		{"control", "upper-case UUID", "3E11FA47-71CA-4123-9E33-C80AA9429562:1-5", []Gtid{mysqlWant(u, "", 5)}},
		{"control", "empty set", "", nil},
		// multiple untagged intervals of one UUID: one group, the upper endpoint of its highest interval
		{"fix", "two intervals", "{U}:1-50:60-100", []Gtid{mysqlWant(u, "", 100)}},
		{"fix", "three intervals", "{U}:1-10:20-30:40-50", []Gtid{mysqlWant(u, "", 50)}},
		{"fix", "adjacent intervals", "{U}:1-50:51-100", []Gtid{mysqlWant(u, "", 100)}},
		{"fix", "intervals out of order", "{U}:60-100:1-50", []Gtid{mysqlWant(u, "", 100)}},
		{"fix", "repeated interval", "{U}:1-5:1-5", []Gtid{mysqlWant(u, "", 5)}},
		{"fix", "intervals, then another UUID", "{U}:1-50:60-100,\n{V}:1-3", []Gtid{mysqlWant(u, "", 100), mysqlWant(v, "", 3)}},
		// existing single-tag behaviour
		{"control", "tag, position", "{U}:x:5", []Gtid{mysqlWant(u, "x", 5)}},
		{"control", "tag, interval", "{U}:x:1-100", []Gtid{mysqlWant(u, "x", 100)}},
		{"control", "tag in upper case", "{U}:X:1-100", []Gtid{mysqlWant(u, "x", 100)}},
		{"control", "tag, two UUIDs", "{U}:x:1-100,\n{V}:x:1-50", []Gtid{mysqlWant(u, "x", 100), mysqlWant(v, "x", 50)}},
		// several intervals in a tagged group, several tagged groups
		{"fix", "tag, two intervals", "{U}:x:1-50:60-100", []Gtid{mysqlWant(u, "x", 100)}},
		{"fix", "two tags", "{U}:x:1-100:y:1-50", []Gtid{mysqlWant(u, "x", 100), mysqlWant(u, "y", 50)}},
		{"fix", "two tags, groups kept in text order", "{U}:y:1-5:x:1-5", []Gtid{mysqlWant(u, "y", 5), mysqlWant(u, "x", 5)}},
		// untagged and tagged intervals under one UUID: one entry per group, the untagged one first
		{"fix", "untagged then tag", "{U}:1-100:x:1-50", []Gtid{mysqlWant(u, "", 100), mysqlWant(u, "x", 50)}},
		{"fix", "untagged then two tags, then another UUID", "{U}:1-10:x:1-5:y:1-5,\n{V}:z:1-3", []Gtid{mysqlWant(u, "", 10), mysqlWant(u, "x", 5), mysqlWant(u, "y", 5), mysqlWant(v, "z", 3)}},
		{"fix", "two untagged intervals then a tag", "{U}:1-50:60-100:x:1-5", []Gtid{mysqlWant(u, "", 100), mysqlWant(u, "x", 5)}},
		{"fix", "upper-case set, as the failover position is read", strings.ToUpper("{U}:1-100:x:1-50"), []Gtid{mysqlWant(u, "", 100), mysqlWant(u, "x", 50)}},
		// a tag occurrence without an interval, or an upper endpoint that does not fit in 64 bits, leaves the element on its former reading
		{"control", "tag repeated without an interval", "{U}:x:1-5:x", []Gtid{mysqlWant(u, "", 1)}},
		{"control", "tag followed by the same tag", "{U}:x:x:1-5", []Gtid{mysqlWant(u, "", 1)}},
		{"control", "upper endpoint out of range in a mixed element", "{U}:1-99999999999999999999:x:1-5", []Gtid{mysqlWant(u, "", 1)}},
		{"control", "second interval out of range", "{U}:1-5:99999999999999999999", []Gtid{mysqlWant(u, "1-5", ^uint64(0))}},
		{"fix", "tag repeated with intervals", "{U}:x:1-5:y:1-3:x:7-9", []Gtid{mysqlWant(u, "x", 9), mysqlWant(u, "y", 3)}},
		// inputs outside the corrected forms keep the output they had
		{"control", "bare UUID", "{U}", []Gtid{mysqlWant(u, "", 1)}},
		{"control", "interval that is not a number", "{U}:a-b", []Gtid{mysqlWant(u, "", 0)}},
		{"control", "interval without an upper endpoint", "{U}:1-", []Gtid{mysqlWant(u, "", 0)}},
		{"control", "interval from 0", "{U}:0-5", []Gtid{mysqlWant(u, "", 5)}},
	} {
		c := c
		t.Run(c.kind+"/"+c.name, func(t *testing.T) {
			got := []Gtid(*NewMySQLList(mysqlInput(c.in), mysqlTestCRC))
			if len(got) == 0 && len(c.want) == 0 {
				return
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("NewMySQLList(%q)\n got  %+v\n want %+v", c.in, got, c.want)
			}
		})
	}
}

// NewMySQLGtid returns one Gtid: for an element with several groups, the first one (the untagged group when there is one).
func TestNewMySQLGtidIsTheFirstGroup(t *testing.T) {
	u := mysqlTestUUID1
	for _, c := range []struct {
		kind, name, in string
		want           Gtid
	}{
		{"control", "position", "{U}:5", mysqlWant(u, "", 5)},
		{"control", "tag, interval", "{U}:x:1-100", mysqlWant(u, "x", 100)},
		{"fix", "two intervals", "{U}:1-50:60-100", mysqlWant(u, "", 100)},
		{"fix", "untagged then tag", "{U}:1-100:x:1-50", mysqlWant(u, "", 100)},
		{"fix", "two tags", "{U}:x:1-100:y:1-50", mysqlWant(u, "x", 100)},
	} {
		c := c
		t.Run(c.kind+"/"+c.name, func(t *testing.T) {
			if got := *NewMySQLGtid(mysqlInput(c.in), mysqlTestCRC); got != c.want {
				t.Errorf("NewMySQLGtid(%q) = %+v, want %+v", c.in, got, c.want)
			}
		})
	}
}

// The consumers of the list read it by domain (the election: the master's domain 0) and by server (GetSeqServerIdNos: the first
// entry of a server; the rejoin of a MariaDB server reads it so, the rejoin of a MySQL or Percona server compares each identity of
// its UUID, see isReplicationAheadOfMasterElection). Tagged groups stay in their own domain, they are not folded into domain 0.
func TestNewMySQLListConsumers(t *testing.T) {
	u := mysqlTestUUID1
	serverU := mysqlWant(u, "", 0).ServerID
	for _, c := range []struct {
		kind, name, in string
		domain0        []uint64
		serverSeq      uint64
	}{
		{"control", "untagged interval", "{U}:1-100", []uint64{100}, 100},
		{"fix", "intervals", "{U}:1-50:60-100,\n{V}:1-3", []uint64{100, 3}, 100},
		{"fix", "untagged then tag: only the untagged group is in domain 0", "{U}:1-100:x:1-50", []uint64{100}, 100},
		{"control", "tag only: no entry in domain 0", "{U}:x:1-100", nil, 100},
		{"fix", "two tags: no entry in domain 0", "{U}:x:1-100:y:1-50", nil, 100},
	} {
		c := c
		t.Run(c.kind+"/"+c.name, func(t *testing.T) {
			l := NewMySQLList(mysqlInput(c.in), mysqlTestCRC)
			if got := l.GetSeqDomainIdNos(0); !(len(got) == 0 && len(c.domain0) == 0) && !reflect.DeepEqual(got, c.domain0) {
				t.Errorf("GetSeqDomainIdNos(0) of %q = %v, want %v", c.in, got, c.domain0)
			}
			if got := l.GetSeqServerIdNos(serverU); got != c.serverSeq {
				t.Errorf("GetSeqServerIdNos of %q = %d, want %d", c.in, got, c.serverSeq)
			}
		})
	}
}

func TestTransactionsBehind(t *testing.T) {
	for _, c := range []struct {
		read, applied string
		want          int64
	}{
		{"0-17963328-1004338", "0-17963328-1000477", 3861},
		{"0-1-10,1-2-50", "0-1-4,1-3-45", 11},
		{"0-1-10", "0-1-10", 0},
		{"0-1-10", "0-1-12", 0},
		{"0-1-10", "", 0},
		{"master.00000001000000920000009F:1690680", "0-1-1", 0},
	} {
		if got := TransactionsBehind(c.read, c.applied); got != c.want {
			t.Errorf("TransactionsBehind(%q, %q) = %d, want %d", c.read, c.applied, got, c.want)
		}
	}
}

// A nil list prints as "" (a crash record without an election GTID crashed the rejoin of a
// MySQL old master on a nil dereference).
func TestSprintOfNil(t *testing.T) {
	if got := SprintOf(nil); got != "" {
		t.Fatalf("nil list: %q", got)
	}
	if got := SprintOf(NewList("0-1-5")); got != "0-1-5" {
		t.Fatalf("list: %q", got)
	}
}
