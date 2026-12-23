// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-mysql-org/go-mysql/mysql"
	"github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/utils/dbhelper"
)

// The publisher's side of a version built beside the live stream (CDC_S3_STREAM.md, "The build
// and the reload of an index: versions", 4 and 5). Every object of a stream is under its version's
// path (<stream>/<uuid>/): the live stream is the current version's path (State.Stream). A feed
// with a position whose index needs an init (a reload, a changed definition) keeps reading its
// binlog into the live path, and builds the new version in a path of its own: a version element in
// the live stream (its start), the init of each table read in one consistent snapshot, then a second
// binlog cursor from the first snapshot's GTID. The reader catches the version up, switches it in
// and moves to its path, then writes the switch there: the publisher stops the old cursor, goes on
// from where the second cursor published (repoint, the new path the live one), and deletes the old
// path whole. A failure (the binlog at the snapshot's GTID purged, a read error) aborts the version
// (its abort in the live stream, its path deleted) and builds it again from scratch.

// versionCursorIDOffset is added to the feed's replica id for its second cursor: two binlog
// readers of one replica id on one source kill each other (the source drops the older one).
// Feed ids are 3,000,000,000 + 0..99,999 (columnstorePluginServerID): the cursors take the next
// 100,000.
const versionCursorIDOffset = 100000

// versionRetry is the wait before a version's build that failed starts again.
var versionRetry = 30 * time.Second

// repointReq moves the live capture to a version's path: it goes on from that path's last
// checkpoint (seq) and position (gtid), the old path deleted (old, "" the root).
type repointReq struct {
	w         Transport
	uuid, old string
	seq       int64
	gtid      string
	done      chan error
}

// versionBuildsBeside says whether this feed builds its pending inits as a version beside the live
// stream: a feed with a position, versions not switched off; with its reader in this process, a
// destination whose tables the core makes and switches itself, a PostgreSQL one, a
// VersionKeeper (S3), a store target with VersionTables (ClickHouse, Manticore) and the DuckDB plugin
// (a plain destination) included; a ColumnStore index only with replication-plugin-columnstore-versions. A publisher whose reader
// is on another instance always builds beside: every reader takes versions.
func (c *capture) versionBuildsBeside(ap *applier, jobs []*initJob) bool {
	if len(jobs) == 0 || c.cfg.NoShadow || c.state.GTID == "" || c.root == nil {
		return false
	}
	if _, ok := c.root.(SubStreamer); !ok {
		return false
	}
	if c.cfg.Role == wire.RoleCapture || ap == nil {
		return true
	}
	if _, keeps := ap.dest.(VersionKeeper); !keeps && ap.storeTables() == nil {
		switch ap.dest.(type) {
		case SchemaCreator, TableMaker, StoreTarget:
			return false
		}
	}
	for _, j := range jobs {
		if idx, ok := ap.indexByID(j.elem.Index); ok && IsColumnstoreEngine(idx.TargetEngineName()) && !c.cfg.ColumnstoreVersions {
			return false
		}
	}
	return true
}

// openStream gives a feed starting from nothing (no position, no checkpoint) its first version's
// path, the live stream from its first build on, named at the stream's root for its readers.
func (c *capture) openStream() error {
	if c.root == nil || c.state.Stream != "" || c.state.GTID != "" || c.state.Seq > 0 || c.cfg.NoShadow {
		return nil
	}
	if _, ok := c.root.(SubStreamer); !ok {
		return nil
	}
	uuid := NewVersionUUID()
	w, err := versionSub(c.root, uuid)
	if err != nil {
		return err
	}
	if err := c.drainPush(); err != nil {
		return err
	}
	c.state.Stream, c.w = uuid, w
	if err := wire.WriteState(c.statePath, c.state); err != nil {
		return err
	}
	return c.markCurrent(uuid)
}

// markCurrent names version uuid's path as the live stream at the stream's root.
func (c *capture) markCurrent(uuid string) error {
	ss, ok := c.root.(SubStreamer)
	if !ok {
		return nil
	}
	return ss.PutMark(wire.StreamCurrentMark, wire.StreamCurrent{UUID: uuid, At: time.Now().UTC().Format(time.RFC3339)})
}

// removeStream deletes the path of version uuid whole; "" is the root's own checkpoints (a stream
// published before versions), never the version paths below it.
func (c *capture) removeStream(uuid string) {
	if uuid == "" {
		c.root.Clear()
		return
	}
	if w, err := versionSub(c.root, uuid); err == nil {
		if ss, ok := w.(SubStreamer); ok {
			ss.Remove()
		}
	}
}

// abortStaleVersions: the versions a stop left in the State are aborted (their abort in the live
// stream, their paths deleted); their inits are pending again and build new versions. A version
// its reader switched in before the stop (its switched mark) is the live stream: the capture moves
// to its path (from its last checkpoint) and the old path is deleted.
func (c *capture) abortStaleVersions() error {
	c.mu.Lock()
	stale := map[string][]string{}
	for k, u := range c.state.Versions {
		stale[u] = append(stale[u], k)
	}
	c.keepRebuilding()
	c.mu.Unlock()
	for uuid, keys := range stale {
		w, err := versionSub(c.root, uuid)
		if err != nil {
			return err
		}
		var sw versionSwitched
		if ss, ok := w.(SubStreamer); ok {
			if found, err := ss.Mark(VersionSwitchedMark, &sw); err != nil {
				return err
			} else if found {
				seq, gtid, err := lastPublished(w, sw)
				if err != nil {
					return err
				}
				c.mu.Lock()
				if err := c.drainPush(); err != nil {
					c.mu.Unlock()
					return err
				}
				old := c.state.Stream
				c.w, c.state.Stream, c.state.Seq, c.state.GTID, c.gtid = w, uuid, seq, gtid, gtid
				for _, k := range keys {
					c.versionSwitchedIn(k, sw.GTID)
				}
				// the live stream is the configured definitions' now (moveTo's, for a switch this
				// process follows): left at the definitions before a re-put, the stream kept
				// computing the old SQL beside the new one and listed it as the live one
				c.state.LiveIndexes = append([]wire.Index(nil), c.cfg.Indexes...)
				c.noteBesides()
				err = wire.WriteState(c.statePath, c.state)
				c.mu.Unlock()
				if err != nil {
					return err
				}
				if err := c.markCurrent(uuid); err != nil {
					return err
				}
				c.removeStream(old)
				continue
			}
		}
		for _, k := range keys {
			index, schema, table := splitInitKey(k)
			if err := c.abortVersion([]string{k}, uuid, wire.VersionElement{Index: index, Schema: schema, Table: table}, "its publisher restarted, built again"); err != nil {
				return err
			}
		}
	}
	return nil
}

// versionSwitchedIn records in the State the init key k of a version its reader switched in, its
// init at gtid: the live one now, the init of the index's previous definition (another id, same
// name) forgotten, k no longer building nor superseded by a reload (State.Rebuilding). Left in
// Rebuilding by the switch a running process follows (only a restart's abortStaleVersions took it
// out), the index stayed marked rebuilt beside the live stream after its switch: a later init of it
// in the live stream would have its parts skipped (dev3, 08/12). With mu held.
func (c *capture) versionSwitchedIn(k, gtid string) {
	if c.state.Inits == nil {
		c.state.Inits = map[string]string{}
	}
	n := initKeyByName(k)
	for old := range c.state.Inits {
		if old != k && initKeyByName(old) == n {
			delete(c.state.Inits, old)
		}
	}
	c.state.Inits[k] = gtid
	delete(c.state.Versions, k)
	c.state.Rebuilding = slices.DeleteFunc(c.state.Rebuilding, func(r string) bool { return r == n })
}

// lastPublished is where a capture goes on in a version's path after a stop: its last checkpoint
// (its number and GTID), else what its reader applied there (the switched mark's position). The
// checkpoints after a gap there (uploads in flight at the stop) are deleted first (dropAfterGap).
func lastPublished(w Transport, sw versionSwitched) (int64, string, error) {
	seq, gtid := sw.Seq, sw.GTID
	if _, dropped, err := dropAfterGap(w, seq); err != nil {
		return 0, "", err
	} else if len(dropped) > 0 {
		fmt.Fprintf(os.Stderr, "version path: checkpoints %v deleted after a gap (uploads cut by a stop), published again\n", dropped)
	}
	if p := w.Pending(0); len(p) > 0 {
		if m, f, err := readSeq(w, p[len(p)-1]); err == nil {
			releaseSpool(f)
			if m.GTID != "" {
				return p[len(p)-1], m.GTID, nil
			}
		}
	}
	if q, ok := w.(*S3Queue); ok {
		if last, err := q.LastSeq(); err == nil && last > seq {
			seq = last
		}
	}
	return seq, gtid, nil
}

// takeRebuildRequest takes replication-manager's request to build the feed's indexes again
// (wire.RebuildRequestPath, an index's reload): their inits are forgotten from the State, the
// position kept, so they are pending and built as a new version beside the live stream; the
// request is removed once the State is written.
func (c *capture) takeRebuildRequest() error {
	req := strings.TrimSuffix(c.statePath, ".state.json") + ".rebuild"
	if _, err := os.Stat(req); err != nil {
		return nil
	}
	c.mu.Lock()
	for k := range c.state.Inits {
		if n := initKeyByName(k); !slices.Contains(c.state.Rebuilding, n) {
			c.state.Rebuilding = append(c.state.Rebuilding, n)
		}
	}
	c.state.Inits = nil
	err := c.saveState()
	c.mu.Unlock()
	if err != nil {
		return err
	}
	return os.Remove(req)
}

// splitInitKey is the index id, schema and table of a wire.InitKey (<index>|<schema>.<table>).
func splitInitKey(key string) (index, schema, table string) {
	index, st, _ := strings.Cut(key, "|")
	schema, table, _ = strings.Cut(st, ".")
	return index, schema, table
}

// runVersionBuilds builds one version of every job's table, again after versionRetry when it
// fails, until ctx ends.
func (c *capture) runVersionBuilds(ctx context.Context, jobs []*initJob) {
	c.mu.Lock()
	c.inits = jobs
	c.state.InitStartedAt, c.state.InitDoneAt = time.Now().UTC().Format(time.RFC3339), ""
	c.mu.Unlock()
	for ctx.Err() == nil {
		err := c.runVersionBuild(ctx, jobs)
		if err == nil {
			break
		}
		c.describe(fmt.Sprintf("version build: %s; built again in %s", err, versionRetry))
		select {
		case <-ctx.Done():
			return
		case <-time.After(versionRetry):
		}
		for i, j := range jobs {
			if j2, err := c.rebuildJob(ctx, j); err == nil {
				jobs[i] = j2 // a fresh source read: the previous one was closed
			}
		}
		c.mu.Lock()
		c.inits = jobs
		c.mu.Unlock()
	}
	c.mu.Lock()
	c.state.InitDoneAt = time.Now().UTC().Format(time.RFC3339)
	c.saveState()
	c.mu.Unlock()
	c.describe("")
}

// rebuildJob is a new init job for the destination of j (its source read is single use).
func (c *capture) rebuildJob(ctx context.Context, j *initJob) (*initJob, error) {
	if c.initSrc == nil {
		return nil, fmt.Errorf("no source")
	}
	for _, m := range c.metas {
		if wire.InitKey(indexID(m.idx), m.idx.Schema, m.idx.Table) == j.key {
			return indexInitJob(ctx, c.initSrc, m)
		}
	}
	for _, tc := range c.copyList() {
		if tc.initKey() == j.key {
			return copyInitJob(c.initSrc, tc)
		}
	}
	return nil, fmt.Errorf("no index for %s", j.key)
}

// runVersionBuild builds one version of the jobs' tables beside the live stream, until its reader
// switched it in and the live capture moved to its path (nil), or it fails (aborted, the error
// returned).
func (c *capture) runVersionBuild(ctx context.Context, jobs []*initJob) error {
	uuid := NewVersionUUID()
	w, err := versionSub(c.root, uuid)
	if err != nil {
		return err
	}
	keys := make([]string, len(jobs))
	elems := make([]wire.VersionElement, len(jobs))
	c.mu.Lock()
	if c.state.Versions == nil {
		c.state.Versions = map[string]string{}
	}
	for i, j := range jobs {
		keys[i] = j.key
		c.state.Versions[j.key] = uuid
	}
	err = c.saveState()
	for i, j := range jobs {
		elems[i] = wire.VersionElement{Op: wire.VersionStart, UUID: uuid, Index: j.elem.Index, Schema: j.elem.Schema, Table: j.elem.Table}
		if err == nil {
			e := elems[i]
			err = c.publishLocked(wire.Manifest{Version: &e}, nil)
		}
	}
	c.mu.Unlock()
	if err != nil {
		return fmt.Errorf("the start of version %s: %w", uuid, err)
	}
	// the version's path has its own uploads (its init parts), ended before its cursor goes on there
	vp, err := newPusher(w, c.cfg, 0)
	if err != nil {
		return c.failVersion(keys, uuid, elems[0], err)
	}
	var seq int64
	from := ""
	var vmu sync.Mutex // the version's uploads: Submit here, Collect by collectEvery
	stopCollect := collectEvery(&vmu, func() *pusher { return vp })
	defer stopCollect()
	for _, j := range jobs {
		j.version = uuid
		j.startedAt = time.Now().UTC().Format(time.RFC3339)
		if j.estTable != "" && j.estimate == 0 && c.initSrc != nil {
			// the source's estimate of the rows, as a build in the live stream takes it: the
			// progress of a reload (its percent while reading) is measured against it
			j.estimate, _, _ = dbhelper.EstimateTableRows(ctx, c.initSrc, j.estSchema, j.estTable) // 0 unknown
		}
		c.describe(fmt.Sprintf("version %s of %s.%s: init (%s) beside the live stream", uuid, j.elem.Schema, j.elem.Table, j.elem.Source))
		j.rowsMakePartitions = c.rowsMakePartitions()
		gtid, err := runInit(ctx, j, func(string) error { return nil }, func(m wire.Manifest, files map[string][]byte) error {
			seq++
			m.Seq = seq
			if m.Schema != nil {
				m.GTID = m.Schema.GTID
			} else if m.Init != nil {
				m.GTID = m.Init.GTID
			}
			vmu.Lock()
			defer vmu.Unlock()
			return vp.Submit(m, files, nil)
		})
		if err != nil {
			vmu.Lock()
			vp.Drain()
			vmu.Unlock()
			return c.failVersion(keys, uuid, elems[0], err)
		}
		if from == "" {
			from = gtid // the first snapshot: the second cursor starts there (the later inits skip what they hold)
		}
		j.doneAt = time.Now().UTC().Format(time.RFC3339)
	}
	vmu.Lock()
	err = vp.Drain()
	vmu.Unlock()
	stopCollect()
	if err != nil {
		return c.failVersion(keys, uuid, elems[0], err)
	}
	c.describe(fmt.Sprintf("version %s: caught up from %s", uuid, from))
	end, err := c.runVersionCursor(ctx, w, uuid, from, seq)
	if err != nil {
		return c.failVersion(keys, uuid, elems[0], err)
	}
	// switched in by its reader: the live capture goes on in the version's path, the old path deleted
	req := repointReq{w: w, uuid: uuid, seq: end.seq, gtid: end.gtid, done: make(chan error, 1)}
	c.mu.Lock()
	req.old = c.state.Stream
	for _, k := range keys {
		c.versionSwitchedIn(k, from)
	}
	c.noteBesides()
	c.mu.Unlock()
	select {
	case c.repoint <- req:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-req.done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// cursorEnd is where a version's second cursor stopped: its last checkpoint and its position.
type cursorEnd struct {
	seq  int64
	gtid string
}

// runVersionCursor is a version's second binlog cursor: from the snapshot's GTID, the changes of
// the feed's tables published into the version's path after its init's parts (seq the last one),
// until the reader writes the switch (its last published checkpoint and position returned) or the
// cursor fails (a binlog purged past the snapshot's GTID: the reload restarts).
func (c *capture) runVersionCursor(ctx context.Context, w Transport, uuid, gtid string, seq int64) (cursorEnd, error) {
	ss, ok := w.(SubStreamer)
	if !ok {
		return cursorEnd{}, fmt.Errorf("the transport holds no version path")
	}
	c.mu.Lock()
	c2 := &capture{cfg: c.cfg, statePath: wire.StatePath(strings.TrimSuffix(c.statePath, ".state.json") + "." + uuid + ".toml"),
		state: wire.State{GTID: gtid, Seq: seq, RestoreDone: true}, bufs: map[string]*tableBuf{}, keyErrs: map[string]bool{}, gtid: gtid, opened: time.Now(),
		maxSize: c.maxSize, maxAge: c.maxAge, packs: map[string]*packBuf{}, packTables: c.packTables, copies: c.copies, copyOrder: c.copyOrder,
		rowKeys: c.rowKeys, txCap: c.txCap, w: w, versionOf: uuid, initSrc: c.initSrc, unpackMetas: c.metas}
	c.mu.Unlock()
	defer os.Remove(c2.statePath)
	defer func() {
		// a cursor that stops: its uploads end before its path is removed (failVersion)
		c2.mu.Lock()
		c2.drainPush()
		c2.mu.Unlock()
	}()
	var id uint32
	if c.cfg.ServerID > 0 {
		id = c.cfg.ServerID + versionCursorIDOffset
	}
	cc, err := newSourceCanal(c.cfg, id)
	if err != nil {
		return cursorEnd{}, err
	}
	c2.c = cc
	cc.SetEventHandler(c2)
	gset, err := mysql.ParseGTIDSet(mysql.MariaDBFlavor, gtid)
	if err != nil {
		cc.Close()
		return cursorEnd{}, fmt.Errorf("GTID %q: %w", gtid, err)
	}
	done := make(chan error, 1)
	go func() { done <- cc.StartFromGTID(gset) }()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			cc.Close()
			return cursorEnd{}, ctx.Err()
		case err := <-done:
			if err == nil {
				err = fmt.Errorf("the source stream ended")
			}
			return cursorEnd{}, fmt.Errorf("the second binlog cursor from %s (a binlog purged past it restarts the reload): %w", gtid, err)
		case <-ticker.C:
			if why := abandonedReason(w); why != "" {
				// its reader dropped the version (a stop interrupted its build): built again
				cc.Close()
				<-done
				return cursorEnd{}, errors.New(why)
			}
			if err := c2.tick(); err != nil {
				cc.Close()
				return cursorEnd{}, err
			}
			var sw versionSwitched
			if found, err := ss.Mark(VersionSwitchedMark, &sw); err != nil {
				cc.Close()
				return cursorEnd{}, err
			} else if found {
				cc.Close()
				<-done
				// what it published last: the live capture goes on from there (the rows it held
				// unpublished are read again); its uploads ended first
				c2.mu.Lock()
				defer c2.mu.Unlock()
				if err := c2.drainPush(); err != nil {
					return cursorEnd{}, err
				}
				return cursorEnd{seq: c2.state.Seq, gtid: c2.state.GTID}, nil
			}
		}
	}
}

// failVersion aborts version uuid of keys on err, and returns it.
func (c *capture) failVersion(keys []string, uuid string, ve wire.VersionElement, err error) error {
	if aerr := c.abortVersion(keys, uuid, ve, err.Error()); aerr != nil {
		return fmt.Errorf("%w; its abort: %v", err, aerr)
	}
	return err
}

// abortVersion aborts version uuid of keys: its abort in the live stream with why (the reader drops
// its tables), its path deleted, forgotten from the State.
func (c *capture) abortVersion(keys []string, uuid string, ve wire.VersionElement, why string) error {
	ve.Op, ve.UUID, ve.Reason = wire.VersionAbort, uuid, why
	c.removeStream(uuid)
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.publishLocked(wire.Manifest{Version: &ve}, nil); err != nil {
		return err
	}
	for _, k := range keys {
		delete(c.state.Versions, k)
	}
	return c.saveState()
}

// liveIndexesReplaced are the live stream's definitions (State.LiveIndexes) of the indexes whose
// configured definition changed since (same name, another id): computed beside the new ones until
// the new version is switched in.
func liveIndexesReplaced(live, cfg []wire.Index) []wire.Index {
	var out []wire.Index
	for _, l := range live {
		for _, c := range cfg {
			if c.Name == l.Name && !l.TableMode() && !c.TableMode() && indexID(c) != indexID(l) {
				out = append(out, l)
			}
		}
	}
	return out
}

// setLiveIndexes records the configured definitions as the live stream's.
func (c *capture) setLiveIndexes() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.state.LiveIndexes = append([]wire.Index(nil), c.cfg.Indexes...)
	c.saveState()
}

// noteBesides copies the init keys built as versions beside the live stream (State.Versions,
// their path not the live stream's: a fresh feed's first version is the live stream itself) for
// versionBuiltBeside; called with mu held, by every save of the State.
func (c *capture) noteBesides() {
	m := map[string]bool{}
	for k, v := range c.state.Versions {
		if v != "" && v != c.state.Stream {
			m[initKeyByName(k)] = true
		}
	}
	// a reload's indexes until a version of each is switched in: between a stale version's abort
	// and the next build, the live stream's parts of the init it rebuilds are skipped too
	for _, n := range c.state.Rebuilding {
		m[n] = true
	}
	c.besides.Store(&m)
}

// initKeyByName is an InitKey with its index named, not identified (name@checksum: the id changes
// with the definition): the parts of an index's in-place init carry the id of the definition they
// were read with, the version rebuilding it the new one's.
func initKeyByName(key string) string {
	index, rest, ok := strings.Cut(key, "|")
	if !ok {
		return key
	}
	if i := strings.LastIndex(index, "@"); i > 0 {
		index = index[:i]
	}
	return index + "|" + rest
}

// versionBuiltBeside says whether the init key is being built as a version beside the live
// stream (noteBesides), without mu: the applier asks it while the capture may hold mu across an
// upload's drain.
func (c *capture) versionBuiltBeside(initKey string) bool {
	m := c.besides.Load()
	return m != nil && (*m)[initKeyByName(initKey)]
}

// keepRebuilding: the versions a stop left, aborted and built again from scratch, still supersede
// the live stream's former init of their index until one is switched in (State.Rebuilding). With
// mu held.
func (c *capture) keepRebuilding() {
	// an index whose configured definition's init is done and that has no version building was
	// switched in: a Rebuilding entry of it is what a switch followed before 08/12 left there
	// (versionSwitchedIn), dropped
	ids := map[string]bool{}
	for _, idx := range c.cfg.Indexes {
		ids[indexID(idx)] = true
	}
	c.state.Rebuilding = slices.DeleteFunc(c.state.Rebuilding, func(n string) bool {
		for k := range c.state.Versions {
			if initKeyByName(k) == n {
				return false
			}
		}
		for k := range c.state.Inits {
			if index, _, _ := splitInitKey(k); initKeyByName(k) == n && ids[index] {
				return true
			}
		}
		return false
	})
	for k, u := range c.state.Versions {
		if u != c.state.Stream && !slices.Contains(c.state.Rebuilding, initKeyByName(k)) {
			c.state.Rebuilding = append(c.state.Rebuilding, initKeyByName(k))
		}
	}
	c.noteBesides()
}

// initsInPlace: the inits of jobs are published in the live stream itself (no version beside it: a
// fresh feed, or a destination that builds its reload in place): their indexes leave
// State.Rebuilding, which a reload request set, so the reader no longer takes their live-stream
// parts for an init a version supersedes. Left there, every part of the in-place init was skipped
// and the table stayed empty (ColumnStore, 08/12).
func (c *capture) initsInPlace(jobs []*initJob) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	changed := false
	for _, j := range jobs {
		n := initKeyByName(j.key)
		if slices.Contains(c.state.Rebuilding, n) {
			c.state.Rebuilding = slices.DeleteFunc(c.state.Rebuilding, func(r string) bool { return r == n })
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return c.saveState()
}
