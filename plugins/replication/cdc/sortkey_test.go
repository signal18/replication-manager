// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/plugins/replication/wire"
)

func sortElem() wire.SchemaElement {
	return wire.SchemaElement{Schema: "dw", Table: "sales", Columns: []wire.Column{
		{Name: "ol_id", Type: "BIGINT"}, {Name: "i_id", Type: "INT"}, {Name: "i_name", Type: "VARCHAR(24)"}, {Name: "qty", Type: "INT UNSIGNED"}}}
}

func encodeRows(rows [][]string) []byte {
	var b []byte
	for _, r := range rows {
		vals := make([][]byte, len(r))
		for i, v := range r {
			if v != "NULL" {
				vals[i] = []byte(v)
			}
		}
		b = wire.EncodeTSVBytes(b, vals)
	}
	return b
}

func sortedLines(t *testing.T, k *sortKey, data []byte, maxRows int) ([]string, int) {
	t.Helper()
	var out []byte
	runs, err := k.sortedTSV(data, maxRows, func(b []byte) error { out = append(out, b...); return nil })
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != len(data) {
		t.Fatalf("%d bytes out of %d", len(out), len(data))
	}
	return strings.Split(strings.TrimSuffix(string(out), "\n"), "\n"), runs
}

// An integer key sorts by value (10 after 9), NULL first, ties kept in their order (stable).
func TestSortKeyInteger(t *testing.T) {
	k, note := newSortKey(wire.Index{Name: "sales", TargetEngine: "columnstore", SortKey: "i_id"}, sortElem())
	if k == nil || note != "" {
		t.Fatal(note)
	}
	data := encodeRows([][]string{{"1", "10", "item ten", "1"}, {"2", "9", "item nine", "1"}, {"3", "10", "item ten", "2"}, {"4", "NULL", "none", "3"}, {"5", "-1", "neg", "4"}})
	got, runs := sortedLines(t, k, data, 100)
	want := []string{"4\t\\N\tnone\t3", "5\t-1\tneg\t4", "2\t9\titem nine\t1", "1\t10\titem ten\t1", "3\t10\titem ten\t2"}
	if runs != 1 || strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("runs %d\n%q\nwant\n%q", runs, got, want)
	}
}

// Two columns: a string then an unsigned integer; escaped values keep their bytes.
func TestSortKeyTwoColumns(t *testing.T) {
	k, _ := newSortKey(wire.Index{Name: "sales", TargetEngine: "duckdb", SortKey: "i_name, qty"}, sortElem())
	data := encodeRows([][]string{{"1", "1", "b", "20"}, {"2", "1", "a\tx", "3"}, {"3", "1", "b", "3"}, {"4", "1", "a\tx", "18446744073709551615"}, {"5", "1", "a\tx", "1"}})
	got, _ := sortedLines(t, k, data, 100)
	want := []string{"5\t1\ta\\tx\t1", "2\t1\ta\\tx\t3", "4\t1\ta\\tx\t18446744073709551615", "3\t1\tb\t3", "1\t1\tb\t20"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("%q\nwant\n%q", got, want)
	}
}

// Over the memory, the part is sorted in runs, each sorted alone, and every row is kept.
func TestSortKeyRuns(t *testing.T) {
	k, _ := newSortKey(wire.Index{Name: "sales", TargetEngine: "columnstore", SortKey: "i_id"}, sortElem())
	var rows [][]string
	for i := 0; i < 10; i++ {
		rows = append(rows, []string{fmt.Sprint(i), fmt.Sprint(9 - i), "x", "1"})
	}
	got, runs := sortedLines(t, k, encodeRows(rows), 4)
	if runs != 3 {
		t.Fatalf("runs %d", runs)
	}
	if got[0] != "3\t6\tx\t1" || got[3] != "0\t9\tx\t1" || got[4] != "7\t2\tx\t1" || got[9] != "8\t1\tx\t1" {
		t.Fatalf("%q", got)
	}
}

// The engines that refuse it, and a column not in the rows, leave the parts unsorted with a note.
func TestSortKeyRefused(t *testing.T) {
	for _, eng := range []string{"InnoDB", "rocksdb", "aria", "clickhouse", "elasticsearch"} {
		if k, note := newSortKey(wire.Index{Name: "s", TargetEngine: eng, SortKey: "i_id"}, sortElem()); k != nil || note == "" {
			t.Fatalf("%s: not refused", eng)
		}
	}
	for _, eng := range []string{"columnstore", "ColumnStore", "duckdb", "s3", wire.EngineAriaPacked} {
		if k, note := newSortKey(wire.Index{Name: "s", TargetEngine: eng, SortKey: "i_id"}, sortElem()); k == nil {
			t.Fatalf("%s: %s", eng, note)
		}
	}
	if k, _ := newSortKey(wire.Index{Name: "s", SortKey: "i_id"}, sortElem()); k == nil {
		t.Fatal("the destination's own engine (repman checked it): refused")
	}
	if k, note := newSortKey(wire.Index{Name: "s", TargetEngine: "ColumnStore", ShadowReloadEngine: "InnoDB", SortKey: "i_id"}, sortElem()); k != nil || !strings.Contains(note, "shadow") {
		t.Fatal(note)
	}
	if k, note := newSortKey(wire.Index{Name: "s", TargetEngine: "columnstore", SortKey: "nope"}, sortElem()); k != nil || !strings.Contains(note, "nope") {
		t.Fatal(note)
	}
	if k, note := newSortKey(wire.Index{Name: "s", TargetEngine: "columnstore"}, sortElem()); k != nil || note != "" {
		t.Fatal(note)
	}
}

// A spooled part is sorted into a new spool file, the old one released; the note of a part sorted
// in runs reaches the status.
func TestSortKeySpooledPart(t *testing.T) {
	if err := initSpool(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	defer func() { spoolDir = "" }()
	k, _ := newSortKey(wire.Index{Name: "sales", TargetEngine: "columnstore", SortKey: "i_id"}, sortElem())
	sf, err := newSpoolFile()
	if err != nil {
		t.Fatal(err)
	}
	data := encodeRows([][]string{{"1", "3", "c", "1"}, {"2", "1", "a", "1"}, {"3", "2", "b", "1"}})
	if _, err := sf.Write(data); err != nil {
		t.Fatal(err)
	}
	old := sf.path
	pp := &initPart{sf: sf, n: 3}
	sortKeyMemoryMB = 0
	if err := k.sortCut(cutPart{parts: map[string]*initPart{"": pp}}); err != nil {
		t.Fatal(err)
	}
	if pp.sf == sf || pp.sf.path == old {
		t.Fatal("not a new spool file")
	}
	got, err := pp.sf.mapped()
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "2\t1\ta\t1\n3\t2\tb\t1\n1\t3\tc\t1\n" {
		t.Fatalf("%q", got)
	}
	pp.sf.release()
	if spoolBytes.Load() != 0 {
		t.Fatalf("spool bytes %d", spoolBytes.Load())
	}
	// in memory, sorted in runs: noted
	mem := &initPart{rows: encodeRows([][]string{{"1", "3", "c", "1"}, {"2", "1", "a", "1"}, {"3", "2", "b", "1"}}), n: 3}
	sortKeyMemoryMB = 0
	saved := sortKeyRowsFn
	sortKeyRowsFn = func() int { return 2 }
	defer func() { sortKeyRowsFn = saved }()
	if err := k.sortCut(cutPart{parts: map[string]*initPart{"": mem}}); err != nil {
		t.Fatal(err)
	}
	if n := sortKeyNotesCopy()["sales"]; !strings.Contains(n, "2 runs") || !strings.Contains(n, "dw.sales") {
		t.Fatalf("note %q", n)
	}
	setSortKeyNote("sales", "dw.sales", "")
	if sortKeyNotesCopy() != nil {
		t.Fatal("note kept")
	}
}

// descSource streams n rows (id, item) whose item cycles 0..9 down the ids: the order a source's
// primary key gives a scattered value.
type descSource struct{ n int }

func (f *descSource) open(context.Context) (string, string, error) { return "0-1-7", "", nil }
func (f *descSource) close()                                       {}
func (f *descSource) each(_ context.Context, fn func([]interface{}) error) error {
	for i := 1; i <= f.n; i++ {
		if err := fn([]interface{}{[]byte(fmt.Sprint(i)), []byte(fmt.Sprint(i % 10))}); err != nil {
			return err
		}
	}
	return nil
}

// Through runInit: each part's rows come out sorted by the sort key, every row kept once, the parts
// still cut by bytes; the live stream never goes through this path.
func TestRunInitSortKey(t *testing.T) {
	elem := wire.SchemaElement{Index: "s@1", Schema: "dw", Table: "sales", Columns: []wire.Column{{Name: "id", Type: "BIGINT"}, {Name: "item", Type: "INT"}}, Key: []string{"id"}, DeleteKey: []string{"id"}}
	j := &initJob{key: "k", name: "s", keyPos: []int{0}, src: &descSource{n: 1000}, partBytes: 2048, elem: elem}
	j.sort, j.sortNote = newSortKey(wire.Index{Name: "s", TargetEngine: "columnstore", SortKey: "item"}, elem)
	if j.sort == nil {
		t.Fatal(j.sortNote)
	}
	seen := map[string]bool{}
	parts := 0
	_, err := runInit(context.Background(), j, func(string) error { return nil }, func(m wire.Manifest, f map[string][]byte) error {
		if m.Init == nil {
			return nil
		}
		for _, tf := range m.Tables {
			parts++
			prev := -1
			for _, l := range strings.Split(strings.TrimSuffix(string(f[tf.Inserts]), "\n"), "\n") {
				c := strings.Split(l, "\t")
				item := 0
				fmt.Sscan(c[1], &item)
				if item < prev {
					t.Fatalf("part %d not sorted: %q", m.Init.Part, l)
				}
				prev = item
				if seen[c[0]] {
					t.Fatalf("row %s twice", c[0])
				}
				seen[c[0]] = true
			}
		}
		return nil
	})
	if err != nil || len(seen) != 1000 || parts < 3 {
		t.Fatalf("%v: %d rows, %d parts", err, len(seen), parts)
	}
	if sortKeyNotesCopy()["s"] != "" {
		t.Fatalf("note %q", sortKeyNotesCopy()["s"])
	}
}
