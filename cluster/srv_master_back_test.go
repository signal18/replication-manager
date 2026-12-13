// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"testing"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
)

// The cluster's master, Suspect after failed checks and read again, goes back to Master (#2544): on
// a standby as on the active, whatever its replicas. Not another server, not a Failed master (its
// own path), not a Galera or group replication member, not while no master is known.
func TestIsMasterBackFromSuspect(t *testing.T) {
	cl := &Cluster{Topology: config.TopoMasterSlave, Status: ConstMonitorStandby, StateMachine: &state.StateMachine{}}
	cl.StateMachine.Init()
	m := &ServerMonitor{Id: "m", ClusterGroup: cl, State: stateSuspect, FailCount: 1}
	r := &ServerMonitor{Id: "r", ClusterGroup: cl, State: stateSuspect, FailCount: 1}

	if m.isMasterBackFromSuspect() {
		t.Fatal("no master known: must be false")
	}
	cl.master = m
	if !m.isMasterBackFromSuspect() {
		t.Fatal("the master, Suspect, read again: must be true")
	}
	cl.Status = ConstMonitorActif
	if !m.isMasterBackFromSuspect() {
		t.Fatal("the same on the active: must be true")
	}
	if r.isMasterBackFromSuspect() {
		t.Fatal("not the master: must be false, a replica or a standalone server has its own path")
	}
	for _, st := range []string{stateMaster, stateFailed, stateErrorAuth, stateUnconn, stateMaintenance} {
		m.State = st
		if m.isMasterBackFromSuspect() {
			t.Fatalf("state %s: must be false", st)
		}
	}
	m.State = stateSuspect

	m.HaveWsrep = true
	if m.isMasterBackFromSuspect() {
		t.Fatal("a Galera member: must be false, its states are Galera's")
	}
	m.HaveWsrep = false
	m.IsGroupReplicationMaster = true
	if m.isMasterBackFromSuspect() {
		t.Fatal("a group replication primary: must be false, its topology pass re-arms it")
	}
	m.IsGroupReplicationMaster = false
	m.IsGroupReplicationSlave = true
	if m.isMasterBackFromSuspect() {
		t.Fatal("a group replication member: must be false")
	}
	m.IsGroupReplicationSlave = false

	cl.StateMachine.SetFailoverState()
	if m.isMasterBackFromSuspect() {
		t.Fatal("during a failover: must be false, the failover decides the master's state")
	}
	cl.StateMachine.RemoveFailoverState()

	// the master is told by its id, as the other branches of the check do
	cl.master = &ServerMonitor{Id: "m", ClusterGroup: cl, State: stateMaster}
	if !m.isMasterBackFromSuspect() {
		t.Fatal("the master by id: must be true")
	}
	// the virtual master when no master pointer is set
	cl.master, cl.vmaster = nil, m
	if !m.isMasterBackFromSuspect() {
		t.Fatal("the virtual master: must be true")
	}
	m.ClusterGroup = nil
	if m.isMasterBackFromSuspect() {
		t.Fatal("no cluster: must be false")
	}
}
