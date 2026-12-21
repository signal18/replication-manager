// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"context"
	"errors"
	"net"
	"testing"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/state"
)

// newArmingTestCluster: servers of one cluster, none checked, the replicas listed as discovery
// lists them (IsSlave).
func newArmingTestCluster(target string, servers ...*ServerMonitor) *Cluster {
	cl := &Cluster{Name: "c", Conf: &config.Config{TopologyTarget: target}, StateMachine: &state.StateMachine{}}
	cl.StateMachine.Init()
	for _, s := range servers {
		s.ClusterGroup = cl
		if s.IsSlave {
			cl.slaves = append(cl.slaves, s)
		}
	}
	cl.Servers = servers
	return cl
}

func armingServer(host, ip string, id uint64) *ServerMonitor {
	return &ServerMonitor{URL: host + ":3306", Host: host, IP: ip, Port: "3306", ServerID: id}
}

// replicaFrom makes s a replica on the cluster's channel set to host:port, connected (io "Yes") to the
// server id sid or not.
func replicaFrom(s *ServerMonitor, host, port string, sid uint64, io string) *ServerMonitor {
	s.IsSlave = true
	s.Replications = ReplicationList{s.newNativeReplication("", dbhelper.SlaveStatus{
		ConnectionName: ns(""), MasterHost: ns(host), MasterPort: ns(port), MasterServerID: sid, SlaveIORunning: ns(io)})}
	return s
}

// stubLookups replaces the name resolution of the cluster package for one test: names maps a name to
// its addresses, any other name does not resolve. It returns the number of lookups made.
func stubLookups(t *testing.T, names map[string][]string) *int {
	saved := lookupServerAddrs
	t.Cleanup(func() { lookupServerAddrs = saved })
	n := new(int)
	lookupServerAddrs = func(_ context.Context, host string) ([]net.IPAddr, error) {
		*n++
		var out []net.IPAddr
		for _, a := range names[host] {
			out = append(out, net.IPAddr{IP: net.ParseIP(a)})
		}
		if len(out) == 0 {
			return nil, errors.New("no such host")
		}
		return out, nil
	}
	return n
}

// The master is the server every replica replicates from, directly or through an intermediate
// replica; nothing when one replica comes from elsewhere, when they lead to two servers, or in a ring.
func TestMasterFromReplicas(t *testing.T) {
	stubLookups(t, nil)
	t.Run("direct", func(t *testing.T) {
		a := armingServer("a", "10.0.0.1", 1)
		b := replicaFrom(armingServer("b", "10.0.0.2", 2), "a", "3306", 1, "Yes")
		c := replicaFrom(armingServer("c", "10.0.0.3", 3), "a", "3306", 0, "No")
		if m, conflict := newArmingTestCluster(config.TopoMasterSlave, a, b, c).masterFromReplicas(); m != a || conflict != nil {
			t.Fatalf("master %v conflict %v, want a and no conflict", m, conflict)
		}
	})
	t.Run("relay tier", func(t *testing.T) {
		a := armingServer("a", "10.0.0.1", 1)
		b := replicaFrom(armingServer("b", "10.0.0.2", 2), "a", "3306", 1, "Yes")
		c := replicaFrom(armingServer("c", "10.0.0.3", 3), "b", "3306", 2, "Yes")
		d := replicaFrom(armingServer("d", "10.0.0.4", 4), "c", "3306", 3, "Yes")
		if m, _ := newArmingTestCluster(config.TopoMultiTierSlave, a, b, c, d).masterFromReplicas(); m != a {
			t.Fatalf("master %v, want a, the root of a -> b -> c -> d", m)
		}
	})
	t.Run("a replica from outside the cluster", func(t *testing.T) {
		a := armingServer("a", "10.0.0.1", 1)
		b := replicaFrom(armingServer("b", "10.0.0.2", 2), "a", "3306", 1, "Yes")
		c := replicaFrom(armingServer("c", "10.0.0.3", 3), "elsewhere", "3306", 9, "Yes")
		if m, conflict := newArmingTestCluster(config.TopoMasterSlave, a, b, c).masterFromReplicas(); m != nil || conflict != nil {
			t.Fatalf("master %v conflict %v armed while c replicates from outside the cluster: neither, it is no conflict of two servers", m, conflict)
		}
	})
	t.Run("two roots", func(t *testing.T) {
		a, d := armingServer("a", "10.0.0.1", 1), armingServer("d", "10.0.0.4", 4)
		b := replicaFrom(armingServer("b", "10.0.0.2", 2), "a", "3306", 1, "Yes")
		c := replicaFrom(armingServer("c", "10.0.0.3", 3), "d", "3306", 4, "Yes")
		e := replicaFrom(armingServer("e", "10.0.0.5", 5), "c", "3306", 3, "Yes")
		f := replicaFrom(armingServer("f", "10.0.0.6", 6), "a", "3306", 0, "No")
		m, conflict := newArmingTestCluster(config.TopoMultiTierSlave, a, b, c, d, e, f).masterFromReplicas()
		if m != nil {
			t.Fatalf("master %s armed while the replicas lead to a and d", m.URL)
		}
		// each server the replicas lead to, with its replicas in their order, for ERR00147 (#2544):
		// e leads to d through c, f's IO thread is stopped and still names a
		want := "a:3306 (replicas b:3306, f:3306), d:3306 (replicas c:3306, e:3306)"
		if got := replicaRootsText(conflict); got != want {
			t.Fatalf("conflict %q, want %q", got, want)
		}
	})
	t.Run("ring", func(t *testing.T) {
		a := replicaFrom(armingServer("a", "10.0.0.1", 1), "b", "3306", 2, "Yes")
		b := replicaFrom(armingServer("b", "10.0.0.2", 2), "a", "3306", 1, "Yes")
		if m, conflict := newArmingTestCluster(config.TopoMultiMaster, a, b).masterFromReplicas(); m != nil || conflict != nil {
			t.Fatalf("master %v conflict %v in a multi-master pair: it keeps its own election", m, conflict)
		}
	})
	t.Run("no replica", func(t *testing.T) {
		a, b := armingServer("a", "10.0.0.1", 1), armingServer("b", "10.0.0.2", 2)
		if m, _ := newArmingTestCluster(config.TopoMasterSlave, a, b).masterFromReplicas(); m != nil {
			t.Fatalf("master %s armed with no replica: a binlog dump thread count is no replica", m.URL)
		}
	})
}

// A replica names its source by server id while connected, else by host and port: as written, as the
// server's resolved address, or once the name is resolved; an id 0 is no id.
func TestReplicaSource(t *testing.T) {
	lookups := stubLookups(t, map[string][]string{"alias.example": {"10.0.0.1"}, "a": {"10.0.0.1"}})
	a := armingServer("a", "10.0.0.1", 1)
	other := armingServer("o", "10.0.0.9", 0)
	cases := []struct {
		name               string
		host, port         string
		sid                uint64
		io                 string
		want               *ServerMonitor
		wantLookupsAtLeast int
	}{
		{"host as written", "a", "3306", 0, "No", a, 0},
		{"resolved address", "10.0.0.1", "3306", 0, "No", a, 0},
		{"bracketed address", "[10.0.0.1]", "3306", 0, "No", a, 0},
		{"server id while connected (a virtual IP)", "vip.example", "3306", 1, "Yes", a, 0},
		{"server id not read while disconnected", "vip.example", "3306", 1, "No", nil, 1},
		{"an alias resolved", "alias.example", "3306", 0, "No", a, 1},
		{"another port", "a", "3307", 0, "No", nil, 1},
		{"an id 0 is no id", "nowhere", "3306", 0, "Yes", nil, 1},
		{"an unknown address", "10.0.0.7", "3306", 0, "No", nil, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			*lookups = 0
			r := replicaFrom(armingServer("r", "10.0.0.5", 5), tc.host, tc.port, tc.sid, tc.io)
			cl := newArmingTestCluster(config.TopoMasterSlave, a, other, r)
			if got := cl.replicaSource(r); got != tc.want {
				t.Fatalf("source %v, want %v", got, tc.want)
			}
			if tc.wantLookupsAtLeast == 0 && *lookups != 0 {
				t.Fatalf("%d name lookups for a source matched as written", *lookups)
			}
		})
	}
	// an unresolvable name costs one lookup, not one per server
	*lookups = 0
	r := replicaFrom(armingServer("r", "10.0.0.5", 5), "unknown.example", "3306", 0, "No")
	servers := []*ServerMonitor{a, other, armingServer("x", "10.0.0.10", 10), armingServer("y", "10.0.0.11", 11), r}
	if got := newArmingTestCluster(config.TopoMasterSlave, servers...).replicaSource(r); got != nil || *lookups != 1 {
		t.Fatalf("unresolvable source: %v after %d lookups, want nil after 1", got, *lookups)
	}
}

// A PostgreSQL standby names its primary by the host and port of its WAL receiver (sender_host, as
// written in primary_conninfo) on its walreceiver channel.
func TestReplicaSourcePostgresStandby(t *testing.T) {
	stubLookups(t, nil)
	p := &ServerMonitor{URL: "db1.c.svc:5432", Host: "db1.c.svc", IP: "10.0.0.1", Port: "5432", ServerID: 11}
	s := &ServerMonitor{URL: "db2.c.svc:5432", Host: "db2.c.svc", IP: "10.0.0.2", Port: "5432", ServerID: 22, IsSlave: true,
		ReplicationSourceName: dbhelper.PostgresStandbyConnectionName}
	s.Replications = ReplicationList{s.newNativeReplication(dbhelper.PostgresStandbyConnectionName, dbhelper.SlaveStatus{
		ConnectionName: ns(dbhelper.PostgresStandbyConnectionName), MasterHost: ns("db1.c.svc"), MasterPort: ns("5432"), SlaveIORunning: ns("Yes")})}
	cl := newArmingTestCluster(config.TopoMasterSlavePgStream, p, s)
	if m, _ := cl.masterFromReplicas(); m != p {
		t.Fatalf("primary %v, want db1", m)
	}
}

// The inference runs for every target but active-passive (armed by rule), Galera and group replication
// (their members elect the master).
func TestArmsMasterFromReplicas(t *testing.T) {
	for target, want := range map[string]bool{
		config.TopoMasterSlave: true, config.TopoColumnstore: true, config.TopoMasterSlavePgStream: true,
		config.TopoMasterSlavePgLog: true, config.TopoMultiTierSlave: true, config.TopoBinlogServer: true,
		config.TopoMultiMaster: true, config.TopoMultiMasterRing: true, config.TopoUnknown: true,
		config.TopoActivePassive: false, config.TopoMultiMasterWsrep: false, config.TopoMultiMasterGrouprep: false,
	} {
		if got := newArmingTestCluster(target).armsMasterFromReplicas(); got != want {
			t.Errorf("target %q: inference %t, want %t", target, got, want)
		}
	}
}

// A server whose check is still running has not read its replication for this pass.
func TestServerCheckInFlight(t *testing.T) {
	a, b := armingServer("a", "", 1), armingServer("b", "", 2)
	cl := newArmingTestCluster(config.TopoMasterSlave, a, b)
	if cl.serverCheckInFlight() {
		t.Fatal("no check running")
	}
	b.monitorPhase.Store(serverPhaseCollect)
	if !cl.serverCheckInFlight() {
		t.Fatal("b's check is running")
	}
}

// The count of a server not armed for it is logged once per change, not at every pass.
func TestHintDumpThreadsWithoutMaster(t *testing.T) {
	a := armingServer("a", "", 1)
	cl := newArmingTestCluster(config.TopoMasterSlave, a)
	a.BinlogDumpThreads = 2
	cl.hintDumpThreadsWithoutMaster(a)
	if a.hintedBinlogDumpThreads != 2 {
		t.Fatalf("hinted %d, want 2", a.hintedBinlogDumpThreads)
	}
	a.BinlogDumpThreads = 3
	cl.hintDumpThreadsWithoutMaster(a)
	if a.hintedBinlogDumpThreads != 3 {
		t.Fatalf("hinted %d, want 3 after a change", a.hintedBinlogDumpThreads)
	}
}

// A server id two servers share names neither of them: the source host does.
func TestReplicaSourceSharedServerID(t *testing.T) {
	stubLookups(t, nil)
	a, b := armingServer("a", "10.0.0.1", 7), armingServer("b", "10.0.0.2", 7)
	r := replicaFrom(armingServer("r", "10.0.0.5", 5), "b", "3306", 7, "Yes")
	if got := newArmingTestCluster(config.TopoMasterSlave, a, b, r).replicaSource(r); got != b {
		t.Fatalf("source %v, want b by its host", got)
	}
}

// A child cluster's server and a replica listed in db-servers-ignored-hosts still prove the master: the
// first arming reads every replica of the cluster, ignored or not, as before (#2677 keeps that rule: a
// master whose only running replicas are ignored is armed after a start).
func TestMasterFromReplicasIgnoredReplicas(t *testing.T) {
	stubLookups(t, nil)
	t.Run("a child cluster's server", func(t *testing.T) {
		a := armingServer("a", "10.0.0.1", 1)
		c := replicaFrom(armingServer("c", "10.0.0.3", 3), "a", "3306", 1, "Yes")
		c.SourceClusterName, c.Ignored = "child", true
		if m, conflict := newArmingTestCluster(config.TopoMasterSlave, a, c).masterFromReplicas(); m != a || conflict != nil {
			t.Fatalf("master %v conflict %v, want a, proved by the child's server", m, conflict)
		}
	})
	t.Run("an ignored replica", func(t *testing.T) {
		a := armingServer("a", "10.0.0.1", 1)
		b := replicaFrom(armingServer("b", "10.0.0.2", 2), "a", "3306", 1, "Yes")
		b.Ignored = true
		if m, conflict := newArmingTestCluster(config.TopoMasterSlave, a, b).masterFromReplicas(); m != a || conflict != nil {
			t.Fatalf("master %v conflict %v, want a, proved by its only replica, ignored for the election", m, conflict)
		}
	})
}

// The server the replicas lead to is armed when it answers and kept as the failed master when it is
// down: never set Master while its checks fail, its state and previous state as the detection set them
// (#2677). A short failure (fewer than failover-falsepositive-ping-counter) arms it as before, and so
// does a count left from before a check that answered.
func TestSetMasterFromReplicas(t *testing.T) {
	cases := []struct {
		name      string
		state     string
		failCount int
		lastCheck int32
		maxFail   int // failover-falsepositive-ping-counter; 0 counts as 1 (DatabaseDown)
		armed     bool
	}{
		{"answers (a start: Suspect, no failure)", stateSuspect, 0, serverCheckRead, 5, true},
		{"a short failure, under the count", stateSuspect, 2, serverCheckFailed, 5, true},
		{"a count left from before, its last check answered", stateSuspect, 5, serverCheckRead, 5, true},
		{"Failed", stateFailed, 7, serverCheckFailed, 5, false},
		{"authentication refused", stateErrorAuth, 0, serverCheckRead, 5, false},
		{"its checks failing past the count, its state still Suspect", stateSuspect, 5, serverCheckFailed, 5, false},
		{"count 0 read as 1: one failure past it", stateSuspect, 1, serverCheckFailed, 0, false},
		{"count 0 read as 1: no failure counted yet", stateSuspect, 0, serverCheckFailed, 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := armingServer("a", "10.0.0.1", 1)
			a.State, a.PrevState, a.FailCount = tc.state, tc.state, tc.failCount
			a.lastCheck.Store(tc.lastCheck)
			b := replicaFrom(armingServer("b", "10.0.0.2", 2), "a", "3306", 1, "Yes")
			b.HaveNoMasterOnStart = true
			cl := newArmingTestCluster(config.TopoMasterSlave, a, b)
			cl.Conf.MaxFail = tc.maxFail
			cl.setMasterFromReplicas(a)
			if cl.master != a {
				t.Fatalf("master %v, want a", cl.master)
			}
			if tc.armed {
				if a.State != stateMaster || cl.MasterChangeTs == 0 || b.HaveNoMasterOnStart {
					t.Fatalf("state %s, master change %d, b's start guard %t: want a armed Master", a.State, cl.MasterChangeTs, b.HaveNoMasterOnStart)
				}
				return
			}
			if a.State != tc.state || a.PrevState != tc.state {
				t.Fatalf("state %s, previous %s: want %s kept, never Master while its checks fail", a.State, a.PrevState, tc.state)
			}
			if cl.MasterChangeTs != 0 || !b.HaveNoMasterOnStart {
				t.Fatalf("master change %d, b's start guard %t: a failed master is no promotion", cl.MasterChangeTs, b.HaveNoMasterOnStart)
			}
		})
	}
}

// #2677: the master and the cluster's own replicas down, a child cluster's server still replicating from
// the master. TopologyClusterDown finds no live replica (aliveSlaves leaves the child out) and drops the
// master; the inference finds it again through the child's link and keeps it Failed, so the failover and
// ERR00002 see a failed master. Before, it was set Master at every pass and no failure was seen.
func TestDeadMasterKeptFailedThroughChildReplica(t *testing.T) {
	stubLookups(t, nil)
	a := armingServer("a", "10.0.0.1", 1)
	a.State, a.PrevState, a.FailCount = stateFailed, stateFailed, 30
	a.lastCheck.Store(serverCheckFailed)
	// its own replica is down: the discovery leaves a failed server out of the replicas
	b := armingServer("b", "10.0.0.2", 2)
	b.State, b.PrevState = stateFailed, stateFailed
	// the child's IO thread no longer connects: its source is read from the host it is set to
	c := replicaFrom(armingServer("c", "10.0.0.3", 3), "a", "3306", 1, "Connecting")
	c.SourceClusterName, c.Ignored = "child", true
	cl := newArmingTestCluster(config.TopoMasterSlave, a, b, c)
	cl.Conf.MaxFail = 5
	if alive := cl.aliveSlaves(); len(alive) != 0 {
		t.Fatalf("live replicas %v: the child's server is not one of the cluster's", alive)
	}
	m, conflict := cl.masterFromReplicas()
	if m != a || conflict != nil {
		t.Fatalf("inference %v conflict %v, want a through the child's link", m, conflict)
	}
	cl.setMasterFromReplicas(m)
	if cl.GetMaster() != a || a.State != stateFailed || a.PrevState != stateFailed {
		t.Fatalf("master %v state %s previous %s: want a kept as the failed master", cl.GetMaster(), a.State, a.PrevState)
	}
	if !cl.isMasterFailed() {
		t.Fatal("the failover check does not see the failed master")
	}
}
