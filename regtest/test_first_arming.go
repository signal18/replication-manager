// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package regtest

import (
	"database/sql"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
)

// The first arming of a master (#2508): how a cluster gets its first master, as replication-manager
// does it today. These tests document the current behaviour on real servers; every "today" check is
// one the bootstrap-or-proof rule of #2508 changes, and is flipped with its fix. They run by name on a
// cluster of the shape each one names, and are SKIP on any other:
//
//   - testFirstArmingLoneServer: one server, topology-target master-slave, no replication. Today it is
//     master without proof (no replica, no binlog dump session), the runtime topology is active-passive
//     with ERR00092 open and ERR00010/ERR00012 closed, a read-only master is opened to writes, and a
//     fresh start arms it again.
//   - testFirstArmingLoneServerBootstrap: the same cluster, MariaDB. Today the replication bootstrap is
//     refused ("already has an existing master/slave setup") after its cleanup ran (RESET MASTER empties
//     gtid_binlog_pos); the data is kept and the server is master again. It resets the binary logs: a
//     throwaway cluster only.
//   - testFirstArmingAddSecondServer: the lone server of the first test, armed, and a second server added
//     and provisioned through the API (OpenSVC). Today the armed master stays master (the rebuilt monitors
//     keep its id and its master state is kept), the runtime topology becomes master-slave (ERR00092
//     closes), and the new server is attached under it by autorejoin when that is on, or stays standalone
//     with ERR00010 open; what the new server ends as is logged. It removes what it adds: the second
//     server is unprovisioned and dropped at the end (the runner restores the configuration of one server).
//   - testFirstArmingTwoStandalone: two servers, neither a replica, topology-target master-slave. Today
//     a fresh start arms no master (ERR00010 and ERR00012 open), also when the binary log metadata is
//     read again, which opens replication-manager's own binlog dump sessions on the servers.
//   - testFirstArmingLoneChild: one server replicating from a parent cluster (a child of one database),
//     topology-target master-slave. Today the link from the parent is not read (it is not the cluster's
//     own channel) and the server is master by the one-server rule, again after a fresh start.
//   - testFirstArmingOwnBinlogSession: two standalone servers. It holds a binlog dump session open on the
//     second one, as replication-manager's binlog readers open theirs (the monitoring user, go-mysql, a
//     replica server id of replication-manager's range), through a fresh start. Today that session is
//     counted as an attached replica: the server is armed master and opened to writes. It logs what tells
//     such a session from a replica (the dump's user and host against replication-manager's own
//     connection, the registered replicas and their server ids).
//   - testFirstArmingStaleActivePassiveFlag: two standalone servers, topology-target master-slave. Today a
//     configuration that still carries replication-active-passive = true (the discovery of 2.3.36 to
//     3.1.6, and of every 3.0, wrote it on a cluster of one server) makes the target active-passive and
//     arms the first running server, without proof.
//
// A fresh start is ReloadConfig, the start path of a cluster: ResetStates forgets the master and the
// replicas, InitFromConf builds new server monitors (TestMaintenancePersistReload uses it the same way).
// ResetStates keeps the open states: a state is read after two monitoring ticks of the new start, never
// from the tick before it. A server counts as up when it answers the test, whatever state the monitor
// shows: with no master, standalone servers stay Suspect after a fresh start.

const (
	firstArmingWait  = 90 * time.Second // a master armed, ERR00092 raised: a few monitoring ticks
	firstArmingQuiet = 60 * time.Second // the time no master may be armed after a fresh start
)

type firstArming struct {
	cl   *cluster.Cluster
	name string
}

func (fa firstArming) logf(format string, args ...interface{}) {
	tlsLogf(fa.cl, fa.name+": "+format, args...)
}

func (fa firstArming) fail(format string, args ...interface{}) bool {
	tlsLogf(fa.cl, "FAIL "+fa.name+": "+format, args...)
	return false
}

// server is the current monitor of url: a fresh start builds new ones.
func (fa firstArming) server(url string) *cluster.ServerMonitor {
	return fa.cl.GetServerFromURL(url)
}

// shape says why the cluster is not one of n MariaDB (or MySQL, when mariadbOnly is false) servers under
// topology-target master-slave, "" when it is. A server not up within firstArmingWait is reported too.
func (fa firstArming) shape(n int, mariadbOnly bool) string {
	if got := len(fa.cl.GetServers()); got != n {
		return fmt.Sprintf("needs exactly %d database server(s), the cluster has %d", n, got)
	}
	if fa.cl.Conf.ActivePassive {
		return "replication-active-passive is set: the active-passive target arms the first server by rule"
	}
	if target := fa.cl.GetTopologyTarget(); target != config.TopoMasterSlave {
		return "needs topology-target master-slave, the cluster has " + target
	}
	up := waitFor(firstArmingWait, func() bool {
		for _, s := range fa.cl.GetServers() {
			if !fa.answers(s) {
				return false
			}
		}
		return true
	})
	if !up {
		return "a database server is not up"
	}
	for _, s := range fa.cl.GetServers() {
		if mariadbOnly && !s.DBVersion.IsMariaDB() {
			return s.URL + " is not MariaDB"
		}
		if !s.DBVersion.IsMariaDB() && !s.DBVersion.IsMySQLOrPercona() {
			return s.URL + " is neither MariaDB nor MySQL"
		}
	}
	return ""
}

// answers: s has been read once (version known), is not Failed nor refusing the credentials, and
// answers a ping now. Suspect is not down here: after a fresh start with no master, the monitor leaves
// standalone servers Suspect (Ping takes them out of it only towards a known or designated master).
func (fa firstArming) answers(s *cluster.ServerMonitor) bool {
	if s == nil || s.DBVersion == nil || s.Conn == nil || s.State == "Failed" || s.State == "ErrorAuth" {
		return false
	}
	return s.Conn.Ping() == nil
}

// links describes the replications of s, the channel the cluster reads (replication-source-name) or
// another one: a link from a parent cluster, native or CDC.
func (fa firstArming) links(s *cluster.ServerMonitor) []string {
	var out []string
	for _, r := range s.Replications {
		if r == nil {
			continue
		}
		row := r.Row()
		out = append(out, fmt.Sprintf("%q (%s, io %s, sql %s, from %s:%s)", r.Name(), cluster.KindOf(r),
			row.SlaveIORunning.String, row.SlaveSQLRunning.String, row.MasterHost.String, row.MasterPort.String))
	}
	return out
}

// foreignLinks are the replications of s on a channel other than the cluster's own.
func (fa firstArming) foreignLinks(s *cluster.ServerMonitor) int {
	n := 0
	for _, r := range s.Replications {
		if r != nil && r.Name() != fa.cl.Conf.MasterConn {
			n++
		}
	}
	return n
}

// dumpSessions lists the binary log dump sessions on s (user@host): what the dump thread count of the
// topology discovery counts, a replica or any binlog reader (replication-manager's own included).
func dumpSessions(s *cluster.ServerMonitor) []string {
	if s == nil || s.Conn == nil {
		return nil
	}
	rows, err := s.Conn.Query("SELECT USER, HOST FROM INFORMATION_SCHEMA.PROCESSLIST WHERE COMMAND LIKE 'Binlog Dump%'")
	if err != nil {
		return []string{"unreadable: " + err.Error()}
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var user, host sql.NullString
		if rows.Scan(&user, &host) == nil {
			out = append(out, user.String+"@"+host.String)
		}
	}
	return out
}

// armedWithoutProof waits until the server at url is the cluster's master, then for a moment at which
// it is master with no replica in the cluster, not a replica itself, and no binlog dump session on it:
// armed without the proof the topology discovery asks of a cluster of several servers.
func (fa firstArming) armedWithoutProof(url string) bool {
	if !waitFor(firstArmingWait, func() bool {
		m := fa.cl.GetMaster()
		return m != nil && m.URL == url
	}) {
		got := "none"
		if m := fa.cl.GetMaster(); m != nil {
			got = m.URL
		}
		return fa.fail("today %s is armed as master; the master is %s after %s", url, got, firstArmingWait)
	}
	var threads int
	var sessions []string
	var slave bool
	ok := waitFor(30*time.Second, func() bool {
		s, m := fa.server(url), fa.cl.GetMaster()
		if s == nil || m == nil || m.URL != url {
			return false
		}
		threads, slave, sessions = s.BinlogDumpThreads, s.IsSlave, dumpSessions(s)
		return !slave && len(fa.cl.GetSlaves()) == 0 && threads == 0 && len(sessions) == 0
	})
	if !ok {
		return fa.fail("%s is master but the absence of proof was not shown in 30 s: replica %t, %d replica(s) in the cluster, %d binlog dump thread(s) counted, sessions %v",
			url, slave, len(fa.cl.GetSlaves()), threads, sessions)
	}
	fa.logf("%s armed as master (state %s, runtime topology %s): not a replica, no replica, no binlog dump session",
		url, fa.server(url).State, fa.cl.GetTopology())
	return true
}

// freshStart runs the start path of the cluster (ReloadConfig): the master forgotten, new monitors.
func (fa firstArming) freshStart(conf config.Config) {
	fa.logf("fresh start (ReloadConfig: ResetStates, new server monitors)")
	fa.cl.ReloadConfig(conf)
}

// ticked waits until two monitoring ticks ran from now, so the states read next are those a tick of
// the current start raised (ResetStates keeps the open ones; a tick moves its states to the ones read).
func (fa firstArming) ticked() bool {
	from := fa.cl.StateMachine.GetHeartbeats()
	return waitFor(firstArmingWait, func() bool { return fa.cl.StateMachine.GetHeartbeats() >= from+2 })
}

// loneMasterChecks are the checks today makes of a lone server under topology-target master-slave once
// it is armed: the runtime topology active-passive, ERR00092 open, ERR00010 and ERR00012 closed.
func (fa firstArming) loneMasterChecks() bool {
	if !fa.ticked() {
		return fa.fail("no monitoring tick ran in %s", firstArmingWait)
	}
	if t := fa.cl.GetTopology(); t != config.TopoActivePassive {
		return fa.fail("today the runtime topology of a lone server is %s, it is %s", config.TopoActivePassive, t)
	}
	if !waitFor(firstArmingWait, func() bool { return fa.cl.StateMachine.IsInState("ERR00092") }) {
		return fa.fail("today ERR00092 (topology %s does not match the target %s) is open, it is not", fa.cl.GetTopology(), fa.cl.GetTopologyTarget())
	}
	for _, k := range []string{"ERR00010", "ERR00012"} {
		if fa.cl.StateMachine.IsInState(k) {
			return fa.fail("today %s is not raised on a lone server, it is open", k)
		}
	}
	fa.logf("ERR00092 open (topology %s, target %s), ERR00010 and ERR00012 closed", fa.cl.GetTopology(), fa.cl.GetTopologyTarget())
	return true
}

// TestFirstArmingLoneServer: a lone server under topology-target master-slave is master without proof,
// opened to writes, and armed again after a fresh start.
func (regtest *RegTest) TestFirstArmingLoneServer(cl *cluster.Cluster, conf string, test *cluster.Test) bool {
	fa := firstArming{cl: cl, name: "testFirstArmingLoneServer"}
	if why := fa.shape(1, false); why != "" {
		test.SkipReason = why
		return false
	}
	s := cl.GetServers()[0]
	if len(s.Replications) > 0 {
		test.SkipReason = fmt.Sprintf("%s replicates (%s): testFirstArmingLoneChild covers it", s.URL, strings.Join(fa.links(s), ", "))
		return false
	}
	url := s.URL
	if !fa.armedWithoutProof(url) || !fa.loneMasterChecks() {
		return false
	}

	// a read-only lone master is opened to writes, by the active monitor only
	if cl.IsActive() {
		defer func() {
			if m := fa.server(url); m != nil && strings.EqualFold(tlsLiveVariable(m, "READ_ONLY"), "ON") {
				tlsExecOneConn(m, "SET GLOBAL read_only=0")
			}
		}()
		m := fa.server(url)
		if m == nil {
			return fa.fail("%s is no longer monitored", url)
		}
		if err := tlsExecOneConn(m, "SET GLOBAL read_only=1"); err != nil {
			return fa.fail("set read_only on %s: %s", url, err)
		}
		if !waitFor(firstArmingQuiet, func() bool { return strings.EqualFold(tlsLiveVariable(fa.server(url), "READ_ONLY"), "OFF") }) {
			return fa.fail("today the lone master is opened to writes: %s stayed read-only %s", url, firstArmingQuiet)
		}
		fa.logf("%s set read-only by the test was opened to writes again", url)
	} else {
		fa.logf("this replication-manager is not the active one: the opening to writes is not checked")
	}

	start := time.Now()
	fa.freshStart(*cl.Conf)
	if !fa.armedWithoutProof(url) || !fa.loneMasterChecks() {
		return false
	}
	tlsLogf(cl, "PASS %s: today %s, alone under topology-target master-slave, is master without proof, opened to writes, and armed again %s after a fresh start",
		fa.name, url, time.Since(start).Round(time.Second))
	return true
}

// TestFirstArmingLoneServerBootstrap: the replication bootstrap of a lone server is refused after its
// cleanup reset the binary logs; the server stays master by the one-server rule.
func (regtest *RegTest) TestFirstArmingLoneServerBootstrap(cl *cluster.Cluster, conf string, test *cluster.Test) bool {
	fa := firstArming{cl: cl, name: "testFirstArmingLoneServerBootstrap"}
	if why := fa.shape(1, true); why != "" {
		test.SkipReason = why
		return false
	}
	s := cl.GetServers()[0]
	if len(s.Replications) > 0 {
		// the cleanup stops every channel and empties gtid_slave_pos: never on a server with a link
		test.SkipReason = fmt.Sprintf("%s replicates (%s): the bootstrap cleanup would stop its links", s.URL, strings.Join(fa.links(s), ", "))
		return false
	}
	if APIToken == nil || APIRequest == nil {
		test.SkipReason = "the runner gives no API access"
		return false
	}
	url := s.URL
	if !fa.armedWithoutProof(url) {
		return false
	}
	const db = "regtest_first_arming"
	m := fa.server(url)
	if m == nil {
		return fa.fail("%s is no longer monitored", url)
	}
	if err := tlsExecOneConn(m, "CREATE DATABASE IF NOT EXISTS "+db, "CREATE TABLE IF NOT EXISTS "+db+".t (id INT PRIMARY KEY)", "REPLACE INTO "+db+".t VALUES (1)"); err != nil {
		return fa.fail("marker write on %s: %s", url, err)
	}
	defer func() {
		if m := fa.server(url); m != nil {
			tlsExecOneConn(m, "DROP DATABASE IF EXISTS "+db)
		}
	}()
	before := tlsLiveVariable(m, "GTID_BINLOG_POS")
	if before == "" {
		return fa.fail("no gtid_binlog_pos on %s after a write: is the binary log off?", url)
	}

	tok, err := APIToken(cl, config.GrantClusterReplication)
	if err != nil {
		return fa.fail("no API user with %s: %s", config.GrantClusterReplication, err)
	}
	code, _, body, err := APIRequest(tok, http.MethodPost, "/api/clusters/"+cl.Name+"/actions/replication/bootstrap/master-slave")
	if err != nil {
		return fa.fail("bootstrap request: %s", err)
	}
	const refusal = "Environment already has an existing master/slave setup"
	if code != http.StatusInternalServerError || !strings.Contains(string(body), refusal) {
		return fa.fail("today the bootstrap of a lone server is refused with %q; it answered %d %q", refusal, code, strings.TrimSpace(string(body)))
	}
	fa.logf("bootstrap refused: %d %q", code, strings.TrimSpace(string(body)))
	after := tlsLiveVariable(fa.server(url), "GTID_BINLOG_POS")
	if after != "" {
		return fa.fail("today the bootstrap cleanup (RESET MASTER) runs before the refusal: gtid_binlog_pos was %q and is %q", before, after)
	}
	fa.logf("the cleanup ran before the refusal: gtid_binlog_pos %q became empty", before)
	var rows int
	if m = fa.server(url); m == nil || m.Conn == nil {
		return fa.fail("%s is no longer monitored", url)
	}
	if err := m.Conn.Get(&rows, "SELECT COUNT(*) FROM "+db+".t"); err != nil || rows != 1 {
		return fa.fail("the data written before the bootstrap is not kept on %s (%d row, %v)", url, rows, err)
	}
	if !fa.armedWithoutProof(url) {
		return false
	}
	tlsLogf(cl, "PASS %s: today the bootstrap of a lone server resets its binary logs, is refused (%q) and leaves it master by the one-server rule, its data kept",
		fa.name, refusal)
	return true
}

// nextDBHost is the next free dbN name of the cluster's hosts (db1:3306 gives db2), "" when its hosts are
// not named dbN.
func (fa firstArming) nextDBHost() string {
	max := 0
	for _, h := range strings.Split(fa.cl.Conf.Hosts, ",") {
		name := strings.TrimSpace(h)
		if i := strings.IndexAny(name, ":."); i >= 0 {
			name = name[:i]
		}
		n, err := strconv.Atoi(strings.TrimPrefix(name, "db"))
		if !strings.HasPrefix(name, "db") || err != nil {
			return ""
		}
		if n > max {
			max = n
		}
	}
	return fmt.Sprintf("db%d", max+1)
}

// removeAdded unprovisions and drops the server the test added (host dbN), and waits until the cluster
// has its one server again. It says whether nothing is left behind.
func (fa firstArming) removeAdded(tok, host string) bool {
	var added *cluster.ServerMonitor
	for _, sv := range fa.cl.GetServers() {
		if sv != nil && (strings.HasPrefix(sv.URL, host+".") || strings.HasPrefix(sv.URL, host+":")) {
			added = sv
		}
	}
	if added == nil {
		fa.logf("%s is not among the servers: nothing to remove", host)
		return true
	}
	url, id := added.URL, added.Id
	code, _, body, err := APIRequest(tok, http.MethodGet, "/api/clusters/"+fa.cl.Name+"/servers/"+id+"/actions/unprovision")
	if err != nil {
		fa.logf("unprovision of %s: %s (still running on the server side, waiting for it)", url, err)
	} else if code != http.StatusOK {
		return fa.fail("LEFTOVER: unprovision of %s answered %d %q", url, code, strings.TrimSpace(string(body)))
	}
	if !waitFor(5*time.Minute, func() bool { return !fa.answers(fa.server(url)) }) {
		return fa.fail("LEFTOVER: %s still answers 5 minutes after its unprovision", url)
	}
	code, _, body, err = APIRequest(tok, http.MethodGet, "/api/clusters/"+fa.cl.Name+"/actions/dropserver/"+id)
	if err != nil || code != http.StatusOK {
		return fa.fail("LEFTOVER: drop of %s answered %d %q (%v)", url, code, strings.TrimSpace(string(body)), err)
	}
	if !waitFor(firstArmingWait, func() bool { return fa.server(url) == nil && len(fa.cl.GetServers()) == 1 }) {
		return fa.fail("LEFTOVER: %s still among the servers after its drop", url)
	}
	fa.logf("%s unprovisioned and dropped: the cluster has its one server again", url)
	return true
}

// registeredReplicas lists the replicas registered on s (SHOW SLAVE HOSTS; SHOW REPLICAS on MySQL
// 8.0.22 and later), each as its columns, to compare a real replica with any other binlog reader.
func registeredReplicas(s *cluster.ServerMonitor) []string {
	if s == nil || s.Conn == nil || s.DBVersion == nil {
		return nil
	}
	query := "SHOW SLAVE HOSTS"
	if s.DBVersion.IsMySQLOrPercona() && s.DBVersion.GreaterEqual("8.0.22") {
		query = "SHOW REPLICAS"
	}
	rows, err := s.Conn.Queryx(query)
	if err != nil {
		return []string{"unreadable: " + err.Error()}
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		row := map[string]interface{}{}
		if rows.MapScan(row) != nil {
			continue
		}
		var cols []string
		for k, v := range row {
			if b, isBytes := v.([]byte); isBytes {
				v = string(b)
			}
			cols = append(cols, fmt.Sprintf("%s=%v", k, v))
		}
		sort.Strings(cols)
		out = append(out, strings.Join(cols, " "))
	}
	return out
}

// TestFirstArmingAddSecondServer: a second server added to a lone server armed without proof, then
// provisioned. Today the armed master stays master, the topology becomes master-slave, and the new server is
// attached under it by autorejoin (or stays standalone without it). The added server is unprovisioned and
// dropped at the end, whatever the result: the runner restores the configuration of one server, and a
// server left behind would be a provisioned service nothing declares.
func (regtest *RegTest) TestFirstArmingAddSecondServer(cl *cluster.Cluster, conf string, test *cluster.Test) (ok bool) {
	fa := firstArming{cl: cl, name: "testFirstArmingAddSecondServer"}
	if why := fa.shape(1, false); why != "" {
		test.SkipReason = why
		return false
	}
	s := cl.GetServers()[0]
	if len(s.Replications) > 0 {
		test.SkipReason = fmt.Sprintf("%s replicates (%s): not a lone server", s.URL, strings.Join(fa.links(s), ", "))
		return false
	}
	if cl.GetOrchestrator() != config.ConstOrchestratorOpenSVC {
		test.SkipReason = "the second server is provisioned through the OpenSVC orchestrator, the cluster has " + cl.GetOrchestrator()
		return false
	}
	if APIToken == nil || APIRequest == nil {
		test.SkipReason = "the runner gives no API access"
		return false
	}
	host := fa.nextDBHost()
	if host == "" {
		test.SkipReason = "the cluster's hosts are not named dbN (" + cl.Conf.Hosts + "): no name for the second server"
		return false
	}
	url := s.URL
	if !fa.armedWithoutProof(url) {
		return false
	}
	tok, err := APIToken(cl, config.GrantClusterCreateMonitor, config.GrantProvDBProvision, config.GrantProvDBUnprovision, config.GrantClusterDropMonitor)
	if err != nil {
		return fa.fail("no API user with %s, %s, %s and %s: %s", config.GrantClusterCreateMonitor, config.GrantProvDBProvision,
			config.GrantProvDBUnprovision, config.GrantClusterDropMonitor, err)
	}

	// the add, through the API as an operator adds a server
	code, _, body, err := APIRequest(tok, http.MethodGet, "/api/clusters/"+cl.Name+"/actions/addserver/"+host+"/3306")
	if err != nil {
		return fa.fail("add %s: %s", host, err)
	}
	if code == http.StatusConflict && strings.Contains(string(body), "plan pot") {
		test.SkipReason = "no room for a second server: " + strings.TrimSpace(string(body))
		return false
	}
	if code != http.StatusOK {
		return fa.fail("add %s answered %d %q", host, code, strings.TrimSpace(string(body)))
	}
	start := time.Now()
	fa.logf("%s:3306 added (%d)", host, code)
	defer func() {
		if !fa.removeAdded(tok, host) {
			ok = false
		}
	}()

	// the armed master through the rebuild of the monitors: never lost, then the current monitor of url
	var lost []string
	stale := time.Duration(0)
	kept := waitFor(firstArmingWait, func() bool {
		m := fa.cl.GetMaster()
		note := func(v string) {
			if len(lost) == 0 || lost[len(lost)-1] != v {
				lost = append(lost, v)
			}
		}
		switch {
		case m == nil:
			note("none")
		case m.URL != url:
			note(m.URL)
		case m != fa.server(url):
			stale = time.Since(start) // the master pointer is the monitor the rebuild released
		}
		return m != nil && m == fa.server(url) && fa.cl.GetTopology() == config.TopoMasterSlave
	})
	if len(lost) > 0 {
		return fa.fail("today the armed master stays master when a server is added; the master was %v at moments after the add", lost)
	}
	if !kept {
		got := "none"
		if m := fa.cl.GetMaster(); m != nil {
			got = m.URL
			if m != fa.server(url) {
				got += " (a released monitor)"
			}
		}
		return fa.fail("today the armed master %s is the master of the rebuilt monitors and the topology %s %s after the add; master %s, topology %s",
			url, config.TopoMasterSlave, firstArmingWait, got, fa.cl.GetTopology())
	}
	fa.logf("%s kept as master through the add (the released monitor was the master pointer until %s), topology %s",
		url, stale.Round(time.Second), fa.cl.GetTopology())
	if !waitFor(firstArmingWait, func() bool { return !fa.cl.StateMachine.IsInState("ERR00092") }) {
		return fa.fail("today ERR00092 closes once the topology is %s like the target, it stays open", fa.cl.GetTopology())
	}

	// the new server provisioned through the API; the call may outlive the client's timeout
	var added *cluster.ServerMonitor
	for _, sv := range fa.cl.GetServers() {
		if sv != nil && sv.URL != url {
			added = sv
		}
	}
	if added == nil {
		return fa.fail("%s is not among the cluster's servers after the add", host)
	}
	newURL := added.URL
	code, _, body, err = APIRequest(tok, http.MethodGet, "/api/clusters/"+cl.Name+"/servers/"+added.Id+"/actions/provision")
	if err != nil {
		fa.logf("provision of %s: %s (still running on the server side, waiting for it)", newURL, err)
	} else if code != http.StatusOK {
		return fa.fail("provision of %s answered %d %q", newURL, code, strings.TrimSpace(string(body)))
	}
	if !waitFor(10*time.Minute, func() bool {
		sv := fa.server(newURL)
		return sv != nil && !sv.IsDown() && sv.DBVersion != nil
	}) {
		return fa.fail("%s not up 10 minutes after its provision", newURL)
	}
	fa.logf("%s provisioned and up %s after the add", newURL, time.Since(start).Round(time.Second))

	// what the new server becomes, by autorejoin; the master must stay url all along
	settle := firstArmingQuiet
	if cl.Conf.Autorejoin {
		settle = 5 * time.Minute
	}
	attached := false
	for deadline := time.Now().Add(settle); time.Now().Before(deadline); time.Sleep(2 * time.Second) {
		if m := fa.cl.GetMaster(); m == nil || m.URL != url {
			got := "none"
			if m != nil {
				got = m.URL
			}
			return fa.fail("today the armed master stays master once the second server is up; the master is %s", got)
		}
		sv := fa.server(newURL)
		if sv != nil && sv.IsSlave && sv.GetReplicationMasterHost() != "" && strings.HasPrefix(url, sv.GetReplicationMasterHost()) {
			attached = true
			if !cl.Conf.Autorejoin {
				return fa.fail("autorejoin is off and %s was attached under %s", newURL, url)
			}
			break
		}
	}
	sv, m := fa.server(newURL), fa.server(url)
	if sv == nil || m == nil {
		return fa.fail("a server is no longer monitored")
	}
	io, sqlThread, lastErr := "", "", ""
	if ss := sv.SlaveStatus; ss != nil {
		io, sqlThread, lastErr = ss.SlaveIORunning.String, ss.SlaveSQLRunning.String, ss.LastSQLError.String
	}
	fa.logf("autorejoin %t: %s ends %s (replica %t of %q, io %q, sql %q, last error %q); %s has %d binlog dump thread(s), sessions %v, registered replicas %v",
		cl.Conf.Autorejoin, newURL, sv.State, sv.IsSlave, sv.GetReplicationMasterHost(), io, sqlThread, lastErr, url, m.BinlogDumpThreads,
		dumpSessions(m), registeredReplicas(m))
	if !cl.Conf.Autorejoin && !waitFor(firstArmingWait, func() bool { return fa.cl.StateMachine.IsInState("ERR00010") }) {
		return fa.fail("today ERR00010 is open on a master with a standalone second server, it is not")
	}
	tlsLogf(cl, "PASS %s: today a lone master armed without proof stays master when %s is added and provisioned (topology %s, ERR00092 closed); autorejoin %t, the new server attached under it: %t",
		fa.name, newURL, fa.cl.GetTopology(), cl.Conf.Autorejoin, attached)
	return true
}

// standalonePair says why the cluster is not two standalone servers under topology-target master-slave.
func (fa firstArming) standalonePair() string {
	if why := fa.shape(2, false); why != "" {
		return why
	}
	for _, s := range fa.cl.GetServers() {
		if s.IsSlave || len(s.Replications) > 0 {
			return fmt.Sprintf("%s replicates (%s): not two standalone servers", s.URL, strings.Join(fa.links(s), ", "))
		}
	}
	return ""
}

// noMasterAfterFreshStart runs a fresh start and checks that no master is armed for firstArmingQuiet,
// then that ERR00010 and ERR00012 are open. rereadBinlogMeta removes the binary log metadata first, so
// the start reads every binary log again through replication-manager's own binlog dump sessions.
func (fa firstArming) noMasterAfterFreshStart(rereadBinlogMeta bool) bool {
	if rereadBinlogMeta {
		for _, s := range fa.cl.GetServers() {
			f := s.GetDatabaseBasedir() + "/binary-logs.meta.json"
			if err := os.Remove(f); err != nil && !os.IsNotExist(err) {
				return fa.fail("remove %s: %s", f, err)
			}
		}
		fa.logf("binary log metadata removed: the start reads every binary log again")
	}
	fa.freshStart(*fa.cl.Conf)
	for deadline := time.Now().Add(firstArmingQuiet); time.Now().Before(deadline); time.Sleep(time.Second) {
		if m := fa.cl.GetMaster(); m != nil {
			return fa.fail("today no master is armed on two standalone servers after a fresh start: %s was (state %s, %d binlog dump thread(s) counted, sessions %v)",
				m.URL, m.State, m.BinlogDumpThreads, dumpSessions(m))
		}
	}
	if !fa.ticked() {
		return fa.fail("no monitoring tick ran in %s", firstArmingWait)
	}
	for _, k := range []string{"ERR00010", "ERR00012"} {
		if !fa.cl.StateMachine.IsInState(k) {
			return fa.fail("today %s is open on two standalone servers, it is not", k)
		}
	}
	for _, s := range fa.cl.GetServers() {
		fa.logf("%s %s, %d binary log file(s), %d binlog dump thread(s) counted", s.URL, s.State, s.BinaryLogFilesCount, s.BinlogDumpThreads)
	}
	fa.logf("no master for %s after the fresh start, ERR00010 and ERR00012 open", firstArmingQuiet)
	return true
}

// TestFirstArmingTwoStandalone: two standalone servers under topology-target master-slave get no master
// at a fresh start, replication-manager's own binlog readers included.
func (regtest *RegTest) TestFirstArmingTwoStandalone(cl *cluster.Cluster, conf string, test *cluster.Test) bool {
	fa := firstArming{cl: cl, name: "testFirstArmingTwoStandalone"}
	if why := fa.standalonePair(); why != "" {
		test.SkipReason = why
		return false
	}
	if m := cl.GetMaster(); m != nil {
		fa.logf("before the fresh start the master is %s (state %s)", m.URL, m.State)
	} else {
		fa.logf("before the fresh start the cluster has no master")
	}
	if !fa.noMasterAfterFreshStart(false) {
		return false
	}
	const rereads = 3
	for i := 0; i < rereads; i++ {
		if !fa.noMasterAfterFreshStart(true) {
			return false
		}
	}
	tlsLogf(cl, "PASS %s: today two standalone servers under topology-target master-slave get no master after %d fresh starts (%d with the binary logs read again), ERR00010 and ERR00012 open",
		fa.name, rereads+1, rereads)
	return true
}

// TestFirstArmingLoneChild: the server of a child cluster of one database is master by the one-server
// rule; its link from the parent is not the cluster's channel and is not read.
func (regtest *RegTest) TestFirstArmingLoneChild(cl *cluster.Cluster, conf string, test *cluster.Test) bool {
	fa := firstArming{cl: cl, name: "testFirstArmingLoneChild"}
	if why := fa.shape(1, false); why != "" {
		test.SkipReason = why
		return false
	}
	s := cl.GetServers()[0]
	if fa.foreignLinks(s) == 0 {
		test.SkipReason = fmt.Sprintf("%s has no replication from a parent cluster: not a child of one database", s.URL)
		return false
	}
	url := s.URL
	if !fa.armedWithoutProof(url) || !fa.loneMasterChecks() {
		return false
	}
	fa.logf("%s replicates through %s, the cluster reads its own channel %q: no replica, no replication read",
		url, strings.Join(fa.links(fa.server(url)), ", "), cl.Conf.MasterConn)
	fa.freshStart(*cl.Conf)
	if !fa.armedWithoutProof(url) || !fa.loneMasterChecks() {
		return false
	}
	tlsLogf(cl, "PASS %s: today the child's lone server %s is master by the one-server rule, its link from the parent not read, again after a fresh start", fa.name, url)
	return true
}

// TestFirstArmingStaleActivePassiveFlag: replication-active-passive = true left in a configuration makes
// the master-slave target active-passive and arms the first running server of two standalone ones.
func (regtest *RegTest) TestFirstArmingStaleActivePassiveFlag(cl *cluster.Cluster, conf string, test *cluster.Test) bool {
	fa := firstArming{cl: cl, name: "testFirstArmingStaleActivePassiveFlag"}
	if why := fa.standalonePair(); why != "" {
		test.SkipReason = why
		return false
	}
	target := cl.Conf.TopologyTarget
	stale := *cl.Conf
	stale.ActivePassive = true
	fa.logf("replication-active-passive = true with topology-target %q, as a configuration saved by 3.0 or by 3.1 up to 3.1.6 can carry it", target)
	fa.freshStart(stale)
	defer func() {
		restore := *cl.Conf
		restore.ActivePassive = false
		restore.TopologyTarget = target
		fa.freshStart(restore)
	}()
	if got := cl.GetTopologyTarget(); got != config.TopoActivePassive {
		return fa.fail("today the flag makes the target %s (a master-slave target reads as the default); the target is %s", config.TopoActivePassive, got)
	}
	fa.logf("target %s, topology-target in memory now %q", cl.GetTopologyTarget(), cl.Conf.TopologyTarget)
	armed := ""
	if !waitFor(firstArmingWait, func() bool {
		if m := cl.GetMaster(); m != nil {
			armed = m.URL
		}
		return armed != ""
	}) {
		return fa.fail("today the active-passive target arms the first running server: no master after %s", firstArmingWait)
	}
	if !fa.armedWithoutProof(armed) {
		return false
	}
	tlsLogf(cl, "PASS %s: today replication-active-passive = true turns topology-target %q into %s and arms %s, without proof",
		fa.name, target, config.TopoActivePassive, armed)
	return true
}
