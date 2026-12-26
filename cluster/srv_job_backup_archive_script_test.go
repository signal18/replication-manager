// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/config"
	"github.com/sirupsen/logrus"
)

// A backup-load-script is called with the replica, the primary, the ports, the credentials and the
// cluster name: nothing names a backup, a snapshot or a staged path. A backup chosen by id from its
// archive, staged and checked, can not be handed to it, so such a request and such a job are
// refused instead of leaving the script to restore whatever it restores.

// loadScriptProbe installs a backup-load-script that leaves a file behind when it is run, and
// returns the path of that file.
func loadScriptProbe(t *testing.T, cluster *Cluster) (ran string) {
	t.Helper()
	dir := t.TempDir()
	ran = filepath.Join(dir, "script-ran")
	script := filepath.Join(dir, "load.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho \"$@\" > "+ran+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cluster.Conf.BackupLoadScript = script
	return ran
}

// recordStatements gives server a connection that records every statement sent to it. The
// replication statements of a reseed (STOP, CHANGE) are expected, so a job that reaches them goes on
// and a test sees what it sent; a test that must see none sends none and checks the record.
func recordStatements(t *testing.T, cluster *Cluster, server *ServerMonitor) (*seenStatements, sqlmock.Sqlmock) {
	t.Helper()
	cluster.SqlErrorLog, cluster.SqlGeneralLog = logrus.New(), logrus.New()
	cluster.Conf.Secrets = config.NewSecrets(map[string]config.Secret{"replication-credential": {Value: "repl:s3cr3t"}})
	seen := &seenStatements{}
	matcher := sqlmock.QueryMatcherFunc(func(expectedSQL, actualSQL string) error {
		seen.add(actualSQL)
		return sqlmock.QueryMatcherRegexp.Match(expectedSQL, actualSQL)
	})
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(matcher))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	server.Conn = sqlx.NewDb(db, "sqlmock")
	mock.ExpectExec("STOP (SLAVE|REPLICA)").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("CHANGE MASTER").WillReturnResult(sqlmock.NewResult(0, 0))
	return seen, mock
}

func notRun(t *testing.T, ran string) {
	t.Helper()
	if _, err := os.Stat(ran); err == nil {
		t.Fatal("the backup-load-script was run")
	}
}

// Request time: a backup kept only in its archive, chosen by id, with a backup-load-script set, is
// refused before anything is fetched or staged, before a job exists and before the replica is
// touched; the script is not run. Without a script the same request goes on to the staging.
func TestReseedFromBackupID_ArchivedBackupWithLoadScriptIsRefusedFirst(t *testing.T) {
	fx := newStageFixture(t)
	a := fx.addArchived(1, "mysqldump", "mysqldump.sql.gz", "s", fx.singleDump(dumpText(stageFile, stagePos, stageGtid, true)), stageFile, stagePos, stageGtid)
	ran := loadScriptProbe(t, fx.cluster)
	seen, _ := recordStatements(t, fx.cluster, fx.replica)

	err := fx.cluster.ReseedFromBackupID(fx.replica, a.cat.Id)
	if got := seen.all(); len(got) != 0 {
		t.Fatalf("a statement reached the replica: %q", got)
	}
	if err == nil || !strings.Contains(err.Error(), "backup-load-script") {
		t.Fatalf("got %v, want the refusal naming backup-load-script", err)
	}
	if fx.archive.lists+fx.archive.fetches+fx.archive.dumps != 0 || len(stagedWorkDirs(t, fx.dir)) != 0 {
		t.Fatalf("the archive was read or a work directory made: lists %d fetches %d dumps %d", fx.archive.lists, fx.archive.fetches, fx.archive.dumps)
	}
	if fx.replica.HasReseedingState("reseedmysqldump") || fx.replica.HasReseedingState("reseedmydumper") {
		t.Fatal("a reseed job was armed")
	}
	if len(fx.replica.reseedStoppedLinkList()) != 0 {
		t.Fatalf("the replica's link was changed: %v", fx.replica.reseedStoppedLinkList())
	}
	if r, _ := fx.replica.reseedRefusal.Load().(reseedRefusal); r.desc != "" {
		t.Fatalf("a refusal that changed nothing is not a state of the replica: %+v", r)
	}
	notRun(t, ran)

	// the same request with no script: the staging is reached (the prepare then refuses, a reseed of the replica is running)
	fx.cluster.Conf.BackupLoadScript = ""
	fx.replica.SetInReseedBackup("reseedmysqldump")
	err = fx.cluster.ReseedFromBackupID(fx.replica, a.cat.Id)
	if err == nil || !strings.Contains(err.Error(), "reseeding") || fx.archive.fetches != 1 {
		t.Fatalf("without a script the request stages its backup: %v (fetches %d)", err, fx.archive.fetches)
	}
}

// Job time: the script became active after the request was accepted. The job carrying the staged
// selection refuses at the place it would have run the script: the replica's link is not stopped
// or repointed, the script is not run, the staged copy is removed, the refusal is the job's state
// and the job ends as a failure, never as a completed or a running reseed.
func TestProcessReseedLogical_StagedJobRefusesALoadScript(t *testing.T) {
	fx, _, _, task := stagedJobFixture(t)
	ran := loadScriptProbe(t, fx.cluster) // set after the request
	seen, _ := recordStatements(t, fx.cluster, fx.replica)

	err := fx.replica.ProcessReseedLogical(task)
	if got := seen.all(); len(got) != 0 {
		t.Fatalf("the job changed the replica's replication: %q", got)
	}
	if err == nil || !strings.Contains(err.Error(), "backup-load-script") {
		t.Fatalf("got %v, want the refusal naming backup-load-script", err)
	}
	notRun(t, ran)
	if len(fx.replica.reseedStoppedLinkList()) != 0 {
		t.Fatalf("the job changed the link: %v", fx.replica.reseedStoppedLinkList())
	}
	if w := stagedWorkDirs(t, fx.dir); len(w) != 0 {
		t.Fatalf("the staged copy is removed when the job ends: %v", w)
	}
	r, _ := fx.replica.reseedRefusal.Load().(reseedRefusal)
	if !r.atJob || !strings.Contains(r.desc, "backup-load-script") {
		t.Fatalf("the job's refusal must be kept as the state: %+v", r)
	}
	if res := fx.replica.JobResults.Get(task); res != nil && (res.State == JobStateRunning || res.State == 3) {
		t.Fatalf("the refused job is recorded as running or completed: %+v", res)
	}
	if fx.replica.HasReseedingState(task) {
		t.Fatal("the replica is still armed for the refused reseed")
	}

	// reported as the job's terminal failure by the dispatcher that runs it
	fx2, _, _, task2 := stagedJobFixture(t)
	loadScriptProbe(t, fx2.cluster)
	recordStatements(t, fx2.cluster, fx2.replica)
	fx2.cluster.launchLogicalReseed(fx2.replica)
	fx2.cluster.tickWG.Wait() // the dispatcher's goroutine has ended: its record is read after it, not while it writes
	res := fx2.replica.JobResults.Get(task2)
	if res == nil || res.State != JobStateErrorExec {
		t.Fatalf("the refused job did not end as a failure: %+v", res)
	}
	if !strings.Contains(res.Result, "backup-load-script") {
		t.Fatalf("the failure does not say why: %q", res.Result)
	}
	if fx2.replica.HasReseedingState(task2) {
		t.Fatal("the replica is still armed for the refused reseed")
	}
}

// A job with no staged selection keeps the script's path as it was: the link is stopped, the script
// is run with its arguments, the job completes. The staged restriction does not reach it.
func TestProcessReseedLogical_UnstagedJobStillRunsItsLoadScript(t *testing.T) {
	fx := newStageFixture(t)
	ran := loadScriptProbe(t, fx.cluster)
	seen, _ := recordStatements(t, fx.cluster, fx.replica)
	task := "reseedmysqldump"
	fx.replica.SetInReseedBackup(task)
	payload, err := buildLogicalReseedPayload("mysqldump", "", false, false, false, false, fx.replica.URL, logicalReseedUserRestoreAssessment{})
	if err != nil {
		t.Fatal(err)
	}
	fx.replica.JobsUpdatePayloadRuntimeOnly(task, payload)

	err = fx.replica.ProcessReseedLogical(task)
	if got := seen.all(); len(got) < 2 || !strings.HasPrefix(got[0], "STOP ") || !strings.HasPrefix(got[1], "CHANGE ") {
		t.Fatalf("the link is stopped and repointed before the script, as before: %q", got)
	}
	if _, serr := os.Stat(ran); serr != nil {
		t.Fatalf("the script was not run (err %v): %v", err, serr)
	}
	if err != nil && strings.Contains(err.Error(), "backup-load-script is set") {
		t.Fatalf("the staged restriction reached a job without a staged selection: %v", err)
	}
	args, _ := os.ReadFile(ran)
	if got := strings.Split(strings.TrimSuffix(string(args), "\n"), " "); len(got) != 7 || got[0] != "db2" || got[1] != "db1" || got[2] != "3306" || got[3] != "3306" || got[6] != "c1" {
		t.Fatalf("the script's arguments are the existing seven (replica, primary, two ports, user, password, cluster): %q", args)
	}
	if res := fx.replica.JobResults.Get(task); res == nil || res.State != 3 || res.Result != "Reseed completed" {
		t.Fatalf("the script job does not end as before: %+v (err %v)", res, err)
	}
}

// A local backup chosen by id (not kept only in its archive) takes the path it took before: the
// request succeeds, arms the ordinary job for the file of that backup (no staged selection, no
// archive read), adds no coverage check (the position is purged on the primary and the request is
// still accepted: the unchanged policy for a local backup), and the job it armed ends in the
// script's path, as for any other reseed with a backup-load-script. It uses only helpers that exist
// on the develop base, so the same test runs unchanged against it.
func TestReseedFromBackupID_LocalBackupWithLoadScriptKeepsItsPath(t *testing.T) {
	cluster, db1, db2 := newReseedCoverageCluster(t)
	m := addLogicalBackup(t, db1, 5, time.Now(), "0-1-650")
	// the primary's binary logs start past the backup's position: a coverage check would refuse
	probe := &fakeProbe{oldest: "binlog.000005", start: "0-1-900", startKnown: true, state: "0-1-950"}
	withProbe(t, probe)
	cluster.VersionsMap = config.NewVersionsMap()
	cluster.Conf.SchedulerJobsMode = "api" // the job is recorded in memory: no jobs table, no database
	ran := loadScriptProbe(t, cluster)
	seen, mock := recordStatements(t, cluster, db2)
	task := "reseed" + m.BackupTool

	if err := cluster.ReseedFromBackupID(db2, m.Id); err != nil {
		t.Fatalf("the request for a local backup with a script set must succeed: %v", err)
	}
	if !db2.HasReseedingState(task) {
		t.Fatalf("the %s job is not armed", task)
	}
	res := db2.JobResults.Get(task)
	if res == nil {
		t.Fatal("no job record")
	}
	payload := map[string]string{}
	if err := json.Unmarshal([]byte(res.Payload), &payload); err != nil {
		t.Fatalf("payload %q: %v", res.Payload, err)
	}
	if payload["backup_path"] != m.Dest || payload["backup_type"] != m.BackupTool {
		t.Fatalf("the payload does not identify the local backup %s (%s): %v", m.Dest, m.BackupTool, payload)
	}
	for k := range payload {
		if strings.HasPrefix(k, "staged_backup") || strings.HasPrefix(k, "selected_backup") {
			t.Fatalf("the job carries a selection of the archive path or of the default reseed: %s in %v", k, payload)
		}
	}
	if probe.reads != 0 {
		t.Fatalf("the primary was read %d time(s): a coverage check was added for a local backup", probe.reads)
	}
	if got := seen.all(); len(got) != 0 {
		t.Fatalf("the request itself changed the replica: %q", got)
	}
	notRun(t, ran) // the script runs when the job does, not at the request

	// the armed job takes the script's path, as before
	err := db2.ProcessReseedLogical(task)
	if err != nil {
		t.Fatalf("the script job: %v", err)
	}
	if got := seen.all(); len(got) < 2 || !strings.HasPrefix(got[0], "STOP ") || !strings.HasPrefix(got[1], "CHANGE ") {
		t.Fatalf("the link is stopped and repointed before the script: %q", got)
	}
	if _, serr := os.Stat(ran); serr != nil {
		t.Fatalf("the script was not run: %v", serr)
	}
	if r := db2.JobResults.Get(task); r == nil || r.State != 3 || r.Result != "Reseed completed" {
		t.Fatalf("the job does not end as before: %+v", r)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
