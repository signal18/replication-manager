package cluster

import (
	"testing"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/state"
)

// GH-1847: a standby keeps its last-known master whatever its own view says tick after
// tick, and takes a local candidate only when it knows none. Nothing is written.
func TestStandbyDesignateMaster(t *testing.T) {
	c := &Cluster{Name: "belair", Status: ConstMonitorStandby, Conf: &config.Config{Arbitration: true}}
	db1 := &ServerMonitor{URL: "db1:3306", ClusterGroup: c}
	db2 := &ServerMonitor{URL: "db2:3306", ClusterGroup: c}
	c.Servers = []*ServerMonitor{db1, db2}
	c.standbyDesignateMaster(db1)
	if c.master != db1 {
		t.Fatalf("with no master known the local candidate is taken, got %v", c.master)
	}
	c.standbyDesignateMaster(db2) // a transient: db2 looks like the last non-slave for one tick
	if c.master != db1 {
		t.Fatalf("a standby must keep its last-known master, got %v", c.master)
	}
	c.standbyDesignateMaster(nil)
	if c.master != db1 {
		t.Fatalf("nil candidate must change nothing")
	}
	// The master moved: the last-known master was attached as a replica of the winner's
	// master (LostArbitration) -> the standby follows the new one and repoints its proxies.
	db1.IsSlave = true
	c.standbyDesignateMaster(db2)
	if c.master != db2 {
		t.Fatalf("a standby must follow the winner once its old master became a replica, got %v", c.master)
	}
	// Split brain: re-designation allowed as before.
	c.IsSplitBrain = true
	c.standbyDesignateMaster(db1)
	if c.master != db1 {
		t.Fatalf("in split brain the standby re-designates, got %v", c.master)
	}
}

// rearmReplica makes s a replica of host:port, its IO and SQL threads as given, reading server id sid.
func rearmReplica(s *ServerMonitor, host string, sid uint64, io, sqlThread string) *ServerMonitor {
	s.IsSlave = true
	s.State = stateSlave
	s.Replications = []dbhelper.SlaveStatus{{MasterHost: ns(host), MasterPort: ns("3306"), MasterServerID: sid, SlaveIORunning: ns(io), SlaveSQLRunning: ns(sqlThread)}}
	return s
}

// #2544: the master a standby knows, Suspect after a failed check, is put back to Master by the
// discovery once it answers again and every replica still replicates from it; the same master only,
// never without the replicas' proof, never on the active (its last-non-slave branch re-arms it).
func TestStandbyRearmMaster(t *testing.T) {
	// a standby whose master a failed one check and answers again, b and c replicating from it
	setup := func() (*Cluster, *ServerMonitor, *ServerMonitor, *ServerMonitor) {
		a := &ServerMonitor{URL: "a:3306", Host: "a", IP: "10.0.0.1", Port: "3306", ServerID: 1, State: stateSuspect, FailCount: 1}
		b := rearmReplica(&ServerMonitor{URL: "b:3306", Host: "b", IP: "10.0.0.2", Port: "3306", ServerID: 2}, "a", 1, "Yes", "Yes")
		// SQL thread stopped: the source as written
		c := rearmReplica(&ServerMonitor{URL: "c:3306", Host: "c", IP: "10.0.0.3", Port: "3306", ServerID: 3}, "a", 1, "Yes", "No")
		cl := &Cluster{Name: "c", Status: ConstMonitorStandby, Topology: config.TopoMasterSlave, Conf: &config.Config{TopologyTarget: config.TopoMasterSlave, Arbitration: true}, StateMachine: &state.StateMachine{}}
		cl.StateMachine.Init()
		cl.Servers = []*ServerMonitor{a, b, c}
		cl.slaves = []*ServerMonitor{b, c}
		for _, s := range cl.Servers {
			s.ClusterGroup = cl
			s.lastCheck.Store(serverCheckRead)
		}
		cl.master = a
		return cl, a, b, c
	}
	t.Run("answers again, every replica replicates from it", func(t *testing.T) {
		cl, a, b, c := setup()
		cl.standbyRearmMaster()
		if a.State != stateMaster || cl.master != a {
			t.Fatalf("master %v state %s, want a back to Master", cl.master, a.State)
		}
		if b.State != stateSlave || c.State != stateSlave {
			t.Fatalf("replicas %s %s: only the master's state changes", b.State, c.State)
		}
	})
	t.Run("split brain, not the minority: the same master is re-armed", func(t *testing.T) {
		cl, a, _, _ := setup()
		cl.IsSplitBrain = true
		cl.standbyRearmMaster()
		if a.State != stateMaster {
			t.Fatalf("state %s, want Master: the same master, no designation", a.State)
		}
	})
	refused := []struct {
		name  string
		setup func(cl *Cluster, a, b, c *ServerMonitor)
	}{
		{"active: its last-non-slave branch re-arms it", func(cl *Cluster, a, b, c *ServerMonitor) { cl.Status = ConstMonitorActif }},
		{"minority", func(cl *Cluster, a, b, c *ServerMonitor) { cl.IsFailedArbitrator = true }},
		{"no master known: the first arming's job", func(cl *Cluster, a, b, c *ServerMonitor) { cl.master = nil }},
		{"its last check failed", func(cl *Cluster, a, b, c *ServerMonitor) { a.lastCheck.Store(serverCheckFailed) }},
		{"Failed: its own path", func(cl *Cluster, a, b, c *ServerMonitor) { a.State = stateFailed }},
		{"unconnected: not a failed check of the master", func(cl *Cluster, a, b, c *ServerMonitor) { a.State = stateUnconn }},
		{"a replica replicates from another server", func(cl *Cluster, a, b, c *ServerMonitor) {
			d := &ServerMonitor{URL: "d:3306", Host: "d", IP: "10.0.0.4", Port: "3306", ServerID: 4, ClusterGroup: cl}
			cl.Servers = append(cl.Servers, d)
			rearmReplica(c, "d", 4, "Yes", "Yes")
		}},
		{"a replica from outside the cluster", func(cl *Cluster, a, b, c *ServerMonitor) { rearmReplica(c, "elsewhere", 9, "Yes", "Yes") }},
		{"the master moved: a and c replicate from b", func(cl *Cluster, a, b, c *ServerMonitor) {
			b.IsSlave, b.Replications = false, nil
			rearmReplica(a, "b", 2, "Yes", "Yes")
			a.State = stateSuspect
			rearmReplica(c, "b", 2, "Yes", "Yes")
			cl.slaves = []*ServerMonitor{a, c}
		}},
		{"no replica", func(cl *Cluster, a, b, c *ServerMonitor) { cl.slaves = nil }},
		{"active-passive", func(cl *Cluster, a, b, c *ServerMonitor) { cl.Topology = config.TopoActivePassive }},
		{"a Galera member", func(cl *Cluster, a, b, c *ServerMonitor) { a.HaveWsrep = true }},
		{"a group replication primary", func(cl *Cluster, a, b, c *ServerMonitor) { a.IsGroupReplicationMaster = true }},
	}
	for _, r := range refused {
		t.Run(r.name, func(t *testing.T) {
			cl, a, b, c := setup()
			r.setup(cl, a, b, c)
			master, st := cl.master, a.State
			cl.standbyRearmMaster()
			if cl.master != master || a.State != st {
				t.Fatalf("master %v state %s, want %v %s unchanged", cl.master, a.State, master, st)
			}
		})
	}
}
