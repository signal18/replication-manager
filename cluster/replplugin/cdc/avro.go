// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/signal18/replication-manager/cluster/replplugin/wire"
)

// avroCodec: the Avro binary encoding of a record derived from the index's columns (no Avro
// library: a flat record of nullable primitives is the spec's simplest part, written here and tested
// by round trip and against the spec's CRC-64-AVRO).
//
// The schema, in its parsing canonical form (what the fingerprint is computed on and what is
// published or registered): a record named after the table, one field per column, each a union of
// null and its type: "long" for an integer column, "double" for FLOAT/DOUBLE, "string" for every
// other column (a DECIMAL keeps its exact digits; a BIGINT UNSIGNED, past a long, its digits too).
// The event payload is a record <table>_event {op, id, table, gtid: string; ts: long; row: union of
// null and the row's record}.
//
// Framing: without a registry, Avro's single-object encoding (C3 01, the schema's CRC-64-AVRO
// fingerprint little endian, the body); with a registry (Kafka's target_schema_registry),
// Confluent's wire format (0, the schema id big endian, the body).
type avroCodec struct {
	codecBase
	schema string
	fp     uint64
}

func newAvroCodec(b codecBase) *avroCodec {
	c := &avroCodec{codecBase: b}
	c.schema = c.canonical()
	c.fp = avroFingerprint([]byte(c.schema))
	return c
}

func (*avroCodec) Format() string        { return wire.TargetFormatAvro }
func (c *avroCodec) SchemaText() string  { return c.schema }
func (c *avroCodec) Fingerprint() uint64 { return c.fp }

func avroType(k codecKind) string {
	switch k {
	case kindInt:
		return "long"
	case kindFloat:
		return "double"
	}
	return "string"
}

// canonical is the schema in Avro's parsing canonical form: attributes name, type, fields in that
// order, no whitespace, no namespace (the names are full names).
func (c *avroCodec) canonical() string {
	var b strings.Builder
	name := codecField(c.table)
	b.WriteString(`{"name":"` + name + `","type":"record","fields":[`)
	for i, col := range c.cols {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`{"name":"` + col.Field + `","type":["null","` + avroType(col.Kind) + `"]}`)
	}
	b.WriteString(`]}`)
	if !c.event() {
		return b.String()
	}
	return `{"name":"` + name + `_event","type":"record","fields":[{"name":"op","type":"string"},{"name":"id","type":"string"},{"name":"table","type":"string"},{"name":"gtid","type":"string"},{"name":"ts","type":"long"},{"name":"row","type":["null",` + b.String() + `]}]}`
}

func avroLong(b []byte, n int64) []byte {
	return binary.AppendVarint(b, n) // zig-zag varint, Avro's long
}

func avroString(b []byte, s []byte) []byte {
	b = avroLong(b, int64(len(s)))
	return append(b, s...)
}

// appendRow writes the row's record: each field its union branch (0 null, 1 the value).
func (c *avroCodec) appendRow(b []byte, vals [][]byte) ([]byte, error) {
	for i, col := range c.cols {
		var v []byte
		if i < len(vals) {
			v = vals[i]
		}
		if v == nil {
			b = avroLong(b, 0)
			continue
		}
		b = avroLong(b, 1)
		switch col.Kind {
		case kindInt:
			n, err := strconv.ParseInt(string(v), 10, 64)
			if err != nil {
				return nil, fmt.Errorf("column %s: %q is not a long", col.Name, v)
			}
			b = avroLong(b, n)
		case kindFloat:
			f, err := strconv.ParseFloat(string(v), 64)
			if err != nil {
				return nil, fmt.Errorf("column %s: %q is not a double", col.Name, v)
			}
			b = binary.LittleEndian.AppendUint64(b, math.Float64bits(f))
		default:
			b = avroString(b, v)
		}
	}
	return b, nil
}

func (c *avroCodec) Encode(e RowEvent) ([]byte, error) {
	if !c.event() && e.Op == EventDelete {
		return nil, nil
	}
	var b []byte
	if c.framed {
		b = confluentHeader(c.regID)
	} else {
		b = []byte{0xC3, 0x01}
		b = binary.LittleEndian.AppendUint64(b, c.fp)
	}
	if !c.event() {
		return c.appendRow(b, e.Values)
	}
	for _, s := range []string{e.Op, strconv.FormatUint(e.ID, 10), e.Table, e.GTID} {
		b = avroString(b, []byte(s))
	}
	b = avroLong(b, e.TS)
	if e.Op == EventDelete {
		return avroLong(b, 0), nil
	}
	b = avroLong(b, 1)
	return c.appendRow(b, e.Values)
}

var errAvroShort = errors.New("avro: value cut short")

type avroReader struct{ b []byte }

func (r *avroReader) long() (int64, error) {
	n, k := binary.Varint(r.b)
	if k <= 0 {
		return 0, errAvroShort
	}
	r.b = r.b[k:]
	return n, nil
}

func (r *avroReader) bytes() ([]byte, error) {
	n, err := r.long()
	if err != nil {
		return nil, err
	}
	if n < 0 || int64(len(r.b)) < n {
		return nil, errAvroShort
	}
	s := r.b[:n]
	r.b = r.b[n:]
	return s, nil
}

func (c *avroCodec) Decode(b []byte) (kvDoc, error) {
	var body []byte
	if c.framed {
		var err error
		if body, err = unframeConfluent(b, c.regID); err != nil {
			return nil, err
		}
	} else {
		if len(b) < 10 || b[0] != 0xC3 || b[1] != 0x01 {
			return nil, fmt.Errorf("not an Avro single-object encoding")
		}
		if fp := binary.LittleEndian.Uint64(b[2:10]); fp != c.fp {
			return nil, fmt.Errorf("avro: schema fingerprint %016x, this index's is %016x", fp, c.fp)
		}
		body = b[10:]
	}
	r := &avroReader{b: body}
	if c.event() {
		for i := 0; i < 4; i++ {
			if _, err := r.bytes(); err != nil {
				return nil, err
			}
		}
		if _, err := r.long(); err != nil {
			return nil, err
		}
		branch, err := r.long()
		if err != nil {
			return nil, err
		}
		if branch == 0 {
			return nil, nil
		}
	}
	out := kvDoc{}
	for _, col := range c.cols {
		branch, err := r.long()
		if err != nil {
			return nil, err
		}
		key := strings.ToLower(col.Name)
		if branch == 0 {
			out[key] = nil
			continue
		}
		var s string
		switch col.Kind {
		case kindInt:
			n, err := r.long()
			if err != nil {
				return nil, err
			}
			s = strconv.FormatInt(n, 10)
		case kindFloat:
			if len(r.b) < 8 {
				return nil, errAvroShort
			}
			s = strconv.FormatFloat(math.Float64frombits(binary.LittleEndian.Uint64(r.b)), 'g', -1, 64)
			r.b = r.b[8:]
		default:
			v, err := r.bytes()
			if err != nil {
				return nil, err
			}
			s = string(v)
		}
		out[key] = &s
	}
	return out, nil
}

// avroEmpty is the CRC-64-AVRO of nothing (the Avro specification's EMPTY).
const avroEmpty uint64 = 0xc15d213aa4d7a795

var avroFPTable = func() (t [256]uint64) {
	for i := range t {
		fp := uint64(i)
		for j := 0; j < 8; j++ {
			fp = (fp >> 1) ^ (avroEmpty & -(fp & 1))
		}
		t[i] = fp
	}
	return
}()

// avroFingerprint is the CRC-64-AVRO (Rabin) fingerprint of a schema's canonical form.
func avroFingerprint(b []byte) uint64 {
	fp := avroEmpty
	for _, x := range b {
		fp = (fp >> 8) ^ avroFPTable[byte(fp)^x]
	}
	return fp
}
