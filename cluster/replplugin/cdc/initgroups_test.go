// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"strings"
	"testing"
	"time"

	"github.com/signal18/replication-manager/cluster/replplugin/wire"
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
		if got := s.of([]byte(r)); got != want[i] {
			t.Errorf("row %d: %s, want %s", i, got, want[i])
		}
		g, _ := splitByPartition([]byte(r), []byte("k\n"), pt, time.Now())
		if _, ok := g[want[i]]; !ok {
			t.Errorf("row %d: the reader routes it elsewhere: %v", i, g)
		}
	}
	if (*initSplit)(nil).of([]byte(rows[0])) != "" {
		t.Fatal("not partitioned: one file")
	}
	files := map[string][]byte{"r1": []byte(rows[0] + rows[2]), "k1": []byte("1\n3\n"), "r2": []byte(rows[1]), "k2": []byte("2\n")}
	groups, skipped := initGroups([]wire.TableFiles{{Partition: "p20261105", Inserts: "r1", Deletes: "k1"}, {Partition: "p20261106", Inserts: "r2", Deletes: "k2"}}, files, pt, time.Now())
	if skipped != 0 || len(groups) != 2 || groups["p20261105"].n != 2 || !strings.HasPrefix(string(groups["p20261106"].rows), "2\t") {
		t.Fatalf("%v %d", groups, skipped)
	}
}
