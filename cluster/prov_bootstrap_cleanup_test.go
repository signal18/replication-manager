package cluster

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
)

// The replication bootstrap's cleanup (BootstrapReplicationCleanup, #2453) on a MySQL, Percona and
// MariaDB server: every channel is stopped (STOP ALL SLAVES on MariaDB, STOP REPLICA with no
// channel on MySQL/Percona), then only the managed link is removed through ReplicationLink().Remove
// (RESET SLAVE [name] ALL on MariaDB, RESET REPLICA ALL FOR CHANNEL '<name>' on MySQL/Percona, the
// default channel's name being the empty string). An independent channel stays defined, stopped,
// and keeps its recorded link change. The statements checked are the ones a mock accepted, in the
// order received; every expectation is anchored, and trailing wildcards catch a statement nobody
// expected (the cleanup does not look at the error of the removal, so a refused or extra statement
// would otherwise pass unseen). They do not prove that a server accepts the statements.

// cleanupHits records the statements a mock accepted. sqlmock v1.4.1 asks the matcher twice for a
// statement it accepts when the expectations are unordered (to choose, then to confirm): each
// accepted statement is two hits.
type cleanupHits struct {
	mu   sync.Mutex
	hits []string
}

func (h *cleanupHits) matcher() sqlmock.QueryMatcher {
	return sqlmock.QueryMatcherFunc(func(expected, actual string) error {
		if ok, err := regexp.MatchString(expected, actual); err != nil || !ok {
			return fmt.Errorf("%q does not match %q", actual, expected)
		}
		h.mu.Lock()
		h.hits = append(h.hits, actual)
		h.mu.Unlock()
		return nil
	})
}

// accepted is every statement a mock accepted, once each, in the order received.
func (h *cleanupHits) accepted(t *testing.T) []string {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.hits)%2 != 0 {
		t.Fatalf("sqlmock asked the matcher %d times: not two per accepted statement", len(h.hits))
	}
	var out []string
	for i := 0; i < len(h.hits); i += 2 {
		if h.hits[i] != h.hits[i+1] {
			t.Fatalf("hits %d and %d differ: %q, %q", i, i+1, h.hits[i], h.hits[i+1])
		}
		out = append(out, h.hits[i])
	}
	return out
}

// controls is the accepted statements that are not reads: what the cleanup did to the server.
func (h *cleanupHits) controls(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, s := range h.accepted(t) {
		if u := strings.ToUpper(strings.TrimSpace(s)); !strings.HasPrefix(u, "SELECT") && !strings.HasPrefix(u, "SHOW") {
			out = append(out, s)
		}
	}
	return out
}

func rowsOf(col string, vals ...string) *sqlmock.Rows {
	r := sqlmock.NewRows([]string{col})
	for _, v := range vals {
		r.AddRow(v)
	}
	return r
}

type cleanupCase struct {
	name    string
	flavor  string   // the flavor the refresh must detect
	version string   // SELECT version()
	comment string   // SELECT @@version_comment
	managed string   // replication-source-name
	listed  []string // the channels the server lists
	want    []string // the statements of the cleanup, in order
	failOn  string   // a statement the mock refuses (an injected error)
	multi   bool     // multi-tier-slave: the cleanup removes no link
	removed bool     // the managed link is removed: its recorded link change goes with it
}

// cleanupServer is a server of the case whose connection records what it is sent, with the reads
// of one refresh and the expected statements registered, followed by wildcards for the unexpected.
func cleanupServer(t *testing.T, c cleanupCase) (*ServerMonitor, *cleanupHits) {
	t.Helper()
	srv, _ := gtidTestServer(t)
	hits := &cleanupHits{}
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(hits.matcher()))
	if err != nil {
		t.Fatal(err)
	}
	mock.MatchExpectationsInOrder(false)
	t.Cleanup(func() { db.Close() })
	srv.Conn = sqlx.NewDb(db, "mysql")
	cl := srv.ClusterGroup
	cl.Conf.MasterConn = c.managed
	cl.Conf.MultiTierSlave = c.multi
	srv.ReplicationSourceName = c.managed
	cl.Servers = []*ServerMonitor{srv}

	mock.ExpectQuery(`SELECT version\(\)`).WillReturnRows(rowsOf("version()", c.version))
	mock.ExpectQuery(`SELECT @@version_comment`).WillReturnRows(rowsOf("c", c.comment))
	// the variables, both reads: MariaDB takes its positions from them, a MySQL/Percona 5.7+ server
	// its GTID_EXECUTED, read twice (upper-cased and case-kept) as srv_gtid_executed_test.go does
	vars := func() *sqlmock.Rows {
		r := sqlmock.NewRows([]string{"variable_name", "value"})
		if c.flavor == "MariaDB" {
			return r.AddRow("GTID_BINLOG_POS", "0-1-5").AddRow("GTID_CURRENT_POS", "0-1-5").AddRow("GTID_SLAVE_POS", "").AddRow("GTID_DOMAIN_ID", "0")
		}
		return r.AddRow("SERVER_ID", "9").AddRow("SERVER_UUID", gtidUUIDA).AddRow("GTID_EXECUTED", gtidUUIDA+":1-5").AddRow("GTID_MODE", "ON")
	}
	if c.flavor == "MariaDB" {
		mock.ExpectQuery(`AS value FROM information_schema.global_variables`).WillReturnRows(vars())
		mock.ExpectQuery(`AS value FROM information_schema.global_variables`).WillReturnRows(vars())
	} else {
		mock.ExpectQuery(`UPPER\(CASE WHEN UPPER\(Variable_name\) = 'GTID_EXECUTED' THEN @@GLOBAL.gtid_executed`).WillReturnRows(vars())
		mock.ExpectQuery(`, CASE WHEN UPPER\(Variable_name\) = 'GTID_EXECUTED' THEN @@GLOBAL.gtid_executed`).WillReturnRows(vars())
	}
	// the channels the server lists: one read by the refresh, one more for a wipe that lists them first
	for i := 0; i < 2; i++ {
		if c.flavor == "MariaDB" {
			mock.ExpectQuery(`SHOW ALL SLAVES STATUS`).WillReturnRows(rowsOf("Connection_name", c.listed...))
		} else {
			mock.ExpectQuery(`^SHOW (SLAVE|REPLICA) STATUS$`).WillReturnRows(rowsOf("Channel_Name", c.listed...))
		}
	}
	for _, stmt := range c.want {
		e := mock.ExpectExec("^" + regexp.QuoteMeta(stmt) + "$")
		if stmt == c.failOn {
			e.WillReturnError(errors.New("refused by the test"))
		} else {
			e.WillReturnResult(sqlmock.NewResult(0, 0))
		}
	}
	for i := 0; i < 6; i++ {
		mock.ExpectExec(`.*`).WillReturnResult(sqlmock.NewResult(0, 0))
	}
	// the independent channel carries a reseed's record (WARN0252), which no later stop replaces;
	// the managed channel a plain stop record
	srv.linkChanges = []linkChange{
		{channel: "ext", op: linkOpStop, reason: LinkByReseed, key: "WARN0252", at: time.Now()},
		{channel: c.managed, op: linkOpStop, reason: LinkByTest, key: "WARN0352", at: time.Now()},
	}
	return srv, hits
}

// runCleanup runs the cleanup of the case and checks what must hold for every case: it returns
// nil, the refresh detected the engine and the channels, the statements are exactly the expected
// ones (none reached a wildcard), the independent channel keeps its record.
func runCleanup(t *testing.T, c cleanupCase) (*ServerMonitor, *cleanupHits) {
	t.Helper()
	srv, hits := cleanupServer(t, c)
	if err := srv.ClusterGroup.BootstrapReplicationCleanup(false); err != nil {
		t.Fatalf("the cleanup returned %v", err)
	}
	if srv.DBVersion == nil || srv.DBVersion.Flavor != c.flavor {
		t.Fatalf("the refresh detected %v, want a %s server", srv.DBVersion, c.flavor)
	}
	if n := len(srv.NativeReplications()); n != len(c.listed) {
		t.Fatalf("the monitor's last status holds %d channels, want %d (%v)", n, len(c.listed), c.listed)
	}
	got := hits.controls(t)
	if len(got) == 0 || strings.Join(got, "\n") != strings.Join(c.want, "\n") {
		t.Errorf("statements sent:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(c.want, "\n  "))
	}
	var ext, managed *linkChange
	for i := range srv.linkChanges {
		switch srv.linkChanges[i].channel {
		case "ext":
			ext = &srv.linkChanges[i]
		case c.managed:
			managed = &srv.linkChanges[i]
		}
	}
	if ext == nil || ext.key != "WARN0252" || ext.reason != LinkByReseed {
		t.Errorf("the independent channel's recorded link change was not preserved: %+v", srv.linkChanges)
	}
	if c.removed && managed != nil {
		t.Errorf("the removed managed channel keeps its link change record: %+v", *managed)
	}
	return srv, hits
}

var (
	cleanupMySQL84   = cleanupCase{flavor: "MySQL", version: "8.4.13", comment: "MySQL Community Server - GPL"}
	cleanupMySQL80   = cleanupCase{flavor: "MySQL", version: "8.0.46", comment: "MySQL Community Server - GPL"}
	cleanupPercona84 = cleanupCase{flavor: "Percona", version: "8.4.11-12.1", comment: "Percona Server (GPL), Release 12.1, Revision abcdef"}
	cleanupPercona80 = cleanupCase{flavor: "Percona", version: "8.0.45-36", comment: "Percona Server (GPL), Release 36, Revision abcdef"}
	cleanupMariaDB   = cleanupCase{flavor: "MariaDB", version: "11.8.9-MariaDB", comment: "mariadb.org binary distribution"}
)

// MySQL and Percona: every channel is stopped, only the managed one is removed, by its name, the
// default channel's (”) included. MariaDB keeps its statements (STOP ALL SLAVES, then RESET SLAVE
// of the managed connection only).
func TestBootstrapCleanupStopsEveryChannelAndRemovesTheManagedOneOnly(t *testing.T) {
	var cases []cleanupCase
	add := func(base cleanupCase, name, managed string, want ...string) {
		base.name, base.managed, base.listed, base.want, base.removed = name, managed, []string{managed, "ext"}, want, true
		cases = append(cases, base)
	}
	add(cleanupMySQL84, "MySQL 8.4 default channel and an external one", "", "RESET BINARY LOGS AND GTIDS", "STOP REPLICA", "RESET REPLICA ALL FOR CHANNEL ''")
	add(cleanupMySQL84, "MySQL 8.4 named channel and an external one", "managed", "RESET BINARY LOGS AND GTIDS", "STOP REPLICA", "RESET REPLICA ALL FOR CHANNEL 'managed'")
	add(cleanupMySQL80, "MySQL 8.0 default channel and an external one", "", "RESET MASTER", "STOP SLAVE", "RESET SLAVE ALL FOR CHANNEL ''")
	add(cleanupMySQL80, "MySQL 8.0 named channel and an external one", "managed", "RESET MASTER", "STOP SLAVE", "RESET SLAVE ALL FOR CHANNEL 'managed'")
	add(cleanupPercona84, "Percona 8.4 default channel and an external one", "", "RESET BINARY LOGS AND GTIDS", "STOP REPLICA", "RESET REPLICA ALL FOR CHANNEL ''")
	add(cleanupPercona84, "Percona 8.4 named channel and an external one", "managed", "RESET BINARY LOGS AND GTIDS", "STOP REPLICA", "RESET REPLICA ALL FOR CHANNEL 'managed'")
	add(cleanupPercona80, "Percona 8.0 default channel and an external one", "", "RESET MASTER", "STOP SLAVE", "RESET SLAVE ALL FOR CHANNEL ''")
	add(cleanupPercona80, "Percona 8.0 named channel and an external one", "managed", "RESET MASTER", "STOP SLAVE", "RESET SLAVE ALL FOR CHANNEL 'managed'")
	add(cleanupMariaDB, "MariaDB default connection and an external one", "", "SET @@default_master_connection=''", "RESET MASTER", "STOP ALL SLAVES", "SET GLOBAL gtid_slave_pos = ?", "RESET SLAVE ALL")
	add(cleanupMariaDB, "MariaDB named connection and an external one", "managed", "SET @@default_master_connection='managed'", "RESET MASTER", "STOP ALL SLAVES", "SET GLOBAL gtid_slave_pos = ?", "RESET SLAVE 'managed' ALL")
	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) { runCleanup(t, c) })
	}
}

// A multi-tier cluster is not reset to a master-slave one: the cleanup stops every channel and
// removes no link, as it always did.
func TestBootstrapCleanupOfAMultiTierClusterRemovesNoLink(t *testing.T) {
	c := cleanupMySQL84
	c.name, c.managed, c.listed, c.multi = "multi-tier", "", []string{"", "ext"}, true
	c.want = []string{"RESET BINARY LOGS AND GTIDS", "STOP REPLICA"}
	runCleanup(t, c)
}

// The managed default channel does not exist on the server (only an independent one is listed): the
// removal of the managed channel is refused, nothing else is removed in its place, and the cleanup
// returns without an error, as it does for MariaDB (it does not look at the error of the removal).
// The refusal here is injected by the test: no server was asked.
func TestBootstrapCleanupWithoutTheManagedChannelRemovesNoOtherChannel(t *testing.T) {
	c := cleanupMySQL84
	c.name, c.managed, c.listed = "missing default channel", "", []string{"ext"}
	c.want = []string{"RESET BINARY LOGS AND GTIDS", "STOP REPLICA", "RESET REPLICA ALL FOR CHANNEL ''"}
	c.failOn = "RESET REPLICA ALL FOR CHANNEL ''"
	c.removed = false
	runCleanup(t, c)
}

// A parent cluster that monitors a child's server (added by AddChildServers, with the child as its
// source cluster) does not clean that server up: no statement reaches it and it is not even
// refreshed on behalf of the parent. The parent's own server is cleaned up as usual.
func TestBootstrapCleanupLeavesAMonitoredChildServerAlone(t *testing.T) {
	c := cleanupMySQL84
	c.name, c.managed, c.listed = "parent with a child", "", []string{"", "ext"}
	c.want = []string{"RESET BINARY LOGS AND GTIDS", "STOP REPLICA", "RESET REPLICA ALL FOR CHANNEL ''"}
	c.removed = true
	srv, hits := cleanupServer(t, c)

	child, _ := gtidTestServer(t)
	childHits := &cleanupHits{}
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(childHits.matcher()))
	if err != nil {
		t.Fatal(err)
	}
	mock.MatchExpectationsInOrder(false)
	t.Cleanup(func() { db.Close() })
	for i := 0; i < 10; i++ { // anything a wrong cleanup sent would be accepted and recorded
		mock.ExpectExec(`.*`).WillReturnResult(sqlmock.NewResult(0, 0))
	}
	child.Conn = sqlx.NewDb(db, "mysql")
	child.URL, child.Host, child.SourceClusterName = "child1:3306", "child1", "child"
	child.ClusterGroup = srv.ClusterGroup
	child.recordLinkChange("ext", linkOpStop, LinkByTest)
	srv.ClusterGroup.Servers = []*ServerMonitor{child, srv} // the child first

	if err := srv.ClusterGroup.BootstrapReplicationCleanup(false); err != nil {
		t.Fatalf("the cleanup returned %v", err)
	}
	if got := childHits.accepted(t); len(got) != 0 {
		t.Errorf("the child's server was sent: %q", got)
	}
	if child.MonitorTime != 0 {
		t.Errorf("the child's server was refreshed on behalf of the parent")
	}
	if len(child.linkChanges) != 1 {
		t.Errorf("the child's recorded link changes were touched: %+v", child.linkChanges)
	}
	if got := strings.Join(hits.controls(t), "\n"); got != strings.Join(c.want, "\n") {
		t.Errorf("the parent's own server was sent:\n  %s\nwant:\n  %s", strings.ReplaceAll(got, "\n", "\n  "), strings.Join(c.want, "\n  "))
	}
}
