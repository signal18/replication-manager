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
	"github.com/signal18/replication-manager/utils/backupmgr"
	"github.com/sirupsen/logrus"
)

// The terminal result of an archive verification of a single-file mysqldump whose artifact is empty, or
// has no dump header, footer or recorded position, and what an explicit-id reseed of the same record does.
// The verification reads the fetched copy with readMysqldumpArtifact and matchBackupPosition; a dump with
// no comment header only gets a note, and a record with no binary log file has no position to match. The
// reseed stages the copy with the same reader and then asks for the header (checkStagedArchiveBackup), and
// its request checks the recorded position first. These tests state what the code does, with fixtures and
// a fake archive: they are neither a statement of what it should do nor a claim that a backup produced by
// the product has these properties (the scheduled mysqldump is written as mysqldump.sql.gz, and a dump
// that ended empty is not recorded as a completed backup).
type emptyDumpCase struct {
	name    string
	dest    string // the artifact's name in the backup directory
	content []byte // nil: an empty file
	file    string // the recorded binary log file ("" none)
	pos     uint64
	gtid    string
}

const (
	dumpHeader = "-- MariaDB dump 10.19  Distrib 10.11.6-MariaDB, for Linux (x86_64)\n"
	dumpFooter = "-- Dump completed on 2026-12-20 10:00:00\n"
)

func emptyDumpFixture(t *testing.T, c emptyDumpCase) (*stageFixture, *archived) {
	t.Helper()
	fx := newStageFixture(t)
	fx.cluster.WorkingDir = t.TempDir()
	fx.cluster.Status = ConstMonitorActif
	scratch := filepath.Join(t.TempDir(), c.dest)
	if err := os.WriteFile(scratch, c.content, 0o644); err != nil {
		t.Fatal(err)
	}
	a := fx.addArchived(100, "mysqldump", c.dest, "s1", scratch, c.file, c.pos, c.gtid)
	newer := addLogicalBackup(t, fx.primary, 200, time.Now().AddDate(0, 0, 1), "0-1-690")
	newer.Dest = a.dest
	fx.primary.backupMetaMutex.Lock()
	err := fx.primary.writeBackupMetaFileLocked(newer)
	fx.primary.backupMetaMutex.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	return fx, a
}

func emptyDumpVerified(t *testing.T, fx *stageFixture) (*backupmgr.BackupMetadata, bool) {
	t.Helper()
	done := make(chan struct{})
	if _, err := fx.cluster.verifyBackupByIDRunThen(100, levelIntegrity, func() { close(done) }); err != nil {
		t.Fatalf("the verification is not accepted: %v", err)
	}
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the run did not end")
	}
	rec := persistedCatalogueRecord(t, fx.cluster, 100)
	if rec == nil || rec.ArchiveVerification == nil {
		t.Fatalf("no result in the catalogue file: %+v", rec)
	}
	raw, err := os.ReadFile(fx.cluster.backupCataloguePath(backupCatalogueBackupsFile))
	if err != nil {
		t.Fatal(err)
	}
	var all []map[string]any
	if err := json.Unmarshal(raw, &all); err != nil {
		t.Fatal(err)
	}
	hasSize := false
	for _, m := range all {
		if id, _ := m["id"].(float64); int64(id) == 100 {
			if av, ok := m["archiveVerification"].(map[string]any); ok {
				if ar, ok := av["archive"].(map[string]any); ok {
					_, hasSize = ar["size"]
				}
			}
		}
	}
	return rec, hasSize
}

func emptyDumpReseed(t *testing.T, fx *stageFixture) (err error, armed bool, staging string) {
	t.Helper()
	fx.cluster.SqlErrorLog, fx.cluster.SqlGeneralLog = logrus.New(), logrus.New()
	fx.cluster.Conf.Secrets = config.NewSecrets(map[string]config.Secret{"replication-credential": {Value: "repl:s3cr3t"}})
	fx.cluster.Conf.SchedulerJobsMode = "api"
	db, mock, merr := sqlmock.New()
	if merr != nil {
		t.Fatal(merr)
	}
	t.Cleanup(func() { db.Close() })
	fx.replica.Conn = sqlx.NewDb(db, "sqlmock")
	mock.ExpectExec("STOP (SLAVE|REPLICA)")
	err = fx.cluster.ReseedFromBackupID(fx.replica, 100)
	armed = fx.replica.HasReseedingState("reseedmysqldump")
	cat := fx.cluster.BackupMetaMap.Get(100)
	st, serr := fx.primary.stageArchivedBackup(cat)
	if serr != nil {
		staging = serr.Error()
	} else {
		staging = "accepted"
		st.cleanup(filepath.Clean(fx.primary.GetMyBackupDirectory()))
	}
	return err, armed, staging
}

func TestArchivedMysqldumpWithoutHeaderOrPosition(t *testing.T) {
	cases := []struct {
		emptyDumpCase
		status  string // the terminal status of the verification, as the catalogue file holds it
		errHas  string // in its error
		note    bool   // the "written without comments" note
		size    int64  // 0: no "size" key in the file
		request string // the explicit-id request fails with this
		staging string // the staging alone fails with this (the request checks the position first)
	}{
		{emptyDumpCase{"empty .sql, no position recorded", "dump.sql", nil, "", 0, ""},
			backupmgr.BackupVerificationPassed, "", true, 0, "holds no replication position", "without comments"},
		{emptyDumpCase{"empty .sql, GTID-only record", "dump.sql", nil, "", 0, "0-1-650"},
			backupmgr.BackupVerificationPassed, "", true, 0, "without comments", "without comments"},
		{emptyDumpCase{"empty .sql, binlog position recorded", "dump.sql", nil, stageFile, stagePos, stageGtid},
			backupmgr.BackupVerificationFailed, "no binlog position", true, 0, "without comments", "without comments"},
		{emptyDumpCase{"empty .sql.gz, no position recorded", "mysqldump.sql.gz", nil, "", 0, ""},
			backupmgr.BackupVerificationFailed, "not valid gzip", false, 0, "holds no replication position", "not valid gzip"},
		{emptyDumpCase{"no header or footer, content, no position recorded", "dump.sql", []byte("SELECT 1;\n"), "", 0, ""},
			backupmgr.BackupVerificationPassed, "", true, 10, "holds no replication position", "without comments"},
		{emptyDumpCase{"header, no footer, no position recorded", "dump.sql", []byte(dumpHeader + "SELECT 1;\n"), "", 0, ""},
			backupmgr.BackupVerificationFailed, "did not finish", false, 77, "holds no replication position", "did not finish"},
		{emptyDumpCase{"header and footer, no position recorded", "dump.sql", []byte(dumpHeader + "SELECT 1;\n" + dumpFooter), "", 0, ""},
			backupmgr.BackupVerificationPassed, "", false, 118, "holds no replication position", "holds no replication position"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fx, _ := emptyDumpFixture(t, c.emptyDumpCase)
			rec, hasSize := emptyDumpVerified(t, fx)
			v := rec.ArchiveVerification
			if v.Status != c.status || !strings.Contains(v.Error, c.errHas) || len(rec.VerificationRuns) == 0 || rec.VerificationRuns[len(rec.VerificationRuns)-1].Status != c.status {
				t.Fatalf("the terminal result: %s %q, run %+v, want %s %q", v.Status, v.Error, rec.VerificationRuns, c.status, c.errHas)
			}
			if gotNote := len(v.Notes) == 1 && strings.Contains(v.Notes[0], "written without comments"); gotNote != c.note {
				t.Fatalf("notes %q, want the \"written without comments\" note: %v", v.Notes, c.note)
			}
			if v.Archive == nil || v.Archive.Files != 1 || v.Archive.SHA256 == "" || v.Archive.Size != c.size || hasSize != (c.size > 0) {
				t.Fatalf("what was read: %+v, size key in the file %v, want 1 file of %d bytes", v.Archive, hasSize, c.size)
			}
			err, armed, staging := emptyDumpReseed(t, fx)
			if err == nil || !strings.Contains(err.Error(), c.request) || armed {
				t.Fatalf("the request: %v (armed %v), want a refusal naming %q", err, armed, c.request)
			}
			if !strings.Contains(staging, c.staging) {
				t.Fatalf("the staging alone: %q, want a refusal naming %q", staging, c.staging)
			}
			if w := stagedWorkDirs(t, fx.dir); len(w) != 0 {
				t.Fatalf("staging left behind: %v", w)
			}
		})
	}
}
