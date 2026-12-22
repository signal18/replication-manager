// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"strings"
	"testing"
)

// physicalJobRefusedFixture is a replica whose physical reseed request has acted on its links (the
// stop and the repoint the request records, as link changes of the server: WARN0352, never WARN0252)
// and whose job then refuses the chosen backup because a backup of its source is running.
func physicalJobRefusedFixture(t *testing.T) (*Cluster, *ServerMonitor, *ServerMonitor) {
	t.Helper()
	cluster, db1, db2 := newReseedCoverageCluster(t)
	cluster.Conf.BackupPhysicalType = "mariabackup"
	cluster.Conf.SuperReadOnly = false
	_, path := addPhysicalBackup(t, db1, 5, "0-15733912-6")
	withProbe(t, issue2398Primary())

	payload, err := physicalReseedSelectionPayload(path, "mariabackup", db2.URL, 5, db1.URL)
	if err != nil {
		t.Fatal(err)
	}
	task := "reseedmariabackup"
	db2.SetInReseedBackup(task)
	db2.JobsUpdatePayloadRuntimeOnly(task, payload)

	// what the request left: StopAllSlaves(LinkByReseed), then the repoint (nativeReplication.Stop and
	// ChangeMaster record them; the physical path never calls markReseedStoppedLinks)
	db2.recordLinkChange("", linkOpStop, LinkByReseed)
	db2.recordLinkChange("", linkOpChangeSource, LinkByReseed)

	// a backup of the source starts after the request: the job's re-check refuses
	p := cluster.StartBackupProgress(db1, "physical", "mariabackup")
	t.Cleanup(func() { cluster.EndBackupProgress(p) })

	err = db2.ProcessReseedPhysical(task)
	if err == nil || !strings.Contains(err.Error(), "is running") {
		t.Fatalf("the job must refuse the backup that is running: %v", err)
	}
	return cluster, db1, db2
}

// warn0392OnTick is what the server's refresh publishes: checkReseedRefusal on a tick that starts
// from a clean state list.
func warn0392OnTick(cluster *Cluster, s *ServerMonitor) bool {
	cluster.StateMachine.ClearState()
	s.checkReseedRefusal()
	cluster.StateMachine.ClearState()
	return cluster.StateMachine.IsInStateList("WARN0392")
}

// The physical job's refusal is the explanation of why the replica's channels, which the request may
// have stopped and repointed, are not running. The request records those stops as link changes (WARN0352), not as
// WARN0252, so the refusal must not depend on the WARN0252 list: it stays, tick after tick, until a
// physical request passes the check, the primary changes or the primary is no longer the one it was
// decided against. Before the correction the first tick dropped it (no WARN0252 record).
func TestPhysicalJobRefusalSurvivesWithoutWarn0252(t *testing.T) {
	cluster, db1, db2 := physicalJobRefusedFixture(t)

	r, _ := db2.reseedRefusal.Load().(reseedRefusal)
	if r.desc == "" || !r.physical || !r.atJob {
		t.Fatalf("the job's physical refusal must be stored as the state: %+v", r)
	}
	if len(db2.reseedStoppedLinkList()) != 0 {
		t.Fatalf("the fixture is the physical request's: no WARN0252 record, got %v", db2.reseedStoppedLinkList())
	}
	if n := len(db2.linkChangeList()); n != 1 {
		t.Fatalf("the request's stop and repoint are one record of the channel (WARN0352), got %d", n)
	}

	for i := 0; i < 3; i++ {
		if !warn0392OnTick(cluster, db2) {
			t.Fatalf("tick %d: the job's physical refusal is gone while nothing ended it", i)
		}
	}
	// a valid logical backup elsewhere (WARN0111 closed) does not end it either: it changed the replica
	db2.clearUnactedRefusals()
	if !warn0392OnTick(cluster, db2) {
		t.Fatal("a servable logical backup must not close the physical job's refusal")
	}
	// nor does a logical request that passes the check: it is the other kind
	db2.clearReseedRefusal(false)
	if !warn0392OnTick(cluster, db2) {
		t.Fatal("a logical request passing must not close the physical refusal")
	}

	// the staleness the choice accepts: the channel runs again, the refusal stays
	db2.clearLinkChange("")
	if !warn0392OnTick(cluster, db2) {
		t.Fatal("documented staleness: the refusal stays after the operator started the link")
	}

	// a physical request that passes the check and takes the reseed state closes it
	db2.clearReseedRefusal(true)
	if warn0392OnTick(cluster, db2) {
		t.Fatal("a physical request that passed must close the refusal")
	}
	_ = db1
}

// The text says what the request may have done (stopped or repointed replication: a failed stop is
// logged and the request goes on) and that the job does not start it again; it names no warning: what
// the request did is recorded as WARN0352 or WARN0252 (a previous reseed's record stays), and a link the
// operator started is not tracked either.
func TestPhysicalJobRefusalTextPromisesNoWarning(t *testing.T) {
	_, _, db2 := physicalJobRefusedFixture(t)
	r, _ := db2.reseedRefusal.Load().(reseedRefusal)
	if !strings.Contains(r.desc, "The restore did not start") || strings.Contains(r.desc, "WARN0252") || strings.Contains(r.desc, "WARN0352") {
		t.Fatalf("the refusal must state the effect without naming a warning: %q", r.desc)
	}
}

// The other two ways the refusal ends: the primary changes (the refusal was decided against that
// one), or there is no primary.
func TestPhysicalJobRefusalEndsWithItsPrimary(t *testing.T) {
	cluster, db1, db2 := physicalJobRefusedFixture(t)
	if !warn0392OnTick(cluster, db2) {
		t.Fatal("precondition: the refusal is published")
	}
	cluster.master = db2 // another primary
	if warn0392OnTick(cluster, db2) {
		t.Fatal("the primary changed: the refusal was for the previous one")
	}
	if r, _ := db2.reseedRefusal.Load().(reseedRefusal); r.desc != "" {
		t.Fatal("the stored refusal must be dropped with the primary change")
	}

	_, db1, db2 = physicalJobRefusedFixture(t)
	cluster = db2.ClusterGroup
	cluster.master = nil
	if warn0392OnTick(cluster, db2) {
		t.Fatal("no primary: the refusal is over")
	}
	_ = db1
}

// What the correction must not change: a logical refusal by the job, published while its WARN0252
// record stood, still ends when that record is gone (its link runs again), and one that changed nothing
// is untouched by it; a physical
// request-time refusal (nothing was stopped) is still not closed by a servable logical backup.
func TestJobRefusalLifecycleOtherKindsUnchanged(t *testing.T) {
	cluster, db1, db2 := newReseedCoverageCluster(t)

	// logical, by the job, link recorded as WARN0252: stays; the link runs again: ends
	db2.markReseedStoppedLinks([]string{""}, "restore of /x")
	db2.setReseedRefusal(false, db1, "the file changed", reseedRefusedAtJob)
	if !warn0392OnTick(cluster, db2) {
		t.Fatal("a logical job refusal stays while its link is stopped (WARN0252)")
	}
	db2.clearLinkChange("")
	if warn0392OnTick(cluster, db2) {
		t.Fatal("a logical job refusal ends when its link runs again")
	}

	// logical, by the job, no WARN0252 record when it is first looked at (the refresh dropped it before
	// the job refused, or before this tick): published, and kept as a refusal without a record
	// (reseed_logical_job_refusal_timing_test.go). Before, it was dropped at once, never seen.
	db2.setReseedRefusal(false, db1, "the file changed", reseedRefusedAtJob)
	if !warn0392OnTick(cluster, db2) {
		t.Fatal("a logical job refusal with no record at its first look must be published")
	}
	db2.clearReseedRefusal(false)
	if warn0392OnTick(cluster, db2) {
		t.Fatal("a logical request that passed closes it")
	}

	// physical, request time: nothing changed; a servable logical backup does not close it (as before)
	db2.setReseedRefusal(true, db1, "purged in between", reseedRefusedBeforeEffect)
	db2.clearUnactedRefusals()
	if !warn0392OnTick(cluster, db2) {
		t.Fatal("a physical request-time refusal is not closed by a logical backup")
	}
	db2.clearReseedRefusal(true)
	if warn0392OnTick(cluster, db2) {
		t.Fatal("a physical request that passed closes its request-time refusal")
	}
}
