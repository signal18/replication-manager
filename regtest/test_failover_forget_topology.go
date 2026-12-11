// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package regtest

import (
	"sync"
	"time"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
)

// TestFailoverForgetTopologyDuringPromotion forgets the topology (ForgetTopology: the restart of the
// monitoring four failover regtests simulate) the moment a failover has elected its replica, while
// it promotes it. Those tests forgot it after a fixed sleep, before or during the failover by
// timing: during it, the promotion lost its master (a nil dereference in MasterFailover,
// testFailoverSemisyncAutoRejoinSafeMSMXXXRMXMS on dev3, #2508's regtest run). The forget must take
// effect once the failover has ended and counted; the monitoring then finds its elected master
// again, writable, with no second failover. The old master is started again and rejoins.
func (regtest *RegTest) TestFailoverForgetTopologyDuringPromotion(cluster *cluster.Cluster, conf string, test *cluster.Test) bool {
	fail := func(format string, args ...interface{}) bool {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "forget topology during a promotion: "+format, args...)
		return false
	}
	oldMaster := cluster.GetMaster()
	if oldMaster == nil || len(cluster.GetSlaves()) == 0 {
		return fail("needs a master and a replica")
	}
	cluster.SetFailoverCtr(0)
	cluster.SetFailSync(false)
	cluster.SetInteractive(false)
	cluster.SetRplChecks(false)
	cluster.SetRejoin(true)
	cluster.SetRejoinFlashback(true)
	cluster.SetRejoinDump(true)
	cluster.SetFailTime(0)
	cluster.SetFailRestartUnsafe(false)
	// the promotion lasts at least this wait (failoverProxiesWaitMonitor): far longer than the poll below
	cluster.Conf.SwitchSlaveWaitRouteChange = 3

	restore := func() {
		wg := new(sync.WaitGroup)
		wg.Add(1)
		go cluster.WaitRejoin(wg)
		cluster.StartDatabaseService(oldMaster)
		wg.Wait()
	}

	// the forget is asked as soon as the failover has set the master pointer on its elected
	// replica: the promotion of that replica is still to run
	type forgot struct {
		elected    string
		err        error
		inFailover bool
		failovers  int
	}
	asked := make(chan forgot, 1)
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		poll := time.NewTicker(5 * time.Millisecond)
		defer poll.Stop()
		for {
			select {
			case <-stop:
				return
			case <-poll.C:
			}
			m := cluster.GetMaster()
			if !cluster.IsInFailover() || m == nil || m.URL == oldMaster.URL {
				continue
			}
			err := cluster.ForgetTopology()
			asked <- forgot{elected: m.URL, err: err, inFailover: cluster.IsInFailover(), failovers: cluster.GetFailoverCtr()}
			return
		}
	}()

	cluster.StopDatabaseService(oldMaster)
	var f forgot
	select {
	case f = <-asked:
	case <-time.After(3 * time.Minute):
		restore()
		return fail("no failover elected a replica within 3 minutes of stopping %s", oldMaster.URL)
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "TEST", "forget topology during a promotion: asked while %s was promoted; it took effect with %d failover(s) counted, failover state %t, error %v", f.elected, f.failovers, f.inFailover, f.err)
	if f.err != nil {
		restore()
		return fail("the forget asked during a failover run by the monitoring was refused: %s", f.err)
	}
	if f.inFailover || f.failovers != 1 {
		restore()
		return fail("the forget took effect inside the failover that promoted %s (%d failover(s) counted, failover state %t)", f.elected, f.failovers, f.inFailover)
	}

	// the monitoring finds the master again: the elected one, writable, and no second failover
	deadline := time.Now().Add(time.Minute)
	for cluster.GetMaster() == nil {
		if time.Now().After(deadline) {
			restore()
			return fail("no master found again within a minute of the forget")
		}
		time.Sleep(time.Second)
	}
	time.Sleep(10 * time.Second)
	m := cluster.GetMaster()
	if m == nil || m.URL != f.elected {
		found := "none"
		if m != nil {
			found = m.URL
		}
		restore()
		return fail("the master after the forget is %s, the failover elected %s", found, f.elected)
	}
	if m.IsReadOnly() {
		restore()
		return fail("the elected master %s is read-only after the forget", m.URL)
	}
	if n := cluster.GetFailoverCtr(); n != 1 {
		restore()
		return fail("%d failovers counted after the forget, one expected", n)
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "TEST", "forget topology during a promotion: the failover ended, then the forget; %s found again as master, writable: PASS", m.URL)

	restore()
	time.Sleep(5 * time.Second)
	for _, s := range cluster.GetSlaves() {
		if s.IsReplicationBroken() {
			return fail("replica %s does not replicate after the old master's rejoin", s.URL)
		}
	}
	return true
}
