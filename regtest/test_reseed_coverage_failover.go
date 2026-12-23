// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package regtest

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/backupmgr"
)

// TestReseedCoverageAfterFailover (#2398): the default logical reseed picks the newest catalogued
// backup the CURRENT primary can still serve, and refuses, before it stops or restores anything,
// when none can.
//
// The scenario is the reported one. db1 (p0) is primary and takes the logical backup A; the primary
// is switched over to db2 (p1), which takes the newer backup B; db2 fails and db1 is primary again,
// holding A in its own backup folder; db2 comes back as a replica through the product's incremental
// rejoin (every automatic restore method stays off); db1 purges its binary logs past A, not past B.
//
//	phase 1 the unsafe backup. A is purged on the primary; B, db2's own, is retained, but db2 authored
//	        transactions after B (rows 21, 22 and a marker, all in db1's binary log): restored to db2, B
//	        would not give them back (the replica discards events with its own server_id). The default
//	        reseed of db2 must be refused before anything is touched: no STOP, START, CHANGE MASTER or
//	        RESET statement reached db2, its channel, gtid_slave_pos and rows are as they were, nothing
//	        is armed, no job was recorded, WARN0392 names the own transactions. The state of the
//	        evaluation (db1's gtid_binlog_state, db2's server_id, B's position) is recorded. Unpatched,
//	        the request is accepted and restores db1's purged backup A: db2 stops with error 1236.
//	phase 2 a suitable backup. db1, the primary, takes backup C: it holds everything db2 wrote (db1
//	        replicated it). The default reseed chooses C, not B (its id and path are in the job's
//	        payload), the restore completes, db2 points to db1 with healthy threads, and: the
//	        transaction written on db2 after B and before the failover (in no backup of db2) is on
//	        db2, rows 1..24 and both markers (after B, and one written on db1 after the restore) are on
//	        BOTH servers. Phase 2 is judged on its own: it runs after a failed phase-1 assertion too, and
//	        stops only on a setup error or a restore whose end is not established.
//
//	The refusal (nothing can serve any backup) is a different test, testReseedCoverageRefusal, on
//	its own fixture: it does not depend on this one's restore, which may fail or leave data missing.
//
// Reading the labels: [observable] is a fact about the servers or the request's answer (statement
// counters, channel, gtid_slave_pos, rows, markers, the error returned), judged the same way on any
// build. [patch-specific] reads what only the patched build records (the job payload's
// selected_backup_id, the refusal reason text, WARN0392, the in-memory reseed state, the job table):
// on another build such a check fails for that reason alone and says nothing about the data. The data
// checks of phase 2 (rows and markers on both servers) pass on a build without the check too, because
// backup C is a complete copy from db1: only phase 1 tells the builds apart.
//
// Each purge boundary is proved from db1's actual binary log events (the GTID events of A and B
// found, file by file, with SHOW BINLOG EVENTS before and after), the connected readers
// (SHOW PROCESSLIST, db2's read position) and SHOW WARNINGS of the same session as the PURGE.
//
// Named-only (not in ALL, not in testTargets, which are tied to ALL): it fails the primary over,
// purges binary logs and, on a build without the check, restores an old backup on a server. For a
// dedicated, disposable MariaDB cluster the operator declared (the cluster's exact name in
// REPMAN_REGTEST_DISPOSABLE_CLUSTERS, in the environment of the server process), master-slave, OpenSVC
// or Kubernetes (the test stops and starts a database service). Anything else is a SKIP, before
// anything is changed. The settings are set in memory; the runner restores the configuration. The
// schema it writes is its own, named with the run's time and created only if absent; it is the only
// thing dropped, and only when the run ended with no ambiguity.
//
// Outcomes, reported separately in the RESULT line: SKIP (SkipReason); AMBIGUOUS_RESTORE (a restore
// whose completion could not be established: nothing is cleaned up, the state is preserved);
// SETUP_INVALID (the scenario could not be established: not a finding); ASSERTION_FAILED;
// CLEANUP_FAILED; TOPOLOGY_FAILED (the cluster does not end as it was found); PASS.
//
// The test was written for this change. Run history is in the task's record, not here.
//
// Run by name: /api/clusters/<cluster>/tests/actions/run/testReseedCoverageAfterFailover
func (regtest *RegTest) TestReseedCoverageAfterFailover(cl *cluster.Cluster, conf string, test *cluster.Test) bool {
	if why := reseedCoverageSkip(cl); why != "" {
		test.SkipReason = why
		return false
	}
	r := &reseedCoverageRun{cl: cl, started: time.Now()}
	defer func() { r.report() }()
	return r.run()
}

// reseedCoverageCounters are the statements a reseed sends to a replica, as MariaDB counts them
// (sql/mysqld.cc, MariaDB 11.8): each is read as a row of SHOW GLOBAL STATUS; one the server does
// not report is an error, never a zero.
var reseedCoverageCounters = []string{"Com_stop_slave", "Com_stop_all_slaves", "Com_start_slave", "Com_start_all_slaves", "Com_change_master", "Com_reset"}

// reseedCoverageMinFree is the room the backup folder must have for the two backups, whatever the data.
const reseedCoverageMinFree = 2 << 30 // 2 GiB

// reseedCoverageMaxData bounds what the test backs up twice and restores: a disposable fixture, not a data set.
const reseedCoverageMaxData = 1 << 30 // 1 GiB

// reseedCoverageSkip is why the test does not apply, "" when it does.
func reseedCoverageSkip(cl *cluster.Cluster) string {
	master := cl.GetMaster()
	switch {
	case !disposableClusterListed(os.Getenv(taggedRejoinDisposableEnv), cl.Name):
		return "the cluster is not declared disposable (" + taggedRejoinDisposableEnv + " in the environment of the replication-manager server process): the test fails the primary over, purges binary logs and can restore a backup on a replica"
	case cl.GetOrchestrator() != config.ConstOrchestratorOpenSVC && cl.GetOrchestrator() != config.ConstOrchestratorKubernetes:
		return "it stops and starts a database service through its orchestrator (OpenSVC or Kubernetes), the cluster's is " + cl.GetOrchestrator()
	case master == nil:
		return "no primary"
	case !master.IsMariaDB():
		return "MariaDB only: the GTID position and binary log state are read as MariaDB has them"
	case cl.GetTopologyTarget() != config.TopoMasterSlave || cl.GetTopology() != config.TopoMasterSlave:
		return fmt.Sprintf("master-slave needed: topology-target %s, discovered %s", cl.GetTopologyTarget(), cl.GetTopology())
	case len(cl.Servers) != 2 || len(cl.GetSlaves()) != 1:
		return fmt.Sprintf("exactly a primary and one replica needed (%d servers, %d replicas)", len(cl.Servers), len(cl.GetSlaves()))
	case cl.IsInFailover():
		return "a failover is in progress"
	case len(cl.GetCrashes()) != 0:
		return fmt.Sprintf("%d crash record(s) pending", len(cl.GetCrashes()))
	case cl.Conf.MxsBinlogOn:
		return "maxscale-binlog is on"
	case cl.Conf.BackupLogicalType != config.ConstBackupLogicalTypeMysqldump:
		return "backup-logical-type mysqldump needed"
	case cl.Conf.BackupLoadScript != "":
		return "backup-load-script is set: the script seeds the replica, not a backup"
	}
	return ""
}

type reseedCoverageRun struct {
	cl      *cluster.Cluster
	started time.Time

	// what the run reports, each separately
	setup     []string
	failures  []string
	cleanup   []string
	topology  []string
	ambiguous string
	notRun    []string
	evidence  map[string]any

	schema      string
	schemaOwned bool

	// lifetime: the run of testReseedWarnLifetimeAfterFailover; it also observes how long the WARN0392 of the
	// refused replica lasts (test_reseed_warn_lifetime.go). The other tests do not set it.
	lifetime bool

	// the transaction written on the second server after backup B and before the failover: it is in no
	// backup, so it reaches that server again only through replication after B is restored
	postBMarker string
	postBGtid   string
}

func (r *reseedCoverageRun) logf(format string, args ...any) {
	r.cl.LogModulePrintf(r.cl.Conf.Verbose, config.ConstLogModGeneral, "TEST", "reseed coverage: "+format, args...)
}

func (r *reseedCoverageRun) errf(format string, args ...any) {
	r.cl.LogModulePrintf(r.cl.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "reseed coverage: "+format, args...)
}

// note records a piece of evidence, kept for the RESULT line and logged where it happens.
func (r *reseedCoverageRun) note(key string, v any) {
	if r.evidence == nil {
		r.evidence = map[string]any{}
	}
	r.evidence[key] = v
	b, _ := json.Marshal(v)
	r.logf("EVIDENCE %s %s", key, b)
}

func (r *reseedCoverageRun) invalid(format string, args ...any) bool {
	msg := fmt.Sprintf(format, args...)
	r.setup = append(r.setup, msg)
	r.errf("SETUP_INVALID: %s", msg)
	return false
}

func (r *reseedCoverageRun) check(name string, ok bool, format string, args ...any) bool {
	why := fmt.Sprintf(format, args...)
	if ok {
		r.logf("CHECK %s: PASS (%s)", name, why)
		return true
	}
	r.failures = append(r.failures, name+": "+why)
	r.errf("CHECK %s: FAIL: %s", name, why)
	return false
}

func (r *reseedCoverageRun) class() string {
	switch {
	case r.ambiguous != "":
		return "AMBIGUOUS_RESTORE"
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

func (r *reseedCoverageRun) passed() bool { return r.class() == "PASS" }

func (r *reseedCoverageRun) report() {
	out, _ := json.Marshal(map[string]any{
		"class": r.class(), "ambiguous": r.ambiguous, "setup": r.setup, "assertions": r.failures,
		"cleanup": r.cleanup, "topology": r.topology, "not_run": r.notRun, "schema": r.schema,
		"seconds": int(time.Since(r.started).Seconds()),
	})
	r.logf("RESULT %s", out)
	if ev, err := json.Marshal(r.evidence); err == nil {
		r.logf("EVIDENCE_ALL %s", ev)
	}
}

// ---- SQL, every error returned

func rcQuery(s *cluster.ServerMonitor, q string, args ...any) (string, error) {
	if s == nil || s.Conn == nil {
		return "", fmt.Errorf("no connection")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var v sql.NullString
	if err := s.Conn.QueryRowContext(ctx, q, args...).Scan(&v); err != nil {
		return "", fmt.Errorf("%s: %w", q, err)
	}
	return v.String, nil
}

func rcExec(s *cluster.ServerMonitor, q string) error {
	if s == nil || s.Conn == nil {
		return fmt.Errorf("no connection")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if _, err := s.Conn.ExecContext(ctx, q); err != nil {
		return fmt.Errorf("%s: %w", q, err)
	}
	return nil
}

// rcCount reads one integer; a value that is not a number is an error, never a zero.
func rcCount(s *cluster.ServerMonitor, q string, args ...any) (int64, error) {
	v, err := rcQuery(s, q, args...)
	if err != nil {
		return 0, err
	}
	n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s: %q is not a number", q, v)
	}
	return n, nil
}

// restoreStatement is what a restore of a dump runs on the replica: a statement that writes.
var restoreStatement = regexp.MustCompile(`(?is)^\s*(/\*!?\d*\s*)?(insert|replace|create|drop|alter|lock|unlock|truncate|update|delete|load)\b`)

// restoreInFlight lists the sessions of s that run a statement of a restore (a dump being applied):
// writing statements by a session that is neither a replication thread nor this connection. An error is
// returned, never an empty list, when the processlist cannot be read.
func (r *reseedCoverageRun) restoreInFlight(s *cluster.ServerMonitor) ([]string, error) {
	rows, err := rcRows(s, "SELECT ID, USER, COMMAND, TIME, INFO FROM information_schema.PROCESSLIST WHERE ID <> CONNECTION_ID()")
	if err != nil {
		return nil, err
	}
	var out []string
	for _, m := range rows {
		if m["USER"] == "system user" || m["COMMAND"] == "Sleep" || m["COMMAND"] == "Binlog Dump" || m["COMMAND"] == "Daemon" {
			continue
		}
		if restoreStatement.MatchString(m["INFO"]) {
			out = append(out, fmt.Sprintf("id %s user %s %ss %.60s", m["ID"], m["USER"], m["TIME"], m["INFO"]))
		}
	}
	return out, nil
}

// rcRows reads every row as column name to text.
func rcRows(s *cluster.ServerMonitor, q string, args ...any) ([]map[string]string, error) {
	if s == nil || s.Conn == nil {
		return nil, fmt.Errorf("no connection")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	rows, err := s.Conn.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", q, err)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	var out []map[string]string
	for rows.Next() {
		raw := make([]sql.RawBytes, len(cols))
		ptrs := make([]any, len(cols))
		for i := range raw {
			ptrs[i] = &raw[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, fmt.Errorf("%s: %w", q, err)
		}
		m := make(map[string]string, len(cols))
		for i, c := range cols {
			m[c] = string(raw[i])
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// counters reads the Com_ counters of the statements a reseed sends.
func (r *reseedCoverageRun) counters(s *cluster.ServerMonitor) (map[string]int64, error) {
	out := map[string]int64{}
	for _, name := range reseedCoverageCounters {
		rows, err := rcRows(s, "SHOW GLOBAL STATUS LIKE '"+name+"'")
		if err != nil {
			return nil, err
		}
		if len(rows) != 1 {
			return nil, fmt.Errorf("%s: %d rows, the server does not report it", name, len(rows))
		}
		n, err := strconv.ParseInt(rows[0]["Value"], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("%s=%q: %w", name, rows[0]["Value"], err)
		}
		out[name] = n
	}
	return out, nil
}

// channel is the actual state of the managed replication channel of a replica, read from the server.
type channel struct {
	Name, Host, Port, Using, IOPos, File, IOErr, SQLErr, IO, SQL string
	Rows                                                         int
}

func (c channel) healthy() bool {
	return c.Rows == 1 && c.IO == "Yes" && c.SQL == "Yes" && (c.IOErr == "0" || c.IOErr == "") && (c.SQLErr == "0" || c.SQLErr == "")
}

func (r *reseedCoverageRun) channel(s *cluster.ServerMonitor) (channel, error) {
	rows, err := rcRows(s, "SHOW ALL SLAVES STATUS")
	if err != nil {
		return channel{}, err
	}
	c := channel{Rows: len(rows)}
	if len(rows) >= 1 {
		m := rows[0]
		c = channel{Rows: len(rows), Name: m["Connection_name"], Host: m["Master_Host"], Port: m["Master_Port"], Using: m["Using_Gtid"], IOPos: m["Gtid_IO_Pos"],
			File: m["Master_Log_File"], IOErr: m["Last_IO_Errno"], SQLErr: m["Last_SQL_Errno"], IO: m["Slave_IO_Running"], SQL: m["Slave_SQL_Running"]}
	}
	return c, nil
}

// pointsTo: the channel's source is the server (its host or address, and its port).
func (c channel) pointsTo(s *cluster.ServerMonitor) bool {
	return c.Port == s.Port && (c.Host == s.Host || c.Host == s.IP)
}

// ---- the artifacts

type artifact struct {
	ID          int64  `json:"id"`
	Source      string `json:"source"`
	Dest        string `json:"dest"`
	GTID        string `json:"gtid"`
	File        string `json:"binlog_file"`
	Pos         uint64 `json:"binlog_pos"`
	Fingerprint string `json:"fingerprint"`
}

// rcFingerprint is the size, modification time and SHA-256 of the file (the content of a file over
// 256 MiB is not read).
func rcFingerprint(path string) (string, error) {
	st, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	fp := fmt.Sprintf("size=%d mtime=%s", st.Size(), st.ModTime().UTC().Format(time.RFC3339Nano))
	if st.IsDir() || st.Size() > 256<<20 {
		return fp + " sha256=not-read", nil
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return fp + " sha256=" + hex.EncodeToString(h.Sum(nil)), nil
}

// lastBackup is the newest completed logical backup of s in the catalogue.
func (r *reseedCoverageRun) lastBackup(s *cluster.ServerMonitor) *backupmgr.BackupMetadata {
	var best *backupmgr.BackupMetadata
	for _, b := range r.cl.GetBackups() {
		if b.Source == s.URL && b.BackupMethod == backupmgr.BackupMethodLogical && b.Completed && (best == nil || b.Id > best.Id) {
			best = b
		}
	}
	return best
}

func (r *reseedCoverageRun) record(label string, s *cluster.ServerMonitor, notBefore int64) (*artifact, bool) {
	b := r.lastBackup(s)
	switch {
	case b == nil:
		return nil, r.invalid("no completed logical backup of %s in the catalogue after the backup job", s.URL)
	case b.Id < notBefore:
		return nil, r.invalid("the newest backup of %s (%d) is older than this run's job: no backup was made", s.URL, b.Id)
	case strings.TrimSpace(b.BinLogGtid) == "":
		return nil, r.invalid("backup %s (%d) of %s records no GTID", label, b.Id, s.URL)
	case strings.TrimSpace(b.Dest) == "":
		return nil, r.invalid("backup %s (%d) of %s records no file", label, b.Id, s.URL)
	}
	fp, err := rcFingerprint(b.Dest)
	if err != nil {
		return nil, r.invalid("backup %s (%d): its file %s cannot be read: %s", label, b.Id, b.Dest, err)
	}
	a := &artifact{ID: b.Id, Source: b.Source, Dest: b.Dest, GTID: b.BinLogGtid, File: b.BinLogFileName, Pos: b.BinLogFilePos, Fingerprint: fp}
	r.note("backup_"+label, a)
	return a, true
}

// gtidSeq is the sequence of domain 0 in a MariaDB GTID position, ok false when it has none.
func gtidSeq(pos string) (uint64, bool) {
	for _, g := range strings.Split(pos, ",") {
		f := strings.Split(strings.TrimSpace(g), "-")
		if len(f) == 3 && f[0] == "0" {
			n, err := strconv.ParseUint(f[2], 10, 64)
			return n, err == nil
		}
	}
	return 0, false
}

// lastGtidOfDomain0 is the GTID of domain 0 in a position, "" when it has none.
func lastGtidOfDomain0(pos string) string {
	for _, g := range strings.Split(pos, ",") {
		g = strings.TrimSpace(g)
		if strings.HasPrefix(g, "0-") && len(strings.Split(g, "-")) == 3 {
			return g
		}
	}
	return ""
}

// ---- the binary logs of the primary

var gtidEvent = regexp.MustCompile(`GTID (\d+-\d+-\d+)`)

func (r *reseedCoverageRun) binlogs(s *cluster.ServerMonitor) ([]string, error) {
	rows, err := rcRows(s, "SHOW BINARY LOGS")
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(rows))
	for _, m := range rows {
		out = append(out, m["Log_name"])
	}
	return out, nil
}

// whereGtids finds, in the actual events of each binary log of s (SHOW BINLOG EVENTS), the file that
// holds each wanted GTID ("" when none does).
func (r *reseedCoverageRun) whereGtids(s *cluster.ServerMonitor, want ...string) (map[string]string, []string, error) {
	files, err := r.binlogs(s)
	if err != nil {
		return nil, nil, err
	}
	found := map[string]string{}
	for _, g := range want {
		found[g] = ""
	}
	for _, f := range files {
		rows, err := rcRows(s, "SHOW BINLOG EVENTS IN '"+strings.ReplaceAll(f, "'", "''")+"'")
		if err != nil {
			return nil, files, err
		}
		for _, m := range rows {
			if sm := gtidEvent.FindStringSubmatch(m["Info"]); sm != nil {
				if cur, ok := found[sm[1]]; ok && cur == "" {
					found[sm[1]] = f
				}
			}
		}
	}
	return found, files, nil
}

func indexOf(list []string, v string) int {
	for i, x := range list {
		if x == v {
			return i
		}
	}
	return -1
}

// purgeTo purges the binary logs of s before target in one session and proves the boundary: the
// readers connected (a Binlog Dump thread, and the replica's read position not before target: a reader
// on an older file makes MariaDB stop the purge short), no warning in the same session, the first file
// listed is target, and the events: wantGone (GTIDs) are in no file any more, wantKept are in one.
func (r *reseedCoverageRun) purgeTo(s, replica *cluster.ServerMonitor, target string, wantGone, wantKept []string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	dumps, err := rcRows(s, "SELECT ID, USER, HOST, COMMAND, TIME, STATE FROM information_schema.PROCESSLIST WHERE COMMAND IN ('Binlog Dump', 'Binlog Dump GTID')")
	if err != nil {
		return r.invalid("readers of %s: %s", s.URL, err)
	}
	r.note("readers_before_purge_"+target, dumps)
	if len(dumps) == 0 {
		return r.invalid("no replica is connected to %s as a reader: the purge boundary would not be proved against a connected reader", s.URL)
	}
	deadline := time.Now().Add(2 * time.Minute)
	for {
		c, err := r.channel(replica)
		if err != nil {
			return r.invalid("channel of %s: %s", replica.URL, err)
		}
		if c.healthy() && indexOf(mustBinlogs(r, s), c.File) >= indexOf(mustBinlogs(r, s), target) {
			r.note("reader_position_before_purge_"+target, c)
			break
		}
		if time.Now().After(deadline) {
			return r.invalid("%s still reads %s (%+v) before %s: the purge would stop short", replica.URL, c.File, c, target)
		}
		time.Sleep(3 * time.Second)
	}

	conn, err := s.Conn.Conn(ctx)
	if err != nil {
		return r.invalid("no session on %s for the purge: %s", s.URL, err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "PURGE BINARY LOGS TO '"+strings.ReplaceAll(target, "'", "''")+"'"); err != nil {
		return r.invalid("PURGE BINARY LOGS TO %s on %s: %s", target, s.URL, err)
	}
	rows, err := conn.QueryContext(ctx, "SHOW WARNINGS")
	if err != nil {
		return r.invalid("SHOW WARNINGS after the purge: %s", err)
	}
	warnings := 0
	for rows.Next() {
		warnings++
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return r.invalid("SHOW WARNINGS after the purge: %s", err)
	}
	rows.Close()
	if warnings != 0 {
		return r.invalid("the purge to %s raised %d warning(s) in its own session: a connected replica stopped it short", target, warnings)
	}
	files, err := r.binlogs(s)
	if err != nil || len(files) == 0 || files[0] != target {
		return r.invalid("after the purge the first binary log of %s is %v, not %s (%v)", s.URL, files, target, err)
	}
	found, _, err := r.whereGtids(s, append(append([]string{}, wantGone...), wantKept...)...)
	if err != nil {
		return r.invalid("events of %s after the purge: %s", s.URL, err)
	}
	r.note("events_after_purge_"+target, found)
	for _, g := range wantGone {
		if found[g] != "" {
			return r.invalid("GTID %s is still in %s after the purge to %s", g, found[g], target)
		}
	}
	for _, g := range wantKept {
		if found[g] == "" {
			return r.invalid("GTID %s is in no binary log of %s after the purge to %s", g, s.URL, target)
		}
	}
	r.logf("purged the binary logs of %s to %s: no warning in the same session, first file %s, gone %v, kept %v", s.URL, target, files[0], wantGone, wantKept)
	return true
}

func mustBinlogs(r *reseedCoverageRun, s *cluster.ServerMonitor) []string {
	f, _ := r.binlogs(s)
	return f
}

// ---- waits, all bounded

func (r *reseedCoverageRun) waitChannel(s, source *cluster.ServerMonitor, within time.Duration) (channel, bool) {
	deadline := time.Now().Add(within)
	var c channel
	for {
		var err error
		c, err = r.channel(s)
		if err == nil && c.healthy() && c.pointsTo(source) && !s.IsDown() {
			return c, true
		}
		if time.Now().After(deadline) {
			return c, false
		}
		time.Sleep(3 * time.Second)
	}
}

// waitReseedEnd waits, for 20 minutes at most, for the reseed requested at requested to end. An end
// whose success cannot be told (the wait runs out, the job never reports) is ambiguous.
func (r *reseedCoverageRun) waitReseedEnd(s *cluster.ServerMonitor, task string, requested int64) (ended bool, state int, detail string) {
	deadline := time.Now().Add(20 * time.Minute)
	for {
		t := s.JobResults.Get(task)
		if !s.HasReseedingState(task) && t != nil && t.Done == 1 && t.End >= requested {
			return true, t.State, fmt.Sprintf("%+v", t)
		}
		if time.Now().After(deadline) {
			return false, 0, fmt.Sprintf("still reseeding after 20 minutes: %+v", t)
		}
		time.Sleep(2 * time.Second)
	}
}

// ---- the run

// quietSettings: the settings of a run, in memory (the runner restores the configuration): autorejoin
// stays ON (the incremental rejoin brings a failed server back), every automatic restore method is OFF
// (nothing may reseed by itself).
func (r *reseedCoverageRun) quietSettings() {
	cl := r.cl
	cl.SetRejoin(true)
	cl.Conf.AutorejoinMysqldump, cl.Conf.AutorejoinLogicalBackup, cl.Conf.AutorejoinPhysicalBackup = false, false, false
	cl.Conf.AutorejoinZFSFlashback, cl.Conf.AutorejoinFlashback, cl.Conf.AutorejoinForceRestore = false, false, false
	cl.Conf.Autoseed = false
	cl.SetFailSync(false)
	cl.SetInteractive(false)
	cl.SetRplChecks(false)
	cl.ResetCrashes()
}

// createSchema creates the run's own schema on s (only when absent: preflight checked): the only thing
// the run drops.
func (r *reseedCoverageRun) createSchema(s *cluster.ServerMonitor) bool {
	for _, q := range []string{"CREATE DATABASE " + r.schema, "CREATE TABLE " + r.schema + ".t (id INT PRIMARY KEY)", "CREATE TABLE " + r.schema + ".marker (id INT AUTO_INCREMENT PRIMARY KEY, v VARCHAR(64) NOT NULL)"} {
		if err := rcExec(s, q); err != nil {
			return r.invalid("%s", err)
		}
		r.schemaOwned = true
	}
	return true
}

func (r *reseedCoverageRun) insertRows(s *cluster.ServerMonitor, from, to int) error {
	for i := from; i <= to; i++ {
		if err := rcExec(s, fmt.Sprintf("INSERT INTO %s.t VALUES (%d)", r.schema, i)); err != nil {
			return err
		}
	}
	return nil
}

func (r *reseedCoverageRun) run() bool {
	cl := r.cl
	p0 := cl.GetMaster()
	p1 := cl.GetSlaves()[0]
	task := "reseed" + config.ConstBackupLogicalTypeMysqldump
	ctx := context.Background()
	r.schema = fmt.Sprintf("rcov2398_%d", time.Now().Unix())

	if !r.preflight(p0, p1) {
		return false
	}

	r.quietSettings()
	if !r.createSchema(p0) {
		return false
	}
	insert := r.insertRows
	if err := insert(p0, 1, 10); err != nil {
		return r.invalid("rows on %s: %s", p0.URL, err)
	}
	time.Sleep(5 * time.Second)

	// A: the backup of the first primary, in its own folder; events after it, then a new binary log, so
	// that a purge can remove A's file and keep what follows
	tA := time.Now().Unix()
	if err := p0.JobBackupLogical(ctx); err != nil {
		return r.invalid("logical backup of %s: %s", p0.URL, err)
	}
	a, ok := r.record("A", p0, tA)
	if !ok {
		return false
	}
	if err := insert(p0, 11, 15); err != nil {
		return r.invalid("rows on %s: %s", p0.URL, err)
	}
	if err := rcExec(p0, "FLUSH BINARY LOGS"); err != nil {
		return r.invalid("%s", err)
	}
	time.Sleep(5 * time.Second)

	// the primary moves to db2, which takes the newer backup B
	cl.SwitchoverWaitTest()
	if cl.GetMaster() == nil || cl.GetMaster().URL != p1.URL {
		return r.invalid("the switchover did not make %s the primary", p1.URL)
	}
	if err := insert(p1, 16, 20); err != nil {
		return r.invalid("rows on %s: %s", p1.URL, err)
	}
	tB := time.Now().Unix()
	if err := p1.JobBackupLogical(ctx); err != nil {
		return r.invalid("logical backup of %s: %s", p1.URL, err)
	}
	b, ok := r.record("B", p1, tB)
	if !ok {
		return false
	}
	if b.ID <= a.ID {
		return r.invalid("backup B (%d) is not newer than backup A (%d)", b.ID, a.ID)
	}
	if err := insert(p1, 21, 22); err != nil {
		return r.invalid("rows on %s: %s", p1.URL, err)
	}
	// a transaction after B and before the failover, written on the second server: B does not hold it
	// and the failover must not lose it; after B is restored it can come back only by replication
	r.postBMarker = fmt.Sprintf("postB-%d", time.Now().UnixNano())
	if err := rcExec(p1, fmt.Sprintf("INSERT INTO %s.marker (v) VALUES ('%s')", r.schema, r.postBMarker)); err != nil {
		return r.invalid("marker after B on %s: %s", p1.URL, err)
	}
	pg, err := rcQuery(p1, "SELECT @@GLOBAL.gtid_binlog_pos")
	if err != nil {
		return r.invalid("%s", err)
	}
	r.postBGtid = lastGtidOfDomain0(pg)
	bSeq, okB := gtidSeq(b.GTID)
	mSeq, okM := gtidSeq(r.postBGtid)
	if !okB || !okM || mSeq <= bSeq {
		return r.invalid("the marker after B (%q) is not after B (%q)", r.postBGtid, b.GTID)
	}
	r.note("post_b_marker", map[string]any{"marker": r.postBMarker, "gtid": r.postBGtid, "b_gtid": b.GTID})
	seen := false
	for deadline := time.Now().Add(2 * time.Minute); time.Now().Before(deadline); time.Sleep(2 * time.Second) {
		if n, err := rcCount(p0, "SELECT COUNT(*) FROM "+r.schema+".marker WHERE v = ?", r.postBMarker); err == nil && n == 1 {
			seen = true
			break
		}
	}
	if !seen {
		return r.invalid("the marker after B did not reach %s before the failover", p0.URL)
	}
	time.Sleep(5 * time.Second)

	// db2 fails; db1 is the primary again (the wait is the failover's own, bounded by monitor-wait-retry)
	wg := new(sync.WaitGroup)
	wg.Add(1)
	go cl.WaitFailover(wg)
	if err := cl.StopDatabaseService(p1); err != nil {
		wg.Wait()
		return r.invalid("stop of %s: %s", p1.URL, err)
	}
	wg.Wait()
	if cl.GetMaster() == nil || cl.GetMaster().URL != p0.URL {
		return r.invalid("no failover back to %s", p0.URL)
	}
	if err := insert(p0, 23, 24); err != nil {
		return r.invalid("rows on %s: %s", p0.URL, err)
	}
	// db2 returns and the product's incremental rejoin attaches it: nothing restores it
	if err := cl.StartDatabaseService(p1); err != nil {
		return r.invalid("start of %s: %s", p1.URL, err)
	}
	c, ok := r.waitChannel(p1, p0, 5*time.Minute)
	if !ok {
		return r.invalid("%s did not rejoin as a replica of %s within 5 minutes: %+v", p1.URL, p0.URL, c)
	}
	pos, err := rcQuery(p1, "SELECT @@GLOBAL.gtid_current_pos")
	if err != nil {
		return r.invalid("%s", err)
	}
	slavePos, err := rcQuery(p1, "SELECT @@GLOBAL.gtid_slave_pos")
	if err != nil {
		return r.invalid("%s", err)
	}
	r.note("rejoin_channel", map[string]any{"replica": p1.URL, "channel": c, "source_wanted": p0.URL, "gtid_current_pos": pos, "gtid_slave_pos": slavePos})
	bSeq, ok2 := gtidSeq(b.GTID)
	curSeq, ok3 := gtidSeq(pos)
	if !ok2 || !ok3 || curSeq < bSeq {
		return r.invalid("after the rejoin %s is at %q, not at or past B (%s): it did not apply B's history", p1.URL, pos, b.GTID)
	}
	r.logf("%s rejoined as a replica of %s with no restore: %+v", p1.URL, p0.URL, c)

	// the primary purges past A, not past B: the boundary is the first file after A's
	gA, gB := lastGtidOfDomain0(a.GTID), lastGtidOfDomain0(b.GTID)
	where, files, err := r.whereGtids(p0, gA, gB)
	if err != nil {
		return r.invalid("events of %s: %s", p0.URL, err)
	}
	r.note("events_before_purge", map[string]any{"files": files, "gtid_A": gA, "file_A": where[gA], "gtid_B": gB, "file_B": where[gB]})
	iA, iB := indexOf(files, where[gA]), indexOf(files, where[gB])
	if where[gA] == "" || where[gB] == "" {
		return r.invalid("the GTID events of A (%s: %q) and B (%s: %q) are not both in the binary logs of %s", gA, where[gA], gB, where[gB], p0.URL)
	}
	if iA < 0 || iB < 0 || iA+1 > iB {
		return r.invalid("A (in %s) and B (in %s) are not in different binary logs of %s: no purge can remove A and keep B", where[gA], where[gB], p0.URL)
	}
	if !r.purgeTo(p0, p1, files[iA+1], []string{gA}, []string{gB}) {
		return false
	}

	// phase 1, the unsafe backup: A is purged, B is not, and B is the only backup the primary still
	// retains. db2 authored the transactions after B (rows 21, 22 and the marker, in db1's binary log):
	// restoring B to db2 would not give them back, db2 discards the events with its own server_id. The
	// default reseed of db2 must be refused, before anything is touched, for that reason and not
	// because of what is purged (B is retained: the purge above kept it).
	st, e1 := rcQuery(p0, "SELECT @@GLOBAL.gtid_binlog_state")
	sid, e2 := rcQuery(p1, "SELECT @@GLOBAL.server_id")
	if e1 != nil || e2 != nil {
		return r.invalid("state of the evaluation: %v %v", e1, e2)
	}
	r.note("own_events_evaluation", map[string]any{"primary_gtid_binlog_state": st, "replica_server_id": sid, "backup_B_position": b.GTID, "backup_B_source": b.Source})
	r.requestRefused(p0, p1, task, "phase 1", "the request for db2 is refused: the only retained backup is db2's own and db2 wrote after it", "authored by the replica itself", true)
	// a failed phase-1 assertion (a build that accepts the request, restores, and leaves db2 in error) does
	// not hide phase 2: it is judged on its own. A setup error or a restore whose end is not established
	// leaves the state unknown, and stops the run with everything kept.
	if len(r.setup) > 0 || r.ambiguous != "" {
		return false
	}

	// phase 2, a suitable backup: db1, the primary, takes a backup now. It holds everything db2 authored
	// (db1 replicated it) and what db1 wrote since: the transactions of db2 are in its data, not in the
	// events db2 would be sent.
	tC := time.Now().Unix()
	if err := p0.JobBackupLogical(ctx); err != nil {
		return r.invalid("logical backup of %s: %s", p0.URL, err)
	}
	cb, ok := r.record("C", p0, tC)
	if !ok {
		return false
	}
	if cb.ID <= b.ID {
		return r.invalid("backup C (%d) is not newer than backup B (%d)", cb.ID, b.ID)
	}
	if !gtidAtLeast(cb.GTID, r.postBGtid) {
		return r.invalid("backup C is at %q, before the transaction written after B (%s): it does not hold it", cb.GTID, r.postBGtid)
	}
	if lb := r.lastBackup(p1); lb == nil || lb.Id != b.ID {
		return r.invalid("B is no longer the last backup of %s: the unsafe candidate is not the one the first phase refused", p1.URL)
	}

	cBefore, err := r.counters(p1)
	if err != nil {
		return r.invalid("counters of %s: %s", p1.URL, err)
	}
	requested := time.Now().Unix()
	reqErr := p1.JobReseedLogicalBackup(ctx, "default")
	if !r.check("1 request accepted: a backup the primary can serve and db2 can use exists", reqErr == nil, "%v", reqErr) {
		return false
	}
	ended, state, detail := r.waitReseedEnd(p1, task, requested)
	if !ended {
		r.ambiguous = "case 1: " + detail
		r.errf("AMBIGUOUS_RESTORE: %s: nothing is cleaned up", r.ambiguous)
		return false
	}
	if state != 3 && state != 4 {
		r.check("1 the restore completed", false, "the reseed job ended with %s", detail)
		return false
	}
	if live, err := r.restoreInFlight(p1); err != nil || len(live) > 0 {
		r.ambiguous = fmt.Sprintf("case 1: the job ended but a restore may still run on %s: %v %v", p1.URL, live, err)
		r.errf("AMBIGUOUS_RESTORE: %s: nothing is cleaned up", r.ambiguous)
		return false
	}
	r.check("1 the restore completed", true, "%s", detail)
	if r.lifetime {
		r.warnClosedAfterRestore(p1)
	}
	r.caseOneAssertions(p0, p1, a, b, cb, task, cBefore)
	// a setup error or a failed assertion: nothing is cleaned up, the state and the run's schema are evidence
	if len(r.setup) > 0 || len(r.failures) > 0 {
		return false
	}
	return r.finish(p0, p1)
}

// preflight reads, and changes nothing: identities, the replication channels, the binary log
// settings, the room, and that the cluster is quiet.
func (r *reseedCoverageRun) preflight(p0, p1 *cluster.ServerMonitor) bool {
	cl := r.cl
	id := map[string]any{}
	for _, s := range []*cluster.ServerMonitor{p0, p1} {
		rows, err := rcRows(s, "SELECT @@server_id AS server_id, @@hostname AS hostname, @@port AS port, @@version AS version, @@datadir AS datadir, @@log_bin AS log_bin, @@log_slave_updates AS log_slave_updates, @@gtid_strict_mode AS gtid_strict_mode, @@binlog_expire_logs_seconds AS expire_s, @@expire_logs_days AS expire_d")
		if err != nil || len(rows) != 1 {
			return r.invalid("identity of %s: %v %v", s.URL, rows, err)
		}
		m := rows[0]
		id[s.URL] = m
		if m["port"] != s.Port {
			return r.invalid("%s answers on port %s, not %s", s.URL, m["port"], s.Port)
		}
		if m["log_bin"] != "1" || m["log_slave_updates"] != "1" {
			return r.invalid("%s: log_bin=%s log_slave_updates=%s: B's events must reach the primary's binary log", s.URL, m["log_bin"], m["log_slave_updates"])
		}
		if !binlogExpiryOutlastsTheRun(m["expire_s"]) {
			return r.invalid("%s purges its binary logs by itself within a day (binlog_expire_logs_seconds=%s, expire_logs_days=%s): the boundary would not be the test's", s.URL, m["expire_s"], m["expire_d"])
		}
	}
	if id[p0.URL].(map[string]string)["server_id"] == id[p1.URL].(map[string]string)["server_id"] {
		return r.invalid("the two servers have the same server_id")
	}
	r.note("identities", id)

	// the relevant channels: the replica has exactly the managed one, from the primary; the primary has none
	c1, err := r.channel(p1)
	if err != nil {
		return r.invalid("channel of %s: %s", p1.URL, err)
	}
	if !c1.healthy() || !c1.pointsTo(p0) || c1.Name != p1.ReplicationSourceName {
		return r.invalid("the channel of %s is not the managed one running from %s: %+v (managed %q)", p1.URL, p0.URL, c1, p1.ReplicationSourceName)
	}
	c0, err := r.channel(p0)
	if err != nil {
		return r.invalid("channel of %s: %s", p0.URL, err)
	}
	if c0.Rows != 0 {
		return r.invalid("the primary %s has %d replication channel(s)", p0.URL, c0.Rows)
	}
	r.note("channels_before", map[string]any{"replica": c1, "primary_rows": c0.Rows})

	// the room: the data to back up twice, the binary logs to scan, the backup folder
	data, err := rcQuery(p0, "SELECT COALESCE(SUM(DATA_LENGTH + INDEX_LENGTH), 0) FROM information_schema.TABLES WHERE TABLE_SCHEMA NOT IN ('information_schema', 'performance_schema', 'mysql', 'sys')")
	if err != nil {
		return r.invalid("%s", err)
	}
	dataBytes, err := strconv.ParseUint(data, 10, 64)
	if err != nil || dataBytes > reseedCoverageMaxData {
		return r.invalid("the data of %s is %q bytes (%v): more than the %d the test backs up twice", p0.URL, data, err, uint64(reseedCoverageMaxData))
	}
	logs, err := rcRows(p0, "SHOW BINARY LOGS")
	if err != nil {
		return r.invalid("%s", err)
	}
	if len(logs) > 100 {
		return r.invalid("%s has %d binary logs: more than the test scans", p0.URL, len(logs))
	}
	for _, s := range []*cluster.ServerMonitor{p0, p1} {
		free, err := freeBytes(s.GetMyBackupDirectory())
		if err != nil {
			return r.invalid("room in the backup folder of %s: %s", s.URL, err)
		}
		if free < reseedCoverageMinFree+2*dataBytes {
			return r.invalid("the backup folder of %s has %d bytes free, %d needed", s.URL, free, reseedCoverageMinFree+2*dataBytes)
		}
	}
	r.note("capacity", map[string]any{"data_bytes": dataBytes, "binary_logs": len(logs)})

	// nothing else is going on
	switch {
	case cl.IsInBackup():
		return r.invalid("a backup is running")
	case p0.HasAnyReseedingState() || p1.HasAnyReseedingState():
		return r.invalid("a reseed is armed")
	}
	rows, err := rcRows(p0, "SELECT SCHEMA_NAME FROM information_schema.SCHEMATA WHERE SCHEMA_NAME = ?", r.schema)
	if err != nil || len(rows) != 0 {
		return r.invalid("the schema %s of this run exists already (%v)", r.schema, err)
	}
	return true
}

// caseOneAssertions: the default request chose B, the restore completed, db2 points to db1 with healthy
// threads, and a marker written after the restore reaches it.
func (r *reseedCoverageRun) caseOneAssertions(p0, p1 *cluster.ServerMonitor, a, b, cb *artifact, task string, before map[string]int64) {
	// what the request chose: in the job's payload
	t := p1.JobResults.Get(task)
	payload := map[string]string{}
	if t != nil && t.Payload != "" {
		_ = json.Unmarshal([]byte(t.Payload), &payload)
	}
	r.note("case1_job_payload", payload)
	r.check("1 [patch-specific] the job's payload records C, the backup db1 took after db2's transactions (selected_backup_id: no other build writes it)", payload["selected_backup_id"] == strconv.FormatInt(cb.ID, 10) && payload["selected_backup_source"] == cb.Source,
		"selected id %q source %q, C is %d of %s (B is %d of %s, A is %d of %s)", payload["selected_backup_id"], payload["selected_backup_source"], cb.ID, cb.Source, b.ID, b.Source, a.ID, a.Source)
	r.check("1 [observable] B's file is not the file sent (A and C share one path in db1's folder, so this does not tell A from C)", payload["selected_backup_id"] != strconv.FormatInt(b.ID, 10) && payload["backup_path"] != b.Dest, "selected id %q, backup_path %q, B's file %q", payload["selected_backup_id"], payload["backup_path"], b.Dest)
	r.check("1 [observable] the file sent is the one in db1's folder (A's and C's path: the data checks below tell which was restored)", payload["backup_path"] == cb.Dest, "backup_path %q, C's file %q, B's %q, A's %q", payload["backup_path"], cb.Dest, b.Dest, a.Dest)

	// the restore ran: statements reached db2
	after, err := r.counters(p1)
	if err != nil {
		r.invalid("counters of %s after the restore: %s", p1.URL, err)
		return
	}
	r.check("1 the restore stopped the replica's channel", after["Com_stop_slave"] > before["Com_stop_slave"] || after["Com_stop_all_slaves"] > before["Com_stop_all_slaves"],
		"Com_stop_slave %d -> %d, Com_stop_all_slaves %d -> %d", before["Com_stop_slave"], after["Com_stop_slave"], before["Com_stop_all_slaves"], after["Com_stop_all_slaves"])

	// db2 points to db1 and replicates, no 1236
	c, healthy := r.waitChannel(p1, p0, 3*time.Minute)
	r.note("case1_channel_after", c)
	r.check("1 db2 points to db1 with healthy threads, no error", healthy, "%+v", c)
	r.check("1 no error 1236", !strings.Contains(c.IOErr, "1236"), "Last_IO_Errno %q", c.IOErr)

	// a marker written on db1 after B was applied reaches db2
	marker := fmt.Sprintf("m1-%d", time.Now().UnixNano())
	if err := rcExec(p0, fmt.Sprintf("INSERT INTO %s.marker (v) VALUES ('%s')", r.schema, marker)); err != nil {
		r.invalid("marker on %s: %s", p0.URL, err)
		return
	}
	got := false
	var lastN int64
	var lastErr error
	deadline := time.Now().Add(2 * time.Minute)
	for time.Now().Before(deadline) {
		lastN, lastErr = rcCount(p1, "SELECT COUNT(*) FROM "+r.schema+".marker WHERE v = ?", marker)
		if lastErr == nil && lastN == 1 {
			got = true
			break
		}
		time.Sleep(3 * time.Second)
	}
	r.check("1 a marker written after the restore reached db2 (liveness)", got, "marker %s on %s: count %d, error %v", marker, p1.URL, lastN, lastErr)

	// the transaction written after B and before the failover: not in B, so it is on db2 only if the
	// replica, restored from B, applied it from db1's binary log (the position B ended at was served)
	var pn int64
	var pe error
	for deadline := time.Now().Add(2 * time.Minute); time.Now().Before(deadline); time.Sleep(3 * time.Second) {
		pn, pe = rcCount(p1, "SELECT COUNT(*) FROM "+r.schema+".marker WHERE v = ?", r.postBMarker)
		if pe == nil && pn == 1 {
			break
		}
	}
	r.check("1 the transaction written after B and before the failover is on db2 after the restore", pe == nil && pn == 1, "marker %s on %s: count %d, error %v", r.postBMarker, p1.URL, pn, pe)
	rn, re := rcCount(p1, "SELECT COUNT(*) FROM "+r.schema+".t WHERE id IN (21, 22)")
	r.check("1 the rows written after B and before the failover are on db2", re == nil && rn == 2, "count %d, error %v", rn, re)
	sp, spe := rcQuery(p1, "SELECT @@GLOBAL.gtid_slave_pos")
	r.check("1 db2's applied position is past the marker written after B", spe == nil && gtidAtLeast(sp, r.postBGtid), "gtid_slave_pos %q (%v), marker %s", sp, spe, r.postBGtid)
	r.note("case1_post_b", map[string]any{"marker_count": pn, "rows_21_22": rn, "gtid_slave_pos": sp, "marker_gtid": r.postBGtid})
	c2, err := r.channel(p1)
	r.check("1 the threads are healthy after the marker", err == nil && c2.healthy(), "%+v %v", c2, err)

	// every expected row and marker is on BOTH servers afterwards: rows 1..24, the marker written after B
	// and the marker written after the restore
	for _, s := range []*cluster.ServerMonitor{p0, p1} {
		n, e := rcCount(s, "SELECT COUNT(*) FROM "+r.schema+".t WHERE id BETWEEN 1 AND 24")
		r.check("1 rows 1..24 are on "+s.URL, e == nil && n == 24, "count %d, error %v", n, e)
		m1, e1 := rcCount(s, "SELECT COUNT(*) FROM "+r.schema+".marker WHERE v = ?", r.postBMarker)
		m2, e2 := rcCount(s, "SELECT COUNT(*) FROM "+r.schema+".marker WHERE v = ?", marker)
		r.check("1 the marker written after B and the marker written after the restore are on "+s.URL, e1 == nil && e2 == nil && m1 == 1 && m2 == 1, "after B: %d (%v), after the restore: %d (%v)", m1, e1, m2, e2)
	}
}

// refusal: the primary purges its binary logs past every catalogued backup, then the default reseed is
// requested on the replica: it is refused before anything is touched. It needs only a healthy replica of
// the primary and the backups given; it does not depend on any restore, failover or earlier case.
func (r *reseedCoverageRun) refusal(p0, p1 *cluster.ServerMonitor, backups []*artifact, task string, insert func(*cluster.ServerMonitor, int, int) error) bool {
	if err := insert(p0, 30, 34); err != nil {
		return r.invalid("rows on %s: %s", p0.URL, err)
	}
	if err := rcExec(p0, "FLUSH BINARY LOGS"); err != nil {
		return r.invalid("%s", err)
	}
	time.Sleep(5 * time.Second)
	files, err := r.binlogs(p0)
	if err != nil || len(files) == 0 {
		return r.invalid("binary logs of %s: %v", p0.URL, err)
	}
	gone := []string{}
	for _, bk := range backups {
		gone = append(gone, lastGtidOfDomain0(bk.GTID))
	}
	if !r.purgeTo(p0, p1, files[len(files)-1], gone, nil) {
		return false
	}
	return r.requestRefused(p0, p1, task, "refusal", "the request is refused: no backup the primary can serve", "purged", false)
}

// requestRefused: the default reseed of the replica p1 is requested and must be refused before anything
// is touched, for a reason that holds reasonHas. prefix names the phase in the labels, expected says what
// the refusal is. Each label carries a tag: [observable] is a before/after fact of the server or of the
// request's answer, which a build without the check can also be judged by; [patch-specific] reads the
// patch's own record (the reason text, WARN0392, the in-memory reseed state, the job table), which only
// the patched build writes, so on any other build it fails for that reason alone. Then: no STOP, START, CHANGE MASTER or RESET statement reached
// it, its channel, gtid_slave_pos and rows are as they were, nothing is armed, no job was recorded, and
// WARN0392 says why. If the request is accepted instead (a build without the check) the check fails, the
// end of the restore is established, and then: keep = the evidence is left as it is (no cleanup, false);
// otherwise the cluster is checked and the run's schema dropped as usual.
func (r *reseedCoverageRun) requestRefused(p0, p1 *cluster.ServerMonitor, task, prefix, expected, reasonHas string, keep bool) bool {
	cl := r.cl

	// the counters are checked to move before they are trusted to stay still: a STOP/START of the
	// replica's channel, outside the request
	c0, err := r.counters(p1)
	if err != nil {
		return r.invalid("counters of %s: %s", p1.URL, err)
	}
	p1.ReplicationLink().Stop(cluster.LinkByTest)
	p1.ReplicationLink().Start(cluster.LinkByTest)
	cMid, err := r.counters(p1)
	if err != nil || cMid["Com_stop_slave"] <= c0["Com_stop_slave"] || cMid["Com_start_slave"] <= c0["Com_start_slave"] {
		return r.invalid("the Com_ counters did not move on a STOP/START of %s: %v %v %v", p1.URL, c0, cMid, err)
	}
	if _, healthy := r.waitChannel(p1, p0, 2*time.Minute); !healthy {
		return r.invalid("%s does not replicate again after the STOP/START that proved the counters", p1.URL)
	}
	time.Sleep(5 * time.Second)

	before, err := r.counters(p1)
	if err != nil {
		return r.invalid("counters of %s: %s", p1.URL, err)
	}
	posBefore, e1 := rcQuery(p1, "SELECT @@GLOBAL.gtid_slave_pos")
	rowsBefore, e2 := rcCount(p1, "SELECT COUNT(*) FROM "+r.schema+".t")
	chBefore, e3 := r.channel(p1)
	if e1 != nil || e2 != nil || e3 != nil {
		return r.invalid("state of %s before the refused request: %v %v %v", p1.URL, e1, e2, e3)
	}
	if !chBefore.healthy() || !chBefore.pointsTo(p0) {
		return r.invalid("%s does not replicate from %s before the refused request: %+v", p1.URL, p0.URL, chBefore)
	}
	jobBefore := p1.JobResults.Get(task)
	var startBefore, endBefore int64
	if jobBefore != nil {
		startBefore, endBefore = jobBefore.Start, jobBefore.End
	}
	r.note("refusal_before", map[string]any{"counters": before, "gtid_slave_pos": posBefore, "rows": rowsBefore, "channel": chBefore})

	requested := time.Now().Unix()
	reqErr := p1.JobReseedLogicalBackup(context.Background(), "default")
	if reqErr == nil {
		// the request was accepted although nothing can serve it: a restore may be in flight, so nothing is
		// touched or cleaned up until the job's end is established by its flags AND the replica's sessions
		r.check(prefix+" [observable] "+expected, false, "the request was accepted")
		ended, state, detail := r.waitReseedEnd(p1, task, requested)
		if !ended {
			r.ambiguous = "refusal: the request was accepted and the restore did not end: " + detail
			r.errf("AMBIGUOUS_RESTORE: %s: nothing is cleaned up", r.ambiguous)
			return false
		}
		if live, err := r.restoreInFlight(p1); err != nil || len(live) > 0 {
			r.ambiguous = fmt.Sprintf("refusal: the job ended (state %d) but a restore may still run on %s: %v %v", state, p1.URL, live, err)
			r.errf("AMBIGUOUS_RESTORE: %s: nothing is cleaned up", r.ambiguous)
			return false
		}
		// the restore is established to have ended
		r.note("refusal_unexpected_job", detail)
		if keep {
			return false
		}
		return r.finish(p0, p1)
	}
	r.check(prefix+" [observable] "+expected, true, "%v", reqErr)
	r.check(prefix+" [patch-specific] the refusal reason names why", strings.Contains(reqErr.Error(), reasonHas), "%q does not hold %q", reqErr.Error(), reasonHas)
	r.note("refusal_reason", reqErr.Error())
	after, cerr := r.counters(p1)
	if cerr != nil {
		return r.invalid("counters of %s after the request: %s", p1.URL, cerr)
	}
	for _, name := range reseedCoverageCounters {
		r.check(prefix+" [observable] no "+name+" reached "+p1.URL, after[name] == before[name], "%d before, %d after", before[name], after[name])
	}
	posAfter, e1 := rcQuery(p1, "SELECT @@GLOBAL.gtid_slave_pos")
	rowsAfter, e2 := rcCount(p1, "SELECT COUNT(*) FROM "+r.schema+".t")
	chAfter, e3 := r.channel(p1)
	if e1 != nil || e2 != nil || e3 != nil {
		return r.invalid("state of %s after the refused request: %v %v %v", p1.URL, e1, e2, e3)
	}
	r.check(prefix+" [observable] the channel is as it was (source, mode, threads)", chAfter.Host == chBefore.Host && chAfter.Port == chBefore.Port && chAfter.Using == chBefore.Using && chAfter.healthy(), "%+v -> %+v", chBefore, chAfter)
	r.check(prefix+" [observable] gtid_slave_pos did not go back (no restore)", posBefore != "" && posAfter != "" && gtidAtLeast(posAfter, posBefore), "%q -> %q", posBefore, posAfter)
	r.check(prefix+" [observable] no rows were removed", rowsAfter >= rowsBefore, "%d -> %d", rowsBefore, rowsAfter)
	r.check(prefix+" [patch-specific] the server is not armed for a reseed (in-memory state)", !p1.HasAnyReseedingState(), "the server is armed for %q", p1.IsReseeding)
	jobAfter := p1.JobResults.Get(task)
	var startAfter, endAfter int64
	if jobAfter != nil {
		startAfter, endAfter = jobAfter.Start, jobAfter.End
	}
	r.check(prefix+" [patch-specific] no reseed job was recorded (job table)", startAfter == startBefore && endAfter == endBefore, "start %d -> %d, end %d -> %d", startBefore, startAfter, endBefore, endAfter)
	deadline := time.Now().Add(time.Duration(4*cl.Conf.MonitoringTicker+10) * time.Second)
	warned := false
	for time.Now().Before(deadline) {
		if cl.StateMachine.IsInStateList("WARN0392") {
			warned = true
			break
		}
		time.Sleep(2 * time.Second)
	}
	r.check(prefix+" [patch-specific] WARN0392 is open and says the reseed was refused", warned, "WARN0392 open: %v (waited up to %ds)", warned, 4*cl.Conf.MonitoringTicker+10)
	if warned && r.lifetime {
		r.observeWarnLifetime(prefix, p1, reasonHas)
	}
	return true
}

// binlogExpiryOutlastsTheRun: automatic expiry is off (0) or at least a day. The files of a fixture
// are minutes old and the run lasts well under a day, so no file can expire in it (the product's own
// default is 5 days); expire_logs_days is an alias of the same setting in MariaDB 11.8 and is not read.
func binlogExpiryOutlastsTheRun(seconds string) bool {
	if strings.TrimSpace(seconds) == "" {
		return false
	}
	n, err := strconv.ParseInt(strings.TrimSpace(seconds), 10, 64)
	return err == nil && (n == 0 || n >= 86400)
}

// gtidAtLeast: the domain-0 sequence of a is not below that of b.
func gtidAtLeast(a, b string) bool {
	x, ok1 := gtidSeq(a)
	y, ok2 := gtidSeq(b)
	return ok1 && ok2 && x >= y
}

// finish drops this run's own schema and checks the cluster ends as it was found; each failure is
// reported on its own and nothing is repaired here.
func (r *reseedCoverageRun) finish(p0, p1 *cluster.ServerMonitor) bool {
	cl := r.cl
	if r.schemaOwned {
		if err := rcExec(cl.GetMaster(), "DROP DATABASE "+r.schema); err != nil {
			r.cleanup = append(r.cleanup, fmt.Sprintf("drop of %s: %s", r.schema, err))
		}
	}
	m := cl.GetMaster()
	if m == nil || m.URL != p0.URL {
		r.topology = append(r.topology, fmt.Sprintf("the primary is %v, it was %s", m, p0.URL))
	}
	if c, ok := r.waitChannel(p1, p0, 3*time.Minute); !ok {
		r.topology = append(r.topology, fmt.Sprintf("%s does not replicate from %s: %+v", p1.URL, p0.URL, c))
	}
	if len(cl.GetSlaves()) != 1 {
		r.topology = append(r.topology, fmt.Sprintf("%d replicas, there was 1", len(cl.GetSlaves())))
	}
	return r.passed()
}
