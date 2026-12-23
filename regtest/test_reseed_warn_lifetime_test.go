// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package regtest

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/utils/state"
)

// testReseedWarnLifetimeAfterFailover runs by name only, like testReseedCoverageAfterFailover.
func TestReseedWarnLifetimeAfterFailoverIsNamedOnly(t *testing.T) {
	const name, fn = "testReseedWarnLifetimeAfterFailover", "TestReseedWarnLifetimeAfterFailover"
	server, err := os.ReadFile("../server/regtest.go")
	if err != nil {
		t.Fatal(err)
	}
	list, err := os.ReadFile("regtest.go")
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(new(RegTest).GetTests(), name) {
		t.Errorf("%s must be named-only, GetTests (what ALL runs) returns it", name)
	}
	if _, ok := testTargets[name]; ok {
		t.Errorf("%s must not be in testTargets: a named-only test checks its own applicability", name)
	}
	if !strings.Contains(string(server), `test.Name == "`+name+`"`) || !strings.Contains(string(server), "regtest."+fn+"(cl, test.ConfigFile, &test)") {
		t.Errorf("server/regtest.go does not dispatch %s", name)
	}
	if !strings.Contains(string(list), "tests/actions/run/"+name) {
		t.Errorf("regtest.go does not describe %s as run by name", name)
	}
}

// The WARN0392 of a replica is read for that replica: the state is keyed by the server's URL, and the
// prefix match of IsInStateList answers for any server.
func TestReseedRefusalOfIsPerServer(t *testing.T) {
	sm := new(state.StateMachine)
	sm.Init()
	db1, db2 := &cluster.ServerMonitor{URL: "db1:3306"}, &cluster.ServerMonitor{URL: "db2:3306"}
	r := &reseedCoverageRun{cl: &cluster.Cluster{StateMachine: sm}}

	sm.AddState("WARN0392", state.State{ServerUrl: db2.URL, ErrDesc: "Reseed of db2:3306 refused: authored by the replica itself. Nothing was stopped, restored or changed."})
	sm.ClearState() // the state of the tick that completed is the one that is read
	if present, desc := r.reseedRefusalOf(db2); !present || !strings.Contains(desc, "db2:3306") || !strings.Contains(desc, "authored by the replica itself") {
		t.Errorf("db2 must hold its WARN0392 with its text: %v %q", present, desc)
	}
	if present, _ := r.reseedRefusalOf(db1); present {
		t.Error("db1 holds no WARN0392: the one of db2 is not db1's")
	}
	if !sm.IsInStateList("WARN0392") {
		t.Error("IsInStateList matches the prefix for any server, which is why the lifetime test does not use it")
	}
	if got := r.reseedRefusalHolders(db1); len(got) != 1 || got[0] != db2.URL {
		t.Errorf("holders other than db1: %v", got)
	}
	if got := r.reseedRefusalHolders(db2); len(got) != 0 {
		t.Errorf("no holder other than db2: %v", got)
	}
	sm.ClearState() // a tick that did not raise it again
	if present, _ := r.reseedRefusalOf(db2); present {
		t.Error("the warning is closed when the completed tick does not hold it")
	}
}
