// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/cluster/replplugin/wire"
)

func testCodecColumns() []CodecColumn {
	return NewCodecColumns(
		[]string{"id", "big", "price", "ratio", "name", "nul", "weird-name"},
		[]string{"int(11)", "bigint(20) unsigned", "decimal(10,2)", "double", "varchar(20)", "text", "int"})
}

func testRow() [][]byte {
	return [][]byte{[]byte("42"), []byte("18446744073709551615"), []byte("12.50"), []byte("0.25"), []byte("pen \"blue\"\t"), nil, []byte("-7")}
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

// the capability table: each destination kind with each format and payload
func TestTargetFormatTable(t *testing.T) {
	cases := []struct {
		engine, format, want string
		ok                   bool
	}{
		{"", "", "columns", true}, {"innodb", "columns", "columns", true}, {"innodb", "json", "json", true},
		{"postgresql", "avro", "avro", true}, {"valkey", "", "json", true}, {"redis", "msgpack", "msgpack", true},
		{"valkey", "avro", "avro", true}, {"valkey", "columns", "columns", true}, {"memcached", "", "json", true},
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
	}{{"innodb", "", true}, {"innodb", "event", true}, {"kafka", "event", true}, {"valkey", "event", true},
		{"elasticsearch", "event", true}, {"manticore", "event", false}, {"kafka", "diff", false}} {
		if _, err := wire.ResolveTargetPayload(wire.DestinationKindOf(c.engine), c.payload); (err == nil) != c.ok {
			t.Fatalf("%s %q: %v", c.engine, c.payload, err)
		}
	}
}

// the key-value destination with the public format, both payloads: a write, a joined key's change, a delete
func TestKeyValueFormats(t *testing.T) {
	for _, f := range []string{"json"} {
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
				other := "msgpack"
				k2.OpenStore(wire.Config{TargetFormat: other, TargetPayload: p}, "")
				if _, err := k2.schema(ctx, "sales"); err == nil {
					t.Fatal("a format change was not refused")
				}
			})
		}
	}
}

// a format no plugin registered says the public one and where the others are
func TestRowCodecRegistry(t *testing.T) {
	if _, err := NewRowCodec("msgpack", "row", "t", testCodecColumns()); err == nil || !strings.Contains(err.Error(), "json is the public format") {
		t.Fatalf("%v", err)
	}
	RegisterFormat("test-fmt", func(payload, table string, cols []CodecColumn) (RowCodec, error) {
		return NewRowCodec("json", payload, table, cols)
	})
	if rc, err := NewRowCodec("TEST-FMT", "row", "t", testCodecColumns()); err != nil || rc.Format() != "json" {
		t.Fatalf("%v", err)
	}
}

// the key-value shape and the changelog need a keyed transactional engine
func TestRefuseStoreEngine(t *testing.T) {
	for e, ok := range map[string]bool{"": true, "InnoDB": true, "aria": true, "postgresql": true, "ColumnStore": false, "duckdb": false, "s3": false} {
		if (wire.RefuseStoreEngine(e) == "") != ok {
			t.Fatalf("%s", e)
		}
	}
}

// Valkey columns: a document is a hash, NULL no field, read back as the JSON codec's object
func TestValkeyHashFields(t *testing.T) {
	rc, _ := NewRowCodec("columns", "row", "t", NewCodecColumns([]string{"id", "v", "n", "p"}, []string{"int", "text", "text", "decimal(4,2)"}))
	b, _ := rc.Encode(RowEvent{Op: EventUpsert, Values: [][]byte{[]byte("7"), []byte("a \"b\""), nil, []byte("2.50")}})
	f, err := hashFields(b)
	if err != nil || fmt.Sprint(f) != `[id 7 p 2.50 v a "b"]` {
		t.Fatalf("%v %v", f, err)
	}
	reply := make([]interface{}, len(f))
	for i, x := range f {
		reply[i] = x
	}
	d, err := rc.Decode(hashJSON(reply))
	if err != nil || *d["v"] != `a "b"` || *d["p"] != "2.50" || d["n"] != nil {
		t.Fatalf("%v %v", d, err)
	}
	if !valkeyDocKey("t:42") || valkeyDocKey("t:_schema") || valkeyDocKey("t:_sk:abc") {
		t.Fatal("doc keys")
	}
}
