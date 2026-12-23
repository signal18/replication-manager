// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/dbhelper"
)

// The request's side of the logical job refusal (#2398): the production request preparation
// (JobReseedLogicalBackupPrepare, no database: the statements it sends fail on a server with no
// connection, which the request logs and goes on, as for a failed STOP) and the job that follows it.
// Not covered here: mydumper (it needs a mydumper backup record and tool version; its condition is the
// one of TestRequestAttemptsLinkStop) and a successful STOP, which needs a server.

func TestRequestAttemptsLinkStop(t *testing.T) {
	cases := []struct {
		backtype string
		channels int
		want     bool
	}{
		{"mysqldump", 0, true}, // no channel: the request still attempts, and records the managed one
		{"mysqldump", 1, true},
		{"mysqldump", 2, false},
		{"mysqldump", 3, false},
		{"mydumper", 0, false},
		{"mydumper", 1, false},
		{"mydumper", 2, false},
	}
	for _, c := range cases {
		if got := requestAttemptsLinkStop(c.backtype, c.channels); got != c.want {
			t.Errorf("%s with %d channel(s): %v, want %v", c.backtype, c.channels, got, c.want)
		}
	}
}

func TestAddLogicalReseedRequestStopAttempt(t *testing.T) {
	if reseedRequestStopAttempted != requestStopMarkerKey {
		t.Fatalf("the payload key is %q", reseedRequestStopAttempted)
	}
	in := `{"backup_type":"mysqldump","selected_backup_id":"11"}`
	out, err := addLogicalReseedRequestStopAttempt(in)
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]string{}
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		t.Fatal(err)
	}
	if m[reseedRequestStopAttempted] != "true" || m["backup_type"] != "mysqldump" || m["selected_backup_id"] != "11" {
		t.Fatalf("the marker is added and the rest kept: %v", m)
	}
	if _, err := addLogicalReseedRequestStopAttempt("not json"); err == nil {
		t.Fatal("a payload that cannot be read is an error")
	}
}

// preparedLogicalRequest runs the production request (default logical reseed, mysqldump) for a replica
// with the given number of native channels, and returns the job's payload and the chosen artifact.
func preparedLogicalRequest(t *testing.T, channels int) (*ServerMonitor, string, map[string]string, string) {
	t.Helper()
	cluster, db1, db2 := newReseedCoverageCluster(t)
	cluster.VersionsMap = config.NewVersionsMap()
	cluster.VersionsMap.Set("client-dump", db2.DBVersion)
	m := addLogicalBackup(t, db1, 11, time.Now(), "0-10141662-6")
	withProbe(t, issue2398Primary())
	if channels > 0 {
		rows := make([]dbhelper.SlaveStatus, 0, channels)
		for _, name := range []string{"", "second", "third"}[:channels] {
			rows = append(rows, channel(name, "db1", "Yes", "Yes"))
		}
		db2.Replications = db2.replicationsOfRows(rows...)
	}
	plan, err := db2.JobReseedLogicalBackupPrepare(nil, "default")
	if err != nil || plan == nil {
		t.Fatalf("the request must pass: %v", err)
	}
	task := "reseed" + config.ConstBackupLogicalTypeMysqldump
	payload := map[string]string{}
	if err := json.Unmarshal([]byte(db2.JobResults.Get(task).Payload), &payload); err != nil {
		t.Fatal(err)
	}
	return db2, task, payload, m.Dest
}

// The request the production code prepares carries the marker, and records the link, exactly when it
// attempted the stop; the job that refuses next then reads the payload, not the WARN0252 list.
func TestLogicalRequestMarkerAndJobRefusal(t *testing.T) {
	for _, c := range []struct {
		name     string
		channels int
		attempt  bool
	}{
		{"mysqldump, no native channel", 0, true},
		{"mysqldump, one channel", 1, true},
		{"mysqldump, two channels", 2, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			db2, task, payload, artifact := preparedLogicalRequest(t, c.channels)
			if got := payload[reseedRequestStopAttempted] == "true"; got != c.attempt {
				t.Fatalf("marker %v, the request attempted the stop: %v", got, c.attempt)
			}
			if _, present := payload[reseedRequestStopAttempted]; present != c.attempt {
				t.Fatalf("the marker is absent unless the request attempted the stop: %v", payload)
			}
			if got := len(db2.reseedStoppedLinkList()) == 1; got != c.attempt {
				t.Fatalf("WARN0252 record %v (%v), the request attempted the stop: %v", got, db2.reseedStoppedLinkList(), c.attempt)
			}
			if payload[reseedSelectedBackupID] != "11" {
				t.Fatalf("the choice travels with the job: %v", payload)
			}

			// the job refuses: the chosen artifact is gone
			if err := os.Remove(artifact); err != nil {
				t.Fatal(err)
			}
			if err := db2.ProcessReseedLogical(task); err == nil || !strings.Contains(err.Error(), "gone") {
				t.Fatalf("the job must refuse: %v", err)
			}
			r, _ := db2.reseedRefusal.Load().(reseedRefusal)
			if r.linkTracked != c.attempt {
				t.Fatalf("tracked by the request's record: %v, want %v", r.linkTracked, c.attempt)
			}
			if c.attempt {
				assertAttemptedStopText(t, r.desc)
			} else if !strings.Contains(r.desc, "did not stop or reset replication") || strings.Contains(r.desc, "attempted") {
				t.Fatalf("the text of a request that did not attempt it: %q", r.desc)
			}

			// lifetime: the tracked refusal ends with the record, the other does not look at it
			cluster := db2.ClusterGroup
			if !warn0392OnTick(cluster, db2) {
				t.Fatal("the refusal must be published")
			}
			db2.clearLinkChange("")
			if got := warn0392OnTick(cluster, db2); got == c.attempt {
				t.Fatalf("after the record is gone the refusal is published: %v, want %v", got, !c.attempt)
			}
		})
	}
}
