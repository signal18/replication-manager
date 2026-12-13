// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package regtest

import (
	"fmt"
	"time"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
)

// TestActiveRestartAfterPeerFailover (#2538): the active replication-manager stops together with its
// master; the standby, alone, wins the arbitration and fails over to the replica; the old active
// starts again while its old master is still down. When both are standby after the restart, the main
// instance (lower arbitration id) takes Active back. Its fresh discovery found no master: the elected
// server is no replica (the promotion ended its link) and has no replica (the old master is down), so
// no replica proves it, and the cluster stayed without a master (ERR00012, ERR00021), unmonitored,
// until the old master came back. The active must take its peer's election: the master its peer
// elected is its master once the servers agree.
//
// Run it by name, on the active replication-manager of an arbitrated pair (arbitration-external, a
// peer, an arbitrator), on a master-slave cluster of two MariaDB or MySQL servers, the master and its
// replica replicating: /api/clusters/<cluster>/tests/actions/run/testActiveRestartAfterPeerFailover
//
//  1. This replication-manager stops with its master: its monitoring of the cluster paused, its
//     peer heartbeat dark (the peer sees it gone), its arbitrator link cut (the arbitrator no longer
//     hears it), the master's database stopped.
//  2. The peer, alone, must win the arbitration and fail over to the replica: its failover history
//     names the old master and the replica, newer than the test.
//  3. This replication-manager starts again, the old master still down: its heartbeat and arbitrator
//     link back, then a fresh start of the cluster (ReloadConfig: new monitors, the master forgotten,
//     as testFirstArming* do) and its monitoring resumed.
//  4. It must be active again, its peer standby, and its master the server its peer elected, with no
//     failover of its own and ERR00012 closed.
//  5. The old master starts again and must rejoin as a replica of the elected master.
//
// The cluster ends with the replica as master and the old master as its replica.
//
// The restart is simulated in the process, as the forget-topology tests do: the monitoring paused all along
// never ran the split's arbitration, as a stopped process does not, and ReloadConfig builds new server
// monitors and forgets the master. A real restart also resets what ReloadConfig keeps (SplitBrainStartTs,
// sticky from an earlier split of the process, which the peer's election, newer, passes): the lab run of the
// same sequence with the process killed and started again covers the real restart.
func (regtest *RegTest) TestActiveRestartAfterPeerFailover(cl *cluster.Cluster, conf string, test *cluster.Test) bool {
	const label = "testActiveRestartAfterPeerFailover"
	const (
		cut            = 10 * time.Minute // the heartbeat and arbitrator cuts, restored by the test (their own timers end them otherwise)
		peerFailover   = 5 * time.Minute  // the peer sees the split, wins the arbitration, sees the master failed and fails over
		restartTakesUp = 2 * time.Minute  // the restarted instance is active and monitors the elected master
		oldMasterBack  = 5 * time.Minute  // the old master starts and rejoins
	)
	logf := func(format string, args ...interface{}) {
		cl.LogModulePrintf(cl.Conf.Verbose, config.ConstLogModGeneral, "TEST", label+": "+format, args...)
	}
	fail := func(format string, args ...interface{}) bool {
		cl.LogModulePrintf(cl.Conf.Verbose, config.ConstLogModGeneral, "TEST", "FAIL "+label+": "+format, args...)
		return false
	}

	// What the test exercises, SKIP otherwise.
	if SimulateHeartbeatFailure == nil || RestoreHeartbeat == nil || GetPeerIsActive == nil || GetPeerLastElection == nil {
		test.SkipReason = "needs the arbitration peer hooks of the server"
		return false
	}
	if !cl.Conf.Arbitration || cl.Conf.ArbitrationPeerHosts == "" {
		test.SkipReason = "needs arbitration-external and an arbitration peer"
		return false
	}
	if n := len(cl.GetServers()); n != 2 {
		test.SkipReason = fmt.Sprintf("needs exactly 2 database servers (a master and its replica), the cluster has %d", n)
		return false
	}
	if target := cl.GetTopologyTarget(); target != config.TopoMasterSlave || cl.Conf.ActivePassive {
		test.SkipReason = "needs topology-target master-slave, the cluster has " + target
		return false
	}

	// The pair and the cluster at start: a broken setup FAILs.
	if !cl.IsActive() {
		return fail("this replication-manager must be the active one at start (status %s)", cl.Status)
	}
	if cl.IsSplitBrain {
		return fail("a split brain is in progress at start")
	}
	if peerActive, err := GetPeerIsActive(cl.Name); err != nil || peerActive {
		return fail("the peer must answer and be standby at start (active %t, error %v)", peerActive, err)
	}
	master := cl.GetMaster()
	if master == nil || master.IsDown() || master.DBVersion == nil {
		return fail("no master answering at start")
	}
	if !master.DBVersion.IsMariaDB() && !master.DBVersion.IsMySQLOrPercona() {
		test.SkipReason = master.URL + " is neither MariaDB nor MySQL"
		return false
	}
	var replica *cluster.ServerMonitor
	for _, s := range cl.GetServers() {
		if s != nil && s.URL != master.URL {
			replica = s
		}
	}
	if replica == nil || !replica.IsSlave || !replica.IsIOThreadRunning() || !replica.IsSQLThreadRunning() {
		return fail("the replica of %s must replicate at start", master.URL)
	}
	if m, _ := cl.GetMasterFromReplication(replica); m == nil || m.URL != master.URL {
		return fail("%s must replicate from the master %s at start", replica.URL, master.URL)
	}
	masterURL, replicaURL := master.URL, replica.URL
	// the peer's last failover or switchover before the test, if any: the test's failover is newer
	_, _, lastElection, err := GetPeerLastElection(cl.Name)
	if err != nil {
		return fail("cannot read the peer's failover history: %v", err)
	}

	// The peer fails over by itself, as in the incident: automatic failover, put back at the end.
	restorePeerMode, err := peerAutomaticFailover(cl, label, logf)
	defer restorePeerMode()
	if err != nil {
		return fail("%v", err)
	}

	// 1. This replication-manager stops with its master.
	paused := cl.Conf.MonitorPause
	cl.Conf.MonitorPause = true
	cl.SimulateArbitratorFailure(cut)
	SimulateHeartbeatFailure(int64(cut / time.Second))
	linksBack := func() {
		RestoreHeartbeat()
		cl.RestoreSplitBrainSimulation()
	}
	defer func() {
		linksBack()
		cl.Conf.MonitorPause = paused
	}()
	logf("this replication-manager stops: monitoring paused, peer heartbeat dark, arbitrator link cut; stopping the master %s", masterURL)
	if err := cl.StopDatabaseService(master); err != nil {
		return fail("could not stop the master %s: %v", masterURL, err)
	}
	masterBack := false
	defer func() {
		if !masterBack {
			if s := cl.GetServerFromURL(masterURL); s != nil {
				cl.StartDatabaseService(s)
			}
		}
	}()

	// 2. The peer, alone, wins the arbitration and fails over to the replica.
	var oldMaster, elected string
	var electedAt int64
	deadline := time.Now().Add(peerFailover)
	for {
		var err error
		oldMaster, elected, electedAt, err = GetPeerLastElection(cl.Name)
		if err == nil && electedAt > lastElection {
			break
		}
		if time.Now().After(deadline) {
			return fail("the peer did not fail over within %s (its last election: %s replaced by %s at %d, error %v)", peerFailover, oldMaster, elected, electedAt, err)
		}
		time.Sleep(5 * time.Second)
	}
	if oldMaster != masterURL || elected != replicaURL {
		return fail("the peer's failover replaced %s by %s, expected %s by %s", oldMaster, elected, masterURL, replicaURL)
	}
	logf("the peer failed over alone: %s replaced by %s", masterURL, elected)

	// 3. This replication-manager starts again, the old master still down. A process that starts
	// sees its peer at once and never saw the split: the heartbeat and the arbitrator link come back
	// before the fresh start, and the monitoring, paused all along, never ran the split's arbitration.
	linksBack()
	if !waitFor(time.Minute, func() bool { return !cl.IsSplitBrain }) {
		return fail("the split brain is still seen a minute after the peer heartbeat came back")
	}
	logf("this replication-manager starts again (fresh start of the cluster: new monitors, the master forgotten), %s still down", masterURL)
	cl.ReloadConfig(*cl.Conf)
	failovers := cl.FailoverCtr // the restart's baseline: any failover of this replication-manager from now on is a fault
	cl.Conf.MonitorPause = paused

	// 4. Active again, the peer standby, the master the one the peer elected.
	if !waitFor(restartTakesUp, cl.IsActive) {
		return fail("this replication-manager is not active again %s after its restart (status %s)", restartTakesUp, cl.Status)
	}
	if !waitFor(restartTakesUp, func() bool {
		m := cl.GetMaster()
		return m != nil && m.URL == elected && m.State == "Master"
	}) {
		got := "none"
		if m := cl.GetMaster(); m != nil {
			got = m.URL + " (" + m.State + ")"
		}
		return fail("%s after its restart, this replication-manager monitors the master %s; its peer elected %s (ERR00012 open %t, ERR00021 open %t) (#2538)",
			restartTakesUp, got, elected, cl.StateMachine.IsInState("ERR00012"), cl.StateMachine.IsInState("ERR00021"))
	}
	from := cl.StateMachine.GetHeartbeats()
	if !waitFor(restartTakesUp, func() bool { return cl.StateMachine.GetHeartbeats() >= from+2 }) {
		return fail("no monitoring tick ran in %s", restartTakesUp)
	}
	if cl.StateMachine.IsInState("ERR00012") {
		return fail("ERR00012 is open with the master %s known", elected)
	}
	if !waitFor(restartTakesUp, func() bool {
		peerActive, err := GetPeerIsActive(cl.Name)
		return err == nil && !peerActive
	}) {
		return fail("the peer is not standby %s after this replication-manager is active again", restartTakesUp)
	}
	if cl.FailoverCtr != failovers {
		return fail("this replication-manager failed over after its restart (%d failovers, %d at the restart)", cl.FailoverCtr, failovers)
	}
	// the peer's crash is kept here once the master is set: the old master's rejoin takes it
	kept := false
	for _, cr := range cl.GetCrashes() {
		if cr != nil && cr.URL == masterURL && cr.ElectedMasterURL == elected {
			kept = true
		}
	}
	if !kept {
		return fail("the peer's crash (%s replaced by %s) is not kept here for the old master's rejoin", masterURL, elected)
	}
	if s := cl.GetServerFromURL(masterURL); s == nil || !s.IsFailed() {
		state := "unknown"
		if s != nil {
			state = s.State
		}
		return fail("the old master %s must still be down (state %s)", masterURL, state)
	}
	logf("active again with the master %s its peer elected, %s down, the peer standby, no failover of its own", elected, masterURL)

	// 5. The old master starts again and rejoins under the elected master.
	old := cl.GetServerFromURL(masterURL)
	if err := cl.StartDatabaseService(old); err != nil {
		return fail("could not start the old master %s: %v", masterURL, err)
	}
	masterBack = true
	if !waitFor(oldMasterBack, func() bool {
		s := cl.GetServerFromURL(masterURL)
		if s == nil || !s.IsSlave || s.State != "Slave" {
			return false
		}
		m, _ := cl.GetMasterFromReplication(s)
		return m != nil && m.URL == elected
	}) {
		state := "unknown"
		if s := cl.GetServerFromURL(masterURL); s != nil {
			state = s.State
		}
		return fail("the old master %s did not rejoin as a replica of %s within %s (state %s)", masterURL, elected, oldMasterBack, state)
	}
	logf("the old master %s rejoined as a replica of %s", masterURL, elected)
	return true
}
