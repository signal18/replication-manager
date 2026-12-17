// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

// srv_lostevents.go
// Analysis of the LOST EVENTS captured from a diverged old master after a
// failover (the delta between the election point and the old master's last
// position). The verdict decides the recovery path:
//   - flashback-able (pure row-DML): rewind the old master and rejoin clean;
//   - not flashback-able (DDL / statement events / empty capture): the gap
//     can only be closed by reseeding, or by forward-applying the delta on
//     the new master (idempotent) — an operator decision, informed by the
//     decoded statement listing this file also produces.
package cluster

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/go-mysql-org/go-mysql/replication"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/gtid"
	"github.com/signal18/replication-manager/utils/sqlmask"
	"github.com/signal18/replication-manager/utils/state"
)

// gtidTaggedLogEvent is GTID_TAGGED_LOG_EVENT, the GTID event of a MySQL transaction committed under
// a GTID tag: event type 42 in mysql-server (tag mysql-8.4.0, libs/mysql/binlog/event/binlog_event.h,
// Log_event_type; Log_event_type_helper::is_assigned_gtid_event there is GTID_LOG_EVENT (33) or this
// one). go-mysql v1.7.0 names the event types only up to XA_PREPARE_LOG_EVENT (38) and hands an
// unnamed one to the callback as a generic event whose header keeps the numeric type, so it is
// matched by number. A go-mysql that names it (GTID_TAGGED_LOG_EVENT, as v1.16.0 does) replaces this.
const gtidTaggedLogEvent replication.EventType = 42

// analyzeLostEvents parses the captured delta natively (the archive is
// PLAINTEXT — the server dump thread decrypts on capture) and classifies its
// content into the verdict fields of the crash record.
func (server *ServerMonitor) analyzeLostEvents(crash *Crash, archive string) {
	cluster := server.ClusterGroup
	crash.DeltaTransactions, crash.DeltaRowEvents, crash.DeltaDDL, crash.DeltaStatementDML = 0, 0, 0, 0
	crash.DeltaGTIDs = nil
	crash.DeltaAnalyzed = false
	crash.DeltaFlashable = false

	parser := replication.NewBinlogParser()
	err := parser.ParseFile(archive, 4, func(e *replication.BinlogEvent) error {
		switch e.Header.EventType {
		case replication.MARIADB_GTID_EVENT, replication.GTID_EVENT, gtidTaggedLogEvent:
			crash.DeltaTransactions++
			if g, ok := e.Event.(*replication.MariadbGTIDEvent); ok {
				crash.DeltaGTIDs = append(crash.DeltaGTIDs, gtid.Gtid{DomainID: uint64(g.GTID.DomainID), ServerID: uint64(g.GTID.ServerID), SeqNo: g.GTID.SequenceNumber})
			}
		case replication.WRITE_ROWS_EVENTv0, replication.WRITE_ROWS_EVENTv1, replication.WRITE_ROWS_EVENTv2,
			replication.UPDATE_ROWS_EVENTv0, replication.UPDATE_ROWS_EVENTv1, replication.UPDATE_ROWS_EVENTv2,
			replication.DELETE_ROWS_EVENTv0, replication.DELETE_ROWS_EVENTv1, replication.DELETE_ROWS_EVENTv2:
			crash.DeltaRowEvents++
		case replication.QUERY_EVENT:
			q, ok := e.Event.(*replication.QueryEvent)
			if !ok {
				return nil
			}
			query := strings.ToUpper(strings.TrimSpace(string(q.Query)))
			switch {
			case query == "BEGIN" || query == "COMMIT" || query == "ROLLBACK" ||
				strings.HasPrefix(query, "SAVEPOINT") || strings.HasPrefix(query, "RELEASE SAVEPOINT") ||
				strings.HasPrefix(query, "XA "):
				// transaction bookkeeping, not content
			case strings.HasPrefix(query, "CREATE") || strings.HasPrefix(query, "ALTER") ||
				strings.HasPrefix(query, "DROP") || strings.HasPrefix(query, "TRUNCATE") ||
				strings.HasPrefix(query, "RENAME") || strings.HasPrefix(query, "GRANT") ||
				strings.HasPrefix(query, "REVOKE") || strings.HasPrefix(query, "ANALYZE") ||
				strings.HasPrefix(query, "OPTIMIZE") || strings.HasPrefix(query, "REPAIR") ||
				strings.HasPrefix(query, "FLUSH"):
				crash.DeltaDDL++
			default:
				// a data-changing statement logged in STATEMENT format —
				// flashback cannot reverse it either
				crash.DeltaStatementDML++
			}
		}
		return nil
	})
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "Lost events analysis failed on %s: %s", archive, err)
		return
	}
	crash.DeltaAnalyzed = true
	// Flashback reverses row events ONLY: any DDL or statement-format DML makes
	// the delta non-reversible. NOTE this is REVERSIBILITY, not "good vs bad": an
	// EMPTY delta is NOT flashback-able either (nothing to reverse) but it is the
	// CLEANEST case — nothing diverged, so the rejoin is a plain re-slave on
	// current GTID. Do not read !DeltaFlashable as "manual repair"; gate that on
	// crash.Diverged() (content present). An empty delta => not diverged => clean.
	crash.DeltaFlashable = crash.DeltaRowEvents > 0 && crash.DeltaDDL == 0 && crash.DeltaStatementDML == 0
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO",
		"Lost events of %s analyzed: %d transactions, %d row events, %d DDL, %d statement-DML — flashback-able: %t",
		crash.URL, crash.DeltaTransactions, crash.DeltaRowEvents, crash.DeltaDDL, crash.DeltaStatementDML, crash.DeltaFlashable)
}

// decodeLostEvents renders the archived delta for human review next to the
// archive: <archive>.sql (what happened, decoded pseudo-SQL) and, when the
// delta is reversible and the utility is not established to lack --flashback, <archive>.flashback.sql
// (the exact undo mysqlbinlog --flashback would execute). Both are served by the
// lost-events API viewer.
func (server *ServerMonitor) decodeLostEvents(crash *Crash, archive string) {
	cluster := server.ClusterGroup
	// The archive was just written, possibly over the capture of an earlier rejoin of this crash, whose reverse
	// preview a re-armed record still carries: it is not the reverse preview of this archive, so the reference is
	// cleared and removal of the file is attempted, whether the reverse decode is then skipped, fails or is not
	// attempted. The temporary files that earlier decodes of this archive left behind go with it.
	fb := archive + ".flashback.sql"
	crash.DeltaFlashbackDecoded = ""
	if err := os.Remove(fb); err != nil && !os.IsNotExist(err) {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "Could not remove %s, the reverse preview of the capture this archive replaced: %s", fb, err)
	}
	server.removeFlashbackPreviewTemps(fb)
	if _, err := os.Stat(cluster.GetMysqlBinlogPath()); os.IsNotExist(err) {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "mysqlbinlog does not exist %s: cannot decode lost events", cluster.GetMysqlBinlogPath())
		return
	}
	out := archive + ".sql"
	if err := runBinlogDecode(cluster.GetMysqlBinlogPath(), []string{"--base64-output=decode-rows", "-vv", archive}, out); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "Could not decode lost events %s: %s", archive, err)
	} else {
		crash.DeltaDecoded = out
	}
	if !crash.DeltaFlashable {
		return
	}
	// the one utility of the probe and the decode
	binPath := cluster.GetMysqlBinlogPath()
	if binlogLacksFlashback(binPath, binlogHelpTimeout) {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Lost events %s: no flashback preview rendered, %s does not offer the --flashback option", archive, binPath)
		return
	}
	if err := publishFlashbackPreview(binPath, archive, fb); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "Could not render flashback of lost events %s: %s", archive, err)
	} else {
		crash.DeltaFlashbackDecoded = fb
	}
}

// errFlashbackPreviewEmpty: an exit status 0 and no output is not a reverse preview.
var errFlashbackPreviewEmpty = errors.New("the utility exited 0 and wrote nothing")

// publishFlashbackPreview renders the reverse preview into a unique temporary file next to outPath (runBinlogDecode,
// as it is) and publishes it as outPath only when the utility exited 0 and wrote something: a failed or empty
// decode is not published as a completed preview, and the temporary file is removed on the normal error paths
// (not guaranteed under every filesystem failure or process interruption: removeFlashbackPreviewTemps removes what
// is left at the next decode of the same archive). The temporary name ends in neither .sql nor .flashback.sql, so
// backfillDeltaFromArchiveDir does not take it for a preview.
func publishFlashbackPreview(binPath, archive, outPath string) error {
	tmp, err := os.CreateTemp(filepath.Dir(outPath), filepath.Base(outPath)+".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	tmp.Close()
	err = runBinlogDecode(binPath, []string{"--flashback", "-v", "--base64-output=decode-rows", archive}, name)
	if err == nil {
		var st os.FileInfo
		if st, err = os.Stat(name); err == nil && st.Size() == 0 {
			err = errFlashbackPreviewEmpty
		}
	}
	if err == nil {
		err = os.Rename(name, outPath)
	}
	if err != nil {
		os.Remove(name)
	}
	return err
}

// removeFlashbackPreviewTemps removes the temporary files that earlier decodes of this archive left next to outPath:
// publishFlashbackPreview names them <outPath>.tmp-<digits> (os.CreateTemp) and leaves one only when the process
// ends during the decode or its own removal fails. Without it the files of the interrupted attempts pile up next to
// an archive that is decoded again. Only regular files of exactly that name are removed: not another archive's
// temporary files, the previews, the archive, crash.json, a directory or a symlink. The caller is decodeLostEvents,
// reached only from rejoinMaster, whose per-server guard (rejoinInProgress) runs the decodes of one server one after
// the other in this process and runs the decode synchronously, so no decode of this archive is in flight here.
// That guard does not coordinate several repman processes that share the directory. A failure is logged and never
// fails the capture.
func (server *ServerMonitor) removeFlashbackPreviewTemps(outPath string) {
	cluster := server.ClusterGroup
	dir, prefix := filepath.Dir(outPath), filepath.Base(outPath)+".tmp-"
	entries, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "Could not list %s for the unpublished reverse previews of earlier decodes of %s: %s", dir, filepath.Base(outPath), err)
	}
	for _, e := range entries {
		rest, ok := strings.CutPrefix(e.Name(), prefix)
		if !ok || rest == "" || strings.Trim(rest, "0123456789") != "" || !e.Type().IsRegular() {
			continue
		}
		path := filepath.Join(dir, e.Name())
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "Could not remove %s, the unpublished reverse preview of an earlier decode of this archive: %s", path, err)
		}
	}
}

const (
	// binlogHelpTimeout bounds the "<utility> --help" probe: a hung utility must not hold the rejoin (the pattern of
	// myLoaderVersionTimeout), binlogHelpWaitDelay the wait for its output pipe, counted from the context being done
	// or the command's exit, whichever comes first (exec.Cmd.WaitDelay; myLoaderVersionWaitDelay), binlogHelpMax the
	// most of its output that is retained (the longest listing known is 21 KB).
	binlogHelpTimeout   = 5 * time.Second
	binlogHelpWaitDelay = 2 * time.Second
	binlogHelpMax       = 128 << 10
)

// binlogOptionLine matches the line a --help lists an option on: at the start of the line (after at most four
// blanks), alone or after its short form. The words of a description, the variables table (no dashes) and another
// option of the same start (--flashback-x) are not matches.
func binlogOptionLine(option string) *regexp.Regexp {
	return regexp.MustCompile(`(?m)^ {0,4}(?:-[A-Za-z?],[ \t]+)?--` + option + `(?:[ \t=\[\r]|$)`)
}

var (
	binlogHelpFlashback = binlogOptionLine("flashback")
	binlogHelpHelp      = binlogOptionLine("help")
	binlogHelpVersion   = binlogOptionLine("version")
)

// binlogLacksFlashback reports whether "<path> --help" shows that the utility has no --flashback option: the
// command succeeded in time (exit status 0) and printed a recognizable option listing, within binlogHelpMax of
// retained output, with its --help and --version option lines and no --flashback option line. That recognizes a
// listing; it does not prove that the listing is complete. Every other result (a timeout, a failure, an empty,
// unrecognised or oversized answer) preserves the existing reverse-decode attempt. The utility's own answer is
// read: its flavor, name and version do not tell (the embedded mysqlbinlog says "Ver 3.3" and offers --flashback).
func binlogLacksFlashback(path string, timeout time.Duration) bool {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	help := capBuffer{max: binlogHelpMax}
	cmd := exec.CommandContext(ctx, path, "--help")
	cmd.WaitDelay = binlogHelpWaitDelay
	cmd.Stdout = &help
	if err := cmd.Run(); err != nil {
		return false
	}
	text := help.String()
	return len(text) < binlogHelpMax && binlogHelpHelp.MatchString(text) && binlogHelpVersion.MatchString(text) && !binlogHelpFlashback.MatchString(text)
}

func runBinlogDecode(binPath string, args []string, outPath string) error {
	f, err := os.Create(outPath)
	if err != nil {
		return err
	}
	defer f.Close()
	cmd := exec.Command(binPath, args...)
	cmd.Stdout = f
	return cmd.Run()
}

// hasUnresolvedCrash reports whether a crash record points at a server that
// is still broken (diverged old master not yet rejoined). While true the
// crash records — and their FailoverIOGtid recovery anchor — must SURVIVE:
// purging them was how yesterday's divergence became unrecoverable.
func (cluster *Cluster) hasUnresolvedCrash() bool {
	for _, crash := range cluster.Crashes {
		if crash == nil {
			continue
		}
		// An operator-armed rejoin (a method was chosen, no result yet) is
		// unresolved by definition: it is a queued action, not a settled one.
		// Without this the DBs-up purge (cluster_topo.go) deletes the armed crash
		// before ProcessArmedRejoins can execute it, so the manual rejoin silently
		// never runs even though the API returned "armed" — the server need not be
		// SlaveErr/Failed (a StandAlone old master is a valid rejoin target).
		if crash.RejoinMethod != "" && crash.RejoinResult == "" {
			return true
		}
		srv := cluster.GetServerFromURL(crash.URL)
		if srv != nil && (srv.State == stateSlaveErr || srv.IsFailed()) {
			return true
		}
	}
	return false
}

// Diverged reports whether the captured delta actually contains lost content.
// An EMPTY delta is NOT diverged — nothing was lost, the rejoin is a clean
// re-slave. Only a diverged delta raises the flashback-ability question.
func (crash *Crash) Diverged() bool {
	return crash.DeltaRowEvents > 0 || crash.DeltaDDL > 0 || crash.DeltaStatementDML > 0
}

// assertLostEventsStates keeps the divergence verdict visible per tick while
// the diverged server exists: the operator learns in one glance whether the
// last divergence is flashback-able. An EMPTY (non-diverged) delta raises
// nothing — there is nothing lost to warn about.
func (cluster *Cluster) assertLostEventsStates() {
	for _, crash := range cluster.Crashes {
		if crash == nil || !crash.DeltaAnalyzed || !crash.Diverged() {
			continue
		}
		srv := cluster.GetServerFromURL(crash.URL)
		if srv == nil || (srv.State != stateSlaveErr && !srv.IsFailed()) {
			continue
		}
		if crash.DeltaFlashable {
			cluster.SetState("WARN0184", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0184"], crash.URL), ErrFrom: "REJOIN", ServerUrl: crash.URL})
		} else {
			cluster.SetState("WARN0185", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0185"], crash.URL), ErrFrom: "REJOIN", ServerUrl: crash.URL})
		}
	}
}

// reconcileDeferredRejoinReseeds records the outcome of a rejoin-armed reseed once
// it actually completes, and surfaces a generic in-flight progress state meanwhile.
//
// recordOrDeferRejoin defers finishRejoin for a reseed still in flight (it sets
// reseedFromRejoin) because EVERY reseed method — physical SST (ProcessReseedPhysical),
// direct mysqldump (RejoinDirectDump), and the off-tick logical restore
// (ProcessReseedLogical) — arms a DETACHED goroutine and returns before the restore
// finishes. The one signal they all share is clearing IsReseeding (SetInReseedBackup(""))
// on completion; none carries a uniform success/fail return. So the outcome is read
// from OBSERVED health, not from any arming call's return value.
//
//   - in flight (IsReseeding still set): raise a generic "rejoin reseed in progress,
//     started T" state (WARN0189) for methods WITHOUT byte instrumentation — the ones
//     that DO instrument bytes are already surfaced by assertReseedProgressStates.
//   - completed (IsReseeding cleared): record from observed health — a healthy slave of
//     the current master is success, otherwise failed. A node still establishing
//     replication right after the reseed self-corrects: assertRejoinResultStates
//     rewrites a stale "failed" to "recovered" once it becomes a healthy slave.
//
// Called per tick, before assertRejoinResultStates.
func (cluster *Cluster) reconcileDeferredRejoinReseeds() {
	for _, sv := range cluster.Servers {
		if sv == nil || !sv.reseedFromRejoin.Load() {
			continue
		}
		if sv.HasAnyReseedingState() {
			// Reseed still running — RejoinMaster stays held. Show generic progress
			// only when there is no byte progress (assertReseedProgressStates covers
			// the instrumented methods).
			if _, info := sv.reseedProgressLine(); info == nil {
				if startNanos := sv.rejoinReseedStart.Load(); startNanos > 0 {
					start := time.Unix(0, startNanos)
					generic := fmt.Sprintf("rejoin reseed in progress, started %s (%s)",
						start.Format("15:04:05"), time.Since(start).Round(time.Second))
					cluster.SetState("WARN0189", state.State{
						ErrType:   "WARNING",
						ErrKey:    "WARN0189",
						ErrDesc:   fmt.Sprintf(cluster.GetErrorList()["WARN0189"], sv.URL, generic, sv.IsReseeding),
						ErrFrom:   "REJOIN",
						ServerUrl: sv.URL,
					})
				}
			}
			continue
		}
		// Reseed completed (IsReseeding cleared) → record from observed health, unless
		// the reseed job itself reported a failure after the rejoin armed it (#1866: an
		// empty replica configured as a slave of its master looks healthy for a moment).
		result := RejoinResultFailed
		if failure := sv.ReseedFailedSince(sv.rejoinReseedStart.Load()); failure != "" {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr,
				"Rejoin of %s: the reseed reported a failure, outcome failed: %s", sv.URL, failure)
		} else if sv.IsSlave && !sv.IsFailed() && cluster.master != nil {
			if m, _ := cluster.GetMasterFromReplication(sv); m != nil && m.URL == cluster.master.URL {
				result = RejoinResultSuccess
			}
		}
		// finishRejoin first (→ rejoinAlreadyAttempted true), then clear the marker,
		// so RejoinMaster's one-shot has no open gap.
		cluster.finishRejoin(sv.URL, result)
		sv.reseedFromRejoin.Store(false)
		sv.rejoinReseedStart.Store(0)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
			"Rejoin of %s reseed completed → %s", sv.URL, result)
	}
}

// assertRejoinResultStates makes a FINISHED rejoin outcome visible per tick,
// read from durable history (finishRejoin moved the crash there). Only outcomes
// that need the operator are raised, and only while the server is not yet a
// healthy slave of its elected master (a later success / re-arm clears them).
func (cluster *Cluster) assertRejoinResultStates() {
	latest := map[string]*Crash{}
	for _, cr := range cluster.FailoverHistory {
		if cr == nil || cr.RejoinResult == "" {
			continue
		}
		if e, ok := latest[cr.URL]; !ok || cr.RejoinResultTs > e.RejoinResultTs {
			latest[cr.URL] = cr
		}
	}
	reconciled := false
	for url, cr := range latest {
		srv := cluster.GetServerFromURL(url)
		// Healthy means replicating (F5): a node whose link to the elected master is
		// defined but broken (IO thread stopped on error 1236 after a refused flashback
		// position) is a slave pointing at it, not a recovered one. GetMasterFromReplication
		// matches a stopped link by host, so it cannot tell on its own.
		if srv != nil && srv.IsSlave && !srv.IsFailed() && !srv.IsReplicationBroken() {
			if m, _ := cluster.GetMasterFromReplication(srv); m != nil && m.URL == cr.ElectedMasterURL {
				// Resolved: the node is a healthy slave of the elected master. If the
				// durable record still carries a FAILED verdict, the node recovered by
				// other means — manual start-slave, save+start, or a later attach the
				// one-shot guard blocked from re-stamping. Rewrite it to "recovered" so
				// history is truthful and the GUI stops blinking a stale failure.
				if isRejoinFailedResult(cr.RejoinResult) {
					cr.RejoinResult = RejoinResultRecovered
					cr.RejoinResultTs = time.Now().Unix()
					if cr.ArchiveDir != "" {
						cluster.ensureCrashArchive(cr)
					}
					reconciled = true
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Rejoin of %s reconciled to recovered: node is a healthy slave of the elected master", url)
				}
				continue // resolved: rejoined as slave of the elected master
			}
		}
		switch cr.RejoinResult {
		// restore-refused (#1979, #2579): an automatic restore refused on a node that holds data, a
		// remembered former primary above all. The node stays out of the cluster until an operator
		// reseeds, attaches or re-arms it, and with autoseed off no other state names it (WARN0237 is
		// raised only with autoseed on): WARN0186 keeps it visible until then.
		case RejoinResultNotFlashback, RejoinResultNoMethod, RejoinResultFailed, RejoinResultRestoreRefused:
			cluster.SetState("WARN0186", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0186"], url, cr.RejoinResult), ErrFrom: "REJOIN", ServerUrl: url})
		case RejoinResultPeerUnreached:
			cluster.SetState("WARN0187", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0187"], url), ErrFrom: "REJOIN", ServerUrl: url})
		}
	}
	if reconciled {
		// Rebuild history from disk so the reconciled "recovered" outcome is the one
		// served to the API/GUI (and re-deduped), mirroring finishRejoin.
		cluster.LoadFailoverHistory()
	}
}

// GetLatestCrashForServer returns the most recent crash record for the given
// server URL — the "last divergence" the lost-events viewer displays.
func (cluster *Cluster) GetLatestCrashForServer(url string) *Crash {
	var last *Crash
	for _, crash := range cluster.Crashes {
		if crash != nil && crash.URL == url {
			last = crash
		}
	}
	if last != nil {
		return last
	}
	// Fall back to the durable history (FailoverHistory / failover.*.json):
	// the volatile Crashes above is purged when the cluster heals, but the
	// explorer must still open a PAST crash's divergence.
	for _, crash := range cluster.FailoverHistory {
		if crash != nil && crash.URL == url {
			last = crash
		}
	}
	return last
}

// GetCrashForServerAt returns the crash for a server at a specific failover
// timestamp — how the explorer addresses a single historical divergence.
// Searches the durable history first, then the in-flight working set.
func (cluster *Cluster) GetCrashForServerAt(url string, ts int64) *Crash {
	for _, crash := range cluster.FailoverHistory {
		if crash != nil && crash.URL == url && crash.UnixTimestamp == ts {
			return crash
		}
	}
	for _, crash := range cluster.Crashes {
		if crash != nil && crash.URL == url && crash.UnixTimestamp == ts {
			return crash
		}
	}
	return nil
}

// LostEventsPage is one paginated chunk of a decoded lost-events file. The
// cursor is a BINARY POSITION in the file: the server seeks to Pos in O(1)
// (no rescan from the start — a divergence on a 100K-writes/s master decodes
// to gigabytes), returns complete lines up to the byte budget, and NextPos is
// the offset of the first byte not returned. Page forward by passing NextPos
// back; Size lets the viewer show progress and jump anywhere in the file.
type LostEventsPage struct {
	Pos     int64    `json:"pos"`
	NextPos int64    `json:"nextPos"`
	Size    int64    `json:"size"`
	EOF     bool     `json:"eof"`
	Lines   []string `json:"lines"`
}

// ReadLostEventsPage reads one page of a decoded lost-events file starting at
// byte offset pos, bounded by maxBytes, aligned to line boundaries. The lines served are
// masked (a lost CREATE USER carries its password, #2025); the offsets are the file's,
// and the file itself stays exact for the flashback.
func ReadLostEventsPage(path string, pos int64, maxBytes int64) (*LostEventsPage, error) {
	if maxBytes <= 0 || maxBytes > 4*1024*1024 {
		maxBytes = 256 * 1024
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	page := &LostEventsPage{Pos: pos, NextPos: pos, Size: st.Size()}
	if pos < 0 || pos >= st.Size() {
		page.EOF = true
		return page, nil
	}
	if _, err := f.Seek(pos, io.SeekStart); err != nil {
		return nil, err
	}
	buf := make([]byte, maxBytes)
	n, err := io.ReadFull(f, buf)
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		return nil, err
	}
	chunk := buf[:n]
	if pos+int64(n) < st.Size() {
		// align to the last complete line so the next page starts clean
		if cut := bytes.LastIndexByte(chunk, '\n'); cut >= 0 {
			chunk = chunk[:cut+1]
		}
	}
	page.NextPos = pos + int64(len(chunk))
	page.EOF = page.NextPos >= st.Size()
	sc := bufio.NewScanner(bytes.NewReader(chunk))
	sc.Buffer(make([]byte, 0, 1024*1024), 1024*1024)
	for sc.Scan() {
		page.Lines = append(page.Lines, sqlmask.Secrets(sc.Text()))
	}
	return page, sc.Err()
}
