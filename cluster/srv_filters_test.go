// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"strings"
	"testing"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/monitors/rdbms"
	"github.com/signal18/replication-manager/utils/state"
	"github.com/signal18/replication-manager/utils/version"
)

// A replica whose binlog filters differ from the master's: named on the server, and, the check on,
// a state saying it is not a failover candidate; the check off: named, no state.
func TestCheckFilters(t *testing.T) {
	cl := &Cluster{Name: "c", Conf: &config.Config{CheckBinFilter: true, CheckReplFilter: true}, StateMachine: &state.StateMachine{}}
	cl.StateMachine.Init()
	m := &ServerMonitor{Observation: rdbms.Observation{DBVersion: &version.Version{Flavor: "MariaDB"}}, URL: "db1:3306", ClusterGroup: cl}
	s := &ServerMonitor{Observation: rdbms.Observation{DBVersion: &version.Version{Flavor: "MariaDB"}}, URL: "db2:3306", ClusterGroup: cl, IsSlave: true}
	m.MasterStatus.Binlog_Do_DB, s.MasterStatus.Binlog_Do_DB = "app", ""
	m.Variables, s.Variables = config.NewStringsMap(), config.NewStringsMap()
	cl.master = m
	s.checkFilters()
	if !strings.Contains(s.FiltersDiffer, "binlog filters") || !cl.StateMachine.CurState.Search(state.BuildStateKey("WARN0374", s.URL)) {
		t.Fatalf("differ %q", s.FiltersDiffer)
	}
	cl.StateMachine.Init()
	cl.Conf.CheckBinFilter = false
	s.checkFilters()
	if s.FiltersDiffer == "" || cl.StateMachine.CurState.Search(state.BuildStateKey("WARN0374", s.URL)) {
		t.Fatal("the check off: named, no state")
	}
}
