// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/misc"
	ini "gopkg.in/ini.v1"
)

// galeraNameWaitSeconds is how long a Galera node's start waits for its own name.
const galeraNameWaitSeconds = 30

// galeraNameWaitMark identifies the command replication-manager wrote (galeraNameWaitCommand).
const galeraNameWaitMark = "not resolvable after"

// galeraNameWaitCommand is the blocking_pre_start of a Galera node's container#db: the start in two
// steps, the network, then the database. OpenSVC v3 adds a name to its internal DNS only once it
// sees the node's IP resource up, and during a start the status is not refreshed before the database
// container runs: a joiner gets no state transfer, the donor cannot reach it by name, and it aborts.
// wait_dns of OpenSVC v3 does not hold the start: it does not refresh the status, and "not found"
// ends its wait. So the status is refreshed once the network is up, as wait_dns did on v2, then the
// exact name (the final dot) is retried on "not found". The wait ends after galeraNameWaitSeconds and
// the start goes on: it never blocks a start. "" for an address, which has no name to wait for.
func galeraNameWaitCommand(host, service string) string {
	host = misc.Unbracket(host)
	if host == "" || net.ParseIP(host) != nil {
		return ""
	}
	return fmt.Sprintf("sh -c 'timeout 20 om %s instance status -r >/dev/null 2>&1; i=0; while [ $i -lt %d ]; do getent hosts %s. >/dev/null && exit 0; i=$((i+1)); sleep 1; done; echo %s %s %ds, starting anyway >&2'",
		service, galeraNameWaitSeconds, host, host, galeraNameWaitMark, galeraNameWaitSeconds)
}

// galeraNameWaitPatch sets the wait on a service provisioned before it existed, or with an older
// version of it. Any other blocking_pre_start is the operator's and is left alone.
func galeraNameWaitPatch(section *ini.Section, host, service string) (changed bool) {
	want := galeraNameWaitCommand(host, service)
	if want == "" {
		return false
	}
	if section.HasKey("blocking_pre_start") {
		current := section.Key("blocking_pre_start").String()
		if current == want || !strings.Contains(current, galeraNameWaitMark) {
			return false
		}
	}
	section.Key("blocking_pre_start").SetValue(want)
	return true
}

// isGaleraBootstrapNode tells whether server starts the Galera cluster
// (--wsrep_new_cluster) when the whole cluster is down:
//   - the master still known (GetMaster): a remembered vmaster used to make GetMaster
//     non-nil, so NO node bootstrapped and the cluster could not restart;
//   - lastmaster, the last node seen when the cluster went down (TopologyClusterDown),
//     from memory or from clusterstate.json after a restart of replication-manager;
//   - else, no master ever seen: the first declared server, never "any node": the empty
//     member list (GetGComm) and the start option are rendered separately, each node
//     answering true bootstrapped its own cluster (#2191).
//
// During a full provision the node chosen when it started is kept (galeraProvisionBootstrap),
// whatever the monitor's view meanwhile: the discovery running meanwhile can set another master,
// and the view of a cluster whose services the last unprovision removed lags behind the
// orchestrator's answer (dbServicesGone, #2643). The node started first and the node rendered
// with the empty list would differ again, or no node would bootstrap.
//
// URLs are compared, never pointers: a config reload recreates the ServerMonitors.
func (cluster *Cluster) isGaleraBootstrapNode(server *ServerMonitor) bool {
	if server == nil || cluster.GetTopologyTarget() != config.TopoMultiMasterWsrep {
		return false
	}
	if u := cluster.galeraProvisionBootstrap.Load(); u != nil {
		return *u == server.URL
	}
	return cluster.TopologyClusterDown() && cluster.galeraBootstrapURL() == server.URL
}

// galeraBootstrapURL is the URL of the node a full Galera start bootstraps (see
// isGaleraBootstrapNode), "" with no server.
//
// lastmaster comes first: GetMaster can still answer with a failed virtual master that left
// before the others, the one node Galera will not let bootstrap (safe_to_bootstrap: 0).
func (cluster *Cluster) galeraBootstrapURL() string {
	if u := cluster.lastMasterURL(); u != "" && cluster.GetServerFromURL(u) != nil {
		return u
	}
	if m := cluster.GetMaster(); m != nil {
		return m.URL
	}
	if len(cluster.Servers) > 0 {
		return cluster.Servers[0].URL
	}
	return ""
}

// pinGaleraBootstrap keeps the bootstrap node for the length of a full provision, when the
// cluster is down at its start: the monitor sees it down (TopologyClusterDown), or the last
// unprovision removed every database service and none answers (dbServicesGone, #2643). The
// returned function releases it (unpinGaleraBootstrap).
func (cluster *Cluster) pinGaleraBootstrap() func() {
	if cluster.GetTopologyTarget() != config.TopoMultiMasterWsrep {
		return func() {}
	}
	// the monitor's view first, as before (TopologyClusterDown keeps the last node seen)
	down := cluster.TopologyClusterDown()
	gone := !down && cluster.dbServicesGone()
	if !down && !gone {
		return func() {}
	}
	u := cluster.galeraBootstrapURL()
	if u == "" {
		return func() {}
	}
	if gone {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
			"Galera: the last unprovision removed every database service of %s and none answers: %s bootstraps the cluster (#2643)", cluster.Name, u)
	}
	cluster.galeraProvisionBootstrap.Store(&u)
	return cluster.unpinGaleraBootstrap
}

// dbServicesGone: the orchestrator answered, at the last unprovision, that every database service
// of the cluster is removed or does not exist (dbServicesRemoved: not set again until the next
// unprovision, cleared by any provisioning of a database since), and none of the cluster's servers
// answers: each is Failed, or Suspect (its checks fail, its retries are not spent). The cluster is
// down by what is observed (F5): the services are gone and nothing answers at their addresses. The
// monitor's failure counters only lag behind: ForgetInstance restarted them, and the discovery
// keeps a Suspect node among the replicas (its last wsrep status, read before the unprovision, says
// Primary) or as virtual master, so TopologyClusterDown answers "not down" for failcount ticks after
// an unprovision (#2643). A server in any other state answers, ErrorAuth included (a database that
// refuses the login): what is observed now wins over the orchestrator's earlier answer.
func (cluster *Cluster) dbServicesGone() bool {
	if !cluster.dbServicesRemoved.Load() {
		return false
	}
	own := cluster.ownServers()
	for _, s := range own {
		if s.State != stateFailed && s.State != stateSuspect {
			return false
		}
	}
	return len(own) > 0
}

// unpinGaleraBootstrap releases the node pinGaleraBootstrap keeps: at the end of the bootstrap
// (endGaleraBootstrap), else at the end of the full provision.
func (cluster *Cluster) unpinGaleraBootstrap() {
	cluster.galeraProvisionBootstrap.Store(nil)
}

// galeraPinnedBootstrapNode is the node the running full provision bootstraps (pinGaleraBootstrap),
// nil when none is pinned: not Galera, or the cluster was up when the provision started.
func (cluster *Cluster) galeraPinnedBootstrapNode() *ServerMonitor {
	if u := cluster.galeraProvisionBootstrap.Load(); u != nil {
		return cluster.GetServerFromURL(*u)
	}
	return nil
}

// galeraMembership is what a Galera node reports of its cluster.
type galeraMembership struct {
	primary bool   // in a Primary component (WSREP_CLUSTER_STATUS)
	synced  bool   // Synced (WSREP_LOCAL_STATE 4)
	uuid    string // the cluster state UUID (WSREP_CLUSTER_STATE_UUID)
}

// readGaleraMembership reads what server reports of its Galera cluster now (dbhelper.GetStatus),
// on a pool of its own (newProvisionStepDB): during a provisioning the monitor does not read the
// servers (its failover state), and the node's answer is what counts (F5). A variable so the
// tests give the nodes' answers.
var readGaleraMembership = func(server *ServerMonitor) (galeraMembership, error) {
	db, err := newProvisionStepDB(server)
	if err != nil {
		return galeraMembership{}, err
	}
	defer db.Close()
	ver, _, err := dbhelper.GetDBVersion(db)
	if err != nil {
		return galeraMembership{}, err
	}
	status, _, err := dbhelper.GetStatus(db, ver, false, false, false)
	if err != nil {
		return galeraMembership{}, err
	}
	return galeraMembership{
		primary: status["WSREP_CLUSTER_STATUS"] == "PRIMARY",
		synced:  status["WSREP_LOCAL_STATE"] == "4",
		uuid:    status["WSREP_CLUSTER_STATE_UUID"],
	}, nil
}

// errGaleraNoAnswer: a node took the connection and did not answer its read in time.
var errGaleraNoAnswer = errors.New("no answer within the database execution timeout")

// galeraReader reads the nodes for one endGaleraBootstrap, each read bounded by the database
// execution timeout (db-servers-exec-timeout). The reads are bounded otherwise only by
// db-servers-read-timeout (an hour by default), and the provisioning holds its mutex and the
// cluster's failover state while it waits: a node that takes the connection and never answers
// must not hold them past the step's budget. Such a node is not asked again during the step, so
// at most one read per node is left behind, which ends at that read timeout.
type galeraReader struct {
	timeout time.Duration
	silent  map[string]bool
}

func (cluster *Cluster) newGaleraReader() *galeraReader {
	timeout := time.Duration(cluster.Conf.ExecTimeout) * time.Second
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	return &galeraReader{timeout: timeout, silent: map[string]bool{}}
}

func (r *galeraReader) read(server *ServerMonitor) (galeraMembership, error) {
	if r.silent[server.URL] {
		return galeraMembership{}, errGaleraNoAnswer
	}
	type answer struct {
		m   galeraMembership
		err error
	}
	done := make(chan answer, 1) // the read left behind sends and ends, never blocked
	go func() {
		m, err := readGaleraMembership(server)
		done <- answer{m, err}
	}()
	select {
	case a := <-done:
		return a.m, a.err
	case <-time.After(r.timeout):
		r.silent[server.URL] = true
		return galeraMembership{}, errGaleraNoAnswer
	}
}

// galeraUp says whether the Galera cluster node runs in no longer depends on a bootstrap: node
// is Synced in a Primary component, and another node of the cluster is Synced in that same
// component (the same cluster state UUID, a real one). A start of any node of it is then a
// join, the others keeping the component. It returns the Synced nodes of that component, node
// first, or why not. Alone, node is the whole cluster: its next start must bootstrap again (it
// leaves last, safe_to_bootstrap: 1). A node that does not answer, is not Synced (a joiner in
// its state transfer), or reports another cluster (a split, ERR00083) is not counted.
func (cluster *Cluster) galeraUp(node *ServerMonitor, servers []*ServerMonitor, r *galeraReader) ([]*ServerMonitor, string) {
	n, err := r.read(node)
	if err != nil {
		return nil, fmt.Sprintf("%s does not answer: %s", node.URL, cluster.redactCredentialError(err))
	}
	if !n.primary || !n.synced || !wsrepUUIDKnown(n.uuid) {
		return nil, fmt.Sprintf("%s is not Synced in a Primary component", node.URL)
	}
	members := []*ServerMonitor{node}
	for _, s := range servers {
		if s == nil || s.URL == node.URL {
			continue
		}
		if o, err := r.read(s); err == nil && o.primary && o.synced && o.uuid == n.uuid {
			members = append(members, s)
		}
	}
	if len(members) < 2 {
		return nil, fmt.Sprintf("no other node is Synced in the Primary component of %s", node.URL)
	}
	return members, ""
}

// endGaleraBootstrap ends the bootstrap of a Galera cluster at the end of a provisioning, once
// the cluster runs without it (#2636). The provisioning wrote the start option of a new cluster
// (--wsrep_new_cluster) in the service definition of the node it bootstrapped, and only the next
// start by replication-manager removed it (#2350): a start by anyone else (the orchestrator
// restarting the service, an operator's restart, a node reboot) bootstrapped again, refused by
// Galera (safe_to_bootstrap: 0) or, where allowed, a second cluster.
//
// It waits, within the budget of the steps that follow a provisioning (provisionStepWait), until
// galeraUp sees node Synced in a Primary component that another Synced node shares. Then the pin
// of a full provision is released (every render follows the live rule again: the full member
// list) and the option is removed from the definition of each Synced node of that component,
// through its orchestrator (RemoveDatabaseBootstrapOption): the node this provisioning
// bootstrapped, or a node an earlier bootstrap left with it (a node added to a cluster that was
// provisioned alone). Nothing restarts: the running database keeps its arguments, and its next
// start, whoever runs it, joins; that start's configuration fetch (the init container) renders
// the full member list on disk, the cluster being up.
//
// Not up within the budget, the option stays, and it is the right one: a node alone is the whole
// cluster, and its next start must bootstrap. No state: what keeps the cluster from running (a
// joiner down, a state transfer that failed, a split: ERR00083) is the monitoring's to report,
// and the next start by replication-manager still sets or removes the option for that start.
func (cluster *Cluster) endGaleraBootstrap(node *ServerMonitor) {
	if node == nil || cluster.GetTopologyTarget() != config.TopoMultiMasterWsrep {
		return
	}
	var members []*ServerMonitor
	var why string
	r := cluster.newGaleraReader()
	wait, step := cluster.provisionStepWait()
	if left := retryProvisionStep([]*ServerMonitor{node}, func(s *ServerMonitor, last bool) bool {
		members, why = cluster.galeraUp(s, cluster.ownServers(), r)
		return members == nil
	}, wait, step); len(left) > 0 {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn,
			"Galera: %s does not run with another Synced node within %s of its provisioning (%s): any bootstrap option stays in the service definitions until their next start by replication-manager", node.URL, wait, why)
		return
	}
	cluster.unpinGaleraBootstrap()
	for _, s := range members {
		err := cluster.orchestrator(s).RemoveDatabaseBootstrapOption(s)
		switch {
		case errors.Is(err, ErrOrchestratorNotSupported):
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlDbg,
				"Galera: no bootstrap option to remove from the service definition of %s: %s", s.URL, err)
		case err != nil:
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn,
				"Galera: cannot remove the bootstrap option from the service definition of %s, it stays until its next start by replication-manager: %s", s.URL, err)
		}
	}
}

// galeraProvisionOrder is the order a full provision starts the servers in: the Galera
// bootstrap node first, the others in declared order. The provision is serialized and
// each joiner waits pc.wait_prim_timeout for a Primary component: a joiner started
// before the bootstrap node aborts ("failed to reach primary view", #2191). Other
// topologies, or no bootstrap node (the cluster is up): the declared order.
// Only the cluster's own servers: a child's server monitored here is provisioned by its own
// cluster (ownServers).
func (cluster *Cluster) galeraProvisionOrder() []*ServerMonitor {
	own := cluster.ownServers()
	for i, s := range own {
		if cluster.isGaleraBootstrapNode(s) {
			order := append([]*ServerMonitor{s}, own[:i]...)
			return append(order, own[i+1:]...)
		}
	}
	return own
}

// trackGaleraLastNodeSeen keeps lastmaster on the node seen last while a Galera cluster goes down.
// The master moves to a surviving node given the time, but nodes lost within its failure retries
// leave the first one stopped as master, and the last node to leave is the one Galera lets
// bootstrap. alive is the replicas still up while the master has failed, nil with a healthy
// master. One survivor is that node; with several, or a healthy master, there is none yet: an
// earlier partial outage must not name the node of a later one.
func (cluster *Cluster) trackGaleraLastNodeSeen(alive []*ServerMonitor) {
	if cluster.GetTopologyTarget() != config.TopoMultiMasterWsrep {
		return
	}
	cluster.galeraLastNodeUnknown.Store(len(alive) > 1)
	if len(alive) == 1 {
		cluster.lastmaster = alive[0]
	} else if cluster.lastmaster != nil {
		cluster.lastmaster = nil
	}
}

// keepsGaleraLastNodeSeen: the cluster is entirely down and lastmaster already holds the last
// Galera node seen (trackGaleraLastNodeSeen), which the failed master must not overwrite.
func (cluster *Cluster) keepsGaleraLastNodeSeen() bool {
	return cluster.GetTopologyTarget() == config.TopoMultiMasterWsrep && cluster.lastmaster != nil
}

// lastMasterURL is lastmaster's URL, from memory, else as saved in clusterstate.json
// (read only here, on a full cluster start).
func (cluster *Cluster) lastMasterURL() string {
	if cluster.lastmaster != nil {
		return cluster.lastmaster.URL
	}
	b, err := os.ReadFile(cluster.WorkingDir + "/clusterstate.json")
	if err != nil {
		return ""
	}
	var st ClusterState
	if json.Unmarshal(b, &st) != nil {
		return ""
	}
	return st.LastMaster
}
