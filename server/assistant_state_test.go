// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/signal18/replication-manager/cluster"
	assistantwire "github.com/signal18/replication-manager/cluster/assistantplugin/wire"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/state"
)

// TestAssistantIsClusterState: every phrasing of a question about one cluster's state, English and
// French, keywords misspelt; never a how-to, nor what a word or a code means, nor a request to open
// a cluster.
func TestAssistantIsClusterState(t *testing.T) {
	for _, q := range []string{"quel est le status de dev4", "Quel est le statut de dev4 ?", "status of dev4", "What's the state of dev4?",
		"how is dev4?", "How's my cluster doing?", "comment va dev4", "Comment va mon cluster ?", "what's wrong with dev4",
		"qu'est-ce qui ne va pas sur dev4", "Qu’est-ce qui ne va pas sur dev4 ?", "état de dev4", "santé de mon cluster", "health of dev4",
		"is dev4 ok?", "statsu de dev4", "helth of dev4", "quel est le status", "dev4 status", "pourquoi dev3 est en échec ?",
		"why is dev3 down?", "Pourquoi mon cluster est en panne ?"} {
		if !assistantIsClusterState(q) {
			t.Errorf("%q is a question about a cluster's state", q)
		}
	}
	for _, q := range []string{"enter dev4", "open dev4", "va sur dev4", "ouvre dev4", "How do I check the status of my cluster?",
		"What does the state Suspect mean?", "What does WARN0084 mean?", "Why is my replica in error 1236?", "create an app in dev4",
		"Comment configurer la rétention des sauvegardes ?", "How is the failover elected when two replicas have the same delay?"} {
		if assistantIsClusterState(q) {
			t.Errorf("%q is not a question about a cluster's state", q)
		}
	}
}

// TestAssistantStateOrNavigation tells information from action: a question about a cluster's state
// is answered with its facts (the cluster's page only suggested under them), a request to open a
// cluster opens it at once.
func TestAssistantStateOrNavigation(t *testing.T) {
	repman, cl, carl := formsManager(t)
	// as the handlers ask: from a cluster's page (selected), else without one, the cluster the
	// question names resolved first
	ask := func(q string, selected *cluster.Cluster) assistantwire.Answer {
		t.Helper()
		var a assistantwire.Answer
		ok := false
		if selected != nil {
			a, ok, _ = repman.assistantProgramAnswer(carl, "carl", q, selected, nil, false)
		} else {
			visible := repman.assistantVisibleClusters(carl)
			target, _ := assistantResolveCluster(q, visible)
			a, ok, _ = repman.assistantProgramAnswer(carl, "carl", q, target, visible, true)
		}
		if !ok {
			t.Fatalf("%q: no program answer", q)
		}
		return a
	}
	for _, q := range []string{"enter c1", "open c1", "va sur c1", "ouvre c1", "ouvre le cluster c1", "open the cluster c1", "show me c1"} {
		a := ask(q, nil)
		if a.Text != "Opening c1." || len(a.Actions) != 1 || a.Actions[0].Name != assistantwire.FlowOpenCluster || !a.Actions[0].Auto {
			t.Errorf("%q opens c1 at once: %+v", q, a)
		}
	}
	for _, q := range []string{"quel est le status de c1", "status of c1", "how is c1?", "comment va c1", "what's wrong with c1",
		"qu'est-ce qui ne va pas sur c1", "état de c1", "health of c1", "statsu de c1"} {
		a := ask(q, nil)
		if !strings.HasPrefix(a.Text, "c1: ") || !strings.Contains(a.Text, "No open error or warning.") || len(a.Actions) != 1 ||
			a.Actions[0].Name != assistantwire.FlowOpenCluster || a.Actions[0].Auto {
			t.Errorf("%q is answered with the facts of c1, its page only suggested: %+v", q, a)
		}
	}
	// a selected cluster, no name in the question: that cluster
	if a := ask("quel est le status", cl); !strings.HasPrefix(a.Text, "c1: ") {
		t.Errorf("the selected cluster: %s", a.Text)
	}
	// a name that is no cluster of the user's: said, never read as another cluster, even the only one
	// or the selected one
	for _, sel := range []*cluster.Cluster{nil, cl} {
		if a := ask("pourquoi dev3 est en échec ?", sel); !strings.HasPrefix(a.Text, "No cluster of yours on this instance is named dev3.\n") {
			t.Errorf("an unknown cluster (selected %v): %s", sel != nil, a.Text)
		}
	}
	// a server's name is no unknown cluster
	cl.Servers = append(cl.Servers, &cluster.ServerMonitor{URL: "db3.c1.svc:3306", Host: "db3.c1.svc", State: "Failed"})
	if a := ask("why is db3 down?", cl); !strings.HasPrefix(a.Text, "c1: ") {
		t.Errorf("a server of the cluster: %s", a.Text)
	}
}

// fakeLink is a replication into a server, as the monitor last read it: the verbs the state answer
// reads only.
type fakeLink struct {
	cluster.Replication
	manifest cluster.ReplicationManifest
	name     string
	source   *cluster.Cluster
	from     cluster.Endpoint
	row      dbhelper.SlaveStatus
}

func (l fakeLink) Plugin() cluster.ReplicationManifest { return l.manifest }
func (l fakeLink) Name() string                        { return l.name }
func (l fakeLink) SourceCluster() *cluster.Cluster     { return l.source }
func (l fakeLink) SourceServer() cluster.Endpoint      { return l.from }
func (l fakeLink) Row() dbhelper.SlaveStatus           { return l.row }

func yes(s string) sql.NullString { return sql.NullString{String: s, Valid: true} }

// TestAssistantClusterStateAnswer: the facts of a cluster's state: its servers with their role and
// state, each replication into them (a native channel running with its delay, a CDC feed in error
// with its error quoted), the open states with their messages verbatim, errors first, the last
// switchover.
func TestAssistantClusterStateAnswer(t *testing.T) {
	_, cl, _ := formsManager(t)
	parent := &cluster.Cluster{Name: "dev3"}
	native := fakeLink{manifest: cluster.ReplicationManifest{Name: "repl-mariadb-mariadb-native", Type: "native"},
		from: cluster.Endpoint{Host: "db1", Port: "3306"},
		row:  dbhelper.SlaveStatus{SlaveIORunning: yes("Yes"), SlaveSQLRunning: yes("Yes"), SecondsBehindMaster: sql.NullInt64{Int64: 2, Valid: true}}}
	cdc := fakeLink{manifest: cluster.ReplicationManifest{Name: "repl-mariadb-mariadb-cdc", Type: "cdc", Label: "MariaDB CDC"}, name: "orders",
		source: parent, from: cluster.Endpoint{Host: "db9", Port: "3306"},
		row: dbhelper.SlaveStatus{SlaveIORunning: yes("Yes"), SlaveSQLRunning: yes("No"), LastSQLErrno: yes("1062"),
			LastSQLError: yes("Duplicate entry '7' for key 'PRIMARY'")}}
	// a feed from a cluster of another instance: its end has no port
	peer := fakeLink{manifest: cdc.manifest, name: "feed", from: cluster.Endpoint{Host: "peer/dev3-tpcc"},
		row: dbhelper.SlaveStatus{SlaveIORunning: yes("Yes"), SlaveSQLRunning: yes("Yes"), SecondsBehindMaster: sql.NullInt64{Int64: 0, Valid: true}}}
	cl.Servers = append(cl.Servers, &cluster.ServerMonitor{URL: "db1:3306", State: "Master", Replications: cluster.ReplicationList{peer}},
		&cluster.ServerMonitor{URL: "db2:3306", State: "Slave", Replications: cluster.ReplicationList{native, cdc}})
	sm := new(state.StateMachine)
	sm.Init()
	sm.AddState("WARN0084", state.State{ErrType: "WARNING", ErrDesc: "Variable diff: a message kept as it is", ErrFrom: "TOPO"})
	sm.AddState("ERR00042", state.State{ErrType: "ERROR", ErrDesc: "Skip slave in election db2:3306 SQL Thread is stopped", ErrFrom: "TOPO"})
	sm.AddState("WARN0314", state.State{ErrType: "WARNING", ErrDesc: "log-plugin is disabled", ErrFrom: "TOPO"})
	sm.AddState("WARN0084@db2", state.State{ErrType: "WARNING", ErrDesc: "Variables differ between leader and replicas:\nVariable | Server\n---\nA | db1\n", ErrFrom: "TOPO"})
	cl.StateMachine = sm
	// the same state held by two domains' machines: said once
	wl := new(state.StateMachine)
	wl.Init()
	wl.AddState("WARN0314", state.State{ErrType: "WARNING", ErrDesc: "log-plugin is disabled", ErrFrom: "TOPO"})
	cl.WorkloadStateMachine = wl
	cl.FailoverHistory = append(cl.FailoverHistory, &cluster.Crash{URL: "db2:3306", ElectedMasterURL: "db1:3306", Switchover: true,
		UnixTimestamp: time.Date(2026, 12, 10, 14, 2, 0, 0, time.UTC).Unix()})
	a := assistantClusterStateAnswer(cl)
	for _, want := range []string{
		"c1: ",
		"\n- db1:3306: Master; MariaDB CDC feed from peer/dev3-tpcc: running, 0 s behind",
		"\n- db2:3306: Slave; replication from db1:3306: running, 2 s behind; MariaDB CDC orders from dev3 db9:3306: IO thread Yes, SQL thread No, SQL error 1062 \"Duplicate entry '7' for key 'PRIMARY'\"",
		"\nOpen states (1 error, 3 warnings):\n- ERROR ERR00042: Skip slave in election db2:3306 SQL Thread is stopped\n- WARNING WARN0084: Variable diff: a message kept as it is",
		"\n- WARNING WARN0084 on db2: Variables differ between leader and replicas: (3 more lines on the cluster's page)",
		"\nLast switchover: 2026-12-10 14:02 UTC, from db2:3306 to db1:3306.",
	} {
		if !strings.Contains(a.Text, want) {
			t.Errorf("missing %q in\n%s", want, a.Text)
		}
	}
	if n := strings.Count(a.Text, "WARN0314"); n != 1 {
		t.Errorf("a state held by two machines is said once, got %d", n)
	}
	if len(a.Actions) != 1 || a.Actions[0].Name != assistantwire.FlowOpenCluster || a.Actions[0].Auto {
		t.Errorf("the cluster's page, suggested: %+v", a.Actions)
	}
}

// TestAssistantResolveClusterTypo: a cluster's name with one typo, when only one name is that close.
func TestAssistantResolveClusterTypo(t *testing.T) {
	visible := namedClusters("dev4", "dev4-tpcc", "prod")
	for q, want := range map[string]string{"quel est le status de dve4": "dev4", "status of dev4-tpcx": "dev4-tpcc", "open prdo": "prod"} {
		if got, _ := assistantResolveCluster(q, visible); got == nil || got.Name != want {
			t.Errorf("%q: got %v, want %s", q, got, want)
		}
	}
	if got, _ := assistantResolveCluster("status of dev5", namedClusters("dev4", "dev6")); got != nil {
		t.Errorf("two names one typo away: none, got %s", got.Name)
	}
	// a different digit is another cluster, never a typo (the live confusion: dev3 read as dev4)
	if got, _ := assistantResolveCluster("pourquoi dev3 est en échec ?", namedClusters("dev4", "dev4-dwh", "dev4-tpcc")); got != nil {
		t.Errorf("dev3 is not dev4: got %s", got.Name)
	}
}
