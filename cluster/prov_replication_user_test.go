// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"errors"
	"io"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/s18log"
	"github.com/signal18/replication-manager/utils/state"
	"github.com/sirupsen/logrus"
)

// #2360: the replication user is created only when it is a user of its own and the switch is on.
// The server below has no cluster: touching it would panic, so each case proves no server was
// connected to.
func TestCreateReplicationUserSkips(t *testing.T) {
	cases := []struct {
		name string
		on   bool
		db   string
		rpl  string
	}{
		{"switch off", false, "root:pw", "repl:pw"},
		{"replication runs as the database user", true, "root:pw", "root:pw"},
		{"no replication credential", true, "root:pw", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cl := &Cluster{Conf: &config.Config{ProvDBCreateReplicationUser: c.on}}
			cl.Conf.Secrets = config.NewSecrets(map[string]config.Secret{
				"db-servers-credential":  {Value: c.db},
				"replication-credential": {Value: c.rpl},
			})
			cl.Servers = []*ServerMonitor{{}}
			cl.createReplicationUser(cl.Servers)
		})
	}
}

// #2360, seen on a dev instance: a server whose name does not resolve yet right after the
// provision is tried again until it answers; one that never answers gets a last attempt told so
// (its warning) and is returned; a final error is not retried.
func TestCreateReplicationUserOnRetries(t *testing.T) {
	late, never, refused, ok := &ServerMonitor{URL: "late"}, &ServerMonitor{URL: "never"}, &ServerMonitor{URL: "refused"}, &ServerMonitor{URL: "ok"}
	calls := map[string]int{}
	lastSeen := map[string]bool{}
	left := createReplicationUserOn([]*ServerMonitor{late, nil, never, refused, ok}, func(s *ServerMonitor, last bool) bool {
		calls[s.URL]++
		if last {
			lastSeen[s.URL] = true
		}
		switch s.URL {
		case "late":
			return calls[s.URL] < 3 // answers at the third attempt
		case "never":
			return true
		default: // "refused": a final error; "ok": created
			return false
		}
	}, 200*time.Millisecond, 20*time.Millisecond)

	if len(left) != 1 || left[0] != never {
		t.Fatalf("left = %v, want only the server that never answered", left)
	}
	if calls["late"] != 3 {
		t.Fatalf("late server tried %d times, want 3", calls["late"])
	}
	if calls["refused"] != 1 || calls["ok"] != 1 {
		t.Fatalf("a final result was retried: refused %d, ok %d", calls["refused"], calls["ok"])
	}
	if !lastSeen["never"] {
		t.Fatal("the unreachable server's last attempt was not told it was the last")
	}
	if lastSeen["late"] {
		t.Fatal("the late server was told last while time remained")
	}
}

// replicationUserTestCluster is a cluster of two servers whose replication user is not the
// database user, with the replication user step on and a budget of one attempt.
func replicationUserTestCluster(t *testing.T) (*Cluster, []*ServerMonitor) {
	t.Helper()
	logger := logrus.New()
	logger.SetOutput(io.Discard)
	cl := &Cluster{
		Name:         "rpl",
		Conf:         &config.Config{ProvDBCreateReplicationUser: true, MonitoringTicker: 1, MonitorWaitRetry: 1},
		StateMachine: &state.StateMachine{},
		Logrus:       logger,
	}
	cl.StateMachine.Init()
	cl.SqlErrorLog, cl.SqlGeneralLog = logger, logger
	cl.SQLErrorLog, cl.SQLGeneralLog = s18log.NewHttpLog(20), s18log.NewHttpLog(20)
	cl.Conf.Secrets = config.NewSecrets(map[string]config.Secret{
		"db-servers-credential":  {Value: "root:rootpw"},
		"replication-credential": {Value: "repl:replsecret"},
	})
	var servers []*ServerMonitor
	for _, h := range []string{"db1", "db2"} {
		// as newServerMonitor leaves a server it has not read yet: IsMaxscale until its first
		// successful read (never sent a command before it is discovered)
		servers = append(servers, &ServerMonitor{URL: h + ":3306", Host: h, Port: "3306", ClusterGroup: cl, IsMaxscale: true})
	}
	cl.Servers = servers
	return cl, servers
}

// expectReplicationUser sets the statements of dbhelper.CreateReplicationUser on a MariaDB
// 10.11 server; grantErr, when set, is the answer to the GRANT.
func expectReplicationUser(mock sqlmock.Sqlmock, grantErr error) {
	mock.ExpectQuery(regexp.QuoteMeta("SELECT version()")).WillReturnRows(sqlmock.NewRows([]string{"version()"}).AddRow("10.11.6-MariaDB-log"))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT @@version_comment")).WillReturnRows(sqlmock.NewRows([]string{"@@version_comment"}).AddRow("mariadb.org binary distribution"))
	mock.ExpectExec(regexp.QuoteMeta("SET SESSION sql_log_bin=0")).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta("CREATE USER IF NOT EXISTS `repl`@`%` IDENTIFIED BY")).WillReturnResult(sqlmock.NewResult(0, 0))
	grant := mock.ExpectExec(regexp.QuoteMeta("GRANT REPLICATION SLAVE ON *.* TO `repl`@`%`"))
	if grantErr != nil {
		grant.WillReturnError(grantErr)
	} else {
		grant.WillReturnResult(sqlmock.NewResult(0, 0))
	}
	mock.ExpectExec(regexp.QuoteMeta("SET SESSION sql_log_bin=1")).WillReturnResult(sqlmock.NewResult(0, 0))
}

// mockReplicationUserDB gives each server a sqlmock of its own as the connection the
// replication user is created on, and restores the real opener at the end of the test.
func mockReplicationUserDB(t *testing.T, dbs map[*ServerMonitor]*sqlx.DB) {
	t.Helper()
	saved := newReplicationUserDB
	t.Cleanup(func() { newReplicationUserDB = saved })
	newReplicationUserDB = func(s *ServerMonitor) (*sqlx.DB, error) {
		db, ok := dbs[s]
		if !ok {
			t.Fatalf("connection to %s, which the provisioning did not bring up", s.URL)
		}
		return db, nil
	}
}

// openReplicationUserStates are the WARN0390 states of the tick in progress.
func openReplicationUserStates(cl *Cluster) []state.State {
	var out []state.State
	for _, st := range cl.StateMachine.GetOpenStates() {
		if st.ErrKey == ErrReplicationUserNotCreated {
			out = append(out, st)
		}
	}
	return out
}

func newMockDB(t *testing.T) (*sqlx.DB, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	return sqlx.NewDb(db, "mysql"), mock
}

// #2627, #2628: right after a provisioning the servers are not read yet (IsMaxscale, the
// failover state of the provisioning stops the monitor): the replication user is created on
// every server the provisioning brought up all the same, on a connection to each, outside the
// binary log, the replication grant only.
func TestCreateReplicationUserOnServersNotYetDiscovered(t *testing.T) {
	cl, servers := replicationUserTestCluster(t)
	mocks := map[*ServerMonitor]sqlmock.Sqlmock{}
	dbs := map[*ServerMonitor]*sqlx.DB{}
	for _, s := range servers {
		db, mock := newMockDB(t)
		expectReplicationUser(mock, nil)
		mocks[s], dbs[s] = mock, db
	}
	mockReplicationUserDB(t, dbs)

	cl.afterDatabasesProvisioned(servers)

	for s, mock := range mocks {
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("%s: %v", s.URL, err)
		}
		if !s.IsMaxscale {
			t.Fatalf("%s: the step changed the discovery flag", s.URL)
		}
		s.checkReplicationUserErr()
	}
	if st := openReplicationUserStates(cl); len(st) > 0 {
		t.Fatalf("WARN0390 open although the user was created everywhere: %v", st)
	}
}

// A server where the account cannot be created keeps WARN0390, naming it and the reason, never
// the password; the other server is not affected. A later provisioning that creates it, or the
// monitor seeing the account, clears it.
func TestCreateReplicationUserFailureIsAServerState(t *testing.T) {
	cl, servers := replicationUserTestCluster(t)
	db1, db2 := servers[0], servers[1]
	dbs := map[*ServerMonitor]*sqlx.DB{}
	mocks := map[*ServerMonitor]sqlmock.Sqlmock{}
	d1, m1 := newMockDB(t)
	expectReplicationUser(m1, nil)
	d2, m2 := newMockDB(t)
	expectReplicationUser(m2, errors.New("Error 1044: Access denied for user 'root'@'%' (GRANT OPTION)"))
	dbs[db1], dbs[db2] = d1, d2
	mocks[db1], mocks[db2] = m1, m2
	mockReplicationUserDB(t, dbs)

	cl.createReplicationUser(servers)

	for s, mock := range mocks {
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("%s: %v", s.URL, err)
		}
	}
	for _, s := range servers {
		s.checkReplicationUserErr()
	}
	open := openReplicationUserStates(cl)
	if len(open) != 1 || open[0].ServerUrl != db2.URL {
		t.Fatalf("WARN0390 = %v, want one, on %s", open, db2.URL)
	}
	found := open[0]
	if !strings.Contains(found.ErrDesc, db2.URL) || !strings.Contains(found.ErrDesc, "1044") || strings.Contains(found.ErrDesc, "replsecret") {
		t.Fatalf("WARN0390 = %q: want the server, the reason, no password", found.ErrDesc)
	}

	// the monitor sees the account with its grant (CheckPrivileges): the state goes
	db2.setReplicationUserErr("")
	cl.StateMachine.ClearState()
	db2.checkReplicationUserErr()
	if st := openReplicationUserStates(cl); len(st) > 0 {
		t.Fatalf("WARN0390 still open after it was cleared: %v", st)
	}
}

// A server that does not answer within the budget gets WARN0390 with the connection error.
func TestCreateReplicationUserUnreachable(t *testing.T) {
	cl, servers := replicationUserTestCluster(t)
	saved := newReplicationUserDB
	t.Cleanup(func() { newReplicationUserDB = saved })
	newReplicationUserDB = func(s *ServerMonitor) (*sqlx.DB, error) {
		return nil, errors.New("dial tcp: lookup " + s.Host + ": no such host")
	}
	cl.createReplicationUser(servers[:1])
	servers[0].checkReplicationUserErr()
	if st := openReplicationUserStates(cl); len(st) != 1 || !strings.Contains(st[0].ErrDesc, "no such host") {
		t.Fatalf("WARN0390 = %v, want one with the connection error", st)
	}
}

// One server, or an active-passive cluster: no replication, so no replication user (the gate of
// the replication bootstrap), and no server is connected to.
func TestAfterDatabasesProvisionedGate(t *testing.T) {
	saved := newReplicationUserDB
	t.Cleanup(func() { newReplicationUserDB = saved })
	newReplicationUserDB = func(s *ServerMonitor) (*sqlx.DB, error) {
		t.Fatalf("connection to %s", s.URL)
		return nil, nil
	}
	cl, servers := replicationUserTestCluster(t)
	cl.Conf.ActivePassive = true
	cl.afterDatabasesProvisioned(servers)
	cl, servers = replicationUserTestCluster(t)
	cl.Servers = servers[:1]
	cl.afterDatabasesProvisioned(servers[:1])
}
