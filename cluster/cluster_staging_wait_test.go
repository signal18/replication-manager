// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/plugins/monitors/rdbms"
	"github.com/signal18/replication-manager/utils/backupmgr"
	"github.com/signal18/replication-manager/utils/version"
)

// The staging seed waits for the replica it detaches to reach its master's position read once
// (WaitSyncToTarget), with no timer, its catching up the creation's step, and stops only on a
// broken replication. Slave is not enough: a replica at Slave, 2 s behind, was detached 660 MB
// short of its master's position.
func TestWaitStagingReplicaInSync(t *testing.T) {
	mariadb := &version.Version{Flavor: "MariaDB", Major: 11, Minor: 8, Release: 6}
	master, masterMock := newMyLoaderPositionServer(t, mariadb, true)
	c := master.ClusterGroup
	c.master = master
	masterMock.MatchExpectationsInOrder(false)
	gtidBinlogPos := func() {
		masterMock.ExpectQuery("global_variables").WithArgs("GTID_BINLOG_POS").
			WillReturnRows(sqlmock.NewRows([]string{"Value"}).AddRow("5-11130737-726"))
	}
	newReplica := func() (*ServerMonitor, sqlmock.Sqlmock) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		return &ServerMonitor{Observation: rdbms.Observation{DBVersion: mariadb}, Host: "db3", Port: "3306", URL: "db3:3306", ClusterGroup: c,
			Conn: sqlx.NewDb(db, "sqlmock"), SlaveStatus: runningReplicaStatus("binlog.000010", "692538834")}, mock
	}
	gtidWait := func(mock sqlmock.Sqlmock, result int) {
		mock.ExpectQuery("MASTER_GTID_WAIT").WithArgs("5-11130737-726", 30).
			WillReturnRows(sqlmock.NewRows([]string{"r"}).AddRow(result))
	}

	replica, mock := newReplica()
	c.Servers = []*ServerMonitor{master, replica}
	replica.State = stateSlave
	gtidBinlogPos()
	gtidWait(mock, 0)
	if err := c.waitStagingReplicaInSync(replica.URL); err != nil {
		t.Fatalf("a replica that reached its master's position: %s", err)
	}

	replica.State = stateSlaveErr
	gtidBinlogPos()
	if err := c.waitStagingReplicaInSync(replica.URL); err == nil || !strings.Contains(err.Error(), "replication broken") {
		t.Fatalf("a broken replication stops the seed: %v", err)
	}

	gtidBinlogPos()
	if err := c.waitStagingReplicaInSync("gone:3306"); err == nil {
		t.Fatal("a replica no longer in the cluster stops the seed")
	}

	// Slave, short of the position: MASTER_GTID_WAIT times out (-1), the step says catching up;
	// the next turn reaches it and the wait ends. Run in this goroutine: the cluster's server
	// list is not swapped under the wait (a reload's rebuild is read by URL, GetServerFromURL)
	c.SetStagingCreation(StagingCreation{Kind: "Staging", Parent: "prod", Step: "seed from prod"})
	replica.State = stateSlave
	replica.SlaveStatus = runningReplicaStatus("binlog.000010", "692538834")
	replica.SlaveStatus.SecondsBehindMaster = sql.NullInt64{Int64: 40, Valid: true}
	gtidBinlogPos()
	gtidWait(mock, -1)
	gtidWait(mock, 0)
	if err := c.waitStagingReplicaInSync(replica.URL); err != nil {
		t.Fatalf("caught up: %s", err)
	}
	if step := c.GetStagingCreation().Step; !strings.Contains(step, "catching up") {
		t.Fatalf("step %q, want the replica catching up", step)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("waits: %s", err)
	}
}

// A replica whose applied position does not move is not given up on: one long transaction, a
// delayed replica or parallel retries keep it still for good reasons. The wait goes on while its
// threads run, and ends with the reason once the engine stops the SQL thread.
func TestWaitStagingReplicaInSyncNoGiveUpOnStillPosition(t *testing.T) {
	mariadb := &version.Version{Flavor: "MariaDB", Major: 11, Minor: 8, Release: 6}
	master, masterMock := newMyLoaderPositionServer(t, mariadb, true)
	c := master.ClusterGroup
	c.master = master
	masterMock.MatchExpectationsInOrder(false)
	for i := 0; i < 2; i++ {
		masterMock.ExpectQuery("global_variables").WithArgs("GTID_BINLOG_POS").
			WillReturnRows(sqlmock.NewRows([]string{"Value"}).AddRow("5-11130737-726"))
	}
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	replica := &ServerMonitor{Observation: rdbms.Observation{DBVersion: mariadb}, Host: "db3", Port: "3306", URL: "db3:3306", ClusterGroup: c,
		Conn: sqlx.NewDb(db, "sqlmock"), State: stateSlaveLate, SlaveStatus: runningReplicaStatus("binlog.000010", "692538834")}
	c.Servers = []*ServerMonitor{master, replica}
	// ten 30 s turns (5 minutes) at the same position, then reached
	for i := 0; i < 10; i++ {
		mock.ExpectQuery("MASTER_GTID_WAIT").WithArgs("5-11130737-726", 30).
			WillReturnRows(sqlmock.NewRows([]string{"r"}).AddRow(-1))
	}
	mock.ExpectQuery("MASTER_GTID_WAIT").WithArgs("5-11130737-726", 30).
		WillReturnRows(sqlmock.NewRows([]string{"r"}).AddRow(0))
	if err := c.waitStagingReplicaInSync(replica.URL); err != nil {
		t.Fatalf("a still position with running threads is waited for: %v", err)
	}
	// the SQL thread stopped on an error: the wait ends with it, no query sent
	replica.SlaveStatus.SlaveSQLRunning = sql.NullString{String: "No", Valid: true}
	replica.SlaveStatus.LastSQLError = sql.NullString{String: "Deadlock found; retried 10 times", Valid: true}
	err = c.waitStagingReplicaInSync(replica.URL)
	if err == nil || !strings.Contains(err.Error(), "SQL thread stopped on an error: Deadlock found") {
		t.Fatalf("a stopped SQL thread ends the wait: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("waits: %s", err)
	}
}

// An SQL error of the wait (connection lost, replication not running) stops it: no endless loop.
func TestWaitStagingReplicaInSyncStopsOnSQLError(t *testing.T) {
	mariadb := &version.Version{Flavor: "MariaDB", Major: 11, Minor: 8, Release: 6}
	master, masterMock := newMyLoaderPositionServer(t, mariadb, true)
	c := master.ClusterGroup
	c.master = master
	masterMock.ExpectQuery("global_variables").WithArgs("GTID_BINLOG_POS").
		WillReturnRows(sqlmock.NewRows([]string{"Value"}).AddRow("5-11130737-726"))
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	replica := &ServerMonitor{Observation: rdbms.Observation{DBVersion: mariadb}, Host: "db3", Port: "3306", URL: "db3:3306", ClusterGroup: c,
		Conn: sqlx.NewDb(db, "sqlmock"), State: stateSlave, SlaveStatus: runningReplicaStatus("binlog.000010", "692538834")}
	c.Servers = []*ServerMonitor{master, replica}
	mock.ExpectQuery("MASTER_GTID_WAIT").WillReturnError(errors.New("invalid connection"))
	if err := c.waitStagingReplicaInSync(replica.URL); err == nil || !strings.Contains(err.Error(), "invalid connection") {
		t.Fatalf("an SQL error stops the wait: %v", err)
	}
}

// A reseed never takes the parent's domain back: the backup is behind when the server already
// holds a later GTID of a domain the backup has; other domains (the child's own) do not count.
func TestParentBackupBehind(t *testing.T) {
	for _, tc := range []struct {
		backup, held, want string
	}{
		{"4-53070043-3245370", "4-53070043-3441701,2895224983-11130737-777", "domain 4: backup at 3245370, server at 3441701"},
		{"4-53070043-3442500", "4-53070043-3441701,2895224983-11130737-777", ""},
		{"4-53070043-3441701", "4-53070043-3441701", ""},
		{"4-53070043-3245370", "2895224983-11130737-389", ""}, // a new child: none of the parent's domain
		{"", "4-53070043-3441701", ""},
	} {
		if got := parentBackupBehind(tc.backup, tc.held); got != tc.want {
			t.Fatalf("backup %q held %q: %q, want %q", tc.backup, tc.held, got, tc.want)
		}
	}
}

// A child is never seeded from a parent backup that failed or still runs: its split dump
// directory (or single file) is that run's partial output, without the GTID MariaDB writes at
// the end of the dump, while the type's cookie of an earlier backup is still there.
func TestUnfinishedParentBackup(t *testing.T) {
	start := time.Date(2026, 12, 11, 21, 5, 46, 0, time.UTC)
	for _, tc := range []struct {
		name string
		meta *backupmgr.BackupMetadata
		want string
	}{
		{"no metadata", nil, ""},
		{"a fresh monitor's empty metadata", &backupmgr.BackupMetadata{}, ""},
		{"completed", &backupmgr.BackupMetadata{Id: 1, StartTime: start, EndTime: start, Completed: true, SplitDump: true}, ""},
		{"failed", &backupmgr.BackupMetadata{Id: 1, StartTime: start, EndTime: start, SplitDump: true}, "started at 2026-12-11T21:05:46Z did not complete"},
		{"running", &backupmgr.BackupMetadata{Id: 1, StartTime: start}, "started at 2026-12-11T21:05:46Z has not ended"},
	} {
		if got := unfinishedParentBackup(tc.meta); got != tc.want {
			t.Fatalf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

// The refresh waits for the reseed the monitor runs, with no timer, and returns its failure.
func TestWaitReseedEnd(t *testing.T) {
	c, server := newStagingTestServer(t)
	c.Servers = []*ServerMonitor{server}
	started := time.Now().UnixNano()
	if err := c.waitReseedEnd(server.URL, started); err != nil {
		t.Fatalf("no reseed running: %s", err)
	}
	server.SetInReseedBackup("reseedmysqldump")
	done := make(chan error, 1)
	go func() { done <- c.waitReseedEnd(server.URL, started) }()
	select {
	case err := <-done:
		t.Fatalf("returned while the reseed runs: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	server.MarkReseedFailed(errors.New("restore failed"))
	server.SetInReseedBackup("")
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "restore failed") {
			t.Fatalf("a failed reseed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the wait did not end with the reseed")
	}
}
