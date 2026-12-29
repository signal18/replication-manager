// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package regtest

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/version"
)

// TestBinlogPurgeBudget (#2707): the monitor's automatic purge of the primary's binary logs, on a server that
// has no size limit of its own, removes exactly the files beyond force-binlog-purge-total-size and keeps
// the replicas replicating.
//
// The test never sends a PURGE and calls no purge function: it grows the primary's binary logs past 1 GiB,
// turns force-binlog-purge on in memory and watches SHOW BINARY LOGS. The path under test is the monitor's
// own: CheckBinaryLogs, ForcePurgeBinlogs, JobBinlogPurgeMaster, PurgeBinlogTo, dbhelper.PurgeBinlogTo.
//
// Named-only (not in ALL, not in testTargets). It runs only on a cluster the operator declared disposable
// (REPMAN_REGTEST_DISPOSABLE_CLUSTERS, in the environment of the server process), active, healthy,
// master-slave with at least one replica, on MariaDB before 11.4 or MySQL/Percona 8.4, with
// prov-db-apply-dynamic-config, force-binlog-purge and backup-binlogs off, no binlog-rotation-script, a
// monitoring-ticker of 60s at most, and no backup, restore, reseed or binary log copy. Anything else is a
// SKIP, before anything is changed. It purges the primary's whole binary log history older than the budget.
// The settings are set in memory; the runner restores the configuration. The schema it writes is its own; the
// purge removes binary logs, not that schema.
//
// Limits, inherited from the product and not changed here. They are contained only by a disposable fixture
// that is the run's alone, whose binary log history is lost on purpose:
//   - The monitor reaches the purge through three detached calls (CheckBinaryLogs, ForcePurgeBinlogs,
//     JobBinlogPurgeMaster) and a plain in-progress flag. Jobs are not serialized, one can clear the flag
//     while another runs, and false does not mean that none runs: the wait in the cleanup is a courtesy. A
//     late job already past its enable check can read the fixture's restored budget; how far that goes was
//     not established.
//   - On a standby the refresh of the replicas' positions returns early; that does not veto the job. The job
//     checks failover, enablement and role itself and stops at the oldest position the monitor recorded,
//     which is not an atomic reading of the live ones.
//   - A stable fixture with stable observed inputs gives the same boundary; that is no unconditional
//     guarantee. The checks before each write are not atomic with the statement.
//   - The tick count and the monitor's binary log list are readiness heuristics, not snapshots and not proof
//     that a job ended: the verdict is what the servers answer.
//
// No replica is made to need a file older than the budget keeps: the test does not show that a replica's
// position constrains a purge by budget.
//
// Runtime prerequisites of the fixture, which the test cannot check:
//   - Disk: the primary's binary logs overrun the 1 GiB budget before the purge (about 1.4 GiB written, more
//     when older logs are small), and each replica's relay and binary logs grow with them and are not purged
//     here. No free space is measured.
//   - A clean binary log copy queue: the cluster is provisioned for this test, or has never copied a binary
//     log. The queue is private: an open WARN0257 refuses the run, its absence does not prove the queue empty
//     (and monitoring-ignore-errors can hide it). A file still queued would hold the purge.
//
// Nothing here has been verified on a running cluster.
//
// The MySQL/Percona 8.4 statements (SHOW REPLICA STATUS and its columns) follow the existing source
// (utils/dbhelper): they were not verified on a running server when this test was written.
//
// Outcomes, in the RESULT line: SKIP (SkipReason); SETUP_INVALID (the scenario could not be established or
// something else changed it: not a finding); ASSERTION_FAILED; CLEANUP_FAILED; TOPOLOGY_FAILED; PASS.
//
// Run by name: /api/clusters/<cluster>/tests/actions/run/testBinlogPurgeBudget
func (regtest *RegTest) TestBinlogPurgeBudget(cl *cluster.Cluster, conf string, test *cluster.Test) bool {
	if why := binlogPurgeSkip(cl); why != "" {
		test.SkipReason = why
		return false
	}
	r := &binlogPurgeRun{cl: cl, started: time.Now(), evidence: map[string]any{}}
	r.run()
	r.report()
	return r.class() == "PASS"
}

const (
	binlogPurgeBudgetGB    = 1
	binlogPurgeLimit       = uint64(binlogPurgeBudgetGB) << 30
	binlogPurgeMargin      = uint64(16) << 20  // distance of both suffix sums from the limit
	binlogPurgeMinRemoved  = 3                 // files the purge must remove
	binlogPurgeRotateAt    = uint64(120) << 20 // FLUSH BINARY LOGS once the current file is this big
	binlogPurgeMinMaxSize  = uint64(128) << 20 // max_binlog_size needed: the test rotates first
	binlogPurgeChunk       = 1 << 20           // bytes of one row
	binlogPurgeMaxPayload  = uint64(2) << 30   // random bytes inserted, at most
	binlogPurgeMaxTotal    = uint64(8) << 30   // binary logs on the primary, at most
	binlogPurgeMaxFiles    = 1000
	binlogPurgeMaxTicker   = 60               // monitoring-ticker, seconds, at most
	binlogPurgeMaxTickWait = 20 * time.Minute // whatever the ticker says, no wait on ticks is longer
	binlogPurgeFillTimeout = 20 * time.Minute
	binlogPurgeSyncTimeout = 10 * time.Minute
	binlogPurgeControl     = 5 // monitor ticks watched with the purge off
)

type binlogFile = dbhelper.BinaryLogFile

func binlogNames(files []binlogFile) []string {
	out := make([]string, len(files))
	for i, f := range files {
		out[i] = f.Name
	}
	return out
}

func binlogTotal(files []binlogFile) uint64 {
	var total uint64
	for _, f := range files {
		total += f.Size
	}
	return total
}

// binlogPurgeListProblem is why a list cannot be used, "" when it can. The product's purge job orders the
// files by name and rebuilds a replica's file as basename.%06d: one basename, that spelling, and number
// order equal to name order are needed for the boundary computed here to be its boundary.
func binlogPurgeListProblem(files []binlogFile) string {
	if len(files) == 0 || len(files) > binlogPurgeMaxFiles {
		return fmt.Sprintf("%d binary logs listed, 1 to %d supported", len(files), binlogPurgeMaxFiles)
	}
	var total, previous uint64
	base := ""
	for i, f := range files {
		if err := dbhelper.ValidateFilename(f.Name); err != nil {
			return err.Error()
		}
		prefix, digits, _ := strings.Cut(f.Name, ".")
		n, err := strconv.ParseUint(digits, 10, 64)
		if err != nil || f.Name != fmt.Sprintf("%s.%06d", prefix, n) {
			return "unsupported binary log name " + f.Name
		}
		if i == 0 {
			base = prefix
		} else if prefix != base || n <= previous || f.Name <= files[i-1].Name {
			return fmt.Sprintf("binary logs out of order or of another basename: %s after %s", f.Name, files[i-1].Name)
		}
		previous = n
		// compared before the addition: the sum cannot wrap
		if f.Size > binlogPurgeMaxTotal-total {
			return fmt.Sprintf("the binary logs take over %d bytes", binlogPurgeMaxTotal)
		}
		total += f.Size
	}
	return ""
}

// binlogPurgeBoundary is the oldest file a budget of limit bytes keeps (files oldest first): the first one
// from which the remaining files add up to limit at most; a sum equal to the limit is kept. It is usable
// only when at least minRemoved files are older and both that sum and the sum with one more older file are
// margin away from the limit, so bytes written meanwhile do not move the boundary.
func binlogPurgeBoundary(files []binlogFile, limit, margin uint64, minRemoved int) (int, bool) {
	suffix := binlogTotal(files)
	for idx := range files {
		if suffix <= limit {
			ok := idx >= minRemoved && idx > 0 && suffix+margin <= limit && suffix+files[idx-1].Size >= limit+margin
			return idx, ok
		}
		suffix -= files[idx].Size
	}
	return len(files), false
}

type binlogListState int

const (
	binlogListPending binlogListState = iota // nothing removed yet, or less than expected
	binlogListExact                          // the files before the boundary are gone, all others are there
	binlogListOver                           // the boundary or a newer file is gone
	binlogListChanged                        // not a tail of the list before: a rotation, a reset
)

// binlogPurgeListState compares the list observed now with the list before the purge was enabled.
func binlogPurgeListState(before, now []string, boundary int) binlogListState {
	first := len(before) - len(now)
	if len(now) == 0 || first < 0 || !slices.Equal(before[first:], now) {
		return binlogListChanged
	}
	switch {
	case first < boundary:
		return binlogListPending
	case first == boundary:
		return binlogListExact
	}
	return binlogListOver
}

// binlogRetained says the file a replica reads is one the purge keeps.
func binlogRetained(before []string, boundary int, readFile string) bool {
	i := slices.Index(before, readFile)
	return i >= 0 && i >= boundary
}

// binlogPurgeVersionApplies: the versions on which replication-manager's master job does the purge.
func binlogPurgeVersionApplies(v *version.Version) bool {
	switch {
	case v == nil:
		return false
	case v.IsMariaDB():
		return !v.GreaterEqual("11.4")
	case v.IsMySQLOrPercona():
		return v.Major == 8 && v.Minor == 4
	}
	return false
}

// binlogPurgeVariablesSkip is why the server's own settings do not allow the test, "" when they do: the
// server must not purge by itself (expiry under a day, a space limit), and its files and packets must be
// large enough for the test's writes.
func binlogPurgeVariablesSkip(vars map[string]string) string {
	if v := vars["log_bin"]; v != "ON" {
		return fmt.Sprintf("log_bin is %q", v)
	}
	if s, ok := vars["binlog_expire_logs_seconds"]; ok {
		if !binlogExpiryOutlastsTheRun(s) {
			return "the server expires binary logs within a day (binlog_expire_logs_seconds=" + s + ")"
		}
	} else {
		d, err := strconv.ParseFloat(vars["expire_logs_days"], 64)
		if err != nil || (d != 0 && d < 1) {
			return fmt.Sprintf("the server's binary log expiry is unknown or under a day (expire_logs_days=%q)", vars["expire_logs_days"])
		}
	}
	if s, ok := vars["binlog_space_limit"]; ok && s != "0" {
		return "the server purges binary logs by size itself (binlog_space_limit=" + s + ")"
	}
	if n, err := strconv.ParseUint(vars["max_binlog_size"], 10, 64); err != nil || n < binlogPurgeMinMaxSize {
		return fmt.Sprintf("max_binlog_size %q is under %d", vars["max_binlog_size"], binlogPurgeMinMaxSize)
	}
	if n, err := strconv.ParseUint(vars["max_allowed_packet"], 10, 64); err != nil || n < 4*binlogPurgeChunk {
		return fmt.Sprintf("max_allowed_packet %q is under %d", vars["max_allowed_packet"], 4*binlogPurgeChunk)
	}
	return ""
}

// binlogPurgeMembers is why the monitored servers are not exactly master and replicas, "" when they are.
// It does not look at their health: a replica the purge broke must not pass for a disturbance.
func binlogPurgeMembers(cl *cluster.Cluster, master *cluster.ServerMonitor, replicas []*cluster.ServerMonitor) string {
	servers := slices.Clone(cl.Servers)
	if master == nil || cl.GetMaster() != master {
		return "no primary, or another one"
	}
	if len(replicas) < 1 || len(servers) != len(replicas)+1 {
		return fmt.Sprintf("a primary and replicas only needed (%d servers, %d replicas)", len(servers), len(replicas))
	}
	for _, s := range append([]*cluster.ServerMonitor{master}, replicas...) {
		if s == nil || !slices.Contains(servers, s) {
			return "a primary or replica is not one of the monitored servers"
		}
	}
	for i, s := range servers {
		switch {
		case s == nil:
			return "a monitored server is missing"
		case slices.Contains(servers[:i], s) || (s != master && !slices.Contains(replicas, s)):
			return s.URL + " is neither the primary nor one of the replicas, or is listed twice"
		case s.IsIgnored() || s.IsMaintenance:
			return s.URL + " is ignored or in maintenance"
		}
	}
	return ""
}

// binlogPurgeHealth is why the primary and replicas are not all up in their roles, "" when they are. A late
// replica is healthy: it is what the test's writes can make of one.
func binlogPurgeHealth(cl *cluster.Cluster, master *cluster.ServerMonitor, replicas []*cluster.ServerMonitor) string {
	if master.Conn == nil || master.IsDown() || master.State != config.ConstStateMaster {
		return master.URL + " is down, not connected or not in the primary state: " + master.State
	}
	slaves := cl.GetSlaves()
	if len(slaves) != len(replicas) {
		return fmt.Sprintf("%d replicas, %d needed", len(slaves), len(replicas))
	}
	for _, s := range replicas {
		switch {
		case !slices.Contains(slaves, s):
			return s.URL + " is no longer a replica"
		case s.Conn == nil || s.IsDown() || (s.State != config.ConstStateSlave && s.State != config.ConstStateSlaveLate):
			return s.URL + " is down, not connected or not in a replica state: " + s.State
		}
	}
	return ""
}

// binlogPurgeBusy is the backup, restore or binary log copy that runs or waits, "" when none does.
func binlogPurgeBusy(cl *cluster.Cluster) string {
	if cl.IsInBackup() {
		return "a backup is running"
	}
	for _, s := range cl.Servers {
		switch {
		case s == nil:
		case s.HasAnyReseedingState():
			return s.URL + ": a restore or reseed is in progress"
		case s.IsBackingUpBinaryLog:
			return s.URL + ": a binary log copy is running"
		case cl.StateMachine.IsInState("WARN0257@" + s.URL):
			return s.URL + ": binary log copies are waiting (WARN0257)"
		}
	}
	return ""
}

// binlogPurgeSkip is why the test does not apply, "" when it does. It only reads.
func binlogPurgeSkip(cl *cluster.Cluster) string {
	if !disposableClusterListed(os.Getenv(taggedRejoinDisposableEnv), cl.Name) {
		return "the cluster is not declared disposable (" + taggedRejoinDisposableEnv + " in the environment of the replication-manager server process): the test purges the primary's binary logs"
	}
	master := cl.GetMaster()
	switch {
	case !cl.IsActive():
		return "this replication-manager is not the active one"
	case master == nil:
		return "no primary"
	case cl.GetTopologyTarget() != config.TopoMasterSlave || cl.GetTopology() != config.TopoMasterSlave:
		return fmt.Sprintf("master-slave needed: topology-target %s, discovered %s", cl.GetTopologyTarget(), cl.GetTopology())
	case cl.IsInFailover():
		return "a failover or switchover is in progress"
	case cl.Conf.ProvDBApplyDynamicConfig:
		return "prov-db-apply-dynamic-config is on: the plan's binary log size overrides the budget"
	case cl.Conf.ForceBinlogPurge:
		return "force-binlog-purge is on already: the test starts with the automatic purge off"
	case cl.Conf.BackupBinlogs:
		return "backup-binlogs is on: a binary log still to copy holds the purge"
	case cl.Conf.BinlogRotationScript != "":
		return "a binlog-rotation-script is configured: the test's rotations would run it"
	case cl.Conf.MxsBinlogOn:
		return "maxscale-binlog is on"
	case cl.Conf.MonitoringTicker > binlogPurgeMaxTicker:
		return fmt.Sprintf("monitoring-ticker %d is over %d seconds", cl.Conf.MonitoringTicker, binlogPurgeMaxTicker)
	}
	replicas := slices.Clone(cl.GetSlaves())
	if why := binlogPurgeMembers(cl, master, replicas); why != "" {
		return why
	}
	if why := binlogPurgeHealth(cl, master, replicas); why != "" {
		return why
	}
	if why := binlogPurgeBusy(cl); why != "" {
		return why
	}
	for _, s := range cl.Servers {
		if !binlogPurgeVersionApplies(s.DBVersion) {
			return s.URL + ": MariaDB before 11.4 or MySQL/Percona 8.4 needed"
		}
	}
	vars, err := binlogPurgeVariables(master)
	if err != nil {
		return "the primary's binary log settings cannot be read: " + err.Error()
	}
	if why := binlogPurgeVariablesSkip(vars); why != "" {
		return why
	}
	for _, s := range replicas {
		if _, err := binlogPurgeReplica(s, master); err != nil {
			return err.Error()
		}
	}
	return ""
}

func binlogPurgeVariables(s *cluster.ServerMonitor) (map[string]string, error) {
	rows, err := rcRows(s, "SHOW GLOBAL VARIABLES WHERE Variable_name IN ('log_bin', 'binlog_expire_logs_seconds', 'expire_logs_days', 'binlog_space_limit', 'max_binlog_size', 'max_allowed_packet')")
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, m := range rows {
		out[strings.ToLower(m["Variable_name"])] = m["Value"]
	}
	return out, nil
}

// binlogPurgeReplica reads the one replication channel of a replica from the server, and returns the
// primary's file its IO thread reads; an unhealthy or unexpected channel is an error.
// Not dbhelper's status reads: none takes a context, so none has a deadline, and GetChannelSlaveStatus sends
// SHOW SLAVE STATUS to MariaDB, which does not list every channel. rcRows bounds the query.
func binlogPurgeReplica(s, master *cluster.ServerMonitor) (string, error) {
	query, name, host, port, file, ioRun, sqlRun := "SHOW ALL SLAVES STATUS", "Connection_name", "Master_Host", "Master_Port", "Master_Log_File", "Slave_IO_Running", "Slave_SQL_Running"
	if s.DBVersion.IsMySQLOrPerconaGreater84() {
		query, name, host, port, file, ioRun, sqlRun = "SHOW REPLICA STATUS", "Channel_Name", "Source_Host", "Source_Port", "Source_Log_File", "Replica_IO_Running", "Replica_SQL_Running"
	}
	rows, err := rcRows(s, query)
	if err != nil {
		return "", fmt.Errorf("replication status of %s: %w", s.URL, err)
	}
	if len(rows) != 1 {
		return "", fmt.Errorf("%s has %d replication channels, one needed", s.URL, len(rows))
	}
	m := rows[0]
	if m[name] != s.ReplicationSourceName || m[port] != master.Port || (m[host] != master.Host && m[host] != master.IP) {
		return "", fmt.Errorf("%s does not replicate from %s on the managed channel: channel %q from %s:%s", s.URL, master.URL, m[name], m[host], m[port])
	}
	if m[ioRun] != "Yes" || m[sqlRun] != "Yes" || m["Last_IO_Errno"] != "0" || m["Last_SQL_Errno"] != "0" {
		return "", fmt.Errorf("replication of %s is not healthy: IO %s (error %s), SQL %s (error %s)", s.URL, m[ioRun], m["Last_IO_Errno"], m[sqlRun], m["Last_SQL_Errno"])
	}
	return m[file], nil
}

// ---- the run

type binlogPurgeRun struct {
	cl      *cluster.Cluster
	started time.Time

	master      *cluster.ServerMonitor
	replicas    []*cluster.ServerMonitor
	failoverCtr int
	armed       bool // the settings of the run are set
	purging     bool // the value the run last gave force-binlog-purge

	schema      string
	schemaOwned bool

	setup    []string
	failures []string
	cleanup  []string
	topology []string
	evidence map[string]any
}

func (r *binlogPurgeRun) logf(format string, args ...any) {
	r.cl.LogModulePrintf(r.cl.Conf.Verbose, config.ConstLogModGeneral, "TEST", "binlog purge budget: "+format, args...)
}

func (r *binlogPurgeRun) errf(format string, args ...any) {
	r.cl.LogModulePrintf(r.cl.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "binlog purge budget: "+format, args...)
}

func (r *binlogPurgeRun) note(key string, v any) {
	r.evidence[key] = v
	b, _ := json.Marshal(v)
	r.logf("EVIDENCE %s %s", key, b)
}

func (r *binlogPurgeRun) add(list *[]string, class, format string, args ...any) bool {
	msg := fmt.Sprintf(format, args...)
	*list = append(*list, msg)
	r.errf("%s: %s", class, msg)
	return false
}

func (r *binlogPurgeRun) invalid(format string, args ...any) bool {
	return r.add(&r.setup, "SETUP_INVALID", format, args...)
}

func (r *binlogPurgeRun) fail(format string, args ...any) bool {
	return r.add(&r.failures, "ASSERTION_FAILED", format, args...)
}

func (r *binlogPurgeRun) class() string {
	switch {
	case len(r.setup) > 0:
		return "SETUP_INVALID"
	case len(r.failures) > 0:
		return "ASSERTION_FAILED"
	case len(r.cleanup) > 0:
		return "CLEANUP_FAILED"
	case len(r.topology) > 0:
		return "TOPOLOGY_FAILED"
	}
	return "PASS"
}

func (r *binlogPurgeRun) report() {
	out, _ := json.Marshal(map[string]any{
		"class": r.class(), "setup": r.setup, "assertions": r.failures, "cleanup": r.cleanup,
		"topology": r.topology, "schema": r.schema, "seconds": int(time.Since(r.started).Seconds()),
	})
	r.logf("RESULT %s", out)
	if ev, err := json.Marshal(r.evidence); err == nil {
		r.logf("EVIDENCE_ALL %s", ev)
	}
}

// errBinlogPurgeDisturbed marks a refusal because the run is no longer the one set up: not a finding.
var errBinlogPurgeDisturbed = errors.New("disturbed")

// binlogPurgeRefusal is why a statement that writes must not be issued, nil when it may. A disturbance wins
// over health: unhealthy replicas of an otherwise undisturbed run can be what the purge did.
func binlogPurgeRefusal(disturbance, health string) error {
	switch {
	case disturbance != "":
		return fmt.Errorf("%w: %s", errBinlogPurgeDisturbed, disturbance)
	case health != "":
		return errors.New(health)
	}
	return nil
}

// mayWrite is asked immediately before each statement of the test that writes on the primary.
func (r *binlogPurgeRun) mayWrite() error {
	why := r.disturbed(r.purging)
	if why != "" {
		return binlogPurgeRefusal(why, "")
	}
	return binlogPurgeRefusal("", binlogPurgeHealth(r.cl, r.master, r.replicas))
}

// write runs one statement on the primary, if mayWrite allows it.
func (r *binlogPurgeRun) write(q string, args ...any) error {
	if err := r.mayWrite(); err != nil {
		return fmt.Errorf("%s not issued: %w", q, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if _, err := r.master.Conn.ExecContext(ctx, q, args...); err != nil {
		return fmt.Errorf("%s: %w", q, err)
	}
	return nil
}

// binlogs is the primary's list, refused when empty, over the caps or not in the supported naming.
func (r *binlogPurgeRun) binlogs() ([]binlogFile, error) {
	if r.master.Conn == nil {
		return nil, fmt.Errorf("no connection")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	files, query, err := dbhelper.ListBinaryLogs(ctx, r.master.Conn, r.master.DBVersion)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", query, err)
	}
	if why := binlogPurgeListProblem(files); why != "" {
		return nil, fmt.Errorf("%s", why)
	}
	return files, nil
}

func (r *binlogPurgeRun) rotate() error {
	if err := r.mayWrite(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	_, err := dbhelper.FlushBinaryLogs(ctx, r.master.Conn, r.master.DBVersion)
	return err
}

// disturbed is why the run is no longer the one that was set up, "" while it is. purging is the value
// force-binlog-purge must have. The replicas' health counts only while the purge is off: afterwards a broken
// replica is what the test looks for.
func (r *binlogPurgeRun) disturbed(purging bool) string {
	cl := r.cl
	c := cl.Conf
	switch {
	case !cl.IsActive():
		return "this replication-manager is no longer the active one"
	case cl.IsInFailover() || cl.FailoverCtr != r.failoverCtr:
		return "a failover or switchover ran"
	case cl.GetMaster() != r.master || r.master.IsDown() || r.master.Conn == nil || r.master.State != config.ConstStateMaster:
		return "the primary changed, is down, not connected or not in the primary state"
	case cl.GetTopology() != config.TopoMasterSlave:
		return "the topology changed: " + cl.GetTopology()
	case c.ForceBinlogPurge != purging || c.ForceBinlogPurgeTotalSize != binlogPurgeBudgetGB || c.ForceBinlogPurgeMinReplica != 0 ||
		c.ForceBinlogPurgeOnRestore || c.ForceBinlogPurgeReplicas || c.BackupBinlogs || c.ProvDBApplyDynamicConfig || c.BinlogRotationScript != "":
		return "the binary log settings were changed by someone else"
	}
	if why := binlogPurgeMembers(cl, r.master, r.replicas); why != "" {
		return why
	}
	if !purging {
		if why := binlogPurgeHealth(cl, r.master, r.replicas); why != "" {
			return why
		}
	}
	return binlogPurgeBusy(cl)
}

// fill writes random rows, each removed at once, and rotates, until the list has a usable boundary.
func (r *binlogPurgeRun) fill() ([]binlogFile, int, bool) {
	payload := make([]byte, binlogPurgeChunk)
	var written uint64
	deadline := time.Now().Add(binlogPurgeFillTimeout)
	for id := 1; ; id++ {
		if why := r.disturbed(false); why != "" {
			return nil, 0, r.invalid("while writing: %s", why)
		}
		if written+binlogPurgeChunk > binlogPurgeMaxPayload || time.Now().After(deadline) {
			return nil, 0, r.invalid("no usable purge boundary after %d bytes written in %s", written, time.Since(r.started))
		}
		if _, err := rand.Read(payload); err != nil {
			return nil, 0, r.invalid("random bytes: %s", err)
		}
		if err := r.write("INSERT INTO "+r.schema+".t (id, payload) VALUES (?, ?)", id, payload); err != nil {
			return nil, 0, r.invalid("%s", err)
		}
		written += binlogPurgeChunk
		if err := r.write("DELETE FROM "+r.schema+".t WHERE id = ?", id); err != nil {
			return nil, 0, r.invalid("%s", err)
		}
		files, err := r.binlogs()
		if err != nil {
			return nil, 0, r.invalid("%s", err)
		}
		if files[len(files)-1].Size < binlogPurgeRotateAt {
			continue
		}
		if err := r.rotate(); err != nil {
			return nil, 0, r.invalid("rotation: %s", err)
		}
		if files, err = r.binlogs(); err != nil {
			return nil, 0, r.invalid("%s", err)
		}
		if idx, ok := binlogPurgeBoundary(files, binlogPurgeLimit, binlogPurgeMargin, binlogPurgeMinRemoved); ok {
			r.note("payload_bytes", written)
			return files, idx, true
		}
	}
}

// replicated writes a marker on the primary and waits until every replica has applied it with a healthy
// channel, reading a file the purge keeps.
func (r *binlogPurgeRun) replicated(label string, before []string, boundary int, purging bool) error {
	marker := fmt.Sprintf("%s-%d", label, time.Now().UnixNano())
	if err := r.write("INSERT INTO "+r.schema+".marker (v) VALUES (?)", marker); err != nil {
		return err
	}
	deadline := time.Now().Add(binlogPurgeSyncTimeout)
	// one deadline for all replicas: past it, no further probe starts
	for _, s := range r.replicas {
		for {
			if time.Now().After(deadline) {
				return fmt.Errorf("%s: marker %s not confirmed within %s", s.URL, marker, binlogPurgeSyncTimeout)
			}
			if why := r.disturbed(purging); why != "" {
				return binlogPurgeRefusal(why, "")
			}
			file, err := binlogPurgeReplica(s, r.master)
			var n int64
			if err == nil {
				n, err = rcCount(s, "SELECT COUNT(*) FROM "+r.schema+".marker WHERE v = ?", marker)
			}
			if err == nil && n == 1 && binlogRetained(before, boundary, file) {
				r.note("replica_"+label+"_"+s.URL, map[string]any{"marker": marker, "read_file": file})
				break
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("%s: marker %s count %d, reads %q, error %v", s.URL, marker, n, file, err)
			}
			time.Sleep(2 * time.Second)
		}
	}
	return nil
}

// ticks waits for n monitor ticks, calling each while it waits. The count paces the observations; it is not
// proof that a purge job ran or ended.
func (r *binlogPurgeRun) ticks(n int64, each func() bool) bool {
	from := r.cl.StateMachine.GetHeartbeats()
	deadline := time.Now().Add(r.tickTimeout(n))
	for r.cl.StateMachine.GetHeartbeats() < from+n {
		if time.Now().After(deadline) {
			return r.invalid("the monitor did not run %d ticks in %s", n, r.tickTimeout(n))
		}
		if !each() {
			return false
		}
		time.Sleep(time.Second)
	}
	return each()
}

func (r *binlogPurgeRun) tickTimeout(n int64) time.Duration {
	ticker := min(max(r.cl.Conf.MonitoringTicker, 0), binlogPurgeMaxTicker)
	return min(2*time.Minute+time.Duration(n*ticker)*time.Second, binlogPurgeMaxTickWait)
}

// inventory waits until the monitor's own binary log list, which the purge job reads, has caught up with
// the server's: the same current file, as many files, the same sizes for the closed ones. The list is read
// without synchronization: a readiness heuristic, not a snapshot.
func (r *binlogPurgeRun) inventory(files []binlogFile) bool {
	deadline := time.Now().Add(r.tickTimeout(binlogPurgeControl))
	for {
		ok := r.master.BinaryLogFiles != nil && r.master.BinaryLogFile == files[len(files)-1].Name && r.master.BinaryLogFilesCount == len(files)
		for i := 0; ok && i < len(files)-1; i++ {
			m := r.master.BinaryLogFiles.Get(files[i].Name)
			ok = m != nil && uint64(m.Size) == files[i].Size
		}
		if ok {
			return true
		}
		if time.Now().After(deadline) {
			return r.invalid("the monitor's binary log list did not catch up with the server's: current %q, %d files", r.master.BinaryLogFile, r.master.BinaryLogFilesCount)
		}
		time.Sleep(2 * time.Second)
	}
}

// unchanged lists the binary logs and requires the same files, the current one grown by less than half
// the margin.
func (r *binlogPurgeRun) unchanged(before []binlogFile) bool {
	if why := r.disturbed(false); why != "" {
		return r.invalid("with the purge off: %s", why)
	}
	now, err := r.binlogs()
	if err != nil {
		return r.invalid("%s", err)
	}
	if !slices.Equal(binlogNames(now), binlogNames(before)) || now[len(now)-1].Size > before[len(before)-1].Size+binlogPurgeMargin/2 {
		r.note("binlogs_control_changed", now)
		return r.invalid("with the purge off the binary logs changed: something else writes, rotates or purges them")
	}
	return true
}

// ready is the last look before the purge is enabled: every replica healthy and reading a file the purge
// keeps, and the list still the one the boundary was computed on.
func (r *binlogPurgeRun) ready(before []binlogFile, boundary int) bool {
	names := binlogNames(before)
	for _, s := range r.replicas {
		file, err := binlogPurgeReplica(s, r.master)
		if err != nil {
			return r.invalid("before enabling the purge: %s", err)
		}
		if !binlogRetained(names, boundary, file) {
			return r.invalid("before enabling the purge: %s reads %q, which the purge would not keep", s.URL, file)
		}
	}
	return r.unchanged(before)
}

// kept lists the binary logs after the purge and requires exactly the expected tail; it returns the list.
func (r *binlogPurgeRun) kept(names []string, boundary int) ([]string, bool) {
	files, err := r.binlogs()
	if err != nil {
		return nil, r.invalid("%s", err)
	}
	now := binlogNames(files)
	switch binlogPurgeListState(names, now, boundary) {
	case binlogListExact:
		return now, true
	case binlogListChanged:
		r.note("binlogs_later", files)
		return nil, r.invalid("the binary logs rotated or were reset after the purge")
	}
	r.note("binlogs_later", files)
	return nil, r.fail("the list did not stay at %s: first file now %s", names[boundary], now[0])
}

// retained is the end of the run: the list is still the expected tail, and the file each replica actually
// reads is in it.
func (r *binlogPurgeRun) retained(names []string, boundary int) {
	now, ok := r.kept(names, boundary)
	if !ok {
		return
	}
	for _, s := range r.replicas {
		file, err := binlogPurgeReplica(s, r.master)
		if why := r.disturbed(true); why != "" {
			r.invalid("at the end: %s", why)
			return
		}
		if err != nil {
			r.fail("at the end: %s", err)
		} else if !slices.Contains(now, file) {
			r.fail("%s reads %q, which the primary no longer lists", s.URL, file)
		} else {
			r.note("replica_end_"+s.URL, file)
		}
	}
}

// purged enables the automatic purge and waits for the exact expected list.
func (r *binlogPurgeRun) purged(before []binlogFile, boundary int) bool {
	names := binlogNames(before)
	if err := r.mayWrite(); err != nil {
		return r.invalid("before enabling the purge: %s", err)
	}
	r.cl.Conf.ForceBinlogPurge = true
	r.purging = true
	deadline := time.Now().Add(r.tickTimeout(3 * binlogPurgeControl))
	for {
		if why := r.disturbed(true); why != "" {
			return r.invalid("during the purge: %s", why)
		}
		now, err := r.binlogs()
		if err != nil {
			return r.invalid("%s", err)
		}
		if now[len(now)-1].Name != names[len(names)-1] || now[len(now)-1].Size > before[len(before)-1].Size+binlogPurgeMargin/2 {
			r.note("binlogs_after", now)
			return r.invalid("the current binary log rotated or grew during the purge: the boundary is no longer the computed one")
		}
		switch binlogPurgeListState(names, binlogNames(now), boundary) {
		case binlogListExact:
			r.note("binlogs_after", now)
			return true
		case binlogListOver:
			r.note("binlogs_after", now)
			return r.fail("the purge removed %s or newer: first file now %s", names[boundary], now[0].Name)
		case binlogListChanged:
			r.note("binlogs_after", now)
			return r.invalid("the list is not the tail of the one before the purge")
		}
		if time.Now().After(deadline) {
			r.note("binlogs_after", now)
			return r.fail("no purge to %s within %s: first file still %s", names[boundary], r.tickTimeout(3*binlogPurgeControl), now[0].Name)
		}
		time.Sleep(time.Second)
	}
}

func (r *binlogPurgeRun) run() {
	cl := r.cl
	r.master = cl.GetMaster()
	r.replicas = slices.Clone(cl.GetSlaves())
	r.failoverCtr = cl.FailoverCtr
	if r.master == nil {
		r.invalid("no primary")
		return
	}
	defer r.finish()

	// again, immediately before anything is changed: the first check may be stale
	if why := binlogPurgeSkip(cl); why != "" {
		r.invalid("no longer applicable: %s", why)
		return
	}
	if why := binlogPurgeMembers(cl, r.master, r.replicas); why != "" {
		r.invalid("%s", why)
		return
	}
	if _, err := r.binlogs(); err != nil {
		r.invalid("the binary logs found: %s", err)
		return
	}

	// the settings of the run, in memory: the runner restores the configuration
	cl.Conf.ForceBinlogPurge = false
	cl.Conf.ForceBinlogPurgeTotalSize = binlogPurgeBudgetGB
	cl.Conf.ForceBinlogPurgeMinReplica = 0
	cl.Conf.ForceBinlogPurgeOnRestore = false
	cl.Conf.ForceBinlogPurgeReplicas = false
	cl.Conf.BackupBinlogs = false
	r.armed = true

	schema := fmt.Sprintf("binlogpurge2707_%d", time.Now().UnixNano())
	rows, err := rcRows(r.master, "SELECT SCHEMA_NAME FROM information_schema.SCHEMATA WHERE SCHEMA_NAME = ?", schema)
	if err != nil || len(rows) != 0 {
		r.invalid("the schema %s of this run exists already or cannot be checked (%v)", schema, err)
		return
	}
	r.schema = schema
	if err := r.write("CREATE DATABASE " + schema); err != nil {
		r.invalid("%s (the schema is not dropped: its creation was not confirmed)", err)
		return
	}
	r.schemaOwned = true
	for _, q := range []string{
		"CREATE TABLE " + schema + ".t (id INT PRIMARY KEY, payload LONGBLOB NOT NULL) ENGINE=InnoDB",
		"CREATE TABLE " + schema + ".marker (v VARCHAR(64) PRIMARY KEY) ENGINE=InnoDB",
	} {
		if err := r.write(q); err != nil {
			r.invalid("%s", err)
			return
		}
	}

	before, boundary, ok := r.fill()
	if !ok {
		return
	}
	names := binlogNames(before)
	if err := r.replicated("before", names, boundary, false); err != nil {
		r.invalid("before the purge: %s", err)
		return
	}

	// the list the boundary is computed on: taken after the marker
	if before, err = r.binlogs(); err != nil {
		r.invalid("%s", err)
		return
	}
	boundary, ok = binlogPurgeBoundary(before, binlogPurgeLimit, binlogPurgeMargin, binlogPurgeMinRemoved)
	if !ok || !slices.Equal(binlogNames(before), names) {
		r.note("binlogs_before", before)
		r.invalid("the binary logs changed after the boundary was computed")
		return
	}
	r.note("binlogs_before", before)
	r.note("boundary", map[string]any{"file": names[boundary], "removed": names[:boundary], "limit": binlogPurgeLimit, "total": binlogTotal(before), "kept": binlogTotal(before[boundary:])})
	if !r.inventory(before) {
		return
	}

	// control: several monitor ticks with the purge off remove nothing
	if !r.ticks(binlogPurgeControl, func() bool { return r.unchanged(before) }) {
		return
	}

	if !r.ready(before, boundary) || !r.purged(before, boundary) {
		return
	}

	// the list stays the expected one, then every replica applies a new marker and still reads a kept file
	if !r.ticks(2, func() bool {
		if why := r.disturbed(true); why != "" {
			return r.invalid("after the purge: %s", why)
		}
		_, ok := r.kept(names, boundary)
		return ok
	}) {
		return
	}
	if err := r.replicated("after", names, boundary, true); err != nil {
		if errors.Is(err, errBinlogPurgeDisturbed) {
			r.invalid("after the purge: %s", err)
		} else if why := r.disturbed(true); why != "" {
			r.invalid("after the purge: %s", why)
		} else if _, ok := r.kept(names, boundary); ok {
			r.fail("after the purge a replica does not replicate: %s", err)
		}
		return
	}
	r.retained(names, boundary)
}

// finish turns the purge off, drops the run's own schema when that can be established as safe, else leaves it
// to the operator, and checks the cluster ends as it was found.
func (r *binlogPurgeRun) finish() {
	cl := r.cl
	// read before the run overwrites it
	drifted := r.armed && cl.Conf.ForceBinlogPurge != r.purging
	if r.armed {
		cl.Conf.ForceBinlogPurge = false
		r.purging = false
	}
	var blocked error
	// a courtesy to a running job: the flag does not prove that none runs
	for deadline := time.Now().Add(2 * time.Minute); ; time.Sleep(time.Second) {
		purging := r.master.IsPurgingBinlog()
		// the deadline first: a false flag seen after it does not allow the drop
		if time.Now().After(deadline) {
			blocked = errors.New("the 2 minute wait for the purge-in-progress flag expired")
			break
		}
		if !purging {
			break
		}
	}
	if blocked == nil && drifted {
		blocked = errors.New("force-binlog-purge was changed by someone else")
	}
	switch {
	case r.schemaOwned:
		if blocked == nil {
			blocked = r.write("DROP DATABASE " + r.schema)
		}
		if blocked != nil {
			r.add(&r.cleanup, "CLEANUP_FAILED", "the schema %s is left, or its drop is not confirmed: %s. Its disposition is left to the operator; the test does not retry or repair", r.schema, blocked)
		}
	case blocked != nil:
		r.add(&r.cleanup, "CLEANUP_FAILED", "%s", blocked)
	}
	if cl.FailoverCtr != r.failoverCtr {
		r.add(&r.topology, "TOPOLOGY_FAILED", "a failover or switchover ran during the test")
		return
	}
	why := binlogPurgeMembers(cl, r.master, r.replicas)
	if why == "" {
		why = binlogPurgeHealth(cl, r.master, r.replicas)
	}
	if why != "" {
		r.add(&r.topology, "TOPOLOGY_FAILED", "%s", why)
		return
	}
	for _, s := range r.replicas {
		if _, err := binlogPurgeReplica(s, r.master); err != nil {
			r.add(&r.topology, "TOPOLOGY_FAILED", "%s", err)
		}
	}
}
