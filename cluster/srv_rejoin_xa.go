// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.
// Redistribution/Reuse of this code is permitted under the GNU v3 license, as
// an additional term, ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integral text.

package cluster

import (
	"fmt"
	"strings"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/state"
)

// Prepared XA transactions at rejoin (#2554). A server that comes back from a crash can hold
// transactions left prepared (XA PREPARE without its XA COMMIT or XA ROLLBACK, or PREPARE
// TRANSACTION on PostgreSQL): they survive the restart and keep their locks, and a replication that
// applies the same rows waits on them. The rejoin checks for them (checkPreparedXA) before it
// re-slaves the server; what it finds is a state (WARN0400, HA domain, warning) until a later check
// finds none. Nothing is committed or rolled back: what to do with one belongs to its application.

// preparedXARecheck: how often a server with prepared transactions is checked again, in the
// background, until none is left.
const preparedXARecheck = 30 * time.Second

// preparedXAFound is what a check of a server found: the count, the first identifiers
// (dbhelper.PreparedXALimit) and when.
type preparedXAFound struct {
	Count     int
	IDs       []string
	CheckedAt time.Time
}

// preparedXAReadTimeout bounds one read of a server's prepared transactions: a server that does
// not answer never holds the rejoin, nor the check of the next tick (preparedXARunning).
const preparedXAReadTimeout = 10 * time.Second

// checkPreparedXA lists the server's prepared transactions (dbhelper.GetPreparedXATransactions) and
// keeps them for CheckPreparedXA, nil when there are none. A check that cannot run (no connection,
// an XA RECOVER refused for lack of privilege) is logged and keeps the previous result: an unknown
// is never read as none. One check at a time per server.
func (server *ServerMonitor) checkPreparedXA() {
	if server == nil || server.Conn == nil || !server.preparedXARunning.CompareAndSwap(false, true) {
		return
	}
	defer server.preparedXARunning.Store(false)
	server.preparedXAAttempt.Store(time.Now().UnixNano())
	cluster := server.ClusterGroup
	count, ids, logs, err := dbhelper.GetPreparedXATransactions(server.Conn, server.DBVersion, preparedXAReadTimeout)
	cluster.LogSQL(logs, err, server.URL, "Rejoin", config.LvlWarn, "Could not list the prepared XA transactions of %s: %s", server.URL, err)
	if err != nil {
		return
	}
	if count == 0 {
		if prev := server.preparedXA.Swap(nil); prev != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Server %s holds no prepared XA transaction any more", server.URL)
		}
		return
	}
	found := &preparedXAFound{Count: count, IDs: ids, CheckedAt: time.Now()}
	if prev := server.preparedXA.Swap(found); prev == nil || prev.Count != count {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Server %s holds %d prepared XA transaction(s): %s", server.URL, count, strings.Join(ids, "; "))
	}
}

// CheckPreparedXA runs every tick: WARN0400 for each server whose last check found prepared
// transactions, the same every tick while they remain (flap-free), and a check again in the
// background every preparedXARecheck on a server that answers (the tick never runs the query).
func (cluster *Cluster) CheckPreparedXA() {
	for _, s := range cluster.Servers {
		if s == nil {
			continue
		}
		found := s.preparedXA.Load()
		if found == nil {
			continue
		}
		cluster.SetState("WARN0400", state.State{ErrType: config.LvlWarn, ErrDesc: fmt.Sprintf(clusterError["WARN0400"], s.URL, found.Count, strings.Join(found.IDs, "; ")), ErrFrom: "REJOIN", ServerUrl: s.URL})
		if time.Since(time.Unix(0, s.preparedXAAttempt.Load())) >= preparedXARecheck && !s.IsDown() && !s.preparedXARunning.Load() {
			cluster.trackTickGoroutine(s.checkPreparedXA)
		}
	}
}
