package cluster

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/monitors/rdbms"
	"github.com/signal18/replication-manager/utils/state"
)

// A full Galera start bootstraps the master still known, else lastmaster (memory, then
// clusterstate.json), else the first node; never none.
func TestGaleraBootstrapNode(t *testing.T) {
	dir := t.TempDir()
	db1, db2, db3 := &ServerMonitor{URL: "db1:3306", Host: "db1", Port: "3306", State: stateFailed}, &ServerMonitor{URL: "db2:3306", Host: "db2", Port: "3306", State: stateFailed}, &ServerMonitor{URL: "db3:3306", Host: "db3", Port: "3306", State: stateFailed}
	c := &Cluster{Name: "g", WorkingDir: dir, Conf: &config.Config{TopologyTarget: config.TopoMultiMasterWsrep}, Servers: []*ServerMonitor{db1, db2, db3}, StateMachine: new(state.StateMachine)}
	c.StateMachine.Init()
	for _, s := range c.Servers {
		s.ClusterGroup = c
	}
	// no master ever seen: the first declared server bootstraps, and only it (#2191)
	if !c.isGaleraBootstrapNode(db1) || c.isGaleraBootstrapNode(db2) || c.isGaleraBootstrapNode(db3) {
		t.Fatal("no master known: the first declared server bootstraps, the others wait")
	}
	// lastmaster saved by an earlier replication-manager
	b, _ := json.Marshal(ClusterState{LastMaster: "db3:3306"})
	os.WriteFile(dir+"/clusterstate.json", b, 0644)
	if c.isGaleraBootstrapNode(db1) || !c.isGaleraBootstrapNode(db3) {
		t.Fatal("the saved lastMaster bootstraps, the others wait")
	}
	// lastmaster in memory wins over the file
	c.lastmaster = db2
	if !c.isGaleraBootstrapNode(db2) || c.isGaleraBootstrapNode(db3) {
		t.Fatal("lastmaster in memory bootstraps")
	}
	// a failed vmaster that left first does not take it from the last node seen (#2350)
	c.vmaster = db1
	if !c.isGaleraBootstrapNode(db2) || c.isGaleraBootstrapNode(db1) {
		t.Fatal("lastmaster bootstraps, not a remembered failed vmaster")
	}
	// no lastmaster at all: a remembered (failed) vmaster bootstraps, it used to block every node
	c.lastmaster = nil
	os.Remove(dir + "/clusterstate.json")
	if !c.isGaleraBootstrapNode(db1) || c.isGaleraBootstrapNode(db2) {
		t.Fatal("the master still known bootstraps")
	}
	// not Galera: never
	c.Conf.TopologyTarget = config.TopoMasterSlave
	if c.isGaleraBootstrapNode(db1) {
		t.Fatal("not Galera: no bootstrap")
	}
}

// #2350: nodes lost within the master's failure retries leave the first one stopped as master.
// The bootstrap node is the last one seen, the only one Galera lets bootstrap.
func TestGaleraLastNodeSeenBootstraps(t *testing.T) {
	newCluster := func(target string) (*Cluster, *ServerMonitor, *ServerMonitor, *ServerMonitor) {
		db1, db2, db3 := &ServerMonitor{URL: "db1:3306", Host: "db1", Port: "3306", State: stateFailed}, &ServerMonitor{URL: "db2:3306", Host: "db2", Port: "3306", State: stateWsrep}, &ServerMonitor{URL: "db3:3306", Host: "db3", Port: "3306", State: stateWsrep}
		c := &Cluster{Name: "g", WorkingDir: t.TempDir(), Conf: &config.Config{TopologyTarget: target}, Servers: []*ServerMonitor{db1, db2, db3}, StateMachine: new(state.StateMachine)}
		c.StateMachine.Init()
		c.StateMachine.Discovered = true
		for _, s := range c.Servers {
			s.ClusterGroup = c
		}
		c.master, c.vmaster = db1, db1
		c.slaves = []*ServerMonitor{db2, db3}
		return c, db1, db2, db3
	}

	// the master stops first, then db2, then db3: db3 is the last one seen
	c, db1, db2, db3 := newCluster(config.TopoMultiMasterWsrep)
	if c.TopologyClusterDown() || c.lastmaster != nil {
		t.Fatal("two nodes still up: the cluster is not down, no last node yet")
	}
	db2.State = stateFailed
	db3.State = stateSuspect
	if c.TopologyClusterDown() || c.lastmaster != db3 {
		t.Fatal("db3 is the only node left, even suspected: it is the last one seen")
	}
	db3.State = stateFailed
	if !c.TopologyClusterDown() || c.lastmaster != db3 || c.master != nil {
		t.Fatal("cluster down: lastmaster stays on db3, the failed master does not overwrite it")
	}
	if !c.isGaleraBootstrapNode(db3) || c.isGaleraBootstrapNode(db1) || c.isGaleraBootstrapNode(db2) {
		t.Fatal("db3 bootstraps, not the stale vmaster db1")
	}
	if c.StateMachine.CurState.Search("WARN0317") {
		t.Fatal("the last node is known: no WARN0317")
	}

	// the master goes last: it is the last one seen
	c, db1, db2, db3 = newCluster(config.TopoMultiMasterWsrep)
	db1.State, db2.State, db3.State = stateWsrep, stateFailed, stateFailed
	if c.TopologyClusterDown() {
		t.Fatal("the master is up: the cluster is not down")
	}
	db1.State = stateFailed
	if !c.TopologyClusterDown() || c.lastmaster != db1 {
		t.Fatal("the master left last: it is lastmaster")
	}

	// a survivor of a partial outage is not reused once the master is healthy again
	c, db1, db2, db3 = newCluster(config.TopoMultiMasterWsrep)
	db2.State = stateFailed
	c.TopologyClusterDown()
	if c.lastmaster != db3 {
		t.Fatal("db3 is the survivor")
	}
	db1.State, db2.State = stateWsrep, stateWsrep
	if c.TopologyClusterDown() || c.lastmaster != nil {
		t.Fatal("master healthy: the survivor of the partial outage is forgotten")
	}

	// several nodes left in the same tick: unknown, the master stays the choice, and a state says so
	c, db1, db2, db3 = newCluster(config.TopoMultiMasterWsrep)
	c.TopologyClusterDown()
	db2.State, db3.State = stateFailed, stateFailed
	if !c.TopologyClusterDown() || c.lastmaster != db1 {
		t.Fatal("no survivor recorded: the master stays the choice")
	}
	if !c.StateMachine.CurState.Search("WARN0317") {
		t.Fatal("the last node is unknown: WARN0317")
	}

	// not Galera: lastmaster is the master, whatever survived
	c, db1, db2, db3 = newCluster(config.TopoMasterSlave)
	db2.State = stateFailed
	c.TopologyClusterDown()
	if c.lastmaster != nil {
		t.Fatal("master-slave: no last node tracking")
	}
	db3.State = stateFailed
	if !c.TopologyClusterDown() || c.lastmaster != db1 {
		t.Fatal("master-slave: lastmaster is the master")
	}
}

// The empty member list (a new cluster) goes to the bootstrap node only: a list emptied for
// every node rendered while all were down bootstrapped two of them, a split cluster (#2191).
func TestGaleraGCommOnlyBootstrapNodeEmpty(t *testing.T) {
	dir := t.TempDir()
	db1, db2, db3 := &ServerMonitor{URL: "db1:3306", Host: "db1", Port: "3306", State: stateFailed}, &ServerMonitor{URL: "db2:3306", Host: "db2", Port: "3306", State: stateFailed}, &ServerMonitor{URL: "db3:3306", Host: "db3", Port: "3306", State: stateFailed}
	c := &Cluster{Name: "g", WorkingDir: dir, Conf: &config.Config{TopologyTarget: config.TopoMultiMasterWsrep, MultiMasterWsrep: true, MultiMasterWsrepPort: 4567}, Servers: []*ServerMonitor{db1, db2, db3}, StateMachine: new(state.StateMachine)}
	c.StateMachine.Init()
	for _, s := range c.Servers {
		s.ClusterGroup = c
	}
	// all down, the last master was db3: only db3 bootstraps, db1 waits for it
	c.lastmaster = db3
	if got := c.GetGComm(db3); got != "" {
		t.Fatalf("bootstrap node db3: gcomm %q, want empty", got)
	}
	for _, s := range []*ServerMonitor{db1, db2} {
		if got := c.GetGComm(s); got == "" || !strings.Contains(got, "db3:4567") {
			t.Fatalf("%s: gcomm %q, want the full member list", s.URL, got)
		}
	}
	// a proxy never bootstraps
	if c.GetGComm(nil) == "" {
		t.Fatal("proxy: empty gcomm")
	}
	// the cluster is up: nobody bootstraps
	db3.State = stateMaster
	c.master = db3
	if c.GetGComm(db3) == "" {
		t.Fatal("cluster up: db3 must join, not bootstrap")
	}
}

// Nodes in different Galera clusters open ERR00083, an error, whatever the master. Only two
// Primary components are compared: a node not read yet (no UUID), joining or in SST (not
// Primary, or the all-zero UUID) is not a split (#2191).
func TestGaleraSplitReported(t *testing.T) {
	uuidA, uuidB := "6f453265-d144-11f1-ae3b-defce0f46df1", "97eeb82b-d144-11f1-abc0-3357161f1a1d"
	zero := "00000000-0000-0000-0000-000000000000"
	node := func(name, uuid string) *ServerMonitor {
		st := config.NewStringsMap()
		// "uuid/NON-PRIMARY": a node outside the Primary component
		status := "PRIMARY"
		if i := strings.Index(uuid, "/"); i >= 0 {
			uuid, status = uuid[:i], uuid[i+1:]
		}
		if uuid != "" {
			st.Set("WSREP_CLUSTER_STATE_UUID", uuid)
		}
		st.Set("WSREP_CLUSTER_STATUS", status)
		return &ServerMonitor{Observation: rdbms.Observation{Status: st}, URL: name + ":3306", Host: name, Port: "3306", State: stateWsrep}
	}
	cases := []struct {
		name  string
		uuids []string
		split bool
	}{
		{"one cluster", []string{uuidA, uuidA, uuidA}, false},
		{"split", []string{uuidA, uuidA, uuidB}, true},
		{"a node not read yet", []string{uuidA, uuidA, ""}, false},
		{"a joiner with the zero UUID", []string{uuidA, uuidA, zero}, false},
		{"a node not in the Primary component", []string{uuidA, uuidA, uuidB + "/NON-PRIMARY"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := &Cluster{Name: "g", Conf: &config.Config{TopologyTarget: config.TopoMultiMasterWsrep}, StateMachine: new(state.StateMachine)}
			c.StateMachine.Init()
			c.Topology = config.TopoMultiMasterWsrep
			for i, u := range tc.uuids {
				s := node(fmt.Sprintf("db%d", i+1), u)
				s.ClusterGroup = c
				c.Servers = append(c.Servers, s)
			}
			if same := c.IsSameWsrepUUID(); same == tc.split {
				t.Fatalf("IsSameWsrepUUID = %v, split %v", same, tc.split)
			}
			open := false
			for _, s := range c.Servers {
				open = open || c.StateMachine.IsInState(state.BuildStateKey("ERR00083", s.URL))
			}
			if open != tc.split {
				t.Fatalf("ERR00083 open = %v, want %v", open, tc.split)
			}
		})
	}
}

// A full provision starts the bootstrap node first: a joiner started before it waits for
// a Primary component that does not exist yet and aborts (#2191).
func TestGaleraProvisionOrder(t *testing.T) {
	db1, db2, db3 := &ServerMonitor{URL: "db1:3306", Host: "db1", Port: "3306", State: stateFailed}, &ServerMonitor{URL: "db2:3306", Host: "db2", Port: "3306", State: stateFailed}, &ServerMonitor{URL: "db3:3306", Host: "db3", Port: "3306", State: stateFailed}
	c := &Cluster{Name: "g", WorkingDir: t.TempDir(), Conf: &config.Config{TopologyTarget: config.TopoMultiMasterWsrep}, Servers: []*ServerMonitor{db1, db2, db3}, StateMachine: new(state.StateMachine)}
	c.StateMachine.Init()
	for _, s := range c.Servers {
		s.ClusterGroup = c
	}
	urls := func(l []*ServerMonitor) (u []string) {
		for _, s := range l {
			u = append(u, s.URL)
		}
		return u
	}
	c.lastmaster = db3
	if got := strings.Join(urls(c.galeraProvisionOrder()), ","); got != "db3:3306,db1:3306,db2:3306" {
		t.Fatalf("order %s, want the bootstrap node db3 first", got)
	}
	c.lastmaster = nil
	if got := strings.Join(urls(c.galeraProvisionOrder()), ","); got != "db1:3306,db2:3306,db3:3306" {
		t.Fatalf("order %s, want the declared order", got)
	}
	c.Conf.TopologyTarget = config.TopoMasterSlave
	c.lastmaster = db3
	if got := strings.Join(urls(c.galeraProvisionOrder()), ","); got != "db1:3306,db2:3306,db3:3306" {
		t.Fatalf("not Galera: order %s, want the declared order", got)
	}
}

// The bootstrap node chosen when a full provision starts is kept until it ends: a master set
// by the discovery meanwhile must not make the node started first and the node rendered with
// the empty member list differ (#2191).
func TestGaleraBootstrapPinnedDuringProvision(t *testing.T) {
	db1, db2, db3 := &ServerMonitor{URL: "db1:3306", Host: "db1", Port: "3306", State: stateFailed}, &ServerMonitor{URL: "db2:3306", Host: "db2", Port: "3306", State: stateFailed}, &ServerMonitor{URL: "db3:3306", Host: "db3", Port: "3306", State: stateFailed}
	c := &Cluster{Name: "g", WorkingDir: t.TempDir(), Conf: &config.Config{TopologyTarget: config.TopoMultiMasterWsrep, MultiMasterWsrep: true, MultiMasterWsrepPort: 4567}, Servers: []*ServerMonitor{db1, db2, db3}, StateMachine: new(state.StateMachine)}
	c.StateMachine.Init()
	for _, s := range c.Servers {
		s.ClusterGroup = c
	}
	c.lastmaster = db3
	release := c.pinGaleraBootstrap()
	// the discovery picks the first failed node as master (ERR00012 path)
	c.master = db1
	if c.GetGComm(db1) == "" || c.GetGComm(db3) != "" || !c.isGaleraBootstrapNode(db3) {
		t.Fatal("during the provision the pinned node db3 bootstraps, db1 joins")
	}
	release()
	if c.galeraProvisionBootstrap.Load() != nil {
		t.Fatal("the provision ended: the pin is released")
	}
	if !c.isGaleraBootstrapNode(db3) {
		t.Fatal("after the provision the rule applies again: the last node seen")
	}
	c.lastmaster = nil
	if !c.isGaleraBootstrapNode(db1) || c.isGaleraBootstrapNode(db3) {
		t.Fatal("after the provision the rule applies again: no last node seen, the master")
	}
	// the cluster up at the start of a provision: nothing pinned
	db1.State = stateMaster
	release = c.pinGaleraBootstrap()
	defer release()
	if c.galeraProvisionBootstrap.Load() != nil {
		t.Fatal("cluster up: no bootstrap node pinned")
	}
}

// After a switchover the new master is kept (VMasterFailover); when the whole cluster then
// goes down it is saved as lastmaster and bootstraps, not the old master (#2191).
func TestGaleraBootstrapAfterSwitchoverThenTotalLoss(t *testing.T) {
	db1, db2, db3 := &ServerMonitor{URL: "db1:3306", Host: "db1", Port: "3306", State: stateFailed}, &ServerMonitor{URL: "db2:3306", Host: "db2", Port: "3306", State: stateFailed}, &ServerMonitor{URL: "db3:3306", Host: "db3", Port: "3306", State: stateFailed}
	c := &Cluster{Name: "g", WorkingDir: t.TempDir(), Conf: &config.Config{TopologyTarget: config.TopoMultiMasterWsrep}, Servers: []*ServerMonitor{db1, db2, db3}, StateMachine: new(state.StateMachine)}
	c.StateMachine.Init()
	c.StateMachine.Discovered = true
	for _, s := range c.Servers {
		s.ClusterGroup = c
	}
	// switched db1 -> db2: master and vmaster are db2, the others are its slaves
	c.master, c.vmaster = db2, db2
	c.slaves = []*ServerMonitor{db1, db3}
	if !c.TopologyClusterDown() {
		t.Fatal("every node failed: the cluster is down")
	}
	if c.lastmaster != db2 {
		t.Fatalf("lastmaster %v, want the new master db2", c.lastmaster)
	}
	if !c.isGaleraBootstrapNode(db2) || c.isGaleraBootstrapNode(db1) {
		t.Fatal("the new master db2 bootstraps, not the old one")
	}
}
