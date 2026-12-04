// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/signal18/replication-manager/cluster/replplugin/wire"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/dbhelper"
)

// The packs of packed Aria (CDC_S3_STREAM.md, "Packed Aria, per partition"): the destination records
// a request per table to pack in replication_manager_schema.cdc_pack_requests on the child's master;
// replication-manager, seeing one pending, dispatches the database jobs task ariapack there (the
// dbjobs script packs every pending table next to the datadir and records each request's end).
// Checked at most every packDispatchEvery, on a goroutine of its own (the tick never waits).

// ariaPackCookie: the wait cookie of the ariapack task (API jobs mode)
const ariaPackCookie = "cookie_waitariapack"

// packDispatchEvery: how often the pending pack requests are looked for
const packDispatchEvery = 10 * time.Second

// dispatchAriaPacks dispatches the ariapack task on the child's master when a pack request waits
// and the cluster has a packed Aria index.
func (cluster *Cluster) dispatchAriaPacks() {
	if time.Since(cluster.ariaPackAt) < packDispatchEvery || !cluster.hasAriaPackedIndex() {
		return
	}
	cluster.ariaPackAt = time.Now()
	m := cluster.GetMaster()
	if m == nil || m.Conn == nil || m.IsDown() || m.IsPostgreSQLHost() || !cluster.ariaPackRunning.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer cluster.ariaPackRunning.Store(false)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		n, q, err := dbhelper.CountPendingPackRequests(ctx, m.Conn, wire.CDCSchema)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Packed Aria of %s: the pending pack requests not read on %s: %s (%s)", cluster.Name, m.URL, err, q)
			return
		}
		if n == 0 {
			return
		}
		if _, err := m.JobInsertTask(string(config.ConstTaskAriaPack), "0", cluster.Conf.MonitorAddress); err != nil {
			if !strings.Contains(err.Error(), "already in progress") {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Packed Aria of %s: the ariapack task not dispatched on %s: %s", cluster.Name, m.URL, err)
			}
			return
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Packed Aria of %s: %d tables to pack, the database jobs task ariapack dispatched on %s", cluster.Name, n, m.URL)
	}()
}

// hasAriaPackedIndex: an index of the cluster is packed Aria.
func (cluster *Cluster) hasAriaPackedIndex() bool {
	for _, e := range cluster.Conf.ReplicationPluginIndexList() {
		if strings.EqualFold(strings.TrimSpace(e.TargetEngine), wire.EngineAriaPacked) {
			return true
		}
	}
	return false
}

// targetSpaceEvery: how often the free space of the child's datadir is written for its plugins
const targetSpaceEvery = time.Minute

// writeTargetSpace writes, at most every targetSpaceEvery, the free space of the master's datadir
// as replication-manager knows it (the database jobs' report, else DISKS) beside the plugins'
// TOMLs (wire.TargetSpaceFile): the plugins check the room for a version with it when their
// target's SQL does not tell. Nothing when it is unknown (the plugins then do not build blind).
func (cluster *Cluster) writeTargetSpace() {
	if time.Since(cluster.targetSpaceAt) < targetSpaceEvery {
		return
	}
	cluster.targetSpaceAt = time.Now()
	m := cluster.GetMaster()
	if m == nil || len(cluster.analyticPluginPaths()) == 0 {
		return
	}
	free, from := m.dataDiskFree()
	if free < 0 {
		return
	}
	b, err := json.Marshal(wire.TargetSpace{FreeBytes: free, From: from, At: time.Now().Unix()})
	if err != nil {
		return
	}
	path := filepath.Join(cluster.replPluginDir(), wire.TargetSpaceFile)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0640); err == nil {
		os.Rename(tmp, path)
	}
}

// spiderGlobalsEvery: how often the child's master is checked for the Spider fronts' globals
const spiderGlobalsEvery = time.Minute

// keepSpiderFrontGlobals compares the child's master's Spider globals with SpiderFrontGlobals' (a
// read, at most every spiderGlobalsEvery, only when an index of the cluster reads through Spider
// fronts and Spider is loaded) and sets them only when they differ (a restart took the
// configuration's values back: a full read of a front then spooled to tmpdir again), each SET
// logged with the server and the values (F11). Once the spider tag's configuration carries them,
// nothing differs and nothing is set.
func (cluster *Cluster) keepSpiderFrontGlobals() {
	if time.Since(cluster.spiderGlobalsAt) < spiderGlobalsEvery || !cluster.hasSpiderFronts() {
		return
	}
	cluster.spiderGlobalsAt = time.Now()
	m := cluster.GetMaster()
	if m == nil || m.Conn == nil || m.IsDown() || m.IsPostgreSQLHost() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := m.Conn.Connx(ctx)
	if err != nil {
		return
	}
	defer conn.Close()
	if ok, _, err := dbhelper.SpiderFrontGlobalsSet(ctx, conn); err != nil || ok {
		return // set, or no Spider engine loaded (its variables unknown)
	}
	q, err := dbhelper.SpiderFrontGlobals(ctx, conn)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Spider fronts of %s: their globals not set on %s: %s (%s)", cluster.Name, m.URL, err, q)
		return
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Spider fronts of %s: spider_quick_mode = 1 and spider_direct_aggregate off set on %s, which ran other values (a restart; the configuration sets them once the spider tag carries them): %s", cluster.Name, m.URL, q)
}

// hasSpiderFronts: an index of the cluster is read through Spider fronts (S3, packed Aria, a
// slice, parallel views).
func (cluster *Cluster) hasSpiderFronts() bool {
	for _, e := range cluster.Conf.ReplicationPluginIndexList() {
		eng := strings.ToLower(strings.TrimSpace(e.TargetEngine))
		if e.Slice > 0 || len(e.Views) > 0 || eng == "s3" || eng == wire.EngineAriaPacked {
			return true
		}
	}
	return false
}
