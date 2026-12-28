// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"database/sql"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	_ "github.com/go-sql-driver/mysql"
	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/monitors/rdbms"
	"github.com/signal18/replication-manager/utils/backupmgr"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/version"
)

func mysqlVersion(t *testing.T) *version.Version {
	t.Helper()
	return &version.Version{Flavor: "MySQL", Major: 8, Minor: 4}
}

// The interleavings of the default reseed's check with what else changes under it (#2398): a backup
// that starts while the record on file is validated, a chosen artifact that changes, a primary that
// changes during the evaluation, and an evaluation that must not hold the monitor's tick.

// ---- A: a physical backup starting while its previous record is validated

// A product-managed physical backup sets its in-backup state and progress, opens (truncates, or
// renames away) its file, and only then replaces the record of the previous backup: for that while
// the completed record on file describes a file that is being rewritten. The check refuses then,
// whichever side of its two looks the backup starts, and when a backup started and ended in between.
func TestReseedablePhysicalBackup_BackupStartingConcurrently(t *testing.T) {
	cluster, db1, _ := newReseedCoverageCluster(t)
	cluster.Conf.BackupPhysicalType = "mariabackup"
	old, path := addPhysicalBackup(t, db1, 5, "0-15733912-6")
	t.Cleanup(func() { afterPhysicalRecordRead = func() {} })

	if _, err := cluster.reseedablePhysicalBackup(db1, path, "mariabackup"); err != nil {
		t.Fatalf("no backup running: the record is the file's: %v", err)
	}

	// 1. running before the record is read
	p := cluster.StartBackupProgress(db1, "physical", "mariabackup")
	if _, err := cluster.reseedablePhysicalBackup(db1, path, "mariabackup"); err == nil || !strings.Contains(err.Error(), "is running") {
		t.Fatalf("running before the read: %v", err)
	}
	cluster.EndBackupProgress(p)

	// 2. starts between the read of the record and the second look: the record read is the old
	// completed one (the new one replaces it only after the file is opened)
	var started *BackupProgress
	afterPhysicalRecordRead = func() { started = cluster.StartBackupProgress(db1, "physical", "mariabackup") }
	if _, err := cluster.reseedablePhysicalBackup(db1, path, "mariabackup"); err == nil || !strings.Contains(err.Error(), "is running") {
		t.Fatalf("started between the read and the second look: %v", err)
	}
	cluster.EndBackupProgress(started)

	// 3. started, replaced the record and ended in between: the record read is stale
	afterPhysicalRecordRead = func() {
		db1.backupMetaMutex.Lock()
		db1.LastBackupMeta.Physical = &backupmgr.BackupMetadata{Id: old.Id + 1, BackupMethod: backupmgr.BackupMethodPhysical, BackupTool: "mariabackup",
			Source: db1.URL, Dest: path, Completed: true, BinLogGtid: "0-15733912-9", BinLogFileName: "binlog.000004", BinLogFilePos: 4}
		db1.backupMetaMutex.Unlock()
	}
	if _, err := cluster.reseedablePhysicalBackup(db1, path, "mariabackup"); err == nil || !strings.Contains(err.Error(), "changed while it was read") {
		t.Fatalf("a backup came and went in between: %v", err)
	}
	afterPhysicalRecordRead = func() {}

	// 4. another server's backup does not hold this server's file back
	other := cluster.GetServerFromURL("db2:3306")
	op := cluster.StartBackupProgress(other, "physical", "mariabackup")
	defer cluster.EndBackupProgress(op)
	if _, err := cluster.reseedablePhysicalBackup(db1, path, "mariabackup"); err != nil {
		t.Fatalf("db2's backup rewrites db2's file, not db1's: %v", err)
	}
}

// The request refuses before it deletes a cookie, arms the reseed, inserts a job or touches a channel,
// and the job refuses again before sending the file.
func TestJobReseedPhysicalBackup_BackupRunningRefusesAtRequestAndJob(t *testing.T) {
	cluster, db1, db2 := newReseedCoverageCluster(t)
	cluster.Conf.BackupPhysicalType = "mariabackup"
	_, path := addPhysicalBackup(t, db1, 5, "0-15733912-6")
	withProbe(t, issue2398Primary())
	if err := db2.SetWaitMariabackupCookie(); err != nil {
		t.Fatal(err)
	}
	p := cluster.StartBackupProgress(db1, "physical", "mariabackup")
	defer cluster.EndBackupProgress(p)

	err := db2.JobReseedPhysicalBackup("default")
	if err == nil || !strings.Contains(err.Error(), "is running") {
		t.Fatalf("a backup of the source is running: %v", err)
	}
	if !db2.HasWaitMariabackupCookie() || db2.IsReseeding != "" || db2.JobResults.Get("reseedmariabackup") != nil || len(db2.reseedStoppedLinkList()) != 0 {
		t.Fatal("the request refused before any cookie, reseed state, job or channel")
	}

	// the job: the choice was made before the backup started
	if err := db2.recheckSelectedPhysicalReseedBackup("5", db1.URL, path, "mariabackup", db1); err == nil || !strings.Contains(err.Error(), "is running") {
		t.Fatalf("job-time: %v", err)
	}
}

// The logical side: a running logical backup rewrites the file its old record names before it replaces
// the record. The default reseed does not take that record, and the job does not restore it.
func TestLogicalBackupRunningIsNotACandidate(t *testing.T) {
	cluster, db1, db2 := newReseedCoverageCluster(t)
	m := addLogicalBackup(t, db1, 11, time.Now(), "0-15733912-6")
	withProbe(t, issue2398Primary())
	if _, none := cluster.selectLogicalReseedBackup(db2, db1, config.ConstBackupLogicalTypeMysqldump); none != nil {
		t.Fatalf("baseline: %v", none)
	}
	p := cluster.StartBackupProgress(db1, "logical", "mysqldump")
	defer cluster.EndBackupProgress(p)
	_, none := cluster.selectLogicalReseedBackup(db2, db1, config.ConstBackupLogicalTypeMysqldump)
	if none == nil || !strings.Contains(none.Error(), "is being rewritten") {
		t.Fatalf("selection: %v", none)
	}
	if err := db2.recheckSelectedReseedBackup("11", db1.URL, m.Dest, db1); err == nil || !strings.Contains(err.Error(), "is running") {
		t.Fatalf("job-time: %v", err)
	}
}

// The writer follows the order of JobBackupPhysicalWithOptions (progress, file opened, new record,
// completed, progress ended) while the check runs in a loop. Under -race it shows the check's reads
// of the record and of the progress are synchronized with the writer's; the one property asserted is
// that what it accepts is a completed record of this file. It cannot show that a backup does not start
// right after the check: that is the residual race, documented.
func TestReseedablePhysicalBackup_ConcurrentWriterSmoke(t *testing.T) {
	cluster, db1, _ := newReseedCoverageCluster(t)
	cluster.Conf.BackupPhysicalType = "mariabackup"
	_, path := addPhysicalBackup(t, db1, 5, "0-15733912-6")
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for id := int64(6); ; id++ {
			select {
			case <-stop:
				return
			default:
			}
			p := cluster.StartBackupProgress(db1, "physical", "mariabackup")
			db1.backupMetaMutex.Lock()
			db1.LastBackupMeta.Physical = &backupmgr.BackupMetadata{Id: id, BackupMethod: backupmgr.BackupMethodPhysical, BackupTool: "mariabackup",
				Source: db1.URL, Dest: path, BinLogGtid: "0-15733912-6", BinLogFileName: "binlog.000003", BinLogFilePos: 700}
			db1.backupMetaMutex.Unlock()
			db1.backupMetaMutex.Lock()
			db1.LastBackupMeta.Physical.Completed = true
			db1.backupMetaMutex.Unlock()
			cluster.EndBackupProgress(p)
		}
	}()
	var accepted, refused int
	for i := 0; i < 2000; i++ {
		meta, err := cluster.reseedablePhysicalBackup(db1, path, "mariabackup")
		if err != nil {
			refused++
			continue
		}
		accepted++
		if !meta.Completed || meta.Dest != path {
			t.Fatalf("accepted a record that is not a completed one of this file: %+v", meta)
		}
	}
	close(stop)
	wg.Wait()
	t.Logf("accepted %d, refused %d", accepted, refused)
}

// ---- B: the chosen logical artifact, through the job

func chosenLogicalJobFixture(t *testing.T) (*Cluster, *ServerMonitor, *ServerMonitor, *backupmgr.BackupMetadata, string) {
	t.Helper()
	cluster, db1, db2 := newReseedCoverageCluster(t)
	cluster.Conf.SuperReadOnly = false
	m := addLogicalBackup(t, db1, 11, time.Now(), "0-15733912-6")
	db1.backupMetaMutex.Lock()
	db1.recordBackupRegistration(m) // the fingerprint of the file as it was written
	db1.backupMetaMutex.Unlock()
	if m.Registration == nil {
		t.Skip("no fingerprint on this file system: the change check has nothing to compare")
	}
	withProbe(t, issue2398Primary())

	payload, err := buildLogicalReseedPayload("mysqldump", m.Dest, false, false, false, false, db2.URL, logicalReseedUserRestoreAssessment{})
	if err != nil {
		t.Fatal(err)
	}
	payload, err = addLogicalReseedSelection(payload, &reseedCandidate{Server: db1, Meta: m, Path: m.Dest})
	if err != nil {
		t.Fatal(err)
	}
	task := "reseed" + config.ConstBackupLogicalTypeMysqldump
	db2.SetInReseedBackup(task)
	db2.JobsUpdatePayloadRuntimeOnly(task, payload)
	return cluster, db1, db2, m, task
}

// The file the request chose changed after the job's re-check, before the job takes the path (here:
// the re-check does not look at the fingerprint, the take of the path does). The job refuses with the
// reason and restores nothing: it never goes on with another backup.
func TestProcessReseedLogical_ChosenArtifactChangedIsRefusedNotReplaced(t *testing.T) {
	_, db1, db2, m, task := chosenLogicalJobFixture(t)
	// a different file under the same name: the fingerprint no longer matches
	if err := os.WriteFile(m.Dest, []byte("a different dump, longer than the one that was checked"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := db2.recheckSelectedReseedBackup("11", db1.URL, m.Dest, db1); err != nil {
		t.Fatalf("the re-check is for identity and coverage, the take of the path is for the file: %v", err)
	}

	err := db2.ProcessReseedLogical(task)
	if err == nil || !strings.Contains(err.Error(), "not the one that was checked") || !strings.Contains(err.Error(), "not falling back") {
		t.Fatalf("expected the refusal of the changed artifact, got: %v", err)
	}
	r, _ := db2.reseedRefusal.Load().(reseedRefusal)
	if !r.atJob || r.physical || !strings.Contains(r.desc, "not the one that was checked") {
		t.Fatalf("the job's refusal must be kept as the state: %+v", r)
	}
	// the job returned before the step that stops the channels for the restore (the caller closes it as
	// failed, as for every other early return of the job)
	if len(db2.reseedStoppedLinkList()) != 0 {
		t.Fatalf("the job went on to stop the replica's channels: %v", db2.reseedStoppedLinkList())
	}
}

// The artifact gone after the re-check is the same: a refusal, not another backup.
func TestProcessReseedLogical_ChosenArtifactGoneIsRefusedNotReplaced(t *testing.T) {
	_, db1, db2, m, task := chosenLogicalJobFixture(t)
	if err := db2.recheckSelectedReseedBackup("11", db1.URL, m.Dest, db1); err != nil {
		t.Fatalf("baseline: %v", err)
	}
	// the job takes the path after its re-check: removed in between
	if err := os.Remove(m.Dest); err != nil {
		t.Fatal(err)
	}
	// the re-check at the start of the job finds it first when it is gone before the job starts; a file
	// that goes in between is the path-taking case, tested on its own
	got, err := db2.ClusterGroup.acceptLogicalPayloadPath(m.Dest, true)
	if err == nil || got != "" || !strings.Contains(err.Error(), "not falling back") {
		t.Fatalf("%q %v", got, err)
	}
	if err := db2.ProcessReseedLogical(task); err == nil || !strings.Contains(err.Error(), "gone") {
		t.Fatalf("the job refuses: %v", err)
	}
}

// An unchanged file passes the change check and is taken; one with no fingerprint is not checked.
func TestChosenArtifactUnchanged(t *testing.T) {
	cluster, db1, _, m, _ := chosenLogicalJobFixture(t)
	if got, err := cluster.chosenArtifactUnchanged(m.Dest, true); err != nil || got != m.Dest {
		t.Fatalf("unchanged: %q %v", got, err)
	}
	// not chosen: the resolution of the old code runs the check itself, this one does nothing
	if err := os.WriteFile(m.Dest, []byte("changed"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := cluster.chosenArtifactUnchanged(m.Dest, false); err != nil || got != m.Dest {
		t.Fatalf("not chosen: %q %v", got, err)
	}
	if _, err := cluster.chosenArtifactUnchanged(m.Dest, true); err == nil {
		t.Fatal("changed and chosen: refused")
	}
	// no fingerprint recorded: not detectable, as before
	db1.backupMetaMutex.Lock()
	m.Registration = nil
	db1.backupMetaMutex.Unlock()
	if _, err := cluster.chosenArtifactUnchanged(m.Dest, true); err != nil {
		t.Fatalf("no fingerprint, nothing to compare: %v", err)
	}
}

// ---- C: one primary for a whole evaluation

// A failover between the making of the probe and the judging of a backup: the probe reads db1 and the
// cluster's primary is db2 by the time the file position of a backup taken on db1 is compared. It is
// compared with db1, the server the probe reads. With the primary read again after the probe, it would
// be compared with db2 and be "cannot be compared": a verdict of db1's binary logs under db2's name.
func TestCoverageOfBackup_OneIdentityPerEvaluation(t *testing.T) {
	cluster, db1, db2 := newReseedCoverageCluster(t)
	m := addLogicalBackup(t, db1, 1, time.Now(), "")
	m.BinLogFileName, m.BinLogFilePos = "binlog.000003", 442
	probe := &fakeProbe{files: files("binlog.000002", "binlog.000003")} // the probe of db1
	cluster.master = db2                                                // the failover, after the probe was made
	got := cluster.coverageOfBackup(probe, db1, db2, reseedTarget{}, m)
	if got.Verdict != coverageCovered {
		t.Fatalf("the evaluation is of db1 end to end: %v %s", got.Verdict, got.Reason)
	}
	if cluster.GetMaster() != db2 {
		t.Fatal("the interleaving did not happen")
	}
}

// The request refuses when the primary it evaluated is no longer the cluster's primary before it
// changes anything: nothing armed, no cookie deleted, no channel, no job.
func TestJobReseedLogicalBackupPrepare_PrimaryChangesDuringEvaluation(t *testing.T) {
	cluster, db1, db2 := newReseedCoverageCluster(t)
	addLogicalBackup(t, db1, 2, time.Now(), "0-15733912-6")
	p := issue2398Primary()
	p.onRead = func() { cluster.master = db2 } // the failover, during the evaluation
	withProbe(t, p)
	if err := db2.SetWaitLogicalBackupCookie(); err != nil {
		t.Fatal(err)
	}
	plan, err := db2.JobReseedLogicalBackupPrepare(nil, "default")
	if err == nil || plan != nil || !strings.Contains(err.Error(), "the primary changed while the backup was being chosen") {
		t.Fatalf("expected the refusal, got plan %v err %v", plan, err)
	}
	if !db2.HasWaitLogicalBackupCookie() || db2.IsReseeding != "" || len(db2.reseedStoppedLinkList()) != 0 {
		t.Fatal("nothing may have been changed")
	}
}

func TestJobReseedPhysicalBackup_PrimaryChangesDuringEvaluation(t *testing.T) {
	cluster, db1, db2 := newReseedCoverageCluster(t)
	cluster.Conf.BackupPhysicalType = "mariabackup"
	addPhysicalBackup(t, db1, 5, "0-15733912-6")
	p := issue2398Primary()
	p.onRead = func() { cluster.master = db2 }
	withProbe(t, p)
	if err := db2.SetWaitMariabackupCookie(); err != nil {
		t.Fatal(err)
	}
	err := db2.JobReseedPhysicalBackup("default")
	if err == nil || !strings.Contains(err.Error(), "the primary changed while the backup was being chosen") {
		t.Fatalf("expected the refusal, got %v", err)
	}
	if !db2.HasWaitMariabackupCookie() || db2.IsReseeding != "" || db2.JobResults.Get("reseedmariabackup") != nil || len(db2.reseedStoppedLinkList()) != 0 {
		t.Fatal("nothing may have been changed")
	}
}

// ---- D: the state a job's refusal leaves

// A refusal by the job left its replica's replication stopped (WARN0252). A valid backup elsewhere in
// the cluster does not start it: WARN0392 stays, until that link runs again, a request passes the
// check, or the primary changes. A refusal that changed nothing is closed by a valid backup, as before.
func TestHasValidBackup_JobRefusalSurvivesAValidBackupElsewhere(t *testing.T) {
	cluster, db1, db2 := newReseedCoverageCluster(t)
	d, _, _ := sqlmock.New()
	db1.Conn = sqlx.NewDb(d, "mysql")
	addLogicalBackup(t, db1, 2, time.Now(), "0-15733912-6") // a backup the primary can serve
	withProbe(t, issue2398Primary())

	db2.markReseedStoppedLinks([]string{""}, "restore of /x")
	db2.setReseedRefusal(false, db1, "the file changed", reseedRefusedAtJob)
	db1.setReseedRefusal(false, db1, "no backup", reseedRefusedBeforeEffect)

	tick := func(s *ServerMonitor) bool {
		cluster.StateMachine.ClearState()
		s.checkReseedRefusal()
		cluster.StateMachine.ClearState()
		return cluster.StateMachine.IsInStateList("WARN0392")
	}
	cluster.HasValidBackup()
	if !tick(db2) {
		t.Fatal("the job's refusal must stay: its link is still stopped")
	}
	if r, _ := db1.reseedRefusal.Load().(reseedRefusal); r.desc != "" {
		t.Fatal("a refusal that changed nothing is closed by a valid backup")
	}
	cluster.HasValidBackup()
	if !tick(db2) {
		t.Fatal("still stopped, still refused, evaluation after evaluation")
	}
	// the link runs again
	db2.clearLinkChange("")
	if tick(db2) {
		t.Fatal("the link runs again: the refusal that explained it is over")
	}
}

// ---- D: the bound of the evaluation the tick waits on

// serveStalled is a MySQL protocol endpoint that greets, accepts any login and then never answers a
// statement: a primary that is up and does not respond.
func serveStalled(c net.Conn) {
	defer c.Close()
	write := func(seq byte, payload []byte) {
		h := make([]byte, 4)
		binary.LittleEndian.PutUint32(h, uint32(len(payload)))
		h[3] = seq
		c.Write(append(h, payload...))
	}
	g := []byte{0x0a}
	g = append(g, "5.7.99-stalled\x00"...)
	g = append(g, 1, 0, 0, 0)
	g = append(g, "abcdefgh"...)
	g = append(g, 0, 0x0f, 0xa2, 0x21, 0x02, 0x00, 0x08, 0x00, 21)
	g = append(g, make([]byte, 10)...)
	g = append(g, "ijklmnopqrst\x00"...)
	g = append(g, "mysql_native_password\x00"...)
	write(0, g)
	h := make([]byte, 4)
	if _, err := io.ReadFull(c, h); err != nil {
		return
	}
	if _, err := io.CopyN(io.Discard, c, int64(binary.LittleEndian.Uint32(append(h[:3:3], 0)))); err != nil {
		return
	}
	write(2, []byte{0, 0, 0, 2, 0, 0, 0})
	io.Copy(io.Discard, c) // the statements are read and never answered
}

func stalledPrimary(t *testing.T) (*sqlx.DB, *atomic.Int32) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("no loopback listener: %v", err)
	}
	var conns atomic.Int32
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			conns.Add(1)
			go serveStalled(c)
		}
	}()
	t.Cleanup(func() { l.Close() })
	// the connection's own read timeout is 30 s here (an hour by default): a bound under it is the probe's
	db, err := sql.Open("mysql", fmt.Sprintf("u:p@tcp(%s)/?timeout=2s&readTimeout=30s&maxAllowedPacket=1048576", l.Addr()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return sqlx.NewDb(db, "mysql"), &conns
}

// A primary that does not answer, several candidates (one backup per server): the evaluation WARN0111
// runs on the tick returns within the budget, once for all the candidates, as unknown (never covered),
// and a request choosing a backup is bounded the same.
func TestLogicalBackupServesMaster_UnresponsivePrimaryIsBounded(t *testing.T) {
	cluster, db1, db2 := newReseedCoverageCluster(t)
	db3 := &ServerMonitor{Observation: rdbms.Observation{DBVersion: mariaVersion(t)}, Id: "3", Host: "db3", Port: "3306", URL: "db3:3306", State: stateSlave, ClusterGroup: cluster,
		Datadir: t.TempDir(), JobResults: config.NewTasksMap()}
	cluster.Servers = serverList{db1, db2, db3}
	addLogicalBackup(t, db1, 1, time.Now(), "0-10141662-1")
	addLogicalBackup(t, db2, 2, time.Now().Add(time.Minute), "0-15733912-6")
	addLogicalBackup(t, db3, 3, time.Now().Add(2*time.Minute), "0-15733912-5")
	var conns *atomic.Int32
	db1.Conn, conns = stalledPrimary(t)
	cluster.SqlErrorLog, cluster.SqlGeneralLog = cluster.Logrus, cluster.Logrus

	old := reseedCoverageBudget
	reseedCoverageBudget = 400 * time.Millisecond
	t.Cleanup(func() { reseedCoverageBudget = old })

	start := time.Now()
	ok, unknown, why := cluster.logicalBackupServesMaster()
	took := time.Since(start)
	t.Logf("WARN0111 evaluation against a primary that never answers, 3 candidates: %v (budget %v; ok=%v unknown=%v why=%q; connections %d)", took, reseedCoverageBudget, ok, unknown, why, conns.Load())
	if ok || !unknown {
		t.Fatalf("an unreadable primary is unknown, never servable: ok=%v unknown=%v", ok, unknown)
	}
	if took > 3*reseedCoverageBudget {
		t.Fatalf("not bounded by the budget: %v", took)
	}

	start = time.Now()
	_, none := cluster.selectLogicalReseedBackup(db2, db1, config.ConstBackupLogicalTypeMysqldump)
	took = time.Since(start)
	t.Logf("request selection against the same primary: %v", took)
	if none == nil || !none.Unknown || took > 3*reseedCoverageBudget {
		t.Fatalf("selection: unknown=%v took %v: %v", none != nil && none.Unknown, took, none)
	}
	// and nothing is left reading: the budget is the probe's, the answers that came back are cached
}

// The tick's candidate screen (WARN0111) keeps to the change check's record in memory and a stat, never
// the fingerprint of a file (a stat or walk, in the bucket a sync and a listing); the request that
// chooses does fingerprint, and so refuses a file that changed.
func TestLogicalBackupServesMaster_TickScreenDoesNotFingerprint(t *testing.T) {
	cluster, db1, db2, m, _ := chosenLogicalJobFixture(t)
	d, _, _ := sqlmock.New()
	db1.Conn = sqlx.NewDb(d, "mysql")
	if ok, unknown, why := cluster.logicalBackupServesMaster(); !ok {
		t.Fatalf("baseline: %v %v %s", ok, unknown, why)
	}
	if err := os.WriteFile(m.Dest, []byte("changed after it was registered"), 0o600); err != nil {
		t.Fatal(err)
	}
	if ok, _, why := cluster.logicalBackupServesMaster(); !ok {
		t.Fatalf("the tick's screen does not fingerprint: %s", why)
	}
	if _, none := cluster.selectLogicalReseedBackup(db2, db1, config.ConstBackupLogicalTypeMysqldump); none == nil {
		t.Fatal("the request's selection must refuse a file that changed")
	}
}

// ---- E

// The primary's GTID binary log state is the upper bound, not its binlog position: after a failover
// the position names the last GTID of the domain (the new primary's server_id), and the former
// primary's events, which the replica's position is made of, are visible only in the state. With the
// position as the bound, the newer backup B of #2398 would be refused as not on the primary's history.
// (Source reading of how MariaDB answers a replica's request; not a measured result.)
func TestMariadbReseedCoverage_StateNotPositionIsTheUpperBound(t *testing.T) {
	const start = "0-10141662-4"
	const state = "0-15733912-7,0-10141662-8" // gtid_binlog_state of the primary
	const pos = "0-10141662-8"                // gtid_binlog_pos: the last GTID of the domain
	if got := mariadbReseedCoverage("0-15733912-6", start, true, state); got.Verdict != coverageCovered {
		t.Fatalf("B with the state: %v %s", got.Verdict, got.Reason)
	}
	if got := mariadbReseedCoverage("0-15733912-6", start, true, pos); got.Verdict != coverageNotCovered {
		t.Fatalf("B with the position as the bound would be refused (a false refusal): %v", got.Verdict)
	}
	// what the state cannot do is tell a purged position from a held one: that is the lower bound's
	if got := mariadbReseedCoverage("0-15733912-3", start, true, state); got.Verdict != coverageNotCovered {
		t.Fatalf("a position before the oldest log's start is purged: %v", got.Verdict)
	}
}

// ---- E: the reads are the dbhelper's (T1/T23), with the statement they send

func TestDbhelperCoverageReadsSendTheirStatements(t *testing.T) {
	d, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	db := sqlx.NewDb(d, "mysql")
	maria, mysql := mariaVersion(t), mysqlVersion(t)
	ctx, cancel := (&serverReseedProbe{deadline: time.Now().Add(time.Minute)}).ctx()
	defer cancel()

	mock.ExpectQuery(`SELECT BINLOG_GTID_POS`).WithArgs("binlog.000002").WillReturnRows(sqlmock.NewRows([]string{"p"}).AddRow(nil))
	if pos, known, _, err := dbhelper.BinlogGtidPosChecked(ctx, db, maria, "binlog.000002"); err != nil || known || pos != "" {
		t.Fatalf("NULL is not known: %q %v %v", pos, known, err)
	}
	mock.ExpectQuery(`SELECT GTID_SUBSET\(\?, @@GLOBAL.gtid_executed\)`).WithArgs("u:1-5").WillReturnRows(sqlmock.NewRows([]string{"x"}).AddRow(0))
	if ok, _, err := dbhelper.GtidSetInExecuted(ctx, db, mysql, "u:1-5"); err != nil || ok {
		t.Fatalf("not executed: %v %v", ok, err)
	}
	mock.ExpectQuery(`SHOW BINARY LOGS`).WillReturnRows(sqlmock.NewRows([]string{"Log_name", "File_size"}).AddRow("b.000001", 120).AddRow("b.000002", 77))
	files, _, err := dbhelper.ListBinaryLogs(ctx, db, maria)
	if err != nil || len(files) != 2 || files[0].Name != "b.000001" || files[1].Size != 77 {
		t.Fatalf("%v %v", files, err)
	}
	mock.ExpectQuery(`SELECT @@GLOBAL.gtid_binlog_state`).WillReturnRows(sqlmock.NewRows([]string{"s"}).AddRow("0-1-5"))
	if st, _, err := dbhelper.GtidBinlogStateContext(ctx, db, maria); err != nil || st != "0-1-5" {
		t.Fatalf("%q %v", st, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	// MySQL has no GTID binary log state, MariaDB no gtid_executed: nothing is sent
	if st, q, err := dbhelper.GtidBinlogStateContext(ctx, db, mysql); st != "" || q != "" || err != nil {
		t.Fatalf("%q %q %v", st, q, err)
	}
	if _, _, err := dbhelper.GtidSetInExecuted(ctx, db, maria, "x"); err == nil {
		t.Fatal("MariaDB has no gtid_executed")
	}
}
