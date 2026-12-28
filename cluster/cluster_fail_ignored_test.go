// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"database/sql"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/monitors/rdbms"
	"github.com/signal18/replication-manager/utils/state"
	"github.com/signal18/replication-manager/utils/version"
)

// electionReplica is a replica of the parent's failed master, its received GTID at seq.
func electionReplica(t *testing.T, c *Cluster, host string, seq string, source string) *ServerMonitor {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	mock.MatchExpectationsInOrder(false)
	for i := 0; i < 10; i++ { // the electability check reads the variables (LOG_BIN)
		mock.ExpectQuery("global_variables").WillReturnRows(sqlmock.NewRows([]string{"variable_name", "value"}).AddRow("LOG_BIN", "ON"))
	}
	vars := config.NewStringsMap()
	vars.Set("LOG_BIN", "ON")
	sv := &ServerMonitor{Observation: rdbms.Observation{DBVersion: &version.Version{Flavor: "MariaDB", Major: 11, Minor: 4, Release: 5}, Variables: vars}, Host: host, Port: "3306", URL: host + ":3306", ClusterGroup: c, State: stateSlave,

		Conn: sqlx.NewDb(db, "sqlmock"), SourceClusterName: source, DelayStat: new(ServerDelayStat)}
	row := channel("", "db1.parent", "Yes", "Yes")
	row.MasterLogFile = sql.NullString{String: "mariadb-bin.000003", Valid: true}
	row.ReadMasterLogPos = sql.NullString{String: "1000", Valid: true}
	row.GtidIOPos = sql.NullString{String: "0-1-" + seq, Valid: true}
	sv.Replications = sv.replicationsOfRows(row)
	return sv
}

// A child's server added to the parent (ignored there, as every child's server is) and ahead of
// the parent's own replicas takes no part in the parent's election: the best own replica is
// elected. Before, the child set the highest position the own replicas were compared with, none
// of them reached it, and the failover found no candidate (ERR00032, dev3 2026-12-03).
func TestFailoverElectionSkipsIgnoredServerAhead(t *testing.T) {
	c := &Cluster{Name: "parent", StateMachine: new(state.StateMachine), Conf: &config.Config{FailMaxDelay: -1}}
	c.StateMachine.Init()
	master := &ServerMonitor{Host: "db1.parent", Port: "3306", URL: "db1.parent:3306", ClusterGroup: c, State: stateFailed, SourceClusterName: "parent"}
	behind := electionReplica(t, c, "db2.parent", "90", "parent")
	best := electionReplica(t, c, "db3.parent", "100", "parent")
	child := electionReplica(t, c, "db1.child", "250", "child") // the child's master, far ahead
	child.SetIgnored(true)
	c.master = master
	c.Servers = serverList{master, behind, best, child}

	for _, order := range [][]*ServerMonitor{{child, behind, best}, {behind, child, best}, {best, behind, child}} {
		c.slaves = order
		key := c.electFailoverCandidate(c.slaves, true)
		if key < 0 {
			t.Fatalf("order %v: no candidate, the ignored child decided the election", urls(order))
		}
		if got := c.slaves[key]; got != best {
			t.Fatalf("order %v: elected %s, want the best own replica %s", urls(order), got.URL, best.URL)
		}
	}

	// the user's ignore list works the same: an ignored own replica ahead is skipped too
	ignoredOwn := electionReplica(t, c, "db4.parent", "300", "parent")
	ignoredOwn.SetIgnored(true)
	c.slaves = []*ServerMonitor{ignoredOwn, behind, best, child}
	if key := c.electFailoverCandidate(c.slaves, true); key < 0 || c.slaves[key] != best {
		t.Fatalf("an ignored own replica ahead: elected %d, want %s", key, best.URL)
	}

	// with only ignored servers left, there is no candidate
	c.slaves = []*ServerMonitor{child, ignoredOwn}
	if key := c.electFailoverCandidate(c.slaves, true); key != -1 {
		t.Fatalf("only ignored servers: elected %s, want none", c.slaves[key].URL)
	}
}

func urls(l []*ServerMonitor) []string {
	out := make([]string, 0, len(l))
	for _, s := range l {
		out = append(out, s.URL)
	}
	return out
}
