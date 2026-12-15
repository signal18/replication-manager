// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"database/sql"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/state"
	"github.com/signal18/replication-manager/utils/version"
)

// silentPool is a pool, with the monitor's read timeout (db-servers-read-timeout, an hour by default), on a server
// that accepts connections and never answers: a host a network partition cut off.
func silentPool(t *testing.T) *sqlx.DB {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var conns []net.Conn
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
		}
	}()
	db, err := sqlx.Open("mysql", "u:p@tcp("+ln.Addr().String()+")/?timeout=3600s&readTimeout=3600s&writeTimeout=3600s")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		db.Close()
		ln.Close()
		mu.Lock()
		for _, c := range conns {
			c.Close()
		}
		mu.Unlock()
	})
	return db
}

// returnsWithin fails the test when call does not return within bound.
func returnsWithin(t *testing.T, name string, bound time.Duration, call func()) {
	t.Helper()
	done := make(chan struct{})
	start := time.Now()
	go func() {
		defer close(done)
		call()
	}()
	select {
	case <-done:
		if took := time.Since(start); took > bound {
			t.Fatalf("%s returned after %s, over %s", name, took, bound)
		}
	case <-time.After(bound + 5*time.Second):
		t.Fatalf("%s still waiting after %s: the tick would stop", name, bound+5*time.Second)
	}
}

// The failover check's candidate election and the minority fail-safe, both in the monitoring tick, return within the
// connect timeout (db-servers-connect-timeout) on a server a partition cut off: the tick of an isolated monitor no
// longer waits for the pool's read timeout, so its arbitration and its fail-safe run during the split.
func TestTickCallsBoundedByConnectTimeout(t *testing.T) {
	ver, _ := version.NewVersion("MariaDB", 10, 11, 0)
	ns := func(v string) sql.NullString { return sql.NullString{String: v, Valid: true} }
	setup := func() (*Cluster, *ServerMonitor, *ServerMonitor) {
		cl := &Cluster{Name: "c", Conf: &config.Config{TopologyTarget: config.TopoMasterSlave, Timeout: 1}, StateMachine: &state.StateMachine{}}
		cl.StateMachine.Init()
		cl.Status = ConstMonitorStandby
		a := &ServerMonitor{URL: "a:3306", Host: "a", IP: "10.0.0.1", Port: "3306", ServerID: 1}
		b := &ServerMonitor{URL: "b:3306", Host: "b", IP: "10.0.0.2", Port: "3306", ServerID: 2, IsSlave: true,
			Replications: []dbhelper.SlaveStatus{{ConnectionName: ns(""), MasterHost: ns("a"), MasterPort: ns("3306"), MasterServerID: 1, SlaveIORunning: ns("Yes")}}}
		for _, s := range []*ServerMonitor{a, b} {
			s.ClusterGroup = cl
			s.SourceClusterName = cl.Name
			s.DBVersion = ver
			s.Conn = silentPool(t)
		}
		cl.Servers = []*ServerMonitor{a, b}
		cl.slaves = []*ServerMonitor{b}
		cl.master = a
		return cl, a, b
	}
	if d := (&Cluster{Conf: &config.Config{}}).dbConnectTimeout(); d != 5*time.Second {
		t.Fatalf("connect timeout unset: %s, want 5s", d)
	}
	for _, verdict := range []int32{serverCheckRead, serverCheckUnread} {
		t.Run("candidate election", func(t *testing.T) {
			cl, _, b := setup()
			b.lastCheck.Store(verdict) // its last check connected to it: pinged, within the connect timeout
			returnsWithin(t, "isSlaveElectable", 3*time.Second, func() {
				if cl.isSlaveElectable(b, false) {
					t.Error("a replica that never answers taken as electable")
				}
			})
		})
	}
	t.Run("candidate election, replica the last check could not connect to", func(t *testing.T) {
		cl, _, b := setup()
		b.lastCheck.Store(serverCheckFailed) // not pinged again: no wait at all
		returnsWithin(t, "isSlaveElectable", 500*time.Millisecond, func() {
			if cl.isSlaveElectable(b, false) {
				t.Error("a replica the last check could not connect to taken as electable")
			}
		})
		if !cl.StateMachine.IsInState("ERR00040@" + b.URL) {
			t.Error("no ERR00040 state on the replica: the skip must raise the state of a failed ping")
		}
	})
	t.Run("fresh-node check of a StandAlone server the last check could not connect to", func(t *testing.T) {
		cl, a, _ := setup()
		a.State = stateUnconn // the minority fail-safe leaves the master it could not reach StandAlone
		a.lastCheck.Store(serverCheckFailed)
		cl.Conf.Autorejoin, cl.Conf.Autoseed = true, true
		returnsWithin(t, "checkFreshNodeStates", 500*time.Millisecond, func() { cl.checkFreshNodeStates() })
		if !cl.StateMachine.IsInState("WARN0237@" + a.URL) {
			t.Error("no WARN0237 on the StandAlone server: not fresh, not connected")
		}
	})
	t.Run("a check that connected and returned early clears a Failed verdict only", func(t *testing.T) {
		_, _, b := setup()
		for _, c := range []struct{ last, want int32 }{
			{serverCheckFailed, serverCheckUnread}, // connected: no longer failed, so not skipped
			{serverCheckRead, serverCheckNone},     // the last read stays (answeredLastCheck unchanged)
			{serverCheckUnread, serverCheckNone},
			{serverCheckNone, serverCheckNone},
		} {
			b.lastCheck.Store(c.last)
			if got := b.connectedNotRead(); got != c.want {
				t.Errorf("last verdict %d: verdict %d, want %d", c.last, got, c.want)
			}
		}
	})
	t.Run("minority fail-safe", func(t *testing.T) {
		cl, _, _ := setup()
		returnsWithin(t, "arbitratorMinorityFailSafe", 3*time.Second, func() {
			cl.arbitratorMinorityFailSafe("test: arbitrator unreachable")
		})
	})
}
