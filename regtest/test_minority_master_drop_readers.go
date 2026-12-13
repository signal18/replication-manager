// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package regtest

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
)

// TestMinorityMasterDropReaders: in a split brain where it cannot confirm authority, the minority fail-safe
// detaches the master (cluster_split.go) while the tick's parallel phase reads it: MonitorVariablesDiff every
// 30 ticks, the schema diff, the backup checks. A reader that had just seen the master read it again as nil,
// and the monitor process stopped on a nil pointer: on a lab pair, the standby stopped in its failover
// window, and no failover happened.
//
// Run it on the STANDBY of an arbitrated pair (arbitration-external, a peer, an arbitrator), on a
// master-slave cluster: /api/clusters/<cluster>/tests/actions/run/testMinorityMasterDropReaders
// It is in the all list and SKIP on the active.
//
//  1. This standby loses its peer both ways and its arbitrator (the split-brain simulator: its inbound
//     heartbeat dark, the peer's inbound heartbeat dark, its arbitrator link cut): a real split brain in which
//     it cannot confirm authority, so its minority fail-safe detaches the master.
//  2. Three times, its arbitrator link comes back until the master is known again, then is cut again until the
//     fail-safe detaches it again. All along, the readers of the tick run without a pause, as the tick runs them
//     but all the time: MonitorVariablesDiff, CompareSchemaBetweenMasterAndSlave, GetBackupServer.
//  3. The links come back: the split must end, the master must be known again, this instance standby, its
//     peer active, no failover on either side.
//
// Without the fix, the process stops in step 2 (nil pointer dereference in MonitorVariablesDiff) and the test
// never answers. The peer stays active with the master; no replication channel is touched. The master flips
// read-only and back while the test runs: the minority fail-safe of this standby sets it read-only, the active
// sets it writable again (a real partition cuts the minority from the majority's servers).
func (regtest *RegTest) TestMinorityMasterDropReaders(cl *cluster.Cluster, conf string, test *cluster.Test) bool {
	const label = "testMinorityMasterDropReaders"
	const (
		cut        = 5 * time.Minute  // every cut of the test, restored by it (their own timers end them otherwise)
		splitSeen  = 90 * time.Second // the peer heartbeat times out: split brain
		masterMove = 45 * time.Second // the fail-safe detaches the master, or the discovery finds it again
		cycles     = 3                // master detached, found again, detached again...
		calmBack   = 2 * time.Minute  // the split ends and the master is known again
	)
	logf := func(format string, args ...interface{}) {
		cl.LogModulePrintf(cl.Conf.Verbose, config.ConstLogModGeneral, "TEST", label+": "+format, args...)
	}
	fail := func(format string, args ...interface{}) bool {
		cl.LogModulePrintf(cl.Conf.Verbose, config.ConstLogModGeneral, "TEST", "FAIL "+label+": "+format, args...)
		return false
	}

	// What the test exercises, SKIP otherwise.
	if SimulateHeartbeatFailure == nil || RestoreHeartbeat == nil || SimulatePeerFailure == nil || SimulatePeerRestore == nil || GetPeerIsActive == nil {
		test.SkipReason = "needs the arbitration peer hooks of the server"
		return false
	}
	if !cl.Conf.Arbitration || cl.Conf.ArbitrationPeerHosts == "" {
		test.SkipReason = "needs arbitration-external and an arbitration peer"
		return false
	}
	if !cl.IsTopologyTargetMasterSlave(cl.GetTopologyFromConf()) || cl.Conf.ActivePassive {
		test.SkipReason = "needs a master-slave topology target, the cluster has " + cl.GetTopologyTarget()
		return false
	}
	if cl.IsActive() {
		test.SkipReason = "runs on the standby of the pair: this replication-manager is active"
		return false
	}
	if cl.Conf.ArbitrationMinorityFreeze {
		test.SkipReason = "arbitration-minority-freeze is on: the minority fail-safe of this standby would hold a read lock on the master"
		return false
	}

	// The pair and the cluster at start: a broken setup FAILs.
	if cl.IsSplitBrain {
		return fail("a split brain is in progress at start")
	}
	if peerActive, err := GetPeerIsActive(cl.Name); err != nil || !peerActive {
		return fail("the peer must answer and be active at start (active %t, error %v)", peerActive, err)
	}
	master := cl.GetMaster()
	if master == nil || master.IsDown() {
		return fail("no master answering at start")
	}
	masterURL := master.URL
	failovers := cl.FailoverCtr
	var peerElectionBefore int64
	if GetPeerLastElection != nil {
		_, _, ts, err := GetPeerLastElection(cl.Name)
		if err != nil {
			return fail("cannot read the peer's failover history: %v", err)
		}
		peerElectionBefore = ts
	}
	// MonitorVariablesDiff reads nothing with monitoring-variable-diff off; RestoreConf puts it back.
	cl.Conf.MonitorVariableDiff = true

	// The readers of the tick, without a pause, until the links are back.
	stop := make(chan struct{})
	var readers sync.WaitGroup
	var reads atomic.Int64
	readers.Add(1)
	go func() {
		defer readers.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			cl.MonitorVariablesDiff()
			for _, s := range cl.GetServers() {
				cl.CompareSchemaBetweenMasterAndSlave(s)
			}
			cl.GetBackupServer()
			reads.Add(1)
			time.Sleep(time.Millisecond) // the tick's own work keeps its CPU
		}
	}()
	stopReaders := func() {
		select {
		case <-stop:
		default:
			close(stop)
		}
		readers.Wait()
	}
	defer stopReaders()

	// 1. This standby loses its peer both ways and its arbitrator.
	secs := int64(cut / time.Second)
	logf("cutting the arbitrator link and the peer heartbeat both ways (master %s)", masterURL)
	cl.SimulateArbitratorFailure(cut)
	SimulateHeartbeatFailure(secs)
	if err := SimulatePeerFailure(cl.Name, "simulate-heartbeat-failure", secs); err != nil {
		RestoreHeartbeat()
		cl.RestoreSplitBrainSimulation()
		return fail("could not darken the peer's inbound heartbeat: %v", err)
	}
	linksBack := func() {
		RestoreHeartbeat()
		cl.RestoreSplitBrainSimulation()
		if err := SimulatePeerRestore(cl.Name); err != nil {
			logf("peer cut not cleared (its own timer ends it): %v", err)
		}
	}
	defer linksBack()
	if !waitFor(splitSeen, func() bool { return cl.IsSplitBrain }) {
		return fail("no split brain %s after the peer heartbeat was cut both ways", splitSeen)
	}
	logf("split brain seen, arbitrator unreachable: the minority fail-safe detaches the master while the readers run")

	// 2. The master detached, found again, detached again.
	drops := 0
	for i := 1; i <= cycles; i++ {
		if !waitFor(masterMove, func() bool { return cl.GetMaster() == nil }) {
			return fail("cycle %d: the minority fail-safe did not detach the master within %s (master %s, status %s, IsFailedArbitrator %t)",
				i, masterMove, serverURL(cl.GetMaster()), cl.Status, cl.IsFailedArbitrator)
		}
		drops++
		logf("cycle %d: master detached by the minority fail-safe, %d reads so far", i, reads.Load())
		if i == cycles {
			break
		}
		// the arbitrator link back: the standby answers the arbitrator again and finds the master again
		cl.RestoreSplitBrainSimulation()
		if !waitFor(masterMove, func() bool { return cl.GetMaster() != nil }) {
			return fail("cycle %d: the master was not found again within %s of the arbitrator link coming back", i, masterMove)
		}
		logf("cycle %d: master %s found again, cutting the arbitrator link again", i, serverURL(cl.GetMaster()))
		cl.SimulateArbitratorFailure(cut)
	}
	if cl.Status != cluster.ConstMonitorStandby {
		return fail("this replication-manager left standby during the split (status %s)", cl.Status)
	}

	// 3. The links back: calm, the master known again, the pair as it was, no failover.
	linksBack()
	if !waitFor(calmBack, func() bool { return !cl.IsSplitBrain }) {
		return fail("the split brain is still seen %s after the links came back", calmBack)
	}
	if !waitFor(calmBack, func() bool { m := cl.GetMaster(); return m != nil && m.URL == masterURL }) {
		return fail("%s after the split, the master is %s, expected %s", calmBack, serverURL(cl.GetMaster()), masterURL)
	}
	stopReaders()
	if cl.FailoverCtr != failovers {
		return fail("this replication-manager failed over (%d failovers, %d at start)", cl.FailoverCtr, failovers)
	}
	if GetPeerLastElection != nil {
		if _, elected, ts, err := GetPeerLastElection(cl.Name); err == nil && ts > peerElectionBefore {
			return fail("the peer failed over or switched over during the test (elected %s)", elected)
		}
	}
	if !waitFor(calmBack, func() bool { peerActive, err := GetPeerIsActive(cl.Name); return err == nil && peerActive }) {
		return fail("the peer is not active %s after the split", calmBack)
	}
	if cl.IsActive() {
		return fail("this replication-manager is active after the split, its peer too")
	}
	logf("the monitor kept running: master detached %d times by the minority fail-safe during %d reads, master %s back, peer active, no failover", drops, reads.Load(), masterURL)
	return true
}
