// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/dbhelper"
)

// The badge words survive the split into role and state: the GUI joins them back into the words
// the badges show today (Master, Slave, SlaveLate, SlaveErr...); an index link's words are a
// Slave's, its suffix apart.
func TestRowRoleStateSplitsTheBadgeWords(t *testing.T) {
	for st, want := range map[string][2]string{
		stateMaster:       {stateMaster, RowStateRunning},
		stateSlave:        {stateSlave, RowStateRunning},
		stateSlaveLate:    {stateSlave, RowStateLate},
		stateSlaveErr:     {stateSlave, RowStateError},
		stateSlaveIdx:     {stateSlave, RowStateRunning},
		stateSlaveIdxLate: {stateSlave, RowStateLate},
		stateSlaveIdxErr:  {stateSlave, RowStateError},
		stateRelayErr:     {stateRelay, RowStateError},
		stateFailed:       {"", RowStateFailed},
		stateSuspect:      {"", RowStateSuspect},
		stateMaintenance:  {"", RowStateMaintenance},
		stateUnconn:       {stateUnconn, RowStateRunning},
	} {
		if r, s := rowRoleState(st); r != want[0] || s != want[1] {
			t.Errorf("%s: %q %q, want %q %q", st, r, s, want[0], want[1])
		}
	}
}

func cdcIndexLink(name string, io, sqlRunning string) Replication {
	row := channel(name, "db1.parent", io, sqlRunning)
	row.Kind = string(ReplicationKindCDC)
	row.GtidSlavePos = sql.NullString{String: "0-1-42", Valid: true}
	row.SecondsBehindMaster = sql.NullInt64{Int64: 3, Valid: true}
	return &cdcReplication{replicationBase: replicationBase{manifest: defaultCDCManifest("repl-mariadb-mariadb-cdc"), name: name, row: row}}
}

// A CDC index link into a child's master is a replica row under it: SLAVE-Idx, its state the
// link's, its logo the product it writes into (MariaDB's, whatever the index's engine), its position the GTID applied, its actions the link's and
// the index reload.
func TestReplicationRowOfAnIndexLink(t *testing.T) {
	c := &Cluster{Name: "dwh", Conf: &config.Config{FailMaxDelay: 30, RplChecks: true,
		ReplicationPluginIndexes: []config.ReplicationPluginIndex{{Name: "sales_duck", TargetEngine: "DuckDB"}}}}
	master := MonitorRow{Id: "db1", Kind: MonitorKindRDBMS, ObjectId: "db1", Cluster: "dwh", Product: "mariadb", Flavor: "mariadb"}
	row := c.replicationRow(master, cdcIndexLink("cdc:index-sales_duck", "Yes", "Yes"), []string{"sales_duck"})
	if row.Name != "db1.parent/sales_duck" || row.Engine != "DuckDB" {
		t.Errorf("name %q engine %q, want \"db1.parent/sales_duck\"", row.Name, row.Engine)
	}
	if !strings.HasSuffix(row.Title, "/sales_duck") {
		t.Errorf("title %q: the index goes in the title", row.Title)
	}
	c.Conf.ReplicationPluginIndexes = []config.ReplicationPluginIndex{{Name: "sales_duck", TargetEngine: "columnstore"}}
	if mcs := c.replicationRow(master, cdcIndexLink("cdc:index-sales_duck", "Yes", "Yes"), nil); mcs.Engine != "ColumnStore" || mcs.Name != "db1.parent/sales_duck" {
		t.Errorf("name %q engine %q, want the engine in its own spelling, out of the name", mcs.Name, mcs.Engine)
	}
	c.Conf.ReplicationPluginIndexes = []config.ReplicationPluginIndex{{Name: "sales_duck", TargetEngine: "DuckDB"}}
	if row.Kind != MonitorKindReplication || row.ParentId != "db1" || row.ObjectId != "db1" || row.Link != "cdc:index-sales_duck" {
		t.Fatalf("row %+v", row)
	}
	if row.Role != stateSlave || row.RoleSuffix != RowSuffixIdx || row.State != RowStateRunning {
		t.Errorf("badge %s-%s %s, want Slave-Idx running", row.Role, row.RoleSuffix, row.State)
	}
	if row.Product != "mariadb" || row.Position != "0-1-42" || row.IO != "Yes" || row.SQL != "Yes" || row.Delay == nil || *row.Delay != 3 {
		t.Errorf("columns %+v", row)
	}
	has := map[string]bool{}
	for _, a := range row.Actions {
		has[a] = true
	}
	for _, a := range []string{RowActionLinkStop, RowActionLinkStart, RowActionIndexReload, RowActionStatus} {
		if !has[a] {
			t.Errorf("action %s missing: %v", a, row.Actions)
		}
	}
	stopped := c.replicationRow(master, cdcIndexLink("cdc:index-sales_duck", "No", "No"), nil)
	if stopped.State != RowStateError || stopped.RoleSuffix != RowSuffixIdx {
		t.Errorf("a stopped index: %s %s", stopped.State, stopped.RoleSuffix)
	}
}

// A child cluster's master in its parent's table is a Slave of the parent's master (anything
// parent to child is a Slave), its own role kept apart, the worst of its links' states.
func TestChildRowIsASlaveOfTheParent(t *testing.T) {
	parent := &Cluster{Name: "parent", Conf: &config.Config{}}
	pm := &ServerMonitor{Id: "pm", Host: "db1.parent", Port: "3306", URL: "db1.parent:3306", ClusterGroup: parent, State: stateMaster}
	parent.Servers, parent.master = serverList{pm}, pm
	child := &Cluster{Name: "child", Conf: &config.Config{}}
	cm := &ServerMonitor{Id: "cm", Host: "db1.child", Port: "3306", URL: "db1.child:3306", ClusterGroup: child, State: stateMaster, IsVirtualMaster: true}
	parent.ExternalReplicas = []ExternalReplica{{Name: "a", ServerID: "cm", State: stateSlave}, {Name: "b", ServerID: "cm", State: stateSlaveLate}}
	row := cm.Row(parent)
	if row.Role != stateSlave || row.State != RowStateLate || row.OwnRole != stateMaster || row.RoleSuffix != "" || row.ParentId != "pm" {
		t.Errorf("child row %+v", row)
	}
	if len(row.Siblings) != 2 || row.Actions[0] != RowActionChildStop {
		t.Errorf("siblings %v actions %v", row.Siblings, row.Actions)
	}
	cm.State = stateFailed
	if row := cm.Row(parent); row.State != RowStateFailed {
		t.Errorf("a failed child master: %s", row.State)
	}
	own := pm.Row(parent)
	if own.Role != stateMaster || own.ParentId != "" || own.Actions[0] != RowActionServer {
		t.Errorf("own master %+v", own)
	}
}

// An action on one link names it: an unknown link or action is refused, nothing runs.
func TestReplicationLinkActionNamesOneLink(t *testing.T) {
	_, sv := reseedLinkFixture()
	sv.Replications = sv.replicationsOfRows(channel("belair", "db2.belair", "Yes", "Yes"))
	if _, err := sv.ReplicationLinkAction("other", LinkActionStop); !errors.Is(err, ErrNoSuchLink) {
		t.Errorf("unknown link: %v", err)
	}
	if _, err := sv.ReplicationLinkAction("belair", "drop"); !errors.Is(err, ErrReplicationNotSupported) {
		t.Errorf("unknown action: %v", err)
	}
}

// A reload names an index of the cluster.
func TestReloadReplicationPluginIndexNamesAnIndex(t *testing.T) {
	c := &Cluster{Name: "dwh", Conf: &config.Config{}}
	if err := c.ReloadReplicationPluginIndex("nope"); err == nil {
		t.Error("an unknown index reloaded")
	}
}

// The new endpoints have their ACL rule: one link's actions the replication grant, an index reload
// the cluster replication grant, an app reload the app configuration grant.
func TestMonitorRowActionsACL(t *testing.T) {
	for _, tc := range []struct {
		url   string
		rules []ACLRule
		grant string
	}{
		{"/api/clusters/c/servers/db1/replication-link-actions/cdc:index-a/stop", databaseACLRules, config.GrantDBReplication},
		{"/api/clusters/c/servers/db1/replication-link-actions/default/start", databaseACLRules, config.GrantDBReplication},
		{"/api/clusters/c/replication-plugin-index-actions/reload/a", clusterACLRules, config.GrantClusterReplication},
		{"/api/clusters/c/apps/a/actions/reload", appACLRules, config.GrantAppConfig},
	} {
		c := &Cluster{Name: "c", Conf: &config.Config{}, APIUsers: map[string]APIUser{
			"u":    {User: "u", Grants: map[string]bool{tc.grant: true}},
			"none": {User: "none", Grants: map[string]bool{}},
		}}
		if !c.matchACLRules("u", tc.url, tc.rules) {
			t.Errorf("%s refused with %s", tc.url, tc.grant)
		}
		if c.matchACLRules("none", tc.url, tc.rules) {
			t.Errorf("%s passed without a grant", tc.url)
		}
	}
}

var _ = dbhelper.SlaveStatus{}

// A CDC link behind its source is late as a native replica is: its delay past the cluster's
// failover max delay (SlaveLate, a late index link's badge), and its lag in transactions, read
// minus applied, in its details.
func TestLaggingCDCLinkIsLate(t *testing.T) {
	c := &Cluster{Name: "dwh", Conf: &config.Config{FailMaxDelay: 30, RplChecks: true}}
	master := MonitorRow{Id: "db1", Kind: MonitorKindRDBMS, ObjectId: "db1", Cluster: "dwh", Product: "mariadb", Flavor: "mariadb"}
	link := cdcIndexLink("cdc:index-sales_s3", "Yes", "Yes")
	ss := mutableRow(link)
	ss.SecondsBehindMaster = sql.NullInt64{Int64: 120, Valid: true}
	ss.GtidIOPos = sql.NullString{String: "0-1-4000", Valid: true}
	row := c.replicationRow(master, link, nil)
	if row.State != RowStateLate || row.RoleSuffix != RowSuffixIdx {
		t.Errorf("a link 120 s behind with a 30 s max delay: %s-%s %s, want late", row.Role, row.RoleSuffix, row.State)
	}
	if row.Delay == nil || *row.Delay != 120 {
		t.Errorf("delay %v, want 120", row.Delay)
	}
	if row.Details == nil || row.Details.LagTransactions != 3958 {
		t.Errorf("details %+v, want 3958 transactions behind", row.Details)
	}
	ss.SecondsBehindMaster = sql.NullInt64{Int64: 0, Valid: true}
	ss.GtidIOPos = ss.GtidSlavePos
	if caught := c.replicationRow(master, link, nil); caught.State != RowStateRunning || caught.Details.LagTransactions != 0 {
		t.Errorf("caught up: %s, %d transactions", caught.State, caught.Details.LagTransactions)
	}
}

// A feed from PostgreSQL into the MariaDB master is a plain replica row under it, named by the
// source host and "postgresql-feed", its delay and its position (an LSN) the feed's; an LSN
// counts no transaction behind.
func TestReplicationRowOfAPostgreSQLFeed(t *testing.T) {
	c := &Cluster{Name: "dwh", Conf: &config.Config{FailMaxDelay: 30, RplChecks: true}}
	master := MonitorRow{Id: "db1", Kind: MonitorKindRDBMS, ObjectId: "db1", Cluster: "dwh", Product: "mariadb", Flavor: "mariadb", PositionKind: RowPositionGTID}
	row := channel("cdc:feed", "pg1.src.svc.cloud18", "Yes", "Yes")
	row.Kind = string(ReplicationKindCDC)
	row.GtidSlavePos = sql.NullString{String: "0/3A1B2C8", Valid: true}
	row.GtidIOPos = sql.NullString{String: "0/3A1C000", Valid: true}
	row.SecondsBehindMaster = sql.NullInt64{Int64: 4, Valid: true}
	link := &cdcReplication{replicationBase: replicationBase{manifest: defaultCDCManifest(ReplicationPluginPostgreSQLMariaDBCDC), name: "cdc:feed", row: row}}
	r := c.replicationRow(master, link, nil)
	if !strings.HasPrefix(r.Name, "pg1.src.svc.cloud18/") || strings.Contains(r.Name, "(") {
		t.Errorf("name %q, want \"pg1.src.svc.cloud18/<link>\"", r.Name)
	}
	if r.Role != stateSlave || r.RoleSuffix != "" || r.State != RowStateRunning || r.ParentId != "db1" {
		t.Errorf("badge %s-%s %s under %q, want a plain Slave under db1", r.Role, r.RoleSuffix, r.State, r.ParentId)
	}
	if r.Position != "0/3A1B2C8" || r.Delay == nil || *r.Delay != 4 || r.IO != "Yes" || r.SQL != "Yes" {
		t.Errorf("columns %+v", r)
	}
	if r.Details == nil || r.Details.LagTransactions != 0 || r.Details.Read != "0/3A1C000" {
		t.Errorf("details %+v", r.Details)
	}
	for plugin, want := range map[string]string{"repl-postgresql-mariadb-cdc": "postgresql", "repl-mariadb-postgresql-cdc": "", "repl-mariadb-mariadb-cdc": "", "postgresql": ""} {
		if got := feedSourceEngine(plugin); got != want {
			t.Errorf("feedSourceEngine(%s) %q, want %q", plugin, got, want)
		}
	}
}

// A reload leaves the State an index's process starts with: with none, the process read itself
// as waiting for a seed's restore on its stdin and the index sat "waiting" with 0 rows.
func TestReloadReplicationPluginIndexKeepsAStartableState(t *testing.T) {
	c := &Cluster{Name: "dwh", Conf: &config.Config{WorkingDir: t.TempDir(),
		ReplicationPluginIndexes: []config.ReplicationPluginIndex{{Name: "sales", SQL: "SELECT 1", SlaveSchema: "dwh", SlaveTable: "sales", TargetEngine: "InnoDB"}}}}
	path := c.analyticIndexPath("sales")
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("enabled = true\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := wire.WriteState(wire.StatePath(path), wire.State{GTID: "0-1-100", Seq: 42, RestoreDone: true}); err != nil {
		t.Fatal(err)
	}
	if err := c.ReloadReplicationPluginIndex("sales"); err != nil {
		t.Fatal(err)
	}
	st, err := wire.ReadState(wire.StatePath(path))
	if err != nil {
		t.Fatal(err)
	}
	if !st.RestoreDone || st.GTID != "" || st.Seq != 0 {
		t.Fatalf("state after a reload: %+v (want no position, restore done)", st)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("the TOML must stay: %v", err)
	}
}

// A CDC link its operator stopped (enabled = false) is a stopped replica, as a native channel
// stopped by hand: SLAVE with its threads No, the reason on its red arrow; an apply or capture
// error stays SLAVE_ERROR.
func TestOperatorStoppedCDCLinkIsNotAnError(t *testing.T) {
	c := &Cluster{Name: "dwh", Conf: &config.Config{FailMaxDelay: 30, RplChecks: true}}
	master := MonitorRow{Id: "db1", Kind: MonitorKindRDBMS, ObjectId: "db1", Cluster: "dwh", Product: "mariadb", Flavor: "mariadb"}
	link := cdcIndexLink("cdc:index-sales_inno", "No", "No")
	ss := mutableRow(link)
	ss.SlaveSQLRunningState = sql.NullString{String: cdcStoppedByOperatorPrefix + " at 2026-12-03T21:00:00Z", Valid: true}
	row := c.replicationRow(master, link, nil)
	if row.Role != stateSlave || row.State != RowStateRunning || row.RoleSuffix != RowSuffixIdx {
		t.Errorf("stopped by its operator: %s-%s %s, want Slave-Idx, not an error", row.Role, row.RoleSuffix, row.State)
	}
	if row.IO != "No" || row.SQL != "No" || row.SignalStopped != "stopped by operator at 2026-12-03T21:00:00Z" {
		t.Errorf("threads %s/%s reason %q", row.IO, row.SQL, row.SignalStopped)
	}
	ss.LastSQLError = sql.NullString{String: "apply failed", Valid: true}
	if failed := c.replicationRow(master, link, nil); failed.State != RowStateError || failed.SignalStopped != "" {
		t.Errorf("an apply error: %s %q, want SLAVE_ERROR", failed.State, failed.SignalStopped)
	}
	if got := linkStoppedByOperator(dbhelper.SlaveStatus{SlaveSQLRunningState: sql.NullString{String: "not started", Valid: true}}); got != "" {
		t.Errorf("a link not started is not stopped by its operator: %q", got)
	}
}

// A CDC index link into an app (ClickHouse, Elasticsearch, Manticore, Memcached, Valkey) offers what
// one into a server does: stop, start, the index reload, its status; its name says its index.
func TestReplicationRowIntoAnApp(t *testing.T) {
	c := &Cluster{Name: "dwh", Conf: &config.Config{FailMaxDelay: 30, RplChecks: true}}
	app := MonitorRow{Id: "ap1", Kind: MonitorKindApp, ObjectId: "ap1", Cluster: "dwh", Product: "clickhouse"}
	row := c.replicationRow(app, cdcIndexLink("cdc:index-sales_ch", "Yes", "Yes"), nil)
	has := map[string]bool{}
	for _, a := range row.Actions {
		has[a] = true
	}
	for _, a := range []string{RowActionLinkStop, RowActionLinkStart, RowActionIndexReload, RowActionStatus} {
		if !has[a] {
			t.Errorf("action %s missing on a link into an app: %v", a, row.Actions)
		}
	}
	if !strings.HasSuffix(row.Name, "/sales_ch") {
		t.Errorf("name %q: the index goes in the row's name", row.Name)
	}
}

// An index link row (re)loading carries a badge: a version built beside (its phase and percent,
// the wait for the source query while no row is read), or an init in place (rows read against the
// estimate); none once loaded.
func TestIndexLoading(t *testing.T) {
	if l := indexLoading("applying", nil, nil); l != nil {
		t.Fatalf("a loaded index: %+v", l)
	}
	b := &IndexBuild{Phase: "loading", Percent: 42}
	if l := indexLoading("applying", b, nil); l == nil || l.Kind != "reload" || l.Percent != 42 {
		t.Fatalf("%+v", l)
	}
	w := &wire.InitProgress{Waiting: "waiting for the source query, 7 s"}
	if l := indexLoading("applying", &IndexBuild{Phase: "loading", Percent: 0}, w); l.Phase != "waiting for the source" || l.Note != w.Waiting {
		t.Fatalf("%+v", l)
	}
	if l := indexLoading("init", nil, &wire.InitProgress{Rows: 25, Estimate: 100}); l == nil || l.Kind != "load" || l.Percent != 25 {
		t.Fatalf("%+v", l)
	}
	if l := indexLoading("init", nil, &wire.InitProgress{Rows: 25, Estimate: 100, DoneAt: "x"}); l != nil {
		t.Fatalf("an init done: %+v", l)
	}
}

// The servers table keeps one order on every call: the cluster's own servers first (the master,
// then the others by name, a replica in error or a standalone server included), then the child
// clusters' masters by name, whatever order the cluster's lists hold them in (the child clusters
// come from a map, their order changed at each tick).
func TestMonitorRowsOrder(t *testing.T) {
	parent := &Cluster{Name: "dev3", Conf: &config.Config{WorkingDir: t.TempDir(), MonitorAppProduct: true}}
	srv := func(id, host string, c *Cluster, state string) *ServerMonitor {
		return &ServerMonitor{Id: id, Host: host, Port: "3306", URL: host + ":3306", ClusterGroup: c, State: state}
	}
	db1 := srv("s1", "db1.dev3", parent, stateUnconn)
	db2 := srv("s2", "db2.dev3", parent, stateMaster)
	db3 := srv("s3", "db3.dev3", parent, stateSlaveErr)
	parent.Servers, parent.master = serverList{db3, db2, db1}, db2
	var children []*ServerMonitor
	for _, n := range []string{"zeta", "alpha", "mid"} {
		c := &Cluster{Name: n, Conf: &config.Config{}}
		m := srv("m-"+n, "db1."+n, c, stateMaster)
		c.Servers, c.master = serverList{m}, m
		children = append(children, m)
	}
	// the apps: data products (Valkey, Memcached) by name after the servers; an application (php)
	// is no row of the database servers table
	app := func(id, name, mode string) *App {
		return &App{Id: id, Name: name, Host: name + ".dev3", Port: "6379", Mutex: &sync.Mutex{}, ClusterGroup: parent,
			AppConfig: &config.AppConfig{AppMonitorMode: mode}}
	}
	parent.Apps = appList{app("a-php", "php1", "php"), app("a-valkey", "valkey1", "redis"), app("a-memc", "memcached1", "memcached")}
	want := []string{"s2", "s1", "s3", "m-alpha", "m-mid", "m-zeta", "a-memc", "a-valkey"}
	for round := 0; round < 2; round++ {
		parent.ChildServers = children
		var got []string
		for _, r := range parent.MonitorRows() {
			got = append(got, r.Id)
		}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("round %d: rows %v, want %v", round, got, want)
		}
		// the next tick lists the children and the servers in another order
		children = []*ServerMonitor{children[2], children[0], children[1]}
		parent.Servers = serverList{db1, db3, db2}
	}
	if _, ok := ReplicatorOf(parent.Apps[0]); ok {
		t.Fatal("a php app takes no replication link")
	}
	if _, ok := ReplicatorOf(parent.Apps[1]); !ok {
		t.Fatal("a Valkey app is the target of replication links")
	}
}
