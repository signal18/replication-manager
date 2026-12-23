// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package rdbms

import (
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/signal18/replication-manager/utils/dbhelper"
)

// The read groups: each failed read is the state the cluster always opened for it, with the same
// key, severity, origin and message arguments; a read that did not fail opens nothing.
func TestReadChecks(t *testing.T) {
	failed := errors.New("boom")
	full := errors.New("Error 3 (HY000): Error writing file '/tmp/MY3' (Errcode: 28 \"No space left on device\")")
	last := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	reads := &RefreshReads{
		Events:                   Read[[]dbhelper.Event]{Err: failed, Done: true},
		ProcessList:              Read[[]dbhelper.Processlist]{Err: failed, Done: true},
		BinlogDumpThreads:        Read[int]{Err: full, Done: true},
		PluginsBinlogDumpThreads: Read[int]{Err: failed, Done: true},
		MetaDataLocks:            Read[[]dbhelper.MetaDataLock]{Err: failed, Done: true},
		Archiver:                 Read[dbhelper.PostgresArchiver]{Value: dbhelper.PostgresArchiver{Ready: 3, FailedCount: 7, LastFailed: last, LastArchived: last.Add(-time.Hour)}, Done: true},
	}
	want := map[string][]Finding{
		ChecksEvents:            {{Key: "ERR00073", Severity: "ERROR", From: "MON", Args: []interface{}{"db1:3306"}, NoServer: true}},
		ChecksProcessList:       {{Key: "ERR00075", Severity: "WARN", From: "MON", Args: []interface{}{failed}}},
		ChecksBinlogDumpThreads: {{Key: "WARN0100", Severity: "WARN", From: "CONF", Args: []interface{}{"db1:3306", full}}},
		ChecksPluginsDiskFull:   nil, // not a full disk: logged, no state
		ChecksMetaDataLocks:     {{Key: "WARN0122", Severity: "WARN", From: "SRV", Args: []interface{}{"Could not get Metat data locks  db1:3306 boom"}}},
		ChecksWalArchive:        {{Key: "WARN0232", Severity: "WARNING", From: "MON", Args: []interface{}{"db1:3306", 3, 7, last.Format(time.RFC3339)}}},
	}
	for group, w := range want {
		got := Monitor.Checks(&Observation{}, Settings{Group: group, URL: "db1:3306", Reads: reads})
		if !reflect.DeepEqual(got, w) {
			t.Errorf("%s: %#v, want %#v", group, got, w)
		}
	}
	reads.BinlogDumpThreads.Err = failed
	got := Monitor.Checks(&Observation{}, Settings{Group: ChecksBinlogDumpThreads, URL: "db1:3306", Reads: reads})
	if len(got) != 1 || got[0].Key != "ERR00014" || got[0].Severity != "ERROR" || got[0].From != "CONF" || fmt.Sprint(got[0].Args...) != fmt.Sprint("db1:3306", failed) {
		t.Errorf("binlog dump threads failed: %#v", got)
	}
	for group := range want {
		if got := Monitor.Checks(&Observation{}, Settings{Group: group, URL: "db1:3306", Reads: &RefreshReads{}}); len(got) != 0 {
			t.Errorf("%s with no failed read: %#v", group, got)
		}
	}
}

// ColumnStore's own errors (1815) say it serves no query (ERR00142); another error is not a down engine.
func TestColumnstoreChecks(t *testing.T) {
	if why := ColumnstoreDownReason(&mysql.MySQLError{Number: 1815, Message: "MCS-2033"}); why != "MCS-2033" {
		t.Fatalf("1815: %q", why)
	}
	if why := ColumnstoreDownReason(&mysql.MySQLError{Number: 1146, Message: "no table"}); why != "" {
		t.Fatalf("1146: %q", why)
	}
	got := Monitor.Checks(&Observation{}, Settings{Group: ChecksColumnstore, URL: "db1:3306", ColumnstoreDown: "MCS-2033 (SELECT 1)"})
	if len(got) != 1 || got[0].Key != "ERR00142" || got[0].Severity != "ERROR" || got[0].From != "MON" || !reflect.DeepEqual(got[0].Args, []interface{}{"db1:3306", "MCS-2033 (SELECT 1)"}) {
		t.Fatalf("ERR00142: %#v", got)
	}
	if got := Monitor.Checks(&Observation{}, Settings{Group: ChecksColumnstore, URL: "db1:3306"}); len(got) != 0 {
		t.Fatalf("an engine that answers: %#v", got)
	}
}
