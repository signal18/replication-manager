// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// The lifecycle of WARN0392 for a logical refusal by the job (#2398). The job refuses before it stops
// anything; what the replica's link looks like depends on what the request did: only a mysqldump
// request with at most one native channel attempts to stop and reset it (and records WARN0252, whether
// or not the statement succeeded). A request that did not (mydumper, two or more channels) has no
// record of its own, and the WARN0252 list holds only what other operations left.

// requestStopMarkerKey is the payload key the request sets when it attempted the stop and recorded it. The
// tests set it by its name, not through the production helper, so they also run where it does not exist.
const requestStopMarkerKey = "request_stop_attempted"

// logicalJobRefusedFixture runs ProcessReseedLogical for a request whose chosen artifact is gone: the
// job refuses. requestStopped sets what a request that attempted the stop left behind: the payload marker
// and the WARN0252 record markReseedStoppedLinks makes for the managed channel; false leaves neither.
func logicalJobRefusedFixture(t *testing.T, requestStopped bool) (*Cluster, *ServerMonitor, *ServerMonitor) {
	t.Helper()
	cluster, db1, db2, m, task := chosenLogicalJobFixture(t)
	if requestStopped {
		payload := map[string]string{}
		if err := json.Unmarshal([]byte(db2.JobResults.Get(task).Payload), &payload); err != nil {
			t.Fatal(err)
		}
		payload[requestStopMarkerKey] = "true"
		b, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		db2.JobsUpdatePayloadRuntimeOnly(task, string(b))
		db2.markReseedStoppedLinks([]string{""}, "reseed requested from "+m.Dest)
	}
	if err := os.Remove(m.Dest); err != nil {
		t.Fatal(err)
	}
	if err := db2.ProcessReseedLogical(task); err == nil || !strings.Contains(err.Error(), "gone") {
		t.Fatalf("the job must refuse the artifact that is gone: %v", err)
	}
	if r, _ := db2.reseedRefusal.Load().(reseedRefusal); r.desc == "" || r.physical || !r.atJob {
		t.Fatalf("the job's logical refusal must be stored: %+v", r)
	}
	return cluster, db1, db2
}

func refusalText(s *ServerMonitor) string {
	r, _ := s.reseedRefusal.Load().(reseedRefusal)
	return r.desc
}

// A request that did not stop or reset the link (mydumper, mysqldump with two or more channels): its job's refusal
// must be published as WARN0392, with no WARN0252 record to hold it, tick after tick. It used to be
// dropped on the first tick, which no one could see.
func TestLogicalJobRefusalWithoutStoppedLinkStaysVisible(t *testing.T) {
	cluster, _, db2 := logicalJobRefusedFixture(t, false)
	if n := len(db2.reseedStoppedLinkList()); n != 0 {
		t.Fatalf("the fixture is a request that stopped nothing: %d WARN0252 record(s)", n)
	}
	for i := 0; i < 3; i++ {
		if !warn0392OnTick(cluster, db2) {
			t.Fatalf("tick %d: the job's refusal is not published", i)
		}
	}
}

// What the text says of the request: it did not stop or reset the link, and it does not claim a stop,
// WARN0252 or that a link stays stopped.
func TestLogicalJobRefusalWithoutStoppedLinkTextDoesNotClaimAStop(t *testing.T) {
	_, _, db2 := logicalJobRefusedFixture(t, false)
	text := refusalText(db2)
	if !strings.Contains(text, "The restore did not start") || !strings.Contains(text, "did not stop or reset replication") {
		t.Fatalf("the text must say the request did not stop replication: %q", text)
	}
	for _, claim := range []string{"was stopped when the reseed was requested", "stays stopped", "WARN0252"} {
		if strings.Contains(text, claim) {
			t.Fatalf("the text claims %q of a request that stopped nothing: %q", claim, text)
		}
	}
}

// A WARN0252 record left by another operation is not this request's: it neither changes the text
// nor decides the refusal's life. The refusal stays when that link runs again.
func TestLogicalJobRefusalWithoutStoppedLinkIgnoresAnOlderRecord(t *testing.T) {
	cluster, _, db2, m, task := chosenLogicalJobFixture(t)
	// an earlier reseed that failed left the managed channel stopped and recorded
	db2.markReseedStoppedLinks([]string{""}, "restore of /an/older/backup")
	if err := os.Remove(m.Dest); err != nil {
		t.Fatal(err)
	}
	if err := db2.ProcessReseedLogical(task); err == nil {
		t.Fatal("the job must refuse")
	}
	text := refusalText(db2)
	if strings.Contains(text, "attempted to stop") || strings.Contains(text, "WARN0252") || strings.Contains(text, "stays stopped") {
		t.Fatalf("the older record is attributed to this request: %q", text)
	}
	if !warn0392OnTick(cluster, db2) {
		t.Fatal("the refusal must be published")
	}
	// the older link runs again: that says nothing of this refusal
	db2.clearLinkChange("")
	if !warn0392OnTick(cluster, db2) {
		t.Fatal("the refusal of a request that stopped nothing must not end with another operation's record")
	}
}

// The established lifetime, kept: the refusal of a request that attempted the stop (WARN0252 recorded)
// is published while a record is left, and ends when it is gone (the link seen running, or removed).
// The text says what the request attempted and nothing it cannot know: not that the link is stopped.
func TestLogicalJobRefusalWithStoppedLinkKeepsItsLifecycle(t *testing.T) {
	cluster, _, db2 := logicalJobRefusedFixture(t, true)
	if n := len(db2.reseedStoppedLinkList()); n != 1 {
		t.Fatalf("the request's record must be there: %d", n)
	}
	assertAttemptedStopText(t, refusalText(db2))
	for i := 0; i < 3; i++ {
		if !warn0392OnTick(cluster, db2) {
			t.Fatalf("tick %d: the refusal must stay while its link is stopped", i)
		}
	}
	// a servable backup elsewhere (WARN0111 closed) does not start the link, nor close the refusal
	db2.clearUnactedRefusals()
	if !warn0392OnTick(cluster, db2) {
		t.Fatal("a servable backup does not close the refusal of a stopped link")
	}
	db2.clearLinkChange("") // the link was seen running (or is gone): the record is dropped
	if warn0392OnTick(cluster, db2) {
		t.Fatal("no record is left: the refusal that it tracked is over")
	}
	if r, _ := db2.reseedRefusal.Load().(reseedRefusal); r.desc != "" {
		t.Fatal("the stored refusal must be dropped with it")
	}
}

// How the refusal of a request that stopped nothing ends: the physical rule, not the WARN0252 list and
// not the cluster's verdict: a logical request that passes the check, a change of primary, no primary.
// Nothing else is looked at, so it can be stale: an operator action, a changed link or a new backup is
// not evidence that the refused request would pass now.
func TestLogicalJobRefusalWithoutStoppedLinkLifetime(t *testing.T) {
	cluster, _, db2 := logicalJobRefusedFixture(t, false)

	db2.clearUnactedRefusals() // WARN0111 closed: does not evaluate what the job refused
	if !warn0392OnTick(cluster, db2) {
		t.Fatal("a servable backup elsewhere must not close it")
	}
	db2.clearReseedRefusal(true) // a physical request passing is the other kind
	if !warn0392OnTick(cluster, db2) {
		t.Fatal("a physical request passing must not close it")
	}
	db2.recordLinkChange("", linkOpStop, "operator") // an unrelated change of the link, recorded or cleared
	db2.clearLinkChange("")
	if !warn0392OnTick(cluster, db2) {
		t.Fatal("documented: a changed link is not looked at, the refusal stays")
	}
	db2.clearReseedRefusal(false) // a logical request that passed the check and took the reseed state
	if warn0392OnTick(cluster, db2) {
		t.Fatal("a logical request that passed must close it")
	}

	// the other two ends
	_, _, db2 = logicalJobRefusedFixture(t, false)
	cluster = db2.ClusterGroup
	cluster.master = db2
	if warn0392OnTick(cluster, db2) {
		t.Fatal("the primary changed: the refusal was for the previous one")
	}
	_, _, db2 = logicalJobRefusedFixture(t, false)
	cluster = db2.ClusterGroup
	cluster.master = nil
	if warn0392OnTick(cluster, db2) {
		t.Fatal("no primary: the refusal is over")
	}
}

// assertAttemptedStopText: the text of a refusal whose request attempted the stop. It states the attempt
// and that the state of the link is not established; it does not claim a successful stop or a link that
// stays stopped.
func assertAttemptedStopText(t *testing.T, text string) {
	t.Helper()
	for _, want := range []string{"The restore did not start", "attempted to stop and reset replication", "WARN0252", "a failed statement is only logged", "may be stopped, running or absent", "does not start it again"} {
		if !strings.Contains(text, want) {
			t.Fatalf("the text lacks %q: %q", want, text)
		}
	}
	for _, claim := range []string{"was stopped", "stays stopped", "stopped when the reseed was requested", "did not stop or reset"} {
		if strings.Contains(text, claim) {
			t.Fatalf("the text claims %q: %q", claim, text)
		}
	}
}

// The refusals the correction must not touch. Physical job refusals: TestPhysicalJobRefusal*,
// TestJobRefusalLifecycleOtherKindsUnchanged. Here, the request-time refusals: on the replica's own
// transactions (target-specific) and on retention, with no stopped link and none needed.
func TestRequestTimeRefusalLifetimesUnchanged(t *testing.T) {
	cluster, db1, db2 := newReseedCoverageCluster(t)

	db2.setTargetReseedRefusal(db1, "its own transactions", reseedRefusedBeforeEffect)
	for i := 0; i < 3; i++ {
		if !warn0392OnTick(cluster, db2) {
			t.Fatalf("tick %d: a request-time refusal does not depend on the WARN0252 list", i)
		}
	}
	db2.clearUnactedRefusals()
	if !warn0392OnTick(cluster, db2) {
		t.Fatal("the target-specific refusal is not closed by the cluster's verdict")
	}
	db2.clearReseedRefusal(true)
	if !warn0392OnTick(cluster, db2) {
		t.Fatal("nor by a physical request")
	}
	db2.clearReseedRefusal(false)
	if warn0392OnTick(cluster, db2) {
		t.Fatal("a logical request that passes closes it")
	}

	db2.setReseedRefusal(false, db1, "retention", reseedRefusedBeforeEffect)
	if !warn0392OnTick(cluster, db2) {
		t.Fatal("a request-time retention refusal is published")
	}
	db2.clearUnactedRefusals()
	if warn0392OnTick(cluster, db2) {
		t.Fatal("a request-time retention refusal is closed by a servable backup, as before")
	}
}
