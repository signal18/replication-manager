// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"errors"
	"github.com/signal18/replication-manager/plugins/orchestrators"
	"testing"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
)

// newGaleraAfterUnprovision is a 3-node Galera cluster as the monitor sees it right after an
// unprovision that removed its services, before its failure counters declared the nodes failed:
// every node Suspect, db1 a Suspect virtual master, db2 and db3 among the replicas (their last
// wsrep status said Primary). TopologyClusterDown answers "not down".
func newGaleraAfterUnprovision(t *testing.T) (*Cluster, []*ServerMonitor) {
	t.Helper()
	var servers []*ServerMonitor
	for _, h := range []string{"db1", "db2", "db3"} {
		servers = append(servers, &ServerMonitor{URL: h + ":3306", Host: h, Port: "3306", State: stateSuspect, IsWsrepPrimary: true})
	}
	c := &Cluster{Name: "g", WorkingDir: t.TempDir(), Conf: &config.Config{TopologyTarget: config.TopoMultiMasterWsrep, MultiMasterWsrep: true, MultiMasterWsrepPort: 4567},
		Servers: servers, StateMachine: new(state.StateMachine)}
	c.StateMachine.Init()
	for _, s := range servers {
		s.ClusterGroup = c
	}
	c.vmaster = servers[0]
	c.slaves = serverList{servers[1], servers[2]}
	return c, servers
}

// bootstrapNodes are the nodes a render bootstraps: the start option (isGaleraBootstrapNode) and
// the empty member list (GetGComm) must name the same ones.
func bootstrapNodes(t *testing.T, c *Cluster, servers []*ServerMonitor) []*ServerMonitor {
	t.Helper()
	var boot []*ServerMonitor
	for _, s := range servers {
		option, emptyList := c.isGaleraBootstrapNode(s), c.GetGComm(s) == ""
		if option != emptyList {
			t.Fatalf("%s: start option %t, empty member list %t: the two renders disagree (#2191)", s.URL, option, emptyList)
		}
		if option {
			boot = append(boot, s)
		}
	}
	return boot
}

// #2643: a full provision right after an unprovision that removed every database service, with
// no node answering, bootstraps exactly one node, as for a cluster entirely down, and keeps it
// for every render of the provision. Without the unprovision's answer, the monitor's view
// decides, as before: no node.
func TestGaleraProvisionAfterUnprovisionBootstrapsOne(t *testing.T) {
	c, servers := newGaleraAfterUnprovision(t)
	if c.TopologyClusterDown() {
		t.Fatal("setup: the monitor's view must be 'not down' (Suspect nodes, failure counters not spent)")
	}

	// the monitor's view alone: no bootstrap node, every node waits for a Primary component (the bug)
	release := c.pinGaleraBootstrap()
	if c.galeraProvisionBootstrap.Load() != nil || len(bootstrapNodes(t, c, servers)) != 0 {
		t.Fatal("services not known removed: the monitor's view decides, no node pinned")
	}
	release()

	// the last unprovision removed every service: one node, pinned, first in the order
	c.dbServicesRemoved.Store(true)
	release = c.pinGaleraBootstrap()
	boot := bootstrapNodes(t, c, servers)
	if len(boot) != 1 {
		t.Fatalf("%d bootstrap nodes, want exactly one", len(boot))
	}
	if order := c.galeraProvisionOrder(); order[0].URL != boot[0].URL {
		t.Fatalf("the provision starts %s first, want the bootstrap node %s", order[0].URL, boot[0].URL)
	}
	// the monitor's view changes during the provision (the bootstrap node answers, the discovery
	// sets a master): the decision of the provision holds, one node
	boot[0].State = stateWsrep
	c.master = servers[2]
	if again := bootstrapNodes(t, c, servers); len(again) != 1 || again[0].URL != boot[0].URL {
		t.Fatalf("during the provision the bootstrap node changed or multiplied: %v", again)
	}
	release()
	// the provision ended: the live rule again, and the cluster is up
	if len(bootstrapNodes(t, c, servers)) != 0 {
		t.Fatal("after the provision, with a node up, no node bootstraps")
	}
}

// dbServicesGone is the orchestrator's answer and what is observed: a node that answers, in any
// state but Failed or Suspect, wins over the unprovision's answer.
func TestGaleraDBServicesGone(t *testing.T) {
	c, servers := newGaleraAfterUnprovision(t)
	if c.dbServicesGone() {
		t.Fatal("no unprovision answer: not gone")
	}
	c.dbServicesRemoved.Store(true)
	if !c.dbServicesGone() {
		t.Fatal("every service removed, every node Suspect: gone")
	}
	servers[1].State = stateFailed
	if !c.dbServicesGone() {
		t.Fatal("every service removed, nodes Failed or Suspect: gone")
	}
	for _, st := range []string{stateErrorAuth, stateWsrep, stateMaster, stateSlave, stateUnconn} {
		servers[2].State = st
		if c.dbServicesGone() {
			t.Fatalf("a node %s answers: not gone", st)
		}
	}
	servers[2].State = stateSuspect
	// a child's server monitored here is its own cluster's: it does not count
	child := &ServerMonitor{URL: "child1:3306", Host: "child1", Port: "3306", State: stateWsrep, SourceClusterName: "child", ClusterGroup: c}
	c.Servers = append(c.Servers, child)
	if !c.dbServicesGone() {
		t.Fatal("a child's server answering: this cluster's services are still gone")
	}
}

// unprovisionOrchestrator answers every database removal with err.
type unprovisionOrchestrator struct {
	*recordingOrchestrator
	err error
}

func (o *unprovisionOrchestrator) Unprovision(d ServiceDescription) error {
	if d.Kind != orchestrators.KindDatabase {
		return o.recordingOrchestrator.Unprovision(d)
	}
	o.record("UnprovisionDatabaseService")
	return o.err
}

// The unprovision records the orchestrator's answer: every database service removed or not found
// sets it, a removal that failed (a service that may still run) does not; any provisioning of a
// database clears it.
func TestUnprovisionRecordsDBServicesRemoved(t *testing.T) {
	notFound := errors.New("status code: 404, object not found")
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"removed", nil, true},
		{"not found", notFound, true},
		{"removal failed", errors.New("connection refused"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cl, _, _ := newDispatchTestCluster(t, config.ConstOrchestratorOpenSVC)
			cl.Conf.MonitoringTicker = 1
			cl.Conf.MonitorWaitRetry = 1
			orch := &unprovisionOrchestrator{recordingOrchestrator: newRecordingOrchestrator(config.ConstOrchestratorOpenSVC), err: tc.err}
			orch.unsupportedOrchestrator.orch = orch
			cl.Orchestrators = map[string]Orchestrator{config.ConstOrchestratorOpenSVC: orch}
			cl.dbServicesRemoved.Store(!tc.want)
			cl.Unprovision()
			if got := cl.dbServicesRemoved.Load(); got != tc.want {
				t.Fatalf("dbServicesRemoved = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestProvisioningClearsDBServicesRemoved(t *testing.T) {
	cl, server, _ := newDispatchTestCluster(t, config.ConstOrchestratorOpenSVC)
	cl.dbServicesRemoved.Store(true)
	if err := cl.InitDatabaseService(server); err != nil {
		t.Fatalf("InitDatabaseService: %v", err)
	}
	if cl.dbServicesRemoved.Load() {
		t.Fatal("a database provisioned alone: a full provision after it must not bootstrap beside it")
	}
	cl.dbServicesRemoved.Store(true)
	cl.Conf.MonitoringTicker = 1
	cl.Conf.MonitorWaitRetry = 1
	cl.ProvisionServices() // the database never answers here: the provisioning stops, the answer is spent anyway
	if cl.dbServicesRemoved.Load() {
		t.Fatal("a full provision ran: the unprovision's answer no longer holds")
	}
}
