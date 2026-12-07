// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package regtest

import (
	"database/sql"
	"encoding/json"
	"hash/crc64"
	"testing"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/gtid"
)

// The legacy ranking premise of the election scenarios (#2451) is measured from the raw coordinates of the managed replication status, so it
// is the same on the release and on the build under test. These tests state that with one raw fixture read through BOTH acquisitions of the
// monitor's SlaveGtid: gtid.NewList (the release) and gtid.NewMySQLList (the corrected parser). The values are written by hand.

const (
	// a decimal-only third group, hexadecimal letters in the first: the MariaDB parser reads 3333 as a sequence number and a domain of 0
	premiseDecimalUUID = "aaaa1111-2222-3333-4444-555555555555"
	// a letter in the third group: the MariaDB parser derives 0
	premiseHexUUID = "11f1aaaa-2222-3b3c-4444-555555555555"
)

// premiseStatus is the managed replication status row of a replica with the given sets, as the monitor stores it.
func premiseStatus(executed, ioPos string) cluster.ReplicationList {
	type nativeRow struct {
		dbhelper.SlaveStatus
		Plugin string `json:"plugin"`
	}
	b, err := json.Marshal([]nativeRow{{Plugin: cluster.ReplicationPluginMySQLNative, SlaveStatus: dbhelper.SlaveStatus{
		ConnectionName:   sql.NullString{String: "", Valid: true},
		ExecutedGtidSet:  sql.NullString{String: executed, Valid: executed != ""},
		GtidIOPos:        sql.NullString{String: ioPos, Valid: ioPos != ""},
		MasterLogFile:    sql.NullString{String: "mysql-bin.000001", Valid: true},
		ReadMasterLogPos: sql.NullString{String: "100", Valid: true},
	}}})
	if err != nil {
		panic(err)
	}
	var l cluster.ReplicationList
	if err := json.Unmarshal(b, &l); err != nil {
		panic(err)
	}
	return l
}

// premiseServer is a replica whose SlaveGtid was filled by one of the two acquisitions of the same executed set: corrected = the build under
// test (gtid.NewMySQLList), otherwise the release (gtid.NewList).
func premiseServer(url, executed, ioPos string, corrected bool) *cluster.ServerMonitor {
	srv := &cluster.ServerMonitor{URL: url, Replications: premiseStatus(executed, ioPos)}
	if corrected {
		srv.SlaveGtid = gtid.NewMySQLList(executed, crc64.MakeTable(crc64.ECMA))
	} else {
		srv.SlaveGtid = gtid.NewList(executed)
	}
	return srv
}

// The same raw fixture establishes the same legacy premise whichever parser fills the monitor's SlaveGtid: the value the release derived
// from the UUID (3333, equal for a replica at 90 and one at 100: nothing in it is progress), 0 for a UUID with a letter in the third group.
func TestLegacyPremiseLivePathDoesNotDependOnTheCandidateParser(t *testing.T) {
	for _, c := range []struct {
		uuid string
		want uint64
	}{{premiseDecimalUUID, 3333}, {premiseHexUUID, 0}} {
		for _, corrected := range []bool{false, true} {
			a := premiseServer("a", c.uuid+":1-90", "", corrected)
			b := premiseServer("b", c.uuid+":1-100", "", corrected)
			for _, srv := range []*cluster.ServerMonitor{a, b} {
				got, err := legacyParsedSeq(srv, 0, false)
				if err != nil || got != c.want {
					t.Errorf("uuid %s corrected-parser=%t server %s: legacy value %d (%v), want %d", c.uuid, corrected, srv.URL, got, err, c.want)
				}
			}
		}
	}
}

// What the candidate's own field holds is NOT the legacy premise: with the corrected parser A and B differ (90, 100), with the release one they
// do not (3333, 3333). The fixture below pins the two numbers, so the reason for reading the raw status stays visible.
func TestCandidateSlaveGtidIsNotTheLegacyValue(t *testing.T) {
	sum := func(l *gtid.List) (n uint64) {
		for _, v := range l.GetSeqDomainIdNos(0) {
			n += v
		}
		return
	}
	a, b := premiseServer("a", premiseDecimalUUID+":1-90", "", true), premiseServer("b", premiseDecimalUUID+":1-100", "", true)
	if sum(a.SlaveGtid) != 90 || sum(b.SlaveGtid) != 100 {
		t.Fatalf("the corrected parser must give the progress: A=%d B=%d, want 90 and 100", sum(a.SlaveGtid), sum(b.SlaveGtid))
	}
	a, b = premiseServer("a", premiseDecimalUUID+":1-90", "", false), premiseServer("b", premiseDecimalUUID+":1-100", "", false)
	if sum(a.SlaveGtid) != 3333 || sum(b.SlaveGtid) != 3333 {
		t.Fatalf("the release parser must give the UUID's number: A=%d B=%d, want 3333 twice", sum(a.SlaveGtid), sum(b.SlaveGtid))
	}
}

// The raw read is the release's acquisition: GetSlaveStatus(ReplicationSourceName), ExecutedGtidSet through gtid.NewList, the master's domain
// (srv.go and the election's live path at the merge-base). Compared with that literal on sets that exercise the parser: several UUIDs, a
// first group that is itself decimal (a domain the master does not have), an empty set.
func TestLegacyPremiseLivePathReproducesTheReleaseAcquisition(t *testing.T) {
	release := func(srv *cluster.ServerMonitor, domain uint64) uint64 {
		ss, err := srv.GetSlaveStatus(srv.ReplicationSourceName)
		if err != nil {
			t.Fatal(err)
		}
		var n uint64
		for _, v := range gtid.NewList(ss.ExecutedGtidSet.String).GetSeqDomainIdNos(domain) {
			n += v
		}
		return n
	}
	for _, set := range []string{
		premiseDecimalUUID + ":1-100",
		premiseDecimalUUID + ":1-100," + premiseHexUUID + ":1-7",
		"11111111-2222-3333-4444-555555555555:1-100", // first group decimal: domain 11111111
		premiseHexUUID + ":1-100",
		"",
	} {
		for _, domain := range []uint64{0, 11111111} {
			srv := premiseServer("a", set, "", true)
			got, err := legacyParsedSeq(srv, domain, false)
			if err != nil {
				t.Fatalf("set %q: %v", set, err)
			}
			if want := release(srv, domain); got != want {
				t.Errorf("set %q domain %d: legacy value %d, the release acquisition gives %d", set, domain, got, want)
			}
		}
	}
}

// The failed path reads the received coordinate whatever SlaveGtid holds, as before.
func TestLegacyPremiseFailedPathReadsTheReceivedCoordinate(t *testing.T) {
	for _, corrected := range []bool{false, true} {
		srv := premiseServer("a", premiseHexUUID+":1-100", premiseDecimalUUID+":1-90", corrected)
		got, err := legacyParsedSeq(srv, 0, true)
		if err != nil || got != 3333 {
			t.Errorf("corrected-parser=%t: failed-path value %d (%v), want 3333 from the received coordinate", corrected, got, err)
		}
	}
}

// A status that cannot be read is not a measure of anything, on either path: the scenario stops as UNESTABLISHED (premise()), it is never a
// control. The live path used to return 0 for a monitor without SlaveGtid, which read as "premise absent".
func TestLegacyPremiseUnreadableStatusIsAnErrorOnBothPaths(t *testing.T) {
	srv := &cluster.ServerMonitor{URL: "a"}
	for _, failed := range []bool{false, true} {
		if got, err := legacyParsedSeq(srv, 0, failed); err == nil {
			t.Errorf("failedPath=%t: value %d without a status, want an error", failed, got)
		}
	}
}
