// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"testing"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
)

// newForgetTestCluster: a cluster whose monitoring knows a master, a virtual master and a replica.
func newForgetTestCluster() (*Cluster, *ServerMonitor, *ServerMonitor) {
	cl := &Cluster{Name: "c", Conf: &config.Config{}, StateMachine: &state.StateMachine{}}
	cl.StateMachine.Init()
	m := &ServerMonitor{URL: "db1:3306", ClusterGroup: cl}
	r := &ServerMonitor{URL: "db2:3306", ClusterGroup: cl, IsSlave: true}
	cl.Servers = []*ServerMonitor{m, r}
	cl.master, cl.vmaster, cl.slaves = m, m, []*ServerMonitor{r}
	return cl, m, r
}

// A failover run by the monitoring tick owns cluster.master from its election to its end: a forget
// asked meanwhile waits for the tick, then forgets (#2508's regtest run: the forget landed between
// the election and openNewMaster, a nil master there).
func TestForgetTopologyWaitsForTheTickFailover(t *testing.T) {
	cl, _, r := newForgetTestCluster()

	// the tick: a failover elects r and promotes it while reloadMu is held
	cl.reloadMu.Lock()
	cl.StateMachine.SetFailoverState()
	cl.master = r

	done := make(chan error, 1)
	go func() { done <- cl.ForgetTopology() }()
	select {
	case err := <-done:
		t.Fatalf("the forget returned during the tick's failover (err %v)", err)
	case <-time.After(200 * time.Millisecond):
	}
	if cl.master != r || cl.vmaster == nil || len(cl.slaves) != 1 {
		t.Fatalf("the topology changed under the tick's failover: master %v, vmaster %v, slaves %d", cl.master, cl.vmaster, len(cl.slaves))
	}

	// the failover ends (its deferred RemoveFailoverState), then the tick
	cl.StateMachine.RemoveFailoverState()
	cl.reloadMu.Unlock()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("the forget after the tick: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the forget did not run after the tick")
	}
	if cl.master != nil || cl.vmaster != nil || cl.slaves != nil {
		t.Fatalf("not forgotten after the tick: master %v, vmaster %v, slaves %d", cl.master, cl.vmaster, len(cl.slaves))
	}
}

// A failover or switchover run outside the tick (API, MCP) holds the failover state without
// reloadMu: the forget is refused and changes nothing.
func TestForgetTopologyRefusedDuringFailoverOutsideTheTick(t *testing.T) {
	cl, m, _ := newForgetTestCluster()
	cl.StateMachine.SetFailoverState()
	if err := cl.ForgetTopology(); err == nil {
		t.Fatal("the forget was accepted during a failover")
	}
	if cl.master != m || cl.vmaster != m || len(cl.slaves) != 1 {
		t.Fatalf("a refused forget changed the topology: master %v, vmaster %v, slaves %d", cl.master, cl.vmaster, len(cl.slaves))
	}
	cl.StateMachine.RemoveFailoverState()
	if err := cl.ForgetTopology(); err != nil {
		t.Fatalf("the forget with no failover: %v", err)
	}
	if cl.master != nil || cl.vmaster != nil || cl.slaves != nil {
		t.Fatal("not forgotten with no failover")
	}
}
