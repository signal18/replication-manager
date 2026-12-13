// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"testing"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
)

// newMinorityTestCluster is a master-slave cluster in the minority of a split brain: split, standby, a master
// already read-only (the fail-safe sends nothing to a server).
func newMinorityTestCluster(t *testing.T) (*Cluster, *ServerMonitor) {
	t.Helper()
	cl := newColumnstoreTestCluster()
	cl.Conf.TopologyTarget = config.TopoMasterSlave
	cl.WorkingDir = t.TempDir()
	cl.StateMachine = &state.StateMachine{}
	cl.StateMachine.Init()
	cl.IsSplitBrain = true
	cl.Status = ConstMonitorStandby
	m := &ServerMonitor{URL: "db1:3306", ClusterGroup: cl, State: stateMaster, HaveReadOnly: true}
	cl.master = m
	return cl, m
}

// The minority fail-safe detaches the master and leaves the pointer to the tick: it runs next to the readers
// of the master (the tick's parallel phase, an API request), and a reader that had seen the master read it
// again as nil (MonitorVariablesDiff stopped the monitor process on a lab pair). The tick drops it between its
// phases (applyMinorityMasterDrop).
func TestMinorityFailSafeLeavesTheMasterToTheTick(t *testing.T) {
	cl, m := newMinorityTestCluster(t)
	cl.arbitratorMinorityFailSafe("test")
	if cl.master != m {
		t.Fatalf("the fail-safe changed the master pointer itself: %v", cl.master)
	}
	if m.State != stateUnconn {
		t.Fatalf("the detached master must be StandAlone at once, got %s", m.State)
	}
	if cl.minorityMasterDrop.Load() != m {
		t.Fatal("the fail-safe did not ask the tick to drop the master")
	}
	cl.applyMinorityMasterDrop()
	if cl.master != nil {
		t.Fatalf("the tick did not drop the detached master: %v", cl.master)
	}
	if cl.minorityMasterDrop.Load() != nil {
		t.Fatal("the drop was not consumed")
	}
	// nothing asked: the tick changes nothing
	cl.master = m
	cl.applyMinorityMasterDrop()
	if cl.master != m {
		t.Fatal("a drop nobody asked for removed the master")
	}
}

// The drop is applied only while it holds: the split over, this cluster active again, or another master set
// since the fail-safe asked keep the master, and the drop is forgotten (the next fail-safe asks again).
func TestMinorityMasterDropOnlyWhileItHolds(t *testing.T) {
	cases := []struct {
		name   string
		change func(cl *Cluster, m *ServerMonitor)
	}{
		{"split ended", func(cl *Cluster, m *ServerMonitor) { cl.IsSplitBrain = false }},
		{"active again", func(cl *Cluster, m *ServerMonitor) { cl.Status = ConstMonitorActif }},
		{"another master", func(cl *Cluster, m *ServerMonitor) {
			cl.master = &ServerMonitor{URL: "db2:3306", ClusterGroup: cl, State: stateMaster}
		}},
		{"not master-slave", func(cl *Cluster, m *ServerMonitor) { cl.Conf.TopologyTarget = config.TopoMultiMasterWsrep }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cl, m := newMinorityTestCluster(t)
			cl.arbitratorMinorityFailSafe("test")
			tc.change(cl, m)
			before := cl.master
			cl.applyMinorityMasterDrop()
			if cl.master != before || cl.master == nil {
				t.Fatalf("the master was dropped although the drop no longer holds: %v", cl.master)
			}
			if cl.minorityMasterDrop.Load() != nil {
				t.Fatal("a drop that no longer holds must be forgotten")
			}
		})
	}
}

// Outside the minority (no split, or this cluster still active) the fail-safe asks for no drop.
func TestMinorityFailSafeAsksNoDropOutsideTheMinority(t *testing.T) {
	cl, m := newMinorityTestCluster(t)
	cl.IsSplitBrain = false
	cl.arbitratorMinorityFailSafe("test")
	if cl.minorityMasterDrop.Load() != nil || cl.master != m {
		t.Fatal("no drop outside a split brain")
	}
}

// GetMaster: the master, the virtual master when no master is set, nil when neither is.
func TestGetMasterFallsBackToTheVirtualMaster(t *testing.T) {
	cl := newColumnstoreTestCluster()
	if cl.GetMaster() != nil {
		t.Fatal("no master, no virtual master: nil")
	}
	v := &ServerMonitor{URL: "v:3306"}
	cl.vmaster = v
	if cl.GetMaster() != v {
		t.Fatal("no master: the virtual master")
	}
	m := &ServerMonitor{URL: "m:3306"}
	cl.master = m
	if cl.GetMaster() != m {
		t.Fatal("a master: the master")
	}
}
