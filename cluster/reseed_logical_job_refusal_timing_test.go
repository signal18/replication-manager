// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
)

// The order of the request's WARN0252 record and the job's refusal (#2398). The production request
// attempts the stop and records the link; the server's refresh (checkReseedRefusal, then
// checkLinkChanges: srv.go) drops that record once it is two ticks old and the channel runs (the STOP
// failed, or never held) or is absent (no native channel). The job refuses some time after the request
// (dispatched on a tick, then its re-check reads the primary): the record can be gone before the job
// refuses, or between the refusal and the first tick that publishes it. These tests use the real
// checkLinkChanges, the real request and the real job; what they do not show is how often a real
// monitor's timing produces the order.

// linkRecordsAged makes the request's WARN0252 records older than the freshness window of
// checkLinkChanges (two monitoring ticks), as when the job runs a few ticks after the request.
func linkRecordsAged(s *ServerMonitor) {
	s.linkChangesMu.Lock()
	defer s.linkChangesMu.Unlock()
	for i := range s.linkChanges {
		s.linkChanges[i].at = time.Now().Add(-time.Hour)
	}
}

// refreshTick is the order of a server's refresh (srv.go): checkReseedRefusal, then checkLinkChanges.
// It reports whether WARN0392 was published by that tick.
func refreshTick(cluster *Cluster, s *ServerMonitor) bool {
	cluster.StateMachine.ClearState()
	s.checkReseedRefusal()
	s.checkLinkChanges()
	cluster.StateMachine.ClearState()
	return cluster.StateMachine.IsInStateList("WARN0392")
}

// refusedMarkedRequest: the production request for a mysqldump reseed of a replica with the given
// number of channels (running, as when a STOP did not hold), whose job then refuses the chosen artifact
// (gone). beforeRefusal runs between the request and the job.
func refusedMarkedRequest(t *testing.T, channels int, beforeRefusal func(*Cluster, *ServerMonitor)) (*Cluster, *ServerMonitor) {
	t.Helper()
	db2, task, payload, artifact := preparedLogicalRequest(t, channels)
	cluster := db2.ClusterGroup
	cluster.Conf.MonitoringTicker = 2
	if payload[reseedRequestStopAttempted] != "true" {
		t.Fatalf("the request must be the one that attempted the stop: %v", payload)
	}
	if len(db2.reseedStoppedLinkList()) != 1 {
		t.Fatalf("the request must have recorded the link: %v", db2.reseedStoppedLinkList())
	}
	d, _, _ := sqlmock.New()
	db2.Conn = sqlx.NewDb(d, "mysql") // the server answers: checkLinkChanges may drop a record of a missing channel
	if beforeRefusal != nil {
		beforeRefusal(cluster, db2)
	}
	if err := os.Remove(artifact); err != nil {
		t.Fatal(err)
	}
	if err := db2.ProcessReseedLogical(task); err == nil || !strings.Contains(err.Error(), "gone") {
		t.Fatalf("the job must refuse: %v", err)
	}
	if r, _ := db2.reseedRefusal.Load().(reseedRefusal); r.desc == "" || !r.linkTracked {
		t.Fatalf("the refusal of a request that attempted the stop is tracked by its record: %+v", r)
	}
	return cluster, db2
}

// The record is gone before the job refuses: the link the request attempted to stop is running again, or
// was not there. The refusal must still be published: it is what says why the reseed did not happen.
func TestTrackedJobRefusalWhoseRecordWentBeforeTheRefusalIsPublished(t *testing.T) {
	for _, channels := range []int{0, 1} {
		channels := channels
		t.Run(fmt.Sprintf("%d channels", channels), func(t *testing.T) {
			cluster, db2 := refusedMarkedRequest(t, channels, func(c *Cluster, s *ServerMonitor) {
				linkRecordsAged(s)
				s.checkLinkChanges() // the refresh of the tick that is two ticks after the request
				if n := len(s.reseedStoppedLinkList()); n != 0 {
					t.Fatalf("%d channel(s): precondition: the refresh must have dropped the record, %d left", channels, n)
				}
			})
			if !refreshTick(cluster, db2) {
				t.Fatalf("%d channel(s): the job's refusal was dropped by the tick that should publish it", channels)
			}
		})
	}
}

// The record goes between the job's refusal and the first tick that publishes it (the refresh drops it
// after the refusal was stored, in the same tick that did not publish it yet).
func TestTrackedJobRefusalWhoseRecordWentBeforeItsFirstPublicationIsPublished(t *testing.T) {
	for _, channels := range []int{0, 1} {
		channels := channels
		t.Run(fmt.Sprintf("%d channels", channels), func(t *testing.T) {
			cluster, db2 := refusedMarkedRequest(t, channels, nil)
			linkRecordsAged(db2)
			db2.checkLinkChanges() // the part of the refresh after the one that has not published yet
			if n := len(db2.reseedStoppedLinkList()); n != 0 {
				t.Fatalf("%d channel(s): precondition: the record must be gone, %d left", channels, n)
			}
			if !refreshTick(cluster, db2) {
				t.Fatalf("%d channel(s): the job's refusal was dropped before it was ever published", channels)
			}
		})
	}
}

// What must stay: a tracked refusal that was published ends with its record, as documented.
func TestTrackedJobRefusalPublishedEndsWithItsRecord(t *testing.T) {
	for _, channels := range []int{0, 1} {
		channels := channels
		t.Run(fmt.Sprintf("%d channels", channels), func(t *testing.T) {
			cluster, db2 := refusedMarkedRequest(t, channels, nil)
			if !refreshTick(cluster, db2) {
				t.Fatalf("%d channel(s): published while its record is there", channels)
			}
			linkRecordsAged(db2)
			if !refreshTick(cluster, db2) {
				t.Fatalf("%d channel(s): this tick still sees the record (the refresh drops it after)", channels)
			}
			if n := len(db2.reseedStoppedLinkList()); n != 0 {
				t.Fatalf("%d channel(s): precondition: the record must be gone, %d left", channels, n)
			}
			if refreshTick(cluster, db2) {
				t.Fatalf("%d channel(s): the record the published refusal tracked is gone: it ends", channels)
			}
			if r, _ := db2.reseedRefusal.Load().(reseedRefusal); r.desc != "" {
				t.Fatalf("%d channel(s): the stored refusal must be dropped with it", channels)
			}
		})
	}
}

// How the refusal whose record went before its first publication ends: as one without a record. It
// says what the request attempted, as every refusal of its request; it is not closed by what the
// record's end, the cluster's verdict or a physical request say, and it is closed by a logical request
// that passes the check and by the primary. A link the operator started in that interval is not told
// from one that never stopped, so it can stay after what it explained was over.
func TestTrackedJobRefusalWhoseRecordWentBeforeItsFirstPublicationLifetime(t *testing.T) {
	cluster, db2 := refusedMarkedRequest(t, 0, func(c *Cluster, s *ServerMonitor) {
		linkRecordsAged(s)
		s.checkLinkChanges()
	})
	for i := 0; i < 3; i++ {
		if !refreshTick(cluster, db2) {
			t.Fatalf("tick %d: the refusal that was published must stay", i)
		}
	}
	if r, _ := db2.reseedRefusal.Load().(reseedRefusal); r.linkTracked || r.desc == "" {
		t.Fatalf("it is kept as one without a record: %+v", r)
	}
	assertAttemptedStopText(t, refusalText(db2))
	db2.clearUnactedRefusals() // WARN0111 closed
	db2.clearReseedRefusal(true)
	if !refreshTick(cluster, db2) {
		t.Fatal("neither a servable backup elsewhere nor a physical request closes it")
	}
	db2.recordLinkChange("", linkOpStop, "operator")
	db2.clearLinkChange("")
	if !refreshTick(cluster, db2) {
		t.Fatal("a later change of the link is not looked at")
	}
	db2.clearReseedRefusal(false)
	if refreshTick(cluster, db2) {
		t.Fatal("a logical request that passed the check closes it")
	}

	_, db2 = refusedMarkedRequest(t, 0, func(c *Cluster, s *ServerMonitor) {
		linkRecordsAged(s)
		s.checkLinkChanges()
	})
	cluster = db2.ClusterGroup
	cluster.master = db2
	if refreshTick(cluster, db2) {
		t.Fatal("the primary changed: the refusal was for the previous one")
	}
}
