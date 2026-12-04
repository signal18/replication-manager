// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/go-mysql-org/go-mysql/mysql"
	"github.com/signal18/replication-manager/cluster/replplugin/wire"
	"github.com/signal18/replication-manager/utils/dbhelper"
)

// The publisher's side of a version built beside the live stream (CDC_S3_STREAM.md, "The build
// and the reload of an index: versions", 4 and 5). A feed with a position whose index needs an
// init (a reload, a changed definition) keeps reading its binlog for the live version, and builds
// the new version in its own sub-stream: a version element in the live stream (its start), the
// init read in one consistent snapshot, then a second binlog cursor from the snapshot's GTID whose
// deltas follow the init's parts in the sub-stream. The reader catches the version up and switches
// it in, then writes the switch into the sub-stream: the second cursor stops and the sub-stream is
// removed; the init is recorded done. A failure (the binlog at the snapshot's GTID purged, a read
// error) aborts the version (its abort in the live stream) and builds it again from scratch.

// versionCursorIDOffset is added to the feed's replica id for its second cursor: two binlog
// readers of one replica id on one source kill each other (the source drops the older one).
// Feed ids are 3,000,000,000 + 0..99,999 (columnstorePluginServerID): the cursors take the next
// 100,000.
const versionCursorIDOffset = 100000

// versionRetry is the wait before a version's build that failed starts again.
var versionRetry = 30 * time.Second

// versionBuildsBeside says whether this feed builds its pending inits as versions beside the live
// stream: a feed with a position, publisher and reader in this process (one transport it can
// open sub-streams in), a destination whose tables the core makes and switches itself, versions
// not switched off. Otherwise its inits run before the binlog, in the live stream, as before.
func (c *capture) versionBuildsBeside(ap *applier, jobs []*initJob) bool {
	if len(jobs) == 0 || ap == nil || c.cfg.NoShadow || c.cfg.Role != "" || c.state.GTID == "" {
		return false
	}
	if _, ok := c.w.(SubStreamer); !ok {
		return false
	}
	switch ap.dest.(type) {
	case SchemaCreator, TableMaker, StoreTarget:
		return false
	}
	for _, j := range jobs {
		if j.backup {
			return false // a backup's init: its GTID checked against the position, in the live stream
		}
		if idx, ok := ap.indexByID(j.elem.Index); ok && IsColumnstoreEngine(idx.TargetEngineName()) {
			return false
		}
	}
	db, err := ap.openTarget()
	if err != nil || db == nil {
		return false
	}
	defer db.Close()
	return !dbhelper.IsPostgresConn(db)
}

// abortStaleVersions: the versions a stop left in the State are aborted (their abort in the live
// stream, their sub-streams removed); their inits are pending again and build new versions.
func (c *capture) abortStaleVersions() error {
	c.mu.Lock()
	stale := make(map[string]string, len(c.state.Versions))
	for k, u := range c.state.Versions {
		stale[k] = u
	}
	c.mu.Unlock()
	for key, uuid := range stale {
		// switched in by its reader before the stop: the build is done, only recorded now
		if sub, err := versionSub(c.w, uuid); err == nil {
			var sw versionSwitched
			if ss, ok := sub.(SubStreamer); ok {
				if found, err := ss.Mark(VersionSwitchedMark, &sw); err == nil && found {
					ss.Remove()
					c.mu.Lock()
					if c.state.Inits == nil {
						c.state.Inits = map[string]string{}
					}
					c.state.Inits[key] = sw.GTID
					delete(c.state.Versions, key)
					err := wire.WriteState(c.statePath, c.state)
					c.mu.Unlock()
					if err != nil {
						return err
					}
					continue
				}
			}
		}
		index, schema, table := splitInitKey(key)
		if err := c.abortVersion(key, uuid, wire.VersionElement{Index: index, Schema: schema, Table: table}, "its publisher restarted, built again"); err != nil {
			return err
		}
	}
	return nil
}

// takeRebuildRequest takes replication-manager's request to build the feed's indexes again
// (wire.RebuildRequestPath, an index's reload): their inits are forgotten from the State, the
// position kept, so they are pending and built as new versions (beside the live stream when the
// feed can); the request is removed once the State is written.
func (c *capture) takeRebuildRequest() error {
	req := strings.TrimSuffix(c.statePath, ".state.json") + ".rebuild"
	if _, err := os.Stat(req); err != nil {
		return nil
	}
	c.mu.Lock()
	c.state.Inits = nil
	err := wire.WriteState(c.statePath, c.state)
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

// runVersionBuilds builds the version of each job, one after the other, each again after
// versionRetry when it fails, until ctx ends.
func (c *capture) runVersionBuilds(ctx context.Context, jobs []*initJob) {
	c.mu.Lock()
	c.inits = jobs
	c.state.InitStartedAt, c.state.InitDoneAt = time.Now().UTC().Format(time.RFC3339), ""
	c.mu.Unlock()
	for _, j := range jobs {
		for ctx.Err() == nil {
			err := c.runVersionBuild(ctx, j)
			if err == nil {
				break
			}
			c.describe(fmt.Sprintf("version of %s.%s: %s; built again in %s", j.elem.Schema, j.elem.Table, err, versionRetry))
			select {
			case <-ctx.Done():
				return
			case <-time.After(versionRetry):
			}
			if j2, err := c.rebuildJob(ctx, j); err == nil {
				j = j2 // a fresh source read: the previous one was closed
			}
		}
	}
	c.mu.Lock()
	c.state.InitDoneAt = time.Now().UTC().Format(time.RFC3339)
	wire.WriteState(c.statePath, c.state)
	c.mu.Unlock()
	c.describe("")
}

// rebuildJob is a new init job for the destination of j (its source read is single use).
func (c *capture) rebuildJob(ctx context.Context, j *initJob) (*initJob, error) {
	if c.ap == nil || c.initSrc == nil {
		return nil, fmt.Errorf("no source")
	}
	for _, m := range c.ap.indexes {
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

// runVersionBuild builds one version of j's destination beside the live stream, until its reader
// switched it in (nil) or it fails (aborted, the error returned).
func (c *capture) runVersionBuild(ctx context.Context, j *initJob) error {
	uuid := NewVersionUUID()
	sub, err := versionSub(c.w, uuid)
	if err != nil {
		return err
	}
	ve := wire.VersionElement{Op: wire.VersionStart, UUID: uuid, Index: j.elem.Index, Schema: j.elem.Schema, Table: j.elem.Table}
	c.mu.Lock()
	if c.state.Versions == nil {
		c.state.Versions = map[string]string{}
	}
	c.state.Versions[j.key] = uuid
	err = wire.WriteState(c.statePath, c.state)
	if err == nil {
		err = c.publishLocked(wire.Manifest{Version: &ve}, nil)
	}
	c.mu.Unlock()
	if err != nil {
		return fmt.Errorf("the start of version %s: %w", uuid, err)
	}
	j.version = uuid
	j.startedAt = time.Now().UTC().Format(time.RFC3339)
	c.describe(fmt.Sprintf("version %s of %s.%s: init (%s) beside the live stream", uuid, j.elem.Schema, j.elem.Table, j.elem.Source))
	var seq int64
	gtid, err := runInit(ctx, j, func(string) error { return nil }, func(m wire.Manifest, files map[string][]byte) error {
		seq++
		m.Seq = seq
		if m.Schema != nil {
			m.GTID = m.Schema.GTID
		} else if m.Init != nil {
			m.GTID = m.Init.GTID
		}
		_, err := publishTo(sub, m, files)
		return err
	})
	if err != nil {
		return c.failVersion(j.key, uuid, ve, err)
	}
	j.doneAt = time.Now().UTC().Format(time.RFC3339)
	c.describe(fmt.Sprintf("version %s of %s.%s: caught up from %s", uuid, j.elem.Schema, j.elem.Table, gtid))
	if err := c.runVersionCursor(ctx, sub, uuid, gtid, seq); err != nil {
		return c.failVersion(j.key, uuid, ve, err)
	}
	// switched in by the reader: the init is done, its sub-stream removed
	if ss, ok := sub.(SubStreamer); ok {
		ss.Remove()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.state.Inits == nil {
		c.state.Inits = map[string]string{}
	}
	c.state.Inits[j.key] = gtid
	delete(c.state.Versions, j.key)
	return wire.WriteState(c.statePath, c.state)
}

// runVersionCursor is a version's second binlog cursor: from the snapshot's GTID, the changes of
// the feed's tables published into the version's sub-stream after its init's parts (seq the last
// one), until the reader writes the switch (nil) or the cursor fails (a binlog purged past the
// snapshot's GTID: the reload restarts).
func (c *capture) runVersionCursor(ctx context.Context, sub Transport, uuid, gtid string, seq int64) error {
	ss, ok := sub.(SubStreamer)
	if !ok {
		return fmt.Errorf("the transport holds no sub-stream")
	}
	c.mu.Lock()
	c2 := &capture{cfg: c.cfg, statePath: wire.StatePath(strings.TrimSuffix(c.statePath, ".state.json") + "." + VersionSubStream(uuid) + ".toml"),
		state: wire.State{GTID: gtid, Seq: seq, RestoreDone: true}, bufs: map[string]*tableBuf{}, keyErrs: map[string]bool{}, gtid: gtid, opened: time.Now(),
		maxSize: c.maxSize, maxAge: c.maxAge, packs: map[string]*packBuf{}, packTables: c.packTables, copies: c.copies, copyOrder: c.copyOrder,
		rowKeys: c.rowKeys, txCap: c.txCap, w: sub, versionOf: uuid}
	c.mu.Unlock()
	defer os.Remove(c2.statePath)
	var id uint32
	if c.cfg.ServerID > 0 {
		id = c.cfg.ServerID + versionCursorIDOffset
	}
	cc, err := newSourceCanal(c.cfg, id)
	if err != nil {
		return err
	}
	c2.c = cc
	cc.SetEventHandler(c2)
	gset, err := mysql.ParseGTIDSet(mysql.MariaDBFlavor, gtid)
	if err != nil {
		cc.Close()
		return fmt.Errorf("GTID %q: %w", gtid, err)
	}
	done := make(chan error, 1)
	go func() { done <- cc.StartFromGTID(gset) }()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			cc.Close()
			return ctx.Err()
		case err := <-done:
			if err == nil {
				err = fmt.Errorf("the source stream ended")
			}
			return fmt.Errorf("the second binlog cursor from %s (a binlog purged past it restarts the reload): %w", gtid, err)
		case <-ticker.C:
			if err := c2.tick(); err != nil {
				cc.Close()
				return err
			}
			var sw versionSwitched
			if found, err := ss.Mark(VersionSwitchedMark, &sw); err != nil {
				cc.Close()
				return err
			} else if found {
				cc.Close()
				return nil
			}
		}
	}
}

// failVersion aborts version uuid of key on err, and returns it.
func (c *capture) failVersion(key, uuid string, ve wire.VersionElement, err error) error {
	if aerr := c.abortVersion(key, uuid, ve, err.Error()); aerr != nil {
		return fmt.Errorf("%w; its abort: %v", err, aerr)
	}
	return err
}

// abortVersion aborts version uuid of key: its abort in the live stream with why (the reader drops
// its tables), its sub-stream removed, forgotten from the State.
func (c *capture) abortVersion(key, uuid string, ve wire.VersionElement, why string) error {
	ve.Op, ve.UUID, ve.Reason = wire.VersionAbort, uuid, why
	if sub, err := versionSub(c.w, uuid); err == nil {
		if ss, ok := sub.(SubStreamer); ok {
			ss.Remove()
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.publishLocked(wire.Manifest{Version: &ve}, nil); err != nil {
		return err
	}
	delete(c.state.Versions, key)
	return wire.WriteState(c.statePath, c.state)
}
