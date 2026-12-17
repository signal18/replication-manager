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

// provisionStoppedState is the state of a full provisioning that stopped before its end (#2642).
const provisionStoppedState = "WARN0391"

// TestProvisionNodeNeverAnswers (#2642): a full provisioning whose database never answers fails
// without stopping the monitoring of the cluster. The cluster is unprovisioned, then provisioned
// (Bootstrap, as the provision API does) with its last server unreachable for
// replication-manager: its checks fail (SimulateServerFailure, the per-server cut of the
// split-brain simulator; its service is provisioned and runs) and the monitor holds no
// connection pool to it, as for a server that never answered since the monitor started (a new
// cluster, a server added, a restart). WaitDatabaseCanConn waits for that pool, which an
// unprovision keeps from the server's previous life, so the pool is dropped. Then:
//   - the provisioning returns an error naming that server;
//   - the failover state of the provisioning is gone when it returns. Before #2642 it stayed until
//     another provisioning or a restart: no topology discovery, no refresh of the servers, no
//     failover check (ERR00001) for that cluster;
//   - within a few ticks the monitor runs the cluster again: WARN0391 open and naming the server,
//     ERR00001 closed;
//   - with the server reachable, the cluster unprovisioned and provisioned again: the
//     provisioning reaches its end, WARN0391 closes, the master and its replicas replicate.
func (regtest *RegTest) TestProvisionNodeNeverAnswers(cl *cluster.Cluster, conf string, test *cluster.Test) bool {
	const name = "ProvisionNodeNeverAnswers"
	logf := func(format string, args ...interface{}) {
		cl.LogModulePrintf(cl.Conf.Verbose, config.ConstLogModGeneral, "TEST", format, args...)
	}
	fail := func(format string, args ...interface{}) bool {
		logf("FAIL %s: %s", name, fmt.Sprintf(format, args...))
		return false
	}
	switch cl.Conf.ProvOrchestrator {
	case config.ConstOrchestratorOpenSVC, config.ConstOrchestratorKubernetes, config.ConstOrchestratorLocalhost:
	default:
		test.SkipReason = fmt.Sprintf("orchestrator %s does not provision", cl.Conf.ProvOrchestrator)
		return false
	}
	if len(cl.Servers) < 2 {
		test.SkipReason = "needs a master and a replica"
		return false
	}
	target := cl.Servers[len(cl.Servers)-1]
	tick := time.Duration(cl.Conf.MonitoringTicker) * time.Second
	if tick <= 0 {
		tick = 2 * time.Second
	}
	// WaitDatabaseCanConn waits monitoring-wait-retry ticks, a serialized provisioning as many
	// again for each start: the cut outlives them (the simulator bounds it at 15 minutes)
	cut := time.Duration(cl.Conf.MonitorWaitRetry) * tick * time.Duration(len(cl.Servers)+2)
	defer cl.RestoreSplitBrainSimulation()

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
	cl.SimulateServerFailure(target.URL, cut)
	// one tick for the cut to take the server down, then no pool: the server never answered
	time.Sleep(tick)
	dropMonitoringPool(target)

	logf("%s: provisioning %s with %s unreachable for %s", name, cl.Name, target.URL, cut)
	start := time.Now()
	err := cl.Bootstrap()
	if err == nil {
		return fail("the provisioning reached its end with %s unreachable: nothing was tested", target.URL)
	}
	logf("%s: the provisioning failed after %s: %s", name, time.Since(start).Round(time.Second), err)
	if !strings.Contains(err.Error(), target.URL) {
		return fail("the error does not name %s, which never answered: %s", target.URL, err)
	}
	if cl.StateMachine.IsInFailover() {
		return fail("the failover state of the failed provisioning is left: the monitor skips the topology of %s until another provisioning or a restart", cl.Name)
	}
	var why string
	if !waitFor(5*tick+10*time.Second, func() bool { why = provisionMonitoredAgain(cl, target); return why == "" }) {
		return fail("the cluster is not monitored again %s after the failed provisioning: %s", 5*tick+10*time.Second, why)
	}
	logf("%s: monitored again after the failed provisioning: no failover state, ERR00001 closed, %s open", name, provisionStoppedState)

	// the server reachable again: from scratch, the provisioning reaches its end. The cluster is
	// unprovisioned first, while the cut still holds: the server never answers in between, so no
	// rejoin of it runs
	logf("%s: unprovisioning %s, then provisioning it with every server reachable", name, cl.Name)
	if err := cl.Unprovision(); err != nil {
		return fail("unprovision: %s", err)
	}
	if err := cl.WaitClusterStop(); err != nil {
		return fail("the cluster did not stop: %s", err)
	}
	if err := waitOpenSVCServicesGone(cl, provisionReplicationUserWait); err != nil {
		return fail("%s", err)
	}
	cl.RestoreSplitBrainSimulation()
	if err := cl.Bootstrap(); err != nil {
		return fail("provisioning with every server reachable: %s", err)
	}
	if !waitFor(provisionReplicationUserWait, func() bool { why = provisionedWhole(cl); return why == "" }) {
		return fail("after the provisioning with every server reachable: %s", why)
	}
	logf("PASS %s: a provisioning with %s unreachable failed naming it, left no failover state and %s open; the next one reached its end and closed it", name, target.URL, provisionStoppedState)
	return true
}

// dropMonitoringPool leaves the monitor without a connection pool to s, as for a server that never
// answered since the monitor started. The checks of s must fail meanwhile (SimulateServerFailure):
// a check that connects makes a new pool.
func dropMonitoringPool(s *cluster.ServerMonitor) {
	if s.Conn != nil {
		s.Conn.Close()
		s.Conn = nil
	}
}

// provisionMonitoredAgain says why the cluster is not monitored again after a provisioning that
// stopped on target, "" when it is: no failover state, ERR00001 closed, WARN0391 open naming target.
func provisionMonitoredAgain(cl *cluster.Cluster, target *cluster.ServerMonitor) string {
	if cl.StateMachine.IsInFailover() {
		return "failover state set"
	}
	if cl.StateMachine.IsInState("ERR00001") {
		return "ERR00001 (monitor freeze) open"
	}
	for _, s := range cl.StateMachine.GetLastTickStates() {
		if s.ErrKey == provisionStoppedState {
			if !strings.Contains(s.ErrDesc, target.URL) {
				return fmt.Sprintf("%s open without naming %s: %s", provisionStoppedState, target.URL, s.ErrDesc)
			}
			return ""
		}
	}
	return provisionStoppedState + " not open"
}

// provisionedWhole says what is missing from a cluster provisioned whole, "" when nothing is: the
// state of a provisioning that stopped closed, a master, every other server its replica,
// replicating.
func provisionedWhole(cl *cluster.Cluster) string {
	if cl.StateMachine.IsInState(provisionStoppedState) {
		return provisionStoppedState + " still open"
	}
	master := cl.GetMaster()
	if master == nil || master.IsDown() {
		return "no master up"
	}
	slaves := cl.GetSlaves()
	if len(slaves) != len(cl.Servers)-1 {
		return fmt.Sprintf("%d replicas, want %d", len(slaves), len(cl.Servers)-1)
	}
	for _, s := range slaves {
		if s.IsDown() || s.IsReplicationBroken() {
			return "replica " + s.URL + " not replicating"
		}
	}
	return ""
}
