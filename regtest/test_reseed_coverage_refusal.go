// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package regtest

import (
	"context"
	"fmt"
	"time"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
)

// TestReseedCoverageRefusal (#2398): when no catalogued backup can seed a replica of the current
// primary, the default logical reseed is refused before anything is touched.
//
// It runs on a fresh, dedicated two-node fixture as it is, with no failover, no restore and no earlier
// case: db1 (p0) is the primary and db2 (p1) replicates from it and stays so. The primary takes the
// logical backup A, writes, rotates its binary log, writes, rotates again and purges its binary logs
// past A. Then the default reseed is requested on db2. Expected: the request is refused, no STOP,
// START, CHANGE MASTER or RESET statement reached db2 (its Com_ counters, shown to move on a STOP/START
// of the channel first), its channel, gtid_slave_pos and rows are as they were, no reseed is armed, no
// job was recorded, and WARN0392 says why. If the request is accepted, the job's end is established
// (its flags and the replica's sessions) before anything else; if it cannot be, the run is
// AMBIGUOUS_RESTORE and nothing is cleaned up. A's file and GTID, and that A's GTID event is in a
// binary log of db1 before the purge and in none after it, are recorded.
//
// The same logic runs on the unpatched build, where the request is accepted and db2 is reseeded from
// the backup the primary no longer has the events for: that is the baseline.
//
// Named-only, with the same guards, outcomes and cleanup as testReseedCoverageAfterFailover (a
// disposable MariaDB cluster the operator declared, master-slave, OpenSVC or Kubernetes). It does not
// change server_id, replication filters or GTID positions.
//
// Run by name: /api/clusters/<cluster>/tests/actions/run/testReseedCoverageRefusal
func (regtest *RegTest) TestReseedCoverageRefusal(cl *cluster.Cluster, conf string, test *cluster.Test) bool {
	if why := reseedCoverageSkip(cl); why != "" {
		test.SkipReason = why
		return false
	}
	r := &reseedCoverageRun{cl: cl, started: time.Now()}
	defer func() { r.report() }()
	return r.runRefusal()
}

func (r *reseedCoverageRun) runRefusal() bool {
	cl := r.cl
	p0 := cl.GetMaster()
	p1 := cl.GetSlaves()[0]
	task := "reseed" + config.ConstBackupLogicalTypeMysqldump
	ctx := context.Background()
	r.schema = fmt.Sprintf("rcov2398_%d", time.Now().Unix())

	if !r.preflight(p0, p1) {
		return false
	}
	r.quietSettings()
	if !r.createSchema(p0) {
		return false
	}
	if err := r.insertRows(p0, 1, 10); err != nil {
		return r.invalid("rows on %s: %s", p0.URL, err)
	}
	time.Sleep(5 * time.Second)

	// A: the backup of the primary, in its own folder; events after it, then a new binary log
	tA := time.Now().Unix()
	if err := p0.JobBackupLogical(ctx); err != nil {
		return r.invalid("logical backup of %s: %s", p0.URL, err)
	}
	a, ok := r.record("A", p0, tA)
	if !ok {
		return false
	}
	if err := r.insertRows(p0, 11, 15); err != nil {
		return r.invalid("rows on %s: %s", p0.URL, err)
	}
	if err := rcExec(p0, "FLUSH BINARY LOGS"); err != nil {
		return r.invalid("%s", err)
	}
	time.Sleep(5 * time.Second)

	// A's GTID event is in a binary log of the primary now: "gone after the purge" means something
	gA := lastGtidOfDomain0(a.GTID)
	where, files, err := r.whereGtids(p0, gA)
	if err != nil {
		return r.invalid("events of %s: %s", p0.URL, err)
	}
	r.note("events_before_purge", map[string]any{"files": files, "gtid_A": gA, "file_A": where[gA]})
	if where[gA] == "" {
		return r.invalid("the GTID event of A (%s) is in no binary log of %s", gA, p0.URL)
	}
	if c, healthy := r.waitChannel(p1, p0, 2*time.Minute); !healthy {
		return r.invalid("%s does not replicate from %s: %+v", p1.URL, p0.URL, c)
	}

	if !r.refusal(p0, p1, []*artifact{a}, task, r.insertRows) {
		return false
	}
	return r.finish(p0, p1)
}
