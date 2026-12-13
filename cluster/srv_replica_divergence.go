// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.
// Redistribution/Reuse of this code is permitted under the GNU v3 license, as
// an additional term, ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integral text.

package cluster

import (
	"errors"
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
// autorejoin-diverged-slave-reseed on (off by default), the replica is reseeded once with that
// method; otherwise, or when that reseed did not repair it, the state is the blocker shown in the
// cluster view, with the action to take. A divergence back on a replica reseeded automatically is not reseeded again
// by itself until the replica has replicated without one for divergedReplicaReseedRearm: the
// reseed clears the error it repairs (RESET SLAVE, a restarted server), and a reseed per
// divergence would replace the replica's data in a loop while their cause stays. The managed
// channel only (replication-source-name): the links of other clusters are theirs (T27).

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

// divergedReplicaReseedRearm is how long a replica reseeded automatically for a divergence then
// replicates without one before a new divergence of it may be reseeded automatically again. A
// divergence back sooner says the reseed did not remove its cause (a writer on the replica, a
// replication filter): the replica is then left to the operator, its data kept.
const divergedReplicaReseedRearm = time.Hour

// divergenceReseed is the last automatic reseed of a replica for a divergence (the server's
// divergenceLastReseed): when, with which method, for which error, and since when the replica
// replicates again after it (zero while it does not).
type divergenceReseed struct {
	At           time.Time
	With         string
	Errno        string
	HealthySince time.Time
}

// startDivergedReplicaReseed starts the reseed of a diverged replica with the rejoin's armed
// method (a variable for the unit tests, which must not run one).
var startDivergedReplicaReseed = func(s *ServerMonitor) error { return s.reseedWithRejoinMethod() }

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

// The reseed methods of a rejoin, named by the setting that arms each.
const (
	rejoinReseedMysqldump = "autorejoin-mysqldump"
	rejoinReseedScript    = "backup-load-script"
	rejoinReseedLogical   = "autorejoin-logical-backup"
	rejoinReseedPhysical  = "autorejoin-physical-backup"
)

// rejoinReseedMethod names the reseed of a rejoin, the one reseedWithRejoinMethod runs: the first
// armed in this order, "" when none is.
func (cluster *Cluster) rejoinReseedMethod() string {
	switch {
	case cluster.Conf.AutorejoinMysqldump:
		return rejoinReseedMysqldump
	case cluster.Conf.BackupLoadScript != "":
		return rejoinReseedScript
	case cluster.Conf.AutorejoinLogicalBackup:
		return rejoinReseedLogical
	case cluster.Conf.AutorejoinPhysicalBackup:
		return rejoinReseedPhysical
	}
	return ""
}

// CheckDivergedReplicas runs every tick: ERR00150 for each replica of the cluster whose managed
// channel stopped on a divergence error, and its one automatic reseed when it is armed
// (divergedReplicaReseedArmed). An episode starts the first tick it is seen and ends when the
// replica applies again (or is no longer a replica, or stops on another error). It goes on while
// the replica is reseeded, rejoined or restarted, which hide the error without repairing it.
func (cluster *Cluster) CheckDivergedReplicas() {
	master := cluster.GetMaster()
	now := time.Now()
	for _, s := range cluster.Servers {
		if s == nil || s.IsPostgreSQLHost() || (master != nil && s.URL == master.URL) {
			continue
		}
		busy := s.HasAnyReseedingState() || s.rejoinInProgress.Load() || s.IsFailed()
		var found *replicaDivergence
		replicating := false
		if !s.IsFailed() {
			if ss, err := s.GetSlaveStatus(s.ReplicationSourceName); err == nil && ss != nil {
				found = divergenceOfSlaveStatus(ss.SlaveSQLRunning.String, ss.LastSQLErrno.String, ss.LastSQLError.String)
				replicating = ss.SlaveSQLRunning.String == "Yes" && ss.SlaveIORunning.String == "Yes"
			}
		}
		cluster.trackDivergedReplicaRearm(s, replicating && found == nil && !busy, now)
		if found == nil {
			if d := s.divergence.Load(); d != nil && busy {
				// the reseed (RESET SLAVE, a restore restarting the server), a rejoin or a restart
				// hides the error: the episode, the reseed it got and its state go on until the
				// replica is seen again (never closed and reopened by the restart: T5)
				cluster.setDivergenceState(s, d)
				continue
			}
			if prev := s.divergence.Swap(nil); prev != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Replica %s applies again: its divergence on error %s since %s is over", s.URL, prev.Errno, prev.Since.UTC().Format(time.RFC3339))
			}
			continue
		}
		d := s.divergence.Load()
		if d == nil || d.Errno != found.Errno {
			found.Since = now
			d = found
			s.divergence.Store(d)
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Replica %s diverged from its master: its SQL thread stopped on error %s (%s): %s", s.URL, d.Errno, divergenceSQLErrors[d.Errno], d.Error)
		}
		if d.ReseedAt.IsZero() && cluster.divergedReplicaReseedArmed(s, master) {
			d = cluster.reseedDivergedReplica(s, d)
		}
		cluster.setDivergenceState(s, d)
	}
}

// setDivergenceState raises ERR00150 for the divergence d of replica s, with the action to take.
func (cluster *Cluster) setDivergenceState(s *ServerMonitor, d *replicaDivergence) {
	cluster.SetState("ERR00150", state.State{ErrType: config.LvlErr, ErrDesc: fmt.Sprintf(clusterError["ERR00150"], s.URL, d.Errno, divergenceSQLErrors[d.Errno], d.Since.UTC().Format(time.RFC3339), d.Error, cluster.divergenceAction(s, d)), ErrFrom: "TOPO", ServerUrl: s.URL})
}

// trackDivergedReplicaRearm re-arms the automatic reseed of replica s once it has replicated
// without a divergence for divergedReplicaReseedRearm after its last one (replicating: both
// threads run, no divergence, no reseed, rejoin or restart).
func (cluster *Cluster) trackDivergedReplicaRearm(s *ServerMonitor, replicating bool, now time.Time) {
	last := s.divergenceLastReseed.Load()
	if last == nil {
		return
	}
	switch {
	case !replicating:
		if !last.HealthySince.IsZero() {
			next := *last
			next.HealthySince = time.Time{}
			s.divergenceLastReseed.CompareAndSwap(last, &next)
		}
	case last.HealthySince.IsZero():
		next := *last
		next.HealthySince = now
		s.divergenceLastReseed.CompareAndSwap(last, &next)
	case now.Sub(last.HealthySince) >= divergedReplicaReseedRearm:
		if s.divergenceLastReseed.CompareAndSwap(last, nil) {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Replica %s replicates without divergence since %s, after its automatic reseed with %s at %s: a new divergence may be reseeded automatically again", s.URL, last.HealthySince.UTC().Format(time.RFC3339), last.With, last.At.UTC().Format(time.RFC3339))
		}
	}
}

// divergedReplicaReseedArmed tells whether a diverged replica may be reseeded now, automatically:
// the operator armed it (autorejoin, a rejoin reseed method, autorejoin-diverged-slave-reseed),
// this monitor acts (active, no failover, no split brain, no bootstrap), the master is up, the
// replica runs no reseed, rejoin or maintenance already, and no automatic reseed of it waits its
// re-arming (divergedReplicaReseedRearm).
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
	if s.divergenceLastReseed.Load() != nil {
		return false // reseeded automatically before and diverged again since: not by itself
	}
	return !s.IsMaintenance && !s.HasAnyReseedingState() && !s.rejoinInProgress.Load()
}

// reseedDivergedReplica starts the one automatic reseed of a diverged replica with the rejoin's
// armed method (reseedWithRejoinMethod), off the tick, and records it in the episode and in the
// server's last automatic reseed, which outlives the episode. The node is a replica of this
// cluster proven diverged by its own replication error, and the operator armed the reseed of a
// rejoin: the fresh-node proof of an automatic seed (#1979, a node misread as new) does not apply.
func (cluster *Cluster) reseedDivergedReplica(s *ServerMonitor, d *replicaDivergence) *replicaDivergence {
	next := *d
	next.ReseedAt = time.Now()
	next.ReseedWith = cluster.rejoinReseedMethod()
	s.divergence.Store(&next)
	s.divergenceLastReseed.Store(&divergenceReseed{At: next.ReseedAt, With: next.ReseedWith, Errno: next.Errno})
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn,
		"Replica %s diverged on error %s: reseeded with %s (autorejoin-diverged-slave-reseed); its data is replaced with the master's", s.URL, d.Errno, next.ReseedWith)
	// a reseed can run for hours: off the tick and outside its drain (tickWG), its panic recovered
	// (panic.log) and recorded as the reseed's error, never the monitor's end (F2)
	go func() {
		defer cluster.LogPanicToFile("diverged-replica-reseed")
		err := errors.New("stopped on a panic, see panic.log")
		defer func() {
			if err == nil {
				return
			}
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Reseed of the diverged replica %s with %s did not start: %s", s.URL, next.ReseedWith, err)
			if cur := s.divergence.Load(); cur != nil && cur.ReseedAt.Equal(next.ReseedAt) {
				failed := *cur
				failed.ReseedError = err.Error()
				s.divergence.CompareAndSwap(cur, &failed)
			}
		}()
		err = startDivergedReplicaReseed(s)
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
	if last := s.divergenceLastReseed.Load(); last != nil {
		return fmt.Sprintf("its automatic reseed with %s at %s (error %s) did not remove the cause, it diverged again before replicating %s without one: not retried by itself, find what writes to the replica, then reseed it by hand (server menu, Reseed)", last.With, last.At.UTC().Format(time.RFC3339), last.Errno, divergedReplicaReseedRearm)
	}
	return "its automatic reseed waits for this monitor to act, the master to be up and the replica out of maintenance, reseed or rejoin"
}
