// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
)

// A feed that has work and does not get through it is a state (F7), not a log line nobody reads:
// an init or an apply stalled (nothing applied, nothing read for replication-plugin-stall-timeout
// seconds) or crawling (at its pace of the last window, what waits would take more than
// replStallSlowWindows windows). dev4-dwh 30/11: an Aria init applied a checkpoint every 2.7
// minutes for an hour, and nothing said so. The verdict is taken once per window, the state set
// every tick until a window shows the feed is moving again.

// replStallSlowWindows: what waits taking more than this many windows at the last window's pace is
// a crawl.
const replStallSlowWindows = 6

// replStall is a runner's stall watch: the window's start and what the feed had done then, and the
// verdict of the last window ("" moving).
type replStall struct {
	mu        sync.Mutex
	since     time.Time
	applied   int64
	initRows  int64
	pendingMB int64
	verdict   string
}

// replFeedInitRows is the rows the feed's running inits have read so far.
func replFeedInitRows(st *wire.Status) (rows int64, running bool) {
	for _, p := range st.Inits {
		rows += p.Rows
		if p.DoneAt == "" {
			running = true
		}
	}
	return rows, running
}

// replFeedWaiting: the indexes of the feed not ready yet (their init not applied).
func replFeedWaiting(cfg wire.Config, st *wire.Status) []string {
	var out []string
	for _, idx := range cfg.Indexes {
		if !slices.Contains(st.IndexesReady, idx.Name) {
			out = append(out, idx.Name)
		}
	}
	return out
}

// checkReplPluginStall sets WARN0372 while the feed of r has work it does not get through.
func (cluster *Cluster) checkReplPluginStall(r *replPluginRunner, st *wire.Status) {
	timeout := time.Duration(cluster.Conf.ReplicationPluginStallTimeout) * time.Second
	if timeout <= 0 || st == nil {
		return
	}
	rows, initRunning := replFeedInitRows(st)
	waiting := replFeedWaiting(r.cfg, st)
	busy := initRunning || st.PendingMB > 0 || st.LagCheckpoints > 0
	now := time.Now()
	s := &r.stall
	s.mu.Lock()
	defer s.mu.Unlock()
	if !busy {
		s.since, s.applied, s.initRows, s.pendingMB, s.verdict = now, st.AppliedSeq, rows, st.PendingMB, ""
		return
	}
	if s.since.IsZero() {
		s.since, s.applied, s.initRows, s.pendingMB = now, st.AppliedSeq, rows, st.PendingMB
	}
	if window := now.Sub(s.since); window >= timeout {
		applied, read, drained := st.AppliedSeq-s.applied, rows-s.initRows, s.pendingMB-st.PendingMB
		sec := window.Seconds()
		pace := fmt.Sprintf("in the last %.0f s: %d checkpoints applied, %d rows read (%.0f rows/s), %d MB waiting", sec, applied, read, float64(read)/sec, st.PendingMB)
		switch {
		case applied <= 0 && read <= 0:
			s.verdict = "no progress " + pace
		case drained > 0 && st.PendingMB > 0 && float64(st.PendingMB)/float64(drained) > replStallSlowWindows:
			s.verdict = fmt.Sprintf("crawling, about %s more at this pace, %s", time.Duration(float64(st.PendingMB)/float64(drained)*float64(window)).Round(time.Minute), pace)
		default:
			s.verdict = ""
		}
		s.since, s.applied, s.initRows, s.pendingMB = now, st.AppliedSeq, rows, st.PendingMB
	}
	if s.verdict == "" {
		return
	}
	indexes := strings.Join(waiting, ", ")
	if indexes == "" {
		indexes = "its tables"
	}
	cluster.SetState("WARN0372", state.State{ErrType: config.LvlWarn, ErrDesc: fmt.Sprintf(clusterError["WARN0372"], r.cfg.Plugin, cluster.Name, indexes, s.verdict), ErrFrom: "REPL"})
}
