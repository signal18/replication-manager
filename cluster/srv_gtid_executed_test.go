// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"errors"
	"fmt"
	"hash/crc64"
	"io"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/monitors/rdbms"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/gtid"
	"github.com/signal18/replication-manager/utils/s18log"
	"github.com/signal18/replication-manager/utils/state"
	"github.com/sirupsen/logrus"
)

// The GTID snapshot of a MySQL or Percona server is the executed set, the lists made from it (GTIDBinlogPos, CurrentGtid) and the hash of
// the server's UUID (HashUUID, the identity the election adds for the primary's own transactions), with server.Variables["GTID_EXECUTED"].
// They are made from the one variables read of the refresh that acquired the set, which is complete (the variables table cuts it at 1,024
// characters), and published with it: not after the case-kept read that follows. A refresh whose read did not acquire the set publishes
// none of them as read: the snapshot of the last read that did stays (and is not fresh), and before a first one nothing is held.

// gtidHistory is n UUIDs of contiguous ranges, newline-separated as MySQL prints them, upper-cased as the monitor holds them (n = 40
// gives 1,678 characters, past the 1,024 of the variables table).
func gtidHistory(n int) string {
	var parts []string
	for i := 1; i <= n; i++ {
		parts = append(parts, fmt.Sprintf("%08X-AAAA-4BBB-8CCC-%012X:1-3", 0x1000+i, i))
	}
	return strings.Join(parts, ",\n")
}

func gtidTestServer(t *testing.T) (*ServerMonitor, sqlmock.Sqlmock) {
	t.Helper()
	logger := logrus.New()
	logger.SetOutput(io.Discard)
	cl := &Cluster{Name: "gx", Conf: &config.Config{}, StateMachine: &state.StateMachine{}, Logrus: logger, crcTable: gtidTestCrc}
	cl.StateMachine.Init()
	cl.SqlErrorLog, cl.SqlGeneralLog = logger, logger
	cl.SQLErrorLog, cl.SQLGeneralLog = s18log.NewHttpLog(20), s18log.NewHttpLog(20)
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatal(err)
	}
	mock.MatchExpectationsInOrder(false)
	t.Cleanup(func() { db.Close() })
	srv := &ServerMonitor{Observation: rdbms.Observation{DBVersion: electionVersion("MySQL", 8, 4), Variables: config.NewStringsMap(), Status: config.NewStringsMap(), PrevStatus: config.NewStringsMap()}, URL: "db1:3306", Host: "db1", Port: "3306", ClusterGroup: cl, Conn: sqlx.NewDb(db, "mysql"),
		SensitiveVariables: config.NewStringsMap(), Datadir: t.TempDir(),
		VariablesMap: config.NewVariablesMap(), EngineInnoDB: config.NewStringsMap(), PFSInstruments: config.NewStringsMap(),
		Plugins: dbhelper.NewPluginsMap(), Users: dbhelper.NewGrantsMap(), BinaryLogFiles: dbhelper.NewBinaryLogMetaMap(), WorkLoad: config.NewWorkLoadsMap(),
		JobResults: config.NewTasksMap(), DelayStat: new(ServerDelayStat)}
	// what the constructor does after the maps (newServerMonitor): the workload series start from the current one
	srv.DelayStat.ResetDelayStat()
	srv.CurrentWorkLoad()
	srv.WorkLoad.Set("max", srv.WorkLoad.Get("current"))
	srv.WorkLoad.Set("average", srv.WorkLoad.Get("current"))
	return srv, mock
}

func identityCount(l *gtid.List) int {
	n := map[gtid.Identity]bool{}
	for _, g := range *l {
		n[g.Identity()] = true
	}
	return len(n)
}

func uuidHash(uuid string) uint64 {
	return crc64.Checksum([]byte(strings.ToUpper(uuid)), gtidTestCrc)
}

func TestSetMySQLGTIDSnapshot(t *testing.T) {
	srv, _ := gtidTestServer(t)
	long := gtidHistory(40)
	srv.setMySQLGTIDSnapshot(long, "3e11fa47-71ca-11e1-9e33-c80aa9429562")
	if srv.GTIDExecuted != long {
		t.Fatalf("GTIDExecuted: %d chars, want %d", len(srv.GTIDExecuted), len(long))
	}
	if srv.GTIDBinlogPos == nil || identityCount(srv.GTIDBinlogPos) != 40 {
		t.Fatalf("GTIDBinlogPos identities: %v", srv.GTIDBinlogPos)
	}
	if srv.CurrentGtid != srv.GTIDBinlogPos {
		t.Error("CurrentGtid is not the list GTIDBinlogPos holds")
	}
	if want := gtid.NewMySQLList(long, gtidTestCrc); fmt.Sprint(*srv.GTIDBinlogPos) != fmt.Sprint(*want) {
		t.Error("GTIDBinlogPos is not the parse of GTIDExecuted")
	}
	if srv.HashUUID != uuidHash("3E11FA47-71CA-11E1-9E33-C80AA9429562") {
		t.Errorf("HashUUID is the hash of the upper-cased UUID: %d", srv.HashUUID)
	}
	// the latest snapshot replaces the previous one: nothing accumulates
	short := gtidHistory(3)
	srv.setMySQLGTIDSnapshot(short, "AAAAAAAA-0000-0000-0000-000000000001")
	if srv.GTIDExecuted != short || len(*srv.GTIDBinlogPos) != 3 || srv.CurrentGtid != srv.GTIDBinlogPos || srv.HashUUID != uuidHash("AAAAAAAA-0000-0000-0000-000000000001") {
		t.Errorf("a later snapshot did not replace the previous one: %d chars, %d gtids", len(srv.GTIDExecuted), len(*srv.GTIDBinlogPos))
	}
	// a set that is empty because no GTID was executed is a set: an empty list, not nil
	srv.setMySQLGTIDSnapshot("", "AAAAAAAA-0000-0000-0000-000000000001")
	if srv.GTIDExecuted != "" || srv.GTIDBinlogPos == nil || len(*srv.GTIDBinlogPos) != 0 {
		t.Errorf("an empty set: %q %v", srv.GTIDExecuted, srv.GTIDBinlogPos)
	}
}

// gtidRead says how the two variables reads of one refresh of a MySQL 8.4 server go.
type gtidRead struct {
	set   *string // the GTID_EXECUTED row of the upper-cased read; nil: the row is missing
	uuid  string  // SERVER_UUID
	fail  string  // how the upper-cased read fails: "query", "stream-before" or "stream-after" the GTID row, "scan-after" the GTID row; "" it completes
	lower string  // "fail": the case-kept read fails
}

// expect registers what Refresh asks until the end of its variables reads.
func (g gtidRead) expect(mock sqlmock.Sqlmock) {
	mock.ExpectQuery(`SELECT version\(\)`).WillReturnRows(sqlmock.NewRows([]string{"version()"}).AddRow("8.4.13"))
	mock.ExpectQuery(`SELECT @@version_comment`).WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow("MySQL Community Server - GPL"))
	upper := `UPPER\(CASE WHEN UPPER\(Variable_name\) = 'GTID_EXECUTED' THEN @@GLOBAL.gtid_executed`
	lower := `, CASE WHEN UPPER\(Variable_name\) = 'GTID_EXECUTED' THEN @@GLOBAL.gtid_executed`
	rows := func(lowerCase bool) *sqlmock.Rows {
		// SERVER_ID, SERVER_UUID, GTID_EXECUTED, GTID_MODE, in this order
		r := sqlmock.NewRows([]string{"variable_name", "value"}).AddRow("SERVER_ID", "9").AddRow("SERVER_UUID", g.uuid)
		if g.set != nil {
			v := *g.set
			if lowerCase {
				v = strings.ToLower(v)
			}
			r.AddRow("GTID_EXECUTED", v)
		}
		if g.fail == "scan-after" && !lowerCase {
			return r.AddRow("GTID_MODE", nil) // NULL into a string: the Scan fails after the GTID row
		}
		r.AddRow("GTID_MODE", "ON")
		if !lowerCase {
			switch g.fail {
			case "stream-before":
				r.RowError(1, errors.New("stream broke")) // after SERVER_ID, before SERVER_UUID and the GTID row
			case "stream-after":
				r.RowError(3, errors.New("stream broke")) // after the GTID row
			}
		}
		return r
	}
	if g.fail == "query" {
		mock.ExpectQuery(upper).WillReturnError(errors.New("connection lost"))
		return
	}
	mock.ExpectQuery(upper).WillReturnRows(rows(false))
	if g.lower == "fail" {
		mock.ExpectQuery(lower).WillReturnError(errors.New("connection lost"))
		return
	}
	mock.ExpectQuery(lower).WillReturnRows(rows(true))
}

const (
	gtidUUIDA = "3E11FA47-71CA-11E1-9E33-C80AA9429562"
	gtidUUIDB = "AAAAAAAA-0000-4000-8000-000000000002"
)

func TestRefreshPublishesTheCompleteSnapshot(t *testing.T) {
	long := gtidHistory(40)
	if len(long) <= 1024 {
		t.Fatalf("fixture not longer than the variables table's column: %d", len(long))
	}
	srv, mock := gtidTestServer(t)
	gtidRead{set: &long, uuid: gtidUUIDA}.expect(mock)
	if err := srv.Refresh(); err != nil {
		t.Fatal(err)
	}
	// the consumers hold the same complete set, made from the one value acquired
	if got := srv.Variables.Get("GTID_EXECUTED"); got != long {
		t.Errorf("Variables[GTID_EXECUTED]: %d chars, want %d", len(got), len(long))
	}
	if srv.GTIDExecuted != long {
		t.Errorf("GTIDExecuted: %d chars, want %d", len(srv.GTIDExecuted), len(long))
	}
	if srv.GTIDBinlogPos == nil || identityCount(srv.GTIDBinlogPos) != 40 || srv.CurrentGtid != srv.GTIDBinlogPos {
		t.Errorf("GTIDBinlogPos/CurrentGtid: %v", srv.GTIDBinlogPos)
	}
	if fmt.Sprint(*srv.GTIDBinlogPos) != fmt.Sprint(*gtid.NewMySQLList(srv.Variables.Get("GTID_EXECUTED"), gtidTestCrc)) {
		t.Error("the GTID fields are not the parse of Variables[GTID_EXECUTED]")
	}
	if srv.HashUUID != uuidHash(gtidUUIDA) {
		t.Errorf("HashUUID: %d", srv.HashUUID)
	}
	if got := srv.SensitiveVariables.Get("GTID_EXECUTED"); got != strings.ToLower(long) {
		t.Errorf("SensitiveVariables[GTID_EXECUTED]: %d chars, want %d", len(got), len(long))
	}
	if srv.Variables.Get("SERVER_ID") != "9" {
		t.Error("an unrelated variable changed")
	}
}

// A short set, and a set that is legitimately empty, are acquired sets: published as they always were, and an empty one replaces a
// previous snapshot (a server that was reset holds no GTID any more).
func TestRefreshShortAndEmptySetsAreAcquired(t *testing.T) {
	for _, c := range []struct {
		name  string
		value string
		n     int
	}{{"short", gtidHistory(3), 3}, {"no GTID executed", "", 0}} {
		t.Run(c.name, func(t *testing.T) {
			srv, mock := gtidTestServer(t)
			srv.setMySQLGTIDSnapshot(gtidHistory(40), gtidUUIDB) // a previous snapshot
			v := c.value
			gtidRead{set: &v, uuid: gtidUUIDA}.expect(mock)
			if err := srv.Refresh(); err != nil {
				t.Fatal(err)
			}
			if srv.GTIDExecuted != c.value || srv.Variables.Get("GTID_EXECUTED") != c.value {
				t.Errorf("value: %q / %q", srv.GTIDExecuted, srv.Variables.Get("GTID_EXECUTED"))
			}
			if srv.GTIDBinlogPos == nil || len(*srv.GTIDBinlogPos) != c.n || srv.CurrentGtid != srv.GTIDBinlogPos || srv.HashUUID != uuidHash(gtidUUIDA) {
				t.Errorf("snapshot: %v hash %d", srv.GTIDBinlogPos, srv.HashUUID)
			}
		})
	}
}

// A read that did not acquire the set publishes no part of a snapshot as read. The set a failed read had already delivered (a stream or
// a Scan that fails after the GTID_EXECUTED row) is not published either, in server.Variables or in the fields: the previous snapshot
// stays everywhere, or nothing before a first one; it is not claimed to be fresh. The rest of Refresh is not newly aborted by the
// absence of the row alone.
func TestRefreshWithoutAnAcquiredSetKeepsThePreviousSnapshot(t *testing.T) {
	previous := gtidHistory(40)
	delivered := gtidHistory(30) // what the failed read delivered: it is not a snapshot
	for _, c := range []struct {
		name string
		read gtidRead
	}{
		{"the query fails", gtidRead{fail: "query", uuid: gtidUUIDB}},
		{"the stream fails before the GTID row", gtidRead{set: &delivered, fail: "stream-before", uuid: gtidUUIDB}},
		{"the stream fails after the GTID row", gtidRead{set: &delivered, fail: "stream-after", uuid: gtidUUIDB}},
		{"a Scan fails after the GTID row", gtidRead{set: &delivered, fail: "scan-after", uuid: gtidUUIDB}},
		{"the GTID row is missing", gtidRead{uuid: gtidUUIDB}},
	} {
		for _, withPrevious := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, previous snapshot %v", c.name, withPrevious), func(t *testing.T) {
				srv, mock := gtidTestServer(t)
				var prevPos *gtid.List
				if withPrevious {
					srv.setMySQLGTIDSnapshot(previous, gtidUUIDA)
					srv.Variables.Set("GTID_EXECUTED", "NOT-THE-SNAPSHOT") // the retained value comes from the acquired snapshot, not from the map
					prevPos = srv.GTIDBinlogPos
				}
				c.read.expect(mock)
				_ = srv.Refresh()
				v, inVariables := srv.Variables.CheckAndGet("GTID_EXECUTED")
				if withPrevious {
					if srv.GTIDExecuted != previous || srv.GTIDBinlogPos != prevPos || srv.CurrentGtid != prevPos || identityCount(prevPos) != 40 || srv.HashUUID != uuidHash(gtidUUIDA) {
						t.Errorf("the previous snapshot was replaced: %d chars, hash %d", len(srv.GTIDExecuted), srv.HashUUID)
					}
					if !inVariables || v != previous {
						t.Errorf("Variables[GTID_EXECUTED] is not the previous snapshot: present=%v, %d chars", inVariables, len(v))
					}
				} else {
					// a failed first acquisition manufactures nothing: no empty set, no list, no hash
					if srv.GTIDExecuted != "" || srv.GTIDBinlogPos != nil || srv.CurrentGtid != nil || srv.HashUUID != 0 {
						t.Errorf("a snapshot was published without a read that acquired it: %q %v %d", srv.GTIDExecuted, srv.GTIDBinlogPos, srv.HashUUID)
					}
					if inVariables {
						t.Errorf("Variables[GTID_EXECUTED] holds a value no read acquired: %d chars", len(v))
					}
				}
				if v == delivered || srv.GTIDExecuted == delivered {
					t.Error("the set a failed read delivered was published")
				}
			})
		}
	}
}

// The snapshot is published with the upper-cased read that acquired it: when the case-kept read that follows fails, Variables and the
// derived values agree on the new set (and on the new UUID hash), where they used to disagree.
func TestRefreshLowerReadFailureLeavesTheSnapshotConsistent(t *testing.T) {
	previous, acquired := gtidHistory(40), gtidHistory(45)
	srv, mock := gtidTestServer(t)
	srv.setMySQLGTIDSnapshot(previous, gtidUUIDA)
	gtidRead{set: &acquired, uuid: gtidUUIDB, lower: "fail"}.expect(mock)
	_ = srv.Refresh()
	if got := srv.Variables.Get("GTID_EXECUTED"); got != acquired {
		t.Errorf("Variables[GTID_EXECUTED]: %d chars, want the set the upper-cased read acquired (%d)", len(got), len(acquired))
	}
	if srv.GTIDExecuted != acquired || srv.GTIDBinlogPos == nil || identityCount(srv.GTIDBinlogPos) != 45 || srv.CurrentGtid != srv.GTIDBinlogPos || srv.HashUUID != uuidHash(gtidUUIDB) {
		t.Errorf("the derived values do not follow the acquired set: %d chars, hash %d", len(srv.GTIDExecuted), srv.HashUUID)
	}
}

// A later successful refresh replaces the snapshot a failed one retained, and nothing of the failed read's delivered set survives.
func TestRefreshLaterSuccessReplacesTheRetainedSnapshot(t *testing.T) {
	first, delivered, third := gtidHistory(40), gtidHistory(30), gtidHistory(44)
	srv, mock := gtidTestServer(t)
	gtidRead{set: &first, uuid: gtidUUIDA}.expect(mock)
	_ = srv.Refresh()
	firstPos := srv.GTIDBinlogPos
	if srv.GTIDExecuted != first {
		t.Fatalf("first refresh: %d chars", len(srv.GTIDExecuted))
	}
	gtidRead{set: &delivered, fail: "stream-after", uuid: gtidUUIDB}.expect(mock)
	_ = srv.Refresh()
	if srv.GTIDExecuted != first || srv.GTIDBinlogPos != firstPos || srv.Variables.Get("GTID_EXECUTED") != first || srv.HashUUID != uuidHash(gtidUUIDA) {
		t.Fatalf("the failed refresh did not keep the snapshot: %d chars", len(srv.GTIDExecuted))
	}
	gtidRead{set: &third, uuid: gtidUUIDB}.expect(mock)
	_ = srv.Refresh()
	if srv.GTIDExecuted != third || srv.Variables.Get("GTID_EXECUTED") != third || identityCount(srv.GTIDBinlogPos) != 44 || srv.CurrentGtid != srv.GTIDBinlogPos || srv.HashUUID != uuidHash(gtidUUIDB) {
		t.Errorf("the successful refresh did not replace the retained snapshot: %d chars, %d identities, hash %d", len(srv.GTIDExecuted), identityCount(srv.GTIDBinlogPos), srv.HashUUID)
	}
}

// The engines outside the checked path keep their behavior through Refresh: MySQL before 5.7 publishes as it always did (an absent row is an
// empty set), and a MariaDB server takes its GTID positions from its own variables and holds no MySQL snapshot.
func TestRefreshEnginesOutsideTheCheckedPathUnchanged(t *testing.T) {
	t.Run("MySQL 5.6", func(t *testing.T) {
		srv, mock := gtidTestServer(t)
		srv.DBVersion = electionVersion("MySQL", 5, 6)
		srv.setMySQLGTIDSnapshot(gtidHistory(40), gtidUUIDA)
		mock.ExpectQuery(`SELECT version\(\)`).WillReturnRows(sqlmock.NewRows([]string{"version()"}).AddRow("5.6.51"))
		mock.ExpectQuery(`SELECT @@version_comment`).WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow("MySQL Community Server (GPL)"))
		for i := 0; i < 2; i++ { // the legacy statement, both reads: no GTID_EXECUTED row on this fixture
			mock.ExpectQuery(`AS value FROM information_schema.global_variables`).WillReturnRows(sqlmock.NewRows([]string{"variable_name", "value"}).AddRow("SERVER_UUID", gtidUUIDB))
		}
		if err := srv.Refresh(); err != nil {
			t.Fatal(err)
		}
		if srv.GTIDBinlogPos == nil || len(*srv.GTIDBinlogPos) != 0 || srv.GTIDExecuted != "" || srv.HashUUID != uuidHash(gtidUUIDB) {
			t.Errorf("MySQL 5.6 is not made as it always was: %v %q hash %d", srv.GTIDBinlogPos, srv.GTIDExecuted, srv.HashUUID)
		}
	})
	t.Run("MariaDB", func(t *testing.T) {
		srv, mock := gtidTestServer(t)
		srv.DBVersion = electionVersion("MariaDB", 11, 8)
		mock.ExpectQuery(`SELECT version\(\)`).WillReturnRows(sqlmock.NewRows([]string{"version()"}).AddRow("11.8.9-MariaDB"))
		mock.ExpectQuery(`SELECT @@version_comment`).WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow("mariadb.org binary distribution"))
		for i := 0; i < 2; i++ {
			mock.ExpectQuery(`AS value FROM information_schema.global_variables`).WillReturnRows(sqlmock.NewRows([]string{"variable_name", "value"}).
				AddRow("GTID_BINLOG_POS", "0-1-5").AddRow("GTID_CURRENT_POS", "0-1-5").AddRow("GTID_SLAVE_POS", "").AddRow("GTID_DOMAIN_ID", "0"))
		}
		if err := srv.Refresh(); err != nil {
			t.Fatal(err)
		}
		if srv.GTIDBinlogPos == nil || srv.GTIDBinlogPos.Sprint() != "0-1-5" || srv.GTIDExecuted != "" || srv.HashUUID != 0 {
			t.Errorf("MariaDB: %v %q hash %d", srv.GTIDBinlogPos, srv.GTIDExecuted, srv.HashUUID)
		}
	})
}

// Outside the MySQL/Percona 5.7+ path the GTID fields and the UUID hash keep their publication point, after the case-kept read: when the
// upper-cased read succeeds and the case-kept one fails, Refresh returns before them, as it always did. server.Variables holds the
// upper-cased read, the fields and HashUUID the previous values; the early snapshot publication and the retention of the 5.7+ path do not apply.
func TestRefreshLowerReadFailureOutsideTheCheckedPathIsUnchanged(t *testing.T) {
	previous, read := gtidHistory(40), gtidHistory(3)
	srv, mock := gtidTestServer(t)
	srv.DBVersion = electionVersion("MySQL", 5, 6)
	srv.setMySQLGTIDSnapshot(previous, gtidUUIDA)
	prevPos := srv.GTIDBinlogPos
	mock.ExpectQuery(`SELECT version\(\)`).WillReturnRows(sqlmock.NewRows([]string{"version()"}).AddRow("5.6.51"))
	mock.ExpectQuery(`SELECT @@version_comment`).WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow("MySQL Community Server (GPL)"))
	mock.ExpectQuery(`UPPER\(Variable_Value\) AS value FROM information_schema.global_variables`).WillReturnRows(
		sqlmock.NewRows([]string{"variable_name", "value"}).AddRow("SERVER_UUID", gtidUUIDB).AddRow("GTID_EXECUTED", read))
	mock.ExpectQuery(`, Variable_Value AS value FROM information_schema.global_variables`).WillReturnError(errors.New("connection lost"))
	_ = srv.Refresh()
	if got := srv.Variables.Get("GTID_EXECUTED"); got != read {
		t.Errorf("Variables[GTID_EXECUTED]: %d chars, want the upper-cased read (%d)", len(got), len(read))
	}
	if srv.GTIDExecuted != previous || srv.GTIDBinlogPos != prevPos || srv.CurrentGtid != prevPos || srv.HashUUID != uuidHash(gtidUUIDA) {
		t.Errorf("the GTID fields or the UUID hash were published before the case-kept read: %d chars, hash %d", len(srv.GTIDExecuted), srv.HashUUID)
	}
}
