// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/cluster/replplugin/wire"
	"github.com/vmihailenco/msgpack/v5"
)

func testCodecColumns() []CodecColumn {
	return NewCodecColumns(
		[]string{"id", "big", "price", "ratio", "name", "nul", "weird-name"},
		[]string{"int(11)", "bigint(20) unsigned", "decimal(10,2)", "double", "varchar(20)", "text", "int"})
}

func testRow() [][]byte {
	return [][]byte{[]byte("42"), []byte("18446744073709551615"), []byte("12.50"), []byte("0.25"), []byte("pen \"blue\"\t"), nil, []byte("-7")}
}

// every format and payload: a row written decodes to its values as text, a delete event to no row
func TestRowCodecRoundTrip(t *testing.T) {
	want := map[string]string{"id": "42", "big": "18446744073709551615", "price": "12.50", "ratio": "0.25", "name": "pen \"blue\"\t", "weird-name": "-7"}
	for _, f := range []string{wire.TargetFormatJSON, wire.TargetFormatMsgpack, wire.TargetFormatAvro} {
		for _, p := range []string{wire.TargetPayloadRow, wire.TargetPayloadEvent} {
			t.Run(f+"/"+p, func(t *testing.T) {
				rc, err := NewRowCodec(f, p, "sales", testCodecColumns())
				if err != nil {
					t.Fatal(err)
				}
				b, err := rc.Encode(RowEvent{Op: EventUpsert, ID: 99, Table: "sales", GTID: "0-1-5", TS: 1700000000, Values: testRow()})
				if err != nil {
					t.Fatal(err)
				}
				d, err := rc.Decode(b)
				if err != nil {
					t.Fatal(err)
				}
				for k, v := range want {
					if d[k] == nil || *d[k] != v {
						got := "<nil>"
						if d[k] != nil {
							got = *d[k]
						}
						t.Fatalf("%s: %q, want %q", k, got, v)
					}
				}
				if v, ok := d["nul"]; !ok || v != nil {
					t.Fatalf("nul: %v %v", v, ok)
				}
				del, err := rc.Encode(RowEvent{Op: EventDelete, ID: 99, Table: "sales"})
				if err != nil {
					t.Fatal(err)
				}
				if p == wire.TargetPayloadRow {
					if del != nil {
						t.Fatalf("a row payload has no delete value: %x", del)
					}
					return
				}
				if d, err := rc.Decode(del); err != nil || d != nil {
					t.Fatalf("delete event: %v %v", d, err)
				}
			})
		}
	}
}

// json stays the value written since 03/12, byte for byte; the event's id is text
func TestJSONCodecShape(t *testing.T) {
	rc, _ := NewRowCodec("", "", "t", NewCodecColumns([]string{"id", "v", "n"}, []string{"int", "text", "decimal(4,1)"}))
	b, _ := rc.Encode(RowEvent{Op: EventUpsert, Values: [][]byte{[]byte("1"), []byte("x"), nil}})
	if string(b) != `{"id":1,"v":"x","n":null}` {
		t.Fatalf("row %s", b)
	}
	ev, _ := NewRowCodec("json", "event", "t", NewCodecColumns([]string{"id"}, []string{"int"}))
	b, _ = ev.Encode(RowEvent{Op: EventUpsert, ID: 18446744073709551615, Table: "t", GTID: "0-1-2", TS: 5, Values: [][]byte{[]byte("1")}})
	if string(b) != `{"op":"upsert","id":"18446744073709551615","table":"t","gtid":"0-1-2","ts":5,"row":{"id":1}}` {
		t.Fatalf("event %s", b)
	}
	var m map[string]interface{}
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
}

// msgpack: integers as integers, a float as a float, a decimal as its digits
func TestMsgpackTypes(t *testing.T) {
	rc, _ := NewRowCodec("msgpack", "row", "t", testCodecColumns())
	b, _ := rc.Encode(RowEvent{Op: EventUpsert, Values: testRow()})
	var m map[string]interface{}
	if err := msgpack.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprintf("%T", m["id"]) != "int8" || fmt.Sprintf("%T", m["big"]) != "uint64" || m["price"] != "12.50" || m["ratio"] != 0.25 || m["nul"] != nil {
		t.Fatalf("decoded %#v", m)
	}
}

// avro: the schema in canonical form, the single-object header with its fingerprint, the field
// names made identifiers, the registry framing
func TestAvroSchemaAndFraming(t *testing.T) {
	rc, _ := NewRowCodec("avro", "row", "sales", testCodecColumns())
	want := `{"name":"sales","type":"record","fields":[{"name":"id","type":["null","long"]},{"name":"big","type":["null","string"]},{"name":"price","type":["null","string"]},{"name":"ratio","type":["null","double"]},{"name":"name","type":["null","string"]},{"name":"nul","type":["null","string"]},{"name":"weird_name","type":["null","long"]}]}`
	if rc.SchemaText() != want {
		t.Fatalf("schema %s", rc.SchemaText())
	}
	var parsed map[string]interface{}
	if err := json.Unmarshal([]byte(rc.SchemaText()), &parsed); err != nil {
		t.Fatal(err)
	}
	b, _ := rc.Encode(RowEvent{Op: EventUpsert, Values: testRow()})
	if b[0] != 0xC3 || b[1] != 0x01 || binary.LittleEndian.Uint64(b[2:10]) != rc.Fingerprint() {
		t.Fatalf("header % x", b[:10])
	}
	// id 42: union branch 1 (zig-zag 0x02), then 42 zig-zag 84 (0x54)
	if !bytes.Equal(b[10:12], []byte{0x02, 0x54}) {
		t.Fatalf("first field % x", b[10:12])
	}
	rc.SetRegistryID(7)
	b, _ = rc.Encode(RowEvent{Op: EventUpsert, Values: testRow()})
	if !bytes.Equal(b[:5], []byte{0, 0, 0, 0, 7}) {
		t.Fatalf("confluent header % x", b[:5])
	}
	if d, err := rc.Decode(b); err != nil || *d["id"] != "42" {
		t.Fatalf("decode %v %v", d, err)
	}
	ev, _ := NewRowCodec("avro", "event", "sales", testCodecColumns())
	if !strings.HasPrefix(ev.SchemaText(), `{"name":"sales_event","type":"record","fields":[{"name":"op","type":"string"}`) {
		t.Fatalf("event schema %s", ev.SchemaText())
	}
}

// CRC-64-AVRO: the specification's empty fingerprint, and a fingerprint that depends on the text
func TestAvroFingerprint(t *testing.T) {
	if avroFingerprint(nil) != avroEmpty {
		t.Fatal("empty")
	}
	if avroFingerprint([]byte(`"int"`)) == avroFingerprint([]byte(`"long"`)) {
		t.Fatal("same fingerprint")
	}
}

// the capability table: each destination kind with each format and payload
func TestTargetFormatTable(t *testing.T) {
	cases := []struct {
		engine, format, want string
		ok                   bool
	}{
		{"", "", "columns", true}, {"innodb", "columns", "columns", true}, {"duckdb", "json", "", false},
		{"postgresql", "avro", "", false}, {"valkey", "", "json", true}, {"redis", "msgpack", "msgpack", true},
		{"valkey", "avro", "avro", true}, {"valkey", "columns", "", false}, {"memcached", "", "json", true},
		{"memcached", "columns", "", false}, {"kafka", "", "json", true}, {"kafka", "AVRO", "avro", true},
		{"kafka", "columns", "", false}, {"kafka", "protobuf", "", false}, {"elasticsearch", "", "columns", true},
		{"elasticsearch", "json", "", false}, {"manticore", "", "columns", true}, {"manticore", "msgpack", "", false},
	}
	for _, c := range cases {
		got, err := wire.ResolveTargetFormat(wire.DestinationKindOf(c.engine), c.format)
		if (err == nil) != c.ok || got != c.want {
			t.Fatalf("%s %q: %q %v", c.engine, c.format, got, err)
		}
		if err != nil && !strings.Contains(err.Error(), wire.FormatsOf(wire.DestinationKindOf(c.engine)).Allowed[0]) {
			t.Fatalf("%s %q: the error does not list the allowed formats: %v", c.engine, c.format, err)
		}
	}
	for _, c := range []struct {
		engine, payload string
		ok              bool
	}{{"innodb", "", true}, {"innodb", "event", false}, {"kafka", "event", true}, {"valkey", "event", true},
		{"elasticsearch", "event", true}, {"manticore", "event", false}, {"kafka", "diff", false}} {
		if _, err := wire.ResolveTargetPayload(wire.DestinationKindOf(c.engine), c.payload); (err == nil) != c.ok {
			t.Fatalf("%s %q: %v", c.engine, c.payload, err)
		}
	}
}

// the key-value destination in every format and payload: a write, a joined key's change, a delete
func TestKeyValueFormats(t *testing.T) {
	for _, f := range []string{"json", "msgpack", "avro"} {
		for _, p := range []string{"row", "event"} {
			t.Run(f+"/"+p, func(t *testing.T) {
				st := newMemStore()
				k := newKeyValue("valkey", func(wire.Config, string) (kvStore, error) { return st, nil })
				if err := k.OpenStore(wire.Config{TargetFormat: f, TargetPayload: p}, ""); err != nil {
					t.Fatal(err)
				}
				e := wire.SchemaElement{Mode: wire.IndexModeIndex, Table: "sales",
					Columns: []wire.Column{{Name: "ol_o_id", Type: "int(11)"}, {Name: "ol_number", Type: "int(11)"}, {Name: "i_id", Type: "int(11)"}, {Name: "i_name", Type: "varchar(24)"}, {Name: "amount", Type: "decimal(6,2)"}, {Name: wire.DocIDColumn, Type: "bigint unsigned"}},
					Key:     []string{"ol_o_id", "ol_number"}, DeleteKey: []string{"ol_o_id", "ol_number"},
					SourceKeys: []wire.SourceKeyColumns{{Table: "tpcc.order_line", Columns: []string{"ol_o_id", "ol_number"}}, {Table: "tpcc.item", Columns: []string{"i_id"}}}}
				ctx := context.Background()
				if err := k.MakeTable(ctx, nil, e); err != nil {
					t.Fatal(err)
				}
				k.SetCheckpoint(checkpointInfo{Seq: 3, GTID: "0-1-9", SourceTime: 12})
				ins := kvRow(1, 1, 10, "pen", "2.50") + kvRow(1, 2, 11, "ink", "1.00") + kvRow(2, 1, 10, "pen", "5.00")
				if _, err := k.Apply(ctx, nil, "", "sales", wire.TableFiles{Inserts: "i", KeyColumns: []string{"ol_o_id", "ol_number"}}, map[string][]byte{"i": []byte(ins)}, "", nil); err != nil {
					t.Fatal(err)
				}
				s, _ := k.schema(ctx, "sales")
				d, err := s.decodeDoc(st.kv[kvDocKey(1, 1)])
				if err != nil || *d["i_name"] != "pen" || *d["amount"] != "2.50" {
					t.Fatalf("document %v %v", d, err)
				}
				// item 10 renamed: its two lines rewritten, re-queried
				upd := kvRow(1, 1, 10, "pencil", "2.50") + kvRow(2, 1, 10, "pencil", "5.00")
				if _, err := k.Apply(ctx, nil, "", "sales", wire.TableFiles{Inserts: "i", KeyColumns: []string{"ol_o_id", "ol_number"},
					SourceKeys: []wire.SourceKeyFile{{Table: "tpcc.item", Columns: []string{"i_id"}, Keys: "k"}}}, map[string][]byte{"i": []byte(upd), "k": []byte("10\n")}, "", nil); err != nil {
					t.Fatal(err)
				}
				d, _ = s.decodeDoc(st.kv[kvDocKey(2, 1)])
				if *d["i_name"] != "pencil" {
					t.Fatalf("not renamed: %v", d)
				}
				if _, err := k.Apply(ctx, nil, "", "sales", wire.TableFiles{Deletes: "d", KeyColumns: []string{"ol_o_id", "ol_number"}}, map[string][]byte{"d": []byte("1\t2\n")}, "", nil); err != nil {
					t.Fatal(err)
				}
				if _, ok := st.kv[kvDocKey(1, 2)]; ok {
					t.Fatal("deleted row still there")
				}
				// the index read back after a restart with another format is refused, never mixed
				k2 := newKeyValue("valkey", func(wire.Config, string) (kvStore, error) { return st, nil })
				other := "json"
				if f == "json" {
					other = "msgpack"
				}
				k2.OpenStore(wire.Config{TargetFormat: other, TargetPayload: p}, "")
				if _, err := k2.schema(ctx, "sales"); err == nil {
					t.Fatal("a format change was not refused")
				}
			})
		}
	}
}

// Kafka: a joined table is refused at the init with the reason, names made valid topics
func TestKafkaRefusesJoinedIndex(t *testing.T) {
	k := NewKafka()
	k.format, k.payload = "json", "row"
	e := wire.SchemaElement{Mode: wire.IndexModeIndex, Table: "sales",
		Columns:    []wire.Column{{Name: "o_id", Type: "int"}, {Name: "i_id", Type: "int"}, {Name: wire.DocIDColumn, Type: "bigint unsigned"}},
		Key:        []string{"o_id"},
		SourceKeys: []wire.SourceKeyColumns{{Table: "db.orders", Columns: []string{"o_id"}}, {Table: "db.item", Columns: []string{"i_id"}}}}
	err := k.MakeTable(context.Background(), nil, e)
	if err == nil || !strings.Contains(err.Error(), "db.item is joined") {
		t.Fatalf("%v", err)
	}
	if kafkaName("repman-cdc.my cluster/x") != "repman-cdc.my_cluster_x" {
		t.Fatal(kafkaName("repman-cdc.my cluster/x"))
	}
}

// the stream destinations (Kafka, RabbitMQ): a row deleted and written again in one checkpoint is
// one message, a driving key's change gives its id, a joined index is refused by both
func TestStreamChanges(t *testing.T) {
	e := wire.SchemaElement{Mode: wire.IndexModeIndex, Table: "p",
		Columns: []wire.Column{{Name: "id", Type: "int"}, {Name: "v", Type: "text"}, {Name: wire.DocIDColumn, Type: "bigint unsigned"}},
		Key:     []string{"id"}, SourceKeys: []wire.SourceKeyColumns{{Table: "db.p", Columns: []string{"id"}}}}
	s, err := streamSchemaOf("RabbitMQ", e, "json", "row")
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{"d": []byte("1\n2\n"), "k": []byte("3\n"), "i": []byte("2\tb\t2\n4\td\t4\n")}
	dels, rows, err := streamChanges(s, "p", wire.TableFiles{Deletes: "d", Inserts: "i", KeyColumns: []string{"id"},
		SourceKeys: []wire.SourceKeyFile{{Table: "db.p", Columns: []string{"id"}, Keys: "k"}}}, files)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(dels) != "[1 3]" || len(rows) != 2 || rows[0].ID != 2 || string(rows[1].Values[1]) != "d" {
		t.Fatalf("dels %v rows %v", dels, rows)
	}
	e.SourceKeys = append(e.SourceKeys, wire.SourceKeyColumns{Table: "db.c", Columns: []string{"c_id"}})
	e.Columns = append([]wire.Column{{Name: "c_id", Type: "int"}}, e.Columns...)
	if _, err := streamSchemaOf("RabbitMQ", e, "json", "row"); err == nil || !strings.Contains(err.Error(), "db.c is joined") {
		t.Fatalf("%v", err)
	}
	for _, f := range []string{"json", "msgpack", "avro"} {
		if _, err := wire.ResolveTargetFormat(wire.DestinationKindOf("rabbitmq"), f); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := wire.ResolveTargetFormat(wire.DestinationKindOf("rabbitmq"), "columns"); err == nil {
		t.Fatal("columns on RabbitMQ")
	}
}
