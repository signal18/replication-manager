// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/signal18/replication-manager/cluster/replplugin/wire"
	"github.com/vmihailenco/msgpack/v5"
)

// The CDC core's one encoder (CDC_CORE.md "Payload and format"): every destination that stores a
// serialized value (a key-value store: Valkey, Memcached; an event stream: Kafka; a document store:
// Elasticsearch, its fields the JSON codec's) writes the rows it gets from the core through a
// RowCodec, chosen by the index's target_format (json, msgpack, avro; wire.DestinationFormats says
// which a destination takes) and target_payload (row, event). No destination has a payload or a format of its own:
// a new format is a new codec here, every such destination gets it.
//
// The payload: "row" (the default) is the row itself, its columns and values, no envelope; "event"
// wraps it as {op, id, table, gtid, ts, row}, op "upsert" or "delete" (the core applies an index
// by key: a row written is an upsert, the delete of its key a delete; it does not tell an insert
// from an update), id the document id as a decimal string (a 64-bit unsigned number, beyond what a
// JSON reader's double holds), row null on a delete.

// RowEvent is one value to encode: a row written (Op upsert, Values) or a key deleted (Op delete).
type RowEvent struct {
	Op    string // EventUpsert, EventDelete
	ID    uint64
	Table string
	GTID  string
	TS    int64 // the source time of the checkpoint, Unix seconds; 0 unknown
	// Values: the row's values in the codec's column order, as the checkpoint holds them (text),
	// nil for NULL; nil on a delete
	Values [][]byte
}

// The ops of an event payload.
const (
	EventUpsert = "upsert"
	EventDelete = "delete"
)

// RowCodec encodes the rows of one index (its columns known) in one format and payload.
type RowCodec interface {
	Format() string
	Payload() string
	// SchemaText: the schema a consumer decodes the values with when they do not describe
	// themselves (the Avro schema, its parsing canonical form); "" for json and msgpack
	SchemaText() string
	// Fingerprint: the schema's 64-bit id without a registry (Avro: the CRC-64-AVRO of the
	// canonical form, as its single-object encoding carries it); 0 none
	Fingerprint() uint64
	// SetRegistryID: the schema's id in a Confluent schema registry; the values are then framed in
	// Confluent's wire format (magic 0, the id big endian, the body)
	SetRegistryID(id int32)
	Encode(e RowEvent) ([]byte, error)
	// Decode returns the row of a value this codec encoded (its values as text, a number as it was
	// written, nil for NULL), keyed by lowercased column name; nil for a delete event
	Decode(b []byte) (kvDoc, error)
}

// codecKind is how a column's value is typed in a typed format.
type codecKind int

const (
	kindText    codecKind = iota
	kindInt               // a signed integer (int64)
	kindUint              // BIGINT UNSIGNED: past int64, written as text in a typed format
	kindFloat             // FLOAT, DOUBLE
	kindDecimal           // DECIMAL: a JSON number, text in the typed formats (exact digits)
)

// CodecColumn is one column of an index as the codec writes it.
type CodecColumn struct {
	Name string // the column's name (json and msgpack keys)
	Kind codecKind
	// Field: the name in a typed schema (Avro): Name with every character other than
	// letters, digits and _ replaced by _, a leading digit prefixed with _, made unique
	Field string
}

// ColumnKind is the codec kind of a MariaDB column type.
func ColumnKind(mariadb string) codecKind {
	t := strings.ToLower(strings.TrimSpace(mariadb))
	unsigned := strings.Contains(t, "unsigned")
	if i := strings.IndexAny(t, "( "); i >= 0 {
		t = t[:i]
	}
	switch t {
	case "tinyint", "smallint", "mediumint", "int", "integer", "year":
		return kindInt
	case "bigint":
		if unsigned {
			return kindUint
		}
		return kindInt
	case "float", "double", "real":
		return kindFloat
	case "decimal", "numeric":
		return kindDecimal
	}
	return kindText
}

var codecFieldName = regexp.MustCompile(`[^A-Za-z0-9_]`)

// codecField is a column or table name as an Avro identifier.
func codecField(n string) string {
	f := codecFieldName.ReplaceAllString(n, "_")
	if f == "" || (f[0] >= '0' && f[0] <= '9') {
		f = "_" + f
	}
	return f
}

// NewCodecColumns names and types the columns of an index (types: MariaDB types, same length as names).
func NewCodecColumns(names, types []string) []CodecColumn {
	out := make([]CodecColumn, len(names))
	used := map[string]bool{}
	for i, n := range names {
		f := codecField(n)
		for k := 2; used[strings.ToLower(f)]; k++ {
			f = codecField(n) + "_" + strconv.Itoa(k)
		}
		used[strings.ToLower(f)] = true
		t := ""
		if i < len(types) {
			t = types[i]
		}
		out[i] = CodecColumn{Name: n, Kind: ColumnKind(t), Field: f}
	}
	return out
}

// NewRowCodec is the codec of format and payload (resolved by wire.ResolveTargetFormat and
// ResolveTargetPayload) for an index table and its columns. TargetFormatColumns is the row as a
// document's fields: a document store (Elasticsearch) writes it as the JSON codec does.
func NewRowCodec(format, payload, table string, cols []CodecColumn) (RowCodec, error) {
	p := payload
	if p == "" {
		p = wire.TargetPayloadRow
	}
	if p != wire.TargetPayloadRow && p != wire.TargetPayloadEvent {
		return nil, fmt.Errorf("target-payload %q: row or event", payload)
	}
	base := codecBase{payload: p, table: table, cols: cols}
	switch strings.ToLower(format) {
	case "", wire.TargetFormatJSON, wire.TargetFormatColumns:
		return &jsonCodec{base}, nil
	case wire.TargetFormatMsgpack:
		return &msgpackCodec{base}, nil
	case wire.TargetFormatAvro:
		return newAvroCodec(base), nil
	}
	return nil, fmt.Errorf("target-format %q: no encoder (json, msgpack, avro)", format)
}

type codecBase struct {
	payload string
	table   string
	cols    []CodecColumn
	regID   int32
	framed  bool
}

func (c *codecBase) Payload() string        { return c.payload }
func (c *codecBase) SetRegistryID(id int32) { c.regID, c.framed = id, true }
func (c *codecBase) event() bool            { return c.payload == wire.TargetPayloadEvent }

// textDoc is a row as text values keyed by lowercased column name.
func (c *codecBase) textDoc(vals [][]byte) kvDoc {
	d := kvDoc{}
	for i, col := range c.cols {
		if i < len(vals) && vals[i] != nil {
			s := string(vals[i])
			d[strings.ToLower(col.Name)] = &s
		} else {
			d[strings.ToLower(col.Name)] = nil
		}
	}
	return d
}

// numericJSON: v written as a JSON number (a numeric column whose text is a JSON number).
func numericJSON(k codecKind, v []byte) bool {
	return k != kindText && len(v) > 0 && json.Valid(v) && v[0] != '"' && v[0] != '{' && v[0] != '['
}

// --- json ---------------------------------------------------------------------------------------

type jsonCodec struct{ codecBase }

func (*jsonCodec) Format() string     { return wire.TargetFormatJSON }
func (*jsonCodec) SchemaText() string { return "" }
func (*jsonCodec) Fingerprint() uint64 {
	return 0
}

// appendRow is the row as a JSON object, its columns in order: numbers for the numeric columns,
// null for NULL, strings otherwise (the Valkey and Memcached value since 03/12, unchanged).
func (c *jsonCodec) appendRow(b []byte, vals [][]byte) []byte {
	b = append(b, '{')
	for i, col := range c.cols {
		if i > 0 {
			b = append(b, ',')
		}
		name, _ := json.Marshal(col.Name)
		b = append(b, name...)
		b = append(b, ':')
		var v []byte
		if i < len(vals) {
			v = vals[i]
		}
		switch {
		case v == nil:
			b = append(b, "null"...)
		case numericJSON(col.Kind, v):
			b = append(b, v...)
		default:
			q, _ := json.Marshal(string(v))
			b = append(b, q...)
		}
	}
	return append(b, '}')
}

func (c *jsonCodec) Encode(e RowEvent) ([]byte, error) {
	if !c.event() {
		if e.Op == EventDelete {
			return nil, nil
		}
		return c.appendRow(nil, e.Values), nil
	}
	b := []byte(`{"op":`)
	op, _ := json.Marshal(e.Op)
	b = append(b, op...)
	b = append(b, `,"id":"`...)
	b = strconv.AppendUint(b, e.ID, 10)
	b = append(b, `","table":`...)
	t, _ := json.Marshal(e.Table)
	b = append(b, t...)
	b = append(b, `,"gtid":`...)
	g, _ := json.Marshal(e.GTID)
	b = append(b, g...)
	b = append(b, `,"ts":`...)
	b = strconv.AppendInt(b, e.TS, 10)
	b = append(b, `,"row":`...)
	if e.Op == EventDelete {
		b = append(b, "null"...)
	} else {
		b = c.appendRow(b, e.Values)
	}
	return append(b, '}'), nil
}

func (c *jsonCodec) Decode(b []byte) (kvDoc, error) {
	if !c.event() {
		return decodeJSONDoc(b)
	}
	var ev struct {
		Row json.RawMessage `json:"row"`
	}
	if err := json.Unmarshal(b, &ev); err != nil {
		return nil, err
	}
	if len(ev.Row) == 0 || string(ev.Row) == "null" {
		return nil, nil
	}
	return decodeJSONDoc(ev.Row)
}

// decodeJSONDoc reads a JSON object's values as text (numbers as written), nil for null.
func decodeJSONDoc(b []byte) (kvDoc, error) {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	var raw map[string]interface{}
	if err := d.Decode(&raw); err != nil {
		return nil, err
	}
	out := kvDoc{}
	for k, v := range raw {
		out[strings.ToLower(k)] = genericText(v)
	}
	return out, nil
}

// genericText is a decoded value as text, nil for null.
func genericText(v interface{}) *string {
	var s string
	switch x := v.(type) {
	case nil:
		return nil
	case json.Number:
		s = x.String()
	case string:
		s = x
	case []byte:
		s = string(x)
	case int8, int16, int32, int64, int:
		s = fmt.Sprint(x)
	case uint8, uint16, uint32, uint64, uint:
		s = fmt.Sprint(x)
	case float32:
		s = strconv.FormatFloat(float64(x), 'g', -1, 32)
	case float64:
		s = strconv.FormatFloat(x, 'g', -1, 64)
	case bool:
		s = strconv.FormatBool(x)
	default:
		b, _ := json.Marshal(x)
		s = string(b)
	}
	return &s
}

// --- msgpack ------------------------------------------------------------------------------------

// msgpackCodec: a map of the columns in order; an integer column as a msgpack integer, a FLOAT or
// DOUBLE as a float 64, a DECIMAL and everything else as a string (exact digits), nil for NULL.
type msgpackCodec struct{ codecBase }

func (*msgpackCodec) Format() string      { return wire.TargetFormatMsgpack }
func (*msgpackCodec) SchemaText() string  { return "" }
func (*msgpackCodec) Fingerprint() uint64 { return 0 }

func (c *msgpackCodec) encodeRow(enc *msgpack.Encoder, vals [][]byte) error {
	if err := enc.EncodeMapLen(len(c.cols)); err != nil {
		return err
	}
	for i, col := range c.cols {
		if err := enc.EncodeString(col.Name); err != nil {
			return err
		}
		var v []byte
		if i < len(vals) {
			v = vals[i]
		}
		if err := msgpackValue(enc, col.Kind, v); err != nil {
			return err
		}
	}
	return nil
}

func msgpackValue(enc *msgpack.Encoder, k codecKind, v []byte) error {
	if v == nil {
		return enc.EncodeNil()
	}
	switch k {
	case kindInt:
		if n, err := strconv.ParseInt(string(v), 10, 64); err == nil {
			return enc.EncodeInt(n)
		}
	case kindUint:
		if n, err := strconv.ParseUint(string(v), 10, 64); err == nil {
			return enc.EncodeUint(n)
		}
	case kindFloat:
		if f, err := strconv.ParseFloat(string(v), 64); err == nil {
			return enc.EncodeFloat64(f)
		}
	}
	return enc.EncodeString(string(v))
}

func (c *msgpackCodec) Encode(e RowEvent) ([]byte, error) {
	if !c.event() && e.Op == EventDelete {
		return nil, nil
	}
	var buf bytes.Buffer
	enc := msgpack.NewEncoder(&buf)
	if !c.event() {
		err := c.encodeRow(enc, e.Values)
		return buf.Bytes(), err
	}
	if err := enc.EncodeMapLen(6); err != nil {
		return nil, err
	}
	for _, kv := range []struct{ k, v string }{{"op", e.Op}, {"id", strconv.FormatUint(e.ID, 10)}, {"table", e.Table}, {"gtid", e.GTID}} {
		enc.EncodeString(kv.k)
		enc.EncodeString(kv.v)
	}
	enc.EncodeString("ts")
	enc.EncodeInt(e.TS)
	enc.EncodeString("row")
	if e.Op == EventDelete {
		enc.EncodeNil()
	} else if err := c.encodeRow(enc, e.Values); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func (c *msgpackCodec) Decode(b []byte) (kvDoc, error) {
	var raw map[string]interface{}
	if err := msgpack.Unmarshal(b, &raw); err != nil {
		return nil, err
	}
	if c.event() {
		row, ok := raw["row"].(map[string]interface{})
		if !ok {
			return nil, nil
		}
		raw = row
	}
	out := kvDoc{}
	for k, v := range raw {
		out[strings.ToLower(k)] = genericText(v)
	}
	return out, nil
}

// --- framing ------------------------------------------------------------------------------------

// confluentHeader is Confluent's wire format header: magic byte 0, the schema id big endian.
func confluentHeader(id int32) []byte {
	b := []byte{0, 0, 0, 0, 0}
	binary.BigEndian.PutUint32(b[1:], uint32(id))
	return b
}

// unframeConfluent returns the body after a Confluent header of id.
func unframeConfluent(b []byte, id int32) ([]byte, error) {
	if len(b) < 5 || b[0] != 0 || int32(binary.BigEndian.Uint32(b[1:5])) != id {
		return nil, fmt.Errorf("not a value of schema id %d (Confluent wire format)", id)
	}
	return b[5:], nil
}
