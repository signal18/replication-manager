// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/go-mysql-org/go-mysql/schema"
	"github.com/go-sql-driver/mysql"
	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/utils/dbhelper"
)

func day(s string) time.Time {
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		panic(err)
	}
	return t
}

// d is the ordinal of a date.
func d(s string) int64 { return dayOrdinal(day(s)) }

// The periods: a day, an ISO week from Monday, a calendar month, a year; each partition named by
// its start, bounded by the next start; older values and NULL go to the first partition.
func TestPartitionPeriods(t *testing.T) {
	for _, c := range []struct{ period, value, start, next string }{
		{"day", "2026-11-28", "2026-11-28", "2026-11-29"},
		{"week", "2026-11-28", "2026-11-23", "2026-11-30"}, // a Saturday: its Monday
		{"week", "2026-11-23", "2026-11-23", "2026-11-30"},
		{"month", "2026-12-31", "2026-12-01", "2027-01-01"},
		{"year", "2026-11-28", "2026-01-01", "2027-01-01"},
	} {
		p := &partitioning{column: "ts", period: c.period, ahead: 3}
		s := p.start(d(c.value))
		if p.literal(s) != c.start || p.literal(p.next(s)) != c.next {
			t.Fatalf("%s of %s: %s, next %s", c.period, c.value, p.literal(s), p.literal(p.next(s)))
		}
	}
	p := &partitioning{column: "ts", period: "month", ahead: 2}
	parts, err := p.plan(d("2026-09-15"), p.horizon(day("2026-11-28"), 0))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, x := range parts {
		got = append(got, x.Name+"<"+x.LessThan)
	}
	if want := "p20260901<2026-10-01 p20261001<2026-11-01 p20261101<2026-12-01 p20261201<2027-01-01 p20270101<2027-02-01"; strings.Join(got, " ") != want {
		t.Fatalf("plan %s", strings.Join(got, " "))
	}
	first := d("2026-09-01")
	for v, want := range map[string]string{"2026-11-28 10:11:12.5": "p20261101", "2020-01-01": "p20260901", "0000-00-00 00:00:00": "p20260901"} {
		if r := p.route([]byte(v), first); r != want {
			t.Fatalf("route %s: %s", v, r)
		}
	}
	if r := p.route(nil, first); r != "p20260901" {
		t.Fatalf("NULL: %s", r)
	}
	if s, ok := p.startOf("p20261101"); !ok || s != d("2026-11-01") {
		t.Fatal("startOf")
	}
	if _, ok := p.startOf("pmax"); ok {
		t.Fatal("pmax is not one of the CDC's")
	}
	// bounded: a daily plan of 30 years is refused, never 10000 partitions
	dd := &partitioning{column: "ts", period: "day", ahead: 3}
	if _, err := dd.plan(d("1996-01-01"), d("2026-11-28")); err == nil {
		t.Fatal("a plan past maxPartitions must be refused")
	}
	for _, bad := range []wire.Index{{Name: "i", PartitionColumn: "ts"}, {Name: "i", PartitionPeriod: "day"}, {Name: "i", PartitionColumn: "ts", PartitionPeriod: "decade"},
		{Name: "i", PartitionColumn: "id", PartitionPeriod: "100M"}, {Name: "i", PartitionColumn: "id", PartitionPeriod: "3M"}, {Name: "i", PartitionColumn: "id", PartitionPeriod: "M"},
		{Name: "i", PartitionColumn: "id", PartitionPeriod: "10M", PartitionPurgeAfterDays: 30}} {
		if _, err := newPartitioning(bad); err == nil {
			t.Fatalf("%+v must be refused", bad)
		}
	}
	if p, _ := newPartitioning(wire.Index{Name: "i", PartitionColumn: "ts", PartitionPeriod: "Week"}); p == nil || p.ahead != defaultPartitionsAhead || p.period != "week" || p.integer() {
		t.Fatalf("%+v", p)
	}
	for period, step := range map[string]int64{"1M": 1000000, "2M": 2000000, "5m": 5000000, "10M": 10000000, "20M": 20000000, "50M": 50000000} {
		if p, err := newPartitioning(wire.Index{Name: "i", PartitionColumn: "id", PartitionPeriod: period}); err != nil || p.step != step {
			t.Fatalf("%s: %+v %v", period, p, err)
		}
	}
	// the column's type goes with the period
	tp := &partitioning{period: "month"}
	ip := &partitioning{period: "10m", step: 10000000}
	for typ, want := range map[string][2]bool{"datetime": {true, false}, "timestamp": {true, false}, "int": {false, true}, "bigint": {false, true}, "smallint": {false, false}, "tinyint": {false, false}, "varchar": {false, false}} {
		if (tp.takes(typ) == "") != want[0] || (ip.takes(typ) == "") != want[1] {
			t.Fatalf("%s: time %q, ids %q", typ, tp.takes(typ), ip.takes(typ))
		}
	}
}

// An id range: partitions of <n>M ids named by their start on 14 digits, the first one taking
// every lower value, partitions_ahead steps after the highest id written.
func TestPartitionIDRange(t *testing.T) {
	p, err := newPartitioning(wire.Index{Name: "i", PartitionColumn: "id", PartitionPeriod: "10M", PartitionsAhead: 2})
	if err != nil {
		t.Fatal(err)
	}
	if p.name(10000000) != "p00000010000000" || p.start(19999999) != 10000000 || p.next(10000000) != 20000000 || p.literal(20000000) != "20000000" {
		t.Fatal(p.name(10000000), p.start(19999999))
	}
	if s, ok := p.startOf("p00000010000000"); !ok || s != 10000000 {
		t.Fatal(s, ok)
	}
	if _, ok := p.startOf("p20261101"); ok {
		t.Fatal("a date name is not an id range's")
	}
	parts, err := p.plan(1, p.horizon(time.Time{}, 25000000))
	if err != nil || len(parts) != 5 || parts[0].Name != "p00000000000000" || parts[0].LessThan != "10000000" || parts[4].Name != "p00000040000000" {
		t.Fatal(parts, err)
	}
	if r := p.route([]byte("35000001"), 0); r != "p00000030000000" {
		t.Fatal(r)
	}
	if r := p.route([]byte("-5"), 0); r != "p00000000000000" {
		t.Fatal(r)
	}
	_, conn, mock := mockConn(t)
	pt := &partitionedTable{p: p, schema: "app", table: "events", pos: 0, first: 0, last: 40000000}
	// no row written: an id range does not move
	if q, err := pt.ensure(context.Background(), conn, time.Now(), 0, false); err != nil || q != "" {
		t.Fatal(q, err)
	}
	// id 41000000 written: 2 steps after its own
	mock.ExpectExec(regexp.QuoteMeta("ALTER TABLE `app`.`events` ADD PARTITION (PARTITION `p00000050000000` VALUES LESS THAN (60000000), PARTITION `p00000060000000` VALUES LESS THAN (70000000))")).
		WillReturnResult(sqlmock.NewResult(0, 0))
	top, ok := pt.latest([]byte("41000000\tx\n12\ty\n"))
	if _, err := pt.ensure(context.Background(), conn, time.Now(), top, ok); err != nil || pt.last != 60000000 {
		t.Fatal(err, pt.last)
	}
	// the same ids written again: no partition added (it added ahead more at each checkpoint,
	// counting from the last partition made instead of the highest id written)
	for i := 0; i < 3; i++ {
		top, ok = pt.latest([]byte("41000500\tx\n"))
		if q, err := pt.ensure(context.Background(), conn, time.Now(), top, ok); err != nil || q != "" || pt.last != 60000000 {
			t.Fatal(q, err, pt.last)
		}
	}
	// no purge on an id range
	if q, dropped, err := pt.purge(context.Background(), conn, time.Now()); err != nil || q != "" || dropped != nil {
		t.Fatal(q, dropped, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func mockConn(t *testing.T) (*sqlx.DB, *sqlx.Conn, sqlmock.Sqlmock) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	x := sqlx.NewDb(db, "mysql")
	conn, err := x.Connx(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return x, conn, mock
}

// The partitions ahead are created before they are needed: up to the horizon, and up to the
// latest value about to be written; at most maxPartitionsAdded at once.
func TestPartitionsCreatedAhead(t *testing.T) {
	_, conn, mock := mockConn(t)
	p := &partitioning{column: "ts", period: "day", ahead: 2}
	pt := &partitionedTable{p: p, schema: "logs_p", table: "access", pos: 1, first: d("2026-11-20"), last: d("2026-11-28")}
	now := day("2026-11-28").Add(10 * time.Hour)
	mock.ExpectExec(regexp.QuoteMeta("ALTER TABLE `logs_p`.`access` ADD PARTITION (PARTITION `p20261129` VALUES LESS THAN ('2026-11-30'), PARTITION `p20261130` VALUES LESS THAN ('2026-12-01'))")).
		WillReturnResult(sqlmock.NewResult(0, 0))
	if _, err := pt.ensure(context.Background(), conn, now, 0, false); err != nil {
		t.Fatal(err)
	}
	if pt.last != d("2026-11-30") {
		t.Fatalf("last %s", p.literal(pt.last))
	}
	// nothing to add: no statement
	if _, err := pt.ensure(context.Background(), conn, now, d("2026-11-29"), true); err != nil {
		t.Fatal(err)
	}
	// a row of 2026-12-02: its partition first
	mock.ExpectExec(regexp.QuoteMeta("ALTER TABLE `logs_p`.`access` ADD PARTITION (PARTITION `p20261201` VALUES LESS THAN ('2026-12-02'), PARTITION `p20261202` VALUES LESS THAN ('2026-12-03'))")).
		WillReturnResult(sqlmock.NewResult(0, 0))
	top, ok := pt.latest([]byte("1\t2026-12-02 01:00:00\n2\t2026-11-01 00:00:00\n"))
	if _, err := pt.ensure(context.Background(), conn, now, top, ok); err != nil {
		t.Fatal(err)
	}
	// a TIMESTAMP column: bounds by UNIX_TIMESTAMP
	pt.unixTimestamp = true
	mock.ExpectExec(regexp.QuoteMeta("ADD PARTITION (PARTITION `p20261203` VALUES LESS THAN (UNIX_TIMESTAMP('2026-12-04')))")).WillReturnResult(sqlmock.NewResult(0, 0))
	if _, err := pt.ensure(context.Background(), conn, now, d("2026-12-03"), true); err != nil {
		t.Fatal(err)
	}
	// a value years ahead: refused, nothing added
	if _, err := pt.ensure(context.Background(), conn, now, d("2030-01-01"), true); err == nil {
		t.Fatal("a value years ahead must be refused")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// The pool: every partition's job runs once, never more than threads at a time, a failed
// partition reported by name without stopping the others, each under its deadline.
func TestRunPartitions(t *testing.T) {
	var running, peak atomic.Int32
	var mu sync.Mutex
	ran := map[string]int{}
	jobs := map[string]func(context.Context) error{}
	for i := 0; i < 12; i++ {
		name := fmt.Sprintf("p%02d", i)
		jobs[name] = func(ctx context.Context) error {
			n := running.Add(1)
			defer running.Add(-1)
			for {
				p := peak.Load()
				if n <= p || peak.CompareAndSwap(p, n) {
					break
				}
			}
			mu.Lock()
			ran[name]++
			mu.Unlock()
			time.Sleep(10 * time.Millisecond)
			if name == "p03" {
				return errors.New("boom")
			}
			if name == "p07" {
				<-ctx.Done() // past its deadline
				return ctx.Err()
			}
			return nil
		}
	}
	errs := runPartitions(context.Background(), 3, 200*time.Millisecond, jobs)
	if peak.Load() > 3 {
		t.Fatalf("%d workers at once for 3 threads", peak.Load())
	}
	for n, c := range ran {
		if c != 1 {
			t.Fatalf("%s ran %d times", n, c)
		}
	}
	if len(ran) != 12 || len(errs) != 2 || errs["p03"] == nil || !errors.Is(errs["p07"], context.DeadlineExceeded) {
		t.Fatalf("ran %d, errors %v", len(ran), errs)
	}
	if msg := partitionErrors(errs).Error(); !strings.HasPrefix(msg, "partition p03: boom; partition p07:") {
		t.Fatal(msg)
	}
	if threadsOf(0) != defaultThreads || threadsOf(1000) != maxThreads {
		t.Fatal("threads bounds")
	}
}

// fakeSource is a row stream of n rows (id, ts).
type fakeSource struct {
	n    int
	gtid string
}

func (f *fakeSource) open(context.Context) (string, string, error) { return f.gtid, "2026-01-05", nil }
func (f *fakeSource) close()                                       {}
func (f *fakeSource) each(_ context.Context, fn func([]interface{}) error) error {
	for i := 1; i <= f.n; i++ {
		if err := fn([]interface{}{[]byte(fmt.Sprint(i)), []byte("2026-01-05 00:00:00")}); err != nil {
			return err
		}
	}
	return nil
}

// The init through the transport: its -schema element first (the GTID, the earliest value),
// then its parts, cut by bytes (their rows' encoded size, never a row count), each its rows only
// with the key columns' places (no keys file), the last one marked.
func TestRunInitStream(t *testing.T) {
	const n = 1005
	j := &initJob{key: "k", keyPos: []int{0, 1}, src: &fakeSource{n: n, gtid: "0-1-42"}, partBytes: 4096,
		elem: wire.SchemaElement{Index: "logs@1", Schema: "logs_p", Table: "access", Columns: []wire.Column{{Name: "id"}, {Name: "ts"}}, Key: []string{"id", "ts"}, DeleteKey: []string{"id", "ts"}}}
	var got []wire.Manifest
	var files []map[string][]byte
	gtid, err := runInit(context.Background(), j, func(string) error { return nil }, func(m wire.Manifest, f map[string][]byte) error {
		got, files = append(got, m), append(files, f)
		return nil
	})
	if err != nil || gtid != "0-1-42" {
		t.Fatal(gtid, err)
	}
	if len(got) < 3 || got[0].Schema == nil || got[0].Schema.GTID != "0-1-42" || got[0].Schema.PartitionFrom != "2026-01-05" {
		t.Fatalf("%d elements, first %+v", len(got), got[0])
	}
	var rows int64
	for i, m := range got[1:] {
		tf := m.Tables[0]
		data := files[i+1][tf.Inserts]
		last := i == len(got)-2
		if m.Init == nil || m.Init.Last != last || tf.Deletes != "" || tf.DeleteRows != 0 || len(files[i+1]) != 1 || !slices.Equal(tf.KeyPositions, []int{0, 1}) {
			t.Fatalf("part %d %+v %+v", i+1, m.Init, tf)
		}
		// cut at its bytes: at least the target, less than the target and one more row
		if !last && (len(data) < 4096 || len(data) > 4096+64) {
			t.Fatalf("part %d of %d bytes", i+1, len(data))
		}
		if int64(bytes.Count(data, []byte{'\n'})) != tf.InsertRows {
			t.Fatalf("part %d: %d rows said", i+1, tf.InsertRows)
		}
		rows += tf.InsertRows
	}
	if rows != n || got[len(got)-1].Init.Rows != n {
		t.Fatalf("%d rows published, the init-end says %d", rows, got[len(got)-1].Init.Rows)
	}
	// its progress: every row read counted, the job's index and destination table named
	j.name, j.estimate = "logs", 1000
	if p := j.progress(); p.Rows != n || p.Index != "logs" || p.Table != "logs_p.access" || p.Estimate != 1000 {
		t.Fatalf("progress %+v", p)
	}
	// the keys of a delete pass, taken from a part's rows by their places
	first := got[1].Tables[0]
	keys, err := keysOfRows(files[1][first.Inserts], first.KeyPositions)
	if err != nil || string(keys) != string(files[1][first.Inserts]) || !strings.HasPrefix(string(keys), "1\t2026-01-05 00:00:00\n") {
		t.Fatalf("keys %q %v", keys, err)
	}
	if _, err := keysOfRows([]byte("1\t2\n"), nil); err == nil {
		t.Fatal("a part without key positions gives no keys")
	}
	if k, err := keysOfRows([]byte("1\tx\t\\N\n2\ty\tz\n"), []int{2, 0}); err != nil || string(k) != "\\N\t1\nz\t2\n" {
		t.Fatalf("keys %q %v", k, err)
	}
	// a backup older than the feed's position: refused before anything is published
	got = nil
	j.src = &fakeSource{n: 1, gtid: "0-1-10"}
	before := func(g string) error {
		if ok, _ := gtidContains(g, "0-1-20"); !ok {
			return errors.New("older")
		}
		return nil
	}
	if _, err := runInit(context.Background(), j, before, func(m wire.Manifest, _ map[string][]byte) error { got = append(got, m); return nil }); err == nil || len(got) != 0 {
		t.Fatalf("err %v, %d published", err, len(got))
	}
	// an empty table: the -schema element and one empty last part
	got = nil
	j.src = &fakeSource{n: 0, gtid: "0-1-10"}
	if _, err := runInit(context.Background(), j, func(string) error { return nil }, func(m wire.Manifest, _ map[string][]byte) error { got = append(got, m); return nil }); err != nil || len(got) != 2 || !got[1].Init.Last || len(got[1].Tables) != 0 {
		t.Fatalf("%v %+v", err, got)
	}
	// the size of a part: restore_batch_mb, else the default, at most maxInitPartMB; never rows
	defer func(mb int) { initPartMB = mb }(initPartMB)
	for _, c := range []struct{ mb, want int }{{0, defaultInitPartMB}, {256, 256}, {1 << 20, maxInitPartMB}} {
		initPartMB = c.mb
		if got := initPartBytes(); got != c.want<<20 {
			t.Fatalf("restore_batch_mb %d: %d bytes", c.mb, got)
		}
	}
	if (&initPart{n: 1 << 40}).full(1<<20) || !(&initPart{rows: make([]byte, 1<<20)}).full(1<<20) {
		t.Fatal("a part is cut by its bytes, never its rows")
	}
}

// The SELECT init: @@gtid_current_pos read before the snapshot opens, the earliest partition
// value inside it, then the table by ranges of its primary key.
func TestSelectSourceRanges(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectQuery(regexp.QuoteMeta("SELECT @@gtid_current_pos")).WillReturnRows(sqlmock.NewRows([]string{"g"}).AddRow("0-1-77"))
	mock.ExpectExec("SET SESSION TRANSACTION ISOLATION LEVEL REPEATABLE READ").WillReturnResult(sqlmock.NewResult(0, 0)) // one snapshot whatever the server's default
	mock.ExpectExec("START TRANSACTION WITH CONSISTENT SNAPSHOT").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT MIN(`ts`) FROM `logs`.`access`")).WillReturnRows(sqlmock.NewRows([]string{"m"}).AddRow("2026-01-05 00:00:00"))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT `id`, `ts` FROM `logs`.`access` ORDER BY `id` LIMIT 2")).
		WillReturnRows(sqlmock.NewRows([]string{"id", "ts"}).AddRow("1", "2026-01-05").AddRow("2", nil))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT `id`, `ts` FROM `logs`.`access` WHERE (`id` > ?) ORDER BY `id` LIMIT 2")).WithArgs([]byte("2")).
		WillReturnRows(sqlmock.NewRows([]string{"id", "ts"}).AddRow("3", "2026-02-01"))
	mock.ExpectExec("ROLLBACK").WillReturnResult(sqlmock.NewResult(0, 0))
	s := &selectSource{db: sqlx.NewDb(db, "mysql"), schema: "logs", table: "access", cols: []string{"id", "ts"}, key: []string{"id"}, step: 2, partColumn: "ts"}
	// the earliest value is read beside the rows (earliest), never by open before them
	gtid, from, err := s.open(context.Background())
	if err != nil || gtid != "0-1-77" || from != "" {
		t.Fatal(gtid, from, err)
	}
	if from, err = s.earliest(context.Background()); err != nil || from != "2026-01-05 00:00:00" {
		t.Fatal(from, err)
	}
	var rows []string
	if err := s.each(context.Background(), func(r []interface{}) error {
		ts := "NULL"
		if r[1] != nil {
			ts = string(r[1].([]byte))
		}
		rows = append(rows, string(r[0].([]byte))+"/"+ts)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s.close()
	if strings.Join(rows, " ") != "1/2026-01-05 2/NULL 3/2026-02-01" {
		t.Fatal(rows)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// The split dump init: the backup's GTID from its metadata, the table's chunks in order
// (gzip or not), the earliest partition value from a first pass; another table's files and
// a row of another width refused.
func TestDumpSource(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string, gz bool) {
		f, err := os.Create(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if !gz {
			f.WriteString(content)
			return
		}
		w := gzip.NewWriter(f)
		w.Write([]byte(content))
		w.Close()
	}
	write("metadata", "[source]\nFile = mariadb-bin.000003\nPosition = 1234\nExecuted_Gtid_Set = 0-1-500\n", false)
	write("logs.access-schema.sql.gz", "CREATE TABLE `access` (`id` int, `ts` datetime, `msg` text);\n", true)
	write("logs.access.00000.sql.gz", "/*!40101 SET NAMES binary*/;\nINSERT INTO `access` VALUES\n(1,'2026-03-02 10:00:00','a\\tb'),\n(2,'2026-01-09 00:00:00',NULL);\n", true)
	write("logs.access.00001.sql", "INSERT INTO `access` VALUES (3,'2026-02-01 00:00:00','it''s');\n", false)
	write("logs.audit.00000.sql", "INSERT INTO `audit` VALUES (9,'2020-01-01 00:00:00','x');\n", false)
	s := &dumpSource{dir: dir, schema: "logs", table: "access", ncols: 3, partPos: 1, part: &partitioning{column: "ts", period: "day"}}
	gtid, from, err := s.open(context.Background())
	if err != nil || gtid != "0-1-500" || from != "2026-01-09" {
		t.Fatal(gtid, from, err)
	}
	var got []string
	if err := s.each(context.Background(), func(r []interface{}) error {
		msg := "NULL"
		if r[2] != nil {
			msg = string(r[2].([]byte))
		}
		got = append(got, string(r[0].([]byte))+"|"+msg)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, " ") != "1|a\tb 2|NULL 3|it's" {
		t.Fatalf("%q", got)
	}
	s.ncols = 4
	if err := s.each(context.Background(), func([]interface{}) error { return nil }); err == nil {
		t.Fatal("a row of another width must be refused")
	}
	// no GTID in the metadata: refused
	write("metadata", "[source]\nFile = mariadb-bin.000003\nPosition = 1234\n", false)
	if _, _, err := (&dumpSource{dir: dir, schema: "logs", table: "access", ncols: 3, partPos: -1}).open(context.Background()); err == nil {
		t.Fatal("a backup without GTID must be refused")
	}
}

// The start of a feed without a position: the configured start, else the oldest backup an
// init reads, else the source's current position.
func TestStartGTID(t *testing.T) {
	dirs := map[string]string{}
	for name, g := range map[string]string{"old": "0-1-100", "new": "0-1-300"} {
		d := t.TempDir()
		os.WriteFile(filepath.Join(d, "metadata"), []byte("File = b.1\nPosition = 4\nExecuted_Gtid_Set = "+g+"\n"), 0644)
		dirs[name] = d
	}
	jobs := []*initJob{{src: &dumpSource{dir: dirs["new"]}}, {src: &selectSource{}}, {src: &dumpSource{dir: dirs["old"]}}}
	if g, err := startGTID(context.Background(), nil, wire.Config{StartGTID: "0-1-5"}, jobs); err != nil || g != "0-1-5" {
		t.Fatal(g, err)
	}
	if g, err := startGTID(context.Background(), nil, wire.Config{}, jobs); err != nil || g != "0-1-100" {
		t.Fatal(g, err)
	}
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectQuery(regexp.QuoteMeta("SELECT @@gtid_current_pos")).WillReturnRows(sqlmock.NewRows([]string{"g"}).AddRow("0-1-900"))
	if g, err := startGTID(context.Background(), sqlx.NewDb(db, "mysql"), wire.Config{}, jobs[1:2]); err != nil || g != "0-1-900" {
		t.Fatal(g, err)
	}
	for _, c := range []struct {
		b, p string
		want bool
	}{{"1-11-1708965", "1-11-1708965,3058267966-15-52", true}, {"1-11-100", "1-11-101", false}, {"1-11-100,2-11-5", "2-11-6", false}, {"1-11-100", "1-11-99", true}, {"", "1-11-5", false}, {"2-11-5", "1-11-5", false}} {
		if got, err := coversKnownDomains(c.b, c.p); err != nil || got != c.want {
			t.Fatalf("backup %s covers %s: %v %v", c.b, c.p, got, err)
		}
	}
	for _, c := range []struct {
		a, b string
		want bool
	}{{"0-1-10", "0-1-9", true}, {"0-1-10", "0-1-10", true}, {"0-1-10", "0-1-11", false}, {"0-1-10,1-1-5", "1-1-6", false}, {"0-1-10", "", true}} {
		if got, err := gtidContains(c.a, c.b); err != nil || got != c.want {
			t.Fatalf("%s contains %s: %v %v", c.a, c.b, got, err)
		}
	}
}

// The delta of a table-mode source table: nothing before its init is done (the init holds
// it), nothing within the init's GTID, then routed to its destination; a table of the rules
// stays; a paused index gets nothing.
func TestRouteDelta(t *testing.T) {
	cfg := wire.Config{Rules: wire.RulesOf([]string{"app.users"}), Indexes: []wire.Index{{Name: "logs", Mode: "table", Tables: []string{"logs.access", "app.users"}, Schema: "logs_p"}}}
	copies, err := copyDests(cfg)
	if err != nil {
		t.Fatal(err)
	}
	a := &applier{cfg: cfg, copies: copies}
	m := wire.Manifest{GTID: "0-1-50", Tables: []wire.TableFiles{{Schema: "logs", Table: "access"}, {Schema: "app", Table: "users"}}}
	names := func(ts []wire.TableFiles) string {
		var out []string
		for _, t := range ts {
			out = append(out, t.Schema+"."+t.Table)
		}
		return strings.Join(out, " ")
	}
	done := &wire.Applied{}
	if got := names(a.routeDelta(m, done)); got != "app.users" {
		t.Fatal("before the init:", got)
	}
	done.Inits = map[string]string{copies[0].initKey(): "0-1-60", copies[1].initKey(): "0-1-40"}
	if got := names(a.routeDelta(m, done)); got != "app.users logs_p.users" {
		t.Fatal("within the init of access:", got)
	}
	m.GTID = "0-1-61"
	if got := names(a.routeDelta(m, done)); got != "logs_p.access app.users logs_p.users" {
		t.Fatal("after the init:", got)
	}
	done.Paused = map[string]string{copies[0].id: "a DDL"}
	if got := names(a.routeDelta(m, done)); got != "app.users" {
		t.Fatal("paused:", got)
	}
	for _, bad := range []wire.Index{
		{Name: "x", Mode: "table", Tables: []string{"logs.access"}, Schema: "logs"},
		{Name: "x", Mode: "table", Tables: []string{"access"}, Schema: "p"},
		{Name: "x", Mode: "table", Tables: []string{"a.t", "b.t"}, Schema: "p"},
		{Name: "x", Mode: "table", Tables: []string{"a.t", "b.u"}, Schema: "p", Table: "one"},
	} {
		if _, err := copyDests(wire.Config{Indexes: []wire.Index{bad}}); err == nil {
			t.Fatalf("%+v must be refused", bad)
		}
	}
}

// The rows of an init part split by partition, each row with its key line.
func TestSplitByPartition(t *testing.T) {
	pt := &partitionedTable{p: &partitioning{column: "ts", period: "month"}, pos: 1, first: d("2026-01-01")}
	rows := []byte("1\t2026-01-05 00:00:00\n2\t2026-02-01 00:00:00\n3\t\\N\n4\t2026-02-28 23:59:59\n")
	keys := []byte("1\t2026-01-05 00:00:00\n2\t2026-02-01 00:00:00\n3\t\\N\n4\t2026-02-28 23:59:59\n")
	g, _ := splitByPartition(rows, keys, pt, day("2026-03-01"))
	if len(g) != 2 || g["p20260101"].n != 2 || g["p20260201"].n != 2 || string(g["p20260201"].keys) != "2\t2026-02-01 00:00:00\n4\t2026-02-28 23:59:59\n" {
		t.Fatalf("%+v", g)
	}
	if one, _ := splitByPartition(rows, keys, nil, day("2026-03-01")); len(one) != 1 || one[""].n != 4 {
		t.Fatalf("%+v", one)
	}
}

// The table mode refuses what it cannot carry and keys a partitioned copy by its primary key
// and the partition column.
func TestTableCopyCheck(t *testing.T) {
	col := func(name, typ string, null bool) dbhelper.TableColumn {
		return dbhelper.TableColumn{Name: name, DataType: typ, ColumnType: typ, Nullable: null}
	}
	base := func() *tableCopy {
		return &tableCopy{copyDest: copyDest{idx: wire.Index{Name: "logs"}, srcSchema: "logs", srcTable: "access"}, pk: []string{"id"},
			columns: []dbhelper.TableColumn{col("id", "bigint", false), col("ts", "datetime", false), col("msg", "text", true)}}
	}
	tc := base()
	tc.part = &partitioning{column: "TS", period: "day", ahead: 3}
	if err := tc.check(); err != nil || strings.Join(tc.key, ",") != "id,ts" {
		t.Fatal(tc.key, err)
	}
	if tc := base(); tc.check() != nil || strings.Join(tc.key, ",") != "id" {
		t.Fatal("unpartitioned key", tc.key)
	}
	for name, mut := range map[string]func(*tableCopy){
		"no key":         func(c *tableCopy) { c.pk = nil },
		"bit":            func(c *tableCopy) { c.columns = append(c.columns, col("b", "bit", true)) },
		"generated":      func(c *tableCopy) { c.columns[2].GenerationExp = sql.NullString{String: "x+1", Valid: true} },
		"missing column": func(c *tableCopy) { c.part = &partitioning{column: "nope", period: "day"} },
		"not a time":     func(c *tableCopy) { c.part = &partitioning{column: "msg", period: "day"} },
		"nullable":       func(c *tableCopy) { c.columns[1].Nullable = true; c.part = &partitioning{column: "ts", period: "day"} },
	} {
		c := base()
		mut(c)
		if err := c.check(); err == nil {
			t.Fatalf("%s must be refused", name)
		}
	}
	// the capture keys the copy's rows by the destination's key
	st := &schema.Table{Schema: "logs", Name: "access", Columns: []schema.TableColumn{{Name: "id"}, {Name: "ts"}, {Name: "msg"}}, PKColumns: []int{0}}
	if k := copyKey(st, []string{"id", "ts"}, []int{0}); len(k) != 2 || k[1] != 1 {
		t.Fatal(k)
	}
	if k := copyKey(st, []string{"id", "gone"}, []int{0}); len(k) != 1 {
		t.Fatal(k)
	}
}

// The transport: a checkpoint written as a stream is read back whole, listed in order,
// freed when acknowledged; an aborted one is never seen.
func TestDiskQueueTransport(t *testing.T) {
	q := &diskQueue{dir: t.TempDir(), maxPending: mbBytes(0)}
	e := wire.SchemaElement{Name: "logs-schema", Schema: "logs_p", Table: "access"}
	if err := publish(q, wire.Manifest{Seq: 2, GTID: "0-1-1", Schema: &e}, nil); err != nil {
		t.Fatal(err)
	}
	if err := publish(q, wire.Manifest{Seq: 3, GTID: "0-1-2", Tables: []wire.TableFiles{{Schema: "a", Table: "b", Inserts: "i"}}}, map[string][]byte{"i": []byte("1\n")}); err != nil {
		t.Fatal(err)
	}
	w, err := q.Create(4)
	if err != nil {
		t.Fatal(err)
	}
	w.Write([]byte("half"))
	w.Abort()
	if p := q.Pending(0); len(p) != 2 || p[0] != 2 || p[1] != 3 {
		t.Fatal(p)
	}
	m, _, err := readSeq(q, 2)
	if err != nil || m.Schema == nil || m.Schema.Name != "logs-schema" {
		t.Fatal(m, err)
	}
	m, files, err := readSeq(q, 3)
	if err != nil || string(files["i"]) != "1\n" {
		t.Fatal(m, err)
	}
	q.Ack(2)
	if p := q.Pending(0); len(p) != 1 || q.PendingBytes() == 0 {
		t.Fatal(p)
	}
	q.Clear()
	if q.PendingBytes() != 0 {
		t.Fatal("cleared")
	}
}

// The rows of a checkpoint written by INSERTs (no LOAD DATA LOCAL): an empty text stays an
// empty text, \N a NULL, a tab and a newline kept; batches bounded.
func TestApplyDeleteThenInsert(t *testing.T) {
	_, conn, mock := mockConn(t)
	rows := wire.EncodeTSV(nil, []interface{}{"1", "", nil})
	rows = wire.EncodeTSV(rows, []interface{}{"2", "a\tb\nc", "x"})
	keys := wire.EncodeTSV(nil, []interface{}{"1"})
	keys = wire.EncodeTSV(keys, []interface{}{"2"})
	mock.ExpectExec(regexp.QuoteMeta("DELETE FROM `d`.`t` WHERE")).WillReturnResult(sqlmock.NewResult(0, 2))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO `d`.`t` VALUES (?,?,?),(?,?,?)")).
		WithArgs([]byte("1"), []byte(""), nil, []byte("2"), []byte("a\tb\nc"), []byte("x")).WillReturnResult(sqlmock.NewResult(0, 2))
	tf := wire.TableFiles{Schema: "d", Table: "t", KeyColumns: []string{"id"}, Deletes: "d", Inserts: "i"}
	if q, err := ApplyDeleteThenInsert(context.Background(), conn, "d", "t", tf, map[string][]byte{"d": keys, "i": rows}, nil); err != nil {
		t.Fatal(q, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// One source table copied by two indexes (two destinations, one by SELECT, one from a
// backup): its delta goes to each destination once that one's init is done; the capture keys
// its rows by the primary key and the partition column of every copy.
func TestTwoCopiesOfOneTable(t *testing.T) {
	cfg := wire.Config{Indexes: []wire.Index{
		{Name: "sel", Mode: "table", Tables: []string{"logs.access"}, Schema: "logs_sel", PartitionColumn: "ts", PartitionPeriod: "week"},
		{Name: "bak", Mode: "table", Tables: []string{"logs.access"}, Schema: "logs_bak", Init: "backup", PartitionColumn: "day", PartitionPeriod: "month"},
	}}
	copies, err := copyDests(cfg)
	if err != nil || len(copies) != 2 {
		t.Fatal(copies, err)
	}
	a := &applier{cfg: cfg, copies: copies}
	m := wire.Manifest{GTID: "0-1-9", Tables: []wire.TableFiles{{Schema: "logs", Table: "access"}}}
	done := &wire.Applied{Inits: map[string]string{copies[1].initKey(): "0-1-5"}}
	if got := a.routeDelta(m, done); len(got) != 1 || got[0].Schema != "logs_bak" {
		t.Fatal(got)
	}
	done.Inits[copies[0].initKey()] = "0-1-5"
	if got := a.routeDelta(m, done); len(got) != 2 || got[0].Schema != "logs_sel" || got[1].Schema != "logs_bak" {
		t.Fatal(got)
	}
	c := &capture{copies: map[string][]*tableCopy{"logs.access": {{key: []string{"id", "ts"}}, {key: []string{"id", "day"}}}}}
	if k := c.copyKeyNames("logs", "access"); strings.Join(k, ",") != "id,ts,day" {
		t.Fatal(k)
	}
}

// An index partitioned: the partition column joins the destination's key (the -schema
// element's PRIMARY KEY, the delete key); a NULL-able column or an expression is refused.
func TestIndexPartitionKey(t *testing.T) {
	saved := columnsOfTable
	defer func() { columnsOfTable = saved }()
	columnsOfTable = func(_ context.Context, _ *sqlx.DB, schema, table string) ([]dbhelper.TableColumn, error) {
		return []dbhelper.TableColumn{{Name: "o_id", ColumnType: "int(11)"}, {Name: "o_entry_d", DataType: "datetime", ColumnType: "datetime"}, {Name: "o_note", DataType: "datetime", ColumnType: "datetime", Nullable: true}}, nil
	}
	meta := func() *indexMeta {
		return &indexMeta{idx: wire.Index{Name: "o", Schema: "dn", Table: "o"}, key: []string{"o_id"}, keyPos: []int{0}, columns: []string{"o_id", "o_entry_d", "o_note", "x"},
			fields: []field{{name: "o_id", schema: "s", orgTable: "orders", orgName: "o_id"}, {name: "o_entry_d", schema: "s", orgTable: "orders", orgName: "o_entry_d"},
				{name: "o_note", schema: "s", orgTable: "orders", orgName: "o_note"}, {name: "x", typ: 8}},
			tables: []sourceTable{{schema: "s", table: "orders", pk: []string{"o_id"}, cols: []string{"o_id"}}}}
	}
	m := meta()
	m.part = &partitioning{column: "o_entry_d", period: "month", ahead: 3}
	if err := m.addPartitionKey(context.Background(), nil); err != nil || strings.Join(m.key, ",") != "o_id,o_entry_d" || len(m.keyPos) != 2 || m.keyPos[1] != 1 {
		t.Fatal(m.key, m.keyPos, err)
	}
	e, err := indexSchemaElement(context.Background(), nil, m)
	if err != nil || strings.Join(e.Key, ",") != "o_id,o_entry_d" || strings.Join(e.DeleteKey, ",") != "o_id,o_entry_d" || e.Columns[1].Nullable || !e.Columns[2].Nullable {
		t.Fatalf("%+v %v", e, err)
	}
	for _, col := range []string{"o_note", "x", "nope"} {
		m := meta()
		m.part = &partitioning{column: col, period: "month"}
		if err := m.addPartitionKey(context.Background(), nil); err == nil {
			t.Fatalf("partition column %s must be refused", col)
		}
	}
}

// A source table without a primary key, keyed by a unique key of NOT NULL columns: canal knows
// only a PRIMARY, the capture finds its rows by the resolved key.
func TestRowKeyWithoutPrimaryKey(t *testing.T) {
	tb := &schema.Table{Schema: "logs", Name: "audit", Columns: []schema.TableColumn{{Name: "a"}, {Name: "uid"}, {Name: "seq"}}}
	c := &capture{rowKeys: map[string][]string{"logs.audit": {"uid", "seq"}}}
	c.rowKey(tb)
	if len(tb.PKColumns) != 2 || tb.PKColumns[0] != 1 || tb.PKColumns[1] != 2 {
		t.Fatal(tb.PKColumns)
	}
	other := &schema.Table{Schema: "logs", Name: "other", Columns: []schema.TableColumn{{Name: "a"}}}
	c.rowKey(other)
	if len(other.PKColumns) != 0 {
		t.Fatal(other.PKColumns)
	}
}

// The purge: a partition whose whole range ended more than partition_purge_after_days ago is
// dropped (never the last one, never the one being written), and the rows older than that
// horizon are left out of the init and the delta, counted.
func TestPartitionPurge(t *testing.T) {
	p := &partitioning{column: "ts", period: "month", ahead: 1, purge: 40}
	now := day("2026-11-28")
	if k, on := p.keptFrom(now); !on || k != d("2026-10-01") { // now - 40 days = 2026-10-19: October kept
		t.Fatal(p.literal(k), on)
	}
	if !p.purged([]byte("2026-09-30 23:59:59"), now) || p.purged([]byte("2026-10-01 00:00:00"), now) || p.purged(nil, now) {
		t.Fatal("purge horizon")
	}
	if (&partitioning{period: "month"}).purged([]byte("2000-01-01"), now) {
		t.Fatal("no purge when off")
	}
	_, conn, mock := mockConn(t)
	pt := &partitionedTable{p: p, schema: "logs_p", table: "access", pos: 1, first: d("2026-08-01"), last: d("2026-12-01")}
	mock.ExpectQuery(regexp.QuoteMeta("SELECT IFNULL(ENGINE, '') FROM information_schema.TABLES")).WillReturnRows(sqlmock.NewRows([]string{"e"}).AddRow("InnoDB")) // its engine first: never a Spider table's statistics
	mock.ExpectQuery(regexp.QuoteMeta("SELECT PARTITION_NAME FROM information_schema.PARTITIONS")).WillReturnRows(sqlmock.NewRows([]string{"n"}).
		AddRow("p20260801").AddRow("p20260901").AddRow("p20261001").AddRow("p20261101").AddRow("p20261201"))
	mock.ExpectExec(regexp.QuoteMeta("ALTER TABLE `logs_p`.`access` DROP PARTITION `p20260801`, `p20260901`")).WillReturnResult(sqlmock.NewResult(0, 0))
	q, dropped, err := pt.purge(context.Background(), conn, now)
	if err != nil || len(dropped) != 2 || pt.first != d("2026-10-01") || !strings.Contains(q, "DROP PARTITION") {
		t.Fatal(q, dropped, err, pt.first)
	}
	// nothing more to drop: no statement
	if q, dropped, err := pt.purge(context.Background(), conn, now); err != nil || q != "" || len(dropped) != 0 {
		t.Fatal(q, dropped, err)
	}
	// never the last remaining partition, even past the horizon
	old := &partitionedTable{p: p, schema: "logs_p", table: "old", first: d("2020-01-01"), last: d("2020-01-01")}
	mock.ExpectQuery(regexp.QuoteMeta("SELECT IFNULL(ENGINE, '') FROM information_schema.TABLES")).WillReturnRows(sqlmock.NewRows([]string{"e"}).AddRow("InnoDB")) // its engine first: never a Spider table's statistics
	mock.ExpectQuery(regexp.QuoteMeta("SELECT PARTITION_NAME FROM information_schema.PARTITIONS")).WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow("p20200101"))
	if q, dropped, err := old.purge(context.Background(), conn, now); err != nil || q != "" || len(dropped) != 0 {
		t.Fatal(q, dropped, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	// the rows past the horizon are left out, of a part as of the delta
	pt.first = d("2026-10-01")
	rows := []byte("1\t2026-09-30 10:00:00\n2\t2026-10-02 10:00:00\n3\t2026-11-27 10:00:00\n")
	g, skipped := splitByPartition(rows, rows, pt, now)
	if skipped != 1 || g["p20261001"].n != 1 || g["p20261101"].n != 1 || len(g) != 2 {
		t.Fatal(skipped, g)
	}
	kept, skipped := withoutPurged(rows, pt, now)
	if skipped != 1 || string(kept) != "2\t2026-10-02 10:00:00\n3\t2026-11-27 10:00:00\n" {
		t.Fatalf("%d %q", skipped, kept)
	}
	if _, err := newPartitioning(wire.Index{Name: "i", PartitionColumn: "ts", PartitionPeriod: "year", PartitionPurgeAfterDays: -1}); err == nil {
		t.Fatal("a negative purge must be refused")
	}
}

// The INSERT batches are capped in bytes (under max_allowed_packet), and a batch refused as too
// large (error 1153) is split in halves and tried again.
func TestInsertBatchBytesAndHalving(t *testing.T) {
	saved := insertBytesMax
	defer func() { insertBytesMax = saved }()
	insertBytesMax = 10
	_, conn, mock := mockConn(t)
	var rows []byte
	for _, v := range []string{"aaaaaa", "bbbbbb", "cccccc"} {
		rows = wire.EncodeTSV(rows, []interface{}{v})
	}
	// 6 bytes each, a cap of 10: one row per INSERT
	for range 3 {
		mock.ExpectExec(regexp.QuoteMeta("INSERT INTO `d`.`t` VALUES (?)")).WillReturnResult(sqlmock.NewResult(0, 1))
	}
	tf := wire.TableFiles{Schema: "d", Table: "t", Inserts: "i"}
	if q, err := ApplyDeleteThenInsert(context.Background(), conn, "d", "t", tf, map[string][]byte{"i": rows}, nil); err != nil {
		t.Fatal(q, err)
	}
	// a batch of 3 refused with 1153: halves of 1 and 2, the 2 refused again, then 1 and 1
	insertBytesMax = 1 << 20
	tooLarge := &mysql.MySQLError{Number: 1153, Message: "Got a packet bigger than 'max_allowed_packet' bytes"}
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO `d`.`t` VALUES (?),(?),(?)")).WillReturnError(tooLarge)
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO `d`.`t` VALUES (?)")).WithArgs([]byte("aaaaaa")).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO `d`.`t` VALUES (?),(?)")).WillReturnError(tooLarge)
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO `d`.`t` VALUES (?)")).WithArgs([]byte("bbbbbb")).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO `d`.`t` VALUES (?)")).WithArgs([]byte("cccccc")).WillReturnResult(sqlmock.NewResult(0, 1))
	if q, err := ApplyDeleteThenInsert(context.Background(), conn, "d", "t", tf, map[string][]byte{"i": rows}, nil); err != nil {
		t.Fatal(q, err)
	}
	// one row alone still too large: its error
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO `d`.`t` VALUES (?)")).WillReturnError(tooLarge)
	if _, err := ApplyDeleteThenInsert(context.Background(), conn, "d", "t", tf, map[string][]byte{"i": wire.EncodeTSV(nil, []interface{}{"x"})}, nil); err == nil {
		t.Fatal("a row larger than max_allowed_packet must fail")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A partition of the plan that exists already (made by hand, a stale cache): the partitions are
// read again once, and only the missing ones added.
func TestEnsureReadsPartitionsAgain(t *testing.T) {
	_, conn, mock := mockConn(t)
	p := &partitioning{column: "ts", period: "day", ahead: 2}
	pt := &partitionedTable{p: p, schema: "s", table: "t", pos: 1, first: d("2026-11-20"), last: d("2026-11-28")}
	now := day("2026-11-28")
	mock.ExpectExec(regexp.QuoteMeta("ADD PARTITION (PARTITION `p20261129`")).WillReturnError(&mysql.MySQLError{Number: 1517, Message: "Duplicate partition name p20261129"})
	mock.ExpectQuery(regexp.QuoteMeta("SELECT DATA_TYPE FROM information_schema.COLUMNS")).WillReturnRows(sqlmock.NewRows([]string{"t"}).AddRow("datetime"))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT IFNULL(ENGINE, '') FROM information_schema.TABLES")).WillReturnRows(sqlmock.NewRows([]string{"e"}).AddRow("InnoDB")) // its engine first: never a Spider table's statistics
	mock.ExpectQuery(regexp.QuoteMeta("SELECT PARTITION_NAME FROM information_schema.PARTITIONS")).WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow("p20261120").AddRow("p20261129"))
	mock.ExpectExec(regexp.QuoteMeta("ALTER TABLE `s`.`t` ADD PARTITION (PARTITION `p20261130` VALUES LESS THAN ('2026-12-01'))")).WillReturnResult(sqlmock.NewResult(0, 0))
	if q, err := pt.ensure(context.Background(), conn, now, 0, false); err != nil || pt.last != d("2026-11-30") {
		t.Fatal(q, err, p.literal(pt.last))
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A destination listening to the partitions: told of each one added ahead and dropped by the
// purge; the closed ranges of a time period and of an id range.
type partitionSpy struct{ added, dropped []string }

func (s *partitionSpy) PartitionsAdded(_ context.Context, _ *sqlx.Conn, schema, table string, _ bool, parts []dbhelper.RangePartition) error {
	for _, p := range parts {
		s.added = append(s.added, schema+"."+table+"."+p.Name)
	}
	return nil
}
func (s *partitionSpy) PartitionsDropped(_ context.Context, _ *sqlx.Conn, schema, table string, names []string) error {
	for _, n := range names {
		s.dropped = append(s.dropped, schema+"."+table+"."+n)
	}
	return nil
}

func TestPartitionListenerAndClosed(t *testing.T) {
	_, conn, mock := mockConn(t)
	spy := &partitionSpy{}
	p := &partitioning{column: "ts", period: "day", ahead: 1}
	pt := &partitionedTable{p: p, schema: "s", table: "t", first: d("2026-11-27"), last: d("2026-11-28"), listener: spy}
	mock.ExpectExec(regexp.QuoteMeta("ADD PARTITION (PARTITION `p20261129`")).WillReturnResult(sqlmock.NewResult(0, 0))
	if _, err := pt.ensure(context.Background(), conn, day("2026-11-28"), 0, false); err != nil || len(spy.added) != 1 || spy.added[0] != "s.t.p20261129" {
		t.Fatal(err, spy.added)
	}
	closed := pt.closed(day("2026-11-28").Add(time.Hour))
	if !closed("p20261127") || closed("p20261128") || closed("p20261129") {
		t.Fatal("a day period is closed once it ended")
	}
	ip := &partitioning{column: "id", period: "1m", step: 1000000, ahead: 1}
	ipt := &partitionedTable{p: ip, top: 2500000, written: true}
	ic := ipt.closed(time.Now())
	if !ic("p00000000000000") || !ic("p00000001000000") || ic("p00000002000000") {
		t.Fatal("an id range is closed below the step of the highest id")
	}
	// nothing written since the plugin started (an init's rows already in place): the ranges
	// below the last partition are closed, not none (the archive of a 212M-row init never ran)
	fresh := (&partitionedTable{p: &partitioning{column: "w", period: "25", step: 25}, last: 725}).closed(time.Now())
	if !fresh("p00000000000000") || !fresh("p00000000000700") || fresh("p00000000000725") {
		t.Fatal("an id range with nothing written since the start is closed below its last partition")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// The unpack for a destination that deletes by source key: per source table its changed keys,
// with the checkpoint's order, and the rows re-queried after the change; no destination key
// looked up on the target. A JOIN that no longer matches gives no row (the old one goes), a LEFT
// JOIN gives the row with its NULLs (it replaces the old one).
func TestUnpackBySourceKey(t *testing.T) {
	sdb, smock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer sdb.Close()
	meta := &indexMeta{idx: wire.Index{Name: "ol", SQL: "SELECT ol.ol_o_id, i.i_id, i.i_name FROM tpcc.order_line ol LEFT JOIN tpcc.item i ON i.i_id = ol.ol_i_id", Schema: "dn", Table: "ol"},
		tables:  []sourceTable{{schema: "tpcc", table: "order_line", cols: []string{"ol_o_id"}}, {schema: "tpcc", table: "item", cols: []string{"i_id"}}},
		key:     []string{"ol_o_id", "i_id"},
		columns: []string{"ol_o_id", "i_id", "i_name"},
		keyPos:  []int{0, 1}}
	m := wire.Manifest{Seq: 9, Packs: []wire.PackTable{{Schema: "tpcc", Table: "item", KeyColumns: []string{"i_id"}, Delete: "p0.delete.tsv"}}}
	files := map[string][]byte{"p0.delete.tsv": []byte("6\n")}
	q := regexp.QuoteMeta("SELECT * FROM (" + meta.idx.SQL + ") AS d WHERE (d.`i_id`) IN ((?))")
	// a JOIN: item 6 deleted, its lines no longer match: no row
	smock.ExpectBegin()
	smock.ExpectQuery(q).WillReturnRows(sqlmock.NewRows([]string{"ol_o_id", "i_id", "i_name"}))
	smock.ExpectRollback()
	tables, out, err := unpackBySourceKey(context.Background(), sqlx.NewDb(sdb, "mysql"), meta, m, files)
	if err != nil || len(tables) != 1 {
		t.Fatal(tables, err)
	}
	tf := tables[0]
	if tf.Seq != 9 || tf.Deletes != "" || tf.Inserts != "" || len(tf.SourceKeys) != 1 || tf.SourceKeys[0].Table != "tpcc.item" || string(out[tf.SourceKeys[0].Keys]) != "6\n" {
		t.Fatalf("%+v %q", tf, out)
	}
	// a LEFT JOIN: the line re-queried with a NULL item
	smock.ExpectBegin()
	smock.ExpectQuery(q).WillReturnRows(sqlmock.NewRows([]string{"ol_o_id", "i_id", "i_name"}).AddRow("3", nil, nil))
	smock.ExpectRollback()
	tables, out, err = unpackBySourceKey(context.Background(), sqlx.NewDb(sdb, "mysql"), meta, m, files)
	if err != nil || tables[0].InsertRows != 1 || string(out[tables[0].Inserts]) != "3\t\\N\t\\N\n" {
		t.Fatalf("%+v %q %v", tables, out, err)
	}
	if err := smock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A partition's range as literals: the first one without a lower bound.
func TestPartitionRanges(t *testing.T) {
	pt := &partitionedTable{p: &partitioning{column: "ts", period: "month"}, first: d("2026-09-01"), last: d("2026-12-01")}
	r := pt.ranges()
	if f, to, ok := r("p20260901"); !ok || f != "" || to != "2026-10-01" {
		t.Fatal(f, to, ok)
	}
	if f, to, ok := r("p20261101"); !ok || f != "2026-11-01" || to != "2026-12-01" {
		t.Fatal(f, to, ok)
	}
	ip := &partitionedTable{p: &partitioning{column: "id", period: "1m", step: 1000000}, first: 0}
	if f, to, ok := ip.ranges()("p00000002000000"); !ok || f != "2000000" || to != "3000000" {
		t.Fatal(f, to, ok)
	}
}

// An init deletes its keys on the first part a process applies of each table only (the one a stop
// may have left half or whole); the next parts go without: the init emptied the table.
func TestInitPartDeletes(t *testing.T) {
	a := &applier{}
	if !a.initPartDeletes("i@1|dwh.t") || !a.initPartDeletes("i@1|dwh.t") {
		t.Fatal("the parts delete their keys until one is applied whole")
	}
	a.initPartsApplied("i@1|dwh.t")
	if a.initPartDeletes("i@1|dwh.t") {
		t.Fatal("the next parts without")
	}
	if !a.initPartDeletes("j@1|dwh.u") {
		t.Fatal("each table's first part deletes")
	}
	a.initPartFailed("i@1|dwh.t")
	if !a.initPartDeletes("i@1|dwh.t") {
		t.Fatal("a part failed: the parts applied again delete first")
	}
	if b := (&applier{}); !b.initPartDeletes("i@1|dwh.t") {
		t.Fatal("a new process deletes on its first part again")
	}
}

// The pause of an index no longer configured is forgotten; the pause of one held stays.
func TestPrunePaused(t *testing.T) {
	idx := wire.Index{Name: "sales", SQL: "SELECT 1", Schema: "dwh", Table: "sales"}
	a := &applier{indexes: []*indexMeta{{idx: idx}}}
	done := &wire.Applied{Paused: map[string]string{indexID(idx): "a DDL", "sales@00000000": "an old DDL"},
		Indexes: []string{"sales@00000000", indexID(idx)}, Inits: map[string]string{"sales@00000000|dwh.sales": "0-1-1", indexID(idx) + "|dwh.sales": "0-1-2"}}
	if !a.prunePaused(done) || len(done.Paused) != 1 || done.Paused[indexID(idx)] == "" || len(done.Indexes) != 1 || len(done.Inits) != 1 {
		t.Fatalf("%+v", done)
	}
	if a.prunePaused(done) {
		t.Fatal("nothing more to prune")
	}
}

// An index's id: its definition, and its generation when it has one (added again after a removal:
// a new id, its init runs again); no generation keeps the ids of before.
func TestIndexIDGeneration(t *testing.T) {
	idx := wire.Index{Name: "sales", SQL: "SELECT 1", Schema: "dwh", Table: "sales"}
	plain := indexID(idx)
	idx.Generation = 1
	g1 := indexID(idx)
	idx.Generation = 2
	if g1 == plain || indexID(idx) == g1 || indexID(wire.Index{Name: "sales", SQL: "SELECT 1", Schema: "dwh", Table: "sales"}) != plain {
		t.Fatal("generation in the id")
	}
}

// The partition column of an index comes from a source table: the init's earliest value is
// read on that table (its index), never on the whole query.
func TestPartitionOrigin(t *testing.T) {
	m := &indexMeta{part: &partitioning{column: "ol_w_id"}, fields: []field{{name: "amount"}, {name: "ol_w_id", schema: "s", orgTable: "order_line1", orgName: "ol_w_id"}}}
	if f := m.partitionOrigin(); f == nil || f.orgTable != "order_line1" || f.orgName != "ol_w_id" {
		t.Fatalf("%+v", f)
	}
	m.part.column = "amount"
	if f := m.partitionOrigin(); f != nil {
		t.Fatalf("an expression has no origin: %+v", f)
	}
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectQuery("SELECT @@gtid_current_pos").WillReturnRows(sqlmock.NewRows([]string{"g"}).AddRow("0-1-5"))
	mock.ExpectExec("SET SESSION TRANSACTION ISOLATION LEVEL REPEATABLE READ").WillReturnResult(sqlmock.NewResult(0, 0)) // one snapshot whatever the server's default
	mock.ExpectExec("START TRANSACTION WITH CONSISTENT SNAPSHOT").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT MIN(`ol_w_id`) FROM `s`.`order_line1`")).WillReturnRows(sqlmock.NewRows([]string{"m"}).AddRow("1"))
	s := &selectSource{db: sqlx.NewDb(db, "mysql"), query: "SELECT big join", partColumn: "ol_w_id", minOf: &field{schema: "s", orgTable: "order_line1", orgName: "ol_w_id"}}
	if _, from, err := s.open(context.Background()); err != nil || from != "" {
		t.Fatalf("open reads no earliest value: %q %v", from, err)
	}
	if from, err := s.earliest(context.Background()); err != nil || from != "1" {
		t.Fatalf("%q %v", from, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestSplitRowsKeepsLinesAligned: an init part split for parallel workers keeps every row with
// its key, each line once, in slices as even as the lines allow.
func TestSplitRowsKeepsLinesAligned(t *testing.T) {
	var rows, keys []byte
	for i := 0; i < 10; i++ {
		rows = append(rows, []byte(fmt.Sprintf("r%d\tx\n", i))...)
		keys = append(keys, []byte(fmt.Sprintf("k%d\n", i))...)
	}
	g := &partRows{rows: rows, keys: keys, n: 10}
	out := splitRows(g, 3)
	if len(out) != 3 {
		t.Fatalf("slices: %d, want 3", len(out))
	}
	var n int64
	var allRows, allKeys []byte
	for i := 1; i <= 3; i++ {
		s := out[fmt.Sprintf("#%d", i)]
		if s == nil {
			t.Fatalf("slice #%d missing", i)
		}
		if got := int64(bytes.Count(s.rows, []byte{'\n'})); got != s.n || int64(bytes.Count(s.keys, []byte{'\n'})) != s.n {
			t.Fatalf("slice #%d: %d rows counted, %d lines", i, s.n, got)
		}
		for r := s.rows; len(r) > 0; {
			var line, k []byte
			line, r = cutLine(r)
			k, s.keys = cutLine(s.keys)
			if line[1] != k[1] {
				t.Fatalf("row %q with key %q", line, k)
			}
		}
		n += s.n
		allRows = append(allRows, out[fmt.Sprintf("#%d", i)].rows...)
		_ = allKeys
	}
	if n != 10 || !bytes.Equal(allRows, rows) {
		t.Fatalf("rows lost or reordered: %d, %q", n, allRows)
	}
	if one := splitRows(g, 1); len(one) != 1 || one["#1"] != g {
		t.Fatalf("one thread: %v", one)
	}
	if few := splitRows(&partRows{rows: []byte("a\n"), keys: []byte("a\n"), n: 1}, 4); len(few) != 1 {
		t.Fatalf("fewer rows than threads: %d slices", len(few))
	}
}

// The init read by several sessions: under BACKUP STAGE BLOCK_COMMIT each opens its snapshot, the
// GTID read once, the commit block lifted; conn gives the ranges' bounds, the readers read them at
// once, every row given once. A source refusing the lock step is read by one session, the reason
// kept for the status.
func TestSelectSourceParallelReaders(t *testing.T) {
	defer func(n int) { sourceReaders = n }(sourceReaders)
	sourceReaders = 2
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.MatchExpectationsInOrder(false)
	ok := sqlmock.NewResult(0, 0)
	mock.ExpectExec("BACKUP STAGE START").WillReturnResult(ok)
	mock.ExpectExec("BACKUP STAGE BLOCK_COMMIT").WillReturnResult(ok)
	for i := 0; i < 3; i++ {
		mock.ExpectExec("SET SESSION TRANSACTION ISOLATION LEVEL REPEATABLE READ").WillReturnResult(ok)
		mock.ExpectExec("START TRANSACTION WITH CONSISTENT SNAPSHOT").WillReturnResult(ok)
	}
	mock.ExpectQuery(regexp.QuoteMeta("SELECT @@gtid_current_pos")).WillReturnRows(sqlmock.NewRows([]string{"g"}).AddRow("0-1-90"))
	mock.ExpectExec("BACKUP STAGE END").WillReturnResult(ok)
	// the bounds: a key that is not an integer, probed 2 rows on, three ranges
	mock.ExpectQuery(regexp.QuoteMeta("SELECT DATA_TYPE FROM information_schema.COLUMNS")).WillReturnRows(sqlmock.NewRows([]string{"t"}).AddRow("varchar"))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT `id` FROM `logs`.`access` ORDER BY `id` LIMIT 1 OFFSET 1")).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("2"))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT `id` FROM `logs`.`access` WHERE ((`id` > ?)) ORDER BY `id` LIMIT 1 OFFSET 1")).WithArgs(sqlmock.AnyArg()).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("4"))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT `id` FROM `logs`.`access` WHERE ((`id` > ?)) ORDER BY `id` LIMIT 1 OFFSET 1")).WithArgs(sqlmock.AnyArg()).WillReturnRows(sqlmock.NewRows([]string{"id"}))
	// the ranges, each read by a reader
	mock.ExpectQuery(regexp.QuoteMeta("SELECT * FROM (SELECT `id`, `ts` FROM `logs`.`access`) AS d WHERE ((d.`id` <= ?))")).WithArgs(sqlmock.AnyArg()).WillReturnRows(sqlmock.NewRows([]string{"id", "ts"}).AddRow("1", "a").AddRow("2", "b"))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT * FROM (SELECT `id`, `ts` FROM `logs`.`access`) AS d WHERE ((d.`id` > ?)) AND ((d.`id` <= ?))")).WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg()).WillReturnRows(sqlmock.NewRows([]string{"id", "ts"}).AddRow("3", "c").AddRow("4", "d"))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT * FROM (SELECT `id`, `ts` FROM `logs`.`access`) AS d WHERE ((d.`id` > ?))")).WithArgs(sqlmock.AnyArg()).WillReturnRows(sqlmock.NewRows([]string{"id", "ts"}).AddRow("5", "e"))
	for i := 0; i < 3; i++ {
		mock.ExpectExec("ROLLBACK").WillReturnResult(ok)
	}
	s := &selectSource{db: sqlx.NewDb(db, "mysql"), schema: "logs", table: "access", cols: []string{"id", "ts"}, key: []string{"id"}, step: 2}
	gtid, _, err := s.open(context.Background())
	if err != nil || gtid != "0-1-90" || len(s.readers) != 2 {
		t.Fatal(gtid, len(s.readers), err)
	}
	var rows []string
	if err := s.each(context.Background(), func(r []interface{}) error {
		rows = append(rows, string(r[0].([]byte))+string(r[1].([]byte)))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s.close()
	slices.Sort(rows)
	if strings.Join(rows, " ") != "1a 2b 3c 4d 5e" {
		t.Fatal(rows)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	// the lock step refused: one session, the reason kept
	db2, mock2, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	mock2.ExpectExec("BACKUP STAGE START").WillReturnError(errors.New("Access denied; you need the RELOAD or BACKUP privilege"))
	mock2.ExpectQuery(regexp.QuoteMeta("SELECT @@gtid_current_pos")).WillReturnRows(sqlmock.NewRows([]string{"g"}).AddRow("0-1-91"))
	mock2.ExpectExec("SET SESSION TRANSACTION ISOLATION LEVEL REPEATABLE READ").WillReturnResult(ok)
	mock2.ExpectExec("START TRANSACTION WITH CONSISTENT SNAPSHOT").WillReturnResult(ok)
	s = &selectSource{db: sqlx.NewDb(db2, "mysql"), schema: "logs", table: "access", cols: []string{"id", "ts"}, key: []string{"id"}, step: 2}
	if gtid, _, err := s.open(context.Background()); err != nil || gtid != "0-1-91" || len(s.readers) != 0 {
		t.Fatal(gtid, err)
	}
	if n, _ := sourceReadNote.Load().(string); !strings.Contains(n, "BACKUP privilege") {
		t.Fatalf("note %q", n)
	}
}

// The lock step never holds the source's commits past lockStepMax: a snapshot that does not start
// in time ends the commit block (BACKUP STAGE END) and the init is read by one session, the reason
// in the status (a session not opened under the block held a source's commits for minutes, 04/12).
func TestLockStepBounded(t *testing.T) {
	defer func(n int, d time.Duration) { sourceReaders, lockStepMax = n, d }(sourceReaders, lockStepMax)
	sourceReaders, lockStepMax = 2, 300*time.Millisecond
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.MatchExpectationsInOrder(false)
	ok := sqlmock.NewResult(0, 0)
	mock.ExpectExec("BACKUP STAGE START").WillReturnResult(ok)
	mock.ExpectExec("BACKUP STAGE BLOCK_COMMIT").WillReturnResult(ok)
	mock.ExpectExec("SET SESSION TRANSACTION ISOLATION LEVEL REPEATABLE READ").WillDelayFor(2 * time.Second).WillReturnResult(ok)
	mock.ExpectExec("BACKUP STAGE END").WillReturnResult(ok)
	s := &selectSource{db: sqlx.NewDb(db, "mysql"), schema: "logs", table: "access", cols: []string{"id"}, key: []string{"id"}, step: 2}
	if s.conn, err = s.db.Connx(context.Background()); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	gtid, err := s.openReaders(context.Background(), 2)
	if err != nil || gtid != "" || len(s.readers) != 0 || time.Since(start) > 3*time.Second {
		t.Fatal(gtid, len(s.readers), err, time.Since(start))
	}
	if n, _ := sourceReadNote.Load().(string); !strings.Contains(n, "the lock step") {
		t.Fatalf("note %q", n)
	}
	// the commit block was ended
	if err := mock.ExpectationsWereMet(); err != nil && strings.Contains(err.Error(), "BACKUP STAGE END") {
		t.Fatal(err)
	}
}
