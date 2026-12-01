// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/signal18/replication-manager/cluster/replplugin/wire"
	"github.com/signal18/replication-manager/config"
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
	if err := cluster.indexEngineTag(idx); err != nil {
		return err
	}
	cluster.indexPluginTags(idx)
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
	m, err := cluster.replPluginManifest(cluster.analyticIndexDest(idx))
	if err != nil {
		return // the plugin is missing: its own state says so
	}
	for _, tag := range m.Tags {
		if !cluster.Configurator.HaveDBTag(tag) {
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
	if cluster.Configurator.HaveDBTag(tag) {
		return nil // asked already: WARN0369 says it is not loaded yet
	}
	if !ok {
		return fmt.Errorf("index %s: the engine %s is not loaded on %s and cannot be: the engines bundle (prov-db-docker-engines-bundle) is off or the image %s is not an official MariaDB one", idx.Name, idx.TargetEngine, cluster.Name, cluster.Conf.ProvDbImg)
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Index %s: the engine %s is not loaded on %s, db tag %s added: a rolling restart of the database loads it", idx.Name, idx.TargetEngine, cluster.Name, tag)
	cluster.AddDBTag(tag, false)
	return nil
}

// DeleteReplicationPluginIndex removes an index; its denormalized table stays on the child (F1).
func (cluster *Cluster) DeleteReplicationPluginIndex(name string) error {
	if cluster.ReplicationPluginIndexesPinned() {
		return ErrReplPluginIndexesPinned
	}
	if !cluster.Conf.DeleteReplicationPluginIndex(name) {
		return fmt.Errorf("no index %s", name)
	}
	cluster.Save()
	return cluster.writeReplPluginIndexes()
}

// replPluginIndexDestPrefix names the TOML of an index destination other than the child's own:
// index-<plugin>.toml in the plugin directory, a process, a binlog reader and a position of its
// own (the position is keyed by the TOML's name), beside the child's own plugin.
const replPluginIndexDestPrefix = "index-"

// analyticIndexDest is the destination plugin of index e: its own (canonical name), or the
// child's (replication-plugin-destination) when it names none or the same one.
func (cluster *Cluster) analyticIndexDest(e config.ReplicationPluginIndex) string {
	main := CanonicalReplicationPluginName(cluster.Conf.ReplicationPluginDestination)
	if d := CanonicalReplicationPluginName(e.Destination); d != "" {
		return d
	}
	// S3 and DuckDB are engines of the MariaDB destination for the user; the plugins that write
	// them are the enterprise ones, so such an index goes there behind the scenes (no plugin name to
	// pick)
	if IndexEngineDestination(e.TargetEngine) != "" && main == ReplicationPluginMariaDBMariaDBCDC {
		return IndexEngineDestination(e.TargetEngine)
	}
	return main
}

// IndexEngineDestination is the plugin that writes an engine of the MariaDB destination when it is
// not the MariaDB destination itself: S3 (rebuilt by partition) and DuckDB, each in its enterprise
// plugin; "" for every other engine (InnoDB, Aria, TidesDB: the MariaDB destination).
func IndexEngineDestination(engine string) string {
	switch strings.ToLower(strings.TrimSpace(engine)) {
	case "s3":
		return ReplicationPluginMariaDBS3CDC
	case "duckdb":
		return ReplicationPluginMariaDBDuckDBCDC
	}
	return ""
}

// analyticIndexPath is the TOML of destination dest on this child: the child's own plugin's, or
// index-<dest>.toml.
func (cluster *Cluster) analyticIndexPath(dest string) string {
	if dest == CanonicalReplicationPluginName(cluster.Conf.ReplicationPluginDestination) {
		return cluster.analyticPluginPath()
	}
	return filepath.Join(cluster.replPluginDir(), replPluginIndexDestPrefix+dest+".toml")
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

// replPluginIndexesOf are the indexes that go through destination dest.
func (cluster *Cluster) replPluginIndexesOf(parent, dest string) []wire.Index {
	var out []wire.Index
	for _, e := range cluster.Conf.ReplicationPluginIndexList() {
		if cluster.analyticIndexDest(e) != dest {
			continue
		}
		idx := wire.Index{Name: e.Name, SQL: e.SQL, Schema: e.SlaveSchema, Table: e.SlaveTable, MaxKeysPerBatch: e.MaxKeysPerBatch,
			Mode: e.Mode, Tables: e.Tables, Init: e.Init, RangeStep: e.RangeStep, PartitionColumn: e.PartitionColumn,
			PartitionPeriod: e.PartitionPeriod, PartitionsAhead: e.PartitionsAhead, PartitionPurgeAfterDays: e.PartitionPurgeAfterDays, TargetEngine: e.TargetEngine, Generation: e.Generation}
		if strings.EqualFold(e.Init, wire.InitBackup) {
			idx.BackupDir = cluster.replPluginBackupDir(parent)
		}
		out = append(out, idx)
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
	if ok, err := splitdump.Detect(dir); err != nil || !ok {
		return ""
	}
	return dir
}

// writeReplPluginIndexes writes the indexes into the analytic child's plugin TOMLs, when the
// child has its own (made at its seed): the child's own destination's indexes into its TOML;
// those of another destination into index-<plugin>.toml, made from the child's own (the same
// source, target and settings, no seed tables) and started with a done restore (its indexes init
// by SELECT on a consistent snapshot, as an S3 stream's); an index destination left without an
// index is disabled, its position kept. The supervisor (re)starts each one.
func (cluster *Cluster) writeReplPluginIndexes() error {
	if !cluster.HasAnalyticChild() {
		return nil
	}
	mainPath := cluster.analyticPluginPath()
	var base wire.Config
	if _, err := toml.DecodeFile(mainPath, &base); err != nil {
		return nil // no plugin yet: the seed writes it with its indexes
	}
	main := CanonicalReplicationPluginName(cluster.Conf.ReplicationPluginDestination)
	base.Indexes = cluster.replPluginIndexesOf(base.SourceCluster, main)
	if err := writeReplPluginConfig(mainPath, base); err != nil {
		return err
	}
	want := map[string]bool{}
	for _, e := range cluster.Conf.ReplicationPluginIndexList() {
		dest := cluster.analyticIndexDest(e)
		path := cluster.analyticIndexPath(dest)
		if path == mainPath || want[path] {
			continue
		}
		want[path] = true
		cfg := base
		cfg.Plugin, cfg.Destination = dest, dest
		cfg.ServerID = columnstorePluginServerID(cluster.Name + "/" + replPluginIndexDestPrefix + dest)
		cfg.Rules, cfg.StartGTID, cfg.SourceChannel = nil, "", ""
		cfg.Indexes = cluster.replPluginIndexesOf(base.SourceCluster, dest)
		cfg.Enabled = true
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
	for _, path := range cluster.analyticPluginPaths()[1:] {
		if want[path] {
			continue
		}
		if err := rewriteReplPluginConfigs([]string{path}, func(cfg *wire.Config) { cfg.Indexes, cfg.Enabled = nil, false }); err != nil {
			return err
		}
	}
	return nil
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
