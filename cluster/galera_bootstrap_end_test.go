// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"errors"
	"github.com/signal18/replication-manager/plugins/orchestrators"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/config"
	osvcbackend "github.com/signal18/replication-manager/plugins/orchestrators/opensvc"
	"github.com/signal18/replication-manager/utils/state"
	"github.com/sirupsen/logrus"
)

// bootstrapOptionOrchestrator records, besides the database lifecycle, the servers whose
// bootstrap option a provisioning asks the orchestrator to remove.
type bootstrapOptionOrchestrator struct {
	*recordingOrchestrator
}

func (o *bootstrapOptionOrchestrator) Refresh(d ServiceDescription, how Refresh) error {
	if d.Kind == orchestrators.KindDatabase && how.Scope == refreshBootstrapOption {
		return o.record("RemoveDatabaseBootstrapOption " + d.URL)
	}
	return o.recordingOrchestrator.Refresh(d, how)
}

// galeraEndTestCluster is a Galera cluster of three servers, all failed (the cluster entirely
// down, as at the start of a full provision), on an orchestrator that records what it is asked.
// The budget of the provisioning steps is one round: a condition not met ends the wait at once.
func galeraEndTestCluster(t *testing.T) (*Cluster, []*ServerMonitor, *bootstrapOptionOrchestrator) {
	t.Helper()
	logger := logrus.New()
	logger.SetOutput(io.Discard)
	cl := &Cluster{
		Name:       "g",
		WorkingDir: t.TempDir(),
		Conf: &config.Config{ProvOrchestrator: "galeratest", TopologyTarget: config.TopoMultiMasterWsrep, MultiMasterWsrep: true,
			MultiMasterWsrepPort: 4567, MonitoringTicker: 1, MonitorWaitRetry: 1, WorkingDir: t.TempDir()},
		StateMachine: &state.StateMachine{},
		Logrus:       logger,
	}
	cl.StateMachine.Init()
	orch := &bootstrapOptionOrchestrator{newRecordingOrchestrator("galeratest")}
	cl.Orchestrators = map[string]Orchestrator{"galeratest": orch}
	var servers []*ServerMonitor
	for _, h := range []string{"db1", "db2", "db3"} {
		servers = append(servers, &ServerMonitor{URL: h + ":3306", Host: h, Port: "3306", State: stateFailed, ClusterGroup: cl, Datadir: t.TempDir()})
	}
	cl.Servers = servers
	return cl, servers, orch
}

// galeraAnswers makes each node answer readGaleraMembership with what the map says; a node absent from
// the map does not answer. It returns the number of reads.
func galeraAnswers(t *testing.T, answers map[string]galeraMembership) *int {
	t.Helper()
	saved := readGaleraMembership
	t.Cleanup(func() { readGaleraMembership = saved })
	reads := new(int)
	readGaleraMembership = func(s *ServerMonitor) (galeraMembership, error) {
		*reads++
		if n, ok := answers[s.URL]; ok {
			return n, nil
		}
		return galeraMembership{}, errors.New("dial tcp " + s.URL + ": connect: connection refused")
	}
	return reads
}

const galeraTestUUID = "5A1F3C2E-8D4B-11F0-9C1D-0242AC110002"

var galeraSyncedNode = galeraMembership{primary: true, synced: true, uuid: galeraTestUUID}

func removedOptions(o *bootstrapOptionOrchestrator) []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	var out []string
	for _, c := range o.calls {
		if strings.HasPrefix(c, "RemoveDatabaseBootstrapOption ") {
			out = append(out, strings.TrimPrefix(c, "RemoveDatabaseBootstrapOption "))
		}
	}
	return out
}

// #2636: the bootstrap is over when the node is Synced in a Primary component that another Synced
// node of the cluster shares; then every Synced node of it is listed, the node first.
func TestGaleraUp(t *testing.T) {
	joiner := galeraMembership{primary: true, synced: false, uuid: galeraTestUUID}
	other := galeraMembership{primary: true, synced: true, uuid: "9B2E7A10-8D4B-11F0-9C1D-0242AC110003"}
	zero := galeraMembership{primary: true, synced: true, uuid: "00000000-0000-0000-0000-000000000000"}
	nonPrimary := galeraMembership{primary: false, synced: false, uuid: galeraTestUUID}
	cases := []struct {
		name    string
		answers map[string]galeraMembership
		want    string // members, comma separated; "" when not up
		why     string // a part of the reason when not up
	}{
		{"every node Synced", map[string]galeraMembership{"db1:3306": galeraSyncedNode, "db2:3306": galeraSyncedNode, "db3:3306": galeraSyncedNode}, "db1:3306,db2:3306,db3:3306", ""},
		{"one other node Synced, one down", map[string]galeraMembership{"db1:3306": galeraSyncedNode, "db2:3306": galeraSyncedNode}, "db1:3306,db2:3306", ""},
		{"alone: the node is the whole cluster", map[string]galeraMembership{"db1:3306": galeraSyncedNode}, "", "no other node"},
		{"the other nodes still in their state transfer", map[string]galeraMembership{"db1:3306": galeraSyncedNode, "db2:3306": joiner, "db3:3306": joiner}, "", "no other node"},
		{"a split: the other node in another cluster", map[string]galeraMembership{"db1:3306": galeraSyncedNode, "db2:3306": other}, "", "no other node"},
		{"the node not in a Primary component", map[string]galeraMembership{"db1:3306": nonPrimary, "db2:3306": galeraSyncedNode}, "", "not Synced in a Primary component"},
		{"the node reports no real cluster", map[string]galeraMembership{"db1:3306": zero, "db2:3306": zero}, "", "not Synced in a Primary component"},
		{"the node does not answer", map[string]galeraMembership{"db2:3306": galeraSyncedNode, "db3:3306": galeraSyncedNode}, "", "does not answer"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cl, servers, _ := galeraEndTestCluster(t)
			galeraAnswers(t, c.answers)
			members, why := cl.galeraUp(servers[0], cl.ownServers(), cl.newGaleraReader())
			var got []string
			for _, s := range members {
				got = append(got, s.URL)
			}
			if strings.Join(got, ",") != c.want {
				t.Fatalf("members %v, want %q (why %q)", got, c.want, why)
			}
			if c.want == "" && !strings.Contains(why, c.why) {
				t.Fatalf("why %q, want it to say %q", why, c.why)
			}
		})
	}
}

// #2636: at the end of a full provision, once the cluster runs, the pin is released and the
// bootstrap option is removed through the orchestrator from each Synced node, the bootstrapped
// node first.
func TestEndGaleraBootstrapRemovesOptionOnceUp(t *testing.T) {
	cl, _, orch := galeraEndTestCluster(t)
	galeraAnswers(t, map[string]galeraMembership{"db1:3306": galeraSyncedNode, "db2:3306": galeraSyncedNode, "db3:3306": galeraSyncedNode})
	release := cl.pinGaleraBootstrap()
	defer release()
	boot := cl.galeraPinnedBootstrapNode()
	if boot == nil || boot.URL != "db1:3306" {
		t.Fatalf("pinned bootstrap node %v, want db1:3306 (the first declared server, no master ever seen)", boot)
	}
	cl.endGaleraBootstrap(boot)
	if got := strings.Join(removedOptions(orch), ","); got != "db1:3306,db2:3306,db3:3306" {
		t.Fatalf("bootstrap option removed from %q, want every Synced node, the bootstrapped one first", got)
	}
	if cl.galeraProvisionBootstrap.Load() != nil {
		t.Fatal("the bootstrap is over: the pin must be released")
	}
}

// #2636: a node alone, or with joiners still in their state transfer, keeps its option: its next
// start must bootstrap. The pin stays for the provision to release, no orchestrator call.
func TestEndGaleraBootstrapKeepsOptionWhileNotUp(t *testing.T) {
	for name, answers := range map[string]map[string]galeraMembership{
		"alone":   {"db1:3306": galeraSyncedNode},
		"joiners": {"db1:3306": galeraSyncedNode, "db2:3306": {primary: true, uuid: galeraTestUUID}},
		"down":    {},
	} {
		t.Run(name, func(t *testing.T) {
			cl, _, orch := galeraEndTestCluster(t)
			galeraAnswers(t, answers)
			release := cl.pinGaleraBootstrap()
			defer release()
			cl.endGaleraBootstrap(cl.galeraPinnedBootstrapNode())
			if got := removedOptions(orch); len(got) != 0 {
				t.Fatalf("bootstrap option removed from %v while the cluster is not up", got)
			}
			if cl.galeraProvisionBootstrap.Load() == nil {
				t.Fatal("the bootstrap is not over: the pin is the provision's to release")
			}
		})
	}
}

// #2636 review: a node that takes the connection and never answers does not hold the provisioning
// past the step's budget: each read is bounded by the database execution timeout, and the node is
// not asked again during the step (one read left behind per node at most).
func TestEndGaleraBootstrapNodeNotAnswering(t *testing.T) {
	cl, _, orch := galeraEndTestCluster(t)
	cl.Conf.ExecTimeout = 1
	cl.Conf.MonitorWaitRetry = 4 // four rounds of a second
	hang := make(chan struct{})
	defer close(hang)
	saved := readGaleraMembership
	t.Cleanup(func() { readGaleraMembership = saved })
	var mu sync.Mutex
	reads := map[string]int{}
	readGaleraMembership = func(s *ServerMonitor) (galeraMembership, error) {
		mu.Lock()
		reads[s.URL]++
		mu.Unlock()
		<-hang // took the connection, never answers
		return galeraMembership{}, errors.New("released")
	}
	release := cl.pinGaleraBootstrap()
	defer release()
	start := time.Now()
	cl.endGaleraBootstrap(cl.galeraPinnedBootstrapNode())
	if took := time.Since(start); took > 10*time.Second {
		t.Fatalf("the step took %s with a node that never answers", took)
	}
	mu.Lock()
	defer mu.Unlock()
	if reads["db1:3306"] != 1 {
		t.Fatalf("db1 read %d times, want once: a node that did not answer in time is not asked again", reads["db1:3306"])
	}
	if got := removedOptions(orch); len(got) != 0 {
		t.Fatalf("bootstrap option removed from %v with no node answering", got)
	}
}

// Not Galera, or no node pinned (a full provision of a cluster that was up): nothing is read,
// nothing is asked.
func TestEndGaleraBootstrapOnlyGalera(t *testing.T) {
	cl, servers, orch := galeraEndTestCluster(t)
	reads := galeraAnswers(t, map[string]galeraMembership{"db1:3306": galeraSyncedNode, "db2:3306": galeraSyncedNode})
	cl.endGaleraBootstrap(nil)
	cl.Conf.TopologyTarget, cl.Conf.MultiMasterWsrep = config.TopoMasterSlave, false
	cl.endGaleraBootstrap(servers[0])
	if *reads != 0 || len(removedOptions(orch)) != 0 {
		t.Fatalf("%d reads, %v removed: nothing to do off Galera or with no node", *reads, removedOptions(orch))
	}
}

// #2636: a server provisioned on its own (a node added to a running Galera cluster) ends, once it
// is Synced with the others, the bootstrap an earlier provisioning left in the cluster: after its
// provision, through the cluster's orchestrator.
func TestInitDatabaseServiceGaleraEndsBootstrap(t *testing.T) {
	cl, servers, orch := galeraEndTestCluster(t)
	galeraAnswers(t, map[string]galeraMembership{"db1:3306": galeraSyncedNode, "db2:3306": galeraSyncedNode, "db3:3306": galeraSyncedNode})
	if err := cl.InitDatabaseService(servers[2]); err != nil {
		t.Fatalf("InitDatabaseService: %v", err)
	}
	want := []string{"ProvisionDatabaseService", "RemoveDatabaseBootstrapOption db3:3306", "RemoveDatabaseBootstrapOption db1:3306", "RemoveDatabaseBootstrapOption db2:3306"}
	if strings.Join(orch.calls, "|") != strings.Join(want, "|") {
		t.Fatalf("calls %v, want %v", orch.calls, want)
	}
	if cl.StateMachine.IsInFailover() {
		t.Fatal("the failover state of the provision was left behind")
	}
}

// readGaleraMembership reads the wsrep status on a connection of its own (dbhelper.GetStatus).
func TestReadGaleraMembership(t *testing.T) {
	db, mock := newMockDB(t)
	mock.ExpectQuery(regexp.QuoteMeta("SELECT version()")).WillReturnRows(sqlmock.NewRows([]string{"version()"}).AddRow("11.8.5-MariaDB-log"))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT @@version_comment")).WillReturnRows(sqlmock.NewRows([]string{"@@version_comment"}).AddRow("mariadb.org binary distribution"))
	mock.ExpectQuery(regexp.QuoteMeta("FROM information_schema.global_status")).WillReturnRows(sqlmock.NewRows([]string{"variable_name", "value"}).
		AddRow("WSREP_CLUSTER_STATUS", "PRIMARY").AddRow("WSREP_LOCAL_STATE", "4").AddRow("WSREP_CLUSTER_STATE_UUID", galeraTestUUID).AddRow("WSREP_CLUSTER_SIZE", "3"))
	saved := newProvisionStepDB
	t.Cleanup(func() { newProvisionStepDB = saved })
	newProvisionStepDB = func(*ServerMonitor) (*sqlx.DB, error) { return db, nil }
	n, err := readGaleraMembership(&ServerMonitor{URL: "db1:3306"})
	if err != nil {
		t.Fatalf("readGaleraMembership: %v", err)
	}
	if n != galeraSyncedNode {
		t.Fatalf("read %+v, want %+v", n, galeraSyncedNode)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// fakeOpenSVCConfigAgent serves the config file of one object (om3: GET and PUT
// /api/object/path/<namespace>/<kind>/<name>/config/file) and counts the reads and the writes.
type fakeOpenSVCConfigAgent struct {
	mu     sync.Mutex
	path   string
	config string
	reads  int
	writes int
}

func (a *fakeOpenSVCConfigAgent) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if r.URL.Path != a.path {
		http.NotFound(w, r)
		return
	}
	switch r.Method {
	case http.MethodGet:
		a.reads++
		w.Write([]byte(a.config))
	case http.MethodPut:
		b, _ := io.ReadAll(r.Body)
		a.config = string(b)
		a.writes++
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "unexpected method", http.StatusMethodNotAllowed)
	}
}

func (a *fakeOpenSVCConfigAgent) state() (config string, reads, writes int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.config, a.reads, a.writes
}

func (a *fakeOpenSVCConfigAgent) set(config string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.config = config
}

const galeraBootstrappedServiceConfig = `[DEFAULT]
nodes = n1
orchestrate = ha

[container#db]
type = docker
image = {env.docker_image}
command = --wsrep_new_cluster
blocking_pre_start = sh -c 'getent hosts db1.'

[env]
docker_image = mariadb:11.8
`

// #2636: the OpenSVC v3 removal is the patch of a start that joins (galeraCommandPatch), applied
// to the live config: the option goes, every other key stays; nothing to remove, no write; an
// operator's own command is left alone; off Galera nothing is read.
func TestOpenSVCRemoveGaleraBootstrapCommandV3(t *testing.T) {
	agent := &fakeOpenSVCConfigAgent{path: "/api/object/path/c1/svc/db1/config/file", config: galeraBootstrappedServiceConfig}
	srv := httptest.NewUnstartedServer(agent)
	srv.EnableHTTP2 = true // the OpenSVC client speaks h2
	srv.StartTLS()
	t.Cleanup(srv.Close)
	cl := secretKvTestCluster(t)
	cl.Conf.ProvOrchestrator = config.ConstOrchestratorOpenSVC
	cl.Conf.ProvHost = strings.TrimPrefix(srv.URL, "https://")
	cl.Conf.ProvOpensvcUseCollectorAPI = true // no p12 certificate, no v3 probe: v3 set below
	cl.Conf.TopologyTarget = config.TopoMultiMasterWsrep
	server := &ServerMonitor{URL: "db1:3306", Host: "db1", Port: "3306", ServiceName: "c1/svc/db1", ClusterGroup: cl}
	svc := cl.OpenSVCConnect()
	svc.SetV3()

	if err := cl.openSVC().RemoveGaleraBootstrapOption(svc, cl.openSVCDatabaseOf(server)); err != nil {
		t.Fatalf("remove: %v", err)
	}
	conf, _, writes := agent.state()
	if writes != 1 {
		t.Fatalf("%d writes, want 1", writes)
	}
	if v := osvcbackend.ConfigValue(conf, "container#db", "command"); v != "" {
		t.Fatalf("container#db.command still %q", v)
	}
	for _, kv := range [][3]string{{"container#db", "image", "{env.docker_image}"}, {"container#db", "blocking_pre_start", "sh -c 'getent hosts db1.'"}, {"env", "docker_image", "mariadb:11.8"}, {"DEFAULT", "orchestrate", "ha"}} {
		if v := osvcbackend.ConfigValue(conf, kv[0], kv[1]); v != kv[2] {
			t.Fatalf("%s.%s = %q after the removal, want %q", kv[0], kv[1], v, kv[2])
		}
	}

	// nothing left to remove: no write
	if err := cl.openSVC().RemoveGaleraBootstrapOption(svc, cl.openSVCDatabaseOf(server)); err != nil {
		t.Fatalf("second remove: %v", err)
	}
	if _, _, writes = agent.state(); writes != 1 {
		t.Fatalf("%d writes, want none for a config without the option", writes-1)
	}

	// an operator's own command is left alone
	agent.set(strings.Replace(galeraBootstrappedServiceConfig, "command = --wsrep_new_cluster", "command = --skip-slave-start", 1))
	if err := cl.openSVC().RemoveGaleraBootstrapOption(svc, cl.openSVCDatabaseOf(server)); err != nil {
		t.Fatalf("remove with an operator's command: %v", err)
	}
	if conf, _, writes = agent.state(); writes != 1 || osvcbackend.ConfigValue(conf, "container#db", "command") != "--skip-slave-start" {
		t.Fatalf("an operator's command was changed (%d writes): %q", writes, osvcbackend.ConfigValue(conf, "container#db", "command"))
	}

	// off Galera: nothing read
	cl.Conf.TopologyTarget = config.TopoMasterSlave
	_, reads, _ := agent.state()
	if err := cl.openSVC().RemoveGaleraBootstrapOption(svc, cl.openSVCDatabaseOf(server)); err != nil {
		t.Fatalf("remove off Galera: %v", err)
	}
	if _, after, _ := agent.state(); after != reads {
		t.Fatal("off Galera the service config was read")
	}
}

// #2636: the OpenSVC adapter removes the option through the v3 API; on the collector API (v2) it
// answers the interface's sentinel and sends nothing.
func TestOpenSVCRemoveDatabaseBootstrapOptionAdapter(t *testing.T) {
	agent := &fakeOpenSVCConfigAgent{path: "/api/object/path/c1/svc/db1/config/file", config: galeraBootstrappedServiceConfig}
	srv := httptest.NewUnstartedServer(agent)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	cl := secretKvTestCluster(t)
	cl.StateMachine = new(state.StateMachine)
	cl.StateMachine.Init()
	cl.Conf.ProvOrchestrator = config.ConstOrchestratorOpenSVC
	cl.Conf.ProvHost = strings.TrimPrefix(srv.URL, "https://")
	cl.Conf.TopologyTarget = config.TopoMultiMasterWsrep
	server := &ServerMonitor{URL: "db1:3306", Host: "db1", Port: "3306", ServiceName: "c1/svc/db1", ClusterGroup: cl}
	orch := newOpenSVCOrchestrator(cl, config.ConstOrchestratorOpenSVC)

	cl.Conf.ProvOpensvcUseCollectorAPI = true
	if err := orch.Refresh(cl.describeServiceIdentity(server), Refresh{Scope: refreshBootstrapOption}); !errors.Is(err, ErrOrchestratorNotSupported) {
		t.Fatalf("collector API: %v, want ErrOrchestratorNotSupported", err)
	}
	if _, reads, writes := agent.state(); reads+writes != 0 {
		t.Fatal("the collector API path reached the agent")
	}

	cl.Conf.ProvOpensvcUseCollectorAPI = false
	cl.SetOrchestratorVersion("v3")
	if err := orch.Refresh(cl.describeServiceIdentity(server), Refresh{Scope: refreshBootstrapOption}); err != nil {
		t.Fatalf("v3: %v", err)
	}
	if conf, _, writes := agent.state(); writes != 1 || osvcbackend.ConfigValue(conf, "container#db", "command") != "" {
		t.Fatalf("v3: %d writes, container#db.command %q, want the option removed", writes, osvcbackend.ConfigValue(conf, "container#db", "command"))
	}
}
