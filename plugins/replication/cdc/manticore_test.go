// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"strings"
	"testing"

	"github.com/signal18/replication-manager/plugins/replication/wire"
)

// The Manticore table of an index: its document id is Manticore's id, the other columns typed,
// columnar; an index without the document id, a table copy, a partitioned index, a column named
// id or of a type Manticore lacks are refused with the reason.
func TestManticoreDDL(t *testing.T) {
	e := wire.SchemaElement{Mode: wire.IndexModeIndex, Table: "sales", Columns: []wire.Column{
		{Name: "ol_w_id", Type: "int(11)"}, {Name: "ol_amount", Type: "decimal(6,2)"}, {Name: "o_entry_d", Type: "datetime"},
		{Name: "c_last", Type: "varchar(16)"}, {Name: "i_id", Type: "int(10) unsigned"}, docIDColumn()}}
	ddl, err := manticoreDDL(e, nil)
	want := "CREATE TABLE sales (ol_w_id bigint, ol_amount bigint, o_entry_d timestamp, c_last string attribute indexed, i_id int) engine='columnar'"
	if err != nil || ddl != want {
		t.Fatalf("%v\n%s\n%s", err, ddl, want)
	}
	for why, bad := range map[string]func(wire.SchemaElement) wire.SchemaElement{
		"doc_id":           func(e wire.SchemaElement) wire.SchemaElement { e.Columns = e.Columns[:len(e.Columns)-1]; return e },
		"not a table copy": func(e wire.SchemaElement) wire.SchemaElement { e.Mode = wire.IndexModeTable; return e },
		"reserved": func(e wire.SchemaElement) wire.SchemaElement {
			e.Columns = append([]wire.Column{{Name: "id", Type: "int"}}, e.Columns...)
			return e
		},
		"no type": func(e wire.SchemaElement) wire.SchemaElement {
			e.Columns = append([]wire.Column{{Name: "b", Type: "blob"}}, e.Columns...)
			return e
		},
	} {
		if _, err := manticoreDDL(bad(e), nil); err == nil || !strings.Contains(err.Error(), why) {
			t.Fatalf("%s: %v", why, err)
		}
	}
}

// The DDL tags (CONFIGURATOR_TYPES.md step 3): rowwise, notextsearch, nofastfetch (columnar only),
// compression; a signature per effect, columnar the default.
func TestManticoreDDLTags(t *testing.T) {
	e := wire.SchemaElement{Mode: wire.IndexModeIndex, Table: "sales", Columns: []wire.Column{
		{Name: "ol_w_id", Type: "int(11)"}, {Name: "c_last", Type: "varchar(16)"}, docIDColumn()}}
	for tags, want := range map[string]string{
		"notextsearch,nofastfetch,compression": "CREATE TABLE sales (ol_w_id bigint fast_fetch='0', c_last string attribute fast_fetch='0') engine='columnar' docstore_compression='lz4hc'",
		"rowwise,nofastfetch":                  "CREATE TABLE sales (ol_w_id bigint, c_last string attribute indexed) engine='rowwise'",
		"columnar":                             "CREATE TABLE sales (ol_w_id bigint, c_last string attribute indexed) engine='columnar'",
	} {
		ddl, err := manticoreDDL(e, strings.Split(tags, ","))
		if err != nil || ddl != want {
			t.Fatalf("%s: %v\n%s\n%s", tags, err, ddl, want)
		}
	}
	m := &Manticore{}
	if m.DDLSignature(nil) != m.DDLSignature([]string{"columnar", "other"}) || m.DDLSignature(nil) == m.DDLSignature([]string{"nofastfetch"}) {
		t.Fatal("the signature follows the effect of the tags, columnar the default")
	}
}

// Values as Manticore literals: no NULL in Manticore (0, ”), a date as a Unix timestamp, a string
// quoted with its backslashes and quotes escaped.
func TestManticoreLiteral(t *testing.T) {
	for _, c := range []struct {
		v        []byte
		typ, out string
	}{
		{[]byte("42"), "bigint", "42"}, {nil, "bigint", "0"}, {[]byte("12.50"), "float", "12.50"},
		{[]byte("2026-12-02 10:11:12"), "timestamp", "1796206272"}, {[]byte("2026-12-02"), "timestamp", "1796169600"}, {nil, "timestamp", "0"},
		{[]byte(`O'Brien\x`), "text", `'O\'Brien\\x'`}, {nil, "string", "''"},
	} {
		if got := manticoreLiteral(c.v, c.typ); got != c.out {
			t.Fatalf("%q as %s: %s, want %s", c.v, c.typ, got, c.out)
		}
	}
	if (&Manticore{}).RefuseEngine("InnoDB") == "" || (&Manticore{}).RefuseEngine("manticore") != "" {
		t.Fatal("engines")
	}
}

// Manticore's DESC lists the full-text fields first: the columns are put back in the rows' order.
func TestManticoreColumnOrder(t *testing.T) {
	desc := []manticoreColumn{{name: "c_last", typ: "string"}, {name: "i_name", typ: "string"}, {name: "ol_w_id", typ: "bigint"}, {name: "o_entry_d", typ: "timestamp"}}
	got := orderColumns(desc, []string{"ol_w_id", "o_entry_d", "c_last", "i_name"})
	want := []string{"ol_w_id", "o_entry_d", "c_last", "i_name"}
	for i, c := range got {
		if c.name != want[i] {
			t.Fatalf("order %v, want %v", got, want)
		}
	}
}
