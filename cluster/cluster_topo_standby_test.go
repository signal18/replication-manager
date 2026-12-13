package cluster

import (
	"testing"

	"github.com/signal18/replication-manager/config"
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

// #2544: the master a standby knows, Suspect after a failed check, is put back to Master by the
// discovery once it answers again and every replica still replicates from it; the same master only,
// never without the replicas' proof, never on the active (its last-non-slave branch re-arms it).
func TestStandbyRearmMaster(t *testing.T) {
	stubLookups(t, nil)
	// a standby whose master a failed one check and answers again, b and c replicating from it
	setup := func() (*Cluster, *ServerMonitor, *ServerMonitor, *ServerMonitor) {
		a := armingServer("a", "10.0.0.1", 1)
		b := replicaFrom(armingServer("b", "10.0.0.2", 2), "a", "3306", 1, "Yes")
		c := replicaFrom(armingServer("c", "10.0.0.3", 3), "a", "3306", 0, "No")
		cl := newArmingTestCluster(config.TopoMasterSlave, a, b, c)
		cl.Status = ConstMonitorStandby
		cl.Conf.Arbitration = true
		cl.master = a
		a.State, a.FailCount = stateSuspect, 1
		b.State, c.State = stateSlave, stateSlave
		for _, s := range cl.Servers {
			s.lastCheck.Store(serverCheckRead)
		}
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
		{"its check still running", func(cl *Cluster, a, b, c *ServerMonitor) { a.monitorPhase.Store(serverPhaseConnect) }},
		{"a replica's check still running", func(cl *Cluster, a, b, c *ServerMonitor) { b.monitorPhase.Store(serverPhaseCollect) }},
		{"Failed: its own path", func(cl *Cluster, a, b, c *ServerMonitor) { a.State = stateFailed }},
		{"unconnected: not a failed check of the master", func(cl *Cluster, a, b, c *ServerMonitor) { a.State = stateUnconn }},
		{"a replica leads to another server", func(cl *Cluster, a, b, c *ServerMonitor) {
			replicaFrom(c, "d", "3306", 4, "Yes")
			d := armingServer("d", "10.0.0.4", 4)
			d.ClusterGroup = cl
			cl.Servers = append(cl.Servers, d)
		}},
		{"a replica from outside the cluster", func(cl *Cluster, a, b, c *ServerMonitor) { replicaFrom(c, "elsewhere", "3306", 9, "Yes") }},
		{"the master moved: a and c replicate from b", func(cl *Cluster, a, b, c *ServerMonitor) {
			b.IsSlave, b.Replications = false, nil
			replicaFrom(a, "b", "3306", 2, "Yes")
			replicaFrom(c, "b", "3306", 2, "Yes")
			cl.slaves = []*ServerMonitor{a, c}
		}},
		{"no replica", func(cl *Cluster, a, b, c *ServerMonitor) { cl.slaves = nil }},
		{"galera target", func(cl *Cluster, a, b, c *ServerMonitor) { cl.Conf.TopologyTarget = config.TopoMultiMasterWsrep }},
		{"active-passive target", func(cl *Cluster, a, b, c *ServerMonitor) { cl.Conf.TopologyTarget = config.TopoActivePassive }},
	}
	for _, r := range refused {
		t.Run(r.name, func(t *testing.T) {
			cl, a, b, c := setup()
			r.setup(cl, a, b, c)
			master, state := cl.master, a.State
			cl.standbyRearmMaster()
			if cl.master != master || a.State != state {
				t.Fatalf("master %v state %s, want %v %s unchanged", cl.master, a.State, master, state)
			}
		})
	}
}
