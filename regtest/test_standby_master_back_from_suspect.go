// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package regtest

import (
	"fmt"
	"time"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
)

// TestStandbyMasterBackFromSuspect (#2544): one failed check of the master (a name lookup timeout, a
// refused connection: fewer failures than failover-falsepositive-ping-counter) puts it Suspect. Once
// it answers again, the monitor must show it Master within two checks, its failure count back to 0:
// the same master, no failover. The topology discovery puts it back: the last-non-slave branch sets
// the master it knows master again at every pass (SetMaster), on the active and on the standby alike
// (one designation for both since #2544, as up to v3.1.42); the next check that reads it resets its
// count. From GH-1847 (v3.1.43) a standby ran a designation of its own (standbyDesignateMaster), which
// returned when its candidate already was its master: it kept it Suspect for good, with its count,
// and each later blip brought it closer to Failed. The master change time is not asserted: SetMaster
// on a server that is not Master records one (#1793), on the active and the standby alike.
//
// The blip is the split-brain simulator's cut of this replication-manager's connection to the master
// (SimulateServerFailure): the real check fails, nothing is cut on the network or on the database,
// the other replication-manager of a pair is not affected. The cut is lifted as soon as the check has
// failed once.
//
// On an arbitrated cluster the test runs on the standby, by name through the standby's API; the
// active skips it. On a cluster without arbitration this replication-manager plays the standby for
// the first phase (status standby: the code path of a standby, which never re-designates its master
// nor fails over) and is put back active for the second phase, the same blip as active (it passed
// before the fix: non-regression).
func (regtest *RegTest) TestStandbyMasterBackFromSuspect(cl *cluster.Cluster, conf string, test *cluster.Test) bool {
	logf := func(format string, args ...interface{}) {
		cl.LogModulePrintf(cl.Conf.Verbose, config.ConstLogModGeneral, "TEST", "testStandbyMasterBackFromSuspect: "+format, args...)
	}
	skip := func(format string, args ...interface{}) bool {
		test.SkipReason = fmt.Sprintf(format, args...)
		return false
	}
	// One failed check, and possibly a second one when the cut is lifted while a check is in
	// flight: both must stay below the count that declares the master Failed (and fails it over).
	if cl.Conf.MaxFail < 3 {
		return skip("failover-falsepositive-ping-counter is %d: one or two failed checks of the master must stay below it", cl.Conf.MaxFail)
	}
	if cl.IsSplitBrain || cl.IsFailedArbitrator || cl.IsInFailover() {
		return skip("the cluster must be calm at the start (split brain %t, failed arbitrator %t, in failover %t)", cl.IsSplitBrain, cl.IsFailedArbitrator, cl.IsInFailover())
	}
	if cl.Conf.Arbitration && cl.IsActive() {
		return skip("arbitrated cluster: this replication-manager is the active, run the test by name on the standby")
	}
	tick := time.Duration(cl.Conf.MonitoringTicker) * time.Second
	if tick <= 0 {
		tick = 2 * time.Second
	}
	// a check lasts at most its connect timeout
	check := tick + time.Duration(cl.Conf.Timeout)*time.Second
	healthy := func() (*cluster.ServerMonitor, bool) {
		m := cl.GetMaster()
		return m, m != nil && m.State == "Master" && m.FailCount == 0
	}
	if !blipPoll(3*check, func() bool { _, ok := healthy(); return ok }) {
		if m := cl.GetMaster(); m != nil {
			return skip("prerequisite not established: master %s is %s with a failure count of %d", m.URL, m.State, m.FailCount)
		}
		return skip("prerequisite not established: no master")
	}

	// phase: one failed check of the master, then the master answers again. standby: this
	// replication-manager must stay standby for the whole phase.
	statusKept := true
	phase := func(role string, standby bool) bool {
		var m *cluster.ServerMonitor
		if !blipPoll(3*check, func() bool { var ok bool; m, ok = healthy(); return ok }) {
			if m == nil {
				logf("%s: no master before the blip", role)
			} else {
				logf("%s: master %s is not healthy before the blip (%s, failure count %d)", role, m.URL, m.State, m.FailCount)
			}
			return false
		}
		watch := func(cond func() bool) func() bool {
			return func() bool {
				if standby && cl.IsActive() {
					statusKept = false
					return true // nothing to prove any more: the code path is the active's
				}
				return cond()
			}
		}
		changeTs, failovers := cl.MasterChangeTs, cl.FailoverCtr
		cl.SimulateServerFailure(m.URL, 60*time.Second)
		cut := true
		defer func() {
			if cut {
				cl.RestoreSplitBrainSimulation()
			}
		}()
		if !blipPoll(3*check, watch(func() bool { return m.FailCount >= 1 })) {
			logf("%s: the check of master %s never failed under the cut (%s)", role, m.URL, m.State)
			return false
		}
		cl.RestoreSplitBrainSimulation()
		cut = false
		lifted := time.Now()
		if !statusKept {
			return false
		}
		logf("%s: the check of master %s failed (%s, failure count %d of %d), cut lifted", role, m.URL, m.State, m.FailCount, cl.Conf.MaxFail)
		// the discovery sets it master again, the next check that reads it resets its count; the
		// check in flight when the cut was lifted may still fail once
		back := blipPoll(2*check+time.Second, watch(func() bool { return m.State == "Master" && m.FailCount == 0 }))
		took := time.Since(lifted).Round(100 * time.Millisecond)
		if !statusKept {
			return false
		}
		if !back {
			logf("%s: master %s still %s with a failure count of %d, %s after it answers again (#2544)", role, m.URL, m.State, m.FailCount, took)
			return false
		}
		if cur := cl.GetMaster(); cur == nil || cur.URL != m.URL {
			logf("%s: the master changed during the blip (was %s)", role, m.URL)
			return false
		}
		if cl.FailoverCtr != failovers {
			logf("%s: a failover ran during the blip (counter %d -> %d)", role, failovers, cl.FailoverCtr)
			return false
		}
		logf("%s: master %s Master again with a failure count of 0, %s after it answers again (master change time %d -> %d)", role, m.URL, took, changeTs, cl.MasterChangeTs)
		return true
	}
	statusLost := func() bool {
		return skip("this replication-manager was put back active during the standby phase (by its server-level status): run the test by name on the standby of an arbitrated pair")
	}

	if cl.Conf.Arbitration {
		// the standby of an arbitrated pair
		ok := phase("standby", true)
		if !statusKept {
			return statusLost()
		}
		return ok
	}
	// no arbitration: this replication-manager plays the standby for the first phase
	status := cl.Status
	cl.SetActiveStatus(cluster.ConstMonitorStandby)
	defer cl.SetActiveStatus(status)
	if !phase("standby", true) {
		if !statusKept {
			return statusLost()
		}
		return false
	}
	if status != cluster.ConstMonitorActif {
		return true
	}
	cl.SetActiveStatus(cluster.ConstMonitorActif)
	return phase("active", false)
}

// blipPoll polls cond every 100 ms until it holds or the timeout expires: the cut of the blip is
// lifted as soon as the check failed once.
func blipPoll(timeout time.Duration, cond func() bool) bool {
	for deadline := time.Now().Add(timeout); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if cond() {
			return true
		}
	}
	return cond()
}
