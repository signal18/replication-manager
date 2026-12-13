// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.
// Redistribution/Reuse of this code is permitted under the GNU v3 license, as
// an additional term, ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integral text.

package cluster

import (
	"fmt"
	"strings"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/sqlmask"
	"github.com/signal18/replication-manager/utils/state"
)

// A replica whose SQL thread stopped on a data divergence error (#2556). An error such as a
// duplicate key says the replica's data no longer matches its master: it never repairs itself,
// and the replica sat for two months with only ERR00042 ("skip slave in election"). It is now a
// divergence (ERR00150, HA domain, error, in the default alert triggers): tracked from the first
// tick it is seen, the same every tick while the SQL thread stays stopped on such an error, and
// closed by itself once the replica applies again. With autorejoin on, a rejoin reseed method
// armed (autorejoin-mysqldump, -logical-backup, -physical-backup or backup-load-script) and
// autorejoin-diverged-slave-reseed on, the replica is reseeded once per divergence with that
// method; otherwise, or when that reseed did not repair it, the state is the blocker shown in the
// cluster view, with the action to take. The managed channel only (replication-source-name): the
// links of other clusters are theirs (T27).

// divergenceSQLErrors are the SQL thread errors of a replica whose data or schema no longer
// matches its master: the event it applies finds a row, an object or an account the master's
// did not, or misses one the master had.
var divergenceSQLErrors = map[string]string{
	"1007": "database exists",
	"1008": "database does not exist",
	"1032": "row not found",
	"1050": "table exists",
	"1051": "unknown table",
	"1054": "unknown column",
	"1060": "duplicate column",
	"1061": "duplicate key name",
	"1062": "duplicate key",
	"1091": "column or key to drop does not exist",
	"1146": "table does not exist",
	"1396": "account exists or does not exist",
	"1677": "column type differs from the master's",
}

// replicaDivergence is one divergence of a replica: the error that stopped it, since when, and
// the automatic reseed it got (the method, when, the refusal or error of its start).
type replicaDivergence struct {
	Errno       string
	Error       string
	Since       time.Time
	ReseedAt    time.Time
	ReseedWith  string
	ReseedError string
}

// divergenceOfSlaveStatus returns the divergence a replica's managed channel shows, nil when its
// SQL thread runs or stopped on another error.
func divergenceOfSlaveStatus(sqlRunning, errno, errText string) *replicaDivergence {
	errno = strings.TrimSpace(errno)
	if strings.TrimSpace(sqlRunning) != "No" {
		return nil
	}
	if _, ok := divergenceSQLErrors[errno]; !ok {
		return nil
	}
	return &replicaDivergence{Errno: errno, Error: sqlmask.Secrets(errText)}
}

// rejoinReseedMethod names the reseed the rejoin would use (the order of reseedWithRejoinMethod),
// "" when none is armed.
func (cluster *Cluster) rejoinReseedMethod() string {
	switch {
	case cluster.Conf.AutorejoinMysqldump:
		return "autorejoin-mysqldump"
	case cluster.Conf.BackupLoadScript != "":
		return "backup-load-script"
	case cluster.Conf.AutorejoinLogicalBackup:
		return "autorejoin-logical-backup"
	case cluster.Conf.AutorejoinPhysicalBackup:
		return "autorejoin-physical-backup"
	}
	return ""
}

// CheckDivergedReplicas runs every tick: ERR00150 for each replica of the cluster whose managed
// channel stopped on a divergence error, and its one automatic reseed when it is armed
// (divergedReplicaReseedArmed). An episode starts the first tick it is seen and ends when the
// replica applies again (or is no longer a replica, or stops on another error).
func (cluster *Cluster) CheckDivergedReplicas() {
	master := cluster.GetMaster()
	for _, s := range cluster.Servers {
		if s == nil || s.IsPostgreSQLHost() || (master != nil && s.URL == master.URL) {
			continue
		}
		var found *replicaDivergence
		if !s.IsFailed() {
			if ss, err := s.GetSlaveStatus(s.ReplicationSourceName); err == nil && ss != nil {
				found = divergenceOfSlaveStatus(ss.SlaveSQLRunning.String, ss.LastSQLErrno.String, ss.LastSQLError.String)
			}
		}
		if found == nil {
			if prev := s.divergence.Swap(nil); prev != nil && !s.IsFailed() {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Replica %s applies again: its divergence on error %s since %s is over", s.URL, prev.Errno, prev.Since.UTC().Format(time.RFC3339))
			}
			continue
		}
		d := s.divergence.Load()
		if d == nil || d.Errno != found.Errno {
			found.Since = time.Now()
			d = found
			s.divergence.Store(d)
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Replica %s diverged from its master: its SQL thread stopped on error %s (%s): %s", s.URL, d.Errno, divergenceSQLErrors[d.Errno], d.Error)
		}
		if d.ReseedAt.IsZero() && cluster.divergedReplicaReseedArmed(s, master) {
			d = cluster.reseedDivergedReplica(s, d)
		}
		cluster.SetState("ERR00150", state.State{ErrType: config.LvlErr, ErrDesc: fmt.Sprintf(clusterError["ERR00150"], s.URL, d.Errno, divergenceSQLErrors[d.Errno], d.Since.UTC().Format(time.RFC3339), d.Error, cluster.divergenceAction(s, d)), ErrFrom: "TOPO", ServerUrl: s.URL})
	}
}

// divergedReplicaReseedArmed tells whether a diverged replica may be reseeded now, automatically:
// the operator armed it (autorejoin, a rejoin reseed method, autorejoin-diverged-slave-reseed),
// this monitor acts (active, no failover, no split brain, no bootstrap), the master is up, and the
// replica runs no reseed, rejoin or maintenance already.
func (cluster *Cluster) divergedReplicaReseedArmed(s *ServerMonitor, master *ServerMonitor) bool {
	if !cluster.Conf.Autorejoin || !cluster.Conf.AutorejoinDivergedSlaveReseed || cluster.rejoinReseedMethod() == "" {
		return false
	}
	if !cluster.IsActive() || cluster.IsSplitBrain || cluster.StateMachine.IsInFailover() || cluster.inBootstrapReplication.Load() != 0 {
		return false
	}
	if master == nil || master.IsDown() {
		return false
	}
	return !s.IsMaintenance && !s.HasAnyReseedingState() && !s.rejoinInProgress.Load()
}

// reseedDivergedReplica starts the one automatic reseed of a diverged replica with the rejoin's
// armed method (reseedWithRejoinMethod), off the tick, and records it in the episode. The node is
// a replica of this cluster proven diverged by its own replication error, and the operator armed
// the reseed of a rejoin: the fresh-node proof of an automatic seed (#1979, a node misread as new)
// does not apply.
func (cluster *Cluster) reseedDivergedReplica(s *ServerMonitor, d *replicaDivergence) *replicaDivergence {
	next := *d
	next.ReseedAt = time.Now()
	next.ReseedWith = cluster.rejoinReseedMethod()
	s.divergence.Store(&next)
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn,
		"Replica %s diverged on error %s: reseeded with %s (autorejoin-diverged-slave-reseed); its data is replaced with the master's", s.URL, d.Errno, next.ReseedWith)
	// a reseed can run for hours: off the tick and outside its drain (tickWG)
	go func() {
		err := s.reseedWithRejoinMethod()
		if err == nil {
			return
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Reseed of the diverged replica %s with %s did not start: %s", s.URL, next.ReseedWith, err)
		if cur := s.divergence.Load(); cur != nil && cur.ReseedAt.Equal(next.ReseedAt) {
			failed := *cur
			failed.ReseedError = err.Error()
			s.divergence.Store(&failed)
		}
	}()
	return &next
}

// divergenceAction is what the state tells the operator to do next.
func (cluster *Cluster) divergenceAction(s *ServerMonitor, d *replicaDivergence) string {
	switch {
	case !d.ReseedAt.IsZero() && d.ReseedError != "":
		return fmt.Sprintf("the automatic reseed with %s at %s did not start (%s): reseed it by hand (server menu, Reseed)", d.ReseedWith, d.ReseedAt.UTC().Format(time.RFC3339), d.ReseedError)
	case !d.ReseedAt.IsZero() && s.HasAnyReseedingState():
		return fmt.Sprintf("reseed with %s running since %s", d.ReseedWith, d.ReseedAt.UTC().Format(time.RFC3339))
	case !d.ReseedAt.IsZero():
		return fmt.Sprintf("the automatic reseed with %s at %s did not repair it: reseed it by hand (server menu, Reseed); it is not retried by itself", d.ReseedWith, d.ReseedAt.UTC().Format(time.RFC3339))
	case !cluster.Conf.Autorejoin || !cluster.Conf.AutorejoinDivergedSlaveReseed || cluster.rejoinReseedMethod() == "":
		return "reseed it (server menu, Reseed), or arm the automatic reseed: autorejoin, a rejoin reseed method and autorejoin-diverged-slave-reseed"
	}
	return "its automatic reseed waits for this monitor to act, the master to be up and the replica out of maintenance, reseed or rejoin"
}
