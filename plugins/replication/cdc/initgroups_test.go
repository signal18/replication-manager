// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"strings"
	"testing"
	"time"

	"github.com/signal18/replication-manager/plugins/replication/wire"
)

// The publisher splits an init's rows by destination partition exactly as the reader routes them
// (the same first period, the same route), and the reader takes its files as they are.
func TestInitSplitMatchesReader(t *testing.T) {
	e := wire.SchemaElement{Index: "i@1", Schema: "dwh", Table: "t", PartitionColumn: "ts", PartitionPeriod: "day",
		Columns: []wire.Column{{Name: "id"}, {Name: "ts"}}}
	s, err := newInitSplit(e, "2026-11-05 00:00:01")
	if err != nil || s == nil {
		t.Fatal(s, err)
	}
	rows := []string{"1\t2026-11-05 10:00:00\n", "2\t2026-11-06 00:00:00\n", "3\t2026-11-01 00:00:00\n", "4\t\\N\n"}
	want := []string{"p20261105", "p20261106", "p20261105", "p20261105"}
	pt := &partitionedTable{p: s.p, pos: 1, first: s.first}
	for i, r := range rows {
		if got := s.of(rowValues(r)); got != want[i] {
			t.Errorf("row %d: %s, want %s", i, got, want[i])
		}
		g, _ := splitByPartition([]byte(r), []byte("k\n"), pt, time.Now())
		if _, ok := g[want[i]]; !ok {
			t.Errorf("row %d: the reader routes it elsewhere: %v", i, g)
		}
	}
	if (*initSplit)(nil).of(rowValues(rows[0])) != "" {
		t.Fatal("not partitioned: one file")
	}
	// an init part carries its rows only: the reader's groups hold no keys
	g, _ := splitByPartition([]byte(rows[0]+rows[1]), nil, pt, time.Now())
	if len(g) != 2 || g["p20261105"].keys != nil || g["p20261106"].n != 1 {
		t.Fatalf("rows only: %+v", g)
	}
	files := map[string][]byte{"r1": []byte(rows[0] + rows[2]), "k1": []byte("1\n3\n"), "r2": []byte(rows[1]), "k2": []byte("2\n")}
	groups, skipped := initGroups([]wire.TableFiles{{Partition: "p20261105", Inserts: "r1", Deletes: "k1"}, {Partition: "p20261106", Inserts: "r2", Deletes: "k2"}}, files, pt, time.Now())
	if skipped != 0 || len(groups) != 2 || groups["p20261105"].n != 2 || !strings.HasPrefix(string(groups["p20261106"].rows), "2\t") {
		t.Fatalf("%v %d", groups, skipped)
	}
}

// The publisher's unpacked rows split per partition: the source keys first, alone, then one table
// of rows per partition, every one tagged with the index; not partitioned: as it is.
func TestSplitUnpacked(t *testing.T) {
	p, _ := newPartitioning(wire.Index{Name: "i", PartitionColumn: "ts", PartitionPeriod: "day"})
	meta := &indexMeta{columns: []string{"id", "ts"}, part: p}
	tf := wire.TableFiles{Schema: "dwh", Table: "t", Index: "i@1", Seq: 4, Inserts: "r", InsertRows: 3,
		SourceKeys: []wire.SourceKeyFile{{Table: "s.o", Columns: []string{"id"}, Keys: "k"}}}
	files := map[string][]byte{"r": []byte("1\t2026-12-01 01:00:00\n2\t2026-12-02 00:00:00\n3\t2026-12-01 02:00:00\n"), "k": []byte("1\n2\n3\n")}
	out, f := splitUnpacked(meta, tf, files)
	if len(out) != 3 || out[0].Inserts != "" || len(out[0].SourceKeys) != 1 || string(f["k"]) != "1\n2\n3\n" {
		t.Fatalf("%+v", out)
	}
	if out[1].Partition != "p20261201" || out[1].InsertRows != 2 || out[2].Partition != "p20261202" || out[1].Index != "i@1" || len(out[1].SourceKeys) != 0 {
		t.Fatalf("%+v", out)
	}
	if string(f[out[2].Inserts]) != "2\t2026-12-02 00:00:00\n" {
		t.Fatal(string(f[out[2].Inserts]))
	}
	if out, _ := splitUnpacked(&indexMeta{columns: []string{"id"}}, tf, files); len(out) != 1 || out[0].Inserts != "r" {
		t.Fatalf("not partitioned: %+v", out)
	}
}

// rowValues is a TSV line's values as a source read gives them (nil a NULL).
func rowValues(line string) []interface{} {
	var out []interface{}
	for _, f := range wire.DecodeTSV([]byte(strings.TrimSuffix(line, "\n"))) {
		if f == nil {
			out = append(out, nil)
		} else {
			out = append(out, f)
		}
	}
	return out
}

// A partition's rows of a large part split into slices of consecutive rows loaded at once into
// the partition's load table; a small group, or one already sliced, kept whole.
func TestSliceGroups(t *testing.T) {
	line := strings.Repeat("x", 1023) + "\n"
	big := &partRows{rows: []byte(strings.Repeat(line, 3*initSliceBytes/1024+5)), n: int64(3*initSliceBytes/1024 + 5)}
	small := &partRows{rows: []byte(line), n: 1}
	g, tg := sliceGroups(map[string]*partRows{"p1": big, "p2": small}, map[string]string{"p1": "t_p1_u", "p2": "t_p2_u"}, 8)
	var rows int64
	slices := 0
	for name, s := range g {
		if strings.HasPrefix(name, "p1#") {
			slices++
			if tg[name] != "t_p1_u" {
				t.Fatalf("%s into %s", name, tg[name])
			}
		}
		rows += s.n
	}
	if slices != 3 || g["p2"] != small || tg["p2"] != "t_p2_u" || rows != big.n+1 {
		t.Fatalf("%d slices, %d rows", slices, rows)
	}
	if g, _ := sliceGroups(map[string]*partRows{"p1": big}, map[string]string{"p1": "t"}, 1); len(g) != 1 {
		t.Fatal("one thread: no slice")
	}
}
