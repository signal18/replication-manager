// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"errors"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/state"
)

// An operator's stop acts on the server's own channel when it has it; a server with no channel is
// told so (never a silent 200); a failed action is kept as WARN0373 until it succeeds.
func TestOperatorLinks(t *testing.T) {
	cl := &Cluster{Name: "c", Conf: &config.Config{MasterConn: "bench"}, StateMachine: &state.StateMachine{}}
	cl.StateMachine.Init()
	sv := &ServerMonitor{URL: "db1:3306", ClusterGroup: cl}
	if _, err := sv.OperatorLinkAction(false); !errors.Is(err, ErrNoOperatorLink) {
		t.Fatalf("no channel: %v", err)
	}
	sv.Replications = ReplicationList{sv.newNativeReplication("bench", dbhelper.SlaveStatus{}), sv.newNativeReplication("other", dbhelper.SlaveStatus{})}
	if l := sv.OperatorLinks(); len(l) != 1 || l[0].Name() != "bench" {
		t.Fatalf("own channel: %v", l)
	}
	// no connection: the stop fails, the error comes back and stays a state
	names, err := sv.OperatorLinkAction(false)
	if err == nil || len(names) != 1 || names[0] != "bench" || !strings.Contains(err.Error(), "channel 'bench'") {
		t.Fatalf("failed stop: %v %v", names, err)
	}
	sv.checkLinkActionErrs()
	if !cl.StateMachine.CurState.Search(state.BuildStateKey("WARN0373", sv.URL)) {
		t.Fatal("WARN0373 not set")
	}
	sv.recordLinkActionErr("bench", "stop", nil)
	if len(sv.linkActionErrs.errs) != 0 {
		t.Fatal("a success clears the failure")
	}
}
