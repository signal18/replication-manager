// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package regtest

import (
	"bytes"
	"fmt"
	"strings"
	"time"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
	ini "gopkg.in/ini.v1"
)

// The bootstrap option of a Galera node (#2636). The provision starts the node it bootstraps with
// --wsrep_new_cluster, written on its OpenSVC service (container#db.command), and the empty member
// list (wsrep_cluster_address=gcomm://). Once the cluster runs, the provision removes the option:
// a start of that node by anyone (the orchestrator, an operator's om restart, a node reboot) joins
// the running cluster instead of bootstrapping a new one. These tests read what the nodes report
// (wsrep status, runtime wsrep_cluster_address, uptime) and the definitions the orchestrator
// holds, never replication-manager's own idea of them (F5).

// galeraBootstrapOption is the start option that bootstraps a new Galera cluster.
const galeraBootstrapOption = "--wsrep_new_cluster"

// galeraZeroUUID is the cluster state UUID a node reports outside a cluster (joining, in its
// state transfer).
const galeraZeroUUID = "00000000-0000-0000-0000-000000000000"

// galeraClusterAddress is the member list the node runs with (its runtime wsrep_cluster_address):
// "gcomm://" on a node started as the bootstrap of a new cluster.
func galeraClusterAddress(s *cluster.ServerMonitor) (string, error) {
	if s.Conn == nil {
		return "", fmt.Errorf("%s not connected", s.URL)
	}
	var address string
	err := s.Conn.QueryRow("SELECT @@wsrep_cluster_address").Scan(&address)
	return strings.TrimSpace(address), err
}

// galeraUptime is how long the node's database has run, in seconds.
func galeraUptime(s *cluster.ServerMonitor) (int64, error) {
	if s.Conn == nil {
		return 0, fmt.Errorf("%s not connected", s.URL)
	}
	var variable string
	var uptime int64
	err := s.Conn.QueryRow("SHOW GLOBAL STATUS LIKE 'Uptime'").Scan(&variable, &uptime)
	return uptime, err
}

// galeraBootstrappedNodes are the nodes running with the empty member list: started as the
// bootstrap of a new cluster, and not restarted since.
func galeraBootstrappedNodes(cl *cluster.Cluster) ([]*cluster.ServerMonitor, error) {
	var boot []*cluster.ServerMonitor
	for _, s := range cl.Servers {
		address, err := galeraClusterAddress(s)
		if err != nil {
			return nil, fmt.Errorf("cannot read the member list %s runs with: %s", s.URL, err)
		}
		if address == "gcomm://" {
			boot = append(boot, s)
		}
	}
	return boot, nil
}

// galeraListsMembers says why the member list address does not name every node of the cluster,
// "" when it does.
func galeraListsMembers(cl *cluster.Cluster, address string) string {
	if !strings.HasPrefix(address, "gcomm://") || address == "gcomm://" {
		return fmt.Sprintf("member list %q", address)
	}
	for _, s := range cl.Servers {
		if !strings.Contains(address, s.Host+":") {
			return fmt.Sprintf("member list %q without %s", address, s.Host)
		}
	}
	return ""
}

// galeraSecondPrimary names a node in a Primary component of another cluster than uuid, "" when
// none is: two Primary components of different clusters take writes neither sees.
func galeraSecondPrimary(cl *cluster.Cluster, uuid string) string {
	for _, s := range cl.Servers {
		if !s.HasWsrepPrimary() {
			continue
		}
		if u := s.Status.Get("WSREP_CLUSTER_STATE_UUID"); u != "" && u != galeraZeroUUID && u != uuid {
			return fmt.Sprintf("%s in a Primary component of cluster %s, not %s", s.URL, u, uuid)
		}
	}
	return ""
}

// galeraNotFailed names a node replication-manager has not declared failed, "" when every node is.
// It bootstraps a node only for a cluster it sees down (pinGaleraBootstrap at a provision,
// isGaleraBootstrapNode at a start), and a stopped master is declared failed only after its
// retries: a start sent before that bootstraps no node. A provision did not either (seen on dev3: a
// provision started while the master was Suspect pinned no node, every node waited for a Primary
// component); since #2643 one right after an unprovision that removed the services does
// (testGaleraProvisionAfterUnprovision).
func galeraNotFailed(cl *cluster.Cluster) string {
	for _, s := range cl.Servers {
		if !s.IsFailed() {
			return s.URL
		}
	}
	return ""
}

// galeraServiceCommand is the command of the node's database container in its OpenSVC v3
// service (container#db.command), "" when it has none.
func galeraServiceCommand(cl *cluster.Cluster, s *cluster.ServerMonitor) (string, error) {
	svc := cl.OpenSVCConnect()
	if !svc.IsV3() {
		return "", fmt.Errorf("the orchestrator does not speak OpenSVC v3")
	}
	parts := strings.SplitN(s.ServiceName, "/", 3)
	if len(parts) != 3 {
		return "", fmt.Errorf("service name %q is not namespace/kind/name", s.ServiceName)
	}
	raw, err := svc.GetObjectConfigFileV3(parts[0], parts[1], parts[2])
	if err != nil {
		return "", err
	}
	cfg, err := ini.LoadSources(ini.LoadOptions{IgnoreInlineComment: true}, bytes.NewReader(raw))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(cfg.Section("container#db").Key("command").String()), nil
}

// galeraOpenSVCv3Gate: the bootstrap option lives in an OpenSVC v3 service; v2 keeps it in a
// per-pod section, which replication-manager does not change. SKIP there, with the reason.
func galeraOpenSVCv3Gate(cl *cluster.Cluster, test *cluster.Test) bool {
	if svc := cl.OpenSVCConnect(); !svc.IsV3() {
		test.SkipReason = "the bootstrap option is removed from OpenSVC v3 services; this orchestrator speaks OpenSVC v2"
		return false
	}
	return true
}

// TestGaleraProvisionEndsBootstrap provisions the Galera cluster from scratch (Unprovision, then
// Bootstrap, as the provision API does). Once every node is Synced in one Primary component:
//   - exactly one node runs with the empty member list: the node the provision bootstrapped;
//   - no node's OpenSVC service holds --wsrep_new_cluster, that node's included;
//   - nothing restarted: that node still runs with the empty member list it started with and has
//     run the longest, and every node has run since before the provision returned.
func (regtest *RegTest) TestGaleraProvisionEndsBootstrap(cl *cluster.Cluster, conf string, test *cluster.Test) bool {
	const name = "GaleraProvisionEndsBootstrap"
	logf := func(format string, args ...interface{}) {
		cl.LogModulePrintf(cl.Conf.Verbose, config.ConstLogModGeneral, "TEST", format, args...)
	}
	if !galeraGate(cl, name) || !galeraOpenSVCv3Gate(cl, test) {
		return false
	}
	n := len(cl.Servers)
	logf("%s: unprovisioning %s", name, cl.Name)
	if err := cl.Unprovision(); err != nil {
		logf("FAIL %s: unprovision: %s", name, err)
		return false
	}
	if err := cl.WaitClusterStop(); err != nil {
		logf("FAIL %s: the cluster did not stop: %s", name, err)
		return false
	}
	if err := waitOpenSVCServicesGone(cl, provisionReplicationUserWait); err != nil {
		logf("FAIL %s: %s", name, err)
		return false
	}
	var alive string
	if !waitFor(180*time.Second, func() bool { alive = galeraNotFailed(cl); return alive == "" }) {
		logf("FAIL %s: %s not declared failed 180s after the unprovision", name, alive)
		return false
	}
	logf("%s: provisioning %s", name, cl.Name)
	if err := cl.Bootstrap(); err != nil {
		logf("FAIL %s: provisioning: %s", name, err)
		return false
	}
	provisioned := time.Now()

	var err error
	if !waitFor(300*time.Second, func() bool { _, err = galeraHealthy(cl, n); return err == nil }) {
		logf("FAIL %s: the provisioned cluster is not whole 300s after its provision: %s", name, err)
		return false
	}
	var boot []*cluster.ServerMonitor
	if !waitFor(60*time.Second, func() bool { boot, err = galeraBootstrappedNodes(cl); return err == nil }) {
		logf("FAIL %s: %s", name, err)
		return false
	}
	if len(boot) != 1 {
		logf("FAIL %s: %d nodes run with the empty member list, want the one node the provision bootstrapped", name, len(boot))
		return false
	}
	b := boot[0]
	for _, s := range cl.Servers {
		cmd, err := galeraServiceCommand(cl, s)
		if err != nil {
			logf("FAIL %s: cannot read the service of %s: %s", name, s.URL, err)
			return false
		}
		if cmd == galeraBootstrapOption {
			logf("FAIL %s: the service of %s still holds %s with the cluster up: a start of it outside replication-manager bootstraps a new cluster", name, s.URL, galeraBootstrapOption)
			return false
		}
	}

	// nothing restarted: every node has run since before the provision returned, and the
	// bootstrapped node, started first, has run the longest (read last: its uptime only grows)
	since := int64(time.Since(provisioned).Seconds())
	uptimes := map[string]int64{}
	for _, s := range cl.Servers {
		if s.URL == b.URL {
			continue
		}
		up, err := galeraUptime(s)
		if err != nil {
			logf("FAIL %s: cannot read the uptime of %s: %s", name, s.URL, err)
			return false
		}
		uptimes[s.URL] = up
	}
	bootUp, err := galeraUptime(b)
	if err != nil {
		logf("FAIL %s: cannot read the uptime of %s: %s", name, b.URL, err)
		return false
	}
	uptimes[b.URL] = bootUp
	for url, up := range uptimes {
		if up+5 < since {
			logf("FAIL %s: %s has run %ds, less than the %ds since the provision returned: it restarted", name, url, up, since)
			return false
		}
		if up > bootUp {
			logf("FAIL %s: %s has run %ds, longer than %s, the node the provision bootstrapped (%ds): that node restarted", name, url, up, b.URL, bootUp)
			return false
		}
	}
	logf("PASS %s: %d nodes Synced in one Primary component; %s bootstrapped it and still runs with the empty member list (up %ds); no service holds %s; nothing restarted", name, n, b.URL, bootUp, galeraBootstrapOption)
	return true
}

// TestGaleraBootstrapNodeRestartOutside restarts the node the provision bootstrapped (the one
// running with the empty member list) outside replication-manager: the orchestrator's own restart
// of its instance, on its node, as om <service> instance restart does, without what
// replication-manager's start prepares (#2350). The node must come back as a joiner:
//   - at no moment a Primary component of another cluster;
//   - the cluster whole again (every node Synced, each seeing the cluster's size) with the cluster
//     state UUID it had: never a second cluster;
//   - the node runs with the member list, rendered by the configuration fetch of that start (the
//     init container).
//
// Run it right after testGaleraProvisionEndsBootstrap: a cluster whose bootstrap node restarted
// since its provision has no node with the empty member list (SKIP).
func (regtest *RegTest) TestGaleraBootstrapNodeRestartOutside(cl *cluster.Cluster, conf string, test *cluster.Test) bool {
	const name = "GaleraBootstrapNodeRestartOutside"
	logf := func(format string, args ...interface{}) {
		cl.LogModulePrintf(cl.Conf.Verbose, config.ConstLogModGeneral, "TEST", format, args...)
	}
	if !galeraGate(cl, name) || !galeraOpenSVCv3Gate(cl, test) {
		return false
	}
	n := len(cl.Servers)
	var err error
	if !waitFor(60*time.Second, func() bool { _, err = galeraHealthy(cl, n); return err == nil }) {
		logf("FAIL %s: the cluster is not healthy before the test: %s", name, err)
		return false
	}
	boot, err := galeraBootstrappedNodes(cl)
	if err != nil {
		logf("FAIL %s: %s", name, err)
		return false
	}
	if len(boot) == 0 {
		test.SkipReason = "no node runs with the empty member list: the bootstrap node restarted since the provision (run it right after testGaleraProvisionEndsBootstrap)"
		return false
	}
	if len(boot) > 1 {
		logf("FAIL %s: %d nodes run with the empty member list: more than one bootstrap", name, len(boot))
		return false
	}
	b := boot[0]
	cmd, err := galeraServiceCommand(cl, b)
	if err != nil {
		logf("FAIL %s: cannot read the service of %s: %s", name, b.URL, err)
		return false
	}
	if cmd == galeraBootstrapOption {
		logf("FAIL %s: the service of %s still holds %s with the cluster up: its restart outside replication-manager bootstraps a new cluster", name, b.URL, galeraBootstrapOption)
		return false
	}
	uuid := b.Status.Get("WSREP_CLUSTER_STATE_UUID")
	if uuid == "" || uuid == galeraZeroUUID {
		logf("FAIL %s: no cluster state UUID on %s", name, b.URL)
		return false
	}
	before, err := galeraUptime(b)
	if err != nil {
		logf("FAIL %s: cannot read the uptime of %s: %s", name, b.URL, err)
		return false
	}
	node := b.GetWorkingAgent()
	if node == "" {
		node = b.Agent
	}
	logf("%s: restarting %s outside replication-manager: instance restart of %s on %s, cluster %s", name, b.URL, b.ServiceName, node, uuid)
	svc := cl.OpenSVCConnect()
	restartedAt := time.Now()
	if err := svc.RestartInstanceV3(node, b.ServiceName); err != nil {
		logf("FAIL %s: the orchestrator refused the restart of %s: %s", name, b.ServiceName, err)
		return false
	}

	var split, why string
	restarted := false
	done := waitFor(600*time.Second, func() bool {
		if split = galeraSecondPrimary(cl, uuid); split != "" {
			return true
		}
		if !restarted {
			// down, or running again since less than before: the restart happened
			if up, err := galeraUptime(b); err != nil || up < before {
				restarted = true
			}
			why = "not restarted yet"
			return false
		}
		// the node itself answers, running since the restart: galeraHealthy reads the monitor's
		// view, which can still show the node Synced from before its restart while it is down or
		// starting (seen on dev3: "did not restart (up 0s, connection refused)" 20 s after it)
		if up, err := galeraUptime(b); err != nil || up > int64(time.Since(restartedAt).Seconds())+5 {
			why = fmt.Sprintf("%s does not answer as restarted yet (up %ds, %v)", b.URL, up, err)
			return false
		}
		if _, err := galeraHealthy(cl, n); err != nil {
			why = err.Error()
			return false
		}
		return true
	})
	if split != "" {
		logf("FAIL %s: during the restart of %s: %s, a second cluster", name, b.URL, split)
		return false
	}
	if !done {
		logf("FAIL %s: the cluster is not whole 600s after the restart of %s outside replication-manager: %s", name, b.URL, why)
		return false
	}
	up, err := galeraUptime(b)
	if err != nil || up > int64(time.Since(restartedAt).Seconds())+5 {
		logf("FAIL %s: %s did not restart (up %ds, %v)", name, b.URL, up, err)
		return false
	}
	if got := b.Status.Get("WSREP_CLUSTER_STATE_UUID"); got != uuid {
		logf("FAIL %s: %s is in cluster %s, was %s: a new cluster", name, b.URL, got, uuid)
		return false
	}
	address, err := galeraClusterAddress(b)
	if err != nil {
		logf("FAIL %s: cannot read the member list %s runs with: %s", name, b.URL, err)
		return false
	}
	if miss := galeraListsMembers(cl, address); miss != "" {
		logf("FAIL %s: %s restarted with %s: its start did not render the member list", name, b.URL, miss)
		return false
	}
	logf("PASS %s: %s restarted outside replication-manager joined cluster %s: %d nodes Synced, no second Primary component, it runs with %s", name, b.URL, uuid, n, address)
	return true
}

// TestGaleraFullRestartOneBootstrap stops the whole cluster through replication-manager in
// declared order, then starts every node through it at once: its rule picks the node that
// bootstraps, the last one stopped, the only one Galera lets bootstrap (#2191, #2350). Exactly one
// node bootstraps:
//   - at no moment two Primary components of different clusters;
//   - the cluster comes back whole with the cluster state UUID it had, never a new cluster;
//   - exactly one node runs with the empty member list, the last one stopped; the others run with
//     the member list.
//
// A joiner started before the bootstrap node is up gives up after pc.wait_prim_timeout: what is
// still down is started again every minute, as an operator would. On OpenSVC v3 the test also
// logs whether the bootstrapped node's service holds the bootstrap option afterwards: the start
// that bootstrapped it set it, and only a later start by replication-manager removes it.
func (regtest *RegTest) TestGaleraFullRestartOneBootstrap(cl *cluster.Cluster, conf string, test *cluster.Test) bool {
	const name = "GaleraFullRestartOneBootstrap"
	logf := func(format string, args ...interface{}) {
		cl.LogModulePrintf(cl.Conf.Verbose, config.ConstLogModGeneral, "TEST", format, args...)
	}
	if !galeraGate(cl, name) {
		return false
	}
	n := len(cl.Servers)
	var master *cluster.ServerMonitor
	var err error
	if !waitFor(60*time.Second, func() bool { master, err = galeraHealthy(cl, n); return err == nil }) {
		logf("FAIL %s: the cluster is not healthy before the test: %s", name, err)
		return false
	}
	uuid := master.Status.Get("WSREP_CLUSTER_STATE_UUID")
	if uuid == "" || uuid == galeraZeroUUID {
		logf("FAIL %s: no cluster state UUID on %s", name, master.URL)
		return false
	}
	startDown := func() {
		for _, s := range cl.Servers {
			if s.IsDown() {
				if err := cl.StartDatabaseService(s); err != nil {
					logf("%s: start of %s: %s", name, s.URL, err)
				}
			}
		}
	}
	for _, s := range cl.Servers {
		logf("%s: stopping %s", name, s.URL)
		if err := cl.StopDatabaseService(s); err != nil {
			logf("FAIL %s: cannot stop %s: %s", name, s.URL, err)
			startDown()
			return false
		}
		if !waitFor(120*time.Second, func() bool { return s.IsDown() }) {
			logf("FAIL %s: %s not down 120s after its stop", name, s.URL)
			startDown()
			return false
		}
	}
	var alive string
	if !waitFor(180*time.Second, func() bool { alive = galeraNotFailed(cl); return alive == "" }) {
		logf("FAIL %s: %s not declared failed 180s after its stop", name, alive)
		startDown()
		return false
	}
	last := cl.Servers[n-1]
	logf("%s: cluster down, %s stopped last; starting every node through replication-manager", name, last.URL)
	startDown()
	lastStart := time.Now()
	var split, why string
	done := waitFor(600*time.Second, func() bool {
		if split = galeraSecondPrimary(cl, uuid); split != "" {
			return true
		}
		if _, err := galeraHealthy(cl, n); err != nil {
			why = err.Error()
			if time.Since(lastStart) > time.Minute {
				startDown()
				lastStart = time.Now()
			}
			return false
		}
		return true
	})
	if split != "" {
		logf("FAIL %s: %s: two clusters", name, split)
		return false
	}
	if !done {
		logf("FAIL %s: the cluster did not come back whole 600s after the starts: %s", name, why)
		startDown()
		return false
	}
	for _, s := range cl.Servers {
		if got := s.Status.Get("WSREP_CLUSTER_STATE_UUID"); got != uuid {
			logf("FAIL %s: %s is in cluster %s, was %s: a new cluster was bootstrapped", name, s.URL, got, uuid)
			return false
		}
	}
	var boot []*cluster.ServerMonitor
	if !waitFor(60*time.Second, func() bool { boot, err = galeraBootstrappedNodes(cl); return err == nil }) {
		logf("FAIL %s: %s", name, err)
		return false
	}
	if len(boot) != 1 {
		logf("FAIL %s: %d nodes run with the empty member list, want exactly one bootstrap", name, len(boot))
		return false
	}
	if boot[0].URL != last.URL {
		logf("FAIL %s: %s bootstrapped, not %s, the last node stopped (the only one with safe_to_bootstrap: 1)", name, boot[0].URL, last.URL)
		return false
	}
	for _, s := range cl.Servers {
		if s.URL == last.URL {
			continue
		}
		address, err := galeraClusterAddress(s)
		if err != nil {
			logf("FAIL %s: cannot read the member list %s runs with: %s", name, s.URL, err)
			return false
		}
		if miss := galeraListsMembers(cl, address); miss != "" {
			logf("FAIL %s: %s joined with %s", name, s.URL, miss)
			return false
		}
	}
	if cl.Conf.ProvOrchestrator == config.ConstOrchestratorOpenSVC {
		if cmd, err := galeraServiceCommand(cl, last); err == nil {
			logf("%s: after the restart the service of %s holds command %q (set by the start that bootstrapped it; removed at its next start by replication-manager)", name, last.URL, cmd)
		}
	}
	logf("PASS %s: one bootstrap (%s, stopped last), cluster %s whole again with %d nodes Synced, no second Primary component", name, last.URL, uuid, n)
	return true
}
