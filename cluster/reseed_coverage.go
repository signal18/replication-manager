// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/backupmgr"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/gtid"
	"github.com/signal18/replication-manager/utils/state"
)

// A reseed restores a backup into a replica, then points the replica at the primary at the
// backup's position. A backup the primary can no longer serve (its binary logs start after
// the backup, or the backup is not on the primary's history) restores fine and then stops
// the replica for good: error 1236 (#2398). The default reseed therefore picks, among the
// catalogued backups, the newest one the CURRENT primary can still serve, checks it before
// it stops or restores anything, and refuses (WARN0392) when none can. WARN0111 says the
// same thing about the cluster: it is open while no logical backup can seed a replica of the
// primary.
//
// What is checked is that the primary's binary logs still hold the backup's position, not
// that the restore or the replication will succeed: the answer is a go/no-go on retention
// only. When it cannot be read, the verdict is unknown and nothing is taken for covered.

type coverageVerdict int

const (
	coverageCovered    coverageVerdict = iota // the primary can serve the backup's position
	coverageNotCovered                        // it cannot: purged, ahead of the primary, or another history
	coverageUnknown                           // the position or the primary's binary logs could not be read
)

func (v coverageVerdict) String() string {
	switch v {
	case coverageCovered:
		return "covered"
	case coverageNotCovered:
		return "not covered"
	}
	return "unknown"
}

// reseedCoverage is the verdict on one backup and why.
type reseedCoverage struct {
	Verdict coverageVerdict
	Reason  string
	// TargetSpecific: the verdict is not covered or unknown because of the own-server_id rule, which
	// judges the replica a request names. The cluster-level WARN0111 does not evaluate that rule, so
	// what it finds servable does not make the request for that replica pass.
	TargetSpecific bool
}

func covered() reseedCoverage { return reseedCoverage{Verdict: coverageCovered} }
func notCovered(format string, a ...any) reseedCoverage {
	return reseedCoverage{Verdict: coverageNotCovered, Reason: fmt.Sprintf(format, a...)}
}
func unknownCoverage(format string, a ...any) reseedCoverage {
	return reseedCoverage{Verdict: coverageUnknown, Reason: fmt.Sprintf(format, a...)}
}

// mariaGTID is one domain-server_id-sequence of a MariaDB GTID position.
type mariaGTID struct {
	domain string
	server string
	seq    uint64
}

// parseMariaGTIDList reads a MariaDB GTID list (domain-server-seq, comma separated). "" is
// the empty list. Any entry that is not three numbers is an error: a position that cannot be
// read is not a position that is covered.
func parseMariaGTIDList(s string) ([]mariaGTID, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, nil
	}
	var out []mariaGTID
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		f := strings.Split(part, "-")
		if len(f) != 3 {
			return nil, fmt.Errorf("malformed GTID %q", part)
		}
		for _, n := range f[:2] {
			if _, err := strconv.ParseUint(n, 10, 32); err != nil {
				return nil, fmt.Errorf("malformed GTID %q", part)
			}
		}
		seq, err := strconv.ParseUint(f[2], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("malformed GTID %q", part)
		}
		out = append(out, mariaGTID{domain: f[0], server: f[1], seq: seq})
	}
	return out, nil
}

// mariadbReseedCoverage tells whether a MariaDB primary can serve a replica whose
// gtid_slave_pos is backup (its own GTID position as the backup tool recorded it):
//
//   - lower bound: the oldest binary log starts at oldestStart (BINLOG_GTID_POS of its first
//     event, oldestKnown false when the server answered NULL); the backup must be at or past
//     it in each of its domains, else what lies between is purged;
//   - upper bound and history: binlogState is the primary's gtid_binlog_state, the last
//     sequence of each domain and server_id pair its binary logs hold (a superset of
//     gtid_binlog_pos); the server refuses a replica whose position pair is not in it, or
//     ahead of it, as diverged (error 1236).
//
// Source-read in MariaDB 11.8 (sql/sql_repl.cc: contains_all_slave_gtid,
// check_slave_start_position); compared with a live server only by the regtest.
func mariadbReseedCoverage(backup, oldestStart string, oldestKnown bool, binlogState string) reseedCoverage {
	want, err := parseMariaGTIDList(backup)
	if err != nil {
		return unknownCoverage("the backup's GTID position %q is not readable (%v)", backup, err)
	}
	if len(want) == 0 {
		return unknownCoverage("the backup has no GTID position")
	}
	if !oldestKnown {
		return unknownCoverage("the GTID position of the primary's oldest binary log could not be read")
	}
	start, err := parseMariaGTIDList(oldestStart)
	if err != nil {
		return unknownCoverage("the GTID position of the primary's oldest binary log %q is not readable (%v)", oldestStart, err)
	}
	have := map[string]uint64{}
	for _, g := range want {
		if g.seq > have[g.domain] {
			have[g.domain] = g.seq
		}
	}
	for _, s := range start {
		if have[s.domain] < s.seq {
			return notCovered("the primary's oldest binary log starts at %s, past the backup's %s in domain %s: purged in between", oldestStart, backup, s.domain)
		}
	}
	st, err := parseMariaGTIDList(binlogState)
	if err != nil {
		return unknownCoverage("the primary's GTID binary log state %q is not readable (%v)", binlogState, err)
	}
	if len(st) == 0 {
		return unknownCoverage("the primary's GTID binary log state is empty")
	}
	for _, g := range want {
		inDomain, found := false, false
		for _, s := range st {
			if s.domain != g.domain {
				continue
			}
			inDomain = true
			if s.server != g.server {
				continue
			}
			found = true
			if s.seq < g.seq {
				return notCovered("the backup's %s-%s-%d is ahead of the primary, whose binary logs end at %s-%s-%d", g.domain, g.server, g.seq, s.domain, s.server, s.seq)
			}
		}
		if !inDomain {
			return unknownCoverage("domain %s of the backup's position is not in the primary's binary log state", g.domain)
		}
		if !found {
			return notCovered("the primary's binary logs hold no event of server_id %s in domain %s: the backup is not on its history", g.server, g.domain)
		}
	}
	return covered()
}

// mariadbMissingStartCoverage supplements a covered verdict only for backup domains the oldest
// log's list does not name. A reset can leave an empty list even though older transactions are
// unavailable. mariadbReseedCoverage already validated all three GTID lists.
func mariadbMissingStartCoverage(p reseedMasterProbe, backup, oldestStart, binlogState string) reseedCoverage {
	want, _ := parseMariaGTIDList(backup)
	start, _ := parseMariaGTIDList(oldestStart)
	missing := make(map[string]mariaGTID)
	for _, g := range want {
		if cur, ok := missing[g.domain]; !ok || g.seq > cur.seq {
			missing[g.domain] = g
		}
	}
	for _, g := range start {
		delete(missing, g.domain)
	}
	if len(missing) == 0 {
		return covered()
	}
	st, _ := parseMariaGTIDList(binlogState)
	limit := 10
	for _, g := range st[1:] {
		if g.domain != st[0].domain {
			limit = 60
			break
		}
	}
	files, err := p.binlogFiles()
	if err != nil {
		return unknownCoverage("the primary's binary logs could not be listed: %v", err)
	}
	// Remember the first unknown, but keep evaluating other domains: a confirmed refusal wins.
	var unknown reseedCoverage
	for i, f := range files[:min(len(files), 3)] {
		if i != 0 {
			pos, known, err := p.oldestStart(f.Name)
			if err != nil {
				return unknownCoverage("the GTID position of %s could not be read on the primary: %v", f.Name, err)
			}
			boundary, err := parseMariaGTIDList(pos)
			if !known || err != nil {
				return unknownCoverage("the GTID list of %s could not be read on the primary", f.Name)
			}
			// Compare the highest sequence per domain before dropping the domains this list names.
			for _, g := range boundary {
				if b, ok := missing[g.domain]; ok && b.seq < g.seq && unknown.Verdict != coverageUnknown {
					unknown = unknownCoverage("the backup's %s-%s-%d does not reach the GTID list of %s (%s)", b.domain, b.server, b.seq, f.Name, pos)
				}
			}
			for _, g := range boundary {
				delete(missing, g.domain)
			}
		}
		if len(missing) == 0 {
			break
		}
		first, err := p.firstBinlogGTIDs(f.Name, limit)
		if err != nil {
			return unknownCoverage("the first transactions of %s could not be read on the primary: %v", f.Name, err)
		}
		for _, g := range first {
			domain := strconv.FormatUint(g.DomainID, 10)
			b, ok := missing[domain]
			if !ok {
				continue
			}
			delete(missing, domain)
			same := b.server == strconv.FormatUint(g.ServerID, 10)
			switch {
			case same && g.SeqNo <= b.seq, !same && g.SeqNo < b.seq:
				continue
			case !same && g.SeqNo > b.seq:
				return notCovered("the first transaction the primary still holds in this domain, %d-%d-%d in %s, was written by another server after the backup's %s-%s-%d: a replica starting at the backup would not receive it", g.DomainID, g.ServerID, g.SeqNo, f.Name, b.domain, b.server, b.seq)
			case unknown.Verdict != coverageUnknown:
				unknown = unknownCoverage("the backup's %s-%s-%d does not establish coverage at the first transaction the primary still holds in this domain, %d-%d-%d in %s: what lies between cannot be shown", b.domain, b.server, b.seq, g.DomainID, g.ServerID, g.SeqNo, f.Name)
			}
		}
		if len(missing) == 0 {
			break
		}
	}
	if unknown.Verdict == coverageUnknown {
		return unknown
	}
	if len(missing) != 0 {
		return unknownCoverage("no retained GTID evidence for %d backup domain(s) in the bounded reading of the primary's oldest binary logs", len(missing))
	}
	return covered()
}

// reseedTarget is the replica a backup would be restored to, as far as the own-server_id rule needs it.
//
// A MariaDB replica's IO thread does not queue an event that carries its own server_id (sql/slave.cc,
// queue_event, MariaDB 11.8: unless replicate_same_server_id, which the server refuses together with
// log_slave_updates, or the semisync-and-strict-mode do_accept_own_server_id). The primary's binary
// logs after a backup's position can therefore hold transactions the target itself authored (it was
// the primary before) that the target never receives back: restoring the backup loses them, the
// threads stay healthy and gtid_slave_pos moves past them (#2398, observed by the named regtest).
type reseedTarget struct {
	// Applies: the rule is evaluated (a request for this replica, MariaDB GTID). False for the
	// cluster-level WARN0111, which asks whether some backup can seed a replica of the primary, not
	// the replica a request names, and for the flavors the rule was not examined on (MySQL, Percona).
	Applies  bool
	ServerID uint32 // the live @@server_id of the target, when Known
	Known    bool
	Why      string // why it is not known
}

// readReseedTargetServerID reads the target's own server_id through its connection, under the
// probe's budget; the tests replace it.
var readReseedTargetServerID = func(target *ServerMonitor) (uint32, error) {
	if target == nil || target.Conn == nil || target.DBVersion == nil {
		return 0, errors.New("no connection to the replica")
	}
	ctx, cancel := context.WithTimeout(context.Background(), reseedCoverageBudget)
	defer cancel()
	id, query, err := dbhelper.ServerIDContext(ctx, target.Conn)
	target.ClusterGroup.LogSQL(query, err, target.URL, "Reseed", config.LvlDbg, "Reseed coverage could not read the server_id of %s: %s", target.URL, err)
	return id, err
}

// reseedTargetFor is the identity the own-server_id rule uses for a request for target: its live
// server_id, read now (never the monitor's cached value, a placeholder until the first refresh), once
// per evaluation. The rule applies to a MariaDB replica pointed by GTID; any other target is not judged
// by it.
func (cluster *Cluster) reseedTargetFor(target *ServerMonitor) reseedTarget {
	if target == nil || target.DBVersion == nil {
		return reseedTarget{Applies: true, Why: "no replica to read the server_id of"}
	}
	if hasMySQLGTID, mariaGTID := reseedPositionFlags(target); hasMySQLGTID || !mariaGTID {
		return reseedTarget{}
	}
	id, err := readReseedTargetServerID(target)
	if err != nil {
		return reseedTarget{Applies: true, Why: err.Error()}
	}
	return reseedTarget{Applies: true, ServerID: id, Known: true}
}

// mariadbOwnEventsCoverage tells whether restoring a backup at position backup to the replica target
// leaves no transaction of the replica's own out of its reach. binlogState is the primary's
// gtid_binlog_state: the last sequence of each (domain, server_id) pair its binary logs hold.
//
// For each domain in which the primary's state holds an entry of the target's own server_id with
// sequence S, the backup's position in that domain must be at or past S, else the transactions the
// target authored after the backup are sent and discarded. Within a domain the primary allocates a
// sequence number from one counter, which a replicated GTID raises (sql/rpl_gtid.cc,
// rpl_binlog_state::update_with_next_gtid and update), so sequence numbers rise along the binary log
// across servers: "after the backup in the log" is "above its sequence". That ordering is what the
// check relies on; an out-of-order sequence (gtid_seq_no set by hand, gtid_strict_mode off and a
// second writer in the domain) can break it and cannot be told from the state.
//
// Refused as not covered when an own transaction lies after the backup; unknown when it cannot be
// told: the target's server_id is not known, the target authored in a domain the backup's position
// does not mention (whether the backup holds them cannot be told), or a position is unreadable. A
// pass says only that no such transaction is known to be lost: it is not proof that the backup holds
// the data, which is the backup's own position, taken as recorded.
func mariadbOwnEventsCoverage(backup, binlogState string, target reseedTarget) reseedCoverage {
	if !target.Applies {
		return covered()
	}
	if !target.Known || target.ServerID == 0 {
		why := target.Why
		if why == "" {
			why = "no server_id"
		}
		return unknownCoverage("the replica's own server_id could not be read (%s): the transactions it authored cannot be told apart from the others", why)
	}
	want, err := parseMariaGTIDList(backup)
	if err != nil {
		return unknownCoverage("the backup's GTID position %q is not readable (%v)", backup, err)
	}
	st, err := parseMariaGTIDList(binlogState)
	if err != nil {
		return unknownCoverage("the primary's GTID binary log state %q is not readable (%v)", binlogState, err)
	}
	if len(st) == 0 {
		return unknownCoverage("the primary's GTID binary log state is empty")
	}
	have := map[string]uint64{}
	for _, g := range want {
		if cur, ok := have[g.domain]; !ok || g.seq > cur {
			have[g.domain] = g.seq
		}
	}
	for _, s := range st {
		id, err := strconv.ParseUint(s.server, 10, 32)
		if err != nil || uint32(id) != target.ServerID {
			continue
		}
		b, in := have[s.domain]
		if !in {
			return unknownCoverage("the primary's binary logs hold transactions authored by the replica itself (server_id %d, domain %s, up to sequence %d) and the backup's position %s has no entry for that domain: whether the backup holds them cannot be told", target.ServerID, s.domain, s.seq, backup)
		}
		if s.seq > b {
			return notCovered("the primary's binary logs hold transactions authored by the replica itself (server_id %d, domain %s, up to sequence %d) after the backup's position (sequence %d): a MariaDB replica discards the events that carry its own server_id, so restoring this backup would lose them; a backup taken after them (on the primary, for instance) is needed", target.ServerID, s.domain, s.seq, b)
		}
	}
	return covered()
}

// evaluateReseedCoverageFor is evaluateReseedCoverage for a request naming target: the same verdict
// of what the primary retains, then, for a MariaDB GTID replica, the own-server_id rule. A backup the
// first refuses is not looked at again.
func evaluateReseedCoverageFor(p reseedMasterProbe, primary string, hasMySQLGTID, mariaGTIDReplica bool, pos reseedPosition, target reseedTarget) reseedCoverage {
	cov := evaluateReseedCoverage(p, primary, hasMySQLGTID, mariaGTIDReplica, pos)
	gtid := strings.TrimSpace(pos.GTID)
	if cov.Verdict != coverageCovered || hasMySQLGTID || !mariaGTIDReplica || gtid == "" || !target.Applies {
		return cov
	}
	st, err := p.binlogState()
	if err != nil {
		return unknownCoverage("the primary's GTID binary log state could not be read: %v", err)
	}
	own := mariadbOwnEventsCoverage(gtid, st, target)
	own.TargetSpecific = own.Verdict != coverageCovered
	return own
}

// reseedPosition is where a backup says its data is, and on which server that position was read.
type reseedPosition struct {
	GTID   string
	File   string
	Pos    uint64
	Source string // the server the backup was taken from: the owner of File
}

// positionalCoverage is the file and position case (no GTID). A binary log file name belongs to
// the server that wrote it: the same name on two servers is two unrelated files, so the position
// is comparable with the primary's binary logs only when the backup was taken from the primary
// itself (primary == the backup's source). From another server its relation to the primary cannot
// be established: unknown, never covered, however the names compare. From the primary, the file
// must be in its list of binary logs and the position inside it; a file before the first or after
// the last is purged or ahead.
func positionalCoverage(pos reseedPosition, primary string, files []dbhelper.BinaryLogFile) reseedCoverage {
	if pos.Pos == 0 {
		return unknownCoverage("the backup records no position inside %s", pos.File)
	}
	if pos.Source == "" || pos.Source != primary {
		return unknownCoverage("the backup's position %s:%d is in the binary log of %q, not the primary's %s: file positions of two servers cannot be compared", pos.File, pos.Pos, pos.Source, primary)
	}
	if len(files) == 0 {
		return unknownCoverage("the primary lists no binary log")
	}
	for _, f := range files {
		if f.Name == pos.File {
			if pos.Pos > f.Size {
				return notCovered("the backup's position %s:%d is past the end of that file (%d bytes) on the primary", pos.File, pos.Pos, f.Size)
			}
			return covered()
		}
	}
	first, last := files[0].Name, files[len(files)-1].Name
	if strings.TrimRight(pos.File, "0123456789") != strings.TrimRight(first, "0123456789") {
		return unknownCoverage("the backup's position is in %s, not a binary log of the primary (%s to %s)", pos.File, first, last)
	}
	switch {
	case pos.File < first:
		return notCovered("the primary's oldest binary log is %s, the backup's %s is purged", first, pos.File)
	case pos.File > last:
		return notCovered("the backup's %s is after the primary's newest binary log %s", pos.File, last)
	}
	return unknownCoverage("the backup's %s is not in the primary's list of binary logs (%s to %s)", pos.File, first, last)
}

// reseedMasterProbe reads what the coverage verdict needs from the primary. The real one
// goes through dbhelper (T1); the tests give a fake.
type reseedMasterProbe interface {
	oldestLog() (string, error)
	oldestStart(file string) (pos string, known bool, err error)
	firstBinlogGTIDs(file string, limit int) (gtid.List, error)
	binlogState() (string, error)
	purgedSubsetOf(gtid string) (bool, error)
	executedHas(gtid string) (bool, error)
	binlogFiles() ([]dbhelper.BinaryLogFile, error)
}

// evaluateReseedCoverage is the verdict for a backup at pos, seeding a replica of the probed
// primary (its URL). hasMySQLGTID and mariaGTIDReplica are the replica's way to be pointed, in the
// order pointLogicalReseedReplica takes them.
//
// Covered is established only when the primary's binary logs are known to hold the position AND the
// position is on the primary's own history. What cannot be compared (a position of another server's
// files, a domain the primary never had, an unreadable answer) is unknown, never covered.
func evaluateReseedCoverage(p reseedMasterProbe, primary string, hasMySQLGTID, mariaGTIDReplica bool, pos reseedPosition) reseedCoverage {
	gtid := strings.TrimSpace(pos.GTID)
	switch {
	case hasMySQLGTID:
		if gtid == "" {
			return unknownCoverage("the backup has no GTID set")
		}
		// lower bound: nothing the primary purged is missing from the backup
		ok, err := p.purgedSubsetOf(gtid)
		if err != nil {
			return unknownCoverage("the primary's purged GTIDs could not be compared with the backup's: %v", err)
		}
		if !ok {
			return notCovered("the primary purged GTIDs the backup lacks")
		}
		// history: the backup holds nothing the primary never executed (another history, or ahead):
		// the primary answers a replica that has more GTIDs than itself with error 1236
		in, err := p.executedHas(gtid)
		if err != nil {
			return unknownCoverage("the primary's executed GTIDs could not be compared with the backup's: %v", err)
		}
		if !in {
			return notCovered("the backup holds GTIDs the primary never executed: it is ahead of the primary or on another history")
		}
		return covered()
	case mariaGTIDReplica && gtid != "":
		oldest, err := p.oldestLog()
		if err != nil {
			return unknownCoverage("the primary's binary logs could not be listed: %v", err)
		}
		start, known, err := p.oldestStart(oldest)
		if err != nil {
			return unknownCoverage("the GTID position of %s could not be read on the primary: %v", oldest, err)
		}
		st, err := p.binlogState()
		if err != nil {
			return unknownCoverage("the primary's GTID binary log state could not be read: %v", err)
		}
		if verdict := mariadbReseedCoverage(gtid, start, known, st); verdict.Verdict != coverageCovered {
			return verdict
		}
		return mariadbMissingStartCoverage(p, gtid, start, st)
	case pos.File != "":
		files, err := p.binlogFiles()
		if err != nil {
			return unknownCoverage("the primary's binary logs could not be listed: %v", err)
		}
		return positionalCoverage(pos, primary, files)
	}
	return unknownCoverage("the backup has no recorded binary log position")
}

// reseedCoverageBudget bounds all the reads of the primary of one evaluation, however many backups
// it judges: the evaluation runs on the monitor's tick (WARN0111, waited on by the tick) and in the
// request that chooses a backup, and the connection's own read timeout is an hour by default. A read
// that does not answer in time is an unknown verdict, never a covered one.
var reseedCoverageBudget = 5 * time.Second

// serverReseedProbe reads the primary through dbhelper, each answer once per probe, all of them
// within the probe's deadline.
type serverReseedProbe struct {
	primary   *ServerMonitor
	deadline  time.Time
	files     []dbhelper.BinaryLogFile
	filesErr  error
	filesRead bool
	state     *string
	starts    map[string]reseedStartRead
	first     map[string]reseedFirstGTIDRead
}

type reseedStartRead struct {
	pos   string
	known bool
	err   error
}

type reseedFirstGTIDRead struct {
	gtids gtid.List
	err   error
}

func newServerReseedProbe(primary *ServerMonitor) *serverReseedProbe {
	return &serverReseedProbe{primary: primary, deadline: time.Now().Add(reseedCoverageBudget)}
}

// newReseedProbe reads the primary; the tests replace it.
var newReseedProbe = func(primary *ServerMonitor) reseedMasterProbe { return newServerReseedProbe(primary) }

// ctx is the context of one read: the probe's deadline, which a later read shares with the earlier ones.
func (p *serverReseedProbe) ctx() (context.Context, context.CancelFunc) {
	return context.WithDeadline(context.Background(), p.deadline)
}

func (p *serverReseedProbe) readable() error {
	if p.primary == nil || p.primary.Conn == nil || p.primary.DBVersion == nil {
		return errors.New("no primary connection")
	}
	return nil
}

func (p *serverReseedProbe) oldestLog() (string, error) {
	files, err := p.binlogFiles()
	if err != nil {
		return "", err
	}
	return files[0].Name, nil
}

func (p *serverReseedProbe) oldestStart(file string) (string, bool, error) {
	if read, ok := p.starts[file]; ok {
		return read.pos, read.known, read.err
	}
	if err := p.readable(); err != nil {
		return "", false, err
	}
	cluster := p.primary.ClusterGroup
	ctx, cancel := p.ctx()
	defer cancel()
	pos, known, query, err := dbhelper.BinlogGtidPosChecked(ctx, p.primary.Conn, p.primary.DBVersion, file)
	cluster.LogSQL(query, err, p.primary.URL, "Reseed", config.LvlDbg, "Reseed coverage could not read the GTID position of %s on %s: %s", file, p.primary.URL, err)
	if p.starts == nil {
		p.starts = make(map[string]reseedStartRead)
	}
	p.starts[file] = reseedStartRead{pos: pos, known: known, err: err}
	return pos, known, err
}

func (p *serverReseedProbe) firstBinlogGTIDs(file string, limit int) (gtid.List, error) {
	// The limit depends only on the primary's binlog state, cached for this evaluation.
	if read, ok := p.first[file]; ok {
		return read.gtids, read.err
	}
	if err := p.readable(); err != nil {
		return nil, err
	}
	ctx, cancel := p.ctx()
	defer cancel()
	first, query, err := dbhelper.FirstBinlogGTIDs(ctx, p.primary.Conn, p.primary.DBVersion, file, limit)
	p.primary.ClusterGroup.LogSQL(query, err, p.primary.URL, "Reseed", config.LvlDbg, "Reseed coverage could not read the first GTIDs of %s on %s: %s", file, p.primary.URL, err)
	if p.first == nil {
		p.first = make(map[string]reseedFirstGTIDRead)
	}
	p.first[file] = reseedFirstGTIDRead{gtids: first, err: err}
	return first, err
}

func (p *serverReseedProbe) binlogState() (string, error) {
	if p.state != nil {
		return *p.state, nil
	}
	if err := p.readable(); err != nil {
		return "", err
	}
	cluster := p.primary.ClusterGroup
	ctx, cancel := p.ctx()
	defer cancel()
	st, query, err := dbhelper.GtidBinlogStateContext(ctx, p.primary.Conn, p.primary.DBVersion)
	cluster.LogSQL(query, err, p.primary.URL, "Reseed", config.LvlDbg, "Reseed coverage could not read the GTID binary log state of %s: %s", p.primary.URL, err)
	if err != nil {
		return "", err
	}
	p.state = &st
	return st, nil
}

func (p *serverReseedProbe) executedHas(gtid string) (bool, error) {
	if err := p.readable(); err != nil {
		return false, err
	}
	cluster := p.primary.ClusterGroup
	ctx, cancel := p.ctx()
	defer cancel()
	ok, query, err := dbhelper.GtidSetInExecuted(ctx, p.primary.Conn, p.primary.DBVersion, gtid)
	cluster.LogSQL(query, err, p.primary.URL, "Reseed", config.LvlDbg, "Reseed coverage could not compare the backup's GTIDs with those executed by %s: %s", p.primary.URL, err)
	return ok, err
}

// binlogFiles is SHOW BINARY LOGS of the primary, read once: the oldest file is its first.
func (p *serverReseedProbe) binlogFiles() ([]dbhelper.BinaryLogFile, error) {
	if p.filesRead {
		return p.files, p.filesErr
	}
	if err := p.readable(); err != nil {
		return nil, err
	}
	cluster := p.primary.ClusterGroup
	ctx, cancel := p.ctx()
	defer cancel()
	files, query, err := dbhelper.ListBinaryLogs(ctx, p.primary.Conn, p.primary.DBVersion)
	cluster.LogSQL(query, err, p.primary.URL, "Reseed", config.LvlDbg, "Reseed coverage could not list the binary logs of %s: %s", p.primary.URL, err)
	p.files, p.filesErr, p.filesRead = files, err, true
	return files, err
}

func (p *serverReseedProbe) purgedSubsetOf(gtid string) (bool, error) {
	if err := p.readable(); err != nil {
		return false, err
	}
	cluster := p.primary.ClusterGroup
	ctx, cancel := p.ctx()
	defer cancel()
	ok, query, err := dbhelper.GtidPurgedSubsetOfContext(ctx, p.primary.Conn, p.primary.DBVersion, gtid)
	cluster.LogSQL(query, err, p.primary.URL, "Reseed", config.LvlDbg, "Reseed coverage could not read the purged GTIDs of %s: %s", p.primary.URL, err)
	return ok, err
}

// reseedPositionFlags are the replica's ways to be pointed (pointLogicalReseedReplica).
func reseedPositionFlags(server *ServerMonitor) (hasMySQLGTID, mariaGTIDReplica bool) {
	return server.HasMySQLGTID(), server.IsMariaDB() && server.HasGTIDReplication()
}

// coverageOfBackup is the verdict of primary for meta, as a replica like target would be seeded
// from it. primary is the server the probe p reads and the identity a file position is compared
// with: one server for both, never the cluster's primary read again after the probe was made, which
// a failover in between would have changed (#2398). Never covered when the primary cannot be read.
func (cluster *Cluster) coverageOfBackup(p reseedMasterProbe, primary, target *ServerMonitor, tid reseedTarget, meta *backupmgr.BackupMetadata) reseedCoverage {
	if meta == nil {
		return unknownCoverage("no backup record")
	}
	if primary == nil {
		return unknownCoverage("no primary")
	}
	hasMySQLGTID, mariaGTID := reseedPositionFlags(target)
	return evaluateReseedCoverageFor(p, primary.URL, hasMySQLGTID, mariaGTID, backupPosition(meta), tid)
}

// primaryUnchanged tells whether primary, the server an evaluation read, is still the cluster's
// primary: checked before a request changes the replica, so a choice made for a primary that is
// gone is never acted on.
func (cluster *Cluster) primaryUnchanged(primary *ServerMonitor) error {
	cur := cluster.GetMaster()
	if cur == primary {
		return nil
	}
	was, now := "none", "none"
	if primary != nil {
		was = primary.URL
	}
	if cur != nil {
		now = cur.URL
	}
	return fmt.Errorf("the primary changed while the backup was being chosen (it was %s, it is %s): the choice was made for the former one, nothing was changed; request the reseed again", was, now)
}

// backupPosition is the position a backup records, and the server it was taken from.
func backupPosition(meta *backupmgr.BackupMetadata) reseedPosition {
	gtid, file, pos := logicalReseedPosition(nil, meta)
	return reseedPosition{GTID: gtid, File: file, Pos: pos, Source: meta.Source}
}

// reseedCandidate is one catalogued logical backup a default reseed may restore.
type reseedCandidate struct {
	Server   *ServerMonitor
	Meta     *backupmgr.BackupMetadata
	Path     string // the artifact now; "" while it lives only in the archive (Archived)
	Archived bool   // removed after its archive push: fetched back when selected
	Rejected string // why the reseed cannot use it, "" when it can be considered
	Coverage reseedCoverage
}

func (c *reseedCandidate) describe() string {
	if c.Rejected != "" {
		return fmt.Sprintf("backup %d of %s: %s", c.Meta.Id, c.Server.URL, c.Rejected)
	}
	return fmt.Sprintf("backup %d of %s (%s): %s", c.Meta.Id, c.Server.URL, c.Coverage.Verdict, c.Coverage.Reason)
}

// logicalReseedCandidates lists, newest first, the logical backups a default reseed can
// restore: each server's last backup of the tool, completed and usable, its artifact present
// or fetchable from the archive. These are the backups the default reseed could restore
// before this check (it never restored an older record, nor a discovered one: a backup found
// in the folder is reseeded on request only). Rejected ones are kept, with the reason.
// verifyFiles: also fingerprint each artifact against its registration (backupFileLocked), which
// stats or walks it and, in the bucket of the backups folder mount, syncs and lists it. The
// request that chooses the backup does; WARN0111, evaluated on the tick, does not: it keeps to the
// change check's record in memory and a stat, and the request still refuses a changed file.
func (cluster *Cluster) logicalReseedCandidates(backtype string, verifyFiles bool) []*reseedCandidate {
	var out []*reseedCandidate
	for _, s := range cluster.GetServers() {
		if s == nil {
			continue
		}
		meta := snapshotLogicalBackupMeta(s)
		if meta == nil {
			continue
		}
		c := &reseedCandidate{Server: s, Meta: meta}
		switch {
		case cluster.backupProgressFor(s, "logical") != nil:
			// a logical backup of this server runs: it rewrites the file the record names before it
			// replaces the record, so the old record's file is not the one it describes
			c.Rejected = "a logical backup of this server is running: its file is being rewritten"
		case !meta.Completed:
			c.Rejected = "not completed"
		case meta.Discovered:
			c.Rejected = "found in the backup folder, reseeded on request only"
		case meta.BackupTool != "" && meta.BackupTool != backtype:
			c.Rejected = fmt.Sprintf("made with %s, not %s", meta.BackupTool, backtype)
		case strings.TrimSpace(meta.Dest) == "":
			c.Rejected = "no artifact recorded"
		default:
			if err := cluster.backupUseRefusal(meta); err != nil {
				c.Rejected = err.Error()
				break
			}
			dest := strings.TrimSpace(meta.Dest)
			if !filepath.IsAbs(dest) {
				dest = filepath.Join(s.GetMyBackupDirectory(), dest)
			}
			switch {
			case cluster.backupArtifactExists(dest):
				if verifyFiles {
					if err := cluster.backupFileLocked(dest); err != nil {
						c.Rejected = err.Error()
						break
					}
				}
				c.Path = dest
			case meta.OriginalRemoved && cluster.archiveFetchable() && cluster.attachedSnapshot(meta) != "":
				c.Path, c.Archived = dest, true
			default:
				c.Rejected = "its artifact " + dest + " is missing"
			}
		}
		out = append(out, c)
	}
	sortReseedCandidates(out)
	return out
}

// sortReseedCandidates puts the newest backup first: by end time, then by id.
func sortReseedCandidates(c []*reseedCandidate) {
	sort.SliceStable(c, func(i, j int) bool {
		a, b := c[i].Meta, c[j].Meta
		if !a.EndTime.Equal(b.EndTime) {
			return a.EndTime.After(b.EndTime)
		}
		return a.Id > b.Id
	})
}

// errNoReseedBackup: no catalogued backup the primary can serve. Unknown when at least one
// could not be judged (the primary or a position was unreadable): the answer may change with
// no new backup, which a plain "none qualifies" does not.
type errNoReseedBackup struct {
	Unknown bool
	Detail  string
	// TargetSpecific: a backup the primary retains was refused for this replica's own transactions
	// (or its identity could not be read): the refusal is not explained by the retention alone.
	TargetSpecific bool
}

func (e *errNoReseedBackup) Error() string {
	if e.Unknown {
		return "no catalogued backup is known to be servable by the primary: " + e.Detail
	}
	return "no catalogued backup can be served by the primary: " + e.Detail
}

// pickReseedCandidate takes the first candidate, newest first, the primary can serve.
func pickReseedCandidate(cands []*reseedCandidate, eval func(*reseedCandidate) reseedCoverage) (*reseedCandidate, *errNoReseedBackup) {
	var why []string
	unknown, targetSpecific := false, false
	for _, c := range cands {
		if c.Rejected == "" {
			c.Coverage = eval(c)
			switch c.Coverage.Verdict {
			case coverageCovered:
				return c, nil
			case coverageUnknown:
				unknown = true
			}
			targetSpecific = targetSpecific || c.Coverage.TargetSpecific
		}
		why = append(why, c.describe())
	}
	if len(why) == 0 {
		return nil, &errNoReseedBackup{Detail: "the cluster has no logical backup record"}
	}
	return nil, &errNoReseedBackup{Unknown: unknown, Detail: strings.Join(why, "; "), TargetSpecific: targetSpecific}
}

// selectLogicalReseedBackup is the default logical reseed's choice for target, read only: the
// newest catalogued backup the current primary can serve, or errNoReseedBackup.
func (cluster *Cluster) selectLogicalReseedBackup(target, primary *ServerMonitor, backtype string) (*reseedCandidate, *errNoReseedBackup) {
	probe := newReseedProbe(primary)
	tid := cluster.reseedTargetFor(target) // once: every candidate is judged for the same identity
	return pickReseedCandidate(cluster.logicalReseedCandidates(backtype, true), func(c *reseedCandidate) reseedCoverage {
		return cluster.coverageOfBackup(probe, primary, target, tid, c.Meta)
	})
}

// ---- the state a refusal leaves

// reseedRefusal is a refused default reseed as the state keeps it.
type reseedRefusal struct {
	desc     string
	physical bool   // a physical reseed; the others are logical
	primary  string // the primary it was refused for: another one makes it stale
	atJob    bool   // refused by the job, after the request ran (a request that attempts a link stop has already tried it)
	// linkTracked: a logical refusal by the job of a request that attempted to stop the link and recorded
	// it (WARN0252): that record is what ends it. A logical request that did not (mydumper, mysqldump
	// with two or more channels) has none, and its refusal is not judged by the WARN0252 list at all:
	// the list holds records of other operations that this request did not make (see checkReseedRefusal)
	linkTracked bool
	// published: a tracked refusal was published while its record stood, so the record's end ends it
	published bool
	// targetSpecific: refused on the own-server_id rule, which WARN0111 does not evaluate: a backup the
	// cluster can serve does not close it (clearUnactedRefusals), the same request would be refused again
	targetSpecific bool
}

// setReseedRefusal records why the reseed of server was refused for primary, the server the
// refusal was decided against. WARN0392 is the last refusal: it says what the last request was told,
// not whether that backup would be refused now. It stays open, tick after tick, until
//   - a request of the same kind passes the check (clearReseedRefusal), or
//   - the primary changes (the refusal was for that one), or
//   - a refusal that changed nothing (effect reseedRefusedBeforeEffect), that the primary's retention
//     alone explained, is resolved by a logical backup that can seed a replica of the primary
//     (clearUnactedRefusals): a refusal on the replica's own transactions (setTargetReseedRefusal) is
//     not, WARN0111 does not evaluate that rule, or
//   - a logical refusal by the job of a request that attempted to stop the link (mysqldump, at most one
//     native channel: the request records it as WARN0252, whether or not the statement succeeded) is
//     resolved when no WARN0252 record is left, that is when a link was seen running again or is gone,
//     but only after it was published while a record stood: a valid backup elsewhere does not start
//     the link, and the failure stays the explanation of why the link may be down. A refusal found
//     with no record at its first look (the refresh drops the record of a running or absent channel
//     two ticks after the request, possibly before the job refuses) is published and kept as one
//     without a record, as the next item, or
//   - a logical refusal by the job of a request that did not attempt it (mydumper, mysqldump with two
//     or more channels: the job refuses before it stops anything) has no stopped link to wait on, and
//     the WARN0252 list is not its judge: a record in it is another operation's, not this request's.
//     It stays until a logical request passes, the primary changes or there is no primary. Nothing
//     else is looked at, so it can be stale in either direction: an operator action, a changed link
//     or a new backup does not show that the refused request would pass now (nor that it would not;
//     the cluster's verdict does not evaluate what the job may have refused, such as the replica's
//     own transactions), or
//   - a physical refusal by the job has no such condition: the request may have stopped and
//     repointed the channels (a failed stop is logged and the request goes on); what it did is
//     recorded as link changes of the server (WARN0352, or a WARN0252 that an earlier reseed left),
//     which say nothing of this reseed, so the refusal stays until a physical request passes, the
//     primary changes or there is no primary. It can therefore be stale: it stays after the operator
//     started the link, and until a physical request or a change of primary.
//
// A refusal that is kept can be stale: a backup taken since, or a change of the replica, is not
// looked at until the next request of the same kind (or a change of primary), and an explicit-ID
// reseed does not close it.
//
// effect says what the refusal left as it was found.
func (server *ServerMonitor) setReseedRefusal(physical bool, primary *ServerMonitor, reason, effect string) {
	server.storeReseedRefusal(physical, false, primary, reason, effect)
}

// setTargetReseedRefusal is setReseedRefusal for a logical refusal on the replica's own transactions.
func (server *ServerMonitor) setTargetReseedRefusal(primary *ServerMonitor, reason, effect string) {
	server.storeReseedRefusal(false, true, primary, reason, effect)
}

func (server *ServerMonitor) storeReseedRefusal(physical, targetSpecific bool, primary *ServerMonitor, reason, effect string) {
	cluster := server.ClusterGroup
	r := reseedRefusal{
		desc:           fmt.Sprintf(cluster.GetErrorList()["WARN0392"], server.URL, reason, effect),
		physical:       physical,
		atJob:          effect != reseedRefusedBeforeEffect,
		linkTracked:    !physical && effect == reseedRefusedAtJob,
		targetSpecific: targetSpecific,
	}
	if primary != nil {
		r.primary = primary.URL
	}
	server.reseedRefusal.Store(r)
}

// clearUnactedRefusals drops the logical refusals that changed nothing and that the primary's
// retention explained: a backup that can seed a replica of the primary exists now, and the next
// reseed will find it. A refusal by the job stays: its replica's replication was stopped by the
// request and is not started by a backup being valid. A refusal on the replica's own transactions
// stays too: the cluster-level verdict does not evaluate that rule, so it passing says nothing about
// this replica.
func (server *ServerMonitor) clearUnactedRefusals() {
	if r, ok := server.reseedRefusal.Load().(reseedRefusal); ok && !r.physical && !r.atJob && !r.targetSpecific {
		server.reseedRefusal.Store(reseedRefusal{})
	}
}

// clearReseedRefusal drops the refusal of the given kind: a request of that kind passed the check.
func (server *ServerMonitor) clearReseedRefusal(physical bool) {
	if r, ok := server.reseedRefusal.Load().(reseedRefusal); ok && r.physical == physical {
		server.reseedRefusal.Store(reseedRefusal{})
	}
}

// checkReseedRefusal: WARN0392 while the last refusal stands.
func (server *ServerMonitor) checkReseedRefusal() {
	r, ok := server.reseedRefusal.Load().(reseedRefusal)
	if !ok || r.desc == "" {
		return
	}
	cluster := server.ClusterGroup
	if m := cluster.GetMaster(); m == nil || m.URL != r.primary {
		server.reseedRefusal.Store(reseedRefusal{})
		return
	}
	if r.linkTracked {
		// A refusal of a request that attempted the stop and recorded the link (WARN0252) is judged by
		// the list, and any record in it counts. A physical job's refusal is not: the physical request
		// records what it stopped or repointed as link changes of the server (WARN0352, WARN0252 only
		// when an earlier reseed left one), so an empty list does not mean the replication runs. Nor is
		// the refusal of a logical request that did not attempt a stop: it has no record of its own, and
		// one in the list is another operation's. Both end with a passing request of their kind or the
		// primary.
		if len(server.reseedStoppedLinkList()) == 0 {
			if r.published {
				// the record is gone (the link was seen running, or removed) after the refusal was
				// published: what it explained is over
				server.reseedRefusal.Store(reseedRefusal{})
				return
			}
			// The record went before the refusal was ever published: the refresh drops a record of a
			// channel that runs or is absent two ticks after the request, and the job can refuse later
			// than that, or between its refusal and this first look. There is no stopped link left to
			// explain, and the refusal is all that tells why the reseed did not happen: it is published
			// and kept as one without a record (until a logical request passes, the primary changes or
			// there is no primary). Which of the two ends it is not knowable from the list: a link the
			// operator started in that interval is not told from one that never stopped.
			n := r
			n.linkTracked = false
			if !server.reseedRefusal.CompareAndSwap(r, n) {
				return // replaced meanwhile by a refusal with a different value: judged at the next tick
			}
		} else if !r.published {
			n := r
			n.published = true
			if !server.reseedRefusal.CompareAndSwap(r, n) {
				return
			}
		}
	}
	cluster.SetState("WARN0392", state.State{ErrType: config.LvlWarn, ErrFrom: "JOB", ServerUrl: server.URL, ErrDesc: r.desc})
}

const (
	reseedRefusedBeforeEffect = "Nothing was stopped, restored or changed."
	// the logical request attempted the stop and reset of the link and recorded it (WARN0252). What it
	// knows is the attempt: a failed STOP or RESET is only logged, and with no native channel (the
	// request goes on) there was nothing to stop. Whether the link is stopped now is not known here
	reseedRefusedAtJob = "The restore did not start. The request attempted to stop and reset replication of the server and recorded the link (WARN0252); a failed statement is only logged, so the link may be stopped, running or absent. The job does not start it again."
	// the logical request did not stop or reset the link (mydumper, mysqldump with two or more channels) and
	// the job refused before it stops anything: the state of the links, if one is down, is not this reseed's
	reseedRefusedAtJobNoStop = "The restore did not start. This request did not stop or reset replication of the server and the job refused before doing so: a link that is not running was not stopped by this reseed."
)

// requestAttemptsLinkStop: the logical request itself attempts to stop and reset the replica's link, and
// records it as WARN0252 (JobReseedLogicalBackupPrepare), for mysqldump with at most one native channel
// (none included). A failed statement is logged and the request goes on, so the attempt is all it
// knows. Otherwise (mydumper, two or more channels) the job is the first to stop anything.
func requestAttemptsLinkStop(backtype string, nativeChannels int) bool {
	return backtype == config.ConstBackupLogicalTypeMysqldump && nativeChannels <= 1
}

// setLogicalJobRefusal records the refusal of a logical job. requestStopAttempted: its request attempted
// to stop the link and recorded it (the payload says so), which decides the text and what ends the refusal.
func (server *ServerMonitor) setLogicalJobRefusal(primary *ServerMonitor, reason string, requestStopAttempted bool) {
	effect := reseedRefusedAtJobNoStop
	if requestStopAttempted {
		effect = reseedRefusedAtJob
	}
	server.setReseedRefusal(false, primary, reason, effect)
}

// ---- WARN0111: a logical backup that can seed a replica of the primary

// logicalBackupVerdict is the cluster's answer for WARN0111.
type logicalBackupVerdict struct {
	mu      sync.Mutex
	master  string // the primary the last verdict was for
	valid   bool   // that verdict: a backup the primary can serve
	unknown int    // consecutive evaluations that could not tell
}

// logicalBackupUnknownRetained is how many consecutive unreadable evaluations keep the previous
// "servable" verdict of the same primary: a read that fails once, a connection blip, does not
// open the warning and re-fire the reseed trigger (its resolved edge). Never kept across a
// primary change.
const logicalBackupUnknownRetained = 2

// logicalBackupServesMaster tells whether a logical backup can seed a replica of the current
// primary, and when not why. ok false with unknown false: none can; unknown true: could not tell
// and the previous verdict is not kept.
func (cluster *Cluster) logicalBackupServesMaster() (ok bool, unknown bool, why string) {
	primary := cluster.GetMaster()
	v := &cluster.logicalVerdict
	v.mu.Lock()
	defer v.mu.Unlock()
	url := ""
	if primary != nil {
		url = primary.URL
	}
	if v.master != url {
		v.master, v.valid, v.unknown = url, false, 0
	}
	if primary == nil || primary.Conn == nil || primary.DBVersion == nil || primary.IsDown() {
		return cluster.retainOrUnknown(v, "no primary to read the binary logs of")
	}
	backtype := cluster.Conf.BackupLogicalType
	if backtype == "" || backtype == "default" {
		backtype = config.ConstBackupLogicalTypeMysqldump
	}
	probe := newReseedProbe(primary)
	cands := cluster.logicalReseedCandidates(backtype, false)
	// judged as a replica like the primary is seeded: the primary's own flavor
	hasMySQLGTID, mariaGTID := reseedPositionFlags(primary)
	sel, none := pickReseedCandidate(cands, func(c *reseedCandidate) reseedCoverage {
		return evaluateReseedCoverage(probe, primary.URL, hasMySQLGTID, mariaGTID, backupPosition(c.Meta))
	})
	if sel != nil {
		v.valid, v.unknown = true, 0
		return true, false, ""
	}
	if none.Unknown {
		return cluster.retainOrUnknown(v, none.Detail)
	}
	v.valid, v.unknown = false, 0
	return false, false, none.Detail
}

func (cluster *Cluster) retainOrUnknown(v *logicalBackupVerdict, why string) (bool, bool, string) {
	v.unknown++
	if v.valid && v.unknown <= logicalBackupUnknownRetained {
		return true, false, ""
	}
	v.valid = false
	return false, true, why
}

// ---- the choice travels with the job

// addLogicalReseedRequestStopAttempt adds to the reseed payload that the request attempted to stop the
// replica's link and recorded it, so a refusal by the job says so and is tracked by that record.
func addLogicalReseedRequestStopAttempt(payload string) (string, error) {
	m := map[string]string{}
	if err := json.Unmarshal([]byte(payload), &m); err != nil {
		return "", fmt.Errorf("Failed to read logical reseed payload: %v", err)
	}
	m[reseedRequestStopAttempted] = "true"
	out, err := json.Marshal(m)
	if err != nil {
		return "", fmt.Errorf("Failed to marshal logical reseed payload: %v", err)
	}
	return string(out), nil
}

const (
	reseedSelectedBackupID     = "selected_backup_id"
	reseedSelectedBackupSource = "selected_backup_source"
	// reseedRequestStopAttempted: the request attempted to stop the replica's link and recorded it
	// (WARN0252). Absent: it did not. A payload that names a selected backup is written only by
	// JobReseedLogicalBackupPrepare, in the same call that decides the marker, and a job runs only for a
	// server that call armed in the same process (IsReseeding is not restored at start): there is no
	// selected-backup payload of another origin, so absent is not "unknown".
	reseedRequestStopAttempted = "request_stop_attempted"
)

// addLogicalReseedSelection adds to the reseed payload which backup the request chose, so the
// job restores that one (its path is the payload's backup_path) or refuses.
func addLogicalReseedSelection(payload string, c *reseedCandidate) (string, error) {
	m := map[string]string{}
	if err := json.Unmarshal([]byte(payload), &m); err != nil {
		return "", fmt.Errorf("Failed to read logical reseed payload: %v", err)
	}
	m[reseedSelectedBackupID] = strconv.FormatInt(c.Meta.Id, 10)
	m[reseedSelectedBackupSource] = c.Server.URL
	out, err := json.Marshal(m)
	if err != nil {
		return "", fmt.Errorf("Failed to marshal logical reseed payload: %v", err)
	}
	return string(out), nil
}

// recheckSelectedReseedBackup is the job's look at the backup the request chose: still the last
// backup of its server, usable, its artifact the one that was checked and still there, and
// still servable by primary now: the one the job runs against, read once by the job, so the
// verdict and the refusal it leaves are for the same server.
func (server *ServerMonitor) recheckSelectedReseedBackup(id, source, path string, primary *ServerMonitor) error {
	cluster := server.ClusterGroup
	if primary == nil {
		return errors.New("no primary to serve the backup chosen by the request")
	}
	src := cluster.GetServerFromURL(source)
	if src == nil {
		return fmt.Errorf("the source %s of the backup chosen by the request is no longer in the cluster", source)
	}
	if cluster.backupProgressFor(src, "logical") != nil {
		return fmt.Errorf("a logical backup of %s is running: backup %s, chosen by the request, is being rewritten", source, id)
	}
	meta := snapshotLogicalBackupMeta(src)
	if meta == nil || strconv.FormatInt(meta.Id, 10) != id {
		return fmt.Errorf("backup %s of %s, chosen by the request, is no longer its last backup", id, source)
	}
	if !meta.Completed {
		return fmt.Errorf("backup %s of %s, chosen by the request, is no longer complete", id, source)
	}
	if err := cluster.backupUseRefusal(meta); err != nil {
		return fmt.Errorf("backup %s of %s, chosen by the request: %w", id, source, err)
	}
	dest := strings.TrimSpace(meta.Dest)
	if !filepath.IsAbs(dest) {
		dest = filepath.Join(src.GetMyBackupDirectory(), dest)
	}
	if path == "" || filepath.Clean(dest) != filepath.Clean(path) {
		return fmt.Errorf("backup %s of %s, chosen by the request, is no longer at %s", id, source, path)
	}
	if !cluster.backupArtifactExists(path) {
		return fmt.Errorf("the artifact %s of backup %s, chosen by the request, is gone", path, id)
	}
	// the replica's identity is read again here, by the job: the server_id the request saw is not assumed
	if cov := cluster.coverageOfBackup(newReseedProbe(primary), primary, server, cluster.reseedTargetFor(server), meta); cov.Verdict != coverageCovered {
		return fmt.Errorf("backup %s of %s can no longer be served by the primary %s (%s): %s", id, source, primary.URL, cov.Verdict, cov.Reason)
	}
	return nil
}

// ---- physical

// afterPhysicalRecordRead is called between the read of the physical backup record and the second
// look at whether a backup runs; a no-op, the tests start a backup there.
var afterPhysicalRecordRead = func() {}

const reseedRefusedAtPhysicalJob = "The restore did not start. The request may already have stopped or repointed replication; the job does not start it again."

// normalizeBackupArtifactPath names an artifact without its encryption suffix, so a record's Dest
// (the encrypted name) and the plain name the reseed resolves compare equal.
func normalizeBackupArtifactPath(p string) string {
	p = filepath.Clean(p)
	p = strings.TrimSuffix(p, ".tar.enc")
	p = strings.TrimSuffix(p, ".enc")
	return p
}

// reseedablePhysicalBackup is the record of the physical backup whose artifact is path on src:
// the server's last physical backup (what the backup tool and the writer of its metadata keep),
// of the tool, completed and usable, its Dest the artifact, a binary log position recorded. The
// only link between a position and its artifact is the path (physical artifacts carry no
// registration fingerprint, no lock, no checksum): the check reads the record, not the stream.
func (cluster *Cluster) reseedablePhysicalBackup(src *ServerMonitor, path, backtype string) (*backupmgr.BackupMetadata, error) {
	if src == nil {
		return nil, errors.New("no source server for the physical backup")
	}
	// A physical backup of src opens (truncates, or renames away) its file before it replaces the
	// record of the previous backup (JobBackupPhysicalWithOptions: in-backup state and progress,
	// the receiver, then the new record), so for that while the completed record on file describes
	// a file that is being rewritten. The progress is the server's own and is set before the file is
	// touched and ended after the backup is over. It is read again after the record is, so a backup
	// that started in between is seen too (a backup that started and ended in between changes the
	// record's id, which is read again as well).
	runningErr := func() error {
		if cluster.backupProgressFor(src, "physical") != nil {
			return fmt.Errorf("a physical backup of %s is running: its file %s is being rewritten, the record of the previous backup no longer describes it", src.URL, path)
		}
		return nil
	}
	if err := runningErr(); err != nil {
		return nil, err
	}
	src.backupMetaMutex.Lock()
	var meta *backupmgr.BackupMetadata
	if src.LastBackupMeta.Physical != nil {
		c := *src.LastBackupMeta.Physical
		meta = &c
	}
	src.backupMetaMutex.Unlock()
	afterPhysicalRecordRead()
	if err := runningErr(); err != nil {
		return nil, err
	}
	if meta != nil {
		src.backupMetaMutex.Lock()
		cur := src.LastBackupMeta.Physical
		changed := cur == nil || cur.Id != meta.Id || cur.Completed != meta.Completed
		src.backupMetaMutex.Unlock()
		if changed {
			return nil, fmt.Errorf("the physical backup record of %s changed while it was read: a backup is starting or has just ended", src.URL)
		}
	}
	if meta == nil {
		return nil, fmt.Errorf("%s has no record of its physical backup %s: its binary log position is unknown", src.URL, path)
	}
	if !meta.Completed {
		return nil, fmt.Errorf("physical backup %d of %s is not completed (a backup may be running)", meta.Id, src.URL)
	}
	if meta.BackupTool != "" && meta.BackupTool != backtype {
		return nil, fmt.Errorf("physical backup %d of %s was made with %s, not %s", meta.Id, src.URL, meta.BackupTool, backtype)
	}
	if err := cluster.backupUseRefusal(meta); err != nil {
		return nil, fmt.Errorf("physical backup %d of %s: %w", meta.Id, src.URL, err)
	}
	dest := strings.TrimSpace(meta.Dest)
	if dest != "" && !filepath.IsAbs(dest) {
		dest = filepath.Join(src.GetMyBackupDirectory(), dest)
	}
	if dest == "" || normalizeBackupArtifactPath(dest) != normalizeBackupArtifactPath(path) {
		return nil, fmt.Errorf("the last physical backup record of %s (%d) is for %s, not for %s: its binary log position is unknown", src.URL, meta.Id, dest, path)
	}
	if gtid, file, _ := logicalReseedPosition(nil, meta); strings.TrimSpace(gtid) == "" && file == "" {
		return nil, fmt.Errorf("physical backup %d of %s has no recorded binary log position (taken without a binary log, or the tool's position was not received): the primary's binary logs cannot be checked", meta.Id, src.URL)
	}
	return meta, nil
}

// checkPhysicalReseedBackup binds the file a physical reseed would send to its record and asks
// whether the current primary can serve its position. Read only.
func (cluster *Cluster) checkPhysicalReseedBackup(target, primary, src *ServerMonitor, path, backtype string) (*backupmgr.BackupMetadata, error) {
	meta, err := cluster.reseedablePhysicalBackup(src, path, backtype)
	if err != nil {
		return nil, err
	}
	if cov := cluster.coverageOfBackup(newReseedProbe(primary), primary, target, cluster.reseedTargetFor(target), meta); cov.Verdict != coverageCovered {
		return nil, fmt.Errorf("physical backup %d of %s cannot be used to seed a replica of the primary %s (%s): %s", meta.Id, src.URL, primary.URL, cov.Verdict, cov.Reason)
	}
	return meta, nil
}

// recheckSelectedPhysicalReseedBackup is the job's look at the backup the request chose: still
// the record of that file, and the primary can still serve it.
func (server *ServerMonitor) recheckSelectedPhysicalReseedBackup(id, source, path, backtype string, primary *ServerMonitor) error {
	cluster := server.ClusterGroup
	if primary == nil {
		return errors.New("no primary to serve the backup chosen by the request")
	}
	src := cluster.GetServerFromURL(source)
	if src == nil {
		return fmt.Errorf("the source %s of the backup chosen by the request is no longer in the cluster", source)
	}
	if path == "" {
		return errors.New("the request recorded no path for the backup it chose")
	}
	meta, err := cluster.reseedablePhysicalBackup(src, path, backtype)
	if err != nil {
		return fmt.Errorf("backup %s, chosen by the request: %w", id, err)
	}
	if strconv.FormatInt(meta.Id, 10) != id {
		return fmt.Errorf("backup %s of %s, chosen by the request, was replaced by backup %d", id, source, meta.Id)
	}
	if !cluster.backupArtifactExists(path) {
		return fmt.Errorf("the artifact %s of backup %s, chosen by the request, is gone", path, id)
	}
	// the replica's identity is read again here, by the job: the server_id the request saw is not assumed
	if cov := cluster.coverageOfBackup(newReseedProbe(primary), primary, server, cluster.reseedTargetFor(server), meta); cov.Verdict != coverageCovered {
		return fmt.Errorf("backup %s of %s can no longer be served by the primary %s (%s): %s", id, source, primary.URL, cov.Verdict, cov.Reason)
	}
	return nil
}

// acceptLogicalPayloadPath is the artifact the logical job restores, from the payload's
// backup_path. selected: the request chose and checked this backup (selected_backup_id), so the
// job restores it or refuses, and never resolves another artifact: a path that is STREAM, or
// gone since the re-check, is an error. Not selected (an explicit path, point-in-time, a request
// of an earlier version), "" means: resolve as before.
func (cluster *Cluster) acceptLogicalPayloadPath(payloadPath string, selected bool) (string, error) {
	if payloadPath == "" {
		if selected {
			return "", errors.New("the request chose a backup and recorded no path for it")
		}
		return "", nil
	}
	if strings.EqualFold(payloadPath, "STREAM") {
		if selected {
			return "", errors.New("the request chose a backup file, its path cannot be STREAM")
		}
		return "", nil
	}
	if _, err := os.Stat(payloadPath); err == nil {
		return cluster.chosenArtifactUnchanged(payloadPath, selected)
	} else if selected && cluster.backupArtifactExists(payloadPath) {
		// the plain name of an encrypted artifact: only its .enc / .tar.enc sibling is there
		return cluster.chosenArtifactUnchanged(payloadPath, selected)
	} else if selected {
		return "", fmt.Errorf("the backup file %s chosen by the request is gone: not falling back to another backup (%v)", payloadPath, err)
	}
	return "", nil
}

// chosenArtifactUnchanged is the change check of the backup files (backupFileLocked: the file against
// the fingerprint recorded when the backup was written or registered) run on the file a chosen
// backup is about to restore, as late as the job can, at the point it takes the path. A chosen
// backup whose file changed is refused, never replaced by another one. A fingerprint is a stat, not
// a lock: the file can still change after it, and a backup recorded without a fingerprint (none
// could be taken) is not checked. Not for a request that chose nothing: its resolution runs the check.
func (cluster *Cluster) chosenArtifactUnchanged(path string, selected bool) (string, error) {
	if selected {
		if err := cluster.backupFileLocked(path); err != nil {
			return "", fmt.Errorf("the backup file %s chosen by the request is not the one that was checked: not falling back to another backup (%w)", path, err)
		}
	}
	return path, nil
}

// physicalReseedSelectionPayload is the payload of a default physical reseed that chose its
// backup: the file to send and the identity that was checked.
func physicalReseedSelectionPayload(path, backtype, serverURL string, id int64, source string) (string, error) {
	b, err := json.Marshal(map[string]string{
		"backup_path":              path,
		"backup_type":              backtype,
		"server_url":               serverURL,
		"is_pitr":                  "false",
		reseedSelectedBackupID:     strconv.FormatInt(id, 10),
		reseedSelectedBackupSource: source,
	})
	return string(b), err
}
