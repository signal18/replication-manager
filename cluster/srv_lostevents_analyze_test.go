// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/go-mysql-org/go-mysql/replication"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/gtid"
)

// analyzeArchive runs the real analyzeLostEvents, with its own parser, on an archive file.
func analyzeArchive(t *testing.T, archive string) *Crash {
	t.Helper()
	c := &Cluster{Name: "t", Conf: &config.Config{}}
	server := &ServerMonitor{URL: "db1:3306", Host: "db1", Port: "3306", ClusterGroup: c}
	crash := &Crash{URL: server.URL}
	server.analyzeLostEvents(crash, archive)
	return crash
}

// verdict is what the analysis records about an archive. Everything but Transactions is the verdict the
// recovery path reads (DeltaAnalyzed, the three content counters, DeltaFlashable, Diverged): it is the
// same before and after the tagged GTID event is counted, and the same for a tagged and an untagged archive.
type verdict struct {
	Transactions int
	RowEvents    int
	DDL          int
	StatementDML int
	Flashable    bool
	Diverged     bool
	GTIDs        []gtid.Gtid // MariaDB only: the GTIDs the flashback drop checks the binary log against
}

// checkVerdict fails fast when the archive was not analyzed (a fixture or parser error, not an accounting
// one), then compares field by field, so a failing run names exactly what differs.
func checkVerdict(t *testing.T, crash *Crash, want verdict) {
	t.Helper()
	if !crash.DeltaAnalyzed {
		t.Fatalf("the archive was not analyzed (DeltaAnalyzed=false): a fixture or parser error, not an accounting result")
	}
	if crash.DeltaTransactions != want.Transactions {
		t.Errorf("DeltaTransactions = %d, want %d", crash.DeltaTransactions, want.Transactions)
	}
	if crash.DeltaRowEvents != want.RowEvents {
		t.Errorf("DeltaRowEvents = %d, want %d", crash.DeltaRowEvents, want.RowEvents)
	}
	if crash.DeltaDDL != want.DDL {
		t.Errorf("DeltaDDL = %d, want %d", crash.DeltaDDL, want.DDL)
	}
	if crash.DeltaStatementDML != want.StatementDML {
		t.Errorf("DeltaStatementDML = %d, want %d", crash.DeltaStatementDML, want.StatementDML)
	}
	if crash.DeltaFlashable != want.Flashable {
		t.Errorf("DeltaFlashable = %t, want %t", crash.DeltaFlashable, want.Flashable)
	}
	if crash.Diverged() != want.Diverged {
		t.Errorf("Diverged() = %t, want %t", crash.Diverged(), want.Diverged)
	}
	if !reflect.DeepEqual(crash.DeltaGTIDs, want.GTIDs) {
		t.Errorf("DeltaGTIDs = %v, want %v", crash.DeltaGTIDs, want.GTIDs)
	}
	// one line per archive, the same on both sides of a change: diffing two runs shows what moved
	t.Logf("SUMMARY analyzed=%t transactions=%d rowEvents=%d ddl=%d statementDML=%d flashable=%t diverged=%t gtids=%d",
		crash.DeltaAnalyzed, crash.DeltaTransactions, crash.DeltaRowEvents, crash.DeltaDDL, crash.DeltaStatementDML,
		crash.DeltaFlashable, crash.Diverged(), len(crash.DeltaGTIDs))
}

func mysqlFixture() *binlogFixture { return newBinlogFixture(fixtureServerVersion, 11) }

// A tail of N lost transactions is reported as N transactions, tagged or not. Each case is an archive
// the analysis reads through its own parser; the verdict (row events, DDL, statement DML, flashable,
// Diverged) is the one the same tail has untagged.
func TestAnalyzeLostEventsTransactionAccounting(t *testing.T) {
	fiveRows := verdict{Transactions: 5, RowEvents: 5, Flashable: true, Diverged: true}
	cases := []struct {
		name  string
		build func(b *binlogFixture)
		want  verdict
	}{
		{"five untagged MySQL transactions (type 33)", func(b *binlogFixture) {
			for gno := uint64(23); gno <= 27; gno++ {
				b.untagged(gno, opInsert)
			}
		}, fiveRows},
		{"five tagged MySQL transactions (type 42)", func(b *binlogFixture) {
			for gno := uint64(11); gno <= 15; gno++ {
				b.tagged("tag_alpha", gno, opInsert)
			}
		}, fiveRows},
		{"tagged and untagged interleaved, each counted once", func(b *binlogFixture) {
			b.tagged("tag_alpha", 11, opInsert)
			b.untagged(23, opInsert)
			b.tagged("tag_alpha", 12, opInsert)
			b.untagged(24, opInsert)
			b.tagged("tag_beta", 1, opInsert)
		}, fiveRows},
		{"untagged, several row events per transaction", func(b *binlogFixture) {
			b.untagged(23, opInsert, opInsert, opDelete)
			b.untagged(24, opInsert, opDelete)
		}, verdict{Transactions: 2, RowEvents: 5, Flashable: true, Diverged: true}},
		{"tagged, several row events per transaction", func(b *binlogFixture) {
			b.tagged("tag_alpha", 11, opInsert, opInsert, opDelete)
			b.tagged("tag_alpha", 12, opInsert, opDelete)
		}, verdict{Transactions: 2, RowEvents: 5, Flashable: true, Diverged: true}},
		{"mixed, several row events per transaction", func(b *binlogFixture) {
			b.tagged("tag_alpha", 11, opInsert, opInsert, opDelete)
			b.untagged(23, opInsert, opDelete)
		}, verdict{Transactions: 2, RowEvents: 5, Flashable: true, Diverged: true}},
		{"untagged DDL transaction", func(b *binlogFixture) {
			b.ddl(fixtureGTIDLogEvent, classicGTIDBody(fixtureUUID, 23), "CREATE TABLE t2 (a INT)")
		}, verdict{Transactions: 1, DDL: 1, Diverged: true}},
		{"tagged DDL transaction", func(b *binlogFixture) {
			b.ddl(fixtureGTIDTaggedLogEvent, taggedGTID(fixtureUUID, "tag_alpha", 11).body(), "CREATE TABLE t2 (a INT)")
		}, verdict{Transactions: 1, DDL: 1, Diverged: true}},
		{"untagged statement-format DML transaction", func(b *binlogFixture) {
			b.emit(fixtureGTIDLogEvent, classicGTIDBody(fixtureUUID, 23))
			b.emit(replication.QUERY_EVENT, queryBody(fixtureSchema, "BEGIN"))
			b.emit(replication.QUERY_EVENT, queryBody(fixtureSchema, "INSERT INTO t1 VALUES (1)"))
			b.emit(replication.XID_EVENT, []byte{1, 0, 0, 0, 0, 0, 0, 0})
		}, verdict{Transactions: 1, StatementDML: 1, Diverged: true}},
		{"tagged statement-format DML transaction", func(b *binlogFixture) {
			b.emit(fixtureGTIDTaggedLogEvent, taggedGTID(fixtureUUID, "tag_alpha", 11).body())
			b.emit(replication.QUERY_EVENT, queryBody(fixtureSchema, "BEGIN"))
			b.emit(replication.QUERY_EVENT, queryBody(fixtureSchema, "INSERT INTO t1 VALUES (1)"))
			b.emit(replication.XID_EVENT, []byte{1, 0, 0, 0, 0, 0, 0, 0})
		}, verdict{Transactions: 1, StatementDML: 1, Diverged: true}},
		{"untagged transaction without a row event", func(b *binlogFixture) {
			b.untagged(23)
		}, verdict{Transactions: 1}},
		{"tagged transaction without a row event", func(b *binlogFixture) {
			b.tagged("tag_alpha", 11)
		}, verdict{Transactions: 1}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := mysqlFixture()
			tc.build(b)
			checkVerdict(t, analyzeArchive(t, b.file(t)), tc.want)
		})
	}
}

// MariaDB: the transactions and the GTIDs the analysis reads are what they were. The flashback drop
// takes DeltaGTIDs as the saved transactions only when their number is the transaction count
// (srv_rejoin_flashback_drop.go): the two must stay equal for a MariaDB tail.
func TestAnalyzeLostEventsMariaDB(t *testing.T) {
	b := newBinlogFixture("10.11.9-MariaDB-log", 11)
	b.mariadbTransaction(0, 21, opInsert)
	b.mariadbTransaction(0, 22, opInsert, opInsert, opDelete)
	b.mariadbTransaction(0, 23, opInsert)
	b.mariadbTransaction(1, 7, opInsert)
	b.mariadbTransaction(1, 8, opDelete)
	crash := analyzeArchive(t, b.file(t))
	checkVerdict(t, crash, verdict{Transactions: 5, RowEvents: 7, Flashable: true, Diverged: true, GTIDs: []gtid.Gtid{
		{DomainID: 0, ServerID: 11, SeqNo: 21}, {DomainID: 0, ServerID: 11, SeqNo: 22}, {DomainID: 0, ServerID: 11, SeqNo: 23},
		{DomainID: 1, ServerID: 11, SeqNo: 7}, {DomainID: 1, ServerID: 11, SeqNo: 8},
	}})
	if len(crash.DeltaGTIDs) != crash.DeltaTransactions {
		t.Errorf("the flashback drop compares len(DeltaGTIDs)=%d with DeltaTransactions=%d: they must be equal for MariaDB", len(crash.DeltaGTIDs), crash.DeltaTransactions)
	}
}

// MySQL never fills DeltaGTIDs, tagged or not (they are the MariaDB GTIDs): a tagged tail does not start to.
func TestAnalyzeLostEventsMySQLLeavesDeltaGTIDsEmpty(t *testing.T) {
	b := mysqlFixture()
	b.untagged(23, opInsert)
	b.tagged("tag_alpha", 11, opInsert)
	crash := analyzeArchive(t, b.file(t))
	if !crash.DeltaAnalyzed {
		t.Fatal("the archive was not analyzed")
	}
	if len(crash.DeltaGTIDs) != 0 {
		t.Fatalf("DeltaGTIDs = %v, want none for MySQL", crash.DeltaGTIDs)
	}
}

// An archive with no transaction in it is not a divergence, whatever bookkeeping it holds.
func TestAnalyzeLostEventsBookkeepingOnly(t *testing.T) {
	empty := verdict{}
	t.Run("format description only", func(t *testing.T) {
		checkVerdict(t, analyzeArchive(t, mysqlFixture().file(t)), empty)
	})
	t.Run("format description and a rotate", func(t *testing.T) {
		b := mysqlFixture()
		b.emit(replication.ROTATE_EVENT, append([]byte{4, 0, 0, 0, 0, 0, 0, 0}, "mysql-bin.000002"...))
		checkVerdict(t, analyzeArchive(t, b.file(t)), empty)
	})
}

// What this correction does not count stays uncounted. The tagged GTID event is the one added; an
// anonymous GTID (type 34) and an unnamed event of another type (here a compressed transaction, type
// 40, whose payload the parser of go-mysql v1.7.0 does not open) are as they were. A deliberate change of
// either must change these expectations with it.
func TestAnalyzeLostEventsUnchangedEventHandling(t *testing.T) {
	t.Run("anonymous GTID transactions are not counted", func(t *testing.T) {
		b := mysqlFixture()
		b.mysqlTransaction(fixtureAnonymousGTIDLogEvent, anonymousGTIDBody(), opInsert)
		b.mysqlTransaction(fixtureAnonymousGTIDLogEvent, anonymousGTIDBody(), opInsert)
		checkVerdict(t, analyzeArchive(t, b.file(t)), verdict{Transactions: 0, RowEvents: 2, Flashable: true, Diverged: true})
	})
	t.Run("a compressed transaction: the GTID counts, its payload is not opened", func(t *testing.T) {
		b := mysqlFixture()
		b.emit(fixtureGTIDLogEvent, classicGTIDBody(fixtureUUID, 23))
		b.emit(fixtureTransactionPayload, []byte("opaque payload, not decoded by go-mysql v1.7.0"))
		checkVerdict(t, analyzeArchive(t, b.file(t)), verdict{Transactions: 1})
	})
	t.Run("an unnamed event type other than 42 is not a transaction", func(t *testing.T) {
		b := mysqlFixture()
		b.emit(replication.EventType(41), []byte("heartbeat v2")) // HEARTBEAT_LOG_EVENT_V2
		b.emit(replication.EventType(43), []byte("unassigned"))   // past ENUM_END_EVENT of 8.4
		checkVerdict(t, analyzeArchive(t, b.file(t)), verdict{})
	})
}

// An archive the parser cannot read is a failed analysis, tagged or not: it is logged, DeltaAnalyzed
// stays false and so does DeltaFlashable. The correction does not touch this path.
func TestAnalyzeLostEventsUnreadableArchive(t *testing.T) {
	build := func(tagged bool) *binlogFixture {
		b := mysqlFixture()
		for gno := uint64(1); gno <= 3; gno++ {
			if tagged {
				b.tagged("tag_alpha", gno, opInsert)
			} else {
				b.untagged(gno, opInsert)
			}
		}
		return b
	}
	for _, tagged := range []bool{false, true} {
		name := "untagged"
		if tagged {
			name = "tagged"
		}
		t.Run("truncated inside an event body, "+name, func(t *testing.T) {
			data := build(tagged).bytes()
			path := filepath.Join(t.TempDir(), "mysql-bin.000001")
			// the last event (XID) loses its CRC32 and four bytes of its body: its header promises more than the file holds
			if err := os.WriteFile(path, data[:len(data)-8], 0o600); err != nil {
				t.Fatal(err)
			}
			crash := analyzeArchive(t, path)
			if crash.DeltaAnalyzed || crash.DeltaFlashable {
				t.Errorf("DeltaAnalyzed=%t DeltaFlashable=%t, want both false for a truncated archive", crash.DeltaAnalyzed, crash.DeltaFlashable)
			}
		})
	}
	t.Run("not a binary log", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "mysql-bin.000001")
		if err := os.WriteFile(path, []byte("-- a decoded listing, not a binary log\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		crash := analyzeArchive(t, path)
		if crash.DeltaAnalyzed || crash.DeltaFlashable {
			t.Errorf("DeltaAnalyzed=%t DeltaFlashable=%t, want both false for a file without the binary log magic", crash.DeltaAnalyzed, crash.DeltaFlashable)
		}
	})
}
