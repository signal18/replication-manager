// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"strings"
	"testing"

	"github.com/signal18/replication-manager/plugins/replication/wire"
)

func key(vals ...string) []interface{} {
	out := make([]interface{}, len(vals))
	for i, v := range vals {
		out[i] = []byte(v)
	}
	return out
}

// The Go document id equals MariaDB's CAST(CONV(LEFT(MD5(CONCAT_WS('|', ...)),16),16,10) AS
// UNSIGNED) on the same values: the expected ids were computed by MariaDB 12.3.4 (02/12), each key
// value in its text form (a DECIMAL with its scale, a DATETIME, a UTF-8 string).
func TestDocIDEqualsMariaDBSQL(t *testing.T) {
	for _, c := range []struct {
		key  []interface{}
		want uint64
	}{
		{key("1", "2", "3001", "5"), 14682810179646552295},
		{key("700", "10", "123456789", "15"), 15743029333315053200},
		{key("abc", "12.50", "2026-12-02 10:11:12"), 5842989277535351712},
		{key("Élodie", "42"), 13644996561463043623},
	} {
		got, err := DocID(c.key, false)
		if err != nil || got != c.want {
			t.Fatalf("DocID(%s) = %d, %v; MariaDB gives %d", c.key, got, err, c.want)
		}
	}
}

// One integer key is its own id; zero, a negative value and a NULL part are refused, never a
// guessed id.
func TestDocIDSingleIntegerAndRefusals(t *testing.T) {
	if id, err := DocID(key("4242"), true); err != nil || id != 4242 {
		t.Fatalf("single integer: %d %v", id, err)
	}
	for _, k := range [][]interface{}{key("0"), key("-3")} {
		if _, err := DocID(k, true); err == nil {
			t.Fatalf("%s accepted as a document id", k)
		}
	}
	if _, err := DocID([]interface{}{[]byte("1"), nil}, false); err == nil || !strings.Contains(err.Error(), "NULL") {
		t.Fatalf("a NULL key part: %v", err)
	}
}

// The id column is the last of a row; the collision check compares the key written with the
// keys held under the same id.
func TestDocIDRowsAndCollisions(t *testing.T) {
	m := &indexMeta{idx: wire.Index{Name: "sales", DocID: func() *bool { b := true; return &b }()}, keyPos: []int{0, 1}, fields: []field{{typ: 3}, {typ: 3}, {typ: 253}}}
	k := newDocIDKey(m)
	if k == nil || k.singleInteger {
		t.Fatalf("doc key: %+v", k)
	}
	r, err := k.appendTo(key("1", "2", "x"))
	if err != nil || len(r) != 4 {
		t.Fatalf("appendTo: %v %v", r, err)
	}
	want, _ := DocID(key("1", "2"), false)
	rows := wire.EncodeTSV(nil, r)
	ids, written := docIDsOfRows(rows, []int{0, 1})
	if len(ids) != 1 || ids[0] != want || written[want] != "1|2" {
		t.Fatalf("ids %v written %v (want %d)", ids, written, want)
	}
	if c := collisionsOf("sales", written, map[uint64][][]string{want: {{"1", "2"}}}); len(c) != 0 {
		t.Fatalf("the same key is no collision: %v", c)
	}
	if c := collisionsOf("sales", written, map[uint64][][]string{want: {{"9", "9"}}}); len(c) != 1 || !strings.Contains(c[0], "(9|9)") {
		t.Fatalf("another key under the id: %v", c)
	}
	m.idx.DocID = nil
	if newDocIDKey(m) != nil {
		t.Fatal("an index stored before the option has no document id")
	}
}

// The option is part of an index's id only when set: an index stored before keeps its id.
func TestDocIDInIndexID(t *testing.T) {
	idx := wire.Index{Name: "sales", SQL: "SELECT 1", Schema: "dwh", Table: "sales"}
	before := indexID(idx)
	on, off := true, false
	idx.DocID = &on
	a := indexID(idx)
	idx.DocID = &off
	b := indexID(idx)
	if a == before || b == before || a == b {
		t.Fatalf("ids: nil %s, on %s, off %s", before, a, b)
	}
	if docIDRefusal([]wire.Column{{Name: "k", Type: "double"}}, []string{"k"}) == "" ||
		docIDRefusal([]wire.Column{{Name: "k", Type: "varchar(10)", Charset: "latin1"}}, []string{"k"}) == "" ||
		docIDRefusal([]wire.Column{{Name: "k", Type: "int(11)"}, {Name: "s", Type: "varchar(10)", Charset: "utf8mb4"}}, []string{"k", "s"}) != "" {
		t.Fatal("refusals of the key types")
	}
}
