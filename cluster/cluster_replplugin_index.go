// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"context"
	"errors"
	"fmt"
	"github.com/signal18/replication-manager/cluster/configurator"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/misc"
	"github.com/signal18/replication-manager/utils/splitdump"
)

// The indexes of an analytic child's denormalize mode (CDC_CORE.md "Denormalize"): the cluster
// configuration holds them (replication-plugin-index), the plugin TOML of the child gets them,
// and the plugin restarts with them (a new index starts with its init).

// ErrReplPluginIndexesPinned is the refusal of a change of a list a config file sets.
var ErrReplPluginIndexesPinned = errors.New("the indexes are set by a config file (replication-plugin-index): change them there")

// ReplicationPluginIndexesPinned: a config file sets the list: the API cannot change it.
func (cluster *Cluster) ReplicationPluginIndexesPinned() bool {
	_, pinned := cluster.Conf.GetImmuableFlag("replication-plugin-index")
	return pinned
}

// PutReplicationPluginIndex adds an index or replaces the one of its name, then writes the
// list into the child's plugin TOML.
func (cluster *Cluster) PutReplicationPluginIndex(idx config.ReplicationPluginIndex) error {
	if cluster.ReplicationPluginIndexesPinned() {
		return ErrReplPluginIndexesPinned
	}
	if idx.MergeInterval != nil && *idx.MergeInterval == 0 && IsConsolidatedIndexEngine(idx.TargetEngine) {
		return fmt.Errorf("index %s: merge-interval 0 (each checkpoint applied) is refused on %s: a column store accumulates its changes in the staging and merges on an interval; leave it unset (%d s) or give 1 to 86400 seconds", idx.Name, idx.TargetEngine, ConsolidatedMergeIntervalDefault)
	}
	if idx.Slice > 0 {
		// a slice of a shared front: the MariaDB destination's row engines (InnoDB, Aria, RocksDB),
		// whose slice tables the front reads by name; the S3 destination, whose S3 tables the front
		// reads by partition (its plugin repoints them, CDC_S3_STREAM.md "S3 slices"); a PostgreSQL
		// target, whose front is a view UNION ALL of the slices' tables
		switch dest := cluster.analyticIndexDest(idx); dest {
		case ReplicationPluginMariaDBMariaDBCDC, ReplicationPluginMariaDBS3CDC:
			// the shared front is a Spider table: Spider loadable on the child, as an index engine is
			// (its db tag added, WARN0369 until a rolling restart loads it), or refused saying why
			front := idx
			front.TargetEngine = "spider"
			if err := cluster.indexEngineTag(front); err != nil {
				return err
			}
		case ReplicationPluginMariaDBPostgreSQLCDC:
		default:
			return fmt.Errorf("index %s: a slice (several indexes into one table) goes through the MariaDB destination (InnoDB, Aria, RocksDB), the S3 destination or a PostgreSQL target; %s takes none", idx.Name, dest)
		}
	}
	if err := cluster.indexEngineTag(idx); err != nil {
		return err
	}
	if strings.EqualFold(strings.TrimSpace(idx.TargetEngine), wire.EngineAriaPacked) {
		// packed Aria's partitions are read through a Spider front
		front := idx
		front.TargetEngine = "spider"
		if err := cluster.indexEngineTag(front); err != nil {
			return err
		}
	}
	if cluster.analyticIndexDest(idx) == ReplicationPluginMariaDBS3CDC && (strings.TrimSpace(idx.PartitionColumn) == "" || strings.TrimSpace(idx.PartitionPeriod) == "") {
		// the S3 destination keeps closed partitions in S3 and rebuilds the ones a delta touches: its
		// plugin refuses an unpartitioned table at its start, a refusal no one saw (dev4-dwh 01/12)
		return fmt.Errorf("index %s: an S3 index is partitioned: give partition-column and partition-period", idx.Name)
	}
	if dest := cluster.analyticIndexDest(idx); defaultCDCManifest(dest).Tier == config.ConstArchiveTierEnterprise {
		// an enterprise destination (Kafka, Valkey): refused now, with the tier, rather than a
		// plugin that never starts
		if err := cluster.replPluginAllowed(dest); err != nil {
			return fmt.Errorf("index %s: %w", idx.Name, err)
		}
	}
	cluster.indexPluginTags(idx)
	cluster.indexTargetDefaultTags(idx)
	if err := cluster.Conf.PutReplicationPluginIndex(idx); err != nil {
		return err
	}
	cluster.Save()
	return cluster.writeReplPluginIndexes()
}

// indexPluginTags: the tags the manifest of the index's destination plugin names (DuckDB's
// localinfile: it loads its parts with LOAD DATA LOCAL INFILE), added to the child as the child's
// own destination plugin's are (addAnalyticTags), applied live where the tag's settings are dynamic
// (local_infile): the init of a DuckDB index failed with error 4166 (dev4-dwh 30/11).
func (cluster *Cluster) indexPluginTags(idx config.ReplicationPluginIndex) {
	// an index destination is an analytic server (AnalyticDBTag), applied live like the others
	if !cluster.Configurator.HaveTag(configurator.TypeDB, AnalyticDBTag) {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Index %s: adding database tag %s", idx.Name, AnalyticDBTag)
		cluster.AddDBTag(AnalyticDBTag, true)
	}
	m, err := cluster.replPluginManifest(cluster.analyticIndexDest(idx))
	if err != nil {
		return // the plugin is missing: its own state says so
	}
	for _, tag := range m.Tags {
		if tag == "s3" && strings.EqualFold(strings.TrimSpace(idx.TargetEngine), wire.EngineAriaPacked) {
			continue // packed Aria goes through the S3 destination without the S3 engine
		}
		if !cluster.Configurator.HaveTag(configurator.TypeDB, tag) {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Index %s: adding database tag %s for its destination %s", idx.Name, tag, m.Name)
			cluster.AddDBTag(tag, true)
		}
	}
}

// indexEngineTag: the index's engine must be loadable on the child. Built in, or already loaded on
// its master: nothing to do. Loadable by the engines bundle: its db tag is added to the child (the
// child's engines are its own), the restart cookie set, and WARN0369 says the engine is not loaded
// until a rolling restart of the database fetches it (it re-renders the service, whose bundle init container lists the engines); the index is kept and its init waits
// for the engine. Loadable by nothing: refused, saying why, nothing stored.
func (cluster *Cluster) indexEngineTag(idx config.ReplicationPluginIndex) error {
	engine := strings.ToLower(strings.TrimSpace(idx.TargetEngine))
	tag, ok := EnginesBundleLoads(cluster.Conf, cluster.Conf.ProvDbImg, engine)
	if tag == "" {
		return nil // built in (InnoDB, Aria) or not an engine of the bundle
	}
	if m := cluster.GetMaster(); m != nil && m.Plugins != nil {
		for _, e := range enginesBundleTagEngines {
			if e.tag == tag && m.HasInstallPlugin(e.plugin) {
				return nil
			}
		}
	}
	if cluster.Configurator.HaveTag(configurator.TypeDB, tag) {
		return nil // asked already: WARN0369 says it is not loaded yet
	}
	if !ok {
		return fmt.Errorf("index %s: the engine %s is not loaded on %s and cannot be: the engines bundle (prov-db-docker-engines-bundle) is off or the image %s is not an official MariaDB one", idx.Name, idx.TargetEngine, cluster.Name, cluster.Conf.ProvDbImg)
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Index %s: the engine %s is not loaded on %s, db tag %s added: a rolling restart of the database loads it", idx.Name, idx.TargetEngine, cluster.Name, tag)
	cluster.AddDBTag(tag, false)
	return nil
}

// DeleteReplicationPluginIndex removes an index and everything it made on the child (the child is
// ours): its files, its position, its destination table, its versions and its work tables
// (purgeReplPluginIndexFiles).
func (cluster *Cluster) DeleteReplicationPluginIndex(name string) error {
	if cluster.ReplicationPluginIndexesPinned() {
		return ErrReplPluginIndexesPinned
	}
	var removed *config.ReplicationPluginIndex
	for _, e := range cluster.Conf.ReplicationPluginIndexList() {
		if e.Name == name {
			e := e
			removed = &e
		}
	}
	if !cluster.Conf.DeleteReplicationPluginIndex(name) {
		return fmt.Errorf("no index %s", name)
	}
	cluster.Save()
	if err := cluster.writeReplPluginIndexes(); err != nil {
		return err
	}
	if removed != nil {
		return cluster.purgeReplPluginIndex(cluster.analyticIndexPath(name), name, removed.SlaveSchema, removed.SlaveTable)
	}
	return nil
}

// purgeReplPluginIndex removes what a removed index leaves (its process stopped first): its TOML,
// State, applied and merged files and checkpoints, its position on the child's master, and its CDC
// work tables there, and its destination table with its versions' objects (the child is ours). A
// removal that only disabled the TOML left the files behind: a link shown stopped, and an index
// added again under the same name replayed the old position (#2479). schema and table are the
// index's destination, "" when unknown (a TOML left by an older removal): then no work table is
// dropped, its name being unknown.
func (cluster *Cluster) purgeReplPluginIndex(path, name, schema, table string) error {
	return cluster.purgeReplPluginIndexFiles(path, name, schema, table, false)
}

// ReloadReplicationPluginIndex reloads one index from its source (the API's
// replication-plugin-index-actions/reload, an index link's "Reload index"): what a removal purges
// (purgeReplPluginIndex: its process held, its state, applied and merged files and checkpoints, its
// position on the master, its CDC work tables) with its definition and its TOML kept, so its
// process starts again with no position and runs its init, which empties its table and fills it
// again from its source. The link is kept (T27); the master's WARN0352 says the index is reloading
// until its link runs again.
func (cluster *Cluster) ReloadReplicationPluginIndex(name string) error {
	return cluster.reloadReplicationPluginIndex(name, LinkByOperator)
}

// reloadReplicationPluginIndex is ReloadReplicationPluginIndex for the reason by (the WARN0352 of
// the link): the operator, or the index's store that lost it (reloadLostStoreIndex).
func (cluster *Cluster) reloadReplicationPluginIndex(name, by string) error {
	if cluster.ReplicationPluginIndexesPinned() {
		return ErrReplPluginIndexesPinned
	}
	for _, e := range cluster.Conf.ReplicationPluginIndexList() {
		if e.Name != name {
			continue
		}
		path := cluster.analyticIndexPath(name)
		if _, err := os.Stat(path); err != nil {
			return fmt.Errorf("index %s has no process yet (%s): nothing to reload", name, path)
		}
		gone := cluster.replPluginIndexTablesGone(e)
		if len(gone) > 0 {
			// the child lost the index's tables (reprovisioned): a version beside them has no
			// live table to keep serving, partition ahead or rename at its switch (dev3 04/12:
			// "no column ... to partition by" on every round); built again from scratch
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Index %s of %s: %s.%s gone from the child, the reload rebuilds the index from scratch (no version beside it)", name, cluster.Name, e.SlaveSchema, strings.Join(gone, ", "))
		}
		// an index its store lost is loaded again in place: built beside, its live apply kept
		// failing on the store's missing index and the new version never caught up (09/12); so is
		// an index whose source lost its position (NeedsInit: error 1236), its capture unable to
		// read from there for a version beside either
		if st, err := wire.ReadState(wire.StatePath(path)); err == nil && st.GTID != "" && !st.NeedsInit && cluster.Conf.ReplicationPluginReloadShadow && len(gone) == 0 && by != LinkByStoreLost {
			// versions (CDC_S3_STREAM.md): the process keeps its position and builds the index
			// again as a new version beside the live one, switched in once caught up; the live
			// version keeps serving and receiving the stream meanwhile
			release := cluster.holdReplPluginAt(path)
			err := os.WriteFile(wire.RebuildRequestPath(path), []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0640)
			release()
			if err != nil {
				return fmt.Errorf("index %s: the reload request: %w", name, err)
			}
			if m := cluster.GetMaster(); m != nil {
				m.recordLinkChange(cdcLinkPrefix+replPluginIndexDestPrefix+name, linkOpRebuild, by)
			}
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Index %s of %s: reload requested (%s), a new version of %s.%s is built beside the live one and switched in once caught up", name, cluster.Name, by, e.SlaveSchema, e.SlaveTable)
			return nil
		}
		if err := cluster.purgeReplPluginIndexFiles(path, name, e.SlaveSchema, e.SlaveTable, true); err != nil {
			return err
		}
		if m := cluster.GetMaster(); m != nil {
			m.recordLinkChange(cdcLinkPrefix+replPluginIndexDestPrefix+name, linkOpReload, by)
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Index %s of %s: reload requested (%s), its next init empties %s.%s and fills it again", name, cluster.Name, by, e.SlaveSchema, e.SlaveTable)
		return nil
	}
	return fmt.Errorf("no index %s", name)
}

// replPluginIndexTablesGone: the tables the index writes (WrittenTables) that its child's master
// does not have; none when the master or its answer is unknown (the reload then builds a version
// as usual), and none for an index written into an app (ClickHouse, Manticore...): its tables are
// the app's, never the child's database's, and the master's answer would send every reload of it
// to a rebuild from scratch (the live table emptied, no version beside it).
func (cluster *Cluster) replPluginIndexTablesGone(e config.ReplicationPluginIndex) []string {
	if config.IsAppIndexEngine(e.TargetEngine) || config.IsBucketIndexEngine(e.TargetEngine) {
		return nil
	}
	m := cluster.GetMaster()
	if m == nil || m.Conn == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := m.Conn.Connx(ctx)
	if err != nil {
		return nil
	}
	defer conn.Close()
	return tablesGone(e, func(schema, table string) (bool, error) {
		ok, q, err := dbhelper.TableExists(ctx, conn, schema, table)
		cluster.LogSQL(q, err, m.URL, "ReplPluginIndex", config.LvlErr, "Index %s of %s: its table %s.%s not looked for: %s", e.Name, cluster.Name, schema, table, err)
		return ok, err
	})
}

// tablesGone: the tables of e (WrittenTables in its SlaveSchema) exists says are not there; an
// error of exists counts as there (unknown is never a rebuild from scratch).
func tablesGone(e config.ReplicationPluginIndex, exists func(schema, table string) (bool, error)) []string {
	if e.SlaveSchema == "" {
		return nil
	}
	var gone []string
	for _, t := range e.WrittenTables() {
		if ok, err := exists(e.SlaveSchema, t); err == nil && !ok {
			gone = append(gone, t)
		}
	}
	return gone
}

// purgeReplPluginIndexFiles purges an index's process files, position and work tables (see
// purgeReplPluginIndex); keepTOML keeps its TOML (a reload: the index stays, its process restarts).
func (cluster *Cluster) purgeReplPluginIndexFiles(path, name, schema, table string, keepTOML bool) error {
	release := cluster.holdReplPluginAt(path)
	defer release()
	// read before its TOML goes: an index's position and work tables were written out of the
	// binlog, so their removal is too (replicated, it fails on a replica without them)
	stream := replPluginStreamAt(path)
	files := []string{wire.StatePath(path), wire.AppliedPath(path), wire.MergedPath(path)}
	if !keepTOML {
		files = append(files, path)
	}
	for _, f := range files {
		if err := os.Remove(f); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	if err := os.RemoveAll(wire.CheckpointDir(path)); err != nil {
		return err
	}
	if !keepTOML {
		// a removal: its spool and the State of each of its versions' streams go too
		stem := strings.TrimSuffix(path, filepath.Ext(path))
		if err := os.RemoveAll(stem + ".spool"); err != nil {
			return err
		}
		if states, err := filepath.Glob(stem + ".*.state.json"); err == nil {
			for _, f := range states {
				if err := os.Remove(f); err != nil && !os.IsNotExist(err) {
					return err
				}
			}
		}
	}
	if keepTOML {
		// a reload: the process starts again with no position, so with the State an index's
		// process starts with (written with its TOML, writeReplPluginIndexes): no State
		// read as one waiting for a seed's restore on its stdin, and the index sat "waiting"
		// with 0 rows forever (a Manticore and a Memcached index, 03/12)
		if err := wire.WriteState(wire.StatePath(path), wire.State{RestoreDone: true}); err != nil {
			return err
		}
	}
	m := cluster.GetMaster()
	if m == nil || m.Conn == nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Index %s of %s removed: no master, its position and work tables stay on the target until the next seed", name, cluster.Name)
		return nil
	}
	ctx := context.Background()
	conn, done, err := m.cdcTargetConn(stream)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Index %s of %s removed: no session out of the binlog on %s: %s", name, cluster.Name, m.URL, err)
		return err
	}
	defer done()
	reader := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	q, err := dbhelper.DeleteCDCPosition(ctx, conn, wire.CDCSchema, wire.CDCPositionTable, reader)
	cluster.LogSQL(q, err, m.URL, "ReplPluginIndex", config.LvlErr, "Index %s of %s removed: its position %s not dropped on %s: %s", name, cluster.Name, reader, m.URL, err)
	if err != nil {
		return err
	}
	if schema == "" || table == "" {
		return nil
	}
	var dropped []string
	bases := []string{table}
	if !keepTOML {
		// a removal drops every object the index made on the child: its destination table (a
		// front first), its versions' tables, its partitions' and load tables, its live views; each
		// after any DDL still running on it is stopped; then the work tables of each version below
		objs, more, err := cluster.dropReplPluginIndexObjects(ctx, conn, schema, table)
		dropped = append(dropped, objs...)
		if err != nil {
			cluster.LogSQL(strings.Join(objs, "; "), err, m.URL, "ReplPluginIndex", config.LvlErr, "Index %s of %s removed: its tables on %s: %s", name, cluster.Name, m.URL, err)
			return err
		}
		bases = append(bases, more...)
	}
	var work []string
	for _, b := range bases {
		work = append(work, wire.CDCWorkTables(name, schema, b)...)
	}
	for _, t := range work {
		// through dbhelper (T1, T23): a PostgreSQL child's work tables are dropped its way
		q, err := dbhelper.DropTable(ctx, conn, m.DBVersion, wire.CDCSchema, t)
		if err != nil {
			cluster.LogSQL(q, err, m.URL, "ReplPluginIndex", config.LvlErr, "Index %s of %s removed: %s", name, cluster.Name, err)
			return err
		}
		dropped = append(dropped, q)
	}
	for _, b := range bases {
		for _, role := range []string{wire.CDCRoleSourceKeys, wire.CDCRoleDestKeys} {
			qs, err := dbhelper.DropTablesWithPrefix(ctx, conn, m.DBVersion, wire.CDCSchema, wire.CDCSummedTablePrefix(name, schema, b, role))
			dropped = append(dropped, qs...)
			if err != nil {
				cluster.LogSQL(strings.Join(qs, "; "), err, m.URL, "ReplPluginIndex", config.LvlErr, "Index %s of %s removed: %s", name, cluster.Name, err)
				return err
			}
		}
	}
	if keepTOML {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Index %s of %s reloaded: its files, its position and its work tables dropped on %s (%s); its table %s.%s kept", name, cluster.Name, m.URL, strings.Join(dropped, "; "), schema, table)
		return nil
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Index %s of %s removed: its files, its position, its tables %s.%s and its versions, and its work tables dropped on %s (%s)", name, cluster.Name, schema, table, m.URL, strings.Join(dropped, "; "))
	return nil
}

// replIndexDDLWait: the longest a removal waits for a DDL it stopped on one of the index's tables
const replIndexDDLWait = 2 * time.Minute

// dropReplPluginIndexObjects drops the destination schema.table of a removed index and every object
// made beside it (dbhelper.ListIndexObjects: versions, partitions' and load tables, live views),
// fronts first, each after any DDL on it is stopped. It returns the statements run and the bases
// of the versions found (<table>_<uuid>), whose work tables the caller drops. On the server's pool
// (an index whose writes are in the binlog: cdcTargetConn), one session of it.
func (cluster *Cluster) dropReplPluginIndexObjects(ctx context.Context, conn dbhelper.RebindQueryExecer, schema, table string) ([]string, []string, error) {
	var c *sqlx.Conn
	switch x := conn.(type) {
	case *sqlx.Conn:
		c = x
	case *sqlx.DB:
		one, err := x.Connx(ctx)
		if err != nil {
			return nil, nil, err
		}
		defer one.Close()
		c = one
	default:
		return nil, nil, fmt.Errorf("no session to drop the tables of %s.%s", schema, table)
	}
	objs, q, err := dbhelper.ListIndexObjects(ctx, c, schema, table)
	if err != nil {
		return []string{q}, nil, err
	}
	var bases []string
	seen := map[string]bool{table: true}
	for _, o := range objs {
		if !seen[o.Base] {
			seen[o.Base] = true
			bases = append(bases, o.Base)
		}
	}
	ran, err := dbhelper.DropIndexObjects(ctx, c, schema, objs, replIndexDDLWait)
	return ran, bases, err
}

// replPluginStreamAt: the link of the TOML at path keeps an index (wire.Config.IndexStream), whose
// writes on its target are out of the binlog; an unreadable TOML counts as one (a statement out of
// the binlog at worst leaves a row on a replica, a replicated one stops a replica without the table).
func replPluginStreamAt(path string) bool {
	var c wire.Config
	if _, err := toml.DecodeFile(path, &c); err != nil {
		return true
	}
	return c.IndexStream()
}

// cdcTargetConn is what replication-manager's own statements on a CDC link's target run on: for an
// index (stream), a session out of the binlog (GetConnNoBinlog), like the link's own writes; for a
// copy, the server's pool, the binlog on like the copy. done releases the session.
func (server *ServerMonitor) cdcTargetConn(stream bool) (dbhelper.RebindQueryExecer, func(), error) {
	if !stream {
		return server.Conn, func() {}, nil
	}
	nb, err := server.GetConnNoBinlog(server.Conn)
	if err != nil {
		return nil, nil, err
	}
	if nb == nil {
		return nil, nil, fmt.Errorf("no connection to %s", server.URL)
	}
	return nb.Conn, func() { nb.Close() }, nil
}

// replPluginIndexDestPrefix names the TOML of an index destination other than the child's own:
// index-<plugin>.toml in the plugin directory, a process, a binlog reader and a position of its
// own (the position is keyed by the TOML's name), beside the child's own plugin.
const replPluginIndexDestPrefix = "index-"

// analyticIndexDest is the plugin whose binary writes index e, its process: its own destination
// (canonical name), else the child's (replication-plugin-destination); for the MariaDB destination,
// the writer of the index's engine when it is not the MariaDB destination itself
// (IndexEngineDestination: S3's plugin, DuckDB's apply provider). The names stay those the TOMLs
// hold (repl-mariadb-duckdb-cdc for a DuckDB index), so no index TOML is rewritten.
func (cluster *Cluster) analyticIndexDest(e config.ReplicationPluginIndex) string {
	d := CanonicalReplicationPluginName(e.Destination)
	if d == "" {
		d = CanonicalReplicationPluginName(cluster.Conf.ReplicationPluginDestination)
	}
	if d == ReplicationPluginMariaDBMariaDBCDC {
		if w := cluster.IndexEngineDestination(e.TargetEngine); w != "" {
			return w
		}
	}
	return d
}

// analyticIndexLink is the plugin index e's link is shown and managed under, and the plugin that
// applies it when that is another one (an apply provider: the DuckDB engine of the MariaDB
// destination is the link of repl-mariadb-mariadb-cdc, applied by repl-mariadb-duckdb-cdc).
func (cluster *Cluster) analyticIndexLink(e config.ReplicationPluginIndex) (link, apply string) {
	apply = cluster.analyticIndexDest(e)
	m := cluster.cdcManifestOf(apply)
	engine := e.TargetEngine
	if strings.TrimSpace(engine) == "" && m.ApplyProvider != nil && len(m.ApplyProvider.Engines) == 1 {
		engine = m.ApplyProvider.Engines[0]
	}
	if m.ApplyProvider != nil && m.ApplyProvider.Provides(m.ApplyProvider.Plugin, engine) {
		return CanonicalReplicationPluginName(m.ApplyProvider.Plugin), apply
	}
	return apply, ""
}

// IndexEngineDestination is the plugin whose binary writes an index of engine on the MariaDB
// destination when it is not the MariaDB destination itself, "" otherwise (InnoDB, Aria, TidesDB,
// RocksDB, ColumnStore): S3, a destination of its own (rebuilt by partition, repl-mariadb-s3-cdc);
// any other engine, its apply provider (indexEngineApplyProvider: the enterprise DuckDB plugin for
// DuckDB), whose index stays a link of the MariaDB destination.
func (cluster *Cluster) IndexEngineDestination(engine string) string {
	engine = strings.ToLower(strings.TrimSpace(engine))
	if engine == "s3" || engine == wire.EngineAriaPacked {
		// packed Aria: the S3 destination's per-partition path, packed by the database jobs
		return ReplicationPluginMariaDBS3CDC
	}
	switch engine {
	case "manticore":
		return ReplicationPluginMariaDBManticoreCDC
	case "valkey", "redis":
		return ReplicationPluginMariaDBValkeyCDC
	case "memcached":
		return ReplicationPluginMariaDBMemcachedCDC
	case "elasticsearch":
		return ReplicationPluginMariaDBElasticsearchCDC
	case "kafka":
		return ReplicationPluginMariaDBKafkaCDC
	case "rabbitmq":
		return ReplicationPluginMariaDBRabbitMQCDC
	case "clickhouse":
		return ReplicationPluginMariaDBClickHouseCDC
	case "s3files", "parquet":
		return ReplicationPluginMariaDBS3FilesCDC
	}
	return cluster.indexEngineApplyProvider(ReplicationPluginMariaDBMariaDBCDC, engine)
}

// indexEngineApplyProvider is the plugin whose manifest declares it applies engine for dest
// (ApplyProvider): an installed one first, else one repman knows by name (the DuckDB plugin, so a
// DuckDB index is routed to it, and refused with its reason, when it is not delivered); "" none.
// The candidates: the plugins repman knows, then every plugin manifest in the plugin directories,
// sorted.
func (cluster *Cluster) indexEngineApplyProvider(dest, engine string) string {
	if engine == "" || engine == "innodb" {
		return ""
	}
	fallback := ""
	for _, name := range cluster.replPluginCandidates() {
		if !cluster.cdcManifestOf(name).ApplyProvider.Provides(dest, engine) {
			continue
		}
		if cluster != nil {
			if _, err := cluster.replPluginBinary(name); err == nil {
				return name
			}
		}
		if fallback == "" {
			fallback = name
		}
	}
	return fallback
}

// replPluginCandidates are the names of the CDC plugins repman knows, then of every plugin whose
// manifest (<binary>.manifest.json) is in the plugin directories, canonical and each once.
func (cluster *Cluster) replPluginCandidates() []string {
	var out []string
	seen := map[string]bool{}
	add := func(n string) {
		if n = CanonicalReplicationPluginName(n); n != "" && !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	for _, d := range cdcPlugins {
		add(d.name)
	}
	if cluster == nil || cluster.Conf == nil {
		return out
	}
	var found []string
	for _, dir := range cluster.replPluginDirs() {
		files, _ := filepath.Glob(filepath.Join(dir, "*.manifest.json"))
		for _, f := range files {
			// the replication plugins' binaries only (repl-*, replplugin-*): not the log, archive or
			// snapshot plugins sharing the directory
			if n := strings.TrimSuffix(filepath.Base(f), ".manifest.json"); strings.HasPrefix(n, "repl-") || strings.HasPrefix(n, wire.BinaryPrefix) {
				found = append(found, n)
			}
		}
	}
	sort.Strings(found)
	for _, n := range found {
		add(n)
	}
	return out
}

// analyticIndexPath is the TOML of index name on this child: index-<name>.toml, its own process.
func (cluster *Cluster) analyticIndexPath(name string) string {
	return filepath.Join(cluster.replPluginDir(), replPluginIndexDestPrefix+name+".toml")
}

// analyticPluginPaths are the child's own plugin TOML and every index destination's there is.
func (cluster *Cluster) analyticPluginPaths() []string {
	paths := []string{cluster.analyticPluginPath()}
	extra, _ := filepath.Glob(filepath.Join(cluster.replPluginDir(), replPluginIndexDestPrefix+"*.toml"))
	sort.Strings(extra)
	return append(paths, extra...)
}

// replPluginIndexes are the cluster's indexes of the child's own destination as its plugin TOML
// holds them; an init from a backup reads the latest split dump of parent (the cluster the feed
// reads).
func (cluster *Cluster) replPluginIndexes(parent string) []wire.Index {
	return cluster.replPluginIndexesOf(parent, CanonicalReplicationPluginName(cluster.Conf.ReplicationPluginDestination))
}

// replPluginIndexOf is index e as its plugin reads it.
func (cluster *Cluster) replPluginIndexOf(parent string, e config.ReplicationPluginIndex) wire.Index {
	idx := wire.Index{Name: e.Name, SQL: e.SQL, Schema: e.SlaveSchema, Table: e.SlaveTable, MaxKeysPerBatch: e.MaxKeysPerBatch,
		Mode: e.Mode, Tables: e.Tables, Init: e.Init, RangeStep: e.RangeStep, PartitionColumn: e.PartitionColumn,
		PartitionPeriod: e.PartitionPeriod, PartitionsAhead: e.PartitionsAhead, PartitionPurgeAfterDays: e.PartitionPurgeAfterDays, TargetEngine: e.TargetEngine, ShadowReloadEngine: e.ShadowReloadEngine, SortKey: e.SortKey, Generation: e.Generation, DocID: e.DocID}
	if strings.EqualFold(e.Init, wire.InitBackup) {
		idx.BackupDir = cluster.replPluginBackupDir(parent)
	}
	if e.Slice > 0 {
		// a slice of a table several indexes fill: its own table <t>_s<slice>, its rows carrying
		// cdc_source; every engine, version and switch of it is a single-stream index's on that
		// table, the shared front <t> made by replication-manager (syncSharedFronts)
		idx.Table = e.SliceTable()
		idx.SharedTable, idx.Slice = e.SlaveTable, e.Slice
		if q, err := config.SliceQuery(e.SQL, e.Slice); err == nil {
			idx.SQL = q
		}
	}
	return idx
}

// replPluginIndexesOf are the indexes that go through destination dest.
func (cluster *Cluster) replPluginIndexesOf(parent, dest string) []wire.Index {
	var out []wire.Index
	for _, e := range cluster.Conf.ReplicationPluginIndexList() {
		if cluster.analyticIndexDest(e) != dest {
			continue
		}
		out = append(out, cluster.replPluginIndexOf(parent, e))
	}
	return out
}

// replPluginBackupDir is the folder of the parent's logical backup a child is seeded from
// (ParentLogicalBackup), when it is a split dump; "" otherwise (the plugin then refuses the init
// with its reason).
func (cluster *Cluster) replPluginBackupDir(parent string) string {
	p, err := cluster.GetClusterFromName(parent)
	if err != nil || p == nil {
		return ""
	}
	dir, _, err := p.ParentLogicalBackup()
	if err != nil {
		return ""
	}
	if ok, err := splitdump.Detect(dir); err == nil && ok {
		// a clear split dump left from before backup-encryption never shadows a newer encrypted one
		st, serr := os.Stat(dir)
		if serr != nil {
			return dir
		}
		if _, newer := newerEncryptedArtifact(dir, st.ModTime()); !newer {
			return dir
		}
	}
	// an encrypted split dump (backup-encryption: splitdump.tar.enc) is decrypted for the inits,
	// through the path a reseed opens it (resolveRestoreArtifactPath), into an owner-only folder
	// of this child named by the backup's time: a newer backup gets a folder of its own, so an init
	// reading the previous copy keeps it until cleanReplPluginInitCopies removes it
	enc := dir + ".tar.enc"
	encInfo, err := os.Stat(enc)
	if err != nil {
		return ""
	}
	cluster.replPluginInitCopyMu.Lock()
	defer cluster.replPluginInitCopyMu.Unlock()
	dst := cluster.replPluginInitCopyDir(parent, encInfo.ModTime())
	if ok, err := splitdump.Detect(dst); err == nil && ok {
		// the copy serves one more init: its age starts again (cleanReplPluginInitCopies)
		now := time.Now()
		if err := os.Chtimes(dst, now, now); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Index init copy %s: its time not reset: %s", dst, err)
		}
		return dst
	}
	tmp, cleanup, err := p.resolveRestoreArtifactPath(enc)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "The encrypted split dump of %s cannot be opened for the index init: %s", parent, err)
		return ""
	}
	defer cleanup()
	if err := os.MkdirAll(filepath.Dir(dst), 0700); err != nil {
		return ""
	}
	os.RemoveAll(dst)
	if err := os.Rename(tmp, dst); err != nil {
		// the backup folder on another filesystem than the working directory: copied beside dst,
		// then renamed, so a copy cut by a stop is never taken for a whole dump
		part := dst + ".copying"
		os.RemoveAll(part)
		cerr := misc.CopyDir(tmp, part)
		if cerr == nil {
			os.Chmod(part, 0700)
			cerr = os.Rename(part, dst)
		}
		if cerr != nil {
			os.RemoveAll(part)
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "The encrypted split dump of %s not kept for the index init: %s", parent, cerr)
			return ""
		}
	}
	if ok, err := splitdump.Detect(dst); err != nil || !ok {
		return ""
	}
	return dst
}

// replPluginInitCopyDir is where the encrypted split dump of parent taken at backupTime is
// decrypted for this child's index inits.
func (cluster *Cluster) replPluginInitCopyDir(parent string, backupTime time.Time) string {
	return filepath.Join(cluster.replPluginInitCopiesDir(), fmt.Sprintf("%s-splitdump.%d", parent, backupTime.UnixNano()))
}

func (cluster *Cluster) replPluginInitCopiesDir() string {
	return filepath.Join(cluster.Conf.WorkingDir, cluster.Name, "replplugin-init")
}

// Decrypted split dumps of the index inits: a copy younger than replPluginInitCopyMinAge is never
// removed (an index just put may not be in the status yet); one older than replPluginInitCopyMaxAge
// always is, whatever the indexes say (a plaintext copy of the data is never kept unbounded).
const (
	replPluginInitCopyMinAge = 10 * time.Minute
	replPluginInitCopyMaxAge = 24 * time.Hour
)

// cleanReplPluginInitCopies removes the decrypted split dumps once no index initialised from a
// backup is still to fill (every such index applying or failing), and any copy past
// replPluginInitCopyMaxAge; a copy younger than replPluginInitCopyMinAge stays.
func (cluster *Cluster) cleanReplPluginInitCopies() {
	dir := cluster.replPluginInitCopiesDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	pending := false
	for _, st := range cluster.ReplicationPluginIndexStatus() {
		if strings.EqualFold(st.ReplicationPluginIndex.Init, wire.InitBackup) && st.State != "applying" && st.State != "failing" {
			pending = true
			break
		}
	}
	// under the copy lock, so a copy being made or served is never removed in between; TryLock:
	// a decrypt in progress never holds the monitor tick, the next minute retries
	if !cluster.replPluginInitCopyMu.TryLock() {
		return
	}
	defer cluster.replPluginInitCopyMu.Unlock()
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			continue
		}
		age := time.Since(info.ModTime())
		if age < replPluginInitCopyMinAge || (pending && age < replPluginInitCopyMaxAge) {
			continue
		}
		os.RemoveAll(filepath.Join(dir, e.Name()))
	}
}

// applyReplPluginSettings sets on cfg every field of a replication plugin's TOML that follows a
// replication-plugin-* setting (or the instance's bind address and sender ports): one place, so
// the child's main TOML, each index's TOML and the S3 feed's are rendered from the configuration
// in force. Before, an index TOML was a copy of the main TOML with a hand-picked list of settings
// re-applied: a field missing from that list kept the main TOML's value, or its absence when the
// main TOML was older than the field (max_pending_mb, the writer memory, columnstore_versions on
// 08/12: a ColumnStore index reloaded in place, its live table emptied). The per-index values
// (merge interval, part size) are set after it by their caller. TestReplPluginSettingsAllRendered
// fails when a wire.Config field is neither rendered here nor declared not to be a setting.
func (cluster *Cluster) applyReplPluginSettings(cfg *wire.Config) {
	c := cluster.Conf
	cfg.BatchTimeoutMs = cluster.replPluginCheckpointMs()
	cfg.MaxPendingMB = c.ReplicationPluginMaxPendingMBOf()
	cfg.InitWriterMemoryMB = c.ReplicationPluginInitWriterMemoryMBOf()
	cfg.RocksdbCommitRows = c.ReplicationPluginRocksdbCommitRows
	cfg.MergeIntervalMs = c.ReplicationPluginMergeInterval * 1000
	cfg.MergeIntervalMaxMs = c.ReplicationPluginMergeIntervalMax * 1000
	cfg.Threads = c.ReplicationPluginThreads
	cfg.ThreadsMax = c.ReplicationPluginThreadsMax
	cfg.RebuildThreads = c.ReplicationPluginRebuildThreads
	cfg.DDLTimeoutMs = c.ReplicationPluginDdlTimeout * 1000
	cfg.SwitchTimeoutMs = c.ReplicationPluginSwitchTimeout * 1000
	cfg.PackThreads = c.ReplicationPluginPackThreads
	cfg.RestoreBatchMB = c.ReplicationPluginRestoreBatchMB()
	cfg.SpoolMaxMB = c.ReplicationPluginSpoolMaxMB()
	cfg.SortKeyMemoryMB = c.ReplicationPluginSortKeyMemoryMB
	cfg.NoShadow = !c.ReplicationPluginReloadShadow
	cfg.NoPkOrder = !c.ReplicationPluginLoadPkOrder
	cfg.NoLanes = !c.ReplicationPluginInitLanes
	cfg.PkRebuild = c.ReplicationPluginLoadPkRebuild
	cfg.NoPkOnly = !c.ReplicationPluginIndexPkOnly
	cfg.ColumnstoreVersions = c.ReplicationPluginColumnstoreVersions
	cfg.ColumnstoreCpimport = c.ReplicationPluginColumnstoreCpimport
	cfg.CpimportBind = c.BindAddr
	cfg.CpimportPorts = c.SchedulerSenderPorts
	cfg.S3Compression = c.ReplicationPluginS3Compression
	cfg.ManticoreSingleTable = !c.ReplicationPluginManticorePerPartition
	cfg.ManticoreRTMemLimitMB = c.ReplicationPluginManticoreRtMemLimit
}

// writeReplPluginIndexes gives each index of the analytic child a process of its own (decided
// 01/12, CDC_CORE.md "One process per index"): index-<name>.toml, made from the child's own TOML
// (the same source, target and settings), with that index only, its own binlog reader (server id),
// its own position (cdc_position keyed by the TOML's name), its own State and init (started with a
// done restore: it inits by SELECT on a consistent snapshot) and its own merge interval (the
// index's merge-interval, else the child's replication-plugin-merge-interval). A slow, stalled or
// failed index delays no other. The child's own TOML keeps the tables of its rules (table mode),
// none in index mode: then it runs nothing. A TOML no index wants any more is disabled, its
// position kept. The supervisor (re)starts each one.
func (cluster *Cluster) writeReplPluginIndexes() error {
	if !cluster.HasAnalyticChild() {
		return nil
	}
	mainPath := cluster.analyticPluginPath()
	var base wire.Config
	if _, err := toml.DecodeFile(mainPath, &base); err != nil {
		return nil // no plugin yet: the seed writes it
	}
	// the main TOML follows the settings in force too (written again only when it changed)
	read := base
	cluster.applyReplPluginSettings(&base)
	main := base
	if base.Indexes != nil || (len(base.Rules) == 0 && base.Enabled) {
		// index mode: the main TOML carries no index, and runs only for its table rules
		main.Indexes = nil
		main.Enabled = len(base.Rules) > 0
	}
	if !reflect.DeepEqual(read, main) {
		if err := writeReplPluginConfig(mainPath, main); err != nil {
			return err
		}
	}
	want := map[string]bool{}
	for _, e := range cluster.Conf.ReplicationPluginIndexList() {
		dest := cluster.analyticIndexDest(e)
		path := cluster.analyticIndexPath(e.Name)
		want[path] = true
		cfg := base
		cfg.Plugin, cfg.Destination = dest, dest
		cfg.ServerID = columnstorePluginServerID(cluster.Name + "/" + replPluginIndexDestPrefix + e.Name)
		cfg.Rules, cfg.StartGTID, cfg.SourceChannel = nil, "", ""
		cfg.Indexes = []wire.Index{cluster.replPluginIndexOf(base.SourceCluster, e)}
		// every setting from the configuration in force (applyReplPluginSettings), then the index's own
		cluster.applyReplPluginSettings(&cfg)
		cfg.MergeIntervalMs = cluster.indexMergeInterval(e) * 1000
		cfg.MergeIntervalMaxMs = cluster.indexMergeIntervalMax(e) * 1000
		cfg.RestoreBatchMB = indexPartMB(e, cfg.RestoreBatchMB)
		cfg.Enabled = true
		// a link stopped on purpose (its row's stop action: enabled = false, its index kept) stays
		// stopped when the indexes are written again (another index added, a restart): T27, a
		// rewrite re-enabled a stopped DuckDB index whose apply crashed its server (dm-dwh 03/12)
		var old wire.Config
		_, oldErr := toml.DecodeFile(path, &old)
		if oldErr == nil && !old.Enabled && len(old.Indexes) > 0 {
			cfg.Enabled = false
		}
		// the source an index reads is the one followReplPluginSource keeps (the source cluster's
		// master after a switchover or a failover); the child's own TOML, off in index mode, is
		// never followed and still names the master of the seed. Taken from it, every index TOML
		// went back to the old master at the next index put, and every index plugin restarted
		// twice (back to the old master, then followed again)
		if oldErr == nil && old.SourceCluster == cfg.SourceCluster && old.Source.Host != "" {
			cfg.Source.Host, cfg.Source.Port = old.Source.Host, old.Source.Port
		}
		// the CDC core's settings, the same for every destination (the plugin checks them against
		// its line of the capability table, wire.DestinationFormats)
		cfg.TargetFormat, cfg.TargetPayload = e.TargetFormat, e.TargetPayload
		cfg.TargetName, cfg.TargetSchemaRegistry, cfg.TargetRoutingKey = e.TargetName, e.TargetSchemaRegistry, e.TargetRoutingKey
		if f, _ := wire.ResolveTargetFormat(wire.DestinationKindSQL, e.TargetFormat); wire.DestinationKindOf(e.TargetEngine) == wire.DestinationKindSQL &&
			(f != wire.TargetFormatColumns || strings.EqualFold(e.TargetPayload, wire.TargetPayloadEvent)) {
			// the key-value shape or the changelog: applied at once, no staging
			cfg.MergeIntervalMs, cfg.MergeIntervalMaxMs = 0, 0
		}
		cfg.StateTarget = nil
		if kind := wire.DestinationKindOf(e.TargetEngine); e.TargetApp != "" && (kind == wire.DestinationKindKafka || kind == wire.DestinationKindRabbitMQ) {
			// a stream into an app keeps the CDC's own state of the index (its mirror, reverse keys,
			// outbox) in the child's database: the target of the child's own feed
			st := base.Target
			cfg.StateTarget = &st
		}
		if e.TargetApp != "" {
			// written into an app (Manticore, Valkey, Memcached, Elasticsearch, Kafka, ClickHouse): its endpoint, no InnoDB staging
			// there (no merge); several apps (a cluster of memcache): the first is the target,
			// all of them the members the keys are spread over
			var members []wire.Endpoint
			missing := ""
			memMB, diskMB := 0, 0
			cfg.TargetTags = nil
			for _, name := range config.IndexTargetApps(e.TargetApp) {
				app := cluster.indexTargetApp(name)
				if app == nil {
					missing = name
					break
				}
				members = append(members, app.cdcEndpoint(e.TargetEngine))
				if cfg.TargetTags == nil {
					// the target type's tags (CONFIGURATOR_TYPES.md section 5): the destination's DDL
					// tags, applied to a new version, a change marking the index reload required
					if t := app.ConfiguratorType(); t != "" {
						cfg.TargetTags = append([]string{}, cluster.Configurator.Tags(t)...)
						sort.Strings(cfg.TargetTags)
					}
				}
				if memMB == 0 {
					if mb, err := config.ParseUnitMeasurementToInt("M,bytes", cluster.GetAppMemory(app.AppConfig), false); err == nil {
						memMB = int(mb)
					}
				}
				if diskMB == 0 {
					// the app's disk: the destination checks the room for a version against it
					diskMB = appDiskGB(cluster.GetAppDisk(app.AppConfig)) * 1024
				}
			}
			cfg.TargetMemoryMB, cfg.TargetDiskMB = memMB, diskMB
			if missing != "" || len(members) == 0 {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Index %s: its target app %s is not an app of %s, not written", e.Name, missing, cluster.Name)
				continue
			}
			cfg.Target = members[0]
			cfg.TargetMembers = nil
			if len(members) > 1 {
				cfg.TargetMembers = members
			}
			cfg.TargetTTL, cfg.TargetHash, cfg.TargetVnodes = e.TargetTTL, e.TargetHash, e.TargetVnodes
			cfg.MergeIntervalMs, cfg.MergeIntervalMaxMs = 0, 0
		}
		if sp := wire.StatePath(path); !fileExists(sp) {
			if err := os.MkdirAll(filepath.Dir(sp), 0755); err != nil {
				return err
			}
			if err := wire.WriteState(sp, wire.State{RestoreDone: true}); err != nil {
				return err
			}
		}
		if err := writeReplPluginConfig(path, cfg); err != nil {
			return err
		}
	}
	// an index TOML no index names: switched off (its process stops); one already off is what a
	// removal of an older release left (its files kept): purged. A removal purges its own
	// (DeleteReplicationPluginIndex); an enabled one is never purged here, whatever the reason the
	// index is not listed
	for _, path := range cluster.analyticPluginPaths()[1:] {
		if want[path] {
			continue
		}
		var old wire.Config
		if _, err := toml.DecodeFile(path, &old); err == nil && !old.Enabled && len(old.Indexes) == 0 {
			name := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(path), replPluginIndexDestPrefix), ".toml")
			if err := cluster.purgeReplPluginIndex(path, name, "", ""); err != nil {
				return err
			}
			continue
		}
		if err := rewriteReplPluginConfigs([]string{path}, func(cfg *wire.Config) { cfg.Indexes, cfg.Enabled = nil, false }); err != nil {
			return err
		}
	}
	return nil
}

// indexTargetApp is the app an index's target-app names: by its name (memcache1, as the user
// knows it) or its id (ap<n>); nil when the cluster has none.
func (cluster *Cluster) indexTargetApp(name string) *App {
	if a := cluster.GetAppFromName(name); a != nil {
		return a
	}
	for _, a := range cluster.GetAppsCopy() {
		if a != nil && strings.EqualFold(a.Name, name) {
			return a
		}
	}
	return nil
}

// indexMergeInterval is the merge interval of index e, in seconds: its own (merge-interval), else
// the child's (replication-plugin-merge-interval), capped at 86400.
func (cluster *Cluster) indexMergeInterval(e config.ReplicationPluginIndex) int {
	v := cluster.Conf.ReplicationPluginMergeInterval
	if e.MergeInterval != nil {
		v = *e.MergeInterval
	}
	if v < 0 {
		v = 0
	}
	// a column store never applies each checkpoint: it accumulates in the staging and merges
	// every ConsolidatedMergeIntervalDefault seconds at least (the child's 0, live, is a row
	// engine's default)
	if v == 0 && IsConsolidatedIndexEngine(e.TargetEngine) {
		return ConsolidatedMergeIntervalDefault
	}
	if v > 86400 {
		return 86400
	}
	return v
}

// indexMergeIntervalMax is the maximum merge period of index e, in seconds, the self-tuning's bound
// (wire.MergePeriodMs): its own (merge-interval-max), else the child's
// (replication-plugin-merge-interval-max); 0 gives wire.MergeIntervalMaxDefault, at most 86400,
// never below the index's merge interval (equal to it: the self-tuning off).
func (cluster *Cluster) indexMergeIntervalMax(e config.ReplicationPluginIndex) int {
	v := cluster.Conf.ReplicationPluginMergeIntervalMax
	if e.MergeIntervalMax != nil {
		v = *e.MergeIntervalMax
	}
	return int(wire.MergeIntervalMaxMs(cluster.indexMergeInterval(e)*1000, v*1000) / 1000)
}

// ConsolidatedMergeIntervalDefault: the merge interval, in seconds, of an index on a column store
// (ColumnStore, DuckDB, S3) when none is set: its checkpoints accumulate in the staging, where the
// changes of one key collapse into its last row, and merge once a minute. Applied each checkpoint,
// a TPC-C payment rewrote a customer's ~300 order lines on the column store each time: the apply
// fell behind the source (a test child, 2026-12-02).
const ConsolidatedMergeIntervalDefault = 60

// IsConsolidatedIndexEngine: an index engine that takes its changes in bulk only (ColumnStore,
// DuckDB, S3): it merges from the staging on an interval, never per checkpoint. Row engines
// (InnoDB, Aria, RocksDB, TidesDB) apply directly unless an interval is set.
func IsConsolidatedIndexEngine(engine string) bool {
	switch strings.ToLower(strings.TrimSpace(engine)) {
	case "columnstore", "duckdb", "s3", wire.EngineAriaPacked:
		return true
	}
	return false
}

// rewriteReplPluginConfigs applies change to each plugin TOML of paths that exists and writes it
// back: the supervisor restarts the plugin with it.
func rewriteReplPluginConfigs(paths []string, change func(*wire.Config)) error {
	for _, path := range paths {
		var cfg wire.Config
		if _, err := toml.DecodeFile(path, &cfg); err != nil {
			continue // no such plugin
		}
		change(&cfg)
		if err := writeReplPluginConfig(path, cfg); err != nil {
			return err
		}
	}
	return nil
}

// AnalyticTargetTags are the DDL tags an analytic index gives its target app's type by default
// (CONFIGURATOR_TYPES.md step 4): Manticore columnar, attributes only, no fast-fetch copy, lz4hc
// docstore; Elasticsearch keyword-only strings, numerics not indexed (the
// filtered columns excepted), best compression. Set at the put of the first index into an app of
// the type, as the user's tags (unclaimed): the user may drop any of them, the indexes built after
// take it at their next version.
var AnalyticTargetTags = map[string][]string{
	configurator.TypeManticore:     {"columnar", "notextsearch", "nofastfetch", "compression"},
	configurator.TypeElasticsearch: {"keywordonly", "noindexnumerics", "bestcompression"},
}

// indexTargetDefaultTags gives the target app's type of idx its analytic tags when no index of the
// cluster writes into an app of that type yet (the first one sets the type's defaults; a later put
// never sets back a tag the user dropped). A default excluding a tag in force is skipped.
func (cluster *Cluster) indexTargetDefaultTags(idx config.ReplicationPluginIndex) {
	t := cluster.indexTargetType(idx)
	defaults := AnalyticTargetTags[t]
	if len(defaults) == 0 {
		return
	}
	for _, e := range cluster.Conf.ReplicationPluginIndexList() {
		if e.Name != idx.Name && cluster.indexTargetType(e) == t {
			return // the type has its tags already, the user's choice since
		}
	}
	for _, tag := range defaults {
		if cluster.Configurator.HaveTag(t, tag) {
			continue
		}
		skip := false
		for _, other := range configurator.ExclusiveGroup(t, tag) {
			if other != tag && cluster.Configurator.HaveTag(t, other) {
				skip = true
			}
		}
		if skip {
			continue
		}
		if err := cluster.AddTypeTag(t, tag, configurator.ClaimUser); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Index %s: %s tag %s not set: %s", idx.Name, t, tag, err)
		}
	}
}

// indexTargetType is the configurator type of the first target app of idx, "" without one.
func (cluster *Cluster) indexTargetType(idx config.ReplicationPluginIndex) string {
	for _, name := range config.IndexTargetApps(idx.TargetApp) {
		if app := cluster.indexTargetApp(name); app != nil {
			return app.ConfiguratorType()
		}
	}
	return ""
}

// rocksdbPartMB: the most a MyRocks index's init part holds, in MB (about 1M rows of the sales
// index): a version part into MyRocks is one transaction, one row lock a row, and its write batch
// held until the commit; under rocksdb_max_row_locks' 1M default it needs no server setting, and its
// memory stays small (16 writers of 1 GB parts killed a 16 GB server, 08/12)
const rocksdbPartMB = 100

// indexPartMB is the init part size of index e's plugin: replication-plugin-restore-batch-gb (mb, 0
// the plugin's 1 GB), at most rocksdbPartMB for a MyRocks index. The other engines keep the setting.
func indexPartMB(e config.ReplicationPluginIndex, mb int) int {
	if !strings.EqualFold(strings.TrimSpace(e.TargetEngine), "rocksdb") {
		return mb
	}
	if mb <= 0 || mb > rocksdbPartMB {
		return rocksdbPartMB
	}
	return mb
}
