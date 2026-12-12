// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package regtest

import (
	"fmt"
	"time"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/dbhelper"
)

// The proof that arms a master when none is known (#2508). With no known master, the topology
// discovery arms a server only when every replica of the cluster replicates from it; a binlog dump
// thread count on a server (replication-manager's own binlog readers, a CDC, a backup tool) is no
// replica and arms nothing:
//
//   - testFirstArmingDumpCountAlone: two standalone servers, no master. The binary logs of the second
//     one are rotated (300 at a time) so that replication-manager's binlog metadata reader reads the
//     new files through binlog dump sessions on it. The monitor counts them and must arm nothing: no
//     master, the server still read-only, ERR00012 open. A replication-manager without the fix arms
//     that server and opens it to writes: the test fails there.
//   - testFirstArmingReplicaProof: a master and its replicas. A fresh start arms the master again on
//     the first monitoring pass or the next one; with the replicas' IO threads stopped (no binlog dump
//     thread on the master), a fresh start still arms it, from the source host and port the replicas
//     are set to. It passes with and without the fix. On PostgreSQL (pg-stream, pg-logical) the first
//     part only: a standby has no IO thread to stop.
//   - testFirstArmingSlotsAlone: PostgreSQL WAL streaming, a primary and its standby. The standby is
//     stopped and the primary keeps one unused replication slot, which the WAL sender count counts. A
//     fresh start must arm nothing (no standby names the primary); the standby started again, the
//     primary is armed from it. A replication-manager without the fix arms the primary from the slot.

const firstArmingRotations = 300 // the rotations that kept the binlog reader busy on a test cluster

// liveReadOnly is the read_only variable of s as the server answers it now (the monitor's flag is
// the last check's).
func liveReadOnly(s *cluster.ServerMonitor) (bool, error) {
	var ro int
	err := s.Conn.Get(&ro, "SELECT @@global.read_only")
	return ro == 1, err
}

// TestFirstArmingDumpCountAlone: replication-manager's binlog reader connects to a standalone server;
// the binlog dump threads it opens must not arm that server as master nor open it to writes.
func (regtest *RegTest) TestFirstArmingDumpCountAlone(cl *cluster.Cluster, conf string, test *cluster.Test) bool {
	fa := firstArming{cl: cl, name: "testFirstArmingDumpCountAlone"}
	if why := fa.standalonePair(); why != "" {
		test.SkipReason = why
		return false
	}
	if m := cl.GetMaster(); m != nil {
		fa.logf("a master is armed (%s, state %s): a fresh start first", m.URL, m.State)
	}
	if !fa.noMasterAfterFreshStart() {
		return false
	}
	url := cl.GetServers()[1].URL
	s := fa.server(url)
	if s == nil || s.Conn == nil {
		return fa.fail("%s has no connection", url)
	}
	ro, err := liveReadOnly(s)
	if err != nil {
		return fa.fail("read_only of %s: %s", url, err)
	}
	if !ro {
		if _, err := s.SetReadOnly(); err != nil {
			return fa.fail("set read_only on %s: %s", url, err)
		}
		defer func() {
			if s := fa.server(url); s != nil && s.Conn != nil {
				if err := s.SetReadWrite(); err != nil {
					fa.logf("read_only of %s not set back off: %s", url, err)
				}
			}
		}()
	}
	fa.logf("%s read_only on, no master: its binary logs are rotated so that replication-manager's binlog reader reads them", url)

	counted := 0
	var sessions, registered []string
	for round := 1; round <= 3 && counted == 0; round++ {
		s = fa.server(url)
		for i := 0; i < firstArmingRotations; i++ {
			if _, err := dbhelper.FlushBinaryLogs(s.Conn); err != nil {
				return fa.fail("FLUSH BINARY LOGS on %s: %s", url, err)
			}
		}
		fa.logf("round %d: %d binary log rotations on %s", round, firstArmingRotations, url)
		// watched until the reader is done: counted at least once, then counted no more
		deadline := time.Now().Add(firstArmingWait)
		for time.Now().Before(deadline) {
			s = fa.server(url)
			if m := cl.GetMaster(); m != nil {
				ro, _ := liveReadOnly(s)
				return fa.fail("%s armed as master with no replica in the cluster, from %d binlog dump thread(s) counted (sessions %v, registered %v), read_only %t",
					m.URL, m.BinlogDumpThreads, dumpSessions(m), registeredReplicas(m), ro)
			}
			if n := s.BinlogDumpThreads; n > 0 {
				if n > counted {
					counted = n
				}
				if len(sessions) == 0 {
					sessions, registered = dumpSessions(s), registeredReplicas(s)
				}
			} else if counted > 0 {
				break
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
	if counted == 0 {
		return fa.fail("replication-manager's binlog reader was never counted on %s after 3 x %d rotations: the case was not reproduced", url, firstArmingRotations)
	}
	fa.logf("%s: up to %d binlog dump thread(s) counted (sessions %v, registered %v)", url, counted, sessions, registered)
	if !fa.ticked() {
		return fa.fail("no monitoring tick ran in %s", firstArmingWait)
	}
	if m := cl.GetMaster(); m != nil {
		return fa.fail("%s armed as master after the binlog reader left, with no replica in the cluster", m.URL)
	}
	if ro, err := liveReadOnly(fa.server(url)); err != nil || !ro {
		return fa.fail("%s opened to writes (read_only %t, %v) with no replica in the cluster", url, ro, err)
	}
	if !cl.StateMachine.IsInState("ERR00012") {
		return fa.fail("ERR00012 (no master) is not open")
	}
	tlsLogf(cl, "PASS %s: %d binlog dump thread(s) of replication-manager's binlog reader on %s armed nothing: no master, read_only kept, ERR00012 open", fa.name, counted, url)
	return true
}

// replicatedShape says why the cluster is not a master with replicas (two servers or more, MariaDB or
// MySQL, topology-target master-slave, every other server a replica of the master on the cluster's
// channel with its threads running), "" when it is.
func (fa firstArming) replicatedShape() string {
	servers := fa.cl.GetServers()
	if len(servers) < 2 {
		return "needs two database servers or more"
	}
	if fa.postgres() {
		if why := fa.postgresShape(len(servers)); why != "" {
			return why
		}
	} else if why := fa.shape(len(servers), false); why != "" {
		return why
	}
	m := fa.cl.GetMaster()
	if m == nil {
		return "no master is armed"
	}
	for _, s := range servers {
		if s.URL == m.URL {
			continue
		}
		if !s.IsSlave || !s.IsIOThreadRunning() || !s.IsSQLThreadRunning() {
			return s.URL + " is not a running replica: " + fa.linksText(s)
		}
		if src, _ := fa.cl.GetMasterFromReplication(s); src == nil || src.URL != m.URL {
			return s.URL + " does not replicate from the master " + m.URL + ": " + fa.linksText(s)
		}
	}
	return ""
}

// postgres: the cluster declares a PostgreSQL replication topology.
func (fa firstArming) postgres() bool {
	t := fa.cl.GetTopologyTarget()
	return t == config.TopoMasterSlavePgStream || t == config.TopoMasterSlavePgLog
}

// postgresShape says why the cluster is not n PostgreSQL servers under a PostgreSQL replication target,
// every one answering, "" when it is.
func (fa firstArming) postgresShape(n int) string {
	if got := len(fa.cl.GetServers()); got != n {
		return fmt.Sprintf("needs exactly %d database server(s), the cluster has %d", n, got)
	}
	if !fa.postgres() {
		return "needs topology-target master-slave-pg-stream or master-slave-pg-logical, the cluster has " + fa.cl.GetTopologyTarget()
	}
	if !waitFor(firstArmingWait, func() bool {
		for _, s := range fa.cl.GetServers() {
			if !fa.answers(s) {
				return false
			}
		}
		return true
	}) {
		return "a database server is not up"
	}
	for _, s := range fa.cl.GetServers() {
		if !s.DBVersion.IsPostgreSQL() {
			return s.URL + " is not PostgreSQL"
		}
	}
	return ""
}

func (fa firstArming) linksText(s *cluster.ServerMonitor) string {
	links := fa.links(s)
	if len(links) == 0 {
		return "no replication"
	}
	text := links[0]
	for _, l := range links[1:] {
		text += ", " + l
	}
	return text
}

// armedAfterFreshStart runs a fresh start and waits until a master is armed: it must be the server at
// url. It returns the monitoring ticks counted from the fresh start to the arming (the fresh start
// resets the tick counter: it is read after it).
func (fa firstArming) armedAfterFreshStart(url string) (int64, bool) {
	fa.freshStart(*fa.cl.Conf)
	from := fa.cl.StateMachine.GetHeartbeats()
	if !waitFor(firstArmingWait, func() bool { return fa.cl.GetMaster() != nil }) {
		return 0, fa.fail("no master armed %s after the fresh start", firstArmingWait)
	}
	ticks := fa.cl.StateMachine.GetHeartbeats() - from
	if m := fa.cl.GetMaster(); m.URL != url {
		return ticks, fa.fail("%s armed as master after the fresh start, the master was %s", m.URL, url)
	}
	return ticks, true
}

// TestFirstArmingReplicaProof: the replicas arm their master after a fresh start, their IO threads
// running (binlog dump threads on the master) or stopped (none).
func (regtest *RegTest) TestFirstArmingReplicaProof(cl *cluster.Cluster, conf string, test *cluster.Test) (ok bool) {
	fa := firstArming{cl: cl, name: "testFirstArmingReplicaProof"}
	if why := fa.replicatedShape(); why != "" {
		test.SkipReason = why
		return false
	}
	master := cl.GetMaster().URL
	var replicas []string
	for _, s := range cl.GetServers() {
		if s.URL != master {
			replicas = append(replicas, s.URL)
		}
	}
	fa.logf("master %s, replicas %v", master, replicas)

	// 1. replication running: the master has its replicas' binlog dump threads
	ticks, armed := fa.armedAfterFreshStart(master)
	if !armed {
		return false
	}
	if ticks > 3 {
		return fa.fail("%s armed %d monitoring ticks after the fresh start, the first pass or the next one expected", master, ticks)
	}
	fa.logf("replication running: %s armed again %d monitoring tick(s) after the fresh start", master, ticks)
	if !waitFor(firstArmingWait, func() bool { return fa.replicatedShape() == "" }) {
		return fa.fail("the replicas are not attached again after the fresh start: %s", fa.replicatedShape())
	}
	if fa.postgres() {
		tlsLogf(cl, "PASS %s: %s armed again from its standbys or subscribers after a fresh start (PostgreSQL: no IO thread to stop)", fa.name, master)
		return true
	}

	// 2. the replicas' IO threads stopped: no binlog dump thread on the master, the replicas still
	// set to it
	stopped := []string{}
	defer func() {
		for _, url := range stopped {
			s := fa.server(url)
			if s == nil || s.Conn == nil {
				fa.logf("%s: replication not started again, no connection", url)
				continue
			}
			if _, err := s.ReplicationLink().StartCopyEvents(cluster.LinkByTest); err != nil {
				fa.logf("%s: replication not started again: %s", url, err)
				ok = false
			}
		}
		if len(stopped) > 0 && !waitFor(firstArmingWait, func() bool { return fa.replicatedShape() == "" }) {
			fa.logf("the replicas are not running again: %s", fa.replicatedShape())
			ok = false
		}
	}()
	for _, url := range replicas {
		s := fa.server(url)
		if _, err := s.ReplicationLink().StopCopyEvents(cluster.LinkByTest); err != nil {
			return fa.fail("stop the IO thread of %s: %s", url, err)
		}
		stopped = append(stopped, url)
	}
	if !waitFor(firstArmingWait, func() bool {
		m := fa.server(master)
		return m != nil && m.BinlogDumpThreads == 0 && len(dumpSessions(m)) == 0
	}) {
		m := fa.server(master)
		return fa.fail("%s still has binlog dump threads with its replicas' IO threads stopped: %d counted, sessions %v", master, m.BinlogDumpThreads, dumpSessions(m))
	}
	ticks, armed = fa.armedAfterFreshStart(master)
	if !armed {
		return false
	}
	if ticks > 3 {
		return fa.fail("%s armed %d monitoring ticks after the fresh start with the IO threads stopped, the first pass or the next one expected", master, ticks)
	}
	fa.logf("IO threads stopped, no binlog dump thread: %s armed again from its replicas %d monitoring tick(s) after the fresh start", master, ticks)
	tlsLogf(cl, "PASS %s: %s armed again from its replicas after a fresh start, replication running and IO threads stopped", fa.name, master)
	return true
}

// firstArmingSlot is the unused replication slot testFirstArmingSlotsAlone leaves on the primary.
const firstArmingSlot = "repman_first_arming_probe"

// TestFirstArmingSlotsAlone: an unused replication slot on a PostgreSQL primary whose standby is stopped
// is no standby: a fresh start must arm nothing; the standby started again arms its primary.
func (regtest *RegTest) TestFirstArmingSlotsAlone(cl *cluster.Cluster, conf string, test *cluster.Test) (ok bool) {
	fa := firstArming{cl: cl, name: "testFirstArmingSlotsAlone"}
	if fa.cl.GetTopologyTarget() != config.TopoMasterSlavePgStream {
		test.SkipReason = "needs topology-target master-slave-pg-stream, the cluster has " + fa.cl.GetTopologyTarget()
		return false
	}
	if why := fa.postgresShape(2); why != "" {
		test.SkipReason = why
		return false
	}
	if why := fa.replicatedShape(); why != "" {
		test.SkipReason = why
		return false
	}
	primary := cl.GetMaster().URL
	var standby string
	for _, s := range cl.GetServers() {
		if s.URL != primary {
			standby = s.URL
		}
	}
	p := fa.server(primary)
	if _, err := p.Conn.Exec("SELECT pg_create_physical_replication_slot($1)", firstArmingSlot); err != nil {
		return fa.fail("create the replication slot %s on %s: %s", firstArmingSlot, primary, err)
	}
	stopped := false
	defer func() {
		if p := fa.server(primary); p != nil && p.Conn != nil {
			if _, err := p.Conn.Exec("SELECT pg_drop_replication_slot(slot_name) FROM pg_replication_slots WHERE slot_name = $1 AND NOT active", firstArmingSlot); err != nil {
				fa.logf("replication slot %s not dropped on %s: %s", firstArmingSlot, primary, err)
				ok = false
			}
		}
		if !stopped {
			return
		}
		if err := cl.StartDatabaseService(fa.server(standby)); err != nil {
			fa.logf("%s not started again: %s", standby, err)
			ok = false
			return
		}
		if !waitFor(3*firstArmingWait, func() bool { return fa.replicatedShape() == "" }) {
			fa.logf("%s does not stream from %s again: %s", standby, primary, fa.replicatedShape())
			ok = false
			return
		}
		fa.logf("%s streams from %s again, %s armed (master %s)", standby, primary, primary, cl.GetMaster().URL)
	}()
	if err := cl.StopDatabaseService(fa.server(standby)); err != nil {
		return fa.fail("stop %s: %s", standby, err)
	}
	stopped = true
	if !waitFor(3*firstArmingWait, func() bool {
		s, p := fa.server(standby), fa.server(primary)
		return s != nil && (s.Conn == nil || s.Conn.Ping() != nil) && p != nil && p.BinlogDumpThreads == 1
	}) {
		return fa.fail("%s not down with one WAL sender or slot counted on %s (%d counted)", standby, primary, fa.server(primary).BinlogDumpThreads)
	}
	fa.logf("%s stopped, %s keeps only the unused replication slot %s: 1 counted", standby, primary, firstArmingSlot)
	// the slot alone, with no saved master: a restart re-declares the saved primary (#2508 rule 3)
	cl.ForgetSavedMaster()
	fa.freshStart(*cl.Conf)
	for deadline := time.Now().Add(firstArmingQuiet); time.Now().Before(deadline); time.Sleep(time.Second) {
		if m := cl.GetMaster(); m != nil {
			return fa.fail("%s armed as master with no standby, from %d WAL sender(s) or unused slot(s) counted", m.URL, m.BinlogDumpThreads)
		}
	}
	if !fa.ticked() {
		return fa.fail("no monitoring tick ran in %s", firstArmingWait)
	}
	if !cl.StateMachine.IsInState("ERR00012") {
		return fa.fail("ERR00012 (no master) is not open")
	}
	fa.logf("no master for %s after the fresh start with only an unused slot on %s, ERR00012 open", firstArmingQuiet, primary)
	tlsLogf(cl, "PASS %s: an unused replication slot on %s armed nothing with its standby stopped", fa.name, primary)
	return true
}
