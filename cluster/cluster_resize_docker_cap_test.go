// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"testing"

	"github.com/signal18/replication-manager/utils/state"
)

// Under a docker --memory cap (prov-db-docker-run-args-limit), the OpenSVC live memory resize is
// not applied: a pg_mem_limit on the om3 slice would not move that cap, and reporting it applied
// would grow the buffer pool inside the unchanged cap (OOM). It reports applied=false (the database
// memory is then not raised), schedules a restart and opens WARN0214, before any OpenSVC call.
func TestOpenSVCMemoryResizeUnderDockerCap(t *testing.T) {
	c, s, done := k8sResizeTestServer(t, "dockercap", "db1")
	defer done()
	c.Conf.ProvOrchestrator = "opensvc"
	c.Conf.ProvDBDockerRunArgsLimit = true
	c.Conf.ProvDBDynamicResource = true
	c.StateMachine = new(state.StateMachine)
	c.StateMachine.Init()
	for _, grow := range []bool{true, false} {
		applied, err := c.openSVC().ResizeMemory(c.openSVCDatabaseOf(s))
		if err != nil || applied {
			t.Fatalf("grow %v: applied %v err %v: the docker cap binds, nothing may be applied live", grow, applied, err)
		}
		if !s.HasRestartCookie() {
			t.Fatalf("grow %v: the new size must wait for a restart", grow)
		}
		s.DelRestartCookie()
	}
	if !c.StateMachine.CurState.Search("WARN0214") {
		t.Fatal("WARN0214 must say why the live resize cannot apply")
	}
}
