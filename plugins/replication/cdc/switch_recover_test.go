// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-mysql-org/go-mysql/mysql"
	"github.com/signal18/replication-manager/plugins/replication/wire"
)

// A switch the target ran (the version's switched mark, the publisher's current mark on it) that the
// reader's applied state does not record: the reader adopts the version as current, reads its path
// from the switch, clears the reload-required note and the abandon mark an earlier run wrote, so the
// publisher's writes into the path are accepted again (the ClickHouse loop of 07/12-09/12).
func TestAdoptRecordedSwitch(t *testing.T) {
	dir := t.TempDir()
	root := &diskQueue{dir: dir}
	idx := wire.Index{Name: "sales_ch", SQL: "SELECT 1", Schema: "dwh", Table: "sales_ch"}
	id := indexID(idx)
	const old, nu = "2b37711f4aa844ccad67d810b81f4df8", "d45e0da9936a4da9b56f049513cf534f"
	if err := root.PutMark(wire.StreamCurrentMark, wire.StreamCurrent{UUID: nu}); err != nil {
		t.Fatal(err)
	}
	sub, _ := root.Sub(nu)
	ss := sub.(SubStreamer)
	if err := ss.PutMark(VersionSwitchedMark, versionSwitched{UUID: nu, GTID: "0-1-338", Seq: 21}); err != nil {
		t.Fatal(err)
	}
	if err := ss.PutMark(VersionAbandonedMark, versionAbandoned{UUID: nu, Reason: "interrupted"}); err != nil {
		t.Fatal(err)
	}
	a := &applier{tr: root, cfg: wire.Config{Indexes: []wire.Index{idx}}}
	done := wire.Applied{Seq: 22, GTID: "0-1-338", Stream: old,
		ReloadRequired: map[string]string{"sales_ch": "version " + nu + " interrupted"},
		Versions:       map[string]*wire.IndexVersions{"dwh.sales_ch": {Schema: "dwh", Table: "sales_ch", Current: &wire.IndexVersion{UUID: old, Table: "sales_ch", Index: id}}}}
	applied := filepath.Join(dir, "applied.json")
	changed, err := a.adoptRecordedSwitch(&done, applied)
	if err != nil || !changed {
		t.Fatalf("%v %v", changed, err)
	}
	if done.Stream != nu || done.Seq != 21 || done.Versions["dwh.sales_ch"].Current.UUID != nu || len(done.ReloadRequired) != 0 {
		t.Fatalf("%+v %+v", done, done.Versions["dwh.sales_ch"].Current)
	}
	if hasMark(sub, VersionAbandonedMark) {
		t.Fatal("abandon mark kept")
	}
	back, err := readApplied(applied)
	if err != nil || back.Stream != nu {
		t.Fatalf("%v %+v", err, back)
	}
	// once recorded, nothing more to do
	if changed, err := a.adoptRecordedSwitch(&done, applied); err != nil || changed {
		t.Fatal("adopted twice")
	}
	// a building version the mark switched in is promoted, not dropped
	done2 := wire.Applied{Seq: 5, Stream: old, Versions: map[string]*wire.IndexVersions{"dwh.sales_ch": {Schema: "dwh", Table: "sales_ch",
		Current: &wire.IndexVersion{UUID: old, Table: "sales_ch", Index: id}, Building: &wire.IndexVersion{UUID: nu, Table: "sales_ch_" + nu, Index: id, Sub: true}}}}
	if changed, err := a.adoptRecordedSwitch(&done2, applied); err != nil || !changed {
		t.Fatal(err)
	}
	vs := done2.Versions["dwh.sales_ch"]
	if vs.Building != nil || vs.Current.UUID != nu || !strings.EqualFold(vs.Current.Table, "sales_ch") {
		t.Fatalf("%+v %+v", vs.Current, vs.Building)
	}
}

// A gap in the live stream (a checkpoint gone) is covered by a version loaded beside: recorded per
// index (done.Gaps, WARN0388) when every index of the reader has a version building; not covered
// when one has none (the error stays, a reload starts one). The status says waiting, then
// replaced by reload for wire.StreamGapHold.
func TestReplaceGapByVersion(t *testing.T) {
	dir := t.TempDir()
	q := &diskQueue{dir: dir, maxPending: 1 << 30}
	if _, err := publishTo(q, wire.Manifest{Seq: 3, GTID: "0-1-12"}, nil); err != nil {
		t.Fatal(err)
	}
	idx := wire.Index{Name: "sales_ch", SQL: "SELECT 1", Schema: "dwh", Table: "sales_ch"}
	a := &applier{tr: q, cfg: wire.Config{Indexes: []wire.Index{idx}}}
	applied := filepath.Join(dir, "applied.json")
	done := wire.Applied{Seq: 1, GTID: "0-1-10", Versions: map[string]*wire.IndexVersions{"dwh.sales_ch": {Schema: "dwh", Table: "sales_ch", Current: &wire.IndexVersion{UUID: uuidA, Index: indexID(idx)}}}}
	if covered, err := a.replaceGapByVersion(context.Background(), nil, &done, applied, 2); err != nil || covered {
		t.Fatalf("no version building: covered %v %v", covered, err)
	}
	const nu = "a0ceb21512b84be1af995013795854b9"
	done.Versions["dwh.sales_ch"].Building = &wire.IndexVersion{UUID: nu, Index: indexID(idx), Sub: true, Table: "sales_ch_" + nu}
	if covered, err := a.replaceGapByVersion(context.Background(), nil, &done, applied, 2); err != nil || !covered {
		t.Fatalf("a version building beside: covered %v %v", covered, err)
	}
	if g := done.Gaps["sales_ch"]; g.Seq != 2 || g.UUID != nu || g.Replaced != "" {
		t.Fatalf("gap %+v", g)
	}
	if back, _ := readApplied(applied); back.Gaps["sales_ch"].UUID != nu {
		t.Fatal("gap not recorded in the applied file")
	}
	now := time.Now()
	if n := streamGapNotes(done.Gaps, now); !strings.Contains(n["sales_ch"], "checkpoint 2") || !strings.Contains(n["sales_ch"], "replaced by reload") {
		t.Fatal(n)
	}
	g := done.Gaps["sales_ch"]
	g.Replaced, g.GTID = now.UTC().Format(time.RFC3339), "0-1-40"
	done.Gaps["sales_ch"] = g
	if n := streamGapNotes(done.Gaps, now); !strings.Contains(n["sales_ch"], "started from its GTID 0-1-40") {
		t.Fatal(n)
	}
	if n := streamGapNotes(done.Gaps, now.Add(wire.StreamGapHold+time.Minute)); len(n) != 0 {
		t.Fatal("kept past its hold", n)
	}
	// a version's own path is never covered this way
	va := &applier{tr: q, cfg: a.cfg, versionUUID: nu}
	if covered, _ := va.replaceGapByVersion(context.Background(), nil, &done, applied, 2); covered {
		t.Fatal("a version's path covered")
	}
}

// A source that refuses the feed's GTID (1236) lost its position: a new initial load, never a retry.
func TestSourceLostPosition(t *testing.T) {
	if !sourceLostPosition(&mysql.MyError{Code: 1236, Message: "not in the master's binlog"}) {
		t.Fatal("MyError 1236")
	}
	if !sourceLostPosition(fmt.Errorf("canal: %w", errors.New("ERROR 1236 (HY000): Error: connecting slave requested to start from GTID 1-1-5"))) {
		t.Fatal("wrapped text 1236")
	}
	if sourceLostPosition(errors.New("connection refused")) || sourceLostPosition(nil) {
		t.Fatal("other errors are retried")
	}
}

// An init whose first query has not sent a row says it waits for the source, with the seconds;
// once a row is read, or with no query in flight, it says nothing.
func TestInitWaitingForSourceQuery(t *testing.T) {
	ss := &selectSource{}
	j := &initJob{name: "sales_ch", src: ss, elem: wire.SchemaElement{Schema: "s", Table: "t"}}
	if w := j.progress().Waiting; w != "" {
		t.Fatalf("no query sent: %q", w)
	}
	ss.queryWait.Store(time.Now().Add(-75 * time.Second).UnixNano())
	if w := j.progress().Waiting; w != "waiting for the source query, 75 s" {
		t.Fatalf("%q", w)
	}
	j.rows.Add(1)
	if w := j.progress().Waiting; w != "" {
		t.Fatalf("rows read: %q", w)
	}
}

// The earliest partition value read beside the rows: until it is known each row goes to its own
// period, the lowest kept; the first period is the lower of the source's earliest value and the
// rows routed; then a row below it goes to the first partition, and a NULL waits for it.
func TestLazyInitSplit(t *testing.T) {
	e := wire.SchemaElement{Index: "i", Schema: "s", Table: "t", PartitionColumn: "d", PartitionPeriod: "day",
		Columns: []wire.Column{{Name: "id"}, {Name: "d"}}}
	s, err := newLazyInitSplit(e)
	if err != nil || s == nil {
		t.Fatal(err)
	}
	if got := s.ofRaw([][]byte{[]byte("1"), []byte("2024-03-05 10:00:00")}); got != "p20240305" {
		t.Fatal(got)
	}
	if got := s.ofRaw([][]byte{[]byte("2"), []byte("2024-03-02")}); got != "p20240302" {
		t.Fatal(got)
	}
	// the source's earliest value, read on a session of its own, is later than a row routed
	if from := s.resolve("2024-03-04"); from != "2024-03-02" || s.from != "2024-03-02" {
		t.Fatalf("from %q", from)
	}
	if got := s.ofRaw([][]byte{[]byte("3"), []byte("2024-03-01")}); got != "p20240302" {
		t.Fatalf("a row below the first period: %s", got)
	}
	if got := s.ofRaw([][]byte{[]byte("4"), nil}); got != "p20240302" {
		t.Fatalf("a NULL: %s", got)
	}
	// the source's earliest value lower than every row routed
	s2, _ := newLazyInitSplit(e)
	s2.ofRaw([][]byte{[]byte("1"), []byte("2024-03-05")})
	if from := s2.resolve("2023-12-31 23:00:00"); from != "2023-12-31 23:00:00" || s2.first != s2.p.start(s2.p.firstValue(from, time.Now().UTC())) {
		t.Fatalf("from %q", from)
	}
}

// No earliest value at all (its reader makes the lower partitions): each row goes to its own
// period, the NULL rows held from part to part and sent with the init-end to the lowest period.
func TestUnboundedInitSplit(t *testing.T) {
	e := wire.SchemaElement{Index: "i", Schema: "s", Table: "t", PartitionColumn: "d", PartitionPeriod: "day",
		Columns: []wire.Column{{Name: "id"}, {Name: "d", Nullable: true}}}
	s, _ := newLazyInitSplit(e)
	s.unbounded = true
	if got := s.ofRaw([][]byte{[]byte("1"), []byte("2024-03-05")}); got != "p20240305" {
		t.Fatal(got)
	}
	if got := s.ofRaw([][]byte{[]byte("2"), nil}); got != initNullPart {
		t.Fatalf("a NULL is held: %q", got)
	}
	s.ofRaw([][]byte{[]byte("3"), []byte("2023-01-02")})
	if got := s.lowest(); got != "p20230102" {
		t.Fatal(got)
	}
}
