// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package regtest

import (
	"github.com/signal18/replication-manager/cluster"
)

// The saved master when the master changed meanwhile, and at the first start after an upgrade (#2508,
// test_saved_master.go has the third test and the helpers). Run by name on a master and its replicas
// (MariaDB or MySQL, topology-target master-slave), SKIP on any other cluster.
//
//   - testSavedMasterChanged (a master and two replicas or more): the saved master is frozen
//     (FreezeSavedMaster), as when replication-manager is stopped, and a switchover promotes a replica
//     and points the old master and the other replicas to it; then a fresh start: the saved master, now
//     a replica, is dropped (WARN0389) and the new master is armed from its replicas, then saved.
//   - testSavedMasterUpgrade: the first start after an upgrade from a release that saved no master
//     (ForgetSavedMasterAsUpgrade), every replica stopped: the master, the only server answering and not a
//     replica, is armed (CINF0045) and saved; the replicas are started again at the end.

// TestSavedMasterChanged: a master changed while the saved one was not updated is not re-declared: the
// new master is armed from its replicas.
func (regtest *RegTest) TestSavedMasterChanged(cl *cluster.Cluster, conf string, test *cluster.Test) bool {
	fa := firstArming{cl: cl, name: "testSavedMasterChanged"}
	if why := fa.replicatedShape(); why != "" {
		test.SkipReason = why
		return false
	}
	if len(cl.GetServers()) < 3 {
		test.SkipReason = "needs a master and two replicas: the new master is proven by a replica other than the old master"
		return false
	}
	old := cl.GetMaster().URL
	if !fa.savedOnDisk(old) {
		return false
	}
	cl.FreezeSavedMaster()
	cl.SwitchoverWaitTest()
	m := cl.GetMaster()
	if m == nil || m.URL == old {
		return fa.fail("the switchover left the master on %v", m)
	}
	elected := m.URL
	if !waitFor(firstArmingWait, func() bool { return fa.replicatedShape() == "" }) {
		return fa.fail("the servers do not replicate from %s after the switchover: %s", elected, fa.replicatedShape())
	}
	if saved := cl.GetSavedMaster(); saved != old {
		return fa.fail("the saved master moved while it was frozen: %q", saved)
	}
	fa.logf("%s promoted, %s replicates from it; the saved master is still %s", elected, old, old)

	fa.freshStart(*cl.Conf)
	if !waitFor(firstArmingWait, func() bool { m := cl.GetMaster(); return m != nil && m.URL == elected }) {
		got := "none"
		if m := cl.GetMaster(); m != nil {
			got = m.URL
		}
		return fa.fail("the master after the fresh start is %s, want %s, the master its replicas prove", got, elected)
	}
	if !fa.ticked() {
		return fa.fail("no monitoring tick ran in %s", firstArmingWait)
	}
	if !cl.StateMachine.IsInState("WARN0389") {
		return fa.fail("the saved master %s, now a replica, was not dropped with WARN0389", old)
	}
	if m := cl.GetMaster(); m == nil || m.URL != elected {
		return fa.fail("%s not kept as master", elected)
	}
	if !fa.savedOnDisk(elected) {
		return false
	}
	tlsLogf(cl, "PASS %s: the saved master %s, a replica of %s after a switchover it did not save, dropped (WARN0389), %s armed from its replicas and saved",
		fa.name, old, elected, elected)
	return true
}

// TestSavedMasterUpgrade: the first start after an upgrade from a release that saved no master, the
// replicas down, arms the master: the only server answering, not a replica.
func (regtest *RegTest) TestSavedMasterUpgrade(cl *cluster.Cluster, conf string, test *cluster.Test) (ok bool) {
	fa := firstArming{cl: cl, name: "testSavedMasterUpgrade"}
	if why := fa.replicatedShape(); why != "" {
		test.SkipReason = why
		return false
	}
	master := cl.GetMaster().URL
	replicas := fa.replicasOf(master)
	fa.logf("master %s, replicas %v", master, replicas)
	stopped, down := fa.stopReplicas(master, replicas)
	defer func() {
		if !fa.startReplicas(stopped, master) {
			ok = false
		}
	}()
	if !down {
		return false
	}
	cl.ForgetSavedMasterAsUpgrade()
	if !fa.armedWithReplicasDown(master, "CINF0045") {
		return false
	}
	if cl.StateMachine.IsInState("CINF0044") {
		return fa.fail("CINF0044 (saved master re-declared) open: the upgrade start has no saved master")
	}
	if !fa.savedOnDisk(master) {
		return false
	}
	tlsLogf(cl, "PASS %s: first start after an upgrade with the replicas %v down: %s, the only server answering, armed (CINF0045) and saved", fa.name, replicas, master)
	return true
}
