// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"encoding/json"
	"hash/crc64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/gtid"
	"github.com/signal18/replication-manager/utils/version"
)

var (
	mariadb118 = &version.Version{Flavor: "MariaDB", Major: 11, Minor: 8}
	mysql84    = &version.Version{Flavor: "MySQL", Major: 8, Minor: 4}
	postgres17 = &version.Version{Flavor: "PostgreSQL", Major: 17}
)

// answering marks s as read by this pass's check, with its version, binary log, read_only and GTID
// position (MariaDB "domain-server-seq" list, or a MySQL executed set).
func answering(s *ServerMonitor, v *version.Version, readOnly bool, gtidPos string) *ServerMonitor {
	s.DBVersion = v
	s.HaveBinlog = true
	s.HaveReadOnly = readOnly
	if v.IsMySQLOrPercona() {
		s.HaveMySQLGTID = true
		s.CurrentGtid = gtid.NewMySQLList(gtidPos, crc64.MakeTable(crc64.ECMA))
	} else {
		s.CurrentGtid = gtid.NewList(gtidPos)
	}
	s.lastCheck.Store(serverCheckRead)
	return s
}

// down marks s as not reached by this pass's check (its connect failed).
func down(s *ServerMonitor) *ServerMonitor {
	s.lastCheck.Store(serverCheckFailed)
	return s
}

// savedMasterCluster: a cluster of the target whose saved master is url, owed its decision as after a
// start.
func savedMasterCluster(target, url string, servers ...*ServerMonitor) *Cluster {
	cl := newArmingTestCluster(target, servers...)
	cl.savedMaster.start(url, cl.keepsSavedMaster(), false)
	return cl
}

func noticeKey(cl *Cluster) string {
	if n := cl.savedMaster.notice.Load(); n != nil {
		return n.key
	}
	return ""
}

// The saved master answering, replicating from nothing, its replicas down: re-declared (CINF0044, a
// cluster state), the record kept, the decision settled.
func TestRestoreSavedMasterReplicasDown(t *testing.T) {
	stubLookups(t, nil)
	a := answering(armingServer("a", "10.0.0.1", 1), mariadb118, false, "0-1-100")
	b, c := down(armingServer("b", "10.0.0.2", 2)), down(armingServer("c", "10.0.0.3", 3)) // their check fails
	cl := savedMasterCluster(config.TopoMasterSlave, a.URL, a, b, c)
	cl.restoreSavedMaster()
	if cl.master != a || a.State != stateMaster {
		t.Fatalf("master %v (state %s), want a re-declared", cl.master, a.State)
	}
	if k := noticeKey(cl); k != "CINF0044" {
		t.Fatalf("notice %q, want CINF0044", k)
	}
	if saved, pending, legacy := cl.savedMaster.get(); saved != a.URL || pending || legacy {
		t.Fatalf("record %q pending %t legacy %t after the re-declaration", saved, pending, legacy)
	}
	cl.raiseSavedMasterNotice()
	if !cl.StateMachine.CurState.Search("CINF0044") {
		t.Fatal("CINF0044 not raised as a cluster state")
	}
}

// Every replica answering replicates from the saved master: armed, proven, no notice.
func TestRestoreSavedMasterProvenByReplicas(t *testing.T) {
	stubLookups(t, nil)
	a := answering(armingServer("a", "10.0.0.1", 1), mariadb118, false, "0-1-100")
	b := answering(replicaFrom(armingServer("b", "10.0.0.2", 2), "a", "3306", 1, "Yes"), mariadb118, true, "0-1-100")
	c := down(armingServer("c", "10.0.0.3", 3))
	cl := savedMasterCluster(config.TopoMasterSlave, a.URL, a, b, c)
	cl.restoreSavedMaster()
	if cl.master != a {
		t.Fatalf("master %v, want a", cl.master)
	}
	if k := noticeKey(cl); k != "" {
		t.Fatalf("notice %q for a master its replicas prove", k)
	}
}

// What shows that the master changed drops the saved one (WARN0389): the record is cleared and nothing
// is armed by the decision; the replicas decide (masterFromReplicas, later in the pass).
func TestRestoreSavedMasterChanged(t *testing.T) {
	stubLookups(t, nil)
	cases := []struct {
		name    string
		servers func() []*ServerMonitor
		want    string
	}{
		{"the saved master replicates from another server", func() []*ServerMonitor {
			a := answering(replicaFrom(armingServer("a", "10.0.0.1", 1), "b", "3306", 2, "Yes"), mariadb118, true, "0-2-120")
			b := answering(armingServer("b", "10.0.0.2", 2), mariadb118, false, "0-2-120")
			return []*ServerMonitor{a, b}
		}, "it replicates from b:3306"},
		{"a replica answering replicates from another server", func() []*ServerMonitor {
			a := answering(armingServer("a", "10.0.0.1", 1), mariadb118, false, "0-1-100")
			b := answering(armingServer("b", "10.0.0.2", 2), mariadb118, false, "0-2-120")
			c := answering(replicaFrom(armingServer("c", "10.0.0.3", 3), "b", "3306", 2, "Yes"), mariadb118, true, "0-2-120")
			return []*ServerMonitor{a, b, c}
		}, "every replica answering replicates from b:3306"},
		{"a replica from outside the cluster", func() []*ServerMonitor {
			a := answering(armingServer("a", "10.0.0.1", 1), mariadb118, false, "0-1-100")
			c := answering(replicaFrom(armingServer("c", "10.0.0.3", 3), "elsewhere", "3306", 0, "No"), mariadb118, true, "0-1-90")
			return []*ServerMonitor{a, c}
		}, "do not all replicate from it"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cl := savedMasterCluster(config.TopoMasterSlave, "a:3306", tc.servers()...)
			cl.restoreSavedMaster()
			if cl.master != nil {
				t.Fatalf("%s armed by the decision", cl.master.URL)
			}
			n := cl.savedMaster.notice.Load()
			if n == nil || n.key != "WARN0389" || !strings.Contains(n.state.ErrDesc, tc.want) || n.state.ServerUrl != "" {
				t.Fatalf("notice %+v, want a cluster WARN0389 saying %q", n, tc.want)
			}
			if saved, pending, _ := cl.savedMaster.get(); saved != "" || pending {
				t.Fatalf("record %q pending %t: a dropped saved master is forgotten", saved, pending)
			}
			if !cl.IsNeedConfigSave || cl.lastMasterToSave() != "" {
				t.Fatalf("the record dropped is not saved empty (save %t, lastMaster %q)", cl.IsNeedConfigSave, cl.lastMasterToSave())
			}
		})
	}
	t.Run("no longer a server of the cluster", func(t *testing.T) {
		b := answering(armingServer("b", "10.0.0.2", 2), mariadb118, false, "")
		c := down(armingServer("c", "10.0.0.3", 3))
		cl := savedMasterCluster(config.TopoMasterSlave, "a:3306", b, c)
		cl.restoreSavedMaster()
		if cl.master != nil || noticeKey(cl) != "WARN0389" {
			t.Fatalf("master %v notice %q, want none and WARN0389", cl.master, noticeKey(cl))
		}
	})
}

// The saved master not answering: nothing armed, the decision still owed (taken once it answers).
func TestRestoreSavedMasterNotAnswering(t *testing.T) {
	stubLookups(t, nil)
	a := down(armingServer("a", "10.0.0.1", 1))
	b := down(armingServer("b", "10.0.0.2", 2))
	cl := savedMasterCluster(config.TopoMasterSlave, a.URL, a, b)
	cl.restoreSavedMaster()
	if cl.master != nil {
		t.Fatalf("%s armed while the saved master does not answer", cl.master.URL)
	}
	if _, pending, _ := cl.savedMaster.get(); !pending {
		t.Fatal("the decision is settled while the saved master does not answer")
	}
	if got := cl.lastMasterToSave(); got != a.URL {
		t.Fatalf("lastMaster %q while the decision is owed, want a kept", got)
	}
	answering(a, mariadb118, false, "0-1-100")
	cl.restoreSavedMaster()
	if cl.master != a {
		t.Fatalf("master %v once a answers, want a", cl.master)
	}
}

// Another server answering, not a replica, read-write and ahead of the saved master: no master and
// ERR00146 while the decision is owed; read-only, or not ahead, the saved master wins.
func TestRestoreSavedMasterContested(t *testing.T) {
	stubLookups(t, nil)
	a := answering(armingServer("a", "10.0.0.1", 1), mariadb118, false, "0-1-100")
	b := answering(armingServer("b", "10.0.0.2", 2), mariadb118, false, "0-2-105")
	cl := savedMasterCluster(config.TopoMasterSlave, a.URL, a, b)
	cl.restoreSavedMaster()
	if cl.master != nil {
		t.Fatalf("%s armed while b is read-write and ahead", cl.master.URL)
	}
	n := cl.savedMaster.notice.Load()
	if n == nil || n.key != "ERR00146" || !strings.Contains(n.state.ErrDesc, "b:3306") || n.state.ErrType != "ERROR" {
		t.Fatalf("notice %+v, want ERR00146 naming b", n)
	}
	cl.raiseSavedMasterNotice()
	if !cl.StateMachine.CurState.Search("ERR00146") {
		t.Fatal("ERR00146 not raised as a cluster state")
	}
	if _, pending, _ := cl.savedMaster.get(); !pending {
		t.Fatal("the decision is settled while contested")
	}
	// the operator sets b read-only: a wins at the next pass
	b.HaveReadOnly = true
	cl.restoreSavedMaster()
	if cl.master != a || noticeKey(cl) != "CINF0044" {
		t.Fatalf("master %v notice %q once b is read-only, want a and CINF0044", cl.master, noticeKey(cl))
	}

	t.Run("not ahead", func(t *testing.T) {
		for _, pos := range []string{"0-1-100", "0-1-90", ""} {
			a := answering(armingServer("a", "10.0.0.1", 1), mariadb118, false, "0-1-100")
			b := answering(armingServer("b", "10.0.0.2", 2), mariadb118, false, pos)
			cl := savedMasterCluster(config.TopoMasterSlave, a.URL, a, b)
			cl.restoreSavedMaster()
			if cl.master != a {
				t.Fatalf("b at %q: master %v, want a (b holds nothing a lacks)", pos, cl.master)
			}
		}
	})
	t.Run("an armed master ends the contest", func(t *testing.T) {
		a := answering(armingServer("a", "10.0.0.1", 1), mariadb118, false, "0-1-100")
		b := answering(armingServer("b", "10.0.0.2", 2), mariadb118, false, "0-2-105")
		cl := savedMasterCluster(config.TopoMasterSlave, a.URL, a, b)
		cl.restoreSavedMaster()
		cl.master = b // a bootstrap, or the replicas, armed b
		cl.trackSavedMaster()
		if noticeKey(cl) != "WARN0389" {
			t.Fatalf("notice %q once b is master, want WARN0389 (a dropped)", noticeKey(cl))
		}
	})
}

// GTID positions: x holds transactions s does not.
func TestServerAheadOf(t *testing.T) {
	mk := func(v *version.Version, pos string) *ServerMonitor {
		return answering(armingServer("x", "", 1), v, false, pos)
	}
	cases := []struct {
		name  string
		x, s  *ServerMonitor
		ahead bool
	}{
		{"MariaDB further in a domain", mk(mariadb118, "0-2-105"), mk(mariadb118, "0-1-100"), true},
		{"MariaDB a domain the saved master lacks", mk(mariadb118, "0-1-100,1-2-3"), mk(mariadb118, "0-1-100"), true},
		{"MariaDB equal", mk(mariadb118, "0-1-100"), mk(mariadb118, "0-1-100"), false},
		{"MariaDB behind", mk(mariadb118, "0-1-90"), mk(mariadb118, "0-2-100"), false},
		{"MariaDB empty", mk(mariadb118, ""), mk(mariadb118, "0-1-100"), false},
		{"MariaDB the saved master empty", mk(mariadb118, "0-2-5"), mk(mariadb118, ""), true},
		{"MySQL an identity the saved master lacks", mk(mysql84, "3E11FA47-71CA-11E1-9E33-C80AA9429562:1-105"), mk(mysql84, "4F22FB58-82DB-22F2-AF44-D91BB0530673:1-100"), true},
		{"MySQL further on the same identity", mk(mysql84, "3E11FA47-71CA-11E1-9E33-C80AA9429562:1-105"), mk(mysql84, "3E11FA47-71CA-11E1-9E33-C80AA9429562:1-100"), true},
		{"MySQL contained", mk(mysql84, "3E11FA47-71CA-11E1-9E33-C80AA9429562:1-90"), mk(mysql84, "3E11FA47-71CA-11E1-9E33-C80AA9429562:1-100"), false},
		{"PostgreSQL primaries are not compared", mk(postgres17, ""), mk(postgres17, ""), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got, why := serverAheadOf(tc.x, tc.s); got != tc.ahead {
				t.Fatalf("ahead %t (%s), want %t", got, why, tc.ahead)
			}
		})
	}
	off := mk(mariadb118, "")
	off.HaveBinlog = false
	if got, _ := serverAheadOf(off, mk(mariadb118, "0-1-100")); !got {
		t.Fatal("a server without binary log is not compared: it counts as ahead")
	}
}

// The decision waits for the checks of the first pass, never runs on the isolated minority, and is
// settled without arming for a target whose master is elected or designated by its own rule.
func TestRestoreSavedMasterGates(t *testing.T) {
	stubLookups(t, nil)
	newCluster := func(target string) (*Cluster, *ServerMonitor) {
		a := answering(armingServer("a", "10.0.0.1", 1), mariadb118, false, "0-1-100")
		cl := newArmingTestCluster(target, a, down(armingServer("b", "10.0.0.2", 2)))
		cl.savedMaster.start(a.URL, true, false) // as if saved under another target
		return cl, a
	}
	cl, a := newCluster(config.TopoMasterSlave)
	cl.Servers[1].monitorPhase.Store(serverPhaseConnect)
	cl.restoreSavedMaster()
	if cl.master != nil {
		t.Fatal("decided while a check runs")
	}
	cl.Servers[1].monitorPhase.Store(serverPhaseIdle)
	cl.restoreSavedMaster()
	if cl.master != a {
		t.Fatalf("master %v once the checks are done, want a", cl.master)
	}

	cl, _ = newCluster(config.TopoMasterSlave)
	cl.IsFailedArbitrator = true
	cl.restoreSavedMaster()
	if _, pending, _ := cl.savedMaster.get(); cl.master != nil || !pending {
		t.Fatalf("the minority decided (master %v, pending %t)", cl.master, pending)
	}

	for _, target := range []string{config.TopoActivePassive, config.TopoMultiMasterWsrep, config.TopoMultiMasterGrouprep, config.TopoMultiMaster, config.TopoMultiMasterRing} {
		cl, _ := newCluster(target)
		cl.restoreSavedMaster()
		if _, pending, _ := cl.savedMaster.get(); cl.master != nil || pending {
			t.Fatalf("target %s: master %v pending %t, want none and settled", target, cl.master, pending)
		}
	}
	for _, target := range []string{config.TopoMasterSlave, config.TopoColumnstore, config.TopoMultiTierSlave, config.TopoBinlogServer, config.TopoMasterSlavePgStream, config.TopoMasterSlavePgLog} {
		if !newArmingTestCluster(target).keepsSavedMaster() {
			t.Errorf("target %s keeps no saved master", target)
		}
	}
	// a legacy flag makes the target multi-master: its own election
	cl, _ = newCluster(config.TopoMasterSlave)
	cl.Conf.MultiMaster = true
	if cl.keepsSavedMaster() {
		t.Fatal("replication-multi-master keeps a saved master")
	}
}

// The first start after an upgrade (no lastMaster key in the state): the server answering alone, not a
// replica, is armed (CINF0045), once; two standalone servers answering or a replica answering arm nothing.
func TestArmLoneServerAfterUpgrade(t *testing.T) {
	stubLookups(t, nil)
	upgrade := func(servers ...*ServerMonitor) *Cluster {
		cl := newArmingTestCluster(config.TopoMasterSlave, servers...)
		cl.savedMaster.start("", true, true)
		return cl
	}
	a := answering(armingServer("a", "10.0.0.1", 1), mariadb118, true, "0-1-100")
	cl := upgrade(a, down(armingServer("b", "10.0.0.2", 2)), down(armingServer("c", "10.0.0.3", 3)))
	cl.restoreSavedMaster()
	if cl.master != a || noticeKey(cl) != "CINF0045" {
		t.Fatalf("master %v notice %q, want a and CINF0045", cl.master, noticeKey(cl))
	}
	if _, _, legacy := cl.savedMaster.get(); legacy {
		t.Fatal("the upgrade decision is owed again")
	}
	cl.trackSavedMaster()
	if got := cl.lastMasterToSave(); got != a.URL {
		t.Fatalf("lastMaster %q after the upgrade decision, want a", got)
	}

	two := upgrade(answering(armingServer("a", "10.0.0.1", 1), mariadb118, false, ""), answering(armingServer("b", "10.0.0.2", 2), mariadb118, false, ""))
	two.restoreSavedMaster()
	if two.master != nil {
		t.Fatalf("%s armed among two standalone servers", two.master.URL)
	}
	if _, pending, legacy := two.savedMaster.get(); pending || legacy {
		t.Fatal("the upgrade decision is owed again after it was taken")
	}

	withReplica := upgrade(answering(armingServer("a", "10.0.0.1", 1), mariadb118, false, ""),
		answering(replicaFrom(armingServer("b", "10.0.0.2", 2), "a", "3306", 1, "Yes"), mariadb118, true, ""))
	withReplica.restoreSavedMaster()
	if withReplica.master != nil {
		t.Fatal("the upgrade decision armed a master a replica can prove: the replicas decide")
	}

	// owed until a pass can decide: a server whose check runs
	late := upgrade(answering(armingServer("a", "10.0.0.1", 1), mariadb118, false, ""), down(armingServer("b", "10.0.0.2", 2)))
	late.Servers[1].monitorPhase.Store(serverPhaseConnect)
	late.restoreSavedMaster()
	if _, _, legacy := late.savedMaster.get(); late.master != nil || !legacy {
		t.Fatalf("decided while a check runs (master %v), or the decision is no longer owed", late.master)
	}
}

// The first pass after a start reads no server (a new monitor's first check only opens its pool): the
// decision, the upgrade one above all, waits for the checks' verdicts (dev3 2026-12-12: the upgrade
// decision taken on that pass found no server answering and was lost). It waits savedMasterVerdictWaits
// passes at most, then a server without a verdict counts as not answering.
func TestSavedMasterWaitsForVerdicts(t *testing.T) {
	stubLookups(t, nil)
	a, b, c := armingServer("a", "10.0.0.1", 1), armingServer("b", "10.0.0.2", 2), armingServer("c", "10.0.0.3", 3)
	cl := newArmingTestCluster(config.TopoMasterSlave, a, b, c)
	cl.savedMaster.start("", true, true)
	cl.restoreSavedMaster() // first pass: no verdict yet
	if _, _, legacy := cl.savedMaster.get(); cl.master != nil || !legacy {
		t.Fatalf("decided on the first pass (master %v, upgrade decision owed %t)", cl.master, legacy)
	}
	answering(a, mariadb118, false, "0-1-100") // second pass: a read, b and c fail
	down(b)
	down(c)
	cl.restoreSavedMaster()
	if cl.master != a || noticeKey(cl) != "CINF0045" {
		t.Fatalf("master %v notice %q at the second pass, want a and CINF0045", cl.master, noticeKey(cl))
	}

	// a check that never ends: the decision goes on after savedMasterVerdictWaits passes
	s, h := answering(armingServer("s", "10.0.0.4", 4), mariadb118, false, "0-4-10"), armingServer("h", "10.0.0.5", 5)
	hung := savedMasterCluster(config.TopoMasterSlave, s.URL, s, h)
	for i := 0; i < savedMasterVerdictWaits; i++ {
		hung.restoreSavedMaster()
		if hung.master != nil {
			t.Fatalf("decided after %d passes, before savedMasterVerdictWaits", i+1)
		}
	}
	hung.restoreSavedMaster()
	if hung.master != s {
		t.Fatalf("master %v after the wait, want s re-declared (h counted as not answering)", hung.master)
	}
}

// The tracker keeps lastMaster on the master the pass ends with, keeps it while the master is lost,
// settles an owed decision with the master armed meanwhile (the saved one dropped for another), saves
// nothing while frozen, and leaves the in-memory lastmaster (the master seen when the cluster went down)
// alone.
func TestTrackSavedMaster(t *testing.T) {
	stubLookups(t, nil)
	a := answering(armingServer("a", "10.0.0.1", 11), mariadb118, false, "0-1-100")
	b := answering(armingServer("b", "10.0.0.2", 22), mariadb118, true, "0-1-100")
	cl := newArmingTestCluster(config.TopoMasterSlave, a, b)
	cl.master = a
	cl.trackSavedMaster()
	if got := cl.lastMasterToSave(); got != a.URL || !cl.IsNeedConfigSave {
		t.Fatalf("lastMaster %q saved %t, want a, saved", got, cl.IsNeedConfigSave)
	}
	if cl.lastmaster != nil {
		t.Fatal("the in-memory lastmaster moved: the rejoin re-crowns it")
	}
	cl.IsNeedConfigSave = false
	cl.trackSavedMaster()
	if cl.IsNeedConfigSave {
		t.Fatal("saved again with no change")
	}
	cl.master = nil
	cl.trackSavedMaster()
	if got := cl.lastMasterToSave(); got != a.URL {
		t.Fatalf("lastMaster %q: a master lost is no deliberate action", got)
	}

	// a start owes the decision for a; b is armed by its replicas meanwhile: a dropped, b saved
	cl.savedMaster.start(a.URL, true, false)
	cl.master = b
	cl.trackSavedMaster()
	if got := cl.lastMasterToSave(); got != b.URL || noticeKey(cl) != "WARN0389" {
		t.Fatalf("lastMaster %q notice %q, want b and WARN0389", got, noticeKey(cl))
	}

	// frozen: the record stays until the next reload
	cl.FreezeSavedMaster()
	cl.master = a
	cl.trackSavedMaster()
	if got := cl.GetSavedMaster(); got != b.URL {
		t.Fatalf("record %q moved while frozen", got)
	}
	cl.initiated = true
	cl.savedMasterAtStart(nil, false)
	cl.trackSavedMaster()
	if got := cl.GetSavedMaster(); got != a.URL {
		t.Fatalf("record %q after the reload, want a", got)
	}
}

// Galera keeps lastMaster for its last node seen: the tracker does not touch it, and lastMaster is
// lastmaster as before.
func TestSavedMasterLeavesGaleraLastMaster(t *testing.T) {
	a := armingServer("a", "10.0.0.1", 1)
	b := armingServer("b", "10.0.0.2", 2)
	cl := newArmingTestCluster(config.TopoMultiMasterWsrep, a, b)
	cl.savedMaster.start("", false, false)
	cl.master = a
	cl.lastmaster = b
	cl.trackSavedMaster()
	if got := cl.lastMasterToSave(); got != b.URL {
		t.Fatalf("Galera lastMaster %q, want b, the node seen last", got)
	}
	cl.lastmaster = nil
	if got := cl.lastMasterToSave(); got != "" {
		t.Fatalf("Galera lastMaster %q with no node seen last, want none", got)
	}
}

// A deliberate action (bootstrap, unprovision) clears the record, the decision and its state.
func TestClearSavedMaster(t *testing.T) {
	a := armingServer("a", "10.0.0.1", 1)
	cl := savedMasterCluster(config.TopoMasterSlave, a.URL, a)
	cl.savedMaster.notice.Store(&savedMasterNotice{key: "ERR00146"})
	cl.clearSavedMaster("test")
	if saved, pending, legacy := cl.savedMaster.get(); saved != "" || pending || legacy || cl.savedMaster.notice.Load() != nil || !cl.IsNeedConfigSave {
		t.Fatalf("record %q pending %t legacy %t notice %v saved %t after a clear", saved, pending, legacy, cl.savedMaster.notice.Load(), cl.IsNeedConfigSave)
	}
}

// clusterstate.json: lastMaster written by stateToSave (the key always there), read back at a start;
// a state without the key (4.0.1 and before) is the upgrade case; no file is no saved master.
func TestSavedMasterPersistentState(t *testing.T) {
	dir := t.TempDir()
	a := answering(armingServer("a", "10.0.0.1", 11), mariadb118, false, "")
	cl := newArmingTestCluster(config.TopoMasterSlave, a)
	cl.Conf.WorkingDir = dir
	cl.WorkingDir = filepath.Join(dir, cl.Name)
	if err := os.MkdirAll(cl.WorkingDir, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(v interface{}) {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cl.WorkingDir, "clusterstate.json"), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	readBack := func() *Cluster {
		r := newArmingTestCluster(config.TopoMasterSlave, armingServer("a", "10.0.0.1", 0))
		r.Conf.WorkingDir, r.WorkingDir = dir, cl.WorkingDir
		r.GetPersistentState()
		return r
	}

	cl.master = a
	cl.trackSavedMaster()
	st := cl.stateToSave()
	if st.LastMaster != a.URL {
		t.Fatalf("lastMaster %q, want a", st.LastMaster)
	}
	b, _ := json.Marshal(st)
	if !strings.Contains(string(b), `"lastMaster":"`+a.URL+`"`) {
		t.Fatalf("clusterstate.json %s holds no lastMaster", b)
	}
	write(st)
	if saved, pending, legacy := readBack().savedMaster.get(); saved != a.URL || !pending || legacy {
		t.Fatalf("read back %q pending %t legacy %t, want a owed its decision", saved, pending, legacy)
	}

	// no master: the key is written empty
	cl.clearSavedMaster("test")
	b, _ = json.Marshal(cl.stateToSave())
	if !strings.Contains(string(b), `"lastMaster":""`) {
		t.Fatalf("clusterstate.json %s without the lastMaster key", b)
	}
	write(cl.stateToSave())
	if saved, pending, legacy := readBack().savedMaster.get(); saved != "" || pending || legacy {
		t.Fatalf("read back %q pending %t legacy %t, want nothing owed", saved, pending, legacy)
	}

	// a state of 4.0.1 without the key: the upgrade decision
	write(map[string]interface{}{"servers": "a:3306", "repmgrVersion": "v4.0.1"})
	if saved, pending, legacy := readBack().savedMaster.get(); saved != "" || pending || !legacy {
		t.Fatalf("4.0.1 state read as %q pending %t legacy %t, want the upgrade decision owed", saved, pending, legacy)
	}
	// a state of 4.0.1 whose cluster went down once: its lastMaster is the saved master
	write(map[string]interface{}{"servers": "a:3306", "lastMaster": a.URL})
	if saved, pending, legacy := readBack().savedMaster.get(); saved != a.URL || !pending || legacy {
		t.Fatalf("4.0.1 state with lastMaster read as %q pending %t legacy %t, want a owed its decision", saved, pending, legacy)
	}

	// no state file: a new cluster, nothing owed, no upgrade decision
	if err := os.Remove(filepath.Join(cl.WorkingDir, "clusterstate.json")); err != nil {
		t.Fatal(err)
	}
	if saved, pending, legacy := readBack().savedMaster.get(); saved != "" || pending || legacy {
		t.Fatalf("no file read as %q pending %t legacy %t, want nothing owed", saved, pending, legacy)
	}
}

// A reload keeps the record in memory and owes its decision again; after ForgetSavedMasterAsUpgrade it
// decides as the first start after an upgrade, after ForgetSavedMaster it has no saved master at all.
func TestSavedMasterReload(t *testing.T) {
	a := armingServer("a", "10.0.0.1", 1)
	cl := newArmingTestCluster(config.TopoMasterSlave, a)
	cl.initiated = true
	cl.savedMaster.start("", true, false)
	cl.savedMaster.record(a.URL)
	cl.savedMasterAtStart(&ClusterState{LastMaster: "elsewhere:3306"}, true) // the file is not read at a reload
	if saved, pending, legacy := cl.savedMaster.get(); saved != a.URL || !pending || legacy {
		t.Fatalf("reload: %q pending %t legacy %t, want a owed its decision", saved, pending, legacy)
	}
	cl.ForgetSavedMasterAsUpgrade()
	cl.savedMasterAtStart(nil, false)
	if saved, pending, legacy := cl.savedMaster.get(); saved != "" || pending || !legacy {
		t.Fatalf("reload after ForgetSavedMasterAsUpgrade: %q pending %t legacy %t, want the upgrade decision", saved, pending, legacy)
	}
	cl.savedMaster.record(a.URL)
	cl.ForgetSavedMaster()
	cl.savedMasterAtStart(nil, false)
	if saved, pending, legacy := cl.savedMaster.get(); saved != "" || pending || legacy {
		t.Fatalf("reload after ForgetSavedMaster: %q pending %t legacy %t, want nothing saved, nothing owed", saved, pending, legacy)
	}
}

// The verdict of the last check: read answers, none and a running check are pending, failed does not
// answer.
func TestAnsweredLastCheck(t *testing.T) {
	s := armingServer("a", "", 1)
	if s.answeredLastCheck() || !s.checkVerdictPending() {
		t.Fatal("a server never checked answered, or has a verdict")
	}
	s.lastCheck.Store(serverCheckRead)
	if !s.answeredLastCheck() || s.checkVerdictPending() {
		t.Fatal("a server read by its check did not answer")
	}
	s.monitorPhase.Store(serverPhaseCollect)
	if s.answeredLastCheck() || !s.checkVerdictPending() {
		t.Fatal("a check running past its deadline counts as answered, or as a verdict")
	}
	s.monitorPhase.Store(serverPhaseIdle)
	s.lastCheck.Store(serverCheckFailed)
	if s.answeredLastCheck() || s.checkVerdictPending() {
		t.Fatal("a failed check answered, or is pending")
	}
}
