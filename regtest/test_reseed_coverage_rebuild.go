// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package regtest

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/backupmgr"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/gtid"
)

const (
	rebuildFirstReason  = "first transaction the primary still holds"
	rebuildOwnReason    = "authored by the replica itself"
	rebuildBackupWait   = 60 * time.Second
	rebuildSwitchWait   = 60 * time.Second
	rebuildTopologyWait = 20 * time.Second
	rebuildLinkWait     = 8 * time.Second
	rebuildDataWait     = 12 * time.Second
	rebuildStartWait    = 30 * time.Second
	rebuildDumpWait     = 70 * time.Second
	rebuildReseedWait   = 180 * time.Second
	rebuildWarnWait     = 130 * time.Second
	rebuildUnknownWait  = 200 * time.Second
	rebuildSQLWait      = 5 * time.Second
)

// TestReseedCoverageAfterRebuild uses one disposable three-node MariaDB cluster (#2398).
// The original primary takes B1, then writes a transaction which is absent from its binary logs
// after a normal direct-dump rebuild. It is promoted again twice, without and then with an ordinary
// replicated transaction as the first retained event. A separate replica must refuse B1 in both
// cases, then reseed successfully from B2. Failures keep the fixture; only a pass drops the schema.
// Run only by name: /api/clusters/<cluster>/tests/actions/run/testReseedCoverageAfterRebuild
func (regtest *RegTest) TestReseedCoverageAfterRebuild(cl *cluster.Cluster, conf string, test *cluster.Test) bool {
	primary, replicas := cl.GetMaster(), cl.GetSlaves()
	switch {
	case !disposableClusterListed(os.Getenv(taggedRejoinDisposableEnv), cl.Name):
		test.SkipReason = "requires a declared-disposable cluster (" + taggedRejoinDisposableEnv + ")"
	case primary == nil || !primary.IsMariaDB():
		test.SkipReason = "requires a MariaDB primary"
	case !cl.IsDiscovered() || cl.GetTopology() != config.TopoMasterSlave || cl.GetTopologyTarget() != config.TopoMasterSlave:
		test.SkipReason = "requires discovered and target master-slave topology"
	case len(cl.GetServers()) != 3 || len(replicas) != 2 || replicas[0] == nil || replicas[1] == nil:
		test.SkipReason = "requires exactly one primary and two replicas"
	case !replicas[0].IsMariaDB() || !replicas[1].IsMariaDB():
		test.SkipReason = "requires two MariaDB replicas"
	case cl.Conf.BackupLogicalType != config.ConstBackupLogicalTypeMysqldump || cl.Conf.BackupLoadScript != "" || cl.Conf.MxsBinlogOn:
		test.SkipReason = "requires mysqldump, no backup load script and no maxscale-binlog"
	case cl.IsInFailover() || len(cl.GetCrashes()) != 0:
		test.SkipReason = "requires no failover in progress or pending crash record"
	}
	if test.SkipReason != "" {
		return false
	}
	r := &reseedCoverageRun{cl: cl, started: time.Now(), schema: fmt.Sprintf("rcov_rebuild_%d", time.Now().UnixNano())}
	defer r.report()
	return r.runAfterRebuild(primary, replicas[0], replicas[1])
}

func (r *reseedCoverageRun) runAfterRebuild(primary, source, target *cluster.ServerMonitor) bool {
	r.note("roles", map[string]string{"original_primary": primary.URL, "rebuild_source": source.URL, "reseed_destination": target.URL})
	if tick := r.cl.Conf.MonitoringTicker; tick < 1 || tick > 2 {
		return r.invalid("monitoring ticker must be 1 or 2 seconds for the bounded WARN0111 checks, got %d", tick)
	}
	if !r.preflight(primary, source) || !r.preflight(primary, target) || !r.rebuildCatalogue("initial", nil) {
		return false
	}
	for _, s := range []*cluster.ServerMonitor{primary, source, target} {
		domain, err := rcQuery(s, "SELECT @@GLOBAL.gtid_domain_id")
		if !r.rebuildPremise("fixture domain", err == nil && domain == "0", "%s domain=%q err=%v; the refusal helper checks the domain-0 applied position", s.URL, domain, err) {
			return false
		}
		if !r.rebuildPremise("no wait-for-backup cookie", !s.HasWaitLogicalBackupCookie(), "server=%s", s.URL) {
			return false
		}
	}

	r.quietSettings()
	if !r.createSchema(primary) {
		return false
	}
	if err := r.insertRows(primary, 1, 2); err != nil {
		return r.invalid("seed rows: %v", err)
	}
	b1, ok := r.rebuildBackup("B1", primary)
	if !ok || !r.rebuildCatalogue("before rebuild", b1) {
		return false
	}
	lost, ok := r.rebuildWriteGTID(primary, 3)
	if !ok || !r.rebuildRows("transaction T replicated", 3, primary, source, target) {
		return false
	}
	if _, ok := r.rebuildWarn("B1 eligible before rebuild", primary, nil, rebuildWarnWait); !ok {
		return false
	}
	for _, second := range []bool{false, true} {
		if !r.rebuildScenario(primary, source, target, b1, lost, second) {
			r.notRun = append(r.notRun, "new backup and qualifying reseed")
			return false
		}
	}
	if !r.rebuildPremise("destination not waiting for a backup before B2", !target.HasWaitLogicalBackupCookie(), "%s", target.URL) {
		return false
	}
	b2, ok := r.rebuildBackup("B2", primary)
	if !ok || !r.check("B2 is newer", b2.ID > b1.ID, "B1=%d B2=%d", b1.ID, b2.ID) {
		return false
	}
	if _, ok := r.rebuildWarn("B2 resolves WARN0111", primary, nil, rebuildWarnWait); !ok {
		return false
	}
	if !r.rebuildRestore(primary, source, target, b2) {
		return false
	}
	return r.rebuildFinish(primary, source, target)
}

func (r *reseedCoverageRun) rebuildPremise(label string, ok bool, format string, args ...any) bool {
	values := fmt.Sprintf(format, args...)
	if !ok {
		return r.invalid("PREMISE %s: %s", label, values)
	}
	r.logf("PREMISE %s: PASS (%s)", label, values)
	return true
}

// Product operations without a cancellable API are not retried, cancelled or followed by any
// cleanup on timeout. The buffered result allows the one operation to report its end even then.
func (r *reseedCoverageRun) rebuildOperation(label string, within time.Duration, op func(context.Context) error) bool {
	ctx, cancel := context.WithTimeout(context.Background(), within)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- op(ctx) }()
	select {
	case err := <-done:
		return r.rebuildPremise(label, err == nil, "err=%v", err)
	case <-ctx.Done():
		r.ambiguous = fmt.Sprintf("%s did not report its end in %s; nothing is cleaned up", label, within)
		r.errf("AMBIGUOUS_RESTORE: %s", r.ambiguous)
		return false
	}
}

func (r *reseedCoverageRun) rebuildBackup(label string, primary *cluster.ServerMonitor) (*artifact, bool) {
	started := time.Now().Unix()
	if !r.rebuildOperation("logical backup "+label, rebuildBackupWait, primary.JobBackupLogical) {
		return nil, false
	}
	return r.record(label, primary, started)
}

func (r *reseedCoverageRun) rebuildCatalogue(label string, want *artifact) bool {
	var ids []int64
	found := false
	for _, b := range r.cl.GetBackups() {
		if b.BackupMethod != backupmgr.BackupMethodLogical {
			continue
		}
		ids = append(ids, b.Id)
		found = found || (want != nil && b.Id == want.ID && b.Source == want.Source && b.Completed && b.BinLogGtid == want.GTID)
	}
	if want == nil {
		return r.rebuildPremise(label+" has no logical backups", len(ids) == 0, "catalogue=%v", ids)
	}
	return r.rebuildPremise(label+" has only the original logical backup", len(ids) == 1 && found, "catalogue=%v expected=%d position=%q", ids, want.ID, want.GTID)
}

// Let the monitor finish repopulating its replica list and see the running threads before the
// next switchover or cleanup. Report the topology from the same sample that ended the wait.
func (r *reseedCoverageRun) rebuildWaitTopology(master *cluster.ServerMonitor, replicas ...*cluster.ServerMonitor) (ready bool, current *cluster.ServerMonitor, count int, failover bool) {
	ready = waitFor(rebuildTopologyWait, func() bool {
		current, count, failover = r.cl.GetMaster(), len(r.cl.GetSlaves()), r.cl.IsInFailover()
		if current != master || count != 2 || failover {
			return false
		}
		for _, s := range replicas {
			if s.HasReplicationIssue() {
				return false
			}
		}
		return true
	})
	return
}

func (r *reseedCoverageRun) rebuildChannels(label string, master *cluster.ServerMonitor, replicas ...*cluster.ServerMonitor) bool {
	ready, current, count, failover := r.rebuildWaitTopology(master, replicas...)
	if !r.rebuildPremise(label+" topology", ready, "current=%s expected=%s replicas=%d failover=%t", rebuildURL(current), master.URL, count, failover) {
		return false
	}
	for _, s := range replicas {
		ch, healthy := r.waitChannel(s, master, rebuildLinkWait)
		if !r.rebuildPremise(label+" channel", healthy && ch.Name == s.ReplicationSourceName, "server=%s expected source=%s channel=%+v", s.URL, master.URL, ch) {
			return false
		}
	}
	return true
}

func rebuildURL(s *cluster.ServerMonitor) string {
	if s == nil {
		return "<none>"
	}
	return s.URL
}

func (r *reseedCoverageRun) rebuildSwitch(label string, master *cluster.ServerMonitor, replicas ...*cluster.ServerMonitor) bool {
	return r.rebuildOperation(label, rebuildSwitchWait, func(context.Context) error { return r.cl.Switchover(master.URL, true) }) &&
		r.rebuildChannels(label, master, replicas...)
}

// rebuildWaitJob waits for the same completion evidence as waitReseedEnd, with a shorter budget
// for the planned jobs. requestRefused still uses waitReseedEnd if an unsafe request is accepted.
func (r *reseedCoverageRun) rebuildWaitJob(s *cluster.ServerMonitor, task string, requested int64, within time.Duration) (payload string, ok bool) {
	var result, done int
	var end int64
	ended := waitFor(within, func() bool {
		t := s.JobResults.Get(task)
		if t == nil {
			return false
		}
		result, done, end, payload = t.State, t.Done, t.End, t.Payload
		return !s.HasAnyReseedingState() && done == 1 && end >= requested
	})
	if !ended {
		r.ambiguous = fmt.Sprintf("%s on %s did not establish its end in %s (state=%d done=%d end=%d requested=%d)", task, s.URL, within, result, done, end, requested)
		r.errf("AMBIGUOUS_RESTORE: %s; nothing is cleaned up", r.ambiguous)
		return "", false
	}
	if live, err := r.restoreInFlight(s); err != nil || len(live) > 0 {
		r.ambiguous = fmt.Sprintf("%s on %s reported its end but restore sessions are not known to be absent (count=%d err=%v)", task, s.URL, len(live), err)
		r.errf("AMBIGUOUS_RESTORE: %s; nothing is cleaned up", r.ambiguous)
		return "", false
	}
	return payload, r.check(task+" ended successfully", result == cluster.JobStateFinished || result == cluster.JobStateSuccess, "server=%s state=%d done=%d end=%d requested=%d", s.URL, result, done, end, requested)
}

func (r *reseedCoverageRun) rebuildScenario(primary, source, target *cluster.ServerMonitor, b1 *artifact, lost string, second bool) bool {
	label, rows, afterPromotion := "scenario 1", 3, 4
	if second {
		label, rows, afterPromotion = "scenario 2", 4, 6
	}
	if !r.rebuildSwitch(label+" temporary primary", source, primary, target) {
		return false
	}
	from := r.cl.GetBackupServer()
	if !r.rebuildPremise(label+" direct dump source", from == nil || from == source, "backup server=%s expected=%s (or no override)", rebuildURL(from), source.URL) {
		return false
	}
	requested := time.Now().Unix()
	if !r.rebuildOperation(label+" request direct dump", rebuildStartWait, func(context.Context) error { return primary.RejoinDirectDump() }) {
		return false
	}
	if _, ok := r.rebuildWaitJob(primary, "direct", requested, rebuildDumpWait); !ok ||
		!r.rebuildChannels(label+" after direct dump", source, primary) || !r.rebuildRows(label+" after direct dump", rows, source, primary, target) {
		return false
	}
	w := ""
	if second {
		var ok bool
		w, ok = r.rebuildWriteGTID(source, 5)
		if !ok || !r.rebuildRows(label+" ordinary transaction W replicated", 5, source, primary, target) {
			return false
		}
		where, ok := r.rebuildFind(label+" W before promotion", primary, w)
		if !ok || !r.rebuildPremise(label+" W logged before promotion", where[w] != "", "W=%q file=%q", w, where[w]) {
			return false
		}
	}
	if !r.rebuildSwitch(label+" original primary", primary, source, target) {
		return false
	}
	if err := r.insertRows(primary, afterPromotion, afterPromotion); err != nil {
		return r.invalid("%s post-promotion write: %v", label, err)
	}
	if !r.rebuildRows(label+" post-promotion row replicated", afterPromotion, primary, source, target) {
		return false
	}
	file, first, ok := r.rebuildHistory(label, primary, source, target, b1, lost, w)
	if !ok || !r.rebuildCatalogue(label, b1) {
		return false
	}
	variant, within := "what lies between cannot be shown", rebuildUnknownWait
	if second {
		variant, within = "was written by another server", rebuildWarnWait
	}
	matches := func(text string) bool { return rebuildSharedReason(text, b1.GTID, first, file, variant) }
	warning, ok := r.rebuildWarn(label, primary, matches, within)
	if !ok {
		return false
	}
	// Save both messages in the same line so the refusal can be attributed to shared coverage.
	before, err := r.rebuildSnapshot(target)
	if err != nil {
		return r.invalid("%s refusal snapshot: %v", label, err)
	}
	delete(r.evidence, "refusal_reason")
	refused := r.requestRefused(primary, target, "reseed"+config.ConstBackupLogicalTypeMysqldump, label, "old backup refused before changing the destination", rebuildFirstReason, true)
	reason, _ := r.evidence["refusal_reason"].(string)
	shared := r.check(label+" shared coverage caused the refusal", matches(warning) && matches(reason), "WARN0111=%q request=%q", warning, reason)
	if !refused || !shared || !r.passed() {
		return false
	}
	after, err := r.rebuildSnapshot(target)
	warned, destWarning := r.reseedRefusalOf(target)
	return r.check(label+" destination state unchanged", err == nil && before == after, "before=%+v after=%+v err=%v", before, after, err) &&
		r.check(label+" WARN0392 on the destination", warned && matches(destWarning), "server=%s WARN0392=%q", target.URL, destWarning)
}

func rebuildGTIDs(text string) (gtid.List, bool) {
	if strings.TrimSpace(text) == "" {
		return nil, true
	}
	var list gtid.List
	for _, part := range strings.Split(text, ",") {
		items := strings.Split(strings.TrimSpace(part), "-")
		if len(items) != 3 {
			return nil, false
		}
		d, e1 := strconv.ParseUint(items[0], 10, 32)
		s, e2 := strconv.ParseUint(items[1], 10, 32)
		n, e3 := strconv.ParseUint(items[2], 10, 64)
		if e1 != nil || e2 != nil || e3 != nil {
			return nil, false
		}
		list = append(list, gtid.Gtid{DomainID: d, ServerID: s, SeqNo: n})
	}
	return list, true
}

// rebuildLegacyCovers is a test-only oracle for the pre-correction shared check. It observes the
// real inputs; it does not run an unprotected reseed or depend on the implementation under test.
func rebuildLegacyCovers(backup, start, state string, known bool) bool {
	b, okB := rebuildGTIDs(backup)
	s, okS := rebuildGTIDs(start)
	h, okH := rebuildGTIDs(state)
	if !known || !okB || !okS || !okH || len(b) == 0 || len(h) == 0 {
		return false
	}
	ends := map[uint64]uint64{}
	for _, g := range b {
		ends[g.DomainID] = max(ends[g.DomainID], g.SeqNo)
		found := false
		for _, bound := range h {
			if bound.Identity() == g.Identity() {
				if bound.SeqNo < g.SeqNo {
					return false
				}
				found = true
			}
		}
		if !found {
			return false
		}
	}
	for _, g := range s {
		if ends[g.DomainID] < g.SeqNo {
			return false
		}
	}
	return true
}

func rebuildGTIDText(g gtid.Gtid) string {
	return fmt.Sprintf("%d-%d-%d", g.DomainID, g.ServerID, g.SeqNo)
}

func rebuildSharedReason(text, backup, first, file, variant string) bool {
	return strings.Contains(text, rebuildFirstReason) && strings.Contains(text, backup) && strings.Contains(text, first) &&
		strings.Contains(text, file) && strings.Contains(text, variant) && !strings.Contains(text, rebuildOwnReason) &&
		!strings.Contains(text, "replica's own server_id")
}

func (r *reseedCoverageRun) rebuildWriteGTID(s *cluster.ServerMonitor, row int) (string, bool) {
	before, e1 := rcQuery(s, "SELECT @@GLOBAL.gtid_binlog_pos")
	if e1 != nil {
		return "", r.invalid("before write on %s: %v", s.URL, e1)
	}
	if err := r.insertRows(s, row, row); err != nil {
		return "", r.invalid("write on %s: %v", s.URL, err)
	}
	after, e2 := rcQuery(s, "SELECT @@GLOBAL.gtid_binlog_pos")
	id, e3 := rcCount(s, "SELECT @@GLOBAL.server_id")
	last, ok := rebuildNewGTID(before, after, id)
	return last, r.rebuildPremise("observed GTID for fixture write", e2 == nil && e3 == nil && ok, "server=%s row=%d before=%q after=%q server_id=%d GTID=%q errors=%v/%v", s.URL, row, before, after, id, last, e2, e3)
}

func rebuildNewGTID(before, after string, serverID int64) (string, bool) {
	b, okB := rebuildGTIDs(before)
	a, okA := rebuildGTIDs(after)
	if !okB || !okA || serverID <= 0 {
		return "", false
	}
	old := map[uint64]gtid.Gtid{}
	for _, g := range b {
		old[g.DomainID] = g
	}
	changed := ""
	for _, g := range a {
		prev := old[g.DomainID]
		delete(old, g.DomainID)
		if prev == g {
			continue
		}
		if changed != "" || g.DomainID != 0 || g.ServerID != uint64(serverID) || g.SeqNo <= prev.SeqNo {
			return "", false
		}
		changed = rebuildGTIDText(g)
	}
	return changed, changed != "" && len(old) == 0
}

func (r *reseedCoverageRun) rebuildFind(label string, s *cluster.ServerMonitor, value string) (map[string]string, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), rebuildSQLWait)
	defer cancel()
	logs, _, err := dbhelper.ListBinaryLogs(ctx, s.Conn, s.DBVersion)
	if err != nil {
		return nil, r.invalid("%s binary log list on %s: %v", label, s.URL, err)
	}
	// The reused locator reads a whole file at a time. This test's tiny disposable fixture must
	// not turn the proof of absence into a scan of an arbitrarily large history.
	var size uint64
	for _, f := range logs {
		if f.Size > (4<<20)-size {
			return nil, r.invalid("%s binary log scan on %s would exceed 4 MiB (before %s: %d bytes; file: %d)", label, s.URL, f.Name, size, f.Size)
		}
		size += f.Size
	}
	if len(logs) > 8 {
		return nil, r.invalid("%s binary log scan on %s would exceed eight files (got %d)", label, s.URL, len(logs))
	}
	where, names, err := r.whereGtids(s, value)
	return where, r.rebuildPremise(label+" binary log observation", err == nil, "server=%s files=%v bytes=%d GTID=%q file=%q err=%v", s.URL, names, size, value, where[value], err)
}

func (r *reseedCoverageRun) rebuildHistory(label string, primary, source, target *cluster.ServerMonitor, b1 *artifact, lost, w string) (string, string, bool) {
	onPrimary, ok := r.rebuildFind(label+" T on rebuilt primary", primary, lost)
	if !ok {
		return "", "", false
	}
	onSource, ok := r.rebuildFind(label+" T on temporary primary", source, lost)
	if !ok || !r.rebuildPremise(label+" historical transaction unavailable on the rebuilt primary", onPrimary[lost] == "" && onSource[lost] != "", "T=%q rebuilt=%q source=%q", lost, onPrimary[lost], onSource[lost]) {
		return "", "", false
	}
	ctx, cancel := context.WithTimeout(context.Background(), rebuildSQLWait)
	defer cancel()
	logs, _, err := dbhelper.ListBinaryLogs(ctx, primary.Conn, primary.DBVersion)
	if err != nil || len(logs) == 0 {
		return "", "", r.invalid("%s oldest log: %v %v", label, logs, err)
	}
	file := logs[0].Name
	start, known, _, err := dbhelper.BinlogGtidPosChecked(ctx, primary.Conn, primary.DBVersion, file)
	if !r.rebuildPremise(label+" oldest GTID list empty, not NULL", err == nil && known && start == "", "file=%s list=%q known=%t err=%v", file, start, known, err) {
		return "", "", false
	}
	state, _, err := dbhelper.GtidBinlogStateContext(ctx, primary.Conn, primary.DBVersion)
	if !r.rebuildPremise(label+" original shared check would accept B1", err == nil && rebuildLegacyCovers(b1.GTID, start, state, known), "backup=%q list=%q state=%q err=%v", b1.GTID, start, state, err) {
		return "", "", false
	}
	targetID, _, err := dbhelper.ServerIDContext(ctx, target.Conn)
	gtids, valid := rebuildGTIDs(state)
	own := false
	for _, g := range gtids {
		own = own || g.ServerID == uint64(targetID)
	}
	if !r.rebuildPremise(label+" destination did not author retained events", err == nil && valid && !own, "destination=%s server_id=%d state=%q err=%v", target.URL, targetID, state, err) {
		return "", "", false
	}
	first, _, e1 := dbhelper.FirstBinlogGTIDs(ctx, primary.Conn, primary.DBVersion, file, 10)
	primaryID, _, e2 := dbhelper.ServerIDContext(ctx, primary.Conn)
	backup, _ := rebuildGTIDs(b1.GTID)
	var text string
	matches := false
	if len(first) > 0 {
		g := first[0]
		text = rebuildGTIDText(g)
		matches = g.DomainID == 0 && ((w == "" && g.ServerID == uint64(primaryID)) || (w != "" && text == w && g.ServerID != uint64(primaryID)))
		var seq uint64
		for _, b := range backup {
			if b.DomainID == g.DomainID && b.ServerID == uint64(primaryID) {
				seq = max(seq, b.SeqNo)
			}
		}
		matches = matches && seq != 0 && g.SeqNo > seq
	}
	return file, text, r.rebuildPremise(label+" first retained transaction", e1 == nil && e2 == nil && matches, "file=%s first=%q W=%q original server_id=%d backup=%q errors=%v/%v", file, text, w, primaryID, b1.GTID, e1, e2)
}

func (r *reseedCoverageRun) rebuildWarning() string {
	for _, s := range r.cl.StateMachine.GetLastTickStates() {
		if s.ErrKey == "WARN0111" {
			return s.ErrDesc
		}
	}
	return ""
}

func (r *reseedCoverageRun) rebuildWarn(label string, primary *cluster.ServerMonitor, match func(string) bool, within time.Duration) (string, bool) {
	sm := r.cl.StateMachine
	from := sm.GetHeartbeats()
	var text string
	observed := waitFor(within, func() bool {
		text = r.rebuildWarning()
		if r.cl.GetMaster() != primary || r.cl.IsInFailover() {
			return false
		}
		if match == nil {
			// One complete evaluation opportunity after the backup, including publication of its tick.
			return sm.GetHeartbeats() >= from+31 && text == ""
		}
		return match(text)
	})
	expect := "open"
	if match == nil {
		expect = "closed"
	}
	return text, r.check(label+" WARN0111 "+expect, observed, "primary=%s heartbeats=%d..%d limit=%s WARN0111=%q", primary.URL, from, sm.GetHeartbeats(), within, text)
}

func (r *reseedCoverageRun) rebuildRows(label string, n int, servers ...*cluster.ServerMonitor) bool {
	ctx, cancel := context.WithTimeout(context.Background(), rebuildDataWait)
	defer cancel()
	var want []string
	for i := 1; i <= n; i++ {
		want = append(want, strconv.Itoa(i))
	}
	expected := strings.Join(want, ",")
	got := make(map[string]string, len(servers))
	ok := waitFor(rebuildDataWait, func() bool {
		equal := true
		for _, s := range servers {
			var rows string
			err := s.Conn.QueryRowContext(ctx, "SELECT COALESCE(GROUP_CONCAT(id ORDER BY id), '') FROM "+r.schema+".t").Scan(&rows)
			if err != nil {
				got[s.URL] = err.Error()
			} else {
				got[s.URL] = rows
			}
			equal = equal && err == nil && rows == expected
		}
		return equal
	})
	return r.check(label, ok, "expected=%q rows=%v", expected, got)
}

type rebuildSnapshot struct {
	Channel              channel
	GTID, Rows, Checksum string
}

func (r *reseedCoverageRun) rebuildChecksum(s *cluster.ServerMonitor) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), rebuildSQLWait)
	defer cancel()
	var table string
	var checksum uint64 // NULL (no table/checksum) must not compare equal
	err := s.Conn.QueryRowContext(ctx, "CHECKSUM TABLE "+r.schema+".t").Scan(&table, &checksum)
	return strconv.FormatUint(checksum, 10), err
}

func (r *reseedCoverageRun) rebuildSnapshot(s *cluster.ServerMonitor) (rebuildSnapshot, error) {
	ch, e1 := r.channel(s)
	pos, e2 := rcQuery(s, "SELECT @@GLOBAL.gtid_slave_pos")
	rows, e3 := rcQuery(s, "SELECT COALESCE(GROUP_CONCAT(id ORDER BY id), '') FROM "+r.schema+".t")
	sum, e4 := r.rebuildChecksum(s)
	if e1 != nil || e2 != nil || e3 != nil || e4 != nil || pos == "" {
		return rebuildSnapshot{}, fmt.Errorf("channel=%v position=%q/%v rows=%v checksum=%v", e1, pos, e2, e3, e4)
	}
	return rebuildSnapshot{ch, pos, rows, sum}, nil
}

func (r *reseedCoverageRun) rebuildRestore(primary, source, target *cluster.ServerMonitor, b2 *artifact) bool {
	if !r.rebuildPremise("no automatic reseed before explicit request", !target.HasAnyReseedingState() && !target.HasWaitLogicalBackupCookie(), "server=%s", target.URL) {
		return false
	}
	requested := time.Now().Unix()
	if !r.rebuildOperation("explicit default reseed request", rebuildStartWait, func(ctx context.Context) error { return target.JobReseedLogicalBackup(ctx, "default") }) {
		return false
	}
	payload, ok := r.rebuildWaitJob(target, "reseed"+config.ConstBackupLogicalTypeMysqldump, requested, rebuildReseedWait)
	if !ok {
		return false
	}
	var selection map[string]json.RawMessage
	err := json.Unmarshal([]byte(payload), &selection)
	var id, origin string
	_ = json.Unmarshal(selection["selected_backup_id"], &id)
	_ = json.Unmarshal(selection["selected_backup_source"], &origin)
	if !r.check("default reseed selected B2", err == nil && id == strconv.FormatInt(b2.ID, 10) && origin == b2.Source, "selected id=%q source=%q want id=%d source=%q decoded=%t", id, origin, b2.ID, b2.Source, err == nil) ||
		!r.rebuildRows("post-reseed rows equal", 6, primary, source, target) {
		return false
	}
	x, e1 := r.rebuildChecksum(primary)
	y, e2 := r.rebuildChecksum(source)
	z, e3 := r.rebuildChecksum(target)
	if !r.check("post-reseed checksums equal", e1 == nil && e2 == nil && e3 == nil && x == y && y == z, "checksums=%s/%s/%s errors=%v/%v/%v", x, y, z, e1, e2, e3) {
		return false
	}
	if err := r.insertRows(primary, 7, 7); err != nil {
		return r.invalid("post-reseed write: %v", err)
	}
	return r.rebuildRows("post-reseed new row replicated", 7, primary, source, target) && r.rebuildChannels("post-reseed healthy threads", primary, source, target)
}

func (r *reseedCoverageRun) rebuildFinish(primary, source, target *cluster.ServerMonitor) bool {
	if ready, current, count, failover := r.rebuildWaitTopology(primary, source, target); !ready {
		r.topology = append(r.topology, "fixture did not return to its original primary and two replicas")
		r.errf("TOPOLOGY_FAILED: primary=%s expected=%s failover=%t replicas=%d", rebuildURL(current), primary.URL, failover, count)
		return false
	}
	if !r.schemaOwned {
		return r.invalid("refusing to drop schema %s without ownership", r.schema)
	}
	if err := rcExec(primary, "DROP DATABASE "+r.schema); err != nil {
		r.cleanup = append(r.cleanup, fmt.Sprintf("drop of %s: %v", r.schema, err))
		r.errf("CLEANUP_FAILED: %s", r.cleanup[len(r.cleanup)-1])
		return false
	}
	r.logf("CHECK own schema dropped on %s: PASS (%s)", primary.URL, r.schema)
	for _, s := range []*cluster.ServerMonitor{source, target} {
		ch, ok := r.waitChannel(s, primary, rebuildLinkWait)
		if !ok || ch.Name != s.ReplicationSourceName {
			r.topology = append(r.topology, fmt.Sprintf("%s not replicating from %s: %+v", s.URL, primary.URL, ch))
			r.errf("TOPOLOGY_FAILED: %s", r.topology[len(r.topology)-1])
		} else {
			r.logf("CHECK final channel on %s: PASS (%+v)", s.URL, ch)
		}
	}
	return r.passed()
}
