// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"fmt"
	"net"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
)

// The source of the CDC core (CDC_CORE.md), replication-plugin-source of the child:
//   - master (the default): the binlog of the source cluster's current master. After a
//     failover or a switchover the plugin's TOML is rewritten to the new master, and the
//     plugin restarts from its State GTID there (the GTIDs of a MariaDB cluster are the same
//     on every server of its replication);
//   - host:port, a dedicated replica of the source cluster: its binlog. When it is lost the
//     plugin is paused with a state (ERR00131), never moved to another server: the operator
//     points the setting elsewhere.
// Before the plugin runs, the source is checked every tick, and refused with a state
// (ERR00130) when its binlog cannot carry a full copy: log_bin OFF, binlog_format not ROW,
// binlog_row_image not FULL, log_slave_updates OFF on a replica, no GTID. Nothing is changed
// on the source (F1). A refusal stops a running plugin only once it has held for
// failover-falsepositive-ping-counter monitoring ticks (replSourceRefusalConfirmed): one bad
// read never stops it (a false log_bin OFF stopped the indexes of an analytic child several
// times a night, 11/12).

const replPluginSourceMaster = "master"

// replSourceRefusal says why server cannot be a CDC source, "" when it can. Only a value the
// server reported refuses it: a variable absent from its last read is unknown, not OFF (a read
// that failed, or a variables map seen while it was being refilled, said log_bin OFF on a source
// whose binary log was on).
func replSourceRefusal(server *ServerMonitor, replica bool) string {
	var why []string
	if v, ok := server.Variables.CheckAndGet("LOG_BIN"); ok && v != "ON" {
		why = append(why, "log_bin is "+v)
	}
	if v, ok := server.Variables.CheckAndGet("BINLOG_FORMAT"); ok && v != "ROW" {
		why = append(why, "binlog_format is "+v+", not ROW")
	}
	if img := server.Variables.Get("BINLOG_ROW_IMAGE"); img != "" && !strings.EqualFold(img, "FULL") {
		why = append(why, "binlog_row_image is "+img+", not FULL (a copy needs every column)")
	}
	if v, ok := server.Variables.CheckAndGet("LOG_SLAVE_UPDATES"); replica && ok && v != "ON" {
		why = append(why, "log_slave_updates is "+v+" on this replica")
	}
	if !server.HasGTIDReplication() {
		why = append(why, "GTID is not in use")
	}
	return strings.Join(why, ", ")
}

// replSourceLost: the source server is gone for the plugin (none, failed, or refusing its
// credentials). A suspect one is not: the failure detection still counts its retries (one DNS
// lookup that timed out made the master of a test cluster suspect for 2 s, 08/12), and pausing the
// plugin then stopped every index of the child and dropped the versions they were building, 15
// minutes of load each, built again from scratch; the plugin's binlog reader rides out a short
// loss of its source by itself.
func replSourceLost(srv *ServerMonitor) bool {
	return srv == nil || srv.IsFailed()
}

// resolveReplPluginSource is the server the plugin of cfg must read now, from its source
// cluster and replication-plugin-source; nil with the state raised when there is none. A one-shot
// start (a seed, a feed's rejoin) refuses a source at once; the supervisor of the running plugins
// goes through resolveReplPluginSourceHeld with hold, so one bad read never stops them.
func (cluster *Cluster) resolveReplPluginSource(cfg wire.Config) *ServerMonitor {
	return cluster.resolveReplPluginSourceHeld(cfg, false)
}

// resolveReplPluginSourceHeld is resolveReplPluginSource; with hold, a source whose settings refuse
// it is still returned until that refusal is confirmed (replSourceRefusalConfirmed).
func (cluster *Cluster) resolveReplPluginSourceHeld(cfg wire.Config, hold bool) *ServerMonitor {
	if cfg.SourceCluster == "" {
		return nil
	}
	name := cfg.Plugin
	parent, err := cluster.GetClusterFromName(cfg.SourceCluster)
	if err != nil || parent == nil {
		cluster.SetState("ERR00131", state.State{ErrType: config.LvlErr, ErrDesc: fmt.Sprintf(clusterError["ERR00131"], name, cluster.Name, cfg.SourceCluster, "is not a cluster of this replication-manager", cfg.SourceCluster), ErrFrom: "REPL"})
		return nil
	}
	want := strings.TrimSpace(cluster.Conf.ReplicationPluginSource)
	var srv *ServerMonitor
	replica := false
	if want == "" || strings.EqualFold(want, replPluginSourceMaster) {
		if srv = parent.GetMaster(); replSourceLost(srv) {
			cluster.SetState("ERR00131", state.State{ErrType: config.LvlErr, ErrDesc: fmt.Sprintf(clusterError["ERR00131"], name, cluster.Name, "the master of "+parent.Name, "is down or unknown", parent.Name), ErrFrom: "REPL"})
			return nil
		}
	} else {
		replica = true
		if srv = parent.GetServerFromURL(want); srv == nil {
			cluster.SetState("ERR00131", state.State{ErrType: config.LvlErr, ErrDesc: fmt.Sprintf(clusterError["ERR00131"], name, cluster.Name, want, "is not a server of "+parent.Name, parent.Name), ErrFrom: "REPL"})
			return nil
		}
		if replSourceLost(srv) {
			cluster.SetState("ERR00131", state.State{ErrType: config.LvlErr, ErrDesc: fmt.Sprintf(clusterError["ERR00131"], name, cluster.Name, want, "is down", parent.Name), ErrFrom: "REPL"})
			return nil
		}
		replica = !srv.IsMaster()
	}
	if cfg.SourceKind != "" {
		return srv // a capture source checks its own engine's settings, its status says them
	}
	why := replSourceRefusal(srv, replica)
	if hold && !cluster.replSourceRefusalConfirmed(srv.URL, why, time.Now()) {
		if why == "" {
			return srv
		}
		// not yet held long enough: the plugin keeps running, a wrong read is not a source change
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Replication plugin %s of %s: its source %s reads %s; refused only if it holds for %d ticks", name, cluster.Name, srv.URL, why, cluster.replSourceRefusalTicks())
		return srv
	}
	if why == "" {
		return srv
	}
	cluster.SetState("ERR00130", state.State{ErrType: config.LvlErr, ErrDesc: fmt.Sprintf(clusterError["ERR00130"], name, cluster.Name, srv.URL, why), ErrFrom: "REPL"})
	return nil
}

// replSourceRefusalSeen is a refusal of one source being held: when it was first and last seen.
type replSourceRefusalSeen struct {
	first, last time.Time
}

// replSourceRefusalTicks is the number of monitoring ticks a refusal must hold before it stops a
// plugin: failover-falsepositive-ping-counter, the setting that already says how many checks
// confirm a server fault, at least 2.
func (cluster *Cluster) replSourceRefusalTicks() int {
	if cluster.Conf.MaxFail < 2 {
		return 2
	}
	return cluster.Conf.MaxFail
}

// replSourceRefusalConfirmed records what the check of source url found at now (why, "" when it
// can be read) and says whether its refusal is confirmed: seen without a break (no gap longer
// than three ticks between two checks that refused it, no check that accepted it) for
// replSourceRefusalTicks ticks. The supervisor and the child's other paths check the same source
// several times a tick: the hold is measured in time, not in calls.
func (cluster *Cluster) replSourceRefusalConfirmed(url, why string, now time.Time) bool {
	cluster.replSourceRefusedMu.Lock()
	defer cluster.replSourceRefusedMu.Unlock()
	if why == "" {
		delete(cluster.replSourceRefused, url)
		return false
	}
	if cluster.replSourceRefused == nil {
		cluster.replSourceRefused = map[string]replSourceRefusalSeen{}
	}
	ticker := cluster.Conf.MonitoringTicker
	if ticker < 1 {
		ticker = 1
	}
	tick := time.Duration(ticker) * time.Second
	seen, ok := cluster.replSourceRefused[url]
	if !ok || now.Sub(seen.last) > 3*tick {
		seen.first = now
	}
	seen.last = now
	cluster.replSourceRefused[url] = seen
	return now.Sub(seen.first) >= time.Duration(cluster.replSourceRefusalTicks()-1)*tick
}

// followReplPluginSource keeps the TOML at path on the server its source must be: rewritten
// when that server moved (a switchover), the plugin then restarts from its State GTID. false
// when the plugin must not run (no source: paused).
func (cluster *Cluster) followReplPluginSource(path string, cfg *wire.Config) bool {
	if cfg.SourceCluster == "" {
		return true // a TOML written by hand or before the CDC source: as it is
	}
	srv := cluster.resolveReplPluginSourceHeld(*cfg, true)
	if srv == nil {
		return false
	}
	port, _ := strconv.Atoi(srv.Port)
	if cfg.Source.Host == srv.Host && cfg.Source.Port == port {
		return true
	}
	from := fmt.Sprintf("%s:%d", cfg.Source.Host, cfg.Source.Port)
	cfg.Source.Host, cfg.Source.Port = srv.Host, port
	if err := writeReplPluginConfig(path, *cfg); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Replication plugin %s of %s: source %s not written to %s: %s", cfg.Plugin, cluster.Name, srv.URL, path, err)
		return false
	}
	why := cluster.replSourceMoveReason(*cfg)
	// T27: the link is moved by repman: a state on its target names it, its old and new source and
	// why, until it runs again (WARN0352); its stop meanwhile is that move, not a WARN0368
	if target := cluster.GetServerFromURL(net.JoinHostPort(cfg.Target.Host, strconv.Itoa(cfg.Target.Port))); target != nil {
		target.recordLinkChange(cdcLinkPrefix+strings.TrimSuffix(filepath.Base(path), filepath.Ext(path)), fmt.Sprintf("%s from %s to %s", linkOpChangeSource, from, srv.URL), why)
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Replication plugin %s of %s: source moved from %s to %s by %s, the plugin restarts from its GTID there", cfg.Plugin, cluster.Name, from, srv.URL, why)
	return false // the new TOML is read next tick
}

// replSourceMoveReason is why the source of the plugin of cfg moved: the failover or the switchover
// of its source cluster when it reads that cluster's master (the last master change was a failover
// when it is also the last failover), else the operator (replication-plugin-source changed).
func (cluster *Cluster) replSourceMoveReason(cfg wire.Config) string {
	want := strings.TrimSpace(cluster.Conf.ReplicationPluginSource)
	if want != "" && !strings.EqualFold(want, replPluginSourceMaster) {
		return LinkByOperator
	}
	parent, err := cluster.GetClusterFromName(cfg.SourceCluster)
	if err != nil || parent == nil {
		return LinkBySwitchover
	}
	return failoverOrSwitchover(parent.FailoverTs > 0 && parent.FailoverTs >= parent.MasterChangeTs) + " of " + parent.Name
}
