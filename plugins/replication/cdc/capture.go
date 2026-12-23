// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// Package cdc is the CDC core of the replication plugins (#2015, doc/implementation/cluster/
// CDC_CORE.md): a library each destination plugin (replplugin-<name>) is built with, its own
// Go module so a plugin kept in another repository imports it at a tag. A plugin brings a
// Destination (making its tables, applying a checkpoint to them) and calls Main.
//
// The capture: started before the child's seed, it reads on stdin the rows of the carried
// tables the restore parses from the parent's splitdump backup (ColumnStore), then the
// restore's end, with the backup's GTID and the tables carried; or, when its State says the
// restore is done, it starts at once. It reads the source's binlog from that GTID (go-mysql
// canal, MariaDB compressed events included). Everything it receives is accumulated per period
// and written as a checkpoint at a transaction boundary: per table the keys to delete and the
// rows to load. A period ends at its time or its size, whichever is reached first:
// batch_timeout_ms or batch_mb on the binlog, restore_batch_timeout_ms or restore_batch_mb
// during the restore. It pauses while the checkpoints not yet applied exceed max_pending_mb:
// its stdin is not read, the restore slows down; the binlog is not read.
//
// The apply (apply.go): the checkpoints, in order, to the destination, or to the InnoDB staging
// merged at merge_interval_ms (staging.go). Supervised by replication-manager, its passwords
// in its environment; a wire.Status JSON line on stdout per period; its position in its State
// file, written after each checkpoint, so a restart re-reads what no checkpoint holds yet. A
// restart during the restore cannot resume it: a new seed is needed.
package cdc

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/go-mysql-org/go-mysql/canal"
	"github.com/go-mysql-org/go-mysql/mysql"
	"github.com/go-mysql-org/go-mysql/replication"
	"github.com/go-mysql-org/go-mysql/schema"
	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/utils/dbhelper"
)

type capture struct {
	canal.DummyEventHandler
	cfg       wire.Config
	statePath string
	c         *canal.Canal
	w         Transport // where the checkpoints go: the seam to the apply

	// besides: the init keys built as versions beside the live stream (versionBuiltBeside), a
	// copy of the State's taken at each save, read without mu (held across a drain)
	besides atomic.Pointer[map[string]bool]

	mu       sync.Mutex
	state    wire.State
	bufs     map[string]*tableBuf
	rows     int   // rows buffered in the period
	size     int64 // bytes received in the period: the restore's INSERTs, the binlog's row events
	opened   time.Time
	maxSize  int64         // the period's size
	maxAge   time.Duration // the period's time
	inTx     bool          // between a transaction's first row and its XID
	flushDue bool          // the period ended inside a transaction
	gtid     string
	lastTS   uint32 // source time of the last captured transaction
	firstTS  uint32 // source time of the period's first transaction (the link's delay)
	st       wire.Status
	keyErrs  map[string]bool
	ap       *applier // what the apply did, in the status
	// pausedMB: the checkpoints waiting while the capture is paused on max_pending_mb, 0 when
	// it is not; set without c.mu, which the paused capture holds
	pausedMB atomic.Int64
	last     atomic.Pointer[wire.Status] // the last status line, printed again while paused
	txCap    int64                       // a source transaction larger than this stops the plugin
	txSize   int64                       // the row events of the current transaction
	// the denormalize mode: the source tables of the indexes, and the open
	// micro_checkpoint_pack, per source table
	packTables map[string]bool
	packs      map[string]*packBuf
	// the table mode: the source tables copied (lower schema.table), their key the source's
	// primary key and the partition column
	copies    map[string][]*tableCopy
	copyOrder []*tableCopy
	// the DDL being read: its transaction's GTID, the tables it changes (OnTableChanged)
	txGTID    string
	ddlTables []string
	// initSrc: the source the inits read, nil when there is no index
	initSrc *sqlx.DB
	// rowKeys: the row key of the indexes' and copies' source tables (lower schema.table)
	rowKeys map[string][]string
	// inits: the inits of this run, their progress in the status line (set under mu)
	inits []*initJob
	// versionOf: the UUID of the version this capture is the second cursor of (its path), "" for
	// the live capture
	versionOf string
	// root: the stream's root, whose version paths hold the live stream (w) and the versions
	// being built; metas: the indexes resolved on the source (their inits built again); repoint:
	// a version switched in, the live capture moved to its path (runBinlog)
	root    Transport
	metas   []*indexMeta
	repoint chan repointReq
	// unpackMetas: the indexes whose delta this capture unpacks at each cut (the live and, for a
	// changed definition, the new one; a version's cursor: the new one)
	unpackMetas []*indexMeta
	// push: the concurrent uploads of w's checkpoints (push.go), made at the first checkpoint of a
	// path, nil after a move to another path; committedGTID: the GTID of push's committed checkpoint
	push          *pusher
	committedGTID string
}

// noteTS records the source time of a transaction captured: the last one's, and the period's
// first one's (the delay of the checkpoint it goes into).
func (c *capture) noteTS(ts uint32) {
	c.lastTS = ts
	if c.firstTS == 0 {
		c.firstTS = ts
	}
}

// copyList is the table-mode copies, in the config's order.
func (c *capture) copyList() []*tableCopy { return c.copyOrder }

// copyOf is the first table-mode copy of a source table, nil when none (one source table may
// be copied by several indexes).
func (c *capture) copyOf(schema, table string) *tableCopy {
	if l := c.copies[strings.ToLower(schema+"."+table)]; len(l) > 0 {
		return l[0]
	}
	return nil
}

// copyKeyNames is the key a source table's rows are found by when table-mode indexes copy it:
// its primary key, then the partition column of each copy that is not in it (the deletes then
// reach one partition of every partitioned copy; every copy holds every column).
func (c *capture) copyKeyNames(schema, table string) []string {
	var out []string
	for _, tc := range c.copies[strings.ToLower(schema+"."+table)] {
		for _, k := range tc.key {
			if !slices.ContainsFunc(out, func(o string) bool { return strings.EqualFold(o, k) }) {
				out = append(out, k)
			}
		}
	}
	return out
}

func (c *capture) buf(t *schema.Table) *tableBuf {
	k := t.Schema + "." + t.Name
	b, ok := c.bufs[k]
	if !ok || b.t != t {
		// a new table, or its schema changed (a DDL): a new buffer is fine once the old
		// one was flushed; within a period the old buffer keeps its rows
		if ok && !b.empty() {
			return b
		}
		b = newTableBuf(t)
		if names := c.copyKeyNames(t.Schema, t.Name); len(names) > 0 && b.keyed() {
			// a partitioned copy: its rows are found by the destination's key, the
			// partition column with the primary key (the delete reaches one partition)
			b.key = copyKey(t, names, b.key)
		}
		c.bufs[k] = b
	}
	return b
}

func (c *capture) tsv(t *schema.Table, r []interface{}) row {
	out := make(row, len(t.Columns))
	for i := range t.Columns {
		if i < len(r) {
			out[i] = tsvField(&t.Columns[i], r[i])
		}
	}
	return out
}

// rowKey gives an index's or a copy's source table that has no primary key the unique key of
// NOT NULL columns the feed resolved for it (canal knows a PRIMARY only): its rows are then found
// by it, in the pack as in the copy. The table is canal's cached one, kept until its next DDL.
func (c *capture) rowKey(t *schema.Table) {
	if len(t.PKColumns) > 0 {
		return
	}
	names := c.rowKeys[strings.ToLower(t.Schema+"."+t.Name)]
	if len(names) == 0 {
		return
	}
	pos := make([]int, len(names))
	for i, n := range names {
		if pos[i] = t.FindColumn(n); pos[i] < 0 {
			return
		}
	}
	t.PKColumns = pos
}

// OnRow buffers the rows of an event in the period.
func (c *capture) OnRow(e *canal.RowsEvent) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.rowKey(e.Table)
	packed := c.pack(e)
	if !c.cfg.Matches(e.Table.Schema, e.Table.Name) && c.copyOf(e.Table.Schema, e.Table.Name) == nil {
		if !packed {
			c.st.Skipped += int64(len(e.Rows))
			return nil
		}
		c.inTx = true
		c.noteTS(e.Header.Timestamp)
		c.rows += len(e.Rows)
		return c.addRowEvent(int64(e.Header.EventSize))
	}
	c.inTx = true
	c.noteTS(e.Header.Timestamp)
	b := c.buf(e.Table)
	if b.keyErr != nil && e.Action != canal.InsertAction {
		// updates and deletes cannot be applied: said once, rows counted as skipped
		name := e.Table.Schema + "." + e.Table.Name
		if !c.keyErrs[name] {
			c.keyErrs[name] = true
			c.st.Description = b.keyErr.Error()
		}
		c.st.Skipped += int64(len(e.Rows))
		return nil
	}
	switch e.Action {
	case canal.InsertAction:
		for _, r := range e.Rows {
			b.insert(c.tsv(e.Table, r))
			c.st.Inserts++
		}
	case canal.DeleteAction:
		for _, r := range e.Rows {
			b.remove(c.tsv(e.Table, r))
			c.st.Deletes++
		}
	case canal.UpdateAction:
		for i := 0; i+1 < len(e.Rows); i += 2 {
			b.remove(c.tsv(e.Table, e.Rows[i]))
			b.insert(c.tsv(e.Table, e.Rows[i+1]))
			c.st.Updates++
		}
	}
	c.rows += len(e.Rows)
	return c.addRowEvent(int64(e.Header.EventSize))
}

// addRowEvent counts a row event of the current transaction: the period closes at the
// transaction's end once it reached batch_mb; a transaction larger than the pending bound would
// be held whole in memory (F4): the plugin stops and says so. The transaction's own size, not
// the period's, is what the cap compares (txSize, back to 0 at each transaction's start).
func (c *capture) addRowEvent(size int64) error {
	c.size += size
	c.txSize += size
	if c.txCap > 0 && c.txSize > c.txCap {
		return fmt.Errorf("a source transaction of more than %d MB of row events (max_pending_mb): too large for one checkpoint", c.txCap>>20)
	}
	if c.size >= c.maxSize {
		c.flushDue = true // at the transaction's end
	}
	return nil
}

// pack records a rows event of an index's source table in the open micro_checkpoint_pack;
// false when the table is no index's.
func (c *capture) pack(e *canal.RowsEvent) bool {
	name := e.Table.Schema + "." + e.Table.Name
	if !c.packTables[name] {
		return false
	}
	b, ok := c.packs[name]
	if !ok || b.t != e.Table {
		if !ok || b.empty() {
			b = newPackBuf(e.Table)
			c.packs[name] = b
		}
	}
	b.pack(e.Action, e.Rows)
	c.st.Packed += int64(len(e.Rows))
	return true
}

func (c *capture) OnXID(_ *replication.EventHeader, _ mysql.Position) error {
	c.mu.Lock()
	c.inTx, c.txSize = false, 0
	c.mu.Unlock()
	return nil
}

// OnGTID: a transaction starts, so the previous one ended, also one without an XID (a
// COMMIT of a non-transactional table): a period due closes there.
func (c *capture) OnGTID(_ *replication.EventHeader, e mysql.BinlogGTIDEvent) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.inTx, c.txSize = false, 0
	c.txGTID, c.ddlTables = "", nil
	if e != nil {
		if g, err := e.GTIDNext(); err == nil && g != nil {
			c.txGTID = g.String()
		}
	}
	if c.flushDue {
		return c.flushLocked()
	}
	return nil
}

// OnPosSynced follows the GTID after each transaction, and closes the period there when its
// time is over.
func (c *capture) OnPosSynced(_ *replication.EventHeader, _ mysql.Position, set mysql.GTIDSet, _ bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if set != nil {
		c.gtid = set.String()
	}
	if c.inTx {
		return nil
	}
	if c.flushDue {
		return c.flushLocked()
	}
	return nil
}

// OnTableChanged collects the tables the DDL being read changes (canal tells each one before
// OnDDL).
func (c *capture) OnTableChanged(_ *replication.EventHeader, schema, table string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ddlTables = append(c.ddlTables, schema+"."+table)
	return nil
}

// OnDDL: a DDL on the source. On a table of an index it closes the open micro checkpoint
// and is published as its own element (none mixes rows from before and after it); the
// apply hands it to the destination. On another carried table, replication-manager raises
// a state: the copy keeps the old structure.
func (c *capture) OnDDL(_ *replication.EventHeader, _ mysql.Position, q *replication.QueryEvent) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.st.LastDDL = truncate(string(q.Query), 200)
	c.st.Description = "a DDL on the source is not applied to the destination: " + c.st.LastDDL
	tables := c.ddlTables
	c.ddlTables = nil
	var ours []string
	for _, t := range tables {
		s, n, _ := strings.Cut(t, ".")
		if c.packTables[t] || c.copyOf(s, n) != nil {
			ours = append(ours, t)
		}
	}
	if len(ours) == 0 {
		return nil
	}
	if err := c.flushLocked(); err != nil {
		return err
	}
	after := c.gtid
	if c.txGTID != "" {
		if set, err := mysql.ParseMariadbGTIDSet(c.gtid); err == nil {
			if err := set.(*mysql.MariadbGTIDSet).Update(c.txGTID); err == nil {
				after = set.String()
			}
		}
	}
	e := wire.DDLElement{Statement: string(q.Query), Schema: string(q.Schema), Tables: ours, GTID: after}
	if err := c.publishLocked(wire.Manifest{GTID: after, DDL: &e}, nil); err != nil {
		return fmt.Errorf("the DDL element: %w", err)
	}
	c.gtid, c.state.GTID = after, after
	return c.savePosition()
}

// publishLocked publishes an element that is not the delta (a -schema element, an init part,
// a DDL) with the next sequence; its GTID, when unset, the capture's position. It is numbered now
// and uploaded beside the others (push.go): its size is counted once it is committed.
func (c *capture) publishLocked(m wire.Manifest, files map[string][]byte) error {
	seq := c.state.Seq + 1
	m.Seq = seq
	if m.GTID == "" {
		m.GTID = c.state.GTID
	}
	if err := c.publish(m, files, func(n int64) error {
		c.state.CountCheckpoint(n)
		return nil
	}); err != nil {
		return fmt.Errorf("checkpoint %d: %w", seq, err)
	}
	c.state.Seq = seq
	return nil
}

func (c *capture) String() string { return "replplugin-cdc" }

// publish hands checkpoint m to the uploads of the capture's transport (push.go); commit runs, in
// sequence order, once it and every earlier one are uploaded, after the live stream's counters
// (none for a version's second cursor: its own sub-stream). Called with c.mu held.
func (c *capture) publish(m wire.Manifest, files map[string][]byte, commit func(n int64) error) error {
	if c.push == nil {
		p, err := newPusher(c.w, c.cfg, m.Seq-1)
		if err != nil {
			return err
		}
		c.push, c.committedGTID = p, c.state.GTID
	}
	gtid := m.GTID
	return c.push.Submit(m, files, func(n int64) error {
		if c.versionOf == "" {
			streamBytes.Add(n)
			publishedSeq.Store(m.Seq)
		}
		c.committedGTID = gtid
		return commit(n)
	})
}

// savePosition writes the State with the capture's position: the committed one while uploads are
// in flight (a State never names a checkpoint an earlier one of which may be missing), the
// current one when none is.
func (c *capture) savePosition() error {
	if c.push.InFlight() == 0 {
		return wire.WriteState(c.statePath, c.state)
	}
	s := c.state
	s.Seq, s.GTID = c.push.Committed(), c.committedGTID
	return wire.WriteState(c.statePath, s)
}

// saveState writes the State once every upload in flight is committed: a State that records more
// than a position (an init's start or end, a version, the stream) never runs ahead of the stream.
func (c *capture) saveState() error {
	c.noteBesides()
	if err := c.push.Drain(); err != nil {
		return err
	}
	return wire.WriteState(c.statePath, c.state)
}

// drainPush waits for the uploads of the capture's path and forgets them, before it writes another
// object into the stream or moves to another path.
func (c *capture) drainPush() error {
	err := c.push.Drain()
	c.push = nil
	return err
}

// flushLocked writes the period as a checkpoint at the current GTID, then the State. Its
// wait for room blocks the binlog reading: the pause.
func (c *capture) flushLocked() error {
	c.flushDue = false
	c.opened = time.Now()
	tables, files := renderTables(c.bufs)
	packs, packFiles := renderPacks(c.packs)
	for k, v := range packFiles {
		files[k] = v
	}
	if len(packs) > 0 && c.initSrc != nil && len(c.unpackMetas) > 0 {
		// the index-mode delta unpacked here, at the cut: the reader writes rows, it needs no
		// source (CDC_S3_STREAM.md, decided 1)
		ut, uf, err := c.unpackAtCut(c.state.Seq+1, packs, files)
		if err != nil {
			return err
		}
		for k := range packFiles {
			delete(files, k)
		}
		for k, v := range uf {
			files[k] = v
		}
		tables, packs = append(tables, ut...), nil
	}
	if len(tables) == 0 && len(packs) == 0 {
		c.firstTS = 0
		if c.gtid != "" && c.gtid != c.state.GTID {
			c.state.GTID = c.gtid
			return c.savePosition()
		}
		return nil
	}
	seq := c.state.Seq + 1
	first := int64(c.firstTS)
	err := c.publish(wire.Manifest{Seq: seq, GTID: c.gtid, Tables: tables, Packs: packs, SourceTime: int64(c.lastTS)}, files, func(n int64) error {
		// uploaded with every earlier one: counted, told to the local reader, the State written
		c.state.CountCheckpoint(n)
		if c.ap != nil {
			c.ap.published(seq, first)
		}
		return c.savePosition()
	})
	if err != nil {
		return fmt.Errorf("checkpoint %d: %w", seq, err)
	}
	c.state.Seq, c.state.GTID = seq, c.gtid
	c.firstTS = 0
	c.bufs, c.packs, c.rows, c.size = map[string]*tableBuf{}, map[string]*packBuf{}, 0, 0
	return nil
}

// tick ends the period once its time is over: flushed now between transactions, else at the
// next transaction end.
func (c *capture) tick() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	// the uploads that ended: committed, the published mark written when due
	if err := c.push.Collect(); err != nil {
		return err
	}
	if time.Since(c.opened) < c.maxAge {
		return nil
	}
	if c.inTx {
		c.flushDue = true
		return nil
	}
	return c.flushLocked()
}

// startInitStatus prints a status line every interval (1 s at least) until the returned stop is
// called: the inits' progress (rows read against the estimate) while they run. A capture paused on
// its transport's bound holds its lock: then the last line again (pausedStatus).
func startInitStatus(c *capture, interval time.Duration) (stop func()) {
	if interval < time.Second {
		interval = time.Second
	}
	done := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				if c.pausedMB.Load() > 0 {
					c.pausedStatus()
				} else {
					c.status(wire.StateRunning, "")
				}
			}
		}
	}()
	return func() {
		close(done)
		<-finished
	}
}

// status prints one wire.Status line.
func (c *capture) status(state, errText string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.statusLocked(state, errText)
}

func (c *capture) statusLocked(state, errText string) {
	c.st.Wire = wire.WireVersion
	c.st.Time = time.Now().UTC().Format(time.RFC3339)
	c.st.State = state
	c.st.Error = errText
	c.st.GTID = c.state.GTID
	c.st.Description = pausedDescription(c.st.Description, c.pausedMB.Load(), c.cfg.MaxPendingMB)
	if c.ap != nil {
		c.ap.fill(&c.st)
	} else if c.w != nil {
		c.st.PendingMB = c.w.PendingBytes() >> 20 // a capture-only end: what waits in its transport
	}
	c.st.StreamBytes, c.st.InitStartedAt, c.st.InitDoneAt = streamBytes.Load(), c.state.InitStartedAt, c.state.InitDoneAt
	c.st.Inits = nil
	for _, j := range c.inits {
		c.st.Inits = append(c.st.Inits, j.progress())
	}
	c.st.StreamPurged = streamPurged.Load()
	if c.push != nil {
		c.st.PushInFlight = c.push.N()
	}
	c.st.Stages = stages.times()
	c.st.SourceReaders = int(lastSourceReaders.Load())
	c.st.SourceLanes = int(laneNote.Load())
	if n, ok := sourceReadNote.Load().(string); ok {
		c.st.SourceReadNote = n
	}
	c.st.SortKeyNotes = sortKeyNotesCopy()
	// kept in the State: the size of the last checkpoint and of every one published, across restarts
	c.st.LastCheckpointBytes, c.st.PublishedBytes = c.state.LastCheckpointBytes, c.state.PublishedBytes
	if p := publishedSeq.Load(); p > 0 {
		c.st.PublishedSeq = p
	} else if c.ap == nil {
		c.st.PublishedSeq = c.state.Seq
	}
	if c.ap == nil && c.lastTS > 0 {
		// a capture-only end (its readers apply): the age of the last transaction captured;
		// with an apply, the apply's delay (applier.lagSeconds, set by fill)
		c.st.LagSeconds = time.Now().Unix() - int64(c.lastTS)
	}
	st := c.st
	c.last.Store(&st)
	b, _ := json.Marshal(c.st)
	fmt.Println(string(b))
}

// pausedDescription is desc with the pause said while there is one, and taken out after.
func pausedDescription(desc string, pausedMB int64, maxPendingMB int) string {
	const prefix = "paused: "
	if strings.HasPrefix(desc, prefix) {
		desc = ""
	}
	if pausedMB > 0 {
		return fmt.Sprintf("%s%d MB of checkpoints wait to be applied (max_pending_mb %d)", prefix, pausedMB, mbBytes(maxPendingMB)>>20)
	}
	return desc
}

// pausedStatus prints the last status line again, the pause and the apply updated, without
// c.mu: the paused capture holds it.
func (c *capture) pausedStatus() {
	last := c.last.Load()
	if last == nil {
		return
	}
	st := *last
	st.Time = time.Now().UTC().Format(time.RFC3339)
	st.Description = pausedDescription(st.Description, c.pausedMB.Load(), c.cfg.MaxPendingMB)
	if c.ap != nil {
		c.ap.fill(&st)
	}
	b, _ := json.Marshal(st)
	fmt.Println(string(b))
}

// restore reads the restore's frames on stdin (#2015): the rows of each INSERT go into the
// period, loaded into the table the restore created; at the restore's end the period is
// written with the backup's GTID and started is closed, the binlog streams from there.
// Reading waits while a checkpoint waits for room (c.mu is held): the restore's writes
// block, the restore slows down.
func (c *capture) restore(br *bufio.Reader, started chan<- struct{}) error {
	for {
		in, payload, err := wire.ReadInput(br)
		if err == io.EOF {
			return fmt.Errorf("the restore's input ended before its end")
		}
		if err != nil {
			return err
		}
		switch in.Type {
		case wire.InputRestoreRows:
			if err := c.restoreRows(in.Schema, in.Table, payload); err != nil {
				return fmt.Errorf("restore of %s.%s: %w", in.Schema, in.Table, err)
			}
		case wire.InputCpimportResult:
			cpimports.deliver(payload)
		case wire.InputRestoreDone:
			if in.GTID == "" {
				return fmt.Errorf("the restore's end has no GTID")
			}
			c.mu.Lock()
			c.cfg.Rules = wire.RulesOf(in.Tables)
			c.gtid = in.GTID
			c.state.RestoreDone, c.state.Tables = true, in.Tables
			err := c.flushLocked() // the last restored rows, with the GTID, and the State
			if err == nil {
				err = c.saveState()
			}
			c.mu.Unlock()
			if err != nil {
				return err
			}
			close(started)
			return nil
		default:
			return fmt.Errorf("unknown input %q", in.Type)
		}
	}
}

func (c *capture) restoreRows(schemaName, tableName string, stmt []byte) error {
	table, err := c.c.GetTable(schemaName, tableName)
	if err != nil {
		return fmt.Errorf("its schema on the source: %w", err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	b := c.buf(table)
	n := 0
	err = parseInsert(stmt, func(v []dumpValue) error {
		r := make(row, len(table.Columns))
		for i := range table.Columns {
			if i < len(v) {
				r[i] = dumpField(&table.Columns[i], v[i])
			}
		}
		b.loads = append(b.loads, r)
		n++
		return nil
	})
	c.st.Inserts += int64(n)
	if err != nil {
		return err
	}
	// the INSERT's size stands for the CSV it becomes; the restore's rows are no binlog
	// transaction: the period closes here
	c.size += int64(len(stmt))
	if c.size >= c.maxSize {
		return c.flushLocked()
	}
	return nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

func fail(c *capture, err error) {
	if c != nil {
		c.status(wire.StateError, err.Error())
	} else {
		b, _ := json.Marshal(wire.Status{Wire: wire.WireVersion, Time: time.Now().UTC().Format(time.RFC3339), State: wire.StateError, Error: err.Error()})
		fmt.Println(string(b))
	}
	os.Exit(1)
}

// Main runs a destination plugin of a MariaDB source (its binlog): -config its TOML; with
// -create, the tables of its rules are made the destination's on the target, one CreateResult
// JSON line each, and it exits.
func Main(dest Destination) { MainSource(dest, nil) }

// MainSource runs a destination plugin with a capture source of its own (source.go), or the
// core's binlog capture when src is nil. With -drop, a source that is a Dropper removes what it
// created on the source server for the feed (State.Owned), and the plugin exits.
func MainSource(dest Destination, src Source) {
	dumpGoroutinesOnQuit()
	configPath := flag.String("config", "", "the plugin's TOML (<cluster datadir>/replication-plugins/<name>.toml)")
	create := flag.Bool("create", false, "make the tables of the rules the destination's on the target, print one JSON line per table, exit")
	drop := flag.Bool("drop", false, "remove what the capture source created on the source server for this feed (its State's owned objects), exit")
	wireVersion := flag.Bool("wire", false, "print the wire version this build speaks and exit (replication-manager checks it before it restarts a running plugin on a new build)")
	flag.Parse()
	if *wireVersion {
		fmt.Println(wire.WireVersion)
		os.Exit(0)
	}
	if *configPath == "" {
		fail(nil, fmt.Errorf("-config is required"))
	}
	var cfg wire.Config
	if _, err := toml.DecodeFile(*configPath, &cfg); err != nil {
		fail(nil, fmt.Errorf("config %s: %w", *configPath, err))
	}
	if v := os.Getenv(wire.EnvWireVersion); v != "" && v != strconv.Itoa(wire.WireVersion) {
		fail(nil, fmt.Errorf("replication-manager speaks wire %s, this plugin wire %d", v, wire.WireVersion))
	}
	switch {
	case src == nil && cfg.SourceKind != "":
		fail(nil, fmt.Errorf("source_kind %q: this plugin reads a MariaDB binlog only", cfg.SourceKind))
	case src != nil && cfg.SourceKind != src.Kind():
		fail(nil, fmt.Errorf("source_kind %q: this plugin captures %q", cfg.SourceKind, src.Kind()))
	case src != nil && len(cfg.Indexes) > 0:
		fail(nil, fmt.Errorf("the denormalize mode needs a MariaDB source"))
	}
	if err := checkRoleTransport(cfg, src != nil); err != nil {
		fail(nil, err)
	}
	// a copy and an index never share a link: the binary log is on for one, off for the other
	if err := cfg.CheckModes(); err != nil {
		fail(nil, err)
	}
	// every table this process moves to S3 compressed as configured (zlib unless none)
	dbhelper.SetS3Compression(cfg.S3Compression)
	// the size of an init's parts (restore_batch_mb): a part is cut by bytes, never by rows
	initPartMB = cfg.RestoreBatchMB
	// the spool of an init read by one session (spool_max_mb, 0: read by ranges)
	spoolMaxMB = cfg.SpoolMaxMB
	// the memory the sort of one part by its index's sort key may take (sort_key_memory_mb)
	sortKeyMemoryMB = cfg.SortKeyMemoryMB
	// the sessions an init reads its source with (replication-plugin-threads)
	sourceReaders = min(threadsOf(cfg.Threads), maxSourceReaders)
	noLanes.Store(cfg.NoLanes)
	// the rows per commit of a MyRocks version's part (replication-plugin-rocksdb-commit-rows)
	rocksdbCommitRows.Store(int64(max(0, cfg.RocksdbCommitRows)))
	if c, ok := dest.(Configurable); ok {
		c.Configure(cfg)
	}
	// the index's shape on a SQL target (target_format, target_payload): its columns, the
	// key-value shape or the changelog (sqlstore.go), the core's choice, never the plugin's
	if src == nil {
		shaped, err := ShapedDestination(dest, cfg)
		if err != nil {
			fail(nil, err)
		}
		dest = shaped
	}
	statePath := wire.StatePath(*configPath)
	if *create {
		if src != nil {
			fail(nil, fmt.Errorf("-create is the seed of an analytic child: a capture source makes its tables at its initial load"))
		}
		os.Exit(runCreate(cfg, dest))
	}
	if *drop {
		os.Exit(runDrop(cfg, statePath, src))
	}
	if cfg.BatchTimeoutMs <= 0 {
		cfg.BatchTimeoutMs = 10000
	}
	if cfg.RestoreBatchTimeoutMs <= 0 {
		cfg.RestoreBatchTimeoutMs = 30000
	}
	state, err := wire.ReadState(statePath)
	if err != nil {
		fail(nil, fmt.Errorf("state %s: %w", statePath, err))
	}
	if state.NeedsInit {
		// replication-manager does not start it then; run by hand, it says so and stops
		b, _ := json.Marshal(wire.Status{Wire: wire.WireVersion, Time: time.Now().UTC().Format(time.RFC3339), State: wire.StateNeedsInit, Error: state.Reason, GTID: state.GTID, SourceKind: cfg.SourceKind})
		fmt.Println(string(b))
		os.Exit(3)
	}
	if src == nil && !state.RestoreDone && state.Seq > 0 {
		fail(nil, fmt.Errorf("a restore was interrupted after %d checkpoints: the child must be seeded again", state.Seq))
	}
	// a crash between a checkpoint's file and the State that records it: the next checkpoint
	// must not reuse that number (one applied would be skipped), it carries the re-read
	// changes again under a new one (applied twice gives the same table)
	// the spool of a build's parts (spool.go): emptied now, the files a stop left behind removed
	if err := initSpool(strings.TrimSuffix(*configPath, filepath.Ext(*configPath)) + ".spool"); err != nil {
		fail(nil, fmt.Errorf("the spool of the build's parts: %w", err))
	}
	// the transport: the local-disk queue of the checkpoints (the default), or a bucket prefix
	var tr Transport
	var setPaused func(func(int64))
	var s3q *S3Queue
	if cfg.Transport == wire.TransportS3 {
		keys := S3KeysFromEnv()
		if s3q, err = NewS3Queue(cfg.S3, keys, mbBytes(cfg.MaxPendingMB)); err != nil {
			fail(nil, err)
		}
		capped := s3q
		if cfg.Role != wire.RoleCapture {
			capped = nil // only a publisher with a separate reader is capped (CDC_S3_STREAM.md)
		}
		go readInputs(stdinFrames, keys, capped) // the short-lived keys renewed by replication-manager, the cap, the cpimport results
		tr, setPaused = s3q, func(f func(int64)) { s3q.paused = f }
	} else {
		dq := &diskQueue{dir: wire.CheckpointDir(*configPath), maxPending: mbBytes(cfg.MaxPendingMB)}
		tr, setPaused = dq, func(f func(int64)) { dq.paused = f }
	}
	if cfg.Role == wire.RoleApply {
		runApplyOnly(cfg, dest, *configPath, statePath, state, s3q)
		return
	}
	// the live stream: the path of the publisher's current version under the stream's root (the
	// root itself for a stream published before versions)
	root, rootQ := tr, s3q
	if state.Stream != "" {
		if tr, err = versionSub(root, state.Stream); err != nil {
			fail(nil, err)
		}
		if q, ok := tr.(*S3Queue); ok {
			s3q = q
		}
	}
	// uploads a stop cut (several at once, push.go): the checkpoints after the first gap above what
	// is committed are deleted, the gap-free run kept and published again from the State's GTID
	base := state.Seq
	if a, err := readApplied(wire.AppliedPath(*configPath)); err == nil && a.Seq > base {
		base = a.Seq
	}
	if s3q != nil {
		applied, err := s3q.AppliedSeq()
		if err != nil {
			fail(nil, err)
		}
		base = max(base, applied)
	}
	if _, dropped, err := dropAfterGap(tr, base); err != nil {
		fail(nil, err)
	} else if len(dropped) > 0 {
		fmt.Fprintf(os.Stderr, "checkpoints %v deleted after a gap (uploads cut by a stop), published again from the State's position %s\n", dropped, state.GTID)
	}
	state.Seq = nextSeqBase(state.Seq, wire.AppliedPath(*configPath), tr)
	if s3q != nil {
		// the apply is on another replication-manager: its applied marker in the bucket
		last, err := s3q.LastSeq()
		if err != nil {
			fail(nil, err)
		}
		if last > state.Seq {
			state.Seq = last
		}
	}
	if err := markInterruptedInit(tr, &state, statePath, state.Seq); err != nil {
		fail(nil, err)
	}
	if state.RestoreDone && len(cfg.Rules) == 0 {
		cfg.Rules = wire.RulesOf(state.Tables)
	}

	ap := &applier{dest: dest, cfg: cfg, path: *configPath, tr: tr, root: root, fresh: !state.RestoreDone && state.Seq == 0}
	ap.hookDest()
	c := &capture{cfg: cfg, statePath: statePath, state: state, bufs: map[string]*tableBuf{}, keyErrs: map[string]bool{}, gtid: state.GTID, opened: time.Now(), ap: ap,
		maxSize: sizeBytes(cfg.BatchMB), maxAge: time.Duration(cfg.BatchTimeoutMs) * time.Millisecond, packs: map[string]*packBuf{},
		root: root, repoint: make(chan repointReq)}
	c.noteBesides()
	ap.superseded = c.versionBuiltBeside
	if len(cfg.Indexes) > 0 {
		// the indexes resolved on the source: the denormalize mode's source tables packed,
		// the table mode's copied
		src, err := SourceDB(cfg)
		if err != nil {
			fail(c, err)
		}
		defer src.Close()
		ap.src = src
		if ap.indexes, c.packTables, err = resolveIndexes(context.Background(), cfg, src); err != nil {
			fail(c, err)
		}
		c.metas = ap.indexes
		// an index whose definition changed: the live version's definition computed too, until the
		// new version is switched in (the live version keeps receiving the stream)
		if old := liveIndexesReplaced(state.LiveIndexes, cfg.Indexes); len(old) > 0 {
			oc := cfg
			oc.Indexes = old
			om, ot, err := resolveIndexes(context.Background(), oc, src)
			if err != nil {
				fmt.Fprintf(os.Stderr, "the live definition of a changed index is not computed (its live version not updated until the switch): %v\n", err)
			} else {
				ap.indexes = append(ap.indexes, om...)
				for t := range ot {
					c.packTables[t] = true
				}
			}
		}
		c.unpackMetas = ap.indexes
		if o, ok := dest.(ColumnOrderer); ok {
			for _, m := range ap.indexes {
				o.SetColumnOrder(m.idx.Table, m.columns)
			}
		}
		if sc, ok := dest.(ColumnScaler); ok {
			for _, m := range ap.indexes {
				sc.SetColumnScales(m.idx.Table, decimalScales(m.fields))
			}
		}
		if ap.copies, err = copyDests(cfg); err != nil {
			fail(c, err)
		}
		setDestIndexes(cfg, ap.copies)
		c.copies = map[string][]*tableCopy{}
		for _, d := range ap.copies {
			tc, err := resolveCopy(context.Background(), src, d)
			if err != nil {
				fail(c, err)
			}
			k := strings.ToLower(d.srcSchema + "." + d.srcTable)
			c.copies[k] = append(c.copies[k], tc)
			c.copyOrder = append(c.copyOrder, tc)
		}
		c.initSrc = src
		c.rowKeys = map[string][]string{}
		for _, m := range ap.indexes {
			for _, t := range m.tables {
				c.rowKeys[strings.ToLower(t.schema+"."+t.table)] = t.pk
			}
		}
		for _, tc := range c.copyOrder {
			c.rowKeys[strings.ToLower(tc.srcSchema+"."+tc.srcTable)] = tc.pk
		}
	}
	c.txCap = mbBytes(cfg.MaxPendingMB)
	setPaused(func(p int64) {
		c.pausedMB.Store(p >> 20) // c.mu is held by the caller: never taken here
	})
	c.w = tr
	if cfg.Role == wire.RoleCapture {
		// the apply is the other end of the stream: what this capture publishes, for it
		if err := rootQ.PutStreamManifest(wire.S3StreamManifest{Cluster: cfg.SourceCluster, Indexes: cfg.Indexes}); err != nil {
			fail(c, err)
		}
		c.ap = nil
	}

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	c.status(wire.StateStarting, "")
	// the ticker checks the period's time; a status line per batch_timeout_ms
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	statusEvery := time.Duration(cfg.BatchTimeoutMs) * time.Millisecond
	lastStatus := time.Now()
	tick := func() {
		if c.pausedMB.Load() > 0 {
			// the capture waits for room with its lock held: only a status line
			if time.Since(lastStatus) >= statusEvery {
				lastStatus = time.Now()
				c.pausedStatus()
			}
			return
		}
		if err := c.tick(); err != nil {
			fail(c, err)
		}
		if time.Since(lastStatus) >= statusEvery {
			lastStatus = time.Now()
			c.status(wire.StateRunning, "")
		}
	}
	if src != nil {
		runSource(c, ap, src, sig, tick, ticker)
		return
	}
	runBinlog(c, ap, cfg, state, sig, tick, ticker)
}

// moveTo makes the path of a version switched in the live stream: the period dropped (its rows
// are read again from req's position), the State at req's checkpoint and position, the path named
// current at the stream's root, the old path deleted; a new binlog reader returned, not started.
func (c *capture) moveTo(req repointReq) (*canal.Canal, error) {
	c.mu.Lock()
	// the old path's uploads end before the capture leaves it (it is deleted below)
	err := c.drainPush()
	c.bufs, c.packs, c.rows, c.size, c.inTx, c.flushDue, c.firstTS = map[string]*tableBuf{}, map[string]*packBuf{}, 0, 0, false, false, 0
	c.w, c.state.Stream, c.state.Seq, c.state.GTID, c.gtid = req.w, req.uuid, req.seq, req.gtid, req.gtid
	c.state.LiveIndexes = append([]wire.Index(nil), c.cfg.Indexes...)
	if err == nil {
		err = wire.WriteState(c.statePath, c.state)
	}
	c.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if err := c.markCurrent(req.uuid); err != nil {
		return nil, err
	}
	c.removeStream(req.old)
	cc, err := newSourceCanal(c.cfg, c.cfg.ServerID)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.c = cc
	c.mu.Unlock()
	cc.SetEventHandler(c)
	return cc, nil
}

// newSourceCanal is a binlog reader of cfg's source with the replica id serverID (0: canal's
// own). The restore's rows come on stdin: no dump.
func newSourceCanal(cfg wire.Config, serverID uint32) (*canal.Canal, error) {
	ccfg := canal.NewDefaultConfig()
	ccfg.Addr = fmt.Sprintf("%s:%d", cfg.Source.Host, cfg.Source.Port)
	ccfg.User = cfg.Source.User
	ccfg.Password = os.Getenv(wire.EnvSourcePassword)
	ccfg.Flavor = mysql.MariaDBFlavor
	if serverID > 0 {
		ccfg.ServerID = serverID
	}
	ccfg.Dump.ExecutionPath = "" // no dump: the restore's rows come on stdin
	// the tables carried are known at the restore's end: filtered in OnRow. canal keeps only
	// a table an include matches, the excludes then removing some: an exclude alone
	// excludes every table
	ccfg.IncludeTableRegex = []string{`^.*\..*$`}
	ccfg.ExcludeTableRegex = []string{`^mysql\..*$`} // replication_manager_schema's load-test tables are carried (#2015)
	cc, err := canal.NewCanal(ccfg)
	if err != nil {
		return nil, fmt.Errorf("source %s: %w", ccfg.Addr, err)
	}
	return cc, nil
}

// runBinlog is the core's own capture: the source's MariaDB binlog, from the State's GTID, or
// after the seed's restore read on stdin.
func runBinlog(c *capture, ap *applier, cfg wire.Config, state wire.State, sig <-chan os.Signal, tick func(), ticker *time.Ticker) {
	cc, err := newSourceCanal(cfg, cfg.ServerID)
	if err != nil {
		fail(c, err)
	}
	c.c = cc
	cc.SetEventHandler(c)

	applyCtx, stopApply := context.WithCancel(context.Background())
	defer stopApply()
	if cfg.Role != wire.RoleCapture {
		go ap.run(applyCtx)
	}

	started := make(chan struct{})
	if state.RestoreDone {
		close(started)
	} else {
		c.mu.Lock()
		c.st.Description = "waiting for the restore's rows"
		// the restore's checkpoint is held in memory (not spooled): restore_batch_mb at most
		// restoreBatchMBMax for it, the build's parts alone going up to a gigabyte (T18)
		c.maxSize, c.maxAge = sizeBytes(min(cfg.RestoreBatchMB, restoreBatchMBMax)), time.Duration(cfg.RestoreBatchTimeoutMs)*time.Millisecond
		c.mu.Unlock()
		restored := make(chan error, 1)
		go func() { restored <- c.restore(stdinFrames, started) }()
	restoring:
		for {
			select {
			case err := <-restored:
				if err != nil {
					fail(c, err)
				}
				break restoring
			case <-ticker.C:
				tick()
			case <-sig:
				os.Exit(0)
			}
		}
		c.mu.Lock()
		c.st.Description = ""
		c.maxSize, c.maxAge = sizeBytes(cfg.BatchMB), time.Duration(cfg.BatchTimeoutMs)*time.Millisecond
		c.mu.Unlock()
	}
	<-started
	if cfg.Transport != wire.TransportS3 {
		// the frames after the restore's (none in S3, read from the start): the cpimport results
		go readInputs(stdinFrames, nil, nil)
	}
	var beside []*initJob // the versions built beside the live stream, once it runs
	if c.initSrc != nil {
		// replication-manager's reload of the indexes: built again, as new versions
		if err := c.takeRebuildRequest(); err != nil {
			fail(c, err)
		}
		// the versions a stop left are aborted: their inits are pending again
		if err := c.abortStaleVersions(); err != nil {
			fail(c, err)
		}
		jobs, err := c.pendingInits(applyCtx, c.initSrc, ap.indexes, c.copyList())
		if err != nil {
			fail(c, err)
		}
		// a feed from nothing: its first version's path is the live stream, its inits that version
		fresh := c.state.Stream == ""
		if err := c.openStream(); err != nil {
			fail(c, err)
		}
		if fresh && c.state.Stream != "" {
			for _, j := range jobs {
				j.version = c.state.Stream
			}
		}
		if len(jobs) == 0 && c.state.LiveIndexes == nil {
			c.setLiveIndexes() // the live stream is the configured definitions'
		}
		if c.versionBuildsBeside(ap, jobs) {
			// a feed with a position: the live stream goes on, the new versions are built
			// beside it (versionbuild.go)
			beside = jobs
		} else if len(jobs) > 0 {
			// the inits not published yet, before the binlog: the delta follows them in the stream
			// a status line per batch_timeout_ms during the inits too: they run before the binlog
			// loop and its ticker, and the index list showed an index "waiting", its rows read
			// unknown, for the hours of a large init
			if err := c.initsInPlace(jobs); err != nil {
				fail(c, err)
			}
			stop := startInitStatus(c, time.Duration(cfg.BatchTimeoutMs)*time.Millisecond)
			err := c.runInitJobs(applyCtx, c.initSrc, jobs)
			stop()
			if err != nil {
				fail(c, err)
			}
			c.setLiveIndexes()
		}
	}
	gset, err := mysql.ParseGTIDSet(mysql.MariaDBFlavor, c.state.GTID)
	if err != nil {
		fail(c, fmt.Errorf("GTID %q: %w", c.state.GTID, err))
	}
	done := make(chan error, 1)
	go func() { done <- cc.StartFromGTID(gset) }()
	if len(beside) > 0 {
		go c.runVersionBuilds(applyCtx, beside)
	}
	for {
		select {
		case req := <-c.repoint:
			// a version switched in: the live capture goes on in its path, from what its second
			// cursor published last; the old path deleted
			cc.Close()
			<-done
			var err error
			cc, err = c.moveTo(req)
			if err == nil {
				d := make(chan error, 1)
				gs, _ := mysql.ParseGTIDSet(mysql.MariaDBFlavor, req.gtid)
				go func(cc *canal.Canal) { d <- cc.StartFromGTID(gs) }(cc)
				done = d
			}
			req.done <- err
			if err != nil {
				fail(c, err)
			}
		case <-ticker.C:
			tick()
		case <-sig:
			cc.Close()
			os.Exit(0) // what no checkpoint holds is read again from the State's GTID
		case err := <-done:
			if err == nil {
				err = fmt.Errorf("the source stream ended")
			}
			if sourceLostPosition(err) {
				// the source no longer has the feed's GTID: retrying never ends; the feed stops
				// until a new initial load (ERR00140, an index reload in place)
				stopSource(c, fmt.Errorf("%w: the source no longer holds GTID %s: %v", ErrNeedsInit, c.state.GTID, err))
			}
			fail(c, err)
		}
	}
}

// sourceLostPosition: the source refused to send its binary log from the feed's GTID (error 1236:
// not in its binary logs, purged, or a former master's GTID its state lost at a reset): no retry
// can succeed, the feed needs a new initial load. Seen on a test child (09/12): indexes at a
// former master's GTID stayed failing on 1236 after a switchover, retried forever.
func sourceLostPosition(err error) bool {
	var me *mysql.MyError
	if errors.As(err, &me) && me.Code == 1236 {
		return true
	}
	return err != nil && strings.Contains(err.Error(), "ERROR 1236")
}
