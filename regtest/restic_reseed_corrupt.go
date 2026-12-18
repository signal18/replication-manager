// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package regtest

import (
	"fmt"
	"time"

	clusterpkg "github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
)

// corruptReplicaBenchTable makes a replica differ from its master before a reseed: it deletes
// rows of the table the benchmark wrote and the consistency check reads (Cluster.BenchTable),
// with the binary log off (ExecQueryNoBinLog), so only this replica loses them. The restic reseed
// tests deleted from test.sbtest, which nothing writes: without it they failed before the reseed,
// and with it the checked table was never changed, so the check after the reseed proved nothing.
// The replica first applies the master's live position (ReadReplicationTarget, WaitSyncToTarget, as
// CheckTableConsistency): the benchmark was prepared on the master just before, and a replica still
// applying it has no table to corrupt. Not its rows: an earlier corruption the reseed was expected to
// refuse leaves the replica's data different, and its position the master's.
// A delete that removed no row leaves nothing for the reseed to repair, and is an error.
// The table benchmark's check compares max(val), not the checksum (CheckTableConsistency): the
// rows holding the highest values go, or the check passes whether the reseed repaired or not.
func corruptReplicaBenchTable(cl *clusterpkg.Cluster, replica *clusterpkg.ServerMonitor) error {
	table := cl.BenchTable()
	if replica == nil || replica.Conn == nil {
		return fmt.Errorf("no connection to the replica to corrupt %s", table)
	}
	tableBench := table == "replication_manager_schema.bench"
	del := "DELETE FROM " + table + " LIMIT 10"
	if tableBench {
		del = "DELETE FROM " + table + " ORDER BY val DESC LIMIT 10"
	}
	master := cl.GetMaster()
	if master == nil || master.Conn == nil {
		return fmt.Errorf("no connection to the master to compare %s with", table)
	}
	target, err := master.ReadReplicationTarget()
	if err != nil {
		return fmt.Errorf("position of %s to wait for: %w", master.URL, err)
	}
	reached, err := replica.WaitSyncToTarget(target, 60)
	if err != nil {
		return fmt.Errorf("%s did not apply %s of %s: %w", replica.URL, target, master.URL, err)
	}
	if !reached {
		return fmt.Errorf("%s did not apply %s of %s within a minute", replica.URL, target, master.URL)
	}
	var before, after, maxBefore, maxAfter int64
	if err := replica.Conn.Get(&before, "SELECT COUNT(*) FROM "+table); err != nil {
		return fmt.Errorf("count %s on %s: %w", table, replica.URL, err)
	}
	if tableBench {
		if err := replica.Conn.Get(&maxBefore, "SELECT COALESCE(MAX(val),0) FROM "+table); err != nil {
			return fmt.Errorf("max(val) of %s on %s: %w", table, replica.URL, err)
		}
	}
	if err := replica.ExecQueryNoBinLog(del, 10*time.Second); err != nil {
		return err
	}
	if err := replica.Conn.Get(&after, "SELECT COUNT(*) FROM "+table); err != nil {
		return fmt.Errorf("count %s on %s after the delete: %w", table, replica.URL, err)
	}
	if after >= before {
		return fmt.Errorf("the delete removed no row of %s on %s (%d rows before, %d after)", table, replica.URL, before, after)
	}
	if tableBench {
		if err := replica.Conn.Get(&maxAfter, "SELECT COALESCE(MAX(val),0) FROM "+table); err != nil {
			return fmt.Errorf("max(val) of %s on %s after the delete: %w", table, replica.URL, err)
		}
		if maxAfter >= maxBefore {
			return fmt.Errorf("the delete left max(val) of %s on %s at %d (%d before): the consistency check would not see it", table, replica.URL, maxAfter, maxBefore)
		}
		cl.LogModulePrintf(cl.Conf.Verbose, config.ConstLogModGeneral, "TEST", "Replica %s: %s has %d rows and max(val) %d, %d and %d before the delete", replica.URL, table, after, maxAfter, before, maxBefore)
		return nil
	}
	cl.LogModulePrintf(cl.Conf.Verbose, config.ConstLogModGeneral, "TEST", "Replica %s: %s has %d rows, %d before the delete", replica.URL, table, after, before)
	return nil
}
