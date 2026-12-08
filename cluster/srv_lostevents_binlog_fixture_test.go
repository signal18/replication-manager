// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"math/bits"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-mysql-org/go-mysql/replication"
)

// A synthesized binary log, structured as a server writes the events the lost-events
// analysis reads: the magic, a format description announcing CRC32, then transaction frames
// (GTID event, BEGIN, TABLE_MAP + rows event per statement, XID), each event with its exact
// end_log_pos and its CRC32 trailer. Nothing here is copied from the archive of a real server: the UUID
// is made up, the one table has one INT column.
//
// What is approximated, because neither the parser nor the analysis reads it: the QUERY status
// variables (empty), the transaction_length of the GTID events (a plausible constant), and the
// post-header length of the event types the parser never indexes (entries 40-42).

// Event types as the MySQL 8.4 server numbers them (mysql-server tag mysql-8.4.0,
// libs/mysql/binlog/event/binlog_event.h, Log_event_type). They are spelled out here, apart from the
// constant the production code uses, so that a wrong number there cannot make the test agree with it.
const (
	fixtureGTIDLogEvent          = replication.EventType(33)
	fixtureAnonymousGTIDLogEvent = replication.EventType(34)
	fixtureTransactionPayload    = replication.EventType(40)
	fixtureGTIDTaggedLogEvent    = replication.EventType(42)
)

const (
	fixtureServerVersion = "8.4.13"
	fixtureCommitMicros  = 1796700000000000 // 2026-12-08, microseconds since the epoch
	fixtureTxLength      = 285
	fixtureSchema        = "test"
	fixtureTable         = "t1"
)

// fixtureUUID is a made-up server UUID.
var fixtureUUID = [16]byte{0x5e, 0x7d, 0xd0, 0xc1, 0x25, 0x00, 0x4a, 0x00, 0x9b, 0x00, 0x00, 0x00, 0x00, 0x00, 0x25, 0x00}

// fixturePostHeaderLengths is the post-header length of every event type 1..42 of a MySQL 8.4
// format description event (LOG_EVENT_TYPES = ENUM_END_EVENT - 1 = 42). With the 19-byte header, the
// 2+50+4+1 fixed part, the checksum algorithm byte and the CRC32 it makes the format description event
// 19 + 57 + 42 + 1 + 4 = 123 bytes long.
var fixturePostHeaderLengths = []byte{
	56, 13, 0, 8, 0, 18, 0, 4, 4, 4, // 1-10   START_V3 QUERY STOP ROTATE INTVAR LOAD SLAVE CREATE_FILE APPEND_BLOCK EXEC_LOAD
	4, 18, 0, 0, 99, 0, 4, 26, 8, 0, // 11-20  DELETE_FILE NEW_LOAD RAND USER_VAR FORMAT_DESCRIPTION XID BEGIN_LOAD_QUERY EXECUTE_LOAD_QUERY TABLE_MAP PRE_GA_WRITE
	0, 0, 8, 8, 8, 2, 0, 0, 0, 10, // 21-30  PRE_GA_UPDATE PRE_GA_DELETE ROWS_V1 x3 INCIDENT HEARTBEAT IGNORABLE ROWS_QUERY WRITE_ROWS_V2
	10, 10, 42, 42, 0, 18, 52, 0, 10, 0, // 31-40  UPDATE_V2 DELETE_V2 GTID ANONYMOUS_GTID PREVIOUS_GTIDS TRANSACTION_CONTEXT VIEW_CHANGE XA_PREPARE PARTIAL_UPDATE TRANSACTION_PAYLOAD
	0, 0, // 41-42  HEARTBEAT_V2 GTID_TAGGED
}

type binlogFixture struct {
	buf      bytes.Buffer
	serverID uint32
	tableID  uint64
}

// newBinlogFixture starts a binary log file: the magic and the format description event.
// serverVersion decides the checksum rule the parser applies (MySQL >= 5.6.1, MariaDB >= 5.3.0).
func newBinlogFixture(serverVersion string, serverID uint32) *binlogFixture {
	b := &binlogFixture{serverID: serverID, tableID: 108}
	b.buf.Write([]byte{0xfe, 'b', 'i', 'n'})
	body := binary.LittleEndian.AppendUint16(nil, 4) // binlog version
	version := make([]byte, 50)
	copy(version, serverVersion)
	body = append(body, version...)
	body = binary.LittleEndian.AppendUint32(body, 1796700000) // creation time
	body = append(body, byte(replication.EventHeaderSize))
	body = append(body, fixturePostHeaderLengths...)
	body = append(body, 1) // checksum algorithm: CRC32
	b.emit(replication.FORMAT_DESCRIPTION_EVENT, body)
	return b
}

// emit appends one event: header (with its end_log_pos), body and CRC32 trailer.
func (b *binlogFixture) emit(typ replication.EventType, body []byte) {
	size := uint32(replication.EventHeaderSize + len(body) + replication.BinlogChecksumLength)
	ev := make([]byte, 0, size)
	ev = binary.LittleEndian.AppendUint32(ev, 1796700000) // timestamp
	ev = append(ev, byte(typ))
	ev = binary.LittleEndian.AppendUint32(ev, b.serverID)
	ev = binary.LittleEndian.AppendUint32(ev, size)
	ev = binary.LittleEndian.AppendUint32(ev, uint32(b.buf.Len())+size) // end_log_pos
	ev = binary.LittleEndian.AppendUint16(ev, 0)
	ev = append(ev, body...)
	ev = binary.LittleEndian.AppendUint32(ev, crc32.ChecksumIEEE(ev))
	b.buf.Write(ev)
}

func (b *binlogFixture) bytes() []byte { return bytes.Clone(b.buf.Bytes()) }

// file writes the binary log to a new temporary directory and returns its path.
func (b *binlogFixture) file(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "mysql-bin.000001")
	if err := os.WriteFile(path, b.buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// rowOp is one row statement of a transaction.
type rowOp int

const (
	opInsert rowOp = iota
	opDelete
)

// statement emits TABLE_MAP and the rows event that closes the statement (STMT_END_F): the parser
// forgets the table map there, so every statement brings its own, as a server writes it. v2 is the
// MySQL row event (types 30-32), otherwise the MariaDB one (types 23-25).
func (b *binlogFixture) statement(op rowOp, v2 bool) {
	b.tableID++
	b.emit(replication.TABLE_MAP_EVENT, tableMapBody(b.tableID, fixtureSchema, fixtureTable))
	typ := replication.WRITE_ROWS_EVENTv1
	switch {
	case op == opInsert && v2:
		typ = replication.WRITE_ROWS_EVENTv2
	case op == opDelete && v2:
		typ = replication.DELETE_ROWS_EVENTv2
	case op == opDelete:
		typ = replication.DELETE_ROWS_EVENTv1
	}
	b.emit(typ, rowsBody(b.tableID, v2, 42))
}

// mysqlTransaction emits a MySQL transaction frame: the GTID-class event, BEGIN, the statements, XID.
func (b *binlogFixture) mysqlTransaction(gtidType replication.EventType, gtidBody []byte, ops ...rowOp) {
	b.emit(gtidType, gtidBody)
	b.emit(replication.QUERY_EVENT, queryBody(fixtureSchema, "BEGIN"))
	for _, op := range ops {
		b.statement(op, true)
	}
	b.emit(replication.XID_EVENT, binary.LittleEndian.AppendUint64(nil, 4242))
}

// untagged is a transaction under a classic GTID (type 33): uuid:gno.
func (b *binlogFixture) untagged(gno uint64, ops ...rowOp) {
	b.mysqlTransaction(fixtureGTIDLogEvent, classicGTIDBody(fixtureUUID, gno), ops...)
}

// tagged is a transaction under a tagged GTID (type 42): uuid:tag:gno.
func (b *binlogFixture) tagged(tag string, gno uint64, ops ...rowOp) {
	b.mysqlTransaction(fixtureGTIDTaggedLogEvent, taggedGTID(fixtureUUID, tag, gno).body(), ops...)
}

// ddl is a transaction made of one statement-logged QUERY and no BEGIN/XID, as a DDL (or a
// statement-format DML, with a BEGIN before it) is logged.
func (b *binlogFixture) ddl(gtidType replication.EventType, gtidBody []byte, query string) {
	b.emit(gtidType, gtidBody)
	b.emit(replication.QUERY_EVENT, queryBody(fixtureSchema, query))
}

// mariadbTransaction emits a MariaDB transaction frame (GTID event, BEGIN, MariaDB v1 row events, XID).
func (b *binlogFixture) mariadbTransaction(domain uint32, seq uint64, ops ...rowOp) {
	b.emit(replication.MARIADB_GTID_EVENT, mariadbGTIDBody(domain, seq))
	b.emit(replication.QUERY_EVENT, queryBody(fixtureSchema, "BEGIN"))
	for _, op := range ops {
		b.statement(op, false)
	}
	b.emit(replication.XID_EVENT, binary.LittleEndian.AppendUint64(nil, 4242))
}

func queryBody(schema, query string) []byte {
	b := binary.LittleEndian.AppendUint32(nil, 1) // thread id
	b = binary.LittleEndian.AppendUint32(b, 0)    // execution time
	b = append(b, byte(len(schema)))
	b = binary.LittleEndian.AppendUint16(b, 0) // error code
	b = binary.LittleEndian.AppendUint16(b, 0) // status variables length
	b = append(b, schema...)
	b = append(b, 0)
	return append(b, query...)
}

func uint48(v uint64) []byte {
	b := binary.LittleEndian.AppendUint64(nil, v)
	return b[:6]
}

// tableMapBody is the TABLE_MAP of test.t1 (a, INT NULL), with the signedness the MINIMAL
// binlog_row_metadata adds.
func tableMapBody(tableID uint64, schema, table string) []byte {
	b := uint48(tableID)
	b = binary.LittleEndian.AppendUint16(b, 1) // flags
	b = append(b, byte(len(schema)))
	b = append(b, schema...)
	b = append(b, 0, byte(len(table)))
	b = append(b, table...)
	b = append(b, 0)
	b = append(b, 1, 3)       // one column, MYSQL_TYPE_LONG
	b = append(b, 0)          // no column metadata
	b = append(b, 0x01)       // null bitmap: column nullable
	return append(b, 1, 1, 0) // optional metadata: SIGNEDNESS, one byte, signed
}

// rowsBody is a rows event of one row with one INT value, closing its statement (STMT_END_F).
func rowsBody(tableID uint64, v2 bool, value uint32) []byte {
	b := uint48(tableID)
	b = binary.LittleEndian.AppendUint16(b, 1) // STMT_END_F
	if v2 {
		b = binary.LittleEndian.AppendUint16(b, 2) // extra data length, itself included: none
	}
	b = append(b, 1) // columns
	b = append(b, 1) // columns present
	b = append(b, 0) // row null bitmap
	return binary.LittleEndian.AppendUint32(b, value)
}

// classicGTIDBody is the body of a GTID_LOG_EVENT (type 33) in the MySQL 8.0/8.4 layout: flags, SID, GNO,
// logical clock, immediate commit timestamp, transaction length, immediate server version.
func classicGTIDBody(sid [16]byte, gno uint64) []byte {
	b := []byte{1}
	b = append(b, sid[:]...)
	b = binary.LittleEndian.AppendUint64(b, gno)
	b = append(b, 2)                             // logical timestamp type code
	b = binary.LittleEndian.AppendUint64(b, 0)   // last_committed
	b = binary.LittleEndian.AppendUint64(b, gno) // sequence_number
	b = append(b, binary.LittleEndian.AppendUint64(nil, fixtureCommitMicros)[:7]...)
	b = append(b, 0xfc, byte(fixtureTxLength&0xff), byte(fixtureTxLength>>8))
	return binary.LittleEndian.AppendUint32(b, 80413)
}

// anonymousGTIDBody is the body of an ANONYMOUS_GTID_LOG_EVENT (type 34): the layout of type 33 without an identity.
func anonymousGTIDBody() []byte { return classicGTIDBody([16]byte{}, 0) }

// mariadbGTIDBody is the body of a MariaDB GTID event (GTID_EVENT, type 162): sequence number, domain id, flags, padding.
func mariadbGTIDBody(domain uint32, seq uint64) []byte {
	b := binary.LittleEndian.AppendUint64(nil, seq)
	b = binary.LittleEndian.AppendUint32(b, domain)
	b = append(b, 0x0c) // FL_TRANSACTIONAL | FL_ALLOW_PARALLEL
	return append(b, 0, 0, 0, 0, 0, 0)
}

// taggedGTIDFields are the fields of a GTID_TAGGED_LOG_EVENT (type 42) body, written with the
// mysql::serialization format (https://dev.mysql.com/doc/dev/mysql-server/latest/PageLibsMysqlSerialization.html).
// The optional fields original_commit_timestamp, original_server_version and commit_group_ticket are
// left out, as the server does for a transaction that was committed on the server that logs it.
type taggedGTIDFields struct {
	uuid          [16]byte
	gno           int64
	tag           string
	lastCommitted int64
	sequence      int64
	commitMicros  uint64
	txLength      uint64
	serverVersion uint64
}

func taggedGTID(uuid [16]byte, tag string, gno uint64) taggedGTIDFields {
	return taggedGTIDFields{uuid: uuid, gno: int64(gno), tag: tag, lastCommitted: 0, sequence: int64(gno),
		commitMicros: fixtureCommitMicros, txLength: fixtureTxLength, serverVersion: 80413}
}

func (g taggedGTIDFields) body() []byte {
	fields := []struct {
		id  byte
		val []byte
	}{
		{0, serFixed([]byte{1})},
		{1, serFixed(g.uuid[:])},
		{2, serVarint(uint64(g.gno), true)},
		{3, serString(g.tag)},
		{4, serVarint(uint64(g.lastCommitted), true)},
		{5, serVarint(uint64(g.sequence), true)},
		{6, serVarint(g.commitMicros, false)},
		// 7: original_commit_timestamp, absent
		{8, serVarint(g.txLength, false)},
		{9, serVarint(g.serverVersion, false)},
		// 10: original_server_version, absent; 11: commit_group_ticket, absent
	}
	b := []byte{1 << 1, 0, 0} // version 1, size (set below), last non-ignorable field
	for _, f := range fields {
		b = append(b, f.id<<1)
		b = append(b, f.val...)
	}
	b[1] = byte(len(b)) << 1 // the size of the whole message
	return b
}

// serFixed encodes the bytes of a fixed-length integer: a byte below 0x80 becomes b<<1, 0x80-0xbf and 0xc0-0xff take two bytes.
func serFixed(raw []byte) []byte {
	var out []byte
	for _, c := range raw {
		switch {
		case c < 0x80:
			out = append(out, c<<1)
		case c < 0xc0:
			out = append(out, (c-0x80)<<2|1, 0x02)
		default:
			out = append(out, (c-0xc0)<<2|1, 0x03)
		}
	}
	return out
}

// serVarint encodes a variable-length integer on 1 to 8 bytes: the value shifted past the length marker (n-1 one
// bits then a zero) and, for the signed form, a sign bit.
func serVarint(v uint64, signed bool) []byte {
	for n := 1; n <= 8; n++ {
		shift := n
		if signed {
			shift++
		}
		if shift+bits.Len64(v) > 8*n {
			continue
		}
		raw := binary.LittleEndian.AppendUint64(nil, v<<uint(shift)|(1<<uint(n-1)-1))
		return raw[:n]
	}
	panic("fixture value too large for the serialization encoder")
}

func serString(s string) []byte { return append([]byte{byte(len(s)) << 1}, s...) }

// The tagged GTID event body is written in the mysql::serialization format. The vector below is the tagged GTID body
// that go-mysql v1.16.0 uses as the input of its own decoder test (serialization/serialization_test.go,
// TestUmarshal_event1, MIT licence: tag "foobaz", server version 90200, the fields of its GtidTaggedLogEvent), and the
// encoder above must reproduce it byte for byte. This is what makes the type 42 events of the fixtures tagged GTID
// events a tagged-GTID decoder reads, and not just a header followed by arbitrary bytes.
func TestBinlogFixtureTaggedGTIDBodyMatchesAnUpstreamTestVector(t *testing.T) {
	captured := []byte{
		0x2, 0x76, 0x0, 0x0, 0x2, 0x2, 0x25, 0x2, 0xdc, 0xf0, 0x9, 0x2, 0x30, 0xf9, 0x3, 0x22, 0xbd, 0x3,
		0xad, 0x2, 0x21, 0x2, 0x44, 0x44, 0x5a, 0x68, 0x51, 0x3, 0x22, 0x4, 0x4, 0x6, 0xc, 0x66, 0x6f, 0x6f, 0x62,
		0x61, 0x7a, 0x8, 0x0, 0xa, 0x4, 0xc, 0x7f, 0x15, 0x83, 0x22, 0x2d, 0x5c, 0x2e, 0x6, 0x10, 0x49, 0x3, 0x12,
		0xc3, 0x2, 0xb,
	}
	got := taggedGTIDFields{
		uuid:          [16]byte{0x89, 0x6e, 0x78, 0x82, 0x18, 0xfe, 0x11, 0xef, 0xab, 0x88, 0x22, 0x22, 0x2d, 0x34, 0xd4, 0x11},
		gno:           1,
		tag:           "foobaz",
		lastCommitted: 0,
		sequence:      1,
		commitMicros:  1739823289369365,
		txLength:      210,
		serverVersion: 90200,
	}.body()
	if !bytes.Equal(got, captured) {
		t.Fatalf("the tagged GTID body encoder does not reproduce the captured body\n got % x\nwant % x", got, captured)
	}
}

// The fixture file is a binary log the parser takes whole with the checksum check on, event after event: the
// exact end_log_pos continuity and CRC32 trailers are what make it a valid archive and not a header followed by noise.
func TestBinlogFixtureIsAValidBinaryLog(t *testing.T) {
	b := newBinlogFixture(fixtureServerVersion, 11)
	b.untagged(1, opInsert)
	b.tagged("tag_alpha", 2, opInsert, opDelete)
	data := b.bytes()

	parser := replication.NewBinlogParser()
	parser.SetVerifyChecksum(true)
	end := uint32(4)
	counts := map[replication.EventType]int{}
	err := parser.ParseFile(b.file(t), 4, func(e *replication.BinlogEvent) error {
		end += e.Header.EventSize
		if e.Header.LogPos != end {
			t.Errorf("%s: end_log_pos %d, the event ends at %d", e.Header.EventType, e.Header.LogPos, end)
		}
		counts[e.Header.EventType]++
		return nil
	})
	if err != nil {
		t.Fatalf("the parser rejects the fixture: %v", err)
	}
	if int(end) != len(data) {
		t.Fatalf("the events end at %d, the file is %d bytes", end, len(data))
	}
	want := map[replication.EventType]int{
		replication.FORMAT_DESCRIPTION_EVENT: 1, fixtureGTIDLogEvent: 1, fixtureGTIDTaggedLogEvent: 1, replication.QUERY_EVENT: 2,
		replication.TABLE_MAP_EVENT: 3, replication.WRITE_ROWS_EVENTv2: 2, replication.DELETE_ROWS_EVENTv2: 1, replication.XID_EVENT: 2,
	}
	for typ, n := range want {
		if counts[typ] != n {
			t.Errorf("%s: %d events, want %d", typ, counts[typ], n)
		}
	}
	if end := binary.LittleEndian.Uint32(data[4+13 : 4+17]); int(end) != 4+123 {
		t.Errorf("the format description event ends at %d, want 127 (4 + 123)", end)
	}
}
