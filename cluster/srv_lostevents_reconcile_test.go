// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"database/sql"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/state"
)

// A failed rejoin is reconciled to "recovered" only once the node replicates from the elected
// master: a link that points at it but whose IO thread stopped on an error (the old master
// after a flashback whose position was refused) keeps the failed outcome and WARN0186.
func TestAssertRejoinResultStatesBrokenLinkNotRecovered(t *testing.T) {
	ns := func(v string) sql.NullString { return sql.NullString{String: v, Valid: true} }
	cl := &Cluster{Name: "t", StateMachine: new(state.StateMachine), Conf: &config.Config{}}
	cl.StateMachine.Init()
	master := &ServerMonitor{URL: "db2:3306", Host: "db2", Port: "3306", ServerID: 2, State: stateMaster, ClusterGroup: cl}
	old := &ServerMonitor{URL: "db3:3306", Host: "db3", Port: "3306", ServerID: 3, State: stateSlaveErr, IsSlave: true, ClusterGroup: cl}
	link := func(io string) ReplicationList {
		return nativeRows(dbhelper.SlaveStatus{ConnectionName: ns(""), MasterHost: ns("db2"), MasterPort: ns("3306"), MasterServerID: 2,
			SlaveIORunning: ns(io), SlaveSQLRunning: ns("Yes"), LastIOErrno: ns("1236")})
	}
	old.Replications = link("No")
	cl.Servers = []*ServerMonitor{master, old}
	cl.master = master
	cr := &Crash{URL: old.URL, ElectedMasterURL: master.URL, RejoinResult: RejoinResultNoMethod, RejoinResultTs: 1}
	cl.FailoverHistory = []*Crash{cr}

	cl.assertRejoinResultStates()
	if cr.RejoinResult != RejoinResultNoMethod {
		t.Fatalf("outcome %q: a broken link was reconciled as recovered", cr.RejoinResult)
	}
	if open := cl.StateMachine.GetOpenStates(); len(open) != 1 || open[0].ErrKey != "WARN0186" || open[0].ServerUrl != old.URL {
		t.Fatalf("WARN0186 not raised for the failed rejoin: %+v", cl.StateMachine.GetOpenStates())
	}
}

// A remembered former primary whose automatic restore the rejoin refused (restore-refused, #2579) keeps
// WARN0186 open, naming it and the result, at every tick while it is not a healthy replica of the elected
// master, whatever autoseed is: with autoseed off no other state names it (WARN0237 needs autoseed on).
// Once it replicates from the elected master the outcome is reconciled to recovered and WARN0186 closes
// at that tick, as for the other failed outcomes.
func TestRejoinRefusedOldMasterKeepsWarn0186UntilAttached(t *testing.T) {
	ns := func(v string) sql.NullString { return sql.NullString{String: v, Valid: true} }
	for _, autoseed := range []bool{false, true} {
		t.Run(map[bool]string{false: "autoseed-off", true: "autoseed-on"}[autoseed], func(t *testing.T) {
			c, former, _, _ := oldMasterRejoinFixture(t, 259201, 259200, []string{"replication_manager_schema", "app"})
			// as the monitor fills them: GetServerFromURL matches Host:Port
			former.Host, former.Port = "db2", "3306"
			c.Conf.Autoseed = autoseed
			c.Conf.AutorejoinMysqldump = true
			if err := former.rejoinMaster(); err != nil {
				t.Fatal(err)
			}
			if got, _ := historyResult(c, former.URL); got != RejoinResultRestoreRefused {
				t.Fatalf("result %q, want %q", got, RejoinResultRestoreRefused)
			}
			warn0186 := func(states []state.State) *state.State {
				for i := range states {
					if states[i].ErrKey == "WARN0186" && states[i].ServerUrl == former.URL {
						return &states[i]
					}
				}
				return nil
			}
			// refused: StandAlone, no replication channel, for as many ticks as it stays so
			for tick := 1; tick <= 3; tick++ {
				c.StateMachine.ClearState()
				c.assertRejoinResultStates()
				s := warn0186(c.StateMachine.GetOpenStates())
				if s == nil || !strings.Contains(s.ErrDesc, former.URL) || !strings.Contains(s.ErrDesc, RejoinResultRestoreRefused) {
					t.Fatalf("tick %d: WARN0186 naming %s and %s not open: %+v", tick, former.URL, RejoinResultRestoreRefused, c.StateMachine.GetOpenStates())
				}
			}
			// attached by an operator: a healthy replica of the elected master
			c.master.ServerID, former.ServerID = 1, 2
			former.State, former.IsSlave = stateSlave, true
			former.Replications = nativeRows(dbhelper.SlaveStatus{ConnectionName: ns(""), MasterHost: ns("db1"), MasterPort: ns("3306"), MasterServerID: 1,
				SlaveIORunning: ns("Yes"), SlaveSQLRunning: ns("Yes")})
			c.StateMachine.ClearState()
			c.assertRejoinResultStates()
			if s := warn0186(c.StateMachine.GetOpenStates()); s != nil {
				t.Fatalf("WARN0186 still raised once the node replicates from the elected master: %+v", *s)
			}
			if warn0186(c.StateMachine.GetResolvedStates()) == nil {
				t.Fatalf("WARN0186 not reported resolved: %+v", c.StateMachine.GetResolvedStates())
			}
			if got, _ := historyResult(c, former.URL); got != RejoinResultRecovered {
				t.Fatalf("outcome %q once attached, want %q", got, RejoinResultRecovered)
			}
		})
	}
}
