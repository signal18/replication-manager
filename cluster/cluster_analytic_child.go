// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"github.com/signal18/replication-manager/cluster/configurator"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/signal18/replication-manager/cluster/replplugin/wire"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/state"
)

// The analytic child (CDC_CORE.md): a child cluster whose chosen tables
// (replication-plugin-tables) are copies of the parent's made and fed by a destination plugin
// (replication-plugin-destination, the binary replplugin-<name>, built on the CDC core), for
// an engine native replication cannot feed. At the seed, once the parent's backup is restored
// and before the child's channel from the parent starts, the plugin is run with -create: it
// makes each chosen table its destination's on the child (never on the parent: F1), or leaves
// it InnoDB, replicated natively, with the reason (WARN0340, a schema state per table). The
// channel ignores the tables made; the plugin then streams the parent's binlog from the GTID
// the channel resumes from. A plugin missing, or of a tier the seat's plan does not grant,
// is refused with ERR00132 and the seed stops with the channel stopped.

// analyticSkippedFile: the tables the seed left as they were, with their reason, raised every tick
const analyticSkippedFile = "analytic.skipped.json"

// replCDCTables is the wild ignore rule of the CDC's own tables (wire.CDCSchema, wire.CDCTablePrefix:
// the positions and the intermediate tables of each index), _ escaped: a child's channel never
// replicates its parent's (CDC_CORE.md)
const replCDCTables = wire.CDCSchema + `.cdc\_%`

// analyticCreateTimeout: how long the plugin's -create may take (a conversion copies its table)
const analyticCreateTimeout = 24 * time.Hour

// HasAnalyticChild reports whether the cluster is an analytic child: a destination plugin set.
func (cluster *Cluster) HasAnalyticChild() bool {
	return strings.TrimSpace(cluster.Conf.ReplicationPluginDestination) != ""
}

// analyticPluginPath is the TOML of the analytic child's feed, <destination>.toml. A child
// seeded under another name of its plugin (duckdb.toml, then replication-plugin-destination set
// to repl-mariadb-duckdb-cdc) keeps its TOML: the first that exists among the plugin's names.
func (cluster *Cluster) analyticPluginPath() string {
	dest := strings.TrimSpace(cluster.Conf.ReplicationPluginDestination)
	for _, n := range replPluginNames(dest) {
		if p := filepath.Join(cluster.replPluginDir(), n+".toml"); fileExists(p) {
			return p
		}
	}
	return filepath.Join(cluster.replPluginDir(), dest+".toml")
}

func (cluster *Cluster) analyticSkippedPath() string {
	return filepath.Join(cluster.replPluginDir(), analyticSkippedFile)
}

// analyticRules turns replication-plugin-tables (schema.table or schema.*, comma separated)
// into the plugin's rules.
func analyticRules(patterns string) []wire.Rule {
	var tables []string
	for _, p := range strings.Split(patterns, ",") {
		if s, t, ok := strings.Cut(strings.TrimSpace(p), "."); ok && s != "" && t != "" {
			tables = append(tables, s+"."+t)
		}
	}
	return wire.RulesOf(tables)
}

// AnalyticDBTag is the configurator tag of an analytic server: an analytic child, a CDC index
// destination (PostgreSQL's parallel query settings, MariaDB's rocksdb_max_row_locks at its
// maximum so a version load stays one transaction). Only those clusters carry it, never a
// client's own servers.
const AnalyticDBTag = "analytic"

// addAnalyticTags: an analytic child's servers carry the analytic tag and the tags its plugin's
// manifest names (its engine, localinfile for LOAD DATA LOCAL).
func (cluster *Cluster) addAnalyticTags() {
	if !cluster.HasAnalyticChild() {
		return
	}
	m, err := cluster.replPluginManifest(strings.TrimSpace(cluster.Conf.ReplicationPluginDestination))
	if err != nil {
		return // the plugin is missing: ERR00132 at the seed
	}
	for _, tag := range append([]string{AnalyticDBTag}, m.Tags...) {
		if !cluster.Configurator.HaveTag(configurator.TypeDB, tag) {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Adding database tag %s for the destination %s", tag, m.Name)
			cluster.AddDBTagConfig(tag)
		}
	}
}

// SetReplicationPluginDestination sets the analytic child's destination plugin ("" none) and
// adds the tags of its manifest; the tables are made at the next seed from the parent.
func (cluster *Cluster) SetReplicationPluginDestination(name string) error {
	name = strings.TrimSpace(name)
	if strings.ContainsAny(name, `/\. `) {
		return fmt.Errorf("invalid destination plugin name %q", name)
	}
	cluster.Conf.ReplicationPluginDestination = name
	cluster.addAnalyticTags()
	return nil
}

// analyticIndexMode: an analytic child of index mode, its data the named indexes only (no table
// named in replication-plugin-tables).
func (cluster *Cluster) analyticIndexMode() bool {
	return cluster.HasAnalyticChild() && len(analyticRules(cluster.Conf.ReplicationPluginTables)) == 0 && len(cluster.Conf.ReplicationPluginIndexList()) > 0
}

// seedAnalyticIndexChild seeds an analytic child of index mode: its data is its indexes only,
// each filled by its own init (a SELECT on a consistent snapshot of the parent) then the
// binlog. Nothing of the parent's backup is restored and no channel from the parent is set:
// the indexes are the child's whole data. A link the child already has is left as it is (T27).
func (cluster *Cluster) seedAnalyticIndexChild(parent *Cluster, target *ServerMonitor) error {
	if !target.IsMaster() {
		return fmt.Errorf("%s is not the master of %s", target.URL, cluster.Name)
	}
	return cluster.prepareAnalyticChild(parent, target, "")
}

// prepareAnalyticChild runs on the child master after the parent's backup is restored, its
// channel from the parent still stopped.
func (cluster *Cluster) prepareAnalyticChild(parent *Cluster, target *ServerMonitor, channel string) error {
	plugin := strings.TrimSpace(cluster.Conf.ReplicationPluginDestination)
	if err := cluster.replPluginAllowed(plugin); err != nil {
		cluster.SetState("ERR00132", state.State{ErrType: config.LvlErr, ErrDesc: fmt.Sprintf(clusterError["ERR00132"], plugin, cluster.Name, err), ErrFrom: "REPL"})
		return err
	}
	path := cluster.analyticPluginPath()
	// a fresh seed: the plugin of an older one stopped (its TOML removed, the reconcile stops
	// it), its position, checkpoints and staging dropped
	os.Remove(path)
	cluster.CheckReplicationPlugins()
	for _, p := range []string{wire.StatePath(path), wire.AppliedPath(path), wire.MergedPath(path), cluster.analyticSkippedPath()} {
		os.Remove(p)
	}
	os.RemoveAll(wire.CheckpointDir(path))
	qs, err := dbhelper.DropTablesWithPrefix(context.Background(), target.Conn, target.DBVersion, wire.CDCSchema, wire.CDCTablePrefix)
	if err != nil {
		cluster.LogSQL(strings.Join(qs, "; "), err, target.URL, "AnalyticChild", config.LvlErr, "Analytic child %s: the CDC tables not dropped on %s: %s", cluster.Name, target.URL, err)
		return err
	}
	source := cluster.resolveReplPluginSource(wire.Config{Plugin: plugin, SourceCluster: parent.Name})
	if source == nil {
		return fmt.Errorf("no source for the replication plugin on %s (replication-plugin-source %q): see its state", parent.Name, cluster.Conf.ReplicationPluginSource)
	}
	rules := analyticRules(cluster.Conf.ReplicationPluginTables)
	indexMode := cluster.analyticIndexMode()
	if len(rules) == 0 && !indexMode {
		return fmt.Errorf("replication-plugin-tables %q names no table, and no index is named", cluster.Conf.ReplicationPluginTables)
	}
	// index mode without a channel (seedAnalyticIndexChild): nothing restored, no position to
	// start from, each index's init takes its own snapshot
	var gtid, q string
	if !indexMode || channel != "" {
		gtid, q, err = dbhelper.GetVariableByName(target.Conn, "GTID_SLAVE_POS", target.DBVersion)
		if err != nil || gtid == "" {
			cluster.LogSQL(q, err, target.URL, "AnalyticChild", config.LvlErr, "Analytic child %s: gtid_slave_pos of %s: %v", cluster.Name, target.URL, err)
			return fmt.Errorf("the position of %s after the restore is unknown (%v): the plugin cannot know where to start", target.URL, err)
		}
	}
	cfg := wire.Config{
		Plugin:   plugin,
		Enabled:  false, // not started before its tables are made
		Mode:     "csv",
		ServerID: columnstorePluginServerID(cluster.Name + "/" + plugin),
		// the source's user is the parent's, like its password (replPluginSourcePass): a
		// PostgreSQL child's own user is PostgreSQL's (its engine app's generated credential)
		Source:              wire.Endpoint{Host: source.Host, Port: atoiPort(source.Port), User: parent.GetDbUser()},
		Target:              cluster.replPluginTargetEndpoint(target),
		Rules:               rules,
		BatchTimeoutMs:      cluster.replPluginCheckpointMs(),
		StartGTID:           gtid,
		MaxPendingMB:        cluster.Conf.ReplicationPluginMaxPendingMBOf(),
		InitWriterMemoryMB:  cluster.Conf.ReplicationPluginInitWriterMemoryMBOf(),
		RocksdbCommitRows:   cluster.Conf.ReplicationPluginRocksdbCommitRows,
		BatchMB:             64,
		SourceChannel:       channel,
		Destination:         plugin,
		SourceCluster:       parent.Name,
		MergeIntervalMs:     cluster.Conf.ReplicationPluginMergeInterval * 1000,
		MergeIntervalMaxMs:  cluster.Conf.ReplicationPluginMergeIntervalMax * 1000,
		Indexes:             nil, // each index its own process (writeReplPluginIndexes)
		Threads:             cluster.Conf.ReplicationPluginThreads,
		ThreadsMax:          cluster.Conf.ReplicationPluginThreadsMax,
		RebuildThreads:      cluster.Conf.ReplicationPluginRebuildThreads,
		DDLTimeoutMs:        cluster.Conf.ReplicationPluginDdlTimeout * 1000,
		SwitchTimeoutMs:     cluster.Conf.ReplicationPluginSwitchTimeout * 1000,
		PackThreads:         cluster.Conf.ReplicationPluginPackThreads,
		RestoreBatchMB:      cluster.Conf.ReplicationPluginRestoreBatchMB(),
		SpoolMaxMB:          cluster.Conf.ReplicationPluginSpoolMaxMB(),
		NoShadow:            !cluster.Conf.ReplicationPluginReloadShadow,
		NoPkOrder:           !cluster.Conf.ReplicationPluginLoadPkOrder,
		NoLanes:             !cluster.Conf.ReplicationPluginInitLanes,
		PkRebuild:           cluster.Conf.ReplicationPluginLoadPkRebuild,
		NoPkOnly:            !cluster.Conf.ReplicationPluginIndexPkOnly,
		ColumnstoreVersions: cluster.Conf.ReplicationPluginColumnstoreVersions,
		ColumnstoreCpimport: cluster.Conf.ReplicationPluginColumnstoreCpimport,
		CpimportBind:        cluster.Conf.BindAddr,
		CpimportPorts:       cluster.Conf.SchedulerSenderPorts,
		S3Compression:       cluster.Conf.ReplicationPluginS3Compression,
	}
	// a Manticore index's tables and their RAM chunk (its indexes' TOMLs are copies of this one)
	cfg.ManticoreSingleTable = !cluster.Conf.ReplicationPluginManticorePerPartition
	cfg.ManticoreRTMemLimitMB = cluster.Conf.ReplicationPluginManticoreRtMemLimit
	if err := writeReplPluginConfig(path, cfg); err != nil {
		return err
	}
	// the indexes of another destination: their own TOMLs beside this one
	if err := cluster.writeReplPluginIndexes(); err != nil {
		return err
	}
	if indexMode {
		return cluster.startAnalyticIndexMode(path, cfg, target, channel, gtid)
	}
	results, err := cluster.runReplPluginCreate(plugin, path, cfg)
	if err != nil {
		os.Remove(path)
		// the tables made before the failure are the destination's: the channel ignores them
		// too (it stays stopped with the reseed's failure, WARN0252, until a new seed)
		var made []string
		for _, r := range results {
			if r.Created {
				made = append(made, r.Table)
			}
		}
		if len(made) > 0 {
			q, ierr := dbhelper.SetChannelReplicateIgnoreTable(context.Background(), target.Conn, target.DBVersion, channel, made)
			cluster.LogSQL(q, ierr, target.URL, "AnalyticChild", config.LvlErr, "Ignore list of channel %s on %s after a failed -create: %s", channel, target.URL, ierr)
		}
		return err
	}
	var carried []string
	var skipped []wire.CreateResult
	for _, r := range results {
		if r.Created {
			carried = append(carried, r.Table)
			continue
		}
		skipped = append(skipped, r)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Analytic child %s: %s stays %s, not made a %s table: %s", cluster.Name, r.Table, r.Engine, plugin, r.Reason)
	}
	sort.Strings(carried)
	if err := writeAnalyticSkipped(cluster.analyticSkippedPath(), skipped); err != nil {
		return err
	}
	if len(carried) == 0 {
		os.Remove(path)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Analytic child %s: no table made by %s (replication-plugin-tables %q): nothing for the plugin to carry", cluster.Name, plugin, cluster.Conf.ReplicationPluginTables)
		return nil
	}
	q, err = dbhelper.SetChannelReplicateIgnoreTable(context.Background(), target.Conn, target.DBVersion, channel, carried)
	cluster.LogSQL(q, err, target.URL, "AnalyticChild", config.LvlErr, "Ignore list of channel %s on %s: %s", channel, target.URL, err)
	if err != nil {
		return err
	}
	// the parent's own CDC tables (its positions and intermediate tables, when the parent is itself a
	// CDC destination) mean nothing on the child, whose plugin keeps its own there: the channel
	// ignores them, its own rules kept (CHILD_CLUSTERS.md)
	wild, q, err := dbhelper.AddChannelReplicateWildIgnoreTable(context.Background(), target.Conn, target.DBVersion, channel, replCDCTables)
	cluster.LogSQL(q, err, target.URL, "AnalyticChild", config.LvlErr, "Wild ignore list of channel %s on %s: %s", channel, target.URL, err)
	if err != nil {
		return err
	}
	// no restore to feed: the backup is restored, the plugin streams from the channel's GTID,
	// the tables it made only
	if err := wire.WriteState(wire.StatePath(path), wire.State{GTID: gtid, RestoreDone: true, Tables: carried, SourceWildIgnore: wild}); err != nil {
		return err
	}
	cfg.Enabled, cfg.Rules = true, wire.RulesOf(carried)
	if err := writeReplPluginConfig(path, cfg); err != nil {
		return err
	}
	cluster.CheckReplicationPlugins()
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Analytic child %s: %d tables made by %s, carried from %s at GTID %s, ignored by channel %s; %d left as they were", cluster.Name, len(carried), plugin, source.URL, gtid, channel, len(skipped))
	return nil
}

// startAnalyticIndexMode starts an analytic child of index mode (named indexes, no table copied at
// the seed): the channel keeps replicating every table natively, the plugin fills each index's
// destination table from its own init (a SELECT on a consistent snapshot of the parent) then the
// binlog; the channel ignores the parent's CDC tables, as in table mode.
func (cluster *Cluster) startAnalyticIndexMode(path string, cfg wire.Config, target *ServerMonitor, channel, gtid string) error {
	var wild string
	if channel != "" {
		var q string
		var err error
		wild, q, err = dbhelper.AddChannelReplicateWildIgnoreTable(context.Background(), target.Conn, target.DBVersion, channel, replCDCTables)
		cluster.LogSQL(q, err, target.URL, "AnalyticChild", config.LvlErr, "Wild ignore list of channel %s on %s: %s", channel, target.URL, err)
		if err != nil {
			return err
		}
	}
	if err := wire.WriteState(wire.StatePath(path), wire.State{GTID: gtid, RestoreDone: true, SourceWildIgnore: wild}); err != nil {
		return err
	}
	// the child's own TOML copies no table in index mode: it runs nothing, each index runs in its
	// own process (index-<name>.toml, writeReplPluginIndexes)
	cfg.Enabled, cfg.Rules, cfg.Indexes = false, nil, nil
	if err := writeReplPluginConfig(path, cfg); err != nil {
		return err
	}
	if err := cluster.writeReplPluginIndexes(); err != nil {
		return err
	}
	cluster.CheckReplicationPlugins()
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Analytic child %s: index mode, %d indexes, each filled by its own process from its own snapshot (the channel from GTID %s)", cluster.Name, len(cluster.Conf.ReplicationPluginIndexList()), gtid)
	return nil
}

// runReplPluginCreate runs the plugin with -create on its TOML at path and reads its results,
// line by line as they come (one per table, never all of its output in memory). It runs in
// the seed's goroutine, never on the monitor tick; CINF0031 says so while it runs. On a
// failure the results read so far are returned with the error: the tables made before it
// are made.
func (cluster *Cluster) runReplPluginCreate(plugin, path string, cfg wire.Config) ([]wire.CreateResult, error) {
	if err := cluster.replPluginRunsHere(); err != nil {
		return nil, err
	}
	bin, err := cluster.verifiedReplPlugin(plugin)
	if err != nil {
		return nil, err
	}
	start := time.Now()
	cluster.analyticCreating.Store(&start)
	defer cluster.analyticCreating.Store(nil)
	ctx, cancel := context.WithTimeout(context.Background(), analyticCreateTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "-config", path, "-create")
	cmd.Env = cluster.replPluginEnv(cfg)
	var stderr capBuffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	var out []wire.CreateResult
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		var r wire.CreateResult
		if json.Unmarshal(sc.Bytes(), &r) == nil && r.Table != "" {
			out = append(out, r)
		}
	}
	if runErr := cmd.Wait(); runErr != nil {
		return out, fmt.Errorf("%s -create: %v: %s", filepath.Base(bin), runErr, lastLine(strings.TrimSpace(stderr.String())))
	}
	return out, nil
}

func writeAnalyticSkipped(path string, skipped []wire.CreateResult) error {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	b, err := json.Marshal(skipped)
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0640)
}

func readAnalyticSkipped(path string) ([]wire.CreateResult, error) {
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var s []wire.CreateResult
	return s, json.Unmarshal(b, &s)
}

// checkAnalyticChildStates raises, every tick, a schema-domain WARN0340 per table the seed left
// as it was: the operator asked for its copy and it has none.
func (cluster *Cluster) checkAnalyticChildStates() {
	if !cluster.HasAnalyticChild() || cluster.SchemaStateMachine == nil {
		return
	}
	plugin := strings.TrimSpace(cluster.Conf.ReplicationPluginDestination)
	if t := cluster.analyticCreating.Load(); t != nil {
		cluster.SetState("CINF0031", state.State{ErrType: config.LvlInfo, ErrDesc: fmt.Sprintf(clusterError["CINF0031"], cluster.Name, plugin, time.Since(*t).Round(time.Second)), ErrFrom: "REPL"})
	}
	skipped, err := readAnalyticSkipped(cluster.analyticSkippedPath())
	if err != nil {
		// the tables left as they were cannot be told: said, not hidden
		cluster.SchemaStateMachine.AddState("WARN0340@"+analyticSkippedFile, state.State{ErrType: "WARNING", ErrKey: "WARN0340", ErrDesc: fmt.Sprintf(clusterError["WARN0340"], cluster.Name, "(unknown)", "?", plugin, analyticSkippedFile+" unreadable: "+err.Error()), ErrFrom: "SCHEMA"})
	}
	for _, s := range skipped {
		cluster.SchemaStateMachine.AddState("WARN0340@"+s.Table, state.State{ErrType: "WARNING", ErrKey: "WARN0340", ErrDesc: fmt.Sprintf(clusterError["WARN0340"], cluster.Name, s.Table, s.Engine, plugin, s.Reason), ErrFrom: "SCHEMA"})
	}
}

// replPluginReplicateIgnore is "<channel>.replicate_ignore_table=<tables>" for the server's
// configuration bundle, from the plugin TOML of a ColumnStore or analytic child, so the
// channel keeps ignoring the carried tables after a restart; "" when there is none.
func (server *ServerMonitor) replPluginReplicateIgnore() string {
	cl := server.ClusterGroup
	if cl == nil {
		return ""
	}
	switch {
	case cl.HasConfigTopoColumnstore():
		return replPluginReplicateIgnoreLine(cl.columnstorePluginPath())
	case cl.HasAnalyticChild():
		return replPluginReplicateIgnoreLine(cl.analyticPluginPath())
	}
	return ""
}

// SetReplicationPluginThreads sets replication-plugin-threads and writes it into the analytic
// child's plugin TOML: the plugin restarts with it.
func (cluster *Cluster) SetReplicationPluginThreads(n int) error {
	cluster.Conf.ReplicationPluginThreads = n
	if !cluster.HasAnalyticChild() {
		return nil
	}
	mb := cluster.Conf.ReplicationPluginMaxPendingMBOf() // its default follows the threads
	wm := cluster.Conf.ReplicationPluginInitWriterMemoryMBOf()
	return rewriteReplPluginConfigs(cluster.analyticPluginPaths(), func(cfg *wire.Config) { cfg.Threads, cfg.MaxPendingMB, cfg.InitWriterMemoryMB = n, mb, wm })
}

// SetReplicationPluginInitWriterMemoryMB sets replication-plugin-init-writer-memory-mb (0: an eighth
// of prov-db-memory) and writes it into the plugin TOMLs of the child (init_writer_memory_mb): each
// plugin restarts with it.
func (cluster *Cluster) SetReplicationPluginInitWriterMemoryMB(mb int) error {
	cluster.Conf.ReplicationPluginInitWriterMemoryMB = mb
	if !cluster.HasAnalyticChild() {
		return nil
	}
	v := cluster.Conf.ReplicationPluginInitWriterMemoryMBOf()
	return rewriteReplPluginConfigs(cluster.analyticPluginPaths(), func(cfg *wire.Config) { cfg.InitWriterMemoryMB = v })
}

// SetReplicationPluginRocksdbCommitRows sets replication-plugin-rocksdb-commit-rows (0: one
// transaction per part) and writes it into the plugin TOMLs of the child (rocksdb_commit_rows): each
// plugin restarts with it.
func (cluster *Cluster) SetReplicationPluginRocksdbCommitRows(rows int) error {
	cluster.Conf.ReplicationPluginRocksdbCommitRows = rows
	if !cluster.HasAnalyticChild() {
		return nil
	}
	return rewriteReplPluginConfigs(cluster.analyticPluginPaths(), func(cfg *wire.Config) { cfg.RocksdbCommitRows = rows })
}

// SetReplicationPluginMaxPendingMB sets replication-plugin-max-pending-mb (0: max(1024, threads x
// 512)) and writes it into the plugin TOMLs of the child (max_pending_mb): each plugin restarts with it.
func (cluster *Cluster) SetReplicationPluginMaxPendingMB(mb int) error {
	cluster.Conf.ReplicationPluginMaxPendingMB = mb
	if !cluster.HasAnalyticChild() {
		return nil
	}
	v := cluster.Conf.ReplicationPluginMaxPendingMBOf()
	return rewriteReplPluginConfigs(cluster.analyticPluginPaths(), func(cfg *wire.Config) { cfg.MaxPendingMB = v })
}

// SwitchReplicationPluginLoadPkOrder switches replication-plugin-load-pk-order (one writer at a
// time per load table of a version) and writes it into the plugin TOMLs of the child
// (no_pk_order): each plugin restarts with it.
func (cluster *Cluster) SwitchReplicationPluginLoadPkOrder() error {
	cluster.Conf.ReplicationPluginLoadPkOrder = !cluster.Conf.ReplicationPluginLoadPkOrder
	if !cluster.HasAnalyticChild() {
		return nil
	}
	off := !cluster.Conf.ReplicationPluginLoadPkOrder
	return rewriteReplPluginConfigs(cluster.analyticPluginPaths(), func(cfg *wire.Config) { cfg.NoPkOrder = off })
}

// SwitchReplicationPluginColumnstoreCpimport switches replication-plugin-columnstore-cpimport (a
// ColumnStore index's versions loaded by cpimport on the database node) and writes it into the
// plugin TOMLs of the child (columnstore_cpimport, with the receivers' address and ports): each
// plugin restarts with it.
func (cluster *Cluster) SwitchReplicationPluginColumnstoreCpimport() error {
	cluster.Conf.ReplicationPluginColumnstoreCpimport = !cluster.Conf.ReplicationPluginColumnstoreCpimport
	if !cluster.HasAnalyticChild() {
		return nil
	}
	on, bind, ports := cluster.Conf.ReplicationPluginColumnstoreCpimport, cluster.Conf.BindAddr, cluster.Conf.SchedulerSenderPorts
	return rewriteReplPluginConfigs(cluster.analyticPluginPaths(), func(cfg *wire.Config) {
		cfg.ColumnstoreCpimport, cfg.CpimportBind, cfg.CpimportPorts = on, bind, ports
	})
}

// SwitchReplicationPluginInitLanes switches replication-plugin-init-lanes (an init's source read in
// lanes of its driving key at once) and writes it into the plugin TOMLs of the child (no_lanes):
// each plugin restarts with it.
func (cluster *Cluster) SwitchReplicationPluginInitLanes() error {
	cluster.Conf.ReplicationPluginInitLanes = !cluster.Conf.ReplicationPluginInitLanes
	if !cluster.HasAnalyticChild() {
		return nil
	}
	off := !cluster.Conf.ReplicationPluginInitLanes
	return rewriteReplPluginConfigs(cluster.analyticPluginPaths(), func(cfg *wire.Config) { cfg.NoLanes = off })
}

// SwitchReplicationPluginLoadPkRebuild switches replication-plugin-load-pk-rebuild (a version's
// InnoDB load tables rebuilt in primary-key order before their exchange) and writes it into the
// plugin TOMLs of the child (pk_rebuild): each plugin restarts with it.
func (cluster *Cluster) SwitchReplicationPluginLoadPkRebuild() error {
	cluster.Conf.ReplicationPluginLoadPkRebuild = !cluster.Conf.ReplicationPluginLoadPkRebuild
	if !cluster.HasAnalyticChild() {
		return nil
	}
	on := cluster.Conf.ReplicationPluginLoadPkRebuild
	return rewriteReplPluginConfigs(cluster.analyticPluginPaths(), func(cfg *wire.Config) { cfg.PkRebuild = on })
}

// SwitchReplicationPluginIndexPkOnly switches replication-plugin-index-pk-only (a denormalized
// index's target with its primary key only, the rows a joined table's change reaches resolved on
// the source) and writes it into the plugin TOMLs of the child (no_pk_only): each plugin restarts
// with it. A table already made keeps its keys until its next reload (never altered live).
func (cluster *Cluster) SwitchReplicationPluginIndexPkOnly() error {
	cluster.Conf.ReplicationPluginIndexPkOnly = !cluster.Conf.ReplicationPluginIndexPkOnly
	if !cluster.HasAnalyticChild() {
		return nil
	}
	off := !cluster.Conf.ReplicationPluginIndexPkOnly
	return rewriteReplPluginConfigs(cluster.analyticPluginPaths(), func(cfg *wire.Config) { cfg.NoPkOnly = off })
}

// SetReplicationPluginRestoreBatchGB sets replication-plugin-restore-batch-gb (the size of one part
// of an init, GB, and of a seed's restore checkpoint up to 256 MB) and writes it into the plugin
// TOMLs of the child (restore_batch_mb, in MB): each plugin restarts with it.
func (cluster *Cluster) SetReplicationPluginRestoreBatchGB(gb float64) error {
	cluster.Conf.ReplicationPluginRestoreBatchGB = gb
	if !cluster.HasAnalyticChild() {
		return nil
	}
	mb := cluster.Conf.ReplicationPluginRestoreBatchMB()
	return rewriteReplPluginConfigs(cluster.analyticPluginPaths(), func(cfg *wire.Config) { cfg.RestoreBatchMB = mb })
}

// SetReplicationPluginSpoolMaxGB sets replication-plugin-spool-max-gb (the most a build's spool may
// hold on disk while an init read by one source session waits for its uploads; 0 reads by ranges)
// and writes it into the plugin TOMLs of the child (spool_max_mb, in MB): each plugin restarts with it.
func (cluster *Cluster) SetReplicationPluginSpoolMaxGB(gb float64) error {
	cluster.Conf.ReplicationPluginSpoolMaxGB = gb
	if !cluster.HasAnalyticChild() {
		return nil
	}
	mb := cluster.Conf.ReplicationPluginSpoolMaxMB()
	return rewriteReplPluginConfigs(cluster.analyticPluginPaths(), func(cfg *wire.Config) { cfg.SpoolMaxMB = mb })
}

// SetReplicationPluginStatementTimeouts sets one of the CDC plugin settings written into the
// child's plugin TOMLs (its own and its indexes'): replication-plugin-ddl-timeout and
// replication-plugin-switch-timeout (seconds, 0 the defaults: the deadlines of a long statement on
// the target and of a version's switch), replication-plugin-manticore-rt-mem-limit (a Manticore
// index's RAM chunks, at its next init or reload).
func (cluster *Cluster) SetReplicationPluginStatementTimeouts(name string, v int) error {
	var set func(cfg *wire.Config)
	switch name {
	case "replication-plugin-switch-timeout":
		cluster.Conf.ReplicationPluginSwitchTimeout = v
		set = func(cfg *wire.Config) { cfg.SwitchTimeoutMs = v * 1000 }
	case "replication-plugin-manticore-rt-mem-limit":
		cluster.Conf.ReplicationPluginManticoreRtMemLimit = v
		set = func(cfg *wire.Config) { cfg.ManticoreRTMemLimitMB = v }
	default:
		cluster.Conf.ReplicationPluginDdlTimeout = v
		set = func(cfg *wire.Config) { cfg.DDLTimeoutMs = v * 1000 }
	}
	if !cluster.HasAnalyticChild() {
		return nil
	}
	return rewriteReplPluginConfigs(cluster.analyticPluginPaths(), set)
}

// SetReplicationPluginManticorePerPartition switches replication-plugin-manticore-table-per-
// partition (a partitioned Manticore index written into one real-time table per partition under a
// distributed table) and writes it into the child's plugin TOMLs: applied at the index's next init
// or reload.
func (cluster *Cluster) SetReplicationPluginManticorePerPartition(on bool) error {
	cluster.Conf.ReplicationPluginManticorePerPartition = on
	if !cluster.HasAnalyticChild() {
		return nil
	}
	return rewriteReplPluginConfigs(cluster.analyticPluginPaths(), func(cfg *wire.Config) { cfg.ManticoreSingleTable = !on })
}

// SetReplicationPluginRebuildThreads sets replication-plugin-rebuild-threads (the partitions a
// destination rebuilds at once: the S3 archive) and writes it into the child's plugin TOMLs.
func (cluster *Cluster) SetReplicationPluginRebuildThreads(n int) error {
	cluster.Conf.ReplicationPluginRebuildThreads = n
	if !cluster.HasAnalyticChild() {
		return nil
	}
	return rewriteReplPluginConfigs(cluster.analyticPluginPaths(), func(cfg *wire.Config) { cfg.RebuildThreads = n })
}

// SetReplicationPluginPackThreads sets replication-plugin-pack-threads (the partitions of a version
// packed or published at once, 0: replication-plugin-threads) and writes it into the child's plugin
// TOMLs.
func (cluster *Cluster) SetReplicationPluginPackThreads(n int) error {
	cluster.Conf.ReplicationPluginPackThreads = n
	if !cluster.HasAnalyticChild() {
		return nil
	}
	return rewriteReplPluginConfigs(cluster.analyticPluginPaths(), func(cfg *wire.Config) { cfg.PackThreads = n })
}

// replPluginMergeIntervalMax: a merge interval of one day at most (the staging grows on the
// child's disk until its merge, F3)
const replPluginMergeIntervalMax = 86400

// SetReplicationPluginIntervals sets replication-plugin-checkpoint-interval,
// replication-plugin-merge-interval and replication-plugin-merge-interval-max (seconds, negative
// refused, a day at most) and writes them into the plugin TOMLs of the child: each plugin restarts
// with them. A merge interval set back to 0 merges what the staging holds first (the CDC core).
// The index TOMLs are written again from the indexes (writeReplPluginIndexes): an index keeps its
// own merge-interval and merge-interval-max, and a column store its 60 s when the child's is 0.
func (cluster *Cluster) SetReplicationPluginIntervals(checkpoint, merge, mergeMax int) error {
	if checkpoint < 0 || merge < 0 || mergeMax < 0 {
		return fmt.Errorf("an interval is a number of seconds, 0 or more")
	}
	if merge > replPluginMergeIntervalMax || mergeMax > replPluginMergeIntervalMax {
		return fmt.Errorf("a merge interval of %d s at most: the staging grows on the child's disk until its merge", replPluginMergeIntervalMax)
	}
	cluster.Conf.ReplicationPluginCheckpointInterval, cluster.Conf.ReplicationPluginMergeInterval, cluster.Conf.ReplicationPluginMergeIntervalMax = checkpoint, merge, mergeMax
	paths := []string{cluster.columnstorePluginPath()}
	if cluster.HasAnalyticChild() {
		paths = append(paths, cluster.analyticPluginPath())
	}
	if err := rewriteReplPluginConfigs(paths, func(cfg *wire.Config) {
		cfg.BatchTimeoutMs = cluster.replPluginCheckpointMs()
		cfg.MergeIntervalMs = merge * 1000
		cfg.MergeIntervalMaxMs = mergeMax * 1000
	}); err != nil {
		return err
	}
	return cluster.writeReplPluginIndexes()
}

// replPluginTargetEndpoint is the endpoint of a CDC destination server of this cluster: its
// address and the cluster's database user; a PostgreSQL server (host:port/database) with its
// kind and database, so the plugin opens it with the PostgreSQL driver
// (repl-mariadb-postgresql-cdc).
func (cluster *Cluster) replPluginTargetEndpoint(target *ServerMonitor) wire.Endpoint {
	e := wire.Endpoint{Host: target.Host, Port: atoiPort(target.Port), User: cluster.GetDbUser()}
	if target.IsPostgreSQLHost() {
		e.Kind, e.Database = wire.EndpointKindPostgreSQL, target.PostgressDB
	}
	return e
}
