package cluster

import (
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/signal18/replication-manager/cluster/nbc"
	"github.com/signal18/replication-manager/utils/s18log"
	"github.com/signal18/replication-manager/utils/state"
	logsql "github.com/sirupsen/logrus"
)

// unexpectedSQL stands for "a statement nobody expected" in the expectations of sqlmock.
const unexpectedSQL = "<<unexpected statement>>"

var errUnexpectedSQL = errors.New("unexpected statement")

// sqlRecorder records every statement a connection receives that no expectation was written for.
//
// Why: with sqlmock alone, an unexpected statement returns an error to the caller, and the product
// logs it and goes on in many places: ExpectationsWereMet proves that the expected reads were
// consumed, not that nothing else was attempted. The recorder is a query matcher plus catch-all
// expectations (unordered mode, 24 of each kind, queries and execs) behind the real ones: a statement
// no real expectation takes is matched by a catch-all and recorded, whatever the caller does with the
// error.
//
// Its limits: statements sent through Prepare or a transaction (Begin) are not recorded, and beyond 24
// stray statements of one kind the caller gets the plain sqlmock error and nothing is recorded. It is a
// unit-level mock: it shows what the code under test sends to a node that answers the fresh-node reads,
// not what a real server does with it.
//
// sqlmock v1.4.1 calls the matcher twice for a statement a catch-all takes (once scanning the
// expectations, once confirming the one it chose), so every second call is recorded; the self-test
// pins the exact list, and a library that counts differently fails it instead of miscounting.
type sqlRecorder struct {
	mu    sync.Mutex
	extra []string
	calls int
}

// Match is the sqlmock query matcher: regexp for the real expectations, recording for the catch-all.
func (r *sqlRecorder) Match(expected, actual string) error {
	if expected == unexpectedSQL {
		r.mu.Lock()
		if r.calls++; r.calls%2 == 1 {
			r.extra = append(r.extra, actual)
		}
		r.mu.Unlock()
		return nil
	}
	return sqlmock.QueryMatcherRegexp.Match(expected, actual)
}

// arm adds the catch-all expectations: call it after the real ones are written.
func (r *sqlRecorder) arm(mock sqlmock.Sqlmock) {
	mock.MatchExpectationsInOrder(false)
	for i := 0; i < 24; i++ {
		mock.ExpectQuery(unexpectedSQL).WillReturnError(errUnexpectedSQL)
		mock.ExpectExec(unexpectedSQL).WillReturnError(errUnexpectedSQL)
	}
}

func (r *sqlRecorder) statements() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.extra...)
}

// realExpectationsMet says whether every expectation written for the test was consumed: ExpectationsWereMet
// names the first unmet one, and the catch-alls come last, so an error that names a catch-all means the
// real ones were all met.
func realExpectationsMet(mock sqlmock.Sqlmock) error {
	err := mock.ExpectationsWereMet()
	if err != nil && strings.Contains(err.Error(), unexpectedSQL) {
		return nil
	}
	if err == nil {
		return errors.New("no expectation left: the catch-alls were consumed")
	}
	return err
}

// oldMasterRejoinFixture is a cluster whose elected master is db1 and whose remembered former primary
// is the node freshTestServer builds (db2): the no-crash branch of rejoinMaster (#2579). The former
// primary's connection answers the fresh-node reads, and every other statement is recorded.
func oldMasterRejoinFixture(t *testing.T, install, up int64, schemas []string) (*Cluster, *ServerMonitor, sqlmock.Sqlmock, *sqlRecorder) {
	t.Helper()
	rec := new(sqlRecorder)
	former, mock := freshTestServer(t, install, up, "Y", schemas, nil, rec)
	rec.arm(mock)
	c := former.ClusterGroup
	c.WorkingDir = t.TempDir()
	c.rejoinCond = nbc.New()
	// the loggers a statement that fails writes to
	c.SQLErrorLog = s18log.NewHttpLog(20)
	c.SqlErrorLog = logsql.New()
	c.StateMachine = new(state.StateMachine)
	c.StateMachine.Init()
	elected := &ServerMonitor{URL: "db1:3306", Host: "db1", Port: "3306", ClusterGroup: c}
	c.Servers = []*ServerMonitor{elected, former}
	c.master = elected
	c.oldMaster = former
	c.Conf.Autorejoin = true
	return c, former, mock, rec
}

func historyResult(c *Cluster, url string) (string, bool) {
	c.rejoinMarkerMu.Lock()
	defer c.rejoinMarkerMu.Unlock()
	for _, cr := range c.FailoverHistory {
		if cr != nil && cr.URL == url && cr.RejoinResult != "" {
			return cr.RejoinResult, true
		}
	}
	return "", false
}

// The recorder itself: a statement nobody expected is recorded, a query and an exec alike, and the real
// expectations are still reported met or unmet. Without this the tests below could pass by recording nothing.
func TestSQLRecorderSeesUnexpectedStatements(t *testing.T) {
	_, former, mock, rec := oldMasterRejoinFixture(t, 259201, 259200, []string{"replication_manager_schema", "app"})
	if err := realExpectationsMet(mock); err == nil {
		t.Fatal("the fresh-node reads were not consumed yet")
	}
	former.CheckFreshNode() // consumes the real reads
	if err := realExpectationsMet(mock); err != nil {
		t.Fatalf("the real expectations were consumed: %v", err)
	}
	if got := rec.statements(); len(got) != 0 {
		t.Fatalf("the fresh-node reads are expected: %v", got)
	}
	if _, err := former.Conn.Exec("RESET MASTER"); !errors.Is(err, errUnexpectedSQL) {
		t.Fatalf("an unexpected exec gets the catch-all error: %v", err)
	}
	var v string
	if err := former.Conn.QueryRow("SHOW SLAVE STATUS").Scan(&v); !errors.Is(err, errUnexpectedSQL) {
		t.Fatalf("an unexpected query gets the catch-all error: %v", err)
	}
	got := rec.statements()
	if len(got) != 2 || got[0] != "RESET MASTER" || got[1] != "SHOW SLAVE STATUS" {
		t.Fatalf("both are recorded, in order: %v", got)
	}
}

// A remembered former primary holding data, no crash record: the automatic restore is refused with the
// same fail-closed check as ReseedMasterSST, for either value of autoseed and whichever method
// RejoinMasterSST can dispatch is armed (the gate is before the choice of one). Nothing but the
// fresh-node reads reaches the node (recorded), no job is armed, the result is restore-refused, and it
// is one-shot (#2579, F1).
func TestRejoinOldMasterWithDataIsRefused(t *testing.T) {
	data := []string{"replication_manager_schema", "app"}
	for _, autoseed := range []bool{false, true} {
		for _, method := range []string{"mysqldump", "logical-backup", "physical-backup", "zfs-flashback", "load-script", "none"} {
			name := "autoseed-" + map[bool]string{false: "off", true: "on"}[autoseed] + "/method-" + method
			t.Run(name, func(t *testing.T) {
				c, former, mock, rec := oldMasterRejoinFixture(t, 259201, 259200, data)
				c.Conf.Autoseed = autoseed
				c.Conf.AutorejoinMysqldump = method == "mysqldump"
				c.Conf.AutorejoinLogicalBackup = method == "logical-backup"
				c.Conf.AutorejoinPhysicalBackup = method == "physical-backup"
				c.Conf.AutorejoinZFSFlashback = method == "zfs-flashback"
				if method == "load-script" {
					c.Conf.BackupLoadScript = "/nonexistent/restore-script"
				}
				if err := former.rejoinMaster(); err != nil {
					t.Fatalf("a refusal is a recorded outcome, not an error: %v", err)
				}
				if got, ok := historyResult(c, former.URL); !ok || got != RejoinResultRestoreRefused {
					t.Fatalf("result %q (recorded %v), want %q", got, ok, RejoinResultRestoreRefused)
				}
				if err := realExpectationsMet(mock); err != nil {
					t.Fatalf("the fresh-node reads were not all taken: %v", err)
				}
				if got := rec.statements(); len(got) != 0 {
					t.Fatalf("statements beyond the fresh-node reads reached the node: %v", got)
				}
				if former.HasAnyReseedingState() || former.reseedFromRejoin.Load() {
					t.Fatal("a refused restore arms no job and defers nothing")
				}
				if !c.rejoinAlreadyAttempted(former.URL) {
					t.Fatal("the refusal ends the cycle: it is one-shot, not retried at every tick")
				}
			})
		}
	}
}

// The same remembered former primary, proven fresh, is not refused: the existing selection of the SST
// method applies. With no method armed that is no-rejoin-method, as before, and nothing but the
// fresh-node reads reaches the node.
func TestRejoinOldMasterFreshKeepsMethodSelection(t *testing.T) {
	c, former, mock, rec := oldMasterRejoinFixture(t, 70, 60, []string{"replication_manager_schema"})
	if err := former.rejoinMaster(); err != nil {
		t.Fatal(err)
	}
	if got, ok := historyResult(c, former.URL); !ok || got != RejoinResultNoMethod {
		t.Fatalf("a fresh node with no method armed keeps %q, got %q (recorded %v)", RejoinResultNoMethod, got, ok)
	}
	if err := realExpectationsMet(mock); err != nil {
		t.Fatal(err)
	}
	if got := rec.statements(); len(got) != 0 {
		t.Fatalf("statements beyond the fresh-node reads: %v", got)
	}
}

// The documented difference of the guard-first order: a node holding data, with no SST method armed,
// used to be recorded no-rejoin-method (the method lookup failed before anything was read) and is now
// recorded restore-refused. Neither touches the node.
func TestRejoinOldMasterWithDataNoMethodIsRefusedNotNoMethod(t *testing.T) {
	c, former, _, _ := oldMasterRejoinFixture(t, 259201, 259200, []string{"replication_manager_schema", "app"})
	if err := former.rejoinMaster(); err != nil {
		t.Fatal(err)
	}
	if got, _ := historyResult(c, former.URL); got != RejoinResultRestoreRefused {
		t.Fatalf("got %q, want %q (not %q)", got, RejoinResultRestoreRefused, RejoinResultNoMethod)
	}
}

// The shared executor stays unguarded: RejoinMasterSST called on a node holding data (the
// incremental-failure fallback, an operator's explicit restore) does not read the node's freshness,
// and with no method armed sends nothing.
func TestRejoinMasterSSTDoesNotCheckFreshness(t *testing.T) {
	_, former, mock, rec := oldMasterRejoinFixture(t, 259201, 259200, []string{"replication_manager_schema", "app"})
	if err := former.RejoinMasterSST(); err == nil {
		t.Fatal("no SST method armed: the executor reports it")
	}
	if err := realExpectationsMet(mock); err == nil {
		t.Fatal("RejoinMasterSST must not read the fresh-node facts: the fixture's reads stayed unconsumed")
	}
	if got := rec.statements(); len(got) != 0 {
		t.Fatalf("nothing is sent with no method armed: %v", got)
	}
}

// The extracted gate: nil for a proven fresh node, errRestoreRefused (and nothing else) for
// any other, and a read that fails refuses.
func TestRefuseRestoreIfNotFresh(t *testing.T) {
	fresh, _ := freshTestServer(t, 70, 60, "Y", []string{"replication_manager_schema"}, nil)
	if err := fresh.refuseRestoreIfNotFresh(); err != nil {
		t.Fatalf("a proven fresh node is not refused: %v", err)
	}
	data, _ := freshTestServer(t, 259201, 259200, "Y", []string{"replication_manager_schema", "app"}, nil)
	if err := data.refuseRestoreIfNotFresh(); !errors.Is(err, errRestoreRefused) {
		t.Fatalf("a node with data is refused: %v", err)
	}
	unreadable, _ := freshTestServer(t, 0, 0, "Y", nil, errors.New("boom"))
	if err := unreadable.refuseRestoreIfNotFresh(); !errors.Is(err, errRestoreRefused) {
		t.Fatalf("fresh is proven, never assumed: an unreadable node is refused: %v", err)
	}
}
