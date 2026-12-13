// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"fmt"
	"strings"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/state"
)

// A physical reseed or flashback that stops on an error says why, as a state (#2557). A reseed
// that gave up waiting for the jobs of its server (they never said they were ready to receive
// the backup) logged nothing at the default level: WARN0074 just closed, the replica stayed
// unseeded and nobody knew why. Every way it stops records its reason here: the give-up of the
// wait, the stream of the backup cut, the request that could not be processed, the job of the
// server reporting an error, the recovery after the restore failing. WARN0410 (HA state machine,
// server, WARNING: an ERROR there would make the cluster not failable, IsFailable, for one
// replica's reseed) stays open, tick after tick, until the next reseed of the server is armed,
// or the server replicates from the primary again.

// reseedFailure is the last reseed or flashback of a server that stopped on an error.
type reseedFailure struct {
	Task   string
	Reason string
	At     time.Time
}

// recordReseedFailure records why the reseed or flashback task of the server stopped, for
// WARN0410. The first reason of a reseed is kept, the most precise one (the stream that failed,
// before the job's error that follows from it): a record of the same task was made by this
// reseed, arming a reseed clears the record.
func (server *ServerMonitor) recordReseedFailure(task, reason string) {
	if f := server.lastReseedFailure.Load(); f != nil && f.Task == task {
		return
	}
	server.lastReseedFailure.Store(&reseedFailure{Task: task, Reason: boundedBackupReason(reason), At: time.Now()})
}

// clearReseedFailure drops the record: another reseed of the server is armed.
func (server *ServerMonitor) clearReseedFailure() {
	server.lastReseedFailure.Store(nil)
}

// reseedStopped ends a physical reseed or flashback whose backup stream could not be sent (the
// give-up of the wait for its jobs, a connection, the opening of the backup): an error line at
// the default level, the failure recorded for the reconciliation (MarkReseedFailed, a reseed
// only, as dispatchPhysicalJob does) and for WARN0410.
func (server *ServerMonitor) reseedStopped(task string, err error) {
	if err == nil {
		return
	}
	cluster := server.ClusterGroup
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Reseed %s of %s stopped: %s", task, server.URL, err)
	if !strings.HasPrefix(task, "flashback") {
		server.MarkReseedFailed(err)
	}
	server.recordReseedFailure(task, err.Error())
}

// sstWaitGiveUpReason is why a physical reseed or flashback gave up before sending its backup:
// the jobs of the server did not say they were ready to receive it (state 2 of the task) within
// the wait, and what they did meanwhile, read from where replication-manager reads it in its
// scheduler-jobs-mode (the jobs row in sql mode, the last report in api mode). A jobs script that
// runs in the other mode never matches.
func (server *ServerMonitor) sstWaitGiveUpReason(task string, attempts int, delay time.Duration) string {
	cluster := server.ClusterGroup
	mode := cluster.Conf.SchedulerJobsMode
	if mode == "" {
		mode = "sql"
	}
	seen := "no report of the task"
	if mode == "api" {
		if t := server.JobResults.Get(task); t != nil {
			seen = "its last report: " + jobStateText(t.State)
		}
	} else if server.Conn != nil {
		if st, _, _, _, err := dbhelper.GetJobTaskState(server.Conn, server.DBVersion, task, JobTimeout); err == nil {
			seen = "its jobs row: " + jobStateText(st)
		} else {
			seen = "its jobs row not read: " + err.Error()
		}
	}
	return fmt.Sprintf("the jobs of %s did not report ready to receive the backup within %d x %s (sst-wait-max-loop x sst-wait-retry-delay), %s -- replication-manager reads them in scheduler-jobs-mode=%s: the jobs script of the server must run in that mode and take the task", server.URL, attempts, delay, seen, mode)
}

// jobStateText names a job state for an operator.
func jobStateText(st int) string {
	switch st {
	case JobStateAvailable:
		return "state 0, not taken by the jobs script"
	case JobStateRunning:
		return "state 1, taken, never ready to receive"
	case JobStateHalted:
		return "state 2, ready to receive"
	case JobStateErrorExec, JobStateErrorAfter:
		return fmt.Sprintf("state %d, ended in error", st)
	}
	return fmt.Sprintf("state %d", st)
}

// reseedFailureResolved: the server replicates from the primary again (a server of the
// cluster, both threads running), the record at least two ticks old so that a status read
// before the reseed stopped its links does not close it.
func (cluster *Cluster) reseedFailureResolved(sv *ServerMonitor, f *reseedFailure) bool {
	if time.Since(f.At) < 2*time.Duration(cluster.Conf.MonitoringTicker)*time.Second {
		return false
	}
	master := cluster.GetMaster()
	if master == nil || !sv.IsSlave || sv.IsFailed() || sv.IsReplicationBroken() {
		return false
	}
	m, _ := cluster.GetMasterFromReplication(sv)
	return m != nil && m.URL == master.URL
}

// checkReseedFailureStates runs every tick: WARN0410 for each server whose last physical reseed
// or flashback stopped on an error, until the next one is armed or the server replicates from
// the primary again.
func (cluster *Cluster) checkReseedFailureStates() {
	for _, sv := range cluster.Servers {
		if sv == nil {
			continue
		}
		f := sv.lastReseedFailure.Load()
		if f == nil || sv.HasAnyReseedingState() {
			continue
		}
		if cluster.reseedFailureResolved(sv, f) {
			sv.lastReseedFailure.CompareAndSwap(f, nil)
			continue
		}
		cluster.SetState("WARN0410", state.State{ErrType: "WARNING", ErrKey: "WARN0410", ErrFrom: "JOB", ServerUrl: sv.URL,
			ErrDesc: fmt.Sprintf(clusterError["WARN0410"], f.Task, sv.URL, f.At.UTC().Format("2006-01-02 15:04:05"), f.Reason)})
	}
}
