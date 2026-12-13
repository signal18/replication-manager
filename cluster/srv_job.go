// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.
// Redistribution/Reuse of this code is permitted under the GNU v3 license, as
// an additional term, ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integral text.

package cluster

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"crypto/sha256"

	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/backupmgr"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/state"
)

type DBTask struct {
	task string
	ct   int
	id   int64
}

type jobCancelEntry struct {
	cancel        context.CancelFunc
	userRequested bool
}

/*
  - 0-2	Indicates Job still not done yet
  - 3		Indicate it's finished recently and check if there is post-job task
  - 4-6	Job completed
    either success or failed
*/
var (
	JobStateAvailable  int = 0
	JobStateRunning    int = 1
	JobStateHalted     int = 2
	JobStateFinished   int = 3
	JobStateSuccess    int = 4
	JobStateErrorExec  int = 5
	JobStateErrorAfter int = 6
)

// Timeout for getting job records
var JobTimeout time.Duration = time.Second

// terminalJobsReconcileMinInterval throttles JobsReconcileSQL, matching
// the interval cluster_job.go's jobsAPIDBRefreshMinInterval already uses for the
// same monitoring-scheduler=false condition on the dashboard-read path.
const terminalJobsReconcileMinInterval = 5 * time.Second

func (server *ServerMonitor) JobRun() {

}

func (server *ServerMonitor) JobsCheckSchedulerTable() error {
	cluster := server.ClusterGroup
	if cluster.Conf.SchedulerJobsMode == "api" {
		return nil
	}
	if server.IsDown() || cluster.IsInFailover() {
		return nil
	}

	//If no default connection no alert
	if server.Conn == nil {
		return nil
	}

	Conn, err := server.GetConnNoBinlog(server.Conn)
	if err != nil {
		return fmt.Errorf("Failed to create connection: %v", err)
	}
	defer Conn.Close()

	query := `SELECT
    COUNT(*) AS columns_present
FROM information_schema.columns
WHERE table_schema = 'replication_manager_schema'
  AND table_name = 'jobs'
  AND (
      (column_name='id'     AND column_type='int(11)'      AND is_nullable='NO' AND extra LIKE '%auto_increment%')
   OR (column_name='task'   AND column_type='varchar(20)'  AND is_nullable='YES')
   OR (column_name='port'   AND column_type='int(11)'      AND is_nullable='YES')
   OR (column_name='server' AND column_type='varchar(255)' AND is_nullable='YES')
   OR (column_name='done'   AND column_type='tinyint(4)'   AND is_nullable='NO' AND column_default='0')
   OR (column_name='state'  AND column_type='tinyint(4)'   AND is_nullable='NO' AND column_default='0')
   OR (column_name='result' AND column_type='mediumtext'   AND is_nullable='YES')
   OR (column_name='payload' AND column_type='mediumtext'  AND is_nullable='YES')
   OR (column_name='start'  AND column_type='datetime'     AND is_nullable='YES')
   OR (column_name='end'    AND column_type='datetime'     AND is_nullable='YES')
  );`

	var exist int
	err = server.ConnGetQueryWithTimeout(Conn.Conn, JobTimeout, &exist, query)
	if err != nil {
		return fmt.Errorf("Failed to check jobs table: %v", err)
	}

	if exist != 10 {
		err = server.jobsCreateTable()
		if err != nil {
			return fmt.Errorf("Failed to recreate jobs table: %v", err)
		}
	}

	return nil
}

func (server *ServerMonitor) JobsCreateTable() error {
	cluster := server.ClusterGroup
	if server.IsPostgreSQLHost() {
		// no jobs table on PostgreSQL: its sidecar is driven through the API
		return nil
	}
	// In API mode the jobs table is not used — but still ensure the
	// replication_manager_schema database exists (needed by checksum, benchmarks, etc.)
	if cluster.Conf.SchedulerJobsMode == "api" {
		if !server.jobsAPIHousekeepingDone {
			server.ensureReplicationManagerSchema()
			server.jobsDropTable()
			server.jobsAPIHousekeepingDone = true
		}
		return nil
	}
	// Reset if mode switches back to sql
	server.jobsAPIHousekeepingDone = false
	if err := server.jobsCreateTable(); err != nil {
		cluster.SetState("WARN0153", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0153"], server.URL, err), ErrFrom: "JOB"})
	}

	return nil
}

// ensureReplicationManagerSchema creates the replication_manager_schema database
// only if it doesn't already exist. Needed even in API mode for checksum, benchmarks, etc.
func (server *ServerMonitor) ensureReplicationManagerSchema() {
	if server.IsDown() || server.Conn == nil {
		return
	}
	conn, err := server.GetConnNoBinlog(server.Conn)
	if err != nil {
		return
	}
	defer conn.Close()
	var count int
	server.ConnGetQueryWithTimeout(conn.Conn, JobTimeout, &count,
		"/* replication-manager */ SELECT COUNT(*) FROM information_schema.schemata WHERE schema_name='replication_manager_schema'")
	if count == 0 {
		server.ConnExecQueryWithTimeout(conn.Conn, JobTimeout, "/* replication-manager */ CREATE DATABASE IF NOT EXISTS replication_manager_schema")
	}
}

// jobsDropTable drops the jobs table when switching to API mode.
// Checks information_schema first to avoid unnecessary DDL.
// Uses sql_log_bin=0 to avoid replication.
func (server *ServerMonitor) jobsDropTable() {
	cluster := server.ClusterGroup
	if server.IsDown() || server.Conn == nil {
		return
	}
	conn, err := server.GetConnNoBinlog(server.Conn)
	if err != nil {
		return
	}
	defer conn.Close()
	var count int
	err = server.ConnGetQueryWithTimeout(conn.Conn, JobTimeout, &count,
		"/* replication-manager */ SELECT COUNT(*) FROM information_schema.tables WHERE table_schema='replication_manager_schema' AND table_name='jobs'")
	if err != nil || count == 0 {
		return
	}
	_, err = server.ConnExecQueryWithTimeout(conn.Conn, JobTimeout, "/* replication-manager */ DROP TABLE replication_manager_schema.jobs")
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Failed to drop jobs table on %s: %s", server.URL, err)
	} else {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Dropped jobs table on %s (switched to API mode)", server.URL)
	}
}

func (server *ServerMonitor) jobsCreateTable() error {

	cluster := server.ClusterGroup
	if server.IsDown() || cluster.IsInFailover() {
		return nil
	}

	//If no default connection no alert
	if server.Conn == nil {
		return nil
	}

	Conn, err := server.GetConnNoBinlog(server.Conn)
	if err != nil {
		return fmt.Errorf("Failed to create connection: %v", err)
	}
	defer Conn.Close()

	master := cluster.GetMaster()
	if master != nil && cluster.Conf.SuperReadOnly && master.URL != server.URL && server.HasSuperReadOnlyCapability() {
		cluster.SetState("WARN0114", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0114"], server.URL), ErrFrom: "JOB"})
		return nil
	}

	// Check if schema exists before CREATE to avoid metadata lock on every tick
	var schemaExists int
	server.ConnGetQueryWithTimeout(Conn.Conn, JobTimeout, &schemaExists,
		"/* replication-manager */ SELECT COUNT(*) FROM information_schema.schemata WHERE schema_name='replication_manager_schema'")
	if schemaExists == 0 {
		_, err = server.ConnExecQueryWithTimeout(Conn.Conn, JobTimeout, "/* replication-manager */ CREATE DATABASE IF NOT EXISTS replication_manager_schema")
		if err != nil {
			return fmt.Errorf("Failed to create replication_manager_schema: %v", err)
		}
	}

	createquery := `/* replication-manager */ CREATE TABLE IF NOT EXISTS replication_manager_schema.jobs(id INT NOT NULL auto_increment PRIMARY KEY, task VARCHAR(20),  port INT, server VARCHAR(255), done TINYINT not null default 0, state tinyint not null default 0, result MEDIUMTEXT, payload MEDIUMTEXT, start DATETIME, end DATETIME, KEY idx1(task,done) ,KEY idx2(result(1),task), KEY idx3 (task, state), UNIQUE(task)) engine=innodb`

	// Check if jobs table exists before CREATE to avoid metadata lock on every tick
	var tableExists int
	server.ConnGetQueryWithTimeout(Conn.Conn, JobTimeout, &tableExists,
		"/* replication-manager */ SELECT COUNT(*) FROM information_schema.tables WHERE table_schema='replication_manager_schema' AND table_name='jobs'")
	if tableExists == 0 {
		_, err = server.ConnExecQueryWithTimeout(Conn.Conn, JobTimeout, createquery)
		if err != nil {
			return fmt.Errorf("Failed to create jobs table: %v", err)
		}
	}

	var exist int
	server.ConnGetQueryWithTimeout(Conn.Conn, JobTimeout, &exist, "/* replication-manager */ SELECT COUNT(CASE WHEN COLUMN_KEY = 'UNI' THEN 1 END) AS num_task_unique FROM INFORMATION_SCHEMA.COLUMNS WHERE TABLE_SCHEMA = 'replication_manager_schema' AND TABLE_NAME = 'jobs' GROUP BY table_name")

	if exist == 0 {
		server.ConnExecQueryWithTimeout(Conn.Conn, JobTimeout, "DROP TABLE IF EXISTS replication_manager_schema.jobs")
		_, err := server.ConnExecQueryWithTimeout(Conn.Conn, JobTimeout, createquery)
		if err != nil {
			return fmt.Errorf("Failed to create jobs table: %v", err)
		}
	}

	server.ConnGetQueryWithTimeout(Conn.Conn, JobTimeout, &exist, "SELECT COUNT(*) col_exists FROM INFORMATION_SCHEMA.COLUMNS WHERE TABLE_SCHEMA = 'replication_manager_schema' AND TABLE_NAME = 'jobs' AND COLUMN_NAME = 'state'")
	if exist == 0 {
		//Add column instead of changing create table for compatibility
		_, err := server.ConnExecQueryWithTimeout(Conn.Conn, JobTimeout, "ALTER TABLE replication_manager_schema.jobs ADD COLUMN state tinyint not null default 0 AFTER `done`")
		if err != nil {
			return fmt.Errorf("Failed to add column on jobs table: %v", err)
		}

		//Add index
		_, err = server.ConnExecQueryWithTimeout(Conn.Conn, JobTimeout, "ALTER TABLE replication_manager_schema.jobs ADD INDEX idx3 (task, state)")
		if err != nil {
			return fmt.Errorf("Failed to add index on jobs table: %v", err)
		}
	}

	server.ConnGetQueryWithTimeout(Conn.Conn, JobTimeout, &exist, "SELECT COUNT(*) col_exists FROM INFORMATION_SCHEMA.COLUMNS WHERE TABLE_SCHEMA = 'replication_manager_schema' AND TABLE_NAME = 'jobs' AND COLUMN_NAME = 'result' AND COLUMN_TYPE not like '%MEDIUMTEXT%'")
	if exist == 1 {
		_, err := server.ConnExecQueryWithTimeout(Conn.Conn, JobTimeout, "ALTER TABLE replication_manager_schema.jobs MODIFY COLUMN result MEDIUMTEXT DEFAULT NULL;")
		if err != nil {
			return fmt.Errorf("Failed to modify column result to MEDIUMTEXT on jobs table: %v", err)
		}
	}
	server.ConnGetQueryWithTimeout(Conn.Conn, JobTimeout, &exist, "SELECT COUNT(*) col_exists FROM INFORMATION_SCHEMA.COLUMNS WHERE TABLE_SCHEMA = 'replication_manager_schema' AND TABLE_NAME = 'jobs' AND COLUMN_NAME = 'payload'")
	if exist == 0 {
		_, err := server.ConnExecQueryWithTimeout(Conn.Conn, JobTimeout, "ALTER TABLE replication_manager_schema.jobs ADD COLUMN payload MEDIUMTEXT DEFAULT NULL AFTER result")
		if err != nil {
			return fmt.Errorf("Failed to add column payload on jobs table: %v", err)
		}
	}

	return nil
}

func jobTaskFreshnessTimestamp(task *config.Task) int64 {
	if task == nil {
		return 0
	}

	if task.End > 0 {
		return task.End
	}

	return task.Start
}

func jobTaskHasMeaningfulChanges(cached *config.Task, dbTask *config.Task) bool {
	if cached == nil || dbTask == nil {
		return cached != dbTask
	}

	return cached.Id != dbTask.Id ||
		cached.Task != dbTask.Task ||
		cached.Port != dbTask.Port ||
		cached.Server != dbTask.Server ||
		cached.Done != dbTask.Done ||
		cached.State != dbTask.State ||
		cached.Result != dbTask.Result ||
		cached.Payload != dbTask.Payload ||
		cached.Start != dbTask.Start ||
		cached.End != dbTask.End
}

func shouldUpdateCachedJobTask(cached *config.Task, dbTask *config.Task) bool {
	if dbTask == nil {
		return false
	}

	if cached == nil {
		return true
	}

	dbFreshness := jobTaskFreshnessTimestamp(dbTask)
	cachedFreshness := jobTaskFreshnessTimestamp(cached)

	if dbFreshness > cachedFreshness {
		return true
	}

	if dbFreshness < cachedFreshness {
		return false
	}

	return jobTaskHasMeaningfulChanges(cached, dbTask)
}

func (server *ServerMonitor) JobsUpdateEntries(Conn *sqlx.Conn) error {
	if server.IsPostgreSQLHost() {
		// no jobs table on PostgreSQL: its sidecar is driven through the API
		return nil
	}
	query := "SELECT id, task, port, server, done, state, result, payload, floor(UNIX_TIMESTAMP(start)) start, floor(UNIX_TIMESTAMP(end)) end FROM replication_manager_schema.jobs"

	ctx, cancel := context.WithTimeout(context.Background(), JobTimeout)
	rows, err := Conn.QueryContext(ctx, query)
	if err != nil {
		cancel()
		err2 := server.JobsCreateTable()
		if err2 != nil {
			return fmt.Errorf("Failed to retrieve data on jobs table: %v", err)
		}

		ctx, cancel = context.WithTimeout(context.Background(), JobTimeout)
		rows, err = Conn.QueryContext(ctx, query)
		if err != nil {
			cancel()
			return fmt.Errorf("Failed to retrieve data on jobs table: %v", err)
		}
	}
	defer rows.Close()
	defer cancel()

	for rows.Next() {
		var t config.Task
		var res sql.NullString
		var payload sql.NullString
		var end sql.NullInt64
		err := rows.Scan(&t.Id, &t.Task, &t.Port, &t.Server, &t.Done, &t.State, &res, &payload, &t.Start, &end)
		if err != nil {
			return fmt.Errorf("Failed to scan row values on jobs table: %v. Row: %v", err, t)
		}
		t.Result = res.String
		t.Payload = payload.String
		t.End = end.Int64
		if v, exists := server.JobResults.LoadOrStore(t.Task, &t); !exists {
			continue
		} else if shouldUpdateCachedJobTask(v, &t) {
			v.Set(t)
		}
	}

	server.SetNeedRefreshJobs(false)

	return nil
}

func (server *ServerMonitor) JobsHasEntries() bool {
	hasEntries := false
	server.JobResults.Range(func(k, v any) bool {
		hasEntries = true
		return false
	})
	return hasEntries
}

func (server *ServerMonitor) JobsRefreshEntries() error {
	cluster := server.ClusterGroup
	if cluster == nil {
		return nil
	}
	if cluster.IsInFailover() || cluster.InRollingRestart {
		return nil
	}
	if server.IsDown() {
		return nil
	}
	if server.Conn == nil {
		return fmt.Errorf("No connection pool on %s", server.URL)
	}
	if !server.TryStartLoadingJobList() {
		return errors.New("Waiting for previous update")
	}
	defer server.SetLoadingJobList(false)
	server.MarkJobsRefreshAttempt(time.Now())

	conn, err := server.GetConnNoBinlog(server.Conn)
	if err != nil {
		return fmt.Errorf("Error connecting to %s: %s", server.URL, err)
	}
	defer conn.Close()

	return server.JobsUpdateEntries(conn.Conn)
}

func (server *ServerMonitor) JobInsertTask(task string, port string, repmanhost string) (int64, error) {
	return server.jobInsertTask(task, port, repmanhost, nil)
}

func (server *ServerMonitor) JobInsertTaskWithPayload(task string, port string, repmanhost string, payload string) (int64, error) {
	return server.jobInsertTask(task, port, repmanhost, &payload)
}

// closeLogicalReseedJobRow closes the open jobs-table row of a logical reseed from a given
// path, with the outcome of its run: runErr, else the result the run recorded (JobResults).
//
// Why: JobReseedLogicalBackupFromPathPrepare inserts the row (SQL jobs mode: the restic reseed,
// a reseed from a chosen backup), replication-manager runs the restore itself, and dbjobs never
// takes a logical reseed task, so nothing else closed it. Left open, it refused the next reseed
// of the server and kept WARN0075 coming back. The default reseed inserts no row: nothing to
// close.
//
// How: only the open row no runner took is closed (WithdrawJobTask, idempotent), never the
// task's past rows, on a connection out of the binary log. No jobs table in API mode or on
// PostgreSQL. A restore that replaced the jobs table (the backup holds
// replication_manager_schema) leaves no row either.
//
// Owner: launchLogicalReseed, after its ProcessReseedLogical run. JobReseedLogicalBackupProcess
// closes it for a synchronous caller (none in production today); a second close finds nothing.
func (server *ServerMonitor) closeLogicalReseedJobRow(task string, runErr error) {
	cluster := server.ClusterGroup
	if cluster.Conf.SchedulerJobsMode == "api" || server.IsPostgreSQLHost() || server.Conn == nil {
		return
	}
	state, result := JobStateErrorExec, "the reseed ended without a result"
	switch t := server.JobResults.Get(task); {
	case runErr != nil:
		result = runErr.Error()
	case t != nil && t.Done == 1:
		state, result = t.State, t.Result
	}
	conn, err := server.GetConnNoBinlog(server.Conn)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Can not close the %s row of %s: %s; the next reseed of the server is refused until it is closed", task, server.URL, err)
		return
	}
	defer conn.Close()
	closed, query, err := dbhelper.WithdrawJobTask(conn, server.DBVersion, task, state, result, JobTimeout)
	if err != nil {
		cluster.LogSQL(query, err, server.URL, "Reseed", config.LvlWarn, "Can not close the %s row of %s: %s; the next reseed of the server is refused until it is closed", task, server.URL, err)
		return
	}
	if closed {
		server.SetNeedRefreshJobs(true)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Jobs row of %s on %s closed: state %d", task, server.URL, state)
	}
}

// jobTaskStillOpen reports whether a job row is still open: not ended
// (done=0) and in a state before the DB-side job finished (states 0 to 3).
func jobTaskStillOpen(state, done int) bool {
	return state <= 3 && done == 0
}

// jobOpenTaskError is the error returned when a task cannot be started
// because its previous job is still open in the jobs table.
func jobOpenTaskError(task string, id int64, state int) error {
	return fmt.Errorf("Task %s is still open in the jobs table (id %d, state %d): wait for it to end or cancel it", task, id, state)
}

func (server *ServerMonitor) jobInsertTask(task string, port string, repmanhost string, payload *string) (int64, error) {
	cluster := server.ClusterGroup
	if cluster.InRollingRestart {
		return 0, errors.New("In rolling restart")
	}

	if cluster.IsInFailover() {
		return 0, errors.New("In failover")
	}

	master := cluster.GetMaster()
	if master != nil && cluster.Conf.SuperReadOnly && master.URL != server.URL && server.HasSuperReadOnlyCapability() {
		cluster.SetState("WARN0114", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0114"], server.URL), ErrFrom: "JOB"})
		return 0, errors.New("In super read-only")
	}

	// In API mode, dispatch depends on the task's execution mode.
	// Remote tasks: set a cookie so the dbjobs script discovers them via the needs API.
	// Local tasks (mysqldump, mydumper): only track state in memory — repman runs them directly.
	if cluster.Conf.SchedulerJobsMode == "api" || server.IsPostgreSQLHost() {
		newTask := &config.Task{Task: task, Start: time.Now().Unix(), State: JobStateAvailable}
		if payload != nil {
			newTask.Payload = *payload
		}

		// Atomically claim the task slot with LoadOrStore instead of a separate
		// IsInTask check followed by a later Store: two concurrent callers can
		// both pass a plain check before either stores, dispatching the task
		// twice. LoadOrStore performs the check-and-set as one operation, so at
		// most one caller ever claims a given task.
		for {
			existing, loaded := server.JobResults.LoadOrStore(task, newTask)
			if !loaded {
				break // we claimed the slot
			}
			if existing.Done == 0 {
				return 0, fmt.Errorf("task %s is already in progress", task)
			}
			// Previous run finished; try to replace it with our claim. If another
			// caller wins this race, existing has since changed and we loop to
			// re-evaluate it rather than clobber their claim.
			if server.JobResults.CompareAndSwap(task, existing, newTask) {
				break
			}
		}

		// Attempt dispatch (cookie write for remote tasks) after claiming the
		// slot above, since the claim is what makes the check-and-set atomic.
		// On failure, release the claim so a stale Done=0 entry doesn't block
		// every retry forever.
		if config.IsRemoteTask(config.TaskName(task), cluster.Conf.SchedulerJobsExecOverrides) {
			if err := server.setTaskCookie(task); err != nil {
				server.JobResults.CompareAndDelete(task, newTask)
				return 0, fmt.Errorf("Failed to set cookie for remote task %s: %v", task, err)
			}
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "API mode: set cookie for task %s on %s", task, server.URL)
		}

		return 0, nil
	}

	if server.Conn == nil {
		return 0, fmt.Errorf("No pool connection")
	}

	// Create jobs table if not exists yet
	server.JobsCreateTable()

	conn, err := server.GetConnNoBinlog(server.Conn)
	if err != nil {
		return 0, fmt.Errorf("Job can't connect: %v", err)
	}
	defer conn.Close()

	if task == "" {
		return 0, errors.New("Job can't insert empty task")
	}

	query := "SELECT id, task, done, state FROM replication_manager_schema.jobs WHERE id = (SELECT max(id) FROM replication_manager_schema.jobs WHERE task = '" + task + "')"
	ctx, cancel := context.WithTimeout(context.Background(), JobTimeout)
	rows, err := conn.QueryContext(ctx, query)
	if err != nil {
		cancel()
		return 0, fmt.Errorf("Failed to retrieve data on jobs table: %v", err)
	}
	defer rows.Close()
	defer cancel()

	t, _ := server.JobResults.LoadOrStore(task, &config.Task{Task: task, Start: time.Now().Unix()})
	nr := 0
	for rows.Next() {
		nr = 1
		rows.Scan(&t.Id, &t.Task, &t.Done, &t.State)

		if jobTaskStillOpen(t.State, t.Done) {
			return 0, jobOpenTaskError(task, t.Id, t.State)
		}
	}
	rows.Close()
	cancel()

	//delete row to reset all values
	if nr > 0 {
		_, err = server.ConnExecQueryWithTimeout(conn.Conn, JobTimeout, fmt.Sprintf("DELETE FROM replication_manager_schema.jobs WHERE ID = %d", t.Id))
		if err != nil {
			return 0, fmt.Errorf("Failed to delete row on jobs table for %s: %v", t.Task, err)
		}
	}

	//Reuse the same id
	var res sql.Result
	if payload == nil {
		res, err = server.ConnExecQueryWithTimeout(conn.Conn, JobTimeout, "INSERT INTO replication_manager_schema.jobs(id, task, port, server, start) VALUES(?, ?, ?, ?, NOW())", t.Id, task, port, repmanhost)
	} else {
		res, err = server.ConnExecQueryWithTimeout(conn.Conn, JobTimeout, "INSERT INTO replication_manager_schema.jobs(id, task, port, server, payload, start) VALUES(?, ?, ?, ?, ?, NOW())", t.Id, task, port, repmanhost, *payload)
	}
	if err != nil {
		return 0, fmt.Errorf("Failed to insert row on jobs table for %s: %v", t.Task, err)
	}

	if payload != nil {
		t.Payload = *payload
	}

	server.SetNeedRefreshJobs(true)
	return res.LastInsertId()
}

// setTaskCookie maps a remote task name to the corresponding wait cookie for
// API mode. Only remote tasks (executed by the dbjobs script on the database
// host) are listed here. Logical tasks (mysqldump, mydumper, analyze, etc.)
// are executed directly by replication-manager and must NOT have cookies set,
// otherwise the dbjobs script would also attempt to run them.
func (server *ServerMonitor) setTaskCookie(task string) error {
	switch config.TaskName(task) {
	// Physical backup — dbjobs runs xtrabackup/mariabackup on DB host. Each
	// tool gets its own cookie so dbjobs_new.sh's fixed poll order (xtrabackup
	// checked before mariabackup) can't claim a mariabackup task as xtrabackup.
	// Clear the sibling tool's cookie (and the old pre-split shared one) first:
	// a stale leftover from a previous run or a pre-upgrade install could
	// otherwise still be picked up by the poll for the *other* tool before its
	// own cookie is ever checked.
	case config.ConstTaskXB:
		server.DelWaitMariabackupCookie()
		server.delLegacyPhysicalBackupCookie()
		return server.SetWaitXtrabackupCookie()
	case config.ConstTaskMB:
		server.DelWaitXtrabackupCookie()
		server.delLegacyPhysicalBackupCookie()
		return server.SetWaitMariabackupCookie()
	// PostgreSQL tools — the jobs sidecar runs them
	case config.ConstTaskPgDump, config.ConstTaskPgBaseBackup, config.ConstTaskPgStandby, config.ConstTaskPgReseed, config.ConstTaskPgSchemaSync, config.ConstTaskPgRestore, config.ConstTaskPgRestoreLogical, config.ConstTaskPgReseedLogical:
		return server.createCookie(postgresJobCookie(task))
	// Logical backup — dbjobs runs the dump client on DB host (srv_job_backup_remote.go)
	case config.ConstTaskDump:
		return server.createCookie(postgresJobCookie(task))
	// Optimize — dbjobs runs mysqlcheck on DB host
	case config.ConstTaskOptimize:
		return server.SetWaitOptimizeCookie()
	// mariadb-upgrade — dbjobs runs the upgrade tool of the server's release
	case config.ConstTaskMariadbUpgrade:
		return server.SetWaitMariadbUpgradeCookie()
	// Service control — dbjobs runs systemctl on DB host
	case config.ConstTaskRestart:
		return server.SetWaitRestartCookie()
	case config.ConstTaskStop:
		return server.SetWaitStopCookie()
	case config.ConstTaskStart:
		return server.SetWaitStartCookie()
	// Reseed/flashback — dbjobs receives stream and prepares on DB host
	case config.ConstTaskReseedXB:
		return server.SetWaitReseedXtrabackupCookie()
	case config.ConstTaskReseedMB:
		return server.SetWaitReseedMariabackupCookie()
	case config.ConstTaskFlashXB:
		return server.SetWaitFlashbackXtrabackupCookie()
	case config.ConstTaskFlashMB:
		return server.SetWaitFlashbackMariabackupCookie()
	// Log collection — dbjobs reads local log files on DB host
	case config.ConstTaskError:
		return server.SetWaitErrorlogCookie()
	case config.ConstTaskSlowQuery:
		return server.SetWaitSlowqueryCookie()
	case config.ConstTaskAuditLog:
		return server.SetWaitAuditlogCookie()
	case config.ConstTaskSqlError:
		return server.SetWaitSqlErrorlogCookie()
	// ZFS — dbjobs runs zfs rollback on DB host
	case config.ConstTaskZFS:
		return server.createCookie("cookie_waitzfssnapback")
	// packed Aria — dbjobs packs the pending CDC pack requests' tables on the DB host
	case config.ConstTaskAriaPack:
		return server.createCookie(ariaPackCookie)
	// cpimport — dbjobs loads a CDC version's ColumnStore table (cluster_replplugin_cpimport.go)
	case config.ConstTaskCpimport:
		return server.createCookie(cpimportCookie)
	default:
		return fmt.Errorf("no cookie mapping for task %s", task)
	}
}

// delTaskCookie removes the wait cookie for a remote task, mirroring
// setTaskCookie's mapping in reverse. Used by ReconcileRestoredAPIJobs for
// best-effort cleanup: without it, a task already reconciled to a terminal
// state would still get dispatched to dbjobs off a stale cookie the next
// time it polls CheckTaskNeeded (server/api_database.go), contradicting the
// terminal state we just recorded.
func (server *ServerMonitor) delTaskCookie(task string) error {
	switch config.TaskName(task) {
	// Also clears the old pre-split shared cookie here, not just on the next
	// setTaskCookie: reconciliation should leave the datadir fully clean
	// immediately rather than waiting for the next physical backup dispatch.
	case config.ConstTaskXB:
		server.delLegacyPhysicalBackupCookie()
		return server.DelWaitXtrabackupCookie()
	case config.ConstTaskMB:
		server.delLegacyPhysicalBackupCookie()
		return server.DelWaitMariabackupCookie()
	case config.ConstTaskOptimize:
		return server.DelWaitOptimizeCookie()
	case config.ConstTaskMariadbUpgrade:
		return server.DelWaitMariadbUpgradeCookie()
	case config.ConstTaskRestart:
		return server.DelWaitRestartCookie()
	case config.ConstTaskStop:
		return server.DelWaitStopCookie()
	case config.ConstTaskStart:
		return server.DelWaitStartCookie()
	case config.ConstTaskReseedXB:
		return server.DelWaitReseedXtrabackupCookie()
	case config.ConstTaskReseedMB:
		return server.DelWaitReseedMariabackupCookie()
	case config.ConstTaskFlashXB:
		return server.DelWaitFlashbackXtrabackupCookie()
	case config.ConstTaskFlashMB:
		return server.DelWaitFlashbackMariabackupCookie()
	case config.ConstTaskError:
		return server.DelWaitErrorlogCookie()
	case config.ConstTaskSlowQuery:
		return server.DelWaitSlowqueryCookie()
	case config.ConstTaskAuditLog:
		return server.DelWaitAuditlogCookie()
	case config.ConstTaskSqlError:
		return server.DelWaitSqlErrorlogCookie()
	case config.ConstTaskZFS:
		return server.delCookie("cookie_waitzfssnapback")
	case config.ConstTaskAriaPack:
		return server.delCookie(ariaPackCookie)
	case config.ConstTaskCpimport:
		return server.delCookie(cpimportCookie)
	case config.ConstTaskDump:
		return server.delCookie(postgresJobCookie(task))
	default:
		return nil
	}
}

func (server *ServerMonitor) HasRunningDBJobs() (bool, error) {
	if server.ClusterGroup.Conf.SchedulerJobsMode == "api" || server.IsPostgreSQLHost() {
		return false, nil
	}
	if server.Conn == nil {
		return false, errors.New("no pool connection")
	}

	conn, err := server.GetConnNoBinlog(server.Conn)
	if err != nil {
		return false, err
	}
	if conn == nil {
		return false, errors.New("no connection established")
	}
	defer conn.Close()

	query := "SELECT COUNT(*) FROM replication_manager_schema.jobs WHERE done=0 AND state IN (?, ?)"
	var count int
	err = server.ConnGetQueryWithTimeout(conn.Conn, JobTimeout, &count, query, JobStateRunning, JobStateHalted)
	if err != nil {
		if isTableMissingError(err) {
			return false, nil
		}
		return false, err
	}

	return count > 0, nil
}

func (server *ServerMonitor) JobServerStop() (int64, error) {
	cluster := server.ClusterGroup
	jobid, err := server.JobInsertTask("stop", server.SSTPort, cluster.Conf.MonitorAddress)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Stop server: %s %s", server.URL, err)
		return jobid, err
	}
	return jobid, err
}

func (server *ServerMonitor) JobServerRestart() (int64, error) {
	cluster := server.ClusterGroup
	jobid, err := server.JobInsertTask("restart", server.SSTPort, cluster.Conf.MonitorAddress)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Restart server: %s %s", server.URL, err)
		return jobid, err
	}
	return jobid, err
}

func (server *ServerMonitor) JobOptimize() (int64, error) {
	cluster := server.ClusterGroup
	if server.IsDown() {
		return 0, nil
	}
	return server.JobInsertTask("optimize", "0", cluster.Conf.MonitorAddress)
}

// JobMariadbUpgrade queues the mariadbupgrade task (#2022): the server's jobs container,
// the database image, runs the upgrade tool of the server's own release
// (mariadb-upgrade, mysql_upgrade before it) on the system tables only, without writing
// to the binary log, so each server is upgraded by its own task. A server upgraded
// without it keeps the system tables of its old release: every dump of it fails
// ("Column count of mysql.proc is wrong", preprod curepipe db2 on MariaDB 13.0.2).
// MySQL 8.0.16 and later upgrade their system tables at start, and PostgreSQL has none.
func (server *ServerMonitor) JobMariadbUpgrade() (int64, error) {
	cluster := server.ClusterGroup
	if server.IsDown() {
		return 0, fmt.Errorf("%s is down", server.URL)
	}
	if server.IsPostgreSQLHost() {
		return 0, fmt.Errorf("%s is a PostgreSQL server: no system tables to upgrade", server.URL)
	}
	if server.DBVersion != nil && server.DBVersion.IsMySQLOrPercona() && server.DBVersion.GreaterEqual("8.0.16") {
		return 0, fmt.Errorf("%s runs %s, which upgrades its system tables at start", server.URL, server.DBVersion.ToString())
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Queuing the upgrade of the system tables of %s", server.URL)
	return server.JobInsertTask(string(config.ConstTaskMariadbUpgrade), "0", cluster.Conf.MonitorAddress)
}

// OptimizeSQL runs OPTIMIZE TABLE directly via SQL on the server with
// binlog disabled, iterating over all tables from the cached DictTables.
func (server *ServerMonitor) OptimizeSQL() error {
	cluster := server.ClusterGroup
	if server.Conn == nil {
		return fmt.Errorf("no connection pool on %s", server.URL)
	}

	conn, err := server.GetConnNoBinlog(server.Conn)
	if err != nil {
		return fmt.Errorf("failed to get no-binlog connection on %s: %s", server.URL, err)
	}
	defer conn.Close()

	master := cluster.GetMaster()
	if master == nil {
		return fmt.Errorf("no master found, cannot get table list")
	}

	tables := master.DictTables.ToNewMap()
	if len(tables) == 0 {
		return fmt.Errorf("no tables in DictTables cache")
	}

	var optimized, failed int
	for _, t := range tables {
		if t.Engine != "InnoDB" {
			continue
		}
		fqn := "`" + t.TableSchema + "`.`" + t.TableName + "`"
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModDbOptimize, config.LvlInfo,
			"Optimizing %s on %s", fqn, server.URL)
		_, err := server.ConnExecQueryWithTimeout(conn.Conn, 3600*time.Second, "OPTIMIZE TABLE "+fqn)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModDbOptimize, config.LvlErr,
				"OPTIMIZE TABLE %s failed on %s: %s", fqn, server.URL, err)
			failed++
		} else {
			optimized++
		}
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModDbOptimize, config.LvlInfo,
		"SQL optimize completed on %s: %d tables optimized, %d failed", server.URL, optimized, failed)
	return nil
}

func (server *ServerMonitor) JobZFSSnapBack() (int64, error) {
	cluster := server.ClusterGroup
	if server.IsDown() {
		return 0, nil
	}
	return server.JobInsertTask("zfssnapback", "0", cluster.Conf.MonitorAddress)
}

func (server *ServerMonitor) JobsCheckRunning() error {
	cluster := server.ClusterGroup
	if cluster.Conf.SchedulerJobsMode == "api" {
		return server.jobsCheckRunningFromMemory()
	}
	if server.IsDown() || cluster.InRollingRestart {
		return nil
	}

	if server.Conn == nil {
		return fmt.Errorf("No connection pool on %s", server.URL)
	}

	Conn, err := server.GetConnNoBinlog(server.Conn)
	if err != nil {
		return fmt.Errorf("Error connecting to %s: %s", server.URL, err)
	}
	defer Conn.Close()

	tasks, err := server.GetTasksByState(Conn.Conn, JobStateAvailable)
	if err != nil {
		return fmt.Errorf("Error retrieving jobs on %s: %s", server.URL, err)
	}

	for _, task := range tasks {
		if task.ct > 10 {
			cluster.SetState("ERR00060", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(cluster.GetErrorList()["ERR00060"], server.URL), ErrFrom: "JOB", ServerUrl: server.URL})
			purge := "DELETE from replication_manager_schema.jobs WHERE task='" + task.task + "' AND done=0 AND result IS NULL order by start asc limit  " + strconv.Itoa(task.ct-1)
			_, err := server.ConnExecQueryWithTimeout(Conn.Conn, JobTimeout, purge)
			if err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Scheduler error purging replication_manager_schema.jobs %s", err)
			}
		} else {
			if task.task == "optimized" {
				cluster.SetState("WARN0072", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(cluster.GetErrorList()["WARN0072"], server.URL), ErrFrom: "JOB", ServerUrl: server.URL})
			} else if task.task == "restart" {
				cluster.SetState("WARN0096", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(cluster.GetErrorList()["WARN0096"], server.URL), ErrFrom: "JOB", ServerUrl: server.URL})
			} else if task.task == "stop" {
				cluster.SetState("WARN0097", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(cluster.GetErrorList()["WARN0097"], server.URL), ErrFrom: "JOB", ServerUrl: server.URL})
			} else if task.task == "xtrabackup" {
				cluster.SetState("WARN0073", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(cluster.GetErrorList()["WARN0073"], cluster.Conf.BackupPhysicalType, server.URL), ErrFrom: "JOB", ServerUrl: server.URL})
			} else if task.task == "mariabackup" {
				cluster.SetState("WARN0073", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(cluster.GetErrorList()["WARN0073"], cluster.Conf.BackupPhysicalType, server.URL), ErrFrom: "JOB", ServerUrl: server.URL})
			} else if task.task == "mysqldump" || task.task == "mydumper" {
				cluster.SetState("WARN0175", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(cluster.GetErrorList()["WARN0175"], cluster.Conf.BackupLogicalType, server.URL), ErrFrom: "JOB", ServerUrl: server.URL})
			} else if task.task == "reseedxtrabackup" {
				cluster.SetState("WARN0074", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(cluster.GetErrorList()["WARN0074"], cluster.Conf.BackupPhysicalType, server.URL), ErrFrom: "JOB", ServerUrl: server.URL})
			} else if task.task == "reseedmariabackup" {
				cluster.SetState("WARN0074", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(cluster.GetErrorList()["WARN0074"], cluster.Conf.BackupPhysicalType, server.URL), ErrFrom: "JOB", ServerUrl: server.URL})
			} else if task.task == "reseedmysqldump" {
				cluster.SetState("WARN0075", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(cluster.GetErrorList()["WARN0075"], cluster.Conf.BackupLogicalType, server.URL), ErrFrom: "JOB", ServerUrl: server.URL})
			} else if task.task == "reseedmydumper" {
				cluster.SetState("WARN0075", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(cluster.GetErrorList()["WARN0075"], cluster.Conf.BackupLogicalType, server.URL), ErrFrom: "JOB", ServerUrl: server.URL})
			} else if task.task == "flashbackxtrabackup" {
				cluster.SetState("WARN0076", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(cluster.GetErrorList()["WARN0076"], cluster.Conf.BackupPhysicalType, server.URL), ErrFrom: "JOB", ServerUrl: server.URL})
			} else if task.task == "flashbackmariabackup" {
				cluster.SetState("WARN0076", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(cluster.GetErrorList()["WARN0076"], cluster.Conf.BackupPhysicalType, server.URL), ErrFrom: "JOB", ServerUrl: server.URL})
			} else if task.task == "flashbackmydumper" {
				cluster.SetState("WARN0077", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(cluster.GetErrorList()["WARN0077"], cluster.Conf.BackupLogicalType, server.URL), ErrFrom: "JOB", ServerUrl: server.URL})
			} else if task.task == "flashbackmysqldump" {
				cluster.SetState("WARN0077", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(cluster.GetErrorList()["WARN0077"], cluster.Conf.BackupLogicalType, server.URL), ErrFrom: "JOB", ServerUrl: server.URL})
			}
		}
	}

	return nil
}

// jobsCheckRunningFromMemory scans JobResults for pending tasks in API mode
// and sets the same WARN states as the SQL-based JobsCheckRunning.
//
// Mirrors JobsCheckRunning's GetTasksByState(Conn, JobStateAvailable) filter
// by also skipping any task no longer in JobStateAvailable, not just Done
// ones. Without this, a task that dbjobs has already picked up (State ==
// JobStateRunning, reported via the "processing" job-state callback) keeps
// re-opening its WARN state every tick until Done -- so the WARN never has
// an open->resolved edge until the task finishes on its own. For physical
// reseed/flashback (WARN0074/WARN0076), ProcessReseedPhysical/
// ProcessFlashbackPhysical (cluster.go's StateProcessing) only fire on that
// resolved edge, and that's what actually streams the backup to the target
// -- so the target sits on a blocking receive waiting for a stream repman
// never starts sending. Same root cause JobsReconcileSQL's doc comment
// describes for the SQL-mode fallback; it was fixed there but not here.
func (server *ServerMonitor) jobsCheckRunningFromMemory() error {
	cluster := server.ClusterGroup
	server.JobResults.Range(func(k, v any) bool {
		t := v.(*config.Task)
		if t.Done == 1 || t.State != JobStateAvailable {
			return true // skip completed or already picked up by dbjobs
		}
		switch config.TaskName(t.Task) {
		case config.ConstTaskOptimize:
			cluster.SetState("WARN0072", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(cluster.GetErrorList()["WARN0072"], server.URL), ErrFrom: "JOB", ServerUrl: server.URL})
		case config.ConstTaskRestart:
			cluster.SetState("WARN0096", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(cluster.GetErrorList()["WARN0096"], server.URL), ErrFrom: "JOB", ServerUrl: server.URL})
		case config.ConstTaskStop:
			cluster.SetState("WARN0097", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(cluster.GetErrorList()["WARN0097"], server.URL), ErrFrom: "JOB", ServerUrl: server.URL})
		case config.ConstTaskXB, config.ConstTaskMB:
			cluster.SetState("WARN0073", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(cluster.GetErrorList()["WARN0073"], t.Task, server.URL), ErrFrom: "JOB", ServerUrl: server.URL})
		case config.ConstTaskDump, config.ConstTaskMydumper:
			cluster.SetState("WARN0175", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(cluster.GetErrorList()["WARN0175"], t.Task, server.URL), ErrFrom: "JOB", ServerUrl: server.URL})
		case config.ConstTaskReseedXB, config.ConstTaskReseedMB:
			cluster.SetState("WARN0074", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(cluster.GetErrorList()["WARN0074"], t.Task, server.URL), ErrFrom: "JOB", ServerUrl: server.URL})
		case config.ConstTaskReseedDump, config.ConstTaskReseedMydumper:
			cluster.SetState("WARN0075", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(cluster.GetErrorList()["WARN0075"], t.Task, server.URL), ErrFrom: "JOB", ServerUrl: server.URL})
		case config.ConstTaskFlashXB, config.ConstTaskFlashMB:
			cluster.SetState("WARN0076", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(cluster.GetErrorList()["WARN0076"], t.Task, server.URL), ErrFrom: "JOB", ServerUrl: server.URL})
		case config.ConstTaskFlashDump, config.ConstTaskFlashMydumper:
			cluster.SetState("WARN0077", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(cluster.GetErrorList()["WARN0077"], t.Task, server.URL), ErrFrom: "JOB", ServerUrl: server.URL})
		}
		return true
	})

	return nil
}

// ReconcileRestoredAPIJobs converts any restored-but-unfinished API-mode job
// (Done == 0) into a terminal error state, and best-effort clears any wait
// cookie for a reconciled remote task so it cannot still be dispatched to
// dbjobs off stale disk state after we've already recorded it as failed.
// Call once per server, only on a genuine process startup (never on a
// cluster settings reload) — see cluster.go's InitFromConf/cluster.initiated
// gating.
func (server *ServerMonitor) ReconcileRestoredAPIJobs() {
	cluster := server.ClusterGroup
	if cluster.Conf.SchedulerJobsMode != "api" || server.JobResults == nil {
		return
	}
	now := time.Now().Unix()
	server.JobResults.Callback(func(task string, t *config.Task) bool {
		if t.Done != 0 {
			return true
		}
		t.Done = 1
		t.State = JobStateErrorExec
		t.Result = "replication-manager restarted before this job finished"
		if t.Start == 0 {
			t.Start = now
		}
		t.End = now
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn,
			"Reconciled stale API job %s on %s to error state: job was still unfinished when repman restarted", task, server.URL)

		// Not gated on IsRemoteTask(...): that reflects the *current*
		// SchedulerJobsExecOverrides, which can differ from what was in
		// effect when the cookie was originally set (it's parsed fresh from
		// config on every load, not fixed for the process lifetime). Whether
		// a cookie exists is what actually drives dispatch in
		// CheckTaskNeeded(), so always attempt cleanup — delTaskCookie is
		// already a no-op for tasks that never had one.
		if err := server.delTaskCookie(task); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlDbg,
				"Cookie cleanup for reconciled task %s on %s: %v", task, server.URL, err)
		}
		return true
	})
}

func (server *ServerMonitor) JobsCheckPending(Conn *sqlx.Conn) error {
	if server.IsPostgreSQLHost() {
		// no jobs table on PostgreSQL: its sidecar is driven through the API
		return nil
	}
	if server.ClusterGroup.Conf.SchedulerJobsMode == "api" {
		return nil
	}
	var err error
	// Prevent interrupting current reseed
	if inReseed, task := server.GetReseedingState(); inReseed {
		return fmt.Errorf("Server is in reseeding state by %s", task)
	}
	// Set timeout for old task
	server.ConnExecQueryWithTimeout(Conn, JobTimeout, "UPDATE replication_manager_schema.jobs SET state=5, result='Timeout waiting for job to start', done=1, end=now() where state=0 and start <= DATE_SUB(NOW(), interval 1 hour)")

	// Stale-running cleanup, scoped to short-lived DB log jobs only: if one
	// of these is still state=1/done=0 after an hour, its completion write
	// (doneJob's backgrounded final UPDATE, or the dbjobs process itself)
	// was lost, not that it's still legitimately running. Backup/reseed/
	// flashback jobs are deliberately excluded — they can legitimately run
	// far longer than an hour, so timing them out generically would risk
	// cancelling real in-progress work.
	logTasks := fmt.Sprintf("'%s','%s','%s','%s'", config.ConstTaskError, config.ConstTaskSlowQuery, config.ConstTaskAuditLog, config.ConstTaskSqlError)
	if res, err := server.ConnExecQueryWithTimeout(Conn, JobTimeout, fmt.Sprintf(
		"UPDATE replication_manager_schema.jobs SET state=5, done=1, end=now(), result='Timeout waiting for job to finish' where state=1 and done=0 and task in (%s) and start <= DATE_SUB(NOW(), interval 1 hour)", logTasks)); err == nil {
		if n, _ := res.RowsAffected(); n > 0 {
			server.SetNeedRefreshJobs(true)
		}
	} else {
		server.ClusterGroup.LogModulePrintf(server.ClusterGroup.Conf.Verbose, config.ConstLogModTask, config.LvlWarn,
			"Stale-running log job cleanup failed on %s: %v", server.URL, err)
	}

	tasks, err := server.GetTasksByState(Conn, JobStateHalted)
	if err != nil {
		return fmt.Errorf("Error retrieving pending tasks on %s: %s", server.URL, err)
	}

	for _, task := range tasks {
		if strings.HasPrefix(task.task, "reseed") || strings.HasPrefix(task.task, "flashback") {
			res := "Replication-manager is down while preparing task, cancelling operation for data safety."
			query := "UPDATE replication_manager_schema.jobs SET state=5, done=1, end=now(), result='%s' where task = '%s'"
			server.ConnExecQueryWithTimeout(Conn, JobTimeout, fmt.Sprintf(query, res, task.task))
			server.SetNeedRefreshJobs(true)
		}
	}

	return nil
}

func (server *ServerMonitor) JobsCheckErrors(Conn *sqlx.Conn) error {
	if server.IsPostgreSQLHost() {
		// no jobs table on PostgreSQL: its sidecar is driven through the API
		return nil
	}
	var err error
	cluster := server.ClusterGroup

	query := "SELECT task, result FROM replication_manager_schema.jobs WHERE done=0 AND state=5"
	ctx, cancel := context.WithTimeout(context.Background(), JobTimeout)
	rows, err := Conn.QueryContext(ctx, query)
	if err != nil {
		cancel()
		err2 := server.JobsCreateTable()
		if err2 != nil {
			return fmt.Errorf("Failed to retrieve data on jobs table: %v", err)
		}

		ctx, cancel = context.WithTimeout(context.Background(), JobTimeout)
		rows, err = Conn.QueryContext(ctx, query)
		if err != nil {
			cancel()
			return fmt.Errorf("Failed to retrieve data on jobs table: %v", err)
		}
	}
	defer rows.Close()
	defer cancel()

	ct := 0
	p := make([]string, 0)
	for rows.Next() {
		ct++
		var task, result sql.NullString
		rows.Scan(&task, &result)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Job %s ended with ERROR: %s", task.String, result.String)
		p = append(p, "'"+task.String+"'")
		switch task.String {
		case "reseedxtrabackup", "reseedmariabackup", "flashbackxtrabackup", "flashbackmariabackup":
			if server.HasWaitResticReseedCookie() {
				if err := server.DelWaitResticReseedCookie(); err != nil {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModRestic, config.LvlWarn,
						"Failed to clear restic reseed cookie after job error for %s: %s", task.String, err)
				}
			}
			server.cleanupResticReseedForTask(task.String, "job-error")
			if server.HasReseedingState(task.String) {
				server.recordReseedFailure(task.String, "its job ended in error: "+result.String) // WARN0410 (#2557)
				defer server.SetInReseedBackup("")
			}
		case "xtrabackup", "mariabackup":
			server.openFailedPhysicalBackupState()
			server.failEncryptedPhysicalBackup(result.String)
		}
	}

	if ct > 0 {
		// end=NOW() here (not at the original failure site) because this is where
		// these rows are actually settled: WaitAndSendSST/WaitAndSendSSTStream
		// deliberately leave reseed/flashback SST failures at done=0 so this scan
		// can find them and run the cleanup above before marking them done.
		query := "UPDATE replication_manager_schema.jobs SET done=1, end=NOW() WHERE done=0 AND state=5 and task in (%s)"
		server.ExecQueryNoBinLog(fmt.Sprintf(query, strings.Join(p, ",")), JobTimeout)
		server.SetNeedRefreshJobs(true)
	}

	return err
}

func (server *ServerMonitor) registerJobCancel(task string, cancel context.CancelFunc) {
	if strings.TrimSpace(task) == "" || cancel == nil {
		return
	}
	server.jobCancelMutex.Lock()
	if server.jobCancelEntries == nil {
		server.jobCancelEntries = make(map[string]*jobCancelEntry)
	}
	server.jobCancelEntries[task] = &jobCancelEntry{cancel: cancel}
	server.jobCancelMutex.Unlock()
}

func (server *ServerMonitor) clearJobCancel(task string) {
	if strings.TrimSpace(task) == "" {
		return
	}
	server.jobCancelMutex.Lock()
	if server.jobCancelEntries != nil {
		if server.jobCancelEntries[task] != nil {
			delete(server.jobCancelEntries, task)
		}
	}
	server.jobCancelMutex.Unlock()
}

func (server *ServerMonitor) requestJobCancel(task string) bool {
	task = strings.TrimSpace(task)
	if task == "" {
		return false
	}
	var cancel context.CancelFunc
	server.jobCancelMutex.Lock()
	entry := server.jobCancelEntries[task]
	if entry != nil {
		entry.userRequested = true
		cancel = entry.cancel
	}
	server.jobCancelMutex.Unlock()
	if cancel != nil {
		cancel()
		return true
	}
	return entry != nil
}

func (server *ServerMonitor) isJobCancelRequested(task string) bool {
	task = strings.TrimSpace(task)
	if task == "" {
		return false
	}
	server.jobCancelMutex.Lock()
	entry := server.jobCancelEntries[task]
	requested := entry != nil && entry.userRequested
	server.jobCancelMutex.Unlock()
	return requested
}

func (server *ServerMonitor) JobsCancelTasks(force bool, tasks ...string) error {
	var err error
	var canCancel bool = true
	cluster := server.ClusterGroup
	cleanupRequested := false
	cleanupCanceled := func() {
		for _, task := range tasks {
			server.cleanupResticReseedForTask(task, "job-canceled")
		}
	}
	defer func() {
		if cleanupRequested {
			cleanupCanceled()
		}
	}()

	master := cluster.GetMaster()
	if master != nil && cluster.Conf.SuperReadOnly && master.URL != server.URL && server.HasSuperReadOnlyCapability() {
		cluster.SetState("WARN0114", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0114"], server.URL), ErrFrom: "JOB"})
		return nil
	}

	//Check for already running task
	server.JobResults.Range(func(k, v any) bool {
		key := k.(string)
		val := v.(*config.Task)
		if slices.Contains(tasks, key) {
			if server.HasReseedingState(key) && val.State > 0 {
				canCancel = false
			}
		}
		return true
	})

	cancelRequested := false
	for _, task := range tasks {
		if server.requestJobCancel(task) {
			cancelRequested = true
		}
	}
	if cancelRequested {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Cancel requested for running tasks on %s", server.URL)
	} else if !(canCancel || force) {
		// a running task registered for cancel (a backup, a logical reseed) is cancelled above
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Failed to cancel tasks. No rows found or tasks already started: %v", server.URL)
	}

	if !cluster.Conf.MonitorScheduler {
		for _, task := range tasks {
			server.JobsUpdateState(task, "cancelled by user", 5, 1)
			if server.HasReseedingState(task) {
				server.SetInReseedBackup("")
			}
		}
		cleanupRequested = true
	}

	if server.IsDown() {
		if canCancel || force {
			server.SetInReseedBackup("")
			server.SetNeedRefreshJobs(true)
			cleanupRequested = true
		}
		return nil
	}

	if server.Conn == nil {
		return nil
	}

	conn, err := server.GetConnNoBinlog(server.Conn)
	if err != nil {
		return fmt.Errorf("Error connecting to %s: %s", server.URL, err)
	}
	defer conn.Close()

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Cancelling tasks on %s as requested", server.URL)
	//Using lock to prevent wrong reads
	_, err = server.ConnExecQueryWithTimeout(conn.Conn, JobTimeout, "LOCK TABLES replication_manager_schema.jobs WRITE;")
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Job can't lock table jobs for cancel task")
		return err
	}
	defer server.ConnExecQueryWithTimeout(conn.Conn, JobTimeout, "UNLOCK TABLES;")

	query := "UPDATE replication_manager_schema.jobs SET done=1, state=5, result='cancelled by user' WHERE done=0 AND state=0 and task in (?);"
	if force {
		query = "UPDATE replication_manager_schema.jobs SET done=1, state=5, result='cancelled by user' WHERE task in (?);"
	}

	query, args, err := sqlx.In(query, tasks)
	if err != nil {
		return fmt.Errorf("Error processing args %s: %s", server.URL, err)
	}

	// Rebind the query to match the database's bind type
	query = conn.Rebind(query)

	var res sql.Result
	res, err = server.ConnExecQueryWithTimeout(conn.Conn, JobTimeout, query, args...)
	if err != nil {
		return fmt.Errorf("Error exec query for cancel tasks on %s: %s", server.URL, err)
	}

	aff, err := res.RowsAffected()
	if err == nil {
		if aff > 0 {
			for _, task := range tasks {
				if server.HasReseedingState(task) {
					server.SetInReseedBackup("")
				}
			}
			cleanupRequested = true
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Task cancelled successfully on %s", server.URL)
		} else if !cancelRequested {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Failed to cancel task on %s. No rows found or task already started", server.URL)
		}
	}

	server.SetNeedRefreshJobs(true)

	return err
}

func (server *ServerMonitor) JobsCheckStates() error {
	var err error
	cluster := server.ClusterGroup

	// In api mode the jobs table is not the source of truth (dbjobs report via the API),
	// so polling it here spams ERROR 1146 "Table 'replication_manager_schema.jobs' doesn't
	// exist". Mirror JobsCheckRunning's guard and skip the SQL path entirely.
	if cluster.Conf.SchedulerJobsMode == "api" {
		return nil
	}

	if cluster.IsInFailover() {
		return nil
	}

	if cluster.InRollingRestart {
		return nil
	}

	if server.IsDown() {
		return nil
	}

	if server.Conn == nil {
		return fmt.Errorf("No connection pool on %s", server.URL)
	}

	if !server.TryStartLoadingJobList() {
		return errors.New("Waiting for previous update")
	}
	defer server.SetLoadingJobList(false)

	conn, err := server.GetConnNoBinlog(server.Conn)
	if err != nil {
		return fmt.Errorf("Error connecting to %s: %s", server.URL, err)
	}
	defer conn.Close()

	master := cluster.GetMaster()
	if master != nil && cluster.Conf.SuperReadOnly && master.URL != server.URL && server.HasSuperReadOnlyCapability() {
		cluster.SetState("WARN0114", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0114"], server.URL), ErrFrom: "JOB"})
		return nil
	}

	server.JobsCheckFinished(conn.Conn)
	server.JobsCheckErrors(conn.Conn)
	server.JobsCheckPending(conn.Conn)

	if server.NeedRefreshJobsPending() {
		err = server.JobsUpdateEntries(conn.Conn)
		return err
	}

	return nil
}

// JobsReconcileSQL drives the SQL jobs table directly for the
// monitoring-scheduler=false + scheduler-jobs-mode=sql combination, standing
// in for the two SQL-based checks the monitor loop otherwise only runs when
// MonitorScheduler is true (JobsCheckRunning, JobsCheckFinished/JobsCheckErrors
// via JobsCheckStates):
//
//   - JobsCheckRunning(): queries GetTasksByState(Conn, JobStateAvailable) and
//     opens WARN0074/etc for tasks currently Available. This is the piece that
//     was missing before: the previous scheduler-off fallback,
//     jobsCheckRunningFromMemory(), decides purely from the in-memory
//     JobResults cache's Done flag, with no notion of SQL state at all -- so
//     WARN0074 stayed open continuously for the task's entire lifetime instead
//     of resolving the moment dbjobs picks it up (state Available -> Processing,
//     the SQL-side signal dbjobs_new.sh writes and the only interface it has
//     with repman -- it has no other channel to report through). Since
//     ProcessReseedPhysical (the code that actually dials out and streams the
//     backup) only ever fires on that resolved edge (cluster.go's
//     StateProcessing), the old fallback meant it could never fire before the
//     task was already fully finished by dbjobs on its own -- reliably too
//     late to matter, since dbjobs is sitting on a blocking socket accept
//     waiting for repman to connect.
//   - JobsCheckFinished()/JobsCheckErrors(): a job dbjobs already finished on
//     disk (done=1/state=3 in SQL) reaches AfterJobProcess() (channel-aware
//     server.StartSlave() post-processing) and JobResults gets synced from SQL
//     truth, without which WARN0074 also never correctly resolves and stays
//     stuck open.
//
// Deliberately narrower than JobsCheckStates(): it skips JobsCheckPending(),
// whose scheduler/down-style cancellation semantics assume the scheduler is
// actively driving dispatch. Running that with the scheduler off risks
// cancelling a job dbjobs is still legitimately processing.
//
// Throttled to terminalJobsReconcileMinInterval: unlike JobsCheckStates()
// (only ever called when MonitorScheduler is true, where a SQL scan on every
// tick is an accepted, expected cost), this runs on the scheduler-off path
// that previously did zero SQL work per tick -- an unthrottled call here,
// including JobsCheckFinished()'s conditional 3s flush-wait, would be a real
// monitoring-load regression for that mode. The attempt is marked
// unconditionally as soon as the TTL gate passes, before any of the checks
// below, so a persistent failure (e.g. no connection pool) still can't retry
// on every tick and defeat the throttle.
//
// The throttle is bypassed entirely while a reseed/flashback or backup is
// actively in flight (server.IsReseeding set, or cluster.IsInBackup()):
// those are foreground, time-sensitive, actively-watched operations that
// should be reconciled every tick -- what MonitorScheduler=true gives for
// free -- not held to the general idle-server SQL-load throttle, which
// exists to protect servers with nothing happening, not ones mid-operation.
func (server *ServerMonitor) JobsReconcileSQL() error {
	cluster := server.ClusterGroup

	active := server.HasAnyReseedingState() || cluster.IsInBackup()
	if !active {
		if !server.HasTerminalJobsReconcileTTLExpired(terminalJobsReconcileMinInterval) {
			return nil
		}
		server.MarkTerminalJobsReconcileAttempt(time.Now())
	}

	if cluster.IsInFailover() || cluster.InRollingRestart {
		return nil
	}
	if server.IsDown() {
		return nil
	}
	if server.Conn == nil {
		return fmt.Errorf("No connection pool on %s", server.URL)
	}

	if !server.TryStartLoadingJobList() {
		return errors.New("Waiting for previous update")
	}
	defer server.SetLoadingJobList(false)

	conn, err := server.GetConnNoBinlog(server.Conn)
	if err != nil {
		return fmt.Errorf("Error connecting to %s: %s", server.URL, err)
	}
	defer conn.Close()

	master := cluster.GetMaster()
	if master != nil && cluster.Conf.SuperReadOnly && master.URL != server.URL && server.HasSuperReadOnlyCapability() {
		cluster.SetState("WARN0114", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0114"], server.URL), ErrFrom: "JOB"})
		return nil
	}

	// JobsCheckRunning opens its own connection internally (it's shared with
	// the MonitorScheduler=true path, which never has one of these already
	// open) rather than reusing conn above -- a second short-lived connection
	// acquisition within this same throttled pass, not worth a signature
	// change to a function scheduler-on mode also depends on as-is.
	if err := server.JobsCheckRunning(); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlDbg, "Job reconciliation (running) on %s: %s", server.URL, err)
	}
	if err := server.JobsCheckFinished(conn.Conn); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlDbg, "Job reconciliation (finished) on %s: %s", server.URL, err)
	}
	if err := server.JobsCheckErrors(conn.Conn); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlDbg, "Job reconciliation (errors) on %s: %s", server.URL, err)
	}

	return server.JobsUpdateEntries(conn.Conn)
}

func (server *ServerMonitor) JobsCheckFinished(conn *sqlx.Conn) error {
	if server.IsPostgreSQLHost() {
		// no jobs table on PostgreSQL: its sidecar is driven through the API
		return nil
	}
	var err error
	cluster := server.ClusterGroup

	master := cluster.GetMaster()
	if master != nil && cluster.Conf.SuperReadOnly && master.URL != server.URL && server.HasSuperReadOnlyCapability() {
		cluster.SetState("WARN0114", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0114"], server.URL), ErrFrom: "JOB"})
		return nil
	}

	var logs [][]string = make([][]string, 0)
	tasks, err := server.GetTasksByState(conn, JobStateFinished, 1)
	for _, task := range tasks {
		var logrow []string
		if err := server.AfterJobProcess(conn, task); err != nil {
			logrow = []string{config.LvlErr, "[ERROR] Scheduler error fetching finished replication_manager_schema.jobs %s", err.Error()}
			logs = append(logs, logrow)
		} else {
			if !slices.Contains([]string{"errorlog", "slowquery", "sqlerrorlog", "auditlog"}, task.task) {
				logrow = []string{config.LvlInfo, "[SUCCESS] Finished %s successfully", task.task}
				logs = append(logs, logrow)
			}
		}

		server.SetNeedRefreshJobs(true)
	}

	// Wait for the writelog API to flush a finished job's status before we log it
	// — but ONLY when there was actually a finished task. This runs on the
	// monitoring hot path (Ping → Refresh → JobsCheckStates), so an unconditional
	// sleep taxed every tick for every server even with no finished job, which
	// (compounded by a stuck backup) is enough to trip the global heartbeat stall
	// detector. Sleep only when there is something to flush.
	if len(logs) > 0 {
		time.Sleep(3 * time.Second)
	}
	for _, logrow := range logs {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, logrow[0], logrow[1], logrow[2])
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, logrow[0], logrow[1], logrow[2])
	}

	return err
}

func (server *ServerMonitor) JobRunViaSSH() error {
	cluster := server.ClusterGroup

	// Atomically check and acquire the job lock
	if !server.TryAcquireJobLock() {
		loglvl := config.LvlErr

		if cluster.Conf.SchedulerJobsSSH {
			loglvl = config.LvlDbg
		}

		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, loglvl, "Cancel dbjob via ssh since another job is running")
		return errors.New("Cancel dbjob via ssh since another job is running")
	}

	defer server.ReleaseJobLock()

	if cluster.IsInFailover() {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Cancel dbjob via ssh during failover")
		return errors.New("Cancel dbjob via ssh during failover")
	}

	client, err := server.GetCluster().OnPremiseConnect(server)
	if err != nil {
		if !server.HaveSSHError {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "OnPremise run job on %s: %s", server.URL, err)
			server.HaveSSHError = true
		}
		return err
	} else {
		server.HaveSSHError = false
	}
	defer client.Close()

	// the script reaches replication-manager only through replication-manager-cli: put it on the
	// host first; without it the run is skipped with the cause in JobsCliError
	if err := server.ensureJobsCliViaSSH(client); err != nil {
		if prev := server.jobsCliError.Load(); prev == nil || *prev != err.Error() {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Database jobs of %s not run: %s", server.URL, err)
		}
		server.setJobsCliError(err.Error())
		return err
	}
	server.setJobsCliError("")

	var (
		stdout bytes.Buffer
		stderr bytes.Buffer
	)
	scriptpath := server.Datadir + "/init/init/dbjobs_new"

	if _, err := os.Stat(scriptpath); os.IsNotExist(err) {
		server.GetDatabaseConfig()
	} else if script, err := os.ReadFile(scriptpath); err == nil && !bytes.Contains(script, []byte(`readonly TMP_DIR="`+server.GetJobDatadir()+`"`)) {
		// Rendered before the server's variables were read: its jobs folder may be one the
		// server lists as a database (#2202).
		server.GetDatabaseConfig()
	}

	if server.GetCluster().GetConf().OnPremiseSSHDbJobScript != "" {
		scriptpath = server.GetCluster().GetConf().OnPremiseSSHDbJobScript
	}

	filerc, err2 := os.Open(scriptpath)
	if err2 != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "JobRunViaSSH %s, scriptpath : %s", err2, scriptpath)
		return errors.New("Cancel dbjob can't open script")

	}
	defer filerc.Close()
	buf := new(bytes.Buffer)
	buf.ReadFrom(filerc)

	buf2 := strings.NewReader(server.GetSshEnv())
	r := io.MultiReader(buf2, buf)

	// cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlDbg, "Running database jobs via SSH script: %s with env: %v", scriptpath, server.GetSshEnv())

	if err = client.Shell().SetStdio(r, &stdout, &stderr).Start(); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Database jobs run via SSH: %s", stderr.String())
	}
	out := stdout.String()

	//Log Task - Debug Level
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlDbg, "Job run via ssh script: %s ,out: %s ,err: %s", scriptpath, out, stderr.String())
	return nil
}

// Job state always updated in replication-manager runtime.
// JobsUpdateState updates a task's state for the normal case, where a real
// jobs-table row may exist (it was created via JobInsertTask). Start/End are
// only stamped here in API mode, where there is no jobs table at all;
// otherwise the SQL UPDATE below (when the scheduler is active) is the
// source of truth for those fields.
//
// Call sites that deliberately skip JobInsertTask — so there is no DB row for
// this task run regardless of scheduler state — must use
// JobsUpdateStateRuntimeOnly instead, not infer "no DB row" from
// !MonitorScheduler: some callers (JobServerStop, JobServerRestart,
// JobOptimize) call JobInsertTask unconditionally and do get a real row even
// with the scheduler disabled.
func (server *ServerMonitor) JobsUpdateState(task, result string, state, done int) error {
	cluster := server.ClusterGroup
	// a PostgreSQL server has no jobs table (its SQL is MySQL dialect): runtime only, like the API mode
	return server.jobsUpdateState(task, result, state, done, cluster.Conf.SchedulerJobsMode == "api" || server.IsPostgreSQLHost())
}

// JobsUpdateStateRuntimeOnly behaves like JobsUpdateState but always stamps
// Start/End from the in-memory cache, regardless of SchedulerJobsMode or
// MonitorScheduler, and never touches the jobs table. Use it only from call
// sites that never call JobInsertTask for this task, e.g. manual logical
// backup/reseed flows (cluster/srv_job_backup.go) — JobsUpdateState alone
// would leave Start/End blank forever there since there is no DB row to fall
// back on, and running the SQL UPDATE against a task that was never inserted
// would just be a wasted round trip against zero matching rows.
//
// No error return: jobsUpdateState's runtimeOnly path only ever touches the
// in-memory cache and always returns nil, so a caller checking an error here
// would be dead code that can never fire — do not add one back.
func (server *ServerMonitor) JobsUpdateStateRuntimeOnly(task, result string, state, done int) {
	server.jobsUpdateState(task, result, state, done, true)
}

// failPhysicalBackupRun is API mode's counterpart of JobsCheckErrors for a physical backup job
// that reports an error. It flags the run as failed and withdraws the encrypted artifact the
// receiver already published, on the metadata of the run itself (never LastBackupMeta.Physical
// read later: the receiver's keep-until-valid rollback switches it to the previous backup).
//
//   - The job was still running (state before the terminal ones): done here, BEFORE the terminal
//     state is published. The receiver waits for that state, then finalizes the metadata and
//     rolls back to the previous backup, so a handler running after the state could withdraw or
//     rewrite that previous backup. The receiver writes the metadata; the handler does not.
//   - The job had already reported a success: the receiver may be gone, nobody finalizes this
//     report. The run's metadata is returned and jobsUpdateState withdraws it after the state
//     is published, then rewrites the metadata (lateFailedPhysicalBackup).
//   - The job had already reported an error, or no run of the task is tracked (a stray report,
//     or one after a restart): nothing to do.
func (server *ServerMonitor) failPhysicalBackupRun(task, result string, state, done int) (late *backupmgr.BackupMetadata) {
	if done != 1 || state != JobStateErrorExec || (task != config.ConstBackupPhysicalTypeXtrabackup && task != config.ConstBackupPhysicalTypeMariaBackup) {
		return nil
	}
	t := server.JobResults.Get(task)
	if t == nil {
		// No run of this task is tracked (a stray report, or one after a restart): the last
		// physical backup on record is a finished one, not a run this error is about.
		return nil
	}
	prior := t.State
	if prior >= JobStateErrorExec {
		return nil
	}
	// the alert of a failed physical backup, as JobsCheckErrors opens it in SQL mode (#2557)
	server.openFailedPhysicalBackupState()
	server.backupMetaMutex.Lock()
	meta := server.LastBackupMeta.Physical // the run this report is about
	server.backupMetaMutex.Unlock()
	if prior >= JobStateFinished {
		return meta
	}
	server.withdrawFailedPhysicalBackup(meta, result)
	// The withdraw rewrote the run's metadata without the mutex. Taking and releasing it once here
	// orders those writes before the receiver's own Lock, which it takes after it sees the terminal
	// state: it does not guard the withdraw itself against a concurrent reader, and it does not
	// remove the existing unsynchronized hand-off of the state (task.State is written by
	// jobsUpdateState and polled by the receiver without a lock).
	server.backupMetaMutex.Lock()
	server.backupMetaMutex.Unlock() //nolint:staticcheck // ordering only, see above
	if jobStateFailBeforePublish != nil {
		jobStateFailBeforePublish() // test seam
	}
	return nil
}

// lateFailedPhysicalBackup withdraws the artifact of a run whose job reported an error after a
// success, and rewrites its metadata as incomplete, unless the run is no longer the last physical
// backup of the server (a rollback or a newer run took its place): the metadata written is the
// last backup's, never another one's.
func (server *ServerMonitor) lateFailedPhysicalBackup(meta *backupmgr.BackupMetadata, reason string) {
	if !server.withdrawFailedPhysicalBackup(meta, reason) {
		return
	}
	server.backupMetaMutex.Lock()
	current := server.LastBackupMeta.Physical == meta
	server.backupMetaMutex.Unlock()
	if current {
		server.WriteBackupMetadata(backupmgr.BackupMethodPhysical)
	}
}

// jobStateFailBeforePublish is a test seam: called after the failed run is flagged and withdrawn,
// before its terminal state is published.
var jobStateFailBeforePublish func()

func (server *ServerMonitor) jobsUpdateState(task, result string, state, done int, runtimeOnly bool) error {
	var err error
	cluster := server.ClusterGroup
	now := time.Now().Unix()

	var lateFailed *backupmgr.BackupMetadata
	if runtimeOnly {
		lateFailed = server.failPhysicalBackupRun(task, result, state, done)
	}

	if t, exists := server.JobResults.LoadOrStore(task, &config.Task{
		Task:   task,
		State:  state,
		Result: result,
		Done:   done,
	}); exists {
		wasDone := t.Done
		t.State = state
		t.Done = done
		t.Result = result

		if runtimeOnly {
			if done == 1 {
				if t.Start == 0 {
					t.Start = now
				}
				t.End = now
			} else {
				if t.Start == 0 || wasDone == 1 {
					t.Start = now
				}
				t.End = 0
			}
		}
	} else if runtimeOnly {
		if done == 1 {
			t.Start = now
			t.End = now
		} else {
			t.Start = now
			t.End = 0
		}
	}

	// runtimeOnly callers (JobsUpdateState in API mode, or JobsUpdateStateRuntimeOnly)
	// never have a DB row for this task -- API mode has no jobs table at all, and
	// JobsUpdateStateRuntimeOnly's callers deliberately never call JobInsertTask.
	// Stop here, or this would fall through to the SQL section below and run a
	// no-op UPDATE against a row that was never inserted.
	if runtimeOnly {
		if lateFailed != nil {
			server.lateFailedPhysicalBackup(lateFailed, result)
		}
		return nil
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlDbg, "Job state updated in runtime. Continue to update state in jobs table.")

	if !cluster.Conf.MonitorScheduler {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Monitoring scheduler is inactive, task only updated in runtime")
		return nil
	}

	if server.Conn == nil {
		return errors.New("No connection pool")
	}

	conn, err := server.GetConnNoBinlog(server.Conn)
	if err != nil {
		return fmt.Errorf("Error connecting to %s: %s", server.URL, err)
	}
	defer conn.Close()

	if done == 1 {
		_, err = server.ConnExecQueryWithTimeout(conn.Conn, JobTimeout, "UPDATE replication_manager_schema.jobs SET done=?, state=?, result=?, end=NOW() WHERE task =?;", done, state, result, task)
	} else {
		_, err = server.ConnExecQueryWithTimeout(conn.Conn, JobTimeout, "UPDATE replication_manager_schema.jobs SET done=?, state=?, result=? WHERE task =?;", done, state, result, task)
	}
	if err != nil {
		return err
	}

	server.SetNeedRefreshJobs(true)
	return err
}

// JobsUpdatePayload updates a task's payload for the normal case, where a
// real jobs-table row may exist (it was created via JobInsertTask).
//
// Call sites that deliberately skip JobInsertTask — so there is no DB row for
// this task run regardless of scheduler state — must use
// JobsUpdatePayloadRuntimeOnly instead; see JobsUpdateState/
// JobsUpdateStateRuntimeOnly for the same distinction and why it can't be
// inferred from !MonitorScheduler alone.
func (server *ServerMonitor) JobsUpdatePayload(task, payload string) error {
	cluster := server.ClusterGroup
	return server.jobsUpdatePayload(task, payload, cluster.Conf.SchedulerJobsMode == "api")
}

// JobsUpdatePayloadRuntimeOnly behaves like JobsUpdatePayload but never
// touches the jobs table, regardless of SchedulerJobsMode or
// MonitorScheduler. Use it only from call sites that never call
// JobInsertTask for this task (e.g. JobReseedLogicalBackupPrepare).
//
// No error return: jobsUpdatePayload's runtimeOnly path only ever touches the
// in-memory cache and always returns nil, so a caller checking an error here
// would be dead code that can never fire — do not add one back.
func (server *ServerMonitor) JobsUpdatePayloadRuntimeOnly(task, payload string) {
	server.jobsUpdatePayload(task, payload, true)
}

func (server *ServerMonitor) jobsUpdatePayload(task, payload string, runtimeOnly bool) error {
	cluster := server.ClusterGroup
	if t, exists := server.JobResults.LoadOrStore(task, &config.Task{
		Task: task,
	}); exists {
		t.Payload = payload
	} else {
		t.Payload = payload
	}

	// See jobsUpdateState's identical early return for why this must not fall
	// through to the SQL section: there is no DB row for a runtimeOnly task.
	if runtimeOnly {
		return nil
	}

	if !cluster.Conf.MonitorScheduler {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Monitoring scheduler is inactive, payload only updated in runtime")
		return nil
	}

	if server.Conn == nil {
		return errors.New("No connection pool")
	}

	conn, err := server.GetConnNoBinlog(server.Conn)
	if err != nil {
		return fmt.Errorf("Error connecting to %s: %s", server.URL, err)
	}
	defer conn.Close()

	_, err = server.ConnExecQueryWithTimeout(conn.Conn, JobTimeout, "UPDATE replication_manager_schema.jobs SET payload=? WHERE task =?;", payload, task)
	if err != nil {
		return err
	}

	server.SetNeedRefreshJobs(true)
	return nil
}

type ConfigReceiverResponse struct {
	MonitorAddress    string `json:"monitor_address"`
	DummyConfigPort   string `json:"dummy_config_port"`
	CurrentConfigPort string `json:"current_config_port"`
	CurrentPIDFile    string `json:"current_pid_file"`
	DefaultConfigPath string `json:"default_config_dir"`
}

func (server *ServerMonitor) JobReceiveConfigFiles() (*ConfigReceiverResponse, error) {
	cluster := server.ClusterGroup
	var rcv_port_pid, rcv_port, pid_file string

	pid_file = server.SensitiveVariables.Get("PID_FILE")
	// prepare the receiver for current.cnf
	rcv_port_pid, err := cluster.SSTRunReceiverToFile(server, filepath.Join(server.Datadir, "current.cnf.tmp"), ConstJobCreateFile, "printdefault-current")
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "OnPremise print default config database via ssh failed : %s", err)
		return nil, err
	}

	rcv_port_pid_int, _ := strconv.Atoi(rcv_port_pid)

	// prepare the receiver for dummy.cnf
	rcv_port, err = cluster.SSTRunReceiverToFile(server, filepath.Join(server.Datadir, "dummy.cnf.tmp"), ConstJobCreateFile, "printdefault-dummy")
	if err != nil {
		cluster.SSTCloseReceiver(rcv_port_pid_int)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "OnPremise print default config database via ssh failed : %s", err)
		return nil, err
	}

	return &ConfigReceiverResponse{
		MonitorAddress:    cluster.Conf.MonitorAddress,
		DummyConfigPort:   rcv_port,
		CurrentConfigPort: rcv_port_pid,
		CurrentPIDFile:    pid_file,
		DefaultConfigPath: filepath.Join(server.GetDatabaseConfdir(), "my.cnf"),
	}, nil
}

// checksumScriptIgnoreGenline computes a SHA-256 checksum of a script file
// while stripping the GENLINE comment (which contains a timestamp that changes
// on every config regeneration). Without this, the checksum is always different
// and WARN0147 fires permanently.
func checksumScriptIgnoreGenline(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	lines := strings.Split(string(data), "\n")
	var filtered []string
	for _, line := range lines {
		if strings.Contains(line, "Generated by Signal18 replication-manager") {
			continue
		}
		filtered = append(filtered, line)
	}
	h := sha256.Sum256([]byte(strings.Join(filtered, "\n")))
	return fmt.Sprintf("%x", h), nil
}

func (server *ServerMonitor) CheckJobsVersion() error {
	var sum, newsum string
	var checkerr error
	cluster := server.ClusterGroup

	if server.IsIgnored() {
		return nil
	}

	if server.IsPostgreSQLHost() {
		return server.checkPostgresJobsVersion()
	}

	if !server.HasProvisionCookie() {
		return nil
	}

	if cluster.IsInFailover() {
		return nil
	}

	// Skip check when using a custom dbjobs script — the embedded
	// script CRC will always mismatch against the custom one
	if cluster.Conf.OnPremiseSSHDbJobScript != "" {
		return nil
	}

	scriptPath := filepath.Join(server.Datadir, "init/init", "dbjobs_new")
	currentScriptPath := filepath.Join(server.Datadir, "dbjobs_new.current")

	// Check if the script exists
	finfo, err := os.Stat(currentScriptPath)
	if err != nil {
		if os.IsNotExist(err) {
			server.SetWaitJobsCheckCookie()
		}
		checkerr = err
	} else {
		sum, checkerr = checksumScriptIgnoreGenline(currentScriptPath)
	}

	if _, err := os.Stat(scriptPath); os.IsNotExist(err) {
		server.GetDatabaseConfig()
	}

	newsum, err = checksumScriptIgnoreGenline(scriptPath)
	if err != nil {
		checkerr = err
	}

	if sum != newsum || checkerr != nil {
		if checkerr == nil {
			checkerr = fmt.Errorf("Checksum mismatch")
		}
		cluster.SetState("WARN0147", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0147"], server.URL, newsum, sum, checkerr), ErrFrom: "JOB", ServerUrl: server.URL})
		// Set upgrade cookie so dbjobs fetches the new script on next run
		server.SetWaitJobsUpgradeCookie()
		// Set check cookie for re-verification after upgrade
		if finfo != nil && !finfo.ModTime().IsZero() && finfo.ModTime().Add(10*time.Minute).Before(time.Now()) {
			server.SetWaitJobsCheckCookie()
		}
	}

	if finfo != nil && !finfo.ModTime().IsZero() && finfo.ModTime().Add(time.Hour).Before(time.Now()) {
		server.SetWaitJobsCheckCookie()
	}

	return checkerr
}

func (server *ServerMonitor) UpgradeJobsScript() error {
	cluster := server.ClusterGroup
	defer cluster.LogPanicToFile("jobs-upgrade")

	// progress=nil: this is a jobs-script upgrade transfer, not a reseed --
	// see SSTProgressSink's doc comment for why it must not write reseed
	// progress counters (could corrupt an unrelated reseed in progress on
	// this same server).
	err := cluster.SSTRunSender(filepath.Join(server.Datadir, "init/init", "dbjobs_new"), server, true, nil)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "dbjobs_new file does not exist on %s, retrying later", server.Name)
			return nil
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Error sending dbjobs_new file to %s: %s", server.Name, err.Error())
		return err
	}

	if server.HasRollingJobsUpgradeCookie() {
		server.DelRollingJobsUpgradeCookie()
	}
	server.jobsUpgradeDeferred.Store(nil)
	// an older script (legacy job body) got the current one, which runs only through
	// replication-manager-cli: it downloads one when the container has none that runs it
	// (scheduler-jobs-cli-fetch); until its jobs call through it, ERR00155 after jobsCliAfterUpgrade
	if server.postsLegacyJobBodies() {
		server.jobsLegacyUpgradeAt.Store(time.Now().Unix())
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo,
			"Jobs script of %s upgraded from an older one (legacy job body): its jobs run again once they call through replication-manager-cli", server.URL)
	}

	server.SetWaitJobsCheckCookie()
	return nil
}

// jobsCliAfterUpgrade is how long the jobs of a server whose older script (legacy job body) was
// sent the current one may stay without a call through replication-manager-cli before ERR00155:
// the current script downloads its CLI in its first run, at most 5 minutes, and tries again every
// 10 minutes.
const jobsCliAfterUpgrade = 10 * time.Minute

// DeferJobsUpgradeWithoutCli decides a needs jobs-upgrade asked without a CLI version (an older
// script over socat, or an older CLI), body being the job body it was posted with; true when the
// upgrade is deferred (the answer is then "false"):
//   - a legacy body of this server's own script (LegacyJobsUpgradeBody), scheduler-jobs-cli-fetch
//     on: not deferred. That script is refused on every other call, its jobs stop until it runs the
//     current script (F8: less broken), which downloads its CLI itself when the container has none
//     that runs it. A replay of the body can only make replication-manager send this server the
//     current script;
//   - anything else, a one-time body (an older script whose jobs go on with it) or a body that does
//     not open: deferred until the service restarts (DeferJobsUpgrade), as before.
func (server *ServerMonitor) DeferJobsUpgradeWithoutCli(body []byte, now time.Time) bool {
	if server.ClusterGroup.Conf.SchedulerJobsCliFetch && server.LegacyJobsUpgradeBody(body, now) {
		server.jobsUpgradeDeferred.Store(nil)
		return false
	}
	server.DeferJobsUpgrade("")
	return true
}

// jobsCliRefreshAction is what brings a database's jobs container the CLI and the current
// script when replication-manager cannot, from its orchestrator's traits (T7): the init container
// run again then the jobs container restarted, the database container untouched (OpenSVC with
// docker or podman), else the start of the service (its init container on Kubernetes).
func (server *ServerMonitor) jobsCliRefreshAction() string {
	cluster := server.ClusterGroup
	traits := cluster.Orchestrator().Traits()
	if rid := traits.JobsInitContainer; rid != "" && server.ServiceName != "" && (cluster.Conf.ProvType == "docker" || cluster.Conf.ProvType == "podman") {
		return fmt.Sprintf("run its init container then restart its jobs container, the database container keeps running: om %s restart --rid %s, then om %s restart --rid %s (or restart the database service)", server.ServiceName, rid, server.ServiceName, RestartRidJobsContainer)
	}
	if traits.RunsJobsInContainer {
		return "restart its database service (its pod on Kubernetes): its init container brings the CLI and the current script"
	}
	return "restart its database service: its init brings the CLI and the current script"
}

// DeferJobsUpgrade: the jobs asked whether to upgrade their script (needs jobs-upgrade) without
// a replication-manager-cli that names its version (cli ""): an older script (bash and socat) or
// an older CLI, whose jobs go on with it (DeferJobsUpgradeWithoutCli: an older script refused
// everywhere is not deferred). The current script reaches replication-manager only through a CLI
// new enough, which a script upgrade does not bring, so the upgrade waits for the service restart,
// whose init brings both. The upgrade and rolling cookies are dropped (the rolling jobs upgrade
// does not wait on this server), and WARN0325 (config domain) says so until the upgrade is
// delivered or the jobs call with a CLI version (JobsCliCalled).
func (server *ServerMonitor) DeferJobsUpgrade(cli string) {
	if cli == "" {
		cli = "none"
	}
	if server.HasWaitJobsUpgradeCookie() {
		server.DelWaitJobsUpgradeCookie()
	}
	if server.HasRollingJobsUpgradeCookie() {
		server.DelRollingJobsUpgradeCookie()
	}
	if prev := server.jobsUpgradeDeferred.Swap(&cli); prev == nil {
		cluster := server.ClusterGroup
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, clusterError["WARN0325"], server.URL, cli)
	}
}

// JobsCliCalled records the CLI version a jobs call named; the jobs then run with a CLI new
// enough for the current script, so a deferred upgrade is no longer deferred, and an older
// script upgraded live no longer waits for its CLI (ERR00155).
func (server *ServerMonitor) JobsCliCalled(version string) {
	server.jobsCliVersion.Store(&version)
	server.jobsUpgradeDeferred.Store(nil)
	if at := server.jobsLegacyUpgradeAt.Swap(0); at != 0 {
		cluster := server.ClusterGroup
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo,
			"Jobs of %s run the current script with replication-manager-cli %s, upgraded from an older script at %s", server.URL, version, time.Unix(at, 0).UTC().Format(time.RFC3339))
	}
}

// setJobsCliError records why the on-premise jobs cannot run on the host, "" when they can.
func (server *ServerMonitor) setJobsCliError(msg string) {
	server.jobsCliError.Store(&msg)
}

// CheckJobsCli runs every tick: it publishes the CLI version and the CLI error of each server
// (JobsCliVersion, JobsCliError, read by the API), keeps WARN0325 open while a server's script
// upgrade is deferred, and ERR00155 while the jobs of a server whose older script was upgraded
// live have not called through the CLI for jobsCliAfterUpgrade (an ERROR, T3: its backups and log
// collection do not run until someone acts), naming what brings the CLI.
func (cluster *Cluster) CheckJobsCli() {
	now := time.Now()
	for _, s := range cluster.Servers {
		if s == nil {
			continue
		}
		if v := s.jobsCliVersion.Load(); v != nil {
			s.JobsCliVersion = *v
		}
		if e := s.jobsCliError.Load(); e != nil {
			s.JobsCliError = *e
		}
		if cluster.ConfigStateMachine == nil {
			continue
		}
		if cli := s.jobsUpgradeDeferred.Load(); cli != nil {
			cluster.ConfigStateMachine.AddState("WARN0325", state.State{ErrType: "WARNING", ErrFrom: "JOB", ServerUrl: s.URL,
				ErrDesc: fmt.Sprintf(clusterError["WARN0325"], s.URL, *cli)})
		}
		if at := s.jobsLegacyUpgradeAt.Load(); at != 0 && !s.IsIgnored() && now.Sub(time.Unix(at, 0)) >= jobsCliAfterUpgrade {
			cluster.ConfigStateMachine.AddState("ERR00155", state.State{ErrType: "ERROR", ErrFrom: "JOB", ServerUrl: s.URL,
				ErrDesc: fmt.Sprintf(clusterError["ERR00155"], s.URL, time.Unix(at, 0).UTC().Format(time.RFC3339), s.jobsCliRefreshAction())})
		}
	}
}

// logicalBackupTasks: the job names a logical backup of the server runs under
// (backup-logical-type, or backup-save-script)
var logicalBackupTasks = []string{config.ConstBackupLogicalTypeMysqldump, config.ConstBackupLogicalTypeMydumper, config.ConstBackupLogicalTypeDumpling, "script"}

// LastFailedLogicalBackup returns the server's last logical backup job when it ended in
// error (states 5 and 6), nil when the last one ended OK or none ran. A backup
// replication-manager took itself never goes through the jobs table: a completed one of this
// server in the catalogue, logical or physical, ended after the failed job, closes it too
// (#2113): the server has a good backup again.
func (server *ServerMonitor) LastFailedLogicalBackup() *config.Task {
	if server.JobResults == nil {
		return nil
	}
	var last *config.Task
	for _, name := range logicalBackupTasks {
		if t := server.JobResults.Get(name); t != nil && t.Done == 1 && t.End > 0 && (last == nil || t.End > last.End) {
			last = t
		}
	}
	if last == nil || last.State < 5 {
		return nil
	}
	if b := server.LastCompletedBackup(); b != nil && b.EndTime.Unix() >= last.End {
		return nil
	}
	return last
}

// LastCompletedBackup is the server's last completed backup in the catalogue, logical or
// physical, nil for none.
func (server *ServerMonitor) LastCompletedBackup() *backupmgr.BackupMetadata {
	if server.ClusterGroup == nil {
		return nil
	}
	return server.ClusterGroup.lastCompletedBackup(server.URL)
}

// lastCompletedBackup is the last completed backup in the cluster's catalogue, of the server
// source, or of any server when source is empty; nil for none.
func (cluster *Cluster) lastCompletedBackup(source string) *backupmgr.BackupMetadata {
	if cluster == nil || cluster.BackupMetaMap == nil {
		return nil
	}
	var last *backupmgr.BackupMetadata
	cluster.BackupMetaMap.Callback(func(_ int64, meta *backupmgr.BackupMetadata) bool {
		if meta != nil && meta.Completed && !meta.EndTime.IsZero() && (source == "" || meta.Source == source) && (last == nil || meta.EndTime.After(last.EndTime)) {
			last = meta
		}
		return true
	})
	return last
}
