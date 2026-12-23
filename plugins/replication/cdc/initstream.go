// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	gmysql "github.com/go-mysql-org/go-mysql/mysql"
	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/splitdump"
)

// The init as one streamed SQL (CDC_CORE.md "Init"): rows flowing from a source the loader
// does not know, a SELECT on a consistent snapshot of the source (range by range in table
// mode, the index's query in index mode) or the split dump of a backup (chunk by chunk). The
// capture publishes, through the transport, the index's -schema element, then the rows in
// parts of initPartBytes each (held in memory, T18: the
// transport's bound pauses the stream, nothing is spooled), the last part with the init's
// GTID. The apply makes the destination from the -schema element and loads the parts, never
// reading the source.

const (
	defaultRangeStep = 10000
	// defaultInitPartMB: the size of one init part, its encoded rows' bytes, when
	// restore_batch_mb is unset (CDC_S3_STREAM.md, "The load speed of a build", 3): a part is cut
	// by bytes, never by rows (a 14-column row and a JSON document differ a hundred times), with no
	// time gate; spooled to disk, never held in memory (spool.go)
	defaultInitPartMB = 1024
	// maxInitPartMB: the most restore_batch_mb gives a part, the hard bound of one part in memory
	// (T18); the transport's bound and the reader's window bound the parts held at once
	maxInitPartMB = 4096
)

// initPartMB is restore_batch_mb (Config.RestoreBatchMB), set at the plugin's start; 0 the default.
var initPartMB int

// initPartBytes is the size at which an init part is cut: its rows' encoded bytes.
func initPartBytes() int {
	mb := initPartMB
	if mb <= 0 {
		mb = defaultInitPartMB
	}
	return min(mb, maxInitPartMB) << 20
}

// sqlRawBytes is a scanned value the driver's buffer holds (sql.RawBytes).
type sqlRawBytes = sql.RawBytes

// rowSource is where an init's rows come from.
type rowSource interface {
	// open starts the read: the GTID the rows hold, and the earliest value of the partition
	// column ("" when not partitioned or none)
	open(ctx context.Context) (gtid, from string, err error)
	// each gives every row, its values in the destination's column order (nil a NULL)
	each(ctx context.Context, fn func(row []interface{}) error) error
	close()
}

// selectSource reads the source on one consistent snapshot. Its GTID is @@gtid_current_pos
// read just before the snapshot opens: the transactions between the two are in the rows and
// in the delta that follows, which applies them again (copy mode: whole row images), never
// one missing.
type selectSource struct {
	db   *sqlx.DB
	conn *sqlx.Conn
	// table mode: schema.table by ranges of step rows on its key; index mode: query
	schema, table string
	cols, key     []string
	step          int
	query         string
	// drive: index mode, the query's driving table (its first), whose primary key the ranges
	// follow; nil: the query read in one statement
	drive      *sourceTable
	partColumn string
	// minOf: index mode, the source table column the partition column comes from: the init's
	// earliest value is read there (a lower bound of the query's: its index, never the join)
	minOf *field
	// part: the destination's partitioning (nil none): its partitions cut the read into lanes when
	// it partitions by the driving key's leading column (lanes)
	part *partitioning
	// readers: the sessions reading the ranges at once, each on a snapshot opened at the same
	// point of the binary log (openReaders); none: conn reads them one after the other
	readers []*sqlx.Conn
	// queryWait: when the init's first query was sent (one statement, or the first range of its
	// readers), 0 once a row came: while no row is read the status says the init waits for the
	// source (queryWaiting)
	queryWait atomic.Int64
}

// queryWaiting is what the init waits for before its first row: "waiting for the source query,
// N s" while a query read in one statement has not sent its first row, "" otherwise.
func (s *selectSource) queryWaiting(now time.Time) string {
	since := s.queryWait.Load()
	if since == 0 {
		return ""
	}
	return fmt.Sprintf("waiting for the source query, %d s", int64(now.Sub(time.Unix(0, since)).Seconds()))
}

// sourceReaders is how many sessions an init reads its source with (replication-plugin-threads,
// at most maxSourceReaders), set at the plugin's start; 1 or less: one session
var sourceReaders int

// maxSourceReaders: the most sessions an init reads its source with
const maxSourceReaders = 16

// lockStepMax: the longest the lock step may hold the source's commits (BACKUP STAGE
// BLOCK_COMMIT), and the longest its sessions take to open
var lockStepMax = 5 * time.Second

// sourcePoolBase: the source pool's own sessions (endpointDB's SetMaxOpenConns), the readers on top
const sourcePoolBase = 4

// sourceReadNote: why the last init read its source with one session although more were asked
// (the source refused the lock step: its BACKUP privilege), "" none; in the status
var sourceReadNote atomic.Value

// lastSourceReaders: the sessions the last init read its source with, for the status
var lastSourceReaders atomic.Int64

// rangeable: the ranges of this source can be read apart (a table by its key, a query with a
// driving table keyed): its readers can share them.
func (s *selectSource) rangeable() bool {
	if s.query == "" {
		return len(s.key) > 0 && s.step > 0
	}
	return s.drive != nil && len(s.drive.pk) > 0 && len(s.drive.cols) == len(s.drive.pk) && s.step > 0
}

func (s *selectSource) open(ctx context.Context) (string, string, error) {
	var err error
	if s.conn, err = s.db.Connx(ctx); err != nil {
		return "", "", err
	}
	var gtid string
	if sourceReaders > 1 && s.rangeable() {
		gtid, err = s.openReaders(ctx, min(sourceReaders, maxSourceReaders))
		if err != nil {
			return "", "", err
		}
	}
	if len(s.readers) == 0 {
		lastSourceReaders.Store(1)
		var q string
		if gtid, q, err = dbhelper.SelectGTIDCurrentPos(ctx, s.conn); err != nil {
			return "", "", fmt.Errorf("%w (%s)", err, q)
		}
		// REPEATABLE READ for this session, then the snapshot: one snapshot whatever the server's default
		if q, err := dbhelper.StartConsistentSnapshot(ctx, s.conn); err != nil {
			return "", "", fmt.Errorf("%w (%s)", err, strings.Join(q, "; "))
		}
	}
	// the partition column's earliest value is read beside the rows (earliest, runInit): never
	// before them
	return gtid, "", nil
}

// earliest is the partition column's earliest value at the source, "" none, read on a session of
// its own while the rows flow: SELECT MIN of a column without an index on the source reads the
// whole table (82 s for 21.8M rows on dev3, 09/12), and it ran before the first row. The source's
// schema is never changed for it (F1). Its session reads the data as it is now, not the init's
// snapshot: the split takes the smaller of it and the rows already routed (initSplit.resolve), and
// a row below it goes to the first partition, whose range holds every lower value.
func (s *selectSource) earliest(ctx context.Context) (string, error) {
	conn, err := s.db.Connx(ctx)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	var from, q string
	switch {
	case s.minOf != nil:
		from, q, err = dbhelper.SelectMinOfTable(ctx, conn, s.minOf.schema, s.minOf.orgTable, s.minOf.orgName)
	case s.query != "":
		from, q, err = dbhelper.SelectMinOfQuery(ctx, conn, s.query, s.partColumn)
	default:
		from, q, err = dbhelper.SelectMinOfTable(ctx, conn, s.schema, s.table, s.partColumn)
	}
	if err != nil {
		return "", fmt.Errorf("%w (%s)", err, q)
	}
	return from, nil
}

// each reads the snapshot range by range, each range read whole into memory (bounded by the
// range step) and its result set closed before its rows go to fn: fn may wait for room in the
// transport (the backpressure) for as long as it needs, the source then holds an idle
// transaction (wait_timeout), never a half-read result set it cannot send (net_write_timeout:
// a 60 s pause at the queue's cap had the source abort the init's query, 04/12).
func (s *selectSource) each(ctx context.Context, fn func([]interface{}) error) error {
	if len(s.readers) > 0 {
		return s.eachParallel(ctx, fn)
	}
	if s.query != "" {
		return s.eachIndexRange(ctx, fn)
	}
	keyPos := make([]int, len(s.key))
	for i, k := range s.key {
		keyPos[i] = -1
		for j, c := range s.cols {
			if strings.EqualFold(c, k) {
				keyPos[i] = j
			}
		}
		if keyPos[i] < 0 {
			return fmt.Errorf("key column %s is not read", k)
		}
	}
	var after []interface{}
	return prefetchRanges(ctx, fn, func() ([][]interface{}, bool, error) {
		defer timeStage(stageSourceRead)()
		rows, q, err := dbhelper.SelectTableRange(ctx, s.conn, s.schema, s.table, s.cols, s.key, after, s.step)
		if err != nil {
			return nil, false, fmt.Errorf("%w (%s)", err, q)
		}
		buf, err := readAll(rows)
		if err != nil {
			return nil, false, fmt.Errorf("%w (%s)", err, q)
		}
		if len(buf) < s.step {
			return buf, false, nil
		}
		last := buf[len(buf)-1]
		after = make([]interface{}, len(keyPos))
		for i, p := range keyPos {
			after[i] = last[p]
		}
		return buf, true, nil
	})
}

// eachIndexRange reads an index's query by ranges of its driving table's primary key (the
// query's first table, whose key columns the result holds): the range's upper key read on
// that table's key (step rows), then the query restricted to the range, read whole. A query
// whose driving table has no key is read in one statement, as before.
func (s *selectSource) eachIndexRange(ctx context.Context, fn func([]interface{}) error) error {
	if s.drive == nil || len(s.drive.pk) == 0 || len(s.drive.cols) != len(s.drive.pk) || s.step <= 0 {
		s.queryWait.CompareAndSwap(0, time.Now().UnixNano())
		defer s.queryWait.Store(0)
		rows, err := s.conn.QueryContext(ctx, "SELECT * FROM ("+s.query+") AS d")
		if err != nil {
			return err
		}
		defer rows.Close()
		first := true
		_, err = scanEach(rows, nil, func(r []interface{}) error {
			if first {
				first = false
				s.queryWait.Store(0) // its first row: the source answers
			}
			return fn(r)
		})
		return err
	}
	// the ranges' bounds and the ranges on conn, one after the other, read ahead of the encoding
	next, err := s.bounds(ctx)
	if err != nil {
		return err
	}
	return prefetchRanges(ctx, fn, func() ([][]interface{}, bool, error) {
		r, more, err := next()
		if err != nil {
			return nil, false, err
		}
		buf, err := s.readRange(ctx, s.conn, r)
		return buf, more, err
	})
}

// keyRange is one range of a source read by its readers: the keys after after, up to upTo (nil:
// open above, the last one).
type keyRange struct {
	after, upTo []interface{}
	// lead: the lane the range belongs to (its leading key column's span), nil none
	lead *dbhelper.KeyLead
}

// eachParallel reads the source's ranges with its readers at once: conn gives the ranges' bounds
// (the key range-step rows on, SelectRangeUpperKey), each reader takes the next range, reads it
// whole on its own snapshot (all opened at one point: openReaders) and hands its rows over; fn gets
// them one range at a time, in the order they are read (an init's rows go in any order). At most
// one range per reader is held read and not yet encoded (T18).
func (s *selectSource) eachParallel(parent context.Context, fn func([]interface{}) error) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	ranges := make(chan keyRange, len(s.readers))
	read := make(chan rangeRead, len(s.readers))
	var wg sync.WaitGroup
	var boundErr error
	next, berr := s.bounds(ctx)
	if berr != nil {
		return berr
	}
	wg.Add(1)
	go func() { // the bounds, on conn
		defer wg.Done()
		defer close(ranges)
		for {
			r, more, err := next()
			if err != nil {
				boundErr = err
				cancel()
				return
			}
			select {
			case ranges <- r:
			case <-ctx.Done():
				return
			}
			if !more {
				return
			}
		}
	}()
	var readers sync.WaitGroup
	for _, c := range s.readers {
		readers.Add(1)
		go func(c *sqlx.Conn) {
			defer readers.Done()
			for r := range ranges {
				buf, err := s.readRange(ctx, c, r)
				select {
				case read <- rangeRead{buf: buf, err: err}:
				case <-ctx.Done():
					return
				}
				if err != nil {
					return
				}
			}
		}(c)
	}
	go func() { readers.Wait(); close(read) }()
	var err error
	for r := range read {
		if err == nil && r.err != nil {
			err = r.err
		}
		if err == nil {
			err = deliver(r.buf, fn)
		}
		if err != nil {
			cancel() // the readers and the bounds stop; what they still send is drained
		}
	}
	wg.Wait()
	if err == nil {
		err = boundErr
	}
	if err == nil {
		err = parent.Err() // stopped from outside: not read whole
	}
	return err
}

// driveKey is the table and the key the ranges of the source follow: the table's own key, or the
// index's driving table's primary key.
func (s *selectSource) driveKey() (schema, table string, key []string) {
	if s.query != "" {
		return s.drive.schema, s.drive.table, s.drive.pk
	}
	return s.schema, s.table, s.key
}

// bounds gives the ranges of the source one after the other (more: another follows), never
// walking the keys twice: a key of one integer column is cut by arithmetic, from its MIN and MAX
// (its index, no scan) and the table's estimated rows, each range range-step rows wide on average
// and at most 4 x range-step keys (a key is unique: never more rows than keys); another key by a
// probe of the key range-step rows on (SelectRangeUpperKey), on conn while the readers read.
func (s *selectSource) bounds(ctx context.Context) (func() (keyRange, bool, error), error) {
	return s.boundsWithin(ctx, nil, 0)
}

// rangeWidth is the keys one range of a key of one integer column spans, its MIN to its MAX lo..hi:
// range-step rows on average, at most 4 x range-step keys.
func (s *selectSource) rangeWidth(ctx context.Context, lo, hi int64) int64 {
	schema, table, _ := s.driveKey()
	step := int64(s.step)
	if est, _, _ := dbhelper.EstimateTableRows(ctx, s.db, schema, table); est > 0 {
		return max(step, min(4*step, step*(hi-lo+1)/est))
	}
	return step
}

// boundsWithin is bounds inside one lane (lead: the span of the key's leading column; nil the whole
// key), its ranges cut width keys apart when the key is one integer column (0: rangeWidth).
func (s *selectSource) boundsWithin(ctx context.Context, lead *dbhelper.KeyLead, width int64) (func() (keyRange, bool, error), error) {
	return s.boundsWithinOn(ctx, s.conn, lead, width)
}

// boundsWithinOn is boundsWithin with its bounds cut on conn: a lane's reader cuts its own on its
// session (its consistent snapshot, the same as every reader's), never one session for every lane.
func (s *selectSource) boundsWithinOn(ctx context.Context, conn *sqlx.Conn, lead *dbhelper.KeyLead, width int64) (func() (keyRange, bool, error), error) {
	schema, table, key := s.driveKey()
	if len(key) == 1 {
		lo, hi, ok := int64(0), int64(0), false
		if lead != nil {
			lo, hi, ok = lead.From, lead.To, true
		} else {
			var q string
			var err error
			if lo, hi, ok, q, err = dbhelper.IntegerKeySpan(ctx, conn, schema, table, key[0]); err != nil {
				return nil, fmt.Errorf("%w (%s)", err, q)
			}
		}
		if ok {
			if width <= 0 {
				width = s.rangeWidth(ctx, lo, hi)
			}
			var after []interface{}
			from := lo - 1 // the first range starts at lo
			return func() (keyRange, bool, error) {
				r := keyRange{after: after, lead: lead}
				upTo := from + width
				if upTo >= hi {
					return r, false, nil // the last range, open above (its lane's end bounds it)
				}
				r.upTo = []interface{}{upTo}
				from, after = upTo, []interface{}{upTo}
				return r, true, nil
			}, nil
		}
	}
	var after []interface{}
	return func() (keyRange, bool, error) {
		defer timeStage(stageBoundCut)()
		upTo, q, err := dbhelper.SelectRangeUpperKeyWithin(ctx, conn, schema, table, key, after, s.step, lead)
		if err != nil {
			return keyRange{}, false, fmt.Errorf("%w (%s)", err, q)
		}
		r := keyRange{after: after, upTo: upTo, lead: lead}
		if upTo == nil {
			return r, false, nil
		}
		after = make([]interface{}, len(upTo))
		for i, v := range upTo {
			if b, ok := v.([]byte); ok {
				v = append([]byte(nil), b...)
			}
			after[i] = v
		}
		return r, true, nil
	}, nil
}

// leadPartitioned: the destination partitions by a range of integers of col, the driving key's
// leading column (the index's partition column is that column of the driving table, or the copied
// table's): its partitions are spans of col.
func (s *selectSource) leadPartitioned(col string) bool {
	if s.part == nil || !s.part.integer() {
		return false
	}
	if s.query == "" {
		return strings.EqualFold(s.partColumn, col)
	}
	return s.minOf != nil && s.drive != nil && strings.EqualFold(s.minOf.schema, s.drive.schema) &&
		strings.EqualFold(s.minOf.orgTable, s.drive.table) && strings.EqualFold(s.minOf.orgName, col)
}

// noLanes: replication-plugin-init-lanes off (wire.Config.NoLanes), set at the plugin's start: the
// key read in order, one lane
var noLanes atomic.Bool

// maxLanes: the most lanes an init's read is cut into (partitions beyond it: one lane, as before)
const maxLanes = maxPartitions

// lanes cuts the read of the source into lanes of the driving key's leading column, an integer
// (CDC_S3_STREAM.md, "The load speed of a build", 15): one lane per destination partition when the
// destination partitions by that column (a warehouse range), else as many equal spans as readers.
// The readers read the lanes at once, each lane in key order: a part then holds the rows of several
// partitions, each partition's rows in key order, and the receiver writes them at once, one writer
// per partition. None (one lane, the whole key in order) with fewer than two readers, a key that
// does not lead with an integer, or a single lane. width: the keys of one range of a one-column key.
func (s *selectSource) lanes(ctx context.Context) ([]dbhelper.KeyLead, int64, error) {
	if len(s.readers) < 2 || !s.rangeable() || noLanes.Load() {
		return nil, 0, nil
	}
	schema, table, key := s.driveKey()
	lo, hi, ok, q, err := dbhelper.IntegerKeySpan(ctx, s.conn, schema, table, key[0])
	if err != nil {
		return nil, 0, fmt.Errorf("%w (%s)", err, q)
	}
	if !ok || hi <= lo {
		return nil, 0, nil
	}
	width := int64(0)
	if len(key) == 1 {
		width = s.rangeWidth(ctx, lo, hi)
	}
	return cutLanes(lo, hi, len(s.readers), width, s.leadPartitioned(key[0]), s.part), width, nil
}

// cutLanes cuts lo..hi (both included) into lanes: at the partitions' starts of part when
// partitioned, else into n equal spans, each at least width keys (one range); nil when a single
// lane comes out or the partitions are more than maxLanes.
func cutLanes(lo, hi int64, n int, width int64, partitioned bool, part *partitioning) []dbhelper.KeyLead {
	var out []dbhelper.KeyLead
	if partitioned {
		for st := part.start(lo); st <= hi; st = part.next(st) {
			if len(out) >= maxLanes {
				return nil
			}
			out = append(out, dbhelper.KeyLead{From: max(st, lo), To: min(part.next(st)-1, hi)})
		}
	} else {
		w := max((hi-lo+1+int64(n)-1)/int64(n), width, 1)
		for f := lo; f <= hi; f += w {
			out = append(out, dbhelper.KeyLead{From: f, To: min(f+w-1, hi)})
			if f > hi-w { // the next step would overflow past hi
				break
			}
		}
	}
	if len(out) < 2 {
		return nil
	}
	return out
}

// readRange reads range r whole on c: the index's query, or the table's select, restricted to the
// keys of the range (after it, up to its bound).
func (s *selectSource) readRange(ctx context.Context, c *sqlx.Conn, r keyRange) ([][]interface{}, error) {
	defer timeStage(stageSourceRead)()
	sql, cols := s.query, []string(nil)
	if s.query == "" {
		var err error
		if sql, err = dbhelper.TableSelect(s.schema, s.table, s.cols); err != nil {
			return nil, err
		}
		cols = s.key
	} else {
		cols = s.drive.cols
	}
	query, args, err := dbhelper.RangeQueryWithin(sql, cols, r.after, r.upTo, r.lead)
	if err != nil {
		return nil, err
	}
	// the init's first query sent: until a row is read it waits for the source (queryWaiting,
	// shown while no row is read)
	s.queryWait.CompareAndSwap(0, time.Now().UnixNano())
	rows, err := c.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("%w (%s)", err, query)
	}
	buf, err := readAll(rows)
	if err != nil {
		return nil, fmt.Errorf("%w (%s)", err, query)
	}
	return buf, nil
}

// encodedChunk is a range read and encoded by a reader: its rows' TSV per destination partition,
// and their count per partition.
type encodedChunk struct {
	parts map[string][]byte
	rows  map[string]int64
}

// rowEncoder encodes a row of raw values into its partition's buffer of a chunk.
type rowEncoder func(c *encodedChunk, vals [][]byte) error

// eachEncoded is the read of a source by several readers that encode their own ranges (CDC_S3_STREAM.md,
// "The load speed of a build", 11 and 15): each reader scans its range into raw values (sql.RawBytes:
// no value boxed nor copied), encodes each row with enc into the range's chunk, and sink gets the
// chunks one at a time. false: no readers, the rows go through each.
func (s *selectSource) eachEncoded(parent context.Context, enc rowEncoder, sink func(*encodedChunk) error) (bool, error) {
	if len(s.readers) == 0 {
		return false, nil
	}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	// the lanes of the read (one per destination partition, or equal spans of the key): read at
	// once, round-robin, each in key order; none: the whole key, one lane
	leads, width, err := s.lanes(ctx)
	if err != nil {
		return true, err
	}
	var pendingLanes []*dbhelper.KeyLead
	for i := range leads {
		pendingLanes = append(pendingLanes, &leads[i])
	}
	if len(leads) == 0 {
		pendingLanes = []*dbhelper.KeyLead{nil}
	}
	laneNote.Store(int64(len(leads)))
	// each reader takes a lane and reads it whole, in key order: it cuts the lane's range bounds on
	// its own session, then reads each range (the bounds of every lane cut in turn on one session,
	// 7 ms each, held 16 readers to that session's pace: 320k rows/s, 08/12), then takes the next
	// lane still pending. The ranges of a lane are numbered as cut and go to sink in that order (the
	// key's order): a destination partition then receives its rows in key order, part after part.
	// At most 2 ranges per reader are between their cut and their hand-over (inFlight: T18).
	inFlight := make(chan struct{}, 2*len(s.readers))
	type result struct {
		lane, i int
		c       *encodedChunk
		err     error
	}
	out := make(chan result)
	var mu sync.Mutex
	nextID := 0
	takeLane := func() (int, *dbhelper.KeyLead, bool) {
		mu.Lock()
		defer mu.Unlock()
		if len(pendingLanes) == 0 {
			return 0, nil, false
		}
		l := pendingLanes[0]
		pendingLanes = pendingLanes[1:]
		id := nextID
		nextID++
		return id, l, true
	}
	var readers sync.WaitGroup
	for _, c := range s.readers {
		readers.Add(1)
		go func(c *sqlx.Conn) {
			defer readers.Done()
			send := func(r result) bool {
				defer timeStage(stageHandOver)()
				select {
				case out <- r:
					return true
				case <-ctx.Done():
					return false
				}
			}
			for {
				id, lead, ok := takeLane()
				if !ok {
					return
				}
				next, err := s.boundsWithinOn(ctx, c, lead, width)
				if err != nil {
					send(result{lane: id, err: err})
					return
				}
				for i := 0; ; i++ {
					wait := timeStage(stageInFlightWait)
					select {
					case inFlight <- struct{}{}:
					case <-ctx.Done():
						wait()
						return
					}
					wait()
					r, more, err := next()
					if err != nil {
						send(result{lane: id, i: i, err: err})
						return
					}
					ch, err := s.readRangeEncoded(ctx, c, r, enc)
					if !send(result{lane: id, i: i, c: ch, err: err}) || err != nil {
						return
					}
					if !more {
						break
					}
				}
			}
		}(c)
	}
	go func() { readers.Wait(); close(out) }()
	var ferr error
	pending, nextOut := map[[2]int]*encodedChunk{}, map[int]int{}
	for r := range out {
		if ferr == nil && r.err != nil {
			ferr = r.err
		}
		if ferr == nil {
			pending[[2]int{r.lane, r.i}] = r.c
			for k := [2]int{r.lane, nextOut[r.lane]}; ferr == nil; k[1] = nextOut[r.lane] {
				c, ok := pending[k]
				if !ok {
					break
				}
				delete(pending, k)
				nextOut[r.lane]++
				ferr = sink(c)
				<-inFlight
			}
		}
		if ferr != nil {
			cancel()
		}
	}
	if ferr == nil {
		ferr = parent.Err()
	}
	return true, ferr
}

// laneNote: the lanes the last init read its source in (0: one, the whole key in order), for the status
var laneNote atomic.Int64

// readRangeEncoded reads range r on c into a chunk, each row encoded as it is scanned.
func (s *selectSource) readRangeEncoded(ctx context.Context, c *sqlx.Conn, r keyRange, enc rowEncoder) (*encodedChunk, error) {
	read := timeStage(stageSourceRead)
	defer read()
	sql, cols := s.query, []string(nil)
	if s.query == "" {
		var err error
		if sql, err = dbhelper.TableSelect(s.schema, s.table, s.cols); err != nil {
			return nil, err
		}
		cols = s.key
	} else {
		cols = s.drive.cols
	}
	query, args, err := dbhelper.RangeQueryWithin(sql, cols, r.after, r.upTo, r.lead)
	if err != nil {
		return nil, err
	}
	// the init's first query sent: until a row is read it waits for the source (queryWaiting,
	// shown while no row is read)
	s.queryWait.CompareAndSwap(0, time.Now().UnixNano())
	rows, err := c.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("%w (%s)", err, query)
	}
	defer rows.Close()
	names, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	raw := make([]sqlRawBytes, len(names))
	ptrs := make([]interface{}, len(names))
	for i := range raw {
		ptrs[i] = &raw[i]
	}
	vals := make([][]byte, len(names))
	ch := &encodedChunk{parts: map[string][]byte{}, rows: map[string]int64{}}
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return nil, fmt.Errorf("%w (%s)", err, query)
		}
		for i, v := range raw {
			vals[i] = v // RawBytes: valid until the next Scan, encoded before it
		}
		if err := enc(ch, vals); err != nil {
			return nil, err
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("%w (%s)", err, query)
	}
	return ch, nil
}

// streamChunkBytes: the bytes a streamed read hands from its scan to its encoding at a time
var streamChunkBytes = 4 << 20

// rawBatch is rows scanned and not encoded yet: their values' bytes one after the other, the end
// of each value, a NULL marked (the scan copies the driver's buffer here, the encoding reads it).
type rawBatch struct {
	buf   []byte
	ends  []int
	nulls []bool
	ncols int
}

// eachStreamed is the read of a source by one session (CDC_S3_STREAM.md, "The load speed of a
// build", 13): one SELECT, no ranges and no probe of their bounds, its rows read continuously. The
// scan copies the rows into batches of streamChunkBytes and a goroutine of its own encodes them and
// hands each chunk to sink (the scan and the encoding overlap, at most two batches between them:
// T18); sink spools them and never waits for the transport (the parts cut are uploaded by a
// goroutine of their own), so a half-read result set is never paused and the source never meets
// net_write_timeout. false: the source has readers (the ranges split the work between them) or
// there is no spool to write into.
func (s *selectSource) eachStreamed(parent context.Context, enc rowEncoder, sink func(*encodedChunk) error) (bool, error) {
	if len(s.readers) > 0 || spoolDir == "" {
		return false, nil
	}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	sql := s.query
	if s.query == "" {
		var err error
		if sql, err = dbhelper.TableSelect(s.schema, s.table, s.cols); err != nil {
			return true, err
		}
	}
	query, _, err := dbhelper.RangeQuery(sql, nil, nil, nil)
	if err != nil {
		return true, err
	}
	batches := make(chan *rawBatch, 2)
	encDone := make(chan error, 1)
	go func() { // the encoding
		var eerr error
		for b := range batches {
			if eerr != nil {
				continue // drained: the scan stops at the cancel
			}
			start := time.Now()
			ch := &encodedChunk{parts: map[string][]byte{}, rows: map[string]int64{}}
			vals := make([][]byte, b.ncols)
			from := 0
			for i, end := range b.ends {
				c := i % b.ncols
				vals[c] = nil
				if !b.nulls[i] {
					vals[c] = b.buf[from:end:end]
				}
				from = end
				if c == b.ncols-1 {
					if eerr = enc(ch, vals); eerr != nil {
						break
					}
				}
			}
			stages.add(stageEncode, time.Since(start))
			if eerr == nil {
				eerr = sink(ch)
			}
			if eerr != nil {
				cancel()
			}
		}
		encDone <- eerr
	}()
	serr := func() error { // the scan
		defer close(batches)
		start := time.Now()
		var waited time.Duration // the time the scan waited for the encoding, not the source's
		defer func() { stages.add(stageSourceRead, time.Since(start)-waited) }()
		// until its first row the status says the init waits for the source (a query the source
		// sorts or joins whole sends nothing for minutes)
		s.queryWait.CompareAndSwap(0, time.Now().UnixNano())
		defer s.queryWait.Store(0)
		rows, err := s.conn.QueryContext(ctx, query)
		if err != nil {
			return fmt.Errorf("%w (%s)", err, query)
		}
		defer rows.Close()
		names, err := rows.Columns()
		if err != nil {
			return err
		}
		raw := make([]sqlRawBytes, len(names))
		ptrs := make([]interface{}, len(names))
		for i := range raw {
			ptrs[i] = &raw[i]
		}
		newBatch := func() *rawBatch {
			return &rawBatch{buf: make([]byte, 0, streamChunkBytes+streamChunkBytes/4), ncols: len(names)}
		}
		b := newBatch()
		send := func() error {
			t := time.Now()
			defer func() { waited += time.Since(t) }()
			select {
			case batches <- b:
				b = newBatch()
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		for rows.Next() {
			s.queryWait.Store(0) // a row: the source answers
			if err := rows.Scan(ptrs...); err != nil {
				return fmt.Errorf("%w (%s)", err, query)
			}
			for _, v := range raw {
				b.buf = append(b.buf, v...)
				b.ends = append(b.ends, len(b.buf))
				b.nulls = append(b.nulls, v == nil)
			}
			if len(b.buf) >= streamChunkBytes {
				if err := send(); err != nil {
					return err
				}
			}
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("%w (%s)", err, query)
		}
		if len(b.ends) > 0 {
			return send()
		}
		return nil
	}()
	eerr := <-encDone
	if eerr != nil {
		return true, eerr // the encoding's error, not the cancel it caused in the scan
	}
	if serr != nil {
		return true, serr
	}
	return true, parent.Err()
}

// rangePrefetch: the ranges a source read holds ahead of the encoding (each read whole, its
// result set closed: T18 bounds them to this many ranges of range_step rows)
const rangePrefetch = 2

type rangeRead struct {
	buf [][]interface{}
	err error
}

// prefetchRanges reads the source's ranges in a goroutine of their own (read: the next range,
// whether another follows) while fn encodes the ones read, at most rangePrefetch ahead: the
// source read and the encoding overlap instead of taking turns (the read was 70% of a publisher's
// time, the encoding 30%, 04/12). The connection is read by that goroutine only; a range is read
// whole and closed before it is handed over, so a pause of the encoding (the transport's room)
// leaves the source an idle transaction, never a half-read result set.
func prefetchRanges(ctx context.Context, fn func([]interface{}) error, read func() ([][]interface{}, bool, error)) error {
	ranges := make(chan rangeRead, rangePrefetch)
	stop := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		defer close(ranges)
		for {
			buf, more, err := read()
			select {
			case ranges <- rangeRead{buf: buf, err: err}:
			case <-stop:
				return
			}
			if err != nil || !more {
				return
			}
		}
	}()
	defer func() {
		close(stop)
		<-finished // the connection is the caller's again (its ROLLBACK, its close)
	}()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case r, ok := <-ranges:
			if !ok {
				return nil
			}
			if r.err != nil {
				return r.err
			}
			if err := deliver(r.buf, fn); err != nil {
				return err
			}
		}
	}
}

// deliver gives each row of a range read to fn, the time it takes counted as the encoding (the
// hand-off to an upload, inside fn, counted apart).
func deliver(buf [][]interface{}, fn func([]interface{}) error) error {
	start, handOff := time.Now(), stages.total(stageHandOff)
	defer func() { stages.add(stageEncode, time.Since(start)-(stages.total(stageHandOff)-handOff)) }()
	for _, r := range buf {
		if err := fn(r); err != nil {
			return err
		}
	}
	return nil
}

// readAll reads rows whole (text values, nil a NULL) and closes them.
func readAll(rows *sql.Rows) ([][]interface{}, error) {
	defer rows.Close()
	var out [][]interface{}
	_, err := scanEach(rows, nil, func(r []interface{}) error {
		out = append(out, r)
		return nil
	})
	return out, err
}

func (s *selectSource) close() {
	for _, c := range append([]*sqlx.Conn{s.conn}, s.readers...) {
		if c != nil {
			c.ExecContext(context.Background(), "ROLLBACK")
			c.Close()
		}
	}
	s.readers = nil
}

// openReaders opens n reading sessions and conn (its ranges' bounds, the earliest partition value)
// on one point of the binary log (CDC_S3_STREAM.md, "The load speed of a build", 9): every session
// opened first (the source pool raised for them), then on a session of its own BACKUP STAGE START
// and BLOCK_COMMIT (commits wait), a REPEATABLE READ snapshot started on each, the GTID read,
// BACKUP STAGE END. The commit block never lasts more than lockStepMax, whatever happens: every
// statement under it runs with that deadline and the END is sent in any case (a session that
// could not be opened under the block held the source's commits for minutes, dev3 04/12). A source
// that refuses the lock step (its BACKUP privilege, a MySQL server) or a lock step over its
// deadline is read by conn alone, the reason in the status.
func (s *selectSource) openReaders(ctx context.Context, n int) (string, error) {
	// the pool of the source holds conn, the control session and the readers at once
	s.db.SetMaxOpenConns(sourcePoolBase + n + 1)
	octx, cancel := context.WithTimeout(ctx, lockStepMax)
	defer cancel()
	ctl, err := s.db.Connx(octx)
	if err != nil {
		sourceReadNote.Store(fmt.Sprintf("one session reads the source (%d asked): its sessions could not be opened: %v", n, err))
		return "", nil
	}
	defer ctl.Close()
	readers := make([]*sqlx.Conn, 0, n)
	drop := func() {
		for _, c := range readers {
			c.ExecContext(context.Background(), "ROLLBACK")
			c.Close()
		}
	}
	for i := 0; i < n; i++ {
		c, err := s.db.Connx(octx)
		if err != nil {
			drop()
			sourceReadNote.Store(fmt.Sprintf("one session reads the source (%d asked): its sessions could not be opened: %v", n, err))
			return "", nil
		}
		readers = append(readers, c)
	}
	// the lock step, bounded: lctx's deadline ends every statement under the commit block
	lctx, lcancel := context.WithTimeout(ctx, lockStepMax)
	defer lcancel()
	if q, err := dbhelper.BackupStage(lctx, ctl, "START"); err != nil {
		drop()
		sourceReadNote.Store(fmt.Sprintf("one session reads the source (%d asked): %v (%s): grant the BACKUP privilege to the source user", n, err, q))
		return "", nil
	}
	ended := false
	end := func() {
		if !ended {
			ended = true
			ectx, ecancel := context.WithTimeout(context.Background(), lockStepMax)
			defer ecancel()
			if _, err := dbhelper.BackupStage(ectx, ctl, "END"); err != nil {
				dropConn(ctl) // the session dropped: its lock with it
			}
		}
	}
	defer end()
	fail := func(why string) (string, error) {
		end()
		drop()
		sourceReadNote.Store(fmt.Sprintf("one session reads the source (%d asked): %s", n, why))
		return "", nil
	}
	if q, err := dbhelper.BackupStage(lctx, ctl, "BLOCK_COMMIT"); err != nil {
		return fail(fmt.Sprintf("%v (%s)", err, q))
	}
	for _, c := range append([]*sqlx.Conn{s.conn}, readers...) {
		if q, err := dbhelper.StartConsistentSnapshot(lctx, c); err != nil {
			return fail(fmt.Sprintf("the lock step: %v (%s)", err, strings.Join(q, "; ")))
		}
	}
	gtid, q, err := dbhelper.SelectGTIDCurrentPos(lctx, ctl)
	if err != nil {
		return fail(fmt.Sprintf("the lock step: %v (%s)", err, q))
	}
	end()
	s.readers = readers
	sourceReadNote.Store("")
	lastSourceReaders.Store(int64(len(s.readers)))
	return gtid, nil
}

// scanEach gives each row of rows to fn as text values (nil a NULL); last, when not nil, gets
// the last row.
func scanEach(rows *sql.Rows, last *[]interface{}, fn func([]interface{}) error) (int, error) {
	cols, err := rows.Columns()
	if err != nil {
		return 0, err
	}
	vals := make([]sql.RawBytes, len(cols))
	ptrs := make([]interface{}, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	n := 0
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return n, err
		}
		r := make([]interface{}, len(vals))
		for i, v := range vals {
			if v != nil {
				r[i] = append([]byte(nil), v...)
			}
		}
		if err := fn(r); err != nil {
			return n, err
		}
		if last != nil {
			*last = r
		}
		n++
	}
	return n, rows.Err()
}

// dumpSource reads one table of a split dump (its data files, chunk by chunk, in order): no
// load on the source. Its GTID is the backup's (its metadata). The earliest value of the
// partition column needs a first pass over the table's files.
type dumpSource struct {
	dir, schema, table string
	ncols, partPos     int // the table's columns; the partition column's position, -1 none
	part               *partitioning
	files              []string
}

func (s *dumpSource) open(ctx context.Context) (string, string, error) {
	meta, err := splitdump.ReadMetadata(s.dir)
	if err != nil {
		return "", "", err
	}
	if meta.GTID == "" {
		return "", "", fmt.Errorf("the backup %s has no GTID in its metadata: the delta cannot start from it", s.dir)
	}
	set, err := splitdump.ListFiles(s.dir, false)
	if err != nil {
		return "", "", err
	}
	for _, f := range set.Data {
		b := filepath.Base(f)
		if splitdump.SchemaFromFilename(b) == s.schema && splitdump.TableFromFilename(b) == s.table {
			s.files = append(s.files, f)
		}
	}
	from := ""
	if s.part != nil && s.partPos >= 0 && len(s.files) > 0 {
		var min int64
		found := false
		err := s.each(ctx, func(r []interface{}) error {
			if o, ok := s.part.value(r[s.partPos]); ok && (!found || o < min) {
				min, found = o, true
			}
			return nil
		})
		if err != nil {
			return "", "", err
		}
		if found {
			from = s.part.literal(min)
		}
	}
	return meta.GTID, from, nil
}

func (s *dumpSource) each(ctx context.Context, fn func([]interface{}) error) error {
	for _, f := range s.files {
		if err := ctx.Err(); err != nil {
			return err
		}
		r, closeAll, err := splitdump.OpenDecompressed(f)
		if err != nil {
			return err
		}
		err = forEachInsert(r, func(v []dumpValue) error {
			if len(v) != s.ncols {
				return fmt.Errorf("a row of %d values for the %d columns of %s.%s: the dump's table differs from the source's", len(v), s.ncols, s.schema, s.table)
			}
			row := make([]interface{}, len(v))
			for i, x := range v {
				if !x.Null {
					row[i] = x.Text
				}
			}
			return fn(row)
		})
		closeAll()
		if err != nil {
			return fmt.Errorf("%s: %w", filepath.Base(f), err)
		}
	}
	return nil
}

func (s *dumpSource) close() {}

// gtidContains: the GTID set a holds every transaction of b (MariaDB, per domain).
func gtidContains(a, b string) (bool, error) {
	if b == "" {
		return true, nil
	}
	sa, err := gmysql.ParseMariadbGTIDSet(a)
	if err != nil {
		return false, err
	}
	sb, err := gmysql.ParseMariadbGTIDSet(b)
	if err != nil {
		return false, err
	}
	return sa.Contain(sb), nil
}

// coversKnownDomains: the GTID b (a backup's, an init's: the source's) is not older than the
// position p on any domain b knows. A domain of p that b has not (a child's own domain carried in
// its gtid_slave_pos, never the source's) is not compared: the source had no transaction of it.
func coversKnownDomains(b, p string) (bool, error) {
	sb, err := gmysql.ParseMariadbGTIDSet(b)
	if err != nil {
		return false, err
	}
	sp, err := gmysql.ParseMariadbGTIDSet(p)
	if err != nil {
		return false, err
	}
	common := 0
	for domain, g := range sp.(*gmysql.MariadbGTIDSet).Sets {
		if ours, ok := sb.(*gmysql.MariadbGTIDSet).Sets[domain]; ok {
			if !ours.Contain(g) {
				return false, nil
			}
			common++
		}
	}
	// no domain in common (an empty GTID): nothing says b is not older
	return common > 0 || len(sp.(*gmysql.MariadbGTIDSet).Sets) == 0, nil
}

// initJob is one destination table to init: its -schema element (columns, key) without the
// GTID yet, the positions of its delete key in the rows, and its source.
type initJob struct {
	key    string // wire.InitKey
	elem   wire.SchemaElement
	keyPos []int
	doc    *docIDKey // the index's document id, appended to each row; nil: none
	src    rowSource
	backup bool
	// progress: the rows read so far against the source's estimate, in the status line
	name                string // the index's name
	estimate            int64
	rows                atomic.Int64
	startedAt, doneAt   string
	estSchema, estTable string // the table whose statistics estimate the total
	// partBytes: the size of one part (initPartBytes)
	partBytes int
	// version: the UUID of the version this init builds, drawn at its start when empty
	version string
	// sort: the index's sort key, each part sorted by it before its upload (sortkey.go); nil none,
	// sortNote why when one is set (WARN0385)
	sort     *sortKey
	sortNote string
	// rowsMakePartitions: its reader makes the partitions below the destination's first one as the
	// rows routed to them come (ensureBelow): the partition column's earliest value is never read
	// (capture.rowsMakePartitions)
	rowsMakePartitions bool
}

// progress is the job's line of the status (wire.InitProgress).
func (j *initJob) progress() wire.InitProgress {
	p := wire.InitProgress{Index: j.name, Table: j.elem.Schema + "." + j.elem.Table, Rows: j.rows.Load(), Estimate: j.estimate, StartedAt: j.startedAt, DoneAt: j.doneAt}
	if s, ok := j.src.(*selectSource); ok && p.DoneAt == "" && p.Rows == 0 {
		p.Waiting = s.queryWaiting(time.Now())
	}
	return p
}

func positions(cols, names []string) ([]int, error) {
	out := make([]int, len(names))
	for i, n := range names {
		out[i] = -1
		for j, c := range cols {
			if strings.EqualFold(c, n) {
				out[i] = j
			}
		}
		if out[i] < 0 {
			return nil, fmt.Errorf("column %s is not in the rows", n)
		}
	}
	return out, nil
}

// copyInitJob is the init of a table-mode copy.
func copyInitJob(src *sqlx.DB, tc *tableCopy) (*initJob, error) {
	cols := tc.columnNames()
	keyPos, err := positions(cols, tc.key)
	if err != nil {
		return nil, err
	}
	j := &initJob{key: tc.initKey(), elem: tc.schemaElement("", "", ""), keyPos: keyPos, name: tc.idx.Name, estSchema: tc.srcSchema, estTable: tc.srcTable}
	j.partBytes = initPartBytes()
	j.sort, j.sortNote = newSortKey(tc.idx, j.elem)
	partPos := -1
	if tc.part != nil {
		p, _ := positions(cols, []string{tc.part.column})
		partPos = p[0]
	}
	switch strings.ToLower(tc.idx.Init) {
	case "", wire.InitSelect:
		step := tc.idx.RangeStep
		if step <= 0 {
			step = defaultRangeStep
		}
		ss := &selectSource{db: src, schema: tc.srcSchema, table: tc.srcTable, cols: cols, key: tc.pk, step: step}
		if tc.part != nil {
			ss.partColumn, ss.part = tc.part.column, tc.part
		}
		j.src, j.elem.Source = ss, wire.InitSelect
	case wire.InitBackup:
		if tc.idx.BackupDir == "" {
			return nil, fmt.Errorf("index %s: init backup without backup_dir (the split dump to read)", tc.idx.Name)
		}
		j.src = &dumpSource{dir: tc.idx.BackupDir, schema: tc.srcSchema, table: tc.srcTable, ncols: len(cols), partPos: partPos, part: tc.part}
		j.elem.Source, j.backup = wire.InitBackup, true
	default:
		return nil, fmt.Errorf("index %s: init %q: select or backup", tc.idx.Name, tc.idx.Init)
	}
	return j, nil
}

// indexInitJob is the init of an index (always a select: its query on a snapshot).
func indexInitJob(ctx context.Context, src *sqlx.DB, meta *indexMeta) (*initJob, error) {
	if meta.idx.Init != "" && !strings.EqualFold(meta.idx.Init, wire.InitSelect) {
		return nil, fmt.Errorf("index %s: the index mode inits by select only", meta.idx.Name)
	}
	elem, err := indexSchemaElement(ctx, src, meta)
	if err != nil {
		return nil, err
	}
	keyPos, err := positions(meta.columns, meta.key)
	if err != nil {
		return nil, err
	}
	ss := &selectSource{db: src, query: meta.idx.SQL, step: meta.idx.RangeStep}
	if ss.step <= 0 {
		ss.step = defaultRangeStep
	}
	if len(meta.tables) > 0 {
		ss.drive = &meta.tables[0]
	}
	if meta.part != nil {
		ss.partColumn, ss.part = meta.part.column, meta.part
		ss.minOf = meta.partitionOrigin()
	}
	j := &initJob{key: wire.InitKey(indexID(meta.idx), meta.idx.Schema, meta.idx.Table), elem: elem, keyPos: keyPos, src: ss, name: meta.idx.Name, doc: meta.doc}
	j.partBytes = initPartBytes()
	j.sort, j.sortNote = newSortKey(meta.idx, elem)
	if len(meta.tables) > 0 {
		// the query's first table drives it (its FROM): its statistics estimate the rows
		j.estSchema, j.estTable = meta.tables[0].schema, meta.tables[0].table
	}
	return j, nil
}

// indexSchemaElement describes an index's denormalized table: a column of a source table
// takes that column's type (information_schema), an expression the type its result has;
// every column but the key may be NULL (an outer join).
func indexSchemaElement(ctx context.Context, src *sqlx.DB, meta *indexMeta) (wire.SchemaElement, error) {
	idx := meta.idx
	e := wire.SchemaElement{Name: idx.Name + "-schema", Index: indexID(idx), Mode: wire.IndexModeIndex, Schema: idx.Schema, Table: idx.Table,
		Key: append([]string(nil), meta.key...), DeleteKey: meta.key, Indexes: meta.lookups(), Source: wire.InitSelect}
	for _, t := range meta.tables {
		e.SourceKeys = append(e.SourceKeys, wire.SourceKeyColumns{Table: t.schema + "." + t.table, Columns: t.cols})
	}
	inKey := map[string]bool{}
	for _, k := range meta.key {
		inKey[k] = true
	}
	described := map[string][]dbhelper.TableColumn{}
	for _, f := range meta.fields {
		c := wire.Column{Name: f.name, Nullable: !inKey[f.name]}
		if f.orgTable != "" {
			t := f.schema + "." + f.orgTable
			if _, ok := described[t]; !ok {
				cols, err := columnsOfTable(ctx, src, f.schema, f.orgTable)
				if err != nil {
					return e, fmt.Errorf("index %s: %w", idx.Name, err)
				}
				described[t] = cols
			}
			for _, sc := range described[t] {
				if strings.EqualFold(sc.Name, f.orgName) {
					c.Type, c.Charset, c.Collation = sc.ColumnType, sc.Charset.String, sc.Collation.String
				}
			}
		}
		if c.Type == "" {
			c.Type = expressionType(f)
		}
		if c.Type == "" {
			return e, fmt.Errorf("index %s: column %s: no MariaDB type for its result type %d, cast it in the query", idx.Name, f.name, f.typ)
		}
		e.Columns = append(e.Columns, c)
	}
	if meta.doc != nil {
		var key []string
		for _, p := range meta.doc.pos {
			key = append(key, meta.columns[p])
		}
		if why := docIDRefusal(e.Columns, key); why != "" {
			return e, fmt.Errorf("index %s: %s", idx.Name, why)
		}
		e.Columns = append(e.Columns, docIDColumn())
		e.Indexes = append(e.Indexes, []string{wire.DocIDColumn})
	}
	if meta.part != nil {
		// the partition column is in meta.key already (addPartitionKey): in the PRIMARY KEY
		e.PartitionColumn, e.PartitionPeriod = meta.part.column, meta.part.period
	}
	return e, nil
}

// expressionType is the column type of an expression of the result, from its protocol type.
func expressionType(f field) string {
	unsigned := ""
	if f.flag&gmysql.UNSIGNED_FLAG != 0 {
		unsigned = " UNSIGNED"
	}
	switch f.typ {
	case gmysql.MYSQL_TYPE_TINY, gmysql.MYSQL_TYPE_SHORT, gmysql.MYSQL_TYPE_INT24, gmysql.MYSQL_TYPE_LONG, gmysql.MYSQL_TYPE_LONGLONG:
		return "BIGINT" + unsigned
	case gmysql.MYSQL_TYPE_NEWDECIMAL, gmysql.MYSQL_TYPE_DECIMAL:
		return fmt.Sprintf("DECIMAL(65,%d)", min(int(f.decimals), 30))
	case gmysql.MYSQL_TYPE_FLOAT, gmysql.MYSQL_TYPE_DOUBLE:
		return "DOUBLE"
	case gmysql.MYSQL_TYPE_DATE, gmysql.MYSQL_TYPE_NEWDATE:
		return "DATE"
	case gmysql.MYSQL_TYPE_DATETIME, gmysql.MYSQL_TYPE_TIMESTAMP, gmysql.MYSQL_TYPE_DATETIME2, gmysql.MYSQL_TYPE_TIMESTAMP2:
		if f.decimals > 0 && f.decimals <= 6 {
			return fmt.Sprintf("DATETIME(%d)", f.decimals)
		}
		return "DATETIME"
	case gmysql.MYSQL_TYPE_TIME, gmysql.MYSQL_TYPE_TIME2:
		return "TIME"
	case gmysql.MYSQL_TYPE_YEAR:
		return "YEAR"
	case gmysql.MYSQL_TYPE_VARCHAR, gmysql.MYSQL_TYPE_VAR_STRING, gmysql.MYSQL_TYPE_STRING, gmysql.MYSQL_TYPE_ENUM, gmysql.MYSQL_TYPE_SET:
		if f.flag&gmysql.BINARY_FLAG != 0 {
			return "LONGBLOB"
		}
		return "LONGTEXT"
	case gmysql.MYSQL_TYPE_TINY_BLOB, gmysql.MYSQL_TYPE_MEDIUM_BLOB, gmysql.MYSQL_TYPE_LONG_BLOB, gmysql.MYSQL_TYPE_BLOB:
		if f.flag&gmysql.BINARY_FLAG != 0 {
			return "LONGBLOB"
		}
		return "LONGTEXT"
	case gmysql.MYSQL_TYPE_JSON:
		return "JSON"
	}
	return ""
}

// initPart is the rows of the part being filled: in memory, bounded (initPartBytes).
type initPart struct {
	rows []byte
	sf   *spoolFile // the rows written to a spool file instead (spoolDir set)
	n    int64
	size int // the bytes counted without holding them (a part's total over its partitions)
}

// full: the part reached bytes (its rows' encoded size; 0: initPartBytes).
func (p *initPart) full(bytes int) bool {
	if bytes <= 0 {
		bytes = initPartBytes()
	}
	return len(p.rows)+p.size >= bytes
}

// initSplit routes an init's rows to their destination partition: the partition column's place in
// a row and the destination's first period (the one the reader makes it from: firstValue), the
// same routing as the reader's (partitioning.route). nil: the destination is not partitioned.
type initSplit struct {
	p   *partitioning
	pos int
	// first: the destination's first period, known once the earliest value is (resolve; ready
	// closed); until then each row goes to its own period and the lowest one routed is kept (seen,
	// seenFrom: the row's value), so the first period never passes a row routed before it
	mu       sync.Mutex
	known    bool
	first    int64
	ready    chan struct{}
	seen     int64
	seenFrom string
	seenAny  bool
	// unbounded: no earliest value is ever read (initJob.rowsMakePartitions): each row goes to its
	// own period, the reader making the lower partitions; a NULL is held (initNullPart) until the
	// init-end, then goes to the lowest period routed (lowest), the destination's first partition
	unbounded bool
	// from: the earliest value resolve settled on (the -schema element's PartitionFrom), set
	// before ready is closed
	from string
}

// newInitSplit is the split of the init of e (from: the earliest value it holds), nil when its
// destination is not partitioned.
func newInitSplit(e wire.SchemaElement, from string) (*initSplit, error) {
	if e.PartitionColumn == "" {
		return nil, nil
	}
	p, err := newPartitioning(wire.Index{Name: e.Index, PartitionColumn: e.PartitionColumn, PartitionPeriod: e.PartitionPeriod})
	if err != nil || p == nil {
		return nil, err
	}
	pos := slices.IndexFunc(e.Columns, func(c wire.Column) bool { return strings.EqualFold(c.Name, e.PartitionColumn) })
	if pos < 0 {
		return nil, fmt.Errorf("init of %s.%s: no column %s to partition by", e.Schema, e.Table, e.PartitionColumn)
	}
	return &initSplit{p: p, pos: pos, known: true, first: p.start(p.firstValue(from, time.Now().UTC()))}, nil
}

// newLazyInitSplit is the split of the init of e whose earliest value is read beside its rows
// (selectSource.earliest): resolve gives it.
func newLazyInitSplit(e wire.SchemaElement) (*initSplit, error) {
	s, err := newInitSplit(e, "")
	if s == nil || err != nil {
		return s, err
	}
	s.known, s.first, s.ready = false, 0, make(chan struct{})
	return s, nil
}

// resolve sets the destination's first period from the source's earliest value from ("" none):
// its period, or the lowest period a row already went to when lower. It returns the earliest value
// the -schema element carries (PartitionFrom).
func (s *initSplit) resolve(from string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.known {
		return from
	}
	first := s.p.start(s.p.firstValue(from, time.Now().UTC()))
	if s.seenAny && s.seen < first {
		first, from = s.seen, s.seenFrom
	}
	s.first, s.known, s.from = first, true, from
	close(s.ready)
	return from
}

// initNullPart is the key, in an init's parts, of the rows whose partition value is NULL while the
// destination's first partition is not known (initSplit.unbounded): held from part to part, and
// sent with the init-end to the lowest period routed.
const initNullPart = "\x00null"

// lowest is the partition of the lowest period an unbounded split routed a row to, the current
// period's when none (the one the reader makes the destination from).
func (s *initSplit) lowest() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.seenAny {
		return s.p.name(s.seen)
	}
	return s.p.name(s.p.start(s.p.firstValue("", time.Now().UTC())))
}

// route is the partition of a row whose partition value is v (nil a NULL).
func (s *initSplit) route(v interface{}) string {
	o, ok := s.p.value(v)
	if s.unbounded {
		if !ok {
			return initNullPart
		}
		st := s.p.start(o)
		s.mu.Lock()
		if !s.seenAny || st < s.seen {
			s.seen, s.seenAny = st, true
		}
		s.mu.Unlock()
		return s.p.name(st)
	}
	if !ok && s.ready != nil {
		<-s.ready // a NULL goes to the first period: known once the earliest value is
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.known {
		return s.p.route(v, s.first)
	}
	st := s.p.start(o)
	if !s.seenAny || st < s.seen {
		s.seen, s.seenAny = st, true
		switch x := v.(type) {
		case []byte:
			s.seenFrom = string(x)
		case string:
			s.seenFrom = x
		}
	}
	return s.p.name(st)
}

// ofRaw is of for a row of raw values (nil a NULL).
func (s *initSplit) ofRaw(vals [][]byte) string {
	if s == nil {
		return ""
	}
	var v interface{}
	if s.pos < len(vals) && vals[s.pos] != nil {
		v = vals[s.pos]
	}
	return s.route(v)
}

// of is the partition of a row (its values, nil a NULL), "" when not partitioned.
func (s *initSplit) of(r []interface{}) string {
	if s == nil {
		return ""
	}
	var v interface{}
	if s.pos < len(r) && r[s.pos] != nil {
		v = r[s.pos]
	}
	return s.route(v)
}

// runInit publishes an init through the transport: its -schema element (the GTID and the
// earliest partition value set), then its parts, the last one marked; publish gives each
// manifest the next sequence. before checks the init's GTID before anything is published (a
// backup older than the feed's position is refused). It returns the init's GTID.
func runInit(ctx context.Context, j *initJob, before func(gtid string) error, publish func(wire.Manifest, map[string][]byte) error) (string, error) {
	defer j.src.close()
	// the sort key's note of this table: set again by this build (WARN0385 until it is gone)
	setSortKeyNote(j.name, j.elem.Schema+"."+j.elem.Table, j.sortNote)
	gtid, from, err := j.src.open(ctx)
	if err != nil {
		return "", fmt.Errorf("init of %s.%s: %w", j.elem.Schema, j.elem.Table, err)
	}
	if err := before(gtid); err != nil {
		return "", err
	}
	elem := j.elem
	// every init builds a new version of its destination table (version.go)
	elem.GTID, elem.PartitionFrom, elem.Version = gtid, from, j.version
	if elem.Version == "" {
		elem.Version = NewVersionUUID()
	}
	// a partitioned destination: the rows split per destination partition here, one file each,
	// the reader writing each into its partition's table (CDC_S3_STREAM.md, decided 1). A select
	// reads the partition column's earliest value beside its rows (earliest): the rows flow at once,
	// split by their own period, and the -schema element (its PartitionFrom: the reader's first
	// partition) is published once that value is known, before the first part (publishSchema)
	var split *initSplit
	var err2 error
	es, lazy := j.src.(*selectSource)
	lazy = lazy && elem.PartitionColumn != "" && es.partColumn != ""
	var fromErr error
	if lazy && j.rowsMakePartitions {
		// no earliest value at all: the reader makes the lower partitions from the rows' own
		// periods as they come (the init reads every row; a MIN beside them was a second full scan
		// of the source, competing with the readers: 110 s against 98 s on dev3, 09/12)
		lazy = false
		if split, err2 = newLazyInitSplit(elem); err2 != nil {
			return "", err2
		}
		split.unbounded = true
		elem.PartitionFrom = ""
	} else if lazy {
		if split, err2 = newLazyInitSplit(elem); err2 != nil {
			return "", err2
		}
		ectx, ecancel := context.WithCancel(ctx)
		defer ecancel()
		go func() {
			v, err := es.earliest(ectx)
			if err != nil {
				fromErr = fmt.Errorf("init of %s.%s: the earliest value of %s: %w", elem.Schema, elem.Table, elem.PartitionColumn, err)
			}
			split.resolve(v) // also on an error: a NULL row waiting for it goes on
		}()
	} else if split, err2 = newInitSplit(elem, from); err2 != nil {
		return "", err2
	}
	var schemaMu sync.Mutex
	schemaDone := false
	publishSchema := func() error {
		schemaMu.Lock()
		defer schemaMu.Unlock()
		if schemaDone {
			return nil
		}
		if lazy {
			select {
			case <-split.ready:
			case <-ctx.Done():
				return ctx.Err()
			}
			if fromErr != nil {
				return fromErr
			}
			elem.PartitionFrom = split.from // set before ready was closed
		}
		if err := publish(wire.Manifest{Schema: &elem}, nil); err != nil {
			return err
		}
		schemaDone = true
		return nil
	}
	if !lazy {
		if err := publishSchema(); err != nil {
			return "", err
		}
	}
	parts := map[string]*initPart{}
	var total initPart // the part's rows and bytes, every partition counted
	defer func() {
		// a part not handed out (an error): its spooled files removed
		for _, pp := range parts {
			if pp.sf != nil {
				pp.sf.release()
			}
		}
	}()
	n := 0
	var line []byte // a row encoded, before it goes to its partition's spool file
	// cut takes the part being filled out: its manifest and its partitions' rows; send maps its
	// spooled files and hands it to publish
	cut := func(last bool) cutPart {
		n++
		m := wire.Manifest{Init: &wire.InitPart{Index: elem.Index, Schema: elem.Schema, Table: elem.Table, Part: n, Last: last, GTID: gtid}}
		if last {
			m.Init.Rows = j.rows.Load() // the init-end: the rows read, checked by the reader
		}
		// the NULL rows of an unbounded split: held until the init-end, then sent to its lowest
		// period (initNullPart)
		held := parts[initNullPart]
		delete(parts, initNullPart)
		for _, name := range slices.Sorted(maps.Keys(parts)) {
			suffix := ""
			if name != "" {
				suffix = "." + name
			}
			// the rows only: the keys, when a build needs them, are taken from the rows
			// (KeyPositions, CDC_S3_STREAM.md "The load speed of a build", 1)
			m.Tables = append(m.Tables, wire.TableFiles{Schema: elem.Schema, Table: elem.Table, KeyColumns: elem.DeleteKey, KeyPositions: j.keyPos, InsertRows: parts[name].n, Partition: name,
				Inserts: fmt.Sprintf("init-%d%s.inserts.tsv", n, suffix)})
		}
		c := cutPart{m: m, parts: parts}
		if held != nil && last {
			f := fmt.Sprintf("init-%d.null.inserts.tsv", n)
			m.Tables = append(m.Tables, wire.TableFiles{Schema: elem.Schema, Table: elem.Table, KeyColumns: elem.DeleteKey, KeyPositions: j.keyPos, InsertRows: held.n, Partition: split.lowest(), Inserts: f})
			c.m, c.parts[initNullPart], c.fileKey = m, held, map[string]string{f: initNullPart}
			held = nil
		}
		parts, total = map[string]*initPart{}, initPart{}
		if held != nil {
			parts[initNullPart] = held
		}
		return c
	}
	send := func(c cutPart) error {
		if err := j.sort.sortCut(c); err != nil {
			for _, pp := range c.parts {
				if pp.sf != nil {
					pp.sf.release()
				}
			}
			return fmt.Errorf("init of %s.%s: %w", elem.Schema, elem.Table, err)
		}
		files := map[string][]byte{}
		var held []*spoolFile
		var err error
		for _, t := range c.m.Tables {
			key := t.Partition
			if k, ok := c.fileKey[t.Inserts]; ok {
				key = k
			}
			pp := c.parts[key]
			files[t.Inserts] = pp.rows
			if pp.sf != nil {
				held = append(held, pp.sf)
				if err == nil {
					files[t.Inserts], err = pp.sf.mapped()
				}
			}
		}
		holdSpool(files, held)
		if err != nil {
			releaseSpool(files)
			return err
		}
		defer timeStage(stageHandOff)()
		if err := publishSchema(); err != nil { // the -schema element before the first part
			releaseSpool(files)
			return err
		}
		if err := publish(c.m, files); err != nil {
			releaseSpool(files) // not handed to an upload
			return err
		}
		return nil
	}
	flush := func(last bool) error { return send(cut(last)) }
	want := len(elem.Columns)
	if j.doc != nil {
		want-- // the document id, appended to each row
	}
	// a part's partition, made when its first rows come (spooled when the spool is set)
	partOf := func(name string) (*initPart, error) {
		pp := parts[name]
		if pp == nil {
			pp = &initPart{}
			if spoolDir != "" {
				// written to its file as it is encoded: a part of a gigabyte never in memory
				var err error
				if pp.sf, err = newSpoolFile(); err != nil {
					return nil, err
				}
			}
			parts[name] = pp
		}
		return pp, nil
	}
	// the readers encode their own ranges (eachEncoded): the rows go into the part a range at a time
	if es, ok := j.src.(*selectSource); ok {
		enc := func(c *encodedChunk, vals [][]byte) error {
			if len(vals) != want {
				return fmt.Errorf("a row of %d values for the %d columns of %s.%s", len(vals), want, elem.Schema, elem.Table)
			}
			name := split.ofRaw(vals)
			b := wire.EncodeTSVBytes(c.parts[name], vals)
			if j.doc != nil {
				var err error
				b[len(b)-1] = '\t' // the document id, the row's last column
				if b, err = j.doc.idOfRaw(b, vals); err != nil {
					return err
				}
				b = append(b, '\n')
			}
			c.parts[name] = b
			c.rows[name]++
			return nil
		}
		// a chunk's rows appended to their partitions' files of the part being filled
		appendChunk := func(c *encodedChunk) error {
			defer func(start time.Time) { stages.add(stageEncode, time.Since(start)) }(time.Now())
			for _, name := range slices.Sorted(maps.Keys(c.parts)) {
				pp, err := partOf(name)
				if err != nil {
					return err
				}
				data := c.parts[name]
				if pp.sf != nil {
					if _, err := pp.sf.Write(data); err != nil {
						return err
					}
				} else {
					pp.rows = append(pp.rows, data...)
				}
				pp.n += c.rows[name]
				total.n += c.rows[name]
				total.size += len(data)
				j.rows.Add(c.rows[name])
			}
			return nil
		}
		used, err := es.eachEncoded(ctx, enc, func(c *encodedChunk) error {
			if err := appendChunk(c); err != nil {
				return err
			}
			if total.full(j.partBytes) {
				return flush(false)
			}
			return nil
		})
		if !used && spoolMaxBytes() > 0 {
			// one session: one streamed SELECT, its parts queued on disk for their upload, the
			// init-end sent after them
			if used, err = streamInit(ctx, es, enc, appendChunk, func() bool { return total.full(j.partBytes) }, cut, send); used {
				if err != nil {
					return "", fmt.Errorf("init of %s.%s: %w", elem.Schema, elem.Table, err)
				}
				return gtid, nil
			}
		}
		if used {
			if err != nil {
				return "", fmt.Errorf("init of %s.%s: %w", elem.Schema, elem.Table, err)
			}
			return gtid, flush(true)
		}
	}
	err = j.src.each(ctx, func(r []interface{}) error {
		if len(r) != want {
			return fmt.Errorf("a row of %d values for the %d columns of %s.%s", len(r), want, elem.Schema, elem.Table)
		}
		if j.doc != nil {
			var err error
			if r, err = j.doc.appendTo(r); err != nil {
				return err
			}
		}
		j.rows.Add(1)
		pp, err := partOf(split.of(r))
		if err != nil {
			return err
		}
		if pp.sf != nil {
			line = wire.EncodeTSV(line[:0], r)
			if _, err := pp.sf.Write(line); err != nil {
				return err
			}
			total.size += len(line)
		} else {
			before := len(pp.rows)
			pp.rows = wire.EncodeTSV(pp.rows, r)
			total.size += len(pp.rows) - before
		}
		pp.n++
		total.n++
		if total.full(j.partBytes) {
			return flush(false)
		}
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("init of %s.%s: %w", elem.Schema, elem.Table, err)
	}
	return gtid, flush(true)
}

// initJobs are the inits of cfg's indexes and copies the State has not published whole yet.
func initJobs(ctx context.Context, src *sqlx.DB, metas []*indexMeta, copies []*tableCopy, published map[string]string) ([]*initJob, error) {
	var jobs []*initJob
	for _, m := range metas {
		if _, ok := published[wire.InitKey(indexID(m.idx), m.idx.Schema, m.idx.Table)]; ok {
			continue
		}
		j, err := indexInitJob(ctx, src, m)
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, j)
	}
	for _, tc := range copies {
		if _, ok := published[tc.initKey()]; ok {
			continue
		}
		j, err := copyInitJob(src, tc)
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, j)
	}
	return jobs, nil
}

// startGTID is where a feed without a position starts: the configured start, else the
// oldest backup an init reads (the delta must cover every transaction after it), else the
// source's current position (read before any snapshot of an init: nothing is missed).
func startGTID(ctx context.Context, src *sqlx.DB, cfg wire.Config, jobs []*initJob) (string, error) {
	if cfg.StartGTID != "" {
		return cfg.StartGTID, nil
	}
	oldest := ""
	for _, j := range jobs {
		d, ok := j.src.(*dumpSource)
		if !ok {
			continue
		}
		meta, err := splitdump.ReadMetadata(d.dir)
		if err != nil {
			return "", err
		}
		if meta.GTID == "" {
			return "", fmt.Errorf("the backup %s has no GTID in its metadata", d.dir)
		}
		if oldest == "" {
			oldest = meta.GTID
			continue
		}
		older, err := gtidContains(oldest, meta.GTID)
		if err != nil {
			return "", err
		}
		if older {
			oldest = meta.GTID
		} else if newer, _ := gtidContains(meta.GTID, oldest); !newer {
			return "", fmt.Errorf("the backups the inits read (%s, %s) are not on one line of GTIDs", oldest, meta.GTID)
		}
	}
	if oldest != "" {
		return oldest, nil
	}
	conn, err := src.Connx(ctx)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	g, q, err := dbhelper.SelectGTIDCurrentPos(ctx, conn)
	if err != nil {
		return "", fmt.Errorf("%w (%s)", err, q)
	}
	return g, nil
}

// runInits publishes the inits not published yet, before the binlog is read: the delta
// starts at the State's GTID, which no init's GTID precedes (a backup older than it is refused:
// the transactions between the two would be lost).
func (c *capture) runInits(ctx context.Context, src *sqlx.DB, metas []*indexMeta, copies []*tableCopy) error {
	jobs, err := c.pendingInits(ctx, src, metas, copies)
	if err != nil || len(jobs) == 0 {
		return err
	}
	return c.runInitJobs(ctx, src, jobs)
}

// pendingInits are the inits of metas and copies not published whole yet (an index no longer
// configured forgotten from the State).
func (c *capture) pendingInits(ctx context.Context, src *sqlx.DB, metas []*indexMeta, copies []*tableCopy) ([]*initJob, error) {
	c.mu.Lock()
	known := map[string]bool{}
	for _, m := range metas {
		known[wire.InitKey(indexID(m.idx), m.idx.Schema, m.idx.Table)] = true
	}
	for _, tc := range copies {
		known[tc.initKey()] = true
	}
	for k := range c.state.Inits {
		if !known[k] {
			delete(c.state.Inits, k) // an index no longer configured: put back, it starts again
		}
	}
	published := maps.Clone(c.state.Inits)
	c.mu.Unlock()
	return initJobs(ctx, src, metas, copies, published)
}

// runInitJobs publishes jobs into the live stream, one after the other, before the binlog is read.
func (c *capture) runInitJobs(ctx context.Context, src *sqlx.DB, jobs []*initJob) error {
	var err error
	c.mu.Lock()
	// the initial copy's start and end, in the State: what the stream's status shows
	c.state.InitStartedAt, c.state.InitDoneAt = time.Now().UTC().Format(time.RFC3339), ""
	if c.state.GTID == "" {
		g, err := startGTID(ctx, src, c.cfg, jobs)
		if err != nil {
			c.mu.Unlock()
			return fmt.Errorf("the feed's start position: %w", err)
		}
		c.state.GTID, c.gtid = g, g
	}
	position := c.state.GTID
	for _, j := range jobs {
		if j.estTable != "" {
			j.estimate, _, _ = dbhelper.EstimateTableRows(ctx, src, j.estSchema, j.estTable) // 0 unknown
		}
	}
	c.inits = jobs
	c.mu.Unlock()
	for _, j := range jobs {
		c.mu.Lock()
		j.startedAt = time.Now().UTC().Format(time.RFC3339)
		c.mu.Unlock()
		c.describe(fmt.Sprintf("init of %s.%s (%s)", j.elem.Schema, j.elem.Table, j.elem.Source))
		before := func(gtid string) error {
			if !j.backup {
				return nil
			}
			ok, err := coversKnownDomains(gtid, position)
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("init of %s.%s: the backup's GTID %s is older than the feed's position %s: take a new backup, or init by select", j.elem.Schema, j.elem.Table, gtid, position)
			}
			return nil
		}
		stopCollect := collectEvery(&c.mu, func() *pusher { return c.push })
		j.rowsMakePartitions = c.rowsMakePartitions()
		gtid, err := runInit(ctx, j, before, func(m wire.Manifest, files map[string][]byte) error {
			c.mu.Lock()
			defer c.mu.Unlock()
			if err := c.publishLocked(m, files); err != nil {
				return err
			}
			if m.Schema == nil {
				return nil
			}
			// the init-start published: a restart from now on finds the init interrupted and
			// marks its checkpoints stale (markInterruptedInit)
			c.state.InitFrom = c.state.Seq
			return c.saveState()
		})
		stopCollect()
		if err != nil {
			return err
		}
		c.mu.Lock()
		if c.state.Inits == nil {
			c.state.Inits = map[string]string{}
		}
		c.state.Inits[j.key] = gtid
		c.state.InitFrom = 0
		j.doneAt = time.Now().UTC().Format(time.RFC3339)
		err = c.saveState()
		c.mu.Unlock()
		if err != nil {
			return err
		}
	}
	c.mu.Lock()
	c.state.InitDoneAt = time.Now().UTC().Format(time.RFC3339)
	err = c.saveState()
	c.mu.Unlock()
	if err != nil {
		return err
	}
	c.describe("")
	return nil
}

// markInterruptedInit: an init whose publishing a stop interrupted (State.InitFrom set) left
// its checkpoints in the stream, from its init-start to the last one published (lastSeq), not
// all applied yet; it is published again from its -schema element. Its checkpoints are marked
// stale in the transport before anything else runs, so the reader skips them instead of
// applying parts the new init replaces (an index's restart in the middle of its init applied
// 11 minutes of old parts before the new init emptied the table, 04/12). Only the
// interrupted init's checkpoints: an init in progress is published alone (the inits run before
// the binlog is read), so nothing else lies in that range.
func markInterruptedInit(tr Transport, state *wire.State, statePath string, lastSeq int64) error {
	if state.InitFrom <= 0 {
		return nil
	}
	if lastSeq >= state.InitFrom {
		if err := tr.MarkStale(wire.SeqRange{From: state.InitFrom, To: lastSeq}); err != nil {
			return fmt.Errorf("the checkpoints %d to %d of an interrupted init, marked stale: %w", state.InitFrom, lastSeq, err)
		}
	}
	state.InitFrom = 0
	return wire.WriteState(statePath, *state)
}

// describe sets the status's description.
func (c *capture) describe(d string) {
	c.mu.Lock()
	c.st.Description = d
	c.mu.Unlock()
}

// rowsMakePartitions: this capture's reader makes the partitions below its destination's first one
// as the rows routed to them come (partitionedTable.ensureBelow), so its inits never read the
// partition column's earliest value: a reader in this process (a publisher of a stream read
// elsewhere cannot tell its readers' destination) whose destination is not a VersionKeeper (S3:
// its partitions live in objects of its own, a Spider front).
func (c *capture) rowsMakePartitions() bool {
	return c.ap != nil && c.ap.keeper() == nil
}
