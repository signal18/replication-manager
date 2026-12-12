// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package regtest

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/signal18/replication-manager/cluster"
)

// The saved master (#2508, rule 3): the master role survives a restart of replication-manager. These
// tests run by name on a master and its replicas (MariaDB or MySQL, topology-target master-slave, every
// other server a running replica of the master) and are SKIP on any other cluster. A fresh start is the
// cluster's start path (ReloadConfig, firstArming.freshStart): the master forgotten, new monitors.
//
//   - testSavedMasterReplicasDown: every replica stopped through the orchestrator, a fresh start must
//     arm the saved master again on the first pass or the next one, with CINF0044 open and no ERR00012.
//     The proof rule alone (4.0.1) leaves the cluster with no master until a replica answers again:
//     the test fails there. The replicas are started again at the end.
//   - testSavedMasterChanged and testSavedMasterUpgrade (test_saved_master_change.go): the master changed
//     while the saved one was not updated, and the first start after an upgrade from a release that
//     saved no master.

// savedMasterTicks: the master is armed by the first pass after a fresh start or the next one; the
// tick count read after the fresh start may include one more pass already started.
const savedMasterTicks = 3

// savedMasterOnDisk is the master clusterstate.json saves (lastMaster), "" when none. The file is read,
// never written: the config-sync gate is its only writer (T25).
func savedMasterOnDisk(cl *cluster.Cluster) (string, error) {
	b, err := os.ReadFile(filepath.Join(cl.Conf.WorkingDir, cl.Name, "clusterstate.json"))
	if err != nil {
		return "", err
	}
	var st struct {
		LastMaster string `json:"lastMaster"`
	}
	if err := json.Unmarshal(b, &st); err != nil {
		return "", err
	}
	return st.LastMaster, nil
}

// replicasOf lists the servers of the cluster other than the master.
func (fa firstArming) replicasOf(master string) []string {
	var replicas []string
	for _, s := range fa.cl.GetServers() {
		if s.URL != master {
			replicas = append(replicas, s.URL)
		}
	}
	return replicas
}

// stopReplicas stops the services of the replicas through the orchestrator and waits until none answers
// while the master does; it returns the servers stopped (every one stopped is to be started again).
func (fa firstArming) stopReplicas(master string, replicas []string) ([]string, bool) {
	var stopped []string
	for _, url := range replicas {
		if err := fa.cl.StopDatabaseService(fa.server(url)); err != nil {
			return stopped, fa.fail("stop %s: %s", url, err)
		}
		stopped = append(stopped, url)
	}
	if !waitFor(3*firstArmingWait, func() bool {
		for _, url := range replicas {
			if s := fa.server(url); s != nil && s.Conn != nil && s.Conn.Ping() == nil {
				return false
			}
		}
		return fa.answers(fa.server(master))
	}) {
		return stopped, fa.fail("the replicas %v are not all down with the master %s up", replicas, master)
	}
	fa.logf("replicas %v stopped, master %s up", replicas, master)
	return stopped, true
}

// startReplicas starts the servers stopped again and waits until they replicate from master; it says
// whether the cluster is back to its shape.
func (fa firstArming) startReplicas(stopped []string, master string) bool {
	ok := true
	for _, url := range stopped {
		if err := fa.cl.StartDatabaseService(fa.server(url)); err != nil {
			fa.logf("%s not started again: %s", url, err)
			ok = false
		}
	}
	if len(stopped) == 0 {
		return ok
	}
	if !waitFor(5*time.Minute, func() bool { return fa.replicatedShape() == "" }) {
		fa.logf("the replicas do not replicate from %s again: %s", master, fa.replicatedShape())
		return false
	}
	fa.logf("replicas %v started again, replicating from %s (master %s)", stopped, master, fa.cl.GetMaster().URL)
	return ok
}

// armedWithReplicasDown runs a fresh start and waits until the master is armed again: it must be the
// server at url, armed within savedMasterTicks of the fresh start, with the state key open and ERR00012
// closed after two more ticks.
func (fa firstArming) armedWithReplicasDown(url, key string) bool {
	fa.freshStart(*fa.cl.Conf)
	from := fa.cl.StateMachine.GetHeartbeats()
	if !waitFor(firstArmingWait, func() bool { return fa.cl.GetMaster() != nil }) {
		return fa.fail("no master armed %s after the fresh start with the replicas down (ERR00012 %t, ERR00021 %t)",
			firstArmingWait, fa.cl.StateMachine.IsInState("ERR00012"), fa.cl.StateMachine.IsInState("ERR00021"))
	}
	ticks := fa.cl.StateMachine.GetHeartbeats() - from
	if m := fa.cl.GetMaster(); m.URL != url {
		return fa.fail("%s armed as master after the fresh start, the saved master is %s", m.URL, url)
	}
	if ticks > savedMasterTicks {
		return fa.fail("%s armed %d monitoring ticks after the fresh start, the first pass or the next one expected", url, ticks)
	}
	if !fa.ticked() {
		return fa.fail("no monitoring tick ran in %s", firstArmingWait)
	}
	if !fa.cl.StateMachine.IsInState(key) {
		return fa.fail("%s armed again but %s is not open", url, key)
	}
	if fa.cl.StateMachine.IsInState("ERR00012") {
		return fa.fail("%s armed again but ERR00012 (no master) is open", url)
	}
	if m := fa.cl.GetMaster(); m == nil || m.URL != url {
		return fa.fail("%s not kept as master two ticks after its arming", url)
	}
	fa.logf("%s armed again %d monitoring tick(s) after the fresh start with the replicas down, %s open", url, ticks, key)
	return true
}

// savedOnDisk waits for a config-sync cycle (WaitConfigSaved) and checks that clusterstate.json saves url
// as lastMaster.
func (fa firstArming) savedOnDisk(url string) bool {
	if err := fa.cl.WaitConfigSaved(); err != nil {
		return fa.fail("no config save: %s", err)
	}
	got, err := savedMasterOnDisk(fa.cl)
	if err != nil {
		return fa.fail("clusterstate.json not read: %s", err)
	}
	if got != url {
		return fa.fail("clusterstate.json saves lastMaster %q, want %s", got, url)
	}
	fa.logf("clusterstate.json saves lastMaster %s", url)
	return true
}

// TestSavedMasterReplicasDown: a fresh start with every replica down arms the saved master again.
func (regtest *RegTest) TestSavedMasterReplicasDown(cl *cluster.Cluster, conf string, test *cluster.Test) (ok bool) {
	fa := firstArming{cl: cl, name: "testSavedMasterReplicasDown"}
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
	if !fa.armedWithReplicasDown(master, "CINF0044") {
		return false
	}
	if !fa.savedOnDisk(master) {
		return false
	}
	tlsLogf(cl, "PASS %s: %s, the saved master, armed again after a fresh start with its replicas %v down", fa.name, master, replicas)
	return true
}
