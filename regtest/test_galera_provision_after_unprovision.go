// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package regtest

import (
	"fmt"
	"strings"
	"time"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
)

// TestGaleraProvisionAfterUnprovision (#2643): a provision sent right after an unprovision that
// removed every database service, while the monitor still sees the old nodes Suspect (their
// failure counters not spent), bootstraps exactly one node. Before #2643 it bootstrapped none: a
// full provision bootstrapped a node only for a cluster the monitor saw entirely down
// (TopologyClusterDown), and right after an unprovision the Suspect nodes count as alive (the
// replicas the discovery keeps, a Suspect virtual master), so every node rendered the full member
// list and waited for a Primary component nobody formed.
//
// The cluster is unprovisioned. Once the orchestrator no longer knows its services (an OpenSVC v3
// purge ends after the unprovision returns), the failure count of each node is restarted, as the
// unprovision itself does (ForgetInstance), so that the provision starts while every node is
// Suspect, whatever time the purge took. Then the provision (Bootstrap, as the provision API does)
// must succeed and:
//   - the cluster is whole within 300 s: every node Synced in one Primary component;
//   - exactly one node runs with the empty member list: the node it bootstrapped;
//   - no node is in a Primary component of another cluster (#2191).
func (regtest *RegTest) TestGaleraProvisionAfterUnprovision(cl *cluster.Cluster, conf string, test *cluster.Test) bool {
	const name = "GaleraProvisionAfterUnprovision"
	logf := func(format string, args ...interface{}) {
		cl.LogModulePrintf(cl.Conf.Verbose, config.ConstLogModGeneral, "TEST", format, args...)
	}
	fail := func(format string, args ...interface{}) bool {
		logf("FAIL %s: %s", name, fmt.Sprintf(format, args...))
		return false
	}
	if !galeraGate(cl, name) {
		return false
	}
	switch cl.Conf.ProvOrchestrator {
	case config.ConstOrchestratorOpenSVC, config.ConstOrchestratorKubernetes, config.ConstOrchestratorLocalhost:
	default:
		test.SkipReason = fmt.Sprintf("orchestrator %s does not provision", cl.Conf.ProvOrchestrator)
		return false
	}
	n := len(cl.Servers)
	tick := time.Duration(cl.Conf.MonitoringTicker) * time.Second
	if tick <= 0 {
		tick = 2 * time.Second
	}

	logf("%s: unprovisioning %s", name, cl.Name)
	if err := cl.Unprovision(); err != nil {
		return fail("unprovision: %s", err)
	}
	if err := cl.WaitClusterStop(); err != nil {
		return fail("the cluster did not stop: %s", err)
	}
	if err := waitOpenSVCServicesGone(cl, provisionReplicationUserWait); err != nil {
		return fail("%s", err)
	}
	// the window of #2643: each node Suspect, its failure count restarted, as the unprovision does
	for _, s := range cl.Servers {
		s.FailCount = 0
	}
	var notSuspect string
	if !waitFor(3*tick+5*time.Second, func() bool { notSuspect = galeraNotSuspect(cl); return notSuspect == "" }) {
		return fail("the nodes did not go Suspect after the unprovision: %s", notSuspect)
	}
	logf("%s: every node Suspect, its failure counter not spent: provisioning %s", name, cl.Name)
	if err := cl.Bootstrap(); err != nil {
		return fail("provisioning right after the unprovision: %s", err)
	}

	var err error
	if !waitFor(300*time.Second, func() bool { _, err = galeraHealthy(cl, n); return err == nil }) {
		return fail("the provisioned cluster is not whole 300s after its provision: %s", err)
	}
	var boot []*cluster.ServerMonitor
	if !waitFor(60*time.Second, func() bool { boot, err = galeraBootstrappedNodes(cl); return err == nil }) {
		return fail("%s", err)
	}
	if len(boot) != 1 {
		var urls []string
		for _, s := range boot {
			urls = append(urls, s.URL)
		}
		return fail("%d nodes run with the empty member list (%s), want exactly one", len(boot), strings.Join(urls, ", "))
	}
	uuid := boot[0].Status.Get("WSREP_CLUSTER_STATE_UUID")
	if second := galeraSecondPrimary(cl, uuid); second != "" {
		return fail("two clusters: %s", second)
	}
	logf("PASS %s: provisioned while every node was Suspect: %s bootstrapped cluster %s, %d nodes Synced in one Primary component", name, boot[0].URL, uuid, n)
	return true
}

// galeraNotSuspect names a node the monitor does not see Suspect, "" when every node is.
func galeraNotSuspect(cl *cluster.Cluster) string {
	for _, s := range cl.Servers {
		if !s.IsSuspect() {
			return s.URL + " " + s.State
		}
	}
	return ""
}
