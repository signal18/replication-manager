// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/utils/dbhelper"
)

// The lanes of an init's read (CDC_S3_STREAM.md, "The load speed of a build", 15): one per
// destination partition when it partitions by the key's leading column, else equal spans, one per
// reader, each at least one range wide; a single lane is none.
func TestCutLanes(t *testing.T) {
	p, err := newPartitioning(wire.Index{Name: "i", PartitionColumn: "w_id", PartitionPeriod: "25"})
	if err != nil {
		t.Fatal(err)
	}
	str := func(l []dbhelper.KeyLead) string {
		var s []string
		for _, x := range l {
			s = append(s, fmt.Sprintf("%d-%d", x.From, x.To))
		}
		return strings.Join(s, " ")
	}
	// warehouses 1 to 100 in partitions of 25: 0-24 (from 1), 25-49, 50-74, 75-99, 100
	if got := str(cutLanes(1, 100, 16, 0, true, p)); got != "1-24 25-49 50-74 75-99 100-100" {
		t.Fatal(got)
	}
	// equal spans, one per reader
	if got := str(cutLanes(1, 100, 4, 0, false, nil)); got != "1-25 26-50 51-75 76-100" {
		t.Fatal(got)
	}
	// a span never under one range of keys: 100 keys, ranges of 40, 16 readers: 3 lanes
	if got := str(cutLanes(1, 100, 16, 40, false, nil)); got != "1-40 41-80 81-100" {
		t.Fatal(got)
	}
	// one partition, or one span: no lanes
	if got := cutLanes(30, 40, 16, 0, true, p); got != nil {
		t.Fatal(got)
	}
	if got := cutLanes(1, 100, 4, 1000, false, nil); got != nil {
		t.Fatal(got)
	}
	// keys near the top of int64: no overflow, the last lane ends at hi
	if got := str(cutLanes(1<<62, 1<<62+9, 2, 0, false, nil)); got != fmt.Sprintf("%d-%d %d-%d", int64(1<<62), int64(1<<62+4), int64(1<<62+5), int64(1<<62+9)) {
		t.Fatal(got)
	}
}

// With two readers and three partitions of the key, the read is cut into one lane per partition, two
// read at once: every range carries its lane's bounds, every partition's rows reach the sink in key
// order, and the lanes of the last read are in the status.
func TestEachEncodedByLanes(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.MatchExpectationsInOrder(false)
	x := sqlx.NewDb(db, "mysql")
	conns := make([]*sqlx.Conn, 3)
	for i := range conns {
		if conns[i], err = x.Connx(context.Background()); err != nil {
			t.Fatal(err)
		}
		defer conns[i].Close()
	}
	p, _ := newPartitioning(wire.Index{Name: "i", PartitionColumn: "id", PartitionPeriod: "10"})
	s := &selectSource{db: x, conn: conns[0], readers: conns[1:], schema: "s", table: "t", cols: []string{"id", "v"}, key: []string{"id"}, step: 5, partColumn: "id", part: p}
	mock.ExpectQuery(regexp.QuoteMeta("SELECT DATA_TYPE FROM information_schema.COLUMNS")).WithArgs("s", "t", "id").WillReturnRows(sqlmock.NewRows([]string{"t"}).AddRow("bigint"))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT MIN(`id`), MAX(`id`) FROM `s`.`t`")).WillReturnRows(sqlmock.NewRows([]string{"a", "b"}).AddRow(0, 29))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COALESCE(TABLE_ROWS, 0) FROM information_schema.TABLES")).WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(30))
	// each lane of 10 keys in two ranges of 5 (the width from 30 rows on 30 keys, 5 per range)
	for lane := int64(0); lane < 3; lane++ {
		lo, hi := lane*10, lane*10+9
		rows := func(from, to int64) *sqlmock.Rows {
			r := sqlmock.NewRows([]string{"id", "v"})
			for i := from; i <= to; i++ {
				r.AddRow(i, "v")
			}
			return r
		}
		mock.ExpectQuery(regexp.QuoteMeta("SELECT * FROM (SELECT `id`, `v` FROM `s`.`t`) AS d WHERE d.`id` BETWEEN ? AND ? AND ((d.`id` <= ?)) ORDER BY d.`id`")).
			WithArgs(lo, hi, lo+4).WillReturnRows(rows(lo, lo+4))
		mock.ExpectQuery(regexp.QuoteMeta("SELECT * FROM (SELECT `id`, `v` FROM `s`.`t`) AS d WHERE d.`id` BETWEEN ? AND ? AND ((d.`id` > ?)) ORDER BY d.`id`")).
			WithArgs(lo, hi, lo+4).WillReturnRows(rows(lo+5, hi))
	}
	enc := func(c *encodedChunk, vals [][]byte) error {
		id, _ := strconv.Atoi(string(vals[0]))
		name := fmt.Sprintf("p%d", id/10*10)
		c.parts[name] = append(c.parts[name], fmt.Sprintf("%d,", id)...)
		c.rows[name]++
		return nil
	}
	var mu sync.Mutex
	got := map[string]string{}
	used, err := s.eachEncoded(context.Background(), enc, func(c *encodedChunk) error {
		mu.Lock()
		defer mu.Unlock()
		for k, v := range c.parts {
			got[k] += string(v)
		}
		return nil
	})
	if !used || err != nil {
		t.Fatal(used, err)
	}
	want := map[string]string{"p0": "0,1,2,3,4,5,6,7,8,9,", "p10": "10,11,12,13,14,15,16,17,18,19,", "p20": "20,21,22,23,24,25,26,27,28,29,"}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("partition %s: %q, want %q (all: %v)", k, got[k], v, got)
		}
	}
	if laneNote.Load() != 3 {
		t.Fatalf("lanes in the status: %d", laneNote.Load())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A version's partitions are packed on replication-plugin-threads sessions (16 on the large test
// host), never fewer than the rebuild threads; the conversions of a rebuild's own next table run
// outside the engine DDL lock, its copy out of a packed table and the drops of other tables under it.
func TestVersionPackThreadsAndOwnDDL(t *testing.T) {
	if n := versionPackThreads(wire.Config{Threads: 16, RebuildThreads: 1}); n != 16 {
		t.Fatal(n)
	}
	if n := versionPackThreads(wire.Config{Threads: 2, RebuildThreads: 4}); n != 4 {
		t.Fatal(n)
	}
	if n := versionPackThreads(wire.Config{Threads: 16, PackThreads: 4}); n != 4 {
		t.Fatal(n) // replication-plugin-pack-threads
	}
	own := "`dwh`.`t_p0_g`"
	for q, want := range map[string]bool{
		"ALTER TABLE `dwh`.`t_p0_g` ENGINE=S3 COMPRESSION_ALGORITHM=zlib": true,
		"ALTER TABLE `dwh`.`t_p0_g` ENGINE=Aria TRANSACTIONAL=0":          true,
		"DROP TABLE IF EXISTS `dwh`.`t_p0_g`":                             true,
		"DROP TABLE IF EXISTS `dwh`.`t_p0`":                               false,
		"INSERT INTO `dwh`.`t_p0_g` SELECT t.*, 0 FROM `dwh`.`t_p0` AS t": false,
		"ALTER TABLE `dwh`.`t_p0_g_x` ENGINE=S3":                          false,
	} {
		if ownDDL(q, own) != want {
			t.Fatalf("%s: %v", q, !want)
		}
	}
}

// Work a destination does outside Run at a version's init end (a seal of packed tables) counts in
// the build's progress through PartitionWork.Parts.
func TestBuildPartsAdd(t *testing.T) {
	tr := newBuildTrack()
	tr.partsAdd("u", 28, 0)
	tr.partsAdd("u", 0, 3)
	tr.partsAdd("", 5, 5)
	p := tr.progress([]wire.IndexVersions{{Schema: "dwh", Table: "t", Building: &wire.IndexVersion{UUID: "u", Index: "i@1"}}}, 0)
	if len(p) != 1 || p[0].PartsDone != 3 || p[0].PartsTotal != 28 {
		t.Fatal(p)
	}
}
