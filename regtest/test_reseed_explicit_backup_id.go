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
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/backupmgr"
)

// TestReseedExplicitBackupID (#2398): what a logical reseed requested for a backup chosen by its ID
// does (ReseedFromBackupID: the API's reseed from a backup id), as opposed to the default reseed
// (JobReseedLogicalBackup), which is the one #2398 is about. The test characterizes the behaviour of
// the build it runs on; it is meant to be run, unchanged, on a baseline build and on a build with a
// change to the reseed (the PR of #2398), and the two RESULT/OUTCOMES lines compared.
//
//	S1  an ID of a completed logical backup whose artifact is on disk. The backup of the primary
//	    (L1) and a registered copy of it (X: a discovered backup the default reseed never takes,
//	    edited to carry a marker row) are requested one after the other. For each: the ID asked
//	    for, the artifact the job's payload names, and the data the replica ends with (the marker
//	    is only in X's file, so it tells which artifact was loaded), the replication state.
//	F   the chosen file gone before the job runs. A second registered copy (Y, test-owned) is
//	    requested and its file removed as soon as the request returns, before the monitor's next
//	    tick launches the job. What the job did is observed: the marker only Y's file holds, the
//	    job's outcome, and the second at which it started against the second the file was removed.
//	    A job that started before the removal read the file: the ordering was not obtained and F
//	    is NOT_RUN, never an answer. The ordering is the test's own race (no hook): it is not
//	    forced.
//	S2  a logical backup retained only in an archive. A local restic archive of the cluster (its
//	    own, listed and detached) is attached, backup H1 is taken, pushed and its original
//	    removed (backup-archive-remove-original). Requested by its ID, and the catalogue records of
//	    earlier archive-only backups of the cluster too: the answer (refusal or not) with its
//	    text, and what each of the four conditions is at that moment: catalogue visibility (the
//	    record, the catalogue view), archive attachment (the attached archive), snapshot
//	    availability (the record's snapshot for the attached archive), artifact location (the
//	    file on disk). A refusal must change nothing (statement counters, job record, replica
//	    channel, GTID). As a control the default reseed is then requested with H1 still the
//	    source's last backup, and what it did is recorded (fetched back or not).
//	S3  a backup whose recorded position the primary no longer serves. The archive detached
//	    again, a local backup A of the primary is taken, rows are written, the primary's binary
//	    logs are rotated (FlushLogs) and purged to its newest file (PurgeBinlogTo), once the replica
//	    has read them. The purge boundary is read from the primary's own first Gtid_list event: if
//	    A's GTID is not covered by it the condition is established, else SETUP_INVALID (not a
//	    finding). A is requested by ID: whether the request refuses, whether the restore starts and
//	    how the replica ends (the product's own error, read from the channel). A covered control
//	    follows (backup C taken after the purge, requested by ID): it must end with a healthy,
//	    caught-up replica, which also puts the replica right again.
//	end the earlier archive-only records are requested once more with the archive detached.
//
// Labels in the output: S1/S2 expectations are checks (CHECK ... PASS/FAIL): a requested backup
// must be the one restored, and a refusal must change nothing. F and S3 are observations
// (EVIDENCE, OUTCOMES): what the build does there is the finding, not a pass or a fail, so the
// native result is PASS when every scenario was constructed without ambiguity and the checks
// held. A native PASS does not say the behaviour is the desired one.
//
// The registered copies need backup-verification-registered-proven off (set in memory, restored).
// The settings the run changes are in memory and the runner restores the configuration; the archive
// settings are put back by the run (the entry that was listed stays, the repository the run created
// and its snapshots stay: the folder archive-eid-<start> beside the default archive folder, which is
// the run's own and never reused). It leaves: the snapshots in that repository, the binary logs the
// fixture wrote and the primary's purged ones, the replica holding the data of the last restore.
// It removes its two copies, its own schema and the backups of the primary it made (the catalogue
// records attributed to its own backup jobs H1, A, C and the artifacts they name), and nothing else.
//
// What its first backup replaces: nothing, or the run is refused. The product has one artifact path
// per tool in the primary's backup folder, so a new backup replaces the last one of that tool and
// retires its record. When anything of the tool is in that folder, or a live record of it points
// into it, the run is SETUP_INVALID before it changes anything and lists what is there; it takes no
// consent file, marker or flag and never replaces what it did not create. The folder is read again
// before the first write. At its end the run removes only what it made, and only when it started
// from an empty folder and its restores are shown to have ended; what it cannot remove is reported
// as CLEANUP_FAILED, since the next run refuses until it is gone.
//
// Named-only (not in ALL): it restores backups on a replica, may leave it in replication error
// 1236 on purpose, attaches an archive and purges binary logs. A dedicated, disposable MariaDB
// master-slave cluster the operator declared (the cluster's exact name in
// REPMAN_REGTEST_DISPOSABLE_CLUSTERS, in the environment of the server process, as the other named
// tests that change a cluster do); any other is a SKIP before anything is changed. Classes in the
// RESULT line: SKIP, AMBIGUOUS_RESTORE (nothing is cleaned up), SETUP_INVALID, ASSERTION_FAILED,
// CLEANUP_FAILED, TOPOLOGY_FAILED, PASS.
//
// Run by name: /api/clusters/<cluster>/tests/actions/run/testReseedExplicitBackupID
func (regtest *RegTest) TestReseedExplicitBackupID(cl *cluster.Cluster, conf string, test *cluster.Test) bool {
	return eidEntry(cl, test, config.ConstBackupLogicalTypeMysqldump)
}

// TestReseedExplicitBackupIDMydumper is the S4 scenario of testReseedExplicitBackupID with real
// mydumper backups and the product's myloader restore: an older backup kept only in its archive,
// a newer backup owning its destination, the older one verified at the integrity level and then
// requested by its ID. It needs the mydumper and myloader the product uses (a SKIP before anything
// is changed when they are not there), switches backup-logical-type for the run only (restored), and
// has the same guards as the mysqldump test: a disposable declared cluster, a repository the run
// creates, a primary whose backup folder holds nothing of mydumper (else SETUP_INVALID, nothing
// replaced), and the removal at its end of the backups it made and nothing else.
//
// Run by name: /api/clusters/<cluster>/tests/actions/run/testReseedExplicitBackupIDMydumper
func (regtest *RegTest) TestReseedExplicitBackupIDMydumper(cl *cluster.Cluster, conf string, test *cluster.Test) bool {
	return eidEntry(cl, test, config.ConstBackupLogicalTypeMydumper)
}

func eidEntry(cl *cluster.Cluster, test *cluster.Test, format string) bool {
	if why := eidSkip(cl, format); why != "" {
		test.SkipReason = why
		return false
	}
	e := eidNewEdgeRun(cl)
	if e == nil {
		test.SkipReason = "needs a primary and a replica"
		return false
	}
	e.name = "explicit backup id " + format
	r := &eidRun{edgeRun: e, started: time.Now(), evidence: map[string]any{}, outcomes: map[string]string{}, format: format, task: "reseed" + format}
	defer r.report()
	return r.run()
}

// eidNewEdgeRun is the primary and the replica a run reseeds; the logical type is checked by eidSkip.
func eidNewEdgeRun(cl *cluster.Cluster) *edgeRun {
	e := &edgeRun{cl: cl, m: cl.GetMaster()}
	if slaves := cl.GetSlaves(); len(slaves) > 0 {
		e.r = slaves[0]
	}
	if e.m == nil || e.r == nil {
		return nil
	}
	return e
}

const (
	eidMarkerCopy      = 5001
	eidMarkerFallback  = 6001
	eidJobLimit        = 30 * time.Minute
	eidPushWait        = 15 * time.Minute
	eidCancelledResult = "cancelled by user"
	// the password of the cluster's own local test repository: a fixed value, as the other
	// regression tests of the archive use for a repository of their own
	eidArchivePassword = "test"
)

// eidSkip is why the test does not apply, "" when it does.
func eidSkip(cl *cluster.Cluster, format string) string {
	master := cl.GetMaster()
	switch {
	case !disposableClusterListed(os.Getenv(taggedRejoinDisposableEnv), cl.Name):
		return "the cluster is not declared disposable (" + taggedRejoinDisposableEnv + " in the environment of the replication-manager server process): the test restores backups on a replica, may leave it in replication error and purges binary logs"
	case master == nil:
		return "no primary"
	case !master.IsMariaDB():
		return "MariaDB only: the GTID position and the binary log state are read as MariaDB has them"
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
	case format == config.ConstBackupLogicalTypeMysqldump && cl.Conf.BackupLogicalType != config.ConstBackupLogicalTypeMysqldump:
		return "backup-logical-type mysqldump needed"
	case format == config.ConstBackupLogicalTypeMydumper && cl.Conf.BackupLogicalType != config.ConstBackupLogicalTypeMysqldump && cl.Conf.BackupLogicalType != config.ConstBackupLogicalTypeMydumper:
		return "backup-logical-type " + cl.Conf.BackupLogicalType + ": the run switches mysqldump or mydumper only"
	case cl.Conf.MonitorScheduler && (cl.Conf.SchedulerBackupLogical || cl.Conf.SchedulerBackupPhysical) || cl.GetSchedule("backuplogical") != nil || cl.GetSchedule("backupphysical") != nil:
		return "a scheduled logical or physical backup is registered in the cluster's scheduler: a backup it started could not be told from the run's own"
	case cl.Conf.BackupSaveScript != "" || cl.Conf.BackupSplitMysqlUser:
		return "backup-save-script or backup-split-mysql-user is set: the run's backups would not be the plain dump it describes"
	case cl.Conf.BackupLoadScript != "":
		return "backup-load-script is set: the script seeds the replica, not a backup"
	}
	if format == config.ConstBackupLogicalTypeMydumper {
		return eidMydumperTools(cl)
	}
	return ""
}

// eidMydumperTools is why the mydumper test cannot run: the mydumper and the myloader the product
// uses must be there, and the product must know the mydumper's version. "" when they are.
func eidMydumperTools(cl *cluster.Cluster) string {
	for name, path := range map[string]string{"mydumper": cl.GetMyDumperPath(), "myloader": cl.GetMyLoaderPath()} {
		if st, err := os.Stat(path); err != nil || st.IsDir() {
			return fmt.Sprintf("%s is not installed where the product looks for it (%s): the restore of a mydumper backup is a myloader run, no other tool stands for it", name, path)
		}
	}
	if cl.VersionsMap.Get("mydumper") == nil {
		return "the product reads no mydumper version: it refuses a mydumper backup or restore"
	}
	return ""
}

type eidRun struct {
	*edgeRun
	started   time.Time
	setup     []string
	cleanup   []string
	topology  []string
	notRun    []string
	ambiguous string
	evidence  map[string]any
	outcomes  map[string]string
	copies    []string          // the artifacts of the registered copies the run made: its own, the only files it removes
	copyIDs   map[string]int64  // catalogue IDs attributed to successful copy registrations, separately from file ownership
	schema    bool              // the run created its schema
	stage     string            // PREFLIGHT when the run ended before it changed anything, EXECUTED after
	terminal  map[string]string // the terminal restore outcome, cached for the current cleanup boundary
	gtid      bool

	archiveEntry string // the archive entry the run created, "" when it created none
	archiveOrig  eidArchiveSettings
	archiveOn    bool   // the run attached the archive and has not put it back
	passwordSeen string // fingerprint of the restic password as the cluster resolved it before the run (in memory only, never reported)

	format string // mysqldump or mydumper: the tool of the backups and of the restores
	task   string // the reseed task of that tool ("reseedmysqldump", "reseedmydumper")

	jobs []*eidJob // every restore request the run made (accepted or refused), in order: the basis of the terminal restore outcome

	clean bool // the primary's backup folder was seen empty of the tool (requireEmptyFolder): the only case in which the run removes backups at its end

	settingsSaved    *eidSettings // the settings as found, before the run changed any
	settingsRestored bool

	h1   int64   // backup H1 (S2)
	hist []int64 // the archive-only records the run created (never one that was in the catalogue before it started)

	pre    map[int64]bool   // the catalogue's ids before the run did anything
	preRec map[int64]string // a fingerprint of each of those records, to report a change at the end (evidence, not a verdict)
	own    map[int64]bool   // the ids the run's own operations produced, taken from the catalogue when they appeared
	repo   string           // the archive repository the run created (the only one it uses), "" before

	oldRepo          string // the cluster's configured repository, read only (never used by the run)
	oldRepoSnapshots int    // its snapshot files when the run started
}

// claimID records that the run's own operation produced the catalogue record id. An id that was in
// the catalogue before the run is never the run's, whatever its value.
func (r *eidRun) claimID(id int64, what string) bool {
	if r.pre[id] {
		return r.invalid("%s produced the id %d, which was in the catalogue before the run: it is not claimed", what, id)
	}
	if r.own == nil {
		r.own = map[int64]bool{}
	}
	r.own[id] = true
	return true
}

// catalogueIDs is the set of the catalogue's ids now.
func (r *eidRun) catalogueIDs() map[int64]bool {
	ids := map[int64]bool{}
	for id := range r.cl.GetBackups() {
		ids[id] = true
	}
	return ids
}

func eidRecordFingerprint(m *backupmgr.BackupMetadata) string {
	b, err := json.Marshal(m)
	if err != nil {
		return "unreadable"
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

func (r *eidRun) note(key string, v any) {
	r.evidence[key] = v
	b, _ := json.Marshal(v)
	r.logf("TEST", "EVIDENCE %s %s", key, b)
}

func (r *eidRun) invalid(format string, args ...any) bool {
	msg := fmt.Sprintf(format, args...)
	r.setup = append(r.setup, msg)
	r.logf(config.LvlErr, "SETUP_INVALID: %s", msg)
	return false
}

func (r *eidRun) class() string {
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

func (r *eidRun) report() {
	terminal := r.terminalRestore()
	for _, q := range []string{"S1", "F", "S2", "S3", "S4"} {
		if _, ok := r.outcomes[q]; !ok {
			r.outcomes[q] = "NOT_RUN"
		}
	}
	for _, q := range []string{"S1", "S2", "S3", "S4"} {
		for _, f := range r.failures {
			switch {
			case !strings.HasPrefix(f, q+" "):
			case q == "S3":
				if !strings.HasSuffix(r.outcomes[q], ";CONTROL_FAILED") {
					r.outcomes[q] += ";CONTROL_FAILED"
				}
			default:
				r.outcomes[q] = "ASSERTION_FAILED"
			}
		}
	}
	out, _ := json.Marshal(map[string]any{
		"class": r.class(), "stage": r.stage, "ambiguous": r.ambiguous, "setup": r.setup, "assertions": r.failures,
		"cleanup": r.cleanup, "topology": r.topology, "not_run": r.notRun,
		"seconds": int(time.Since(r.started).Seconds()), "terminal_restore_outcome": terminal,
	})
	r.logf("TEST", "RESULT %s", out)
	oc, _ := json.Marshal(r.outcomes)
	r.logf("TEST", "OUTCOMES %s", oc)
	if ev, err := json.Marshal(r.evidence); err == nil {
		r.logf("TEST", "EVIDENCE_ALL %s", ev)
	}
}

// ---- SQL: every error returned

func eidQuery(s *cluster.ServerMonitor, q string, args ...any) (string, error) {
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

func eidExec(s *cluster.ServerMonitor, q string) error {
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

func eidCount(s *cluster.ServerMonitor, q string, args ...any) (int64, error) {
	v, err := eidQuery(s, q, args...)
	if err != nil {
		return 0, err
	}
	n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s: %q is not a number", q, v)
	}
	return n, nil
}

func eidRows(s *cluster.ServerMonitor, q string) ([]map[string]string, error) {
	if s == nil || s.Conn == nil {
		return nil, fmt.Errorf("no connection")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	rows, err := s.Conn.QueryxContext(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", q, err)
	}
	defer rows.Close()
	var out []map[string]string
	for rows.Next() {
		m := map[string]interface{}{}
		if err := rows.MapScan(m); err != nil {
			return nil, fmt.Errorf("%s: %w", q, err)
		}
		row := map[string]string{}
		for k, v := range m {
			switch x := v.(type) {
			case nil:
				row[k] = ""
			case []byte:
				row[k] = string(x)
			default:
				row[k] = fmt.Sprint(x)
			}
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// eidCounters are the statements a reseed sends to a replica, as MariaDB counts them.
var eidCounters = []string{"Com_stop_slave", "Com_stop_all_slaves", "Com_start_slave", "Com_start_all_slaves", "Com_change_master", "Com_reset"}

func (r *eidRun) counters(s *cluster.ServerMonitor) (map[string]int64, error) {
	out := map[string]int64{}
	for _, name := range eidCounters {
		rows, err := eidRows(s, "SHOW GLOBAL STATUS LIKE '"+name+"'")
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

func eidSameCounters(a, b map[string]int64) bool {
	if len(a) != len(b) || len(a) == 0 {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// eidChannel is the replica's replication channel as the server reports it.
type eidChannel struct {
	Rows                                                         int
	Host, Port, Using, IOPos, File, IOErrno, IOErr, SQLErrno, IO string
	SQL                                                          string
}

// sameLink compares what a refused request must not change: the link and its state, not the
// positions, which advance with whatever the primary writes (the monitor writes too).
func (c eidChannel) sameLink(o eidChannel) bool {
	return c.Rows == o.Rows && c.Host == o.Host && c.Port == o.Port && c.Using == o.Using && c.IO == o.IO && c.SQL == o.SQL &&
		c.IOErrno == o.IOErrno && c.SQLErrno == o.SQLErrno
}

func (c eidChannel) healthy() bool {
	return c.Rows == 1 && c.IO == "Yes" && c.SQL == "Yes" && (c.IOErrno == "0" || c.IOErrno == "") && (c.SQLErrno == "0" || c.SQLErrno == "")
}

func (r *eidRun) channel(s *cluster.ServerMonitor) (eidChannel, error) {
	rows, err := eidRows(s, "SHOW ALL SLAVES STATUS")
	if err != nil {
		return eidChannel{}, err
	}
	c := eidChannel{Rows: len(rows)}
	if len(rows) >= 1 {
		m := rows[0]
		c = eidChannel{Rows: len(rows), Host: m["Master_Host"], Port: m["Master_Port"], Using: m["Using_Gtid"], IOPos: m["Gtid_IO_Pos"],
			File: m["Master_Log_File"], IOErrno: m["Last_IO_Errno"], IOErr: m["Last_IO_Error"], SQLErrno: m["Last_SQL_Errno"], IO: m["Slave_IO_Running"], SQL: m["Slave_SQL_Running"]}
	}
	return c, nil
}

func (r *eidRun) waitHealthy(within time.Duration) (eidChannel, bool) {
	deadline := time.Now().Add(within)
	for {
		c, err := r.channel(r.r)
		if err == nil && c.healthy() && !r.r.IsDown() {
			return c, true
		}
		if time.Now().After(deadline) {
			return c, false
		}
		time.Sleep(3 * time.Second)
	}
}

// slavePos is the replica's gtid_slave_pos and the primary's gtid_binlog_state, as read now.
func (r *eidRun) positions() map[string]string {
	out := map[string]string{}
	if v, err := eidQuery(r.r, "SELECT @@GLOBAL.gtid_slave_pos"); err == nil {
		out["replica_gtid_slave_pos"] = v
	} else {
		out["replica_gtid_slave_pos"] = "ERR " + err.Error()
	}
	if v, err := eidQuery(r.m, "SELECT @@GLOBAL.gtid_binlog_state"); err == nil {
		out["primary_gtid_binlog_state"] = v
	} else {
		out["primary_gtid_binlog_state"] = "ERR " + err.Error()
	}
	return out
}

// openWarnings are the open states the reseed paths use, as "KEY@server".
func (r *eidRun) openWarnings() []string {
	want := map[string]bool{"WARN0075": true, "WARN0111": true, "WARN0188": true, "WARN0249": true, "WARN0252": true, "WARN0352": true, "WARN0392": true}
	var out []string
	for _, st := range r.cl.StateMachine.GetOpenStates() {
		if want[st.ErrKey] {
			out = append(out, st.ErrKey+"@"+st.ServerUrl)
		}
	}
	sort.Strings(out)
	return out
}

// ---- jobs

// eidJob is what the run keeps of one request.
type eidJob struct {
	ID        int64             `json:"backup_id"`
	Label     string            `json:"label"`
	ReqErr    string            `json:"request_error,omitempty"`
	Accepted  bool              `json:"accepted"`
	Ended     bool              `json:"ended"`
	State     int               `json:"job_state"`
	Result    string            `json:"job_result,omitempty"`
	Start     int64             `json:"job_start_unix"`
	End       int64             `json:"job_end_unix"`
	Payload   map[string]string `json:"payload_keys,omitempty"`
	NewJob    bool              `json:"job_record_changed"`
	Same      bool              `json:"statement_counters_unchanged"`
	Requested time.Time         `json:"-"`
	Returned  time.Time         `json:"-"`
}

func (r *eidRun) taskCopy(s *cluster.ServerMonitor) *config.Task {
	if t := s.JobResults.Get(r.task); t != nil {
		c := *t
		return &c
	}
	return nil
}

func eidSameTask(a, b *config.Task) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// payloadKeys reads the keys of a job's payload that say which backup it carries; the rest of the
// payload is not kept.
func eidPayloadKeys(payload string) map[string]string {
	all := map[string]string{}
	out := map[string]string{}
	if payload == "" || json.Unmarshal([]byte(payload), &all) != nil {
		return out
	}
	for _, k := range []string{"backup_path", "backup_type", "selected_backup_id", "selected_backup_source", "request_stop_attempted",
		"staged_backup_id", "staged_backup_source", "staged_backup_snapshot", "staged_backup_dest", "staged_backup_path", "staged_backup_work"} {
		if v, ok := all[k]; ok {
			out[k] = v
		}
	}
	return out
}

// request sends the reseed of the replica from backup id and, when it is accepted, waits for the job
// to end. It never waits for a refused request. An ended wait that cannot be shown to have ended is
// ambiguous.
func (r *eidRun) request(label string, id int64, start func() error) *eidJob {
	s := r.r
	j := &eidJob{ID: id, Label: label}
	before, cerr := r.counters(s)
	taskBefore := r.taskCopy(s)
	j.Requested = time.Now()
	r.jobs = append(r.jobs, j) // before the call: a request that panics or never returns is still on the record
	reqErr := start()
	j.Returned = time.Now()
	if reqErr != nil {
		j.ReqErr = reqErr.Error()
		after, cerr2 := r.counters(s)
		j.Same = cerr == nil && cerr2 == nil && eidSameCounters(before, after)
		j.NewJob = !eidSameTask(taskBefore, r.taskCopy(s))
		r.note("request_"+label, j)
		return j
	}
	j.Accepted = true
	t, ended, detail := r.waitJob(j.Requested.Unix())
	if !ended {
		r.ambiguous = fmt.Sprintf("%s: %s", label, detail)
		r.logf(config.LvlErr, "AMBIGUOUS_RESTORE: %s: nothing is cleaned up", r.ambiguous)
		r.note("request_"+label, j)
		return j
	}
	j.Ended, j.State, j.Result, j.Start, j.End = true, t.State, eidTrim(t.Result, 300), t.Start, t.End
	j.Payload = eidPayloadKeys(t.Payload)
	j.NewJob = true
	if j.Result == eidCancelledResult {
		// Cancellation closes the job and clears its reservation, even when its restore is still running.
		j.Ended = false
		r.ambiguous = fmt.Sprintf("%s: the job was cancelled; its restore is not shown to have ended", label)
		r.logf(config.LvlErr, "AMBIGUOUS_RESTORE: %s: nothing is cleaned up", r.ambiguous)
		r.note("request_"+label, j)
		return j
	}
	after, cerr2 := r.counters(s)
	j.Same = cerr == nil && cerr2 == nil && eidSameCounters(before, after)
	r.note("request_"+label, j)
	return j
}

func eidTrim(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return s[:n]
	}
	return s
}

// waitJob waits for the job of the reseed task that ends after requested: the reseeding state
// cleared and the task's result done. A restore still running (a client process of the replica's
// restore) is looked for by the caller through the channel and the job record only.
func (r *eidRun) waitJob(requested int64) (*config.Task, bool, string) {
	s := r.r
	deadline := time.Now().Add(eidJobLimit)
	for {
		t := r.taskCopy(s)
		if !s.HasReseedingState(r.task) && t != nil && t.Done == 1 && t.End >= requested {
			return t, true, ""
		}
		if time.Now().After(deadline) {
			return nil, false, fmt.Sprintf("the reseed job did not end within %s: %+v", eidJobLimit, t)
		}
		time.Sleep(2 * time.Second)
	}
}

func (r *eidRun) explicit(label string, id int64) *eidJob {
	return r.request(label, id, func() error { return r.cl.ReseedFromBackupID(r.r, id) })
}

// ---- the fixture

func (r *eidRun) seedTable() error {
	created, err := eidSeedFixture(func(q string) error { return eidExec(r.m, q) })
	r.schema = r.schema || created
	return err
}

// eidSeedFixture creates the schema reseedtest, its table and the seed rows with exec. created is true only when its own
// CREATE DATABASE, which refuses a schema that exists, succeeded: the only thing that makes the schema the run's to drop.
func eidSeedFixture(exec func(q string) error) (created bool, err error) {
	stmts := []string{
		"CREATE DATABASE reseedtest",
		"CREATE TABLE " + edgeTable + " (id INT PRIMARY KEY, v VARCHAR(64) NOT NULL) ENGINE=InnoDB",
	}
	var rows []string
	for i := eidRowsSeed.From; i <= eidRowsSeed.To; i++ {
		rows = append(rows, fmt.Sprintf("(%d,'row-%d')", i, i))
	}
	stmts = append(stmts, "INSERT INTO "+edgeTable+" VALUES "+strings.Join(rows, ","))
	for _, q := range stmts {
		if err := exec(q); err != nil {
			return created, err
		}
		created = true
	}
	return created, nil
}

func (r *eidRun) addRows(rg eidRange, label string) error {
	var rows []string
	for i := rg.From; i <= rg.To; i++ {
		rows = append(rows, fmt.Sprintf("(%d,'%s-%d')", i, label, i))
	}
	return eidExec(r.m, "INSERT INTO "+edgeTable+" VALUES "+strings.Join(rows, ","))
}

func eidSHA256(path string) (string, error) {
	st, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if st.IsDir() {
		return eidTreeSHA256(path)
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
	return hex.EncodeToString(h.Sum(nil)), nil
}

// eidTreeSHA256 is the digest of a folder: the relative name and the content of every regular file, in
// name order (a mydumper backup is a folder). A name, a missing file or a changed byte changes it.
func eidTreeSHA256(root string) (string, error) {
	var names []string
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() {
			names = append(names, p)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	sort.Strings(names)
	h := sha256.New()
	for _, p := range names {
		rel, _ := filepath.Rel(root, p)
		fmt.Fprintf(h, "%s\x00", rel)
		f, err := os.Open(p)
		if err != nil {
			return "", err
		}
		_, err = io.Copy(h, f)
		f.Close()
		if err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// registerCopy copies the artifact of a backup into the primary's backup folder under name, adds
// the marker row before its footer and registers it as an operator would. The copy is the run's
// own: it is recorded for the removal.
func (r *eidRun) registerCopy(name, from string, marker int, label string) (*backupmgr.BackupMetadata, bool) {
	e := r.edgeRun
	path := filepath.Join(e.m.GetMyBackupDirectory(), name)
	if m := e.registered(path); m != nil {
		return nil, r.invalid("copy %s: catalogue already holds backup %d at that path", name, m.Id)
	}
	if err := r.claimCopy(path); err != nil {
		r.invalid("copy %s: %s", name, err)
		return nil, false
	}
	if err := copyBackupArtifact(from, path, time.Now().Add(-2*time.Hour)); err != nil {
		r.invalid("copy %s: %s", name, err)
		return nil, false
	}
	if err := editDump(path, fmt.Sprintf("INSERT INTO %s VALUES (%d,'%s');\n", edgeTable, marker, label)); err != nil {
		r.invalid("edit %s: %s", name, err)
		return nil, false
	}
	before := r.catalogueIDs()
	meta, err := e.register(path)
	if err != nil || meta == nil || !meta.Discovered || !meta.Completed || meta.Dest != path || meta.Source != e.m.URL {
		r.invalid("register %s: %v %+v", name, err, meta)
		return nil, false
	}
	if r.pre[meta.Id] || before[meta.Id] {
		return nil, r.invalid("register %s: backup %d is not a new catalogue record", name, meta.Id)
	}
	if r.copyIDs == nil {
		r.copyIDs = make(map[string]int64)
	}
	r.copyIDs[path] = meta.Id
	return meta, true
}

// claimCopy creates the file of a registered copy, which must not exist, and records it for the removal: the run only
// overwrites and removes a file its own exclusive creation made.
func (r *eidRun) claimCopy(path string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	r.copies = append(r.copies, path)
	return f.Close()
}

// ---- the run

func (r *eidRun) run() bool {
	// the stage is set first: every path through the run has one. PREFLIGHT = nothing durable has been changed: the only
	// changes are the in-memory settings below, put back by conclude (and by the deferred restore); EXECUTED from the
	// first action that writes anything (the schema of the run, its backups, its archive: every scenario)
	r.stage = "PREFLIGHT"
	cl := r.cl
	e := r.edgeRun
	// the settings as found, before anything is changed, so that every way out restores them: a
	// failed preflight included (conclude), a panic included (the deferred restore). An ambiguous end
	// keeps them as they are, since a restore that may still run depends on them (conclude).
	saved := eidReadSettings(cl.Conf)
	r.settingsSaved = &saved
	r.note("settings_before", saved)
	defer func() {
		if r.ambiguous == "" {
			r.restoreSettings()
		}
	}()
	r.gtid = e.r.HasGTIDReplication()
	cl.Conf.BackupVerificationRegisteredProven = false
	cl.Conf.SchedulerJobsExecRemote = ""
	cl.Conf.BackupMysqldumpSplitDump = false
	cl.Conf.BackupLogicalType = r.format
	cl.Conf.ParseJobsExecOverrides()
	// nothing may reseed by itself while the replica is in a state the run made on purpose
	cl.Conf.Autoseed = false
	cl.Conf.AutorejoinMysqldump, cl.Conf.AutorejoinLogicalBackup, cl.Conf.AutorejoinPhysicalBackup = false, false, false
	cl.Conf.AutorejoinZFSFlashback, cl.Conf.AutorejoinFlashback, cl.Conf.AutorejoinForceRestore = false, false, false

	if !r.preflight() {
		return r.conclude()
	}
	// the folder is read once more, before anything is written: a backup that appeared since the preflight is not the run's
	if !r.confirmFolderEmpty() {
		return r.conclude()
	}
	r.stage = "EXECUTED" // from here the run writes: the schema, its backups, the archive
	if r.format == config.ConstBackupLogicalTypeMydumper {
		r.scenarioMydumper()
		return r.conclude()
	}
	if r.scenarioLocal() && r.ambiguous == "" {
		if r.scenarioArchive() && r.ambiguous == "" {
			// before S3: S3 purges binary logs, and the older backup must still be served
			if r.scenarioHistoricalArchive() && r.ambiguous == "" {
				// S5 purges too: before S3, whose backups are local ones taken after it
				if r.scenarioUncoveredArchive() && r.ambiguous == "" {
					r.scenarioCoverage()
				}
			}
		}
	}
	return r.conclude()
}

// eidSettings is every setting the run changes, in memory: read before the first change and written
// back at the end. A setting the run does not change is not here.
type eidSettings struct {
	Autoseed                                                                             bool
	AutorejoinMysqldump, AutorejoinLogicalBackup, AutorejoinPhysicalBackup               bool
	AutorejoinZFSFlashback, AutorejoinFlashback, AutorejoinForceRestore                  bool
	RegisteredProven, SplitDump, ForceSlaveNoGtid, ForceSlaveGtid, ArchiveRemoveOriginal bool
	SchedulerLogical, SchedulerPhysical                                                  bool
	JobsExecRemote, LogicalType, LocalRepo                                               string
}

func eidReadSettings(c *config.Config) eidSettings {
	return eidSettings{
		Autoseed:            c.Autoseed,
		AutorejoinMysqldump: c.AutorejoinMysqldump, AutorejoinLogicalBackup: c.AutorejoinLogicalBackup, AutorejoinPhysicalBackup: c.AutorejoinPhysicalBackup,
		AutorejoinZFSFlashback: c.AutorejoinZFSFlashback, AutorejoinFlashback: c.AutorejoinFlashback, AutorejoinForceRestore: c.AutorejoinForceRestore,
		RegisteredProven: c.BackupVerificationRegisteredProven, SplitDump: c.BackupMysqldumpSplitDump, ForceSlaveNoGtid: c.ForceSlaveNoGtid, ForceSlaveGtid: c.ForceSlaveGtid,
		ArchiveRemoveOriginal: c.BackupArchiveRemoveOriginal,
		SchedulerLogical:      c.SchedulerBackupLogical, SchedulerPhysical: c.SchedulerBackupPhysical,
		JobsExecRemote: c.SchedulerJobsExecRemote, LogicalType: c.BackupLogicalType, LocalRepo: c.BackupResticLocalRepository,
	}
}

func (s eidSettings) restore(c *config.Config) {
	c.Autoseed = s.Autoseed
	c.AutorejoinMysqldump, c.AutorejoinLogicalBackup, c.AutorejoinPhysicalBackup = s.AutorejoinMysqldump, s.AutorejoinLogicalBackup, s.AutorejoinPhysicalBackup
	c.AutorejoinZFSFlashback, c.AutorejoinFlashback, c.AutorejoinForceRestore = s.AutorejoinZFSFlashback, s.AutorejoinFlashback, s.AutorejoinForceRestore
	c.BackupVerificationRegisteredProven, c.BackupMysqldumpSplitDump, c.ForceSlaveNoGtid, c.ForceSlaveGtid = s.RegisteredProven, s.SplitDump, s.ForceSlaveNoGtid, s.ForceSlaveGtid
	c.BackupArchiveRemoveOriginal = s.ArchiveRemoveOriginal
	c.SchedulerBackupLogical, c.SchedulerBackupPhysical = s.SchedulerLogical, s.SchedulerPhysical
	c.SchedulerJobsExecRemote, c.BackupLogicalType, c.BackupResticLocalRepository = s.JobsExecRemote, s.LogicalType, s.LocalRepo
	c.ParseJobsExecOverrides()
}

// restoreSettings writes the settings back once, and reports a difference left as a cleanup failure.
func (r *eidRun) restoreSettings() {
	if r.settingsSaved == nil || r.settingsRestored {
		return
	}
	r.settingsRestored = true
	r.settingsSaved.restore(r.cl.Conf)
	now := eidReadSettings(r.cl.Conf)
	r.note("settings_after", now)
	if now != *r.settingsSaved {
		r.cleanup = append(r.cleanup, fmt.Sprintf("the settings after the restore %+v are not the ones found %+v", now, *r.settingsSaved))
	}
}

// preflight reads the starting conditions; a condition that is not met is SETUP_INVALID before
// anything is changed.
func (r *eidRun) preflight() bool {
	cl, e := r.cl, r.edgeRun
	if cl.IsInBackup() {
		return r.invalid("a backup of the cluster is running")
	}
	if busy, task := e.r.GetReseedingState(); busy {
		return r.invalid("%s is reseeding (%s)", e.r.URL, task)
	}
	for _, s := range []*cluster.ServerMonitor{e.m, e.r} {
		if n, err := eidRealFixtureOps.count(s); err != nil || n != 0 {
			if err != nil {
				return r.invalid("the schema reseedtest could not be read on %s (%d, %v): the run only creates its own", s.URL, n, err)
			}
			inv := r.fixtureInventory(s)
			r.note("leftover_fixture", inv.brief())
			return r.invalid("the schema reseedtest exists on %s: %s", s.URL, eidLeftoverAdvice(inv.tables, inv.edgeColumns, inv.edgeRows, inv.edgeCreated))
		}
	}
	c, err := r.channel(e.r)
	if err != nil || !c.healthy() {
		return r.invalid("the replica's channel is not healthy: %+v %v", c, err)
	}
	for _, s := range []*cluster.ServerMonitor{e.m, e.r} {
		rows, err := eidRows(s, "SELECT @@binlog_expire_logs_seconds AS expire_s, @@expire_logs_days AS expire_d, @@log_bin AS log_bin, @@gtid_strict_mode AS strict")
		if err != nil || len(rows) != 1 {
			return r.invalid("binary log settings of %s: %v", s.URL, err)
		}
		if rows[0]["log_bin"] != "1" {
			return r.invalid("%s has no binary log", s.URL)
		}
		if !eidExpiryOutlastsTheRun(rows[0]["expire_s"]) {
			return r.invalid("%s purges its binary logs by itself within a day (binlog_expire_logs_seconds=%s, expire_logs_days=%s): the boundary would not be the run's", s.URL, rows[0]["expire_s"], rows[0]["expire_d"])
		}
	}
	// the archive: none attached. Entries that are listed and detached are left as they are, never
	// attached and never changed. The run never uses a repository that exists: it creates its own,
	// empty, with an entry of its own, and a path is never taken as proof of ownership (eidClaimArchiveRepo).
	r.archiveOrig = eidArchiveSettingsOf(cl)
	r.passwordSeen = eidSecretFingerprint(cl.Conf.GetDecryptedValue("backup-restic-password"))
	switch {
	case cl.Conf.AttachedArchive() != "" || cl.Conf.BackupRestic:
		return r.invalid("an archive is attached (%q, backup-restic %v, entries %q): the run attaches only the one it creates, with a repository it creates", cl.Conf.AttachedArchive(), cl.Conf.BackupRestic, r.archiveOrig.Entries)
	case cl.Conf.BackupArchiveMode != "" && cl.Conf.BackupArchiveMode != config.ConstBackupArchiveModeNone:
		return r.invalid("backup-archive-mode is %q, none expected", cl.Conf.BackupArchiveMode)
	}
	if cl.Conf.WorkingDir == "" {
		return r.invalid("the cluster has no working directory: the run's own archive folder cannot be created")
	}
	if _, err := os.Lstat(eidOwnRepoParent(cl.Conf.WorkingDir, r.started.Unix())); err == nil || !os.IsNotExist(err) {
		return r.invalid("the run's own archive folder %s exists or cannot be read (%v): it is never reused", eidOwnRepoParent(cl.Conf.WorkingDir, r.started.Unix()), err)
	}
	// the repository the cluster is configured with is evidence only: listed, never opened or written
	existing := eidArchiveRepo(cl)
	entries, err := os.ReadDir(existing)
	if err != nil && !os.IsNotExist(err) {
		return r.invalid("the cluster's configured archive folder %s cannot be read: %s", existing, err)
	}
	snapshots, err := eidRepoSnapshotCount(existing)
	if err != nil {
		return r.invalid("the configured repository's snapshots cannot be read: %v", err)
	}
	// what the first backup replaces: nothing, or the run is refused (the folder holds something whose owner the run cannot establish)
	if !r.requireEmptyFolder() {
		return false
	}
	r.pre, r.preRec = map[int64]bool{}, map[int64]string{}
	for id, m := range cl.GetBackups() {
		r.pre[id] = true
		r.preRec[id] = eidRecordFingerprint(m)
	}
	var ids []int64
	for id := range cl.GetBackups() {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	r.oldRepo, r.oldRepoSnapshots = existing, snapshots
	r.note("starting_conditions", map[string]any{
		"replica":         c,
		"positions":       r.positions(),
		"catalogue_ids":   ids,
		"open_warnings":   r.openWarnings(),
		"archive":         r.archiveOrig,
		"configured_repo": map[string]any{"path": existing, "entries": len(entries), "snapshots": snapshots, "used_by_the_run": false},
		"primary":         e.m.URL,
		"replica_url":     e.r.URL,
		"binary_logs":     r.binaryLogs(e.m),
		"cluster_setting": map[string]any{"autoseed": cl.Conf.Autoseed, "backup_logical_type": cl.Conf.BackupLogicalType, "scheduler_jobs_mode": cl.Conf.SchedulerJobsMode},
	})
	return true
}

// eidExpiryOutlastsTheRun: automatic expiry of binary logs is off (0) or at least a day.
func eidExpiryOutlastsTheRun(seconds string) bool {
	n, err := strconv.ParseInt(strings.TrimSpace(seconds), 10, 64)
	return err == nil && (n == 0 || n >= 86400)
}

func eidCountDir(p string) int {
	entries, err := os.ReadDir(p)
	if err != nil {
		return -1
	}
	return len(entries)
}

// A repository not initialized yet has no snapshots directory (-1); other read errors cannot establish that fact.
func eidRepoSnapshotCount(repo string) (int, error) {
	entries, err := os.ReadDir(filepath.Join(repo, "snapshots"))
	if os.IsNotExist(err) {
		return -1, nil
	}
	return len(entries), err
}

// ---- S1 and F

func (r *eidRun) scenarioLocal() bool {
	e, cl := r.edgeRun, r.cl
	if err := r.seedTable(); err != nil {
		return r.invalid("fixture: %s", err)
	}
	l1, ok := r.localBackup("S1 backup L1, a local logical backup of the primary")
	if !ok || l1 == nil {
		return r.invalid("backup L1 was not taken")
	}
	if why := e.waitCaughtUp(); why != "" {
		return r.invalid("the replica never received the fixture: %s", why)
	}
	sha, err := eidSHA256(l1.Dest)
	if err != nil {
		return r.invalid("L1's file: %s", err)
	}
	r.note("L1", map[string]any{"id": l1.Id, "dest": l1.Dest, "gtid": l1.BinLogGtid, "sha256": sha, "positions": r.positions()})

	x, ok := r.registerCopy(fmt.Sprintf("eid-copy-marker-%d.sql.gz", r.started.Unix()), l1.Dest, eidMarkerCopy, "eid-copy-marker")
	if !ok {
		return false
	}
	r.note("X", map[string]any{"id": x.Id, "dest": x.Dest, "discovered": x.Discovered, "gtid": x.BinLogGtid, "restore_candidate_by_default": "a registered copy is never taken by the default reseed (findExistingBackupPath, discoveredBackupPaths)"})

	// S1 a: the registered copy, which only an ID can reach
	jx := r.explicit("S1_X", x.Id)
	if r.ambiguous != "" {
		return false
	}
	e.check("S1 X request accepted", jx.Accepted, jx.ReqErr)
	if jx.Accepted {
		e.check("S1 X job ended in state 3 or 4", jx.Ended && (jx.State == 3 || jx.State == 4), fmt.Sprintf("%+v", jx))
		e.check("S1 X the job's payload names X's artifact", jx.Payload["backup_path"] == x.Dest, fmt.Sprintf("payload %v, X %s", jx.Payload, x.Dest))
		c, healthy := r.waitHealthy(3 * time.Minute)
		e.check("S1 X replica replicates after the restore", healthy, fmt.Sprintf("%+v", c))
		pm, e1 := eidCount(e.r, "SELECT COUNT(*) FROM "+edgeTable+" WHERE id=?", eidMarkerCopy)
		pp, e2 := eidCount(e.m, "SELECT COUNT(*) FROM "+edgeTable+" WHERE id=?", eidMarkerCopy)
		e.check("S1 X the replica holds X's marker row, the primary does not (X's file was loaded, not L1's)", e1 == nil && e2 == nil && pm == 1 && pp == 0, fmt.Sprintf("replica %d (%v), primary %d (%v)", pm, e1, pp, e2))
		rc, e3 := eidCount(e.r, "SELECT COUNT(*) FROM "+edgeTable+" WHERE id<=1000")
		e.check("S1 X the replica holds the 1000 rows of the backup", e3 == nil && rc == 1000, fmt.Sprintf("%d %v", rc, e3))
		r.note("after_S1_X", map[string]any{"positions": r.positions(), "channel": c})
	}

	// S1 b: L1, the backup of the primary
	jl := r.explicit("S1_L1", l1.Id)
	if r.ambiguous != "" {
		return false
	}
	e.check("S1 L1 request accepted", jl.Accepted, jl.ReqErr)
	if jl.Accepted {
		e.check("S1 L1 job ended in state 3 or 4", jl.Ended && (jl.State == 3 || jl.State == 4), fmt.Sprintf("%+v", jl))
		e.check("S1 L1 the job's payload names L1's artifact", jl.Payload["backup_path"] == l1.Dest, fmt.Sprintf("payload %v, L1 %s", jl.Payload, l1.Dest))
		pm, e1 := eidCount(e.r, "SELECT COUNT(*) FROM "+edgeTable+" WHERE id=?", eidMarkerCopy)
		e.check("S1 L1 the marker of X is gone from the replica (L1's file was loaded)", e1 == nil && pm == 0, fmt.Sprintf("%d %v", pm, e1))
		e.checkReplica("S1 L1 the replica equals the primary: rows, checksum, threads, GTID mode", r.gtid)
		r.note("after_S1_L1", map[string]any{"positions": r.positions()})
	}
	if !jx.Accepted || !jl.Accepted {
		r.outcomes["S1"] = "ASSERTION_FAILED"
	} else {
		r.outcomes["S1"] = "PASS"
	}
	if r.ambiguous != "" {
		return false
	}

	// F: the chosen file gone before the job runs
	if _, healthy := r.waitHealthy(3 * time.Minute); !healthy {
		return r.invalid("F: the replica is not replicating before the request")
	}
	y, ok := r.registerCopy(fmt.Sprintf("eid-copy-fallback-%d.sql.gz", r.started.Unix()), l1.Dest, eidMarkerFallback, "eid-copy-fallback")
	if !ok {
		return false
	}
	var rmErr error
	var returnedAt, removedAt time.Time
	jy := r.request("F_Y", y.Id, func() error {
		err := cl.ReseedFromBackupID(e.r, y.Id)
		returnedAt = time.Now()
		// the file is removed as soon as the request returns: the job is launched by the monitor's next tick
		rmErr = os.Remove(y.Dest)
		removedAt = time.Now()
		return err
	})
	if r.ambiguous != "" {
		return false
	}
	r.classifyFallback(jy, y, l1.Dest, rmErr, returnedAt, removedAt)
	// the replica is put right with L1, as an operator would, whatever F left
	if c, healthy := r.waitHealthy(2 * time.Minute); !healthy || e.replicaDiff() != "" {
		jr := r.explicit("F_recover_L1", l1.Id)
		if r.ambiguous != "" {
			return false
		}
		if !jr.Accepted || !e.checkReplica("F recover: replica equals the primary", r.gtid) {
			return r.invalid("F: the replica could not be put right from L1 (%+v, channel %+v)", jr, c)
		}
	}
	return true
}

// classifyFallback records what the job of a request whose chosen file was removed right after the
// request did. The ordering is the test's own race; a job that started before the removal read the
// file and says nothing about a fallback.
func (r *eidRun) classifyFallback(j *eidJob, y *backupmgr.BackupMetadata, l1Dest string, rmErr error, returnedAt, removedAt time.Time) {
	e := r.edgeRun
	marker, merr := eidCount(e.r, "SELECT COUNT(*) FROM "+edgeTable+" WHERE id=?", eidMarkerFallback)
	info := map[string]any{
		"request_error": j.ReqErr, "accepted": j.Accepted, "job": j, "file_removed": rmErr == nil,
		"request_returned_at": returnedAt.UTC().Format(time.RFC3339Nano), "file_removed_at": removedAt.UTC().Format(time.RFC3339Nano),
		"file_removed_unix": removedAt.Unix(), "removal_after_request_ms": removedAt.Sub(returnedAt).Milliseconds(), "marker_on_replica": marker, "marker_read_error": fmt.Sprint(merr),
		"y_artifact": y.Dest, "l1_artifact": l1Dest,
	}
	var class string
	switch {
	case rmErr != nil || !j.Accepted:
		class = "NOT_RUN: the request was refused or the file could not be removed"
		r.notRun = append(r.notRun, "F: "+class)
		r.outcomes["F"] = "NOT_RUN"
	case merr != nil:
		class = "NOT_RUN: the marker could not be read"
		r.notRun = append(r.notRun, "F: "+class)
		r.outcomes["F"] = "NOT_RUN"
	case marker == 1:
		class = "NOT_RUN: the job loaded Y's file, it started before the removal: the ordering was not obtained"
		r.notRun = append(r.notRun, "F: "+class)
		r.outcomes["F"] = "NOT_RUN"
	case j.Ended && (j.State == 3 || j.State == 4):
		class = "FALLBACK: the job restored an artifact other than the chosen one (the file was gone, the marker of Y is absent)"
		r.outcomes["F"] = "OBSERVED:FALLBACK_RESTORED_ANOTHER_BACKUP"
	default:
		class = "JOB_ERROR: the job ended in an error with the chosen file gone"
		r.outcomes["F"] = "OBSERVED:JOB_REFUSED_OR_FAILED"
	}
	info["class"] = class
	r.note("F", info)
}

// ---- S2

type eidArchiveSettings struct {
	Mode           string `json:"mode"`
	Name           string `json:"name"`
	Restic         bool   `json:"restic"`
	RemoveOriginal bool   `json:"remove_original"`
	Archives       int    `json:"archives"`
	PasswordSet    bool   `json:"restic_password_set"` // whether one was set, never its value
	LocalRepo      string `json:"local_repository_setting"`
	Entries        string `json:"entries"` // name, plugin and the names of the settings of each entry, a value only for local-repository
}

func eidArchiveSettingsOf(cl *cluster.Cluster) eidArchiveSettings {
	mode := cl.Conf.BackupArchiveMode
	if mode == "" {
		mode = config.ConstBackupArchiveModeNone
	}
	var entries []string
	for _, a := range cl.Conf.Archives {
		var keys []string
		for k := range a.Settings {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		s := a.Name + ":" + a.Plugin + ":" + strings.Join(keys, ",")
		if v, ok := a.Settings["local-repository"]; ok {
			s += fmt.Sprintf(";local-repository=%v", v)
		}
		entries = append(entries, s)
	}
	return eidArchiveSettings{
		Mode: mode, Name: cl.Conf.AttachedArchive(), Restic: cl.Conf.BackupRestic, RemoveOriginal: cl.Conf.BackupArchiveRemoveOriginal,
		Archives: len(cl.Conf.Archives), LocalRepo: cl.Conf.BackupResticLocalRepository, Entries: strings.Join(entries, " | "),
		PasswordSet: cl.Conf.BackupResticPassword != "" || cl.Conf.GetDecryptedValue("backup-restic-password") != "",
	}
}

func eidArchiveRepo(cl *cluster.Cluster) string {
	if p := strings.TrimSpace(cl.Conf.BackupResticLocalRepository); p != "" {
		return filepath.Clean(p)
	}
	return eidDefaultArchiveRepo(cl.Conf.WorkingDir, cl.Name)
}

// eidDefaultArchiveRepo is the cluster's default archive folder. The run never uses it: a repository at
// that path may hold the snapshots of other runs, and a path does not show who made them.
func eidDefaultArchiveRepo(workingDir, clusterName string) string {
	return filepath.Join(workingDir, config.ConstStreamingSubDir, "archive", clusterName)
}

// eidOwnRepoParent is the folder the run creates to own: beside the default archive folder, never
// inside it (the product reads a path inside it as the default repository), named by the run's start.
func eidOwnRepoParent(workingDir string, stamp int64) string {
	return filepath.Join(workingDir, config.ConstStreamingSubDir, fmt.Sprintf("archive-eid-%d", stamp))
}

// eidClaimArchiveRepo is the ownership rule of the run's archive repository: the run creates the
// folder, which must not exist (an existing one is never reused, emptied or written), and the
// repository is the cluster-named folder inside it, so the product does not append the name. Only a
// repository created this way is initialised, pushed to or left behind; what it holds afterwards is
// the run's. Nothing else is ever inferred from a path.
func eidClaimArchiveRepo(workingDir, clusterName string, stamp int64) (string, error) {
	if workingDir == "" || clusterName == "" || strings.ContainsAny(clusterName, `/\`) {
		return "", fmt.Errorf("no working directory or cluster name to place the run's archive folder")
	}
	streaming := filepath.Join(workingDir, config.ConstStreamingSubDir)
	if st, err := os.Stat(streaming); err != nil || !st.IsDir() {
		return "", fmt.Errorf("the streaming folder %s is not a readable folder (%v): the run's archive folder is not created", streaming, err)
	}
	parent := eidOwnRepoParent(workingDir, stamp)
	if err := os.Mkdir(parent, 0o700); err != nil { // exclusive: it fails when anything exists there
		return "", fmt.Errorf("the run's archive folder %s was not created, it may exist: %w", parent, err)
	}
	return filepath.Join(parent, clusterName), nil
}

// eidSecretFingerprint identifies a secret's value without holding it: compared, never reported.
func eidSecretFingerprint(v string) string {
	if v == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("eid|" + v))
	return hex.EncodeToString(sum[:])
}

// attachArchive attaches a local restic archive whose repository is the folder the run created
// (eidClaimArchiveRepo), as the product does it: the repository setting, the mode, then the
// connected archive's password (the repository's, in memory). It initialises only that new folder.
func (r *eidRun) attachArchive(repo string) bool {
	cl := r.cl
	name := fmt.Sprintf("eid-%d", r.started.Unix())
	for _, a := range cl.Conf.Archives {
		if a.Name == name {
			return r.invalid("an archive entry named %s exists: the run's own entry is never an existing one", name)
		}
	}
	r.archiveOn = true // from here the settings are put back whatever happens
	r.archiveEntry = name
	// the run's own entry, beside the ones the cluster lists (they stay as they are), running its own repository
	err := cl.Conf.SetArchiveSetting(name, "plugin", config.ArchivePluginForMode(config.ConstBackupArchiveModeResticLocal), false)
	if err == nil {
		err = cl.Conf.SetArchiveSetting(name, "local-repository", repo, false)
	}
	if err == nil {
		err = cl.SetBackupArchiveName(name)
	}
	if err == nil {
		// connecting the entry is not enough when the cluster's file pins a mode key (backup-restic-aws):
		// the projection then leaves backup-archive-mode at none, restic stays off and no restic manager starts
		// (the run then ends SETUP_INVALID). The mode setter assigns the mode itself.
		err = cl.SetBackupArchiveMode(config.ConstBackupArchiveModeResticLocal)
	}
	if err != nil {
		return r.invalid("the run's archive %s: %s", name, err)
	}
	attached := cl.Conf.AttachedArchive()
	if attached == "" || cl.ResticManager == nil {
		return r.invalid("no archive attached after the mode was set (name %q, restic manager %v)", attached, cl.ResticManager != nil)
	}
	loc := ""
	for _, a := range cl.Conf.Archives {
		if a.Name == attached {
			loc = cl.ArchiveLocation(a)
		}
	}
	if filepath.Clean(loc) != filepath.Clean(repo) {
		return r.invalid("the attached archive %q runs the repository %q, not the folder the run created %q: nothing is pushed", attached, loc, repo)
	}
	secret, known := config.ArchiveSecretName("backup-restic-password")
	if !known {
		return r.invalid("the archive has no restic password setting")
	}
	if err := cl.Conf.CanSetConnectedArchiveSecret(secret); err != nil {
		return r.invalid("the connected archive takes no password: %s", err)
	}
	if err := cl.Conf.SetConnectedArchiveSecret(secret, eidArchivePassword, true); err != nil {
		return r.invalid("the archive password: %s", err)
	}
	cl.Conf.ProjectArchive()
	cl.CredentialChain().Refresh()
	if err := cl.ReloadResticEnv(); err != nil {
		return r.invalid("the restic environment after the password: %s", err)
	}
	// the run's own password, not another one the cluster already holds: with another, the repository
	// would be initialised with a secret the run does not own
	if eidSecretFingerprint(cl.Conf.GetDecryptedValue("backup-restic-password")) != eidSecretFingerprint(eidArchivePassword) {
		return r.invalid("the restic password the cluster resolves is not the run's own after it was set on the connected archive: nothing is initialised or pushed")
	}
	if err := cl.ResticInitRepo(false); err != nil && !strings.Contains(err.Error(), "already exists") {
		return r.invalid("the archive repository could not be opened: %s", err)
	}
	r.note("archive_attached", map[string]any{"entry_created_by_the_run": name, "name": attached, "mode": cl.Conf.BackupArchiveMode, "restic": cl.Conf.BackupRestic, "repo": repo, "repo_snapshots": eidCountDir(filepath.Join(repo, "snapshots"))})
	return true
}

func eidArchiveNames(cl *cluster.Cluster) []string {
	var names []string
	for _, a := range cl.Conf.Archives {
		names = append(names, a.Name)
	}
	return names
}

// settleArchive puts the archive configuration back: the password the run set, the mode, the entry
// this run created (only that one), the other settings as found. The repository and its snapshots
// stay. A difference left is a cleanup failure.
func (r *eidRun) settleArchive() {
	if !r.archiveOn {
		return
	}
	cl, orig := r.cl, r.archiveOrig
	if name, ok := config.ArchiveSecretName("backup-restic-password"); ok {
		// while an archive is still connected: the secret the run set is taken away first
		if err := cl.Conf.SetConnectedArchiveSecret(name, "", false); err != nil {
			r.cleanup = append(r.cleanup, "the run's password could not be removed from the connected archive: "+err.Error())
		}
	}
	mode := orig.Mode
	if mode == "" {
		mode = config.ConstBackupArchiveModeNone
	}
	if err := cl.SetBackupArchiveMode(mode); err != nil {
		r.cleanup = append(r.cleanup, fmt.Sprintf("archive mode back to %q: %s", mode, err))
	}
	if r.archiveEntry != "" {
		cl.Conf.DeleteArchiveEntry(r.archiveEntry)
	}
	cl.Conf.BackupArchiveRemoveOriginal = orig.RemoveOriginal
	cl.Conf.BackupResticLocalRepository = orig.LocalRepo // the run's folder was only the setting of its own entry
	cl.CredentialChain().Refresh()
	if got := eidSecretFingerprint(cl.Conf.GetDecryptedValue("backup-restic-password")); got != r.passwordSeen {
		r.cleanup = append(r.cleanup, "the restic password the cluster resolves is not the one it resolved before the run (no value is reported)")
	}
	now := eidArchiveSettingsOf(cl)
	r.note("archive_settings_after_detach", now)
	if now != orig {
		r.cleanup = append(r.cleanup, fmt.Sprintf("archive settings after detach %+v, found %+v", now, orig))
	}
	r.archiveOn = false
}

// archiveFacts are the four conditions a selection by ID depends on, read for one record now.
func (r *eidRun) archiveFacts(id int64) map[string]any {
	cl := r.cl
	attached := cl.Conf.AttachedArchive()
	facts := map[string]any{"id": id}
	m := cl.GetBackups()[id]
	view, inView := cl.GetBackupsView()[id]
	facts["catalogue_record"] = m != nil
	facts["catalogue_view"] = inView
	facts["archive_attached"] = attached
	if m == nil {
		return facts
	}
	snap := strings.TrimSpace(m.ArchiveSnapshot(attached))
	facts["snapshot_recorded_for_attached_archive"] = snap != ""
	facts["snapshot"] = shortRef(snap)
	facts["archive_refs"] = len(m.ArchiveRefs)
	facts["original_removed"] = m.OriginalRemoved
	facts["replaced"] = m.Replaced
	facts["completed"] = m.Completed
	facts["gtid"] = m.BinLogGtid
	facts["dest"] = m.Dest
	_, statErr := os.Stat(m.Dest)
	facts["artifact_on_disk"] = statErr == nil
	if inView {
		facts["view_location"], facts["view_archived"], facts["view_restore_candidate"] = view.Location, view.Archived, view.RestoreCandidate
	}
	return facts
}

func shortRef(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// newLogical is the primary's completed logical backups in the catalogue that were not in it before
// (the ids of before): the ones the operation requested after it produced. More than one is not
// attributed to the run.
func (r *eidRun) newLogical(before map[int64]bool) []*backupmgr.BackupMetadata {
	var out []*backupmgr.BackupMetadata
	for id, m := range r.cl.GetBackups() {
		if !before[id] && m.Source == r.m.URL && m.BackupMethod == backupmgr.BackupMethodLogical && m.Completed && !m.Discovered {
			out = append(out, m)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Id < out[j].Id })
	return out
}

// eidAttribute is nil when the catalogue record found is the record of the run's own backup job: the
// job's record (the one the server holds for the job it just ran) is the id asked about, it was not in
// the catalogue before the request, its job started after the request was made, and it is the only
// new logical record of the primary. Any other new record (a backup somebody else started meanwhile)
// is not attributed to the run, and neither is a record whose job is not the one that ran.
func eidAttribute(jobID int64, jobStart, requested time.Time, before map[int64]bool, fresh []int64) error {
	switch {
	case jobID == 0:
		return fmt.Errorf("the server holds no record of the logical backup job it ran")
	case before[jobID]:
		return fmt.Errorf("the job's record %d was in the catalogue before the request: it is another backup's", jobID)
	case jobStart.Before(requested.Add(-time.Second)):
		return fmt.Errorf("the job's record %d started at %s, before the request at %s: it is another backup's", jobID, jobStart.Format(time.RFC3339), requested.Format(time.RFC3339))
	case len(fresh) != 1 || fresh[0] != jobID:
		return fmt.Errorf("the catalogue gained the logical backup record(s) %v, the job's is %d: the new records are not all the run's", fresh, jobID)
	}
	return nil
}

// bindJob ties the backup the run just asked for to its record: the id of the job the primary ran,
// checked against the catalogue (eidAttribute). expect, when not 0, is the id the caller already
// read. The id is claimed only when all of it holds; otherwise the run is invalid and nothing is
// requested for it.
func (r *eidRun) bindJob(label string, requested time.Time, before map[int64]bool, expect int64) (int64, bool) {
	id, start, _ := r.m.LastLogicalBackupIdentity()
	var fresh []int64
	for _, m := range r.newLogical(before) {
		fresh = append(fresh, m.Id)
	}
	if err := eidAttribute(id, start, requested, before, fresh); err != nil {
		r.invalid("%s: %s", label, err)
		return 0, false
	}
	if expect != 0 && expect != id {
		r.invalid("%s: the backup read back is %d, the job's record is %d", label, expect, id)
		return 0, false
	}
	return id, r.claimID(id, "backup "+label)
}

// localBackup is a local logical backup of the primary, bound to its job.
func (r *eidRun) localBackup(label string) (*backupMeta, bool) {
	before, requested := r.catalogueIDs(), time.Now()
	meta, ok := r.edgeRun.backup(label, false)
	if !ok || meta == nil {
		return nil, false
	}
	if _, ok := r.bindJob(label, requested, before, meta.Id); !ok {
		return nil, false
	}
	return meta, true
}

// takeArchivedBackup takes a logical backup of the primary and waits for its push to the archive
// (a snapshot recorded for it) and, when removeOriginal, the removal of its file.
func (r *eidRun) takeArchivedBackup(label string, removeOriginal bool) *backupmgr.BackupMetadata {
	cl := r.cl
	cl.Conf.BackupArchiveRemoveOriginal = removeOriginal
	before, requested := r.catalogueIDs(), time.Now()
	if err := r.m.JobBackupLogical(context.Background()); err != nil {
		r.invalid("logical backup %s: %s", label, err)
		return nil
	}
	id, ok := r.bindJob(label, requested, before, 0)
	if !ok {
		return nil
	}
	var got *backupmgr.BackupMetadata
	var why string
	attached := cl.Conf.AttachedArchive()
	ok = eidWait(eidPushWait, func() bool {
		m := cl.GetBackups()[id]
		switch {
		case m == nil:
			why = fmt.Sprintf("the record %d of the job is not in the catalogue", id)
		case !m.Completed:
			why = fmt.Sprintf("backup %d is not completed", id)
		case strings.TrimSpace(m.ArchiveSnapshot(attached)) == "":
			why = fmt.Sprintf("backup %d has no archive snapshot yet", id)
		case removeOriginal && !m.OriginalRemoved:
			why = fmt.Sprintf("backup %d: its original is not removed yet", id)
		default:
			got = m
			return true
		}
		return false
	})
	if !ok {
		r.ambiguous = fmt.Sprintf("backup %s (%d) was not archived within %s: %s: a backup or its archive push may still run", label, id, eidPushWait, why)
		r.logf(config.LvlErr, "AMBIGUOUS_RESTORE: %s: nothing is cleaned up", r.ambiguous)
		return nil
	}
	return got
}

func eidWait(within time.Duration, f func() bool) bool {
	deadline := time.Now().Add(within)
	for {
		if f() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(2 * time.Second)
	}
}

// eidPartitionArchiveOnly splits the completed logical records kept only in their archive (other
// than keep) into those the run's own operations produced (own, and not in the catalogue before the
// run) and the rest, which are never requested. Nothing is inferred from an id's value.
func eidPartitionArchiveOnly(all map[int64]*backupmgr.BackupMetadata, keep int64, own, pre map[int64]bool) (mine, foreign []int64) {
	for id, m := range all {
		if id == keep || m == nil || m.BackupMethod != backupmgr.BackupMethodLogical || !m.Completed || !m.OriginalRemoved || m.Discovered {
			continue
		}
		if own[id] && !pre[id] {
			mine = append(mine, id)
		} else {
			foreign = append(foreign, id)
		}
	}
	sort.Slice(mine, func(i, j int) bool { return mine[i] < mine[j] })
	sort.Slice(foreign, func(i, j int) bool { return foreign[i] < foreign[j] })
	return mine, foreign
}

// eidRunPassedFor: the run ended passed, naming the archive and the snapshot that were asked for.
func eidRunPassedFor(run backupmgr.BackupVerificationRun, snapshot, archive string) bool {
	return run.Status == backupmgr.BackupVerificationPassed && run.Snapshot == snapshot && run.Archive == archive
}

// eidArchiveRecordFor: the backup's archive verification is the result of the run asked for and
// names the backup and the snapshot it read, and a digest of the files.
func eidArchiveRecordFor(av *backupmgr.BackupVerification, id int64, snapshot, runID string) bool {
	return av != nil && av.Status == backupmgr.BackupVerificationPassed && av.Level == config.ConstBackupVerificationLevelIntegrity && av.RunID == runID &&
		av.Archive != nil && av.Archive.BackupID == id && av.Archive.Snapshot == snapshot && len(av.Archive.SHA256) == 64 && av.Archive.Files > 0
}

// claimAndAttachArchive creates the run's own repository folder and attaches an archive that runs it.
func (r *eidRun) claimAndAttachArchive() bool {
	cl := r.cl
	repo, err := eidClaimArchiveRepo(cl.Conf.WorkingDir, cl.Name, r.started.Unix())
	if err != nil {
		return r.invalid("the run's archive repository: %s", err)
	}
	r.repo = repo
	r.note("archive_repo_claimed", map[string]any{"repo": repo, "created_by_the_run": true, "existing_contents": 0, "rule": "the folder did not exist and was created by the run; never reused"})
	return r.attachArchive(repo)
}

// scenarioMydumper is S4 with mydumper: real mydumper backups of the primary, the older one kept only
// in the run's archive, the newer one owning the folder `mydumper`, and the older one verified at the
// integrity level and restored by its ID, which the product restores with myloader. What the run can
// and cannot say of the restore is in the evidence: it records the task, the staged folder and the
// data; that myloader (not another loader) ran is read from the journal afterwards.
func (r *eidRun) scenarioMydumper() bool {
	e := r.edgeRun
	if err := r.seedTable(); err != nil {
		return r.invalid("fixture: %s", err)
	}
	if why := e.waitCaughtUp(); why != "" {
		return r.invalid("the replica never received the fixture: %s", why)
	}
	if !r.claimAndAttachArchive() {
		return false
	}
	r.note("mydumper_tools", map[string]any{"mydumper": e.cl.GetMyDumperPath(), "myloader": e.cl.GetMyLoaderPath()})
	ok := r.scenarioHistoricalArchive()
	if ok && r.ambiguous == "" {
		ok = r.scenarioUncoveredArchive()
	}
	r.notRun = append(r.notRun, "mydumper: the S1 registered copies, F, S2 and the S3 coverage cases are the mysqldump test's; this run holds S4 and S5 only")
	if ok && r.ambiguous == "" {
		if oc := r.outcomes["S4"]; oc != "PASS" && oc != "OBSERVED:REFUSED" {
			return r.invalid("the mydumper scenario did not run (S4 %q)", oc)
		}
	}
	return ok
}

func (r *eidRun) scenarioArchive() bool {
	e, cl := r.edgeRun, r.cl
	if !r.claimAndAttachArchive() {
		return false
	}
	h1 := r.takeArchivedBackup("H1", true)
	if h1 == nil {
		return false
	}
	// the archive's own timing: H1 replaced L1 (never archived), whose record left the catalogue
	r.note("H1", r.archiveFacts(h1.Id))
	// Only the records this run's own backups produced are ever requested: an archive-only record the
	// run did not produce belongs to somebody else, and a build that restores an archive-only backup
	// would restore it. Ownership is the ids the run's operations created (claimID), not an id's
	// value; the others are listed as evidence only.
	hist, foreign := eidPartitionArchiveOnly(cl.GetBackups(), h1.Id, r.own, r.pre)
	r.note("S2_records_not_requested", map[string]any{"not_produced_by_the_run": foreign})
	r.h1, r.hist = h1.Id, hist
	r.note("S2_historical_records", map[string]any{"ids": hist, "facts": func() []map[string]any {
		var out []map[string]any
		for _, id := range hist {
			out = append(out, r.archiveFacts(id))
		}
		return out
	}()})

	chBefore, _ := r.channel(e.r)
	posBefore := r.positions()
	jh := r.explicit("S2_H1", h1.Id)
	if r.ambiguous != "" {
		return false
	}
	if jh.Accepted {
		// a build that reseeds from an archived backup: its own snapshot, staged, restored; the job ended
		e.check("S2 H1 (only in the archive) job ended in state 3", jh.Ended && jh.State == 3, fmt.Sprintf("%+v", jh))
		e.check("S2 H1 the job names the staged copy of H1, not the default reseed's selection",
			jh.Payload["staged_backup_id"] == strconv.FormatInt(h1.Id, 10) && jh.Payload["selected_backup_id"] == "" && jh.Payload["backup_path"] == jh.Payload["staged_backup_path"],
			fmt.Sprintf("%v", jh.Payload))
		if _, healthy := r.waitHealthy(3 * time.Minute); !healthy {
			r.notRun = append(r.notRun, "S2: the replica did not replicate after the reseed of H1")
		}
		r.note("S2_H1_staged_positions", map[string]any{"after": r.positions(), "h1": r.archiveFacts(h1.Id)})
		r.associate("S2", h1.Id, jh, "none requested in S2 (S4 verifies before it restores)", map[string]any{"marker": "none by design: H1 is the source's last backup, S2 checks the job, the staged copy and the replica's link"})
	} else {
		e.check("S2 H1 (only in the archive) is refused at the request", jh.ReqErr != "", fmt.Sprintf("%+v", jh))
		e.check("S2 H1 the refusal says it is kept only in its archive", strings.Contains(jh.ReqErr, "only in its archive"), jh.ReqErr)
		e.check("S2 H1 the refusal changed nothing: counters, job record", jh.Same && !jh.NewJob, fmt.Sprintf("%+v", jh))
		chAfter, _ := r.channel(e.r)
		e.check("S2 H1 the refusal changed nothing: the replica's link and its state", chBefore.sameLink(chAfter), fmt.Sprintf("channel %+v -> %+v", chBefore, chAfter))
		r.note("S2_H1_refusal_positions", map[string]any{"before": posBefore, "after": r.positions()})
	}

	for _, id := range hist {
		if jh.Accepted {
			// a build that restores an archive-only backup would restore this record too, and the
			// baseline's expectation (a refusal) does not hold for it: S4 is its restore scenario
			r.notRun = append(r.notRun, fmt.Sprintf("S2 historical %d: not requested, the build restores an archive-only backup (S4 requests one)", id))
			continue
		}
		jr := r.explicit(fmt.Sprintf("S2_hist_%d", id), id)
		if r.ambiguous != "" {
			return false
		}
		e.check(fmt.Sprintf("S2 historical %d is refused without a change", id), !jr.Accepted && jr.Same && !jr.NewJob, fmt.Sprintf("%+v", jr))
		if jr.Accepted {
			// the baseline accepted a restore of an archive-only backup: the replica changed, nothing
			// more is requested on top of it
			return r.invalid("S2: the request for historical record %d was accepted although the first request for an archive-only backup (H1) was refused", id)
		}
	}

	// the control: the default reseed, H1 being the source's last backup, kept only in the archive
	cl.Conf.BackupArchiveRemoveOriginal = false
	if err := r.addRows(eidRowsS2, "s2"); err != nil {
		return r.invalid("rows: %s", err)
	}
	if why := e.waitCaughtUp(); why != "" {
		return r.invalid("the replica did not receive the rows before the control: %s", why)
	}
	jd := r.request("S2_default_control", h1.Id, func() error { return e.r.JobReseedLogicalBackup(context.Background(), "default") })
	if r.ambiguous != "" {
		return false
	}
	_, onDisk := os.Stat(h1.Dest)
	r.note("S2_default_control_result", map[string]any{"job": jd, "h1_artifact_on_disk_after": onDisk == nil, "h1": r.archiveFacts(h1.Id), "positions": r.positions()})
	if _, healthy := r.waitHealthy(3 * time.Minute); !healthy {
		r.notRun = append(r.notRun, "S2: the replica did not replicate after the default control")
	}
	if !jd.Accepted {
		r.outcomes["S2_default_control"] = "OBSERVED:DEFAULT_REFUSED"
	} else if onDisk == nil {
		r.outcomes["S2_default_control"] = "OBSERVED:DEFAULT_FETCHED_AND_RESTORED"
	} else {
		r.outcomes["S2_default_control"] = "OBSERVED:DEFAULT_RESTORED_WITHOUT_FETCH"
	}
	r.outcomes["S2"] = "PASS"
	// the replica is put right whatever the control did
	if c, healthy := r.waitHealthy(2 * time.Minute); !healthy || e.replicaDiff() != "" {
		return r.invalid("S2: the replica does not equal the primary after the control (channel %+v, diff %q)", c, e.replicaDiff())
	}
	return true
}

// ---- S4: an older backup, kept only in the archive, selected by id after a newer backup of the same
// source owns its destination.
//
// The older backup P holds a marker row that was written with the binary log off, so only P's dump
// holds it: replication can not bring it back. The primary's marker is removed before the newer backup
// Q is taken. Q is kept (its file stays at the shared destination) and so is its snapshot. P is
// requested by id. A build that stages the archived backup restores P's snapshot into a work
// directory: the replica ends with the marker, the file at the destination is still Q's, and the job
// names the staged copy. A build that does not refuses the request without a change (the baseline).
// The marker is removed from the replica at the end, with the binary log off.

const eidMarkerHistorical = 9001

// the marker rows of S5: held by the uncovered archive-only backup B only, and by the covered control C only
// (inserted and deleted on the primary with the binary log off, so that only a restore of that backup can bring one to the replica)
const (
	eidMarkerUncovered = 9101
	eidMarkerCovered   = 9102
)

// eidRange is a block of ids a scenario writes into the table of the run (reseedtest.edge).
type eidRange struct {
	Name     string
	From, To int
}

// The ids every scenario of the named tests writes, in one place: the scenarios of one run share a table whose
// id is the primary key, and two of them wrote 2001 (S4 and S3: a run stopped with a
// duplicate key). A scenario takes its block from here, a test checks that the blocks, the seed and the marker
// rows are pairwise disjoint, and that no scenario writes a block it does not name here.
var (
	eidRowsSeed   = eidRange{"seed", 1, 1000}
	eidRowsS2     = eidRange{"S2", 1001, 1020}
	eidRowsS4     = eidRange{"S4", 2001, 2040}
	eidRowsRotate = [2]eidRange{{"S3 rotation 1", 2100, 2109}, {"S3 rotation 2", 2110, 2119}}
	eidRowsS4b    = eidRange{"S4b", 3001, 3020}
	eidRowsS3     = eidRange{"S3", 4001, 4050}
	// S5: the rows after the uncovered backup B, the two rotations of the purge, the rows after the covered control's marker
	eidRowsS5       = eidRange{"S5", 7001, 7040}
	eidRowsS5Rotate = [2]eidRange{{"S5 rotation 1", 7100, 7109}, {"S5 rotation 2", 7110, 7119}}
	eidRowsS5c      = eidRange{"S5c", 7201, 7220}
)

// eidRowPlan is every id block the named tests write, the single marker rows included (a marker row is written
// into a dump file or inserted and deleted on the primary, S1, F and S4).
func eidRowPlan() []eidRange {
	return []eidRange{eidRowsSeed, eidRowsS2, eidRowsS4, eidRowsRotate[0], eidRowsRotate[1], eidRowsS4b, eidRowsS3,
		eidRowsS5, eidRowsS5Rotate[0], eidRowsS5Rotate[1], eidRowsS5c,
		{"marker uncovered (S5)", eidMarkerUncovered, eidMarkerUncovered},
		{"marker covered (S5)", eidMarkerCovered, eidMarkerCovered},
		{"marker copy (S1, in the dump file)", eidMarkerCopy, eidMarkerCopy},
		{"marker fallback (F, in the dump file)", eidMarkerFallback, eidMarkerFallback},
		{"marker historical (S4)", eidMarkerHistorical, eidMarkerHistorical}}
}

func (r *eidRun) scenarioHistoricalArchive() bool {
	e, cl := r.edgeRun, r.cl
	unlogged := func(s *cluster.ServerMonitor, q string) error {
		return eidExec(s, "SET STATEMENT sql_log_bin=0 FOR "+q)
	}
	mark := fmt.Sprintf("INSERT INTO %s VALUES (%d,'s4-older-only')", edgeTable, eidMarkerHistorical)
	unmark := fmt.Sprintf("DELETE FROM %s WHERE id=%d", edgeTable, eidMarkerHistorical)
	r.note("S4_retention", map[string]any{
		"keep_last": cl.Conf.BackupKeepLast, "keep_hourly": cl.Conf.BackupKeepHourly, "keep_daily": cl.Conf.BackupKeepDaily,
		"keep_weekly": cl.Conf.BackupKeepWeekly, "keep_monthly": cl.Conf.BackupKeepMonthly, "keep_yearly": cl.Conf.BackupKeepYearly,
		"keep_within": cl.Conf.BackupKeepWithin, "archive": cl.Conf.AttachedArchive(),
	})
	if err := unlogged(e.m, mark); err != nil {
		return r.invalid("S4: the marker row: %s", err)
	}
	p := r.takeArchivedBackup("S4 older", true)
	if err := unlogged(e.m, unmark); err != nil {
		return r.invalid("S4: the marker of the primary could not be removed: %s", err)
	}
	if p == nil {
		return false
	}
	if err := r.addRows(eidRowsS4, "s4"); err != nil {
		return r.invalid("S4: rows: %s", err)
	}
	if why := e.waitCaughtUp(); why != "" {
		return r.invalid("S4: the replica did not receive the rows: %s", why)
	}
	q := r.takeArchivedBackup("S4 newer", false)
	if q == nil {
		return false
	}
	pCat := cl.GetBackups()[p.Id]
	if pCat == nil || !pCat.OriginalRemoved || pCat.ArchiveSnapshot(cl.Conf.AttachedArchive()) == "" {
		return r.invalid("S4: the older backup %d is not kept only in its archive any more (retention?): %+v", p.Id, pCat)
	}
	if filepath.Clean(p.Dest) != filepath.Clean(q.Dest) {
		return r.invalid("S4: the two backups do not share a destination: %s, %s", p.Dest, q.Dest)
	}
	qBefore, err := eidSHA256(q.Dest)
	if err != nil {
		return r.invalid("S4: the newer backup's file: %s", err)
	}
	if err := r.addRows(eidRowsS4b, "s4b"); err != nil {
		return r.invalid("S4: rows: %s", err)
	}
	if why := e.waitCaughtUp(); why != "" {
		return r.invalid("S4: the replica did not receive the rows: %s", why)
	}
	r.note("S4_before_request", map[string]any{"older": r.archiveFacts(p.Id), "newer": r.archiveFacts(q.Id), "newer_sha256": qBefore, "positions": r.positions()})

	// the restore is requested only after the intended verification run ended passed (or, on a build
	// that has no archive verification, was refused for that reason); any other outcome stops here,
	// and a run that cannot be shown to have ended is ambiguous
	verdict := r.verifyArchivedIntegrity(p.Id, pCat.ArchiveSnapshot(cl.Conf.AttachedArchive()), q.Dest, qBefore)
	if verdict != eidVerifyPassed && verdict != eidVerifyBaseline {
		r.outcomes["S4"] = "NOT_RUN:VERIFICATION_" + strings.ToUpper(string(verdict))
		return false
	}

	jp := r.explicit("S4_older", p.Id)
	if r.ambiguous != "" {
		return false
	}
	r.note("S4_request", jp)
	if verdict == eidVerifyBaseline && jp.Accepted {
		e.check("S4 a restore of an archive-only backup was accepted by a build that refused its verification: no verification preceded it", false, fmt.Sprintf("%+v", jp))
	}
	if !jp.Accepted {
		// the baseline: the build refuses an archive-only backup
		e.check("S4 (baseline) the older archive-only backup is refused and the refusal says so", strings.Contains(jp.ReqErr, "only in its archive"), jp.ReqErr)
		e.check("S4 (baseline) the refusal changed nothing: counters, job record", jp.Same && !jp.NewJob, fmt.Sprintf("%+v", jp))
		r.outcomes["S4"] = "OBSERVED:REFUSED"
		return true
	}
	staged := jp.Payload["staged_backup_path"]
	e.check("S4 the job ended in state 3", jp.Ended && jp.State == 3, fmt.Sprintf("%+v", jp))
	e.check("S4 the job names the staged copy of the selected backup and its snapshot",
		jp.Payload["staged_backup_id"] == strconv.FormatInt(p.Id, 10) && jp.Payload["selected_backup_id"] == "" &&
			jp.Payload["staged_backup_snapshot"] == pCat.ArchiveSnapshot(cl.Conf.AttachedArchive()) && jp.Payload["backup_path"] == staged,
		fmt.Sprintf("%v, snapshot of the older backup %s", jp.Payload, pCat.ArchiveSnapshot(cl.Conf.AttachedArchive())))
	e.check("S4 the copy was restored from a staging directory, not from the shared destination",
		staged != "" && filepath.Clean(staged) != filepath.Clean(q.Dest) && strings.Contains(staged, ".archive-restore-stage-"), staged)
	if _, healthy := r.waitHealthy(3 * time.Minute); !healthy {
		return r.invalid("S4: the replica does not replicate after the reseed")
	}
	if why := e.waitCaughtUp(); why != "" {
		r.notRun = append(r.notRun, "S4: the replica did not catch up after the reseed: "+why)
	}
	pm, e1 := eidCount(e.r, "SELECT COUNT(*) FROM "+edgeTable+" WHERE id=?", eidMarkerHistorical)
	pp, e2 := eidCount(e.m, "SELECT COUNT(*) FROM "+edgeTable+" WHERE id=?", eidMarkerHistorical)
	e.check("S4 the replica holds the older backup's marker row, the primary does not (the older backup's snapshot was loaded, not the newer one's)",
		e1 == nil && e2 == nil && pm == 1 && pp == 0, fmt.Sprintf("replica %d (%v), primary %d (%v)", pm, e1, pp, e2))
	nr, e3 := eidCount(e.r, "SELECT COUNT(*) FROM "+edgeTable)
	nm, e4 := eidCount(e.m, "SELECT COUNT(*) FROM "+edgeTable)
	e.check("S4 replication resumed from the older backup's position: the replica holds every row of the primary and the marker",
		e3 == nil && e4 == nil && nr == nm+1, fmt.Sprintf("replica %d (%v), primary %d (%v)", nr, e3, nm, e4))
	r.associate("S4", p.Id, jp, string(verdict), map[string]any{"marker_id": eidMarkerHistorical, "marker_on_replica": pm, "marker_on_primary": pp,
		"rows_replica": nr, "rows_primary": nm, "newer_backup_id": q.Id, "newer_backup_file_unchanged": func() bool { a, e := eidSHA256(q.Dest); return e == nil && a == qBefore }()})
	qAfter, err := eidSHA256(q.Dest)
	e.check("S4 the newer backup's file at the shared destination is unchanged", err == nil && qAfter == qBefore, fmt.Sprintf("%s -> %s (%v)", qBefore, qAfter, err))
	left, lerr := r.stagingDirs()
	e.check("S4 no staging directory is left when the job ended", lerr == nil && len(left) == 0, fmt.Sprint(left, lerr))
	r.note("S4_after_request", map[string]any{"older_recorded_gtid": pCat.BinLogGtid, "older_recorded_file": pCat.BinLogFileName, "older_recorded_pos": pCat.BinLogFilePos,
		"positions": r.positions(), "channel": func() eidChannel { c, _ := r.channel(e.r); return c }(), "open_warnings": r.openWarnings()})

	// the marker only the older backup held is removed from the replica, with the binary log off
	if err := unlogged(e.r, unmark); err != nil {
		return r.invalid("S4: the marker could not be removed from the replica: %s", err)
	}
	if d := e.replicaDiff(); d != "" {
		return r.invalid("S4: the replica does not equal the primary once the marker is removed: %s", d)
	}
	r.outcomes["S4"] = "PASS"
	return true
}

// eidVerify is how the integrity verification of the archive-only backup ended.
type eidVerify string

const (
	eidVerifyPassed    eidVerify = "passed"    // its own run ended passed and every expectation held
	eidVerifyBaseline  eidVerify = "baseline"  // a build with no archive verification refused the request for that reason
	eidVerifyRefused   eidVerify = "refused"   // refused for another reason
	eidVerifyFailed    eidVerify = "failed"    // its run ended failed or skipped, or an expectation did not hold
	eidVerifyAmbiguous eidVerify = "ambiguous" // the run could not be shown to have ended: r.ambiguous is set
)

// verifyArchivedIntegrity asks, as an operator does, for the integrity verification of the older
// archive-only backup, and waits for its own run to end. The restore that follows is requested only
// on eidVerifyPassed, or on eidVerifyBaseline (the baseline refuses the verification of a backup
// that is only in its archive, as it refuses its restore). eidVerifyPassed needs: the request
// accepted whatever backup-verification says; the run in the history, found by its id, ended
// passed, naming the archive and snapshot asked for; the backup's archive verification the result
// of that run and naming the backup, the snapshot and a digest of the files; the result of the file
// not replaced; the newer file at the shared destination unchanged; no staging directory left.
// A run still running at the deadline is ambiguous, never a result. The restore level loads a
// server (a replica of the cluster would be reseeded) and is not run here.
func (r *eidRun) verifyArchivedIntegrity(id int64, snapshot, sharedDest, sharedSHA string) eidVerify {
	e, cl := r.edgeRun, r.cl
	before := cl.GetBackups()[id]
	var fileResult backupmgr.BackupVerification
	hadFileResult := before != nil && before.Verification != nil
	if hadFileResult {
		fileResult = *before.Verification
	}
	started, err := cl.VerifyBackupByIDRun(id, config.ConstBackupVerificationLevelIntegrity)
	r.note("S4_verify_request", map[string]any{"backup": id, "accepted": err == nil, "error": fmt.Sprint(err), "switch_backup_verification": cl.Conf.BackupVerification})
	if err != nil {
		if errors.Is(err, cluster.ErrBackupNotVerifiable) && strings.Contains(err.Error(), "only in its archive") {
			r.note("S4_verify_baseline", map[string]any{"refusal": err.Error()})
			return eidVerifyBaseline
		}
		e.check("S4 the integrity verification of the archive-only backup is accepted (backup-verification is not a gate)", false, err.Error())
		r.outcomes["S4_verification"] = "REFUSED"
		return eidVerifyRefused
	}
	if started.RunID == "" {
		r.ambiguous = fmt.Sprintf("S4: the verification of backup %d was accepted without a run id: its run cannot be followed", id)
		r.logf(config.LvlErr, "AMBIGUOUS_RESTORE: %s: nothing is cleaned up", r.ambiguous)
		return eidVerifyAmbiguous
	}
	var run backupmgr.BackupVerificationRun
	found := false
	ended := false
	deadline := time.Now().Add(15 * time.Minute)
	for {
		if m := cl.GetBackups()[id]; m != nil {
			for _, x := range m.VerificationRuns {
				if x.RunID == started.RunID {
					run, found = x, true
				}
			}
		}
		if found && run.Status != "" && run.Status != backupmgr.BackupVerificationRunning {
			ended = true
			break
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(2 * time.Second)
	}
	if !ended {
		r.ambiguous = fmt.Sprintf("S4: the verification run %s of backup %d did not end within 15m (found in the history: %v, status %q): it may still hold the backup and a staging directory", started.RunID, id, found, run.Status)
		r.logf(config.LvlErr, "AMBIGUOUS_RESTORE: %s: nothing is cleaned up", r.ambiguous)
		r.outcomes["S4_verification"] = "AMBIGUOUS"
		return eidVerifyAmbiguous
	}
	m := cl.GetBackups()[id]
	var av *backupmgr.BackupVerification
	if m != nil {
		av = m.ArchiveVerification
	}
	ok := true
	ok = e.check("S4 the run ended passed, naming the archive and the snapshot of the older backup",
		eidRunPassedFor(run, snapshot, cl.Conf.AttachedArchive()), fmt.Sprintf("%+v, snapshot %s", run, snapshot)) && ok
	ok = e.check("S4 the archive verification records which copy was read: backup, snapshot, artifact and a digest of the files",
		eidArchiveRecordFor(av, id, snapshot, started.RunID), fmt.Sprintf("%+v", av)) && ok
	if av != nil && av.Archive != nil {
		r.note("S4_verify_result", map[string]any{"status": av.Status, "notes": av.Notes, "archive": av.Archive, "error": av.Error})
	}
	ok = e.check("S4 the result of the file is not replaced by the archive verification",
		m != nil && ((!hadFileResult && m.Verification == nil) || (hadFileResult && m.Verification != nil && m.Verification.RunID == fileResult.RunID && m.Verification.Status == fileResult.Status && m.Verification.Level == fileResult.Level)),
		fmt.Sprintf("before %+v, after %+v", fileResult, func() any {
			if m == nil {
				return nil
			}
			return m.Verification
		}())) && ok
	after, err := eidSHA256(sharedDest)
	ok = e.check("S4 the newer backup's file at the shared destination is unchanged by the verification", err == nil && after == sharedSHA, fmt.Sprintf("%s -> %s (%v)", sharedSHA, after, err)) && ok
	left, lerr := r.stagingDirs()
	ok = e.check("S4 no staging directory is left when the verification ended", lerr == nil && len(left) == 0, fmt.Sprint(left, lerr)) && ok
	r.notRun = append(r.notRun, "S4 verification: only the integrity level ran; the restore level of a verification (a test restore on a server) is not run by it. The S4 reseed that follows restores the backup itself")
	if !ok {
		r.outcomes["S4_verification"] = "FAILED"
		return eidVerifyFailed
	}
	r.outcomes["S4_verification"] = "PASS"
	return eidVerifyPassed
}

// ---- S3

var eidGtidRe = regexp.MustCompile(`(\d+)-(\d+)-(\d+)`)

type eidGtid struct{ Domain, Server, Seq int64 }

// eidParseGtid reads the first domain-server-sequence triplet of a MariaDB GTID or GTID list.
func eidParseGtid(s string) (eidGtid, bool) {
	m := eidGtidRe.FindStringSubmatch(s)
	if m == nil {
		return eidGtid{}, false
	}
	d, e1 := strconv.ParseInt(m[1], 10, 64)
	sv, e2 := strconv.ParseInt(m[2], 10, 64)
	q, e3 := strconv.ParseInt(m[3], 10, 64)
	if e1 != nil || e2 != nil || e3 != nil {
		return eidGtid{}, false
	}
	return eidGtid{d, sv, q}, true
}

// eidServedByBinlog: a GTID list (the Gtid_list event that opens a binary log: what was executed
// before it) against the GTID a replica asks to continue from. The log serves the request when the
// list holds nothing for the domain, or holds a sequence not past the requested one: every later
// event is then in this log or a later one. A sequence past the requested one means events between
// them were in logs that are gone.
func eidServedByBinlog(list string, want eidGtid) (served bool, listSeq int64, listed bool) {
	for _, m := range eidGtidRe.FindAllStringSubmatch(list, -1) {
		d, _ := strconv.ParseInt(m[1], 10, 64)
		sv, _ := strconv.ParseInt(m[2], 10, 64)
		q, _ := strconv.ParseInt(m[3], 10, 64)
		if d == want.Domain && sv == want.Server {
			return want.Seq >= q, q, true
		}
		if d == want.Domain {
			// another server's transactions in the same domain: the position cannot be judged here
			return false, q, true
		}
	}
	return true, 0, false
}

var eidFileRe = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

func (r *eidRun) binaryLogs(s *cluster.ServerMonitor) []string {
	rows, err := eidRows(s, "SHOW BINARY LOGS")
	if err != nil {
		return []string{"ERR " + err.Error()}
	}
	var out []string
	for _, row := range rows {
		out = append(out, row["Log_name"])
	}
	return out
}

// firstGtidList reads the Gtid_list event of a binary log of s.
func (r *eidRun) firstGtidList(s *cluster.ServerMonitor, file string) (string, error) {
	if !eidFileRe.MatchString(file) {
		return "", fmt.Errorf("binary log name %q", file)
	}
	rows, err := eidRows(s, "SHOW BINLOG EVENTS IN '"+file+"' LIMIT 30")
	if err != nil {
		return "", err
	}
	for _, row := range rows {
		if row["Event_type"] == "Gtid_list" {
			return row["Info"], nil
		}
	}
	return "", fmt.Errorf("no Gtid_list event in the first events of %s", file)
}

// purgePast rotates the primary's binary logs and purges them to the newest file, once the replica
// reads it, and shows from the primary's own log that backup a's position is no longer served.
func (r *eidRun) purgePast(gtid string, rotate [2]eidRange, scenario string) bool {
	e := r.edgeRun
	p0 := r.m
	want, ok := eidParseGtid(gtid)
	if !ok {
		return r.invalid("%s: the backup's recorded position %q is not a MariaDB GTID", scenario, gtid)
	}
	before := r.binaryLogs(p0)
	for i := 0; i < 2; i++ {
		if _, err := p0.FlushLogs(); err != nil {
			return r.invalid("FLUSH BINARY LOGS on %s: %s", p0.URL, err)
		}
		if err := r.addRows(rotate[i], strings.ToLower(scenario)+"-rotate"); err != nil {
			return r.invalid("rows on %s: %s", p0.URL, err)
		}
		time.Sleep(time.Second)
	}
	if why := e.waitCaughtUp(); why != "" {
		return r.invalid("the replica did not read the rotated logs: %s", why)
	}
	var newest string
	if !eidWait(90*time.Second, func() bool {
		files := r.binaryLogs(p0)
		if len(files) < len(before)+2 || strings.HasPrefix(files[0], "ERR ") {
			return false
		}
		newest = files[len(files)-1]
		_, known := p0.BinaryLogFiles.CheckAndGet(newest)
		if !known {
			return false
		}
		c, err := r.channel(e.r)
		return err == nil && c.File == newest
	}) {
		return r.invalid("the newest binary log was not known to the monitor and read by the replica within 90s (primary logs %v)", r.binaryLogs(p0))
	}
	// the product's guarded purge only: it keeps a log still to be copied into the backup directory
	// (#2091). When it does not reach the boundary the scenario stops and reports what it observed; it
	// never repeats the purge through a lower-level statement that would skip that guard
	p0.PurgeBinlogTo(newest)
	files := r.binaryLogs(p0)
	how := "the product's PurgeBinlogTo"
	if len(files) == 0 || files[0] != newest {
		return r.invalid("the product's PurgeBinlogTo did not reach %s: the primary's binary logs are %v (before the rotation: %v); backup-binlogs is %v. The cause is not established by this test (the product's purge reports an error only in a log module that may be off, and keeps a log still to be copied when backup-binlogs queues copies); this setup stops here and does not purge through another route", newest, files, before, r.cl.Conf.BackupBinlogs)
	}
	list, err := r.firstGtidList(p0, newest)
	if err != nil {
		return r.invalid("the first Gtid_list of %s: %s", newest, err)
	}
	served, seq, listed := eidServedByBinlog(list, want)
	r.note(scenario+"_purge_boundary", map[string]any{
		"backup_gtid": gtid, "oldest_binary_log": newest, "its_gtid_list": list, "list_sequence_for_A_domain": seq, "domain_listed": listed,
		"served_by_the_primary": served, "purged_by": how, "binary_logs_before": before, "binary_logs_after": files, "primary_gtid_binlog_state": r.positions()["primary_gtid_binlog_state"],
	})
	if served {
		return r.invalid("the primary still serves A's position: the first Gtid_list of %s is %q, the backup is %s", newest, list, gtid)
	}
	return true
}

func (r *eidRun) scenarioCoverage() {
	e, cl := r.edgeRun, r.cl
	// A and C are local backups: the archive is detached again
	if !r.terminalEstablished() {
		return
	}
	r.settleArchive()
	r.terminal = nil // this check only authorizes detachment here, not cleanup after S3
	if len(r.cleanup) > 0 {
		r.invalid("S3: the archive could not be put back: %v", r.cleanup)
		return
	}
	if why := e.waitCaughtUp(); why != "" {
		r.invalid("S3: the replica is not caught up: %s", why)
		return
	}
	a, ok := r.localBackup("S3 backup A, a local logical backup of the primary")
	if !ok || a == nil {
		r.invalid("S3: backup A was not taken")
		return
	}
	aSha, _ := eidSHA256(a.Dest)
	r.note("A", map[string]any{"id": a.Id, "dest": a.Dest, "gtid": a.BinLogGtid, "sha256": aSha})
	if err := r.addRows(eidRowsS3, "s3"); err != nil {
		r.invalid("S3: rows: %s", err)
		return
	}
	if !r.purgePast(a.BinLogGtid, eidRowsRotate, "S3") {
		return
	}
	// the monitor evaluates the cluster again before the request: what it says is recorded
	time.Sleep(4 * time.Duration(max(cl.Conf.MonitoringTicker, 2)) * time.Second)
	chBefore, _ := r.channel(e.r)
	warnBefore := r.openWarnings()
	posBefore := r.positions()
	r.note("S3_before_request", map[string]any{"channel": chBefore, "open_warnings": warnBefore, "positions": posBefore, "request": "ReseedFromBackupID(replica, A)"})

	ja := r.explicit("S3_A", a.Id)
	if r.ambiguous != "" {
		return
	}
	r.associate("S3", a.Id, ja, "not applicable: a local backup, kept on disk", map[string]any{"rows_added_after_A": eidRowsS3.Name, "from": eidRowsS3.From, "to": eidRowsS3.To})
	class := ""
	var chAfter eidChannel
	switch {
	case !ja.Accepted:
		class = "REFUSED_AT_REQUEST"
		chAfter, _ = r.channel(e.r)
	case !ja.Ended || (ja.State != 3 && ja.State != 4):
		class = "ACCEPTED_JOB_FAILED"
		chAfter, _ = r.channel(e.r)
	default:
		// the job ended: the replica ends healthy and caught up, or stops on the product's own error
		var c eidChannel
		eidWait(3*time.Minute, func() bool {
			var err error
			c, err = r.channel(e.r)
			return err == nil && (c.IOErrno != "" && c.IOErrno != "0" || c.SQLErrno != "" && c.SQLErrno != "0" || c.healthy() && e.replicaDiff() == "")
		})
		chAfter = c
		switch {
		case c.IOErrno != "" && c.IOErrno != "0":
			class = "ACCEPTED_RESTORED_REPLICA_IO_ERROR_" + c.IOErrno
		case c.SQLErrno != "" && c.SQLErrno != "0":
			class = "ACCEPTED_RESTORED_REPLICA_SQL_ERROR_" + c.SQLErrno
		case c.healthy():
			class = "ACCEPTED_RESTORED_REPLICA_HEALTHY"
		default:
			class = "ACCEPTED_RESTORED_REPLICA_UNSETTLED"
		}
	}
	time.Sleep(3 * time.Duration(max(cl.Conf.MonitoringTicker, 2)) * time.Second)
	r.note("S3_after_request", map[string]any{"class": class, "job": ja, "channel": chAfter, "open_warnings": r.openWarnings(), "positions": r.positions(),
		"payload_has_selected_backup_id": ja.Payload["selected_backup_id"] != ""})
	r.outcomes["S3"] = "OBSERVED:" + class
	if class == "ACCEPTED_RESTORED_REPLICA_HEALTHY" {
		r.invalid("S3: the replica is healthy after a restore of a position the primary no longer serves: the condition was not established, the observation is not an answer")
		r.outcomes["S3"] = "NOT_RUN"
		return
	}

	// the covered control: a backup taken after the purge, requested by its ID, which also puts the replica right
	c, ok := r.localBackup("S3 backup C, a local logical backup of the primary taken after the purge")
	if !ok || c == nil {
		r.invalid("S3: backup C was not taken")
		return
	}
	r.note("C", map[string]any{"id": c.Id, "dest": c.Dest, "gtid": c.BinLogGtid})
	jc := r.explicit("S3_C", c.Id)
	if r.ambiguous != "" {
		return
	}
	e.check("S3 control C request accepted", jc.Accepted, jc.ReqErr)
	if jc.Accepted {
		e.check("S3 control C job ended in state 3 or 4", jc.Ended && (jc.State == 3 || jc.State == 4), fmt.Sprintf("%+v", jc))
		e.check("S3 control C the job's payload names C's artifact", jc.Payload["backup_path"] == c.Dest, fmt.Sprintf("payload %v, C %s", jc.Payload, c.Dest))
		e.checkReplica("S3 control C the replica equals the primary: rows, checksum, threads, GTID mode", r.gtid)
		r.note("after_S3_C", map[string]any{"channel": func() eidChannel { c, _ := r.channel(e.r); return c }(), "open_warnings": r.openWarnings(), "positions": r.positions()})
	}

	// the earlier archive-only records, requested again with the archive detached. A record that is no
	// longer only in the archive would be restored by the request: it is not requested.
	for _, id := range append([]int64{r.h1}, r.hist...) {
		if id == 0 {
			continue
		}
		facts := r.archiveFacts(id)
		r.note(fmt.Sprintf("S2_detached_facts_%d", id), facts)
		if onlyArchive, _ := facts["original_removed"].(bool); !onlyArchive || facts["catalogue_record"] != true {
			r.notRun = append(r.notRun, fmt.Sprintf("S2 detached: record %d is not archive-only now (%v): no request is made for it", id, facts))
			continue
		}
		jr := r.explicit(fmt.Sprintf("S2_detached_%d", id), id)
		if r.ambiguous != "" {
			return
		}
		e.check(fmt.Sprintf("S2 detached: archive-only record %d is refused without a change", id), !jr.Accepted && jr.Same && !jr.NewJob, fmt.Sprintf("%+v", jr))
	}
}

// ---- S5: an archive-only backup the primary can no longer serve

// unlogged runs q on s with the binary log off for that statement: a row only a restore can bring to the other server.
func (r *eidRun) unlogged(s *cluster.ServerMonitor, q string) error {
	return eidExec(s, "SET STATEMENT sql_log_bin=0 FOR "+q)
}

// stagingDirs lists the restore work directories the product left under the primary's backup directory.
// An error means the directory was not read in full: it says nothing about what is absent from it.
func (r *eidRun) stagingDirs() ([]string, error) {
	return eidStagingDirs(r.m.GetMyBackupDirectoryPath())
}

func eidStagingDirs(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, en := range entries {
		if strings.HasPrefix(en.Name(), ".archive-restore-stage-") {
			out = append(out, en.Name())
		}
	}
	return out, nil
}

// servedNow tells, from the primary's own oldest binary log, whether gtid can still be served by it.
func (r *eidRun) servedNow(gtid string) (served bool, oldest, list string, err error) {
	want, ok := eidParseGtid(gtid)
	if !ok {
		return false, "", "", fmt.Errorf("position %q is not a MariaDB GTID", gtid)
	}
	files := r.binaryLogs(r.m)
	if len(files) == 0 || strings.HasPrefix(files[0], "ERR ") {
		return false, "", "", fmt.Errorf("the primary's binary logs: %v", files)
	}
	list, err = r.firstGtidList(r.m, files[0])
	if err != nil {
		return false, files[0], "", err
	}
	served, _, _ = eidServedByBinlog(list, want)
	return served, files[0], list, nil
}

// catalogueFingerprints is a fingerprint of every record of the catalogue now.
func (r *eidRun) catalogueFingerprints() map[int64]string {
	out := map[int64]string{}
	for id, m := range r.cl.GetBackups() {
		out[id] = eidRecordFingerprint(m)
	}
	return out
}

// scenarioUncoveredArchive (S5, #2398 follow-up): backup B is a logical backup of the primary kept only in the
// run's archive (its snapshot recorded, its file removed). The product's own guarded purge then takes the primary's
// binary logs past B's position, so the primary can not serve B any more, and the request to reseed the replica from B
// by its ID must be refused before the replica is touched: no job, no change of the link or of the data, no work
// directory, no other backup restored in its place. The covered control C is a second archive-only backup taken after
// the purge: the same request is accepted, restores C's own data (a marker only C holds) and the replica replicates.
// The scenario never purges through another route: a purge that does not reach the boundary stops the run (setup).
func (r *eidRun) scenarioUncoveredArchive() bool {
	e, cl := r.edgeRun, r.cl
	failures0 := len(e.failures) // the failures of the scenarios before this one are not its own
	attached := cl.Conf.AttachedArchive()
	if attached == "" {
		return r.invalid("S5: no archive is attached")
	}
	if why := e.waitCaughtUp(); why != "" {
		return r.invalid("S5: the replica is not caught up: %s", why)
	}
	if c, ok := r.waitHealthy(3 * time.Minute); !ok {
		return r.invalid("S5: the replica is not healthy before the scenario: %+v", c)
	}
	markB := fmt.Sprintf("INSERT INTO %s VALUES (%d,'s5-uncovered-only')", edgeTable, eidMarkerUncovered)
	unmarkB := fmt.Sprintf("DELETE FROM %s WHERE id=%d", edgeTable, eidMarkerUncovered)
	if err := r.unlogged(e.m, markB); err != nil {
		return r.invalid("S5: the marker row of B: %s", err)
	}
	b := r.takeArchivedBackup("S5 uncovered B", true)
	if err := r.unlogged(e.m, unmarkB); err != nil {
		return r.invalid("S5: the marker of the primary could not be removed: %s", err)
	}
	if b == nil {
		return false
	}
	bCat := cl.GetBackups()[b.Id]
	bSnap := ""
	if bCat != nil {
		bSnap = strings.TrimSpace(bCat.ArchiveSnapshot(attached))
	}
	facts := r.archiveFacts(b.Id)
	r.note("S5_B_before_purge", facts)
	if bCat == nil || !bCat.OriginalRemoved || bSnap == "" || facts["artifact_on_disk"] == true {
		return r.invalid("S5: backup B (%d) is not kept only in its archive: %v", b.Id, facts)
	}
	if err := r.addRows(eidRowsS5, "s5"); err != nil {
		return r.invalid("S5: rows: %s", err)
	}
	if why := e.waitCaughtUp(); why != "" {
		return r.invalid("S5: the replica did not receive the rows: %s", why)
	}
	// B is served before the purge: the refusal that follows is the purge's effect, not a property of the backup
	if served, oldest, list, err := r.servedNow(bCat.BinLogGtid); err != nil || !served {
		return r.invalid("S5: the primary does not serve B's position before the purge (oldest log %s, Gtid_list %q, %v)", oldest, list, err)
	}
	if !r.purgePast(bCat.BinLogGtid, eidRowsS5Rotate, "S5") {
		return false
	}
	// the monitor evaluates the cluster again before the request
	time.Sleep(4 * time.Duration(max(cl.Conf.MonitoringTicker, 2)) * time.Second)
	chBefore, _ := r.channel(e.r)
	if !chBefore.healthy() {
		return r.invalid("S5: the replica's link is not healthy before the request: %+v", chBefore)
	}
	if d := e.replicaDiff(); d != "" {
		return r.invalid("S5: the replica does not equal the primary before the request: %s", d)
	}
	dir := r.m.GetMyBackupDirectoryPath()
	treeBefore, terr := eidTreeSHA256(dir)
	if terr != nil {
		return r.invalid("S5: the backup directory could not be fingerprinted: %s", terr)
	}
	catBefore := r.catalogueFingerprints()
	nBefore, ne := eidCount(e.r, "SELECT COUNT(*) FROM "+edgeTable)
	if ne != nil {
		return r.invalid("S5: the replica's row count: %s", ne)
	}
	refsBefore := len(bCat.ArchiveRefs)
	stagedBefore, sberr := r.stagingDirs()
	if sberr != nil || len(stagedBefore) != 0 {
		return r.invalid("S5: could not establish that the staging directory inventory is empty before the request: %v %v", stagedBefore, sberr)
	}
	r.note("S5_before_request", map[string]any{"backup": b.Id, "snapshot": shortRef(bSnap), "recorded_gtid": bCat.BinLogGtid, "channel": chBefore,
		"open_warnings": r.openWarnings(), "positions": r.positions(), "replica_rows": nBefore, "staging_dirs": stagedBefore, "staging_dirs_read_error": fmt.Sprint(sberr), "request": "ReseedFromBackupID(replica, B)"})

	jb := r.explicit("S5_B", b.Id)
	if r.ambiguous != "" {
		return false
	}
	r.associate("S5", b.Id, jb, "not run: the request is refused before the artifact is fetched", map[string]any{"marker_id": eidMarkerUncovered})
	e.check("S5 the request for the uncovered archive-only backup B is refused", !jb.Accepted, fmt.Sprintf("%+v", jb))
	e.check("S5 the refusal is the coverage verdict (the position is not served by the primary), not an archive, snapshot or setup failure",
		jb.ReqErr != "" && strings.Contains(jb.ReqErr, "not covered") && strings.Contains(jb.ReqErr, fmt.Sprint(b.Id)), jb.ReqErr)
	e.check("S5 the refusal started no job and changed no statement counter of the replica", jb.Same && !jb.NewJob, fmt.Sprintf("%+v", jb))
	chAfter, _ := r.channel(e.r)
	e.check("S5 the replica's link is unchanged by the refusal (same primary, same mode, threads running, no error)", chAfter.sameLink(chBefore) && chAfter.healthy(), fmt.Sprintf("before %+v, after %+v", chBefore, chAfter))
	if d := e.replicaDiff(); d != "" {
		e.check("S5 the replica still equals the primary after the refusal", false, d)
	}
	nAfter, ne2 := eidCount(e.r, "SELECT COUNT(*) FROM "+edgeTable)
	mB, ne3 := eidCount(e.r, "SELECT COUNT(*) FROM "+edgeTable+" WHERE id=?", eidMarkerUncovered)
	e.check("S5 no data of B reached the replica: the row count is unchanged and B's marker is absent", ne2 == nil && ne3 == nil && nAfter == nBefore && mB == 0,
		fmt.Sprintf("rows %d -> %d (%v), marker %d (%v)", nBefore, nAfter, ne2, mB, ne3))
	left, lerr := r.stagingDirs()
	e.check("S5 no work directory was created or left (the refusal costs no fetch)", lerr == nil && len(left) == 0, fmt.Sprint(left, lerr))
	treeAfter, terr2 := eidTreeSHA256(dir)
	e.check("S5 the backup directory is unchanged: no other backup was put in B's place", terr2 == nil && treeAfter == treeBefore, fmt.Sprintf("%s -> %s (%v)", treeBefore, treeAfter, terr2))
	catAfter := r.catalogueFingerprints()
	same := len(catAfter) == len(catBefore)
	var changed []int64
	for id, f := range catBefore {
		if catAfter[id] != f {
			same = false
			changed = append(changed, id)
		}
	}
	e.check("S5 the catalogue is unchanged by the refusal (no record created, changed or removed)", same, fmt.Sprintf("records %d -> %d, changed %v", len(catBefore), len(catAfter), changed))
	bAfter := cl.GetBackups()[b.Id]
	e.check("S5 backup B is still kept only in its archive, with the same snapshot", bAfter != nil && bAfter.OriginalRemoved && strings.TrimSpace(bAfter.ArchiveSnapshot(attached)) == bSnap && len(bAfter.ArchiveRefs) == refsBefore,
		fmt.Sprintf("%+v", r.archiveFacts(b.Id)))
	r.note("S5_after_request", map[string]any{"channel": chAfter, "job": jb, "open_warnings": r.openWarnings(), "positions": r.positions(), "replica_rows": nAfter, "marker_on_replica": mB})
	refused := !jb.Accepted
	if jb.Accepted {
		// the request was accepted and the job ran: the replica may be stopped on the product's own error. The control puts it right.
		r.notRun = append(r.notRun, "S5: the request for B was accepted: the uncovered-refusal assertions failed; the control follows to put the replica right")
	}

	// the covered control: an archive-only backup taken after the purge
	markC := fmt.Sprintf("INSERT INTO %s VALUES (%d,'s5-covered-only')", edgeTable, eidMarkerCovered)
	unmarkC := fmt.Sprintf("DELETE FROM %s WHERE id=%d", edgeTable, eidMarkerCovered)
	if err := r.unlogged(e.m, markC); err != nil {
		return r.invalid("S5: the marker row of C: %s", err)
	}
	c := r.takeArchivedBackup("S5 covered C", true)
	if err := r.unlogged(e.m, unmarkC); err != nil {
		return r.invalid("S5: the marker of C could not be removed from the primary: %s", err)
	}
	if c == nil {
		return false
	}
	cCat := cl.GetBackups()[c.Id]
	cSnap := ""
	if cCat != nil {
		cSnap = strings.TrimSpace(cCat.ArchiveSnapshot(attached))
	}
	cFacts := r.archiveFacts(c.Id)
	r.note("S5_C_before_request", cFacts)
	if cCat == nil || !cCat.OriginalRemoved || cSnap == "" || cFacts["artifact_on_disk"] == true || cSnap == bSnap {
		return r.invalid("S5: control C (%d) is not a second archive-only backup: %v", c.Id, cFacts)
	}
	if err := r.addRows(eidRowsS5c, "s5c"); err != nil {
		return r.invalid("S5: rows: %s", err)
	}
	if why := e.waitCaughtUp(); why != "" {
		return r.invalid("S5: the replica did not receive the rows: %s", why)
	}
	servedC, oldest, list, serr := r.servedNow(cCat.BinLogGtid)
	r.note("S5_C_coverage", map[string]any{"recorded_gtid": cCat.BinLogGtid, "oldest_binary_log": oldest, "its_gtid_list": list, "served_by_the_primary": servedC, "error": fmt.Sprint(serr)})
	if serr != nil || !servedC {
		return r.invalid("S5: the primary does not serve control C's position (oldest log %s, Gtid_list %q, %v): the control is not a covered one", oldest, list, serr)
	}
	jc := r.explicit("S5_C", c.Id)
	if r.ambiguous != "" {
		return false
	}
	e.check("S5 control C: the request for the covered archive-only backup is accepted", jc.Accepted, jc.ReqErr)
	if !jc.Accepted {
		r.outcomes["S5"] = "FAILED"
		r.outcomes["S5_control"] = "FAILED"
		return true
	}
	staged := jc.Payload["staged_backup_path"]
	e.check("S5 control C: the job ended in state 3", jc.Ended && jc.State == 3, fmt.Sprintf("%+v", jc))
	e.check("S5 control C: the job names the staged copy of C and its snapshot, and no other backup",
		jc.Payload["staged_backup_id"] == strconv.FormatInt(c.Id, 10) && jc.Payload["selected_backup_id"] == "" &&
			jc.Payload["staged_backup_snapshot"] == cSnap && jc.Payload["backup_path"] == staged && staged != "" && strings.Contains(staged, ".archive-restore-stage-"),
		fmt.Sprintf("%v, snapshot of C %s", jc.Payload, cSnap))
	if _, healthy := r.waitHealthy(3 * time.Minute); !healthy {
		return r.invalid("S5: the replica does not replicate after the control's reseed")
	}
	if why := e.waitCaughtUp(); why != "" {
		r.notRun = append(r.notRun, "S5 control: the replica did not catch up after the reseed: "+why)
	}
	cr, e1 := eidCount(e.r, "SELECT COUNT(*) FROM "+edgeTable+" WHERE id=?", eidMarkerCovered)
	cp, e2 := eidCount(e.m, "SELECT COUNT(*) FROM "+edgeTable+" WHERE id=?", eidMarkerCovered)
	e.check("S5 control C: the replica holds C's marker row, the primary does not (C's snapshot was loaded)", e1 == nil && e2 == nil && cr == 1 && cp == 0,
		fmt.Sprintf("replica %d (%v), primary %d (%v)", cr, e1, cp, e2))
	br, e3 := eidCount(e.r, "SELECT COUNT(*) FROM "+edgeTable+" WHERE id=?", eidMarkerUncovered)
	e.check("S5 control C: B's marker is still absent (B was never restored)", e3 == nil && br == 0, fmt.Sprintf("%d (%v)", br, e3))
	nr, e4 := eidCount(e.r, "SELECT COUNT(*) FROM "+edgeTable)
	nm, e5 := eidCount(e.m, "SELECT COUNT(*) FROM "+edgeTable)
	e.check("S5 control C: the replica holds every row of the primary and the marker", e4 == nil && e5 == nil && nr == nm+1, fmt.Sprintf("replica %d (%v), primary %d (%v)", nr, e4, nm, e5))
	left, lerr = r.stagingDirs()
	e.check("S5 control C: no work directory is left when the job ended", lerr == nil && len(left) == 0, fmt.Sprint(left, lerr))
	r.associate("S5_control", c.Id, jc, "not run before the request (the request's own checks read the staged copy)", map[string]any{"marker_id": eidMarkerCovered, "marker_on_replica": cr, "marker_on_primary": cp,
		"rows_replica": nr, "rows_primary": nm})
	r.note("S5_after_control", map[string]any{"channel": func() eidChannel { c, _ := r.channel(e.r); return c }(), "positions": r.positions(), "open_warnings": r.openWarnings()})
	// the marker only C held is removed from the replica, with the binary log off
	if err := r.unlogged(e.r, unmarkC); err != nil {
		return r.invalid("S5: the marker of C could not be removed from the replica: %s", err)
	}
	if d := e.replicaDiff(); d != "" {
		return r.invalid("S5: the replica does not equal the primary once the marker is removed: %s", d)
	}
	if refused && len(e.failures) == failures0 {
		r.outcomes["S5"] = "PASS"
		r.outcomes["S5_control"] = "PASS"
	} else {
		r.outcomes["S5"] = "FAILED"
	}
	return true
}

// ---- what the run's backups replace, and what the run removes at its end (the rule: reseed_primary_backups.go)

// eidReplacementInventory lists what a backup of the primary with tool would replace: every entry of the primary's backup folder
// named for the tool (the artifact, its metadata file, a previous copy), and the live records of the backups kept in the catalogue,
// not archived-only, not registered, whose file is in that folder. facts reads an entry (its kind and size); it reads no content.
func eidReplacementInventory(dir, tool, primary string, records map[int64]*backupmgr.BackupMetadata, facts func(path string) (kind string, bytes int64, err error)) ([]eidReplaced, error) {
	var out []eidReplaced
	entries, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	for _, en := range entries {
		if !strings.HasPrefix(en.Name(), tool) {
			continue
		}
		p := filepath.Join(dir, en.Name())
		kind, n, err := facts(p)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", p, err)
		}
		out = append(out, eidReplaced{Kind: kind, Path: p, Bytes: n})
	}
	prefix := filepath.Clean(dir) + string(os.PathSeparator)
	for id, m := range records {
		if m == nil || m.Source != primary || m.BackupTool != tool || m.Discovered || m.OriginalRemoved || !strings.HasPrefix(filepath.Clean(m.Dest), prefix) {
			continue
		}
		out = append(out, eidReplaced{Kind: "record", ID: id, Path: filepath.Clean(m.Dest)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].less(out[j]) })
	return out, nil
}

// eidEntryFacts reads an entry of the backup folder: a file by its size, a folder by the size of the regular files in its tree.
func eidEntryFacts(path string) (string, int64, error) {
	st, err := os.Lstat(path)
	if err != nil {
		return "", 0, err
	}
	switch {
	case st.IsDir():
		var total int64
		err := filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.Type().IsRegular() {
				info, err := d.Info()
				if err != nil {
					return err
				}
				total += info.Size()
			}
			return nil
		})
		return "dir", total, err
	case st.Mode().IsRegular():
		return "file", st.Size(), nil
	}
	return "", 0, fmt.Errorf("neither a file nor a folder (%s)", st.Mode())
}

// replacementInventory is the run's inventory now.
func (r *eidRun) replacementInventory() ([]eidReplaced, error) {
	return eidReplacementInventory(r.m.GetMyBackupDirectory(), r.format, r.m.URL, r.cl.GetBackups(), eidEntryFacts)
}

// requireEmptyFolder is the run's rule about what its first backup replaces: nothing. It is read in the preflight and again, by
// confirmFolderEmpty, immediately before the first backup; a folder that holds anything of the tool is refused and listed (SETUP_INVALID),
// and nothing is replaced, preserved or consented to. clean is set only when the folder was seen empty.
func (r *eidRun) requireEmptyFolder() bool {
	inv, err := r.replacementInventory()
	if err != nil {
		return r.invalid("the backup folder of the primary cannot be read: %s", err)
	}
	r.note("replacement_inventory", inv)
	if err := eidRefuseOccupied(inv, r.m.GetMyBackupDirectoryPath(), r.format); err != nil {
		return r.invalid("%s", err)
	}
	r.clean = true
	return true
}

// confirmFolderEmpty is requireEmptyFolder again, at the end of the preflight's reads and before the first thing the run writes:
// something that appeared in between is not the run's.
func (r *eidRun) confirmFolderEmpty() bool {
	r.clean = false
	return r.requireEmptyFolder()
}

// removeOwnBackups ends the run's use of the primary's backup folder: the backups it made go, and nothing else (eidRemoveOwned). It
// runs only when no restore of the run may still be using them (the terminal restore outcome is ENDED or NOT_APPLICABLE); otherwise the
// backups are kept as evidence and the report says so. It runs after the archive was put back and the registered copies were removed.
func (r *eidRun) removeOwnBackups() {
	if r.stage != "EXECUTED" || !r.clean {
		return
	}
	term := r.terminalRestore()
	if st := term["status"]; st != "ENDED" && st != "NOT_APPLICABLE" {
		r.note("own_backups_kept", map[string]any{"reason": "the terminal restore outcome is " + st + ": " + term["detail"], "own_ids": r.ownIDs()})
		r.cleanup = append(r.cleanup, "the run's own backups were kept: the terminal restore outcome is "+st+", so a restore may still use them ("+term["detail"]+")")
		return
	}
	if r.cl.IsInBackup() {
		r.note("own_backups_kept", map[string]any{"reason": "a backup of the cluster is running", "own_ids": r.ownIDs()})
		r.cleanup = append(r.cleanup, "the run's own backups were kept: a backup of the cluster is running and could be one of them")
		return
	}
	// the records as they are before they are removed: the evidence of what the run's backups were
	var before []map[string]any
	for _, id := range r.ownIDs() {
		if m := r.cl.GetBackups()[id]; m != nil {
			refs := map[string]string{}
			for k, v := range m.ArchiveRefs {
				refs[k] = shortRef(v)
			}
			before = append(before, map[string]any{"id": id, "dest": m.Dest, "completed": m.Completed, "replaced": m.Replaced, "original_removed": m.OriginalRemoved, "refs": refs, "fingerprint": eidRecordFingerprint(m)})
		}
	}
	r.note("own_backups_before_removal", before)
	res := eidRemoveOwned(r.clean, r.own, r.m.URL, eidOwnedOps{
		catalogue: r.cl.GetBackups,
		inventory: r.replacementInventory,
		remove: func(id int64) error {
			_, err := r.cl.DeleteBackupByID(id)
			return err
		},
		busy: func(err error) bool {
			return errors.Is(err, cluster.ErrBackupVerificationRunning) || errors.Is(err, cluster.ErrBackupInProgress) || errors.Is(err, cluster.ErrBackupDiscoveryRunning)
		},
		wait: time.Minute, step: 2 * time.Second,
	})
	r.note("own_backups_removed", res)
	r.cleanup = append(r.cleanup, eidOwnedCleanup(res)...)
}

func (r *eidRun) ownIDs() []int64 {
	var ids []int64
	for id := range r.own {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}

// ---- the schema of the run: ownership, the decision to drop it, and what is said when it stays

// eidFixtureFacts is what the end of a run knows when it decides about the schema it created.
// Created is the only ownership there is: the run's own CREATE DATABASE succeeded (a schema that merely has the
// name is not the run's). ReplicaLagWhy is deliberately NOT a condition (see eidFixtureDecision).
type eidFixtureFacts struct {
	Created       bool
	Ambiguous     string // the run's reason when a dispatched restore is not shown to have ended
	Restore       string // the terminal restore outcome: NOT_APPLICABLE, ENDED or UNRESOLVED
	RestoreWhy    string
	ReplicaLagWhy string // why the replica is not caught up, "" when it is
}

// eidFixtureDecision says whether the run drops the schema it created, and why not.
//
//	not created by the run: never (the name alone establishes no ownership);
//	a dispatched restore is not shown to have ended, or the members show one active: no (it may still use it);
//	otherwise yes, whatever the state of the replica: a replica that is behind or stopped applies the drop when it
//	resumes, whereas a schema left on the primary stays there for the next run to meet.
func eidFixtureDecision(f eidFixtureFacts) (drop bool, why string) {
	switch {
	case !f.Created:
		return false, "the run did not create the schema reseedtest: it is never dropped by the run"
	case f.Ambiguous != "":
		return false, "a restore of the run is not shown to have ended and may still use the schema (" + f.Ambiguous + ")"
	case f.Restore == "UNRESOLVED":
		return false, "the end of the restores of the run is not shown and one may still use the schema (" + f.RestoreWhy + ")"
	}
	return true, "the run created the schema and no restore of the run is shown to use it"
}

// eidFixtureEnd is what was done with the schema and what was observed afterwards. PrimaryLeft and ReplicaLeft are
// the number of schemas named reseedtest seen after the drop, -1 when it could not be read.
type eidFixtureEnd struct {
	Created       bool
	Drop          bool
	Why           string
	DropErr       string
	ReplicaLagWhy string
	PrimaryLeft   int64
	ReplicaLeft   int64
}

// eidFixtureLeftover says exactly what remains of the run's schema: cleanup entries for what the run was to remove
// and did not, topology entries for the replica that could not be shown to have applied the drop.
func eidFixtureLeftover(f eidFixtureEnd, primary, replica string) (cleanup, topology []string) {
	if !f.Created {
		return nil, nil
	}
	if !f.Drop {
		return []string{fmt.Sprintf("the schema reseedtest, created by this run, was NOT dropped and remains on the primary %s (and on the replica %s if it was replicated): %s", primary, replica, f.Why)}, nil
	}
	// What the primary shows is told in four distinct ways, and only the last one lets a statement be made about the replica:
	//   the DROP returned an error and the schema is seen there: failed drop (the schema was not dropped);
	//   the DROP returned an error and the schema is not seen / could not be read: the error does not establish the outcome;
	//   the DROP was accepted and the primary could not be read: accepted, not verified;
	//   the DROP was accepted and the schema is not seen on the primary: confirmed primary-side drop.
	confirmed := false
	switch {
	case f.DropErr != "" && f.PrimaryLeft > 0:
		cleanup = append(cleanup, fmt.Sprintf("the schema reseedtest, created by this run, was not dropped on the primary %s: %s", primary, f.DropErr))
	case f.DropErr != "" && f.PrimaryLeft == 0:
		cleanup = append(cleanup, fmt.Sprintf("the DROP of the schema reseedtest, created by this run, returned an error on the primary %s (%s), but the schema is not seen on the primary afterwards: the error does not establish the outcome", primary, f.DropErr))
	case f.DropErr != "":
		cleanup = append(cleanup, fmt.Sprintf("the DROP of the schema reseedtest, created by this run, returned an error on the primary %s (%s), and the primary could not be read afterwards: the schema is not shown to be dropped", primary, f.DropErr))
	case f.PrimaryLeft > 0:
		cleanup = append(cleanup, fmt.Sprintf("the schema reseedtest is still on the primary %s after the drop (%d seen)", primary, f.PrimaryLeft))
	case f.PrimaryLeft < 0:
		cleanup = append(cleanup, fmt.Sprintf("the primary %s could not be read to show that the schema reseedtest is gone after the drop", primary))
	default:
		confirmed = true // accepted, and the schema is not seen on the primary
	}
	// The replica is told about the drop only as far as the primary shows it was made: a replica that is behind applies what
	// the primary logged, and a failed or unverified drop is not a drop it will apply.
	switch {
	case f.ReplicaLagWhy != "" && f.ReplicaLeft == 0:
		topology = append(topology, fmt.Sprintf("the replica %s is not caught up (%s), but the schema reseedtest is gone from it", replica, f.ReplicaLagWhy))
	case f.ReplicaLagWhy != "" && confirmed:
		topology = append(topology, fmt.Sprintf("the replica %s is not caught up (%s): the schema reseedtest was dropped on the primary and may remain on the replica until its SQL thread applies the drop (not verified)", replica, f.ReplicaLagWhy))
	case f.ReplicaLagWhy != "":
		topology = append(topology, fmt.Sprintf("the replica %s is not caught up (%s): the schema reseedtest is not shown absent from it, and the drop on the primary is not confirmed (see the cleanup entry), so the replica is not expected to apply one", replica, f.ReplicaLagWhy))
	case f.ReplicaLeft > 0 && confirmed:
		cleanup = append(cleanup, fmt.Sprintf("the schema reseedtest is still on the replica %s 2 minutes after it was dropped on the primary", replica))
	case f.ReplicaLeft < 0 && confirmed:
		topology = append(topology, fmt.Sprintf("the replica %s could not be read to show that the schema reseedtest is gone from it", replica))
	}
	return cleanup, topology
}

// eidFixtureInventory is what a member shows of the schema reseedtest, read only.
type eidFixtureInventory struct {
	server      string
	tables      []string // every table of the schema
	edgeColumns []string // name:type of the columns of the table edge
	edgeRows    int64    // -1 when not readable
	edgeCreated string   // create_time of the table edge
	err         string
}

func (i eidFixtureInventory) brief() map[string]any {
	return map[string]any{"server": i.server, "tables": i.tables, "edge_columns": i.edgeColumns, "edge_rows": i.edgeRows, "edge_created": i.edgeCreated, "error": i.err}
}

func (r *eidRun) fixtureInventory(s *cluster.ServerMonitor) eidFixtureInventory {
	inv := eidFixtureInventory{edgeRows: -1}
	if s == nil {
		inv.err = "no server"
		return inv
	}
	inv.server = s.URL
	var errs []string
	if rows, err := eidRows(s, "SELECT table_name AS t, COALESCE(create_time,'') AS c FROM information_schema.tables WHERE table_schema='reseedtest' ORDER BY table_name"); err != nil {
		errs = append(errs, err.Error())
	} else {
		for _, row := range rows {
			inv.tables = append(inv.tables, row["t"])
			if row["t"] == "edge" {
				inv.edgeCreated = row["c"]
			}
		}
	}
	if rows, err := eidRows(s, "SELECT column_name AS n, column_type AS t FROM information_schema.columns WHERE table_schema='reseedtest' AND table_name='edge' ORDER BY ordinal_position"); err != nil {
		errs = append(errs, err.Error())
	} else {
		for _, row := range rows {
			inv.edgeColumns = append(inv.edgeColumns, row["n"]+":"+row["t"])
		}
	}
	if n, err := eidCount(s, "SELECT COUNT(*) FROM "+edgeTable); err == nil {
		inv.edgeRows = n
	}
	inv.err = strings.Join(errs, "; ")
	return inv
}

// eidLeftoverAdvice is the actionable part of the refusal when the schema already exists. It describes what is
// there and says whether it has the shape of this test's fixture; the shape is not ownership, so the run never
// drops it.
func eidLeftoverAdvice(tables, edgeColumns []string, edgeRows int64, edgeCreated string) string {
	shape := len(tables) == 1 && tables[0] == "edge" && len(edgeColumns) == 2 && strings.HasPrefix(edgeColumns[0], "id:") && strings.HasPrefix(edgeColumns[1], "v:varchar(64)")
	desc := fmt.Sprintf("tables %v", tables)
	if len(tables) == 0 {
		desc = "no table"
	}
	if shape {
		desc = fmt.Sprintf("only the table edge (%s), %d row(s) read, created %s", strings.Join(edgeColumns, ", "), edgeRows, edgeCreated)
	}
	if shape {
		return desc + ": that is the shape of the fixture a run of this test creates (the shape does not establish that an earlier run of this test created it). " +
			"The run never drops a schema it did not create: its owner establishes where it came from, preserves it, drops it, and the run is repeated"
	}
	return desc + ": that is NOT the shape of the fixture of this test, it may belong to someone else. " +
		"The run never drops a schema it did not create: its owner decides"
}

// ---- the end

func (r *eidRun) removeCopies() {
	for _, path := range r.copies {
		if id, owned := r.copyIDs[path]; owned {
			current := func() *backupmgr.BackupMetadata { return r.cl.BackupMetaMap.Get(id) }
			unregister := func() error {
				m := current()
				if m == nil {
					return nil // discovery can already have unregistered it
				}
				if !m.Discovered || m.Dest != path || m.Source != r.m.URL {
					return fmt.Errorf("record %d no longer identifies the registered copy", id)
				}
				return r.cl.UnregisterBackup(id)
			}
			if err := eidUnregisterRetry(unregister, func() bool { return current() == nil }, cluster.ErrBackupDiscoveryRunning, time.Minute, 2*time.Second); err != nil {
				r.cleanup = append(r.cleanup, fmt.Sprintf("unregister %s: %s", path, err))
			}
		}
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			r.cleanup = append(r.cleanup, fmt.Sprintf("remove %s: %s", path, err))
		}
	}
	r.copies = nil
}

// terminalEstablished is what a teardown needs: no recorded ambiguity and a terminal restore outcome of ENDED or
// NOT_APPLICABLE. Any other outcome becomes the run's ambiguity, so that the run keeps its state and cannot pass.
func (r *eidRun) terminalEstablished() bool {
	if r.ambiguous != "" {
		return false
	}
	term := r.terminalRestore()
	if st := term["status"]; st == "ENDED" || st == "NOT_APPLICABLE" {
		return true
	}
	r.ambiguous = "the terminal restore outcome is " + term["status"] + ": " + term["detail"]
	r.logf(config.LvlErr, "AMBIGUOUS_RESTORE: %s: nothing is cleaned up", r.ambiguous)
	return false
}

// conclude ends every run once. When something that may still run is not shown to have ended
// (terminalEstablished) nothing is put back, removed or dropped: the state is the evidence.
func (r *eidRun) conclude() bool {
	if !r.terminalEstablished() {
		r.note("kept", map[string]any{"reason": r.ambiguous, "archive_attached_by_the_run": r.archiveOn, "copies": r.copies, "settings_kept_as_the_run_set_them": true})
		return false
	}
	r.requireOutcomes()
	r.settleArchive()
	if r.copiesMayBeRemoved() {
		r.removeCopies()
	}
	r.removeOwnBackups()
	r.restoreSettings()
	r.finish()
	return r.class() == "PASS"
}

// requireOutcomes fails a run that met no setup or assertion failure and still did not establish what both archive tests
// are for: the older archive-only backup restored (S4), the uncovered one refused (S5) and the covered control restored.
// A refusal by the baseline, or a scenario that did not run, is not a pass.
func (r *eidRun) requireOutcomes() {
	if len(r.setup) > 0 || len(r.failures) > 0 {
		return
	}
	for _, q := range []string{"S4", "S5", "S5_control"} {
		if r.outcomes[q] != "PASS" {
			r.failures = append(r.failures, fmt.Sprintf("required outcome %s is not established: %q", q, r.outcomes[q]))
		}
	}
}

// copiesMayBeRemoved is false when a restore of the run is not shown to have ended: it may still read a registered copy.
func (r *eidRun) copiesMayBeRemoved() bool {
	if len(r.copies) == 0 {
		return true
	}
	term := r.terminalRestore()
	if term["status"] != "UNRESOLVED" {
		return true
	}
	r.cleanup = append(r.cleanup, fmt.Sprintf("the registered copies %v were kept: the terminal restore outcome is UNRESOLVED (%s)", r.copies, term["detail"]))
	return false
}

// eidFixtureOps is what the end of a run does to the schema it created and how it looks at the result: the DROP on the
// primary and the count of the schemas named reseedtest on a member. The run uses eidRealFixtureOps. The named test
// testReseedExplicitBackupIDCleanupReport replaces one of them by a simulation it names, to reach a state (a DROP that
// fails, a member that cannot be read) that would be unsafe to cause for real; nothing else is replaced.
type eidFixtureOps struct {
	drop  func(s *cluster.ServerMonitor) error
	count func(s *cluster.ServerMonitor) (int64, error)
}

var eidRealFixtureOps = eidFixtureOps{
	drop: func(s *cluster.ServerMonitor) error { return eidExec(s, "DROP DATABASE IF EXISTS reseedtest") },
	count: func(s *cluster.ServerMonitor) (int64, error) {
		return eidCount(s, "SELECT COUNT(*) FROM information_schema.schemata WHERE schema_name='reseedtest'")
	},
}

// dropFixture drops the schema the run created when drop says so and observes the result: the number of schemas named
// reseedtest on the primary after the DROP, and on the replica (two minutes' wait when the replica is caught up, one
// look when it is not). lag is why the replica is not caught up, "" when it is. -1 is "could not be read".
func (r *eidRun) dropFixture(drop bool, why, lag string, ops eidFixtureOps) eidFixtureEnd {
	e := r.edgeRun
	end := eidFixtureEnd{Created: true, Drop: drop, Why: why, ReplicaLagWhy: lag, PrimaryLeft: -1, ReplicaLeft: -1}
	if !drop {
		return end
	}
	if err := ops.drop(e.m); err != nil {
		end.DropErr = err.Error()
	}
	if n, err := ops.count(e.m); err == nil {
		end.PrimaryLeft = n
	}
	if lag == "" {
		eidWait(2*time.Minute, func() bool {
			n, err := ops.count(e.r)
			if err == nil {
				end.ReplicaLeft = n
			}
			return err == nil && n == 0
		})
	} else if n, err := ops.count(e.r); err == nil {
		end.ReplicaLeft = n // one look, for the report: the replica was not caught up
	}
	return end
}

// finish drops the run's own schema (only when the run created it, and never while a restore of the run may
// still use it) and checks that the cluster ends as it was found: the same primary, the replica replicating and
// equal to it. The drop does not wait for, and is not skipped by, a replica that is behind or broken: the
// schema belongs to the run and stays on the primary otherwise (an earlier version left it there when
// its replica could not catch up); a replica that cannot apply the drop now applies it when it resumes, and
// that is reported as a topology condition, not hidden. What remains is always said (eidFixtureLeftover).
func (r *eidRun) finish() {
	e, cl := r.edgeRun, r.cl
	if r.schema {
		lag := e.waitCaughtUp()
		term := r.terminalRestore()
		drop, why := eidFixtureDecision(eidFixtureFacts{Created: r.schema, Ambiguous: r.ambiguous, Restore: term["status"], RestoreWhy: term["detail"]})
		// the content is preserved as evidence before anything is dropped, on both members
		r.note("fixture_before_drop", map[string]any{"primary": r.fixtureInventory(e.m).brief(), "replica": r.fixtureInventory(e.r).brief(), "replica_lag": lag, "drop": drop, "why": why})
		end := r.dropFixture(drop, why, lag, eidRealFixtureOps)
		cleanup, topology := eidFixtureLeftover(end, e.m.URL, e.r.URL)
		r.cleanup = append(r.cleanup, cleanup...)
		r.topology = append(r.topology, topology...)
		r.note("fixture_end", end)
	}
	if m := cl.GetMaster(); m == nil || m.URL != e.m.URL {
		r.topology = append(r.topology, "the primary is not the one the run found")
	}
	c, healthy := r.waitHealthy(3 * time.Minute)
	if !healthy {
		r.topology = append(r.topology, fmt.Sprintf("the replica's channel is not healthy: %+v", c))
	}
	var ids []int64
	for id := range cl.GetBackups() {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	r.note("final_conditions", map[string]any{"channel": c, "positions": r.positions(), "catalogue_ids": ids, "open_warnings": r.openWarnings(),
		"archive": eidArchiveSettingsOf(cl), "repo": r.repo, "repo_snapshots": func() int {
			if r.repo == "" {
				return 0
			}
			return eidCountDir(filepath.Join(r.repo, "snapshots"))
		}(), "binary_logs": r.binaryLogs(e.m)})
	// the records that were in the catalogue before the run: reported when they differ, not judged (the
	// product itself may mark an older record, e.g. replaced by a newer backup of its destination)
	var gone, changed []int64
	now := cl.GetBackups()
	for id, fp := range r.preRec {
		switch m := now[id]; {
		case m == nil:
			gone = append(gone, id)
		case eidRecordFingerprint(m) != fp:
			changed = append(changed, id)
		}
	}
	sort.Slice(gone, func(i, j int) bool { return gone[i] < gone[j] })
	sort.Slice(changed, func(i, j int) bool { return changed[i] < changed[j] })
	r.note("pre_run_records", map[string]any{"before": len(r.pre), "gone": gone, "changed": changed, "run_created": len(r.own)})
	r.archiveAccounting()
}

// ---- the terminal restore outcome (what an operator needs to resolve a run that was left in doubt)

// eidTerminalOutcome says whether the restores the run dispatched have ended, from what was observed and
// nothing else. It is pure so that it is tested: jobs are the requests the run made, active is what a read-only
// look at the members shows now ("" = nothing active shown, else what), unreadable is why that look could not
// be made ("" = it was), ambiguous is the run's own reason when a job's end was not shown.
//
//	NOT_APPLICABLE: no request was accepted and every refused one is shown to have changed nothing (the
//	  statement counters and the job record are as before the request);
//	ENDED: every accepted job ended by its job record and no member shows a restore active now;
//	UNRESOLVED: anything else. A timeout, a cleared flag or a healthy channel establishes nothing.
//
// ENDED is "by the flags and the job records only": no process of the restore was individually looked for by the
// test (a check of the processes and the processlists by the operator corroborates it, read only).
func eidTerminalOutcome(jobs []*eidJob, active, unreadable, ambiguous string) (status, detail string) {
	var parts, doubt []string
	accepted := 0
	for _, j := range jobs {
		switch {
		case j.Accepted && j.Result == eidCancelledResult:
			accepted++
			doubt = append(doubt, j.Label)
			parts = append(parts, fmt.Sprintf("%s (backup %d) cancelled, its restore's end was NOT shown", j.Label, j.ID))
		case j.Accepted && j.Ended:
			accepted++
			parts = append(parts, fmt.Sprintf("%s (backup %d) ended, job state %d", j.Label, j.ID, j.State))
		case j.Accepted:
			accepted++
			parts = append(parts, fmt.Sprintf("%s (backup %d) accepted, its end was NOT shown", j.Label, j.ID))
		case j.ReqErr != "" && j.Same && !j.NewJob:
			parts = append(parts, fmt.Sprintf("%s (backup %d) refused, nothing changed", j.Label, j.ID))
		default:
			accepted++
			doubt = append(doubt, j.Label)
			parts = append(parts, fmt.Sprintf("%s (backup %d) refused but a change cannot be excluded (counters unchanged %v, job record changed %v)", j.Label, j.ID, j.Same, j.NewJob))
		}
	}
	list := strings.Join(parts, "; ")
	if ambiguous != "" {
		return "UNRESOLVED", "the end of a dispatched restore is not shown (" + ambiguous + "): " + list
	}
	for _, j := range jobs {
		if j.Accepted && !j.Ended {
			return "UNRESOLVED", "a dispatched restore's end is not shown: " + list
		}
	}
	if len(doubt) > 0 {
		return "UNRESOLVED", "a request without a proven end or refusal-with-no-change: " + strings.Join(doubt, ", ") + ": " + list
	}
	if unreadable != "" {
		return "UNRESOLVED", "the members could not be read: " + unreadable + ": " + list
	}
	if active != "" {
		return "UNRESOLVED", "a restore is shown active: " + active + ": " + list
	}
	if accepted == 0 {
		if len(jobs) == 0 {
			return "NOT_APPLICABLE", "no restore was dispatched by the run"
		}
		return "NOT_APPLICABLE", "no restore was accepted and every refused request is shown to have changed nothing: " + list
	}
	return "ENDED", "by the flags and the job records only (processes not individually verified): " + list
}

// eidRestoreActive is the read-only look at every member: a reseeding state or a restore job that is not done.
// It returns what is active ("" none) and why the look could not be made ("" it could).
func (r *eidRun) eidRestoreActive() (active, unreadable string) {
	return restoreActiveIn(r.cl)
}

// restoreActiveIn is that look at the members of a cluster. It reads flags and job records only: no process of a restore is looked
// for, so a clear answer is "no restore is shown", not a proof that none runs.
func restoreActiveIn(cl *cluster.Cluster) (active, unreadable string) {
	if cl.IsInFailover() {
		return "a failover is in progress", ""
	}
	servers := cl.GetServers()
	if len(servers) == 0 {
		return "", "the cluster lists no server"
	}
	for _, s := range servers {
		if s == nil {
			return "", "a server object is missing: a restore on it cannot be excluded"
		}
		if s.HasAnyReseedingState() {
			return "a reseeding state is set on " + s.URL, ""
		}
		for _, t := range s.JobsGetEntries().Tasks {
			if oldMasterRestoreTask(t.Task) && t.Done == 0 {
				return fmt.Sprintf("a restore job (%s) is not done on %s", t.Task, s.URL), ""
			}
		}
	}
	return "", ""
}

// terminalRestore records the outcome, whatever stopped the run (also a setup that failed after a restore
// ended), and returns it for the RESULT line. It writes nothing to the cluster: it polls the flags and the job
// records until they have shown no restore three times in a row, or for a bounded time.
func (r *eidRun) terminalRestore() map[string]string {
	if r.terminal != nil {
		return r.terminal // observed once: the end of the run decides on it before the schema is dropped, the report repeats it
	}
	const observeCap = 2 * time.Minute
	start := time.Now()
	var active, unreadable string
	clear := 0
	for clear < 3 {
		active, unreadable = r.eidRestoreActive()
		if active == "" && unreadable == "" {
			clear++
		} else {
			clear = 0
		}
		if clear >= 3 || time.Since(start) >= observeCap {
			break
		}
		time.Sleep(time.Second)
	}
	if clear < 3 && active == "" && unreadable == "" {
		active = "not observed clear three times"
	}
	status, detail := eidTerminalOutcome(r.jobs, active, unreadable, r.ambiguous)
	out := map[string]string{"status": status, "detail": detail, "observed_for": time.Since(start).Round(time.Second).String()}
	r.note("terminal_restore_outcome", out)
	r.logf("TEST", "terminal restore outcome: %s: %s", status, detail)
	r.terminal = out
	return out
}

// eidUnregisterRetry repeats unregister while it fails with the refusal busy (a discovery or a registration of the
// backup folder runs), for at most within; a record shown gone is success, any other error is returned at once.
func eidUnregisterRetry(unregister func() error, gone func() bool, busy error, within, step time.Duration) error {
	deadline := time.Now().Add(within)
	for {
		err := unregister()
		if err == nil || gone() {
			return nil
		}
		if !errors.Is(err, busy) || time.Now().After(deadline) {
			return err
		}
		time.Sleep(step)
	}
}

// associate records in one note what ties a restore to its backup, for the report of a scenario: the chosen backup
// id and what the catalogue says of it (source, tool, recorded position, archive references), its Restic snapshot
// in the archive the run attached, how its verification ended, what the restored data shows, the job's own
// terminal result and the replication positions after. Every value is read, none inferred; a value that is not
// available is empty, and the note is written whatever the scenario's outcome, so a failure still has it.
func (r *eidRun) associate(scenario string, id int64, j *eidJob, verification string, data map[string]any) {
	cl := r.cl
	attached := cl.Conf.AttachedArchive()
	a := map[string]any{"format": r.format, "scenario": scenario, "backup_id": id, "archive": attached, "repo": r.repo,
		"verification": verification, "restored_data": data, "positions_after": r.positions()}
	if m := cl.GetBackups()[id]; m != nil {
		a["source"], a["role"], a["tool"], a["dest"] = m.Source, m.Role, m.BackupTool, m.Dest
		a["recorded_gtid"], a["original_removed"] = m.BinLogGtid, m.OriginalRemoved
		a["snapshot"] = strings.TrimSpace(m.ArchiveSnapshot(attached))
		refs := map[string]string{}
		for k, v := range m.ArchiveRefs {
			refs[k] = shortRef(v)
		}
		a["archive_refs"] = refs
	} else {
		a["catalogue_record"] = "absent"
	}
	if j != nil {
		a["job"] = map[string]any{"label": j.Label, "accepted": j.Accepted, "ended": j.Ended, "state": j.State, "result": j.Result,
			"start_unix": j.Start, "end_unix": j.End, "staged_backup_id": j.Payload["staged_backup_id"],
			"staged_backup_snapshot": j.Payload["staged_backup_snapshot"], "staged_backup_source": j.Payload["staged_backup_source"], "selected_backup_id": j.Payload["selected_backup_id"]}
	}
	r.note("association_"+r.format+"_"+scenario, a)
}

// archiveAccounting is the final account of the archives: every record of the catalogue with its archive references
// and whether its original is removed, the snapshots of the run's own repository, and the snapshot files of the
// cluster's configured repository before and after (the run never writes to it: a difference is reported).
// eidConfiguredRepoChanged is whether the cluster's configured repository holds another number of snapshot files than
// when the run started. A run that ended before it read the repository (oldRepo "") has nothing to compare: it reports no
// change instead of comparing a count it never took with -1.
func eidConfiguredRepoChanged(oldRepo string, before, after int) bool {
	return oldRepo != "" && after != before
}

func (r *eidRun) archiveAccounting() {
	cl := r.cl
	var recs []map[string]any
	ids := []int64{}
	for id := range cl.GetBackups() {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	for _, id := range ids {
		m := cl.GetBackups()[id]
		if m == nil {
			continue
		}
		refs := map[string]string{}
		for k, v := range m.ArchiveRefs {
			refs[k] = shortRef(v)
		}
		recs = append(recs, map[string]any{"id": id, "tool": m.BackupTool, "source": m.Source, "original_removed": m.OriginalRemoved, "refs": refs, "run_created": r.own[id], "before_the_run": r.pre[id]})
	}
	after := -1
	var readErr error
	if r.oldRepo != "" {
		after, readErr = eidRepoSnapshotCount(r.oldRepo)
	}
	runSnaps := 0
	if r.repo != "" {
		runSnaps = eidCountDir(filepath.Join(r.repo, "snapshots"))
	}
	r.note("archive_accounting", map[string]any{"records": recs, "run_repo": r.repo, "run_repo_snapshots": runSnaps,
		"configured_repo": r.oldRepo, "configured_repo_snapshots_before": r.oldRepoSnapshots, "configured_repo_snapshots_after": after,
		"configured_repo_unchanged": r.oldRepo != "" && readErr == nil && !eidConfiguredRepoChanged(r.oldRepo, r.oldRepoSnapshots, after)})
	if readErr != nil {
		r.cleanup = append(r.cleanup, fmt.Sprintf("the configured repository's snapshots could not be read after the run: %v", readErr))
	} else if eidConfiguredRepoChanged(r.oldRepo, r.oldRepoSnapshots, after) {
		r.cleanup = append(r.cleanup, fmt.Sprintf("the configured repository %s holds %d snapshot files, it held %d when the run started: the run never writes to it", r.oldRepo, after, r.oldRepoSnapshots))
	}
}
