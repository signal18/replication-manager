package cluster

import (
	"testing"

	"github.com/signal18/replication-manager/config"
)

// GH-1847: a standby keeps its last-known master whatever its own view says tick after
// tick, and takes a local candidate only when it knows none. Nothing is written. #2544: the
// master it knows is set master again at every pass, as the active's branch does.
func TestStandbyDesignateMaster(t *testing.T) {
	c := &Cluster{Name: "belair", Status: ConstMonitorStandby, Conf: &config.Config{Arbitration: true}}
	db1 := &ServerMonitor{URL: "db1:3306", ClusterGroup: c}
	db2 := &ServerMonitor{URL: "db2:3306", ClusterGroup: c}
	c.Servers = []*ServerMonitor{db1, db2}
	c.standbyDesignateMaster(db1)
	if c.master != db1 {
		t.Fatalf("with no master known the local candidate is taken, got %v", c.master)
	}
	// #2544: the master it knows, Suspect after a short failure of its check, is set master again
	// by the pass, as up to v3.1.42 and as the active's branch does: the same master, its state only
	db1.State = stateSuspect
	c.standbyDesignateMaster(db1)
	if c.master != db1 || db1.State != stateMaster {
		t.Fatalf("the master it knows must be set master again, got %v in state %s", c.master, db1.State)
	}
	c.standbyDesignateMaster(db2) // a transient: db2 looks like the last non-slave for one tick
	if c.master != db1 {
		t.Fatalf("a standby must keep its last-known master, got %v", c.master)
	}
	if db2.State == stateMaster {
		t.Fatalf("a transient last non-slave must not be set master in calm")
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
