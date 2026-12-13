// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"strings"
	"testing"

	"github.com/jmoiron/sqlx"

	"github.com/signal18/replication-manager/config"
)

// warn0410 is the text of WARN0410 open this tick, "" when it is not.
func warn0410(c *Cluster) string {
	for _, st := range c.StateMachine.GetOpenStates() {
		if st.ErrKey == "WARN0410" {
			return st.ErrDesc
		}
	}
	return ""
}

// #2557: a physical reseed that gives up waiting for the jobs of its server (they never say
// they are ready to receive the backup, e.g. a jobs script in another scheduler-jobs-mode)
// says why: the job's result, an error at the default level, the reconciliation's failure, and
// WARN0410 tick after tick until the next reseed of the server is armed.
func TestWaitAndSendSSTGiveUpIsAState(t *testing.T) {
	cl, server := newTestRuntimeOnlyClusterServer(t, "reseed-cluster", "replica", "3307")
	cl.Conf.SchedulerJobsMode = "api"
	cl.Conf.SSTWaitMaxLoop = 2
	cl.Conf.SSTWaitRetryDelay = 0
	server.Conn = &sqlx.DB{} // api mode: nothing is read from the database
	task := "reseedmariabackup"
	server.SetInReseedBackup(task)
	server.JobResults.Store(task, &config.Task{Task: task, State: JobStateRunning}) // taken, never ready

	err := server.WaitAndSendSST(task, "/backups/mariabackup.xbtream.gz", false, 0)
	if err == nil {
		t.Fatal("the wait must give up")
	}
	for _, want := range []string{"did not report ready to receive the backup", "2 x 0s", "state 1, taken, never ready to receive", "scheduler-jobs-mode=api"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("the give-up %q must say %q", err, want)
		}
	}
	if got := server.JobResults.Get(task); got == nil || got.State != JobStateErrorExec || got.Result != err.Error() {
		t.Fatalf("the job's result is the reason: %+v", got)
	}

	// what the sender of ProcessReseedPhysical does with it
	server.reseedStopped(task, err)
	server.SetInReseedBackup("")
	cl.checkReseedFailureStates()
	if desc := warn0410(cl); !strings.Contains(desc, "did not report ready") || !strings.Contains(desc, server.URL) || !strings.Contains(desc, task) {
		t.Fatalf("WARN0410 must name the server, the reseed and why, got %q", desc)
	}
	if msg := server.ReseedFailedSince(0); !strings.Contains(msg, "did not report ready") {
		t.Fatalf("the reconciliation must know the reseed failed, got %q", msg)
	}

	cl.StateMachine.ClearState()
	cl.checkReseedFailureStates()
	if warn0410(cl) == "" {
		t.Fatal("WARN0410 stays tick after tick")
	}

	cl.StateMachine.ClearState()
	if ok, _ := server.TrySetInReseedBackup(task); !ok {
		t.Fatal("the next reseed is armed")
	}
	server.SetInReseedBackup("")
	cl.checkReseedFailureStates()
	if warn0410(cl) != "" {
		t.Fatal("the next reseed closes WARN0410")
	}
}

// The first reason of a reseed is kept, the most precise: the stream that failed, before the
// job's error that follows from it. Another reseed's record replaces it.
func TestReseedFailureKeepsFirstReason(t *testing.T) {
	_, server := newTestRuntimeOnlyClusterServer(t, "reseed-cluster", "replica", "3307")
	server.recordReseedFailure("reseedmariabackup", "the stream of /backups/mariabackup.xbtream.gz to the server failed after 3s: broken pipe")
	server.recordReseedFailure("reseedmariabackup", "its job ended in error: broken pipe")
	if f := server.lastReseedFailure.Load(); f == nil || !strings.Contains(f.Reason, "the stream of") {
		t.Fatalf("the first reason is kept: %+v", f)
	}
	server.recordReseedFailure("flashbackmariabackup", "its job ended in error")
	if f := server.lastReseedFailure.Load(); f == nil || f.Task != "flashbackmariabackup" {
		t.Fatalf("another reseed's failure replaces it: %+v", f)
	}
}

// A restore whose recovery fails (here a relay: automatic recovery refused) records why: the
// backup is restored and the reseed did not end.
func TestRecoverPhysicalRestoreFailureIsRecorded(t *testing.T) {
	_, server := newTestRuntimeOnlyClusterServer(t, "reseed-cluster", "replica", "3307")
	server.IsRelay = true
	server.SetInReseedBackup("reseedmariabackup")
	if _, err := server.RecoverPhysicalRestore(&PhysicalRestoreMeta{GTID: "0-1-10"}); err == nil {
		t.Fatal("a relay's recovery is refused")
	}
	f := server.lastReseedFailure.Load()
	if f == nil || f.Task != "reseedmariabackup" || !strings.Contains(f.Reason, "the recovery after it failed") || !strings.Contains(f.Reason, "relay") {
		t.Fatalf("the failed recovery must be recorded for WARN0410: %+v", f)
	}
}
